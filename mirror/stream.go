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
	if request && name != "ping" && !protocol.IsHandshake(name) {
		if s.v.halted() {
			_, supported := protocol.MirrorRead(name)
			return !supported && s.pending[int32(id)] == nil
		}
		return false
	}
	return s.pending[int32(id)] == nil
}

// Forwarded runs after a direct socket write. Read responses never need
// an owned copy just to update metrics.
func (s *Stream) Forwarded(frame []byte, id uint32, request bool, name string) {
	if s.CanForward(id, request, name) {
		return
	}
	if !request {
		if op := s.pending[int32(id)]; op != nil && op.seq == 0 {
			s.endRead(op, frame)
			return
		}
	}
	s.Capture(frame, request, name, nil)
}

func (s *Stream) endRead(op *operation, frame []byte) {
	delete(s.pending, op.id)
	if s.hook != nil {
		protocol.ObserveReply(s.hook, op.name, time.Since(op.start), frame)
	}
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
	v.checker.submit(checkJob{frame: frame, command: name})
	if initialRead(name) {
		v.reads.legacy.Add(1)
	}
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
	if read && !v.cfg.CompareReads && !(name == "aggregate" && protocol.PotentialWritePipeline(frame)) {
		// Reserve no replay sequence, log space or response bytes. A hook
		// needs only a bounded socket-local request ID and timestamp.
		if s.hook != nil && len(s.pending) < 4096 {
			s.pending[id] = &operation{id: id, name: name, start: time.Now()}
		}
		return false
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
	if v.buffer.live != nil {
		op.request = frame
		v.buffer.live[op.seq] = op
	}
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
	if op.seq == 0 {
		s.endRead(op, frame)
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
	if read, _ := protocol.MirrorRead(op.name); !read {
		s.v.latency.observe(op.seq, e.data)
	}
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
		if op.seq == 0 {
			continue
		}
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
	live      map[uint64]*operation
	progress  progress
	replaying bool
	mu        sync.Mutex
	records   chan record // two slots per admitted operation
	timer     *time.Timer
	count     int
	bytes     int64
	done      bool
}

// The writer owns a detached progress snapshot. Frames may already have
// been committed by an earlier timer or may still be in the same batch.
type progress struct {
	first, last uint64
	size        int64
	changes     map[cursorKey]*scan
}

func (v *Verifier) retire(op *operation) {
	b := &v.buffer
	b.mu.Lock()
	p := &b.progress
	if p.first == 0 {
		p.first = op.seq
		if b.count == 0 {
			b.timer.Reset(v.cfg.FlushInterval)
		}
	}
	p.last = op.seq
	p.size += int64(len(op.request) + len(op.reply))
	if len(v.changes) > 0 {
		if p.changes == nil {
			p.changes = make(map[cursorKey]*scan)
		}
		for k, s := range v.changes {
			// Batches only append immutable documents. Freeze the slice
			// header and other mutable scan fields for this checkpoint.
			if s != nil {
				snapshot := *s
				s = &snapshot
			}
			p.changes[k] = s
		}
		clear(v.changes)
	}
	v.applied.Store(op.seq)
	if b.done || p.last-p.first+1 == uint64(v.cfg.FlushRecords) {
		b.timer.Reset(0)
	}
	b.mu.Unlock()
}

func (v *Verifier) finishReplay() {
	b := &v.buffer
	b.mu.Lock()
	b.replaying = false
	b.live = nil
	if b.done {
		b.timer.Reset(0)
	}
	b.mu.Unlock()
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
		if e.reply {
			if op := b.live[e.seq]; op != nil {
				op.reply = e.wire()
				op.ready = time.Unix(0, int64(binary.LittleEndian.Uint64(e.data)))
			}
			// Memory publication, not disk completion, releases replay.
			v.wake()
		}
		v.unflushed.Add(1)
		b.count++
		previous := b.bytes
		b.bytes += int64(len(e.data))
		if b.count == v.cfg.FlushRecords || previous < v.cfg.FlushBytes && b.bytes >= v.cfg.FlushBytes {
			b.timer.Reset(0)
		} else if b.count == 1 && b.progress.first == 0 {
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
		n, done, p := b.count, b.done && !b.replaying, b.progress
		b.progress = progress{}
		b.count, b.bytes = 0, 0
		b.mu.Unlock()

		for n > 0 || p.last != 0 {
			batch = batch[:0]
			var size int64
			for n > 0 && len(batch) < v.cfg.FlushRecords && size < v.cfg.FlushBytes {
				e := <-b.records
				n--
				batch = append(batch, e)
				size += int64(len(e.data))
			}
			// A checkpoint can include the last record in the detached
			// prefix. Only attach it to the final transaction.
			var completed progress
			if n == 0 {
				completed, p = p, progress{}
			}
			if err := v.log.commit(batch, completed); err != nil {
				seq := completed.first
				if len(batch) > 0 {
					seq = batch[0].seq
				}
				v.trip(seq, "oplog_commit")
			} else {
				v.unflushed.Add(-int64(len(batch)))
				if completed.last != 0 {
					v.checkpoint.Store(completed.last)
					v.bytes.Add(-completed.size)
					v.pending.Add(-int64(completed.last - completed.first + 1))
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
