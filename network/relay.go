package network

import (
	"bytes"
	"container/list"
	"context"
	"encoding/binary"
	"net"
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
	Primary string
	Mirror  *mirror.Verifier
	Hook    protocol.Hook
	writes  list.List // one ingress loop owns write admission across all sockets
}

type pair struct {
	client, primary gnet.Conn
	stream          *mirror.Stream
	cancel          context.CancelFunc
	closed          bool
	up, down        direction
	active          *delivery
}

func (r *Relay) ListenAndServe(address string) error {
	return r.ListenAndServeContext(context.Background(), address, nil)
}

func (r *Relay) ListenAndServeContext(ctx context.Context, address string, ready func()) error {
	log.Infof("Starting raw primary relay on %s with asynchronous verification", address)
	return run(ctx, address, r, ready, gnet.WithNumEventLoop(1))
}

func (r *Relay) OnOpen(c gnet.Conn) ([]byte, gnet.Action) {
	if p, ok := c.Context().(*pair); ok {
		if p.closed {
			return nil, gnet.Close
		}
		p.primary = c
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
		upstream, err := (&net.Dialer{}).DialContext(ctx, "tcp", r.Primary)
		if err == nil {
			var result <-chan gnet.RegisteredResult
			result, err = loop.Enroll(gnet.NewContext(ctx, p), upstream)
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
	dir := &p.down
	if fromClient {
		dir = &p.up
	}
	for {
		frame, err := peekFrame(c)
		if err != nil {
			return gnet.Close
		}
		if frame == nil {
			return gnet.None
		}
		if dir.bytes+len(frame) > 2*protocol.MaxMessageSize {
			return gnet.Close
		}
		d := &delivery{data: bytes.Clone(frame)}
		dir.queue = append(dir.queue, d)
		dir.bytes += len(frame)
		loop := c.EventLoop()
		after := func() {
			_ = loop.Execute(context.Background(), gnet.RunnableFunc(func(context.Context) error {
				if p.closed {
					return nil
				}
				d.ready = true
				if !r.flush(p, dir) {
					_ = p.client.Close()
				}
				return nil
			}))
		}
		if fromClient {
			name, _ := protocol.CommandName(frame)
			if read, known := protocol.MirrorRead(name); known && !read {
				// Wait for the preceding primary acknowledgement, never for
				// target I/O. All writes use the same ingress order as the WAL.
				d.write = r.writes.PushBack(p)
				d.id = binary.LittleEndian.Uint32(frame[4:])
			}
			d.ready = !p.stream.Request(d.data, after)
		} else {
			d.ready = !p.stream.Response(d.data, after)
			if p.active != nil && p.active.id == binary.LittleEndian.Uint32(frame[8:]) {
				r.writes.Remove(p.active.write)
				p.active = nil
				r.advance()
			}
		}
		if !discardFrame(c, len(frame)) || !r.flush(p, dir) {
			return gnet.Close
		}
	}
}
