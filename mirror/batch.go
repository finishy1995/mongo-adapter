package mirror

import (
	"context"

	"finishy1995/mongo-adapter/protocol"
	"go.mongodb.org/mongo-driver/bson"
)

// Each chunk has its own pre-dispatch retries. A later failure must never
// replay an earlier successful chunk. Restore original bulk operation indexes
// before comparing the synthesized result with the unmodified primary reply.
func (v *Verifier) writeBatch(ctx context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, bool) {
	parts := cmd.Parts
	cmd.Parts = nil
	ordered, explicit := cmd.BSON.Lookup("ordered").BooleanOK()
	var n, modified int64
	out := bson.M{"ok": 1}
	var writeErrors, upserts bson.A
	for _, part := range parts {
		cmd.BSON = part.BSON
		result, uncertain, failed := v.attemptPart(ctx, cmd, part.Offset != 0)
		if failed {
			return nil, uncertain || part.Offset != 0, true
		}
		if ok, _ := result.Lookup("ok").AsInt64OK(); ok != 1 {
			return result, false, false
		}
		matched, _ := result.Lookup("n").AsInt64OK()
		n += matched
		if m, ok := result.Lookup("nModified").AsInt64OK(); ok {
			modified += m
			out["nModified"] = modified
		}
		writeErrors = appendEntries(writeErrors, result.Lookup("writeErrors"), part.Offset, "code")
		upserts = appendEntries(upserts, result.Lookup("upserted"), part.Offset, "_id")
		if concern := result.Lookup("writeConcernError"); concern.Type != 0 {
			out["writeConcernError"] = concern
			break
		}
		if (!explicit || ordered) && len(writeErrors) > 0 {
			break
		}
	}
	out["n"] = n
	if len(writeErrors) != 0 {
		out["writeErrors"] = writeErrors
	}
	if len(upserts) != 0 {
		out["upserted"] = upserts
	}
	result, err := bson.Marshal(out)
	return result, false, err != nil
}

func appendEntries(dst bson.A, a bson.RawValue, offset int, field string) bson.A {
	array, ok := a.ArrayOK()
	if !ok {
		return dst
	}
	values, _ := array.Values()
	for _, v := range values {
		doc, _ := v.DocumentOK()
		index, _ := doc.Lookup("index").AsInt64OK()
		dst = append(dst, bson.M{"index": index + int64(offset), field: doc.Lookup(field)})
	}
	return dst
}
