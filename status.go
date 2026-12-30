package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/mirror"
	"finishy1995/mongo-adapter/network"
	"finishy1995/mongo-adapter/plugins"
	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type statusAPI struct {
	started   time.Time
	metrics   *plugins.Metrics
	targets   []targetConfig
	mirrors   []mirrorMonitor
	capacity  int
	maxBytes  int64
	primaryOK atomic.Bool
	stopping  <-chan struct{}
}

type mirrorMonitor struct {
	ok       atomic.Bool
	stats    func() mirror.Stats
	findings func() []mirror.Finding
}

type targetStatus struct {
	targetConfig
	Primary bool          `json:"primary"`
	OK      bool          `json:"ok"`
	Mirror  *mirrorStatus `json:"mirror,omitempty"`
}

type health struct {
	Mode      string `json:"mode"`
	Healthy   bool   `json:"healthy"`
	PrimaryOK bool   `json:"primary_ok"`
	TargetOK  *bool  `json:"target_ok,omitempty"`
	Gap       bool   `json:"gap"`
}

type mirrorStatus struct {
	mirror.Stats
	Capacity int   `json:"capacity"`
	MaxBytes int64 `json:"max_bytes"`
	LagMS    int64 `json:"lag_ms"`
}

type status struct {
	health
	Uptime  int64           `json:"uptime_seconds"`
	Traffic plugins.Traffic `json:"traffic"`
	Mirror  *mirrorStatus   `json:"mirror,omitempty"`
	Targets []targetStatus  `json:"targets"`
}

func (a *statusAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/health" && r.URL.Path != "/status" && !(r.URL.Path == "/compatibility" && len(a.mirrors) > 0) {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	s := status{Uptime: int64(time.Since(a.started).Seconds())}
	s.Mode, s.PrimaryOK = "translation", a.primaryOK.Load()
	s.Healthy = s.PrimaryOK
	if len(a.targets) > 0 {
		if a.targets[0].Mode == modeForward {
			s.Mode = "forward"
		}
		s.Targets = append(s.Targets, targetStatus{targetConfig: a.targets[0], Primary: true, OK: s.PrimaryOK})
	}
	if len(a.mirrors) > 0 {
		allOK := true
		for i := range a.mirrors {
			m := &a.mirrors[i]
			st := m.stats()
			ok := m.ok.Load() && !st.Gap
			s.Gap = s.Gap || st.Gap
			allOK = allOK && ok
			detail := &mirrorStatus{Stats: st, Capacity: a.capacity, MaxBytes: a.maxBytes, LagMS: st.Lag.Milliseconds()}
			s.Targets = append(s.Targets, targetStatus{targetConfig: a.targets[i+1], OK: ok, Mirror: detail})
			if len(a.mirrors) == 1 {
				s.Mirror = detail // preserve the existing two-node API
			}
		}
		s.Mode, s.TargetOK = "mirror", &allOK
		s.Healthy = s.Healthy && allOK
	}
	select {
	case <-a.stopping:
		s.Healthy = false
	default:
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Path == "/compatibility" {
		_ = json.NewEncoder(w).Encode(a.findings())
		return
	}
	if r.URL.Path == "/health" {
		if !s.Healthy {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(s.health)
		return
	}
	s.Traffic = a.metrics.Snapshot()
	_ = json.NewEncoder(w).Encode(s)
}

// Keep the historical flat response for one mirror. With multiple
// checkers the target index refers to the resolved order in /status.
func (a *statusAPI) findings() any {
	if len(a.mirrors) == 1 {
		return a.mirrors[0].findings()
	}
	type finding struct {
		mirror.Finding
		Target int `json:"target"`
	}
	out := []finding{}
	for i := range a.mirrors {
		for _, entry := range a.mirrors[i].findings() {
			out = append(out, finding{entry, i + 1})
		}
	}
	slices.SortStableFunc(out, func(x, y finding) int { return cmp.Compare(y.Count, x.Count) })
	return out
}

// HTTP polling never creates a database operation. Probe each side independently
// in the background, only after gnet has bound the application listener.
func probe(ctx context.Context, ready <-chan struct{}, ping func(context.Context) error, ok *atomic.Bool) {
	select {
	case <-ctx.Done():
		return
	case <-ready:
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		attempt, cancel := context.WithTimeout(ctx, 3*time.Second)
		ok.Store(ping(attempt) == nil)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func startHTTP(parent context.Context, cfg config, router *mirror.Router, rs *network.ReplicaSet, ready <-chan struct{}) (func(), error) {
	ln, err := net.Listen("tcp", cfg.httpListen)
	if err != nil {
		return nil, fmt.Errorf("bind -http-listen: %w", err)
	}
	a := &statusAPI{
		started: time.Now(), metrics: cfg.metrics, stopping: parent.Done(),
		capacity: cfg.mirror.Capacity, maxBytes: cfg.mirror.MaxBytes,
		targets: cfg.targets, mirrors: make([]mirrorMonitor, len(router.Targets())),
	}
	primaryPing := protocol.Ping
	var primary *mongo.Client
	if rs != nil {
		primaryPing = rs.Ping
	} else if cfg.primary != "" {
		// The raw relay has no shared driver pool. Use a direct, ping-only
		// client for monitoring without involving any application socket.
		primary, err = mongo.Connect(parent, options.Client().SetHosts([]string{cfg.primary}).SetDirect(true))
		if err != nil {
			_ = ln.Close()
			return nil, errors.New("cannot initialize primary health check")
		}
		primaryPing = func(ctx context.Context) error { return primary.Ping(ctx, nil) }
	}
	ctx, cancel := context.WithCancel(parent)
	var workers sync.WaitGroup
	workers.Go(func() { probe(ctx, ready, primaryPing, &a.primaryOK) })
	for i, v := range router.Targets() {
		m := &a.mirrors[i]
		m.stats, m.findings = v.Stats, v.Findings
		workers.Go(func() { probe(ctx, ready, v.Ping, &m.ok) })
	}
	server := &http.Server{Handler: a, ReadHeaderTimeout: 3 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	log.Infof("Adapter HTTP health and status listening on %s", ln.Addr())
	workers.Go(func() {
		if err := server.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			log.Errorf("HTTP server stopped: %v", err)
		}
	})
	return func() {
		cancel()
		_ = server.Close()
		workers.Wait()
		if primary != nil {
			_ = primary.Disconnect(context.Background())
		}
	}, nil
}
