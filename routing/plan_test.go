package routing

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func two(t *testing.T) (*Plan, Selection) {
	t.Helper()
	a, b := Route{Name: "a", Mode: "forward", Effective: 100}, Route{Name: "b", Mode: "parse"}
	p, err := New([]*Target{{Name: "a"}, {Name: "b", Writable: func(context.Context) error { return nil }}}, Selection{Writer: "a", Routes: []Route{a, b}})
	if err != nil {
		t.Fatal(err)
	}
	a.Effective, b.Effective = 0, 100
	return p, Selection{Writer: "b", Routes: []Route{b, a}, Delay: 100 * time.Millisecond}
}

func TestAdmissionAndRollback(t *testing.T) {
	for _, reason := range []string{"ok", "veto", "unknown", "offline", "cancel", "disconnected"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, next := two(t)
				if i, err := p.Admit(t.Context()); err != nil || i != 0 {
					t.Fatal(i, err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() {
					done <- p.Reload(ctx, next, func(context.Context, string, string) error {
						if reason == "veto" {
							return errors.New("behind")
						}
						if reason == "offline" {
							p.Targets[1].Writable = nil
						}
						return nil
					})
				}()
				synctest.Wait()
				if p.Writer() != 0 || p.Read() != 0 || p.Status().SwitchingTo != "b" {
					t.Fatal("early cutover")
				}
				if err := p.Reload(ctx, next, nil); err != ErrConflict {
					t.Fatal(err)
				}
				client, disconnect := context.WithCancel(t.Context())
				defer disconnect()
				got := make(chan int, 1)
				go func() {
					i, err := p.Admit(client)
					if err != nil {
						got <- -1
						return
					}
					got <- i
					p.Done(true)
				}()
				synctest.Wait()
				time.Sleep(60 * time.Millisecond)
				if s := p.Status(); s.Waiting != 1 || s.InFlight != 1 || len(got) != 0 {
					t.Fatal(s)
				}
				if reason == "disconnected" {
					disconnect()
				}
				if reason == "cancel" {
					cancel()
				}
				p.Done(reason != "unknown")
				synctest.Wait()
				if reason == "ok" || reason == "disconnected" {
					time.Sleep(39 * time.Millisecond)
					if p.Writer() != 0 || len(done) > 0 {
						t.Fatal("switch before the deadline")
					}
					time.Sleep(time.Millisecond)
				}
				err := <-done
				want := map[string]error{"veto": ErrCDC, "unknown": ErrUnconfirmed, "offline": ErrUnavailable, "cancel": context.Canceled}[reason]
				if err != want {
					t.Fatalf("reload: %v, want %v", err, want)
				}
				writer := 0
				if want == nil {
					writer = 1
				}
				if p.Writer() != writer || p.Read() != writer {
					t.Fatal("partial activation")
				}
				if reason == "disconnected" {
					writer = -1
				}
				if i := <-got; i != writer {
					t.Fatal("queued command", i)
				}
				synctest.Wait()
				if st := p.Status(); st.Waiting != 0 || st.InFlight != 0 || st.SwitchingTo != "" {
					t.Fatal(st)
				}
			})
		})
	}
}

func TestDrainDeadline(t *testing.T) {
	for _, force := range []bool{false, true} {
		for _, delay := range []time.Duration{0, 100 * time.Millisecond} {
			synctest.Test(t, func(t *testing.T) {
				p, next := two(t)
				next.Delay = delay
				if _, err := p.Admit(t.Context()); err != nil {
					t.Fatal(err)
				}
				reload := p.Reload
				if force {
					reload = p.ForceReload
				}
				done := make(chan error, 1)
				go func() { done <- reload(t.Context(), next, nil) }()
				synctest.Wait()
				queued := make(chan int, 1)
				go func() {
					i, err := p.Admit(t.Context())
					if err != nil {
						t.Error(err)
						return
					}
					queued <- i
					p.Done(true)
				}()
				if delay > 0 {
					time.Sleep(delay - time.Nanosecond)
					synctest.Wait()
					if st := p.Status(); st.Waiting != 1 || len(done) != 0 || len(queued) != 0 {
						t.Fatal(st)
					}
					time.Sleep(time.Nanosecond)
				}
				synctest.Wait()
				if len(done) != 1 || len(queued) != 1 {
					t.Fatal("write held past deadline", p.Status())
				}
				err, writer := <-done, <-queued
				if force && (err != nil || writer != 1) || !force && (err != ErrDrainTimeout || writer != 0) {
					t.Fatal(force, delay, err, writer)
				}
				if st := p.Status(); st.Generation != uint64(writer+1) || st.SwitchingTo != "" || st.InFlight != 1 || st.Waiting != 0 {
					t.Fatal(st)
				}
				p.Done(false) // a late reply must not change the decision
				if st := p.Status(); st.InFlight != 0 || st.Unconfirmed != 1 || p.Writer() != writer {
					t.Fatal(st)
				}
			})
		}
	}
}

