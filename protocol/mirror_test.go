package protocol

import (
	"bytes"
	"encoding/binary"
	"testing"

	"go.mongodb.org/mongo-driver/bson"
)

func mirrorReply(t *testing.T, doc bson.D) []byte {
	t.Helper()
	out := frame(OP_MSG, msgBody(document(t, doc)))
	binary.LittleEndian.PutUint32(out[8:], 123)
	return out
}

func TestMirrorOldWireEnvelopes(t *testing.T) {
	query := frame(OP_QUERY, queryBody("shop.$cmd", document(t, bson.D{{Key: "count", Value: "items"}})))
	var response bytes.Buffer
	doc := document(t, bson.D{{Key: "ok", Value: 1.0}, {Key: "n", Value: 3}})
	if !writeReply(&response, 123, OpReply{}, []bson.Raw{doc}) {
		t.Fatal("reply")
	}
	cmd, source, reason := DecodeMirror(query, response.Bytes())
	if name, ok := CommandName(query); !ok || name != "count" || reason != "" || cmd.Database != "shop" || !bytes.Equal(source, doc) {
		t.Fatalf("legacy command %q %q %q", name, cmd.Name, reason)
	}
	response.Reset()
	row := document(t, bson.D{{Key: "_id", Value: 3}})
	if !writeReply(&response, 123, OpReply{CursorID: 42}, []bson.Raw{row}) {
		t.Fatal("reply")
	}
	legacy := frame(OP_QUERY, queryBody("shop.items", document(t, bson.D{})))
	cmd, source, reason = DecodeMirror(legacy, response.Bytes())
	if name, ok := CommandName(legacy); !ok || name != "find" || reason != "" || cmd.Database != "shop" ||
		source.Lookup("cursor", "id").Int64() != 42 || !bytes.Equal(source.Lookup("cursor", "firstBatch", "0").Document(), row) {
		t.Fatalf("legacy find %q %q %q", name, cmd.Name, reason)
	}
	response.Reset()
	if !writeReply(&response, 123, OpReply{}, nil) {
		t.Fatal("empty reply")
	}
	tail := binary.LittleEndian.AppendUint64(make([]byte, 4), 42)
	get := frame(OP_GET_MORE, legacyBody(0, tail))
	if name, ok := CommandName(get); !ok || name != "getMore" {
		t.Fatalf("legacy getMore %q", name)
	}
	cmd, source, reason = DecodeMirror(get, response.Bytes())
	if reason != "" || cmd.Name != "getMore" || source.Lookup("cursor", "firstBatch").Type != bson.TypeArray {
		t.Fatal(reason)
	}
}

func TestMirrorBodyAfterSequence(t *testing.T) {
	doc := document(t, bson.D{{Key: "z", Value: int64(1)}, {Key: "a", Value: 2}})
	body := document(t, bson.D{
		{Key: "insert", Value: "items"}, {Key: "ordered", Value: false},
		{Key: "lsid", Value: bson.M{"id": "source"}}, {Key: "$db", Value: "shop"}, {Key: "$clusterTime", Value: 123},
	})
	packet := frame(OP_MSG, bytes.Join([][]byte{make([]byte, 4), sequence("documents", doc), {0}, body}, nil))
	if name, ok := CommandName(packet); !ok || name != "insert" {
		t.Fatal("sequence before body")
	}
	reply := mirrorReply(t, bson.D{{Key: "ok", Value: 1}})
	cmd, _, why := DecodeMirror(packet, reply)
	if why != "" || cmd.Name != "insert" || cmd.Database != "shop" || cmd.Read || cmd.BSON.Lookup("lsid").Type != 0 ||
		cmd.BSON.Lookup("$clusterTime").Type != 0 || cmd.BSON.Lookup("$db").Type != 0 || !bytes.Equal(cmd.BSON.Lookup("documents", "0").Document(), doc) {
		t.Fatalf("wrong shadow BSON or leaked source metadata: %v %q", cmd.BSON, why)
	}
	for n := 0; n < len(packet); n++ {
		CommandName(packet[:n])
		DecodeMirror(packet[:n], reply)
	}
	for n := 0; n < len(reply); n++ {
		if _, _, why := DecodeMirror(packet, reply[:n]); why == "" {
			t.Fatalf("accepted reply prefix of length %d", n)
		}
	}
	reply[8]++
	if _, _, why := DecodeMirror(packet, reply); why != "invalid_pair" {
		t.Fatal("responseTo ignored")
	}
}

