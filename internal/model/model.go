// Package model implements stage [2] of the pipeline: it lowers a validated,
// unresolved definition document into the language-neutral ir.Schema
// (Composite). It is run AFTER the parser's hard-gate validation, so it may
// assume structural well-formedness, but it still guards against malformed
// values to fail gracefully rather than panic.
//
// $ref structure is PRESERVED as shared-type references (ir.TypeRef.Key) and
// inline composites are hoisted into synthetic shared NamedTypes — so a later
// pass (internal/analysis) can wire one shared generated type per definition
// (PLAN §3.4), never duplicating.
package model

import (
	"fmt"
	"sort"
	"strings"

	"github.com/sofa-buffers/generator/internal/ir"
	"github.com/sofa-buffers/generator/internal/parser"
)

// Build lowers a validated, UNRESOLVED document into an ir.Schema whose
// composite fields carry unresolved TypeRefs (Target == nil). Call
// analysis.Analyze next to resolve the graph and run semantic checks.
func Build(doc *parser.Document) (*ir.Schema, error) {
	root, ok := doc.Root.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("document root is not a mapping")
	}
	b := &builder{
		schema: &ir.Schema{Named: map[string]*ir.NamedType{}},
		origin: map[string]string{},
		root:   root,
	}

	if ver, ok := asInt(root["version"]); ok {
		b.schema.Version = int(ver)
	}

	// 1. Register $defs named types first, so $ref targets exist as graph keys.
	if defs, ok := root["$defs"].(map[string]any); ok {
		b.buildDefs(defs)
	}

	// 2. Lower messages (deterministic: sorted by name).
	if msgs, ok := root["messages"].(map[string]any); ok {
		for _, name := range sortedKeys(msgs) {
			m, _ := msgs[name].(map[string]any)
			b.schema.Messages = append(b.schema.Messages, b.buildMessage(name, m))
		}
	}
	if len(b.errs) > 0 {
		return nil, b.errs
	}
	return b.schema, nil
}

// Error is one definition the model cannot lower, located by the JSON pointer
// of the schema element it comes from.
type Error struct {
	Loc string
	Msg string
}

func (e Error) Error() string { return e.Loc + ": " + e.Msg }

// Errors aggregates every problem found while lowering one document.
type Errors []Error

func (es Errors) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d model error(s):", len(es))
	for _, e := range es {
		b.WriteString("\n  - ")
		b.WriteString(e.Error())
	}
	return b.String()
}

type builder struct {
	schema *ir.Schema
	origin map[string]string // graph key -> location of the element that claimed it
	root   map[string]any    // the document, for local $ref lookups
	errs   Errors
}

// owner is the element whose fields are being lowered: its graph key (a
// message's is its name) and the Path its inline types extend.
type owner struct {
	key  string
	path []string
}

// child is the owner of the inline type declared by field name. Its key joins
// the owner's with ".", which no name contains, so distinct paths give
// distinct keys; the path gets a fresh backing array so siblings never share
// one.
func (o owner) child(name string) owner {
	path := make([]string, len(o.path), len(o.path)+1)
	copy(path, o.path)
	return owner{key: o.key + "." + name, path: append(path, name)}
}

// register adds nt to the graph under its key, and reports false when that key
// is already taken. Each $defs entry and each inline composite registers
// exactly once, and keys are distinct by construction: a $defs key is
// `<category>/<name>`, an inline key joins its owner's with "." (which no name
// contains), and a message's inline keys start with the message name, which
// has neither "/" nor ".". A second claim is therefore an internal error; it
// is still refused and located at both elements rather than replacing the
// first type, which would silently give its fields the second one's layout
// (the defect of generator#624, when inline keys were joined with "_").
func (b *builder) register(nt *ir.NamedType, loc string) bool {
	if prev, taken := b.origin[nt.Key]; taken {
		b.errs = append(b.errs, Error{Loc: loc, Msg: fmt.Sprintf(
			"internal error: this type and the one at %s both lower to the type key %q",
			prev, nt.Key)})
		return false
	}
	b.origin[nt.Key] = loc
	b.schema.NamedOrder = append(b.schema.NamedOrder, nt.Key)
	b.schema.Named[nt.Key] = nt
	return true
}

