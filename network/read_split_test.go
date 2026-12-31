//go:build unix

package network

import (
	"bytes"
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
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Exercise the real v2 pool on ephemeral loopback sockets. The two servers
// deliberately return different answers to detect replay and wrong replies.
type readNode struct {
	addr  string
	calls atomic.Int32
}

type wireAnswer = func(string, bson.Raw) bson.M

func newReadNode(t *testing.T, wire, n int, answer func(string, bson.Raw) bson.M) *readNode {
	t.Helper()
	return newWireNode(t, wire, n, "", answer)
}

func newWireNode(t *testing.T, wire, n int, setName string, answer func(string, bson.Raw) bson.M) *readNode {
	t.Helper()
	return newSocketNode(t, wire, n, setName, func() wireAnswer { return answer })
}

func newSocketNode(t *testing.T, wire, n int, setName string, open func() wireAnswer, mechanisms ...string) *readNode {
	t.Helper()
	ln := listenTest(t)
	node := &readNode{addr: ln.Addr().String()}
	var workers sync.WaitGroup
	workers.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			workers.Go(func() {
				defer c.Close()
				stop := context.AfterFunc(t.Context(), func() { _ = c.Close() })
				defer stop()
				answer := open()
				for {
					req, err := readWire(c)
					if err != nil {
						return
					}
					name, _ := protocol.CommandName(req)
					doc := bson.M{"ok": 1.0, "n": n}
					switch {
					case protocol.IsHandshake(name):
						doc = bson.M{"ok": 1, "ismaster": true, "isWritablePrimary": true, "minWireVersion": 0,
							"maxWireVersion": wire, "maxBsonObjectSize": 16 << 20, "maxMessageSizeBytes": 48_000_000,
							"maxWriteBatchSize": 100_000, "logicalSessionTimeoutMinutes": 30}
						if setName != "" {
							doc["setName"], doc["hosts"], doc["primary"], doc["me"] = setName, bson.A{node.addr}, node.addr, node.addr
						}
						if len(mechanisms) > 0 {
							doc["saslSupportedMechs"] = mechanisms
						}
					case name == "endSessions" || name == "ping":
					default:
						node.calls.Add(1)
						if answer != nil {
							// Real clients can encode write arrays in kind-1 OP_MSG sections.
							// The forwarded wire is unchanged, unlike a translated command.
							body := protocol.ReplyDocument(req, false)
							if name == "insert" && body.Lookup("documents").Type == 0 {
								if cmd, ok := protocol.InspectCommand(req); ok {
									body = cmd.BSON
								}
							}
							if v := answer(name, body); v != nil {
								doc = v
							}
						}
					}
					resp := relayMessage(t, 80, binary.LittleEndian.Uint32(req[4:]), bson.D{{Key: "ok", Value: 1}})
					raw, err := bson.Marshal(doc)
					if err != nil {
						t.Error(err)
						return
					}
					resp = resp[:21]
					if binary.LittleEndian.Uint32(req[12:]) == uint32(protocol.OP_QUERY) {
						resp = append(resp, make([]byte, 15)...)
						binary.LittleEndian.PutUint32(resp[12:], uint32(protocol.OP_REPLY))
						binary.LittleEndian.PutUint32(resp[32:], 1)
					}
					resp = append(resp, raw...)
					binary.LittleEndian.PutUint32(resp, uint32(len(resp)))
					if _, err := c.Write(resp); err != nil {
						return
					}
				}
			})
		}
	})
	t.Cleanup(func() { _ = ln.Close(); workers.Wait() })
	return node
}

func splitRelay(t *testing.T, a, b *readNode, percent int, hook protocol.Hook) *testRelay {
	return startConfiguredRelay(t, &Relay{Primary: a.addr, Hook: hook}, b.addr, mirror.Config{
		OplogDir: t.TempDir(), Primary: a.addr, TargetReadPercent: percent, Capacity: 32, MaxBytes: 8 << 20,
		Timeout: 3 * time.Second, FlushInterval: time.Millisecond,
	})
}

func splitSocket(t *testing.T, r *testRelay) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp4", r.addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	return c
}

func splitQuery(t *testing.T, id uint32, name string, fields ...bson.E) []byte {
	return relayMessage(t, id, 0, append(bson.D{{Key: name, Value: "orders"}, {Key: "$db", Value: "shop"}}, fields...))
}

