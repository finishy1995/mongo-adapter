package network

import (
	"container/list"
	"context"
	"encoding/binary"
	"net"
	"os"
	"time"

	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/mirror"
	"finishy1995/mongo-adapter/protocol"

	"github.com/panjf2000/gnet/v2"
)

// Relay keeps each client's primary connection intact. Both sockets run on
// the same event loop, so forwarding needs neither locks nor a driver pool.
type Relay struct {
	gnet.BuiltinEventEngine
	Primary    string
	ReplicaSet *ReplicaSet
	Expose     string
	Mirror     *mirror.Verifier
	Hook       protocol.Hook
	writes     list.List // one ingress loop owns write admission across all sockets
}

type pair struct {
	client, primary gnet.Conn
	stream          *mirror.Stream
	cancel          context.CancelFunc
	term            context.Context
	stopRetire      func() bool
	hellos          map[uint32]struct{}
	closed          bool
	up, down        direction
	active          *delivery
}

type upstreamSocket struct {
	p    *pair
	term context.Context
}

func (r *Relay) ListenAndServe(address string) error {
	return r.ListenAndServeContext(context.Background(), address, nil)
}

func (r *Relay) ListenAndServeContext(ctx context.Context, address string, ready func()) error {
	log.Infof("Starting raw primary relay on %s with asynchronous verification", address)
	return run(ctx, address, r, ready, gnet.WithNumEventLoop(1))
}

func (r *Relay) OnBoot(eng gnet.Engine) gnet.Action {
	if r.ReplicaSet == nil || r.Expose != "" {
		return gnet.None
	}
	// With a dynamic port, gnet's LocalAddr can still report port zero.
	fd, err := eng.Dup()
	if err != nil {
		return gnet.Shutdown
	}
	f := os.NewFile(uintptr(fd), "relay")
	defer f.Close()
	ln, err := net.FileListener(f)
	if err != nil {
		return gnet.Shutdown
	}
	defer ln.Close()
	host, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		return gnet.Shutdown
	}
	if net.ParseIP(host).IsUnspecified() {
		host = "127.0.0.1"
	}
	r.Expose = net.JoinHostPort(host, port)
	return gnet.None
}

