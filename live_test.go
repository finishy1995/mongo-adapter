package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/routing"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func runTestService(t *testing.T, data string) (*liveRoutes, func(string)) {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Cleanup(func() { log.SetLevel(log.DefaultLevel) })
	save := func(s string) {
		t.Helper()
		if err := os.WriteFile("adapter.yaml", []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	save(data)
	cfg, err := parseConfig([]string{"-config=adapter.yaml"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	l, err := openRoutes(t.Context(), cfg, ready)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.close)
	if err := l.start(); err != nil {
		t.Fatal(err)
	}
	close(ready)
	return l, save
}

func postConfig(url, token string) (int, string) {
	req, err := http.NewRequest("POST", "http://"+url+"/reload", nil)
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func serviceClient(t *testing.T, address string) *mongo.Client {
	t.Helper()
	client, err := mongo.Connect(t.Context(), options.Client().SetHosts([]string{address}).SetDirect(true).
		SetMaxPoolSize(1).SetRetryWrites(false).SetRetryReads(false).SetServerSelectionTimeout(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = client.Disconnect(ctx)
	})
	return client
}

const testListener = "listen: 127.0.0.1:0\nhttp-listen: 127.0.0.1:0\n"

func TestFullConfigurationReload(t *testing.T) {
	var calls [2]atomic.Int64
	node := func(i int) string {
		return testWireNode(t, func(name string, doc bson.Raw) bson.M {
			if name == "insert" {
				calls[i].Add(1)
			}
			return bson.M{"ok": 1, "n": i + 1}
		}) + "/?directConnection=true"
	}
	a, b := node(0), node(1)
	initial := testListener + fmt.Sprintf("targets: [{name: main, mode: parse, uri: %q}]\n", a)
	l, save := runTestService(t, initial)
	addr := l.listeners.app.address
	admin := l.listeners.admin.Addr().String()
	token := l.current().adminToken
	reload := func(content string, want int) {
		t.Helper()
		save(content)
		code, body := postConfig(admin, token)
		if code != want || strings.Contains(body, token) || strings.Contains(body, "secret") || strings.Contains(body, "mongodb://") {
			t.Fatal(code, body)
		}
	}
	insert := func(client *mongo.Client, want int64) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		doc, err := client.Database("shop").RunCommand(ctx, bson.D{{Key: "insert", Value: "items"}, {Key: "documents", Value: bson.A{bson.M{"_id": 1}}}}).Raw()
		if n, _ := doc.Lookup("n").AsInt64OK(); err != nil || n != want {
			t.Fatal("wrong writer", doc, err)
		}
	}
	client := serviceClient(t, addr)
	insert(client, 1)
	first := l.current()
	release := first.router.Plan.ObserveSafety(routing.RetryableWrites)
	// A routine change never enters the cutover window, even with a
	// retry-capable client and an hour-long configured delay.
	expanded := initial + "plugins: tps\nloglevel: WARN\nrelay-idle-wake: 1ms\nread-timeout: 350ms\nexpose: 'proxy.test:32017'\nswitch-delay: 1h\nwrite-target: main\n"
	expanded = strings.Replace(expanded, "}]", "}, {name: new, mode: parse, uri: '"+b+"', username: reader, password: secret, priority: 5}]", 1)
	reload(expanded, 200)
	second := l.current()
	if second.router.Timeout != 350*time.Millisecond || second.router.Expose != "proxy.test:32017" || len(second.pools) != 2 || second.pools[1] != first.pools[0] || second.cfg.relayIdleWake != time.Millisecond || second.cfg.pluginNames != "tps" {
		t.Fatal("incomplete reload")
	}
	insert(client, 1)
	next := strings.Replace(initial, a, b, 1) + "switch-delay: 0s\n"
	reload(next, 409) // even if the new deployment reuses the writer name
	if l.current() != second {
		t.Fatal("failed change became visible")
	}
	release()
	reload(next, 200)
	insert(client, 2)
	if calls[0].Load() != 2 || calls[1].Load() != 1 {
		t.Fatal("unexpected write count")
	}
	reload(next+"auth-enabled: true\n", 200)
	err := client.Database("shop").RunCommand(t.Context(), bson.D{{Key: "count", Value: "items"}}).Err()
	var commandErr mongo.CommandError
	if !errors.As(err, &commandErr) || commandErr.Code != 13 {
		t.Fatal("existing socket bypassed login after reload", err)
	}
	reload(next, 200)
	insert(client, 2)
	current := l.current()
	// Conflicts on either listener must roll back all other changes.
	held, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	for _, key := range []string{"http-listen", "listen"} {
		reload(strings.Replace(initial, key+": 127.0.0.1:0", key+": "+held.Addr().String(), 1), 400)
		if l.current() != current {
			t.Fatal("partial listener change")
		}
		insert(client, 2)
	}
	// Bind new ephemeral loopback ports. The old HTTP connection must
	// receive the result of the request that moved its own listener.
	move := strings.ReplaceAll(next, "127.0.0.1:0\n", "localhost:0\n")
	reload(move, 200)
	l.update.Lock()
	newAddr, newAdmin := l.listeners.app.address, l.listeners.admin.Addr().String()
	l.update.Unlock()
	if addr == newAddr || admin == newAdmin {
		t.Fatal("listeners did not move")
	}
	admin = newAdmin
	insert(serviceClient(t, newAddr), 2)
	reload(strings.Replace(move, "mode: parse", "mode: forward", 1), 200)
	if l.current().router.Backends[0].Address == "" {
		t.Fatal("mode change ignored")
	}
	insert(serviceClient(t, newAddr), 2)
}

func TestTransactionAcrossReloadAndQueuedWrite(t *testing.T) {
	var id []byte
	var n int64
	commands := make(chan bson.Raw, 4)
	writer := testWireNode(t, func(name string, doc bson.Raw) bson.M {
		commands <- doc
		return bson.M{"ok": 1, "n": 1}
	}) + "/?directConnection=true"
	var writes atomic.Int32
	other := testWireNode(t, func(name string, doc bson.Raw) bson.M {
		writes.Add(1)
		return bson.M{"ok": 1, "n": 2}
	}) + "/?directConnection=true"
	initial := testListener + fmt.Sprintf("targets:\n  - {name: primary, mode: parse, uri: %q}\n", writer)
	l, save := runTestService(t, initial)
	admin, token := l.listeners.admin.Addr().String(), l.current().adminToken
	client := serviceClient(t, l.listeners.app.address)
	sess, err := client.StartSession()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	defer sess.EndSession(ctx)
	if err := sess.StartTransaction(); err != nil {
		t.Fatal(err)
	}
	insert := func(ctx context.Context) error {
		_, err := client.Database("shop").Collection("items").InsertOne(ctx, bson.M{"_id": 1})
		return err
	}
	if err := insert(mongo.NewSessionContext(ctx, sess)); err != nil {
		t.Fatal(err)
	}
	expanded := initial + fmt.Sprintf("  - {name: reader, mode: parse, uri: %q, read-percent: 100}\n", other)
	save(expanded + "switch-delay: 0s\n")
	if code, s := postConfig(admin, token); code != 200 {
		t.Fatal(code, s)
	}
	if err := sess.CommitTransaction(ctx); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"insert", "commitTransaction"} {
		d := <-commands
		sub, uuid, ok := d.Lookup("lsid", "id").BinaryOK()
		auto, present := d.Lookup("autocommit").BooleanOK()
		number, valid := d.Lookup("txnNumber").Int64OK()
		if !ok || sub != 4 || !present || auto || !valid || d.Lookup(name).Type == 0 {
			t.Fatal(d)
		}
		if i == 0 {
			id, n = uuid, number
			if start, _ := d.Lookup("startTransaction").BooleanOK(); !start {
				t.Fatal(d)
			}
		} else if !bytes.Equal(id, uuid) || n != number {
			t.Fatal("transaction identity changed")
		}
	}
	save(expanded + "write-target: reader\nswitch-delay: 300ms\n")
	switched := make(chan int, 1)
	go func() { code, _ := postConfig(admin, token); switched <- code }()
	p := l.current().router.Plan
	wait := func(check func(routing.Status) bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for !check(p.Status()) {
			if time.Now().After(deadline) {
				t.Fatal(p.Status())
			}
			time.Sleep(time.Millisecond)
		}
	}
	wait(func(s routing.Status) bool { return s.SwitchingTo == "reader" })
	done := make(chan error, 1)
	go func() { done <- insert(ctx) }()
	wait(func(s routing.Status) bool { return s.Waiting == 1 })
	if code, _ := postConfig(admin, token); code != 409 {
		t.Fatal(code)
	}
	if code := <-switched; code != 200 {
		t.Fatal(code)
	}
	if err := <-done; err != nil || writes.Load() != 1 || len(commands) != 0 {
		t.Fatal("queued write lost or duplicated", err)
	}
}

func TestHotReloadCursorOwnership(t *testing.T) {
	var batches atomic.Int32
	source := testWireNode(t, func(name string, d bson.Raw) bson.M {
		switch name {
		case "find":
			return bson.M{"ok": 1, "cursor": bson.M{"ns": "shop.items", "id": int64(42), "firstBatch": bson.A{bson.M{"x": 1}}}}
		case "getMore":
			batches.Add(1)
			return bson.M{"ok": 1, "cursor": bson.M{"ns": "shop.items", "id": int64(0), "nextBatch": bson.A{bson.M{"x": 2}}}}
		default:
			return bson.M{"ok": 1}
		}
	}) + "/?directConnection=true"
	other := probeOnlyNode(t)
	initial := testListener + fmt.Sprintf(`write-target: first
switch-delay: 0s
targets:
  - {name: first, mode: parse, uri: %q}
  - {name: second, mode: parse, uri: %q}
`, source, other)
	l, save := runTestService(t, initial)
	client := serviceClient(t, l.listeners.app.address)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	find := func() *mongo.Cursor {
		t.Helper()
		cur, err := client.Database("shop").Collection("items").Find(ctx, bson.M{}, options.Find().SetBatchSize(1))
		if err != nil || !cur.Next(ctx) || !routing.TargetID(cur.ID()) {
			t.Fatal("missing first batch", err)
		}
		return cur
	}
	reload := func(data string) {
		t.Helper()
		save(data)
		if code, text := postConfig(l.listeners.admin.Addr().String(), l.current().adminToken); code != 200 {
			t.Fatal(code, text)
		}
	}
	cur := find()
	reload(strings.Replace(initial, "name: second", "name: second, priority: 10", 1))
	if !cur.Next(ctx) || cur.Current.Lookup("x").Int32() != 2 || batches.Load() != 1 {
		t.Fatal("reordered target lost cursor", cur.Err())
	}
	_ = cur.Close(ctx)
	cur = find()
	reload(testListener + fmt.Sprintf("switch-delay: 0s\ntargets: [{name: second, mode: parse, uri: %q}]\n", other))
	var cmd mongo.CommandError
	if cur.Next(ctx) || !errors.As(cur.Err(), &cmd) || cmd.Code != 43 || batches.Load() != 1 {
		t.Fatal("retired cursor sent to a replacement", cur.Err())
	}
	_ = cur.Close(ctx)
}
