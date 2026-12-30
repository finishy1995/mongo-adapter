package mirror

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"finishy1995/mongo-adapter/protocol"
)

// Router shares a single read schedule across client sockets. Each verifier
// owns a separate replay queue, checkpoint, checker, cursor pool and stop flag.
type Router struct {
	targets []*Verifier
	slots   [100]*Verifier // nil slots belong to the primary
	next    atomic.Uint64
	split   bool
}

type Destination struct {
	URI         string
	ReadPercent int
}

// Keep the old single-mirror identity and root oplog.db. For fan-out, bind
// each journal to the full set and assign its path by sorted URI, independent
// of priorities, file order and read shares. Never skip an old root fence.
func journalConfigs(cfg Config, destinations []Destination) ([]Config, error) {
	uris := make([]string, len(destinations))
	for i, d := range destinations {
		uris[i] = d.URI
	}
	if len(uris) > 1 {
		slices.Sort(uris)
		cfg.Primary += fmt.Sprintf("\x00group:%x", sha256.Sum256([]byte(strings.Join(uris, "\x00"))))
	}
	configs := make([]Config, len(uris))
	existing := 0
	for i, d := range destinations {
		c := cfg
		c.TargetReadPercent = d.ReadPercent
		if len(uris) > 1 {
			c.logLabel = fmt.Sprintf(" target_index=%d", i+1)
		}
		if j, _ := slices.BinarySearch(uris, d.URI); j > 0 {
			c.OplogDir = filepath.Join(cfg.OplogDir, fmt.Sprintf("mirror-%d", j+1))
		}
		if _, err := os.Lstat(filepath.Join(c.OplogDir, "oplog.db")); err == nil {
			existing++
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		configs[i] = c
	}
	if existing != 0 && existing != len(uris) {
		return nil, errors.New("incomplete mirror journal set, check the mounted volume")
	}
	return configs, nil
}

func ConnectTargets(cfg Config, destinations []Destination) (*Router, error) {
	configs, err := journalConfigs(cfg, destinations)
	if err != nil {
		return nil, err
	}
	var targets []*Verifier
	abort := func() {
		for _, v := range targets {
			v.disconnectTarget()
			v.closeLog()
		}
	}
	for i, d := range destinations {
		v, err := prepareTarget(d.URI, configs[i])
		if err != nil {
			abort()
			return nil, fmt.Errorf("sync target %d: %w", i+1, err)
		}
		targets = append(targets, v)
	}
	r, err := NewRouter(targets...)
	if err != nil {
		abort()
		return nil, err
	}
	for _, v := range targets {
		v.start(v.execute, v.disconnect)
	}
	return r, nil
}

func (r *Router) Targets() []*Verifier {
	if r == nil {
		return nil
	}
	return r.targets
}

// Drain active mirrors concurrently within one shutdown budget. A stopped
// verifier can have permanent pending records and must not delay its peers.
func (r *Router) Close(budget time.Duration) {
	for _, v := range r.Targets() {
		v.FinishCapture()
	}
	deadline := time.Now().Add(budget)
	for _, v := range r.Targets() {
		for !v.halted() && v.pending.Load() > 0 && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		v.Close()
	}
}

func NewRouter(targets ...*Verifier) (*Router, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	r := &Router{targets: targets}
	total := 0
	var readers []*Verifier
	for _, v := range targets {
		if v.cfg.TargetReadPercent > 0 {
			total += v.cfg.TargetReadPercent
			readers = append(readers, v)
		}
	}
	if total > 100 {
		return nil, errors.New("mirror read percentages exceed 100")
	}
	if total == 0 {
		return r, nil
	}
	r.split = true
	// Keep the original primary/target cadence. Within the target slots
	// use smooth weighted round robin, breaking ties in priority order.
	credit := make([]int, len(readers))
	for i := range r.slots {
		if (i+1)*total/100 == i*total/100 {
			continue
		}
		best := 0
		for j, v := range readers {
			credit[j] += v.cfg.TargetReadPercent
			if credit[j] > credit[best] {
				best = j
			}
		}
		credit[best] -= total
		r.slots[i] = readers[best]
	}
	return r, nil
}

func (r *Router) SplitReads() bool { return r != nil && r.split }

func (r *Router) ObserveHello(frame []byte) {
	for _, v := range r.targets {
		v.ObserveHello(frame)
	}
}

// Streams belongs to one socket. Only one observer reports the client event,
// even though every verifier independently captures the same primary command.
type Streams struct {
	targets []*Stream
	hook    protocol.Hook
	pending map[uint32]observed
}

type observed struct {
	name  string
	start time.Time
}

func (r *Router) NewStreams(hook protocol.Hook) Streams {
	streams := Streams{hook: hook}
	for _, v := range r.Targets() {
		streams.targets = append(streams.targets, v.NewStream(nil))
	}
	if hook != nil {
		streams.pending = make(map[uint32]observed)
	}
	return streams
}

func (streams Streams) Close() {
	for _, s := range streams.targets {
		s.Close()
	}
	clear(streams.pending)
}

// Keep observations independent of mirror health. The same bounded metadata
// works when forwarding alone and when every mirror has stopped.
func (streams Streams) observe(frame []byte, id uint32, request bool, name string) {
	if streams.hook == nil {
		return
	}
	if request {
		if _, known := protocol.MirrorRead(name); known && len(streams.pending) < 4096 {
			streams.pending[id] = observed{name, time.Now()}
		}
	} else if op, ok := streams.pending[id]; ok {
		delete(streams.pending, id)
		protocol.ObserveReply(streams.hook, op.name, time.Since(op.start), frame)
	}
}

func (streams Streams) Forwarded(frame []byte, id uint32, request bool, name string) {
	streams.observe(frame, id, request, name)
	for _, s := range streams.targets {
		s.Forwarded(frame, id, request, name)
	}
}

// Queue owns the frame until the primary socket is ready. Share the first
// journal's copy if there is one, even if that mirror has already stopped.
func (streams Streams) Queue(frame []byte, id uint32, name string) []byte {
	streams.observe(frame, id, true, name)
	if len(streams.targets) == 0 {
		return bytes.Clone(frame)
	}
	wire, _ := streams.targets[0].Capture(frame, true, name, nil)
	for _, s := range streams.targets[1:] {
		s.Forwarded(frame, id, true, name)
	}
	return wire
}
