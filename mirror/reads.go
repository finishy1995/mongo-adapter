package mirror

import (
	"context"
	"encoding/binary"
	"errors"
	"sync/atomic"

	"finishy1995/mongo-adapter/protocol"
	"finishy1995/mongo-adapter/routing"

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
	routing.Cursors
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
		if !routing.TargetID(id) {
			return empty, false
		}
		slot = uint64(id) >> 40 & 0xff
	case "killCursors":
		if !c.SplitKills(frame, routing.TargetID) {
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

// Read runs on a client worker, independently of the ordered write worker.
// A dispatched read has exactly one destination, including server errors.
func (router *Router) Read(ctx context.Context, request Read) []byte {
	c := request.RoutedCommand
	if c.Name == "killCursors" {
		ctx, cancel := context.WithTimeout(ctx, router.targets[0].cfg.Timeout)
		defer cancel()
		doc := routing.Kill(ctx, c, func(id int64) *routing.Cursors {
			if v := router.cursorOwner(id); v != nil {
				return &v.reads.Cursors
			}
			return nil
		})
		if c.Op == protocol.OP_KILL_CURSORS {
			return nil
		}
		return c.ReadReply(doc, 0)
	}
	if request.slot >= uint64(len(router.slots)) || router.slots[request.slot] == nil {
		return c.ReadReply(routing.ReadError(43, "cursor not found"), 0)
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
		doc = routing.ReadError(43, "target cursor unavailable")
	case v.halted() || r.client == nil:
		doc = routing.ReadError(6, "target unavailable")
	case c.Name == "find" || c.Name == "aggregate" || c.Name == "getMore":
		doc, offset, err = r.Batch(ctx, c, request.slot, func() (routing.Cursor, error) {
			cur, err := r.client.Database(c.Database).RunCommandCursor(ctx, bsonv2.Raw(c.BSON))
			return v2Cursor{cur}, err
		})
	default:
		var result bsonv2.Raw
		result, err = r.client.Database(c.Database).RunCommand(ctx, bsonv2.Raw(c.BSON)).Raw()
		if len(result) != 0 {
			doc = routing.ReadResult(bson.Raw(result))
			err = nil
		}
	}
	if err != nil {
		var server mongo.CommandError
		if errors.As(err, &server) && len(server.Raw) != 0 {
			doc = routing.ReadResult(bson.Raw(server.Raw))
		} else {
			doc = routing.ReadError(6, "target read failed")
		}
	}
	if n, ok := doc.Lookup("ok").AsInt64OK(); ok && n == 0 {
		r.failures.Add(1)
	}
	return c.ReadReply(doc, offset)
}

type v2Cursor struct{ *mongo.Cursor }

func (c v2Cursor) Document() bson.Raw { return bson.Raw(c.Current) }
