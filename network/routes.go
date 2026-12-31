package network

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"time"

	"finishy1995/mongo-adapter/auth"
	"finishy1995/mongo-adapter/protocol"
	"finishy1995/mongo-adapter/routing"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

// Routes is immutable after publication. Unchanged backends are shared.
type Routes struct {
	Auth     *auth.Store
	Plan     *routing.Plan
	Backends []*Backend
	Expose   string
	Timeout  time.Duration
	Observe  func(string, []byte)
	Native   *NativeCursors
}

type Backend struct {
	ID       uint64
	accounts *accountClients
	Client   *mongo.Client
	Cursors  routing.Cursors
	// A forward backend additionally owns one wire connection per client.
	Address    string
	ReplicaSet *ReplicaSet
	Lifetime   context.Context
}

type routedSocket struct {
	store        *auth.Store
	upstream     *Backend
	reselect     bool
	login        loginState
	conn         net.Conn
	stop         func() bool
	endRetryScan func()
	stream       *Backend
	streamName   string
	expose       string
}

func (d *routedSocket) close() {
	if d.endRetryScan != nil {
		d.endRetryScan()
		d.endRetryScan = nil
	}
	d.retireUpstream()
}

func (d *routedSocket) retireUpstream() {
	d.login.raw = false
	d.upstream = nil
	if d.stop != nil {
		d.stop()
		d.stop = nil
	}
	if d.conn != nil {
		_ = d.conn.Close()
		d.conn = nil
	}
	d.stream, d.streamName = nil, ""
}

func (r *Routes) open(server *protocol.Server, session *protocol.Session) (func(context.Context, []byte) protocol.Response, func()) {
	return RouteSource(func() (*Routes, func()) { return r, func() {} }).open(server, session)
}

func (d *routedSocket) accountID() string {
	if d.login.account == nil {
		return ""
	}
	return string(d.login.account.Modern.Salt)
}

type driverCursor struct{ *mongo.Cursor }

func (c driverCursor) Document() bson.Raw { return c.Current }

func (r *Routes) cursorIndex(id int64) int {
	// The original slot is a hint. A reorder or membership change can
	// move the same pool to a different slot.
	hint := int(uint64(id) >> 40 & 255)
	if hint < len(r.Backends) && r.Backends[hint].Cursors.Has(id) {
		return hint
	}
	for i, backend := range r.Backends {
		if backend.Cursors.Has(id) {
			return i
		}
	}
	return len(r.Backends)
}

func (r *Routes) cursorOwner(id int64) *routing.Cursors {
	i := r.cursorIndex(id)
	if i >= len(r.Backends) {
		return nil
	}
	return &r.Backends[i].Cursors
}

func (r *Routes) parsedRead(ctx context.Context, i int, c protocol.RoutedCommand, account *auth.Account) []byte {
	if i >= len(r.Backends) {
		return c.ReadReply(routing.ReadError(43, "cursor not found"), 0)
	}
	b := r.Backends[i]
	var doc bson.Raw
	var offset int32
	var err error
	ctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	client, err := b.applicationClient(ctx, account)
	if err != nil {
		return c.ReadReply(routing.ReadError(18, "target authentication failed"), 0)
	}
	db := client.Database(c.Database)
	switch c.Name {
	case "find", "aggregate", "getMore":
		doc, offset, err = b.Cursors.Batch(ctx, c, uint64(i), func() (routing.Cursor, error) {
			cur, err := db.RunCommandCursor(ctx, c.BSON)
			return driverCursor{cur}, err
		})
	default:
		doc, err = db.RunCommand(ctx, c.BSON).Raw()
		if len(doc) > 0 {
			doc, err = routing.ReadResult(doc), nil
		}
	}
	if err != nil {
		var server mongo.CommandError
		if errors.As(err, &server) && len(server.Raw) > 0 {
			doc = routing.ReadResult(server.Raw)
		} else {
			doc = routing.ReadError(6, "target read failed")
		}
	}
	return c.ReadReply(doc, offset)
}

