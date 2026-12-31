package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"finishy1995/mongo-adapter/auth"
	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/mirror"
	"finishy1995/mongo-adapter/network"
	"finishy1995/mongo-adapter/plugins"
	"finishy1995/mongo-adapter/routing"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// The admin mutation lock serializes account changes and reloads. Dispatch
// only takes mu long enough to acquire one immutable generation.
type liveRoutes struct {
	started   time.Time
	ctx       context.Context
	cancel    context.CancelFunc
	ready     <-chan struct{}
	update    sync.Mutex
	mu        sync.RWMutex
	active    *routeSet
	catchUp   routing.CatchUp
	observer  *mirror.Observer
	metrics   plugins.Metrics
	native    network.NativeCursors
	workers   sync.WaitGroup
	nextID    uint64
	listeners *listeners
}

type routeSet struct {
	cfg        config
	router     network.Routes
	adminToken string
	pools      []*pool
	requests   sync.WaitGroup
}

// A pool may outlive a generation, including across forced switches with
// outstanding requests. Close it only after its last generation drains.
type pool struct {
	backend *network.Backend
	target  *routing.Target
	refs    atomic.Int64
	cancel  context.CancelFunc
	workers sync.WaitGroup
}

func (s *routeSet) close() {
	s.requests.Wait()
	for _, p := range s.pools {
		if p.refs.Add(-1) != 0 {
			continue
		}
		p.cancel()
		p.workers.Wait()
		b := p.backend
		b.CloseAccounts(true)
		if b.ReplicaSet != nil {
			b.ReplicaSet.Close()
		} else if b.Client != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = b.Client.Disconnect(ctx)
			cancel()
		}
	}
}

func (l *liveRoutes) current() *routeSet {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.active
}

func (l *liveRoutes) acquire() (*network.Routes, func()) {
	l.mu.RLock()
	s := l.active
	s.requests.Add(1)
	l.mu.RUnlock()
	return &s.router, s.requests.Done
}

func (l *liveRoutes) close() {
	l.cancel()
	l.update.Lock()
	defer l.update.Unlock()
	if l.listeners != nil {
		l.listeners.stop()
	}
	l.workers.Wait()
	if l.active != nil {
		l.active.close()
	}
	l.observer.Close()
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

// Only bootstrap the default token when first selecting its path. A missing
// operator-supplied file or a failed rotation never grants anonymous access.
func adminBearer(path string, bootstrap bool) (string, error) {
	const invalid = "admin-token-file must contain a private bearer token of at least 16 characters"
	if path == defaultAdminFile && bootstrap {
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			if os.MkdirAll(filepath.Dir(path), 0700) != nil {
				return "", errors.New(invalid)
			}
			f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return "", errors.New(invalid)
			}
			var secret [32]byte
			rand.Read(secret[:])
			_, err = f.WriteString(hex.EncodeToString(secret[:]) + "\n")
			if f.Close() != nil || err != nil {
				return "", errors.New(invalid)
			}
			log.Infof("Created private admin token in %s", defaultAdminFile)
		}
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return "", errors.New(invalid)
	}
	data, err := os.ReadFile(path)
	token := strings.TrimSpace(string(data))
	if err != nil || len(token) < 16 || strings.ContainsAny(token, " \r\n\t") {
		return "", errors.New(invalid)
	}
	return token, nil
}

func openRoutes(parent context.Context, cfg config, ready <-chan struct{}) (*liveRoutes, error) {
	ctx, cancel := context.WithCancel(parent)
	l := &liveRoutes{started: time.Now(), ctx: ctx, cancel: cancel, ready: ready, observer: mirror.NewObserver()}
	s, err := l.prepare(cfg, nil)
	if err != nil {
		l.close()
		return nil, err
	}
	l.active = s
	l.metrics.Configure(cfg.metrics)
	l.workers.Go(func() { l.metrics.Run(ctx) })
	scan := s.router.Plan.RunSafetyScan // only the shared gate lives for the process lifetime
	l.workers.Go(func() { scan(ctx) })
	return l, nil
}

