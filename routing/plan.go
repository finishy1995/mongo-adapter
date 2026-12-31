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
	Username    string `json:"-"`
	Password    string `json:"-"`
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

// CatchUp must honor ctx. Normally it runs after drain, within the pause.
// A forced cutover can have outstanding writes. A hook can still veto it.
type CatchUp func(ctx context.Context, from, to string) error

type Plan struct {
	Targets []*Target
	fixed   map[string]Route
	current atomic.Pointer[distribution]
	retired bool // protected by the shared admission lock
	*admission
}

// All configuration generations share one write gate, including safety
// observations, transactions and late completions from forced switches.
type admission struct {
	reloading atomic.Bool
	// Protect admission only. No database call or timer runs under this lock.
	mu                sync.Mutex
	inFlight, waiting int
	unconfirmed       uint64
	switchingTo       string
	drained, resume   chan struct{}
	safety            safetyScan
	txns              transactions
}

func New(targets []*Target, initial Selection) (*Plan, error) {
	p := &Plan{admission: &admission{}, Targets: targets, fixed: make(map[string]Route, len(targets))}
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

func (r Route) SameBackend(other Route) bool {
	return r.Name == other.Name && r.Mode == other.Mode && r.URI == other.URI &&
		r.Username == other.Username && r.Password == other.Password
}

func (p *Plan) Index(name string) int {
	for i, t := range p.Targets {
		if name == t.Name {
			return i
		}
	}
	return -1
}

// Only initial reads use this schedule. Ties follow current priority order.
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
		if base := p.fixed[r.Name]; !r.SameBackend(base) {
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
	return p.ReadForClient(true)
}

// A client authenticated locally after promotion has no raw login on the
// old writer. Choose its fallback and account for the read on one snapshot.
func (p *Plan) ReadForClient(allowForward bool) int {
	d := p.current.Load()
	i := d.slots[(d.next.Add(1)-1)%100]
	if i != d.writer && (p.Targets[i].Unavailable.Load() || !allowForward && p.fixed[p.Targets[i].Name].Mode == "forward") {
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
	if err := p.waitLocked(ctx); err != nil {
		return 0, err
	}
	return p.admitLocked(), nil
}

func (p *Plan) waitLocked(ctx context.Context) error {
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
			return ctx.Err()
		}
	}
	if p.retired {
		return ErrRetired
	}
	return ctx.Err()
}

func (p *Plan) admitLocked() int {
	p.inFlight++
	i := p.Writer()
	p.Targets[i].Commands.Add(1)
	return i
}

func (p *Plan) Done(confirmed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.doneLocked(confirmed)
}

func (p *Plan) doneLocked(confirmed bool) {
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
	ErrConflict     = errors.New("reload already running")
	ErrInvalid      = errors.New("invalid routing plan")
	ErrIdentity     = errors.New("target changes require a new backend plan")
	ErrRetired      = errors.New("select the current configuration before dispatch")
	ErrUnavailable  = errors.New("candidate did not report a writable primary")
	ErrDrainTimeout = &SafetyError{Check: "write_drain", remedy: "old writer did not drain within switch-delay"}
	ErrUnconfirmed  = &SafetyError{Check: "write_drain", remedy: "old writer outcome unknown during drain"}
	ErrCDC          = errors.New("CDC readiness check failed")
)

const probeTimeout = 3 * time.Second

func (p *Plan) probe(ctx context.Context, i int) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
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

// ForceReload bypasses the safety scan, including incomplete or uncertain
// writes, for one switch. It never bypasses validation or a CDC veto.
func (p *Plan) ForceReload(ctx context.Context, s Selection, hook CatchUp) error {
	return p.reload(ctx, s, hook, true)
}

func (p *Plan) reload(ctx context.Context, s Selection, hook CatchUp, force bool) error {
	next, err := p.distribute(s)
	if err != nil {
		return err
	}
	return p.activate(ctx, p, next, false, hook, force, nil)
}

// Replace publishes a prepared, private plan. The callback must only swap
// state, without blocking on network I/O. Waiting commands reselect before
// sending any bytes. The replacement shares the old admission lock.
func (p *Plan) Replace(ctx context.Context, prepared *Plan, deploymentChanged bool, hook CatchUp, force bool, publish func()) error {
	if prepared == nil || prepared == p || publish == nil {
		return ErrInvalid
	}
	prepared.admission = p.admission
	return p.activate(ctx, prepared, prepared.current.Load(), deploymentChanged, hook, force, publish)
}

