package mirror

import (
	"encoding/binary"
	"sync"
	"time"

	"finishy1995/mongo-adapter/protocol"
)

const syncGoal = time.Second

// SyncStats measures acknowledged writes through successful replay, separately
// from the verifier's configurable read recheck delay and checkpoint I/O.
type SyncStats struct {
	SyncLagMS       float64 `json:"sync_lag_ms"`
	LastSyncMS      float64 `json:"last_sync_ms"`
	MaxSyncMS       float64 `json:"max_sync_ms"`
	SyncThresholdMS int64   `json:"sync_threshold_ms"`
	SlowWrites      uint64  `json:"slow_writes"`
	SyncWarning     string  `json:"sync_warning"`
}

type ack struct {
	seq uint64
	at  int64
}

type writeLatency struct {
	mu         sync.Mutex
	waiting    []ack
	last, peak time.Duration
	slow       uint64
}

// Record the existing journal timestamp before enqueue, including while
// the journal is blocked. Replay retires a contiguous prefix. Keeping a
// FIFO by reply arrival also handles out-of-order responses across sockets.
func (l *writeLatency) observe(seq uint64, data []byte) {
	if !protocol.AcceptedReply(data[replyMetadataSize:]) {
		return
	}
	at := int64(binary.LittleEndian.Uint64(data))
	l.mu.Lock()
	l.waiting = append(l.waiting, ack{seq, at})
	l.mu.Unlock()
}

func (l *writeLatency) finish(op *operation) {
	if read, _ := protocol.MirrorRead(op.name); read || !protocol.AcceptedReply(op.reply) {
		return
	}
	elapsed := max(time.Duration(0), time.Since(op.ready))
	l.mu.Lock()
	l.last = elapsed
	l.peak = max(l.peak, elapsed)
	if elapsed > syncGoal {
		l.slow++
	}
	for len(l.waiting) > 0 && l.waiting[0].seq <= op.seq {
		if len(l.waiting) == 1 {
			l.waiting = l.waiting[:0]
			break
		}
		l.waiting = l.waiting[1:]
	}
	l.mu.Unlock()
}

func (l *writeLatency) stats() SyncStats {
	l.mu.Lock()
	var age time.Duration
	if len(l.waiting) > 0 {
		age = max(time.Duration(0), time.Since(time.Unix(0, l.waiting[0].at)))
	}
	last, peak, slow := l.last, l.peak, l.slow
	l.mu.Unlock()
	s := SyncStats{SyncLagMS: float64(age) / float64(time.Millisecond), LastSyncMS: float64(last) / float64(time.Millisecond),
		MaxSyncMS: float64(peak) / float64(time.Millisecond), SlowWrites: slow, SyncThresholdMS: syncGoal.Milliseconds()}
	switch {
	case age > syncGoal:
		s.SyncWarning = "oldest acknowledged write has waited over 1s for target replay"
	case last > syncGoal:
		s.SyncWarning = "last completed target write took over 1s to sync"
	}
	return s
}
