package mirror

import (
	"strings"

	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/bson"
)

// One entry per documented behavior change. Add a release-note link and
// positive/negative examples with every new rule. Matches are warnings,
// never authorization to rewrite, execute, retry or reject a command.
type compatibilityRule struct {
	id, version string
	wire        int32
	matches     func(protocol.RoutedCommand) bool
}

// An unknown endpoint or a rolling upgrade should not silently hide risks.
func (r compatibilityRule) crosses(source, target int32) bool {
	return source == 0 || target == 0 || (source < r.wire) != (target < r.wire)
}

var compatibilityRules = []compatibilityRule{
	// https://www.mongodb.com/docs/manual/reference/limits/#projection-restrictions
	{"projection_path_collision", "4.4", 9, func(c protocol.RoutedCommand) bool {
		fields, _ := projection(c).Elements()
		seen := make(map[string]bool, len(fields))
		for _, e := range fields {
			seen[e.Key()] = true
		}
		for path := range seen {
			for i := range path {
				if path[i] == '.' && seen[path[:i]] {
					return true
				}
			}
		}
		return false
	}},
	{"projection_field_restrictions", "4.4", 9, func(c protocol.RoutedCommand) bool {
		fields, _ := projection(c).Elements()
		for _, e := range fields {
			k := e.Key()
			if k == "" || strings.Contains(k, ".$.") || strings.HasPrefix(k, "$") && k != "$id" && k != "$ref" && k != "$db" {
				return true
			}
			if strings.HasSuffix(k, ".$") {
				doc, _ := e.Value().DocumentOK()
				if doc.Lookup("$slice").Type != 0 {
					return true
				}
			}
		}
		return false
	}},
	// https://www.mongodb.com/docs/manual/reference/operator/query/regex/#pcre-versus-javascript
	{"regex_engine_pcre2", "6.1", 18, func(c protocol.RoutedCommand) bool {
		return anyPredicate(c, func(k string, v bson.RawValue) bool {
			return k == "$regex" || v.Type == bson.TypeRegex
		})
	}},
	// https://www.mongodb.com/docs/manual/release-notes/8.0-compatibility/
	{"null_matches_undefined", "8.0", 25, func(c protocol.RoutedCommand) bool {
		return anyPredicate(c, func(k string, v bson.RawValue) bool {
			if k == "$in" {
				a, _ := v.ArrayOK()
				values, _ := a.Values()
				for _, entry := range values {
					if entry.Type == bson.TypeNull {
						return true
					}
				}
			}
			return v.Type == bson.TypeNull && (!strings.HasPrefix(k, "$") || k == "$eq")
		})
	}},
	{"lookup_null_undefined", "8.0", 25, func(c protocol.RoutedCommand) bool {
		if c.Name != "aggregate" {
			return false
		}
		return anyDocument(c.BSON, "pipeline", func(doc bson.Raw) bool {
			return doc.Lookup("$lookup", "localField").Type != 0 && doc.Lookup("$lookup", "foreignField").Type != 0
		})
	}},
}

func projection(c protocol.RoutedCommand) bson.Raw {
	var key string
	switch c.Name {
	case "find":
		key = "projection"
	case "findAndModify", "findandmodify":
		key = "fields"
	default:
		return nil
	}
	doc, _ := c.BSON.Lookup(key).DocumentOK()
	return doc
}

func anyDocument(doc bson.Raw, key string, match func(bson.Raw) bool) bool {
	return arrayDocuments(doc.Lookup(key), match)
}

func arrayDocuments(v bson.RawValue, match func(bson.Raw) bool) bool {
	a, _ := v.ArrayOK()
	values, _ := a.Values()
	for _, v := range values {
		if d, ok := v.DocumentOK(); ok && match(d) {
			return true
		}
	}
	return false
}

// Inspect query predicates, never replacement documents or update values.
func anyPredicate(c protocol.RoutedCommand, match func(string, bson.RawValue) bool) bool {
	check := func(d bson.Raw, key string) bool {
		if filter, ok := d.Lookup(key).DocumentOK(); ok {
			return predicate(filter, match, 0)
		}
		return false
	}
	switch c.Name {
	case "find":
		return check(c.BSON, "filter")
	case "count", "distinct", "findAndModify", "findandmodify":
		return check(c.BSON, "query")
	case "update", "delete":
		return anyDocument(c.BSON, c.Name+"s", func(d bson.Raw) bool { return check(d, "q") })
	case "aggregate":
		return anyDocument(c.BSON, "pipeline", func(d bson.Raw) bool { return check(d, "$match") })
	}
	return false
}

func predicate(d bson.Raw, match func(string, bson.RawValue) bool, depth int) bool {
	if depth > 100 {
		return false
	}
	fields, _ := d.Elements()
	for _, e := range fields {
		k, v := e.Key(), e.Value()
		if match(k, v) {
			return true
		}
		switch k {
		case "$and", "$or", "$nor":
			if arrayDocuments(v, func(n bson.Raw) bool { return predicate(n, match, depth+1) }) {
				return true
			}
		case "$elemMatch", "$not":
			if n, ok := v.DocumentOK(); ok && predicate(n, match, depth+1) {
				return true
			}
		default:
			if strings.HasPrefix(k, "$") {
				continue
			}
			if n, ok := v.DocumentOK(); ok && len(n) > 5 && n[5] == '$' && predicate(n, match, depth+1) {
				return true
			}
		}
	}
	return false
}
