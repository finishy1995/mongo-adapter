//go:build unix

package network

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"finishy1995/mongo-adapter/mirror"
	"finishy1995/mongo-adapter/protocol"

	"github.com/panjf2000/gnet/v2"
	"go.mongodb.org/mongo-driver/bson"
)

type testRelay struct {
	*Relay
	Mirror *mirror.Verifier
	eng    gnet.Engine
	addr   string
	err    error
	ready  chan struct{}
}

func (r *testRelay) OnBoot(eng gnet.Engine) gnet.Action {
	r.eng = eng
	r.addr, r.err = listenerAddress(eng)
	action := r.Relay.OnBoot(eng)
	close(r.ready)
	if r.err != nil {
		return gnet.Shutdown
	}
	return action
}

func startRelay(t *testing.T, primary, target string) *testRelay {
	t.Helper()
	return startRelayAt(t, primary, target, t.TempDir())
}

func startRelayAt(t *testing.T, primary, target, dir string) *testRelay {
	t.Helper()
	return startTestRelay(t, &Relay{Primary: primary}, target, dir)
}

func startTestRelay(t *testing.T, relay *Relay, target, dir string) *testRelay {
	t.Helper()
	return startConfiguredRelay(t, relay, target, mirror.Config{
		CompareReads: true, // original shadow comparison and restart tests
		OplogDir:     dir, Primary: relay.Primary, Capacity: 256, MaxBytes: 128 << 20, Timeout: 5 * time.Second, Retries: 1,
	})
}

func startConfiguredRelay(t *testing.T, relay *Relay, target string, cfg mirror.Config) *testRelay {
	t.Helper()
	v, err := mirror.Connect("mongodb://"+target+"/?directConnection=true", cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.Close)
	router, err := mirror.NewRouter(v)
	if err != nil {
		t.Fatal(err)
	}
	relay.legacyReplay = router
	return startRoutedRelay(t, relay)
}

func startRoutedRelay(t *testing.T, relay *Relay) *testRelay {
	t.Helper()
	targets := relay.legacyReplay.Targets()
	r := &testRelay{Relay: relay, ready: make(chan struct{})}
	if len(targets) > 0 {
		r.Mirror = targets[0]
	}
	done := make(chan error, 1)
	go func() { done <- gnet.Run(r, "tcp4://127.0.0.1:0", gnet.WithNumEventLoop(1)) }()
	select {
	case <-r.ready:
		if r.err != nil {
			t.Fatal(r.err)
		}
	case err := <-done:
		t.Fatalf("relay exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("relay startup timeout")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := r.eng.Stop(ctx); err != nil {
			t.Error(err)
		}
		select {
		case err := <-done:
			r.readers.Wait()
			if err != nil {
				t.Error(err)
			}
		case <-ctx.Done():
			t.Error("relay did not stop")
		}
	})
	return r
}

func TestPrimaryAdmissionOrder(t *testing.T) {
	ln := listenTest(t)
	addr := ln.Addr().String()
	// The first write, its acknowledgement and the next write must all
	// cross the relay before four records can trigger the first commit.
	r := startConfiguredRelay(t, &Relay{Primary: addr, IdleWake: time.Millisecond}, listenTest(t).Addr().String(), mirror.Config{
		Primary: addr, OplogDir: t.TempDir(), Capacity: 16, MaxBytes: 1 << 20,
		Timeout: 5 * time.Second, FlushInterval: time.Hour, FlushRecords: 4,
	})
	deadline := time.Now().Add(5 * time.Second)
	_ = ln.SetDeadline(deadline)
	connect := func() (net.Conn, net.Conn) {
		c, err := net.DialTimeout("tcp4", r.addr, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		up, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = up.Close() })
		_ = c.SetDeadline(deadline)
		_ = up.SetDeadline(deadline)
		return c, up
	}
	a, srcA := connect()
	b, srcB := connect()
	c, srcC := connect()
	const id = 22
	write := func(value int) []byte {
		op := bson.M{"q": bson.M{"_id": 1}, "u": bson.M{"$set": bson.M{"value": value}}}
		return relayMessage(t, id, 0, bson.D{{Key: "update", Value: "items"}, {Key: "updates", Value: bson.A{op}}, {Key: "$db", Value: "shop"}})
	}
	ack := func(to uint32) []byte {
		return relayMessage(t, 99, to, bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}, {Key: "nModified", Value: 1}})
	}
	sendAndCheck(t, a, srcA, write(1))
	st := waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Unflushed == 1 || s.Gap })
	if st.Unflushed != 1 {
		t.Fatalf("request waited for the journal: %+v", st)
	}
	second := write(2)
	if n, err := b.Write(second); err != nil || n != len(second) {
		t.Fatalf("send second write: %v", err)
	}
	waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Sequence == 2 })
	// Neither a different responseTo on the active socket nor a matching
	// responseTo on another socket may release B's write.
	sendAndCheck(t, a, srcA, ping(t, 23))
	sendAndCheck(t, srcA, a, ack(23))
	sendAndCheck(t, c, srcC, ping(t, id))
	sendAndCheck(t, srcC, c, ack(id))
	_ = srcB.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	var timeout net.Error
	if n, err := srcB.Read(make([]byte, 1)); n != 0 || !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("second write overtook the first: n=%d err=%v", n, err)
	}
	_ = srcB.SetReadDeadline(deadline)
	sendAndCheck(t, srcA, a, ack(id))
	got := make([]byte, len(second))
	if _, err := io.ReadFull(srcB, got); err != nil || !bytes.Equal(got, second) {
		t.Fatalf("second write missing or modified: %v", err)
	}
	if st := r.Mirror.Stats(); st.Unflushed != 3 {
		t.Fatalf("acknowledgement or next write waited for the journal: %+v", st)
	}
	sendAndCheck(t, srcB, b, ack(id))
	waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Unflushed == 0 })
	if s := r.Mirror.Stats(); s.Sequence != 2 || s.Gap {
		t.Fatalf("unexpected admission state: %+v", s)
	}
}

