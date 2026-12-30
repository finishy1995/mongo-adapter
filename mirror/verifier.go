package mirror

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/bson"
)

const (
	DefaultFlushInterval = 10 * time.Millisecond
	DefaultFlushRecords  = 64
	DefaultFlushBytes    = 1 << 20
)

type Config struct {
	logLabel          string
	TargetReadPercent int
	CompareReads      bool
	Capacity          int
	MaxBytes          int64
	FlushInterval     time.Duration
	FlushRecords      int
	FlushBytes        int64
	Timeout           time.Duration
	Retries           int
	Lag               time.Duration
	OplogDir          string
	Primary           string
}

type stop struct {
	seq    uint64
	reason string

	mu      sync.Mutex
	marked  bool
	waiters []func()
}

type Verifier struct {
	applied                            atomic.Uint64
	latency                            writeLatency
	checker                            checker
	reads                              readRouter
	cfg                                Config
	execute                            executeFunc
	ping                               func(context.Context) error
	disconnect                         func(context.Context) error
	log                                *oplog
	buffer                             journalBuffer
	ready                              chan struct{}
	cancel                             context.CancelFunc
	workers                            sync.WaitGroup
	stopped                            atomic.Pointer[stop]
	scans, changes                     map[cursorKey]*scan
	restored                           uint64
	sequence, checkpoint               atomic.Uint64
	writes, writeEpoch                 atomic.Int64
	suspect, drift, repairs            atomic.Int64
	pending, bytes, lag                atomic.Int64
	unflushed                          atomic.Int64
	matched, recovered, different      atomic.Int64
	skipped, dropped, failed, retries  atomic.Int64
	rechecks, uncertain, circuitBreaks atomic.Int64
}

type operation struct {
	seq            uint64
	id             int32
	name           string
	start, ready   time.Time
	request, reply []byte
	epoch          int64
	overlap        bool
}

func openVerifier(cfg Config, target string) (*Verifier, error) {
	if cfg.FlushInterval == 0 {
		cfg.FlushInterval = DefaultFlushInterval
	}
	if cfg.FlushRecords == 0 {
		cfg.FlushRecords = DefaultFlushRecords
	}
	if cfg.FlushBytes == 0 {
		cfg.FlushBytes = DefaultFlushBytes
	}
	if cfg.TargetReadPercent < 0 || cfg.TargetReadPercent > 100 || cfg.CompareReads && cfg.TargetReadPercent != 0 ||
		cfg.Capacity < 1 || cfg.Capacity > 1000000 || cfg.MaxBytes < 1 || cfg.Timeout <= 0 || cfg.Lag < 0 || cfg.Retries < 0 ||
		cfg.FlushInterval < 0 || cfg.FlushRecords < 0 || cfg.FlushBytes < 0 {
		return nil, errors.New("invalid mirror limits")
	}
	l, err := openOplog(cfg.OplogDir, cfg.Primary, target)
	if err != nil {
		return nil, err
	}
	cfg.FlushRecords = min(cfg.FlushRecords, 2*cfg.Capacity)
	cfg.FlushBytes = min(cfg.FlushBytes, cfg.MaxBytes)
	v := &Verifier{cfg: cfg, log: l, scans: make(map[cursorKey]*scan), changes: make(map[cursorKey]*scan),
		ready: make(chan struct{}, 1)}
	v.buffer.records = make(chan record, 2*cfg.Capacity)
	v.buffer.live = make(map[uint64]*operation)
	v.buffer.timer = time.NewTimer(cfg.FlushInterval)
	v.buffer.timer.Stop()
	if err := l.restore(v); err != nil {
		_ = l.db.Close()
		return nil, err
	}
	v.checker.logLabel = cfg.logLabel
	if err := v.checker.open(l.db); err != nil {
		_ = l.db.Close()
		return nil, err
	}
	if !v.halted() {
		if err := l.beginCapture(v); err != nil {
			_ = l.db.Close()
			return nil, err
		}
	}
	return v, nil
}

func (v *Verifier) start(exec executeFunc, disconnect func(context.Context) error) {
	v.execute = exec
	v.disconnect = disconnect
	ctx, cancel := context.WithCancel(context.Background())
	v.cancel = cancel
	if v.halted() {
		v.persistStop()
		cancel()
	}
	v.buffer.replaying = true
	v.workers.Go(v.recordLoop)
	v.workers.Go(v.checker.run)
	if v.SplitReads() {
		v.workers.Go(func() { v.reads.maintain(ctx) })
	}
	v.workers.Go(func() {
		defer v.disconnectTarget()
		defer v.finishReplay()
		v.run(ctx)
	})
	v.workers.Go(func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				v.report()
			}
		}
	})
	v.wake()
}

