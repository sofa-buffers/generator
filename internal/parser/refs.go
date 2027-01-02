package parser

import (
	"fmt"
	"strings"
)

// checkRefs refuses a $ref at a place the model does not follow. Resolve
// replaces a $ref anywhere, so validation would accept one in `items` or
// `count`, while the model reads the unresolved document and would build an
// element without a type or an array without a bound. Allowed places:
//
//   - a struct's `fields` and a union's `oneof`;
//   - `enum` and `bits`, naming a $defs type;
//   - a whole message `payload`, a single field, and a $defs entry.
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
		"$ref %q is not allowed here; a $ref may stand for the \"fields\", \"oneof\", \"enum\" or \"bits\" of a type, "+
			"for a whole payload, for a single field, or for a $defs entry", ref)})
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

// scope checks a payload, a struct body or a union's options. It may be a $ref,
// and so may each field in it.
func (c *refChecker) scope(node any, loc string) {
	if _, ok := loneRef(node); ok {
		return
	}
	c.each(node, loc, func(fld any, floc string) {
		if _, ok := loneRef(fld); !ok {
			c.field(fld, floc)
		}
	})
}

// values checks the body of an enum or a bitfield. It may be a $ref, its
// constants and flags may not.
func (c *refChecker) values(node any, loc string) {
	if _, ok := loneRef(node); !ok {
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
			if ref, ok := loneRef(m[k]); ok && !strings.HasPrefix(ref, "#/$defs/") {
				c.errs = append(c.errs, Error{Loc: kloc, Msg: fmt.Sprintf(
					"$ref %q must name a type in $defs; move the definition there to share it", ref)})
				continue
			}
			c.values(m[k], kloc)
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
