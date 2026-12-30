package mirror

import (
	"bytes"
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"finishy1995/mongo-adapter/protocol"
	bolt "go.etcd.io/bbolt"
	"go.mongodb.org/mongo-driver/bson"
)

func splitConfig(t *testing.T) Config {
	c := testConfig()
	c.CompareReads = false
	c.OplogDir = t.TempDir()
	return c
}

func riskyRead() bson.Raw {
	return command("find", bson.E{Key: "filter", Value: bson.M{"name": "sensitive-value", "x": nil}},
		bson.E{Key: "projection", Value: bson.D{{Key: "a.b", Value: 1}, {Key: "a", Value: 1}}})
}

func TestCheckerRules(t *testing.T) {
	cases := []struct {
		name, key string
		value     any
		rule      string
	}{
		{"find", "projection", bson.M{"a": 1, "a.b": 1}, "projection_path_collision"},
		{"findAndModify", "fields", bson.M{"a.$.b": 1}, "projection_field_restrictions"},
		{"find", "projection", bson.M{"a.$": bson.M{"$slice": 2}}, "projection_field_restrictions"},
		{"find", "projection", bson.M{"abc": 1, "a.b": 1}, ""},
		{"find", "filter", bson.M{"$or": bson.A{bson.M{"x": bson.M{"$eq": nil}}}}, "null_matches_undefined"},
		{"count", "query", bson.M{"x": bson.M{"$in": bson.A{2, nil}}}, "null_matches_undefined"},
		{"count", "query", bson.M{"x": bson.M{"$ne": nil}}, ""},
		{"distinct", "query", bson.M{"x": bson.M{"$regex": "a.*"}}, "regex_engine_pcre2"},
		{"aggregate", "pipeline", bson.A{bson.M{"$lookup": bson.M{"localField": "a", "foreignField": "b"}}}, "lookup_null_undefined"},
		{"aggregate", "pipeline", bson.A{bson.M{"$match": bson.M{"x": nil}}}, "null_matches_undefined"},
		{"update", "updates", bson.A{bson.M{"q": bson.M{"x": nil}}}, "null_matches_undefined"},
		{"delete", "deletes", bson.A{bson.M{"q": bson.M{"x": nil}}}, "null_matches_undefined"},
		{"update", "updates", bson.A{bson.M{"q": bson.M{"x": 1}, "u": bson.M{"$set": bson.M{"x": nil}}}}, ""},
		{"find", "filter", bson.M{"x": bson.M{"embedded": nil}}, ""},
	}
	for _, tt := range cases {
		t.Run(tt.name+"-"+tt.key, func(t *testing.T) {
			c, ok := protocol.InspectCommand(msg(1, command(tt.name, bson.E{Key: tt.key, Value: tt.value}), false))
			if !ok {
				t.Fatal("invalid fixture")
			}
			result := ""
			for _, r := range compatibilityRules {
				if r.crosses(7, 25) && r.matches(c) {
					result += r.id
				}
				if r.crosses(25, 25) || r.crosses(7, 7) || !r.crosses(0, 25) {
					t.Fatal(r.id)
				}
			}
			if result != tt.rule {
				t.Fatalf("rules %s want %s", result, tt.rule)
			}
		})
	}
}