func (v *Verifier) halted() bool { return v.stopped.Load() != nil }

// A stopped mirror is sticky across restarts. No timer may reopen it or skip
// a failed entry. The primary connection remains a transparent relay.
func (v *Verifier) trip(seq uint64, reason string) {
	if v.stopped.CompareAndSwap(nil, &stop{seq: seq, reason: reason}) {
		v.circuitBreaks.Add(1)
		v.cancel()
		// This must not wait for a target RPC to unwind, or perform a
		// synchronous disk transaction on the socket loop.
		v.workers.Go(v.persistStop)
	}
}

// Explicit durability observers can ask for notification of a persisted
// stop. The relay never registers one, including on a queue overflow.
func (v *Verifier) waitForStop(after func()) bool {
	s := v.stopped.Load()
	if s == nil || after == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.marked {
		return false
	}
	s.waiters = append(s.waiters, after)
	return true
}

func (v *Verifier) persistStop() {
	s := v.stopped.Load()
	if err := v.log.mark(stopKey, checked(append(idKey(s.seq), s.reason...))); err != nil {
		log.Errorf("[MIRROR]%s cannot persist stop marker, quarantine this oplog before restart", v.cfg.logLabel)
	}
	log.Errorf("[MIRROR]%s seq=%d checkpoint=%d pending=%d gap=true stop=%s action=external_resync_required mirror=disconnected", v.cfg.logLabel,
		s.seq, v.checkpoint.Load(), v.pending.Load(), s.reason)
	s.mu.Lock()
	waiters := s.waiters
	s.marked, s.waiters = true, nil
	s.mu.Unlock()
	for _, after := range waiters {
		after()
	}
}

func (v *Verifier) disconnectTarget() {
	if v.disconnect != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = v.disconnect(ctx)
	}
}

// FinishCapture signals the writer to flush immediately after ingress has
// stopped. Replay can keep running during a graceful shutdown.
func (v *Verifier) FinishCapture() {
	b := &v.buffer
	b.mu.Lock()
	if !b.done {
		b.done = true
		close(v.checker.queue)
		b.timer.Reset(0)
	}
	b.mu.Unlock()
}

// Close follows listener shutdown. Flush all accepted journal events. Pending
// replay work stays in the database and is not counted as dropped.
func (v *Verifier) Close() {
	v.FinishCapture()
	v.cancel()
	v.workers.Wait()
	v.report()
	v.closeLog()
}

func (v *Verifier) closeLog() {
	// Only a complete drain may clear the crash marker. Retain it on any
	// failure, including a failure to write the more specific stop reason.
	if !v.halted() && v.unflushed.Load() == 0 && v.checkpoint.Load() == v.applied.Load() {
		if err := v.log.endCapture(v.applied.Load()); err != nil {
			log.Errorf("[MIRROR]%s cannot mark clean shutdown, verification will stop on restart", v.cfg.logLabel)
		}
	}
	if err := v.log.db.Close(); err != nil {
		log.Errorf("[MIRROR]%s oplog close failed", v.cfg.logLabel)
	}
}

type Stats struct {
	SyncStats
	Reads         ReadStats     `json:"reads"`
	Compatibility CheckStats    `json:"compatibility"`
	Pending       int64         `json:"pending"`
	Unflushed     int64         `json:"unflushed"`
	Bytes         int64         `json:"bytes"`
	Lag           time.Duration `json:"-"`
	Sequence      uint64        `json:"seq"`
	Applied       uint64        `json:"applied"`
	Checkpoint    uint64        `json:"checkpoint"`
	Matched       int64         `json:"matched"`
	Recovered     int64         `json:"recovered"`
	Different     int64         `json:"different"`
	Suspect       int64         `json:"suspect"`
	Drift         int64         `json:"drift"`
	Repaired      int64         `json:"repaired"`
	Skipped       int64         `json:"skipped"`
	Dropped       int64         `json:"dropped"`
	Failed        int64         `json:"failed"`
	Uncertain     int64         `json:"uncertain"`
	Retries       int64         `json:"retries"`
	Rechecks      int64         `json:"rechecks"`
	CircuitBreaks int64         `json:"circuit_breaks"`
	Gap           bool          `json:"gap"`
	StopReason    string        `json:"stop"`
}