func (b *builder) buildDefs(defs map[string]any) {
	for _, cat := range []string{"struct", "union", "enum", "bitfield"} {
		group, ok := defs[cat].(map[string]any)
		if !ok {
			continue
		}
		category := map[string]ir.Category{
			"struct": ir.CatStruct, "union": ir.CatUnion,
			"enum": ir.CatEnum, "bitfield": ir.CatBitfield,
		}[cat]
		for _, name := range sortedKeys(group) {
			key := cat + "/" + name
			loc := "#/$defs/" + cat + "/" + name
			switch cat {
			case "struct", "union":
				nt := &ir.NamedType{Category: category, Name: name, Key: key, Path: []string{name}}
				// A $defs entry whose whole body is a $ref takes the target's
				// members; across categories that would be this entry's
				// declared category against its members' scope.
				if k, ok := refKey(group[name]); ok {
					b.checkRefCategory(k, category, loc,
						fmt.Sprintf("this $defs entry is a %s", cat))
				}
				// register before recursing (supports self-reference)
				if b.register(nt, loc) {
					nt.Fields = b.buildFields(group[name], owner{key, []string{name}}, loc)
				}
			case "enum", "bitfield":
				// An ALIAS -- a definition whose whole body is a $ref to
				// another one -- declares the constants or flags of the
				// definition it names (generator#777). Without the deref the
				// body is read as the literal map {"$ref": "..."}, giving a
				// type with one constant named "$ref" of value 0: Go refuses
				// its own output ("illegal character U+0024"), and everyone
				// else narrows the field to that single value's width, so a
				// declared constant decodes INVALID (MESSAGE_SPEC §1). A
				// struct or union alias has always worked, because buildFields
				// follows the $ref; this is the same step, and it keeps the
				// alias its own named type with the target's members, as a
				// struct alias is.
				if k, ok := refKey(group[name]); ok {
					b.checkRefCategory(k, category, loc,
						fmt.Sprintf("this $defs entry is a %s", cat))
				}
				body := b.deref(group[name], loc)
				var nt *ir.NamedType
				if cat == "enum" {
					nt = b.buildEnum(name, key, body)
				} else {
					nt = b.buildBitfield(name, key, body)
				}
				nt.Path = []string{name}
				b.register(nt, loc)
			}
		}
	}
}

func (b *builder) buildMessage(name string, m map[string]any) *ir.Message {
	msg := &ir.Message{Name: name}
	if s, ok := m["summary"].(string); ok {
		msg.Summary = strings.TrimSpace(s)
	}
	if payload, ok := m["payload"].(map[string]any); ok {
		loc := "#/messages/" + name + "/payload"
		// A payload MAY be a $ref -- the target's fields become the message's
		// (TestScopeAndFieldRefsExpandInPlace) -- but only to a struct: a
		// payload is an id scope of members, which is what a struct is.
		if key, ok := refKey(payload); ok {
			b.checkRefCategory(key, ir.CatStruct, loc, "a message payload is a struct scope")
		}
		msg.Fields = b.buildFields(payload, owner{name, []string{name}}, loc)
	}
	return msg
}

// buildFields lowers an id scope (payload / struct fields / union options),
// returning fields sorted by id then name (ascending-id order, §6.1). loc is
// the JSON pointer of the scope; a field's is loc + "/" + its name.
func (b *builder) buildFields(node any, own owner, loc string) []*ir.Field {
	node = b.deref(node, loc)
	m, ok := node.(map[string]any)
	if !ok {
		return nil
	}
	var fields []*ir.Field
	for _, name := range sortedKeys(m) {
		fdef, ok := b.deref(m[name], loc+"/"+name).(map[string]any)
		if !ok {
			continue
		}
		fields = append(fields, b.buildField(name, fdef, own, loc+"/"+name))
	}
	sort.SliceStable(fields, func(i, j int) bool {
		if fields[i].ID != fields[j].ID {
			return fields[i].ID < fields[j].ID
		}
		return fields[i].Name < fields[j].Name
	})
	return fields
}