func TestCheckerPersistence(t *testing.T) {
	cfg := splitConfig(t)
	var invoked atomic.Int32
	v := testVerifier(t, cfg, func(context.Context, protocol.MirrorCommand) (bson.Raw, bool, error) {
		invoked.Add(1)
		return count(1), true, nil
	})
	s := v.NewStream(nil)
	for i := range 3 {
		submit(s, int32(i), riskyRead(), count(1))
	}
	submit(s, 10, command("saslStart", bson.E{Key: "payload", Value: "not-stored"}), count(1))
	// Simulate a version boundary that does not include 8.0.
	v.ObserveHello(msg(99, raw(bson.M{"ok": 1, "maxWireVersion": 7}), true))
	v.checker.targetWire.Store(21)
	submit(s, 11, riskyRead(), count(1))
	v.Close()
	st := v.Stats()
	if st.Sequence != 0 || st.Pending != 0 || st.Unflushed != 0 || st.Matched != 0 || st.Gap || invoked.Load() != 0 ||
		st.Reads.Legacy != 4 || st.Compatibility.Scanned != 4 || st.Compatibility.Hits != 7 || st.Compatibility.Unflushed != 0 {
		t.Fatal(st)
	}
	before := v.Findings()
	if len(before) != 2 || before[0].Rule != "projection_path_collision" || before[0].Count != 4 || before[1].Count != 3 ||
		before[1].First.IsZero() || before[1].Last.Before(before[1].First) {
		t.Fatal(before)
	}
	v = testVerifier(t, cfg, nil)
	st = v.Stats()
	if st.Compatibility.Hits != 7 || st.Compatibility.Findings != 2 || st.Compatibility.Scanned != 0 {
		t.Fatal(st)
	}
	err := v.log.db.View(func(tx *bolt.Tx) error {
		if k, _ := tx.Bucket(requestBucket).Cursor().First(); k != nil {
			t.Fatal("read in journal")
		}
		return tx.Bucket(riskBucket).ForEach(func(k, b []byte) error {
			if bytes.Contains(b, []byte("sensitive-value")) || bytes.Contains(b, []byte("not-stored")) {
				t.Error("payload persisted")
			}
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	submit(v.NewStream(nil), 13, riskyRead(), count(1))
	v.Close()
	after := v.Findings()
	if len(after) != 2 || after[0].Count != 5 || after[1].Count != 4 || !after[0].First.Equal(before[0].First) {
		t.Fatal(after)
	}
	if b, _ := json.Marshal(after); bytes.Contains(b, []byte("sensitive-value")) {
		t.Fatal("query leaked")
	}
}

func TestCheckerBatchAndTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := splitConfig(t)
		v := testVerifier(t, cfg, nil)
		defer v.Close()
		s := v.NewStream(nil)
		submit(s, 1, riskyRead(), count(1))
		synctest.Wait()
		assert := func(pending int64) {
			t.Helper()
			if st := v.Stats(); st.Compatibility.Unflushed != pending || st.Gap || st.Sequence != 0 {
				t.Fatal(st)
			}
		}
		assert(2)
		time.Sleep(time.Second)
		synctest.Wait()
		assert(0)
		for i := range checkBatch / 2 {
			submit(s, int32(i), riskyRead(), count(1))
		}
		synctest.Wait()
		assert(0)
		if v.Stats().Compatibility.Hits != checkBatch+2 {
			t.Fatal("lost hits")
		}
	})
}

func TestCheckerOverloadDoesNotBlockWrites(t *testing.T) {
	cfg := splitConfig(t)
	var calls atomic.Int32
	v := testVerifier(t, cfg, func(context.Context, protocol.MirrorCommand) (bson.Raw, bool, error) {
		calls.Add(1)
		return count(1), true, nil
	})
	defer v.Close()
	// Suspend only the checker while the full request path keeps running.
	v.checker.mu.Lock()
	s := v.NewStream(nil)
	for i := range cap(v.checker.queue) + 10 {
		submit(s, int32(i), riskyRead(), count(1))
	}
	submit(s, 42, command("insert"), count(1))
	st := v.Stats()
	v.checker.mu.Unlock()
	if st.Gap || st.Compatibility.Dropped == 0 || st.Sequence != 1 {
		t.Fatal(st)
	}
	st = await(t, v, func(s Stats) bool { return s.Gap || s.Checkpoint == 1 })
	if st.Gap || calls.Load() != 1 {
		t.Fatal(st)
	}
}

func TestNoReadReplayStillFencesMutatingPipelines(t *testing.T) {
	cfg := splitConfig(t)
	v := testVerifier(t, cfg, nil)
	defer v.Close()
	s := v.NewStream(nil)
	agg := func(stage bson.M) bson.Raw {
		return command("aggregate", bson.E{Key: "pipeline", Value: bson.A{stage}})
	}
	submit(s, 1, agg(bson.M{"$match": bson.M{"v": "$out"}}), count(1))
	if st := v.Stats(); st.Sequence != 0 || st.Gap {
		t.Fatal(st)
	}
	submit(s, 2, agg(bson.M{"$out": "items"}), count(1))
	if st := await(t, v, func(s Stats) bool { return s.Gap }); st.StopReason != "write_pipeline" {
		t.Fatal(st)
	}
}

func TestObserverWithoutReplay(t *testing.T) {
	o := NewObserver()
	f := msg(1, riskyRead(), false)
	o.Observe("find", f)
	clear(f)
	o.Close()
	findings := o.Findings()
	if len(findings) != 2 || o.c.db != nil || o.c.stats().Unflushed != 0 {
		t.Fatal(findings)
	}
	data, err := json.Marshal(findings)
	if err != nil || bytes.Contains(data, []byte("sensitive-value")) {
		t.Fatal("observer retained query data")
	}
}
