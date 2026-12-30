package network

import (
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
	s := &Server{
		address:        address,
		protocolServer: server,
	}
	return gnet.Run(s, "tcp://"+address, gnet.WithLogLevel(logging.ErrorLevel))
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
	if err != nil && !errors.Is(err, io.EOF) {
		log.Errorf("Client disconnected with error: %v, addr: %s", err, c.RemoteAddr())
		return
	}
	log.Infof("Client disconnected, addr: %s", c.RemoteAddr())
	return
}

func (s *Server) OnTraffic(c gnet.Conn) (action gnet.Action) {
	for {
		header, err := c.Peek(protocol.HeaderSize)
		if errors.Is(err, io.ErrShortBuffer) {
			break
		}
		if err != nil || len(header) < protocol.HeaderSize {
			return gnet.Close
		}
		length := int(binary.LittleEndian.Uint32(header))
		if length < protocol.HeaderSize || length > protocol.MaxMessageSize {
			return gnet.Close
		}
		full, err := c.Peek(length)
		if errors.Is(err, io.ErrShortBuffer) {
			break
		}
		if err != nil || len(full) < length || !s.protocolServer.OnMessage(c, full[:length]) {
			return gnet.Close
		}
		if n, err := c.Discard(length); err != nil || n != length {
			return gnet.Close
		}
	}
	return
}

func (s *Server) OnTick() (delay time.Duration, action gnet.Action) {
	return 0, gnet.None
}