func (b *builder) buildField(name string, f map[string]any, own owner, loc string) *ir.Field {
	fld := &ir.Field{Name: name}
	if id, ok := asInt(f["id"]); ok {
		fld.ID = id
	}
	if s, ok := f["description"].(string); ok {
		fld.Description = s
	}
	if s, ok := f["unit"].(string); ok {
		fld.Unit = s
	}
	// decimals is valid on fp32/fp64 fields and on arrays whose leaf element
	// is fp32/fp64; the validator enforces that, so read it for every kind.
	if d, ok := asInt(f["decimals"]); ok {
		di := int(d)
		fld.Decimals = &di
	}
	if dep, ok := f["deprecated"].(bool); ok {
		fld.Deprecated = dep
	}
	typ, _ := f["type"].(string)
	fld.Kind = kindOf(typ)

	switch typ {
	case "string", "blob":
		if ml, ok := asInt(f["maxlen"]); ok {
			fld.HasMaxlen, fld.Maxlen = true, ml
		}
		fld.Default = f["default"]
		// An empty blob default says what no default says, and the backends need
		// not tell them apart.
		if d, ok := fld.Default.(string); ok && typ == "blob" && strings.TrimSpace(d) == "" {
			fld.Default = nil
		}
	case "enum":
		fld.Ref = b.refForComposite(f["enum"], ir.CatEnum, name, own, loc)
		fld.Default = f["default"]
	case "bitfield":
		fld.Ref = b.refForComposite(f["bits"], ir.CatBitfield, name, own, loc)
	case "struct":
		fld.Ref = b.refForComposite(f["fields"], ir.CatStruct, name, own, loc)
	case "union":
		fld.Ref = b.refForComposite(f["oneof"], ir.CatUnion, name, own, loc)
		if id, ok := asInt(f["default_id"]); ok {
			// Default keeps the raw schema value for the docs target; the
			// site's default_id travels on the TypeRef to analysis, which
			// binds it to the union type (NamedType.DefaultID).
			fld.Default = id
			fld.Ref.DefaultID = &id
		}
	case "array":
		b.buildArray(fld, f, name, own, loc)
	default: // scalars + boolean
		fld.Default = f["default"]
	}
	return fld
}

func (b *builder) buildArray(fld *ir.Field, f map[string]any, name string, own owner, loc string) {
	items, _ := f["items"].(map[string]any)
	etyp, _ := items["type"].(string)
	fld.Elem = kindOf(etyp)
	if c, ok := asInt(items["count"]); ok {
		fld.HasCount, fld.Count = true, c // count is optional (capacity)
	}
	if ml, ok := asInt(items["maxlen"]); ok {
		fld.ElemMaxHas, fld.ElemMax = true, ml
	}
	fld.ElemRef = b.elemRef(etyp, items, name, own, loc+"/items")
	if etyp == "array" {
		inner, _ := items["items"].(map[string]any)
		fld.ElemItems = b.buildArrayElem(inner, name, own, loc+"/items/items")
	}
	fld.Default = f["default"]
}

// elemRef hoists/refs a composite array element type (enum/bitfield/struct/union)
// to a shared NamedType, reusing the field-level inline-hoisting path. Returns
// nil for leaf elements (scalars/string/blob/boolean) and nested arrays. loc is
// the JSON pointer of items.
func (b *builder) elemRef(etyp string, items map[string]any, name string, own owner, loc string) *ir.TypeRef {
	switch etyp {
	case "enum":
		return b.refForComposite(items["enum"], ir.CatEnum, name, own, loc)
	case "bitfield":
		return b.refForComposite(items["bits"], ir.CatBitfield, name, own, loc)
	case "struct":
		return b.refForComposite(items["fields"], ir.CatStruct, name, own, loc)
	case "union":
		ref := b.refForComposite(items["oneof"], ir.CatUnion, name, own, loc)
		if id, ok := asInt(items["default_id"]); ok {
			ref.DefaultID = &id // the element site's default_id (bound in analysis)
		}
		return ref
	}
	return nil
}

// buildArrayElem lowers a nested array element (items.items...) recursively.
func (b *builder) buildArrayElem(items map[string]any, name string, own owner, loc string) *ir.ArrayElem {
	if items == nil {
		return nil
	}
	etyp, _ := items["type"].(string)
	e := &ir.ArrayElem{Elem: kindOf(etyp)}
	if c, ok := asInt(items["count"]); ok {
		e.HasCount, e.Count = true, c
	}
	if ml, ok := asInt(items["maxlen"]); ok {
		e.ElemMaxHas, e.ElemMax = true, ml
	}
	e.ElemRef = b.elemRef(etyp, items, name, own, loc)
	if etyp == "array" {
		inner, _ := items["items"].(map[string]any)
		e.ElemItems = b.buildArrayElem(inner, name, own, loc+"/items")
	}
	return e
}

