// Package plugins implements optional, per-server request metrics.
package plugins

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/protocol"
)

type Metrics struct {
	status, tps bool
	mu          sync.Mutex
	current     window
	last        window
	completed   Traffic
}

// Traffic keeps lifetime counters and latency/rate for the last complete second.
type Traffic struct {
	Requests int64   `json:"requests"`
	Success  int64   `json:"success"`
	Failed   int64   `json:"failed"`
	Find     int64   `json:"find"`
	Insert   int64   `json:"insert"`
	Update   int64   `json:"update"`
	Delete   int64   `json:"delete"`
	TPS      int64   `json:"tps"`
	AvgMS    float64 `json:"avg_ms"`
	MaxMS    float64 `json:"max_ms"`
}

// Configure swaps the optional log streams without resetting HTTP counts.
func (m *Metrics) Configure(next *Metrics) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status, m.tps = next != nil && next.status, next != nil && next.tps
}

// No request bodies or collection names are retained.
type window struct {
	count, success               int64
	total, min, max              time.Duration
	find, insert, update, delete int64
}

func New(names string) (*Metrics, error) {
	if names == "" {
		return nil, nil
	}
	m := &Metrics{}
	for _, name := range strings.Split(names, ",") {
		switch strings.TrimSpace(name) {
		case "status":
			m.status = true
		case "tps":
			m.tps = true
		default:
			return nil, fmt.Errorf("unknown plugin %q (expected status or tps)", name)
		}
	}
	return m, nil
}

func (m *Metrics) Observe(event protocol.RequestEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := &m.current
	w.count++
	w.total += event.Duration
	if w.count == 1 || event.Duration < w.min {
		w.min = event.Duration
	}
	w.max = max(w.max, event.Duration)
	if event.Success {
		w.success++
		switch event.Command {
		case "find":
			w.find++
		case "insert":
			w.insert++
		case "update":
			w.update++
		case "delete":
			w.delete++
		}
	}
}

func (t *Traffic) add(w window) {
	t.Requests += w.count
	t.Success += w.success
	t.Failed += w.count - w.success
	t.Find += w.find
	t.Insert += w.insert
	t.Update += w.update
	t.Delete += w.delete
}

// Snapshot does not reset the logging window. The zero-value Metrics collects
// traffic for HTTP without enabling either log stream.
func (m *Metrics) Snapshot() Traffic {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.completed
	t.add(m.current)
	w := m.last
	t.TPS = w.find + w.insert + w.update + w.delete
	if w.count > 0 {
		t.AvgMS = float64(w.total) / float64(w.count) / float64(time.Millisecond)
		t.MaxMS = float64(w.max) / float64(time.Millisecond)
	}
	return t
}

func (m *Metrics) takeWindow() window {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.current
	m.last = w
	m.completed.add(w)
	m.current = window{}
	if !m.status {
		w.count = 0
	}
	if !m.tps {
		w.find, w.insert, w.update, w.delete = 0, 0, 0, 0
	}
	return w
}

func (m *Metrics) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.takeWindow().report()
		}
	}
}

func (w window) report() {
	if w.count > 0 {
		log.Infof("[STATUS] requests=%d success=%d (%.1f%%) avg=%s min=%s max=%s",
			w.count, w.success, 100*float64(w.success)/float64(w.count), w.total/time.Duration(w.count), w.min, w.max)
	}
	if w.find+w.insert+w.update+w.delete > 0 {
		log.Infof("[TPS] find=%d insert=%d update=%d delete=%d", w.find, w.insert, w.update, w.delete)
	}
}
