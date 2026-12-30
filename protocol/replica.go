package protocol

import (
	"encoding/binary"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/x/bsonx/bsoncore"
)

// ReplicaHello rewrites only a correlated isMaster/hello reply. Keep the
// server's IDs, flags, capabilities, clocks and auth fields byte for byte.
// A nil frame means discovery must fail closed, e.g. after a stepdown.
func ReplicaHello(frame []byte, setName, expose string) (out []byte, more bool) {
	if len(frame) < HeaderSize+5 || int(binary.LittleEndian.Uint32(frame)) != len(frame) {
		return nil, false
	}
	flags := binary.LittleEndian.Uint32(frame[HeaderSize:])
	var start int
	switch int32(binary.LittleEndian.Uint32(frame[12:])) {
	case OP_REPLY:
		start = HeaderSize + 20
		if len(frame) < start || binary.LittleEndian.Uint32(frame[start-4:]) != 1 {
			return nil, false
		}
	case OP_MSG:
		start = HeaderSize + 5
		if flags&0xffff&^2 != 0 || frame[start-1] != 0 {
			return nil, false
		}
		more = flags&2 != 0 // streaming hello, next responseTo is this reply's requestID
	default:
		return nil, false
	}
	doc := bson.Raw(frame[start:])
	if len(doc) < 5 || len(doc) > maxDocumentSize || int(binary.LittleEndian.Uint32(doc)) != len(doc) || doc.Validate() != nil {
		return nil, false
	}
	if doc.Lookup("ok").Type == 0 {
		return nil, false
	}
	if !commandOK(doc) {
		return frame, more
	}
	set, _ := doc.Lookup("setName").StringValueOK()
	primary, _ := doc.Lookup("isWritablePrimary").BooleanOK()
	legacy, _ := doc.Lookup("ismaster").BooleanOK()
	if set != setName || !primary && !legacy {
		return nil, false
	}
	fields, err := doc.Elements()
	if err != nil {
		return nil, false
	}
	out = make([]byte, start+4, len(frame)+3*len(expose)+64)
	copy(out, frame[:start])
	for _, field := range fields {
		switch field.Key() {
		case "hosts", "me", "primary", "passives", "arbiters", "compression":
			// Do not negotiate compression. Subsequent handshakes must
			// remain observable to keep discovery on the relay.
		default:
			out = append(out, field...)
		}
	}
	out = bsoncore.BuildArrayElement(out, "hosts", bsoncore.Value{Type: bson.TypeString, Data: bsoncore.AppendString(nil, expose)})
	out = bsoncore.AppendStringElement(out, "primary", expose)
	out = bsoncore.AppendStringElement(out, "me", expose)
	out = append(out, 0)
	if len(out)-start > maxDocumentSize {
		return nil, false
	}
	binary.LittleEndian.PutUint32(out, uint32(len(out)))
	binary.LittleEndian.PutUint32(out[start:], uint32(len(out)-start))
	return out, more
}
