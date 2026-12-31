//go:build unix

package network

// Research fixture only. See architecture/authenticated-cutover.md for the
// assumptions and missing production checks. No listener can enable this code.
import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

func newProofNode(t *testing.T, set string, marker int) *proofNode {
	t.Helper()
	creds := make(map[string]scram.StoredCredentials)
	for _, user := range []string{"app", "other"} {
		c, err := scram.SHA256.NewClient(user, proofPassword, "")
		if err != nil {
			t.Fatal(err)
		}
		creds[user], err = c.GetStoredCredentialsWithError(scram.KeyFactors{Salt: set + user + "-test-salt", Iters: 4096})
		if err != nil {
			t.Fatal(err)
		}
	}
	server, err := scram.SHA256.NewServer(func(user string) (scram.StoredCredentials, error) {
		if v, ok := creds[user]; ok {
			return v, nil
		}
		return scram.StoredCredentials{}, errors.New("unknown test principal")
	})
	if err != nil {
		t.Fatal(err)
	}
	n := &proofNode{}
	n.readNode = newSocketNode(t, 13, marker, set, func() wireAnswer {
		var conv *scram.ServerConversation
		var db string
		return func(name string, doc bson.Raw) bson.M {
			if name == "saslStart" || name == "saslContinue" {
				if name == "saslStart" {
					db, _ = doc.Lookup("$db").StringValueOK()
					conv = server.NewConversation()
				}
				_, payload, ok := doc.Lookup("payload").BinaryOK()
				if conv == nil || !ok {
					return bson.M{"ok": 0, "code": 18, "errmsg": "authentication failed"}
				}
				result, err := conv.Step(string(payload))
				if err != nil {
					return bson.M{"ok": 0, "code": 18, "errmsg": "authentication failed"}
				}
				if conv.Valid() {
					n.logins.Add(1)
				}
				return bson.M{"ok": 1, "conversationId": int32(1), "done": conv.Done(), "payload": []byte(result)}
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
	})
	return n
}

// Test a single mapping (admin, app) -> a dedicated parsed pool. These direct
// test addresses are not a production dialer for MongoDB URIs, SRV or TLS.
type proofRouter struct {
	data   *Routes
	auth   Routes
	status []byte
}

func (p *proofRouter) open(server *protocol.Server, session *protocol.Session) (func(context.Context, []byte) protocol.Response, func()) {
	var socket routedSocket
	authenticating, verified := -1, false
	return func(ctx context.Context, frame []byte) protocol.Response {
		name, _ := protocol.CommandName(frame)
		if protocol.IsHandshake(name) {
			// Simulate a server that declines speculation. The client specifies
			// SCRAM-SHA-256 explicitly and follows up with saslStart.
			b := &p.data.Backends[p.data.Plan.Writer()]
			return server.LiveHello(protocol.WithClient(ctx, b.Client), session, frame)
		}
		if verified {
			return p.data.execute(ctx, server, session, &socket, frame)
		}
		if name == "saslStart" && authenticating < 0 {
			authenticating = p.data.Plan.Writer()
		} else if name != "saslContinue" || authenticating < 0 {
			return server.CommandFailure(frame, name, 13, "authentication required")
		}
		reply := p.auth.send(ctx, server, session, &socket, authenticating, frame, name, time.Now())
		done, _ := protocol.ReplyDocument(reply.PrimaryReply(), false).Lookup("done").BooleanOK()
		if !protocol.AcceptedReply(reply.PrimaryReply()) || !done {
			return reply
		}
		status := p.auth.send(ctx, server, session, &socket, authenticating, p.status, "connectionStatus", time.Now())
		doc := protocol.ReplyDocument(status.PrimaryReply(), false)
		users, _ := doc.Lookup("authInfo", "authenticatedUsers").ArrayOK()
		entries, err := users.Values()
		user, _ := users.Lookup("0", "user").StringValueOK()
		db, _ := users.Lookup("0", "db").StringValueOK()
		if !protocol.AcceptedReply(status.PrimaryReply()) || err != nil || len(entries) != 1 || user != "app" || db != "admin" {
			socket.retireUpstream()
			authenticating = -1
			return server.CommandFailure(frame, name, 18, "unmapped principal")
		}
		verified = true
		if p.data.Backends[authenticating].Address == "" {
			socket.retireUpstream()
		}
		return reply
	}, socket.close
}

func TestAuthenticatedCutoverProof(t *testing.T) {
	a, b := newProofNode(t, "old", 11), newProofNode(t, "new", 22)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	connect := func(addr, user, db, password string) *mongo.Client {
		t.Helper()
		opts := options.Client().SetHosts([]string{addr}).SetDirect(true).SetMaxPoolSize(1).
			SetServerSelectionTimeout(2 * time.Second).SetRetryWrites(false).SetRetryReads(false)
		if user != "" {
			opts.SetAuth(options.Credential{AuthMechanism: "SCRAM-SHA-256", Username: user, AuthSource: db, Password: password})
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
	source := connect(a.addr, "", "", "") // handshake only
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
	router := &proofRouter{
		data:   &Routes{Plan: plan, Switchable: true, Timeout: 2 * time.Second, Backends: []Backend{{Client: source, Address: a.addr}, {Client: target}}},
		auth:   Routes{Backends: []Backend{{Address: a.addr}, {Address: b.addr}}},
		status: relayMessage(t, 101, 0, bson.D{{Key: "connectionStatus", Value: 1}, {Key: "$db", Value: "admin"}}),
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
	run(connect(addr, "other", "admin", proofPassword), "count", 0, "unmapped principal")
	run(connect(addr, "app", "other", proofPassword), "insert", 0, "unmapped principal")
	if a.operations.Load() != 1 || b.operations.Load() != 1 {
		t.Fatal("unmapped connection reached an application route")
	}
	if err := plan.Reload(ctx, changeWriter(s, 1), nil); err != nil {
		t.Fatal(err)
	}
	oldLogins, newLogins := a.logins.Load(), b.logins.Load()
	run(existing, "insert", 22, "")
	if a.logins.Load() != oldLogins || b.logins.Load() != newLogins {
		t.Fatal("existing connection reauthenticated")
	}
	run(connect(addr, "app", "admin", proofPassword), "insert", 22, "")
	run(connect(addr, "app", "admin", "wrong"), "count", 0, "authentication failed")
	run(connect(addr, "", "", ""), "insert", 0, "authentication required")
	if a.logins.Load() != oldLogins || b.logins.Load() != newLogins+1 || a.operations.Load() != 1 || b.operations.Load() != 3 {
		t.Fatal("unexpected authentication or application routing after switch")
	}
}
