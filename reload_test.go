package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"finishy1995/mongo-adapter/network"
	"finishy1995/mongo-adapter/protocol"
	"finishy1995/mongo-adapter/routing"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestReloadHTTP(t *testing.T) {
	dir := t.TempDir()
	path, secret := filepath.Join(dir, "adapter.yaml"), filepath.Join(dir, "admin")
	const token = "test-only-bearer-token"
	if err := os.WriteFile(secret, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	text := fmt.Sprintf(`http-listen: 127.0.0.1:0
admin-token-file: %q
listen: 127.0.0.1:0
targets:
  - {name: old, mode: forward, uri: %q, priority: 90}
  - {name: new, mode: parse, uri: %q, priority: 10}
  - {name: other, mode: parse, uri: %q}
`, secret, probeOnlyNode(t), probeOnlyNode(t), probeOnlyNode(t))
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(text)
	cfg, err := parseConfig([]string{"-config=" + path, "-read-timeout=4s"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	canWrite := func(context.Context) error { return nil }
	l, err := openRoutes(t.Context(), cfg, make(chan struct{}))
	if err != nil {
		t.Fatal(err)
	}
	defer l.close()
	p := l.current().router.Plan
	targets := p.Targets
	for _, target := range targets {
		target.Unavailable.Store(false)
		target.Writable = canWrite
	}
	check := "retryable_writes"
	request := func(method, token, path string, want int) {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		l.ServeHTTP(w, req)
		p = l.current().router.Plan
		if w.Code != want || strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "mongodb://") {
			t.Fatal(w.Code, w.Body.String())
		}
		if want == 200 {
			var s struct {
				routing.Status
				Forced bool `json:"forced"`
			}
			if json.Unmarshal(w.Body.Bytes(), &s) != nil || s.Writer != p.Status().Writer || s.Generation != p.Status().Generation || s.Forced != (path == "/reload?force=true") {
				t.Fatal(w.Body.String())
			}
		}
		if want == 409 && !strings.Contains(w.Body.String(), `"check":"`+check+`"`) {
			t.Fatal(w.Body.String())
		}
	}
	call := func(method, token string, want int) {
		t.Helper()
		request(method, token, "/reload", want)
	}
	call("POST", "", 401)
	call("GET", token, 405)
	call("POST", "incorrect", 401)
	call("POST", "", 401)
	if p.Status().DelayMS != 100 {
		t.Fatal(p.Status())
	}
	for _, bad := range []string{
		text + "switch-delay: -1s\n",
		text + "write-target: unknown\n", text + "listen: localhost:1234\n",
		strings.Replace(text, "name: new", "name: old", 1),
		text + "unknown: secret\n",
	} {
		write(bad)
		call("POST", token, 400)
		if st := p.Status(); st.Generation != 1 || st.Writer != "old" || st.SwitchingTo != "" {
			t.Fatal(st)
		}
	}
	write(strings.Replace(text, "priority: 10", "priority: 10, read-percent: 100", 1) + "switch-delay: 3s\nread-timeout: 2s\n")
	call("POST", token, 200)
	if p.Read() != 1 || p.Writer() != 0 {
		t.Fatal("read-only reload did not apply")
	}
	update := text + "write-target: new\nswitch-delay: 0ms\n"
	write(update)
	targets[1].Writable = nil
	call("POST", token, 503)
	if p.Read() != 1 || p.Writer() != 0 {
		t.Fatal("failed reload changed routes")
	}
	targets[1].Writable = canWrite
	check = "write_drain"
	if _, err := p.Admit(t.Context()); err != nil {
		t.Fatal(err)
	}
	call("POST", token, 409)
	if st := p.Status(); st.Generation != 2 || st.InFlight != 1 || st.Writer != "old" {
		t.Fatal(st)
	}
	check = "retryable_writes"
	// Pending notifications must not stall an explicit override.
	release := p.ObserveSafety(routing.RetryableWrites)
	const forced = "/reload?force=true"
	call("POST", token, 409)
	request("POST", token, "/reload?force=false", 409)
	request("POST", "wrong-token", forced, 401)
	request("GET", token, forced, 405)
	for _, query := range []string{"force", "force=1", "force=false&force=true", "other=true"} {
		request("POST", token, "/reload?"+query, 400)
	}
	if st := p.Status(); !st.SafetyScan.Blocked || st.SafetyScan.Checks["retryable_writes"] != 1 || st.Generation != 2 || st.Writer != "old" {
		t.Fatal(st)
	}
	targets[1].Writable = nil
	request("POST", token, forced, 503)
	targets[1].Writable = canWrite
	request("POST", token, forced, 200)
	p.Done(true)
	write(text + "switch-delay: 0ms\n")
	call("POST", token, 409) // force is per request and never clears observations.
	release()
	if st := p.Status(); st.Writer != "new" || st.Delay != 0 || st.Generation != 3 || p.Read() != 1 {
		t.Fatal(st)
	}
	call("POST", token, 200)
	if p.Writer() != 0 {
		t.Fatal("forward writer did not resume")
	}
	write(strings.Replace(text, "name: other, mode: parse", "name: other, priority: 100, mode: parse", 1) + "switch-delay: 1ms\n")
	call("POST", token, 200)
	if st := p.Status(); p.Writer() != 0 || st.Delay != time.Millisecond || st.Routes[0].Name != "other" {
		t.Fatal(st)
	}
	if s := getStatus(t, l, "/status", 200); s["writer"] != "other" {
		t.Fatal(s)
	}
}

func TestWriterProbe(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock).ShareClient(true))
	b := &network.Backend{Client: mt.Client}
	for _, tc := range []struct {
		key string
		ok  bool
	}{{"ismaster", true}, {"isWritablePrimary", true}, {"secondary", false}} {
		mt.AddMockResponses(mtest.CreateSuccessResponse(bson.E{Key: tc.key, Value: true}))
		if (checkWriter(t.Context(), b) == nil) != tc.ok {
			t.Fatal(tc)
		}
	}
}

