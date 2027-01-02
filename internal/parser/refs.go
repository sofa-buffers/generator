package parser

import (
	"fmt"
	"strings"
)

// checkRefs refuses a $ref at a place the model does not follow. Resolve
// replaces a $ref anywhere, so validation would accept one in `items` or
// `count`, while the model reads the unresolved document and would build an
// element without a type or an array without a bound. A $ref stands for a
// definition in $defs, as:
//
//   - a struct's `fields`, a union's `oneof`, an enum's `enum`, a bitfield's `bits`;
//   - a whole message `payload`;
//   - the `type` of a field or an array element, naming a $defs/type entry;
//   - a $defs entry.
func checkRefs(root any) Errors {
	c := &refChecker{}
	doc, ok := root.(map[string]any)
	if !ok {
		return nil
	}
	for _, k := range sortedNames(doc) {
		switch k {
		case "$defs":
			c.defs(doc[k], "#/$defs")
		case "messages":
			c.messages(doc[k], "#/messages")
		default:
			c.none(doc[k], "#/"+k)
		}
	}
	return c.errs
}

type refChecker struct{ errs Errors }

// loneRef returns the target of a {$ref: ...} node. A $ref beside other keys is
// not one: the validator reports it as an unknown key.
func loneRef(node any) (string, bool) {
	m, ok := node.(map[string]any)
	if !ok || len(m) != 1 {
		return "", false
	}
	ref, ok := m["$ref"]
	return fmt.Sprint(ref), ok
}

func (c *refChecker) refuse(ref, loc string) {
	c.errs = append(c.errs, Error{Loc: loc, Msg: fmt.Sprintf(
		"$ref %q is not allowed here; a $ref may stand for \"fields\", \"oneof\", \"enum\", \"bits\" or \"type\", "+
			"for a whole payload, or for a $defs entry", ref)})
}

// inDefs refuses a $ref that does not name a whole definition in $defs: one under
// $defs/type where named is set, one of the other categories where it is not. It
// reports whether node is a $ref.
func (c *refChecker) inDefs(node any, loc string, named bool) bool {
	ref, ok := loneRef(node)
	if !ok {
		return false
	}
	parts := strings.Split(ref, "/")
	msg := ""
	switch {
	case len(parts) != 4 || parts[0] != "#" || parts[1] != "$defs":
		msg = "must name a definition in $defs; move the definition there to share it"
	case named && parts[2] != "type":
		msg = "must name a definition in $defs/type"
	case !named && parts[2] == "type":
		msg = "names a type for \"type\"; write type: { $ref: ... } on the field that uses it"
	default:
		return true
	}
	c.errs = append(c.errs, Error{Loc: loc, Msg: fmt.Sprintf("$ref %q %s", ref, msg)})
	return true
}

// none refuses every $ref in node.
func (c *refChecker) none(node any, loc string) {
	if ref, ok := loneRef(node); ok {
		c.refuse(ref, loc)
		return
	}
	c.each(node, loc, c.none)
}

// each calls fn for every child of node.
func (c *refChecker) each(node any, loc string, fn func(any, string)) {
	switch t := node.(type) {
	case map[string]any:
		for _, k := range sortedNames(t) {
			fn(t[k], loc+"/"+k)
		}
	case []any:
		for i, v := range t {
			fn(v, fmt.Sprintf("%s/%d", loc, i))
		}
	}
}

func (c *refChecker) defs(node any, loc string) {
	groups, ok := node.(map[string]any)
	if _, isRef := loneRef(node); isRef || !ok {
		c.none(node, loc)
		return
	}
	for _, cat := range sortedNames(groups) {
		entry := c.none
		if cat == "struct" || cat == "union" {
			entry = c.scope
		} else if cat == "enum" || cat == "bitfield" {
			entry = c.values
		} else if cat == "type" {
			entry = c.named
		}
		if ref, ok := loneRef(groups[cat]); ok {
			c.refuse(ref, loc+"/"+cat)
			continue
		}
		c.each(groups[cat], loc+"/"+cat, entry)
	}
}

func (c *refChecker) messages(node any, loc string) {
	if ref, ok := loneRef(node); ok {
		c.refuse(ref, loc)
		return
	}
	c.each(node, loc, func(msg any, mloc string) {
		if ref, ok := loneRef(msg); ok {
			c.refuse(ref, mloc)
			return
		}
		m, _ := msg.(map[string]any)
		for _, k := range sortedNames(m) {
			if k == "payload" {
				c.scope(m[k], mloc+"/payload")
			} else {
				c.none(m[k], mloc+"/"+k)
			}
		}
	})
}

// scope checks a payload, a struct body or a union's options. It may be a $ref;
// a single field may not, because that would take over the field's id as well.
func (c *refChecker) scope(node any, loc string) {
	if c.inDefs(node, loc, false) {
		return
	}
	c.each(node, loc, func(fld any, floc string) {
		if ref, ok := loneRef(fld); ok {
			c.errs = append(c.errs, Error{Loc: floc, Msg: fmt.Sprintf(
				"$ref %q cannot stand for a field, which needs its own id; write { id: ..., type: { $ref: \"#/$defs/type/<Name>\" } } "+
					"and define the shared type there", ref)})
			return
		}
		c.field(fld, floc)
	})
}

// named checks a $defs/type entry.
func (c *refChecker) named(node any, loc string) {
	if !c.inDefs(node, loc, true) {
		c.field(node, loc)
	}
}

// values checks the body of an enum or a bitfield. It may be a $ref, its
// constants and flags may not.
func (c *refChecker) values(node any, loc string) {
	if !c.inDefs(node, loc, false) {
		c.none(node, loc)
	}
}

// field checks a field, or an array's `items`, which has the same keys.
func (c *refChecker) field(node any, loc string) {
	m, ok := node.(map[string]any)
	if !ok {
		c.none(node, loc)
		return
	}
	for _, k := range sortedNames(m) {
		kloc := loc + "/" + k
		switch k {
		case "fields", "oneof":
			c.scope(m[k], kloc)
		case "enum", "bits":
			c.values(m[k], kloc)
		case "type":
			if !c.inDefs(m[k], kloc, true) {
				c.none(m[k], kloc)
			}
		case "items":
			if ref, ok := loneRef(m[k]); ok {
				c.refuse(ref, kloc)
				continue
			}
			c.field(m[k], kloc)
		default:
			c.none(m[k], kloc)
		}
	}
}
