package network

import (
	"context"
	"slices"

	"finishy1995/mongo-adapter/protocol"
)

// RouteSource pins a configuration for one dispatch. Exhaust retains the
// original client until the stream ends. Ordinary idle sockets hold no lease.
type RouteSource func() (*Routes, func())

func (get RouteSource) open(server *protocol.Server, session *protocol.Session) (func(context.Context, []byte) protocol.Response, func()) {
	var socket routedSocket
	var stream *Routes
	var release func()
	closeSession := func() {
		socket.close()
		session.Close()
		session.SetContext(nil)
		if release != nil {
			release()
		}
	}
	return func(ctx context.Context, frame []byte) protocol.Response {
		for {
			if stream == nil {
				stream, release = get()
			}
			if socket.store != stream.Auth {
				clearLogin(session, &socket)
				socket.store = stream.Auth
			}
			if socket.upstream != nil && !slices.Contains(stream.Backends, socket.upstream) {
				socket.retireUpstream()
			}
			resp := stream.execute(ctx, server, session, &socket, frame)
			if !resp.More {
				release()
				stream, release = nil, nil
			}
			// Only a retired admission gate may request reselection, before
			// the first send. Never retry a database or transport error.
			if !socket.reselect {
				return resp
			}
		}
	}, closeSession
}
