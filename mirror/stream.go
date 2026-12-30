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

// CanForward reports whether a frame has no journal, metrics or stop-fence
// work. Check the socket's request ID even for control commands.
func (s *Stream) CanForward(id uint32, request bool, name string) bool {
	if request && (s.v.halted() || name != "ping" && !protocol.IsHandshake(name)) {
		return false
	}
	return s.pending[int32(id)] == nil
}

// Request and Response return true when forwarding must wait for after.
func (s *Stream) Request(frame []byte, after func()) bool {
	name, _ := protocol.CommandName(frame)
	_, wait := s.Capture(frame, true, name, after)
	return wait
}

func (s *Stream) Response(frame []byte, after func()) bool {
	_, wait := s.Capture(frame, false, "", after)
	return wait
}

// Capture copies borrowed input into a single allocation shared with the
// journal. Pass the result of protocol.CommandName for requests. The caller
// may forward the returned wire bytes immediately unless wait is true.
func (s *Stream) Capture(frame []byte, request bool, name string, after func()) (wire []byte, wait bool) {
	e := newRecord(0, frame, !request, after)
	if request {
		return e.wire(), s.request(e, name)
	}
	return e.wire(), s.response(e)
}

func (s *Stream) request(e record, name string) bool {
	frame := e.wire()
	v := s.v
	if v.halted() {
		return v.waitForStop(e.after)
	}
	id := int32(binary.LittleEndian.Uint32(frame[4:]))
	if s.pending[id] != nil {
		v.trip(0, "duplicate_request_id")
		return v.waitForStop(e.after)
	}
	if name == "" {
		v.skipped.Add(1)
		switch int32(binary.LittleEndian.Uint32(frame[12:])) {
		case protocol.OP_KILL_CURSORS: // an abandoned scan expires without comparison
		default:
			v.trip(0, "unobservable_operation")
		}
		return v.waitForStop(e.after)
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
		return v.waitForStop(e.after)
	}
	if v.pending.Add(1) > int64(v.cfg.Capacity) {
		v.pending.Add(-1)
		v.lost("oplog_capacity")
		return v.waitForStop(e.after)
	}
	if !v.reserve(len(frame)) {
		v.pending.Add(-1)
		v.lost("oplog_bytes")
		return v.waitForStop(e.after)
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
	e.seq = op.seq
	v.records <- e
	v.admit.Unlock()
	return true
}

func (s *Stream) response(e record) bool {
	frame := e.wire()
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
		return s.v.waitForStop(e.after)
	}
	e.seq = op.seq
	if op.overlap {
		e.data[8] = 1
	}
	s.v.records <- e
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
			s.v.records <- newRecord(op.seq, nil, true, nil)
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
	// Share a durable commit with records already waiting behind the last
	// fsync. Never wait for a batch to fill or hold callbacks across commits.
	batch := make([]record, 0, 64)
	for first := range v.records {
		batch = append(batch[:0], first)
		size, wake := len(first.data), first.reply
		// This is the only consumer. Buffered records remain valid on close.
		for len(batch) < cap(batch) && size < 1<<20 && len(v.records) > 0 {
			e := <-v.records
			batch = append(batch, e)
			size += len(e.data)
			wake = wake || e.reply
		}
		if err := v.log.append(batch...); err != nil {
			v.trip(first.seq, "oplog_commit")
		} else if wake {
			v.wake()
		}
		for _, e := range batch {
			if e.after != nil && !v.waitForStop(e.after) {
				e.after()
			}
		}
		clear(batch)
	}
}

func (v *Verifier) wake() {
	select {
	case v.ready <- struct{}{}:
	default:
	}
}
