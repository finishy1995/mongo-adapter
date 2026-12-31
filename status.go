package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"finishy1995/mongo-adapter/auth"
	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/network"
	"finishy1995/mongo-adapter/plugins"
	"finishy1995/mongo-adapter/protocol"
	"finishy1995/mongo-adapter/routing"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type statusAPI struct {
	started   time.Time
	metrics   *plugins.Metrics
	targets   []targetConfig
	live      *liveRoutes
	primaryOK atomic.Bool
	stopping  <-chan struct{}
}

type targetStatus struct {
	targetConfig
	Primary   bool   `json:"primary"`
	OK        bool   `json:"ok"`
	Reads     uint64 `json:"reads"`
	Commands  uint64 `json:"writer_commands"`
	Fallbacks uint64 `json:"fallbacks"`
}

type health struct {
	Mode      string `json:"mode"`
	Healthy   bool   `json:"healthy"`
	PrimaryOK bool   `json:"primary_ok"`
	Writer    string `json:"writer"`
}

type status struct {
	health
	AuthEnabled bool            `json:"auth_enabled"`
	Uptime      int64           `json:"uptime_seconds"`
	Traffic     plugins.Traffic `json:"traffic"`
	Targets     []targetStatus  `json:"targets"`
	Routing     *routing.Status `json:"routing,omitempty"`
}

func (a *statusAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Path == "/auth/users" && a.live != nil && a.live.adminToken != "" && a.live.router.Auth != nil {
		a.manageUser(w, r)
		return
	}
	if r.URL.Path == "/reload" && a.live != nil && a.live.token != "" {
		a.reload(w, r)
		return
	}
	if r.URL.Path != "/health" && r.URL.Path != "/status" && !(r.URL.Path == "/compatibility" && a.live != nil) {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/compatibility" {
		_ = json.NewEncoder(w).Encode(a.live.observer.Findings())
		return
	}
	s := status{Uptime: int64(time.Since(a.started).Seconds())}
	s.Mode, s.PrimaryOK = "translation", a.primaryOK.Load()
	if a.live != nil {
		s.AuthEnabled = a.live.router.Auth != nil
		p := a.live.router.Plan
		st := p.Status()
		s.Mode, s.Writer, s.Routing = "routing", st.Writer, &st
		if len(st.Routes) == 1 {
			s.Mode = "translation"
			if st.Routes[0].Mode == modeForward {
				s.Mode = "forward"
			}
		}
		for _, t := range st.Routes {
			backend := p.Targets[p.Index(t.Name)]
			ok := !backend.Unavailable.Load()
			if t.Name == st.Writer {
				s.PrimaryOK = ok
			}
			s.Targets = append(s.Targets, targetStatus{targetConfig: t, Primary: t.Name == st.Writer, OK: ok,
				Reads: backend.Reads.Load(), Commands: backend.Commands.Load(), Fallbacks: backend.Fallbacks.Load()})
		}
	} else if len(a.targets) > 0 {
		t := a.targets[0]
		if t.Mode == modeForward {
			s.Mode = "forward"
		}
		s.Writer = t.Name
		s.Targets = append(s.Targets, targetStatus{targetConfig: t, Primary: true, OK: s.PrimaryOK})
	}
	s.Healthy = s.PrimaryOK
	select {
	case <-a.stopping:
		s.Healthy = false
	default:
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

func authorized(w http.ResponseWriter, r *http.Request, token string) bool {
	if token == "" || len(r.Header.Values("Authorization")) != 1 ||
		subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		w.WriteHeader(http.StatusUnauthorized)
		return false
	}
	return true
}

func (a *statusAPI) manageUser(w http.ResponseWriter, r *http.Request) {
	if !authorized(w, r, a.live.adminToken) {
		return
	}
	if r.Method != http.MethodPut && r.Method != http.MethodPost && r.Method != http.MethodDelete {
		w.Header().Set("Allow", "PUT, POST, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
	}
	if r.URL.RawQuery != "" {
		fail(http.StatusBadRequest, "send account fields in the JSON body only")
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(5 * time.Second))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	defer clear(body)
	var input struct {
		auth.Principal
		Password string `json:"password"`
	}
	input.Database = "admin"
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err != nil || dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF ||
		!input.Valid() || (r.Method == http.MethodDelete) != (input.Password == "") {
		fail(http.StatusBadRequest, "invalid account request")
		return
	}
	if !a.live.accountUpdate.CompareAndSwap(false, true) {
		fail(http.StatusConflict, "account update already in progress")
		return
	}
	defer a.live.accountUpdate.Store(false)
	if r.Method == http.MethodDelete {
		err = a.live.router.Auth.Delete(input.Principal)
	} else {
		err = a.live.router.SetUser(r.Context(), input.Principal, input.Password)
	}
	switch err {
	case nil:
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	case auth.ErrInvalid:
		fail(http.StatusBadRequest, "invalid account request")
	case auth.ErrLogin:
		fail(http.StatusBadGateway, "could not verify the account on the forward writer")
	default:
		fail(http.StatusInternalServerError, "cannot persist account update")
	}
}

func (a *statusAPI) reload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !authorized(w, r, a.live.token) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	force := false
	switch r.URL.RawQuery {
	case "", "force=false":
	case "force=true":
		force = true
		log.Warnf("Forced reload requested, switching at the deadline even if old writes remain outstanding or unconfirmed")
	default:
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "expected only force=true or force=false"})
		return
	}
	if err := a.live.reload(r.Context(), force); err != nil {
		code := http.StatusBadRequest
		switch err {
		case routing.ErrConflict:
			code = http.StatusConflict
		case routing.ErrUnavailable, routing.ErrCDC:
			code = http.StatusServiceUnavailable
		case context.DeadlineExceeded, context.Canceled:
			code = http.StatusGatewayTimeout
		}
		body := map[string]string{"error": err.Error()}
		var issue *routing.SafetyError
		if errors.As(err, &issue) {
			code, body["check"] = http.StatusConflict, issue.Check
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
		return
	}
	st := a.live.router.Plan.Status()
	log.Infof("Routing generation %d active, writer %s, force=%t", st.Generation, st.Writer, force)
	_ = json.NewEncoder(w).Encode(struct {
		routing.Status
		Forced bool `json:"forced"`
	}{st, force})
}

