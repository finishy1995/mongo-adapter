package mirror

import (
	"bytes"
	"errors"
	"time"

	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/bson"
)

const maxResultSize = 32 << 20

var errLargeCursor = errors.New("verification cursor exceeds result limit")

type cursorKey struct {
	db, collection string
	id             int64
}

type scan struct {
	query      protocol.MirrorCommand
	docs       []bson.Raw
	bytes      int
	updated    time.Time
	generation int64
	overlap    bool
}

func cursorReply(docs []bson.Raw) (bson.Raw, error) {
	return bson.Marshal(bson.M{"ok": 1, "cursor": bson.M{"id": int64(0), "firstBatch": docs}})
}

func (v *Verifier) forget(key cursorKey) {
	if s := v.scans[key]; s != nil {
		v.bytes.Add(-int64(s.bytes))
		delete(v.scans, key)
		v.skipped.Add(1)
	}
}

func (v *Verifier) expireScans(all bool) {
	for key, s := range v.scans {
		if all || time.Since(s.updated) > 5*time.Minute {
			v.forget(key)
		}
	}
}

// The client can use a different pool connection for each getMore. Join by
// source namespace and cursor ID, never by socket or target cursor ID. Replay
// only once the whole source result is available, without stalling the FIFO
// while waiting for the client. Never compare a truncated or stale prefix.
func (v *Verifier) collect(op *operation, cmd protocol.MirrorCommand, source bson.Raw) (protocol.MirrorCommand, bson.Raw, bool) {
	key := cursorKey{db: cmd.Database}
	key.collection, _ = cmd.BSON.Lookup(cmd.Name).StringValueOK()
	switch cmd.Name {
	case "killCursors":
		ids, _ := cmd.BSON.Lookup("cursors").ArrayOK()
		values, _ := ids.Values()
		for _, id := range values {
			key.id, _ = id.AsInt64OK()
			v.forget(key)
		}
		return cmd, nil, false
	case "find", "aggregate", "getMore":
	default:
		return cmd, source, true
	}
	s := &scan{query: cmd, docs: make([]bson.Raw, 0), generation: op.generation}
	field := "firstBatch"
	if cmd.Name == "getMore" {
		key.id, _ = cmd.BSON.Lookup("getMore").AsInt64OK()
		key.collection, _ = cmd.BSON.Lookup("collection").StringValueOK()
		s = v.scans[key]
		if s == nil {
			v.skipped.Add(1)
			return cmd, nil, false
		}
		delete(v.scans, key)
		v.bytes.Add(-int64(s.bytes))
		if s.generation != op.generation || time.Since(s.updated) > 5*time.Minute {
			v.skipped.Add(1)
			return cmd, nil, false
		}
		op.overlap = op.overlap || s.overlap
		field = "nextBatch"
		if source.Lookup("cursor", field).Type == 0 {
			field = "firstBatch" // legacy OP_REPLY
		}
	}
	id, valid := source.Lookup("cursor", "id").AsInt64OK()
	batch, ok := source.Lookup("cursor", field).ArrayOK()
	if !valid || !ok {
		v.skipped.Add(1)
		return cmd, nil, false
	}
	if id == 0 && cmd.Name != "getMore" {
		return cmd, source, true
	}
	entries, err := batch.Values()
	if err != nil || len(batch)+s.bytes+len(entries)*24 > maxResultSize {
		v.skipped.Add(1)
		return cmd, nil, false
	}
	if s.bytes == 0 {
		s.bytes = len(s.query.BSON)
	}
	for _, entry := range entries {
		doc, ok := entry.DocumentOK()
		if !ok {
			v.skipped.Add(1)
			return cmd, nil, false
		}
		s.docs = append(s.docs, bytes.Clone(doc))
		s.bytes += len(doc) + 24
	}
	if id == 0 {
		full, err := cursorReply(s.docs)
		if err != nil {
			v.skipped.Add(1)
			return cmd, nil, false
		}
		return s.query, full, true
	}
	key.id = id
	v.forget(key)
	if len(v.scans) >= min(256, v.cfg.Capacity) || !v.reserve(s.bytes) {
		v.skipped.Add(1)
		return cmd, nil, false
	}
	s.updated = time.Now()
	s.overlap = op.overlap
	v.scans[key] = s
	return cmd, nil, false
}