// refForComposite resolves a composite member to a shared NamedType. If the
// sub-definition is {$ref: "#/$defs/<cat>/<Name>"} it points at that graph key;
// otherwise it hoists the inline definition into a synthetic NamedType named
// after its owner (PLAN §5.3 nested-type namespacing). loc is the JSON pointer
// of the site that defines it.
func (b *builder) refForComposite(def any, cat ir.Category, fieldName string, own owner, loc string) *ir.TypeRef {
	if key, ok := refKey(def); ok {
		b.checkRefCategory(key, cat, loc+"/"+catMember[cat],
			fmt.Sprintf("the field is declared %q", defsSection[cat]))
		return &ir.TypeRef{Key: key}
	}
	// inline → synthesize
	sub := own.child(fieldName)
	name := strings.Join(sub.path, ".")
	var nt *ir.NamedType
	switch cat {
	case ir.CatStruct, ir.CatUnion:
		nt = &ir.NamedType{Category: cat, Name: name, Key: sub.key}
	case ir.CatEnum:
		nt = b.buildEnum(name, sub.key, def)
	case ir.CatBitfield:
		nt = b.buildBitfield(name, sub.key, def)
	}
	nt.Inline, nt.Path = true, sub.path
	if b.register(nt, loc) && (cat == ir.CatStruct || cat == ir.CatUnion) {
		scope := "/fields"
		if cat == ir.CatUnion {
			scope = "/oneof"
		}
		nt.Fields = b.buildFields(def, sub, loc+scope)
	}
	return &ir.TypeRef{Key: sub.key}
}

func (b *builder) buildEnum(name, key string, def any) *ir.NamedType {
	nt := &ir.NamedType{Category: ir.CatEnum, Name: name, Key: key}
	m, ok := def.(map[string]any)
	if !ok {
		return nt
	}
	for _, cname := range sortedKeys(m) {
		ec := &ir.EnumConst{Name: cname}
		switch x := m[cname].(type) {
		case map[string]any:
			if val, ok := asInt(x["value"]); ok {
				ec.Value = val
			}
			if d, ok := x["description"].(string); ok {
				ec.Description = d
			}
		default:
			if val, ok := asInt(m[cname]); ok {
				ec.Value = val
			}
		}
		nt.Consts = append(nt.Consts, ec)
	}
	sort.SliceStable(nt.Consts, func(i, j int) bool {
		if nt.Consts[i].Value != nt.Consts[j].Value {
			return nt.Consts[i].Value < nt.Consts[j].Value
		}
		return nt.Consts[i].Name < nt.Consts[j].Name
	})
	return nt
}

func (b *builder) buildBitfield(name, key string, def any) *ir.NamedType {
	nt := &ir.NamedType{Category: ir.CatBitfield, Name: name, Key: key}
	m, ok := def.(map[string]any)
	if !ok {
		return nt
	}
	for _, fname := range sortedKeys(m) {
		flag := &ir.BitfieldFlag{Name: fname}
		if fm, ok := m[fname].(map[string]any); ok {
			if p, ok := asInt(fm["pos"]); ok {
				flag.Pos = p
			}
			if d, ok := fm["default"].(bool); ok {
				flag.Default, flag.HasDefault = d, true
			}
			if d, ok := fm["description"].(string); ok {
				flag.Description = d
			}
		}
		nt.Flags = append(nt.Flags, flag)
	}
	sort.SliceStable(nt.Flags, func(i, j int) bool { return nt.Flags[i].Pos < nt.Flags[j].Pos })
	return nt
}

// ---- helpers ------------------------------------------------------------

