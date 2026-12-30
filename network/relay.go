package network

import (
	"context"
	"net"
	"time"

	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/mirror"
	"finishy1995/mongo-adapter/protocol"

	"github.com/panjf2000/gnet/v2"
	"github.com/panjf2000/gnet/v2/pkg/logging"
)

// Relay keeps each client's primary connection intact. Both sockets run on
// the same event loop, so forwarding needs neither locks nor a driver pool.
type Relay struct {
	gnet.BuiltinEventEngine
	Primary string
	Mirror  *mirror.Verifier
	Hook    protocol.Hook
}

type pair struct {
	client, primary gnet.Conn
	stream          *mirror.Stream
	cancel          context.CancelFunc
	closed          bool
}

func (r *Relay) ListenAndServe(address string) error {
	log.Infof("Starting raw primary relay on %s with asynchronous verification", address)
	return gnet.Run(r, "tcp://"+address, gnet.WithLogLevel(logging.ErrorLevel))
}

func (r *Relay) OnOpen(c gnet.Conn) ([]byte, gnet.Action) {
	if p, ok := c.Context().(*pair); ok {
		if p.closed {
			return nil, gnet.Close
		}
		p.primary = c
		// Data may have arrived before the asynchronous dial completed.
		if err := p.client.Wake(nil); err != nil {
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
	if c == p.primary {
		_ = p.client.Close()
	} else if p.primary != nil {
		_ = p.primary.Close()
	}
	return gnet.None
}

func (r *Relay) OnTraffic(c gnet.Conn) gnet.Action {
	p := c.Context().(*pair)
	if p.closed {
		return gnet.Close
	}
	peer := p.primary
	fromClient := c == p.client
	if !fromClient {
		peer = p.client
	}
	if peer == nil {
		if c.InboundBuffered() > protocol.MaxMessageSize {
			return gnet.Close
		}
		return gnet.None
	}
	for {
		frame, err := peekFrame(c)
		if err != nil {
			return gnet.Close
		}
		if frame == nil {
			return gnet.None
		}
		// Primary forwarding never depends on decoding, queue space,
		// comparison outcome, or network activity on the shadow.
		if n, err := peer.Write(frame); err != nil || n != len(frame) {
			return gnet.Close
		}
		if fromClient {
			p.stream.Request(frame)
		} else {
			p.stream.Response(frame)
		}
		if !discardFrame(c, len(frame)) {
			return gnet.Close
		}
	}
}
