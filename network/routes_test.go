//go:build unix

package network

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"finishy1995/mongo-adapter/routing"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/event"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func liveAdapter(t *testing.T, mode string, nodes ...*readNode) (*testRelay, *routing.Plan, routing.Selection) {
	t.Helper()
	return testAdapterRoutes(t, mode, true, nodes...)
}

func testAdapterRoutes(t *testing.T, mode string, switchable bool, nodes ...*readNode) (*testRelay, *routing.Plan, routing.Selection) {
	t.Helper()
	r := &Routes{Timeout: 3 * time.Second, Switchable: switchable, Backends: make([]Backend, len(nodes))}
	s := routing.Selection{Writer: "a"}
	var targets []*routing.Target
	for i, node := range nodes {
		name := string(rune('a' + i))
		opt := options.Client().SetHosts([]string{node.addr}).SetDirect(true)
		client, err := mongo.Connect(t.Context(), opt)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = client.Disconnect(ctx)
		})
		r.Backends[i].Client = client
		spec := routing.Route{Name: name, Mode: "parse"}
		if i == 0 {
			spec.Mode, spec.Effective = mode, 100
			if mode == "forward" {
				r.Backends[i].Address = node.addr
			}
		}
		s.Routes = append(s.Routes, spec)
		targets = append(targets, &routing.Target{Name: name, Writable: func(ctx context.Context) error { return client.Ping(ctx, nil) }})
	}
	p, err := routing.New(targets, s)
	if err != nil {
		t.Fatal(err)
	}
	r.Plan = p
	if switchable {
		go p.RunSafetyScan(t.Context())
	}
	return &testRelay{addr: startLoopbackServer(t, &Server{Routes: r})}, p, s
}

