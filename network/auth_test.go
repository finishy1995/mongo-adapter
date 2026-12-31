//go:build unix

package network

import (
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"finishy1995/mongo-adapter/auth"
	"finishy1995/mongo-adapter/protocol"
	"finishy1995/mongo-adapter/routing"

	"github.com/xdg-go/scram"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const proofPassword = "loopback-test-only"

// Model the source and destination with different salts, real SCRAM exchanges
// and an independent authenticated principal for each TCP connection.
type proofNode struct {
	*readNode
	logins, operations atomic.Int32
}

func TestSingleTargetLoginURI(t *testing.T) {
	for _, sourceMechanism := range []string{"", auth.SHA256, auth.SHA1} {
		mode := "parse"
		if sourceMechanism != "" {
			mode = "forward"
		}
		t.Run(mode+sourceMechanism, func(t *testing.T) {
			var node *readNode
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			user := auth.Principal{Username: "app", Database: "shop"}
			password := "s@lt:pass/?,=%"
			mechanisms := []string{"", auth.SHA256, auth.SHA1}
			if mode == "forward" {
				node = newProofNode(t, "old", 11, sourceMechanism).readNode
				password = proofPassword
				mechanisms = []string{"", sourceMechanism}
			} else {
				node = newReadNode(t, 13, 11, nil)
			}
			backend, err := mongo.Connect(ctx, options.Client().SetHosts([]string{node.addr}).SetDirect(true))
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Disconnect(ctx)
			plan, err := routing.New([]*routing.Target{{Name: "one"}}, routing.Selection{Writer: "one", Routes: []routing.Route{{Name: "one", Mode: mode, Effective: 100}}})
			if err != nil {
				t.Fatal(err)
			}
			store, err := auth.Open(filepath.Join(t.TempDir(), "users.json"))
			if err != nil {
				t.Fatal(err)
			}
			router := &Routes{Plan: plan, Auth: store, Backends: []*Backend{{Client: backend}}}
			if mode == "forward" {
				router.Backends[0].Address = node.addr
			}
			if err := router.SetUser(ctx, user, password); err != nil {
				t.Fatal(err)
			}
			addr := startLoopbackServer(t, &Server{Routes: router})
			for _, mechanism := range mechanisms {
				uri := "mongodb://" + url.UserPassword(user.Username, password).String() + "@" + addr + "/shop?directConnection=true&retryWrites=false"
				if mechanism != "" {
					uri += "&authMechanism=" + mechanism
				}
				c, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
				if err != nil {
					t.Fatal("invalid credential URI")
				}
				doc, err := c.Database("shop").RunCommand(ctx, bson.D{{Key: "count", Value: "orders"}}).Raw()
				_ = c.Disconnect(ctx)
				if n, _ := doc.Lookup("n").AsInt64OK(); err != nil || n != 11 {
					t.Fatal(mode, mechanism, err)
				}
			}
			relay := &testRelay{addr: addr}
			conn := splitSocket(t, relay)
			for _, cmd := range []string{"find", "insert", "getMore", "killCursors", "ping", "endSessions", "connectionStatus"} {
				if d := askSplit(t, conn, splitQuery(t, 19, cmd)); d.Lookup("code").Int32() != 13 {
					t.Fatal(cmd, d)
				}
			}
			if mode == "parse" {
				login := beginLogin(t, conn, user, password)
				if d := askSplit(t, conn, login); d.Lookup("done").Boolean() != true {
					t.Fatal("login failed")
				}
				if d := askSplit(t, conn, splitQuery(t, 20, "logout")); d.Lookup("ok").Int32() != 1 {
					t.Fatal(d)
				}
				if d := askSplit(t, conn, splitQuery(t, 21, "count")); d.Lookup("code").Int32() != 13 {
					t.Fatal("logged out user accepted")
				}
			}
			// An unauthenticated fire-and-forget packet must never be sent.
			before := node.calls.Load()
			write := splitQuery(t, 22, "insert", bson.E{Key: "documents", Value: bson.A{bson.M{"x": 1}}})
			write[protocol.HeaderSize] = 2
			if _, err := conn.Write(write); err != nil {
				t.Fatal(err)
			}
			if _, err := readWire(conn); err == nil || node.calls.Load() != before {
				t.Fatal("unacknowledged unauthorized write")
			}
		})
	}
}

// Stop between the two SASL commands so a test can change the active route.
func beginLogin(t *testing.T, conn net.Conn, p auth.Principal, password string) []byte {
	t.Helper()
	client, err := scram.SHA256.NewClient(p.Username, password, "")
	if err != nil {
		t.Fatal(err)
	}
	c := client.NewConversation()
	first, err := c.Step("")
	if err != nil {
		t.Fatal(err)
	}
	frame := relayMessage(t, 70, 0, bson.D{{Key: "saslStart", Value: 1}, {Key: "mechanism", Value: auth.SHA256}, {Key: "payload", Value: []byte(first)}, {Key: "$db", Value: p.Database}})
	reply := askSplit(t, conn, frame)
	_, challenge, ok := reply.Lookup("payload").BinaryOK()
	if !ok {
		t.Fatal("missing challenge")
	}
	last, err := c.Step(string(challenge))
	if err != nil {
		t.Fatal(err)
	}
	return relayMessage(t, 71, 0, bson.D{{Key: "saslContinue", Value: 1}, {Key: "conversationId", Value: reply.Lookup("conversationId").Int32()}, {Key: "payload", Value: []byte(last)}, {Key: "$db", Value: p.Database}})
}

func newProofNode(t *testing.T, set string, marker int, mechanism string) *proofNode {
	t.Helper()
	hash, wire := scram.SHA256, 13
	if mechanism == auth.SHA1 {
		hash, wire = scram.SHA1, 6
	}
	creds := make(map[string]scram.StoredCredentials)
	for _, user := range []string{"app", "other"} {
		password := proofPassword
		if mechanism == auth.SHA1 {
			password = fmt.Sprintf("%x", md5.Sum([]byte(user+":mongo:"+password)))
		}
		c, err := hash.NewClient(user, password, "")
		if err != nil {
			t.Fatal(err)
		}
		creds[user], err = c.GetStoredCredentialsWithError(scram.KeyFactors{Salt: set + user + "-test-salt", Iters: 4096})
		if err != nil {
			t.Fatal(err)
		}
	}
	server, err := hash.NewServer(func(user string) (scram.StoredCredentials, error) {
		if v, ok := creds[user]; ok {
			return v, nil
		}
		return scram.StoredCredentials{}, errors.New("unknown test principal")
	})
	if err != nil {
		t.Fatal(err)
	}
	n := &proofNode{}
	n.readNode = newSocketNode(t, wire, marker, set, func() wireAnswer {
		var conv *scram.ServerConversation
		var db string
		return func(name string, doc bson.Raw) bson.M {
			if name == "saslStart" || name == "saslContinue" {
				if name == "saslStart" {
					if doc.Lookup("mechanism").StringValue() != mechanism {
						return bson.M{"ok": 0, "code": 18, "errmsg": "wrong mechanism"}
					}
					db, _ = doc.Lookup("$db").StringValueOK()
					conv = server.NewConversation()
				}
				_, payload, ok := doc.Lookup("payload").BinaryOK()
				if conv == nil || !ok {
					return bson.M{"ok": 0, "code": 18, "errmsg": "authentication failed"}
				}
				// Older servers require a final empty exchange.
				if mechanism == auth.SHA1 && conv.Valid() && len(payload) == 0 {
					return bson.M{"ok": 1, "conversationId": int32(1), "done": true, "payload": []byte{}}
				}
				result, err := conv.Step(string(payload))
				if err != nil {
					return bson.M{"ok": 0, "code": 18, "errmsg": "authentication failed"}
				}
				if conv.Valid() {
					n.logins.Add(1)
				}
				return bson.M{"ok": 1, "conversationId": int32(1), "done": conv.Done() && mechanism != auth.SHA1, "payload": []byte(result)}
			}
			if conv == nil || !conv.Valid() {
				return bson.M{"ok": 0, "code": 13, "errmsg": "not authorized"}
			}
			if name == "connectionStatus" {
				users := bson.A{bson.M{"user": conv.Username(), "db": db}}
				return bson.M{"ok": 1, "authInfo": bson.M{"authenticatedUsers": users}}
			}
			n.operations.Add(1)
			return nil
		}
	}, mechanism)
	return n
}

func TestAuthenticatedCutover(t *testing.T) {
	a, b := newProofNode(t, "old", 11, auth.SHA256), newProofNode(t, "new", 22, auth.SHA256)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	connect := func(addr, user, db, password string) *mongo.Client {
		t.Helper()
		opts := options.Client().SetHosts([]string{addr}).SetDirect(true).SetMaxPoolSize(1).
			SetServerSelectionTimeout(2 * time.Second).SetRetryWrites(false).SetRetryReads(false)
		if user != "" {
			opts.SetAuth(options.Credential{Username: user, AuthSource: db, Password: password})
		}
		client, err := mongo.Connect(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			stop, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			_ = client.Disconnect(stop)
		})
		return client
	}
	rs, err := MonitorReplicaSet(ctx, []string{a.addr}, "old", func(addr string) bool { return addr == a.addr })
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	target := connect(b.addr, "app", "admin", proofPassword)
	s := routing.Selection{Writer: "old", Routes: []routing.Route{
		{Name: "old", Mode: "forward"}, {Name: "new", Mode: "parse", Effective: 100},
	}}
	plan, err := routing.New([]*routing.Target{{Name: "old"}, {Name: "new", Writable: func(ctx context.Context) error {
		return target.Ping(ctx, nil)
	}}}, s)
	if err != nil {
		t.Fatal(err)
	}
	store, err := auth.Open(filepath.Join(t.TempDir(), "users.json"))
	if err != nil {
		t.Fatal(err)
	}
	router := &Routes{Auth: store, Plan: plan, Expose: "proxy:27017", Timeout: 2 * time.Second, Backends: []*Backend{
		{Client: rs.ControlClient(), Address: a.addr, ReplicaSet: rs}, {Client: target},
	}}
	principal := auth.Principal{Username: "app", Database: "admin"}
	if err := router.SetUser(ctx, principal, proofPassword); err != nil {
		t.Fatal(err)
	}
	if err := router.SetUser(ctx, principal, "wrong"); err != auth.ErrLogin {
		t.Fatal("wrong source password enrolled", err)
	}
	addr := startLoopbackServer(t, &Server{Routes: router})
	run := func(c *mongo.Client, name string, want int32, wantError string) {
		t.Helper()
		cmd := bson.D{{Key: name, Value: "orders"}}
		if name == "insert" {
			cmd = append(cmd, bson.E{Key: "documents", Value: bson.A{bson.M{"x": 1}}})
		}
		doc, err := c.Database("shop").RunCommand(ctx, cmd).Raw()
		n, _ := doc.Lookup("n").AsInt64OK()
		if wantError != "" {
			if err == nil || !strings.Contains(err.Error(), wantError) {
				t.Fatalf("expected %q, got %v", wantError, err)
			}
		} else if err != nil || n != int64(want) {
			t.Fatal(name, n, want, err)
		}
	}
	existing := connect(addr, "app", "admin", proofPassword)
	run(existing, "insert", 11, "")
	run(existing, "count", 22, "")
	run(connect(addr, "", "", ""), "count", 0, "authentication required")
	run(connect(addr, "app", "admin", "wrong"), "insert", 0, "authentication failed")
	run(connect(addr, "other", "admin", proofPassword), "count", 0, "authentication failed")
	run(connect(addr, "app", "other", proofPassword), "insert", 0, "authentication failed")
	if a.operations.Load() != 1 || b.operations.Load() != 1 {
		t.Fatal("unmapped connection reached an application route")
	}
	pending := splitSocket(t, &testRelay{addr: addr})
	last := beginLogin(t, pending, principal, proofPassword)
	tx := splitSocket(t, &testRelay{addr: addr})
	if d := askSplit(t, tx, txnFrame(t, 40, "find", 1, true)); d.Lookup("code").Int32() != 13 {
		t.Fatal("anonymous transaction admitted")
	}
	askSplit(t, tx, beginLogin(t, tx, principal, proofPassword))
	if d := askSplit(t, tx, txnFrame(t, 41, "find", 1, true)); d.Lookup("n").Int32() != 11 {
		t.Fatal("authenticated transaction missed the source")
	}
	next := changeWriter(s, 1)
	next.Delay = 300 * time.Millisecond
	done := make(chan error, 1)
	go func() { done <- plan.Reload(ctx, next, nil) }()
	routeWait(t, plan, func(st routing.Status) bool { return st.SwitchingTo == "new" })
	if d := askSplit(t, tx, txnFrame(t, 42, "commitTransaction", 1, false)); d.Lookup("code").Int32() != 251 {
		t.Fatal("old transaction continued")
	}
	if _, err := tx.Write(txnFrame(t, 43, "find", 2, true)); err != nil {
		t.Fatal(err)
	}
	routeWait(t, plan, func(st routing.Status) bool { return st.Waiting == 1 })
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if d := splitReply(t, tx, 43); d.Lookup("n").Int32() != 22 {
		t.Fatal("new transaction lost its login during cutover")
	}
	if d := askSplit(t, pending, last); d.Lookup("code").Int32() != 18 {
		t.Fatal("partial source login moved to target")
	}
	if d := askSplit(t, pending, splitQuery(t, 72, "insert")); d.Lookup("code").Int32() != 13 {
		t.Fatal("partial login authorized traffic")
	}
	oldLogins, newLogins := a.logins.Load(), b.logins.Load()
	run(existing, "insert", 22, "")
	if a.logins.Load() != oldLogins || b.logins.Load() != newLogins {
		t.Fatal("existing connection reauthenticated")
	}
	fresh := connect(addr, "app", "admin", proofPassword)
	run(fresh, "insert", 22, "")
	run(connect(addr, "app", "admin", "wrong"), "count", 0, "authentication failed")
	run(connect(addr, "", "", ""), "insert", 0, "authentication required")
	if a.logins.Load() != oldLogins || b.logins.Load() != newLogins || a.operations.Load() != 2 || b.operations.Load() != 4 {
		t.Fatal("unexpected authentication or application routing after switch")
	}
	residual := changeWriter(s, 1)
	residual.Routes[0].Effective, residual.Routes[1].Effective = 100, 0
	if err := plan.Reload(ctx, residual, nil); err != nil {
		t.Fatal(err)
	}
	run(existing, "count", 11, "")
	run(fresh, "count", 22, "")
	if plan.Targets[0].Fallbacks.Load() != 1 || plan.Targets[0].Reads.Load() != 1 ||
		plan.Targets[1].Reads.Load() != 2 || a.logins.Load() != oldLogins {
		t.Fatal("fresh login attempted to use a raw connection")
	}
	if err := router.SetUser(ctx, principal, "rotated"); err != nil {
		t.Fatal(err)
	}
	run(existing, "insert", 0, "authentication required")
	run(connect(addr, "app", "admin", proofPassword), "count", 0, "authentication failed")
	rotated := connect(addr, "app", "admin", "rotated")
	run(rotated, "count", 22, "")
	if err := store.Delete(principal); err != nil {
		t.Fatal(err)
	}
	run(rotated, "insert", 0, "authentication required")
	if a.operations.Load() != 3 || b.operations.Load() != 6 {
		t.Fatal("revoked account accepted")
	}
}

