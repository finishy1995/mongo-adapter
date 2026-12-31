package routing

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestSafetyScanCoalescesWithoutBlocking(t *testing.T) {
	p, next := two(t)
	next.Delay = 0
	// Suspend scanning, fill the notification channel, and hold the admission
	// mutex. Connection observations must still complete without waiting.
	p.mu.Lock()
	for range 4096 {
		closeSocket := p.ObserveSafety(RetryableWrites)
		closeSocket()
	}
	last := p.ObserveSafety(RetryableWrites)
	p.mu.Unlock()
	if err := p.Reload(t.Context(), next, nil); err != safetyChecks[RetryableWrites] {
		t.Fatal(err)
	}
	if st := p.Status(); !st.SafetyScan.Blocked || st.SafetyScan.Checks["retryable_writes"] != 1 || st.Writer != "a" {
		t.Fatal(st)
	}
	last()
	if err := p.Reload(t.Context(), next, nil); err != nil || p.Status().SafetyScan.Blocked {
		t.Fatal(err, p.Status())
	}
}

func TestSafetyScanCatchesShortConnections(t *testing.T) {
	for _, phase := range []string{"first probe", "hook", "last probe"} {
		t.Run(phase, func(t *testing.T) {
			p, next := two(t)
			probes := 0
			observe := func() {
				closeSocket := p.ObserveSafety(RetryableWrites)
				closeSocket()
			}
			p.Targets[1].Writable = func(context.Context) error {
				probes++
				if probes == 1 && phase == "first probe" || probes == 2 && phase == "last probe" {
					observe()
				}
				return nil
			}
			err := p.Reload(t.Context(), next, func(context.Context, string, string) error {
				if phase == "hook" {
					observe()
				}
				return nil
			})
			if err != safetyChecks[RetryableWrites] || p.Writer() != 0 || p.Status().SwitchingTo != "" {
				t.Fatal(err, p.Status())
			}
		})
	}
}

func TestForcedReloadHonorsCDCAndIgnoresUnconfirmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, next := two(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go p.RunSafetyScan(ctx)
		closeSocket := p.ObserveSafety(RetryableWrites)
		defer closeSocket()
		if _, err := p.Admit(ctx); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		if err := p.ForceReload(ctx, next, func(context.Context, string, string) error {
			return errors.New("CDC behind")
		}); err != ErrCDC || p.Writer() != 0 {
			t.Fatal(err)
		}
		go func() {
			done <- p.ForceReload(ctx, next, nil)
		}()
		synctest.Wait()
		more := p.ObserveSafety(RetryableWrites)
		defer more()
		synctest.Wait()
		if st := p.Status(); st.SwitchingTo != "b" || st.InFlight != 1 || !st.SafetyScan.Blocked {
			t.Fatal(st)
		}
		p.Done(false)
		synctest.Wait()
		time.Sleep(next.Delay - time.Millisecond)
		if len(done) != 0 {
			t.Fatal("force skipped delay")
		}
		time.Sleep(time.Millisecond)
		if err := <-done; err != nil || p.Writer() != 1 || p.Status().Unconfirmed != 1 {
			t.Fatal(err)
		}
		if err := p.Reload(ctx, next, nil); err != nil || !p.Status().SafetyScan.Blocked {
			t.Fatal("ordinary reload was vetoed or dropped observations", err)
		}
		next.Writer = "a"
		if err := p.Reload(ctx, next, nil); err != safetyChecks[RetryableWrites] {
			t.Fatal("override leaked to next switch", err)
		}
	})
}
