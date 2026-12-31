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

// Routes owns stable connections and cursor pools. Plan replaces just the
// target selection, so changing priority never reassigns an existing cursor.
type Routes struct {
	Auth       *auth.Store
	Plan       *routing.Plan
	Backends   []Backend
	Switchable bool
	Timeout    time.Duration
	Observe    func(string, []byte)
	native     nativeCursors
}

type Backend struct {
	Client  *mongo.Client
	Cursors routing.Cursors
	// A forward backend additionally owns one wire connection per client.
	Address    string
	ReplicaSet *ReplicaSet
	Expose     string
}

type routedSocket struct {
	login        loginState
	conn         net.Conn
	stop         func() bool
	endRetryScan func()
	stream       *Backend
	streamName   string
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
	var socket routedSocket
	return func(ctx context.Context, frame []byte) protocol.Response {
		return r.execute(ctx, server, session, &socket, frame)
	}, socket.close
}

type driverCursor struct{ *mongo.Cursor }

func (c driverCursor) Document() bson.Raw { return c.Current }

func (r *Routes) cursorOwner(id int64) *routing.Cursors {
	i := int(uint64(id) >> 40 & 255)
	if i >= len(r.Backends) {
		return nil
	}
	return &r.Backends[i].Cursors
}

func (r *Routes) parsedRead(ctx context.Context, i int, c protocol.RoutedCommand) []byte {
	if i >= len(r.Backends) {
		return c.ReadReply(routing.ReadError(43, "cursor not found"), 0)
	}
	b := &r.Backends[i]
	var doc bson.Raw
	var offset int32
	var err error
	ctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	db := b.Client.Database(c.Database)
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
	start := time.Now()
	name, _ := protocol.CommandName(frame)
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
	var command protocol.LiveCommand
	if r.Switchable || r.Auth != nil {
		var ok bool
		command, ok = protocol.InspectLiveCommand(frame)
		if !ok {
			return server.CommandFailure(frame, name, 20, "unsupported live command, authentication or invalid transaction metadata")
		}
		if r.Switchable && command.Retryable && socket.endRetryScan == nil {
			socket.endRetryScan = r.Plan.ObserveSafety(routing.RetryableWrites)
		}
	}
	if r.Observe != nil {
		r.Observe(name, frame)
	}
	if command.Transaction && !r.Switchable && r.Backends[r.Plan.Writer()].Address == "" {
		return server.CommandFailure(frame, name, 20, "fixed parsed routes do not support transactions")
	}
	// Enabling authentication on a single target must not introduce
	// split-read cursor rewriting or change its translation policy.
	if len(r.Backends) == 1 && r.Auth != nil {
		r.Plan.Targets[0].Commands.Add(1)
		return r.send(ctx, server, session, socket, 0, frame, name, start)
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
		if r.Switchable && protocol.IsHandshake(name) {
			return server.LiveHello(protocol.WithClient(ctx, r.Backends[i].Client), session, frame)
		}
		return r.send(ctx, server, session, socket, i, frame, name, start)
	}
	switch name {
	case "find", "aggregate", "count", "distinct", "getMore", "killCursors":
		if cmd, ok := protocol.InspectCommand(frame); ok && cmd.Name == name {
			switch {
			case name == "killCursors" && cmd.SplitKills(frame, func(int64) bool { return true }):
				return r.kill(ctx, server, session, socket, frame, cmd, start)
			case name == "getMore":
				id, _ := cmd.BSON.Lookup("getMore").Int64OK()
				if routing.TargetID(id) {
					session.SetContext(nil)
					return server.WireResponse(name, start, r.parsedRead(ctx, int(uint64(id)>>40&255), cmd), false)
				}
				return r.send(ctx, server, session, socket, r.nativeOwner(id), frame, name, start)
			case cmd.CanServeRead():
				i := r.Plan.ReadForClient(r.Auth == nil || socket.login.raw)
				if r.Backends[i].Address != "" {
					return r.send(ctx, server, session, socket, i, frame, name, start)
				}
				session.SetContext(nil)
				return server.WireResponse(name, start, r.parsedRead(ctx, i, cmd), false)
			}
		}
	}

	i, err := r.Plan.Admit(ctx)
	if err != nil {
		return protocol.Response{}
	}
	if r.Auth != nil && !r.Auth.Active(socket.login.account) {
		r.Plan.Done(true)
		return denyLogin(server, session, socket, frame, name, 13)
	}
	var resp protocol.Response
	if b := &r.Backends[i]; command.Retryable && b.Address == "" {
		resp = server.ExecuteWithSession(protocol.WithClient(ctx, b.Client), session, frame, name, command.Session)
		if name == "bulkWrite" {
			r.native.remember(resp.PrimaryReply(), i)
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
	i, epoch, err := r.Plan.AdmitTransaction(ctx, cmd.Txn, cmd.First)
	if err == routing.ErrTransaction {
		return server.CommandFailure(frame, name, 251, err.Error())
	}
	if err != nil {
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
	b := &r.Backends[i]
	if epoch.Err() == nil {
		if b.Address != "" {
			resp = r.send(call, server, session, socket, i, frame, name, start)
		} else {
			resp = server.ExecuteWithSession(protocol.WithClient(call, b.Client), session, frame, name, cmd.Session)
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

func (r *Routes) send(ctx context.Context, server *protocol.Server, session *protocol.Session, socket *routedSocket, i int, frame []byte, name string, start time.Time) (resp protocol.Response) {
	if r.Switchable {
		switch name {
		case "find", "aggregate", "listIndexes", "listCollections", "getMore", "bulkWrite":
			defer func() { r.native.remember(resp.PrimaryReply(), i) }()
		}
	}
	b := &r.Backends[i]
	if b.Address == "" {
		return server.Execute(protocol.WithClient(ctx, b.Client), session, frame)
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
		out, more = protocol.ReplicaHello(out, b.ReplicaSet.name, b.Expose)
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
