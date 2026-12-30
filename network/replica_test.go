//go:build unix

package network

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"finishy1995/mongo-adapter/mirror"
	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/description"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Two in-memory members speak the legacy OP_QUERY handshake and OP_MSG
// commands on private sockets. The real driver performs discovery on both
// sides of the relay. No fixture can dial a non-test address.
type mockSet struct {
	hosts   []string
	primary atomic.Int32
	counts  [2]atomic.Int32
	inserts [2]atomic.Int32
	observe func(string)
}

func startMockSet(t *testing.T) *mockSet {
	return startObservedSet(t, nil)
}

func startObservedSet(t *testing.T, observe func(string)) *mockSet {
	t.Helper()
	listeners := []*net.TCPListener{listenTest(t), listenTest(t)}
	s := &mockSet{observe: observe, hosts: []string{listeners[0].Addr().String(), listeners[1].Addr().String()}}
	s.primary.Store(1)
	var workers sync.WaitGroup
	for i, ln := range listeners {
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
					s.serve(i, c)
				})
			}
		})
	}
	t.Cleanup(func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
		workers.Wait()
	})
	return s
}

func readWire(c net.Conn) ([]byte, error) {
	var header [16]byte
	if _, err := io.ReadFull(c, header[:]); err != nil {
		return nil, err
	}
	n := int(binary.LittleEndian.Uint32(header[:]))
	if n < 16 || n > 1<<20 {
		return nil, errors.New("invalid test frame length")
	}
	out := make([]byte, n)
	copy(out, header[:])
	_, err := io.ReadFull(c, out[16:])
	return out, err
}

func (s *mockSet) serve(i int, c net.Conn) {
	for {
		frame, err := readWire(c)
		if err != nil {
			return
		}
		leader := int(s.primary.Load())
		name, _ := protocol.CommandName(frame)
		if s.observe != nil {
			s.observe(name)
		}
		doc := mtest.CreateSuccessResponse()
		switch {
		case protocol.IsHandshake(name):
			doc = append(doc,
				bson.E{Key: "ismaster", Value: i == leader},
				bson.E{Key: "secondary", Value: i != leader},
				bson.E{Key: "setName", Value: "old"},
				bson.E{Key: "hosts", Value: s.hosts},
				bson.E{Key: "me", Value: s.hosts[i]},
				bson.E{Key: "minWireVersion", Value: 0},
				bson.E{Key: "maxWireVersion", Value: 7},
				bson.E{Key: "maxBsonObjectSize", Value: 16 << 20},
				bson.E{Key: "maxMessageSizeBytes", Value: 48_000_000},
				bson.E{Key: "maxWriteBatchSize", Value: 100_000},
			)
			if leader >= 0 {
				doc = append(doc, bson.E{Key: "primary", Value: s.hosts[leader]})
			}
		case name == "count":
			s.counts[i].Add(1)
			doc = append(doc, bson.E{Key: "n", Value: 7})
		case name == "insert":
			s.inserts[i].Add(1)
			if i == 0 {
				// Lose the acknowledgement. The relay must not retry this write.
				return
			}
			doc = append(doc, bson.E{Key: "n", Value: 7})
		}
		raw, err := bson.Marshal(doc)
		if err != nil {
			return
		}
		out := make([]byte, 21)
		binary.LittleEndian.PutUint32(out[12:], uint32(protocol.OP_MSG))
		if binary.LittleEndian.Uint32(frame[12:]) == uint32(protocol.OP_QUERY) {
			out = make([]byte, 36)
			binary.LittleEndian.PutUint32(out[12:], uint32(protocol.OP_REPLY))
			binary.LittleEndian.PutUint32(out[32:], 1)
		}
		out = append(out, raw...)
		binary.LittleEndian.PutUint32(out, uint32(len(out)))
		binary.LittleEndian.PutUint32(out[4:], 99)
		copy(out[8:12], frame[4:8])
		if _, err := c.Write(out); err != nil {
			return
		}
	}
}