func (p *Plan) activate(ctx context.Context, dest *Plan, next *distribution, deploymentChanged bool, hook CatchUp, force bool, publish func()) (err error) {
	if !p.reloading.CompareAndSwap(false, true) {
		return ErrConflict
	}
	defer p.reloading.Store(false)
	old := p.current.Load()
	next.generation = old.generation + 1
	commit := func() {
		dest.current.Store(next)
		if dest != p {
			p.retired = true
			publish()
		}
	}
	p.mu.Lock()
	if p.retired || ctx.Err() != nil {
		p.mu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrRetired
	}
	if !deploymentChanged && next.Writer == old.Writer {
		commit()
		p.mu.Unlock()
		return nil
	}
	if !force {
		if problem := p.safety.collectLocked(); problem != nil {
			p.mu.Unlock()
			return problem
		}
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
	switched := false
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
		} else if switched {
			dest.Targets[next.writer].Unavailable.Store(false)
			commit()
		}
		if p.resume != nil {
			close(p.resume)
			p.resume, p.drained, p.switchingTo = nil, nil, ""
		}
		p.mu.Unlock()
	}()
	if err = dest.probe(ctx, next.writer); err != nil {
		return err
	}
	err = p.pause(ctx, dest, old, next, hook, force)
	switched = err == nil
	return err
}

// pause closes admission. Its caller always publishes or rolls back and
// releases waiting sockets together under the admission lock.
func (p *Plan) pause(ctx context.Context, dest *Plan, old, next *distribution, hook CatchUp, force bool) error {
	delay := next.Delay
	// A zero-length pause has no room for I/O. If a hook is installed,
	// check it optimistically and verify that the writer stayed idle.
	var commands uint64
	if delay == 0 && hook != nil {
		p.mu.Lock()
		busy := p.inFlight != 0
		commands = p.Targets[old.writer].Commands.Load()
		p.mu.Unlock()
		if busy && !force {
			return ErrDrainTimeout
		}
		if hook(ctx, old.Writer, next.Writer) != nil {
			return ErrCDC
		}
	}
	p.mu.Lock()
	if !force {
		p.safety.collectLocked()
	}
	if ctx.Err() != nil {
		p.mu.Unlock()
		return ctx.Err()
	}
	if delay == 0 && !force && hook != nil && commands != p.Targets[old.writer].Commands.Load() {
		p.mu.Unlock()
		return ErrDrainTimeout
	}
	before := p.unconfirmed
	deadline := time.Now().Add(delay)
	drained := make(chan struct{})
	p.drained, p.resume, p.switchingTo = drained, make(chan struct{}), next.Writer
	interrupt := p.txns.interrupt()
	idle := p.inFlight == 0
	if idle {
		close(drained)
	}
	p.mu.Unlock()
	if interrupt != nil {
		interrupt()
	}
	if delay == 0 {
		if !idle && !force {
			return ErrDrainTimeout
		}
		return nil
	}

	window, stop := context.WithDeadline(ctx, deadline)
	defer stop()
	if !force {
		select {
		case <-window.Done():
			return ErrDrainTimeout
		case <-drained:
		}
		if !time.Now().Before(deadline) {
			return ErrDrainTimeout
		}
		p.mu.Lock()
		unknown := p.unconfirmed != before
		p.mu.Unlock()
		if unknown {
			return ErrUnconfirmed
		}
	}
	// Mandatory checks must fit into the same window. For a forced
	// switch they can run while old writes are still outstanding.
	if hook != nil && !withinWindow(window, func() error { return hook(window, old.Writer, next.Writer) }) {
		return ErrCDC
	}
	// For long pauses keep the final probe close to publication.
	if wait := time.Until(deadline) - probeTimeout; wait > 0 {
		select {
		case <-window.Done():
			return ErrUnavailable
		case <-time.After(wait):
		}
	}
	if !withinWindow(window, func() error { return dest.probe(window, next.writer) }) {
		return ErrUnavailable
	}
	<-window.Done() // publish at the deadline, unless the parent vetoed
	return nil
}

// A slow callback can finish after rollback without blocking the next writer.
func withinWindow(ctx context.Context, check func() error) bool {
	deadline, _ := ctx.Deadline()
	ok := make(chan bool, 1)
	go func() { ok <- ctx.Err() == nil && check() == nil && time.Now().Before(deadline) }()
	select {
	case <-ctx.Done():
		return false
	case passed := <-ok:
		return passed
	}
}
