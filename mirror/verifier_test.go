package mirror

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/bson"
)

func testConfig() Config {
	return Config{Capacity: 16, MaxBytes: 1 << 20, Timeout: 10 * time.Second, Retries: 2, CompareReads: true}
}

func raw(d any) bson.Raw {
	p, err := bson.Marshal(d)
	if err != nil {
		panic(err)
	}
	return p
}

func msg(id int32, doc bson.Raw, reply bool) []byte {
	p := make([]byte, 21)
	binary.LittleEndian.PutUint32(p, uint32(len(p)+len(doc)))
	binary.LittleEndian.PutUint32(p[12:], uint32(protocol.OP_MSG))
	if reply {
		binary.LittleEndian.PutUint32(p[8:], uint32(id))
	} else {
		binary.LittleEndian.PutUint32(p[4:], uint32(id))
	}
	return append(p, doc...)
}

func command(name string, extra ...bson.E) bson.Raw {
	d := bson.D{{Key: name, Value: "items"}, {Key: "$db", Value: "shop"}}
	return raw(append(d, extra...))
}

func count(n int) bson.Raw { return raw(bson.M{"ok": 1, "n": n}) }

func testVerifier(t *testing.T, cfg Config, exec executeFunc) *Verifier {
	t.Helper()
	if cfg.OplogDir == "" {
		cfg.OplogDir = t.TempDir()
	}
	v, err := openVerifier(cfg, "test-target")
	if err != nil {
		t.Fatal(err)
	}
	v.start(exec, nil)
	return v
}

// For tests of replay and retries, wait for a journal notification. The
// socket loop always passes nil and can discard the input immediately.
func transfer(send func([]byte, func()) bool, frame []byte) {
	done := make(chan struct{})
	if send(frame, func() { close(done) }) {
		<-done
	}
	clear(frame)
}

func submit(s *Stream, id int32, cmd, result bson.Raw) {
	transfer(s.Request, msg(id, cmd, false))
	transfer(s.Response, msg(id, result, true))
}

func TestReadRecheckBlocksLaterOpsAcrossSockets(t *testing.T) {
	for _, recoverable := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			var calls []string
			var firstMismatch time.Time
			v := testVerifier(t, testConfig(), func(ctx context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, error) {
				calls = append(calls, cmd.Name)
				switch len(calls) {
				case 1:
					time.Sleep(2500 * time.Millisecond) // measured queue lag on next read
				case 2:
					firstMismatch = time.Now()
					return count(0), true, nil
				case 3:
					if !recoverable {
						return count(0), true, nil
					}
				}
				return count(1), true, nil
			})
			defer v.Close()
			a, b := v.NewStream(nil), v.NewStream(nil)
			submit(a, 1, command("insert"), count(1))
			submit(b, 1, command("count"), count(1))
			time.Sleep(2500 * time.Millisecond)
			synctest.Wait()
			submit(a, 2, command("update"), count(1))
			// Anchor the assertion to the first mismatch and actual deadline.
			lag := v.Stats().Lag
			if firstMismatch.IsZero() || lag < 2400*time.Millisecond || lag > 2600*time.Millisecond {
				t.Fatalf("unexpected recheck start or lag: %v %v", firstMismatch, lag)
			}
			time.Sleep(time.Until(firstMismatch.Add(lag+time.Second)) - time.Nanosecond)
			synctest.Wait()
			if v.Stats().Pending != 2 || v.Stats().Rechecks != 1 || v.Stats().Different != 0 {
				t.Fatalf("premature recheck or premature verdict: %+v", v.Stats())
			}
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			got := v.Stats()
			if !recoverable {
				if !slices.Equal(calls, []string{"insert", "count", "count"}) || got.Different != 1 || !got.Gap || got.Checkpoint != 1 || got.Pending != 2 {
					t.Fatalf("unresolved mismatch did not stop the log: %v %+v", calls, got)
				}
				return
			}
			if got.Applied != 3 || got.Checkpoint != 1 {
				t.Fatalf("expected in-memory progress before checkpoint: %+v", got)
			}
			time.Sleep(DefaultFlushInterval)
			synctest.Wait()
			got = v.Stats()
			if !slices.Equal(calls, []string{"insert", "count", "count", "update"}) || got.Matched != 2 ||
				got.Recovered+got.Different != 1 || (got.Recovered == 1) != recoverable || got.Pending != 0 || got.Bytes != 0 {
				t.Fatalf("unexpected calls or outcome: %v %+v", calls, got)
			}
		})
	}
}

func TestTransportRetryAndAmbiguousWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls []string
		v := testVerifier(t, testConfig(), func(ctx context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, error) {
			calls = append(calls, cmd.Name)
			switch len(calls) {
			case 1:
				return nil, false, errors.New("not connected")
			case 3:
				return nil, true, errors.New("lost write acknowledgement")
			}
			return count(1), true, nil
		})
		defer v.Close()
		s := v.NewStream(nil)
		for i, name := range []string{"insert", "update", "delete"} {
			submit(s, int32(i), command(name), count(1))
		}
		synctest.Wait()
		if v.Stats().Pending != 3 {
			t.Fatal("later operation overtook a retry")
		}
		snapshot := &Verifier{}
		if err := v.log.restore(snapshot); err != nil || snapshot.halted() || snapshot.Stats().Pending != 3 {
			t.Fatalf("known pre-dispatch failure fenced during backoff: %v %+v", err, snapshot.Stats())
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if v.Stats().Pending != 2 || v.Stats().CircuitBreaks != 1 {
			t.Fatalf("retry order or stop: %+v", v.Stats())
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		got := v.Stats()
		if !slices.Equal(calls, []string{"insert", "insert", "update"}) ||
			got.Uncertain != 1 || got.Matched != 1 || got.Retries != 1 || !got.Gap {
			t.Fatalf("ambiguous write retried or not reported: %v %+v", calls, got)
		}
	})
}

func TestTimeoutRetryExhaustedAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig()
		cfg.Timeout = time.Second
		v := testVerifier(t, cfg, func(ctx context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, error) {
			<-ctx.Done()
			return nil, true, ctx.Err()
		})
		s := v.NewStream(nil)
		submit(s, 1, command("count"), count(1))
		submit(s, 2, command("insert"), count(1))
		time.Sleep(6 * time.Second)
		synctest.Wait()
		when := time.Now()
		v.Close()
		got := v.Stats()
		if time.Since(when) != 0 || got.Retries != 2 || got.Failed != 1 || got.Dropped != 0 ||
			got.Different != 0 || got.Pending != 2 || got.Bytes == 0 || !got.Gap {
			t.Fatalf("unexpected timeout, retry or cleanup: %+v", got)
		}
	})
}

func TestOplogLimitsAndSkippedAuth(t *testing.T) {
	for _, limit := range []string{"oplog_capacity", "oplog_bytes"} {
		cfg := testConfig()
		cfg.OplogDir = t.TempDir()
		cfg.Capacity = 2
		cfg.MaxBytes = 200
		cfg.FlushInterval = time.Hour
		v := testVerifier(t, cfg, func(context.Context, protocol.MirrorCommand) (bson.Raw, bool, error) {
			t.Error("unexpected replay")
			return nil, false, nil
		})
		s := v.NewStream(nil)
		for _, name := range []string{"isMaster", "saslStart", "authenticate", "ping"} {
			transfer(s.Request, msg(4, command(name), false))
		}
		if len(s.pending) != 0 || v.Stats().Bytes != 0 || v.Stats().Sequence != 0 {
			t.Fatal("retained control or auth requests")
		}
		s.Request(msg(1, command("insert"), false), nil)
		s.Request(msg(2, command("count"), false), nil)
		if limit == "oplog_capacity" {
			s.Request(msg(3, command("find"), false), nil)
		} else {
			s.Response(msg(1, raw(bson.M{"ok": 1, "pad": make([]byte, 250)}), true), nil)
		}
		if got := v.Stats(); !got.Gap || got.Unflushed != 2 || got.StopReason != limit {
			t.Errorf("expected a stop with two buffered requests: %+v", got)
		}
		s.Close()
		v.Close()
		if got := v.Stats(); got.StopReason != limit || got.Dropped != 1 || !got.Gap || v.writes.Load() != 0 {
			t.Fatalf("bad accounting: %+v", got)
		}
		restarted := testVerifier(t, cfg, nil)
		restarted.Close()
		if got := restarted.Stats(); got.StopReason != limit || got.Pending != 2 || got.Sequence != 2 || got.Checkpoint != 0 {
			t.Fatalf("limit stop or previously admitted work lost on restart: %+v", got)
		}
	}
}