func TestReplicaSetPrimaryRelay(t *testing.T) {
	s := startMockSet(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	// Seed only the secondary. A primary must be discovered by the driver.
	rs, err := MonitorReplicaSet(ctx, s.hosts[:1], "old", func(addr string) bool {
		return slices.Contains(s.hosts, addr)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rs.Close)
	r := startTestRelay(t, &Relay{ReplicaSet: rs, Primary: "test-set"}, startMockAdapter(t), t.TempDir())
	if r.Expose != r.addr {
		t.Fatalf("advertised %q, want %q", r.Expose, r.addr)
	}
	addr, term, err := rs.selectPrimary(ctx)
	if err != nil || addr != s.hosts[1] {
		t.Fatalf("first primary %q, %v", addr, err)
	}
	if err := rs.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	var bypass atomic.Bool
	dialer := &memberDialer{allow: func(addr string) bool {
		if addr != r.addr {
			bypass.Store(true)
			return false
		}
		return true
	}}
	client, err := mongo.Connect(ctx, options.Client().SetHosts([]string{r.addr}).SetReplicaSet("old").
		SetDialer(dialer).SetRetryWrites(false).SetHeartbeatInterval(500*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(context.Background())
	check := func(i int, seq uint64) {
		t.Helper()
		var hello struct {
			Hosts                []string
			Me, Primary, SetName string
		}
		err := client.Database("admin").RunCommand(ctx, bson.D{{Key: "isMaster", Value: 1}}).Decode(&hello)
		if err != nil || hello.Me != r.addr || hello.Primary != r.addr || hello.SetName != "old" ||
			!slices.Equal(hello.Hosts, []string{r.addr}) {
			t.Fatalf("discovery: %+v %v", hello, err)
		}
		raw, err := client.Database("shop").RunCommand(ctx, bson.D{{Key: "count", Value: "items"}}).Raw()
		if n, ok := raw.Lookup("n").AsInt64OK(); err != nil || !ok || n != 7 || s.counts[i].Load() != 1 {
			t.Fatalf("command routed incorrectly: %v %v", raw, err)
		}
		st := waitStats(t, r.Mirror, func(st mirror.Stats) bool { return st.Gap || st.Checkpoint == seq })
		if st.Gap || st.Matched != int64(seq) || st.Sequence != seq || bypass.Load() {
			t.Fatalf("unexpected bypass or mirror state: %+v", st)
		}
	}
	check(1, 1)
	items := client.Database("shop").Collection("items")
	docs := make([]any, 7)
	for i := range docs {
		docs[i] = bson.D{{Key: "_id", Value: i}}
	}
	if _, err := items.InsertMany(ctx, docs); err != nil {
		t.Fatal(err)
	}
	st := waitStats(t, r.Mirror, func(st mirror.Stats) bool { return st.Gap || st.Checkpoint == 2 })
	if st.Gap || st.Matched != 2 || s.inserts[1].Load() != 1 {
		t.Fatalf("acknowledged insert not verified: %+v", st)
	}
	// Keep an idle connection open so election handling cannot depend on
	// the application driver noticing the stepdown first.
	idle, err := net.DialTimeout("tcp4", r.addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	_ = idle.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := idle.Write(ping(t, 8)); err != nil {
		t.Fatal(err)
	}
	if _, err := readWire(idle); err != nil {
		t.Fatal(err)
	}
	s.primary.Store(-1)
	select {
	case <-term.Done():
	case <-ctx.Done():
		t.Fatal("election did not retire the old route")
	}
	if _, err := readWire(idle); !errors.Is(err, io.EOF) {
		t.Fatalf("old socket not retired: %v", err)
	}
	offline, stop := context.WithTimeout(ctx, 150*time.Millisecond)
	defer stop()
	if err := rs.Ping(offline); err == nil {
		t.Fatal("primary health check succeeded with only secondaries")
	}
	if _, _, err := rs.selectPrimary(offline); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("selected a secondary during an election")
	}
	s.primary.Store(0)
	addr, _, err = rs.selectPrimary(ctx)
	if err != nil || addr != s.hosts[0] {
		t.Fatalf("second primary %q, %v", addr, err)
	}
	if err := rs.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	check(0, 3)
	_, err = items.InsertOne(ctx, bson.M{"_id": 41})
	if err == nil {
		t.Fatal("lost write acknowledgement returned success")
	}
	st = waitStats(t, r.Mirror, func(st mirror.Stats) bool { return st.Gap })
	if st.StopReason != "unconfirmed_primary_write" || st.Sequence != 4 || st.Checkpoint != 3 || s.inserts[0].Load() != 1 {
		t.Fatalf("lost acknowledgement not fenced: %+v", st)
	}
}

func TestReplicaDiscoveryCorrelation(t *testing.T) {
	r := Relay{ReplicaSet: &ReplicaSet{name: "old"}, Expose: "relay:37017"}
	p := &pair{}
	for _, id := range []uint32{8, 9} {
		req := relayMessage(t, id, 0, bson.D{{Key: "hello", Value: 1}})
		if !bytes.Equal(r.discovery(p, req, id, true, "hello"), req) {
			t.Fatal("changed handshake request")
		}
	}
	doc := bson.D{{Key: "ok", Value: 1}, {Key: "isWritablePrimary", Value: true}, {Key: "setName", Value: "old"}, {Key: "me", Value: "private:27017"}}
	unrelated := relayMessage(t, 43, 77, doc)
	if !bytes.Equal(r.discovery(p, unrelated, 77, false, ""), unrelated) {
		t.Fatal("altered unrelated reply")
	}
	for _, id := range []uint32{9, 8, 108} {
		reply := relayMessage(t, id+100, id, doc)
		if id == 8 {
			reply[16] = 2
		}
		out := r.discovery(p, reply, id, false, "")
		if !bytes.Contains(out, []byte(r.Expose)) || bytes.Contains(out, []byte("private")) || !bytes.Equal(out[4:16], reply[4:16]) {
			t.Fatalf("wrong response for %d", id)
		}
	}
	if len(p.hellos) != 0 {
		t.Fatal("retained completed handshakes")
	}
}

func TestReplicaMonitorExclusions(t *testing.T) {
	rs := &ReplicaSet{name: "old", dialer: memberDialer{allow: func(addr string) bool {
		return addr != "blocked:27017"
	}}}
	rs.term, rs.retire = context.WithCancel(t.Context())
	defer func() { rs.retire() }()
	topology := description.Topology{Kind: description.ReplicaSetWithPrimary, Servers: []description.Server{
		{Kind: description.RSPrimary, SetName: "old", Addr: "candidate:27017"},
		{Kind: description.RSSecondary, SetName: "old", Addr: "blocked:27017"},
	}}
	rs.update(topology)
	if rs.addr != "" {
		t.Fatal("routed to a set overlapping the mirror")
	}
	topology.Servers = topology.Servers[:1]
	topology.Servers[0].SetName = "wrong"
	rs.update(topology)
	if rs.addr != "" {
		t.Fatal("routed to a different set")
	}
	topology.Servers[0].SetName = "old"
	rs.update(topology)
	term := rs.term
	rs.update(topology)
	if rs.addr != "candidate:27017" || term.Err() != nil {
		t.Fatal("unchanged topology interrupted the primary")
	}
	topology.Servers[0].Addr = "replacement:27017"
	rs.update(topology)
	if rs.addr != "replacement:27017" || term.Err() == nil {
		t.Fatal("direct primary change kept a stale route")
	}
}
