package protocol

import (
	"bytes"
	"encoding/binary"
	"testing"

	"go.mongodb.org/mongo-driver/bson"
)

func TestReplicaHello(t *testing.T) {
	const expose = "proxy:37017"
	for _, op := range []int32{OP_REPLY, OP_MSG} {
		role := "ismaster"
		if op == OP_MSG {
			role = "isWritablePrimary"
		}
		doc := document(t, bson.D{
			{Key: role, Value: true}, {Key: "hosts", Value: bson.A{"secret1", "secret2"}},
			{Key: "me", Value: "secret1"}, {Key: "primary", Value: "secret1"},
			{Key: "passives", Value: bson.A{"secret3"}}, {Key: "arbiters", Value: bson.A{"secret4"}},
			{Key: "setName", Value: "old"}, {Key: "setVersion", Value: 12}, {Key: "maxWireVersion", Value: 7},
			{Key: "speculativeAuthenticate", Value: bson.D{{Key: "z", Value: int64(1)}, {Key: "a", Value: []byte{3, 4}}}},
			{Key: "compression", Value: bson.A{"snappy"}}, {Key: "ok", Value: 1.0},
		})
		var reply []byte
		if op == OP_REPLY {
			var b bytes.Buffer
			if !writeReply(&b, 47, OpReply{ResponseFlags: 8}, []bson.Raw{doc}) {
				t.Fatal("encode")
			}
			reply = b.Bytes()
		} else {
			reply = frame(OP_MSG, msgBody(doc))
			binary.LittleEndian.PutUint32(reply[8:], 47)
			binary.LittleEndian.PutUint32(reply[16:], 2)
		}
		binary.LittleEndian.PutUint32(reply[4:], 99)
		saved := bytes.Clone(reply)
		out, more := ReplicaHello(reply, "old", expose)
		offset := len(reply) - len(doc)
		if len(out) <= offset || int(binary.LittleEndian.Uint32(out)) != len(out) ||
			!bytes.Equal(out[4:offset], saved[4:offset]) || !bytes.Equal(reply, saved) || more != (op == OP_MSG) {
			t.Fatalf("modified input, IDs, flags or lengths for opcode %d", op)
		}
		got := bson.Raw(out[offset:])
		if got.Validate() != nil || got.Lookup("hosts", "0").StringValue() != expose || got.Lookup("hosts", "1").Type != 0 ||
			got.Lookup("primary").StringValue() != expose || got.Lookup("me").StringValue() != expose ||
			got.Lookup("passives").Type != 0 || got.Lookup("arbiters").Type != 0 || got.Lookup("compression").Type != 0 ||
			bytes.Contains(out, []byte("secret")) {
			t.Fatalf("bad discovery response %v", got)
		}
		for _, key := range []string{role, "setName", "setVersion", "maxWireVersion", "speculativeAuthenticate", "ok"} {
			if !got.Lookup(key).Equal(bson.Raw(doc).Lookup(key)) {
				t.Errorf("changed %s", key)
			}
		}
		if f, _ := ReplicaHello(reply, "wrong", expose); f != nil {
			t.Fatal("accepted wrong set")
		}
		for i := range reply {
			partial := bytes.Clone(reply[:i])
			if len(partial) >= 4 {
				binary.LittleEndian.PutUint32(partial, uint32(i))
			}
			if f, _ := ReplicaHello(partial, "old", expose); f != nil {
				t.Fatalf("accepted truncated hello at %d", i)
			}
		}
	}
}

func TestReplicaHelloSafety(t *testing.T) {
	secondary := mirrorReply(t, bson.D{{Key: "ismaster", Value: false}, {Key: "setName", Value: "old"}, {Key: "ok", Value: 1}})
	if out, _ := ReplicaHello(secondary, "old", "proxy:27017"); out != nil {
		t.Fatal("advertised a secondary")
	}
	rejection := mirrorReply(t, bson.D{{Key: "ok", Value: 0}, {Key: "code", Value: 13}})
	if out, _ := ReplicaHello(rejection, "old", "proxy:27017"); !bytes.Equal(out, rejection) {
		t.Fatal("lost original server error")
	}
	for _, key := range []string{"$query", "query"} {
		query := frame(OP_QUERY, queryBody("admin.$cmd", document(t, bson.D{{Key: key, Value: bson.D{{Key: "isMaster", Value: 1}}}})))
		if name, ok := CommandName(query); !ok || !IsHandshake(name) {
			t.Fatal("missed wrapped discovery")
		}
		for i := range query {
			CommandName(query[:i])
		}
	}
}

func FuzzReplicaHello(f *testing.F) {
	doc := document(f, bson.D{{Key: "ok", Value: 1}, {Key: "ismaster", Value: true}, {Key: "setName", Value: "old"}})
	f.Add(OP_MSG, msgBody(doc))
	f.Add(OP_REPLY, append(binary.LittleEndian.AppendUint32(make([]byte, 16), 1), doc...))
	f.Add(OP_QUERY, queryBody("admin.$cmd", document(f, bson.D{{Key: "$query", Value: bson.D{{Key: "isMaster", Value: 1}}}})))
	f.Fuzz(func(t *testing.T, op int32, body []byte) {
		in := frame(op, body)
		CommandName(in)
		out, _ := ReplicaHello(in, "old", "proxy:37017")
		if out != nil && (int(binary.LittleEndian.Uint32(out)) != len(out) || !bytes.Equal(in[4:16], out[4:16])) {
			t.Fatal("corrupted discovery frame")
		}
	})
}
