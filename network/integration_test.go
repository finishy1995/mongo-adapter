//go:build unix

package network

import (
	"context"
	"fmt"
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
	t.Helper()
	s := &loopbackServer{
		Server: &Server{address: "127.0.0.1:0", protocolServer: protocol.NewServer()},
		ready:  make(chan struct{}),
	}
	done := make(chan error, 1)
	go func() { done <- gnet.Run(s, "tcp4://"+s.address) }()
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