func splitReply(t *testing.T, c net.Conn, id uint32) bson.Raw {
	t.Helper()
	out, err := readWire(c)
	if err != nil || binary.LittleEndian.Uint32(out[8:]) != id {
		t.Fatalf("reply to %d: %v %x", id, err, out)
	}
	doc := protocol.ReplyDocument(out, false)
	if doc.Validate() != nil {
		t.Fatalf("invalid response %x", out)
	}
	return doc
}

func askSplit(t *testing.T, c net.Conn, req []byte) bson.Raw {
	t.Helper()
	if _, err := c.Write(req); err != nil {
		t.Fatal(err)
	}
	return splitReply(t, c, binary.LittleEndian.Uint32(req[4:]))
}

func TestReadSplitDistribution(t *testing.T) {
	for _, tt := range []struct {
		name    string
		percent int
	}{{"default", 0}, {"half", 50}, {"target", 100}, {"thirty_seventy", 70}, {"seventy_thirty", 30}} {
		t.Run(tt.name, func(t *testing.T) {
			a, b := newReadNode(t, 7, 11, nil), newReadNode(t, 25, 22, nil)
			var seen atomic.Int32
			r := splitRelay(t, a, b, tt.percent, func(e protocol.RequestEvent) {
				if e.Command != "count" || !e.Success {
					t.Error(e)
				}
				seen.Add(1)
			})
			c := splitSocket(t, r)
			askSplit(t, c, relayMessage(t, 201, 0, bson.D{{Key: "hello", Value: 1}, {Key: "$db", Value: "admin"}}))
			var input []byte
			for i := range 100 {
				input = append(input, splitQuery(t, uint32(1+i), "count", bson.E{Key: "query", Value: bson.M{"v": nil}})...)
			}
			if _, err := c.Write(input); err != nil {
				t.Fatal(err)
			}
			var targets int
			for i := range 100 {
				d := splitReply(t, c, uint32(i+1))
				switch n, _ := d.Lookup("n").AsInt64OK(); n {
				case 22:
					targets++
				case 11:
				default:
					t.Fatalf("unexpected count reply %s", d)
				}
			}
			if targets != tt.percent || int(b.calls.Load()) != tt.percent || int(a.calls.Load()) != 100-tt.percent {
				t.Fatalf("target responses %d, calls %d/%d", targets, a.calls.Load(), b.calls.Load())
			}
			st := waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Compatibility.Scanned == 100 && seen.Load() == 100 })
			if st.Reads.Target != int64(targets) || st.Reads.Legacy != 100-int64(targets) || st.Pending != 0 ||
				st.Sequence != 0 || st.Unflushed != 0 || st.Matched != 0 || st.Gap || st.Compatibility.Hits != 100 {
				t.Fatal(st)
			}
		})
	}
}

func TestReadSplitWriteLagAndGap(t *testing.T) {
	blocked := make(chan struct{})
	resume := make(chan struct{})
	a := newReadNode(t, 7, 1, nil)
	b := newReadNode(t, 25, 2, func(name string, doc bson.Raw) bson.M {
		if name == "insert" {
			close(blocked)
			select {
			case <-resume:
			case <-t.Context().Done():
			}
			return bson.M{"ok": 1, "n": 1}
		}
		return nil
	})
	r := splitRelay(t, a, b, 100, nil)
	c := splitSocket(t, r)
	check := func(req []byte, want int64) {
		t.Helper()
		out := askSplit(t, c, req)
		if n, _ := out.Lookup("n").AsInt64OK(); n != want {
			t.Fatalf("got %s want %d", out, want)
		}
	}
	check(splitQuery(t, 1, "insert", bson.E{Key: "documents", Value: bson.A{bson.M{"_id": 4}}}), 1)
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("write not mirrored")
	}
	// The first write is still blocked on the target. This read must
	// use another pool connection and return the target's older value.
	check(splitQuery(t, 2, "count"), 2)
	if st := r.Mirror.Stats(); st.Reads.WhilePending != 1 || st.Pending != 1 {
		t.Fatal(st)
	}
	close(resume)
	waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Pending == 0 && s.Checkpoint == 1 })
	check(splitQuery(t, 3, "count"), 2)
	check(splitQuery(t, 4, "count", bson.E{Key: "txnNumber", Value: int64(3)}), 1)
	check(splitQuery(t, 5, "count", bson.E{Key: "readConcern", Value: bson.M{"afterClusterTime": 1}}), 1)
	check(splitQuery(t, 6, "drop"), 1)
	check(splitQuery(t, 7, "count"), 1)
	if st := r.Mirror.Stats(); st.StopReason != "unsupported_mutation" || st.Reads.Fallback != 1 || st.Reads.Target != 2 || st.Matched != 1 || b.calls.Load() != 3 {
		t.Fatal(st)
	}
}

