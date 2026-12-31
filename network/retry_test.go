//go:build unix

package network

import (
	"bytes"
	"context"
	"testing"
	"time"

	"finishy1995/mongo-adapter/routing"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/event"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Use a real application driver and a simulated replica set. A standalone's
// handshake would silently disable retryable writes even with retryWrites=true.
func TestLiveRetryWrites(t *testing.T) {
	for _, mode := range []string{"forward", "parse"} {
		t.Run(mode, func(t *testing.T) {
			a, b := newWireNode(t, 7, 1, "old", nil), newWireNode(t, 25, 1, "new", nil)
			relay, p, s := liveAdapter(t, mode, a, b)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			connect := func(retry bool) *mongo.Client {
				t.Helper()
				m := &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
					if e.CommandName == "insert" && (e.Command.Lookup("txnNumber").Type != 0) != retry {
						t.Errorf("driver did not use expected retry policy %v", retry)
					}
				}}
				client, err := mongo.Connect(ctx, options.Client().SetHosts([]string{relay.addr}).SetDirect(true).
					SetRetryWrites(retry).SetMonitor(m).SetMaxPoolSize(1))
				if err != nil {
					t.Fatal(err)
				}
				return client
			}
			insert := func(c *mongo.Client, id int) {
				t.Helper()
				if _, err := c.Database("shop").Collection("orders").InsertOne(ctx, bson.M{"_id": id}); err != nil {
					t.Fatal(err)
				}
			}
			old := connect(true)
			defer func() {
				if old != nil {
					_ = old.Disconnect(ctx)
				}
			}()
			insert(old, 1)
			insert(old, 2)
			routeWait(t, p, func(st routing.Status) bool { return st.SafetyScan.Checks["retryable_writes"] == 1 })
			next := changeWriter(s, 1)
			if err := p.Reload(ctx, next, nil); !isRetryRisk(err) {
				t.Fatal(err)
			}
			insert(old, 3)
			if a.calls.Load() != 3 || b.calls.Load() != 0 || p.Status().Generation != 1 {
				t.Fatal("reload rejection affected ordinary traffic")
			}
			if err := old.Disconnect(ctx); err != nil {
				t.Fatal(err)
			}
			old = nil
			routeWait(t, p, func(st routing.Status) bool { return st.SafetyScan.Checks["retryable_writes"] == 0 })
			current := connect(false)
			defer current.Disconnect(ctx)
			insert(current, 4)
			if err := p.Reload(ctx, next, nil); err != nil {
				t.Fatal(err)
			}
			insert(current, 5)
			if a.calls.Load() != 4 || b.calls.Load() != 1 {
				t.Fatal("wrong writer after client pool rotation")
			}
		})
	}
}

func TestRetryDuringPause(t *testing.T) {
	for _, mode := range []string{"forward", "parse"} {
		t.Run(mode, func(t *testing.T) {
			uuid := bytes.Repeat([]byte{0x42}, 16)
			lsid := bson.M{"id": primitive.Binary{Subtype: 4, Data: uuid}}
			a := newWireNode(t, 7, 11, "old", func(name string, doc bson.Raw) bson.M {
				if name == "count" {
					if _, id, _ := doc.Lookup("lsid", "id").BinaryOK(); bytes.Equal(id, uuid) {
						t.Error("application UUID leaked into a pooled driver session")
					}
				}
				if name == "update" {
					sub, got, ok := doc.Lookup("lsid", "id").BinaryOK()
					n, _ := doc.Lookup("txnNumber").Int64OK()
					if !ok || sub != 4 || !bytes.Equal(got, uuid) || n != 18 {
						t.Error("lost retry identity")
					}
				}
				return nil
			})
			b := newWireNode(t, 25, 22, "new", nil)
			relay, p, s := liveAdapter(t, mode, a, b)
			conn, queued := splitSocket(t, relay), splitSocket(t, relay)
			next := changeWriter(s, 1)
			next.Delay = time.Hour
			done := make(chan error, 1)
			go func() { done <- p.Reload(t.Context(), next, nil) }()
			routeWait(t, p, func(st routing.Status) bool { return st.SwitchingTo == "b" })
			if _, err := queued.Write(splitQuery(t, 1, "insert", bson.E{Key: "documents", Value: bson.A{bson.M{"_id": 1}}})); err != nil {
				t.Fatal(err)
			}
			routeWait(t, p, func(st routing.Status) bool { return st.Waiting == 1 })
			write := splitQuery(t, 2, "update", bson.E{Key: "lsid", Value: lsid}, bson.E{Key: "txnNumber", Value: int64(18)},
				bson.E{Key: "updates", Value: bson.A{bson.M{"q": bson.M{"_id": 2}, "u": bson.M{"$inc": bson.M{"n": 1}}}}})
			if d := askSplit(t, conn, write); d.Lookup("n").Int32() != 11 {
				t.Fatal(d)
			}
			if err := <-done; !isRetryRisk(err) {
				t.Fatal(err)
			}
			if d := splitReply(t, queued, 1); d.Lookup("n").Int32() != 11 || a.calls.Load() != 2 || b.calls.Load() != 0 {
				t.Fatal("waiting write lost", d)
			}
			// After rollback a new transaction can start on the old writer.
			txn := splitQuery(t, 3, "find", bson.E{Key: "lsid", Value: lsid}, bson.E{Key: "txnNumber", Value: int64(19)}, bson.E{Key: "autocommit", Value: false}, bson.E{Key: "startTransaction", Value: true})
			if d := askSplit(t, conn, txn); d.Lookup("n").Int32() != 11 || a.calls.Load() != 3 {
				t.Fatal(d)
			}
			if d := askSplit(t, conn, splitQuery(t, 4, "count")); d.Lookup("n").Int32() != 11 {
				t.Fatal(d)
			}
		})
	}
}