// deref follows a lone {$ref:"#/..."} to the node it points at, repeatedly. It
// serves the two places where a $ref stands for a whole id scope or a whole
// field rather than for a shared type: a message `payload: {$ref: struct}` is
// that struct's fields, and a field `{$ref: ".../Motor/enabled"}` is a copy of
// that field definition (id included; the name is the referencing key's). Both
// are expanded in place, so the fields belong to the referencing scope. Any
// other node is returned as it is; a dangling or circular ref was already
// refused by the parser's dereferencing step.
func (b *builder) deref(node any, loc string) any {
	seen := map[string]bool{}
	for {
		m, ok := node.(map[string]any)
		if !ok || len(m) != 1 {
			return node
		}
		ref, ok := m["$ref"].(string)
		if !ok || !strings.HasPrefix(ref, "#/") {
			return node
		}
		if seen[ref] {
			b.errs = append(b.errs, Error{Loc: loc, Msg: fmt.Sprintf("circular $ref %q", ref)})
			return nil
		}
		seen[ref] = true
		var cur any = b.root
		for _, raw := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
			tok := strings.ReplaceAll(strings.ReplaceAll(raw, "~1", "/"), "~0", "~")
			cm, ok := cur.(map[string]any)
			if !ok {
				return node
			}
			if cur, ok = cm[tok]; !ok {
				return node
			}
		}
		node = cur
	}
}

// defsSection is the $defs group each category is declared under, which is also
// the word an author writes as a field's `type`. catMember is the key that
// field carries its body (or its $ref) under.
var (
	defsSection = map[ir.Category]string{
		ir.CatStruct: "struct", ir.CatUnion: "union", ir.CatEnum: "enum", ir.CatBitfield: "bitfield",
	}
	catMember = map[ir.Category]string{
		ir.CatStruct: "fields", ir.CatUnion: "oneof", ir.CatEnum: "enum", ir.CatBitfield: "bits",
	}
)

// checkRefCategory refuses a $ref that points into a $defs group other than the
// one the site declares (generator#776).
//
// The categories are only distinguishable HERE. The validator runs on the
// dereferenced tree (parser.Document.Resolve), where a struct's field map and a
// union's option map have the same shape, so `type: union` with a $ref to
// `$defs/struct/X` passes every structural check; the model then keyed the shared
// type on the pointer alone and the field silently took the TARGET's category.
// A struct writes every non-default member and a union holds and writes exactly
// one option, omitted at its default_id's default (MESSAGE_SPEC §2, §4.2) — so
// what the author got was a different wire contract, on every target at once,
// with nothing said.
//
// struct↔union is the pair that got through. An enum body and a bitfield body
// are structurally disjoint (`value` against `pos`) and a field map is neither,
// so the validator already refuses those mismatches on the dereferenced tree —
// by the body's shape failing, not as the category error it is. This check
// states the rule for all four categories in one place and is the only guard
// for the pair that had none.
//
// site names what declares the category, so the message says which of the two
// halves to fix.
func (b *builder) checkRefCategory(key string, want ir.Category, loc, site string) {
	if got, _, _ := strings.Cut(key, "/"); got != defsSection[want] {
		b.errs = append(b.errs, Error{Loc: loc, Msg: fmt.Sprintf(
			"$ref %q names a $defs/%s, but %s", "#/$defs/"+key, got, site)})
	}
}

// refKey returns the graph key for a {$ref:"#/$defs/<cat>/<Name>"} object.
func refKey(def any) (string, bool) {
	m, ok := def.(map[string]any)
	if !ok || len(m) != 1 {
		return "", false
	}
	ref, ok := m["$ref"].(string)
	if !ok {
		return "", false
	}
	const prefix = "#/$defs/"
	if !strings.HasPrefix(ref, prefix) {
		return "", false
	}
	return strings.TrimPrefix(ref, prefix), true
}

var kindByName = map[string]ir.Kind{
	"u8": ir.KindU8, "u16": ir.KindU16, "u32": ir.KindU32, "u64": ir.KindU64,
	"i8": ir.KindI8, "i16": ir.KindI16, "i32": ir.KindI32, "i64": ir.KindI64,
	"fp32": ir.KindFP32, "fp64": ir.KindFP64, "boolean": ir.KindBool,
	"string": ir.KindString, "blob": ir.KindBlob, "array": ir.KindArray,
	"enum": ir.KindEnum, "bitfield": ir.KindBitfield, "struct": ir.KindStruct, "union": ir.KindUnion,
}

func kindOf(t string) ir.Kind {
	if k, ok := kindByName[t]; ok {
		return k
	}
	return ir.KindInvalid
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func asInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case uint64:
		return int64(x), true
	case float64:
		return int64(x), true
	default:
		return 0, false
	}
}
