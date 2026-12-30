package protocol

import (
	"bytes"
	"encoding/binary"
	"strings"

	"go.mongodb.org/mongo-driver/bson"
)

// CommandName inspects only the command envelope on the event loop. In
// particular, authentication exchanges must never enter the mirror queue.
// A name is a hint only. DecodeMirror checks the actual command again.
func CommandName(frame []byte) (string, bool) {
	if len(frame) < HeaderSize+4 {
		return "", false
	}
	op := int32(binary.LittleEndian.Uint32(frame[12:]))
	flags := binary.LittleEndian.Uint32(frame[HeaderSize:])
	body := frame[HeaderSize+4:]
	switch op {
	case OP_GET_MORE:
		return "getMore", true
	case OP_QUERY:
		i := bytes.IndexByte(body, 0)
		if i < 0 || len(body) < i+9 {
			return "", false
		}
		if !bytes.HasSuffix(body[:i], []byte(".$cmd")) {
			return "find", true
		}
		body = body[i+9:]
	case OP_MSG:
		if flags&2 != 0 {
			return "", false // moreToCome, no acknowledgement
		}
		for len(body) >= 5 && body[0] == 1 {
			n := int(binary.LittleEndian.Uint32(body[1:]))
			if n < 5 || n >= len(body) {
				return "", false
			}
			body = body[1+n:]
		}
		if len(body) == 0 || body[0] != 0 {
			return "", false
		}
		body = body[1:]
	default:
		return "", false
	}
	if len(body) < 7 {
		return "", false
	}
	i := bytes.IndexByte(body[5:min(len(body), 70)], 0)
	if i <= 0 {
		return "", false
	}
	key := body[5 : 5+i]
	// Old clients can wrap an OP_QUERY handshake in a $query envelope.
	// Only unwrap discovery here. The replay decoder does not unwrap CRUD.
	if op == OP_QUERY && body[4] == byte(bson.TypeEmbeddedDocument) &&
		(string(key) == "$query" || string(key) == "query") {
		wrapped := body[6+i:]
		if len(wrapped) >= 7 {
			if n := bytes.IndexByte(wrapped[5:min(len(wrapped), 70)], 0); n > 0 {
				if name := string(wrapped[5 : 5+n]); IsHandshake(name) {
					return name, true
				}
			}
		}
	}
	return string(key), true
}

// MirrorRead returns whether the command is read-only and on the allowlist.
// Keep admin, auth, session, cursor and DDL commands off the target.
func MirrorRead(name string) (read, supported bool) {
	switch name {
	case "find", "count", "distinct", "getMore", "killCursors", "aggregate":
		return true, true
	case "insert", "update", "delete", "findAndModify", "findandmodify":
		return false, true
	}
	return false, false
}

type WritePart struct {
	Offset int
	BSON   bson.Raw
}

type MirrorCommand struct {
	Database string
	Name     string
	BSON     bson.Raw
	Read     bool
	Sorted   bool
	// A complete, unprojected point read can expose a data drift directly.
	PointRead bool
	// Large OP_MSG sequences must fit the inline array limit of RunCommand.
	Parts []WritePart
}

