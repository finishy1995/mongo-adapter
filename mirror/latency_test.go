package mirror

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"finishy1995/mongo-adapter/protocol"
	"go.mongodb.org/mongo-driver/bson"
)

func TestWriteSyncLagAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := splitConfig(t)
		cfg.Lag = 15 * time.Second // the old read recheck setting must not affect this measurement
		cfg.FlushInterval = 200 * time.Millisecond
		wait := make(chan struct{})
		v := testVerifier(t, cfg, func(_ context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, error) {
			if cmd.Name == "insert" {
				<-wait
			}
			return count(1), true, nil
		})
		defer v.Close()
		s := v.NewStream(nil)
		s.Request(msg(1, command("insert"), false), nil)
		time.Sleep(2 * time.Second)
		if st := v.Stats(); st.SyncLagMS != 0 || st.SyncWarning != "" {
			t.Fatal("still waiting for legacy", st)
		}
		s.Response(msg(1, count(1), true), nil)
		time.Sleep(100 * time.Millisecond)
		if st := v.Stats(); st.SyncLagMS != 100 || st.Unflushed != 1 || st.SyncThresholdMS != 1000 {
			t.Fatal("pending journal", st)
		}
		time.Sleep(900 * time.Millisecond)
		synctest.Wait()
		if st := v.Stats(); st.SyncLagMS != 1000 || st.Unflushed != 0 || st.SyncWarning != "" {
			t.Fatal("threshold", st)
		}
		time.Sleep(time.Millisecond)
		if st := v.Stats(); st.SyncLagMS != 1001 || st.SyncWarning == "" || st.SlowWrites != 0 {
			t.Fatal("stalled", st)
		}
		close(wait)
		synctest.Wait()
		if st := v.Stats(); st.Applied != 1 || st.SyncLagMS != 0 || st.LastSyncMS != 1001 || st.SlowWrites != 1 || st.SyncWarning == "" {
			t.Fatal("late", st)
		}
		s.Request(msg(2, command("delete"), false), nil)
		s.Response(msg(2, count(1), true), nil)
		time.Sleep(cfg.FlushInterval)
		synctest.Wait()
		if st := v.Stats(); st.LastSyncMS != 0 || st.MaxSyncMS != 1001 || st.SyncLagMS != 0 || st.SyncWarning != "" || st.SlowWrites != 1 || st.Matched != 2 {
			t.Fatal("recovered", st)
		}
	})
}

func TestSyncLagRestoredAndRejectedWritesIgnored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := splitConfig(t)
		cfg.FlushInterval = time.Hour
		v := testVerifier(t, cfg, func(ctx context.Context, _ protocol.MirrorCommand) (bson.Raw, bool, error) {
			<-ctx.Done()
			return nil, false, ctx.Err()
		})
		s := v.NewStream(nil)
		s.Request(msg(1, command("insert"), false), nil)
		s.Response(msg(1, raw(bson.M{"ok": 0, "code": 13}), true), nil)
		time.Sleep(3 * time.Second)
		if st := v.Stats(); st.SyncLagMS != 0 || st.SyncWarning != "" {
			t.Fatal(st)
		}
		s.Request(msg(2, command("delete"), false), nil)
		s.Response(msg(2, count(1), true), nil)
		// Stop replay before draining capture to mimic a clean restart with pending records.
		v.cancel()
		v.Close()
		time.Sleep(2 * time.Second)
		v = testVerifier(t, cfg, func(context.Context, protocol.MirrorCommand) (bson.Raw, bool, error) { return count(1), true, nil })
		defer v.Close()
		synctest.Wait()
		if st := v.Stats(); st.LastSyncMS != 2000 || st.SlowWrites != 1 || st.Matched != 1 || st.Applied != 2 || st.SyncWarning == "" {
			t.Fatal(st)
		}
	})
}