func TestRevokeHeldWrite(t *testing.T) {
	a, b := newReadNode(t, 13, 11, nil), newReadNode(t, 13, 22, nil)
	s := routing.Selection{Writer: "a", Routes: []routing.Route{{Name: "a", Mode: "parse", Effective: 100}, {Name: "b", Mode: "parse"}}}
	p, err := routing.New([]*routing.Target{{Name: "a"}, {Name: "b", Writable: func(context.Context) error { return nil }}}, s)
	if err != nil {
		t.Fatal(err)
	}
	store, err := auth.Open(filepath.Join(t.TempDir(), "users.json"))
	if err != nil {
		t.Fatal(err)
	}
	r := &Routes{Plan: p, Auth: store}
	for _, node := range []*readNode{a, b} {
		c, err := mongo.Connect(t.Context(), options.Client().SetHosts([]string{node.addr}).SetDirect(true))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Disconnect(t.Context())
		r.Backends = append(r.Backends, &Backend{Client: c})
	}
	user := auth.Principal{Username: "app", Database: "admin"}
	if err := r.SetUser(t.Context(), user, proofPassword); err != nil {
		t.Fatal(err)
	}
	relay := &testRelay{addr: startLoopbackServer(t, &Server{Routes: r})}
	conn := splitSocket(t, relay)
	askSplit(t, conn, beginLogin(t, conn, user, proofPassword))
	next := changeWriter(s, 1)
	next.Delay = 400 * time.Millisecond
	done := make(chan error, 1)
	go func() { done <- p.ForceReload(t.Context(), next, nil) }()
	routeWait(t, p, func(st routing.Status) bool { return st.SwitchingTo == "b" })
	if _, err := conn.Write(splitQuery(t, 88, "insert")); err != nil {
		t.Fatal(err)
	}
	routeWait(t, p, func(st routing.Status) bool { return st.Waiting == 1 })
	if err := store.Delete(user); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if d := splitReply(t, conn, 88); d.Lookup("code").Int32() != 13 || a.calls.Load()+b.calls.Load() != 0 || p.Status().InFlight != 0 {
		t.Fatal("force bypassed revocation")
	}
}