// HTTP polling never creates a database operation. Probe each side independently
// in the background, only after gnet has bound the application listener.
func probe(ctx context.Context, ready <-chan struct{}, ping func(context.Context) error, set func(bool)) {
	select {
	case <-ctx.Done():
		return
	case <-ready:
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		attempt, cancel := context.WithTimeout(ctx, 3*time.Second)
		set(ping(attempt) == nil)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func startHTTP(parent context.Context, cfg config, live *liveRoutes, rs *network.ReplicaSet, ready <-chan struct{}) (func(), error) {
	ln, err := net.Listen("tcp", cfg.httpListen)
	if err != nil {
		return nil, fmt.Errorf("bind -http-listen: %w", err)
	}
	a := &statusAPI{
		started: time.Now(), metrics: cfg.metrics, stopping: parent.Done(),
		targets: cfg.targets, live: live,
	}
	primaryPing := protocol.Ping
	var primary *mongo.Client
	if rs != nil {
		primaryPing = rs.Ping
	} else if live == nil && cfg.primary != "" {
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
	if live == nil {
		workers.Go(func() { probe(ctx, ready, primaryPing, a.primaryOK.Store) })
	}
	server := &http.Server{Handler: a, ReadHeaderTimeout: 3 * time.Second, WriteTimeout: time.Hour + time.Minute, BaseContext: func(net.Listener) context.Context { return ctx }, IdleTimeout: 30 * time.Second}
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
