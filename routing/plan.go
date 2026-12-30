// Package routing selects a single writer and distributes independent reads.
// CDC and its checkpoints belong to the external replication tool.
package routing

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

type Route struct {
	Name        string `json:"name"`
	URI         string `json:"-"`
	Mode        string `json:"mode"`
	Priority    int    `json:"priority"`
	ReadPercent int    `json:"read_percent"`
	Effective   int    `json:"effective_read_percent"`
}

type Target struct {
	Name                       string
	Writable                   func(context.Context) error
	Unavailable                atomic.Bool
	Reads, Commands, Fallbacks atomic.Uint64
}

type Selection struct {
	Writer string        `json:"writer"`
	Routes []Route       `json:"-"`
	Delay  time.Duration `json:"-"`
}

type Status struct {
	Selection
	Generation  uint64       `json:"generation"`
	DelayMS     int64        `json:"switch_delay_ms"`
	InFlight    int          `json:"in_flight"`
	Waiting     int          `json:"waiting"`
	Unconfirmed uint64       `json:"unconfirmed"`
	SafetyScan  SafetyStatus `json:"safety_scan"`
	SwitchingTo string       `json:"switching_to,omitempty"`
}

type distribution struct {
	Selection
	generation uint64
	writer     int
	slots      [100]int
	next       atomic.Uint64
}

// CatchUp runs with write admission closed, after the old writer drained and
// the configured delay elapsed. Returning an error vetoes publication. A CDC
// integration must honor ctx and check the source watermark after drain.
type CatchUp func(ctx context.Context, from, to string) error

type Plan struct {
	Targets   []*Target
	fixed     map[string]Route
	current   atomic.Pointer[distribution]
	reloading atomic.Bool
	// Protect admission only. No database call or timer runs under this lock.
	mu                sync.Mutex
	inFlight, waiting int
	unconfirmed       uint64
	switchingTo       string
	drained, resume   chan struct{}
	safety            safetyScan
}

func New(targets []*Target, initial Selection) (*Plan, error) {
	p := &Plan{Targets: targets, fixed: make(map[string]Route, len(targets))}
	p.safety.wake = make(chan struct{}, 1)
	if len(targets) == 0 || len(targets) > 256 {
		return nil, ErrInvalid
	}
	for i, t := range targets {
		if t == nil || t.Name == "" || p.Index(t.Name) != i {
			return nil, ErrInvalid
		}
	}
	for _, r := range initial.Routes {
		p.fixed[r.Name] = r
	}
	d, err := p.distribute(initial)
	if err != nil {
		return nil, err
	}
	d.generation = 1
	p.current.Store(d)
	return p, nil
}

func (p *Plan) Index(name string) int {
	for i, t := range p.Targets {
		if name == t.Name {
			return i
		}
	}
	return -1
}

// The stable slot owner for cursors is the startup target index. Only new
// initial reads use the schedule, with ties broken in current priority order.
func (p *Plan) distribute(s Selection) (*distribution, error) {
	s.Routes = slices.Clone(s.Routes)
	d := &distribution{Selection: s, writer: p.Index(s.Writer)}
	if d.writer < 0 || s.Delay < 0 || len(s.Routes) != len(p.Targets) {
		return nil, ErrInvalid
	}
	ids := make([]int, len(s.Routes))
	seen := make([]bool, len(ids))
	total := 0
	for j, r := range s.Routes {
		i := p.Index(r.Name)
		if i < 0 || seen[i] || r.Effective < 0 || r.Effective > 100 {
			return nil, ErrInvalid
		}
		if base := p.fixed[r.Name]; r.URI != base.URI || r.Mode != base.Mode {
			return nil, ErrIdentity
		}
		ids[j], seen[i] = i, true
		total += r.Effective
	}
	if total != 100 {
		return nil, ErrInvalid
	}
	credit := make([]int, len(ids))
	for slot := range d.slots {
		best := 0
		for i, t := range s.Routes {
			credit[i] += t.Effective
			if credit[i] > credit[best] {
				best = i
			}
		}
		d.slots[slot] = ids[best]
		credit[best] -= 100
	}
	return d, nil
}

func (p *Plan) Read() int {
	d := p.current.Load()
	i := d.slots[(d.next.Add(1)-1)%100]
	if i != d.writer && p.Targets[i].Unavailable.Load() {
		p.Targets[i].Fallbacks.Add(1)
		i = d.writer
	}
	p.Targets[i].Reads.Add(1)
	return i
}

func (p *Plan) Writer() int { return p.current.Load().writer }

