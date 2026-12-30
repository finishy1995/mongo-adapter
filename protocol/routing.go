package protocol

import (
	"bytes"
	"encoding/binary"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/bson"
)

// RoutedCommand owns its validated BSON. Session is only a cursor ownership
// key and never goes to the target.
type RoutedCommand struct {
	MirrorCommand
	Collection string
	Session    string
	Legacy     bool
	Op, ID     int32
	KillIDs    []int64
	LegacyKill []byte
}

// InspectCommand handles both driver commands and old collection opcodes.
// Unlike DecodeMirror it needs no reply and does not require stable pagination.
func InspectCommand(frame []byte) (RoutedCommand, bool) {
	var c RoutedCommand
	if len(frame) < HeaderSize+4 || len(frame) > MaxMessageSize || int(binary.LittleEndian.Uint32(frame)) != len(frame) {
		return c, false
	}
	c.ID = int32(binary.LittleEndian.Uint32(frame[4:]))
	c.Op = int32(binary.LittleEndian.Uint32(frame[12:]))
	if c.Op == OP_KILL_CURSORS {
		c.Name = "killCursors"
		return c, true
	}
	e, err := readEnvelope(c.Op, frame[HeaderSize:])
	if err != nil || e.noReply || e.exhaust || c.Op == OP_MSG && binary.LittleEndian.Uint32(frame[HeaderSize:])&(1<<16) != 0 {
		return c, false
	}
	c.Legacy = e.legacyCursor
	if e.body == nil {
		c.Name = e.doc[0].Key
		c.Database = getDBFromD(e.doc)
		c.BSON, err = bson.Marshal(commandDocument(e.doc))
		if err != nil {
			return c, false
		}
	} else {
		c.BSON, c.Database, c.Name = e.driverCommand()
		if c.BSON == nil {
			return c, false
		}
		// Duplicate command options must never make validation look at a
		// different pipeline, transaction or namespace from the server.
		fields, err := e.body.Elements()
		if err != nil {
			return c, false
		}
		seen := make(map[string]bool, len(fields))
		for _, f := range fields {
			k := f.Key()
			if seen[k] {
				return c, false
			}
			seen[k] = true
			switch k {
			case "$db":
				if e.database != "" && c.Database != e.database {
					return c, false
				}
			case "lsid":
				session, ok := f.Value().DocumentOK()
				if !ok || len(session) > 1024 {
					return c, false
				}
				c.Session = string(session)
			case "$readPreference":
				if mode, _ := e.body.Lookup(k, "mode").StringValueOK(); mode != "primary" && mode != "primaryPreferred" {
					return c, false
				}
			}
		}
	}
	var supported bool
	c.Read, supported = MirrorRead(c.Name)
	if !supported || len(c.BSON) > maxCommandSize || c.Database == "admin" || c.Database == "local" || c.Database == "config" {
		return c, false
	}
	key := c.Name
	if key == "getMore" {
		key = "collection"
	}
	c.Collection, _ = c.BSON.Lookup(key).StringValueOK()
	if c.Collection == "" || strings.HasPrefix(c.Collection, "system.") || strings.ContainsRune(c.Database, 0) || strings.ContainsRune(c.Collection, 0) {
		return c, false
	}
	// driverCommand can return the original body for legacy $cmd packets.
	// Modern reads already own the buffer after stripping $db and lsid.
	if len(e.body) > 0 && &c.BSON[0] == &e.body[0] {
		c.BSON = bytes.Clone(c.BSON)
	}
	return c, true
}

// CanServeRead excludes source-specific semantics. The driver supplies a
// different session and clock. Cursor continuations are handled separately.
func (c RoutedCommand) CanServeRead() bool {
	if !c.Read {
		return false
	}
	for _, key := range []string{"autocommit", "startTransaction", "txnNumber", "stmtId", "stmtIds", "writeConcern", "tailable", "awaitData", "exhaust", "noCursorTimeout", "explain"} {
		if c.BSON.Lookup(key).Type != 0 {
			return false
		}
	}
	if rc := c.BSON.Lookup("readConcern"); rc.Type != 0 {
		doc, ok := rc.DocumentOK()
		if !ok {
			return false
		}
		fields, err := doc.Elements()
		if err != nil {
			return false
		}
		for _, f := range fields {
			level, _ := f.Value().StringValueOK()
			if f.Key() != "level" || (level != "local" && level != "majority") {
				return false
			}
		}
	}
	switch c.Name {
	case "find", "count", "distinct":
		return true
	case "aggregate":
		_, reason := checkAggregate(c.BSON, false)
		return reason == "" && c.BSON.Lookup("cursor").Type == bson.TypeEmbeddedDocument
	}
	return false
}

// Only potentially mutating pipelines still need the write journal in split
// mode. Check stage keys, not arbitrary occurrences in literal documents.
func PotentialWritePipeline(frame []byte) bool {
	if !bytes.Contains(frame, []byte("$out\x00")) && !bytes.Contains(frame, []byte("$merge\x00")) {
		return false
	}
	c, ok := InspectCommand(frame)
	if !ok {
		return true
	}
	_, reason := aggregateOrder(c.BSON)
	return reason == "write_pipeline" || reason == "invalid_pipeline"
}