func TestReadSplitWhileJournalBuffered(t *testing.T) {
	a := newReadNode(t, 7, 1, nil)
	b := newReadNode(t, 25, 2, func(name string, d bson.Raw) bson.M {
		if name == "insert" {
			return bson.M{"ok": 1, "n": 1}
		}
		return nil
	})
	r := startConfiguredRelay(t, &Relay{Primary: a.addr}, b.addr, mirror.Config{
		OplogDir: t.TempDir(), Primary: a.addr, TargetReadPercent: 70, Capacity: 32, MaxBytes: 1 << 20,
		Timeout: 3 * time.Second, FlushInterval: time.Hour, FlushRecords: 4,
	})
	clients := []net.Conn{splitSocket(t, r), splitSocket(t, r)}
	insert := func(id int) {
		msg := splitQuery(t, uint32(100+id), "insert", bson.E{Key: "documents", Value: bson.A{bson.M{"_id": id}}})
		if n, _ := askSplit(t, clients[0], msg).Lookup("n").AsInt64OK(); n != 1 {
			t.Fatal("missing primary ack")
		}
	}
	insert(1)
	waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Applied == 1 || s.Gap })
	for i := range 10 {
		d := askSplit(t, clients[i%2], splitQuery(t, uint32(1+i), "count"))
		want := int64(1 + (i+1)*70/100 - i*70/100)
		if n, _ := d.Lookup("n").AsInt64OK(); n != want {
			t.Fatalf("read %d got %v want %d", i, d, want)
		}
	}
	if st := r.Mirror.Stats(); st.Sequence != 1 || st.Unflushed != 2 || st.Reads.Legacy != 3 || st.Reads.Target != 7 ||
		st.Checkpoint != 0 || st.Reads.WhilePending != 0 || st.Reads.Fallback != 0 || st.SyncLagMS != 0 {
		t.Fatal(st)
	}
	insert(2)
	st := waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Gap || s.Applied == 2 && s.Unflushed == 0 })
	if st.Gap || st.SyncLagMS != 0 || st.LastSyncMS <= 0 || st.Matched != 2 {
		t.Fatal(st)
	}
	t.Logf("two-write batch, last verified sync %.3f ms, warning %q", st.LastSyncMS, st.SyncWarning)
}

func TestReadSplitReplicaDriver(t *testing.T) {
	source := startMockSet(t)
	target := newReadNode(t, 25, 22, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	rs, err := MonitorReplicaSet(ctx, source.hosts[:1], "old", func(a string) bool { return a == source.hosts[0] || a == source.hosts[1] })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rs.Close)
	r := startConfiguredRelay(t, &Relay{Primary: "test-set", ReplicaSet: rs}, target.addr, mirror.Config{OplogDir: t.TempDir(),
		Primary: "test-set", TargetReadPercent: 50, Capacity: 32, MaxBytes: 1 << 20, Timeout: 3 * time.Second})
	client, err := mongo.Connect(ctx, options.Client().SetHosts([]string{r.addr}).SetReplicaSet("old").SetRetryWrites(false))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(context.Background())
	for _, want := range []int64{7, 22, 7, 22} {
		d, err := client.Database("shop").RunCommand(ctx, bson.D{{Key: "count", Value: "orders"}}).Raw()
		if n, _ := d.Lookup("n").AsInt64OK(); err != nil || n != want {
			t.Fatal(err, d)
		}
	}
	if source.counts[0].Load() != 0 || source.counts[1].Load() != 2 || target.calls.Load() != 2 || r.Mirror.Stats().Sequence != 0 {
		t.Fatal(r.Mirror.Stats())
	}
}