// Each mock server uses its own SCRAM salt. connectionStatus exposes the
// authenticated upstream user, so an anonymous or shared-pool fallback fails.
func TestInheritedTargetCredentials(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "users.json")
	store, err := auth.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	users := []auth.Principal{{Username: "app", Database: "shop"}, {Username: "other", Database: "shop"}}
	for _, user := range users {
		if err := store.Set(user, proofPassword, ""); err != nil {
			t.Fatal(err)
		}
	}
	store, err = auth.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	writer := newProofNode(t, "writer", 11, auth.SHA256)
	reader := newProofNode(t, "reader", 22, auth.SHA1)
	routes := []routing.Route{
		{Name: "one", Mode: "parse", URI: "mongodb://" + writer.addr + "/?directConnection=true"},
		{Name: "two", Mode: "parse", URI: "mongodb://" + reader.addr + "/?directConnection=true&authMechanism=SCRAM-SHA-1", Effective: 100},
	}
	plan, err := routing.New([]*routing.Target{{Name: "one"}, {Name: "two"}}, routing.Selection{Writer: "one", Routes: routes})
	if err != nil {
		t.Fatal(err)
	}
	router := &Routes{Plan: plan, Auth: store, Timeout: 3 * time.Second}
	for _, spec := range routes {
		b := &Backend{}
		if err := b.ConnectParsed(ctx, spec, store); err != nil {
			t.Fatal(err)
		}
		defer b.Client.Disconnect(ctx)
		defer b.CloseAccounts(true)
		router.Backends = append(router.Backends, b)
	}
	relay := &testRelay{addr: startLoopbackServer(t, &Server{Routes: router})}
	login := func(user auth.Principal) net.Conn {
		c := splitSocket(t, relay)
		if d := askSplit(t, c, beginLogin(t, c, user, proofPassword)); !d.Lookup("done").Boolean() {
			t.Fatal(d)
		}
		return c
	}
	one, two := login(users[0]), login(users[1])
	for i, c := range []net.Conn{one, two, one} {
		got, ok := protocol.AuthenticatedUser(askSplit(t, c, splitQuery(t, 2, "connectionStatus")))
		if !ok || got != users[i%2] {
			t.Fatal("mixed writer identities", got)
		}
		if d := askSplit(t, c, splitQuery(t, 3, "count")); d.Lookup("n").Int32() != 22 {
			t.Fatal("reader missed login", d)
		}
	}
	if writer.logins.Load() != 2 || reader.logins.Load() != 2 {
		t.Fatal("per-user pools were not reused")
	}
	if d := askSplit(t, one, txnFrame(t, 4, "find", 1, true)); d.Lookup("n").Int32() != 11 {
		t.Fatal(d)
	}
	if d := askSplit(t, two, txnFrame(t, 5, "commitTransaction", 1, false)); d.Lookup("code").Int32() != 251 {
		t.Fatal("another account completed a transaction", d)
	}
	if d := askSplit(t, login(users[0]), txnFrame(t, 6, "commitTransaction", 1, false)); d.Lookup("n").Int32() != 11 {
		t.Fatal("cross-socket transaction lost", d)
	}
	if err := store.Set(users[0], "changed", ""); err != nil {
		t.Fatal(err)
	}
	for _, b := range router.Backends {
		b.CloseAccounts(false)
		b.accounts.mu.Lock()
		n := len(b.accounts.clients)
		b.accounts.mu.Unlock()
		if n != 1 {
			t.Fatal("wrong number of surviving pools", n)
		}
	}
	if d := askSplit(t, one, splitQuery(t, 7, "insert")); d.Lookup("code").Int32() != 13 {
		t.Fatal("revoked session survived")
	}
}

