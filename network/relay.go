package network

import (
	"container/list"
	"context"
	"encoding/binary"
	"net"
	"os"
	"sync"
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
	Primary      string
	ReplicaSet   *ReplicaSet
	Expose       string
	legacyReplay *mirror.Router // Historical replay tests only. Live multi-target traffic uses Routes.
	Hook         protocol.Hook
	IdleWake     time.Duration
	writes       list.List // empty unless the historical test router is installed
	waker        idleLoop
	readers      sync.WaitGroup
}

type pair struct {
	client, primary gnet.Conn
	streams         mirror.Streams
	cancel          context.CancelFunc
	term            context.Context
	stopRetire      func() bool
	hellos          map[uint32]struct{}
	closed          bool
	sending         bool
	up              direction
	active          *delivery
	// Split mode serializes commands only within this socket so a target
	// result cannot overtake an earlier legacy response or vice versa.
	waiting    bool
	waitID     uint32
	cancelRead context.CancelFunc
	mergeKills []byte
}

type upstreamSocket struct {
	p    *pair
	term context.Context
}

func (r *Relay) ListenAndServe(address string) error {
	return r.ListenAndServeContext(context.Background(), address, nil)
}

func (r *Relay) ListenAndServeContext(ctx context.Context, address string, ready func()) error {
	log.Infof("Starting raw primary relay on %s", address)
	err := run(ctx, address, r, ready, gnet.WithNumEventLoop(1))
	r.readers.Wait()
	return err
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
		if !r.flush(p) {
			return nil, gnet.Close
		}
		if r.legacyReplay.SplitReads() {
			p.resume()
		}
		return nil, gnet.None
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	p := &pair{client: c, streams: r.legacyReplay.NewStreams(r.Hook), cancel: cancel}
	c.SetContext(p)
	loop := c.EventLoop()
	r.waker.open(loop, r.IdleWake)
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
	r.waker.close()
	p.cancel()
	if p.cancelRead != nil {
		p.cancelRead()
	}
	if p.stopRetire != nil {
		p.stopRetire()
	}
	if !p.sending {
		p.streams.Close()
	}
	for _, d := range p.up.queue {
		if d.write != nil {
			r.writes.Remove(d.write)
		}
	}
	if p.active != nil {
		r.writes.Remove(p.active.write)
	}
	p.up = direction{}
	r.advance()
	if c == p.primary {
		_ = p.client.Close()
	} else if p.primary != nil {
		_ = p.primary.Close()
	}
	return gnet.None
}

// Only dialing and the preceding primary write can hold client frames.
// Journal commits never gate either socket.
type direction struct {
	queue []*delivery
	bytes int
}

type delivery struct {
	data  []byte
	write *list.Element
	id    uint32
}

func (r *Relay) advance() {
	if front := r.writes.Front(); front != nil {
		p := front.Value.(*pair)
		if p.active == nil && !r.flush(p) {
			_ = p.client.Close()
		}
	}
}

