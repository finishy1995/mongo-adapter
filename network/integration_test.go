//go:build unix

package network

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"finishy1995/mongo-adapter/protocol"

	"github.com/panjf2000/gnet/v2"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
	"go.mongodb.org/mongo-driver/mongo/options"
	"gopkg.in/mgo.v2"
)

type loopbackServer struct {
	*Server
	ready        chan struct{}
	bootErr      error
	previousAddr string
}

func (s *loopbackServer) OnBoot(eng gnet.Engine) gnet.Action {
	// Set the advertised address before the event loop can accept any traffic.
	s.address, s.bootErr = listenerAddress(eng)
	if s.bootErr != nil {
		return gnet.Shutdown
	}
	s.previousAddr = protocol.RegisterExposeAddress(s.address)
	action := s.Server.OnBoot(eng)
	close(s.ready)
	return action
}

func listenerAddress(eng gnet.Engine) (string, error) {
	fd, err := eng.Dup()
	if err != nil {
		return "", err
	}
	defer syscall.Close(fd)
	addr, err := syscall.Getsockname(fd)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("127.0.0.1:%d", addr.(*syscall.SockaddrInet4).Port), nil
}

// Let the OS pick a port and inspect the actual gnet listener. Never probe or
// release a candidate port before the test starts.
func startLoopback(t *testing.T) string {
	return startLoopbackServer(t, &Server{})
}

func startLoopbackServer(t *testing.T, server *Server) string {
	t.Helper()
	server.address = "127.0.0.1:0"
	if server.protocolServer == nil {
		server.protocolServer = protocol.NewServer()
	}
	s := &loopbackServer{
		Server: server,
		ready:  make(chan struct{}),
	}
	done := make(chan error, 1)
	go func() {
		err := gnet.Run(s, "tcp4://"+s.address)
		s.workers.Wait()
		done <- err
	}()
	select {
	case <-s.ready:
	case err := <-done:
		t.Fatalf("start gnet: %v, listener: %v", err, s.bootErr)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout starting gnet")
	}
	t.Cleanup(func() {
		defer protocol.RegisterExposeAddress(s.previousAddr)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.eng.Stop(ctx); err != nil {
			t.Errorf("stop gnet: %v", err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("gnet: %v", err)
			}
		case <-ctx.Done():
			t.Error("gnet did not exit")
		}
	})
	return s.address
}

func startMockAdapter(t *testing.T) string {
	t.Helper()
	return startMockAdapterWithReplies(t, 8)
}

func startMockAdapterWithReplies(t *testing.T, replies int) string {
	t.Helper()
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock).ShareClient(true))
	// Monitoring and pooled connections each handshake before sending commands.
	for range replies {
		mt.AddMockResponses(mtest.CreateSuccessResponse(
			bson.E{Key: "minWireVersion", Value: 0},
			bson.E{Key: "maxWireVersion", Value: 21},
			bson.E{Key: "maxBsonObjectSize", Value: 16 << 20},
			bson.E{Key: "maxMessageSizeBytes", Value: 48_000_000},
			bson.E{Key: "maxWriteBatchSize", Value: 100_000},
			bson.E{Key: "n", Value: 7},
		))
	}
	previous := protocol.RegisterMongoDB(mt.Client)
	t.Cleanup(func() { protocol.RegisterMongoDB(previous) })
	return startLoopback(t)
}

func TestGoDriverThroughAdapter(t *testing.T) {
	addr := startMockAdapter(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().SetHosts([]string{addr}).SetDirect(true))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	if err := client.Ping(ctx, nil); err != nil {
		t.Fatalf("ping through gnet: %v", err)
	}
	var hello struct{ Me string }
	err = client.Database("admin").RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello)
	if err != nil || hello.Me != addr {
		t.Fatalf("hello through adapter: %+v, %v", hello, err)
	}
	var result struct{ N int }
	err = client.Database("shop").RunCommand(ctx, bson.D{{Key: "count", Value: "items"}}).Decode(&result)
	if err != nil || result.N != 7 {
		t.Fatalf("count through adapter: %+v, %v", result, err)
	}
}

