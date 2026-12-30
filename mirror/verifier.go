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

type Config struct {
	Capacity int
	MaxBytes int64
	Timeout  time.Duration
	Retries  int
	Lag      time.Duration // optional floor for the measured queue delay
}

type Verifier struct {
	cfg                           Config
	execute                       executeFunc
	disconnect                    func(context.Context) error
	queue                         chan *operation
	cancel                        context.CancelFunc
	workers                       sync.WaitGroup
	scans                         map[cursorKey]*scan // consumer only
	writes, sequence              atomic.Int64
	suspect, drift, invalidations atomic.Int64

	pending, bytes, lag                atomic.Int64
	matched, recovered, different      atomic.Int64
	skipped, dropped, failed, retries  atomic.Int64
	rechecks, uncertain, circuitBreaks atomic.Int64
	gap                                atomic.Bool
}

type operation struct {
	id                   int32
	name                 string
	start, ready         time.Time
	request, reply       []byte
	sequence, generation int64
	overlap              bool
}

func newVerifier(cfg Config, exec executeFunc) *Verifier {
	ctx, cancel := context.WithCancel(context.Background())
	v := &Verifier{
		cfg: cfg, execute: exec, cancel: cancel, scans: make(map[cursorKey]*scan),
		queue: make(chan *operation, cfg.Capacity),
	}
	v.workers.Go(func() { v.run(ctx) })
	v.workers.Go(func() {
		// Keep reporting backlog even when a retry or consistency wait is long.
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
	return v
}

// Close is called after the listener and its streams have stopped. Cancel a
// pending timer or driver call immediately, and count abandoned work as lost.
func (v *Verifier) Close() {
	v.cancel()
	v.workers.Wait()
	for len(v.queue) > 0 {
		v.drop(<-v.queue)
	}
	v.report()
	if v.disconnect != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = v.disconnect(ctx)
	}
}

// Stats exposes counts only. Each completed operation has one final outcome.
// Drift is a subset of Suspect, and Uncertain is a subset of Failed.
type Stats struct {
	Pending, Bytes                                                        int64
	Lag                                                                   time.Duration
	Matched, Recovered, Different, Suspect, Drift                         int64
	Skipped, Dropped, Failed, Uncertain, Retries, Rechecks, CircuitBreaks int64
	Gap                                                                   bool
}

func (v *Verifier) Stats() Stats {
	return Stats{
		Pending: v.pending.Load(), Bytes: v.bytes.Load(), Lag: time.Duration(v.lag.Load()),
		Matched: v.matched.Load(), Recovered: v.recovered.Load(), Different: v.different.Load(),
		Suspect: v.suspect.Load(), Drift: v.drift.Load(), Skipped: v.skipped.Load(),
		Dropped: v.dropped.Load(), Failed: v.failed.Load(), Uncertain: v.uncertain.Load(),
		Retries: v.retries.Load(), Rechecks: v.rechecks.Load(), CircuitBreaks: v.circuitBreaks.Load(), Gap: v.gap.Load(),
	}
}

func (v *Verifier) report() {
	s := v.Stats()
	log.Infof("[MIRROR] pending=%d bytes=%d lag=%s matched=%d recovered=%d different=%d suspect=%d drift=%d skipped=%d dropped=%d failed=%d uncertain=%d retries=%d rechecks=%d circuit_breaks=%d gap=%t",
		s.Pending, s.Bytes, s.Lag.Round(time.Millisecond), s.Matched, s.Recovered, s.Different, s.Suspect, s.Drift,
		s.Skipped, s.Dropped, s.Failed, s.Uncertain, s.Retries, s.Rechecks, s.CircuitBreaks, s.Gap)
}

// A single consumer is intentional. It is the ordering barrier for BOTH a
// transport retry and the final consistency check, across all client sockets.
func (v *Verifier) run(ctx context.Context) {
	defer v.expireScans(true)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			v.expireScans(false)
		case op := <-v.queue:
			offline := v.process(ctx, op)
			v.release(op)
			if offline && ctx.Err() == nil {
				// Half-open with the next queued operation after a cooldown.
				v.circuitBreaks.Add(1)
				wait(ctx, 5*time.Second)
			}
		}
	}
}

func (v *Verifier) process(ctx context.Context, op *operation) bool {
	cmd, source, skip := protocol.DecodeMirror(op.request, op.reply)
	if skip != "" {
		if read, _ := protocol.MirrorRead(op.name); (!read && skip != "source_rejected") || skip == "write_pipeline" {
			v.gap.Store(true)
		}
		if op.name == "getMore" || !cmd.Read || skip == "write_pipeline" {
			v.expireScans(true)
		}
		v.skipped.Add(1)
		log.Debugf("[MIRROR] request=%d command=%s skipped=%s", op.id, op.name, skip)
		return false
	}
	if !cmd.Read {
		if source.Lookup("writeConcernError").Type != 0 {
			v.gap.Store(true)
		}
		// A source cursor spanning a write can represent several snapshots.
		// Avoid attributing that to a version difference.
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
		return false
	}
	lag := max(v.cfg.Lag, time.Since(op.ready))
	v.lag.Store(int64(lag))
	for pass := 0; pass < 2; pass++ {
		target, uncertain, failed := v.attempt(ctx, cmd)
		if failed {
			if !cmd.Read {
				v.gap.Store(true)
			}
			if uncertain {
				v.uncertain.Add(1)
			}
			v.failed.Add(1)
			log.Warnf("[MIRROR] request=%d command=%s failed=true uncertain=%t recheck=%t", op.id, cmd.Name, uncertain, pass != 0)
			return true
		}
		diff, comparable := compare(cmd, source, target)
		switch {
		case !comparable:
			if !cmd.Read {
				v.gap.Store(true)
			}
			v.skipped.Add(1)
			log.Debugf("[MIRROR] request=%d command=%s skipped=%s", op.id, cmd.Name, diff)
		case diff == "":
			if pass == 0 {
				v.matched.Add(1)
			} else {
				v.recovered.Add(1)
			}
		case cmd.Read && pass == 0:
			// Pin the original primary reply and the original lag. The
			// primary may continue changing while newer mirror ops queue.
			v.rechecks.Add(1)
			if !wait(ctx, lag+time.Second) {
				v.failed.Add(1)
				return false
			}
			continue
		default:
			suspect := v.gap.Load() || op.overlap
			if cmd.PointRead && (diff == "result_content" || diff == "result_count") {
				v.drift.Add(1)
				suspect = true
				v.gap.Store(true)
			}
			if !cmd.Read {
				v.gap.Store(true)
			}
			if suspect {
				v.suspect.Add(1)
			} else {
				v.different.Add(1)
			}
			code, _ := target.Lookup("code").AsInt64OK()
			log.Warnf("[MIRROR] request=%d command=%s difference=%s target_code=%d rechecked=%t lag=%s suspect=%t overlap=%t gap=%t",
				op.id, cmd.Name, diff, code, pass != 0, lag, suspect, op.overlap, v.gap.Load())
		}
		return false
	}
	return false
}

func (v *Verifier) attempt(ctx context.Context, cmd protocol.MirrorCommand) (reply bson.Raw, uncertain, failed bool) {
	if len(cmd.Parts) > 1 {
		return v.writeBatch(ctx, cmd)
	}
	for n := 0; ; n++ {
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
		if n >= v.cfg.Retries || !wait(ctx, time.Second<<min(n, 3)) {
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
