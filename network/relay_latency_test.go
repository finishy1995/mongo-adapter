//go:build unix && e2e

package network

import (
	"bytes"
	"net"
	"slices"
	"testing"
	"time"

	"finishy1995/mongo-adapter/mirror"
	"go.mongodb.org/mongo-driver/bson"
)

// Measure client-visible overhead on warm TCP sockets, with one operation in
// flight and a real bbolt journal. Both routes use the same simulated primary.
// No Docker or external database is involved.
func TestRelayLatency(t *testing.T) {
	measureRelayLatency(t, 0)
}

func TestRelayIdleWakeLatency(t *testing.T) {
	measureRelayLatency(t, 250*time.Microsecond)
}

func measureRelayLatency(t *testing.T, idleWake time.Duration) {
	const samples = 40
	s := startMockSet(t)
	rs, err := MonitorReplicaSet(t.Context(), s.hosts, "old", func(addr string) bool {
		return slices.Contains(s.hosts, addr)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rs.Close)
	r := startTestRelay(t, &Relay{ReplicaSet: rs, Primary: "test-set", IdleWake: idleWake}, startMockAdapterWithReplies(t, 4*samples+16), t.TempDir())
	connect := func(addr string) net.Conn {
		c, err := net.DialTimeout("tcp4", addr, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		_ = c.SetDeadline(time.Now().Add(2 * time.Minute))
		if _, err := c.Write(relayMessage(t, 1, 0, bson.D{{Key: "isMaster", Value: 1}})); err != nil {
			t.Fatal(err)
		}
		if _, err := readWire(c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	direct, proxy := connect(s.hosts[1]), connect(r.addr)
	var seq uint64
	drain := func() {
		stats := waitStats(t, r.Mirror, func(s mirror.Stats) bool {
			return s.Gap || s.Checkpoint == seq && s.Pending == 0
		})
		if stats.Gap || stats.Sequence != seq || stats.Matched != int64(seq) || stats.Unflushed != 0 {
			t.Fatalf("invalid latency sample: %+v", stats)
		}
	}
	var id uint32 = 1
	for _, mode := range []string{"isolated", "continuous"} {
		for _, name := range []string{"ping", "count", "insert"} {
			var baseline, relayed, added []time.Duration
			var sum time.Duration
			for i := range samples {
				id++
				doc := bson.D{{Key: name, Value: "items"}, {Key: "$db", Value: "shop"}}
				res := bson.D{{Key: "ok", Value: 1}}
				if name == "ping" {
					doc[0].Value = 1
					// Control frames bypass capture, so simulate the idle gap.
					if mode == "isolated" {
						time.Sleep(100 * time.Millisecond)
					}
				} else {
					seq++
					res = append(res, bson.E{Key: "n", Value: 7})
				}
				if name == "insert" {
					docs := bson.A{}
					for j := range 7 {
						docs = append(docs, bson.D{{Key: "_id", Value: i*7 + j}})
					}
					doc = append(doc, bson.E{Key: "documents", Value: docs})
				}
				req := relayMessage(t, id, 0, doc)
				want := relayMessage(t, 99, id, res)
				roundTrip := func(c net.Conn) time.Duration {
					start := time.Now()
					if _, err := c.Write(req); err != nil {
						t.Fatal(err)
					}
					got, err := readWire(c)
					elapsed := time.Since(start)
					if err != nil || !bytes.Equal(got, want) {
						t.Fatalf("round trip %s: %v %x, want %x", name, err, got, want)
					}
					return elapsed
				}
				var a, b time.Duration
				if i%2 == 0 {
					a, b = roundTrip(direct), roundTrip(proxy)
				} else {
					b, a = roundTrip(proxy), roundTrip(direct)
				}
				baseline, relayed, added = append(baseline, a), append(relayed, b), append(added, b-a)
				sum += b - a
				// Drain outside the timed interval. In continuous mode the
				// client sends the next command without waiting for replay.
				if mode == "isolated" {
					drain()
				}
			}
			drain()
			median := func(x []time.Duration) time.Duration {
				slices.Sort(x)
				return (x[samples/2-1] + x[samples/2]) / 2
			}
			p50 := median(added)
			t.Logf("%s %s idleWake=%v n=%d direct_p50=%v relay_p50=%v added_mean=%v added_p50=%v added_p95=%v",
				mode, name, idleWake, samples, median(baseline), median(relayed), sum/samples, p50, added[samples*95/100-1])
		}
	}
}
