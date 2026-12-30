package protocol

import (
	"bytes"
	"encoding/binary"
	"testing"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func sequence(key string, docs ...[]byte) []byte {
	out := append([]byte{1, 0, 0, 0, 0}, key...)
	out = append(out, 0)
	for _, doc := range docs {
		out = append(out, doc...)
	}
	binary.LittleEndian.PutUint32(out[1:], uint32(len(out)-1))
	return out
}

func TestWriteSequences(t *testing.T) {
	mt := mockBackend(t)
	body := document(t, bson.D{
		{Key: "bulkWrite", Value: 1}, {Key: "ordered", Value: false}, {Key: "$db", Value: "admin"},
	})
	op := document(t, bson.D{{Key: "insert", Value: 0}, {Key: "document", Value: bson.D{{Key: "_id", Value: 1}}}})
	ns := document(t, bson.D{{Key: "ns", Value: "shop.items"}})
	sections := bytes.Join([][]byte{make([]byte, 4), sequence("ops", op), {0}, body, sequence("nsInfo", ns)}, nil)
	mt.AddMockResponses(mtest.CreateSuccessResponse())
	roundTrip(t, frame(OP_MSG, sections))
	ev := mt.GetStartedEvent()
	if ev == nil || ev.CommandName != "bulkWrite" || ev.DatabaseName != "admin" ||
		!bytes.Equal(ev.Command.Lookup("ops", "0").Document(), op) ||
		!bytes.Equal(ev.Command.Lookup("nsInfo", "0").Document(), ns) {
		t.Fatalf("unexpected upstream command: %+v", ev)
	}
}

func TestInvalidSequences(t *testing.T) {
	body := msgBody(document(t, bson.D{{Key: "insert", Value: "items"}}))
	duplicate := msgBody(document(t, bson.D{{Key: "insert", Value: "items"}, {Key: "documents", Value: bson.A{}}}))
	doc := document(t, bson.D{{Key: "_id", Value: 1}})
	seq := sequence("documents", doc)
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	for name, data := range map[string][]byte{
		"missing body":             join(make([]byte, 4), seq),
		"negative size":            join(body, []byte{1, 0, 0, 0, 128}),
		"short size":               join(body, []byte{1, 4, 0, 0, 0}),
		"truncated":                join(body, seq[:len(seq)-1]),
		"missing terminator":       join(body, []byte{1, 5, 0, 0, 0, 'a'}),
		"invalid BSON":             join(body, sequence("documents", []byte{6, 0, 0, 0, 1, 0})),
		"broken second document":   join(body, sequence("documents", doc, doc[:4])),
		"body collision":           join(duplicate, seq),
		"duplicate field":          join(body, seq, seq),
		"wrong command":            join(body, sequence("updates", doc)),
		"reserved field":           join(body, sequence("$db", doc)),
		"unexpected trailing data": join(body, seq, []byte{1}),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeCommand(OP_MSG, data); err == nil {
				t.Fatal("invalid sequence accepted")
			}
		})
	}
}

func TestPreserveServerWriteResults(t *testing.T) {
	mt := mockBackend(t)
	writeError := mtest.CreateWriteErrorsResponse(mtest.WriteError{Index: 1, Code: 11000, Message: "duplicate"})
	concern := mtest.CreateWriteConcernErrorResponse(mtest.WriteConcernError{Code: 100, Message: "not satisfied"})
	for _, result := range []bson.D{
		append(writeError, bson.E{Key: "n", Value: 1}), concern,
		mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 2, Name: "BadValue", Message: "invalid"}),
	} {
		mt.AddMockResponses(result)
		got := messageHandle(bson.D{{Key: "insert", Value: "items"}})
		if commandSucceeded(got) || !bytes.Equal(got, document(t, result)) {
			t.Fatalf("lost original error reply: %v", got)
		}
	}
}

func TestRespectSmallerUpstreamLimits(t *testing.T) {
	mt := mockBackend(t)
	mt.AddMockResponses(mtest.CreateSuccessResponse(
		bson.E{Key: "maxMessageSizeBytes", Value: 8 << 20}, bson.E{Key: "maxWriteBatchSize", Value: 80},
	))
	got := messageHandle(bson.D{{Key: "hello", Value: 1}})
	if got.Lookup("maxMessageSizeBytes").Int32() != 8<<20 || got.Lookup("maxWriteBatchSize").Int32() != 80 {
		t.Fatalf("raised upstream limits: %v", got)
	}
}
