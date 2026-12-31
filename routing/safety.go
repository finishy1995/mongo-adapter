package routing

import (
	"context"
	"sync/atomic"
)

// A check has a stable API name, an operator-facing remedy and a counter
// of active observations. Register additional checks in safetyChecks.
type SafetyCheck uint8

const RetryableWrites SafetyCheck = iota

type SafetyError struct {
	Check  string
	remedy string
}

func (e *SafetyError) Error() string {
	return "safety scan blocked writer change (" + e.Check + "), " + e.remedy
}

var safetyChecks = [...]*SafetyError{
	RetryableWrites: {Check: "retryable_writes", remedy: "set retryWrites=false on all application clients and retire old connection pools before reloading"},
}

type SafetyStatus struct {
	Blocked bool              `json:"blocked"`
	Checks  map[string]uint64 `json:"checks"`
}

type safetyScan struct {
	wake   chan struct{}
	checks [len(safetyChecks)]activity
	cancel context.CancelCauseFunc // protected by Plan.mu, nil for forced reloads
}

type activity struct {
	opened, closed atomic.Uint64
	seen, active   uint64 // background scan and reload, protected by Plan.mu
}

func (s *safetyScan) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// ObserveSafety records a connection's first observation of a particular
// risk. The socket worker calls the returned function once on close. Neither
// waits for a lock, queue space or the scanner. Wake-ups can coalesce without
// losing any events. No BSON, credentials or session IDs are retained.
func (p *Plan) ObserveSafety(check SafetyCheck) func() {
	s := &p.safety
	c := &s.checks[check]
	c.opened.Add(1)
	s.notify()
	return func() {
		c.closed.Add(1)
		s.notify()
	}
}

func (p *admission) RunSafetyScan(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.safety.wake:
			p.mu.Lock()
			p.safety.collectLocked()
			p.mu.Unlock()
		}
	}
}

// Reload folds pending observations itself at preflight and publication.
// Read closes first so we cannot subtract a concurrent observation before
// counting it. Any new risk during a switch vetoes it even after a close.
func (s *safetyScan) collectLocked() *SafetyError {
	var blocked *SafetyError
	for i, rule := range safetyChecks {
		c := &s.checks[i]
		closed := c.closed.Load()
		opened := c.opened.Load()
		if opened != c.seen && s.cancel != nil {
			s.cancel(rule)
		}
		c.seen, c.active = opened, opened-closed
		if c.active != 0 && blocked == nil {
			blocked = rule
		}
	}
	return blocked
}

func (s *safetyScan) statusLocked() SafetyStatus {
	st := SafetyStatus{Checks: make(map[string]uint64, len(s.checks))}
	for i, rule := range safetyChecks {
		n := s.checks[i].active
		st.Checks[rule.Check] = n
		st.Blocked = st.Blocked || n != 0
	}
	return st
}