func (l *liveRoutes) prepare(cfg config, old *routeSet) (*routeSet, error) {
	token, err := adminBearer(cfg.adminTokenFile, old == nil || old.cfg.adminTokenFile != cfg.adminTokenFile)
	if err != nil {
		return nil, err
	}
	s := &routeSet{cfg: cfg, adminToken: token}
	s.router = network.Routes{Expose: cfg.expose, Timeout: cfg.readTimeout, Observe: l.observer.Observe, Native: &l.native}
	if cfg.authEnabled {
		if old != nil && old.cfg.authEnabled && old.cfg.authFile == cfg.authFile {
			s.router.Auth = old.router.Auth
		} else if s.router.Auth, err = auth.Open(cfg.authFile); err != nil {
			return nil, err
		}
	}
	var targets []*routing.Target
	for _, t := range cfg.targets {
		var p *pool
		if old != nil {
			i := old.router.Plan.Index(t.Name)
			if i >= 0 && t.SameBackend(old.cfg.targets[i]) && s.router.Auth == old.router.Auth &&
				(cfg.sources[t.Name].setName == "" || reflect.DeepEqual(cfg.sources[t.Name], old.cfg.sources[t.Name])) {
				p = old.pools[i]
			}
		}
		if p == nil {
			p, err = l.openPool(cfg, t, s.router.Auth)
			if err != nil {
				s.close()
				return nil, err
			}
		}
		p.refs.Add(1)
		s.pools = append(s.pools, p)
		s.router.Backends = append(s.router.Backends, p.backend)
		targets = append(targets, p.target)
	}
	s.router.Plan, err = routing.New(targets, cfg.selection())
	if err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

func (l *liveRoutes) openPool(cfg config, t targetConfig, store *auth.Store) (*pool, error) {
	ctx, cancel := context.WithCancel(l.ctx)
	l.nextID++
	b := &network.Backend{ID: l.nextID}
	var err error
	if src, raw := cfg.sources[t.Name]; raw {
		b.Address, b.Lifetime = src.primary, ctx
		if src.setName != "" {
			b.ReplicaSet, err = network.MonitorReplicaSet(ctx, src.seeds, src.setName, src.allowMember)
			if err == nil {
				b.Client = b.ReplicaSet.ControlClient()
			}
		} else {
			b.Client, err = mongo.Connect(ctx, options.Client().SetHosts([]string{src.primary}).SetDirect(true))
		}
	} else {
		err = b.ConnectParsed(ctx, t, store)
	}
	if err != nil {
		cancel()
		return nil, errors.New("cannot initialize target, check -uri or target settings")
	}
	target := &routing.Target{Name: t.Name, Writable: func(ctx context.Context) error { return checkWriter(ctx, b) }}
	p := &pool{backend: b, target: target, cancel: cancel}
	target.Unavailable.Store(true)
	p.workers.Go(func() {
		probe(ctx, l.ready, func(c context.Context) error { return b.Client.Ping(c, nil) }, func(healthy bool) { target.Unavailable.Store(!healthy) })
	})
	p.workers.Go(func() { b.Cursors.Maintain(ctx) })
	return p, nil
}

// A replacement deployment under the same target name must not evade the
// switch barrier. Rotating credentials or changing pool options is ordinary.
func writerEndpoint(s *routeSet) string {
	uri := s.cfg.targets[s.router.Plan.Writer()].URI
	u, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	var set string
	for k, v := range u.Query() {
		if strings.EqualFold(k, "replicaSet") && len(v) > 0 {
			set = v[0]
		}
	}
	return strings.ToLower(u.Scheme+"://"+u.Host) + "?replicaSet=" + set
}

// Called under update. Construct every fallible resource before publication.
func (l *liveRoutes) reload(ctx context.Context, force bool) error {
	old := l.current()
	cfg, err := parseConfig(old.cfg.args, io.Discard)
	if err != nil {
		return errors.New("invalid configuration, active settings unchanged")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second+cfg.switchDelay)
	defer cancel()
	next, err := l.prepare(cfg, old)
	if err != nil {
		return err
	}
	var staged *listeners
	if l.listeners != nil {
		staged, err = l.stageListeners(next)
		if err != nil {
			next.close()
			return err
		}
	}
	err = old.router.Plan.Replace(ctx, next.router.Plan, writerEndpoint(old) != writerEndpoint(next), l.catchUp, force, func() {
		l.mu.Lock()
		l.active = next
		l.mu.Unlock()
	})
	if err != nil {
		if staged != nil {
			staged.retire(l.listeners)
		}
		next.close()
		return err
	}
	l.metrics.Configure(cfg.metrics)
	if cfg.logLevel != old.cfg.logLevel {
		log.SetLevelWithString(cfg.logLevel)
	}
	if staged != nil {
		l.activate(staged)
	}
	l.workers.Go(old.close)
	return nil
}
