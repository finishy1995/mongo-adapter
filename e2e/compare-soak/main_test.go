package main

import (
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func order(id string, n any) bson.D {
	return bson.D{{Key: "_id", Value: id}, {Key: "number", Value: n}}
}

func documents(t *testing.T, docs ...any) *stream {
	t.Helper()
	cur, err := mongo.NewCursorFromDocuments(docs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cur.Close(nil) })
	return &stream{cur: cur}
}

func TestStrictBSON(t *testing.T) {
	primary := documents(t, order("a", 1), order("b", int32(2)), order("c", 3), order("d", 4), order("f", 6))
	reordered := bson.D{{Key: "number", Value: 3}, {Key: "_id", Value: "c"}}
	mirror := documents(t, order("b", int64(2)), reordered, order("d", 4), order("e", 5), order("f", 6), order("g", 7))
	got, err := compare(t.Context(), primary, mirror)
	want := result{equal: 2, different: 2, primaryOnly: 1, mirrorOnly: 2}
	if err != nil || got != want {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestInvalidIDs(t *testing.T) {
	for _, docs := range [][]any{
		{bson.D{{Key: "_id", Value: 123}}},
		{order("a", 1), order("a", 2)},
		{order("b", 1), order("a", 2)},
	} {
		if _, err := compare(t.Context(), documents(t, docs...), documents(t)); err == nil {
			t.Fatal("accepted invalid keys")
		}
	}
}

func TestBatches(t *testing.T) {
	const ns = database + ".orders"
	mock := func() *mtest.T {
		return mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock).ShareClient(true))
	}
	a, b := mock(), mock()
	x, y, z := order("a", 1), order("b", 2), order("c", 3)
	a.AddMockResponses(mtest.CreateCursorResponse(1, ns, mtest.FirstBatch, x, y),
		mtest.CreateCursorResponse(0, ns, mtest.NextBatch, z))
	b.AddMockResponses(mtest.CreateCursorResponse(2, ns, mtest.FirstBatch, x),
		mtest.CreateCursorResponse(0, ns, mtest.NextBatch, y, z))
	got, err := scan(t.Context(), a.Client.Database(database), b.Client.Database(database), "orders", 2)
	if err != nil || got != (result{equal: 3}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	for _, mt := range []*mtest.T{a, b} {
		events := mt.GetAllStartedEvents()
		if len(events) != 2 || events[0].CommandName != "find" || events[1].CommandName != "getMore" {
			t.Fatal("expected one find and one getMore per side")
		}
		for _, ev := range events {
			if n, _ := ev.Command.Lookup("batchSize").AsInt64OK(); n != 2 {
				t.Errorf("batch size = %d", n)
			}
		}
	}
}

func TestInterruptedBatchFails(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock).ShareClient(true))
	db := mt.Client.Database(database)
	doc := order("a", 1)
	mt.AddMockResponses(
		mtest.CreateCursorResponse(1, database+".orders", mtest.FirstBatch, doc),
		mtest.CreateCursorResponse(0, database+".orders", mtest.FirstBatch, doc),
		mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 43, Message: "secret"}),
	)
	if _, err := scan(t.Context(), db, db, "orders", 1); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("partial scan succeeded or exposed the server response")
	}
}

func TestEndpoints(t *testing.T) {
	cfg := "targets:\n  - {mode: parse, uri: 'mongodb://target', priority: 10}\n  - {mode: forward, uri: 'mongodb://mongodb40:27017', priority: 20}\n"
	a, b, err := endpoints([]byte(cfg))
	if err != nil || a != "mongodb://mongodb40:27017" || b != "mongodb://target" {
		t.Fatal("incorrect target order")
	}
	for _, bad := range []string{"secret: [", strings.Replace(cfg, "mongodb40", "other", 1), strings.Replace(cfg, b, a, 1)} {
		if _, _, err := endpoints([]byte(bad)); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatal("unsafe configuration handling")
		}
	}
}
