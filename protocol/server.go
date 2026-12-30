package protocol

import (
	"context"
	"encoding/binary"
	"io"
	"time"

	"finishy1995/mongo-adapter/library/log"

	"go.mongodb.org/mongo-driver/bson"
)

type Conn interface {
	io.Reader
	io.Writer
}

type Server struct {
	hooks []Hook
}

func NewServer(hooks ...Hook) *Server {
	return &Server{hooks: hooks}
}

// Session belongs to one translation worker. Legacy write status and exhaust
// cursor state never cross sockets or require access to the live gnet.Conn.
type Session struct{ state any }

func (s *Session) Context() any     { return s.state }
func (s *Session) SetContext(v any) { s.state = v }

func (s *Session) Close() {
	if cursor, ok := s.state.(*ExhaustCursor); ok {
		cursor.Close()
	}
}

// Response owns its wire bytes until delivery. Hooks run on the socket loop.
type Response struct {
	frame       []byte
	unconfirmed bool
	valid       bool
	More        bool
	hooks       []Hook
	event       RequestEvent
	start       time.Time
}

// PrimaryReply borrows the confirmed wire reply until delivery. A missing
// reply leaves a captured write unconfirmed, even if we send a local error.
func (r Response) PrimaryReply() []byte {
	if r.unconfirmed {
		return nil
	}
	return r.frame
}

// RoutedReply completes a parsed client's read with the selected mirror's
// frame. A mixed cursor kill also visits the primary, with just its own IDs.
func (s *Server) RoutedReply(ctx context.Context, session *Session, c RoutedCommand, start time.Time, frame []byte) Response {
	session.SetContext(nil) // a routed command also consumes legacy write status
	if c.LegacyKill != nil {
		primary := s.Execute(ctx, session, c.LegacyKill)
		if c.Op == OP_KILL_CURSORS || !primary.valid {
			return primary
		}
		frame = MergeKills(primary.frame, frame)
	}
	noReply := c.Op == OP_KILL_CURSORS
	return Response{frame: frame, valid: noReply || len(frame) > 0, hooks: s.hooks, start: start,
		event: RequestEvent{Command: c.Name, Success: noReply || commandSucceeded(ReplyDocument(frame, c.Legacy))}}
}

// Deliver lets a dedicated writer send the response before the event loop
// handles completion. The frame is consumed exactly once, even on error.
func (r *Response) Deliver(w io.Writer) {
	if r.frame != nil {
		r.valid = writePacket(w, r.frame)
		r.frame = nil
	}
}

// Complete is true when no write, hook, cursor advance or close is pending.
func (r Response) Complete() bool {
	return r.valid && r.frame == nil && len(r.hooks) == 0 && !r.More
}

func (r Response) Send(conn Conn) bool {
	r.Deliver(conn)
	if len(r.hooks) != 0 {
		r.event.Success = r.event.Success && r.valid
		r.event.Duration = time.Since(r.start)
		for _, hook := range r.hooks {
			runHook(hook, r.event)
		}
	}
	return r.valid
}

// Execute handles one frame, or the next batch of a running exhaust query.
func (s *Server) Execute(ctx context.Context, session *Session, buf []byte) Response {
	if cursor, ok := session.state.(*ExhaustCursor); ok {
		frame := cursor.nextFrame(ctx)
		more := cursor.id != 0
		if !more {
			session.state = nil
		}
		return Response{frame: frame, valid: frame != nil, More: more}
	}
	return s.prepare(ctx, session, buf)
}

// OnMessage is the synchronous entry point for callers that own their socket.
func (s *Server) OnMessage(conn Conn, buf []byte) bool {
	state, _ := conn.(connectionContext)
	return s.prepare(context.Background(), state, buf).Send(conn)
}

