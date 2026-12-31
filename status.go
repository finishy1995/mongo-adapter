package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"finishy1995/mongo-adapter/auth"
	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/plugins"
	"finishy1995/mongo-adapter/routing"
)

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

func (l *liveRoutes) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Path == "/reload" || r.URL.Path == "/auth/users" {
		s := l.current()
		if !authorized(w, r, s.adminToken) {
			return
		}
		if !l.update.TryLock() {
			http.Error(w, "administration update already in progress", http.StatusConflict)
			return
		}
		defer l.update.Unlock()
		if s != l.current() || l.ctx.Err() != nil {
			http.Error(w, "configuration changed, retry", http.StatusConflict)
			return
		}
		if r.URL.Path == "/reload" {
			l.reloadHTTP(w, r)
		} else if s.router.Auth != nil {
			l.manageUser(w, r, s)
		} else {
			http.Error(w, "application login is disabled", http.StatusConflict)
		}
		return
	}
	if r.URL.Path != "/health" && r.URL.Path != "/status" && r.URL.Path != "/compatibility" {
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
		_ = json.NewEncoder(w).Encode(l.observer.Findings())
		return
	}
	s := status{Uptime: int64(time.Since(l.started).Seconds())}
	active := l.current()
	s.AuthEnabled = active.router.Auth != nil
	p := active.router.Plan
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
	s.Healthy = s.PrimaryOK && l.ctx.Err() == nil
	if r.URL.Path == "/health" {
		if !s.Healthy {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(s.health)
		return
	}
	s.Traffic = l.metrics.Snapshot()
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

func (l *liveRoutes) manageUser(w http.ResponseWriter, r *http.Request, s *routeSet) {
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
	if r.Method == http.MethodDelete {
		err = s.router.Auth.Delete(input.Principal)
	} else {
		err = s.router.SetUser(r.Context(), input.Principal, input.Password)
	}
	switch err {
	case nil:
		for _, b := range s.router.Backends {
			b.CloseAccounts(false)
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	case auth.ErrInvalid:
		fail(http.StatusBadRequest, "invalid account request")
	case auth.ErrLogin:
		fail(http.StatusBadGateway, "could not verify the account on the forward writer")
	default:
		fail(http.StatusInternalServerError, "cannot persist account update")
	}
}

func (l *liveRoutes) reloadHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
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
	if err := l.reload(r.Context(), force); err != nil {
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
	st := l.current().router.Plan.Status()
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
