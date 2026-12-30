package network

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/event"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/description"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"
)

// ReplicaSet shares one topology monitor across all application sockets and
// the HTTP probe. Only discovery and health use this driver, never client data.
type ReplicaSet struct {
	name   string
	client *mongo.Client
	dialer memberDialer

	mu     sync.Mutex
	addr   string
	term   context.Context
	retire context.CancelFunc
	closed bool
}

type memberDialer struct {
	net.Dialer
	allow func(string) bool
}

func (d *memberDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" || !d.allow(addr) {
		return nil, errors.New("invalid replica set member")
	}
	return d.Dialer.DialContext(ctx, network, addr)
}

// MonitorReplicaSet starts asynchronously. The v1 driver supports the legacy
// wire versions and handles set membership, stale primaries and elections.
func MonitorReplicaSet(ctx context.Context, seeds []string, name string, allow func(string) bool) (*ReplicaSet, error) {
	if len(seeds) == 0 || name == "" || allow == nil {
		return nil, errors.New("invalid replica set configuration")
	}
	rs := &ReplicaSet{name: name, dialer: memberDialer{allow: allow}}
	rs.term, rs.retire = context.WithCancel(context.Background())
	monitor := &event.ServerMonitor{TopologyDescriptionChanged: func(e *event.TopologyDescriptionChangedEvent) {
		rs.update(e.NewDescription)
	}}
	opts := options.Client().SetHosts(seeds).SetReplicaSet(name).SetDirect(false).
		SetHeartbeatInterval(time.Second).SetConnectTimeout(3 * time.Second).
		SetDialer(&rs.dialer).SetServerMonitor(monitor)
	client, err := mongo.Connect(ctx, opts)
	if err != nil {
		rs.retire()
		return nil, errors.New("cannot initialize replica set monitor")
	}
	rs.client = client
	return rs, nil
}

func (rs *ReplicaSet) update(t description.Topology) {
	var addr string
	if t.Kind == description.ReplicaSetWithPrimary && t.CompatibilityErr == nil {
		for _, server := range t.Servers {
			// Even a secondary in the target URI can lead back to this
			// deployment. Do not open a route on an overlapping topology.
			if !rs.dialer.allow(server.Addr.String()) {
				addr = ""
				break
			}
			if server.Kind == description.RSPrimary && server.SetName == rs.name {
				addr = server.Addr.String()
			}
		}
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if !rs.closed && rs.addr != addr {
		// Never move an authenticated TCP session or replay an outstanding
		// write on the new primary. Retire every socket on the old route.
		rs.retire()
		rs.term, rs.retire = context.WithCancel(context.Background())
		rs.addr = addr
	}
}

func (rs *ReplicaSet) selectPrimary(ctx context.Context) (string, context.Context, error) {
	for {
		rs.mu.Lock()
		addr, term, closed := rs.addr, rs.term, rs.closed
		rs.mu.Unlock()
		if closed {
			return "", nil, net.ErrClosed
		}
		if addr != "" {
			return addr, term, nil
		}
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-term.Done():
		}
	}
}

func (rs *ReplicaSet) Ping(ctx context.Context) error {
	if _, _, err := rs.selectPrimary(ctx); err != nil {
		return err
	}
	return rs.client.Ping(ctx, readpref.Primary())
}

func (rs *ReplicaSet) Close() {
	rs.mu.Lock()
	rs.closed = true
	rs.retire()
	rs.mu.Unlock()
	_ = rs.client.Disconnect(context.Background())
}

// ControlClient is shared by discovery, health and the reloadable listener's
// sanitized handshake. Application traffic still uses the dedicated socket.
func (rs *ReplicaSet) ControlClient() *mongo.Client { return rs.client }
