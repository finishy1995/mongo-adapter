package network

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"finishy1995/mongo-adapter/protocol"

	"github.com/panjf2000/gnet/v2"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestServerContextShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- ListenAndServeContext(ctx, "127.0.0.1:0", protocol.NewServer(), func() { close(ready) })
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("server exited before readiness: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("server never became ready")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not stop")
	}
}

// Match gnet's non-consuming Peek and separate inbound and outbound buffers.
type testConn struct {
	gnet.Conn
	ctx                 any
	input               []byte
	output              bytes.Buffer
	peekErr, discardErr error
	loop                *testLoop
	closed              bool
}

type testLoop struct {
	gnet.EventLoop
	tasks chan func()
}

func (l *testLoop) Execute(ctx context.Context, task gnet.Runnable) error {
	l.tasks <- func() { _ = task.Run(ctx) }
	return nil
}

func (c *testConn) EventLoop() gnet.EventLoop {
	if c.loop == nil {
		c.loop = &testLoop{tasks: make(chan func(), 1)}
	}
	return c.loop
}

func (c *testConn) InboundBuffered() int  { return len(c.input) }
func (c *testConn) Dup() (int, error)     { return -1, errors.New("no socket") }
func (c *testConn) OutboundBuffered() int { return 0 }
func (c *testConn) Close() error          { c.closed = true; return nil }

// Simulate successive event-loop turns until the worker needs more input.
func driveTraffic(t *testing.T, s *Server, c gnet.Conn) gnet.Action {
	t.Helper()
	if c.Context() == nil {
		s.OnOpen(c)
		t.Cleanup(func() { s.OnClose(c, nil) })
	}
	if a := s.OnTraffic(c); a != gnet.None {
		return a
	}
	d := c.Context().(*translation)
	for d.status.Load() != idle {
		select {
		case complete := <-c.EventLoop().(*testLoop).tasks:
			complete()
		case <-time.After(2 * time.Second):
			t.Fatal("no worker completion")
		}
		if tc, ok := c.(*testConn); ok && tc.closed {
			return gnet.Close
		}
	}
	return gnet.None
}

func (c *testConn) Context() any       { return c.ctx }
func (c *testConn) SetContext(ctx any) { c.ctx = ctx }

func (c *testConn) Peek(n int) ([]byte, error) {
	if c.peekErr != nil {
		return nil, c.peekErr
	}
	if n > len(c.input) {
		return nil, io.ErrShortBuffer
	}
	return c.input[:n], nil
}

func (c *testConn) Discard(n int) (int, error) {
	if c.discardErr != nil {
		return 0, c.discardErr
	}
	c.input = c.input[n:]
	return n, nil
}

func (c *testConn) Write(p []byte) (int, error) { return c.output.Write(p) }
func (c *testConn) RemoteAddr() net.Addr        { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

func ping(t testing.TB, id uint32) []byte {
	t.Helper()
	doc, err := bson.Marshal(bson.D{{Key: "ping", Value: 1}})
	if err != nil {
		t.Fatal(err)
	}
	packet := make([]byte, 21, 21+len(doc))
	binary.LittleEndian.PutUint32(packet, uint32(21+len(doc)))
	binary.LittleEndian.PutUint32(packet[4:], id)
	binary.LittleEndian.PutUint32(packet[12:], uint32(protocol.OP_MSG))
	return append(packet, doc...)
}

func TestTrafficFragmentation(t *testing.T) {
	s := &Server{protocolServer: protocol.NewServer()}
	t.Cleanup(s.workers.Wait)
	packet := ping(t, 77)
	for split := 0; split < len(packet); split++ {
		c := &testConn{input: packet[:split]}
		if driveTraffic(t, s, c) != gnet.None || c.output.Len() != 0 || !bytes.Equal(c.input, packet[:split]) {
			t.Fatalf("acted on partial frame at byte %d", split)
		}
		c.input = packet
		if driveTraffic(t, s, c) != gnet.None || len(c.input) != 0 || c.output.Len() < 21 {
			t.Fatalf("failed to complete frame at byte %d", split)
		}
	}
}

func TestTrafficPipelining(t *testing.T) {
	s := &Server{protocolServer: protocol.NewServer()}
	t.Cleanup(s.workers.Wait)
	last := ping(t, 3)
	c := &testConn{input: bytes.Join([][]byte{ping(t, 1), ping(t, 2), last[:18]}, nil)}
	if driveTraffic(t, s, c) != gnet.None || !bytes.Equal(c.input, last[:18]) {
		t.Fatal("did not preserve incomplete third frame")
	}
	c.input = append(c.input, last[18:]...)
	if driveTraffic(t, s, c) != gnet.None || len(c.input) != 0 {
		t.Fatal("did not complete third frame")
	}
	for id := uint32(1); id <= 3; id++ {
		reply := c.output.Bytes()
		if len(reply) < 21 || binary.LittleEndian.Uint32(reply[8:]) != id {
			t.Fatalf("missing or out-of-order response %d", id)
		}
		n := int(binary.LittleEndian.Uint32(reply))
		if n < 21 || len(c.output.Next(n)) != n {
			t.Fatalf("invalid reply length %d", n)
		}
	}
	if c.output.Len() != 0 {
		t.Fatal("unexpected extra reply")
	}
}

type slowConn struct {
	testConn
	wakes chan struct{}
}

func (c *slowConn) OutboundBuffered() int { return c.output.Len() }
func (c *slowConn) Wake(gnet.AsyncCallback) error {
	c.wakes <- struct{}{}
	return nil
}

func TestExhaustWaitsForSlowReader(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock).ShareClient(true))
	previous := protocol.RegisterMongoDB(mt.Client)
	t.Cleanup(func() { protocol.RegisterMongoDB(previous) })
	mt.AddMockResponses(
		mtest.CreateCursorResponse(99, "db.items", mtest.FirstBatch, bson.D{{Key: "_id", Value: 1}}),
		mtest.CreateCursorResponse(0, "db.items", mtest.NextBatch, bson.D{{Key: "_id", Value: 2}}),
		mtest.CreateSuccessResponse(),
	)
	s := &Server{protocolServer: protocol.NewServer()}
	t.Cleanup(s.workers.Wait)
	packet := make([]byte, 16)
	packet = binary.LittleEndian.AppendUint32(packet, 64) // exhaust
	packet = append(packet, "db.items\x00"...)
	packet = append(packet, make([]byte, 8)...) // skip, numberToReturn
	packet = append(packet, 5, 0, 0, 0, 0)      // empty filter
	binary.LittleEndian.PutUint32(packet, uint32(len(packet)))
	binary.LittleEndian.PutUint32(packet[4:], 11)
	binary.LittleEndian.PutUint32(packet[12:], uint32(protocol.OP_QUERY))
	c := &slowConn{wakes: make(chan struct{}, 2)}
	c.input = append(packet, ping(t, 12)...)
	for range 2 {
		if driveTraffic(t, s, c) != gnet.None || !c.Context().(*translation).more || len(mt.GetAllStartedEvents()) != 1 {
			t.Fatal("fetched more documents or processed the ping before the first reply drained")
		}
		select {
		case <-c.wakes:
		case <-time.After(time.Second):
			t.Fatal("no wake scheduled for exhaust cursor")
		}
	}
	c.output.Reset()
	if driveTraffic(t, s, c) != gnet.None || c.Context().(*translation).more || len(c.input) != 0 {
		t.Fatal("failed to finish exhaust and resume pipelined traffic")
	}
	for _, id := range []uint32{11, 12} {
		out := c.output.Bytes()
		if len(out) < 16 || binary.LittleEndian.Uint32(out[8:]) != id {
			t.Fatalf("missing or out-of-order reply for %d", id)
		}
		c.output.Next(int(binary.LittleEndian.Uint32(out)))
	}
}

