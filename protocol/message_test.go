package protocol

import (
	"bytes"
	"net/url"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

// Use the real driver with its in-memory deployment. No mongod or URI is required.
func mockBackend(t *testing.T) *mtest.T {
	t.Helper()
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock).ShareClient(true))
	oldDB, oldAddr := db, exposeAddr
	t.Cleanup(func() { RegisterMongoDB(oldDB); RegisterExposeAddress(oldAddr) })
	RegisterMongoDB(mt.Client)
	return mt
}

func TestDatabaseAndCommand(t *testing.T) {
	for _, tt := range []struct {
		value any
		want  string
	}{
		{"store", "store"}, {nil, "admin"}, {"", "admin"}, {123, "admin"},
	} {
		if got := getDBFromD(bson.D{{Key: "$db", Value: tt.value}}); got != tt.want {
			t.Errorf("$db=%v: got %q, want %q", tt.value, got, tt.want)
		}
	}
	if got := getDBFromD(nil); got != "admin" {
		t.Errorf("default database %q", got)
	}
	msg := bson.D{
		{Key: "find", Value: "items"},
		{Key: "$db", Value: "shop"},
		{Key: "filter", Value: bson.D{{Key: "$or", Value: bson.A{}}}},
		{Key: "lsid", Value: "local"},
		{Key: "$readPreference", Value: "secondary"},
		{Key: "limit", Value: 2},
	}
	if cmd := commandDocument(msg); !reflect.DeepEqual(cmd, bson.D{msg[0], msg[2], msg[5]}) {
		t.Errorf("unexpected forwarded command %v", cmd)
	}
}

func TestForwardCommand(t *testing.T) {
	mt := mockBackend(t)
	mt.AddMockResponses(mtest.CreateSuccessResponse(bson.E{Key: "answer", Value: 42}))
	cmd := bson.D{
		{Key: "find", Value: "items"},
		{Key: "$db", Value: "shop"},
		{Key: "lsid", Value: bson.D{{Key: "client", Value: 123}}},
		{Key: "$ignored", Value: "test"},
		{Key: "filter", Value: bson.D{{Key: "sku", Value: "book"}}},
		{Key: "limit", Value: 2},
	}
	got := roundTrip(t, frame(OP_MSG, msgBody(document(t, cmd))))
	if got["answer"] != int32(42) || got["ok"] != int32(1) {
		t.Fatalf("reply: %v", got)
	}
	ev := mt.GetStartedEvent()
	if ev == nil || ev.DatabaseName != "shop" || ev.CommandName != "find" {
		t.Fatalf("driver command: %+v", ev)
	}
	if ev.Command.Lookup("filter", "sku").StringValue() != "book" || ev.Command.Lookup("limit").Int32() != 2 ||
		ev.Command.Lookup("$ignored").Type != 0 || ev.Command.Lookup("lsid", "client").Type != 0 {
		t.Errorf("unexpected driver fields %s", ev.Command)
	}
}

func TestLegacyNamespaceAndSelector(t *testing.T) {
	mt := mockBackend(t)
	cmd := document(t, bson.D{{Key: "count", Value: "records"}})
	selector := document(t, bson.D{{Key: "n", Value: 1}})
	mt.AddMockResponses(mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 7}))
	got := roundTrip(t, frame(OP_QUERY, queryBody("archive.$cmd", append(cmd, selector...))))
	ev := mt.GetStartedEvent()
	if got["n"] != int32(7) || ev == nil || ev.DatabaseName != "archive" || ev.CommandName != "count" || ev.Command.Lookup("n").Type != 0 {
		t.Fatalf("reply: %v, driver command: %+v", got, ev)
	}
}