type wakeLoop struct {
	gnet.EventLoop
	tasks chan gnet.Runnable
}

func (l wakeLoop) Execute(_ context.Context, task gnet.Runnable) error {
	l.tasks <- task
	return nil
}

func TestWakeOnlyIdleRelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		loop := wakeLoop{tasks: make(chan gnet.Runnable, 8)}
		r := &Relay{IdleWake: 250 * time.Microsecond}
		stop := make(chan struct{})
		r.waker.traffic.Store(true)
		go r.waker.run(loop, r.IdleWake, stop)
		synctest.Wait()
		time.Sleep(r.IdleWake)
		synctest.Wait()
		if len(loop.tasks) != 0 {
			t.Fatal("woke an active loop")
		}
		time.Sleep(5 * r.IdleWake)
		synctest.Wait()
		if len(loop.tasks) != 1 {
			t.Fatalf("expected one outstanding wakeup, got %d", len(loop.tasks))
		}
		if err := (<-loop.tasks).Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(r.IdleWake)
		synctest.Wait()
		close(stop)
		synctest.Wait()
		time.Sleep(5 * r.IdleWake)
		if len(loop.tasks) != 1 {
			t.Fatalf("unexpected number of wakeups after acknowledgement and stop: %d", len(loop.tasks))
		}
	})
}

// gnet can invoke OnClose from inside Write before returning the error.
type closingConn struct {
	testConn
	write func([]byte) (int, error)
}

func (c *closingConn) Write(p []byte) (int, error) { return c.write(p) }
func (*closingConn) Close() error                  { return nil }

