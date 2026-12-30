//go:build unix && e2e

package network

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"reflect"
	"testing"
	"time"

	"finishy1995/mongo-adapter/mirror"
	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func connectTestClient(t *testing.T, addr string) *mongo.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c, err := mongo.Connect(ctx, options.Client().SetHosts([]string{addr}).SetDirect(true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Disconnect(context.Background()) })
	if err := c.Ping(ctx, nil); err != nil {
		t.Fatal(err)
	}
	return c
}

func serverVersion(t *testing.T, c *mongo.Client) string {
	t.Helper()
	var info struct{ Version string }
	if err := c.Database("admin").RunCommand(t.Context(), bson.D{{Key: "buildInfo", Value: 1}}).Decode(&info); err != nil {
		t.Fatal(err)
	}
	return info.Version
}

func fetchAll(t *testing.T, coll *mongo.Collection) []bson.M {
	t.Helper()
	cur, err := coll.Find(t.Context(), bson.M{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetBatchSize(2))
	if err != nil {
		t.Fatal(err)
	}
	var docs []bson.M
	if err := cur.All(t.Context(), &docs); err != nil {
		t.Fatal(err)
	}
	return docs
}

func TestMirrorRestart(t *testing.T) {
	src, primary, _ := disposableMongo(t, "4.0")
	dst, shadow, targetID := disposableMongo(t, "8.0")
	dir := t.TempDir()
	key := bson.M{"_id": 1}
	collection := func(c *mongo.Client) *mongo.Collection { return c.Database("shop").Collection("restart") }
	paused := false
	defer func() {
		if paused {
			docker(t, "unpause", targetID)
		}
	}()
	if !t.Run("pending", func(t *testing.T) {
		r := startRelayAt(t, src, dst, dir)
		coll := collection(connectTestClient(t, r.addr))
		if _, err := coll.InsertOne(t.Context(), bson.M{"_id": 1, "n": 2}); err != nil {
			t.Fatal(err)
		}
		waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Checkpoint == 1 })
		docker(t, "pause", targetID)
		paused = true
		// Leave a read in flight so neither non-idempotent write can start.
		if err := coll.FindOne(t.Context(), key).Err(); err != nil {
			t.Fatal(err)
		}
		for _, op := range []bson.M{{"$inc": bson.M{"n": 1}}, {"$mul": bson.M{"n": 4}}} {
			if _, err := coll.UpdateOne(t.Context(), key, op); err != nil {
				t.Fatal(err)
			}
		}
		if got := r.Mirror.Stats(); got.Sequence != 4 || got.Checkpoint != 1 || got.Pending != 3 || got.Gap {
			t.Fatalf("unexpected backlog: %+v", got)
		}
	}) {
		return
	}
	docker(t, "unpause", targetID)
	paused = false
	if !t.Run("resume", func(t *testing.T) {
		r := startRelayAt(t, src, dst, dir)
		got := waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Gap || s.Checkpoint == 4 && s.Pending == 0 })
		if got.Gap || got.Matched != 3 || got.Bytes != 0 {
			t.Fatalf("restart did not drain log: %+v", got)
		}
		for _, c := range []*mongo.Client{primary, shadow} {
			if err := collection(c).FindOne(t.Context(), bson.M{"_id": 1, "n": 12}).Err(); err != nil {
				t.Fatalf("expected (2+1)*4 on both servers: %v", err)
			}
		}
		t.Logf("after reopening pending log: %+v", got)
		if _, err := collection(shadow).DeleteOne(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		if err := collection(connectTestClient(t, r.addr)).FindOne(t.Context(), key).Err(); err != nil {
			t.Fatal(err)
		}
		waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Gap && s.Drift == 1 })
	}) {
		return
	}
	t.Run("still_disconnected", func(t *testing.T) {
		r := startRelayAt(t, src, dst, dir)
		if _, err := collection(connectTestClient(t, r.addr)).InsertOne(t.Context(), bson.M{"_id": 2}); err != nil {
			t.Fatal(err)
		}
		if got := r.Mirror.Stats(); got.StopReason != "unresolved_result_count" || got.Sequence != 5 || got.Checkpoint != 4 {
			t.Fatalf("stale target was reopened: %+v", got)
		}
		if err := collection(shadow).FindOne(t.Context(), bson.M{"_id": 2}).Err(); err != mongo.ErrNoDocuments {
			t.Fatalf("unexpected post-restart target write: %v", err)
		}
	})
}

