package plugins

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/protocol"
)

func TestSelection(t *testing.T) {
	if m, err := New(""); m != nil || err != nil {
		t.Fatal("metrics should be off by default")
	}
	for _, name := range []string{"unknown", "status,", "tps,other"} {
		if _, err := New(name); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	for _, tt := range []struct {
		names       string
		count, find int64
	}{
		{"status", 1, 0},
		{"tps", 0, 1},
		{"status, tps,status", 1, 1},
	} {
		m, err := New(tt.names)
		if err != nil {
			t.Fatal(err)
		}
		m.Observe(protocol.RequestEvent{Command: "find", Success: true})
		w := m.takeWindow()
		if w.count != tt.count || w.find != tt.find {
			t.Errorf("%q: %+v", tt.names, w)
		}
	}
}

type recorder struct {
	log.Logger
	lines    []string
	reported chan struct{}
}

func (r *recorder) Infof(format string, args ...any) {
	r.lines = append(r.lines, fmt.Sprintf(format, args...))
	if r.reported != nil {
		r.reported <- struct{}{}
	}
}

func TestMetricsReport(t *testing.T) {
	r := &recorder{Logger: log.GetLogger()}
	log.SetLogger(r)
	t.Cleanup(func() { log.SetLogger(r.Logger) })
	m, _ := New("status,tps")
	m.takeWindow().report()
	if len(r.lines) > 0 {
		t.Fatal("idle window produced output")
	}
	for i, cmd := range []string{"find", "insert", "update", "delete", "ping", "insert"} {
		m.Observe(protocol.RequestEvent{Command: cmd, Success: i != 5, Duration: time.Duration(i) * time.Millisecond})
	}
	w := m.takeWindow()
	if w != (window{count: 6, success: 5, total: 15 * time.Millisecond, min: 0, max: 5 * time.Millisecond, find: 1, insert: 1, update: 1, delete: 1}) {
		t.Fatalf("unexpected metrics %+v", w)
	}
	w.report()
	if len(r.lines) != 2 || !strings.Contains(r.lines[0], "83.3%") || !strings.Contains(r.lines[0], "avg=2.5ms") || !strings.Contains(r.lines[1], "insert=1") {
		t.Errorf("unexpected report %q", r.lines)
	}
	if got := m.takeWindow(); got != (window{}) {
		t.Errorf("stale metrics %+v", got)
	}
}

func TestConcurrentObservation(t *testing.T) {
	m, _ := New("status,tps")
	var wg sync.WaitGroup
	const workers, n = 8, 500
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range n {
				m.Observe(protocol.RequestEvent{Command: "find", Success: true, Duration: time.Millisecond})
			}
		}()
	}
	var count, find int64
	for range n {
		w := m.takeWindow()
		count += w.count
		find += w.find
	}
	wg.Wait()
	w := m.takeWindow()
	if count+w.count != workers*n || find+w.find != workers*n {
		t.Fatal("lost or duplicated requests during reporting")
	}
}

func TestRunReportsAndStops(t *testing.T) {
	r := &recorder{Logger: log.GetLogger(), reported: make(chan struct{}, 1)}
	log.SetLogger(r)
	t.Cleanup(func() { log.SetLogger(r.Logger) })
	m, _ := New("status")
	m.Observe(protocol.RequestEvent{Command: "ping", Success: true})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		m.Run(ctx)
		close(done)
	}()
	select {
	case <-r.reported:
	case <-time.After(5 * time.Second):
		t.Error("no report after active interval")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("metrics ticker did not stop")
	}
}

func TestHTTPSnapshotWithoutLogPlugins(t *testing.T) {
	m := &Metrics{}
	m.Observe(protocol.RequestEvent{Command: "insert", Success: true, Duration: time.Millisecond})
	m.Observe(protocol.RequestEvent{Command: "find", Success: true, Duration: 2 * time.Millisecond})
	m.Observe(protocol.RequestEvent{Command: "update", Duration: 3 * time.Millisecond})
	if w := m.takeWindow(); w.count != 0 || w.find+w.insert+w.update+w.delete != 0 {
		t.Fatal("unexpected log reporting")
	}
	m.Observe(protocol.RequestEvent{Command: "delete", Success: true})
	want := Traffic{Requests: 4, Success: 3, Failed: 1, Insert: 1, Find: 1, Delete: 1, TPS: 2, AvgMS: 2, MaxMS: 3}
	if got := m.Snapshot(); got != want || m.Snapshot() != want {
		t.Fatal(got)
	}
	m.takeWindow()
	m.takeWindow()
	if got := m.Snapshot(); got.TPS != 0 || got.MaxMS != 0 || got.Requests != 4 {
		t.Fatal(got)
	}
}