func TestCheckCannotExtendPause(t *testing.T) {
	for _, slowProbe := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			p, next := two(t)
			release := make(chan struct{})
			defer close(release)
			probes := 0
			p.Targets[1].Writable = func(context.Context) error {
				probes++
				if probes == 2 && slowProbe {
					<-release
				}
				return nil
			}
			start := time.Now()
			err := p.ForceReload(t.Context(), next, func(context.Context, string, string) error {
				if !slowProbe {
					<-release
				}
				return nil
			})
			if slowProbe && err != ErrUnavailable || !slowProbe && err != ErrCDC || time.Since(start) != next.Delay || p.Status().SwitchingTo != "" || p.Writer() != 0 {
				t.Fatal(err, time.Since(start), p.Status())
			}
		})
	}
}

func TestReadOnlyReloadAndInvalidPlans(t *testing.T) {
	p, next := two(t)
	p.Targets[1].Writable = nil
	if err := p.Reload(t.Context(), next, nil); err != ErrUnavailable {
		t.Fatal(err)
	}
	next.Writer = "a"
	next.Delay = time.Hour
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := p.Reload(ctx, next, func(context.Context, string, string) error { return errors.New("unexpected hook") }); err != nil {
		t.Fatal(err)
	}
	if p.Writer() != 0 || p.Read() != 1 {
		t.Fatal("read schedule")
	}
	p.Targets[1].Unavailable.Store(true)
	if p.Read() != 0 || p.Targets[1].Fallbacks.Load() != 1 {
		t.Fatal("unhealthy read fallback")
	}
	for _, s := range []Selection{
		{Writer: "missing", Routes: next.Routes},
		{Writer: "a"},
		{Writer: "a", Routes: []Route{next.Routes[1], next.Routes[1]}},
		{Writer: "a", Routes: []Route{next.Routes[1], {Name: "b", Mode: "parse", Effective: 50}}},
	} {
		if err := p.Reload(ctx, s, nil); err != ErrInvalid {
			t.Fatal(err)
		}
	}
	if _, err := New([]*Target{{Name: "a"}, {Name: "a"}}, next); err == nil {
		t.Fatal("duplicate")
	}
	if _, err := New(nil, next); err == nil {
		t.Fatal("empty")
	}
	cancel()
	if err := p.Reload(ctx, next, nil); err == nil {
		t.Fatal("canceled")
	}
	if _, err := p.Admit(ctx); err == nil {
		t.Fatal("admitted canceled")
	}
}

func TestForwardPromotionProbesWriter(t *testing.T) {
	p, next := two(t)
	first := p.Status().Selection
	next.Delay = 0
	if err := p.Reload(t.Context(), next, nil); err != nil {
		t.Fatal(err)
	}
	if err := p.Reload(t.Context(), first, nil); err != ErrUnavailable {
		t.Fatal(err)
	}
	p.Targets[0].Writable = func(context.Context) error { return nil }
	if err := p.Reload(t.Context(), first, nil); err != nil {
		t.Fatal(err)
	}
	first.Routes[0].Mode = "parse"
	if err := p.Reload(t.Context(), first, nil); err != ErrIdentity {
		t.Fatal(err)
	}
	if st := p.Status(); st.Writer != "a" || st.Generation != 3 || st.SwitchingTo != "" {
		t.Fatal(st)
	}
}