// DecodeMirror runs off the event loop on owned frames. Only the shadow
// command is translated. Never transfer a session or clock between clusters.
func DecodeMirror(frame, reply []byte) (MirrorCommand, bson.Raw, string) {
	var cmd MirrorCommand
	if len(frame) < HeaderSize || len(reply) < HeaderSize || !bytes.Equal(frame[4:8], reply[8:12]) {
		return cmd, nil, "invalid_pair"
	}
	req, err := decodeCommand(int32(binary.LittleEndian.Uint32(frame[12:])), frame[HeaderSize:])
	if err != nil || req.noReply || req.exhaust {
		return cmd, nil, "unsupported_request"
	}
	cmd.Name = req.doc[0].Key
	read, supported := MirrorRead(cmd.Name)
	if !supported {
		return cmd, nil, "unsupported_command"
	}
	cmd.Read = read
	cmd.Database = getDBFromD(req.doc)
	if cmd.Database == "local" || cmd.Database == "config" || cmd.Database == "admin" {
		return cmd, nil, "reserved_database"
	}
	for _, field := range []string{"autocommit", "startTransaction", "txnNumber", "stmtId", "stmtIds"} {
		if _, ok := getValueFromD(req.doc, field); ok {
			return cmd, nil, "transaction_or_retryable_write"
		}
	}
	doc := commandDocument(req.doc)
	// Inline array keys may add seven bytes per document (up to 100,000).
	if !cmd.Read && len(frame) > maxDocumentSize-700000 {
		cmd.Parts = splitWrite(doc, maxCommandSize)
	}
	if len(cmd.Parts) != 0 {
		cmd.BSON = cmd.Parts[0].BSON
	} else {
		cmd.BSON, err = bson.Marshal(doc)
	}
	if err != nil || len(cmd.BSON) > maxCommandSize {
		return cmd, nil, "command_size"
	}
	if n, ok := cmd.BSON.Lookup("writeConcern", "w").AsInt64OK(); ok && n == 0 {
		return cmd, nil, "unacknowledged"
	}
	for _, key := range []string{"afterClusterTime", "atClusterTime"} {
		if cmd.BSON.Lookup("readConcern", key).Type != 0 {
			return cmd, nil, "cluster_time"
		}
	}
	if cmd.Name == "aggregate" {
		sorted, reason := aggregateOrder(cmd.BSON)
		if reason != "" {
			return cmd, nil, reason
		}
		cmd.Sorted = sorted
	}
	if cmd.Name == "find" {
		cmd.Sorted = cmd.BSON.Lookup("sort", "_id").Type != 0
		if cmd.BSON.Lookup("tailable").Type != 0 || cmd.BSON.Lookup("awaitData").Type != 0 {
			return cmd, nil, "streaming_read"
		}
		filter, _ := cmd.BSON.Lookup("filter").DocumentOK()
		fields, _ := filter.Elements()
		id := filter.Lookup("_id")
		point := len(fields) == 1 && id.Type != 0 && id.Type != bson.TypeEmbeddedDocument &&
			id.Type != bson.TypeArray && id.Type != bson.TypeRegex
		cmd.PointRead = point && cmd.BSON.Lookup("projection").Type == 0 && cmd.BSON.Lookup("skip").Type == 0
		if cmd.BSON.Lookup("sort", "_id").Type == 0 && !point {
			for _, key := range []string{"skip", "limit"} {
				if n, _ := cmd.BSON.Lookup(key).AsInt64OK(); n != 0 {
					return cmd, nil, "unstable_page"
				}
			}
		}
	}
	source := ReplyDocument(reply, req.legacyCursor)
	if len(source) == 0 || source.Validate() != nil || source.Lookup("ok").Type == 0 {
		return cmd, nil, "unsupported_reply"
	}
	// Never replay a command rejected by the source with different credentials.
	if !commandOK(source) {
		return cmd, nil, "source_rejected"
	}
	return cmd, source, ""
}

// AcceptedReply includes partially successful batches. Commands rejected by
// the source are never dispatched to the target.
func AcceptedReply(frame []byte) bool { return commandOK(ReplyDocument(frame, false)) }

