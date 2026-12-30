package protocol

import (
	"bytes"
	"encoding/binary"
	"testing"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

type legacyConn struct {
	bytes.Buffer
	ctx any
}

func (c *legacyConn) Context() any     { return c.ctx }
func (c *legacyConn) SetContext(v any) { c.ctx = v }

func legacyBody(flags uint32, tail ...[]byte) []byte {
	body := binary.LittleEndian.AppendUint32(nil, flags)
	body = append(body, "shop.sales.items\x00"...)
	return append(body, bytes.Join(tail, nil)...)
}

func TestLegacyWrites(t *testing.T) {
	mt := mockBackend(t)
	doc := document(t, bson.D{{Key: "_id", Value: 1}})
	flags := func(n uint32) []byte { return binary.LittleEndian.AppendUint32(nil, n) }
	for _, tt := range []struct {
		op       int32
		body     []byte
		expected string
	}{
		{OP_INSERT, legacyBody(1, doc, doc), "insert"},
		{OP_UPDATE, legacyBody(0, flags(3), doc, doc), "update"},
		{OP_DELETE, legacyBody(0, flags(1), doc), "delete"},
	} {
		mt.AddMockResponses(mtest.CreateSuccessResponse())
		var conn legacyConn
		if !NewServer().OnMessage(&conn, frame(tt.op, tt.body)) || conn.Len() != 0 {
			t.Fatal("legacy writes must not receive a reply")
		}
		ev := mt.GetStartedEvent()
		if ev == nil || ev.CommandName != tt.expected || ev.DatabaseName != "shop" ||
			ev.Command.Lookup(tt.expected).StringValue() != "sales.items" {
			t.Fatalf("wrong namespace: %+v", ev)
		}
		cmd := ev.Command
		switch tt.op {
		case OP_INSERT:
			if cmd.Lookup("ordered").Boolean() || !bytes.Equal(cmd.Lookup("documents", "1").Document(), doc) {
				t.Errorf("insert %v", cmd)
			}
		case OP_UPDATE:
			u := cmd.Lookup("updates", "0").Document()
			if !u.Lookup("upsert").Boolean() || !u.Lookup("multi").Boolean() || !bytes.Equal(u.Lookup("u").Document(), doc) {
				t.Errorf("update %v", cmd)
			}
		case OP_DELETE:
			if cmd.Lookup("deletes", "0", "limit").Int32() != 1 {
				t.Errorf("delete %v", cmd)
			}
		}
	}
}

func TestLegacyWriteStatusIsPerConnection(t *testing.T) {
	mt := mockBackend(t)
	mt.AddMockResponses(
		mtest.CreateWriteErrorsResponse(mtest.WriteError{Code: 11000, Message: "duplicate"}),
		mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 1}),
	)
	s := NewServer()
	insert := frame(OP_INSERT, legacyBody(0, document(t, bson.D{{Key: "v", Value: 1}})))
	gle := frame(OP_QUERY, queryBody("shop.$cmd", document(t, bson.D{{Key: "getlasterror", Value: 1}, {Key: "w", Value: 1}})))
	var a, b legacyConn
	for _, c := range []*legacyConn{&a, &b} {
		if !s.OnMessage(c, insert) || c.Len() != 0 {
			t.Fatal("unexpected insert reply")
		}
	}
	for _, c := range []*legacyConn{&b, &a} {
		if !s.OnMessage(c, gle) || c.Len() < 36 || c.Context() != nil {
			t.Fatal("missing getLastError reply or stale status")
		}
	}
	failed, passed := bson.Raw(a.Bytes()[36:]), bson.Raw(b.Bytes()[36:])
	if failed.Lookup("code").Int32() != 11000 || passed.Lookup("n").Int32() != 1 || passed.Lookup("code").Type != 0 {
		t.Fatalf("unexpected getLastError replies %v %v", failed, passed)
	}
	if len(mt.GetAllStartedEvents()) != 2 {
		t.Fatal("getLastError must be handled locally")
	}
}

func TestInvalidLegacyRequests(t *testing.T) {
	doc := document(t, bson.D{{Key: "_id", Value: 1}})
	fields := make([]byte, 8)
	for _, tt := range []struct {
		op   int32
		body []byte
	}{
		{OP_INSERT, legacyBody(0)}, {OP_INSERT, legacyBody(2, doc)},
		{OP_UPDATE, legacyBody(1, fields[:4], doc, doc)}, {OP_UPDATE, legacyBody(0, fields[:4], doc)},
		{OP_DELETE, legacyBody(0, fields[:4], doc, doc)}, {OP_DELETE, legacyBody(0, []byte{2, 0, 0, 0}, doc)},
		{OP_GET_MORE, legacyBody(0, fields)}, {OP_GET_MORE, legacyBody(0, make([]byte, 12))},
		{OP_QUERY, legacyBody(1, fields, doc)}, {OP_QUERY, legacyBody(0, fields, doc, doc, doc)},
		{OP_QUERY, legacyBody(0, []byte{0, 0, 0, 0, 0, 0, 0, 128}, doc)},
	} {
		if _, err := decodeCommand(tt.op, tt.body); err == nil {
			t.Errorf("accepted invalid %d: %x", tt.op, tt.body)
		}
	}
}

func TestLegacyExhaustBatches(t *testing.T) {
	mt := mockBackend(t)
	doc := bson.D{{Key: "_id", Value: 1}}
	mt.AddMockResponses(
		mtest.CreateCursorResponse(42, "shop.sales.items", mtest.FirstBatch, doc, doc),
		mtest.CreateCursorResponse(42, "shop.sales.items", mtest.NextBatch, doc),
		mtest.CreateSuccessResponse(),
	)
	body := legacyBody(64, []byte{0, 0, 0, 0, 2, 0, 0, 0}, document(t, bson.D{}))
	var conn legacyConn
	if !NewServer().OnMessage(&conn, frame(OP_QUERY, body)) {
		t.Fatal("exhaust query rejected")
	}
	cursor := conn.Context().(*ExhaustCursor)
	for i := 0; i < 2; i++ {
		if i == 1 {
			if more, sent := cursor.Next(&conn); !more || !sent {
				t.Fatal("missing second batch")
			}
		}
		var header MsgHeader
		var reply OpReply
		if binary.Read(&conn, binary.LittleEndian, &header) != nil || binary.Read(&conn, binary.LittleEndian, &reply) != nil ||
			header.ResponseTo != 123 || header.OpCode != OP_REPLY || reply.CursorID != 42 ||
			reply.NumberReturned != int32(2-i) || reply.StartingFrom != int32(2*i) ||
			!bytes.Equal(conn.Bytes(), bytes.Repeat(document(t, doc), 2-i)) {
			t.Fatalf("batch %d: %+v %+v", i, header, reply)
		}
		conn.Reset()
	}
	cursor.Close()
	cursor.Close()
	events := mt.GetAllStartedEvents()
	if len(events) != 3 || events[1].Command.Lookup("getMore").Int64() != 42 ||
		events[2].Command.Lookup("cursors", "0").Int64() != 42 || events[2].CommandName != "killCursors" {
		t.Fatalf("cursor not fetched and released exactly once: %+v", events)
	}
}
