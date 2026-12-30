package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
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
	started             time.Time
	metrics             *plugins.Metrics
	stats               func() mirror.Stats
	findings            func() []mirror.Finding
	capacity            int
	maxBytes            int64
	primaryOK, targetOK atomic.Bool
	stopping            <-chan struct{}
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
}

func (a *statusAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/health" && r.URL.Path != "/status" && !(r.URL.Path == "/compatibility" && a.findings != nil) {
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
	if a.stats != nil {
		st := a.stats()
		ok := a.targetOK.Load() && !st.Gap
		s.Mode, s.TargetOK, s.Gap = "mirror", &ok, st.Gap
		s.Healthy = s.Healthy && ok
		s.Mirror = &mirrorStatus{Stats: st, Capacity: a.capacity, MaxBytes: a.maxBytes, LagMS: st.Lag.Milliseconds()}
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

func startHTTP(parent context.Context, cfg config, v *mirror.Verifier, rs *network.ReplicaSet, ready <-chan struct{}) (func(), error) {
	ln, err := net.Listen("tcp", cfg.httpListen)
	if err != nil {
		return nil, fmt.Errorf("bind -http-listen: %w", err)
	}
	a := &statusAPI{
		started: time.Now(), metrics: cfg.metrics, stopping: parent.Done(),
		capacity: cfg.mirror.Capacity, maxBytes: cfg.mirror.MaxBytes,
	}
	primaryPing := protocol.Ping
	var primary *mongo.Client
	if v != nil {
		a.stats = v.Stats
		a.findings = v.Findings
	}
	if rs != nil {
		primaryPing = rs.Ping
	} else if v != nil {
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
	if v != nil {
		workers.Go(func() { probe(ctx, ready, v.Ping, &a.targetOK) })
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