// Both servers belong to the current subtest, with tmpfs and random loopback
// ports. Never accept an existing MongoDB address from flags or environment.
func TestMirrorMatrix(t *testing.T) {
	for _, version := range []string{"3.6", "4.0", "4.2", "4.4"} {
		t.Run(version, func(t *testing.T) {
			src, primary, _ := disposableMongo(t, version)
			dst, shadow, targetID := disposableMongo(t, "8.0")
			r := startRelay(t, src, dst)
			client := connectTestClient(t, r.addr)
			t.Logf("source %s, relayed %s, target %s", serverVersion(t, primary), serverVersion(t, client), serverVersion(t, shadow))
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			coll := client.Database("shop").Collection("items")
			other := shadow.Database("shop").Collection("items")
			docs := make([]any, 9)
			for i := range docs {
				docs[i] = bson.D{{Key: "_id", Value: i}, {Key: "group", Value: i % 3}, {Key: "score", Value: i}}
			}
			if _, err := coll.InsertMany(ctx, docs); err != nil {
				t.Fatal(err)
			}
			if _, err := coll.UpdateMany(ctx, bson.M{"group": 1}, bson.M{"$inc": bson.M{"score": 10}}); err != nil {
				t.Fatal(err)
			}
			if _, err := coll.DeleteOne(ctx, bson.M{"_id": 8}); err != nil {
				t.Fatal(err)
			}
			if err := coll.FindOneAndUpdate(ctx, bson.M{"_id": 2}, bson.M{"$inc": bson.M{"score": 7}}).Err(); err != nil {
				t.Fatal(err)
			}
			if _, err := coll.UpdateOne(ctx, bson.M{"_id": 10}, bson.M{"$set": bson.M{"score": 9}}, options.Update().SetUpsert(true)); err != nil {
				t.Fatal(err)
			}
			for i, ordered := range []bool{false, true} {
				_, err := coll.InsertMany(ctx, []any{bson.M{"_id": 20 + i}, bson.M{"_id": 1}, bson.M{"_id": 30 + i}}, options.InsertMany().SetOrdered(ordered))
				if !mongo.IsDuplicateKeyError(err) {
					t.Fatalf("missing primary partial error: %v", err)
				}
			}
			if len(fetchAll(t, coll)) != 12 {
				t.Fatal("wrong primary result")
			}
			if _, err := coll.Distinct(ctx, "group", bson.M{}); err != nil {
				t.Fatal(err)
			}
			cur, err := coll.Aggregate(ctx, mongo.Pipeline{
				{{Key: "$match", Value: bson.M{"group": bson.M{"$exists": true}}}},
				{{Key: "$group", Value: bson.M{"_id": "$group", "total": bson.M{"$sum": "$score"}}}},
				{{Key: "$sort", Value: bson.D{{Key: "_id", Value: 1}}}},
			}, options.Aggregate().SetBatchSize(1))
			if err != nil {
				t.Fatal(err)
			}
			var totals []bson.M
			if err := cur.All(ctx, &totals); err != nil || len(totals) != 3 {
				t.Fatalf("aggregate: %v, %v", totals, err)
			}
			got := waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Pending == 0 && s.Bytes == 0 })
			if got.Matched != 10 || got.Rechecks != 0 || got.Failed != 0 || got.Different != 0 || got.Suspect != 0 || got.Gap || got.Dropped != 0 {
				t.Fatalf("CRUD/aggregate mismatch: %+v", got)
			}
			if !reflect.DeepEqual(fetchAll(t, primary.Database("shop").Collection("items")), fetchAll(t, other)) {
				t.Fatal("different stored state")
			}
			t.Logf("CRUD, partial write errors, multi-batch find and aggregate: %+v", got)

			// Exercise overlapping acknowledged writes from the same pool.
			// Each increment must be applied exactly once in this healthy run.
			const concurrent = 16
			errs := make(chan error, concurrent)
			for range concurrent {
				go func() {
					_, err := coll.UpdateOne(ctx, bson.M{"_id": 2}, bson.M{"$inc": bson.M{"score": 1}})
					errs <- err
				}()
			}
			for range concurrent {
				if err := <-errs; err != nil {
					t.Error(err)
				}
			}
			got = waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Pending == 0 })
			if got.Matched != 10+concurrent || got.Gap || got.Failed != 0 || got.Dropped != 0 {
				t.Fatalf("concurrent writes: %+v", got)
			}
			for _, table := range []*mongo.Collection{primary.Database("shop").Collection("items"), other} {
				var item struct{ Score int }
				if err := table.FindOne(ctx, bson.M{"_id": 2}).Decode(&item); err != nil || item.Score != 9+concurrent {
					t.Fatalf("score=%d err=%v", item.Score, err)
				}
			}
			t.Logf("concurrent increments: %+v", got)

			// A genuine server-version difference. BSON undefined matches a
			// null equality on the old releases but no longer on 8.0.
			if _, err := coll.InsertOne(ctx, bson.M{"_id": 90, "field": primitive.Undefined{}, "size": bson.M{"h": 1, "w": 2}}); err != nil {
				t.Fatal(err)
			}
			waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Matched == 11+concurrent })
			check := func() {
				var result struct{ N int }
				err := client.Database("shop").RunCommand(ctx, bson.D{
					{Key: "count", Value: "items"}, {Key: "query", Value: bson.M{"_id": 90, "field": nil}},
				}).Decode(&result)
				if err != nil || result.N != 1 {
					t.Fatalf("primary null match: %v %+v", err, result)
				}
			}
			check()
			waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Rechecks == 1 })
			started := time.Now()
			if _, err := coll.InsertOne(ctx, bson.M{"_id": 91}); err != nil {
				t.Fatal(err)
			}
			if err := other.FindOne(ctx, bson.M{"_id": 91}).Err(); err != mongo.ErrNoDocuments {
				t.Fatalf("queued insert overtook recheck: %v", err)
			}
			got = waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Pending == 0 && s.Matched == 12+concurrent })
			if got.Different != 1 || got.Repaired != 1 || got.Gap || got.Rechecks != 1 || time.Since(started) < 900*time.Millisecond {
				t.Fatalf("missing secondary confirmation: %+v", got)
			}

			// Change only the disposable target and restore it during the wait.
			if _, err := other.UpdateOne(ctx, bson.M{"_id": 1}, bson.M{"$set": bson.M{"score": -1}}); err != nil {
				t.Fatal(err)
			}
			if err := coll.FindOne(ctx, bson.M{"_id": 1}).Err(); err != nil {
				t.Fatal(err)
			}
			waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Rechecks == 2 })
			if _, err := other.UpdateOne(ctx, bson.M{"_id": 1}, bson.M{"$set": bson.M{"score": 11}}); err != nil {
				t.Fatal(err)
			}
			got = waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Recovered == 1 })
			if got.Different != 1 || got.Suspect != 0 {
				t.Fatalf("transient mismatch not recovered: %+v", got)
			}
			// The source matched a legacy BSON undefined. Replay on 8.0 is
			// a zero-match and only the _id-restricted correction can mutate.
			res, err := coll.UpdateOne(ctx, bson.M{"_id": 90, "field": nil}, bson.M{"$inc": bson.M{"counter": 1}})
			if err != nil || res.ModifiedCount != 1 {
				t.Fatalf("legacy update: %+v %v", res, err)
			}
			got = waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Pending == 0 || s.Gap })
			if got.Repaired != 2 || got.Gap {
				t.Fatalf("missed safe write correction: %+v", got)
			}
			if err := other.FindOne(ctx, bson.M{"_id": 90, "counter": 1}).Err(); err != nil {
				t.Fatal(err)
			}
			repairs := int64(2)
			if version != "4.4" {
				projection := bson.D{{Key: "size", Value: 1}, {Key: "size.h", Value: 1}}
				if err := coll.FindOne(ctx, bson.M{"_id": 90}, options.FindOne().SetProjection(projection)).Err(); err != nil {
					t.Fatal(err)
				}
				repairs++
				got = waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Pending == 0 || s.Gap })
				if got.Repaired != repairs || got.Gap {
					t.Fatalf("projection repair: %+v", got)
				}
			}
			filter := bson.M{"_id": 90, "field": nil}
			if err := coll.FindOneAndUpdate(ctx, filter, bson.M{"$inc": bson.M{"counter": 1}}).Err(); err != nil {
				t.Fatal(err)
			}
			repairs++
			got = waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Pending == 0 || s.Gap })
			if got.Repaired != repairs || got.Gap {
				t.Fatalf("findAndModify correction: %+v", got)
			}
			if err := other.FindOne(ctx, bson.M{"_id": 90, "counter": 2}).Err(); err != nil {
				t.Fatalf("unexpected count after findAndModify correction: %v", err)
			}
			if result, err := coll.DeleteOne(ctx, filter); err != nil || result.DeletedCount != 1 {
				t.Fatalf("legacy delete: %+v %v", result, err)
			}
			repairs++
			got = waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Pending == 0 || s.Gap })
			if got.Repaired != repairs || got.Gap {
				t.Fatalf("delete correction: %+v", got)
			}
			if err := other.FindOne(ctx, bson.M{"_id": 90}).Err(); err != mongo.ErrNoDocuments {
				t.Fatalf("expected repaired delete: %v", err)
			}
			t.Logf("known command differences and verified repairs: %+v", got)

			// A primary can accept document sequences beyond RunCommand's
			// single-BSON limit. The duplicate falls in a later chunk.
			sendLargeBatch(t, r.addr)
			got = waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Pending == 0 })
			if n, err := shadow.Database("shop").Collection("large").CountDocuments(ctx, bson.M{}); err != nil || n != 4 || got.Matched != 13+concurrent {
				t.Fatalf("large bulk target n=%d err=%v stats=%+v", n, err, got)
			}
			t.Logf("18 MiB unordered bulk with late duplicate: %+v", got)

			// Freeze only the target created here. A stalled mirror must not
			// stall primary reads or writes. Resume before automatic cleanup.
			docker(t, "pause", targetID)
			defer func() {
				if targetID != "" {
					docker(t, "unpause", targetID)
				}
			}()
			short, stop := context.WithTimeout(ctx, 2*time.Second)
			defer stop()
			if _, err := coll.InsertOne(short, bson.M{"_id": 100, "test": version}); err != nil {
				t.Fatal(err)
			}
			if err := coll.FindOne(short, bson.M{"_id": 100}).Err(); err != nil {
				t.Fatal(err)
			}
			if r.Mirror.Stats().Pending < 2 {
				t.Fatalf("unexpected progress on paused target: %+v", r.Mirror.Stats())
			}
			docker(t, "unpause", targetID)
			targetID = ""
			got = waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Pending == 0 })
			if got.Matched != 15+concurrent || got.Failed != 0 || got.Dropped != 0 || got.Bytes != 0 {
				t.Fatalf("target did not catch up after resume: %+v", got)
			}
			t.Logf("after target resumed: %+v", got)
			// Unrecognized persistent differences quarantine the target. Verify
			// that later writes reach only the primary.
			if _, err := other.DeleteOne(ctx, bson.M{"_id": 1}); err != nil {
				t.Fatal(err)
			}
			if err := coll.FindOne(ctx, bson.M{"_id": 1}).Err(); err != nil {
				t.Fatal(err)
			}
			got = waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Drift == 1 && s.Gap })
			if !got.Gap || got.Suspect != 1 || got.Different != repairs {
				t.Fatalf("missed drift: %+v", got)
			}
			t.Logf("persistent server difference, transient difference, injected drift: %+v", got)

			if _, err := coll.InsertOne(ctx, bson.M{"_id": 101}); err != nil {
				t.Fatal(err)
			}
			if err := primary.Database("shop").Collection("items").FindOne(ctx, bson.M{"_id": 101}).Err(); err != nil {
				t.Fatal(err)
			}
			if err := other.FindOne(ctx, bson.M{"_id": 101}).Err(); err != mongo.ErrNoDocuments {
				t.Fatalf("unexpected post-stop target write: %v", err)
			}
			if r.Mirror.Stats().Sequence != got.Sequence {
				t.Fatal("accepted new operations on a fenced target")
			}
		})
	}
}

