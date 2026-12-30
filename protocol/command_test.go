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

func TestDriverCommandMatchesTypedCommand(t *testing.T) {
	filter := bson.D{{Key: "$and", Value: bson.A{bson.D{{Key: "sku", Value: "abc"}}, bson.D{{Key: "stock", Value: bson.D{{Key: "$gt", Value: int64(3)}}}}}}}
	find := document(t, bson.D{
		{Key: "find", Value: "items"},
		{Key: "$db", Value: "shop"},
		{Key: "filter", Value: filter},
		{Key: "lsid", Value: bson.D{{Key: "id", Value: "ignored"}}},
		{Key: "sort", Value: bson.D{{Key: "b", Value: -1}, {Key: "a", Value: 1}}},
		{Key: "$readPreference", Value: bson.D{{Key: "mode", Value: "secondary"}}},
		{Key: "limit", Value: int64(7)},
	})
	insert := document(t, bson.D{{Key: "insert", Value: "items"}, {Key: "ordered", Value: false}})
	row := document(t, bson.D{{Key: "_id", Value: int64(12)}, {Key: "blob", Value: []byte{0, 1, 2}}})
	seq := sequence("documents", row, row)
	for _, tc := range []struct {
		op   int32
		body []byte
	}{
		{OP_MSG, msgBody(find)},
		{OP_QUERY, queryBody("archive.$cmd", find)},
		{OP_QUERY, queryBody("archive.$cmd", insert)},
		{OP_MSG, append(msgBody(insert), seq...)},
		{OP_MSG, bytes.Join([][]byte{make([]byte, 4), seq, {0}, insert}, nil)},
	} {
		original := bytes.Clone(tc.body)
		e, err := readEnvelope(tc.op, tc.body)
		if err != nil {
			t.Fatal(err)
		}
		r, err := e.decode()
		if err != nil {
			t.Fatal(err)
		}
		raw, dbName, name := e.driverCommand()
		if !bytes.Equal(raw, document(t, commandDocument(r.doc))) || dbName != getDBFromD(r.doc) || name != r.doc[0].Key || !bytes.Equal(tc.body, original) {
			t.Fatalf("changed command, database or input: %s %s %s", name, dbName, raw)
		}
	}
}

func TestDriverCommandRejectsInvalidNestedValues(t *testing.T) {
	bad := document(t, bson.D{{Key: "find", Value: "items"}, {Key: "filter", Value: bson.D{{Key: "flag", Value: true}}}})
	for _, offset := range []int{2, 3} {
		b := bytes.Clone(bad)
		b[len(b)-offset] = 2 // invalid embedded document terminator or boolean
		if raw, _, _ := (envelope{body: b}).driverCommand(); raw != nil {
			t.Fatal("malformed nested value reached fast path")
		}
	}
}
