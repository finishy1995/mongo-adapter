package mirror

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/bson"
	bsonv2 "go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type ReadStats struct {
	TargetPercent int   `json:"target_percent"`
	Compare       bool  `json:"compare"`
	Legacy        int64 `json:"legacy"`
	Target        int64 `json:"target"`
	WhilePending  int64 `json:"target_while_pending"`
	Fallback      int64 `json:"fallback"`
	Errors        int64 `json:"errors"`
}

type readRouter struct {
	client                             *mongo.Client
	legacy, target, fallback, failures atomic.Int64
	whilePending                       atomic.Int64
	mu                                 sync.Mutex
	cursors                            map[int64]*liveCursor
}

func (v *Verifier) readStats() ReadStats {
	r := &v.reads
	return ReadStats{TargetPercent: v.cfg.TargetReadPercent, Compare: v.cfg.CompareReads,
		Legacy: r.legacy.Load(), Target: r.target.Load(), WhilePending: r.whilePending.Load(), Fallback: r.fallback.Load(), Errors: r.failures.Load()}
}

func initialRead(name string) bool {
	switch name {
	case "count", "distinct", "find", "aggregate":
		return true
	}
	return false
}

func (v *Verifier) SplitReads() bool { return v.cfg.TargetReadPercent != 0 }

// The slot encoded in a cursor ID identifies its original server without
// searching or locking every cursor pool. It never consumes another read slot.
type Read struct {
	protocol.RoutedCommand
	slot uint64
}

func (r *Router) cursorOwner(id int64) *Verifier {
	slot := uint64(id) >> 40 & 0xff
	if slot >= uint64(len(r.slots)) {
		return nil
	}
	return r.slots[slot]
}

// RouteRead draws once per eligible initial read. No driver call or journal
// wait runs here. A stopped target's share falls back to the primary.
func (r *Router) RouteRead(frame []byte, name string) (Read, bool) {
	var empty Read
	if !r.SplitReads() || len(frame) < protocol.HeaderSize {
		return empty, false
	}
	if name == "" && int32(binary.LittleEndian.Uint32(frame[12:])) == protocol.OP_KILL_CURSORS {
		name = "killCursors"
	}
	if !initialRead(name) && name != "getMore" && name != "killCursors" {
		return empty, false
	}
	c, ok := protocol.InspectCommand(frame)
	if !ok || c.Name != name {
		return empty, false
	}
	var slot uint64
	switch name {
	case "getMore":
		id, _ := c.BSON.Lookup(name).Int64OK()
		if !targetID(id) {
			return empty, false
		}
		slot = uint64(id) >> 40 & 0xff
	case "killCursors":
		if !c.SplitKills(frame, targetID) {
			return empty, false
		}
	default:
		if !c.CanServeRead() {
			return empty, false
		}
		slot = (r.next.Add(1) - 1) % 100
		v := r.slots[slot]
		if v == nil {
			return empty, false
		}
		if v.halted() {
			v.reads.fallback.Add(1)
			return empty, false
		}
		if v.applied.Load() < v.sequence.Load() {
			v.reads.whilePending.Add(1)
		}
		v.reads.target.Add(1)
		for _, target := range r.targets {
			target.checker.submit(checkJob{frame: c.BSON, db: c.Database, collection: c.Collection, command: name})
		}
	}
	return Read{RoutedCommand: c, slot: slot}, true
}

func readError(code int32, message string) bson.Raw {
	b, _ := bson.Marshal(bson.M{"ok": 0, "code": code, "errmsg": message})
	return b
}

// Project out target clock and topology metadata. Never let a client send
// a target cluster time or recovery token back to the legacy server.
func readResult(raw bson.Raw) bson.Raw {
	fields, err := raw.Elements()
	if err != nil || raw.Lookup("ok").Type == 0 {
		return readError(6, "invalid target read response")
	}
	out := make(bson.D, 0, len(fields))
	for _, f := range fields {
		switch f.Key() {
		case "$clusterTime", "operationTime", "topologyVersion", "recoveryToken", "$configServerState":
			continue
		}
		out = append(out, bson.E{Key: f.Key(), Value: f.Value()})
	}
	b, _ := bson.Marshal(out)
	return b
}

// Read runs on a client worker, independently of the ordered write worker.
// A dispatched read has exactly one destination, including server errors.
func (router *Router) Read(ctx context.Context, request Read) []byte {
	c := request.RoutedCommand
	if c.Name == "killCursors" {
		ctx, cancel := context.WithTimeout(ctx, router.targets[0].cfg.Timeout)
		defer cancel()
		doc := router.kill(ctx, c)
		if c.Op == protocol.OP_KILL_CURSORS {
			return nil
		}
		return c.ReadReply(doc, 0)
	}
	if request.slot >= uint64(len(router.slots)) || router.slots[request.slot] == nil {
		return c.ReadReply(readError(43, "cursor not found"), 0)
	}
	v := router.slots[request.slot]
	ctx, cancel := context.WithTimeout(ctx, v.cfg.Timeout)
	defer cancel()
	r := &v.reads
	var doc bson.Raw
	var offset int32
	var err error
	switch {
	case (v.halted() || r.client == nil) && c.Name == "getMore":
		doc = readError(43, "target cursor unavailable")
	case v.halted() || r.client == nil:
		doc = readError(6, "target unavailable")
	case c.Name == "find" || c.Name == "aggregate" || c.Name == "getMore":
		doc, offset, err = r.batch(ctx, c, request.slot)
	default:
		var result bsonv2.Raw
		result, err = r.client.Database(c.Database).RunCommand(ctx, bsonv2.Raw(c.BSON)).Raw()
		if len(result) != 0 {
			doc = readResult(bson.Raw(result))
			err = nil
		}
	}
	if err != nil {
		var server mongo.CommandError
		if errors.As(err, &server) && len(server.Raw) != 0 {
			doc = readResult(bson.Raw(server.Raw))
		} else {
			doc = readError(6, "target read failed")
		}
	}
	if n, ok := doc.Lookup("ok").AsInt64OK(); ok && n == 0 {
		r.failures.Add(1)
	}
	return c.ReadReply(doc, offset)
}

