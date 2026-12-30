package protocol

import "go.mongodb.org/mongo-driver/bson"

// ExhaustCursor holds only the routing information needed to fetch another
// legacy OP_REPLY. It never retains the client frame or the previous batch.
type ExhaustCursor struct {
	database, collection    string
	requestID, size, offset int32
	id                      int64
}

func sendCursorReply(conn Conn, requestID int32, req request, result bson.Raw) bool {
	cursor := &ExhaustCursor{requestID: requestID, database: getDBFromD(req.doc)}
	cursor.collection, _ = req.doc[0].Value.(string)
	if req.doc[0].Key == "getMore" {
		cursor.collection = req.doc[1].Value.(string)
	}
	if !cursor.send(conn, result) {
		cursor.Close()
		return false
	}
	if !req.exhaust || cursor.id == 0 {
		return true
	}
	size, _ := getValueFromD(req.doc, "batchSize")
	cursor.size, _ = size.(int32)
	// gnet resumes the stream on subsequent event-loop turns.
	c, ok := conn.(connectionContext)
	if !ok {
		cursor.Close()
		return false
	}
	c.SetContext(cursor)
	return true
}

func (c *ExhaustCursor) send(conn Conn, result bson.Raw) bool {
	if !commandSucceeded(result) {
		c.id = 0
		code, _ := result.Lookup("code").AsInt64OK()
		if code == 43 { // CursorNotFound
			return writeReply(conn, c.requestID, OpReply{ResponseFlags: 1}, nil)
		}
		msg, _ := result.Lookup("errmsg").StringValueOK()
		doc := encodeReply(bson.M{"$err": msg, "code": int32(code)})
		return writeReply(conn, c.requestID, OpReply{ResponseFlags: 2}, []bson.Raw{doc})
	}
	var batch struct {
		ID                    int64
		FirstBatch, NextBatch []bson.Raw
	}
	if err := result.Lookup("cursor").Unmarshal(&batch); err != nil {
		return false
	}
	docs := batch.FirstBatch
	if docs == nil {
		docs = batch.NextBatch
	}
	if docs == nil {
		return false
	}
	c.id = batch.ID
	reply := OpReply{CursorID: c.id, StartingFrom: c.offset}
	c.offset += int32(len(docs))
	return writeReply(conn, c.requestID, reply, docs)
}

// Next writes one more batch. A failed write must close the connection.
func (c *ExhaustCursor) Next(conn Conn) (more, ok bool) {
	cmd := append(getMore(c.collection, c.id, c.size), bson.E{Key: "$db", Value: c.database})
	ok = c.send(conn, messageHandle(cmd))
	return c.id != 0, ok
}

// Close releases the upstream cursor when a client stops reading early.
func (c *ExhaustCursor) Close() {
	if c.id != 0 {
		messageHandle(bson.D{
			{Key: "killCursors", Value: c.collection}, {Key: "cursors", Value: bson.A{c.id}},
			{Key: "$db", Value: c.database},
		})
		c.id = 0
	}
}