// Only a fully inspected read is eligible for another target. Unknown commands,
// DDL, writes in pipelines and legacy writes all take the writer admission path.
func (r *Routes) execute(ctx context.Context, server *protocol.Server, session *protocol.Session, socket *routedSocket, frame []byte) protocol.Response {
	again := socket.reselect
	socket.reselect = false
	start := time.Now()
	name, _ := protocol.CommandName(frame)
	if protocol.IsHandshake(name) {
		socket.expose = r.Expose
		ctx = protocol.WithExposure(ctx, r.Expose)
	}
	if r.Auth != nil {
		if resp, handled := r.login(ctx, server, session, socket, frame, name); handled {
			return resp
		}
	}
	if len(frame) == 0 {
		if socket.stream != nil {
			return socket.receive(ctx, server, nil, socket.streamName, start, socket.stream)
		}
		return server.Execute(ctx, session, nil) // exhaust owns its original client
	}
	// A single raw endpoint can still negotiate native authentication.
	// No SASL frame ever reaches a shared parsed pool.
	if r.Auth == nil && len(r.Backends) == 1 && r.Backends[0].Address != "" &&
		(protocol.IsHandshake(name) || name == "saslStart" || name == "saslContinue" || name == "logout") {
		if _, ok := protocol.InspectLogin(frame, name); !ok {
			return server.CommandFailure(frame, name, 18, "invalid authentication command")
		}
		return r.send(ctx, server, session, socket, 0, frame, name, start)
	}
	command, ok := protocol.InspectLiveCommand(frame)
	if !ok {
		return server.CommandFailure(frame, name, 20, "unsupported command, authentication or invalid transaction metadata")
	}
	if command.Retryable && command.Session == nil {
		return server.CommandFailure(frame, name, 9, "retryable command requires a session UUID")
	}
	if command.Retryable && socket.endRetryScan == nil {
		socket.endRetryScan = r.Plan.ObserveSafety(routing.RetryableWrites)
	}
	if !again && r.Observe != nil {
		r.Observe(name, frame)
	}
	if command.Transaction {
		return r.transaction(ctx, server, session, socket, frame, name, start, command)
	}
	if binary.LittleEndian.Uint32(frame[12:]) == uint32(protocol.OP_KILL_CURSORS) {
		name = "killCursors"
	}
	if protocol.IsHandshake(name) || name == "ping" || name == "endSessions" {
		i := r.Plan.Writer()
		// Switchable listeners advertise the adapter address and the same
		// translated batch limits even while the writer uses raw forwarding.
		if protocol.IsHandshake(name) {
			return server.LiveHello(protocol.WithClient(ctx, r.Backends[i].Client), session, frame)
		}
		return r.send(ctx, server, session, socket, i, frame, name, start)
	}
	switch name {
	case "find", "aggregate", "count", "distinct", "getMore", "killCursors":
		if cmd, ok := protocol.InspectCommand(frame); ok && cmd.Name == name {
			cmd.Session = socket.accountID() + cmd.Session
			switch {
			case name == "killCursors" && cmd.SplitKills(frame, func(int64) bool { return true }):
				return r.kill(ctx, server, session, socket, frame, cmd, start)
			case name == "getMore":
				id, _ := cmd.BSON.Lookup("getMore").Int64OK()
				if routing.TargetID(id) {
					session.SetContext(nil)
					return server.WireResponse(name, start, r.parsedRead(ctx, r.cursorIndex(id), cmd, socket.login.account), false)
				}
				return r.send(ctx, server, session, socket, r.nativeOwner(id, socket.accountID()), frame, name, start)
			case cmd.CanServeRead():
				i := r.Plan.ReadForClient(r.Auth == nil || socket.login.raw)
				if len(r.Backends) == 1 || r.Backends[i].Address != "" {
					return r.send(ctx, server, session, socket, i, frame, name, start)
				}
				session.SetContext(nil)
				return server.WireResponse(name, start, r.parsedRead(ctx, i, cmd, socket.login.account), false)
			}
		}
	}

	i, err := r.Plan.Admit(ctx)
	if err != nil {
		socket.reselect = err == routing.ErrRetired
		return protocol.Response{}
	}
	if r.Auth != nil && !r.Auth.Active(socket.login.account) {
		r.Plan.Done(true)
		return denyLogin(server, session, socket, frame, name, 13)
	}
	var resp protocol.Response
	if b := r.Backends[i]; command.Retryable && b.Address == "" {
		resp = b.executeParsed(ctx, server, session, socket, frame, name, command.Session)
		if name == "bulkWrite" {
			r.remember(resp.PrimaryReply(), i, socket.accountID())
		}
	} else {
		resp = r.send(ctx, server, session, socket, i, frame, name, start)
	}
	r.Plan.Done(resp.PrimaryReply() != nil || name == "killCursors")
	return resp
}

