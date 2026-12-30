package mirror

import (
	"fmt"
	"testing"

	bolt "go.etcd.io/bbolt"
)

// Each burst waits for all requests to be durable before submitting any
// replies. Keep the target and its separate checkpoints out of this timing.
func BenchmarkRecordLoop(b *testing.B) {
	for _, size := range []int{1, 32} {
		b.Run(fmt.Sprintf("burst=%d", size), func(b *testing.B) {
			cfg := testConfig()
			cfg.Capacity, cfg.OplogDir = size, b.TempDir()
			v, err := openVerifier(cfg, "test-target")
			if err != nil {
				b.Fatal(err)
			}
			v.workers.Go(v.recordLoop)
			defer func() {
				close(v.records)
				v.workers.Wait()
				_ = v.log.db.Close()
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
			done := make(chan struct{}, size)
			after := func() { done <- struct{}{} }
			start := txID()
			var seq uint64
			b.ReportAllocs()
			for b.Loop() {
				for i := range size {
					v.records <- newRecord(seq+uint64(i+1), request, false, after)
				}
				for range size {
					<-done
				}
				for range size {
					seq++
					v.records <- newRecord(seq, reply, true, after)
				}
				for range size {
					<-done
				}
			}
			b.ReportMetric(float64(txID()-start)/float64(seq), "commits/pair")
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(seq), "ns/pair")
		})
	}
}
