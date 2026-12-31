package network

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"finishy1995/mongo-adapter/auth"
	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// One login per downstream socket. Never move a SASL conversation or a raw
// login to another TCP connection. A verified account survives promotion.
type loginState struct {
	account *auth.Account
	raw     bool
	pending *loginAttempt
}

type loginAttempt struct {
	writer  *Backend
	db      string
	id      int32
	local   *auth.Conversation
	version uint64
	steps   int
}

func (b *Backend) sourceID() string {
	hash := sha256.Sum256([]byte(b.Address))
	return hex.EncodeToString(hash[:])
}

// SetUser is called only from the authenticated admin endpoint. A raw source
// is the password authority while it owns writes. Check the administrator's
// supplied credential there before enrolling it for the parsed destination.
func (r *Routes) SetUser(ctx context.Context, p auth.Principal, password string) error {
	if !p.Valid() || password == "" || len(password) > 4096 {
		return auth.ErrInvalid
	}
	i := r.Plan.Writer()
	b := r.Backends[i]
	var source string
	if b.Address != "" {
		if b.verifySource(ctx, p, password) != nil || r.Plan.Writer() != i {
			return auth.ErrLogin
		}
		source = b.sourceID()
	}
	return r.Auth.Set(p, password, source)
}

func (b *Backend) verifySource(ctx context.Context, p auth.Principal, password string) error {
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addr := b.Address
	if b.ReplicaSet != nil {
		var err error
		addr, _, err = b.ReplicaSet.selectPrimary(check)
		if err != nil {
			return auth.ErrLogin
		}
	}
	opts := options.Client().SetHosts([]string{addr}).SetDirect(true).SetRetryWrites(false).SetRetryReads(false).
		SetAuth(options.Credential{Username: p.Username, Password: password, AuthSource: p.Database})
	client, err := mongo.Connect(check, opts)
	if err != nil {
		return auth.ErrLogin
	}
	defer client.Disconnect(check)
	doc, err := client.Database("admin").RunCommand(check, bson.D{{Key: "connectionStatus", Value: 1}}).Raw()
	got, ok := protocol.AuthenticatedUser(doc)
	if err != nil || !ok || got != p {
		return auth.ErrLogin
	}
	return nil
}

func clearLogin(session *protocol.Session, socket *routedSocket) {
	socket.retireUpstream()
	socket.login = loginState{}
	session.Close()
	session.SetContext(nil)
}

func denyLogin(server *protocol.Server, session *protocol.Session, socket *routedSocket, frame []byte, name string, code int32) protocol.Response {
	clearLogin(session, socket)
	if name == "" || len(frame) == 0 || protocol.NoReply(frame) {
		return protocol.Response{}
	}
	message := "authentication required"
	if code == 18 {
		message = "authentication failed"
	}
	return server.CommandFailure(frame, name, code, message)
}

// Gate every application path before read selection, cursor lookup, observation
// or writer admission. The only pre-login commands are discovery and SASL.
func (r *Routes) login(ctx context.Context, server *protocol.Server, session *protocol.Session, socket *routedSocket, frame []byte, name string) (protocol.Response, bool) {
	state := &socket.login
	if !protocol.IsHandshake(name) && name != "saslStart" && name != "saslContinue" && name != "logout" {
		if !r.Auth.Active(state.account) || name == "authenticate" || name == "getnonce" || name == "$query" || name == "query" {
			return denyLogin(server, session, socket, frame, name, 13), true
		}
		return protocol.Response{}, false
	}
	cmd, ok := protocol.InspectLogin(frame, name)
	if !ok {
		return denyLogin(server, session, socket, frame, name, 18), true
	}
	i := r.Plan.Writer()
	b := r.Backends[i]
	call, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if protocol.IsHandshake(name) {
		return server.LoginHello(protocol.WithClient(call, b.Client), frame, cmd, b.Address != "", true), true
	}
	if name == "logout" {
		if !r.Auth.Active(state.account) {
			return denyLogin(server, session, socket, frame, name, 13), true
		}
		clearLogin(session, socket)
		return server.LoginReply(frame, name, bson.M{"ok": 1}), true
	}
	if name == "saslStart" {
		clearLogin(session, socket)
		state.pending = &loginAttempt{writer: b, db: cmd.Database, id: 1, version: r.Auth.Version()}
	} else if a := state.pending; a == nil || a.writer != b || a.id != cmd.ID || a.db != cmd.Database {
		return denyLogin(server, session, socket, frame, name, 18), true
	}
	var reply protocol.Response
	if b.Address != "" {
		reply, ok = r.sourceLogin(call, server, socket, b, frame, cmd)
	} else {
		reply, ok = r.localLogin(server, state, frame, cmd)
	}
	if !ok || r.Plan.Writer() != i {
		return denyLogin(server, session, socket, frame, name, 18), true
	}
	return reply, true
}