func routeWait(t *testing.T, p *routing.Plan, check func(routing.Status) bool) {
	t.Helper()
	until := time.Now().Add(4 * time.Second)
	for time.Now().Before(until) {
		if check(p.Status()) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("route state did not converge: %+v", p.Status())
}

func changeWriter(s routing.Selection, i int) routing.Selection {
	s.Routes = append([]routing.Route(nil), s.Routes...)
	for j := range s.Routes {
		s.Routes[j].Effective = 0
	}
	s.Writer = s.Routes[i].Name
	s.Routes[i].Effective = 100
	return s
}

func TestLiveCutover(t *testing.T) {
	for _, mode := range []string{"forward", "parse"} {
		t.Run(mode, func(t *testing.T) {
			entered := make(chan struct{}, 4)
			release := make(chan struct{})
			var oldWrites, newWrites atomic.Int32
			a := newReadNode(t, 6, 11, func(name string, d bson.Raw) bson.M {
				if name == "insert" {
					oldWrites.Add(1)
					entered <- struct{}{}
					select {
					case <-release:
					case <-t.Context().Done():
					}
				}
				return nil
			})
			b := newReadNode(t, 25, 22, func(name string, d bson.Raw) bson.M {
				if name == "insert" {
					newWrites.Add(1)
				}
				return nil
			})
			other := newReadNode(t, 25, 33, nil)
			relay, p, s := liveAdapter(t, mode, a, b, other)
			first, second, paused, reader := splitSocket(t, relay), splitSocket(t, relay), splitSocket(t, relay), splitSocket(t, relay)
			insert := func(id uint32) []byte {
				return splitQuery(t, id, "insert", bson.E{Key: "documents", Value: bson.A{bson.M{"_id": int(id)}}})
			}
			for i, conn := range []net.Conn{first, second} {
				if _, err := conn.Write(insert(uint32(1 + i))); err != nil {
					t.Fatal(err)
				}
			}
			// Neither write can finish until both have arrived at the same target.
			for range 2 {
				select {
				case <-entered:
				case <-time.After(3 * time.Second):
					t.Fatal("serialized across sockets")
				}
			}
			next := changeWriter(s, 1)
			next.Delay = 100 * time.Millisecond
			done := make(chan error, 1)
			checking, finish := make(chan struct{}), make(chan struct{})
			go func() {
				done <- p.Reload(t.Context(), next, func(ctx context.Context, from, to string) error {
					if from != "a" || to != "b" {
						return errors.New("wrong watermark endpoints")
					}
					close(checking)
					select {
					case <-finish:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				})
			}()
			routeWait(t, p, func(st routing.Status) bool { return st.SwitchingTo == "b" && st.InFlight == 2 })
			if _, err := paused.Write(append(insert(3), splitQuery(t, 4, "count")...)); err != nil {
				t.Fatal(err)
			}
			routeWait(t, p, func(st routing.Status) bool { return st.Waiting == 1 })
			if d := askSplit(t, reader, splitQuery(t, 5, "count")); d.Lookup("n").Int32() != 11 {
				t.Fatal(d)
			}
			if oldWrites.Load() != 2 || b.calls.Load() != 0 || other.calls.Load() != 0 {
				t.Fatal("paused write sent, duplicate target, or same-socket read overtook it")
			}
			close(release)
			splitReply(t, first, 1)
			splitReply(t, second, 2)
			select {
			case <-checking:
			case <-time.After(3 * time.Second):
				t.Fatal("did not finish draining")
			}
			if p.Status().Waiting != 1 || newWrites.Load() != 0 {
				t.Fatal("did not hold for CDC check")
			}
			close(finish)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			for _, id := range []uint32{3, 4} {
				if d := splitReply(t, paused, id); d.Lookup("n").Int32() != 22 {
					t.Fatal("queued request did not reach new writer", d)
				}
			}
			if d := askSplit(t, first, insert(6)); d.Lookup("n").Int32() != 22 {
				t.Fatal("existing connection changed", d)
			}
			if oldWrites.Load() != 2 || newWrites.Load() != 2 || other.calls.Load() != 0 {
				t.Fatal("unexpected replay or lost write")
			}
			if err := p.Reload(t.Context(), changeWriter(s, 2), nil); err != nil {
				t.Fatal(err)
			}
			if d := askSplit(t, first, insert(7)); d.Lookup("n").Int32() != 33 || other.calls.Load() != 1 || newWrites.Load() != 2 {
				t.Fatal("third writer", d)
			}
		})
	}
}

func TestLateWriteAfterDrainDeadline(t *testing.T) {
	for _, forced := range []bool{false, true} {
		entered, release := make(chan struct{}), make(chan struct{})
		a := newReadNode(t, 7, 11, func(_ string, d bson.Raw) bson.M {
			if id, _ := d.Lookup("documents", "0", "_id").AsInt64OK(); id == 1 {
				close(entered)
				select {
				case <-release:
				case <-t.Context().Done():
				}
			}
			return nil
		})
		b := newReadNode(t, 25, 22, nil)
		relay, p, s := liveAdapter(t, "forward", a, b)
		first, held := splitSocket(t, relay), splitSocket(t, relay)
		write := func(id uint32) []byte {
			return splitQuery(t, id, "insert", bson.E{Key: "documents", Value: bson.A{bson.M{"_id": int(id)}}})
		}
		if _, err := first.Write(write(1)); err != nil {
			t.Fatal(err)
		}
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("missing old write")
		}
		next := changeWriter(s, 1)
		next.Delay = 150 * time.Millisecond
		done := make(chan error, 1)
		reload, want, wantErr := p.Reload, int32(11), error(routing.ErrDrainTimeout)
		if forced {
			reload, want, wantErr = p.ForceReload, 22, nil
		}
		go func() { done <- reload(t.Context(), next, nil) }()
		routeWait(t, p, func(st routing.Status) bool { return st.SwitchingTo == "b" })
		if _, err := held.Write(write(2)); err != nil {
			t.Fatal(err)
		}
		routeWait(t, p, func(st routing.Status) bool { return st.Waiting == 1 })
		select {
		case err := <-done:
			if err != wantErr {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("reload blocked on old write")
		}
		if d := splitReply(t, held, 2); d.Lookup("n").Int32() != want || p.Status().InFlight != 1 {
			t.Fatal(d, p.Status())
		}
		close(release)
		if d := splitReply(t, first, 1); d.Lookup("n").Int32() != 11 || p.Status().InFlight != 0 || a.calls.Load()+b.calls.Load() != 2 {
			t.Fatal("lost or replayed late write", d, p.Status())
		}
	}
}

func TestLiveSharesAndCursorAfterChange(t *testing.T) {
	for _, mode := range []string{"forward", "parse"} {
		t.Run(mode, func(t *testing.T) {
			node := func(n int) *readNode {
				return newReadNode(t, 25, n, func(name string, d bson.Raw) bson.M {
					field, id := "firstBatch", int64(42)
					switch name {
					case "getMore":
						if d.Lookup("getMore").Int64() != 42 {
							t.Error("misrouted cursor")
						}
						field, id = "nextBatch", 0
					case "find":
					default:
						return nil
					}
					return bson.M{"ok": 1, "cursor": bson.M{"ns": "shop.orders", "id": id, field: bson.A{bson.M{"x": n}}}}
				})
			}
			a, b, c := node(11), node(22), node(33)
			relay, p, s := liveAdapter(t, mode, a, b, c)
			conn, second := splitSocket(t, relay), splitSocket(t, relay)
			before := askSplit(t, conn, splitQuery(t, 1, "find")).Lookup("cursor", "id").Int64()
			shares := changeWriter(s, 0)
			shares.Routes[0].Effective, shares.Routes[1].Effective, shares.Routes[2].Effective = 50, 30, 20
			if err := p.Reload(t.Context(), shares, nil); err != nil {
				t.Fatal(err)
			}
			for i := range 100 {
				askSplit(t, conn, splitQuery(t, uint32(i+1), "count"))
			}
			if a.calls.Load() != 51 || b.calls.Load() != 30 || c.calls.Load() != 20 {
				t.Fatalf("incorrect shares %d %d %d", a.calls.Load(), b.calls.Load(), c.calls.Load())
			}
			if err := p.Reload(t.Context(), changeWriter(s, 1), nil); err != nil {
				t.Fatal(err)
			}
			after := askSplit(t, second, splitQuery(t, 2, "find")).Lookup("cursor", "id").Int64()
			for id, want := range map[int64]int32{before: 11, after: 22} {
				more := relayMessage(t, 3, 0, bson.D{{Key: "getMore", Value: id}, {Key: "collection", Value: "orders"}, {Key: "$db", Value: "shop"}})
				d := askSplit(t, second, more)
				if got, _ := d.Lookup("cursor", "nextBatch", "0", "x").Int32OK(); got != want {
					t.Fatal(d)
				}
			}
			// Even a 100% reader receives no write pipelines, DDL or ordinary writes.
			allReads := changeWriter(s, 2)
			allReads.Writer = "b"
			if err := p.Reload(t.Context(), allReads, nil); err != nil {
				t.Fatal(err)
			}
			for _, cmd := range []string{"drop", "createIndexes", "insert", "delete", "update", "findAndModify", "bulkWrite", "aggregate", "unknown"} {
				d := askSplit(t, conn, splitQuery(t, 4, cmd, bson.E{Key: "pipeline", Value: bson.A{bson.M{"$out": "new"}}}, bson.E{Key: "cursor", Value: bson.M{}}))
				if n, _ := d.Lookup("n").AsInt64OK(); n != 22 {
					t.Fatal("non-read dispatched to reader", cmd, d)
				}
			}
			if c.calls.Load() != 20 {
				t.Fatal("reader was written")
			}
		})
	}
}

func TestLiveDriverCutover(t *testing.T) {
	for _, mode := range []string{"forward", "parse"} {
		t.Run(mode, func(t *testing.T) {
			var old, newWrites atomic.Uint32
			node := func(wire int, writes *atomic.Uint32) *readNode {
				return newReadNode(t, wire, 1, func(name string, d bson.Raw) bson.M {
					if name == "insert" {
						if _, ok := d.Lookup("documents", "0", "_id").AsInt64OK(); !ok {
							t.Error("missing ordered insert sequence")
						}
						writes.Add(1)
					}
					return nil
				})
			}
			source, target := node(6, &old), node(25, &newWrites)
			relay, p, s := liveAdapter(t, mode, source, target)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			var created atomic.Int32
			monitor := &event.PoolMonitor{Event: func(e *event.PoolEvent) {
				if e.Type == event.ConnectionCreated {
					created.Add(1)
				}
			}}
			client, err := mongo.Connect(ctx, options.Client().SetHosts([]string{relay.addr}).SetDirect(true).SetMaxPoolSize(1).SetPoolMonitor(monitor).SetRetryWrites(false))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Disconnect(ctx)
			coll := client.Database("shop").Collection("orders")
			for _, i := range []int{1, 2} {
				if _, err := coll.InsertOne(ctx, bson.M{"_id": i}); err != nil {
					t.Fatal(err)
				}
				if i == 1 {
					if err := p.Reload(ctx, changeWriter(s, 1), nil); err != nil {
						t.Fatal(err)
					}
				}
			}
			if old.Load() != 1 || newWrites.Load() != 1 || created.Load() != 1 {
				t.Fatalf("source=%d target=%d client connections=%d", old.Load(), newWrites.Load(), created.Load())
			}
		})
	}
}

// Native cursor IDs can also originate at a parsed writer. A fallback command
// must never send its continuation to the retired forward deployment.
func TestLiveNativeCursorOwners(t *testing.T) {
	node := func(marker int) *readNode {
		return newReadNode(t, 25, marker, func(name string, d bson.Raw) bson.M {
			id := int64(marker)
			switch name {
			case "find":
				return bson.M{"ok": 1, "cursor": bson.M{"ns": "shop.orders", "id": id, "firstBatch": bson.A{}}}
			case "getMore":
				if v, _ := d.Lookup("getMore").Int64OK(); v != id {
					t.Errorf("cursor %d reached %d", v, id)
				}
				return bson.M{"ok": 1, "cursor": bson.M{"ns": "shop.orders", "id": id, "nextBatch": bson.A{bson.M{"x": marker}}}}
			case "killCursors":
				first, _ := d.Lookup("cursors", "0").Int64OK()
				if first != id || d.Lookup("cursors", "1").Type != 0 {
					t.Errorf("wrong cursor list on %d", id)
				}
				return bson.M{"ok": 1, "cursorsKilled": bson.A{id}, "cursorsAlive": bson.A{}, "cursorsUnknown": bson.A{}, "cursorsNotFound": bson.A{}}
			}
			return nil
		})
	}
	a, b, c := node(11), node(22), node(33)
	relay, p, s := liveAdapter(t, "forward", a, b, c)
	first, second := splitSocket(t, relay), splitSocket(t, relay)
	for i, id := range []int64{11, 22} {
		// A writer-only read retains its native cursor instead of a driver pool ID.
		d := askSplit(t, first, splitQuery(t, 1, "find", bson.E{Key: "noCursorTimeout", Value: true}))
		if v, _ := d.Lookup("cursor", "id").Int64OK(); v != id {
			t.Fatal(d)
		}
		if err := p.Reload(t.Context(), changeWriter(s, i+1), nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []int64{11, 22} {
		more := relayMessage(t, 3, 0, bson.D{{Key: "getMore", Value: id}, {Key: "collection", Value: "orders"}, {Key: "$db", Value: "shop"}})
		if d := askSplit(t, second, more); d.Lookup("cursor", "nextBatch", "0", "x").Int32() != int32(id) {
			t.Fatal(d)
		}
	}
	d := askSplit(t, second, splitQuery(t, 4, "killCursors", bson.E{Key: "cursors", Value: bson.A{int64(11), int64(22)}}))
	if d.Lookup("cursorsKilled", "1").Type == 0 || a.calls.Load() != 3 || b.calls.Load() != 3 || c.calls.Load() != 0 {
		t.Fatal(d, a.calls.Load(), b.calls.Load(), c.calls.Load())
	}
}
