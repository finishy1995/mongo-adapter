package mirror

import (
	"bytes"
	"encoding/binary"
	"time"

	"finishy1995/mongo-adapter/protocol"
)

// Stream belongs to one pair of TCP connections on the same gnet loop. IDs
// are only unique on that connection. Budget both pending requests and queued
// replies, and never retain a slice from gnet after the callback returns.
type Stream struct {
	v       *Verifier
	hook    protocol.Hook
	pending map[int32]*operation
}

func (v *Verifier) NewStream(hook protocol.Hook) *Stream {
	return &Stream{v: v, hook: hook, pending: make(map[int32]*operation)}
}

func (s *Stream) Request(frame []byte) {
	id := int32(binary.LittleEndian.Uint32(frame[4:]))
	if prev := s.pending[id]; prev != nil {
		delete(s.pending, id)
		s.finish(prev)
		s.v.drop(prev)
	}
	name, ok := protocol.CommandName(frame)
	if !ok {
		s.v.skipped.Add(1)
		// Includes unacknowledged writes and compressed operations.
		s.v.gap.Store(true)
		s.v.invalidations.Add(1)
		return
	}
	read, supported := protocol.MirrorRead(name)
	if !supported {
		switch name {
		case "create", "createIndexes", "drop", "dropIndexes", "dropDatabase", "renameCollection", "collMod", "mapReduce", "mapreduce", "applyOps", "commitTransaction":
			s.v.gap.Store(true)
			s.v.invalidations.Add(1)
		}
		if !protocol.IsHandshake(name) && name != "ping" {
			s.v.skipped.Add(1)
		}
		return
	}
	v := s.v
	if v.pending.Add(1) > int64(v.cfg.Capacity) {
		v.pending.Add(-1)
		v.lost(name)
		return
	}
	if !v.reserve(len(frame)) {
		v.pending.Add(-1)
		v.lost(name)
		return
	}
	op := &operation{id: id, name: name, start: time.Now(), request: bytes.Clone(frame)}
	op.overlap = v.writes.Load() > 0
	if !read {
		v.writes.Add(1)
		v.sequence.Add(1)
	}
	op.sequence = v.sequence.Load()
	s.pending[id] = op
}

func (s *Stream) Response(frame []byte) {
	id := int32(binary.LittleEndian.Uint32(frame[8:]))
	op := s.pending[id]
	if op == nil {
		return
	}
	delete(s.pending, id)
	s.finish(op)
	op.ready = time.Now()
	op.generation = s.v.invalidations.Load()
	if s.hook != nil {
		protocol.ObserveReply(s.hook, op.name, op.ready.Sub(op.start), frame)
	}
	if !s.v.reserve(len(frame)) {
		s.v.drop(op)
		return
	}
	op.reply = bytes.Clone(frame)
	select {
	case s.v.queue <- op:
	default:
		s.v.drop(op)
	}
}

func (s *Stream) finish(op *operation) {
	op.overlap = op.overlap || op.sequence != s.v.sequence.Load()
	if read, _ := protocol.MirrorRead(op.name); !read {
		s.v.writes.Add(-1)
	}
}

func (s *Stream) Close() {
	for _, op := range s.pending {
		s.finish(op)
		s.v.drop(op)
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

func (v *Verifier) release(op *operation) {
	v.bytes.Add(-int64(len(op.request) + len(op.reply)))
	v.pending.Add(-1)
}

func (v *Verifier) lost(name string) {
	v.invalidations.Add(1)
	if read, _ := protocol.MirrorRead(name); !read || name == "aggregate" {
		v.gap.Store(true)
	}
	v.dropped.Add(1)
}

func (v *Verifier) drop(op *operation) {
	v.lost(op.name)
	v.release(op)
}
