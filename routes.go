package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/mirror"
	"finishy1995/mongo-adapter/network"
	"finishy1995/mongo-adapter/protocol"
	"finishy1995/mongo-adapter/routing"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type liveRoutes struct {
	cfg       config
	router    network.Routes
	token     string
	catchUp   routing.CatchUp
	reloading atomic.Bool
	observer  *mirror.Observer
	cancel    context.CancelFunc
	workers   sync.WaitGroup
}

func (l *liveRoutes) close() {
	l.cancel()
	l.workers.Wait()
	if l.observer != nil {
		l.observer.Close()
	}
	for i := range l.router.Backends {
		b := &l.router.Backends[i]
		if b.ReplicaSet != nil {
			b.ReplicaSet.Close()
		} else if b.Client != nil {
			_ = b.Client.Disconnect(context.Background())
		}
	}
}

func checkWriter(ctx context.Context, b *network.Backend) error {
	if b.ReplicaSet != nil {
		return b.ReplicaSet.Ping(ctx)
	}
	doc, err := b.Client.Database("admin").RunCommand(ctx, bson.D{{Key: "isMaster", Value: 1}}).Raw()
	primary, _ := doc.Lookup("isWritablePrimary").BooleanOK()
	legacy, _ := doc.Lookup("ismaster").BooleanOK()
	if err != nil || !primary && !legacy {
		return routing.ErrUnavailable
	}
	return nil
}

func openRoutes(parent context.Context, cfg config, ready <-chan struct{}) (*liveRoutes, error) {
	var token string
	if cfg.tokenFile != "" {
		data, err := os.ReadFile(cfg.tokenFile)
		token = strings.TrimSpace(string(data))
		if err != nil || len(token) < 16 || strings.ContainsAny(token, " \r\n\t") {
			return nil, errors.New("reload-token-file must contain a private bearer token of at least 16 characters")
		}
	}
	ctx, cancel := context.WithCancel(parent)
	l := &liveRoutes{cfg: cfg, cancel: cancel}
	ok := false
	defer func() {
		if !ok {
			l.close()
		}
	}()
	l.token = token
	l.observer = mirror.NewObserver()
	l.router = network.Routes{Backends: make([]network.Backend, len(cfg.targets)), Switchable: l.token != "", Timeout: cfg.readTimeout, Observe: l.observer.Observe}
	targets := make([]*routing.Target, len(cfg.targets))
	for i, t := range cfg.targets {
		b := &l.router.Backends[i]
		var err error
		if src, raw := cfg.sources[t.Name]; raw {
			b.Address, b.Expose = src.primary, cfg.expose
			if src.setName != "" {
				b.ReplicaSet, err = network.MonitorReplicaSet(ctx, src.seeds, src.setName, src.allowMember)
				if err != nil {
					return nil, err
				}
				b.Client = b.ReplicaSet.ControlClient()
			} else {
				b.Client, err = mongo.Connect(ctx, options.Client().SetHosts([]string{src.primary}).SetDirect(true))
			}
		} else {
			b.Client, err = mongo.Connect(ctx, options.Client().ApplyURI(t.URI).SetRetryReads(false).SetRetryWrites(false))
		}
		if err != nil {
			return nil, errors.New("cannot initialize target, check MongoDB URI")
		}
		target := &routing.Target{Name: t.Name, Writable: func(ctx context.Context) error { return checkWriter(ctx, b) }}
		targets[i] = target
		target.Unavailable.Store(true)
		l.workers.Go(func() {
			probe(ctx, ready, func(c context.Context) error { return b.Client.Ping(c, nil) }, func(healthy bool) { target.Unavailable.Store(!healthy) })
		})
		l.workers.Go(func() { b.Cursors.Maintain(ctx) })
	}
	var err error
	l.router.Plan, err = routing.New(targets, cfg.selection())
	if err != nil {
		return nil, err
	}
	if l.router.Switchable {
		l.workers.Go(func() { l.router.Plan.RunSafetyScan(ctx) })
	}
	ok = true
	return l, nil
}

func (l *liveRoutes) reload(ctx context.Context, force bool) error {
	if !l.reloading.CompareAndSwap(false, true) {
		return routing.ErrConflict
	}
	defer l.reloading.Store(false)
	base := l.cfg
	next, err := parseConfig(base.args, io.Discard)
	if err != nil {
		return errors.New("invalid configuration, active routes unchanged")
	}
	if base.listen != next.listen || base.httpListen != next.httpListen || base.expose != next.expose ||
		base.logLevel != next.logLevel || base.pluginNames != next.pluginNames || base.tokenFile != next.tokenFile ||
		base.relayIdleWake != next.relayIdleWake || base.readTimeout != next.readTimeout || len(base.targets) != len(next.targets) {
		return errors.New("changes to server settings or target membership require a restart")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second+next.switchDelay)
	defer cancel()
	if force {
		return l.router.Plan.ForceReload(ctx, next.selection(), l.catchUp)
	}
	return l.router.Plan.Reload(ctx, next.selection(), l.catchUp)
}

func serveRoutes(ctx context.Context, cfg config, hook protocol.Hook) error {
	ready := make(chan struct{})
	l, err := openRoutes(ctx, cfg, ready)
	if err != nil {
		return err
	}
	defer l.close()
	prev := protocol.RegisterExposeAddress(cfg.expose)
	defer protocol.RegisterExposeAddress(prev)
	if cfg.httpListen != "" {
		stop, err := startHTTP(ctx, cfg, l, nil, ready)
		if err != nil {
			return err
		}
		defer stop()
	}
	log.Infof("Single writer %s, %d targets. CDC is external. Adapter write replay is disabled.", cfg.writer, len(cfg.targets))
	var hooks []protocol.Hook
	if hook != nil {
		hooks = append(hooks, hook)
	}
	server := network.Server{Routes: &l.router, IdleWake: cfg.relayIdleWake}
	return server.Serve(ctx, cfg.listen, protocol.NewServer(hooks...), func() { close(ready) })
}
