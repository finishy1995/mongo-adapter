package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/network"
	"finishy1995/mongo-adapter/protocol"
)

type applicationListener struct {
	server  *network.Server
	address string
	enable  chan struct{}
	cancel  context.CancelFunc
}

type adminListener struct {
	net.Listener
	server *http.Server
}

type listeners struct {
	app   *applicationListener
	admin *adminListener
}

// Bind replacement sockets first. The gnet boot callback holds dispatch
// until publication and HTTP Serve is only started after a successful swap.
func (l *liveRoutes) stageListeners(s *routeSet) (*listeners, error) {
	cfg := s.cfg
	next := &listeners{}
	if l.listeners != nil {
		*next = *l.listeners
	}
	if next.admin == nil || cfg.httpListen != l.active.cfg.httpListen {
		ln, err := net.Listen("tcp", cfg.httpListen)
		if err != nil {
			return nil, errors.New("cannot bind http-listen")
		}
		next.admin = &adminListener{Listener: ln, server: &http.Server{
			Handler:           l,
			ReadHeaderTimeout: 3 * time.Second, WriteTimeout: time.Hour + time.Minute, IdleTimeout: 30 * time.Second,
			BaseContext: func(net.Listener) context.Context { return l.ctx },
		}}
	}
	if next.app == nil || cfg.listen != l.active.cfg.listen {
		app, err := l.stageApp(cfg)
		if err != nil {
			next.retire(l.listeners)
			return nil, err
		}
		next.app = app
	}
	if s.router.Expose == "" {
		s.router.Expose = defaultExposure(next.app.address)
	}
	return next, nil
}

func (l *liveRoutes) stageApp(cfg config) (*applicationListener, error) {
	ctx, cancel := context.WithCancel(l.ctx)
	app := &applicationListener{
		address: cfg.listen, enable: make(chan struct{}), cancel: cancel,
		server: &network.Server{Routes: network.RouteSource(l.acquire), IdleWake: cfg.relayIdleWake},
	}
	ready := make(chan error, 1)
	l.workers.Go(func() {
		err := app.server.Serve(ctx, cfg.listen, protocol.NewServer(l.metrics.Observe), func() {
			var err error
			if strings.HasSuffix(cfg.listen, ":0") {
				app.address, err = app.server.BoundAddress()
			}
			ready <- err
			select {
			case <-ctx.Done():
			case <-app.enable:
			}
		})
		select {
		case <-app.enable:
			if ctx.Err() == nil {
				log.Errorf("MongoDB listener stopped unexpectedly: %v", err)
				l.cancel()
			}
		default:
			select {
			case ready <- errors.New("cannot bind listen"):
			default:
			}
		}
	})
	select {
	case err := <-ready:
		if err == nil {
			return app, nil
		}
		cancel()
		return nil, errors.New("cannot bind listen")
	case <-ctx.Done():
		cancel()
		return nil, ctx.Err()
	}
}

func (l *liveRoutes) activate(next *listeners) {
	old := l.listeners
	l.listeners = next
	if old == nil || old.app != next.app {
		close(next.app.enable)
		log.Infof("MongoDB adapter accepting connections on %s", next.app.address)
	} else {
		next.app.server.SetIdleWake(l.active.cfg.relayIdleWake)
	}
	if old == nil || old.admin != next.admin {
		a := next.admin
		log.Infof("Adapter HTTP status and administration listening on %s", a.Addr())
		l.workers.Go(func() {
			if err := a.server.Serve(a.Listener); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
				log.Errorf("HTTP listener stopped unexpectedly: %v", err)
				l.cancel()
			}
		})
	}
	if old != nil {
		old.retire(next)
	}
}

// On an HTTP move, stop accepting immediately and let the request that
// triggered the move deliver its response on the previous connection.
func (ls *listeners) retire(keep *listeners) {
	if ls.app != nil && (keep == nil || keep.app != ls.app) {
		ls.app.cancel()
	}
	if ls.admin != nil && (keep == nil || keep.admin != ls.admin) {
		ls.admin.server.SetKeepAlivesEnabled(false)
		_ = ls.admin.Close()
	}
}

func (ls *listeners) stop() {
	ls.retire(nil)
	_ = ls.admin.server.Close()
}

func (l *liveRoutes) start() error {
	staged, err := l.stageListeners(l.active)
	if err != nil {
		return err
	}
	l.activate(staged)
	return nil
}

func serveRoutes(ctx context.Context, cfg config) error {
	ready := make(chan struct{})
	l, err := openRoutes(ctx, cfg, ready)
	if err != nil {
		return err
	}
	defer l.close()
	if err := l.start(); err != nil {
		return err
	}
	close(ready)
	<-l.ctx.Done()
	if ctx.Err() == nil {
		return errors.New("listener stopped unexpectedly")
	}
	return nil
}