func (v *Verifier) Stats() Stats {
	s := Stats{
		SyncStats: v.latency.stats(),
		Reads:     v.readStats(), Compatibility: v.checker.stats(),
		Sequence: v.sequence.Load(), Applied: v.applied.Load(), Checkpoint: v.checkpoint.Load(),
		Pending: v.pending.Load(), Unflushed: v.unflushed.Load(), Bytes: v.bytes.Load(), Lag: time.Duration(v.lag.Load()),
		Matched: v.matched.Load(), Recovered: v.recovered.Load(), Different: v.different.Load(),
		Suspect: v.suspect.Load(), Drift: v.drift.Load(), Repaired: v.repairs.Load(), Skipped: v.skipped.Load(),
		Dropped: v.dropped.Load(), Failed: v.failed.Load(), Uncertain: v.uncertain.Load(),
		Retries: v.retries.Load(), Rechecks: v.rechecks.Load(), CircuitBreaks: v.circuitBreaks.Load(),
	}
	if stopped := v.stopped.Load(); stopped != nil {
		s.Gap = true
		s.StopReason = stopped.reason
	}
	return s
}

func (v *Verifier) report() {
	s := v.Stats()
	log.Infof("[SYNC]%s applied=%d sync_lag_ms=%.3f last_sync_ms=%.3f max_sync_ms=%.3f slow_writes=%d warning=%q", v.cfg.logLabel, s.Applied, s.SyncLagMS, s.LastSyncMS, s.MaxSyncMS, s.SlowWrites, s.SyncWarning)
	log.Infof("[READ]%s legacy=%d target=%d fallback=%d errors=%d checked=%d risks=%d dropped=%d unflushed=%d", v.cfg.logLabel, s.Reads.Legacy, s.Reads.Target, s.Reads.Fallback, s.Reads.Errors, s.Compatibility.Scanned, s.Compatibility.Hits, s.Compatibility.Dropped, s.Compatibility.Unflushed)
	log.Infof("[MIRROR]%s seq=%d checkpoint=%d pending=%d unflushed=%d bytes=%d lag=%s matched=%d recovered=%d different=%d repaired=%d suspect=%d drift=%d skipped=%d dropped=%d failed=%d uncertain=%d retries=%d rechecks=%d gap=%t stop=%s", v.cfg.logLabel,
		s.Sequence, s.Checkpoint, s.Pending, s.Unflushed, s.Bytes, s.Lag.Round(time.Millisecond), s.Matched, s.Recovered, s.Different, s.Repaired, s.Suspect, s.Drift,
		s.Skipped, s.Dropped, s.Failed, s.Uncertain, s.Retries, s.Rechecks, s.Gap, s.StopReason)
}

func (v *Verifier) run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			v.expireScans(false)
		case <-v.ready:
		}
		for ctx.Err() == nil {
			seq := v.applied.Load() + 1
			op, err := v.nextOperation(seq)
			if err != nil {
				v.trip(seq, "oplog_read")
				return
			}
			if op == nil {
				break
			}
			if !v.process(ctx, op) {
				return
			}
			v.latency.finish(op)
			v.retire(op)
		}
	}
}

// Only records from a previous clean shutdown require a database read.
// Live traffic and its completion use the same immutable frames as the
// independent log writer. A missing reply always blocks the next sequence.
func (v *Verifier) nextOperation(seq uint64) (*operation, error) {
	if seq <= v.restored {
		return v.log.next(seq, v.restored)
	}
	b := &v.buffer
	b.mu.Lock()
	defer b.mu.Unlock()
	op := b.live[seq]
	if op == nil || op.ready.IsZero() {
		return nil, nil
	}
	delete(b.live, seq)
	return op, nil
}