func (s *Server) prepare(ctx context.Context, state connectionContext, buf []byte) Response {
	r := Response{hooks: s.hooks}
	if len(s.hooks) != 0 {
		r.start = time.Now()
	}
	if len(buf) < HeaderSize || len(buf) > MaxMessageSize || int(binary.LittleEndian.Uint32(buf)) != len(buf) {
		log.Errorf("Invalid frame length: %d", len(buf))
		return r
	}
	id := int32(binary.LittleEndian.Uint32(buf[4:]))
	op := int32(binary.LittleEndian.Uint32(buf[12:]))
	e, err := readEnvelope(op, buf[HeaderSize:])
	if err != nil {
		log.Errorf("Invalid request %d: %v", id, err)
		return r
	}
	var result bson.Raw
	req := e.request
	var raw bson.Raw
	var database string
	// A previous legacy write must be consumed by the very next command.
	if clientFor(ctx) != nil && (state == nil || state.Context() == nil) {
		raw, database, r.event.Command = e.driverCommand()
	}
	if raw != nil {
		result, err = runCommand(ctx, database, r.event.Command, raw, false)
	} else {
		req, err = e.decode()
		if err != nil {
			log.Errorf("Invalid request %d: %v", id, err)
			return r
		}
		r.event.Command = req.doc[0].Key
		result, err = forward(ctx, state, op, req.doc)
	}
	r.unconfirmed = err != nil
	log.Debugf("Request %d, opcode %d, command %s", id, op, r.event.Command)
	if req.legacyCursor {
		r.frame, r.More = cursorReplyOn(ctx, state, id, req, result)
	} else if !req.noReply {
		r.frame = responseFrame(id, op, result)
	}
	r.valid = req.noReply || r.frame != nil
	if len(s.hooks) != 0 {
		r.event.Success = commandSucceeded(result)
	}
	return r
}

func responseFrame(requestID, op int32, response bson.Raw) []byte {
	if len(response) == 0 {
		return nil
	}
	if op == OP_QUERY {
		return replyFrame(requestID, OpReply{}, []bson.Raw{response})
	}
	// OP_MSG has four zero flag bytes and one kind 0 byte.
	frame := make([]byte, HeaderSize+5+len(response))
	putHeader(frame, requestID, OP_MSG)
	copy(frame[HeaderSize+5:], response)
	return frame
}

func replyFrame(requestID int32, reply OpReply, docs []bson.Raw) []byte {
	size := HeaderSize + 20
	for _, doc := range docs {
		size += len(doc)
	}
	frame := make([]byte, HeaderSize+20, size)
	binary.LittleEndian.PutUint32(frame[16:], uint32(reply.ResponseFlags))
	binary.LittleEndian.PutUint64(frame[20:], uint64(reply.CursorID))
	binary.LittleEndian.PutUint32(frame[28:], uint32(reply.StartingFrom))
	binary.LittleEndian.PutUint32(frame[32:], uint32(len(docs)))
	for _, doc := range docs {
		frame = append(frame, doc...)
	}
	putHeader(frame, requestID, OP_REPLY)
	return frame
}

func putHeader(frame []byte, id, op int32) {
	binary.LittleEndian.PutUint32(frame, uint32(len(frame)))
	binary.LittleEndian.PutUint32(frame[4:], uint32(id))
	binary.LittleEndian.PutUint32(frame[8:], uint32(id))
	binary.LittleEndian.PutUint32(frame[12:], uint32(op))
}

func writePacket(conn io.Writer, frame []byte) bool {
	n, err := conn.Write(frame)
	if err != nil || n != len(frame) {
		log.Errorf("Error writing reply %d: %v, wrote %d/%d bytes", binary.LittleEndian.Uint32(frame[8:]), err, n, len(frame))
		return false
	}
	return true
}

// WireResponse retains only the response. Completion hooks still run on gnet.
func (s *Server) WireResponse(name string, start time.Time, frame []byte, noReply bool) Response {
	return Response{frame: frame, valid: noReply || len(frame) > 0, hooks: s.hooks, start: start, event: RequestEvent{
		Command: name, Success: noReply || commandSucceeded(ReplyDocument(frame, false)),
	}}
}