// ReadReply adapts a command response to the original client's wire opcode.
func (c RoutedCommand) ReadReply(doc bson.Raw, offset int32) []byte {
	if c.Legacy {
		return (&ExhaustCursor{requestID: c.ID, offset: offset}).frame(doc)
	}
	return responseFrame(c.ID, c.Op, doc)
}

// A pooled client may abandon several cursors from different servers in a
// single kill. Keep the original command and session on the legacy socket.
func (c *RoutedCommand) SplitKills(frame []byte, target func(int64) bool) bool {
	var legacy []int64
	add := func(id int64) {
		if target(id) {
			c.KillIDs = append(c.KillIDs, id)
		} else {
			legacy = append(legacy, id)
		}
	}
	if c.Op == OP_KILL_CURSORS {
		if len(frame) < 24 || binary.LittleEndian.Uint32(frame[16:]) != 0 || int(binary.LittleEndian.Uint32(frame[20:]))*8 != len(frame)-24 {
			return false
		}
		for rest := frame[24:]; len(rest) > 0; rest = rest[8:] {
			add(int64(binary.LittleEndian.Uint64(rest)))
		}
	} else {
		a, ok := c.BSON.Lookup("cursors").ArrayOK()
		if !ok {
			return false
		}
		values, err := a.Values()
		if err != nil {
			return false
		}
		for _, v := range values {
			id, ok := v.Int64OK()
			if !ok {
				return false
			}
			add(id)
		}
	}
	if len(c.KillIDs) == 0 {
		return false
	}
	if len(legacy) == 0 {
		return true
	}
	c.LegacyKill = c.KillRequest(frame, legacy)
	return c.LegacyKill != nil
}

// KillRequest restricts a validated kill to one owner's native IDs, retaining
// its original opcode, correlation ID, field order and session.
func (c RoutedCommand) KillRequest(frame []byte, ids []int64) []byte {
	if len(frame) < 24 {
		return nil
	}
	if c.Op == OP_KILL_CURSORS {
		out := bytes.Clone(frame[:24])
		for _, id := range ids {
			out = binary.LittleEndian.AppendUint64(out, uint64(id))
		}
		binary.LittleEndian.PutUint32(out[20:], uint32(len(ids)))
		binary.LittleEndian.PutUint32(out, uint32(len(out)))
		return out
	}
	e, err := readEnvelope(c.Op, frame[HeaderSize:])
	if err != nil {
		return nil
	}
	var d bson.D
	if bson.Unmarshal(e.body, &d) != nil {
		return nil
	}
	for i := range d {
		if d[i].Key == "cursors" {
			d[i].Value = ids
		}
	}
	b, err := bson.Marshal(d)
	if err != nil {
		return nil
	}
	start := len(frame) - len(e.body)
	if !bytes.Equal(frame[start:], e.body) {
		return nil
	}
	out := append(bytes.Clone(frame[:start]), b...)
	binary.LittleEndian.PutUint32(out, uint32(len(out)))
	return out
}

func MergeKills(legacy, target []byte) []byte {
	base, other := ReplyDocument(legacy, false), ReplyDocument(target, false)
	if !commandOK(base) {
		return legacy
	}
	var d bson.D
	if bson.Unmarshal(base, &d) != nil {
		return nil
	}
	for _, key := range []string{"cursorsKilled", "cursorsAlive", "cursorsNotFound", "cursorsUnknown"} {
		var extra bson.A
		if other.Lookup(key).Unmarshal(&extra) != nil {
			return nil
		}
		if len(extra) == 0 {
			continue
		}
		found := false
		for i := range d {
			if d[i].Key == key {
				old, _ := d[i].Value.(bson.A)
				d[i].Value = append(old, extra...)
				found = true
			}
		}
		if !found {
			d = append(d, bson.E{Key: key, Value: extra})
		}
	}
	raw, err := bson.Marshal(d)
	if err != nil {
		return nil
	}
	out := append(bytes.Clone(legacy[:len(legacy)-len(base)]), raw...)
	binary.LittleEndian.PutUint32(out, uint32(len(out)))
	return out
}

// CutoverSafe excludes operations whose transaction or authentication state
// cannot be transferred to another deployment. The writer gate treats every
// unclassified command as a potential mutation.
func CutoverSafe(frame []byte) bool {
	if len(frame) < HeaderSize+4 {
		return false
	}
	op := int32(binary.LittleEndian.Uint32(frame[12:]))
	if op == OP_KILL_CURSORS {
		return true
	}
	e, err := readEnvelope(op, frame[HeaderSize:])
	if err != nil {
		return false
	}
	if len(e.body) == 0 {
		return true
	}
	for _, key := range []string{"autocommit", "startTransaction", "txnNumber", "saslStart", "saslContinue", "authenticate", "speculativeAuthenticate", "commitTransaction", "abortTransaction"} {
		if e.body.Lookup(key).Type != 0 {
			return false
		}
	}
	return true
}

// CommandFailure is a local refusal before any upstream dispatch.
func (s *Server) CommandFailure(frame []byte, name string, code int32, message string) Response {
	if NoReply(frame) || len(frame) < HeaderSize {
		return Response{}
	}
	id := int32(binary.LittleEndian.Uint32(frame[4:]))
	op := int32(binary.LittleEndian.Uint32(frame[12:]))
	doc := encodeReply(bson.M{"ok": 0, "code": code, "errmsg": message})
	return s.WireResponse(name, time.Now(), responseFrame(id, op, doc), false)
}