func batch(id int64, field string, values ...int) bson.Raw {
	docs := make(bson.A, 0)
	for _, value := range values {
		docs = append(docs, bson.D{{Key: "_id", Value: value}})
	}
	return raw(bson.M{"ok": 1, "cursor": bson.M{"id": id, field: docs}})
}

func more(id int64) bson.Raw {
	return raw(bson.D{{Key: "getMore", Value: id}, {Key: "collection", Value: "items"}, {Key: "$db", Value: "shop"}})
}

func TestCursorAcrossSocketsAndInterruptedScans(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls []string
		v := testVerifier(t, testConfig(), func(ctx context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, error) {
			calls = append(calls, cmd.Name)
			if cmd.Name == "delete" {
				return count(1), true, nil
			}
			return batch(0, "firstBatch", 1, 2, 3), true, nil
		})
		defer v.Close()
		a, b := v.NewStream(nil), v.NewStream(nil)
		submit(a, 1, command("find"), batch(99, "firstBatch", 1))
		submit(b, 1, more(99), batch(99, "nextBatch", 2))
		synctest.Wait()
		if len(calls) != 0 || v.Stats().Bytes == 0 {
			t.Fatal("compared a partial result or lost its memory reservation")
		}
		submit(a, 2, more(99), batch(0, "nextBatch", 3))
		submit(a, 3, command("find"), batch(101, "firstBatch", 1))
		submit(b, 2, command("delete"), count(1))
		submit(a, 4, more(101), batch(0, "nextBatch", 3))
		submit(a, 5, command("find"), batch(102, "firstBatch"))
		submit(b, 3, command("killCursors", bson.E{Key: "cursors", Value: bson.A{int64(102)}}), count(1))
		synctest.Wait()
		if !slices.Equal(calls, []string{"find", "delete"}) || v.Stats().Matched != 2 || v.Stats().Bytes != 0 || len(v.scans) != 0 {
			t.Fatalf("cursor accounting: %v %+v", calls, v.Stats())
		}
	})
}

func TestPointReadDriftAndOverlappingWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig()
		cfg.Lag = 2 * time.Second
		v := testVerifier(t, cfg, func(ctx context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, error) {
			if cmd.Name == "find" {
				return batch(0, "firstBatch"), true, nil
			}
			return count(0), true, nil
		})
		defer v.Close()
		s := v.NewStream(nil)
		transfer(s.Request, msg(1, command("update"), false))
		submit(s, 2, command("count"), count(1))
		transfer(s.Response, msg(1, count(0), true))
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if got := v.Stats(); got.Suspect != 1 || got.Different != 0 || !got.Gap {
			t.Fatalf("concurrent read misclassified: %+v", got)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig()
		cfg.Lag = 2 * time.Second
		v := testVerifier(t, cfg, func(context.Context, protocol.MirrorCommand) (bson.Raw, bool, error) {
			return batch(0, "firstBatch"), true, nil
		})
		defer v.Close()
		s := v.NewStream(nil)
		submit(s, 3, command("find", bson.E{Key: "filter", Value: bson.M{"_id": 1}}), batch(0, "firstBatch", 1))
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if got := v.Stats(); got.Suspect != 1 || got.Drift != 1 || got.Rechecks != 1 || !got.Gap {
			t.Fatalf("drift not separated: %+v", got)
		}
	})
}
