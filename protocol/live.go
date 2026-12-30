package protocol

import (
	"context"
	"encoding/binary"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/x/bsonx/bsoncore"
)

// LiveCommand borrows its session bytes for the current exchange only.
type LiveCommand struct {
	Retryable bool
	Session   bson.Raw
}

// InspectLiveCommand enforces the existing authentication and transaction
// limits. A retryable write is ordinary traffic, including its first attempt.
// Inspect only top-level fields. Never scan nested data or copy write batches
// for the reload observer.
func InspectLiveCommand(frame []byte) (LiveCommand, bool) {
	var cmd LiveCommand
	if len(frame) < HeaderSize+4 {
		return cmd, false
	}
	op := int32(binary.LittleEndian.Uint32(frame[12:]))
	var body bson.Raw
	switch op {
	case OP_KILL_CURSORS:
		return cmd, true
	case OP_MSG:
		if binary.LittleEndian.Uint32(frame[HeaderSize:])&0xffff&^2 != 0 {
			return cmd, false
		}
		for data := frame[HeaderSize+4:]; len(data) > 0; {
			if len(data) < 5 {
				return cmd, false
			}
			n := int(binary.LittleEndian.Uint32(data[1:]))
			if n < 5 || n > len(data)-1 {
				return cmd, false
			}
			switch data[0] {
			case 0:
				if body != nil || n > maxCommandSize || data[n] != 0 {
					return cmd, false
				}
				body = data[1 : 1+n]
			case 1: // The sequence holds user documents, never session options.
			default:
				return cmd, false
			}
			data = data[1+n:]
		}
	default:
		e, err := readEnvelope(op, frame[HeaderSize:])
		if err != nil {
			return cmd, false
		}
		if e.body == nil {
			return cmd, true
		}
		body = e.body
	}
	if len(body) <= 5 {
		return cmd, false
	}
	for rest := body[4 : len(body)-1]; len(rest) > 0; {
		elem, after, ok := bsoncore.ReadElement(rest)
		if !ok {
			return cmd, false
		}
		switch string(elem.KeyBytes()) {
		case "autocommit", "startTransaction", "commitTransaction", "abortTransaction", "prepareTransaction",
			"saslStart", "saslContinue", "authenticate", "speculativeAuthenticate":
			return cmd, false
		case "txnNumber":
			cmd.Retryable = true
		case "lsid":
			doc, _ := elem.Value().DocumentOK()
			cmd.Session = bson.Raw(doc)
		}
		rest = after
	}
	return cmd, true
}

type liveHelloKey struct{}

// LiveHello keeps the application's single direct endpoint while exposing
// the writer's actual replica-set capability to retry-aware drivers.
func (s *Server) LiveHello(ctx context.Context, session *Session, frame []byte) Response {
	return s.Execute(context.WithValue(ctx, liveHelloKey{}, true), session, frame)
}

// ExecuteRetryable preserves the application's retry identity across parsed
// requests and pool checkouts. RunCommand adds lsid automatically and our
// translator retains the original txnNumber. Supplying lsid in the command
// as well would create duplicate BSON keys.
func (s *Server) ExecuteRetryable(ctx context.Context, state *Session, frame []byte, name string, id bson.Raw) Response {
	// Only accept a single standard UUID. Never pass a caller-supplied uid
	// or other session fields to the target's service account.
	subtype, uuid, valid := id.Lookup("id").BinaryOK()
	if !valid || subtype != 4 || len(uuid) != 16 || len(id) != 30 || id.Validate() != nil {
		return s.CommandFailure(frame, name, 9, "retryable write requires a session UUID")
	}
	sess, err := clientFor(ctx).StartSession()
	if err != nil {
		return s.CommandFailure(frame, name, 6, "cannot start target session")
	}
	defer sess.EndSession(ctx)
	// The v1 driver's XSession interface is version-specific. This explicit
	// session is private to this one operation. Restore its pool identity
	// before EndSession, including on cancellation and server errors.
	x, ok := sess.(mongo.XSession)
	if !ok || x.ClientSession().Server == nil {
		return s.CommandFailure(frame, name, 20, "target driver cannot preserve the retry session")
	}
	sc := x.ClientSession()
	original := sc.SessionID
	sc.SessionID = bsoncore.Document(id)
	defer func() { sc.SessionID = original }()
	return s.Execute(mongo.NewSessionContext(ctx, sess), state, frame)
}
