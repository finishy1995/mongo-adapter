package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"finishy1995/mongo-adapter/mirror"
	"finishy1995/mongo-adapter/plugins"
	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func getStatus(t *testing.T, api http.Handler, path string, want int) map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	api.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	if w.Code != want || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET %s returned %d %v", path, w.Code, w.Header())
	}
	var doc map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestStatusAPI(t *testing.T) {
	a := &statusAPI{metrics: &plugins.Metrics{}, started: time.Now(), capacity: 256, maxBytes: 2048}
	if h := getStatus(t, a, "/health", 503); h["healthy"] != false || h["primary_ok"] != false {
		t.Fatal(h)
	}
	a.primaryOK.Store(true)
	a.metrics.Observe(protocol.RequestEvent{Command: "insert", Success: true})
	a.metrics.Observe(protocol.RequestEvent{Command: "delete"})
	if h := getStatus(t, a, "/health", 200); h["traffic"] != nil || h["target_ok"] != nil || h["mode"] != "translation" {
		t.Fatal(h)
	}
	for range 2 {
		s := getStatus(t, a, "/status", 200)
		traffic := s["traffic"].(map[string]any)
		if s["healthy"] != true || s["mirror"] != nil || traffic["insert"] != 1.0 || traffic["failed"] != 1.0 {
			t.Fatal(s)
		}
	}
	stats := mirror.Stats{Pending: 2, Unflushed: 3, Sequence: 9, Checkpoint: 7, Lag: 112 * time.Millisecond, Matched: 7}
	a.targets = []targetConfig{{Mode: modeForward}, {Mode: modeParse}}
	a.mirrors = []mirrorMonitor{{stats: func() mirror.Stats { return stats }}}
	if h := getStatus(t, a, "/health", 503); h["target_ok"] != false || h["mode"] != "mirror" || h["gap"] != false {
		t.Fatal(h)
	}
	a.mirrors[0].ok.Store(true)
	stats.SyncStats = mirror.SyncStats{SyncLagMS: 1120, LastSyncMS: 17, SyncThresholdMS: 1000, SyncWarning: "target replay over 1s"}
	getStatus(t, a, "/health", 200)
	s := getStatus(t, a, "/status", 200)
	m := s["mirror"].(map[string]any)
	if m["sync_lag_ms"] != 1120.0 || m["last_sync_ms"] != 17.0 || m["sync_threshold_ms"] != 1000.0 || m["sync_warning"] != stats.SyncWarning || s["healthy"] != true {
		t.Fatal("sync warning should not trip the health check", s)
	}
	if m["pending"] != 2.0 || m["capacity"] != 256.0 || m["max_bytes"] != 2048.0 || m["lag_ms"] != 112.0 ||
		m["seq"] != 9.0 || m["checkpoint"] != 7.0 || m["matched"] != 7.0 || m["unflushed"] != 3.0 {
		t.Fatal(m)
	}
	stats.Gap, stats.StopReason = true, "oplog_capacity"
	if h := getStatus(t, a, "/health", 503); h["gap"] != true || h["target_ok"] != false {
		t.Fatal(h)
	}
	s = getStatus(t, a, "/status", 200)
	if s["healthy"] != false || s["mirror"].(map[string]any)["stop"] != stats.StopReason {
		t.Fatal(s)
	}
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"POST", "/health", 405}, {"PUT", "/status", 405}, {"GET", "/config", 404},
	} {
		w := httptest.NewRecorder()
		a.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.want {
			t.Fatalf("%s %s returned %d", tc.method, tc.path, w.Code)
		}
	}
}

func TestProbeReadinessAndCancellation(t *testing.T) {
	for _, healthy := range []bool{true, false} {
		var ok atomic.Bool
		ok.Store(!healthy)
		ready := make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		called := make(chan struct{}, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			probe(ctx, ready, func(attempt context.Context) error {
				if _, set := attempt.Deadline(); !set {
					t.Error("unbounded ping")
				}
				called <- struct{}{}
				if !healthy {
					return errors.New("unavailable")
				}
				return nil
			}, &ok)
		}()
		close(ready)
		select {
		case <-called:
		case <-time.After(time.Second):
			t.Error("no startup probe")
		}
		cancel()
		<-done
		if ok.Load() != healthy {
			t.Fatal("wrong probe result")
		}
	}
}

func TestHTTPStartup(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg := config{httpListen: ln.Addr().String(), metrics: &plugins.Metrics{}, mirrorURI: "mongodb+srv://user:secret@domain.invalid"}
	ready := make(chan struct{})
	if stop, err := startHTTP(t.Context(), cfg, nil, nil, ready); err == nil {
		stop()
		t.Fatal("ignored HTTP bind conflict")
	} else if strings.Contains(err.Error(), "secret") {
		t.Fatal("leaked credentials")
	}
	cfg.httpListen = "127.0.0.1:0"
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock).ShareClient(true))
	previous := protocol.RegisterMongoDB(mt.Client)
	t.Cleanup(func() { protocol.RegisterMongoDB(previous) })
	mt.AddMockResponses(mtest.CreateSuccessResponse())
	stop, err := startHTTP(t.Context(), cfg, nil, nil, ready)
	if err != nil {
		t.Fatal(err)
	}
	close(ready)
	stop()
}