// Transactions bypass every read, cursor and retry path. Even a find or
// getMore is a writer command. A client may change sockets between statements.
func (r *Routes) transaction(ctx context.Context, server *protocol.Server, session *protocol.Session, socket *routedSocket, frame []byte, name string, start time.Time, cmd protocol.LiveCommand) protocol.Response {
	i, epoch, err := r.Plan.AdmitTransaction(ctx, cmd.Txn, cmd.First, socket.accountID())
	if err == routing.ErrTransaction {
		return server.CommandFailure(frame, name, 251, err.Error())
	}
	if err != nil {
		socket.reselect = err == routing.ErrRetired
		return protocol.Response{}
	}
	if r.Auth != nil && !r.Auth.Active(socket.login.account) {
		r.Plan.FinishTransaction(epoch, true)
		return denyLogin(server, session, socket, frame, name, 13)
	}
	call, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(epoch, cancel)
	session.SetContext(nil)
	var resp protocol.Response
	b := r.Backends[i]
	if epoch.Err() == nil {
		if b.Address != "" {
			resp = r.send(call, server, session, socket, i, frame, name, start)
		} else {
			resp = b.executeParsed(call, server, session, socket, frame, name, cmd.Session)
		}
	}
	stop()
	cancel()
	// Only commit can make a transaction durable. Never treat a locally
	// generated interruption as a server acknowledgement of that write.
	reply := resp.PrimaryReply()
	commit := name == "commitTransaction"
	confirmed := !commit || confirmedCommit(reply)
	if r.Plan.FinishTransaction(epoch, confirmed) {
		return resp
	}
	if b.Address != "" {
		// Cancellation can leave an unread response on the raw socket.
		socket.retireUpstream()
	}
	if commit {
		message := "commit interrupted by writer switch, verify the result on the old writer before retrying"
		if confirmed && protocol.AcceptedReply(reply) {
			message = "old writer accepted commit during writer switch, do not repeat the transaction"
		}
		return server.CommandFailure(frame, name, 11601, message)
	}
	return server.CommandFailure(frame, name, 251, "transaction interrupted by writer switch")
}

func confirmedCommit(reply []byte) bool {
	doc := protocol.ReplyDocument(reply, false)
	if doc.Lookup("ok").Type == 0 || doc.Lookup("writeConcernError").Type != 0 {
		return false
	}
	if labels, ok := doc.Lookup("errorLabels").ArrayOK(); ok {
		values, err := labels.Values()
		if err != nil {
			return false
		}
		for _, label := range values {
			if v, _ := label.StringValueOK(); v == "UnknownTransactionCommitResult" {
				return false
			}
		}
	}
	return true
}

func (b *Backend) executeParsed(ctx context.Context, server *protocol.Server, session *protocol.Session, socket *routedSocket, frame []byte, name string, id bson.Raw) protocol.Response {
	client, err := b.applicationClient(ctx, socket.login.account)
	if err != nil {
		return server.CommandFailure(frame, name, 18, "target authentication failed")
	}
	ctx = protocol.WithClient(ctx, client)
	if id != nil {
		return server.ExecuteWithSession(ctx, session, frame, name, id)
	}
	return server.Execute(ctx, session, frame)
}

