package mirror

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"finishy1995/mongo-adapter/protocol"
	"go.mongodb.org/mongo-driver/bson"
)

func TestJournalFlushTriggers(t *testing.T) {
	for _, trigger := range []string{"interval", "records", "bytes"} {
		t.Run(trigger, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := testConfig()
				cfg.FlushInterval = time.Second
				req, ack := msg(1, command("count"), false), msg(1, count(1), true)
				switch trigger {
				case "records":
					cfg.FlushRecords = 2
				case "bytes":
					cfg.FlushBytes = int64(len(req) + len(ack) + replyMetadataSize)
				}
				v := testVerifier(t, cfg, func(context.Context, protocol.MirrorCommand) (bson.Raw, bool, error) {
					return count(1), true, nil
				})
				defer v.Close()
				s := v.NewStream(nil)
				s.Request(req, nil)
				clear(req)
				synctest.Wait()
				time.Sleep(time.Second / 2)
				if st := v.Stats(); st.Unflushed != 1 || st.Checkpoint != 0 {
					t.Fatalf("early request flush: %+v", st)
				}
				s.Response(ack, nil)
				clear(ack)
				synctest.Wait()
				if trigger == "interval" {
					// Adding the reply must not reset the first record's timer.
					time.Sleep(time.Second/2 - time.Nanosecond)
					synctest.Wait()
					if st := v.Stats(); st.Unflushed != 2 || st.Applied != 1 || st.Checkpoint != 0 || st.Matched != 1 {
						t.Fatalf("replay must finish before the timer flush: %+v", st)
					}
					time.Sleep(time.Nanosecond)
					synctest.Wait()
				}
				if st := v.Stats(); st.Unflushed != 0 || st.Applied != 1 {
					t.Fatal(st)
				}
				// If the reply already triggered a commit, progress alone
				// will be persisted at the next timer.
				time.Sleep(cfg.FlushInterval)
				synctest.Wait()
				if st := v.Stats(); st.Unflushed != 0 || st.Checkpoint != 1 || st.Matched != 1 || st.Gap {
					t.Fatalf("flush did not release a complete pair: %+v", st)
				}
			})
		})
	}
}

func TestBlockedJournalPreservesOrder(t *testing.T) {
	cfg := testConfig()
	cfg.FlushRecords = 1
	var calls []string
	v := testVerifier(t, cfg, func(_ context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, error) {
		calls = append(calls, cmd.Name)
		return count(1), true, nil
	})
	defer v.Close()
	// Prevent any background commit. Fill the entire admission budget on
	// independent streams using identical IDs and reverse the reply order.
	tx, err := v.log.db.Begin(true)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	want := make([]string, cfg.Capacity)
	for i := range want {
		want[i] = []string{"insert", "count", "update", "delete"}[i%4]
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		streams := make([]*Stream, len(want))
		for i, name := range want {
			streams[i] = v.NewStream(nil)
			frame := msg(42, command(name), false)
			streams[i].Request(frame, nil)
			clear(frame)
		}
		for i := len(streams) - 1; i >= 0; i-- {
			frame := msg(42, count(1), true)
			streams[i].Response(frame, nil)
			clear(frame)
		}
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = tx.Rollback()
		<-done
		t.Fatal("capture blocked on a disk transaction")
	}
	// All replies, including the last, can reach the target while a
	// separate transaction deliberately holds the only bbolt writer lock.
	if st := await(t, v, func(s Stats) bool { return s.Gap || s.Applied == uint64(len(want)) }); st.Gap || st.Unflushed != int64(2*len(want)) || st.Checkpoint != 0 || st.Matched != int64(len(want)) || !slices.Equal(calls, want) {
		t.Fatalf("incorrect buffered state: %+v", st)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	st := await(t, v, func(st Stats) bool { return st.Gap || st.Pending == 0 })
	if st.Gap || st.Unflushed != 0 || st.Checkpoint != uint64(len(want)) || st.Matched != int64(len(want)) ||
		st.Bytes != 0 || !slices.Equal(calls, want) {
		t.Fatalf("out-of-order replay: %v %+v", calls, st)
	}
}
