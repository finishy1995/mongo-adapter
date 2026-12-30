//go:build unix

package network

import (
	"context"
	"encoding/binary"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"finishy1995/mongo-adapter/mirror"
	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Exercise the retired journal against the existing regression fixtures.
// The application no longer installs a capture path on parsed connections.
type replayFixture struct {
	Mirrors        *mirror.Router
	protocolServer *protocol.Server
	writeMu        sync.Mutex
}

func (s *replayFixture) open(server *protocol.Server, session *protocol.Session) (func(context.Context, []byte) protocol.Response, func()) {
	streams := s.Mirrors.NewStreams(nil)
	return func(ctx context.Context, frame []byte) protocol.Response {
		return s.execute(ctx, server, session, streams, frame)
	}, streams.Close
}

func (s *replayFixture) execute(ctx context.Context, server *protocol.Server, session *protocol.Session, streams mirror.Streams, frame []byte) protocol.Response {
	if s.Mirrors == nil || len(frame) == 0 {
		return server.Execute(ctx, session, frame)
	}
	name, _ := protocol.CommandName(frame)
	if cmd, ok := s.Mirrors.RouteRead(frame, name); ok {
		start := time.Now()
		reply := s.Mirrors.Read(ctx, cmd)
		return server.RoutedReply(ctx, session, cmd.RoutedCommand, start, reply)
	}
	if read, known := protocol.MirrorRead(name); known && !read {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		if ctx.Err() != nil {
			return protocol.Response{}
		}
	}
	id := binary.LittleEndian.Uint32(frame[4:])
	streams.Forwarded(frame, id, true, name)
	response := server.Execute(ctx, session, frame)
	reply := response.PrimaryReply()
	if len(reply) == 0 {
		streams.Close()
	} else {
		if protocol.IsHandshake(name) {
			s.Mirrors.ObserveHello(reply)
		}
		streams.Forwarded(reply, id, false, "")
	}
	return response
}

func syncTargets(t *testing.T, primary *readNode, dir string, targets ...mirror.Destination) *mirror.Router {
	t.Helper()
	r, err := mirror.ConnectTargets(mirror.Config{OplogDir: dir, Primary: primary.addr, Capacity: 32,
		MaxBytes: 8 << 20, Timeout: 3 * time.Second, FlushInterval: time.Millisecond}, targets)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(time.Second) })
	return r
}

func destination(node *readNode, percent int) mirror.Destination {
	return mirror.Destination{URI: "mongodb://" + node.addr + "/?directConnection=true", ReadPercent: percent}
}

func routedPrimary(t *testing.T, mode string, primary *readNode, r *mirror.Router, hook protocol.Hook) *testRelay {
	t.Helper()
	if mode == "forward" {
		return startRoutedRelay(t, &Relay{Primary: primary.addr, legacyReplay: r, Hook: hook})
	}
	client, err := mongo.Connect(t.Context(), options.Client().SetHosts([]string{primary.addr}).SetDirect(true))
	if err != nil {
		t.Fatal(err)
	}
	prev := protocol.RegisterMongoDB(client)
	t.Cleanup(func() {
		protocol.RegisterMongoDB(prev)
		_ = client.Disconnect(context.Background())
	})
	s := &Server{Routes: &replayFixture{Mirrors: r}}
	if hook != nil {
		s.protocolServer = protocol.NewServer(hook)
	}
	return &testRelay{addr: startLoopbackServer(t, s)}
}

func TestStandaloneForward(t *testing.T) {
	primary := newReadNode(t, 7, 11, nil)
	var observed atomic.Int32
	r := routedPrimary(t, "forward", primary, nil, func(e protocol.RequestEvent) {
		if e.Command == "count" && e.Success {
			observed.Add(1)
		}
	})
	c := splitSocket(t, r)
	for i := range 2 {
		reply := askSplit(t, c, splitQuery(t, uint32(5+i), "count"))
		if n, _ := reply.Lookup("n").AsInt64OK(); n != 11 {
			t.Fatal(reply)
		}
	}
	if primary.calls.Load() != 2 || observed.Load() < 1 {
		t.Fatal("standalone forwarding or hook failed")
	}
}

