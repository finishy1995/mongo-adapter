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
	if !l.current().router.Auth.Empty() {
		t.Fatal("account API changed routing")
	}
	a := l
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
	call("POST", "/reload", admin, "", 200)
	call("POST", "/reload?force=true", admin, "", 200)
	call("POST", "/reload", reload, "", 401)
	call("GET", api, admin, "", 405)
	call("PUT", api+"?password=bad", admin, account, 400)
	for _, body := range []string{"", account + account, `{"username":"app"}`, `{"username":"app","password":"x","unexpected":true}`, strings.Repeat("x", 17000)} {
		call("PUT", api, admin, body, 400)
	}
	call("DELETE", api, admin, account, 400)
	call("PUT", api, admin, account, 200)
	user := auth.Principal{Username: "app", Database: "admin"}
	old := l.current().router.Auth.Lookup(user)
	if old == nil {
		t.Fatal("account missing")
	}
	restored, err := openRoutes(t.Context(), cfg, make(chan struct{}))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.close()
	if restored.current().router.Auth.Lookup(user) == nil {
		t.Fatal("missing account on startup")
	}
	a = restored
	call("PUT", api, reload, account, 401)
	a = l
	call("POST", api, admin, `{"username":"app","authSource":"admin","password":"rotated"}`, 200)
	if l.current().router.Auth.Active(old) || l.current().router.Auth.Lookup(user) == nil {
		t.Fatal("rotation lost")
	}
	call("GET", "/status", "", "", 200)
	call("DELETE", api, admin, `{"username":"app"}`, 200)
	if !l.current().router.Auth.Empty() {
		t.Fatal("account not removed")
	}
}

func TestAuthConfigAndReload(t *testing.T) {
	const uri = "mongodb://127.0.0.1:31017"
	cfg, err := parseConfig([]string{"-uri=" + uri}, io.Discard)
	if err != nil || cfg.authEnabled || cfg.adminTokenFile != defaultAdminFile || cfg.httpListen != "127.0.0.1:0" {
		t.Fatal("login enabled by default")
	}
	for _, args := range [][]string{{"-auth-enabled", "-auth-file="}, {"-admin-token-file="}, {"-http-listen="}, {"-reload-token-file=token"}} {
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
http-listen: 127.0.0.1:0
targets:
  - {name: old, mode: forward, uri: %q}
  - {name: new, mode: parse, uri: %q}
`, filepath.Join(dir, "users.json"), admin, probeOnlyNode(t), probeOnlyNode(t))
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
	call := func(token string, want int) {
		t.Helper()
		req := httptest.NewRequest("POST", "/reload", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		l.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	const first = "private-admin-token"
	const second = "private-reload-token"
	old := l.current()
	save(path, strings.Replace(config, admin, admin+".missing", 1))
	call(first, 400)
	if l.current() != old {
		t.Fatal("published missing token")
	}
	save(path, strings.Replace(config, "users.json", "other.json", 1))
	call(first, 200)
	if l.current().router.Auth == old.router.Auth {
		t.Fatal("account registry not changed")
	}
	next := strings.Replace(strings.Replace(config, admin, reload, 1), "auth-enabled: true", "auth-enabled: false", 1)
	save(path, next)
	call(first, 200)
	if l.current().router.Auth != nil {
		t.Fatal("login stayed enabled")
	}
	call(first, 401)
	call(second, 200)
	save(reload, "private-rotated-token")
	call(second, 200)
	call(second, 401)
	save(path, config)
	call("private-rotated-token", 200)
	if l.current().router.Auth == nil {
		t.Fatal("login stayed disabled")
	}
}
