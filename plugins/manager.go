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
}

// Keep only the current interval. No request bodies or collection names are retained.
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
	if m.status {
		w.count++
		if event.Success {
			w.success++
		}
		w.total += event.Duration
		if w.count == 1 || event.Duration < w.min {
			w.min = event.Duration
		}
		if event.Duration > w.max {
			w.max = event.Duration
		}
	}
	if m.tps && event.Success {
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

func (m *Metrics) takeWindow() window {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.current
	m.current = window{}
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
