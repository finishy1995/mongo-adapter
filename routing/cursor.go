package routing

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"sync"
	"time"

	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/bson"
)

// Cursor is the common subset of the two drivers' cursor APIs.
type Cursor interface {
	ID() int64
	Close(context.Context) error
	SetBatchSize(int32)
	RemainingBatchLength() int
	TryNext(context.Context) bool
	Document() bson.Raw
	Err() error
}

type Cursors struct {
	mu      sync.Mutex
	cursors map[int64]*liveCursor
}

func ReadError(code int32, message string) bson.Raw {
	b, _ := bson.Marshal(bson.M{"ok": 0, "code": code, "errmsg": message})
	return b
}

// Project out target clock and topology metadata. Never let a client send
// a target cluster time or recovery token back to the legacy server.
func ReadResult(raw bson.Raw) bson.Raw {
	fields, err := raw.Elements()
	if err != nil || raw.Lookup("ok").Type == 0 {
		return ReadError(6, "invalid target read response")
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

// The driver owns the actual cursor, server affinity and implicit session.
// A random adapter ID separates target continuations from raw legacy IDs,
// including when the application checks out another socket or a scan expires.
func TargetID(id int64) bool { return uint64(id)>>48 == 0xad70 }

type liveCursor struct {
	cursor                  Cursor
	db, collection, session string
	offset                  int32
	updated                 time.Time
}

func (r *Cursors) Has(id int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cursors[id] != nil
}

func (r *Cursors) take(id int64, c protocol.RoutedCommand) *liveCursor {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.cursors[id]
	if s == nil || s.session != c.Session || c.Op != protocol.OP_KILL_CURSORS && (s.db != c.Database || s.collection != c.Collection) {
		return nil
	}
	delete(r.cursors, id)
	return s
}

func (r *Cursors) put(id int64, s *liveCursor, slot uint64) int64 {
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

func (r *Cursors) Batch(ctx context.Context, c protocol.RoutedCommand, slot uint64, open func() (Cursor, error)) (bson.Raw, int32, error) {
	var s *liveCursor
	var id int64
	field := "firstBatch"
	if c.Name == "getMore" {
		field = "nextBatch"
		id, _ = c.BSON.Lookup("getMore").Int64OK()
		s = r.take(id, c)
		if s == nil {
			return ReadError(43, "cursor not found"), 0, nil
		}
		if n, ok := c.BSON.Lookup("batchSize").AsInt64OK(); ok && n > 0 && n <= 1<<31-1 {
			s.cursor.SetBatchSize(int32(n))
		}
	} else {
		cursor, err := open()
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
		docs = append(docs, cur.Document())
	}
	for cur.RemainingBatchLength() > 0 && cur.TryNext(ctx) {
		docs = append(docs, cur.Document())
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
		return ReadError(89, "target cursor capacity exceeded"), 0, nil
	}
	b, err := bson.Marshal(bson.M{"ok": 1, "cursor": bson.M{"id": id, "ns": s.db + "." + s.collection, field: docs}})
	return b, offset, err
}

func Kill(ctx context.Context, c protocol.RoutedCommand, ownerOf func(int64) *Cursors) bson.Raw {
	killed, missing, alive := []int64{}, []int64{}, []int64{}
	for _, id := range c.KillIDs {
		var s *liveCursor
		if owner := ownerOf(id); owner != nil {
			s = owner.take(id, c)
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

func (r *Cursors) Maintain(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
		case <-t.C:
		}
		var expired []Cursor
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