// An independent loopback deployment that accepts discovery and health checks
// only. A switch must never test writability by sending a business mutation.
func probeOnlyNode(t *testing.T) string {
	t.Helper()
	return testWireNode(t, nil)
}

func testWireNode(t *testing.T, reply func(string, bson.Raw) bson.M) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	helloDoc := bson.M{"ok": 1, "ismaster": true, "isWritablePrimary": true, "minWireVersion": 0, "maxWireVersion": 25, "maxBsonObjectSize": 16 << 20, "maxMessageSizeBytes": 48_000_000, "maxWriteBatchSize": 100_000}
	if reply != nil {
		helloDoc["logicalSessionTimeoutMinutes"] = 30
		helloDoc["setName"] = "rs"
		helloDoc["hosts"] = bson.A{ln.Addr().String()}
	}
	hello, _ := bson.Marshal(helloDoc)
	ok, _ := bson.Marshal(bson.M{"ok": 1})
	var workers sync.WaitGroup
	workers.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			workers.Go(func() {
				defer c.Close()
				stop := context.AfterFunc(t.Context(), func() { _ = c.Close() })
				defer stop()
				for {
					var h [protocol.HeaderSize]byte
					if _, err := io.ReadFull(c, h[:]); err != nil {
						return
					}
					size := binary.LittleEndian.Uint32(h[:])
					if size < protocol.HeaderSize || size > protocol.MaxMessageSize {
						t.Errorf("invalid frame size %d", size)
						return
					}
					frame := make([]byte, size)
					copy(frame, h[:])
					if _, err := io.ReadFull(c, frame[protocol.HeaderSize:]); err != nil {
						return
					}
					name, _ := protocol.CommandName(frame)
					doc := ok
					if protocol.IsHandshake(name) {
						doc = hello
					} else if name != "ping" && name != "endSessions" {
						if reply == nil {
							t.Errorf("unexpected probe %q", name)
							return
						}
						doc, _ = bson.Marshal(reply(name, protocol.ReplyDocument(frame, false)))
					}
					cmd := protocol.RoutedCommand{ID: int32(binary.LittleEndian.Uint32(h[4:])), Op: int32(binary.LittleEndian.Uint32(h[12:]))}
					if _, err := c.Write(cmd.ReadReply(doc, 0)); err != nil {
						return
					}
				}
			})
		}
	})
	t.Cleanup(func() { _ = ln.Close(); workers.Wait() })
	return "mongodb://" + ln.Addr().String()
}

func TestReloadWithLivePools(t *testing.T) {
	dir := t.TempDir()
	path, secret := filepath.Join(dir, "adapter.yaml"), filepath.Join(dir, "token")
	const token = "private-test-token"
	data := fmt.Sprintf(`listen: 127.0.0.1:0
http-listen: 127.0.0.1:0
admin-token-file: %q
switch-delay: 0s
targets:
  - {name: old, mode: forward, uri: %q}
  - {name: new, mode: parse, uri: %q}
`, secret, probeOnlyNode(t), probeOnlyNode(t))
	save := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	save(path, data)
	cfg, err := parseConfig([]string{"-config=" + path}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	save(secret, "short")
	if live, err := openRoutes(t.Context(), cfg, ready); err == nil {
		live.close()
		t.Fatal("accepted weak token")
	}
	save(secret, token+"\n")
	live, err := openRoutes(t.Context(), cfg, ready)
	if err != nil {
		t.Fatal(err)
	}
	defer live.close()
	close(ready)
	save(path, data+"write-target: new\n")
	req := httptest.NewRequest("POST", "/reload", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	live.ServeHTTP(w, req)
	if w.Code != 200 || live.current().router.Plan.Writer() != 1 {
		t.Fatal(w.Code, w.Body.String())
	}
	if s := getStatus(t, live, "/health", 200); s["writer"] != "new" {
		t.Fatal(s)
	}
}