// Distinct count replies prove single delivery. The second insert deliberately
// disagrees on one mirror. The other must receive the third insert as usual.
func TestMultipleTargets(t *testing.T) {
	for _, mode := range []string{"forward", "parse"} {
		t.Run(mode, func(t *testing.T) {
			node := func(n int, fail bool) *readNode {
				var writes atomic.Int32
				return newReadNode(t, 25, n, func(name string, d bson.Raw) bson.M {
					if name != "insert" {
						return nil
					}
					i := writes.Add(1)
					if id, ok := d.Lookup("documents", "0", "_id").AsInt64OK(); !ok || id != int64(i) {
						t.Errorf("node %d insert out of order, got %s, want %d", n, d, i)
					}
					if fail && i == 2 {
						return bson.M{"ok": 1, "n": 0}
					}
					return bson.M{"ok": 1, "n": 1}
				})
			}
			a, b, c := node(11, false), node(22, true), node(33, false)
			router := syncTargets(t, a, t.TempDir(), destination(b, 20), destination(c, 10))
			var seen atomic.Int32
			r := routedPrimary(t, mode, a, router, func(e protocol.RequestEvent) {
				if !e.Success {
					t.Errorf("client failure %v", e)
				}
				seen.Add(1)
			})
			sockets := []net.Conn{splitSocket(t, r), splitSocket(t, r)}
			read := func(total int, want [3]int) {
				t.Helper()
				var got [3]int
				for i := range total {
					reply := askSplit(t, sockets[i%2], splitQuery(t, uint32(i+1), "count"))
					switch n, _ := reply.Lookup("n").AsInt64OK(); n {
					case 11:
						got[0]++
					case 22:
						got[1]++
					case 33:
						got[2]++
					default:
						t.Fatal(reply)
					}
				}
				if got != want {
					t.Fatalf("replies %v, want %v", got, want)
				}
			}
			read(100, [3]int{70, 20, 10})
			if a.calls.Load() != 70 || b.calls.Load() != 20 || c.calls.Load() != 10 {
				t.Fatal("read sent more than once")
			}
			write := func(i int) {
				t.Helper()
				reply := askSplit(t, sockets[i%2], splitQuery(t, uint32(i), "insert", bson.E{Key: "documents", Value: bson.A{bson.M{"_id": i}}}))
				if n, _ := reply.Lookup("n").AsInt64OK(); n != 1 {
					t.Fatal(reply)
				}
			}
			write(1)
			write(2)
			failed, healthy := router.Targets()[0], router.Targets()[1]
			st := waitStats(t, failed, func(s mirror.Stats) bool { return s.Gap })
			if st.StopReason != "unresolved_n" || st.Matched != 1 {
				t.Fatal(st)
			}
			write(3)
			read(10, [3]int{9, 0, 1})
			st = waitStats(t, healthy, func(s mirror.Stats) bool { return s.Checkpoint == 3 && seen.Load() == 113 })
			if st.Gap || st.Matched != 3 || failed.Stats().Reads.Fallback != 2 || st.Reads.Target != 11 ||
				b.calls.Load() != 22 || c.calls.Load() != 14 || st.Reads.Legacy != 79 {
				t.Fatal(st)
			}
		})
	}
}

