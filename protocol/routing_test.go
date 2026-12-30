package protocol

import (
	"bytes"
	"encoding/binary"
	"testing"

	"go.mongodb.org/mongo-driver/bson"
)

func TestRoutedCommandPolicy(t *testing.T) {
	tests := []struct {
		name, key string
		value     any
		allowed   bool
	}{
		{"count", "query", bson.M{"state": "ok"}, true},
		{"find", "limit", 1, true},
		{"distinct", "key", "state", true},
		{"find", "readConcern", bson.M{"level": "majority"}, true},
		{"find", "readConcern", bson.M{"level": "snapshot"}, false},
		{"find", "readConcern", bson.M{"atClusterTime": 1}, false},
		{"find", "txnNumber", int64(3), false},
		{"find", "tailable", true, false},
		{"find", "$readPreference", bson.M{"mode": "secondary"}, false},
		{"find", "$db", "another", false},
		{"find", "lsid", "bad", false},
		{"aggregate", "pipeline", bson.A{bson.M{"$limit": 1}}, true},
		{"aggregate", "pipeline", bson.A{bson.M{"$sample": bson.M{}}, bson.M{"$out": "archive"}}, false},
		{"aggregate", "pipeline", bson.A{bson.M{"$merge": "items"}}, false},
		{"aggregate", "pipeline", bson.A{bson.M{"$changeStream": bson.M{}}}, false},
		{"insert", "documents", bson.A{}, false},
		{"saslStart", "payload", "secret", false},
	}
	for _, tc := range tests {
		d := bson.D{{Key: tc.name, Value: "items"}, {Key: tc.key, Value: tc.value}, {Key: "$db", Value: "shop"}}
		if tc.name == "aggregate" {
			d = append(d, bson.E{Key: "cursor", Value: bson.M{}})
		}
		packet := frame(OP_MSG, msgBody(document(t, d)))
		cmd, ok := InspectCommand(packet)
		if (ok && cmd.CanServeRead()) != tc.allowed {
			t.Errorf("wrong route %s %s %v", tc.name, tc.key, tc.value)
		}
	}
	d := bson.D{{Key: "find", Value: "orders"}, {Key: "$db", Value: "shop"}, {Key: "lsid", Value: bson.M{"id": "private"}}, {Key: "$clusterTime", Value: 1}, {Key: "filter", Value: bson.M{"_id": 1}}}
	packet := frame(OP_MSG, msgBody(document(t, d)))
	cmd, ok := InspectCommand(packet)
	want := document(t, bson.D{d[0], d[4]})
	if !ok || !cmd.CanServeRead() || !bytes.Equal(cmd.BSON, want) || cmd.Session == "" {
		t.Fatal(cmd)
	}
	for _, flag := range []uint32{2, 1 << 16, 1} {
		binary.LittleEndian.PutUint32(packet[16:], flag)
		if _, ok = InspectCommand(packet); ok {
			t.Fatal(flag)
		}
	}
}

func TestRouteOldQueryAndKill(t *testing.T) {
	cmd, ok := InspectCommand(frame(OP_QUERY, queryBody("shop.items", document(t, bson.D{{Key: "x", Value: 2}}))))
	if !ok || !cmd.Legacy || !cmd.CanServeRead() || cmd.Name != "find" || cmd.BSON.Lookup("filter", "x").Int32() != 2 {
		t.Fatal(cmd)
	}
	doc := encodeReply(bson.M{"ok": 1, "cursor": bson.M{"id": int64(77), "firstBatch": bson.A{bson.M{"x": 2}}}})
	out := cmd.ReadReply(doc, 5)
	if binary.LittleEndian.Uint32(out[8:]) != 123 || binary.LittleEndian.Uint32(out[28:]) != 5 || ReplyDocument(out, true).Lookup("cursor", "id").Int64() != 77 {
		t.Fatal(out)
	}
	get := frame(OP_GET_MORE, legacyBody(0, binary.LittleEndian.AppendUint64(make([]byte, 4), 77)))
	cmd, ok = InspectCommand(get)
	if !ok || cmd.Name != "getMore" || cmd.Collection != "sales.items" || cmd.BSON.Lookup("getMore").Int64() != 77 {
		t.Fatal(cmd)
	}
	kill := binary.LittleEndian.AppendUint32(make([]byte, 4), 2)
	kill = binary.LittleEndian.AppendUint64(kill, 77)
	kill = binary.LittleEndian.AppendUint64(kill, 88)
	f := frame(OP_KILL_CURSORS, kill)
	cmd, ok = InspectCommand(f)
	if !ok || !cmd.SplitKills(f, func(id int64) bool { return id == 77 }) || len(cmd.KillIDs) != 1 || cmd.KillIDs[0] != 77 ||
		len(cmd.LegacyKill) != 32 || binary.LittleEndian.Uint32(cmd.LegacyKill[20:]) != 1 || binary.LittleEndian.Uint64(cmd.LegacyKill[24:]) != 88 {
		t.Fatal(cmd)
	}
	for i := range len(f) {
		if c, ok := InspectCommand(f[:i]); ok && c.SplitKills(f[:i], func(int64) bool { return true }) {
			t.Fatalf("accepted truncated kill %d", i)
		}
	}
}

func TestCutoverCommandGuards(t *testing.T) {
	for _, d := range []bson.D{
		{{Key: "insert", Value: "items"}, {Key: "txnNumber", Value: int64(3)}},
		{{Key: "find", Value: "items"}, {Key: "autocommit", Value: false}},
		{{Key: "commitTransaction", Value: 1}},
		{{Key: "saslStart", Value: 1}},
		{{Key: "hello", Value: 1}, {Key: "speculativeAuthenticate", Value: bson.M{}}},
	} {
		for _, f := range [][]byte{
			frame(OP_MSG, msgBody(document(t, d))),
			frame(OP_QUERY, queryBody("admin.$cmd", document(t, d))),
		} {
			if CutoverSafe(f) {
				t.Fatalf("admitted %s", d[0].Key)
			}
			reply := NewServer().CommandFailure(f, d[0].Key, 20, "unsupported").PrimaryReply()
			if binary.LittleEndian.Uint32(reply[8:]) != 123 || ReplyDocument(reply, false).Lookup("code").Int32() != 20 {
				t.Fatal("uncorrelated refusal")
			}
		}
	}
	valid := bson.D{{Key: "insert", Value: "items"}, {Key: "documents", Value: bson.A{bson.M{"txnNumber": 3}}}}
	if !CutoverSafe(frame(OP_MSG, msgBody(document(t, valid)))) || CutoverSafe(nil) || CutoverSafe(frame(OP_MSG, []byte{1, 0, 0, 0})) {
		t.Fatal("incorrect guard on business fields or malformed input")
	}
}
