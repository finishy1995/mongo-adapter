package network

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/mirror"
	"finishy1995/mongo-adapter/protocol"

	"github.com/panjf2000/gnet/v2"
	"github.com/panjf2000/gnet/v2/pkg/logging"
)

type Server struct {
	eng            gnet.Engine
	address        string
	protocolServer *protocol.Server
	Mirrors        *mirror.Router
	writeMu        sync.Mutex
	workers        sync.WaitGroup
	lifetime       context.Context
	shutdown       context.CancelFunc
	IdleWake       time.Duration
	waker          idleLoop
}

func NewServerAndMustStart(address string, server *protocol.Server) {
	if err := ListenAndServe(address, server); err != nil {
		panic(err)
	}
}

func ListenAndServe(address string, server *protocol.Server) error {
	return ListenAndServeContext(context.Background(), address, server, nil)
}

func ListenAndServeContext(ctx context.Context, address string, server *protocol.Server, ready func()) error {
	return new(Server).Serve(ctx, address, server, ready)
}

func (s *Server) Serve(ctx context.Context, address string, server *protocol.Server, ready func()) error {
	s.address, s.protocolServer = address, server
	err := run(ctx, address, s, ready, gnet.WithNumEventLoop(1))
	// gnet has closed every socket. Complete cancellation and cursor cleanup
	// before the caller disconnects the shared MongoDB driver.
	s.workers.Wait()
	return err
}

type lifecycle struct {
	gnet.EventHandler
	ctx   context.Context
	ready func()
	stop  func() bool
}

func (l *lifecycle) OnBoot(engine gnet.Engine) gnet.Action {
	if action := l.EventHandler.OnBoot(engine); action != gnet.None {
		return action
	}
	l.stop = context.AfterFunc(l.ctx, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = engine.Stop(ctx)
	})
	if l.ready != nil {
		l.ready()
	}
	return gnet.None
}

func run(ctx context.Context, address string, handler gnet.EventHandler, ready func(), opts ...gnet.Option) error {
	l := &lifecycle{EventHandler: handler, ctx: ctx, ready: ready}
	defer func() {
		if l.stop != nil {
			l.stop()
		}
	}()
	return gnet.Run(l, "tcp://"+address, append(opts, gnet.WithLogLevel(logging.ErrorLevel))...)
}

func (s *Server) OnBoot(eng gnet.Engine) (action gnet.Action) {
	s.eng = eng
	s.lifetime, s.shutdown = context.WithCancel(context.Background())
	log.Infof("MongoDB adapter is listening on %s with gnet", s.address)
	return
}

func (s *Server) OnShutdown(eng gnet.Engine) {
	s.shutdown()
	log.Infof("MongoDB adapter is shutting down on %s with gnet", s.address)
}

func (s *Server) OnOpen(c gnet.Conn) (out []byte, action gnet.Action) {
	ctx, cancel := context.WithCancel(context.Background())
	d := &translation{conn: c, loop: c.EventLoop(), ctx: ctx, cancel: cancel, jobs: make(chan []byte, 1)}
	// On Unix a duplicate of the non-blocking client socket lets the worker
	// deliver replies through Go's poller without another event-loop hop.
	// Each connection uses exactly one writer for its entire lifetime.
	if runtime.GOOS != "windows" {
		if fd, err := c.Dup(); err == nil {
			d.writer = os.NewFile(uintptr(fd), "mongo-client")
		}
	}
	c.SetContext(d)
	s.waker.open(d.loop, s.IdleWake)
	s.workers.Go(func() { d.serve(s) })
	log.Infof("New client connection established, addr: %s", c.RemoteAddr())
	return
}

func (s *Server) OnClose(c gnet.Conn, err error) (action gnet.Action) {
	if d, ok := c.Context().(*translation); ok && d.ctx.Err() == nil {
		s.waker.close()
		d.cancel()
		close(d.jobs)
		if d.writer != nil {
			_ = d.writer.Close()
		}
		if d.resume != nil {
			d.resume.Stop()
		}
	}
	if err != nil && !errors.Is(err, io.EOF) {
		log.Errorf("Client disconnected with error: %v, addr: %s", err, c.RemoteAddr())
		return
	}
	log.Infof("Client disconnected, addr: %s", c.RemoteAddr())
	return
}

const (
	idle uint32 = iota
	running
	resumeLoop
)

// One worker per client, with one in-flight command. The socket loop owns
// framing and hooks. It never waits for a database operation.
type translation struct {
	conn   gnet.Conn
	writer *os.File
	loop   gnet.EventLoop
	ctx    context.Context
	cancel context.CancelFunc
	jobs   chan []byte

	// Event-loop state. gnet keeps partial and pipelined input until it is
	// this connection's turn again. Only the active frame is copied.
	status  atomic.Uint32
	more    bool
	resume  *time.Timer
	scratch []byte

	// Published by the worker via Execute, consumed before the next job.
	response protocol.Response
}

