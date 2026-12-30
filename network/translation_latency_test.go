//go:build unix && e2e

package network

import (
	"bytes"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
)

// Use the same primary for raw direct requests and driver-based translation.
// Warm both persistent connections, then alternate the order in each pair.
func TestTranslationLatency(t *testing.T) {
	measureTranslationLatency(t, 0)
}

func TestTranslationIdleWakeLatency(t *testing.T) {
	measureTranslationLatency(t, 250*time.Microsecond)
}

func measureTranslationLatency(t *testing.T, wake time.Duration) {
	s := startMockSet(t)
	target := s.hosts[1]
	proxy := dialTestClient(t, startTranslation(t, target, wake))
	direct := dialTestClient(t, target)
	for _, name := range []string{"count", "insert", "count100"} {
		cmd := name
		if cmd == "count100" {
			cmd = "count"
		}
		doc := bson.D{{Key: cmd, Value: "items"}, {Key: "$db", Value: "shop"}}
		if name == "count100" {
			var predicates bson.A
			for i := range 100 {
				predicates = append(predicates, bson.D{{Key: "sku", Value: i}, {Key: "stock", Value: 3}})
			}
			doc = append(doc, bson.E{Key: "query", Value: bson.D{{Key: "$or", Value: predicates}}})
		}
		if name == "insert" {
			var docs bson.A
			for i := range 7 {
				docs = append(docs, bson.D{{Key: "_id", Value: i}})
			}
			doc = append(doc, bson.E{Key: "documents", Value: docs})
		}
		req := relayMessage(t, 99, 0, doc)
		want := relayMessage(t, 99, 99, bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 7}})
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
		for range 10 {
			roundTrip(direct)
			roundTrip(proxy)
		}
		for _, samples := range []int{40, 400} {
			if samples == 40 && name == "count100" {
				continue
			}
			var baseline, translated, added []time.Duration
			for i := range samples {
				if samples == 40 {
					time.Sleep(100 * time.Millisecond)
				}
				var a, b time.Duration
				if i%2 == 0 {
					a, b = roundTrip(direct), roundTrip(proxy)
				} else {
					b, a = roundTrip(proxy), roundTrip(direct)
				}
				baseline, translated, added = append(baseline, a), append(translated, b), append(added, b-a)
			}
			median := func(x []time.Duration) time.Duration {
				slices.Sort(x)
				return (x[samples/2-1] + x[samples/2]) / 2
			}
			p50 := median(added)
			t.Logf("%s wake=%v n=%d direct_p50=%v translated_p50=%v added_p50=%v added_p95=%v", name, wake, samples,
				median(baseline), median(translated), p50, added[samples*95/100-1])
		}
	}
}

// Queue an identical burst on eight sockets. A 20 ms delay represents time
// spent in MongoDB and is applied independently to each upstream connection.
func TestTranslationBurst(t *testing.T) {
	const clients = 8
	var active, peak atomic.Int32
	set := startObservedSet(t, func(name string) {
		if name == "count" {
			n := active.Add(1)
			for old := peak.Load(); old < n && !peak.CompareAndSwap(old, n); old = peak.Load() {
			}
			time.Sleep(20 * time.Millisecond)
			active.Add(-1)
		}
	})
	addr := startTranslation(t, set.hosts[1], 0)
	var conns [clients]net.Conn
	for i := range conns {
		conns[i] = dialTestClient(t, addr)
	}
	packet := relayMessage(t, 29, 0, bson.D{{Key: "count", Value: "items"}, {Key: "$db", Value: "shop"}})
	want := relayMessage(t, 29, 29, bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 7}})
	var times []time.Duration
	for round := range 6 {
		start := time.Now()
		for _, c := range conns {
			_ = c.SetDeadline(start.Add(3 * time.Second))
			if _, err := c.Write(packet); err != nil {
				t.Fatal(err)
			}
		}
		for _, c := range conns {
			if got, err := readWire(c); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("unexpected response: %v %x", err, got)
			}
		}
		if round > 0 {
			times = append(times, time.Since(start))
		}
	}
	slices.Sort(times)
	t.Logf("%d clients, peak=%d, median burst=%v", clients, peak.Load(), times[len(times)/2])
}