func TestMirrorPolicy(t *testing.T) {
	reply := mirrorReply(t, bson.D{{Key: "ok", Value: 1}})
	for _, tt := range []struct {
		name, key string
		value     any
		why       string
	}{
		{"insert", "writeConcern", bson.M{"w": 0}, "unacknowledged"},
		{"update", "txnNumber", int64(1), "transaction_or_retryable_write"},
		{"delete", "autocommit", false, "transaction_or_retryable_write"},
		{"find", "readConcern", bson.M{"afterClusterTime": 1234}, "cluster_time"},
		{"find", "tailable", true, "streaming_read"},
		{"find", "limit", 1, "unstable_page"},
		{"find", "filter", bson.M{"_id": 1}, ""},
		{"aggregate", "pipeline", bson.A{bson.M{"$out": "archive"}}, "write_pipeline"},
		{"aggregate", "pipeline", bson.A{bson.M{"$merge": "archive"}}, "write_pipeline"},
		{"aggregate", "pipeline", bson.A{bson.M{"$changeStream": bson.M{}}}, "unsupported_stage"},
		{"aggregate", "pipeline", bson.A{bson.M{"$sample": bson.M{"size": 5}}}, "unsupported_stage"},
		{"aggregate", "pipeline", bson.A{bson.M{"$limit": 5}}, "unstable_page"},
		{"aggregate", "pipeline", bson.A{bson.M{"$match": bson.M{}}, bson.M{"$group": bson.M{"_id": "$a"}}, bson.M{"$sort": bson.M{"_id": 1}}, bson.M{"$limit": 5}}, ""},
		{"drop", "unused", true, "unsupported_command"},
		{"saslStart", "unused", true, "unsupported_command"},
	} {
		doc := bson.D{{Key: tt.name, Value: "items"}, {Key: tt.key, Value: tt.value}, {Key: "$db", Value: "shop"}}
		req := frame(OP_MSG, msgBody(document(t, doc)))
		cmd, _, why := DecodeMirror(req, reply)
		if why != tt.why || (why == "" && tt.name == "aggregate" && !cmd.Sorted) {
			t.Errorf("%s.%s: %q, expected %q", tt.name, tt.key, why, tt.why)
		}
	}
	req := frame(OP_MSG, msgBody(document(t, bson.D{{Key: "delete", Value: "items"}, {Key: "$db", Value: "shop"}})))
	if _, _, why := DecodeMirror(req, mirrorReply(t, bson.D{{Key: "ok", Value: 0}, {Key: "code", Value: 13}})); why != "source_rejected" {
		t.Fatal("replayed rejected write")
	}
	req[16] = 2
	if _, ok := CommandName(req); ok {
		t.Fatal("retained unacknowledged write")
	}
}

func TestSplitLargeSequence(t *testing.T) {
	docs := make([]bson.Raw, 5)
	for i := range docs {
		docs[i] = document(t, bson.D{{Key: "_id", Value: i}, {Key: "pad", Value: make([]byte, 80)}})
	}
	cmd := bson.D{{Key: "insert", Value: "items"}, {Key: "documents", Value: docs}}
	parts := splitWrite(cmd, 300)
	if len(parts) != 3 {
		t.Fatalf("expected 3 chunks, got %d", len(parts))
	}
	for i, p := range parts {
		if len(p.BSON) > 300 || p.Offset != 2*i || !bytes.Equal(p.BSON.Lookup("documents", "0").Document(), docs[i*2]) {
			t.Fatalf("bad chunk %d", i)
		}
	}
	if splitWrite(cmd, 8) != nil {
		t.Fatal("oversize document accepted")
	}
}
