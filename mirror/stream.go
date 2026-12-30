package mirror

import (
	"encoding/binary"
	"time"

	"finishy1995/mongo-adapter/protocol"
)

// Stream is confined to the socket pair's gnet loop. Only framing metadata
// survives here. The log writer owns the captured frame until its commit.
type Stream struct {
	v       *Verifier
	hook    protocol.Hook
	pending map[int32]*operation
}

func (v *Verifier) NewStream(hook protocol.Hook) *Stream {
	return &Stream{v: v, hook: hook, pending: make(map[int32]*operation)}
}

// Request and Response return true when the relay must defer forwarding until
// after fires. The caller owns immutable frames until then. The writer never
// touches gnet buffers, and the event loop never performs disk I/O.
func (s *Stream) Request(frame []byte, after func()) bool {
	v := s.v
	if v.halted() {
		return v.waitForStop(after)
	}
	id := int32(binary.LittleEndian.Uint32(frame[4:]))
	if s.pending[id] != nil {
		v.trip(0, "duplicate_request_id")
		return v.waitForStop(after)
	}
	name, ok := protocol.CommandName(frame)
	if !ok {
		v.skipped.Add(1)
		switch int32(binary.LittleEndian.Uint32(frame[12:])) {
		case protocol.OP_KILL_CURSORS: // an abandoned scan expires without comparison
		default:
			v.trip(0, "unobservable_operation")
		}
		return v.waitForStop(after)
	}
	read, supported := protocol.MirrorRead(name)
	if !supported {
		switch name {
		case "create", "createIndexes", "drop", "dropIndexes", "dropDatabase", "renameCollection", "collMod", "mapReduce", "mapreduce", "applyOps", "commitTransaction", "bulkWrite":
			v.trip(0, "unsupported_mutation")
		}
		if !protocol.IsHandshake(name) && name != "ping" {
			v.skipped.Add(1)
		}
		return v.waitForStop(after)
	}
	if v.pending.Add(1) > int64(v.cfg.Capacity) {
		v.pending.Add(-1)
		v.lost("oplog_capacity")
		return v.waitForStop(after)
	}
	if !v.reserve(len(frame)) {
		v.pending.Add(-1)
		v.lost("oplog_bytes")
		return v.waitForStop(after)
	}
	op := &operation{id: id, name: name, start: time.Now()}
	op.overlap = v.writes.Load() > 0
	if !read {
		v.writes.Add(1)
		v.writeEpoch.Add(1)
	}
	op.epoch = v.writeEpoch.Load()
	s.pending[id] = op
	// Serialize ID assignment and submission, even for callers on different
	// loops. No transaction, socket operation or callback runs under this lock.
	v.admit.Lock()
	op.seq = v.sequence.Add(1)
	v.records <- record{seq: op.seq, frame: frame, after: after}
	v.admit.Unlock()
	return true
}

func (s *Stream) Response(frame []byte, after func()) bool {
	id := int32(binary.LittleEndian.Uint32(frame[8:]))
	op := s.pending[id]
	if op == nil {
		return false
	}
	delete(s.pending, id)
	s.finish(op)
	if s.hook != nil {
		protocol.ObserveReply(s.hook, op.name, time.Since(op.start), frame)
	}
	if !s.v.reserve(len(frame)) {
		s.v.lost("oplog_bytes")
		return s.v.waitForStop(after)
	}
	s.v.records <- record{seq: op.seq, frame: frame, reply: true, ready: time.Now(), overlap: op.overlap, after: after}
	return true
}

func (s *Stream) finish(op *operation) {
	op.overlap = op.overlap || op.epoch != s.v.writeEpoch.Load()
	if read, _ := protocol.MirrorRead(op.name); !read {
		s.v.writes.Add(-1)
	}
}

func (s *Stream) Close() {
	for _, op := range s.pending {
		s.finish(op)
		if s.v.halted() {
			continue
		}
		if read, _ := protocol.MirrorRead(op.name); !read || op.name == "aggregate" {
			s.v.trip(op.seq, "unconfirmed_primary_write")
		} else {
			// Complete the ordering slot without manufacturing a query result.
			s.v.records <- record{seq: op.seq, reply: true, ready: time.Now()}
		}
	}
	clear(s.pending)
}

func (v *Verifier) reserve(n int) bool {
	if v.bytes.Add(int64(n)) > v.cfg.MaxBytes {
		v.bytes.Add(-int64(n))
		return false
	}
	return true
}

func (v *Verifier) lost(reason string) {
	v.dropped.Add(1)
	v.trip(0, reason)
}

// A notification is only a wakeup. The durable log is the sole replay queue.
// Two slots per admitted operation cover one intent and one completion.
func (v *Verifier) recordLoop() {
	for e := range v.records {
		if err := v.log.append(e); err != nil {
			v.trip(e.seq, "oplog_commit")
		} else if e.reply {
			v.wake()
		}
		if e.after != nil && !v.waitForStop(e.after) {
			e.after()
		}
	}
}

func (v *Verifier) wake() {
	select {
	case v.ready <- struct{}{}:
	default:
	}
}