func (r *Routes) localLogin(server *protocol.Server, state *loginState, frame []byte, cmd protocol.LoginCommand) (protocol.Response, bool) {
	a := state.pending
	var out []byte
	var err error
	if cmd.Name == "saslStart" {
		a.local, out, err = r.Auth.Start(cmd.Database, cmd.Mechanism, cmd.Payload)
	} else if a.local != nil {
		state.account, out, err = a.local.Finish(cmd.Payload)
		state.pending = nil
	} else {
		return protocol.Response{}, false
	}
	if err != nil {
		return protocol.Response{}, false
	}
	return server.LoginReply(frame, cmd.Name, bson.M{"ok": 1, "conversationId": a.id, "payload": out, "done": state.account != nil}), true
}

var (
	sourceHello     = protocol.LoginProbe("isMaster")
	identityRequest = protocol.LoginProbe("connectionStatus")
)

func (r *Routes) sourceLogin(ctx context.Context, server *protocol.Server, socket *routedSocket, b *Backend, frame []byte, cmd protocol.LoginCommand) (protocol.Response, bool) {
	a := socket.login.pending
	a.steps++
	if a.steps > 3 || a.steps > 1 && socket.conn == nil {
		return protocol.Response{}, false
	}
	if a.steps == 1 {
		hello := socket.forward(ctx, server, b, sourceHello, "isMaster", time.Now())
		if hello.More || !protocol.AcceptedReply(hello.PrimaryReply()) {
			return protocol.Response{}, false
		}
	}
	resp := socket.receive(ctx, server, frame, cmd.Name, time.Now(), b)
	raw := resp.PrimaryReply()
	doc := protocol.ReplyDocument(raw, false)
	done, valid := doc.Lookup("done").BooleanOK()
	id, hasID := doc.Lookup("conversationId").Int32OK()
	if resp.More || !protocol.AcceptedReply(raw) || !valid || !hasID || a.steps > 1 && id != a.id {
		return protocol.Response{}, false
	}
	if !done {
		a.id = id
		return resp, true
	}
	// Never trust a username from hello or a client-supplied BSON field.
	status := socket.receive(ctx, server, identityRequest, "connectionStatus", time.Now(), b)
	p, ok := protocol.AuthenticatedUser(protocol.ReplyDocument(status.PrimaryReply(), false))
	account := r.Auth.Lookup(p)
	if !ok || status.More || a.steps < 2 || p.Database != a.db || account == nil || a.version != r.Auth.Version() {
		return protocol.Response{}, false
	}
	// A parsed writer may have enrolled this user before the forward
	// endpoint was added. Check the enrollment against the new authority
	// too, so sharing a username alone never confers access.
	if account.Forward != b.sourceID() {
		password, err := r.Auth.Credential(account)
		if err != nil || b.verifySource(ctx, p, password) != nil || !r.Auth.Active(account) {
			return protocol.Response{}, false
		}
	}
	socket.login = loginState{account: account, raw: true}
	return resp, true
}
