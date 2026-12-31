package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"go.mongodb.org/mongo-driver/bson"
)

func writeReply(conn Conn, id int32, reply OpReply, docs []bson.Raw) bool {
	return writePacket(conn, replyFrame(id, reply, docs))
}

// Build requests independently of the adapter's decoder.
func frame(op int32, body []byte) []byte {
	buf := make([]byte, 16, 16+len(body))
	binary.LittleEndian.PutUint32(buf, uint32(16+len(body)))
	binary.LittleEndian.PutUint32(buf[4:], 123)
	binary.LittleEndian.PutUint32(buf[12:], uint32(op))
	return append(buf, body...)
}

func document(t testing.TB, doc bson.D) []byte {
	t.Helper()
	data, err := bson.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func queryBody(namespace string, data []byte) []byte {
	body := append(make([]byte, 4), namespace...)
	body = append(body, 0)
	body = binary.LittleEndian.AppendUint32(body, 0)
	body = binary.LittleEndian.AppendUint32(body, 1)
	return append(body, data...)
}

func msgBody(data []byte) []byte {
	return append(make([]byte, 5), data...) // flags and kind 0
}

func roundTrip(t *testing.T, request []byte) bson.M {
	t.Helper()
	var conn bytes.Buffer
	if !NewServer().OnMessage(&conn, request) {
		t.Fatal("valid request rejected")
	}
	reply := conn.Bytes()
	if len(reply) < 16 || int(binary.LittleEndian.Uint32(reply)) != len(reply) {
		t.Fatalf("invalid reply length, got %x", reply)
	}
	if !bytes.Equal(reply[8:12], request[4:8]) {
		t.Fatalf("responseTo %x, want %x", reply[8:12], request[4:8])
	}
	op := int32(binary.LittleEndian.Uint32(reply[12:]))
	var data []byte
	switch int32(binary.LittleEndian.Uint32(request[12:])) {
	case OP_QUERY:
		if op != OP_REPLY || len(reply) < 36 || !bytes.Equal(reply[16:32], make([]byte, 16)) ||
			binary.LittleEndian.Uint32(reply[32:]) != 1 {
			t.Fatalf("want OP_REPLY with a single document, got %x", reply)
		}
		data = reply[36:]
	case OP_MSG:
		if op != OP_MSG || len(reply) < 21 || !bytes.Equal(reply[16:21], make([]byte, 5)) {
			t.Fatalf("want OP_MSG with a kind 0 section, got %x", reply)
		}
		data = reply[21:]
	}
	var doc bson.M
	if err := bson.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestMissingBackend(t *testing.T) {
	ping := document(t, bson.D{{Key: "ping", Value: 1}})
	for _, request := range [][]byte{
		frame(OP_MSG, msgBody(ping)),
		frame(OP_QUERY, queryBody("admin.$cmd", ping)),
	} {
		got := roundTrip(t, request)
		if got["ok"] != int32(0) || got["errmsg"] != "MongoDB server connection error" {
			t.Errorf("unexpected reply %v", got)
		}
	}
}

func TestInvalidFrames(t *testing.T) {
	ping := document(t, bson.D{{Key: "ping", Value: 1}})
	msg := frame(OP_MSG, msgBody(ping))
	query := frame(OP_QUERY, queryBody("db.$cmd", ping))
	withLength := func(n uint32) []byte {
		packet := bytes.Clone(msg)
		binary.LittleEndian.PutUint32(packet, n)
		return packet
	}
	invalidBSON := bytes.Clone(ping)
	invalidBSON[len(invalidBSON)-1] = 1
	cases := map[string][]byte{
		"short header":        msg[:15],
		"negative length":     withLength(0xffffffff),
		"length below header": withLength(15),
		"short frame":         msg[:len(msg)-1],
		"extra frame bytes":   append(query, 0),
		"unsupported opcode":  frame(OP_COMMAND, ping),
		"invalid insert":      frame(OP_INSERT, ping),
		"short flags":         frame(OP_MSG, []byte{0, 0, 0}),
		"missing body":        frame(OP_MSG, make([]byte, 4)),
		"missing BSON":        frame(OP_MSG, msgBody(nil)),
		"duplicate body":      frame(OP_MSG, append(msgBody(ping), append([]byte{0}, ping...)...)),
		"truncated sequence":  frame(OP_MSG, append(msgBody(ping), 1)),
		"unknown kind":        frame(OP_MSG, []byte{0, 0, 0, 0, 9}),
		"required flag":       frame(OP_MSG, append([]byte{4, 0, 0, 0, 0}, ping...)),
		"invalid BSON":        frame(OP_MSG, msgBody(invalidBSON)),
		"empty command":       frame(OP_MSG, msgBody([]byte{5, 0, 0, 0, 0})),
		"zero document size":  frame(OP_MSG, msgBody([]byte{0, 0, 0, 0})),
		"document overrun":    frame(OP_MSG, msgBody(ping[:len(ping)-1])),
		"short query flags":   frame(OP_QUERY, []byte{0}),
		"missing collection":  frame(OP_QUERY, queryBody("db.", ping)),
		"missing database":    frame(OP_QUERY, queryBody(".$cmd", ping)),
		"missing terminator":  frame(OP_QUERY, []byte{0, 0, 0, 0, 'd', 'b'}),
		"missing skip":        frame(OP_QUERY, queryBody("db.$cmd", nil)[:12]),
		"missing return":      frame(OP_QUERY, queryBody("db.$cmd", nil)[:16]),
		"missing query":       frame(OP_QUERY, queryBody("db.$cmd", nil)),
		"invalid query":       frame(OP_QUERY, queryBody("db.$cmd", invalidBSON)),
		"truncated query":     frame(OP_QUERY, queryBody("db.$cmd", ping[:6])),
		"truncated selector":  frame(OP_QUERY, queryBody("db.$cmd", append(ping, 1))),
		"extra selector":      frame(OP_QUERY, queryBody("db.$cmd", bytes.Repeat(ping, 3))),
	}
	for name, packet := range cases {
		t.Run(name, func(t *testing.T) {
			var conn bytes.Buffer
			if NewServer().OnMessage(&conn, packet) || conn.Len() != 0 {
				t.Errorf("accepted invalid request or wrote a reply: %x", conn.Bytes())
			}
		})
	}
}

type brokenConn struct {
	io.Reader
	err error
}

func (c brokenConn) Write(p []byte) (int, error) { return len(p) - 1, c.err }

func TestReplyWriteFailure(t *testing.T) {
	ping := document(t, bson.D{{Key: "ping", Value: 1}})
	for _, packet := range [][]byte{
		frame(OP_QUERY, queryBody("db.$cmd", ping)),
		frame(OP_MSG, msgBody(ping)),
	} {
		for _, err := range []error{nil, errors.New("closed")} {
			if NewServer().OnMessage(brokenConn{err: err}, packet) {
				t.Error("connection kept open after partial reply")
			}
		}
	}
}

func TestMsgFlags(t *testing.T) {
	ping := document(t, bson.D{{Key: "ping", Value: 1}})
	for _, tt := range []struct {
		flags           uint32
		accepted, reply bool
	}{
		{1, false, false},     // unsupported checksum
		{2, true, false},      // moreToCome
		{1 << 16, true, true}, // exhaustAllowed
		{1 << 31, true, true}, // optional bit
	} {
		body := msgBody(ping)
		binary.LittleEndian.PutUint32(body, tt.flags)
		var conn bytes.Buffer
		if ok := NewServer().OnMessage(&conn, frame(OP_MSG, body)); ok != tt.accepted || (conn.Len() > 0) != tt.reply {
			t.Errorf("flags %#x: accepted=%v, reply bytes=%d", tt.flags, ok, conn.Len())
		}
	}
}

func TestUnencodableReply(t *testing.T) {
	if responseFrame(1, OP_MSG, encodeReply(bson.M{"value": make(chan int)})) != nil {
		t.Error("reported success or wrote data after BSON marshal error")
	}
}

func FuzzDecodeCommand(f *testing.F) {
	ping := document(f, bson.D{{Key: "ping", Value: 1}})
	f.Add(OP_MSG, msgBody(ping))
	f.Add(OP_MSG, msgBody(document(f, bson.D{{Key: "saslStart", Value: 1}, {Key: "mechanism", Value: "SCRAM-SHA-256"}, {Key: "payload", Value: []byte("test")}, {Key: "$db", Value: "admin"}})))
	f.Add(OP_QUERY, queryBody("db.$cmd", ping))
	f.Add(OP_QUERY, queryBody("db.$cmd", bytes.Repeat(ping, 2)))
	f.Add(OP_QUERY, queryBody("db.items", ping))
	f.Add(OP_INSERT, append([]byte("\x00\x00\x00\x00db.items\x00"), ping...))
	f.Add(OP_GET_MORE, append([]byte("\x00\x00\x00\x00db.items\x00"), make([]byte, 12)...))
	insert := document(f, bson.D{{Key: "insert", Value: "items"}})
	f.Add(OP_MSG, append(msgBody(insert), sequence("documents", ping)...))
	f.Add(OP_MSG, make([]byte, 4))
	f.Add(OP_MSG, msgBody(document(f, bson.D{{Key: "find", Value: "orders"}, {Key: "$db", Value: "shop"}})))
	f.Add(OP_KILL_CURSORS, binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint32(make([]byte, 4), 1), 42))
	f.Fuzz(func(t *testing.T, op int32, body []byte) {
		packet := frame(op, body)
		InspectLiveCommand(packet)
		name, _ := CommandName(packet)
		InspectLogin(packet, name)
		if c, ok := InspectCommand(packet); ok {
			if c.Name == "killCursors" {
				c.SplitKills(packet, func(id int64) bool { return id == 42 })
			}
			if c.CanServeRead() && (!c.Read || c.Database == "" || c.BSON.Validate() != nil) {
				t.Fatalf("invalid routed command for opcode %d", op)
			}
		}
		req, err := decodeCommand(op, body)
		if e, envelopeErr := readEnvelope(op, body); envelopeErr == nil {
			if raw, database, name := e.driverCommand(); raw != nil {
				if err != nil || database == "" || name == "" || raw.Validate() != nil || name != req.doc[0].Key || database != getDBFromD(req.doc) {
					t.Fatalf("inconsistent fast path for opcode %d", op)
				}
			}
		}
		if err == nil && (len(req.doc) == 0 || op == OP_QUERY && req.noReply) {
			t.Fatalf("invalid decoded command: %v, noReply=%v", req.doc, req.noReply)
		}
	})
}
