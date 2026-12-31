package main

import (
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"finishy1995/mongo-adapter/auth"
	"finishy1995/mongo-adapter/plugins"
)

func TestAccountAdministration(t *testing.T) {
	dir := t.TempDir()
	tokenFile, users := filepath.Join(dir, "token"), filepath.Join(dir, "users.json")
	const admin = "synthetic-admin-bearer"
	const reload = "synthetic-reload-bearer"
	const account = `{"username":"app","password":"test-only-password"}`
	if err := os.WriteFile(tokenFile, []byte(admin+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseConfig([]string{"-uri=" + probeOnlyNode(t), "-auth-enabled", "-admin-token-file=" + tokenFile, "-auth-file=" + users, "-http-listen=127.0.0.1:0"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	withoutAdmin := cfg
	withoutAdmin.adminTokenFile = ""
	if l, err := openRoutes(t.Context(), withoutAdmin, make(chan struct{})); err == nil {
		l.close()
		t.Fatal("started with an empty registry and no way to enroll users")
	}
	l, err := openRoutes(t.Context(), cfg, make(chan struct{}))
	if err != nil {
		t.Fatal(err)
	}
	defer l.close()
	if l.router.Switchable || !l.router.Auth.Empty() {
		t.Fatal("account API changed routing")
	}
	a := &statusAPI{live: l, metrics: &plugins.Metrics{}}
	call := func(method, path, token, body string, want int) {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(w.Code, w.Body.String())
		}
		if path == "/status" && !strings.Contains(w.Body.String(), `"auth_enabled":true`) {
			t.Fatal("status did not report authentication")
		}
		for _, secret := range []string{admin, reload, "test-only-password", "storedKey", "serverKey", users} {
			if strings.Contains(w.Body.String(), secret) {
				t.Fatal("secret in HTTP response")
			}
		}
	}
	const api = "/auth/users"
	call("PUT", api, "", account, 401)
	call("PUT", api, reload, account, 401)
	call("POST", "/reload", admin, "", 404)
	l.token = reload
	call("POST", "/reload?force=true", admin, "", 401)
	call("GET", api, admin, "", 405)
	call("PUT", api+"?password=bad", admin, account, 400)
	for _, body := range []string{"", account + account, `{"username":"app"}`, `{"username":"app","password":"x","unexpected":true}`, strings.Repeat("x", 17000)} {
		call("PUT", api, admin, body, 400)
	}
	call("DELETE", api, admin, account, 400)
	call("PUT", api, admin, account, 200)
	user := auth.Principal{Username: "app", Database: "admin"}
	old := l.router.Auth.Lookup(user)
	if old == nil {
		t.Fatal("account missing")
	}
	restored, err := openRoutes(t.Context(), withoutAdmin, make(chan struct{}))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.close()
	if restored.router.Auth.Lookup(user) == nil {
		t.Fatal("missing account on startup")
	}
	a.live = restored
	call("PUT", api, admin, account, 404)
	a.live = l
	call("POST", api, admin, `{"username":"app","authSource":"admin","password":"rotated"}`, 200)
	if l.router.Auth.Active(old) || l.router.Auth.Lookup(user) == nil {
		t.Fatal("rotation lost")
	}
	call("GET", "/status", "", "", 200)
	call("DELETE", api, admin, `{"username":"app"}`, 200)
	if !l.router.Auth.Empty() {
		t.Fatal("account not removed")
	}
}

func TestAuthConfigAndReload(t *testing.T) {
	const uri = "mongodb://127.0.0.1:31017"
	cfg, err := parseConfig([]string{"-uri=" + uri}, io.Discard)
	if err != nil || cfg.authEnabled || cfg.adminTokenFile != "" {
		t.Fatal("login enabled by default")
	}
	for _, args := range [][]string{{"-auth-enabled", "-auth-file="}, {"-admin-token-file=token"}, {"-auth-enabled", "-admin-token-file=token"}} {
		if _, err := parseConfig(append([]string{"-uri=" + uri}, args...), io.Discard); err == nil {
			t.Fatal(args)
		}
	}
	dir := t.TempDir()
	path, admin, reload := filepath.Join(dir, "adapter.yaml"), filepath.Join(dir, "admin"), filepath.Join(dir, "reload")
	save := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	save(admin, "private-admin-token")
	save(reload, "private-reload-token")
	config := fmt.Sprintf(`auth-enabled: true
auth-file: %q
admin-token-file: %q
reload-token-file: %q
http-listen: 127.0.0.1:0
targets:
  - {name: old, mode: forward, uri: %q}
  - {name: new, mode: parse, uri: %q}
`, filepath.Join(dir, "users.json"), admin, reload, probeOnlyNode(t), probeOnlyNode(t))
	save(path, config)
	cfg, err = parseConfig([]string{"-config=" + path}, io.Discard)
	if err != nil || !cfg.authEnabled {
		t.Fatal(err)
	}
	l, err := openRoutes(t.Context(), cfg, make(chan struct{}))
	if err != nil {
		t.Fatal(err)
	}
	defer l.close()
	for _, change := range []string{
		strings.Replace(config, "users.json", "other.json", 1),
		strings.Replace(config, admin, admin+".other", 1),
		strings.Replace(strings.Replace(config, "auth-enabled: true", "auth-enabled: false", 1), fmt.Sprintf("admin-token-file: %q", admin), "", 1),
	} {
		save(path, change)
		if err := l.reload(t.Context(), true); err == nil {
			t.Fatal("force changed authentication settings")
		}
	}
	save(admin, "private-reload-token")
	if live, err := openRoutes(t.Context(), cfg, make(chan struct{})); err == nil {
		live.close()
		t.Fatal("accepted shared bearer")
	}
}
