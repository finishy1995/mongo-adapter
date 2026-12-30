// Package mirror verifies a best-effort, ordered copy of completed MongoDB
// operations against an independent target. Nothing here writes client replies.
package mirror

import (
	"bytes"
	"slices"

	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/bson"
)

// Compare the operation's contract, not the reply envelope (cluster clocks,
// server-generated cursor IDs, diagnostic strings, etc.).
func compare(cmd protocol.MirrorCommand, source, target bson.Raw) (reason string, comparable bool) {
	if target.Validate() != nil || target.Lookup("ok").Type == 0 {
		return "invalid_reply", false
	}
	ok := target.Lookup("ok")
	if yes, _ := ok.BooleanOK(); !yes {
		if n, _ := ok.AsInt64OK(); n != 1 {
			return "command_error", true
		}
	}
	switch cmd.Name {
	case "find", "aggregate":
		if id, valid := target.Lookup("cursor", "id").AsInt64OK(); !valid || id != 0 {
			return "open_cursor", false
		}
		return compareValues(source.Lookup("cursor", "firstBatch"), target.Lookup("cursor", "firstBatch"), cmd.Sorted)
	case "distinct":
		return compareValues(source.Lookup("values"), target.Lookup("values"), false)
	case "count":
		if source.Lookup("n").Type == 0 || target.Lookup("n").Type == 0 {
			return "invalid_count", false
		}
	case "findAndModify", "findandmodify":
		if !source.Lookup("value").Equal(target.Lookup("value")) {
			return "value", true
		}
		for _, field := range []string{"n", "updatedExisting", "upserted"} {
			if !equalField(source, target, "lastErrorObject", field) {
				return "lastErrorObject." + field, true
			}
		}
	}
	if !equalField(source, target, "writeConcernError", "code") {
		return "writeConcernError", true
	}
	for _, key := range []string{"writeErrors", "upserted"} {
		if !equalEntries(source.Lookup(key), target.Lookup(key), key) {
			return key, true
		}
	}
	for _, key := range []string{"n", "nModified"} {
		if !equalField(source, target, key) {
			return key, true
		}
	}
	return "", true
}

func equalField(a, b bson.Raw, path ...string) bool {
	x, y := a.Lookup(path...), b.Lookup(path...)
	if path[len(path)-1] != "upserted" {
		if n, ok := x.AsInt64OK(); ok {
			m, ok := y.AsInt64OK()
			return ok && n == m
		}
	}
	return x.Equal(y)
}

// Bulk write errors can appear in different orders. Match by operation index
// and error code (or the exact BSON type and value of the upserted _id).
func equalEntries(a, b bson.RawValue, key string) bool {
	if a.Type == 0 || b.Type == 0 {
		return a.Type == b.Type
	}
	x, ok := a.ArrayOK()
	y, valid := b.ArrayOK()
	if !ok || !valid {
		return false
	}
	left, err1 := x.Values()
	right, err2 := y.Values()
	if err1 != nil || err2 != nil || len(left) != len(right) {
		return false
	}
	byIndex := make(map[int64]bson.Raw, len(left))
	for _, value := range left {
		doc, _ := value.DocumentOK()
		i, ok := doc.Lookup("index").AsInt64OK()
		if !ok {
			return false
		}
		byIndex[i] = doc
	}
	for _, value := range right {
		doc, _ := value.DocumentOK()
		i, ok := doc.Lookup("index").AsInt64OK()
		other := byIndex[i]
		if !ok || other == nil || (key == "writeErrors" && !equalField(doc, other, "code")) ||
			(key == "upserted" && !doc.Lookup("_id").Equal(other.Lookup("_id"))) {
			return false
		}
		delete(byIndex, i)
	}
	return true
}

func compareValues(a, b bson.RawValue, ordered bool) (string, bool) {
	x, ok := a.ArrayOK()
	y, valid := b.ArrayOK()
	if !ok || !valid {
		return "invalid_batch", false
	}
	if bytes.Equal(x, y) {
		return "", true
	}
	left, err1 := x.Values()
	right, err2 := y.Values()
	if err1 != nil || err2 != nil {
		return "invalid_batch", false
	}
	if len(left) != len(right) {
		return "result_count", true
	}
	if !ordered {
		// Compare multisets without discarding duplicates, BSON types or the
		// internal field order of embedded documents.
		order := func(i, j bson.RawValue) int {
			if i.Type != j.Type {
				return int(i.Type) - int(j.Type)
			}
			return bytes.Compare(i.Value, j.Value)
		}
		slices.SortFunc(left, order)
		slices.SortFunc(right, order)
	}
	for i, v := range left {
		if !v.Equal(right[i]) {
			return "result_content", true
		}
	}
	return "", true
}
