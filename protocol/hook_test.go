package protocol

import (
	"bytes"
	"io"
	"testing"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestRequestHooks(t *testing.T) {
	mt := mockBackend(t)
	mt.AddMockResponses(
		mtest.CreateSuccessResponse(),
		mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 13, Message: "denied"}),
		mtest.CreateSuccessResponse(),
	)
	var events []RequestEvent
	server := NewServer(
		func(RequestEvent) { panic("observer failure") },
		func(e RequestEvent) { events = append(events, e) },
	)
	packet := frame(OP_MSG, msgBody(document(t, bson.D{{Key: "find", Value: "sales.history"}})))
	var conn bytes.Buffer
	if !server.OnMessage(&conn, packet) || !server.OnMessage(&conn, packet) || server.OnMessage(brokenConn{err: io.ErrClosedPipe}, packet) || server.OnMessage(&conn, nil) {
		t.Fatal("hook changed request handling")
	}
	if len(events) != 4 {
		t.Fatalf("expected one event per request, got %+v", events)
	}
	for i, e := range events {
		if e.Success != (i == 0) || e.Duration < 0 || (i < 3 && e.Command != "find") || (i == 3 && e.Command != "") {
			t.Errorf("event %d: %+v", i, e)
		}
	}
	if !NewServer().OnMessage(&conn, frame(OP_MSG, msgBody(document(t, bson.D{{Key: "getnonce", Value: 1}})))) || len(events) != 4 {
		t.Fatal("observer leaked to a second server")
	}
}

func TestCommandSucceeded(t *testing.T) {
	for _, ok := range []any{1, int32(1), int64(1), float64(1), true} {
		if !commandSucceeded(encodeReply(bson.M{"ok": ok})) {
			t.Errorf("success value %T rejected", ok)
		}
	}
	for _, doc := range []bson.M{nil, {"ok": 0}, {"ok": 1, "nErrors": 1}, {"ok": 1, "writeErrors": bson.A{bson.M{"code": 11000}}}, {"ok": 1, "writeConcernError": bson.M{}}} {
		if commandSucceeded(encodeReply(doc)) {
			t.Errorf("counted error as success: %v", doc)
		}
	}
}
