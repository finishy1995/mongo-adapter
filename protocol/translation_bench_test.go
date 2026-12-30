//go:build e2e

package protocol

import (
	"bytes"
	"testing"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

// Include the Go driver and its in-memory deployment. Preload identical
// acknowledgements outside each timed batch and bound retained driver events.
func TestTranslationCost(t *testing.T) {
	mt := mockBackend(t)
	server := NewServer()
	result := mtest.CreateSuccessResponse(bson.E{Key: "n", Value: 7})
	prefix := document(t, bson.D{{Key: "insert", Value: "items"}, {Key: "ordered", Value: true}, {Key: "$db", Value: "shop"}})
	var docs bson.A
	var batch [][]byte
	for i := range 100 {
		doc := bson.D{{Key: "_id", Value: i}, {Key: "name", Value: "item"}, {Key: "stock", Value: 10}}
		docs = append(docs, doc)
		batch = append(batch, document(t, doc))
	}
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"count", msgBody(document(t, bson.D{{Key: "count", Value: "items"}, {Key: "$db", Value: "shop"}}))},
		{"inline7", msgBody(document(t, bson.D{{Key: "insert", Value: "items"}, {Key: "$db", Value: "shop"}, {Key: "documents", Value: docs[:7]}}))},
		{"inline100", msgBody(document(t, bson.D{{Key: "insert", Value: "items"}, {Key: "$db", Value: "shop"}, {Key: "documents", Value: docs}}))},
		{"sequence100", append(msgBody(prefix), sequence("documents", batch...)...)},
	} {
		pkt := frame(OP_MSG, tc.body)
		var conn bytes.Buffer
		const n = 256
		times := testing.Benchmark(func(b *testing.B) {
			b.StopTimer()
			for left := b.N; left > 0; left -= n {
				for range min(left, n) {
					mt.AddMockResponses(result)
				}
				b.StartTimer()
				for range min(left, n) {
					conn.Reset()
					if !server.OnMessage(&conn, pkt) || !commandSucceeded(bson.Raw(conn.Bytes()[21:])) {
						b.Fatal("invalid command result")
					}
				}
				b.StopTimer()
				mt.ClearEvents()
			}
		})
		t.Logf("%s %d ns/op %d bytes/op %d allocs/op", tc.name, times.NsPerOp(), times.AllocedBytesPerOp(), times.AllocsPerOp())
	}
}
