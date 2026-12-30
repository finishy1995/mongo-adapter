package protocol

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"strings"

	"go.mongodb.org/mongo-driver/bson"
)

// Old PyMongo clients use these opcodes for w=0 writes and raw/exhaust reads.
// MongoDB 8.0 needs the equivalent command.
func legacyRequest(op int32, flags uint32, namespace string, buf *bytes.Buffer) (request, error) {
	database, collection, ok := strings.Cut(namespace, ".")
	if !ok || database == "" || collection == "" || collection == "$cmd" {
		return request{}, errors.New("invalid collection namespace")
	}
	var req request
	switch op {
	case OP_QUERY:
		var err error
		req.doc, err = legacyFind(collection, flags, buf)
		if err != nil {
			return request{}, err
		}
		req.legacyCursor = true
		req.exhaust = flags&64 != 0
	case OP_GET_MORE:
		if flags != 0 || buf.Len() != 12 {
			return request{}, errors.New("invalid OP_GET_MORE")
		}
		size := int32(binary.LittleEndian.Uint32(buf.Next(4)))
		id := int64(binary.LittleEndian.Uint64(buf.Next(8)))
		if size < 0 || id == 0 {
			return request{}, errors.New("invalid getMore parameters")
		}
		req.doc = getMore(collection, id, size)
		req.legacyCursor = true
	default:
		var err error
		req.doc, err = legacyWrite(op, collection, flags, buf)
		if err != nil {
			return request{}, err
		}
		// OP_INSERT may be immediately followed by getLastError. Obtain
		// the result without sending a reply to the write itself.
		req.doc = append(req.doc, bson.E{Key: "writeConcern", Value: bson.D{{Key: "w", Value: 1}}})
		req.noReply = true
	}
	req.doc = append(req.doc, bson.E{Key: "$db", Value: database})
	return req, nil
}

func legacyWrite(op int32, collection string, flags uint32, buf *bytes.Buffer) (bson.D, error) {
	// Only OP_INSERT has flags before the namespace. For the other two
	// opcodes those first four bytes are reserved and must be zero.
	if op != OP_INSERT {
		if flags != 0 || buf.Len() < 4 {
			return nil, errors.New("invalid legacy write header")
		}
		flags = binary.LittleEndian.Uint32(buf.Next(4))
	}
	docs, err := readDocuments(buf)
	if err != nil {
		return nil, err
	}
	switch {
	case op == OP_INSERT && flags <= 1 && len(docs) > 0:
		return bson.D{
			{Key: "insert", Value: collection}, {Key: "ordered", Value: flags&1 == 0},
			{Key: "documents", Value: docs},
		}, nil
	case op == OP_UPDATE && flags <= 3 && len(docs) == 2:
		update := bson.D{
			{Key: "q", Value: docs[0]}, {Key: "u", Value: docs[1]},
			{Key: "upsert", Value: flags&1 != 0}, {Key: "multi", Value: flags&2 != 0},
		}
		return bson.D{{Key: "update", Value: collection}, {Key: "updates", Value: bson.A{update}}}, nil
	case op == OP_DELETE && flags <= 1 && len(docs) == 1:
		del := bson.D{{Key: "q", Value: docs[0]}, {Key: "limit", Value: int32(flags)}}
		return bson.D{{Key: "delete", Value: collection}, {Key: "deletes", Value: bson.A{del}}}, nil
	default:
		return nil, errors.New("invalid legacy write flags or document count")
	}
}

var findModifiers = map[string]string{
	"$query": "filter", "$orderby": "sort", "$hint": "hint", "$comment": "comment",
	"$min": "min", "$max": "max", "$maxTimeMS": "maxTimeMS", "$returnKey": "returnKey",
	"$showDiskLoc": "showRecordId",
}