// The v2 driver owns the actual cursor, server affinity and implicit session.
// A random adapter ID separates target continuations from raw legacy IDs,
// including when the application checks out another socket or a scan expires.
func targetID(id int64) bool { return uint64(id)>>48 == 0xad70 }

type liveCursor struct {
	cursor                  *mongo.Cursor
	db, collection, session string
	offset                  int32
	updated                 time.Time
}

func (r *readRouter) take(id int64, c protocol.RoutedCommand) *liveCursor {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.cursors[id]
	if s == nil || s.session != c.Session || c.Op != protocol.OP_KILL_CURSORS && (s.db != c.Database || s.collection != c.Collection) {
		return nil
	}
	delete(r.cursors, id)
	return s
}

func (r *readRouter) put(id int64, s *liveCursor, slot uint64) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.cursors) >= 256 {
		return 0
	}
	if r.cursors == nil {
		r.cursors = make(map[int64]*liveCursor)
	}
	for id == 0 || r.cursors[id] != nil {
		var data [8]byte
		rand.Read(data[:])
		id = int64(binary.LittleEndian.Uint64(data[:])&0x000000ffffffffff | slot<<40 | 0xad70000000000000)
	}
	s.updated = time.Now()
	r.cursors[id] = s
	return id
}

func (r *readRouter) batch(ctx context.Context, c protocol.RoutedCommand, slot uint64) (bson.Raw, int32, error) {
	var s *liveCursor
	var id int64
	field := "firstBatch"
	if c.Name == "getMore" {
		field = "nextBatch"
		id, _ = c.BSON.Lookup("getMore").Int64OK()
		s = r.take(id, c)
		if s == nil {
			return readError(43, "cursor not found"), 0, nil
		}
		if n, ok := c.BSON.Lookup("batchSize").AsInt64OK(); ok && n > 0 && n <= 1<<31-1 {
			s.cursor.SetBatchSize(int32(n))
		}
	} else {
		cursor, err := r.client.Database(c.Database).RunCommandCursor(ctx, bsonv2.Raw(c.BSON))
		if err != nil {
			return nil, 0, err
		}
		s = &liveCursor{cursor: cursor, db: c.Database, collection: c.Collection, session: c.Session}
	}
	cur := s.cursor
	offset := s.offset
	docs := make([]bson.Raw, 0, min(cur.RemainingBatchLength(), 256))
	// Do not fetch the next batch while delivering this one, including
	// a deliberately empty first batch with batchSize:0.
	if cur.TryNext(ctx) {
		docs = append(docs, bson.Raw(cur.Current))
	}
	for cur.RemainingBatchLength() > 0 && cur.TryNext(ctx) {
		docs = append(docs, bson.Raw(cur.Current))
	}
	if err := cur.Err(); err != nil {
		_ = cur.Close(ctx)
		return nil, 0, err
	}
	s.offset += int32(len(docs))
	if ctx.Err() != nil {
		_ = cur.Close(ctx)
		return nil, 0, ctx.Err()
	}
	if cur.ID() == 0 {
		id = 0
		_ = cur.Close(ctx)
	} else if id = r.put(id, s, slot); id == 0 {
		_ = cur.Close(ctx)
		return readError(89, "target cursor capacity exceeded"), 0, nil
	}
	b, err := bson.Marshal(bson.M{"ok": 1, "cursor": bson.M{"id": id, "ns": s.db + "." + s.collection, field: docs}})
	return b, offset, err
}

func (r *Router) kill(ctx context.Context, c protocol.RoutedCommand) bson.Raw {
	killed, missing, alive := []int64{}, []int64{}, []int64{}
	for _, id := range c.KillIDs {
		var s *liveCursor
		if owner := r.cursorOwner(id); owner != nil {
			s = owner.reads.take(id, c)
		}
		if s == nil {
			missing = append(missing, id)
		} else if s.cursor.Close(ctx) != nil {
			alive = append(alive, id)
		} else {
			killed = append(killed, id)
		}
	}
	doc, _ := bson.Marshal(bson.M{"ok": 1, "cursorsKilled": killed, "cursorsNotFound": missing, "cursorsAlive": alive, "cursorsUnknown": []int64{}})
	return doc
}

func (r *readRouter) maintain(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
		case <-t.C:
		}
		var expired []*mongo.Cursor
		r.mu.Lock()
		for id, s := range r.cursors {
			if ctx.Err() != nil || time.Since(s.updated) > 5*time.Minute {
				expired = append(expired, s.cursor)
				delete(r.cursors, id)
			}
		}
		r.mu.Unlock()
		cleanup, cancel := context.WithTimeout(ctx, time.Second)
		for _, cur := range expired {
			_ = cur.Close(cleanup)
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
	}
}