// Reproduce the historical first-connection timeout without enabling mgo debug logging.
func TestMgoFirstConnection(t *testing.T) {
	addr := startMockAdapter(t)
	session, err := mgo.DialWithInfo(&mgo.DialInfo{
		Addrs: []string{addr}, Direct: true, FailFast: true, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if err := session.Ping(); err != nil {
		t.Fatal(err)
	}
	n, err := session.DB("shop").C("items").Count()
	if err != nil || n != 7 {
		t.Fatalf("mgo count through adapter: %d, %v", n, err)
	}
}

func startTranslation(t *testing.T, target string, idleWake time.Duration, opts ...*options.ClientOptions) string {
	t.Helper()
	base := options.Client().SetHosts([]string{target}).SetDirect(true).SetServerSelectionTimeout(3 * time.Second)
	client, err := mongo.Connect(t.Context(), append([]*options.ClientOptions{base}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	previous := protocol.RegisterMongoDB(client)
	t.Cleanup(func() {
		protocol.RegisterMongoDB(previous)
		_ = client.Disconnect(context.Background())
	})

	return startLoopbackServer(t, &Server{IdleWake: idleWake})
}

func dialTestClient(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp4", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(time.Minute))
	return c
}

// Use one event loop and the real driver pool. The first client's pipelined
// count must remain queued while a newly connected client's insert finishes.
func TestTranslationConcurrency(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	count := make(chan struct{}, 1)
	s := startObservedSet(t, func(name string) {
		switch name {
		case "find":
			close(started)
			<-release
		case "count":
			count <- struct{}{}
		}
	})
	defer unblock()
	addr := startTranslation(t, s.hosts[1], 0)
	slow := dialTestClient(t, addr)
	command := func(id uint32, name string) []byte {
		return relayMessage(t, id, 0, bson.D{{Key: name, Value: "items"}, {Key: "$db", Value: "shop"}})
	}
	if _, err := slow.Write(append(command(41, "find"), command(42, "count")...)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("slow query never reached target")
	}
	check := func(c net.Conn, id uint32, n bool) {
		t.Helper()
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		doc := bson.D{{Key: "ok", Value: 1}}
		if n {
			doc = append(doc, bson.E{Key: "n", Value: 7})
		}
		got, err := readWire(c)
		if err != nil || !bytes.Equal(got, relayMessage(t, id, id, doc)) {
			t.Fatalf("unexpected reply %d: %v %x", id, err, got)
		}
	}
	fast := dialTestClient(t, addr)
	insert := relayMessage(t, 41, 0, bson.D{{Key: "insert", Value: "items"}, {Key: "documents", Value: bson.A{bson.D{{Key: "_id", Value: 1}}}}, {Key: "$db", Value: "shop"}})
	if _, err := fast.Write(insert); err != nil {
		t.Fatal(err)
	}
	check(fast, 41, true)
	select {
	case <-count:
		t.Fatal("pipelined command passed a pending query on the same socket")
	default:
	}
	unblock()
	check(slow, 41, false)
	check(slow, 42, true)
}

// With a one-slot driver pool, the second client can only proceed if closing
// the first client cancels the blocked driver operation and returns its slot.
func TestTranslationDisconnectCancelsQuery(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	s := startObservedSet(t, func(name string) {
		if name == "find" {
			close(started)
			<-release
		}
	})
	defer close(release)
	addr := startTranslation(t, s.hosts[1], 0, options.Client().SetMaxPoolSize(1))
	slow := dialTestClient(t, addr)
	if _, err := slow.Write(relayMessage(t, 1, 0, bson.D{{Key: "find", Value: "items"}, {Key: "$db", Value: "shop"}})); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("blocked query did not start")
	}
	_ = slow.Close()
	fast := dialTestClient(t, addr)
	_ = fast.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := fast.Write(ping(t, 2)); err != nil {
		t.Fatal(err)
	}
	if got, err := readWire(fast); err != nil || !bytes.Equal(got, relayMessage(t, 2, 2, bson.D{{Key: "ok", Value: 1}})) {
		t.Fatalf("pool slot still occupied after disconnect: %v %x", err, got)
	}
}

func TestTranslationUnacknowledgedDisconnect(t *testing.T) {
	inserted := make(chan struct{}, 1)
	s := startObservedSet(t, func(name string) {
		if name == "insert" {
			inserted <- struct{}{}
		}
	})
	addr := startTranslation(t, s.hosts[1], 0)
	c := dialTestClient(t, addr)
	req := relayMessage(t, 9, 0, bson.D{
		{Key: "insert", Value: "items"},
		{Key: "documents", Value: bson.A{bson.D{{Key: "_id", Value: 8}}}},
		{Key: "writeConcern", Value: bson.D{{Key: "w", Value: 0}}},
		{Key: "$db", Value: "shop"},
	})
	req[16] = 2 // moreToCome
	if _, err := c.Write(req); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	select {
	case <-inserted:
	case <-time.After(3 * time.Second):
		t.Fatal("closing the client dropped a no-reply write")
	}
}