func (r *Routes) send(ctx context.Context, server *protocol.Server, session *protocol.Session, socket *routedSocket, i int, frame []byte, name string, start time.Time) (resp protocol.Response) {
	if i < 0 {
		return server.CommandFailure(frame, name, 43, "cursor owner is no longer available")
	}
	switch name {
	case "find", "aggregate", "listIndexes", "listCollections", "getMore", "bulkWrite":
		defer func() { r.remember(resp.PrimaryReply(), i, socket.accountID()) }()
	}
	b := r.Backends[i]
	if b.Address == "" {
		return b.executeParsed(ctx, server, session, socket, frame, name, nil)
	}
	if r.Auth != nil && (!socket.login.raw || socket.conn == nil) {
		if r.Plan.Writer() == i {
			// Only a fresh connection can authenticate again after a raw
			// transaction was interrupted and promotion rolled back.
			return protocol.Response{}
		}
		return server.CommandFailure(frame, name, 13, "authenticated source connection required")
	}
	session.SetContext(nil)
	return socket.forward(ctx, server, b, frame, name, start)
}

func (socket *routedSocket) forward(ctx context.Context, server *protocol.Server, b *Backend, frame []byte, name string, start time.Time) protocol.Response {
	if socket.conn == nil {
		socket.upstream = b
		dial, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		var err error
		if rs := b.ReplicaSet; rs != nil {
			addr, term, e := rs.selectPrimary(dial)
			if e != nil {
				return protocol.Response{}
			}
			socket.conn, err = rs.dialer.DialContext(dial, "tcp", addr)
			if err == nil {
				conn := socket.conn
				socket.stop = context.AfterFunc(term, func() { _ = conn.Close() })
			}
		} else {
			socket.conn, err = (&net.Dialer{}).DialContext(dial, "tcp", b.Address)
			if err == nil && b.Lifetime != nil {
				conn := socket.conn
				socket.stop = context.AfterFunc(b.Lifetime, func() { _ = conn.Close() })
			}
		}
		if err != nil {
			return protocol.Response{}
		}
	}
	return socket.receive(ctx, server, frame, name, start, b)
}

// The socket worker owns both sides of this raw exchange. On I/O failure
// retire the connection, never redial and retry a possibly accepted write.
func (d *routedSocket) receive(ctx context.Context, server *protocol.Server, frame []byte, name string, start time.Time, b *Backend) protocol.Response {
	conn := d.conn
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if frame != nil {
		if n, err := conn.Write(frame); err != nil || n != len(frame) {
			return protocol.Response{}
		}
		if protocol.NoReply(frame) || int32(binary.LittleEndian.Uint32(frame[12:])) == protocol.OP_KILL_CURSORS {
			return server.WireResponse(name, start, nil, true)
		}
	}
	var header [protocol.HeaderSize]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return protocol.Response{}
	}
	size := binary.LittleEndian.Uint32(header[:])
	if size < protocol.HeaderSize+4 || size > protocol.MaxMessageSize {
		return protocol.Response{}
	}
	if frame != nil && binary.LittleEndian.Uint32(header[8:]) != binary.LittleEndian.Uint32(frame[4:]) {
		return protocol.Response{}
	}
	out := make([]byte, size)
	copy(out, header[:])
	if _, err := io.ReadFull(conn, out[protocol.HeaderSize:]); err != nil {
		return protocol.Response{}
	}
	op := int32(binary.LittleEndian.Uint32(out[12:]))
	more := op == protocol.OP_MSG && out[16]&2 != 0
	if op == protocol.OP_REPLY && len(out) >= 36 && (frame == nil || int32(binary.LittleEndian.Uint32(frame[12:])) == protocol.OP_QUERY && frame[16]&64 != 0) {
		more = binary.LittleEndian.Uint64(out[20:]) != 0
	}
	if b.ReplicaSet != nil && protocol.IsHandshake(name) {
		out, more = protocol.ReplicaHello(out, b.ReplicaSet.name, d.expose)
	}
	// Every streamed hello must keep advertising the adapter endpoint.
	if more {
		d.stream, d.streamName = b, name
	} else {
		d.stream, d.streamName = nil, ""
	}
	resp := server.WireResponse(name, start, out, false)
	resp.More = more
	return resp
}
