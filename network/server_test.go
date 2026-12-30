package network

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"

	"finishy1995/mongo-adapter/protocol"

	"github.com/panjf2000/gnet/v2"
	"go.mongodb.org/mongo-driver/bson"
)

// Match gnet's non-consuming Peek and separate inbound and outbound buffers.
type testConn struct {
	gnet.Conn
	input               []byte
	output              bytes.Buffer
	peekErr, discardErr error
}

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

func ping(t *testing.T, id uint32) []byte {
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
	packet := ping(t, 77)
	for split := 0; split < len(packet); split++ {
		c := &testConn{input: packet[:split]}
		if s.OnTraffic(c) != gnet.None || c.output.Len() != 0 || !bytes.Equal(c.input, packet[:split]) {
			t.Fatalf("acted on partial frame at byte %d", split)
		}
		c.input = packet
		if s.OnTraffic(c) != gnet.None || len(c.input) != 0 || c.output.Len() < 21 {
			t.Fatalf("failed to complete frame at byte %d", split)
		}
	}
}

func TestTrafficPipelining(t *testing.T) {
	s := &Server{protocolServer: protocol.NewServer()}
	last := ping(t, 3)
	c := &testConn{input: bytes.Join([][]byte{ping(t, 1), ping(t, 2), last[:18]}, nil)}
	if s.OnTraffic(c) != gnet.None || !bytes.Equal(c.input, last[:18]) {
		t.Fatal("did not preserve incomplete third frame")
	}
	c.input = append(c.input, last[18:]...)
	if s.OnTraffic(c) != gnet.None || len(c.input) != 0 {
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

func TestTrafficRejectsInvalidFrames(t *testing.T) {
	s := &Server{protocolServer: protocol.NewServer()}
	for _, n := range []uint32{0, 15, 16, protocol.MaxMessageSize + 1, 0xffffffff} {
		header := make([]byte, 16)
		binary.LittleEndian.PutUint32(header, n)
		c := &testConn{input: header}
		if s.OnTraffic(c) != gnet.Close || c.output.Len() != 0 {
			t.Errorf("did not close on invalid length or opcode %d", n)
		}
	}
	for _, c := range []*testConn{
		{peekErr: io.ErrClosedPipe},
		{input: ping(t, 1), discardErr: io.ErrClosedPipe},
	} {
		if s.OnTraffic(c) != gnet.Close {
			t.Error("kept broken stream open")
		}
	}
}

func TestConnectionCallbacks(t *testing.T) {
	s := &Server{}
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
