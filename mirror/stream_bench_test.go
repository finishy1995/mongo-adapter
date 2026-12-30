package mirror

import (
	"fmt"
	"testing"

	bolt "go.etcd.io/bbolt"
)

// Enqueue both directions without waiting. Measure the background writer
// through the final commit of each burst, excluding replay checkpoints.
func BenchmarkRecordLoop(b *testing.B) {
	for _, size := range []int{1, 32} {
		b.Run(fmt.Sprintf("burst=%d", size), func(b *testing.B) {
			cfg := testConfig()
			cfg.Capacity, cfg.OplogDir = max(64, size), b.TempDir()
			v, err := openVerifier(cfg, "test-target")
			if err != nil {
				b.Fatal(err)
			}
			v.workers.Go(v.recordLoop)
			defer func() {
				v.FinishCapture()
				v.workers.Wait()
				v.closeLog()
			}()
			txID := func() int {
				var id int
				if err := v.log.db.View(func(tx *bolt.Tx) error {
					id = tx.ID()
					return nil
				}); err != nil {
					b.Fatal(err)
				}
				return id
			}
			request, reply := msg(1, command("count"), false), msg(1, count(1), true)
			done := make(chan struct{}, 1)
			after := func() { done <- struct{}{} }
			start := txID()
			var seq uint64
			b.ReportAllocs()
			for b.Loop() {
				for i := range size {
					seq++
					v.enqueue(newRecord(seq, request, false, nil))
					e := newRecord(seq, reply, true, nil)
					if i == size-1 {
						e.after = after
					}
					v.enqueue(e)
				}
				<-done
			}
			b.ReportMetric(float64(txID()-start)/float64(seq), "commits/pair")
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(seq), "ns/pair")
		})
	}
}