// ReplyDocument understands OP_MSG, OP_QUERY command replies and single-batch
// collection OP_REPLY. Non-command legacy replies need a cursor envelope.
func ReplyDocument(frame []byte, legacy bool) bson.Raw {
	if len(frame) < HeaderSize+5 {
		return nil
	}
	p := frame[HeaderSize:]
	switch int32(binary.LittleEndian.Uint32(frame[12:])) {
	case OP_MSG:
		if legacy || p[4] != 0 || binary.LittleEndian.Uint32(p)&0xffff != 0 {
			return nil
		}
		return p[5:]
	case OP_REPLY:
		if len(p) < 20 || binary.LittleEndian.Uint32(p)&3 != 0 {
			return nil
		}
		n := int(binary.LittleEndian.Uint32(p[16:]))
		if !legacy {
			if n == 1 {
				return p[20:]
			}
			return nil
		}
		buf := bytes.NewBuffer(p[20:])
		batch := make([]bson.Raw, 0, min(n, 128))
		for buf.Len() > 0 {
			doc, err := readBSONBytes(buf)
			if err != nil || doc.Validate() != nil || len(batch) >= n {
				return nil
			}
			batch = append(batch, doc)
		}
		if len(batch) != n {
			return nil
		}
		return encodeReply(bson.M{"ok": 1, "cursor": bson.M{
			"id": int64(binary.LittleEndian.Uint64(p[4:])), "firstBatch": batch,
		}})
	}
	return nil
}

// Restrict replay to finite read-only pipelines. In particular, executing
// $out or $merge again during a consistency recheck would mutate the target.
func aggregateOrder(raw bson.Raw) (bool, string) {
	return checkAggregate(raw, true)
}

func checkAggregate(raw bson.Raw, compare bool) (bool, string) {
	if raw.Lookup("aggregate").Type != bson.TypeString || raw.Lookup("explain").Type != 0 {
		return false, "unsupported_aggregate"
	}
	pipeline, ok := raw.Lookup("pipeline").ArrayOK()
	if !ok {
		return false, "invalid_pipeline"
	}
	stages, err := pipeline.Values()
	if err != nil {
		return false, "invalid_pipeline"
	}
	// A write stage can follow an otherwise unsupported stage.
	for _, value := range stages {
		stage, _ := value.DocumentOK()
		if stage.Lookup("$out").Type != 0 || stage.Lookup("$merge").Type != 0 {
			return false, "write_pipeline"
		}
	}
	sorted := false
	for _, value := range stages {
		stage, _ := value.DocumentOK()
		fields, err := stage.Elements()
		if err != nil || len(fields) != 1 {
			return false, "invalid_pipeline"
		}
		switch fields[0].Key() {
		case "$sort":
			sorted = stage.Lookup("$sort", "_id").Type != 0
		case "$group", "$count", "$sortByCount", "$bucket", "$bucketAuto":
			sorted = false
		case "$skip", "$limit":
			if compare && !sorted {
				return false, "unstable_page"
			}
		case "$match", "$project", "$addFields", "$set", "$unset", "$replaceRoot", "$replaceWith", "$unwind", "$lookup", "$facet":
		default:
			return false, "unsupported_stage"
		}
	}
	return sorted, ""
}

func IsHandshake(name string) bool {
	return strings.EqualFold(name, "ismaster") || strings.EqualFold(name, "hello")
}

// splitWrite is used only for OP_MSG document sequences. The normal driver
// path advertises smaller limits, but the raw relay must preserve the primary's
// advertised size. Prepare all chunks before dispatching the first write.
func splitWrite(doc bson.D, limit int) []WritePart {
	i := len(doc) - 1
	docs, ok := doc[i].Value.([]bson.Raw)
	if !ok || len(docs) < 2 {
		return nil
	}
	chunk := append(bson.D(nil), doc...)
	chunk[i].Value = []bson.Raw{}
	base, err := bson.Marshal(chunk)
	if err != nil {
		return nil
	}
	var parts []WritePart
	for start := 0; start < len(docs); {
		end, size := start, len(base)
		// At most five decimal digits per key (the decoder caps at 100k).
		for end < len(docs) && size+len(docs[end])+7 <= limit {
			size += len(docs[end]) + 7
			end++
		}
		if start == end {
			return nil
		}
		chunk[i].Value = docs[start:end]
		data, err := bson.Marshal(chunk)
		if err != nil || len(data) > limit {
			return nil
		}
		parts = append(parts, WritePart{Offset: start, BSON: data})
		start = end
	}
	return parts
}