func (r *Relay) OnOpen(c gnet.Conn) ([]byte, gnet.Action) {
	if upstream, ok := c.Context().(upstreamSocket); ok {
		p := upstream.p
		c.SetContext(p)
		if p.closed {
			return nil, gnet.Close
		}
		p.primary = c
		if upstream.term != nil {
			p.term = upstream.term
			p.stopRetire = context.AfterFunc(p.term, func() { _ = c.Close() })
		}
		if !r.flush(p, &p.up) {
			return nil, gnet.Close
		}
		return nil, gnet.None
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	p := &pair{client: c, stream: r.Mirror.NewStream(r.Hook), cancel: cancel}
	c.SetContext(p)
	loop := c.EventLoop()
	go func() {
		defer cancel()
		var term context.Context
		var upstream net.Conn
		var err error
		if rs := r.ReplicaSet; rs != nil {
			var addr string
			addr, term, err = rs.selectPrimary(ctx)
			if err == nil {
				upstream, err = rs.dialer.DialContext(ctx, "tcp", addr)
			}
		} else {
			upstream, err = (&net.Dialer{}).DialContext(ctx, "tcp", r.Primary)
		}
		if err == nil {
			var result <-chan gnet.RegisteredResult
			result, err = loop.Enroll(gnet.NewContext(ctx, upstreamSocket{p, term}), upstream)
			if err != nil {
				_ = upstream.Close()
			} else {
				// Enroll owns the socket once it has accepted it.
				err = (<-result).Err
			}
		}
		if err != nil {
			_ = c.Close()
		}
	}()
	return nil, gnet.None
}

func (r *Relay) OnClose(c gnet.Conn, _ error) gnet.Action {
	p, ok := c.Context().(*pair)
	if !ok || p.closed {
		return gnet.None
	}
	p.closed = true
	p.cancel()
	if p.stopRetire != nil {
		p.stopRetire()
	}
	p.stream.Close()
	for _, d := range p.up.queue {
		if d.write != nil {
			r.writes.Remove(d.write)
		}
	}
	if p.active != nil {
		r.writes.Remove(p.active.write)
	}
	p.up = direction{}
	p.down = direction{}
	r.advance()
	if c == p.primary {
		_ = p.client.Close()
	} else if p.primary != nil {
		_ = p.primary.Close()
	}
	return gnet.None
}

// Each direction preserves the original socket byte order around asynchronous
// commits, including control messages interleaved with mirrored requests.
type direction struct {
	queue []*delivery
	bytes int
}

type delivery struct {
	data  []byte
	ready bool
	write *list.Element
	id    uint32
}

func (r *Relay) advance() {
	if front := r.writes.Front(); front != nil {
		p := front.Value.(*pair)
		if p.active == nil && !r.flush(p, &p.up) {
			_ = p.client.Close()
		}
	}
}

func (r *Relay) flush(p *pair, dir *direction) bool {
	peer := p.primary
	if dir == &p.down {
		peer = p.client
	} else if p.term != nil && p.term.Err() != nil {
		return false
	}
	for !p.closed && peer != nil && len(dir.queue) > 0 {
		d := dir.queue[0]
		if !d.ready || d.write != nil && r.writes.Front() != d.write {
			break
		}
		if n, err := peer.Write(d.data); err != nil || n != len(d.data) {
			return false
		}
		dir.bytes -= len(d.data)
		dir.queue[0] = nil
		dir.queue = dir.queue[1:]
		d.data = nil
		if d.write != nil {
			p.active = d
		}
	}
	return true
}

func (r *Relay) OnTraffic(c gnet.Conn) gnet.Action {
	p := c.Context().(*pair)
	if p.closed {
		return gnet.Close
	}
	fromClient := c == p.client
	for {
		frame, err := peekFrame(c)
		if err != nil {
			return gnet.Close
		}
		if frame == nil {
			return gnet.None
		}
		if !r.forward(c, p, frame, fromClient) || !discardFrame(c, len(frame)) {
			return gnet.Close
		}
	}
}

func (r *Relay) forward(c gnet.Conn, p *pair, frame []byte, fromClient bool) bool {
	dir, peer := &p.down, p.client
	id := binary.LittleEndian.Uint32(frame[8:])
	var name string
	if fromClient {
		if p.term != nil && p.term.Err() != nil {
			return false
		}
		dir, peer = &p.up, p.primary
		id = binary.LittleEndian.Uint32(frame[4:])
		name, _ = protocol.CommandName(frame)
	}
	if r.ReplicaSet != nil {
		frame = r.discovery(p, frame, id, fromClient, name)
		if frame == nil {
			return false
		}
	}
	ack := !fromClient && p.active != nil && p.active.id == id
	// Write synchronously while the input is still valid. Never bypass
	// earlier frames waiting for a dial, an acknowledgement or a commit.
	if !ack && peer != nil && len(dir.queue) == 0 && p.stream.CanForward(id, fromClient, name) {
		n, err := peer.Write(frame)
		return err == nil && n == len(frame)
	}
	if dir.bytes+len(frame) > 2*protocol.MaxMessageSize {
		return false
	}
	d := &delivery{}
	dir.queue = append(dir.queue, d)
	dir.bytes += len(frame)
	loop := c.EventLoop()
	after := func() {
		_ = loop.Execute(context.Background(), gnet.RunnableFunc(func(context.Context) error {
			if !p.closed {
				d.ready = true
				if !r.flush(p, dir) {
					_ = p.client.Close()
				}
			}
			return nil
		}))
	}
	if fromClient {
		if read, known := protocol.MirrorRead(name); known && !read {
			// Wait for the preceding primary acknowledgement, never for
			// target I/O. All writes use the same ingress order as the WAL.
			d.write = r.writes.PushBack(p)
			d.id = id
		}
	}
	var wait bool
	d.data, wait = p.stream.Capture(frame, fromClient, name, after)
	d.ready = !wait
	if ack {
		r.writes.Remove(p.active.write)
		p.active = nil
		r.advance()
	}
	return r.flush(p, dir)
}

// Track discovery by socket and request ID, including streamed OP_MSG replies.
// Never retain a handshake body, which may include speculative authentication.
func (r *Relay) discovery(p *pair, frame []byte, id uint32, request bool, name string) []byte {
	_, tracked := p.hellos[id]
	if request {
		if tracked {
			return nil
		}
		if !protocol.IsHandshake(name) {
			return frame
		}
		if p.hellos == nil {
			p.hellos = make(map[uint32]struct{})
		}
		if len(p.hellos) >= 64 {
			return nil
		}
		p.hellos[id] = struct{}{}
		return frame
	}
	if !tracked {
		return frame
	}
	delete(p.hellos, id)
	out, more := protocol.ReplicaHello(frame, r.ReplicaSet.name, r.Expose)
	if more {
		next := binary.LittleEndian.Uint32(frame[4:])
		if _, duplicate := p.hellos[next]; duplicate {
			return nil
		}
		p.hellos[next] = struct{}{}
	}
	return out
}
