//go:build e2e && (darwin || linux)

package network

import (
	"errors"
	"net"
	"syscall"
	"testing"
	"time"
)

// Measure CPU time in the test process with one idle client. A timeout
// on the upstream socket also checks that no application probe was sent.
func TestRelayIdleCPU(t *testing.T) {
	cpuTime := func() int64 {
		var usage syscall.Rusage
		if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
			t.Fatal(err)
		}
		return usage.Utime.Nano() + usage.Stime.Nano()
	}
	for _, interval := range []time.Duration{0, 250 * time.Microsecond} {
		t.Run(interval.String(), func(t *testing.T) {
			ln := listenTest(t)
			r := startTestRelay(t, &Relay{Primary: ln.Addr().String(), IdleWake: interval}, startMockAdapter(t), t.TempDir())
			c, err := net.DialTimeout("tcp4", r.addr, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_ = ln.SetDeadline(time.Now().Add(3 * time.Second))
			up, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer up.Close()
			_ = up.SetReadDeadline(time.Now().Add(3 * time.Second))
			start, before := time.Now(), cpuTime()
			var timeout net.Error
			if n, err := up.Read(make([]byte, 1)); n != 0 || !errors.As(err, &timeout) || !timeout.Timeout() {
				t.Fatalf("unexpected traffic or disconnect: %d %v", n, err)
			}
			t.Logf("idleWake=%v CPU=%.2f%% of one core", interval, 100*float64(cpuTime()-before)/float64(time.Since(start)))
		})
	}
}
