package protocol

import (
	"context"
	"encoding/binary"
	"strings"
	"time"

	"finishy1995/mongo-adapter/auth"

	"go.mongodb.org/mongo-driver/bson"
)

type LoginCommand struct {
	Name, Database, Mechanism, Negotiate string
	Payload                              []byte
	ID                                   int32
}

// InspectLogin validates the actual command before allowing pre-login I/O.
// Never dispatch a command based solely on the CommandName hint.
func InspectLogin(frame []byte, name string) (LoginCommand, bool) {
	c := LoginCommand{Name: name}
	if len(frame) < HeaderSize+4 || len(frame) > 64<<10 || int(binary.LittleEndian.Uint32(frame)) != len(frame) {
		return c, false
	}
	op := int32(binary.LittleEndian.Uint32(frame[12:]))
	if op != OP_MSG && op != OP_QUERY {
		return c, false
	}
	e, err := readEnvelope(op, frame[HeaderSize:])
	if err != nil || e.noReply || e.body == nil || len(e.sequences) != 0 || e.body.Validate() != nil {
		return c, false
	}
	fields, err := e.body.Elements()
	if err != nil || len(fields) == 0 || fields[0].Key() != name {
		return c, false
	}
	seen := make(map[string]bool, len(fields))
	c.Database = e.database
	for _, f := range fields {
		key := f.Key()
		if seen[key] {
			return c, false
		}
		seen[key] = true
		switch key {
		case "$db":
			db, ok := f.Value().StringValueOK()
			if !ok || db == "" || c.Database != "" && db != c.Database {
				return c, false
			}
			c.Database = db
		case "saslSupportedMechs":
			c.Negotiate, _ = f.Value().StringValueOK()
		}
	}
	if IsHandshake(name) || name == "logout" {
		return c, true
	}
	if name != "saslStart" && name != "saslContinue" || c.Database == "" || strings.ContainsRune(c.Database, 0) {
		return c, false
	}
	if v, ok := fields[0].Value().AsInt64OK(); !ok || v != 1 {
		return c, false
	}
	sub, payload, ok := e.body.Lookup("payload").BinaryOK()
	if !ok || sub != 0 || len(payload) > 16<<10 {
		return c, false
	}
	c.Payload = payload
	if name == "saslStart" {
		c.Mechanism, _ = e.body.Lookup("mechanism").StringValueOK()
		return c, len(payload) > 0 && (c.Mechanism == auth.SHA256 || c.Mechanism == auth.SHA1)
	}
	c.ID, ok = e.body.Lookup("conversationId").Int32OK()
	return c, ok
}

// Only a freshly built discovery command may reach a shared driver before
// login. Omit speculativeAuthenticate so drivers start ordinary SASL on the
// application socket. No client auth payload enters a pooled connection.
func (s *Server) LoginHello(ctx context.Context, frame []byte, c LoginCommand, forward, replica bool) Response {
	start := time.Now()
	cmd := bson.D{{Key: c.Name, Value: 1}}
	if forward && c.Negotiate != "" {
		cmd = append(cmd, bson.E{Key: "saslSupportedMechs", Value: c.Negotiate})
	}
	doc, err := clientFor(ctx).Database("admin").RunCommand(ctx, cmd).Raw()
	if err != nil {
		return s.CommandFailure(frame, c.Name, 6, "MongoDB handshake failed")
	}
	var mechanisms any
	if c.Negotiate != "" {
		if !forward {
			mechanisms = bson.A{auth.SHA256, auth.SHA1}
		} else if v, ok := doc.Lookup("saslSupportedMechs").ArrayOK(); ok {
			mechanisms = bson.RawValue{Type: bson.TypeArray, Value: v}
		}
	}
	return s.loginReply(frame, c.Name, start, helloReply(ctx, c.Name, doc, replica, mechanisms))
}

func (s *Server) loginReply(frame []byte, name string, start time.Time, doc bson.Raw) Response {
	id := int32(binary.LittleEndian.Uint32(frame[4:]))
	op := int32(binary.LittleEndian.Uint32(frame[12:]))
	return s.WireResponse(name, start, responseFrame(id, op, doc), false)
}

func (s *Server) LoginReply(frame []byte, name string, doc bson.M) Response {
	return s.loginReply(frame, name, time.Now(), encodeReply(doc))
}

// A dedicated forward socket gets its own initial handshake and identity
// probe. Neither contains any information supplied by the application.
func LoginProbe(name string) []byte {
	doc, _ := bson.Marshal(bson.D{{Key: name, Value: 1}, {Key: "$db", Value: "admin"}})
	frame := responseFrame(1, OP_MSG, doc)
	binary.LittleEndian.PutUint32(frame[8:], 0)
	return frame
}

func AuthenticatedUser(doc bson.Raw) (auth.Principal, bool) {
	users, ok := doc.Lookup("authInfo", "authenticatedUsers").ArrayOK()
	if !ok || !commandOK(doc) {
		return auth.Principal{}, false
	}
	entries, err := users.Values()
	if err != nil || len(entries) != 1 {
		return auth.Principal{}, false
	}
	user, ok := entries[0].DocumentOK()
	if !ok {
		return auth.Principal{}, false
	}
	var p auth.Principal
	p.Username, _ = user.Lookup("user").StringValueOK()
	p.Database, _ = user.Lookup("db").StringValueOK()
	return p, p.Valid()
}