func TestReadSplitSlowClientAndErrors(t *testing.T) {
	started := make(chan struct{})
	resume := make(chan struct{})
	a := newReadNode(t, 7, 11, nil)
	b := newReadNode(t, 25, 22, func(name string, doc bson.Raw) bson.M {
		if doc.Lookup("query", "slow").Type != 0 {
			close(started)
			select {
			case <-resume:
			case <-t.Context().Done():
			}
		}
		if doc.Lookup("query", "bad").Type != 0 {
			return bson.M{"ok": 0, "code": 13, "errmsg": "denied", "operationTime": primitive.Timestamp{T: 999}, "$clusterTime": bson.M{"clusterTime": primitive.Timestamp{T: 998}}}
		}
		return nil
	})
	r := splitRelay(t, a, b, 100, nil)
	first, second := splitSocket(t, r), splitSocket(t, r)
	slow := splitQuery(t, 7, "count", bson.E{Key: "query", Value: bson.M{"slow": 1}})
	if _, err := first.Write(append(slow, ping(t, 9)...)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(4 * time.Second):
		t.Fatal("missing slow read")
	}
	out := askSplit(t, second, splitQuery(t, 7, "count"))
	if n, _ := out.Lookup("n").AsInt64OK(); n != 22 {
		t.Fatal(out)
	}
	close(resume)
	splitReply(t, first, 7)
	splitReply(t, first, 9)
	out = askSplit(t, second, splitQuery(t, 10, "count", bson.E{Key: "query", Value: bson.M{"bad": true}}))
	if code, _ := out.Lookup("code").AsInt64OK(); code != 13 || out.Lookup("$clusterTime").Type != 0 || out.Lookup("operationTime").Type != 0 ||
		a.calls.Load() != 0 || r.Mirror.Stats().Gap {
		t.Fatal(out, r.Mirror.Stats())
	}
}

func TestReadSplitCursorAffinity(t *testing.T) {
	a := newReadNode(t, 7, 11, func(name string, d bson.Raw) bson.M {
		if name != "killCursors" || d.Lookup("cursors", "0").Int64() != 999 || d.Lookup("cursors", "1").Type != 0 {
			t.Error(name, d)
		}
		return bson.M{"ok": 1, "cursorsKilled": bson.A{int64(999)}}
	})
	var kills atomic.Int32
	b := newReadNode(t, 25, 22, func(name string, d bson.Raw) bson.M {
		if bytes.Contains(d, []byte("source-session")) {
			t.Errorf("forwarded source session %s", d)
		}
		cursor := func(id int64, batch string, n int) bson.M {
			return bson.M{"ok": 1, "cursor": bson.M{"ns": "shop.orders", "id": id, batch: bson.A{bson.M{"x": n}}}}
		}
		switch name {
		case "find", "aggregate":
			return cursor(42, "firstBatch", 1)
		case "getMore":
			if id, _ := d.Lookup("getMore").AsInt64OK(); id != 42 {
				t.Error("wrong upstream id", d)
			}
			return cursor(0, "nextBatch", 2)
		case "killCursors":
			kills.Add(1)
			return bson.M{"ok": 1, "cursorsKilled": bson.A{int64(42)}}
		}
		t.Error("unexpected command", name)
		return nil
	})
	r := splitRelay(t, a, b, 100, nil)
	first, second := splitSocket(t, r), splitSocket(t, r)
	lsid := bson.E{Key: "lsid", Value: bson.M{"id": "source-session"}}
	find := func(req []byte) int64 {
		t.Helper()
		d := askSplit(t, first, req)
		id, _ := d.Lookup("cursor", "id").AsInt64OK()
		if id == 0 || id == 42 || d.Lookup("cursor", "firstBatch", "0", "x").Int32() != 1 {
			t.Fatal(d)
		}
		return id
	}
	id := find(splitQuery(t, 5, "find", lsid))
	more := func(session bson.E) bson.Raw {
		return askSplit(t, second, relayMessage(t, 6, 0, bson.D{{Key: "getMore", Value: id}, {Key: "collection", Value: "orders"}, {Key: "$db", Value: "shop"}, session}))
	}
	if d := more(bson.E{Key: "lsid", Value: bson.M{"id": "different"}}); d.Lookup("code").Int32() != 43 {
		t.Fatal(d)
	}
	d := more(lsid)
	if d.Lookup("cursor", "nextBatch", "0", "x").Int32() != 2 || d.Lookup("cursor", "id").Int64() != 0 {
		t.Fatal(d)
	}
	if d = more(lsid); d.Lookup("code").Int32() != 43 {
		t.Fatal(d)
	}
	id = find(splitQuery(t, 8, "aggregate", bson.E{Key: "pipeline", Value: bson.A{}}, bson.E{Key: "cursor", Value: bson.M{}}, lsid))
	d = askSplit(t, second, splitQuery(t, 9, "killCursors", bson.E{Key: "cursors", Value: bson.A{id, int64(999)}}, lsid))
	if d.Lookup("cursorsKilled", "0").Int64() != 999 || d.Lookup("cursorsKilled", "1").Int64() != id || kills.Load() != 1 || a.calls.Load() != 1 {
		t.Fatal(d, kills.Load())
	}
	if s := r.Mirror.Stats(); s.Sequence != 0 || s.Reads.Target != 2 || s.Reads.Legacy != 0 || s.Gap {
		t.Fatal(s)
	}
}
