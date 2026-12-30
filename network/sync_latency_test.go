//go:build unix && e2e

package network

import (
	"sync/atomic"
	"testing"
	"time"

	"finishy1995/mongo-adapter/mirror"
	"go.mongodb.org/mongo-driver/bson"
)

// Keep this loopback probe separate from unit tests. Timing depends on the
// host file system even though both MongoDB servers are simulated.
func TestSyncLatency(t *testing.T) {
	const writes = 40
	var received atomic.Int32
	a := newReadNode(t, 7, 1, nil)
	b := newReadNode(t, 25, 1, func(name string, d bson.Raw) bson.M {
		n := received.Add(1)
		if id, ok := d.Lookup("documents", "0", "_id").AsInt64OK(); name != "insert" || !ok || id != int64(n) {
			t.Errorf("out of order at %d", n)
		}
		return nil
	})
	r := startConfiguredRelay(t, &Relay{Primary: a.addr}, b.addr, mirror.Config{OplogDir: t.TempDir(), Primary: a.addr,
		TargetReadPercent: 70, Capacity: 128, MaxBytes: 1 << 20, Timeout: 3 * time.Second})
	c := splitSocket(t, r)
	start := time.Now()
	for i := range writes {
		time.Sleep(time.Until(start.Add(time.Duration(i) * 25 * time.Millisecond)))
		req := splitQuery(t, uint32(i+1), "insert", bson.E{Key: "documents", Value: bson.A{bson.M{"_id": i + 1}}})
		if n, _ := askSplit(t, c, req).Lookup("n").AsInt64OK(); n != 1 {
			t.Fatal("failed source acknowledgement")
		}
	}
	queued := r.Mirror.Stats()
	end := waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Gap || s.Checkpoint == writes && s.Pending == 0 })
	if end.Gap || end.Matched != writes || received.Load() != writes || end.SyncLagMS != 0 {
		t.Fatal(end)
	}
	t.Logf("40 writes/s for 1s, oldest=%.2fms pending=%d last_sync=%.2fms max_sync=%.2fms over_1s=%d", queued.SyncLagMS, queued.Pending, end.LastSyncMS, end.MaxSyncMS, end.SlowWrites)
}
