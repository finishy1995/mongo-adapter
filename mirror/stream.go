package mirror

import (
	"encoding/binary"
	"sync"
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

// CanForward reports whether the relay can skip capture entirely.
func (s *Stream) CanForward(id uint32, request bool, name string) bool {
	if request && !s.v.halted() && name != "ping" && !protocol.IsHandshake(name) {
		return false
	}
	return s.pending[int32(id)] == nil
}

// Request and Response return true if a supplied journal observer will run.
// Callers may release their input immediately, including before a commit.
func (s *Stream) Request(frame []byte, after func()) bool {
	name, _ := protocol.CommandName(frame)
	_, notify := s.Capture(frame, true, name, after)
	return notify
}

func (s *Stream) Response(frame []byte, after func()) bool {
	_, notify := s.Capture(frame, false, "", after)
	return notify
}

// Capture copies borrowed input into a single allocation shared with the
// journal. Pass the result of protocol.CommandName for requests. The returned
// bytes can always be forwarded immediately. Pass nil on the socket loop.
func (s *Stream) Capture(frame []byte, request bool, name string, after func()) (wire []byte, notify bool) {
	e := newRecord(0, frame, !request, after)
	if request {
		return e.wire(), s.request(e, name) && after != nil
	}
	return e.wire(), s.response(e) && after != nil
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
	v.buffer.mu.Lock()
	op.seq = v.sequence.Add(1)
	e.seq = op.seq
	queued := v.enqueueLocked(e)
	v.buffer.mu.Unlock()
	return queued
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
	return s.v.enqueue(e)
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
			s.v.enqueue(newRecord(op.seq, nil, true, nil))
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

// The writer sleeps through individual arrivals. The first record arms a
// one-shot timer. Reaching either threshold advances it to now. The writer
// takes the count under the lock and drains exactly that FIFO prefix outside
// the lock, including when a new batch arrives during a slow disk write.
type journalBuffer struct {
	mu      sync.Mutex
	records chan record // two slots per admitted operation
	timer   *time.Timer
	count   int
	bytes   int64
	done    bool
}

func (v *Verifier) enqueue(e record) bool {
	v.buffer.mu.Lock()
	defer v.buffer.mu.Unlock()
	return v.enqueueLocked(e)
}

func (v *Verifier) enqueueLocked(e record) bool {
	b := &v.buffer
	select {
	case b.records <- e:
		v.unflushed.Add(1)
		b.count++
		previous := b.bytes
		b.bytes += int64(len(e.data))
		if b.count == v.cfg.FlushRecords || previous < v.cfg.FlushBytes && b.bytes >= v.cfg.FlushBytes {
			b.timer.Reset(0)
		} else if b.count == 1 {
			b.timer.Reset(v.cfg.FlushInterval)
		}
		return true
	default:
		// Never stall ingress, even if the admission invariant breaks.
		v.lost("oplog_queue")
		return v.waitForStop(e.after)
	}
}

func (v *Verifier) recordLoop() {
	b := &v.buffer
	defer b.timer.Stop()
	batch := make([]record, 0, min(v.cfg.FlushRecords, DefaultFlushRecords))
	for range b.timer.C {
		b.mu.Lock()
		// A producer may have advanced the timer again after it fired
		// but before this snapshot. That trigger belongs to this prefix.
		b.timer.Stop()
		n, done := b.count, b.done
		b.count, b.bytes = 0, 0
		b.mu.Unlock()

		for n > 0 {
			batch = batch[:0]
			var size int64
			var wake bool
			for n > 0 && len(batch) < v.cfg.FlushRecords && size < v.cfg.FlushBytes {
				e := <-b.records
				n--
				batch = append(batch, e)
				size += int64(len(e.data))
				wake = wake || e.reply
			}
			if err := v.log.append(batch...); err != nil {
				v.trip(batch[0].seq, "oplog_commit")
			} else {
				v.unflushed.Add(-int64(len(batch)))
				if wake {
					v.wake()
				}
			}
			for _, e := range batch {
				if e.after != nil && !v.waitForStop(e.after) {
					e.after()
				}
			}
			clear(batch)
		}
		if done {
			return
		}
	}
}

func (v *Verifier) wake() {
	select {
	case v.ready <- struct{}{}:
	default:
	}
}
