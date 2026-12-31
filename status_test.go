package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"finishy1995/mongo-adapter/protocol"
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
	t.Chdir(t.TempDir())
	cfg, err := parseConfig([]string{"-uri=" + probeOnlyNode(t), "-listen=127.0.0.1:0"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	a, err := openRoutes(t.Context(), cfg, make(chan struct{}))
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	if h := getStatus(t, a, "/health", 503); h["healthy"] != false || h["primary_ok"] != false {
		t.Fatal(h)
	}
	a.current().router.Plan.Targets[0].Unavailable.Store(false)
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
			}, ok.Store)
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
	t.Chdir(t.TempDir())
	cfg, err := parseConfig([]string{"-uri=" + probeOnlyNode(t), "-listen=127.0.0.1:0", "-http-listen=" + ln.Addr().String()}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	l, err := openRoutes(t.Context(), cfg, ready)
	if err != nil {
		t.Fatal(err)
	}
	defer l.close()
	if err := l.start(); err == nil || strings.Contains(err.Error(), "mongodb://") {
		t.Fatal("ignored HTTP bind conflict or leaked URI", err)
	}
	l.active.cfg.httpListen = "127.0.0.1:0"
	if err := l.start(); err != nil {
		t.Fatal(err)
	}
	close(ready)
	if len(l.current().adminToken) < 16 {
		t.Fatal("missing default token")
	}
}
