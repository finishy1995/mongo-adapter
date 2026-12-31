//go:build unix

package network

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"finishy1995/mongo-adapter/routing"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func txnFrame(t *testing.T, req uint32, name string, number int64, first bool) []byte {
	t.Helper()
	doc := bson.D{{Key: name, Value: "orders"}, {Key: "$db", Value: "shop"}}
	switch name {
	case "commitTransaction", "abortTransaction":
		doc[0].Value, doc[1].Value = 1, "admin"
	case "getMore":
		doc[0].Value = int64(42)
		doc = append(doc, bson.E{Key: "collection", Value: "orders"})
	}
	doc = append(doc,
		bson.E{Key: "lsid", Value: bson.M{"id": primitive.Binary{Subtype: 4, Data: bytes.Repeat([]byte{7}, 16)}}},
		bson.E{Key: "txnNumber", Value: number}, bson.E{Key: "autocommit", Value: false})
	if first {
		doc = append(doc, bson.E{Key: "startTransaction", Value: true})
	}
	return relayMessage(t, req, 0, doc)
}

func TestTransactionsAcrossCutover(t *testing.T) {
	for _, outcome := range []string{"success", "force", "rollback"} {
		t.Run(outcome, func(t *testing.T) {
			check := func(name string, doc bson.Raw) bson.M {
				sub, id, _ := doc.Lookup("lsid", "id").BinaryOK()
				autocommit, ok := doc.Lookup("autocommit").BooleanOK()
				n, _ := doc.Lookup("txnNumber").Int64OK()
				first, _ := doc.Lookup("startTransaction").BooleanOK()
				if !ok || autocommit || sub != 4 || !bytes.Equal(id, bytes.Repeat([]byte{7}, 16)) || n < 1 || n > 2 || first != (name == "find") {
					t.Errorf("lost transaction identity on %s", name)
				}
				return nil
			}
			a := newWireNode(t, 7, 11, "old", check)
			b := newWireNode(t, 25, 22, "new", check)
			reader := newReadNode(t, 25, 33, nil)
			relay, p, s := liveAdapter(t, "forward", a, b, reader)
			one, two := splitSocket(t, relay), splitSocket(t, relay)
			if d := askSplit(t, one, txnFrame(t, 1, "find", 1, true)); d.Lookup("n").Int32() != 11 {
				t.Fatal(d)
			}
			// Changing only read shares keeps the same transaction alive.
			s.Routes[0].Effective, s.Routes[2].Effective = 0, 100
			if err := p.Reload(t.Context(), s, nil); err != nil {
				t.Fatal(err)
			}
			if d := askSplit(t, two, txnFrame(t, 2, "getMore", 1, false)); d.Lookup("n").Int32() != 11 {
				t.Fatal(d)
			}
			s.Writer, s.Delay = "b", 250*time.Millisecond
			reload := p.Reload
			if outcome == "force" {
				reload = p.ForceReload
			}
			done := make(chan error, 1)
			release := make(chan struct{})
			go func() {
				done <- reload(t.Context(), s, func(ctx context.Context, _, _ string) error {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-release:
					}
					if outcome == "rollback" {
						return errors.New("behind")
					}
					return nil
				})
			}()
			routeWait(t, p, func(st routing.Status) bool { return st.SwitchingTo == "b" })
			if _, err := one.Write(txnFrame(t, 3, "find", 2, true)); err != nil {
				t.Fatal(err)
			}
			routeWait(t, p, func(st routing.Status) bool { return st.Waiting == 1 })
			for _, name := range []string{"find", "getMore", "commitTransaction", "abortTransaction"} {
				if d := askSplit(t, two, txnFrame(t, 4, name, 1, false)); d.Lookup("code").Int32() != 251 {
					t.Fatal(name, d)
				}
			}
			if len(done) != 0 || a.calls.Load() != 2 || b.calls.Load() != 0 || reader.calls.Load() != 0 {
				t.Fatal("old transaction leaked or new transaction bypassed gate")
			}
			close(release)
			var wantErr error
			want := int32(22)
			if outcome == "rollback" {
				want, wantErr = 11, routing.ErrCDC
			}
			if err := <-done; err != wantErr {
				t.Fatal(err)
			}
			if d := splitReply(t, one, 3); d.Lookup("n").Int32() != want {
				t.Fatal(d)
			}
			if d := askSplit(t, two, txnFrame(t, 5, "commitTransaction", 1, false)); d.Lookup("code").Int32() != 251 {
				t.Fatal("stale commit reached writer", d)
			}
			for _, name := range []string{"getMore", "commitTransaction", "commitTransaction"} {
				if d := askSplit(t, two, txnFrame(t, 6, name, 2, false)); d.Lookup("n").Int32() != want {
					t.Fatal(name, d)
				}
			}
			if st := p.Status(); st.SafetyScan.Blocked || st.Waiting != 0 || st.InFlight != 0 || reader.calls.Load() != 0 || a.calls.Load()+b.calls.Load() != 6 {
				t.Fatal(st)
			}
		})
	}
}

