package protocol

import (
	"encoding/binary"
	"strconv"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/bsontype"
	"go.mongodb.org/mongo-driver/x/bsonx/bsoncore"
)

// driverCommand builds ordered BSON for RunCommand without materializing
// nested filters, arrays or documents as Go values. A nil result selects the
// typed decoder, which handles special commands and reports invalid inputs.
func (e envelope) driverCommand() (bson.Raw, string, string) {
	if len(e.body) <= 5 {
		return nil, "", ""
	}
	database := e.database
	var name string
	var out bson.Raw
	var seenDB bool
	size := len(e.body)
	for _, seq := range e.sequences {
		size += len(seq.Key) + 7
		for _, raw := range seq.Value.([]bson.Raw) {
			size += len(raw) + 7 // type, at most five index digits and NUL
		}
	}
	for rest := e.body[4 : len(e.body)-1]; len(rest) != 0; {
		elem, after, ok := bsoncore.ReadElement(rest)
		if !ok || !validElement(elem, 0) {
			return nil, "", ""
		}
		key := elem.KeyBytes()
		if name == "" {
			name = string(key)
			if name == "" || name[0] == '$' || name == "lsid" || name == "getnonce" || IsHandshake(name) {
				return nil, "", ""
			}
			for _, seq := range e.sequences {
				if sequenceCommand[seq.Key] != name {
					return nil, "", ""
				}
			}
		}
		for _, seq := range e.sequences {
			if seq.Key == string(key) {
				return nil, "", ""
			}
		}
		if string(key) == "$db" && !seenDB {
			seenDB = true
			database, _ = elem.Value().StringValueOK()
		}
		if string(key) == "lsid" || len(key) > 0 && key[0] == '$' {
			if out == nil {
				out = make(bson.Raw, 0, size)
				out = append(out, e.body[:len(e.body)-1-len(rest)]...)
			}
		} else if out != nil {
			out = append(out, elem...)
		}
		rest = after
	}
	if database == "" {
		database = "admin"
	}
	if out == nil {
		if len(e.sequences) == 0 {
			return e.body, database, name
		}
		out = append(make(bson.Raw, 0, size), e.body[:len(e.body)-1]...)
	}
	// The driver accepts write arrays inline. Preserve the original command
	// order and append sequences in their original wire order.
	for _, seq := range e.sequences {
		idx, dst := bsoncore.AppendArrayElementStart(out, seq.Key)
		for i, raw := range seq.Value.([]bson.Raw) {
			dst = append(dst, byte(bsontype.EmbeddedDocument))
			dst = strconv.AppendInt(dst, int64(i), 10)
			dst = append(dst, 0)
			dst = append(dst, raw...)
		}
		out, _ = bsoncore.AppendArrayEnd(dst, idx)
	}
	out = append(out, 0)
	binary.LittleEndian.PutUint32(out, uint32(len(out)))
	return out, database, name
}

// ReadElement bounds the outer value, but does not validate nested BSON or
// the terminators of length-prefixed strings. Defer uncommon representations
// to the driver's typed decoder instead of guessing their internal layout.
func validElement(elem bsoncore.Element, depth int) bool {
	key, err := elem.KeyBytesErr()
	if err != nil {
		return false
	}
	v := elem[len(key)+2:]
	switch bsontype.Type(elem[0]) {
	case bsontype.Array, bsontype.EmbeddedDocument:
		if depth >= 100 || len(v) < 5 || v[len(v)-1] != 0 {
			return false
		}
		for rest := v[4 : len(v)-1]; len(rest) > 0; {
			next, after, ok := bsoncore.ReadElement(rest)
			if !ok || !validElement(next, depth+1) {
				return false
			}
			rest = after
		}
	case bsontype.String, bsontype.Symbol, bsontype.JavaScript:
		return len(v) >= 5 && v[len(v)-1] == 0
	case bsontype.Binary:
		return len(v) >= 5 && v[4] != 2
	case bsontype.Boolean:
		return v[0] <= 1
	case bsontype.CodeWithScope, bsontype.DBPointer:
		return false
	}
	return true
}