func (r *Relay) flush(p *pair) bool {
	dir, peer := &p.up, p.primary
	if p.term != nil && p.term.Err() != nil {
		return false
	}
	for !p.closed && peer != nil && len(dir.queue) > 0 {
		d := dir.queue[0]
		if d.write != nil && r.writes.Front() != d.write {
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
	if r.IdleWake > 0 {
		r.waker.traffic.Store(true)
	}
	p := c.Context().(*pair)
	if p.closed {
		return gnet.Close
	}
	fromClient := c == p.client
	for {
		if fromClient && r.legacyReplay.SplitReads() && (p.primary == nil || p.waiting) {
			if c.InboundBuffered() > 2*protocol.MaxMessageSize {
				return gnet.Close
			}
			return gnet.None
		}
		frame, err := peekFrame(c)
		if err != nil {
			return gnet.Close
		}
		if frame == nil {
			return gnet.None
		}
		if !r.forward(p, frame, fromClient) || !discardFrame(c, len(frame)) {
			return gnet.Close
		}
	}
}

// Write directly from gnet's input before doing any mirror copy, queue
// work or reply observation. Both sockets share one event loop, so no next
// frame can arrive here until capture finishes. On write failure gnet may
// call OnClose synchronously. Finish recording this frame before closing
// the stream so a known primary reply isn't mistaken for an unknown write.
func (p *pair) send(peer gnet.Conn, frame []byte, id uint32, request bool, name string) bool {
	p.sending = true
	n, err := peer.Write(frame)
	p.sending = false
	p.streams.Forwarded(frame, id, request, name)
	if p.closed {
		p.streams.Close()
		return false
	}
	return err == nil && n == len(frame)
}

func (r *Relay) forward(p *pair, frame []byte, fromClient bool) bool {
	id := binary.LittleEndian.Uint32(frame[8:])
	var name string
	if fromClient {
		if p.term != nil && p.term.Err() != nil {
			return false
		}
		id = binary.LittleEndian.Uint32(frame[4:])
		name, _ = protocol.CommandName(frame)
	}
	if r.ReplicaSet != nil || protocol.IsHandshake(name) || len(p.hellos) > 0 {
		frame = r.discovery(p, frame, id, fromClient, name)
		if frame == nil {
			return false
		}
	}
	if !fromClient {
		if p.waiting && p.cancelRead == nil && p.waitID == id {
			if p.mergeKills != nil {
				frame = protocol.MergeKills(frame, p.mergeKills)
				p.mergeKills = nil
				if frame == nil {
					return false
				}
			}
			p.waiting = false
			p.resume()
		}
		ok := p.send(p.client, frame, id, false, "")
		if !p.closed && p.active != nil && p.active.id == id {
			r.writes.Remove(p.active.write)
			p.active = nil
			r.advance()
		}
		return ok
	}

	if r.legacyReplay.SplitReads() {
		if cmd, target := r.legacyReplay.RouteRead(frame, name); target {
			r.startRead(p, cmd)
			return true
		}
		if !protocol.NoReply(frame) && int32(binary.LittleEndian.Uint32(frame[12:])) != protocol.OP_KILL_CURSORS {
			p.waitID, p.waiting = id, true
		}
	}
	read, known := protocol.MirrorRead(name)
	write := r.legacyReplay != nil && known && !read
	queued := p.primary == nil || len(p.up.queue) != 0 || write && r.writes.Len() != 0
	if queued && p.up.bytes+len(frame) > 2*protocol.MaxMessageSize {
		return false
	}
	if queued {
		// Reserve this operation's place now. Share its owned copy until
		// dialing or the preceding primary write has finished.
		wire := p.streams.Queue(frame, id, name)
		d := &delivery{id: id, data: wire}
		if write {
			d.write = r.writes.PushBack(p)
		}
		p.up.queue = append(p.up.queue, d)
		p.up.bytes += len(frame)
		return true
	}
	if !p.send(p.primary, frame, id, true, name) {
		return false
	}
	if write {
		p.active = &delivery{id: id, write: r.writes.PushBack(p)}
	}
	return true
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
	if r.legacyReplay != nil {
		r.legacyReplay.ObserveHello(frame)
	}
	if r.ReplicaSet == nil {
		return frame
	}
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

func (p *pair) resume() {
	if !p.closed && p.client.InboundBuffered() > 0 {
		_ = p.client.Wake(nil)
	}
}

func (r *Relay) startRead(p *pair, cmd mirror.Read) {
	ctx, cancel := context.WithCancel(context.Background())
	p.waiting, p.cancelRead = true, cancel
	loop := p.client.EventLoop()
	start := time.Now()
	r.readers.Go(func() {
		reply := r.legacyReplay.Read(ctx, cmd)
		if ctx.Err() != nil {
			return
		}
		err := loop.Execute(ctx, gnet.RunnableFunc(func(context.Context) error {
			if p.closed {
				return nil
			}
			cancel()
			p.cancelRead = nil
			if p.term != nil && p.term.Err() != nil {
				_ = p.client.Close()
				return nil
			}
			if cmd.LegacyKill != nil {
				p.waitID = uint32(cmd.ID)
				p.mergeKills = reply
				name := cmd.Name
				if cmd.Op == protocol.OP_KILL_CURSORS {
					name = ""
				}
				if !p.send(p.primary, cmd.LegacyKill, p.waitID, true, name) {
					_ = p.client.Close()
					return nil
				}
				if cmd.Op != protocol.OP_KILL_CURSORS {
					return nil
				}
			} else if cmd.Op != protocol.OP_KILL_CURSORS {
				if len(reply) == 0 {
					_ = p.client.Close()
					return nil
				}
				if n, err := p.client.Write(reply); err != nil || n != len(reply) {
					_ = p.client.Close()
					return nil
				}
				if r.Hook != nil {
					protocol.ObserveReply(r.Hook, cmd.Name, time.Since(start), reply)
				}
			}
			p.waiting = false
			p.resume()
			return nil
		}))
		if err != nil {
			_ = p.client.Close()
		}
	})
}