func legacyFind(collection string, flags uint32, buf *bytes.Buffer) (bson.D, error) {
	// Permit secondaryOk, noCursorTimeout, exhaust and partial results.
	if flags & ^uint32(4|16|64|128) != 0 || buf.Len() < 8 {
		return nil, errors.New("invalid legacy find flags or header")
	}
	skip := int32(binary.LittleEndian.Uint32(buf.Next(4)))
	n := int32(binary.LittleEndian.Uint32(buf.Next(4)))
	if skip < 0 || n == -1<<31 {
		return nil, errors.New("invalid legacy find range")
	}
	raw, err := readBSONBytes(buf)
	if err != nil {
		return nil, err
	}
	var query bson.D
	if err := bson.Unmarshal(raw, &query); err != nil {
		return nil, err
	}
	cmd := bson.D{{Key: "find", Value: collection}}
	if _, wrapped := getValueFromD(query, "$query"); wrapped {
		for _, e := range query {
			key, ok := findModifiers[e.Key]
			if !ok {
				return nil, errors.New("unsupported legacy find modifier")
			}
			cmd = append(cmd, bson.E{Key: key, Value: e.Value})
		}
	} else {
		cmd = append(cmd, bson.E{Key: "filter", Value: raw})
	}
	if buf.Len() > 0 {
		fields, err := readBSONBytes(buf)
		if err != nil || fields.Validate() != nil || buf.Len() > 0 {
			return nil, errors.New("invalid legacy projection")
		}
		cmd = append(cmd, bson.E{Key: "projection", Value: fields})
	}
	if skip != 0 {
		cmd = append(cmd, bson.E{Key: "skip", Value: skip})
	}
	if n < 0 || n == 1 {
		cmd = append(cmd, bson.E{Key: "singleBatch", Value: true})
		if n < 0 {
			n = -n
		}
	}
	if n > 0 {
		cmd = append(cmd, bson.E{Key: "batchSize", Value: n})
	}
	if flags&16 != 0 {
		cmd = append(cmd, bson.E{Key: "noCursorTimeout", Value: true})
	}
	if flags&128 != 0 {
		cmd = append(cmd, bson.E{Key: "allowPartialResults", Value: true})
	}
	return cmd, nil
}

func getMore(collection string, id int64, size int32) bson.D {
	doc := bson.D{{Key: "getMore", Value: id}, {Key: "collection", Value: collection}}
	if size > 0 {
		doc = append(doc, bson.E{Key: "batchSize", Value: size})
	}
	return doc
}

// A legacy ordered bulk can send OP_INSERT and getLastError in one TCP read.
// Keep only the status for the immediately following command on this socket.
type lastWrite struct {
	n, code int32
	err     string
}

type connectionContext interface {
	Context() any
	SetContext(any)
}

func forward(ctx context.Context, c connectionContext, op int32, doc bson.D) (bson.Raw, error) {
	if c == nil {
		return handleCommand(ctx, doc)
	}
	if last, ok := c.Context().(lastWrite); ok {
		c.SetContext(nil)
		if op == OP_QUERY && strings.EqualFold(doc[0].Key, "getLastError") {
			for _, e := range doc[1:] {
				if e.Key != "$db" && !(e.Key == "w" && e.Value == int32(1)) {
					return encodeReply(bson.M{"ok": 0, "errmsg": "unsupported getLastError option"}), nil
				}
			}
			if last.err != "" {
				return encodeReply(bson.M{"ok": 1, "n": last.n, "err": last.err, "code": last.code}), nil
			}
			return encodeReply(bson.M{"ok": 1, "n": last.n, "err": nil}), nil
		}
	}
	result, err := handleCommand(ctx, doc)
	if op == OP_INSERT || op == OP_UPDATE || op == OP_DELETE {
		n, _ := result.Lookup("n").AsInt64OK()
		last := lastWrite{n: int32(n)}
		if !commandSucceeded(result) {
			failure := result
			if e, ok := result.Lookup("writeErrors", "0").DocumentOK(); ok {
				failure = e
			} else if e, ok := result.Lookup("writeConcernError").DocumentOK(); ok {
				failure = e
			}
			last.code, _ = failure.Lookup("code").Int32OK()
			last.err, _ = failure.Lookup("errmsg").StringValueOK()
			if last.err == "" {
				last.err = "write failed"
			}
		}
		c.SetContext(last)
	}
	return result, err
}