func TestTargetCredentialPriority(t *testing.T) {
	ctx := t.Context()
	store, err := auth.Open(filepath.Join(t.TempDir(), "users.json"))
	if err != nil {
		t.Fatal(err)
	}
	p := auth.Principal{Username: "app", Database: "shop"}
	if err := store.Set(p, "different-source-password", ""); err != nil {
		t.Fatal(err)
	}
	n := newProofNode(t, "test", 11, auth.SHA256)
	for _, tc := range []struct {
		spec routing.Route
		want auth.Principal
	}{
		{routing.Route{URI: "mongodb://other:" + proofPassword + "@" + n.addr + "/?directConnection=true&authSource=reports"}, auth.Principal{Username: "other", Database: "reports"}},
		{routing.Route{URI: "mongodb://app:wrong@" + n.addr + "/db?directConnection=true", Username: "other", Password: proofPassword}, auth.Principal{Username: "other", Database: "db"}},
		{routing.Route{URI: "mongodb://" + n.addr + "/?directConnection=true&authSource=custom", Password: proofPassword}, auth.Principal{Username: "app", Database: "custom"}},
	} {
		b := &Backend{}
		if err := b.ConnectParsed(ctx, tc.spec, store); err != nil {
			t.Fatal(err)
		}
		defer b.Client.Disconnect(ctx)
		defer b.CloseAccounts(true)
		client, err := b.applicationClient(ctx, store.Lookup(p))
		if err != nil {
			t.Fatal(err)
		}
		doc, err := client.Database("admin").RunCommand(ctx, bson.D{{Key: "connectionStatus", Value: 1}}).Raw()
		got, ok := protocol.AuthenticatedUser(doc)
		if err != nil || !ok || got != tc.want {
			t.Fatal("target credential precedence", got, err)
		}
	}
}