func TestMultipleTargetCursors(t *testing.T) {
	for _, mode := range []string{"forward", "parse"} {
		t.Run(mode, func(t *testing.T) {
			primary := newReadNode(t, 25, 0, func(name string, doc bson.Raw) bson.M {
				if name != "killCursors" || doc.Lookup("cursors", "0").Int64() != 999 || doc.Lookup("cursors", "1").Type != 0 {
					t.Error("incorrect primary cursor list", name, doc)
				}
				return bson.M{"ok": 1, "cursorsKilled": bson.A{int64(999)}}
			})
			node := func(n int) *readNode {
				return newReadNode(t, 25, 0, func(name string, doc bson.Raw) bson.M {
					id, batch := int64(42), "firstBatch" // identical IDs on unrelated servers
					switch name {
					case "killCursors":
						if doc.Lookup("cursors", "0").Int64() != 42 {
							t.Error("wrong kill ID", doc)
						}
						return bson.M{"ok": 1, "cursorsKilled": bson.A{int64(42)}}
					case "getMore":
						if doc.Lookup("getMore").Int64() != 42 {
							t.Error("wrong continuation ID", doc)
						}
						id, batch = 0, "nextBatch"
					case "find":
					default:
						t.Error("unexpected", name)
					}
					return bson.M{"ok": 1, "cursor": bson.M{"ns": "shop.orders", "id": id, batch: bson.A{bson.M{"x": n}}}}
				})
			}
			b, c := node(2), node(3)
			router := syncTargets(t, primary, t.TempDir(), destination(b, 50), destination(c, 50))
			r := routedPrimary(t, mode, primary, router, nil)
			first, second := splitSocket(t, r), splitSocket(t, r)
			find := func(want int32) int64 {
				d := askSplit(t, first, splitQuery(t, 1, "find"))
				if x, _ := d.Lookup("cursor", "firstBatch", "0", "x").Int32OK(); x != want {
					t.Fatal(d)
				}
				return d.Lookup("cursor", "id").Int64()
			}
			x, y := find(2), find(3)
			for _, want := range []int32{3, 2} {
				id := map[int32]int64{2: x, 3: y}[want]
				d := askSplit(t, second, relayMessage(t, 2, 0, bson.D{{Key: "getMore", Value: id}, {Key: "collection", Value: "orders"}, {Key: "$db", Value: "shop"}}))
				if n, _ := d.Lookup("cursor", "nextBatch", "0", "x").Int32OK(); n != want {
					t.Fatal("cursor switched nodes", d)
				}
			}
			x, y = find(2), find(3)
			d := askSplit(t, second, splitQuery(t, 3, "killCursors", bson.E{Key: "cursors", Value: bson.A{x, int64(999), y}}))
			var killed []int64
			if d.Lookup("cursorsKilled").Unmarshal(&killed) != nil || len(killed) != 3 || killed[0] != 999 || killed[1] != x || killed[2] != y {
				t.Fatal("missing or misplaced cursors", d)
			}
			if primary.calls.Load() != 1 || b.calls.Load() != 4 || c.calls.Load() != 4 {
				t.Fatal("unexpected cursor command count")
			}
		})
	}
}

// The journal belongs to a deployment, even when the priority order changes.
// Preserve both a clean checkpoint and a stopped window across the restart.
func TestTargetRestart(t *testing.T) {
	dir := t.TempDir()
	a, b, c := newReadNode(t, 25, 1, nil), newReadNode(t, 25, 1, nil), newReadNode(t, 25, 0, nil)
	t.Run("capture", func(t *testing.T) {
		router := syncTargets(t, a, dir, destination(b, 0), destination(c, 0))
		r := routedPrimary(t, "forward", a, router, nil)
		out := askSplit(t, splitSocket(t, r), splitQuery(t, 1, "insert", bson.E{Key: "documents", Value: bson.A{bson.M{"_id": 1}}}))
		if n, _ := out.Lookup("n").AsInt64OK(); n != 1 {
			t.Fatal(out)
		}
		waitStats(t, router.Targets()[0], func(s mirror.Stats) bool { return s.Checkpoint == 1 })
		waitStats(t, router.Targets()[1], func(s mirror.Stats) bool { return s.Gap })
	})
	t.Run("reordered", func(t *testing.T) {
		router := syncTargets(t, a, dir, destination(c, 10), destination(b, 30))
		stopped, live := router.Targets()[0].Stats(), router.Targets()[1].Stats()
		if !stopped.Gap || stopped.StopReason != "unresolved_n" || stopped.Pending != 1 || stopped.Reads.TargetPercent != 10 ||
			live.Gap || live.Checkpoint != 1 || live.Pending != 0 || live.Reads.TargetPercent != 30 {
			t.Fatal(stopped, live)
		}
	})
	if b.calls.Load() != 1 || c.calls.Load() != 1 {
		t.Fatal("replayed a completed or stopped write")
	}
}

func TestParsedPrimaryUnknownWrite(t *testing.T) {
	// A driver mock with no reply simulates a transport failure.
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock).ShareClient(true))
	prev := protocol.RegisterMongoDB(mt.Client)
	t.Cleanup(func() { protocol.RegisterMongoDB(prev) })
	a, b := newReadNode(t, 25, 1, nil), newReadNode(t, 25, 1, nil)
	router := syncTargets(t, a, t.TempDir(), destination(b, 0))
	s := replayFixture{Mirrors: router, protocolServer: protocol.NewServer()}
	streams := router.NewStreams(nil)
	defer streams.Close()
	frame := splitQuery(t, 5, "insert", bson.E{Key: "documents", Value: bson.A{bson.M{"_id": 1}}})
	response := s.execute(t.Context(), s.protocolServer, new(protocol.Session), streams, frame)
	st := router.Targets()[0].Stats()
	if response.PrimaryReply() != nil || st.StopReason != "unconfirmed_primary_write" || b.calls.Load() != 0 {
		t.Fatal("synthetic driver error treated as server rejection", st)
	}
}
