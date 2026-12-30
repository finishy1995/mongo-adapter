package mirror

import (
	"bytes"
	"context"
	"testing"

	"finishy1995/mongo-adapter/protocol"
	"go.mongodb.org/mongo-driver/bson"
)

func TestRepairReadFilters(t *testing.T) {
	for _, name := range []string{"find", "count", "distinct", "aggregate"} {
		for _, predicate := range []any{nil, bson.M{"$eq": nil}, bson.M{"$in": bson.A{1, nil}}} {
			query := bson.D{{Key: "tenant", Value: 8}, {Key: "field", Value: predicate}}
			arg := bson.E{Key: "query", Value: query}
			switch name {
			case "find":
				arg.Key = "filter"
			case "aggregate":
				arg = bson.E{Key: "pipeline", Value: bson.A{bson.M{"$match": query}, bson.M{"$limit": 5}}}
			}
			cmd := protocol.MirrorCommand{Read: true, Name: name, BSON: command(name, arg)}
			fixed, rule := repair(cmd, count(1), count(0), "result_count")
			if rule != "null_matches_undefined" || !bytes.Equal(cmd.BSON, command(name, arg)) {
				t.Fatalf("%s: expected target-only correction, got %s", name, rule)
			}
			filter := fixed.BSON.Lookup(arg.Key)
			if name == "aggregate" {
				if fixed.BSON.Lookup("pipeline", "1", "$limit").Int32() != 5 {
					t.Fatal("later pipeline stages changed")
				}
				filter = fixed.BSON.Lookup("pipeline", "0", "$match")
			}
			d := filter.Document()
			if d.Lookup("$and", "0", "tenant").Int32() != 8 ||
				!d.Lookup("$and", "1", "$or", "0", "field").Equal(raw(query).Lookup("field")) ||
				d.Lookup("$and", "1", "$or", "1", "field", "$type").StringValue() != "undefined" {
				t.Fatalf("incorrect filter: %s", d)
			}
		}
	}
	for _, query := range []bson.M{{"x.y": nil}, {"$expr": nil}, {"field": bson.M{"$ne": nil}}, {"x": bson.M{"y": nil}}} {
		cmd := protocol.MirrorCommand{Read: true, Name: "find", BSON: command("find", bson.E{Key: "filter", Value: query})}
		if _, rule := repair(cmd, count(1), count(0), "result_content"); rule != "" {
			t.Fatalf("unsafe read rewrite: %v", query)
		}
	}
}

func TestRepairProjectionOrder(t *testing.T) {
	for _, pair := range [][2]string{{"size", "size.h"}, {"size.h", "size"}} {
		projection := bson.D{{Key: pair[0], Value: 1}, {Key: "_id", Value: 0}, {Key: pair[1], Value: 1}}
		cmd := protocol.MirrorCommand{Read: true, Name: "find", BSON: command("find", bson.E{Key: "projection", Value: projection})}
		fixed, rule := repair(cmd, count(1), raw(bson.M{"ok": 0, "code": 31250}), "command_error")
		if rule != "projection_path_collision" || fixed.BSON.Lookup("projection", pair[0]).Type != 0 ||
			fixed.BSON.Lookup("projection", pair[1]).Int32() != 1 || fixed.BSON.Lookup("projection", "_id").Int32() != 0 {
			t.Fatalf("incorrect projection: %s", fixed.BSON)
		}
		if _, rule := repair(cmd, count(1), raw(bson.M{"ok": 0, "code": 13}), "command_error"); rule != "" {
			t.Fatal("unrelated error classified as a projection conflict")
		}
	}
}

func TestRepairRejectsAmbiguousWrites(t *testing.T) {
	selector := bson.M{"_id": 9, "field": nil}
	update := func(q bson.M, extra ...bson.E) bson.D {
		return append(bson.D{{Key: "q", Value: q}, {Key: "u", Value: bson.M{"$inc": bson.M{"counter": 1}}}}, extra...)
	}
	cmd := func(updates ...any) protocol.MirrorCommand {
		return protocol.MirrorCommand{Name: "update", BSON: command("update", bson.E{Key: "updates", Value: updates})}
	}
	one := raw(bson.M{"ok": 1, "n": 1, "nModified": 1})
	zero := raw(bson.M{"ok": 1, "n": 0, "nModified": 0})
	single := cmd(update(selector))
	fixed, rule := repair(single, one, zero, "n")
	if rule != "null_missed_single_write" || fixed.BSON.Lookup("updates", "0", "q", "_id").Int32() != 9 ||
		fixed.BSON.Lookup("updates", "0", "q", "field", "$type").StringValue() != "undefined" ||
		!fixed.BSON.Lookup("updates", "0", "u").Equal(single.BSON.Lookup("updates", "0", "u")) {
		t.Fatalf("incorrect single write: %s", fixed.BSON)
	}
	for _, op := range []protocol.MirrorCommand{
		cmd(update(bson.M{"field": nil})), cmd(update(bson.M{"_id": bson.M{"$gt": 1}, "field": nil})),
		cmd(update(bson.M{"_id": 9, "x.y": nil})), cmd(update(selector), update(selector)),
		cmd(update(selector, bson.E{Key: "upsert", Value: true})), cmd(update(selector, bson.E{Key: "multi", Value: true})),
		cmd(update(selector, bson.E{Key: "collation", Value: bson.M{}})), cmd(update(selector, bson.E{Key: "arrayFilters", Value: bson.A{}})),
		cmd(update(selector, bson.E{Key: "upsert", Value: false}, bson.E{Key: "upsert", Value: true})),
		{Name: "delete", BSON: command("delete", bson.E{Key: "deletes", Value: bson.A{bson.M{"q": selector, "limit": 0}}})},
	} {
		if _, rule := repair(op, one, zero, "n"); rule != "" {
			t.Fatalf("unsafe correction accepted: %s", op.BSON)
		}
	}
	for _, result := range []bson.Raw{
		one, count(0), raw(bson.M{"ok": 0, "n": 0, "nModified": 0}), raw(bson.M{"ok": 1, "n": 0, "nModified": 1}),
		raw(bson.M{"ok": 1, "n": 0, "nModified": 0, "writeErrors": bson.A{}}),
		raw(bson.M{"ok": 1, "n": 0, "nModified": 0, "writeConcernError": bson.M{}}),
		raw(bson.M{"ok": 1, "n": 0, "nModified": 0, "upserted": bson.A{}}),
	} {
		if _, rule := repair(single, one, result, "n"); rule != "" {
			t.Fatalf("unsafe reply accepted: %s", result)
		}
	}
	calls := 0
	v := testVerifier(t, testConfig(), func(context.Context, protocol.MirrorCommand) (bson.Raw, bool, error) {
		calls++
		return zero, true, nil
	})
	submit(v.NewStream(nil), 1, single.BSON, one)
	got := await(t, v, func(s Stats) bool { return s.Gap })
	v.Close()
	if calls != 2 || got.Repaired != 0 || got.StopReason != "repair_mismatch" || got.Checkpoint != 0 {
		t.Fatalf("a failed repair may not advance or loop: %d %+v", calls, got)
	}
}