func isRetryRisk(err error) bool {
	issue, ok := err.(*routing.SafetyError)
	return ok && issue.Check == "retryable_writes"
}

// This proves pass-through of transaction commands and session fields. The
// in-memory node acknowledges them without implementing database isolation.
func TestTransactionFrames(t *testing.T) {
	for _, path := range []string{"single", "single-parse", "live-forward", "live-parse"} {
		t.Run(path, func(t *testing.T) {
			events := make(chan string, 10)
			node := newWireNode(t, 7, 1, "old", func(name string, d bson.Raw) bson.M {
				if v, ok := d.Lookup("autocommit").BooleanOK(); !ok || v || d.Lookup("txnNumber").Type != bson.TypeInt64 || d.Lookup("lsid", "id").Type != bson.TypeBinary {
					t.Errorf("transaction metadata missing for %s", name)
				}
				events <- name
				if name == "find" {
					return bson.M{"ok": 1, "cursor": bson.M{"ns": "shop.orders", "id": int64(0), "firstBatch": bson.A{bson.M{"_id": 1}}}}
				}
				return nil
			})
			var relay *testRelay
			if path == "single" {
				relay = startRoutedRelay(t, &Relay{Primary: node.addr})
			} else if path == "single-parse" {
				relay, _, _ = liveAdapter(t, "parse", node)
			} else {
				reader := newReadNode(t, 25, 2, nil)
				mode := "forward"
				if path == "live-parse" {
					mode = "parse"
				}
				r, p, s := liveAdapter(t, mode, node, reader)
				relay = r
				s.Routes[0].Effective, s.Routes[1].Effective = 0, 100
				if err := p.Reload(t.Context(), s, nil); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			client, err := mongo.Connect(ctx, options.Client().SetHosts([]string{relay.addr}).SetDirect(true).SetRetryWrites(false))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Disconnect(ctx)
			sess, err := client.StartSession()
			if err != nil {
				t.Fatal(err)
			}
			defer sess.EndSession(ctx)
			c := client.Database("shop").Collection("orders")
			for _, end := range []func(context.Context) error{sess.CommitTransaction, sess.AbortTransaction} {
				if err := sess.StartTransaction(); err != nil {
					t.Fatal(err)
				}
				if err := c.FindOne(mongo.NewSessionContext(ctx, sess), bson.M{}).Err(); err != nil {
					t.Fatal(err)
				}
				if err := end(ctx); err != nil {
					t.Fatal(err)
				}
			}
			for _, want := range []string{"find", "commitTransaction", "find", "abortTransaction"} {
				select {
				case got := <-events:
					if got != want {
						t.Fatal(got, want)
					}
				default:
					t.Fatal("missing transaction command", want)
				}
			}
		})
	}
}