func TestTrafficRejectsInvalidFrames(t *testing.T) {
	s := &Server{protocolServer: protocol.NewServer()}
	t.Cleanup(s.workers.Wait)
	for _, n := range []uint32{0, 15, 16, protocol.MaxMessageSize + 1, 0xffffffff} {
		header := make([]byte, 16)
		binary.LittleEndian.PutUint32(header, n)
		c := &testConn{input: header}
		if driveTraffic(t, s, c) != gnet.Close || c.output.Len() != 0 {
			t.Errorf("did not close on invalid length or opcode %d", n)
		}
	}
	for _, c := range []*testConn{
		{peekErr: io.ErrClosedPipe},
		{input: ping(t, 1), discardErr: io.ErrClosedPipe},
	} {
		if driveTraffic(t, s, c) != gnet.Close {
			t.Error("kept broken stream open")
		}
	}
}

func TestConnectionCallbacks(t *testing.T) {
	s := &Server{}
	t.Cleanup(s.workers.Wait)
	c := &testConn{}
	if out, action := s.OnOpen(c); action != gnet.None || len(out) != 0 {
		t.Error("unexpected greeting")
	}
	for _, err := range []error{nil, io.EOF, errors.New("connection reset")} {
		if s.OnClose(c, err) != gnet.None {
			t.Errorf("unexpected action for %v", err)
		}
	}
	if d, action := s.OnTick(); d != 0 || action != gnet.None {
		t.Error("unexpected timer")
	}
}

func TestMustStartRejectsMissingAddress(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("server accepted an empty listen address")
		}
	}()
	NewServerAndMustStart("", protocol.NewServer())
}

func TestTranslationHooksRunOnCompletion(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock).ShareClient(true))
	previous := protocol.RegisterMongoDB(mt.Client)
	t.Cleanup(func() { protocol.RegisterMongoDB(previous) })
	mt.AddMockResponses(mtest.CreateSuccessResponse())
	var events []protocol.RequestEvent
	s := &Server{protocolServer: protocol.NewServer(func(e protocol.RequestEvent) { events = append(events, e) })}
	c := &testConn{input: ping(t, 13)}
	s.OnOpen(c)
	t.Cleanup(func() { s.OnClose(c, nil); s.workers.Wait() })
	if s.OnTraffic(c) != gnet.None {
		t.Fatal("dispatch failed")
	}
	select {
	case complete := <-c.loop.tasks:
		if len(events) != 0 || c.output.Len() != 0 {
			t.Fatal("worker touched hook or gnet output")
		}
		complete()
		if len(events) != 1 || !events[0].Success || events[0].Command != "ping" || c.output.Len() == 0 {
			t.Fatalf("missing completion: %v", events)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not return to the socket loop")
	}
}