// Returning true permits a durable acknowledgement. A stopped or interrupted
// operation remains at the head of the log, together with all later requests.
func (v *Verifier) process(ctx context.Context, op *operation) bool {
	if len(op.reply) == 0 {
		v.skipped.Add(1)
		v.expireScans(true)
		return true
	}
	cmd, source, skip := protocol.DecodeMirror(op.request, op.reply)
	if skip != "" {
		read, _ := protocol.MirrorRead(op.name)
		v.skipped.Add(1)
		log.Debugf("[MIRROR]%s seq=%d request=%d command=%s skipped=%s", v.cfg.logLabel, op.seq, op.id, op.name, skip)
		if skip != "source_rejected" && (!read || skip == "write_pipeline" || op.name == "aggregate" && skip == "unsupported_request") {
			v.trip(op.seq, skip)
			return false
		}
		if op.name == "getMore" {
			v.expireScans(true)
		}
		return true
	}
	// A window upgraded from comparison mode may contain old reads.
	if cmd.Read && !v.cfg.CompareReads {
		v.expireScans(true)
		v.skipped.Add(1)
		return true
	}
	if !cmd.Read {
		if source.Lookup("writeConcernError").Type != 0 {
			v.trip(op.seq, "primary_write_concern")
			return false
		}
		collection, _ := cmd.BSON.Lookup(cmd.Name).StringValueOK()
		for key, scan := range v.scans {
			if key.db == cmd.Database && (key.collection == collection || scan.query.Name == "aggregate") {
				v.forget(key)
			}
		}
	}
	var ready bool
	cmd, source, ready = v.collect(op, cmd, source)
	if !ready {
		return true
	}
	lag := max(v.cfg.Lag, time.Since(op.ready))
	v.lag.Store(int64(lag))
	if !cmd.Read && !v.log.covers(op.seq) {
		v.trip(op.seq, "missing_dispatch_fence")
		return false
	}
	// The durable startup reservation covers this mutation and stays
	// armed through every retry and checkpoint until clean shutdown.
	for pass := 0; ; pass++ {
		target, uncertain, failed := v.attempt(ctx, cmd)
		if failed {
			return v.executionFailed(ctx, op, uncertain)
		}
		diff, comparable := compare(cmd, source, target)
		if !comparable {
			v.skipped.Add(1)
			if !cmd.Read {
				v.trip(op.seq, "unverified_write")
				return false
			}
			return true
		}
		if diff == "" {
			if pass == 0 {
				v.matched.Add(1)
			} else {
				v.recovered.Add(1)
			}
			return true
		}
		if cmd.Read && pass == 0 {
			v.rechecks.Add(1)
			if !wait(ctx, lag+time.Second) {
				return false
			}
			continue
		}

		code, _ := target.Lookup("code").AsInt64OK()
		log.Warnf("[MIRROR]%s seq=%d request=%d command=%s difference=%s target_code=%d rechecked=%t lag=%s overlap=%t", v.cfg.logLabel,
			op.seq, op.id, cmd.Name, diff, code, pass != 0, lag, op.overlap)
		if cmd.PointRead && (diff == "result_content" || diff == "result_count") {
			v.drift.Add(1)
			v.suspect.Add(1)
		} else if op.overlap {
			v.suspect.Add(1)
		} else {
			v.different.Add(1)
		}
		fixed, rule := repair(cmd, source, target, diff)
		if rule == "" {
			v.trip(op.seq, "unresolved_"+diff)
			return false
		}
		log.Warnf("[MIRROR]%s seq=%d command=%s rule=%s action=try_repair", v.cfg.logLabel, op.seq, cmd.Name, rule)
		check, uncertain, failed := v.attempt(ctx, fixed)
		if failed {
			return v.executionFailed(ctx, op, uncertain)
		}
		if d, ok := compare(cmd, source, check); !ok || d != "" {
			v.trip(op.seq, "repair_mismatch")
			return false
		}
		v.repairs.Add(1)
		log.Infof("[MIRROR]%s seq=%d command=%s rule=%s action=repaired", v.cfg.logLabel, op.seq, cmd.Name, rule)
		return true
	}
}

func (v *Verifier) executionFailed(ctx context.Context, op *operation, uncertain bool) bool {
	if uncertain {
		v.uncertain.Add(1)
		v.failed.Add(1)
		v.trip(op.seq, "unconfirmed_target_write")
	} else if ctx.Err() == nil {
		v.failed.Add(1)
		v.trip(op.seq, "retries_exhausted")
	}
	return false
}

func (v *Verifier) attempt(ctx context.Context, cmd protocol.MirrorCommand) (reply bson.Raw, uncertain, failed bool) {
	if len(cmd.Parts) > 1 {
		return v.writeBatch(ctx, cmd)
	}
	return v.attemptPart(ctx, cmd)
}

func (v *Verifier) attemptPart(ctx context.Context, cmd protocol.MirrorCommand) (reply bson.Raw, uncertain, failed bool) {
	for n := 0; ; n++ {
		if ctx.Err() != nil {
			return nil, false, true
		}
		callCtx, cancel := context.WithTimeout(ctx, v.cfg.Timeout)
		raw, started, err := v.execute(callCtx, cmd)
		cancel()
		if errors.Is(err, errLargeCursor) {
			return nil, false, false
		}
		if err == nil && len(raw) != 0 {
			return raw, false, false
		}
		// Once a write may have reached the server, a blind retry (e.g.
		// $inc) could apply it twice. Retry only pre-dispatch failures.
		if !cmd.Read && started {
			return nil, true, true
		}
		if n >= v.cfg.Retries {
			return nil, false, true
		}
		if !wait(ctx, time.Second<<min(n, 3)) {
			return nil, false, true
		}
		v.retries.Add(1)
	}
}

func wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}