// Admit pins one request until its upstream outcome is known. A paused socket
// retains its current frame in its own worker without occupying a driver
// connection. Never wait on the socket event loop, or reuse an earlier route.
func (p *Plan) Admit(ctx context.Context) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.resume != nil {
		resume := p.resume
		p.waiting++
		p.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-resume:
		}
		p.mu.Lock()
		p.waiting--
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	p.inFlight++
	i := p.Writer()
	p.Targets[i].Commands.Add(1)
	return i, nil
}

func (p *Plan) Done(confirmed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inFlight--
	if !confirmed {
		p.unconfirmed++
	}
	if p.inFlight == 0 && p.drained != nil {
		close(p.drained)
	}
}

func (p *Plan) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	d := p.current.Load()
	s := d.Selection
	s.Routes = slices.Clone(s.Routes)
	return Status{
		Selection: s, Generation: d.generation, DelayMS: d.Delay.Milliseconds(),
		InFlight: p.inFlight, Waiting: p.waiting, Unconfirmed: p.unconfirmed,
		SafetyScan: p.safety.statusLocked(), SwitchingTo: p.switchingTo,
	}
}

var (
	ErrConflict    = errors.New("reload already running")
	ErrInvalid     = errors.New("invalid routing plan")
	ErrIdentity    = errors.New("changes to target URI or mode require a restart")
	ErrForward     = errors.New("a forward target cannot be promoted")
	ErrUnavailable = errors.New("candidate did not report a writable primary")
	ErrUnconfirmed = errors.New("old writer outcome unknown during drain")
	ErrCDC         = errors.New("CDC readiness check failed")
)

func (p *Plan) probe(ctx context.Context, i int) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	t := p.Targets[i]
	if t.Writable == nil || t.Writable(ctx) != nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	return nil
}

func (p *Plan) Reload(ctx context.Context, s Selection, hook CatchUp) error {
	return p.reload(ctx, s, hook, false)
}

// ForceReload bypasses only the safety scan for this request.
// It never bypasses target validation, write draining or a CDC veto.
func (p *Plan) ForceReload(ctx context.Context, s Selection, hook CatchUp) error {
	return p.reload(ctx, s, hook, true)
}

func (p *Plan) reload(ctx context.Context, s Selection, hook CatchUp, force bool) (err error) {
	if !p.reloading.CompareAndSwap(false, true) {
		return ErrConflict
	}
	defer p.reloading.Store(false)
	next, err := p.distribute(s)
	if err != nil {
		return err
	}
	old := p.current.Load()
	next.generation = old.generation + 1
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if next.writer != old.writer && p.fixed[next.Writer].Mode == "forward" {
		return ErrForward
	}

	p.mu.Lock()
	if !force {
		if problem := p.safety.collectLocked(); problem != nil {
			p.mu.Unlock()
			return problem
		}
	}
	if next.writer == old.writer {
		p.current.Store(next)
		p.mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancelCause(ctx)
	if !force {
		p.safety.cancel = cancel
	}
	p.mu.Unlock()
	defer cancel(nil)
	// A new risk observed during either probe, drain, delay or the CDC
	// check vetoes this reload even if the client disconnects immediately.
	// Decide and release the waiters under the same lock as observation.
	publish := false
	defer func() {
		p.mu.Lock()
		if !force {
			p.safety.collectLocked()
			p.safety.cancel = nil
		}
		if problem, ok := context.Cause(ctx).(*SafetyError); ok {
			err = problem
		} else if ctx.Err() != nil {
			err = ctx.Err()
		} else if publish {
			p.Targets[next.writer].Unavailable.Store(false)
			p.current.Store(next)
		}
		if p.resume != nil {
			close(p.resume)
			p.resume, p.drained, p.switchingTo = nil, nil, ""
		}
		p.mu.Unlock()
	}()
	if err = p.probe(ctx, next.writer); err != nil {
		return err
	}
	p.mu.Lock()
	if !force {
		p.safety.collectLocked()
	}
	if ctx.Err() != nil {
		p.mu.Unlock()
		return ctx.Err()
	}
	before := p.unconfirmed
	drained := make(chan struct{})
	p.drained, p.resume, p.switchingTo = drained, make(chan struct{}), next.Writer
	if p.inFlight == 0 {
		close(drained)
	}
	p.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-drained:
	}
	if p.Status().Unconfirmed != before {
		return ErrUnconfirmed
	}
	timer := time.NewTimer(s.Delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	if hook != nil && hook(ctx, old.Writer, next.Writer) != nil {
		return ErrCDC
	}
	if err = p.probe(ctx, next.writer); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	publish = true
	return nil
}