func TestRelaySendsBeforeCapture(t *testing.T) {
	for _, fail := range []string{"primary", "client"} {
		t.Run(fail, func(t *testing.T) {
			v, err := mirror.Connect("mongodb://"+startMockAdapter(t)+"/?directConnection=true", mirror.Config{
				Primary: "test", OplogDir: t.TempDir(), Capacity: 4, MaxBytes: 1 << 20,
				Timeout: time.Second, FlushInterval: time.Hour,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			router, _ := mirror.NewRouter(v)
			r := &Relay{legacyReplay: router}
			client, primary := &closingConn{}, &closingConn{}
			p := &pair{client: client, primary: primary, streams: r.legacyReplay.NewStreams(nil), cancel: func() {}}
			client.ctx, primary.ctx = p, p
			primary.write = func(data []byte) (int, error) {
				if st := v.Stats(); st.Sequence != 0 || st.Unflushed != 0 {
					t.Fatalf("captured before sending request: %+v", st)
				}
				if fail == "primary" {
					r.OnClose(primary, io.ErrClosedPipe)
					return 0, io.ErrClosedPipe
				}
				return len(data), nil
			}
			client.write = func([]byte) (int, error) {
				if st := v.Stats(); st.Sequence != 1 || st.Unflushed != 1 {
					t.Fatalf("captured before sending reply: %+v", st)
				}
				r.OnClose(client, io.ErrClosedPipe)
				return 0, io.ErrClosedPipe
			}
			req := relayMessage(t, 7, 0, bson.D{{Key: "insert", Value: "items"}, {Key: "$db", Value: "shop"}})
			if r.forward(p, req, true) != (fail == "client") {
				t.Fatal("wrong primary send result")
			}
			if fail == "client" && r.forward(p, relayMessage(t, 9, 7, bson.D{{Key: "ok", Value: 1}}), false) {
				t.Fatal("accepted failed client send")
			}
			st := v.Stats()
			if !p.closed || r.writes.Len() != 0 || st.Sequence != 1 ||
				fail == "primary" && (st.StopReason != "unconfirmed_primary_write" || st.Unflushed != 1) ||
				fail == "client" && (st.Gap || st.Unflushed != 2) {
				t.Fatalf("lost or misclassified a synchronous close: %+v", st)
			}
		})
	}
}

func listenTest(t *testing.T) *net.TCPListener {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln.(*net.TCPListener)
}

func relayMessage(t testing.TB, id, responseTo uint32, doc bson.D) []byte {
	t.Helper()
	raw, err := bson.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	p := make([]byte, 21)
	binary.LittleEndian.PutUint32(p, uint32(len(p)+len(raw)))
	binary.LittleEndian.PutUint32(p[4:], id)
	binary.LittleEndian.PutUint32(p[8:], responseTo)
	binary.LittleEndian.PutUint32(p[12:], uint32(protocol.OP_MSG))
	return append(p, raw...)
}

type benchConn struct{ testConn }

func (*benchConn) EventLoop() gnet.EventLoop { return nil }

// Exercise both directions of an established, idle pair. Control messages
// should not need a trip through the asynchronous log writer.
func BenchmarkRelayPing(b *testing.B) {
	router, _ := mirror.NewRouter(&mirror.Verifier{})
	r := &Relay{legacyReplay: router}
	client, primary := &benchConn{}, &benchConn{}
	p := &pair{client: client, primary: primary, streams: r.legacyReplay.NewStreams(nil)}
	client.ctx, primary.ctx = p, p
	request := ping(b, 11)
	reply := relayMessage(b, 21, 11, bson.D{{Key: "ok", Value: 1}})
	b.ReportAllocs()
	for b.Loop() {
		client.input, primary.input = request, reply
		if r.OnTraffic(client) != gnet.None || r.OnTraffic(primary) != gnet.None ||
			primary.output.Len() != len(request) || client.output.Len() != len(reply) {
			b.Fatal("incomplete round trip")
		}
		client.output.Reset()
		primary.output.Reset()
	}
}

func sendAndCheck(t *testing.T, from, to net.Conn, data []byte) {
	t.Helper()
	for _, part := range [][]byte{data[:11], data[11:]} {
		if n, err := from.Write(part); err != nil || n != len(part) {
			t.Fatalf("write %d: %v", n, err)
		}
	}
	got := make([]byte, len(data))
	if _, err := io.ReadFull(to, got); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("changed wire bytes or closed connection: %v", err)
	}
}

func waitStats(t *testing.T, v *mirror.Verifier, ready func(mirror.Stats) bool) mirror.Stats {
	t.Helper()
	for deadline := time.Now().Add(12 * time.Second); time.Now().Before(deadline); {
		got := v.Stats()
		if ready(got) {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("mirror did not reach expected state: %+v", v.Stats())
	return mirror.Stats{}
}

func TestRawRelay(t *testing.T) {
	for _, offline := range []bool{false, true} {
		name := "mock_target"
		if offline {
			name = "stalled_target"
		}
		t.Run(name, func(t *testing.T) {
			ln := listenTest(t)
			var target string
			if offline {
				target = listenTest(t).Addr().String()
			} else {
				target = startMockAdapter(t)
			}
			r := startRelay(t, ln.Addr().String(), target)
			client, err := net.DialTimeout("tcp4", r.addr, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			deadline := time.Now().Add(3 * time.Second)
			_ = client.SetDeadline(deadline)
			_ = ln.SetDeadline(deadline)
			src, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			_ = src.SetDeadline(deadline)
			// Pipeline auth, a mirrored operation, and another command. Reply
			// IDs differ from request IDs and acknowledgements arrive reversed.
			auth := relayMessage(t, 21, 0, bson.D{{Key: "saslStart", Value: 1}, {Key: "payload", Value: "never mirror"}})
			request := relayMessage(t, 22, 0, bson.D{{Key: "count", Value: "items"}, {Key: "$db", Value: "shop"}, {Key: "lsid", Value: bson.M{"id": "source"}}})
			response := relayMessage(t, 100, 22, bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 7}})
			sendAndCheck(t, client, src, bytes.Join([][]byte{auth, request, ping(t, 23)}, nil))
			sendAndCheck(t, src, client, bytes.Join([][]byte{relayMessage(t, 81, 23, bson.D{{Key: "ok", Value: 1}}), response}, nil))
			if !offline {
				waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Matched == 1 })
			}
			// Even an unsupported opcode or a stalled shadow must not alter the primary stream.
			unknown := ping(t, 24)
			binary.LittleEndian.PutUint32(unknown[12:], 2012)
			sendAndCheck(t, client, src, unknown)
			sendAndCheck(t, src, client, relayMessage(t, 101, 24, bson.D{{Key: "ok", Value: 0}, {Key: "code", Value: 42}}))
			if !offline {
				got := waitStats(t, r.Mirror, func(s mirror.Stats) bool { return s.Pending == 0 && s.Matched == 1 })
				if got.Rechecks != 0 || got.Failed != 0 {
					t.Fatalf("unexpected stats: %+v", got)
				}
			} else if r.Mirror.Stats().Pending != 1 {
				t.Fatal("expected a pending verification while the primary remained responsive")
			}
		})
	}
}
