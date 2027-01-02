package parser

import (
	"fmt"
	"strings"
)

// typeRefPrefix is where named types live.
const typeRefPrefix = "#/$defs/type/"

// insertNamedTypes replaces every `type: {$ref: "#/$defs/type/X"}` in root, in
// place, by what X says: `{id: 1, type: {$ref: ...}}` becomes `{id: 1, type: i16,
// unit: "°C"}`. A second run finds nothing to do.
//
// A field may add only what a type cannot say: id, default, description and
// deprecated. An array element has no unit or decimals of its own, so those of a
// named element type go to the array, as they are written for a plain element.
//
// checkRefs has run: a $ref as the value of a `type` key is always one of these.
func insertNamedTypes(root any) Errors {
	doc, _ := root.(map[string]any)
	defs, _ := doc["$defs"].(map[string]any)
	types, _ := defs["type"].(map[string]any)
	x := &typeInserter{types: types, state: map[string]int{}}
	for _, name := range sortedNames(types) {
		x.resolve(name)
	}
	for _, k := range sortedNames(defs) {
		if k != "type" {
			x.walk(defs[k], "#/$defs/"+k, false)
		}
	}
	x.walk(doc["messages"], "#/messages", false)
	return x.errs
}

type typeInserter struct {
	types map[string]any
	state map[string]int // by type name: resolving, resolved or (absent) untouched
	errs  Errors
}

const (
	resolving = iota + 1
	resolved
)

// resolve inserts the types a named type is itself built from. It reports false
// for a type that is part of a cycle.
func (x *typeInserter) resolve(name string) bool {
	if x.state[name] == 0 {
		x.state[name] = resolving
		if ref, alias := loneRef(x.types[name]); alias {
			x.lookup(ref, "#/$defs/type/"+name)
		} else {
			x.walk(x.types[name], "#/$defs/type/"+name, false)
		}
		x.state[name] = resolved
		return true
	}
	return x.state[name] == resolved
}

func (x *typeInserter) add(loc, format string, args ...any) {
	x.errs = append(x.errs, Error{Loc: loc, Msg: fmt.Sprintf(format, args...)})
}

// walk inserts the named types under node. elem says that node is an array's
// `items`; then the unit and decimals it got from its type are returned, for the
// array around it.
func (x *typeInserter) walk(node any, loc string, elem bool) map[string]any {
	switch t := node.(type) {
	case []any:
		for i, v := range t {
			x.walk(v, fmt.Sprintf("%s/%d", loc, i), false)
		}
	case map[string]any:
		var up map[string]any
		if ref, ok := loneRef(t["type"]); ok {
			up = x.insert(t, ref, loc, elem)
		}
		for _, k := range sortedNames(t) {
			// Where `type` is a string, t is a field or an element, not a scope
			// with members of these names.
			inner := k == "items" && t["type"] == "array"
			got := x.walk(t[k], loc+"/"+k, inner)
			if elem && len(got) > 0 {
				up = got // an inner array: on to the outermost one
				continue
			}
			for _, key := range sortedNames(got) {
				if _, set := t[key]; set {
					x.add(loc+"/"+key, "%q is already set by the named type of the elements", key)
					continue
				}
				t[key] = got[key]
			}
		}
		return up
	}
	return nil
}

// insert merges the type ref names into t, the field or element that uses it.
func (x *typeInserter) insert(t map[string]any, ref, loc string, elem bool) map[string]any {
	delete(t, "type") // the $ref must not stay, so that a second run is a no-op
	def, ok := x.lookup(ref, loc+"/type")
	if !ok {
		return nil
	}
	for _, k := range sortedNames(t) {
		switch k {
		case "id", "default", "description", "deprecated":
		case "count":
			x.add(loc, "%s", countMoved)
		default:
			x.add(loc+"/"+k, "%q cannot stand beside a named type; only id, default, description and deprecated can", k)
		}
	}
	body, _ := deepCopy(def).(map[string]any)
	var up map[string]any
	for k, v := range body {
		if elem {
			switch k {
			case "description":
				continue
			case "unit", "decimals":
				if up == nil {
					up = map[string]any{}
				}
				up[k] = v
				continue
			}
		}
		if _, set := t[k]; !set {
			t[k] = v
		}
	}
	return up
}

// lookup returns the body of the named type ref, following aliases.
func (x *typeInserter) lookup(ref, loc string) (any, bool) {
	name := strings.TrimPrefix(ref, typeRefPrefix)
	def, ok := x.types[name]
	if !ok {
		x.add(loc, "$ref %q: no such definition", ref)
		return nil, false
	}
	if !x.resolve(name) {
		x.add(loc, "circular $ref %q", ref)
		return nil, false
	}
	if next, alias := loneRef(def); alias {
		return x.lookup(next, loc)
	}
	return def, true
}
