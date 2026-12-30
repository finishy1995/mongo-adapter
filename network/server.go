package network

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"time"

	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/protocol"

	"github.com/panjf2000/gnet/v2"
	"github.com/panjf2000/gnet/v2/pkg/logging"
)

type Server struct {
	eng            gnet.Engine
	address        string
	protocolServer *protocol.Server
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
	s := &Server{address: address, protocolServer: server}
	return run(ctx, address, s, ready)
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
	log.Infof("MongoDB adapter is listening on %s with gnet", s.address)
	return
}

func (s *Server) OnShutdown(eng gnet.Engine) {
	log.Infof("MongoDB adapter is shutting down on %s with gnet", s.address)
}

func (s *Server) OnOpen(c gnet.Conn) (out []byte, action gnet.Action) {
	log.Infof("New client connection established, addr: %s", c.RemoteAddr())
	return
}

func (s *Server) OnClose(c gnet.Conn, err error) (action gnet.Action) {
	if cursor, ok := c.Context().(*protocol.ExhaustCursor); ok {
		cursor.Close()
	}
	if err != nil && !errors.Is(err, io.EOF) {
		log.Errorf("Client disconnected with error: %v, addr: %s", err, c.RemoteAddr())
		return
	}
	log.Infof("Client disconnected, addr: %s", c.RemoteAddr())
	return
}

func (s *Server) OnTraffic(c gnet.Conn) (action gnet.Action) {
	if cursor, ok := c.Context().(*protocol.ExhaustCursor); ok {
		// Wait for a slow reader before fetching another batch. Only Wake is
		// called outside the event loop.
		if c.OutboundBuffered() != 0 {
			time.AfterFunc(10*time.Millisecond, func() { _ = c.Wake(nil) })
			return gnet.None
		}
		more, sent := cursor.Next(c)
		if !sent {
			return gnet.Close
		}
		if more {
			return wake(c)
		}
		c.SetContext(nil)
	}
	for {
		frame, err := peekFrame(c)
		if err != nil {
			return gnet.Close
		}
		if frame == nil {
			break
		}
		if !s.protocolServer.OnMessage(c, frame) || !discardFrame(c, len(frame)) {
			return gnet.Close
		}
		if _, ok := c.Context().(*protocol.ExhaustCursor); ok {
			return wake(c)
		}
	}
	return
}

func wake(c gnet.Conn) gnet.Action {
	if err := c.Wake(nil); err != nil {
		return gnet.Close
	}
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