func TestHandshake(t *testing.T) {
	for _, name := range []string{"ismaster", "isMaster", "hello"} {
		t.Run(name, func(t *testing.T) {
			mt := mockBackend(t)
			const addr = "adapter:28019"
			RegisterExposeAddress(addr)
			mt.AddMockResponses(mtest.CreateSuccessResponse(
				bson.E{Key: "hosts", Value: bson.A{"private:27017"}},
				bson.E{Key: "setName", Value: "private"},
				bson.E{Key: "minWireVersion", Value: 0},
				bson.E{Key: "maxWireVersion", Value: 21},
				bson.E{Key: "maxMessageSizeBytes", Value: 48_000_000},
				bson.E{Key: "maxWriteBatchSize", Value: 100_000},
				bson.E{Key: "logicalSessionTimeoutMinutes", Value: 30},
			))
			doc := document(t, bson.D{{Key: name, Value: 1}, {Key: "$db", Value: "other"}})
			got := roundTrip(t, frame(OP_MSG, msgBody(doc)))
			field := "ismaster"
			if name == "hello" {
				field = "isWritablePrimary"
			}
			if got[field] != true || got["primary"] != addr || got["me"] != addr || !reflect.DeepEqual(got["hosts"], bson.A{addr}) ||
				got["setName"] != nil || got["minWireVersion"] != int32(0) || got["maxWireVersion"] != int32(21) ||
				got["logicalSessionTimeoutMinutes"] != int32(30) || got["maxMessageSizeBytes"] != int32(maxCommandSize) ||
				got["maxWriteBatchSize"] != int32(maxInlineBatch) {
				t.Errorf("unexpected handshake %v", got)
			}
			if ev := mt.GetStartedEvent(); ev == nil || ev.DatabaseName != "admin" || ev.CommandName != name {
				t.Errorf("upstream handshake %+v", ev)
			}
		})
	}
}

func TestSpecialCommands(t *testing.T) {
	mt := mockBackend(t)
	got := messageHandle(bson.D{{Key: "getnonce", Value: 1}})
	if got.Lookup("ok").Int32() != 1 || !regexp.MustCompile("^[a-zA-Z0-9]{16}$").MatchString(got.Lookup("nonce").StringValue()) {
		t.Fatalf("nonce reply %v", got)
	}
	if got := messageHandle(bson.D{{Key: "$db", Value: "admin"}}); got.Lookup("ok").Int32() != 0 {
		t.Fatalf("empty command: %v", got)
	}
	if mt.GetStartedEvent() != nil {
		t.Fatal("local command sent to upstream")
	}
	mt.AddMockResponses(mtest.CreateSuccessResponse())
	messageHandle(bson.D{{Key: "ping", Value: 1}, {Key: "getnonce", Value: 1}, {Key: "ismaster", Value: 1}})
	if ev := mt.GetStartedEvent(); ev == nil || ev.CommandName != "ping" {
		t.Errorf("non-command key changed routing: %+v", ev)
	}
}

func TestBackendErrors(t *testing.T) {
	mt := mockBackend(t)
	if err := RegisterMongoDBByURI("invalid://example"); err == nil || db != mt.Client {
		t.Fatal("invalid URI accepted or existing backend replaced")
	}
	for _, name := range []string{"find", "ismaster"} {
		mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 13, Message: "denied"}))
		got := roundTrip(t, frame(OP_MSG, msgBody(document(t, bson.D{{Key: name, Value: 1}}))))
		if got["ok"] != int32(0) || !strings.Contains(got["errmsg"].(string), "denied") {
			t.Errorf("expected error, got %v", got)
		}
	}
}

func TestMoreToComeForwardsWithoutReply(t *testing.T) {
	mt := mockBackend(t)
	mt.AddMockResponses(mtest.CreateSuccessResponse())
	body := msgBody(document(t, bson.D{{Key: "insert", Value: "items"}}))
	body[0] = 2
	var conn bytes.Buffer
	if !NewServer().OnMessage(&conn, frame(OP_MSG, body)) || conn.Len() != 0 || mt.GetStartedEvent() == nil {
		t.Fatal("moreToCome must forward without writing a reply")
	}
}

func TestClientLifecycle(t *testing.T) {
	old := db
	t.Cleanup(func() { RegisterMongoDB(old) })
	uri := "mongodb://" + url.PathEscape(filepath.Join(t.TempDir(), "missing.sock")) + "/"
	if err := RegisterMongoDBByURI(uri); err != nil {
		t.Fatal(err)
	}
	if db == nil {
		t.Fatal("no registered client")
	}
	for range 2 {
		if err := DisconnectMongoDB(t.Context()); err != nil || db != nil {
			t.Fatalf("disconnect: %v, client still registered: %t", err, db != nil)
		}
	}
}