func TestInheritedCutover(t *testing.T) {
	ctx := t.Context()
	store, err := auth.Open(filepath.Join(t.TempDir(), "users.json"))
	if err != nil {
		t.Fatal(err)
	}
	forward := newProofNode(t, "legacy", 11, auth.SHA256)
	parsed := newProofNode(t, "current", 22, auth.SHA256)
	raw, err := mongo.Connect(ctx, options.Client().SetHosts([]string{forward.addr}).SetDirect(true))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Disconnect(ctx)
	s := routing.Selection{Writer: "parsed", Routes: []routing.Route{
		{Name: "raw", Mode: "forward"},
		{Name: "parsed", Mode: "parse", URI: "mongodb://" + parsed.addr + "/?directConnection=true", Effective: 100},
	}}
	b := &Backend{}
	if err := b.ConnectParsed(ctx, s.Routes[1], store); err != nil {
		t.Fatal(err)
	}
	defer b.Client.Disconnect(ctx)
	defer b.CloseAccounts(true)
	writable := func(context.Context) error { return nil }
	p, err := routing.New([]*routing.Target{{Name: "raw", Writable: writable}, {Name: "parsed", Writable: writable}}, s)
	if err != nil {
		t.Fatal(err)
	}
	router := &Routes{Plan: p, Auth: store, Timeout: time.Second, Backends: []*Backend{{Address: forward.addr, Client: raw}, b}}
	user := auth.Principal{Username: "app", Database: "shop"}
	if err := router.SetUser(ctx, user, proofPassword); err != nil {
		t.Fatal(err)
	}
	relay := &testRelay{addr: startLoopbackServer(t, &Server{Routes: router})}
	if err := p.Reload(ctx, changeWriter(s, 0), nil); err != nil {
		t.Fatal(err)
	}
	conn := splitSocket(t, relay)
	if d := askSplit(t, conn, beginLogin(t, conn, user, proofPassword)); !d.Lookup("done").Boolean() {
		t.Fatal(d)
	}
	if d := askSplit(t, conn, splitQuery(t, 80, "insert")); d.Lookup("n").Int32() != 11 {
		t.Fatal(d)
	}
	// The enrolled credential authenticates the socket on the parsed
	// deployment, which has an independent SCRAM salt.
	if err := p.Reload(ctx, s, nil); err != nil {
		t.Fatal(err)
	}
	if d := askSplit(t, conn, splitQuery(t, 81, "insert")); d.Lookup("n").Int32() != 22 {
		t.Fatal(d)
	}
	if got, ok := protocol.AuthenticatedUser(askSplit(t, conn, splitQuery(t, 82, "connectionStatus"))); !ok || got != user {
		t.Fatal(got)
	}
	if parsed.logins.Load() != 1 || forward.operations.Load() != 1 || parsed.operations.Load() != 1 {
		t.Fatal("login reuse or dispatch failed")
	}
}
