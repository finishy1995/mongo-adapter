package mirror

import (
	"strings"

	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

// Only retry a documented, narrowly identifiable version change. A repaired
// result must still compare equal to the original reply. Never copy documents
// from the source, issue a compensating upsert or replay a partially applied write.
func repair(cmd protocol.MirrorCommand, source, target bson.Raw, diff string) (protocol.MirrorCommand, string) {
	var doc bson.D
	if len(cmd.Parts) > 1 || bson.Unmarshal(cmd.BSON, &doc) != nil {
		return cmd, ""
	}
	var rule string
	if cmd.Read {
		code, _ := target.Lookup("code").AsInt64OK()
		switch {
		case cmd.Name == "find" && diff == "command_error" && (code == 31249 || code == 31250):
			if repairProjection(doc) {
				rule = "projection_path_collision"
			}
		case diff == "result_count" || diff == "result_content" || diff == "n":
			if repairNullRead(cmd.Name, doc) {
				rule = "null_matches_undefined"
			}
		}
	} else if (diff == "n" || diff == "nModified" || diff == "value" || diff == "lastErrorObject.n") && repairMissedWrite(cmd.Name, doc, source, target) {
		rule = "null_missed_single_write"
	}
	if rule == "" {
		return cmd, ""
	}
	rewritten, err := bson.Marshal(doc)
	if err != nil {
		return cmd, ""
	}
	cmd.BSON = rewritten
	cmd.Parts = nil
	return cmd, rule
}

func field(doc bson.D, key string) *bson.E {
	for i := range doc {
		if doc[i].Key == key {
			return &doc[i]
		}
	}
	return nil
}

// Starting in 8.0 equality to null no longer includes BSON undefined. Keep
// all other predicates and only widen direct field predicates, never $expr,
// nested boolean expressions, dotted paths or literal payload documents.
func nullPredicate(value any) bool {
	if value == nil {
		return true
	}
	expr, ok := value.(bson.D)
	if !ok || len(expr) != 1 {
		return false
	}
	switch expr[0].Key {
	case "$eq":
		return expr[0].Value == nil
	case "$in":
		values, _ := expr[0].Value.(bson.A)
		for _, v := range values {
			if v == nil {
				return true
			}
		}
	}
	return false
}

func undefined(key string) bson.D {
	return bson.D{{Key: key, Value: bson.D{{Key: "$type", Value: "undefined"}}}}
}

func repairNullRead(name string, doc bson.D) bool {
	var predicate *bson.E
	switch name {
	case "find":
		predicate = field(doc, "filter")
	case "count", "distinct":
		predicate = field(doc, "query")
	case "aggregate":
		pipeline := field(doc, "pipeline")
		if pipeline == nil {
			return false
		}
		stages, _ := pipeline.Value.(bson.A)
		if len(stages) == 0 {
			return false
		}
		stage, _ := stages[0].(bson.D)
		predicate = field(stage, "$match")
	}
	if predicate == nil {
		return false
	}
	filter, _ := predicate.Value.(bson.D)
	var terms bson.A
	changed := false
	for _, term := range filter {
		if strings.HasPrefix(term.Key, "$") {
			return false
		}
		if !strings.Contains(term.Key, ".") && nullPredicate(term.Value) {
			terms = append(terms, bson.D{{Key: "$or", Value: bson.A{bson.D{term}, undefined(term.Key)}}})
			changed = true
		} else {
			terms = append(terms, bson.D{term})
		}
	}
	if changed {
		predicate.Value = bson.D{{Key: "$and", Value: terms}}
	}
	return changed
}

// Before 4.4 the later of a parent/child projection pair won. Restrict the
// rewrite to one simple inclusion pair with an optional _id selector.
func repairProjection(doc bson.D) bool {
	p := field(doc, "projection")
	if p == nil {
		return false
	}
	proj, _ := p.Value.(bson.D)
	var paths []int
	for i, e := range proj {
		if e.Key == "_id" {
			switch e.Value {
			case int32(0), int32(1), int64(0), int64(1), true, false:
			default:
				return false
			}
			continue
		}
		if strings.Contains(e.Key, "$") || !(e.Value == int32(1) || e.Value == int64(1) || e.Value == true) {
			return false
		}
		paths = append(paths, i)
	}
	if len(paths) != 2 {
		return false
	}
	a, b := proj[paths[0]].Key, proj[paths[1]].Key
	if !strings.HasPrefix(a, b+".") && !strings.HasPrefix(b, a+".") {
		return false
	}
	p.Value = append(proj[:paths[0]], proj[paths[0]+1:]...)
	return true
}

// Re-issue a mutation only after a definitive zero match. The correction
// narrows the selector to a single explicit _id AND the exact legacy BSON type.
func repairMissedWrite(name string, doc bson.D, source, target bson.Raw) bool {
	for _, result := range []bson.Raw{source, target} {
		if ok, valid := result.Lookup("ok").AsInt64OK(); !valid || ok != 1 {
			return false
		}
		for _, key := range []string{"writeErrors", "writeConcernError", "upserted"} {
			if result.Lookup(key).Type != 0 {
				return false
			}
		}
	}
	scope := doc
	query := "q"
	path := []string{"n"}
	switch name {
	case "update", "delete":
		batch := field(doc, name+"s")
		if batch == nil {
			return false
		}
		ops, _ := batch.Value.(bson.A)
		if len(ops) != 1 {
			return false
		}
		scope, _ = ops[0].(bson.D)
		if name == "delete" {
			limit := field(scope, "limit")
			if limit == nil || (limit.Value != int32(1) && limit.Value != int64(1)) {
				return false
			}
		}
		if n, valid := target.Lookup("nModified").AsInt64OK(); n != 0 || name == "update" && !valid {
			return false
		}
	case "findAndModify", "findandmodify":
		query = "query"
		path = []string{"lastErrorObject", "n"}
		if source.Lookup("lastErrorObject", "upserted").Type != 0 || target.Lookup("lastErrorObject", "upserted").Type != 0 ||
			target.Lookup("value").Type != bson.TypeNull {
			return false
		}
		if updated, _ := target.Lookup("lastErrorObject", "updatedExisting").BooleanOK(); updated {
			return false
		}
	default:
		return false
	}
	n, ok := source.Lookup(path...).AsInt64OK()
	m, valid := target.Lookup(path...).AsInt64OK()
	if !ok || !valid || n != 1 || m != 0 {
		return false
	}
	for _, fields := range []bson.D{doc, scope} {
		seen := make(map[string]bool)
		for _, e := range fields {
			if seen[e.Key] {
				return false
			}
			seen[e.Key] = true
			switch e.Key {
			case "multi", "upsert":
				if e.Value != false {
					return false
				}
			case "collation", "arrayFilters":
				return false
			}
		}
	}
	q := field(scope, query)
	if q == nil {
		return false
	}
	filter, _ := q.Value.(bson.D)
	if len(filter) != 2 {
		return false
	}
	id := field(filter, "_id")
	if id == nil {
		return false
	}
	switch id.Value.(type) {
	case int32, int64, string, primitive.ObjectID, primitive.Binary:
	default:
		return false
	}
	for i, e := range filter {
		if e.Key != "_id" && !strings.ContainsAny(e.Key, ".$") && e.Value == nil {
			filter[i] = undefined(e.Key)[0]
			return true
		}
	}
	return false
}