func (d *translation) serve(s *Server) {
	streams := s.Mirrors.NewStreams(nil)
	defer streams.Close()
	var session protocol.Session
	defer session.Close()
	for frame := range d.jobs {
		ctx := d.ctx
		// A client can legitimately disconnect immediately after sending
		// a write with no reply. Finish admitted writes until server shutdown.
		if s.lifetime != nil && protocol.NoReply(frame) {
			ctx = s.lifetime
		}
		if ctx.Err() != nil {
			return
		}
		response := s.execute(ctx, &session, streams, frame)
		if cap(frame) <= 4096 {
			clear(frame)
		}
		if d.ctx.Err() != nil {
			return
		}
		if d.writer != nil {
			response.Deliver(d.writer)
			// No work on the socket loop unless a pipelined request
			// arrived, an observer needs a result, or the stream changed.
			if response.Complete() && d.status.CompareAndSwap(running, idle) {
				continue
			}
		}
		d.response = response
		if err := d.loop.Execute(d.ctx, d); err != nil {
			_ = d.conn.Close()
			return
		}
	}
}

// Parsed primaries execute on independent socket workers. Serialize only
// mirrored writes across them so all journals observe the primary's order.
// No driver call or lock wait runs on the gnet loop.
func (s *Server) execute(ctx context.Context, session *protocol.Session, streams mirror.Streams, frame []byte) protocol.Response {
	if s.Mirrors == nil || len(frame) == 0 {
		return s.protocolServer.Execute(ctx, session, frame)
	}
	name, _ := protocol.CommandName(frame)
	if cmd, ok := s.Mirrors.RouteRead(frame, name); ok {
		start := time.Now()
		reply := s.Mirrors.Read(ctx, cmd)
		return s.protocolServer.RoutedReply(ctx, session, cmd.RoutedCommand, start, reply)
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
	response := s.protocolServer.Execute(ctx, session, frame)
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

// Run executes on this socket's event loop. It can safely resume buffered
// pipelined frames even if no additional network data arrives.
func (d *translation) Run(ctx context.Context) error {
	if ctx.Err() != nil {
		return nil
	}
	r := d.response
	d.response = protocol.Response{}
	if !r.Send(d.conn) {
		_ = d.conn.Close()
		return nil
	}
	d.more = r.More
	d.status.Store(idle)
	if d.start() == gnet.Close {
		_ = d.conn.Close()
	}
	return nil
}

func (s *Server) OnTraffic(c gnet.Conn) gnet.Action {
	if s.IdleWake > 0 {
		s.waker.traffic.Store(true)
	}
	return c.Context().(*translation).start()
}

func (d *translation) start() gnet.Action {
	c := d.conn
	if d.ctx.Err() != nil || c.InboundBuffered() > 2*protocol.MaxMessageSize {
		return gnet.Close
	}
	// If the worker wins the race to idle, this invocation dispatches
	// the next frame. Otherwise the worker schedules Run to resume it.
	if d.status.CompareAndSwap(running, resumeLoop) || d.status.Load() == resumeLoop {
		return gnet.None
	}
	if d.resume != nil {
		d.resume.Stop()
		d.resume = nil
	}
	if n := c.OutboundBuffered(); n >= protocol.MaxMessageSize || d.more && n > 0 {
		// Never read another exhaust batch while the previous one is buffered.
		d.resume = time.AfterFunc(10*time.Millisecond, func() { _ = c.Wake(nil) })
		return gnet.None
	}
	var input []byte
	if !d.more {
		frame, err := peekFrame(c)
		if err != nil {
			return gnet.Close
		}
		if frame == nil {
			return gnet.None
		}
		if len(frame) <= 4096 {
			d.scratch = append(d.scratch[:0], frame...)
			input = d.scratch
		} else {
			input = append([]byte(nil), frame...)
		}
		if !discardFrame(c, len(frame)) {
			return gnet.Close
		}
	}
	if d.more || c.InboundBuffered() != 0 {
		d.status.Store(resumeLoop)
	} else {
		d.status.Store(running)
	}
	d.jobs <- input
	// Let the runnable worker start before entering the next kernel poll.
	runtime.Gosched()
	return gnet.None
}

func (s *Server) OnTick() (delay time.Duration, action gnet.Action) {
	return 0, gnet.None
}

// A nil frame without an error means that gnet must keep the partial input.
// The slice belongs to gnet and expires at Discard.
func peekFrame(c gnet.Conn) ([]byte, error) {
	header, err := c.Peek(protocol.HeaderSize)
	if errors.Is(err, io.ErrShortBuffer) {
		return nil, nil
	}
	if err != nil || len(header) < protocol.HeaderSize {
		return nil, io.ErrUnexpectedEOF
	}
	length := int(binary.LittleEndian.Uint32(header))
	if length < protocol.HeaderSize || length > protocol.MaxMessageSize {
		return nil, errors.New("invalid frame length")
	}
	full, err := c.Peek(length)
	if errors.Is(err, io.ErrShortBuffer) {
		return nil, nil
	}
	if err != nil || len(full) < length {
		return nil, io.ErrUnexpectedEOF
	}
	return full[:length], nil
}

func discardFrame(c gnet.Conn, length int) bool {
	n, err := c.Discard(length)
	return err == nil && n == length
}