// Drivers may split a bulk before it reaches the proxy. Construct exactly one
// OP_MSG with an 18 MiB document sequence and an error at absolute index 3.
func sendLargeBatch(t *testing.T, addr string) {
	t.Helper()
	c, err := net.DialTimeout("tcp4", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	header := relayMessage(t, 876, 0, bson.D{{Key: "insert", Value: "large"}, {Key: "ordered", Value: false}, {Key: "$db", Value: "shop"}})
	packet := make([]byte, 0, 19<<20)
	packet = append(packet, header...)
	packet = append(packet, 1)
	at := len(packet)
	packet = append(packet, 0, 0, 0, 0)
	packet = append(packet, "documents\x00"...)
	data := make([]byte, 6<<20)
	for _, doc := range []bson.M{
		{"_id": 1, "data": data}, {"_id": 2, "data": data}, {"_id": 3, "data": data}, {"_id": 1}, {"_id": 4},
	} {
		raw, err := bson.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		packet = append(packet, raw...)
	}
	binary.LittleEndian.PutUint32(packet[at:], uint32(len(packet)-at))
	binary.LittleEndian.PutUint32(packet, uint32(len(packet)))
	if n, err := c.Write(packet); err != nil || n != len(packet) {
		t.Fatalf("large write n=%d: %v", n, err)
	}
	prefix := make([]byte, 4)
	if _, err := io.ReadFull(c, prefix); err != nil {
		t.Fatal(err)
	}
	n := binary.LittleEndian.Uint32(prefix)
	if n < 21 || n > 1<<20 {
		t.Fatalf("invalid reply length %d", n)
	}
	response := make([]byte, n)
	copy(response, prefix)
	if _, err := io.ReadFull(c, response[4:]); err != nil {
		t.Fatal(err)
	}
	doc := protocol.ReplyDocument(response, false)
	index, _ := doc.Lookup("writeErrors", "0", "index").AsInt64OK()
	code, _ := doc.Lookup("writeErrors", "0", "code").AsInt64OK()
	if binary.LittleEndian.Uint32(response[8:]) != 876 || index != 3 || code != 11000 {
		t.Fatalf("unexpected large write response index=%d code=%d", index, code)
	}
}
