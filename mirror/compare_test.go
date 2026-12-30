package mirror

import (
	"context"
	"errors"
	"slices"
	"testing"

	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/bson"
)

func TestComparison(t *testing.T) {
	entries := func(key string, docs ...bson.M) bson.Raw { return raw(bson.M{"ok": 1, key: docs}) }
	writeErr := func(i, code int) bson.M { return bson.M{"index": i, "code": code} }
	upsert := func(id any) bson.Raw { return entries("upserted", bson.M{"index": 0, "_id": id}) }
	values := func(v ...any) bson.Raw { return raw(bson.M{"ok": 1, "values": v}) }
	for _, test := range []struct {
		name   string
		sorted bool
		a, b   bson.Raw
		reason string
	}{
		{"find", false, batch(0, "firstBatch", 1, 2), batch(0, "firstBatch", 2, 1), ""},
		{"find", true, batch(0, "firstBatch", 1, 2), batch(0, "firstBatch", 2, 1), "result_content"},
		{"aggregate", false, batch(0, "firstBatch", 1, 1, 2), batch(0, "firstBatch", 1, 2, 2), "result_content"},
		{"distinct", false, values("one", 2), values(2, "one"), ""},
		{"distinct", false, values(int32(2)), values(int64(2)), "result_content"},
		{"count", false, count(3), raw(bson.M{"ok": 1.0, "n": int64(3), "operationTime": 12}), ""},
		{"insert", false, count(1), raw(bson.M{"ok": 0, "code": 121}), "command_error"},
		{"delete", false, count(1), count(2), "n"},
		{"update", false, raw(bson.M{"ok": 1, "nModified": 1}), raw(bson.M{"ok": 1, "nModified": 0}), "nModified"},
		{"update", false, upsert(int64(4)), upsert(int32(4)), "upserted"},
		{"update", false, upsert("x"), upsert("x"), ""},
		{"insert", false, entries("writeErrors", writeErr(2, 1), writeErr(1, 2)), entries("writeErrors", writeErr(1, 2), writeErr(2, 1)), ""},
		{"insert", false, entries("writeErrors", writeErr(1, 11000)), entries("writeErrors", writeErr(2, 11000)), "writeErrors"},
		{"insert", false, entries("writeErrors", writeErr(1, 11000)), entries("writeErrors", writeErr(1, 100)), "writeErrors"},
		{"update", false, count(1), raw(bson.M{"ok": 1, "n": 1, "writeConcernError": bson.M{"code": 64}}), "writeConcernError"},
		{"findAndModify", false, raw(bson.M{"ok": 1, "value": 1}), raw(bson.M{"ok": 1, "value": 2}), "value"},
		{"findandmodify", false, raw(bson.M{"ok": 1, "lastErrorObject": bson.M{"n": 1}}), raw(bson.M{"ok": 1, "lastErrorObject": bson.M{"n": 0}}), "lastErrorObject.n"},
	} {
		diff, ok := compare(protocol.MirrorCommand{Name: test.name, Sorted: test.sorted}, test.a, test.b)
		if !ok || diff != test.reason {
			t.Errorf("%s got %q %t, expected %q", test.name, diff, ok, test.reason)
		}
	}
	for _, broken := range []bson.Raw{nil, {0}, raw(bson.M{"ok": 1}), batch(1, "firstBatch", 1)} {
		if _, ok := compare(protocol.MirrorCommand{Name: "find"}, batch(0, "firstBatch"), broken); ok {
			t.Error("compared invalid or partial result")
		}
	}
}

func TestBatchOffsetsStopAndNoDuplicateRetry(t *testing.T) {
	for _, ordered := range []bool{false, true} {
		var calls []int
		v := Verifier{cfg: testConfig(), execute: func(ctx context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, error) {
			i := int(cmd.BSON.Lookup("chunk").Int32())
			calls = append(calls, i)
			if i == 1 {
				return raw(bson.M{"ok": 1, "n": 1, "nModified": 0,
					"writeErrors": bson.A{bson.M{"index": 1, "code": 11000}},
					"upserted":    bson.A{bson.M{"index": 0, "_id": "new"}},
				}), true, nil
			}
			return raw(bson.M{"ok": 1, "n": 2, "nModified": 2}), true, nil
		}}
		cmd := protocol.MirrorCommand{Name: "update"}
		for i := range 3 {
			doc := raw(bson.M{"chunk": i, "ordered": ordered})
			cmd.Parts = append(cmd.Parts, protocol.WritePart{Offset: 2 * i, BSON: doc})
		}
		cmd.BSON = cmd.Parts[0].BSON
		got, _, fail := v.attempt(t.Context(), cmd)
		want := []int{0, 1, 2}
		if ordered {
			want = want[:2]
		}
		n, _ := got.Lookup("n").AsInt64OK()
		modified, _ := got.Lookup("nModified").AsInt64OK()
		index, _ := got.Lookup("writeErrors", "0", "index").AsInt64OK()
		u, _ := got.Lookup("upserted", "0", "index").AsInt64OK()
		if fail || !slices.Equal(calls, want) || n != int64(len(want)*2-1) || modified != n-1 || index != 3 || u != 2 {
			t.Fatalf("ordered=%t calls=%v got=%v", ordered, calls, got)
		}
		calls = nil
		v.execute = func(ctx context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, error) {
			i := int(cmd.BSON.Lookup("chunk").Int32())
			calls = append(calls, i)
			if i == 1 {
				return nil, true, errors.New("connection lost")
			}
			return count(2), true, nil
		}
		if _, uncertain, fail := v.attempt(t.Context(), cmd); !fail || !uncertain || !slices.Equal(calls, []int{0, 1}) {
			t.Fatalf("write replay after partial success: %v", calls)
		}
	}
}