func TestInterruptInFlightTransaction(t *testing.T) {
	for _, name := range []string{"find", "commitTransaction"} {
		t.Run(name, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			a := newWireNode(t, 7, 11, "old", func(cmd string, _ bson.Raw) bson.M {
				if cmd == name {
					close(entered)
					select {
					case <-release:
					case <-t.Context().Done():
					}
				}
				return nil
			})
			b := newWireNode(t, 25, 22, "new", nil)
			relay, p, s := liveAdapter(t, "forward", a, b)
			conn := splitSocket(t, relay)
			commit := name == "commitTransaction"
			if commit {
				askSplit(t, conn, txnFrame(t, 1, "find", 1, true))
			}
			if _, err := conn.Write(txnFrame(t, 2, name, 1, !commit)); err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("transaction never reached upstream")
			}
			next := changeWriter(s, 1)
			next.Delay = 200 * time.Millisecond
			done := make(chan error, 1)
			go func() { done <- p.Reload(t.Context(), next, nil) }()
			d := splitReply(t, conn, 2)
			err := <-done
			if commit {
				if d.Lookup("code").Int32() != 11601 || err != routing.ErrUnconfirmed || p.Status().Unconfirmed != 1 || p.Writer() != 0 {
					t.Fatal(d, err, p.Status())
				}
			} else if d.Lookup("code").Int32() != 251 || err != nil || p.Writer() != 1 {
				t.Fatal(d, err, p.Status())
			}
			if d := askSplit(t, conn, txnFrame(t, 3, "commitTransaction", 1, false)); d.Lookup("code").Int32() != 251 || b.calls.Load() != 0 {
				t.Fatal("interrupted transaction was reused", d)
			}
			if d := askSplit(t, conn, splitQuery(t, 4, "count")); d.Lookup("n").Int32() != int32(11*(p.Writer()+1)) {
				t.Fatal("client socket became unusable", d)
			}
		})
	}
}

func TestCommitConfirmation(t *testing.T) {
	if confirmedCommit(nil) {
		t.Fatal("missing acknowledgement")
	}
	for _, tc := range []struct {
		reply     bson.D
		confirmed bool
	}{
		{bson.D{{Key: "ok", Value: 1}}, true},
		{bson.D{{Key: "ok", Value: 0}, {Key: "code", Value: 251}}, true},
		{bson.D{{Key: "ok", Value: 1}, {Key: "writeConcernError", Value: bson.M{"code": 64}}}, false},
		{bson.D{{Key: "ok", Value: 0}, {Key: "errorLabels", Value: bson.A{"RetryableWriteError", "UnknownTransactionCommitResult"}}}, false},
	} {
		if confirmedCommit(relayMessage(t, 1, 2, tc.reply)) != tc.confirmed {
			t.Fatal(tc)
		}
	}
}
