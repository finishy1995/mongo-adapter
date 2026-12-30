package protocol

import (
	"context"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

// ExhaustCursor holds only the routing information needed to fetch another
// legacy OP_REPLY. It never retains the client frame or the previous batch.
type ExhaustCursor struct {
	client                  *mongo.Client
	database, collection    string
	requestID, size, offset int32
	id                      int64
}

func cursorReplyOn(ctx context.Context, state connectionContext, requestID int32, req request, result bson.Raw) ([]byte, bool) {
	cursor := &ExhaustCursor{client: clientFor(ctx), requestID: requestID, database: getDBFromD(req.doc)}
	cursor.collection, _ = req.doc[0].Value.(string)
	if req.doc[0].Key == "getMore" {
		cursor.collection = req.doc[1].Value.(string)
	}
	frame := cursor.frame(result)
	if frame == nil {
		cursor.Close()
		return nil, false
	}
	if !req.exhaust || cursor.id == 0 {
		return frame, false
	}
	size, _ := getValueFromD(req.doc, "batchSize")
	cursor.size, _ = size.(int32)
	// gnet resumes the stream on subsequent event-loop turns.
	if state == nil {
		cursor.Close()
		return nil, false
	}
	state.SetContext(cursor)
	return frame, true
}

func (c *ExhaustCursor) frame(result bson.Raw) []byte {
	if !commandSucceeded(result) {
		c.id = 0
		code, _ := result.Lookup("code").AsInt64OK()
		if code == 43 { // CursorNotFound
			return replyFrame(c.requestID, OpReply{ResponseFlags: 1}, nil)
		}
		msg, _ := result.Lookup("errmsg").StringValueOK()
		doc := encodeReply(bson.M{"$err": msg, "code": int32(code)})
		return replyFrame(c.requestID, OpReply{ResponseFlags: 2}, []bson.Raw{doc})
	}
	var batch struct {
		ID                    int64
		FirstBatch, NextBatch []bson.Raw
	}
	if err := result.Lookup("cursor").Unmarshal(&batch); err != nil {
		return nil
	}
	docs := batch.FirstBatch
	if docs == nil {
		docs = batch.NextBatch
	}
	if docs == nil {
		return nil
	}
	c.id = batch.ID
	reply := OpReply{CursorID: c.id, StartingFrom: c.offset}
	c.offset += int32(len(docs))
	return replyFrame(c.requestID, reply, docs)
}

func (c *ExhaustCursor) nextFrame(ctx context.Context) []byte {
	cmd := append(getMore(c.collection, c.id, c.size), bson.E{Key: "$db", Value: c.database})
	if c.client != nil {
		ctx = WithClient(ctx, c.client)
	}
	result, _ := handleCommand(ctx, cmd)
	return c.frame(result)
}

// Next writes one more batch. A failed write must close the connection.
func (c *ExhaustCursor) Next(conn Conn) (more, ok bool) {
	frame := c.nextFrame(context.Background())
	return c.id != 0, frame != nil && writePacket(conn, frame)
}

// Close releases the upstream cursor when a client stops reading early.
func (c *ExhaustCursor) Close() {
	if c.id != 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if c.client != nil {
			ctx = WithClient(ctx, c.client)
		}
		handleCommand(ctx, bson.D{
			{Key: "killCursors", Value: c.collection}, {Key: "cursors", Value: bson.A{c.id}},
			{Key: "$db", Value: c.database},
		})
		c.id = 0
	}
}
