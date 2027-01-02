package python

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/sofa-buffers/generator/internal/ir"
)

// This file emits the decode half: a FLAT visitor per generated class
// (ARCHITECTURE §9.3 family 1, the shape Rust/C#/Java/Kotlin already use).
//
// corelib-py removed the pull API in favour of CORELIB_PLAN §5.3.1 ("the visitor
// is the only decode surface"), and its visitor is flat: on_sequence_begin
// returns a bool, not a child visitor, so one object receives every callback at
// every depth. A field id alone therefore no longer identifies a destination --
// id 0 means something different in every sequence -- so dispatch is keyed on
// (location, id): `location` is a small int naming the scope the walk is
// currently inside, maintained by on_sequence_begin/on_sequence_end over an
// explicit stack.
//
// Two scope kinds exist. An OBJECT scope is a message/struct/union: its fields
// dispatch by id, and each names a static Python path. An ARRAY scope is a
// wrapper-sequence array (string/blob/struct/union/nested-array elements, §5.1):
// there the id IS the element index, so it dispatches by index instead, with an
// index register carrying it down into an element scope.
//
// A declined sequence needs no `_DEAD` location the way the C# backend has one:
// corelib-py's `return False` skips the whole subtree -- nothing inside is
// delivered and no on_sequence_end fires for it -- so the stack is only ever
// pushed for a scope we actually entered.

// pyScope is one dispatch location in a flat visitor.
type pyScope struct {
	id     int
	name   string // location constant, e.g. "_Point__Loc__start"
	suffix string // the path part of it, e.g. "__start"; "" for the class itself

	// Object scope: fields dispatch by id, `path` names the object they land on.
	fields   []*ir.Field
	path     string
	seqChild map[int64]int // field id -> scope entered by its SEQUENCE_START

	// Array scope: elements dispatch by index.
	isArr      bool
	arrPath    string // the list the elements land in
	elem       ir.Kind
	elemRef    *ir.TypeRef
	elemItems  *ir.ArrayElem
	cap        int64 // element capacity; -1 when the schema leaves it open
	elemMaxHas bool
	elemMax    int64
	loc        string // schema location named in a rejection message
	ix         string // index register, "" when no element scope needs one
	child      int    // element scope id, -1 when the element is a value

	// union is set on a union's object scope: its fields are the options, the
	// object at `path` holds exactly one of them, and every store selects the
	// option it lands in (unionStore, the union arm of objSeqArm).
	union *unionShape
}

// A scope's location constant and its destination table are module-level
// PRIVATE names (ARCHITECTURE §8, "Naming"): `_` + the class's unescaped type
// identifier + `__Loc` (or `__Bind`) + the scope's path inside the class, each
// segment prefixed with `__`:
//
//	_M__Loc            the class itself
//	_M__Loc__a__b      field b of the struct in field a
//	_M__Loc__arr__e    an element of the wrapper array arr (`__r`: a row)
//
// Injective by construction: a type identifier has no `__`, so the first `__`
// ends it; a schema name has no `__` and no leading or trailing `_`, so the path
// splits back into its segments -- the path `a.b` is `__a__b`, a field `a_b`
// is `__a_b`. The element and row markers `e`/`r` only ever follow an ARRAY
// scope, whose children are never fields. Two classes, or a location and a
// table, cannot share a name either: the class identifier and the role word
// differ.

type scopeSet struct {
	g      *gen
	base   string // the class's unescaped type identifier
	scopes []*pyScope
}

// buildScopes walks a class's tree and assigns one scope per sequence-framed
// location reachable from it, rooted at the class itself.
func (g *gen) buildScopes(c decodeClass) []*pyScope {
	ss := &scopeSet{g: g, base: c.base}
	ss.object("", "self._o", c.fields, c.union)
	return ss.scopes
}

// loc is the location constant of the scope at path `suffix`.
func (ss *scopeSet) loc(suffix string) string { return "_" + ss.base + "__Loc" + suffix }

// unionOf returns the union shape a struct/union reference names, nil for a
// struct.
func (ss *scopeSet) unionOf(ref *ir.TypeRef) *unionShape {
	if ref.Target.Category != ir.CatUnion {
		return nil
	}
	return ss.g.unionShapeOf(ref.Target)
}

func (ss *scopeSet) object(locName, path string, fields []*ir.Field, u *unionShape) int {
	sc := &pyScope{
		id: len(ss.scopes), name: ss.loc(locName), suffix: locName,
		fields: fields, path: path, seqChild: map[int64]int{}, child: -1, union: u,
	}
	ss.scopes = append(ss.scopes, sc)
	for _, fld := range fields {
		// A member's value is the object's attribute; a union option's is the
		// union's one `_value` slot, which the sequence arm has made the option's
		// (objSeqArm) before anything inside it is delivered.
		dest := path + "." + pyIdent(fld.Name)
		if u != nil {
			dest = path + "._value"
		}
		switch fld.Kind {
		case ir.KindStruct, ir.KindUnion:
			sc.seqChild[fld.ID] = ss.object(
				locName+"__"+fld.Name,
				dest,
				fld.Ref.Target.Fields, ss.unionOf(fld.Ref))
		case ir.KindArray:
			// A native scalar array arrives whole through on_*_array; only a
			// wrapper-sequence array opens a scope of its own.
			if !isNativeArrayElem(fld.Elem) {
				sc.seqChild[fld.ID] = ss.array(
					locName+"__"+fld.Name,
					dest,
					fld.Name,
					fld.Elem, fld.ElemRef, fld.ElemItems,
					capOf(fld.HasCount, fld.Count), fld.ElemMaxHas, fld.ElemMax)
			}
		}
	}
	return sc.id
}

func (ss *scopeSet) array(locName, arrPath, loc string, elem ir.Kind, ref *ir.TypeRef,
	items *ir.ArrayElem, cap int64, emHas bool, em int64) int {
	sc := &pyScope{
		id: len(ss.scopes), name: ss.loc(locName), suffix: locName,
		isArr: true, arrPath: arrPath, elem: elem, elemRef: ref, elemItems: items,
		cap: cap, elemMaxHas: emHas, elemMax: em, loc: loc, child: -1,
	}
	ss.scopes = append(ss.scopes, sc)
	switch elem {
	case ir.KindStruct, ir.KindUnion:
		sc.ix = fmt.Sprintf("_ix%d", sc.id)
		sc.child = ss.object(locName+"__e", fmt.Sprintf("%s[self.%s]", arrPath, sc.ix), ref.Target.Fields, ss.unionOf(ref))
	case ir.KindArray:
		// A native row arrives whole through on_*_array at THIS scope, keyed by
		// its row index; only a wrapper row opens a scope of its own.
		if !isNativeArrayElem(items.Elem) {
			sc.ix = fmt.Sprintf("_ix%d", sc.id)
			sc.child = ss.array(locName+"__r", fmt.Sprintf("%s[self.%s]", arrPath, sc.ix), loc+" row",
				items.Elem, items.ElemRef, items.ElemItems,
				capOf(items.HasCount, items.Count), items.ElemMaxHas, items.ElemMax)
		}
	}
	return sc.id
}

// --- hook routing -----------------------------------------------------------

// pyHook names the corelib-py Visitor method a kind is delivered through.
// Booleans have no wire type of their own (§4.4) and arrive as unsigned.
func pyHook(k ir.Kind) string {
	switch k {
	case ir.KindU8, ir.KindU16, ir.KindU32, ir.KindU64, ir.KindBool, ir.KindBitfield:
		return "on_unsigned"
	case ir.KindI8, ir.KindI16, ir.KindI32, ir.KindI64, ir.KindEnum:
		return "on_signed"
	case ir.KindFP32:
		return "on_float32"
	case ir.KindFP64:
		return "on_float64"
	case ir.KindString:
		return "on_string"
	case ir.KindBlob:
		return "on_bytes"
	}
	return ""
}

// pyArrayHook names the hook a NATIVE array of `elem` is delivered through.
func pyArrayHook(elem ir.Kind) string {
	switch elem {
	case ir.KindI8, ir.KindI16, ir.KindI32, ir.KindI64, ir.KindEnum:
		return "on_signed_array"
	case ir.KindFP32:
		return "on_float32_array"
	case ir.KindFP64:
		return "on_float64_array"
	default: // u8/u16/u32/u64, bool, bitfield
		return "on_unsigned_array"
	}
}

// pyValueHooks is every typed hook, in emission order.
var pyValueHooks = []string{
	"on_unsigned", "on_signed", "on_float32", "on_float64",
	"on_string", "on_bytes",
	"on_unsigned_array", "on_signed_array", "on_float32_array", "on_float64_array",
}

// --- emitter ----------------------------------------------------------------

// emitVisitor writes the flat visitor class for one generated dataclass, and --
// where corelib-py's destination table can carry part of it -- the Binding that
// takes those fields off the visitor entirely (binding.go).
func (g *gen) emitVisitor(f *pyfile, c decodeClass) {
	name := c.name
	scopes := g.scopesFor(c)
	g.bind = g.plans[name]
	defer func() { g.bind = nil }()

	if g.bind != nil {
		g.emitBindTables(f, g.bind)
	}
	// A closed table carries every id the schema declares for this class, at
	// every depth, so the codec skips whatever is not on it and the visitor is
	// never called: no dispatch, no locations, no scope stack -- the object
	// exists to declare the destinations and to move them onto the message.
	if g.bind != nil && g.bind.closed {
		g.emitTableOnlyVisitor(f, c)
		return
	}
	f.line("# Dispatch locations for %s: one per sequence-framed scope in its tree.", name)
	f.line("# A field id is only unique WITHIN a scope -- a nested sequence opens a fresh")
	f.line("# id space -- so the visitor below keys every hook on (location, id).")
	f.line("# A scope the table enters has no location here: the decoder walks it without")
	f.line("# this visitor, so nothing ever dispatches against it.")
	for _, sc := range scopes {
		if sc.id != scopes[0].id && g.bind.isBoundScope(sc.id) {
			continue
		}
		f.line("%s = %d", sc.name, sc.id)
	}
	f.blank()

	f.line("class %s(_Visitor):", visitorIdent(c.base))
	f.line(`    """Flat decode visitor for :class:`+"`"+`%s`+"`"+`.`, name)
	f.line("")
	f.line("    corelib-py's visitor is flat -- one object receives every callback at every")
	f.line("    depth -- so the current scope is tracked here, in ``_c``, over the stack")
	f.line("    ``_s`` that ``on_sequence_begin`` / ``on_sequence_end`` maintain.")
	f.line(`    """`)
	f.line("")
	f.line("    def __init__(self, o: %s) -> None:", name)
	f.line("        self._o = o")
	f.line("        self._c = %s", scopes[0].name)
	f.line("        self._s: list[int] = []")
	for _, sc := range scopes {
		if sc.ix != "" {
			f.line("        self.%s = 0", sc.ix)
		}
	}
	if g.bind != nil {
		g.emitBindStorage(f, g.bind)
	} else {
		f.blank()
	}

	switch {
	case g.bind != nil:
		g.emitScatter(f, g.bind)
	case g.anyBind():
		// Another class in this module carries a table, so the shared
		// _StreamDecoder calls scatter() on whatever visitor it holds. This one
		// has nothing to move: every field it reads is already on the message.
		f.line("    def scatter(self) -> None:")
		f.line("        \"\"\"Nothing to move: this class carries no destination table.\"\"\"")
		f.blank()
	}
	g.emitSeqHooks(f, scopes)
	g.emitOnArrayBegin(f, scopes)
	for _, hook := range pyValueHooks {
		g.emitValueHook(f, scopes, hook)
	}
	g.emitOnField(f, scopes)
	g.emitOnSchemaBound(f, scopes)
}

// emitTableOnlyVisitor writes the whole class for a schema the destination table
// covers completely: the storage, the declaration, and the one pass that moves
// the slots onto the message. Not one hook -- an id the closed table does not
// name is skipped by the codec, sequence and all (corelib-py#150), so there is
// nothing left for a hook to decide.
func (g *gen) emitTableOnlyVisitor(f *pyfile, c decodeClass) {
	name := c.name
	f.line("class %s(_Visitor):", visitorIdent(c.base))
	f.line(`    """Decode handler for :class:`+"`"+`%s`+"`"+`: a destination table and nothing else.`, name)
	f.line("")
	f.line("    Every id this schema declares is on the table, so the decoder writes each")
	f.line("    value straight into a slot and calls nothing here. An id the schema does")
	f.line("    not declare is skipped by the codec -- the table is ``closed`` -- which is")
	f.line("    also what keeps an unknown id inside a nested scope from being mistaken")
	f.line("    for a field of the scope around it.")
	f.line(`    """`)
	f.line("")
	f.line("    def __init__(self, o: %s) -> None:", name)
	f.line("        self._o = o")
	g.emitBindStorage(f, g.bind)
	g.emitScatter(f, g.bind)
}

// emitSeqHooks writes on_sequence_begin / on_sequence_end.
//
// Returning False declines the scope: corelib-py then skips the whole subtree --
// nothing inside is delivered and no on_sequence_end fires -- which is exactly
// §7.3's "treat it like an unknown id" for a sequence, and is why the stack is
// pushed only on the accepting arms.
func (g *gen) emitSeqHooks(f *pyfile, scopes []*pyScope) {
	// Rendered first, so the `c = self._c` read is emitted only when an arm
	// actually tests it: a class whose whole tree is on the destination table
	// declines every sequence that reaches it, and reads nothing to decide that.
	arms := &pyfile{}
	first := true
	for _, sc := range scopes {
		if g.bind.isBoundScope(sc.id) {
			continue
		}
		var body []string
		if sc.isArr {
			if sc.child < 0 {
				continue // value elements open no scope
			}
			body = g.arrSeqArm(sc, scopes[sc.child])
		} else {
			// Empty when the scope has no sequence-framed field the VISITOR
			// enters -- either it has none at all, or the destination table
			// descends into every one of them and the decoder never asks.
			body = g.objSeqArm(sc, scopes)
		}
		if len(body) == 0 {
			continue
		}
		arms.line("        %s c == %s:", kw(&first), sc.name)
		for _, ln := range body {
			arms.line("            %s", ln)
		}
	}
	f.line("    def on_sequence_begin(self, fid: int) -> bool:")
	if !first {
		f.line("        c = self._c")
		f.b.WriteString(arms.b.String())
	}
	// Declining is what an unmatched sequence gets: the corelib then skips the
	// whole subtree rather than walking it and offering every field inside.
	f.line("        return False")
	f.blank()
	f.line("    def on_sequence_end(self) -> None:")
	f.line("        if self._s:")
	f.line("            self._c = self._s.pop()")
	f.blank()
}

// objSeqArm renders an object scope's SEQUENCE_START arms, one per struct/union
// or wrapper-array field.
func (g *gen) objSeqArm(sc *pyScope, scopes []*pyScope) []string {
	var out []string
	inner := true
	for _, fld := range g.bind.unboundFields(sc) {
		child, ok := sc.seqChild[fld.ID]
		if !ok {
			continue
		}
		out = append(out, fmt.Sprintf("%s fid == %d:", kw(&inner), fld.ID))
		switch {
		case sc.union != nil && fld.Kind == ir.KindArray:
			// A union's wrapper option: the setter selects it, and the fresh list
			// is the §7.4 replacement a repeated wrapper gets anyway -- a held
			// wrapper option is replaced exactly like a wrapper field.
			out = append(out, fmt.Sprintf("    %s.%s = []", sc.path, sc.union.byField[fld].prop))
		case sc.union != nil:
			// A union's struct/union option (§7.4.1): select it at its own default
			// unless it is held -- a held one continues its scope (§7.4). This is
			// the one place the switch happens for it, reached once per occurrence
			// and only past the §7.3 gate: a header of any other wire type at this
			// id is declined in on_field and never gets here.
			out = append(out, fmt.Sprintf("    %s.%s()", sc.path, sc.union.byField[fld].mut))
		case fld.Kind == ir.KindArray:
			// §7.4: an array wrapper REPLACES the value, so the list starts empty
			// rather than merging into whatever the defaults put there.
			out = append(out, fmt.Sprintf("    %s.%s = []", sc.path, pyIdent(fld.Name)))
		}
		out = append(out,
			"    self._s.append(c)",
			fmt.Sprintf("    self._c = %s", scopes[child].name),
			"    return True")
	}
	return out
}

// reserveCall renders the corelib call that bounds a wrapper array's element
// INDEX and grows the list up to it (sofab.reserve_leaf / reserve_elem /
// reserve_row, ARCHITECTURE §8). `idExpr` names the index in the caller's scope
// (`fid` in on_sequence_begin, `fld.id` in on_field).
//
// A wrapper array carries no count HEADER: its elements are keyed by an
// unbounded varint index and the list grows to fid + 1, so the index IS the
// array's length (MESSAGE_SPEC §5.1 -- two elements at id 0 and id 16383 are a
// 16384-slot list). A single over-index element is therefore an amplification
// vector by itself, and it is the INDEX that has to be bounded: capping how many
// elements arrived would not bound the allocation, because a sparse array
// allocates by its highest id.
//
// Both bounds ride the call as arguments and the corelib picks the one that
// applies (CORELIB_PLAN §6.2.1, never both): the schema `maxcount` -- a CAPACITY,
// so an id at it is a SofaDecodeError (INVALID, §7.1) -- or, where the schema
// leaves the array open (UNBOUNDED), the receiver cap, whose breach is a
// SofaLimitError. The cap is passed on every call because the helper takes it
// positionally; it is compared only where the schema gives no count. The
// comparison runs BEFORE any growth, so a refused id leaves the list as it was
// (CORELIB_PLAN §7.2 item 8). Generated code emits no literal index test.
//
// Which call is a matter of what a new slot holds: a string/blob element shares
// its immutable default, a struct/union element or a native row gets a fresh
// object per slot, and a wrapper row is REPLACED at its id (§7.4).
func (g *gen) reserveCall(sc *pyScope, idExpr string) string {
	bound := "_UNBOUNDED"
	if sc.cap >= 0 {
		bound = strconv.FormatInt(sc.cap, 10)
	}
	rcap := g.arrayCapArg()
	switch sc.elem {
	case ir.KindString:
		return fmt.Sprintf(`reserve_leaf(%s, %s, "", %s, %s)`, sc.arrPath, idExpr, bound, rcap)
	case ir.KindBlob:
		return fmt.Sprintf(`reserve_leaf(%s, %s, b"", %s, %s)`, sc.arrPath, idExpr, bound, rcap)
	case ir.KindArray:
		if isNativeArrayElem(sc.elemItems.Elem) {
			return fmt.Sprintf("reserve_elem(%s, %s, list, %s, %s)", sc.arrPath, idExpr, bound, rcap)
		}
		return fmt.Sprintf("reserve_row(%s, %s, %s, %s)", sc.arrPath, idExpr, bound, rcap)
	default: // struct / union
		return fmt.Sprintf("reserve_elem(%s, %s, %s, %s, %s)",
			sc.arrPath, idExpr, g.refName(sc.elemRef), bound, rcap)
	}
}

// arrayCapArg is the receiver array cap as the reserve_* calls take it: the
// exported constant where the schema has an unbounded array to apply it to, else
// the configured number as a literal -- the corelib then never compares it,
// because every wrapper array in the schema declares its own count (the same
// choice capsArgs makes, so the module grows no name nothing else reads).
func (g *gen) arrayCapArg() string {
	if g.limits.arrayHas {
		return "MAX_DYN_ARRAY_COUNT"
	}
	return strconv.FormatInt(g.limits.arrayCount, 10)
}

// arrSeqArm renders an array scope's element arm for an element that opens a
// scope of its own -- a struct, a union, a wrapper row. The id IS the index, so
// there is no id test: the corelib bounds the index and grows the list
// (reserveCall), then generated code binds its index register and routes the
// element's fields itself.
//
// A WRAPPER ROW is RESET, a struct/union element is not (generator#523), and the
// choice of call carries that: MESSAGE_SPEC §7.4 makes an element that is itself
// an ARRAY the replacing kind -- the wrapper *is* the value of its field, so a
// repeated element id replaces it whole (reserve_row rebinds the slot to a fresh
// list) -- while a re-opened struct/union CONTINUES its scope, so children of an
// earlier opening whose ids do not recur must be retained (reserve_elem leaves an
// existing slot alone). Rebinding rather than clearing in place is safe because
// the child scope re-resolves its path through `[self._ixN]` on every delivery.
// The reset happens only after the bound passed, so a refused element index
// cannot wipe a valid earlier row.
//
// A NATIVE row never reaches this arm: it carries a real count header, arrives
// whole through one on_*_array call, and is reserved from on_field.
func (g *gen) arrSeqArm(sc *pyScope, child *pyScope) []string {
	return []string{
		g.reserveCall(sc, "fid"),
		fmt.Sprintf("self.%s = fid", sc.ix),
		"self._s.append(c)",
		fmt.Sprintf("self._c = %s", child.name),
		"return True",
	}
}

// emitValueHook writes one typed hook, with an arm per scope that has a
// destination for it. Nothing is emitted when no scope does: the base class's
// no-op is then the right implementation, and an empty override would cost a
// Python call per field for nothing.
func (g *gen) emitValueHook(f *pyfile, scopes []*pyScope, hook string) {
	type arm struct {
		sc   *pyScope
		body []string
	}
	var arms []arm
	for _, sc := range scopes {
		if g.bind.isBoundScope(sc.id) {
			continue
		}
		var body []string
		if sc.isArr {
			body = g.arrValueArm(sc, hook)
		} else {
			body = g.objValueArm(sc, hook)
		}
		if len(body) > 0 {
			arms = append(arms, arm{sc, body})
		}
	}
	if len(arms) == 0 {
		return
	}
	f.line("    def %s(self, fid: int, value: %s) -> None:", hook, pyHookArgType(hook))
	f.line("        c = self._c")
	first := true
	for _, a := range arms {
		f.line("        %s c == %s:", kw(&first), a.sc.name)
		for _, ln := range a.body {
			f.line("            %s", ln)
		}
	}
	f.blank()
}

// pyHookArgType annotates a hook's value parameter.
func pyHookArgType(hook string) string {
	switch hook {
	case "on_unsigned", "on_signed":
		return "int"
	case "on_float32", "on_float64":
		return "float"
	case "on_string":
		return "str"
	case "on_bytes":
		return "bytes"
	case "on_unsigned_array", "on_signed_array":
		return "list[int]"
	}
	return "list[float]"
}

// objValueArm renders an object scope's arms for one hook.
func (g *gen) objValueArm(sc *pyScope, hook string) []string {
	var out []string
	inner := true
	for _, fld := range g.bind.unboundFields(sc) {
		var want string
		if fld.Kind == ir.KindArray {
			if !isNativeArrayElem(fld.Elem) {
				continue
			}
			want = pyArrayHook(fld.Elem)
		} else {
			want = pyHook(fld.Kind)
		}
		if want != hook {
			continue
		}
		out = append(out, fmt.Sprintf("%s fid == %d:", kw(&inner), fld.ID))
		if sc.union != nil {
			out = append(out, indent(g.unionStore(sc, fld))...)
			continue
		}
		acc := sc.path + "." + pyIdent(fld.Name)
		out = append(out, indent(g.storeValue(acc, fld.Name, fld))...)
	}
	return out
}

// unionStore is a union option's store (MESSAGE_SPEC §7.4.1): the option becomes
// the held one and the value its value, in the typed hook of its kind -- which
// fires once per occurrence, with the whole value, and only for a header that
// passed the §7.3 gate in on_field -- after the declared-width check. Assigning
// both is the whole switch: a scalar, string, blob or native array replaces the
// held value whole whichever option held it.
func (g *gen) unionStore(sc *pyScope, fld *ir.Field) []string {
	lines := g.storeValue("_u._value", fld.Name, fld)
	store := lines[len(lines)-1]
	return append(lines[:len(lines)-1],
		"_u = "+sc.path,
		fmt.Sprintf("_u._which = %d", fld.ID),
		store)
}

// storeValue renders the assignment, and the §7.1 rejection of a value the
// destination's declaration does not admit, for one destination.
//
// What the schema declares is what binds, and every declaration binds a WIDTH.
// For an integer it is the declared width itself (documentation#32); for an
// `enum` or a `bitfield` it is the width the declaration IMPLIES (MESSAGE_SPEC
// §1) -- the smallest SIGNED type holding every declared constant, the smallest
// UNSIGNED type holding the highest declared `pos` -- and declaredWidthCond
// answers for those. One clause serves four of the six positions a value lands
// in: objValueArm renders this store for a message field, a struct member, a
// struct-array element's member and a union member alike, so a value outside the
// declared width gets one verdict wherever it lands (generator#516).
func (g *gen) storeValue(acc, loc string, fld *ir.Field) []string {
	if fld.Kind == ir.KindArray {
		return g.storeNativeArray(acc, fld.Elem)
	}
	var out []string
	if fld.Kind == ir.KindBool {
		return append(out, fmt.Sprintf("%s = bool(value)", acc))
	}
	// The bound is checked on the value the corelib handed over. Python's int is
	// unbounded, so nothing masks an out-of-range value -- the whole defect this
	// guards was that such a value was simply KEPT -- and the raise aborts the
	// decode before the object is handed back.
	cond, what := widthCond("value", fld.Kind), "width "+fld.Kind.String()
	if cond == "" {
		cond, what = declaredWidthCond("value", fld.Kind, fld.Ref), declaredWidthWhat(fld.Kind)
	}
	if cond != "" {
		out = append(out,
			fmt.Sprintf("if %s:", cond),
			fmt.Sprintf("    raise _SofaDecodeError(%q)",
				fmt.Sprintf("%s: value outside declared %s", loc, what)))
	}
	return append(out, fmt.Sprintf("%s = value", acc))
}

// storeNativeArray renders a native array's store — the array-element and
// matrix-row-element positions, which arrValueArm renders from here too.
//
// It carries NO per-element scan, for any kind. The bound is stated once, in
// on_array_begin, as the (elem_min, elem_max) pair the decoder applies AT each
// element -- which is where it has to be taken anyway, since a scan of the
// finished list cannot reject an element a truncation prevents the array from
// ever completing (§5.2's INVALID over INCOMPLETE). Repeating it here would be a
// second, weaker verdict on a list the decoder had already vetted: a pure-Python
// pass over every element of every array, per message, for nothing.
//
// The two named kinds needed that scan under the withdrawn closed-set bound
// (generator#530): the element channel carries an INTERVAL and nothing else, and
// a gapped set of constants is not an interval nor a mask a range, so the hook
// could state only the hull and the scan closed the gap. MESSAGE_SPEC §1 binds
// both to the width their declaration implies, and a width IS an interval --
// which is §1's own reason for the change -- so the hook now carries the whole
// bound and the scan is gone with the gap it closed.
func (g *gen) storeNativeArray(acc string, elem ir.Kind) []string {
	if elem == ir.KindBool {
		return []string{fmt.Sprintf("%s = [bool(_v) for _v in value]", acc)}
	}
	return []string{fmt.Sprintf("%s = value", acc)}
}

// widthCond renders the out-of-range test for a narrow declared width, or "" for
// u64/i64 and the kinds that carry no width.
func widthCond(v string, k ir.Kind) string {
	lo, hi, ok := ir.NarrowRange(k)
	if !ok {
		return ""
	}
	if lo < 0 {
		return fmt.Sprintf("%s < %d or %s > %d", v, lo, v, hi)
	}
	return fmt.Sprintf("%s > %d", v, hi)
}

// declaredWidthCond is the reject comparison for an `enum` and a `bitfield`,
// MESSAGE_SPEC §1: each is bound by the WIDTH its declaration implies -- for an
// enum the smallest SIGNED type holding every declared constant, for a bitfield
// the smallest UNSIGNED type holding its highest declared `pos`. It returns ""
// for every other kind (widthCond owns those) and wherever the implied width is
// the 64-bit accumulator the value arrives in, where the test is a tautology and
// the clause would be dead code.
//
// A value INSIDE that width is valid even when the schema names no constant for
// it and even when it carries an undeclared bit; only a value outside it is
// malformed input. So an enum {A: 0, B: 1, C: 2, Z: 10} admits 5 and refuses 200,
// and a bitfield declaring positions 0, 1 and 3 admits 4 -- the undeclared bit 2
// -- and refuses 256. An undeclared bit is NOT masked away: masking would turn
// malformed-looking input into a DECLARED combination and report it Ok.
//
// This replaces the set/mask bound of generator#530, which implemented the
// closed-type reading MESSAGE_SPEC carried for six days (doc PR #89, `a50db95`)
// and doc PR #95 (`382159e`) withdrew.
//
// Storage is still never the bound, and here it could not be: Python holds both
// kinds in its own unbounded `int`, so nothing narrows and nothing truncates --
// the whole defect this guards (generator#513) was that an out-of-range value was
// simply KEPT. §1's fourth consequence names that case directly: a receiver that
// cannot hold the field at exactly the declared width holds it wider and MUST
// then enforce the width as an explicit check, because nothing about its storage
// will.
//
// The bitfield test is spelled as a MASK of the width rather than a comparison,
// which is the same single operation the flag mask was: `~0xff` is an
// infinite-precision negative, so it refuses every value above the width and a
// negative one too, and the width edge stays visible in the emitted literal.
func declaredWidthCond(v string, k ir.Kind, ref *ir.TypeRef) string {
	switch k {
	case ir.KindEnum:
		lo, hi, ok := ir.EnumWidthRange(ref)
		if !ok {
			return ""
		}
		return fmt.Sprintf("%s < %d or %s > %d", v, lo, v, hi)
	case ir.KindBitfield:
		hi, ok := ir.BitfieldWidthMax(ref)
		if !ok {
			return ""
		}
		return fmt.Sprintf("(%s & ~0x%x) != 0", v, hi)
	}
	return ""
}

// declaredWidthWhat names the breached declaration in the SofaDecodeError text,
// so the message says which declaration implied the width that was breached.
func declaredWidthWhat(k ir.Kind) string {
	if k == ir.KindEnum {
		return "enum width"
	}
	return "bitfield width"
}

// arrValueArm renders an array scope's arm for one hook: a value element
// (string/blob) or a native row, both keyed by index.
func (g *gen) arrValueArm(sc *pyScope, hook string) []string {
	var want string
	var body []string
	switch sc.elem {
	case ir.KindString, ir.KindBlob:
		want = pyHook(sc.elem)
		body = []string{sc.arrPath + "[fid] = value"}
	case ir.KindArray:
		if !isNativeArrayElem(sc.elemItems.Elem) {
			return nil
		}
		want = pyArrayHook(sc.elemItems.Elem)
		body = g.storeNativeArray(sc.arrPath+"[fid]", sc.elemItems.Elem)
	default:
		return nil // struct/union elements arrive through on_sequence_begin
	}
	if want != hook {
		return nil
	}
	// The slot is already there: a value element is bounded and reserved in
	// on_field, one step earlier, at the header (see arrFieldArm), so the value
	// is a plain indexed store -- which also makes a repeated id replace (§7.4).
	return body
}

// --- on_field ---------------------------------------------------------------

// emitOnField writes the header-time ACCEPT/DECLINE hook.
//
// Two things live here, and both have to be decided at the header, before a
// payload byte is read or an element decoded:
//
//   - the §7.3 tag test for a field the schema BOUNDS. A header whose wire type
//     -- or, for fixlen, whose subtype -- contradicts the declared type is a
//     skipped field, and MESSAGE_SPEC §7.3 is explicit that against a schema
//     bound this clause wins: "the subtype is therefore decided first and the
//     schema bound applied only to a field that survives it". Declining here is
//     what keeps the bound this scope declares in on_schema_bound off a field
//     that is not the declared field's value -- the hook is asked one step
//     later and is told only the id and the announced count/length, so it
//     cannot make that distinction itself.
//   - the DECLINE of an id the scope does not declare at all. That field is not
//     one this handler was ever going to read, so §6.7.2 walks it and §6.2.1
//     forbids a cap to reach it -- and the decoder cannot know that on its own:
//     a field a visitor ACCEPTS is a field it reads, whatever the visitor then
//     does with the value. Saying so here is what keeps a decode that steps over
//     an over-cap field it does not want at COMPLETE.
//
// Neither the schema bound nor the receiver cap is here. The bound is a number
// returned from on_schema_bound; the caps are the three the Decoder is built
// with. Both are applied by the corelib, in the one place that knows what a
// declared count/length means (CORELIB_PLAN §6.2.1), and generated code states
// them rather than comparing against them a second time.
//
// It costs a Field object per field, so it is emitted only when the tree
// actually needs one: corelib-py builds one only for a visitor that overrides
// this method.
func (g *gen) emitOnField(f *pyfile, scopes []*pyScope) {
	type arm struct {
		sc   *pyScope
		body []string
	}
	var arms []arm
	for _, sc := range scopes {
		if g.bind.isBoundScope(sc.id) {
			continue
		}
		var body []string
		if sc.isArr {
			body = g.arrFieldArm(sc)
		} else {
			body = g.objFieldArm(sc)
		}
		if len(body) > 0 {
			arms = append(arms, arm{sc, body})
		}
	}
	if len(arms) == 0 {
		return
	}
	f.line("    def on_field(self, fld: _Field) -> bool:")
	f.line(`        """Accept or decline a field at its HEADER, before its value is read.`)
	f.line("")
	f.line("        An id is declined when the header's wire type -- or, for a fixlen one,")
	f.line("        its subtype -- is not the one its declared type maps to. Such a field is")
	f.line("        SKIPPED, exactly like an unknown id, so neither the bound")
	f.line("        ``on_schema_bound`` declares nor a receiver-side cap may reach it.")
	f.line("")
	f.line("        An id this scope does not declare AT ALL is declined for the same")
	f.line("        reason: it is not a field this handler reads, so it is walked rather")
	f.line("        than materialized, and no receiver cap may reach it. A decode that")
	f.line("        steps over an over-cap field it does not want stays COMPLETE.")
	f.line(`        """`)
	// A scope whose ids are ALL on the destination table declines everything that
	// reaches it, and when that is true of every scope the visitor still serves,
	// the location test decides nothing: the hook is one unconditional decline.
	allDecline := true
	for _, a := range arms {
		if len(a.body) != 1 || !strings.HasPrefix(a.body[0], "return False") {
			allDecline = false
			break
		}
	}
	if allDecline && len(arms) == len(liveScopes(g.bind, scopes)) {
		f.line("        %s", arms[0].body[0])
		f.blank()
		return
	}
	f.line("        c = self._c")
	first := true
	for _, a := range arms {
		f.line("        %s c == %s:", kw(&first), a.sc.name)
		for _, ln := range a.body {
			f.line("            %s", ln)
		}
	}
	f.line("        return True")
	f.blank()
}

// liveScopes are the scopes the visitor still dispatches against: everything the
// destination table does not enter on its own.
func liveScopes(p *bindPlan, scopes []*pyScope) []*pyScope {
	var out []*pyScope
	for _, sc := range scopes {
		if !p.isBoundScope(sc.id) {
			out = append(out, sc)
		}
	}
	return out
}

// objFieldArm renders an object scope's header work, ONE ARM PER DECLARED ID.
//
// Every field the visitor handles -- whatever its kind -- is DECLINED when the
// header does not carry the tag its declared type maps to, so a value that was
// never this field's reaches neither the bound on_schema_bound declares one hook
// later nor the receiver cap the Decoder parked one hook earlier, nor the
// reassembly buffer (declineOnMismatch). §7.3 asks for a skip, and a skipped
// field is never capped (§6.2.1) — the codec drops the parked verdict the moment
// this hook declines. A field on the destination table is not here: the table
// applies the same tag test itself.
//
// The caps themselves are NOT here. The Decoder is handed all three and compares
// them at the count/length header, off any field on_schema_bound declares and off
// any field this hook skips, so a second comparison in generated code would be
// the two routes to one rule §6.2.1 forbids. What generated code still routes is
// the one number the codec cannot see: a WRAPPER array's element index, which is
// a field id and not a count -- handed, with the cap, to the corelib's reserve_*
// call (reserveCall).
//
// Never on an id this scope does not declare, either: the caps used to sit in
// the ELSE of this chain, where they also fired on an unknown id -- a field the
// handler was never going to read, which §6.2.1 says is skipped and "allocates
// nothing", so a decode that steps over an over-cap field it does not want stays
// COMPLETE.
func (g *gen) objFieldArm(sc *pyScope) []string {
	own := g.bind.unboundFields(sc)
	if len(own) == 0 {
		// The destination table carries every id this scope declares, so anything
		// reaching the visitor here is an id the schema does not name -- including
		// one arriving inside a scope the table descended into, which the visitor
		// is not told about (corelib-py#146). All of it is walked, not read.
		return []string{"return False  # every declared id is on the table: this one is unknown"}
	}
	allSeq := true
	for _, fld := range own {
		allSeq = allSeq && isSequenceFramed(fld.Kind, fld.Elem)
	}
	if allSeq {
		// Every id the visitor handles here arrives through on_sequence_begin, so
		// what reaches on_field is either unknown or mistyped (declineOnMismatch).
		return []string{"return False  # every id handled here is framed as a sequence: unknown or mistyped (S7.3)"}
	}
	out := []string{
		fmt.Sprintf("if fld.id not in %s:", pyIDSet(own)),
		"    return False  # not one of this scope's own ids: walked, not read",
	}
	inner := true
	for _, fld := range own {
		out = append(out, fmt.Sprintf("%s fld.id == %d:", kw(&inner), fld.ID))
		out = append(out, indent(declineOnMismatch(fld.Kind, fld.Elem, fld.Name))...)
	}
	return out
}

// arrFieldArm renders an array scope's header work. Every element of a scope
// shares one declared type, so there is no id test in front of any of it -- but
// there is a TAG test, and it comes FIRST:
//
//  1. the §7.3 decline. An element whose wire type (or fixlen subtype)
//     contradicts the declared element type was never this array's element, so
//     neither its index nor its length nor its count may be measured against
//     this array's bounds. It used to sit BEHIND the index bound, which made a
//     mistyped element at an over-capacity index INVALID where §7.3 asks for a
//     skip -- the same ordering corelib-go's and corelib-dart's collectors take
//     for the wrapper arrays they own.
//  2. the §5.1 index bound and the slot: a corelib reserve_* call (reserveCall)
//     judges the index against the schema `maxcount:` as INVALID, or against the
//     receiver cap as a policy rejection where the schema declares none, and
//     only then grows the list to it. A wrapper array announces no count, so the
//     INDEX is the length and the index is what bounds the allocation. The slot
//     is reserved HERE, at the header, rather than in the value hook, so the
//     verdict lands before the payload is read (§5.2: INVALID outranks
//     INCOMPLETE) and the value hook is left a plain indexed store.
//
// An element's own header number -- a string/blob element's byte LENGTH, a
// matrix row's element COUNT -- is not bounded here. Both are count/length words
// the Decoder reads, so it applies the receiver cap to them itself; what it
// cannot see is the INDEX, which is a field id.
//
// A scope whose element opens a scope of its own -- a struct, a union, a wrapper
// row -- has no index bound here either: the element that is bounded is the one
// on_sequence_begin opens, and every header that reaches on_field there is a
// mismatch (declineOnMismatch).
func (g *gen) arrFieldArm(sc *pyScope) []string {
	elem, loc := sc.elem, sc.loc
	var rowElem ir.Kind
	if elem == ir.KindArray {
		rowElem, loc = sc.elemItems.Elem, sc.loc+" row"
	}
	out := declineOnMismatch(elem, rowElem, loc)
	if sc.child >= 0 {
		return out
	}
	return append(out, g.reserveCall(sc, "fld.id"))
}

// pyIDSet renders the scope's declared ids as a set display of literals. CPython
// folds `x in {1, 2, 3}` into a frozenset constant, so the membership test is one
// hash lookup rather than a walk down the id chain -- and it is reached once per
// field, ahead of everything else this hook does.
func pyIDSet(fields []*ir.Field) string {
	if len(fields) == 0 {
		// An empty set display is a dict literal; frozenset() is the constant.
		return "frozenset()"
	}
	ids := make([]string, 0, len(fields))
	for _, f := range fields {
		ids = append(ids, strconv.FormatInt(f.ID, 10))
	}
	return "{" + strings.Join(ids, ", ") + "}"
}

// tagMismatch renders the test that a header does NOT carry the tag its declared
// type maps to -- MESSAGE_SPEC §7.3's wire type, plus the subtype for a fixlen
// one. `elem` is read only for ir.KindArray. Only a VALUE kind has one: a
// sequence-framed kind never reaches on_field well-formed (declineOnMismatch).
//
// A string/blob needs no wire-type test in front of its subtype: `subtype` is
// set only for a fixlen scalar and a fixlen ARRAY, and a fixlen array's subtype
// is always fp32/fp64 (the corelib rejects any other at the header), so
// `subtype == STRING` already says "a fixlen scalar carrying a string". An
// fp32/fp64 scalar or a fixlen ARRAY does need both, because each shares its
// subtype with the other.
func tagMismatch(kind, elem ir.Kind) string {
	if kind == ir.KindString || kind == ir.KindBlob {
		return "fld.subtype != " + pyFixlenSubtype(kind)
	}
	cond := "fld.type != " + pyExpectedWire(&ir.Field{Kind: kind, Elem: elem})
	sub := pyFixlenSubtype(kind)
	if kind == ir.KindArray {
		sub = pyFixlenSubtype(elem)
	}
	if sub != "" {
		cond += " or fld.subtype != " + sub
	}
	return cond
}

// isSequenceFramed reports whether a declared type is written as a
// SEQUENCE_START ... SEQUENCE_END frame: a struct, a union, a wrapper array.
func isSequenceFramed(kind, elem ir.Kind) bool {
	switch kind {
	case ir.KindStruct, ir.KindUnion:
		return true
	case ir.KindArray:
		return !isNativeArrayElem(elem)
	}
	return false
}

// declineOnMismatch renders the §7.3 skip for a position of declared type
// (kind, elem): a header that contradicts the declared type is not this
// position's value, so it is declined here rather than measured against the
// schema bound one hook later.
//
// Declining is what an unknown id gets, which is what §7.3 asks for ("skipped,
// exactly as a field with an unknown id is skipped"), and EVERY declared type
// needs it, whatever its payload: a field a visitor ACCEPTS is a field
// corelib-py reads. A read is capped by the receiver limits and, when the
// message ends inside it, held in the reassembly buffer, which is sized to
// MAX_FIELD_SPAN -- the largest value the schema can carry, not the largest the
// wire can announce. A string is also UTF-8-validated at payload completion,
// which CORELIB_PLAN §6.4.5 forbids on a skip. None of that may reach a skipped
// field (CORELIB_PLAN §6.7.2), so a mismatch is never let through to a typed
// hook that merely has no arm for it.
//
// A sequence-framed type is declined unconditionally: its well-formed header is
// a SEQUENCE_START, which the corelib hands to on_sequence_begin and never to
// on_field, so whatever does arrive here is a mismatch, whatever its tag.
func declineOnMismatch(kind, elem ir.Kind, loc string) []string {
	if isSequenceFramed(kind, elem) {
		return []string{fmt.Sprintf(
			"return False  # %s: framed as a sequence -- any other header is mistyped (S7.3)", loc)}
	}
	return []string{
		fmt.Sprintf("if %s:", tagMismatch(kind, elem)),
		fmt.Sprintf("    return False  # %s: header is not the declared type -- skip it", loc),
	}
}

// --- on_schema_bound --------------------------------------------------------

// emitOnSchemaBound writes the hook that names the count/length the SCHEMA
// declares for a field, or -1.
//
// The comparison itself is the corelib's: it is asked at the count/length
// header, before a payload byte is read or any storage is written, and a wire
// count/length above the answer is INVALID (MESSAGE_SPEC §7.1) while the
// receiver-side cap stops applying to the field (CORELIB_PLAN §6.2.1). Both
// halves matter here -- the second is what keeps a schema-bounded field
// decodable under a tighter deployment cap, which §6.3 states as "never raised
// for a field the schema bounds".
//
// The hook is handed the wire's tag as well as the two integers (corelib-py#135):
// reached from a route with no table entry in front of it, it could not otherwise
// tell its own field's value from a header that reuses the id under a
// contradicting wire type. Generated code does not consult it, and that is
// deliberate -- the §7.3 test runs one hook earlier, in on_field, which DECLINES
// such a header so the field is skipped before any bound or cap can reach it.
// Testing the tag again here would be a second implementation of a rule
// CORELIB_PLAN §5.3.1 requires to have exactly one. The parameters are accepted
// because the decoder passes them positionally, and named for what they are.
//
// Overriding it still costs no object per field: the decoder builds a Field only
// for on_field.
//
// Only a field carrying a count or a length on the wire reaches it: a string or
// blob with a `maxlen`, and a NATIVE array with a `maxcount` (integer and float
// alike). A wrapper array's length is its highest element index, with no count
// header anywhere on the wire, so §5.1 bounds it in on_sequence_begin/on_field
// instead.
func (g *gen) emitOnSchemaBound(f *pyfile, scopes []*pyScope) {
	type arm struct {
		sc   *pyScope
		body []string
	}
	var arms []arm
	for _, sc := range scopes {
		if g.bind.isBoundScope(sc.id) {
			continue
		}
		var body []string
		if sc.isArr {
			body = arrSchemaBoundArm(sc)
		} else {
			body = g.objSchemaBoundArm(sc)
		}
		if len(body) > 0 {
			arms = append(arms, arm{sc, body})
		}
	}
	if len(arms) == 0 {
		return
	}
	f.line("    def on_schema_bound(self, fid: int, n: int, wt, st) -> int:")
	f.line(`        """The count or length the SCHEMA declares for this field, or -1.`)
	f.line("")
	f.line("        Answered at the count/length header, before any payload byte is read.")
	f.line("        A wire count/length above it is INVALID; a field that declares one is")
	f.line("        no longer governed by the receiver-side caps, which bound only what the")
	f.line("        schema left open.")
	f.line("")
	f.line("        ``wt``/``st`` are the header's wire type and fixlen subtype. Neither is")
	f.line("        consulted here: ``on_field`` has already declined a header whose type")
	f.line("        contradicts the one this field declares, so a field that reaches this")
	f.line("        hook is the declared field and no other.")
	f.line(`        """`)
	f.line("        c = self._c")
	first := true
	for _, a := range arms {
		f.line("        %s c == %s:", kw(&first), a.sc.name)
		for _, ln := range a.body {
			f.line("            %s", ln)
		}
	}
	f.line("        return -1")
	f.blank()
}

// objSchemaBoundArm renders an object scope's declarations, one per bounded id.
func (g *gen) objSchemaBoundArm(sc *pyScope) []string {
	var out []string
	inner := true
	for _, fld := range g.bind.unboundFields(sc) {
		var n int64
		var why string
		switch fld.Kind {
		case ir.KindString, ir.KindBlob:
			if !fld.HasMaxlen {
				continue
			}
			n, why = fld.Maxlen, "maxlen"
		case ir.KindArray:
			if !isNativeArrayElem(fld.Elem) || !fld.HasCount {
				continue
			}
			n, why = fld.Count, "count"
		default:
			continue
		}
		out = append(out, fmt.Sprintf("%s fid == %d:", kw(&inner), fld.ID))
		out = append(out, fmt.Sprintf("    return %d  # %s: schema %s", n, fld.Name, why))
	}
	return out
}

// arrSchemaBoundArm renders an array scope's declaration. Every element of a
// scope shares one declared type, so the answer is the same for every index and
// needs no test.
func arrSchemaBoundArm(sc *pyScope) []string {
	switch sc.elem {
	case ir.KindString, ir.KindBlob:
		if sc.elemMaxHas {
			return []string{fmt.Sprintf("return %d  # %s: schema element maxlen", sc.elemMax, sc.loc)}
		}
	case ir.KindArray:
		if isNativeArrayElem(sc.elemItems.Elem) && sc.elemItems.HasCount {
			return []string{fmt.Sprintf("return %d  # %s row: schema count", sc.elemItems.Count, sc.loc)}
		}
	}
	return nil
}

// --- small helpers ----------------------------------------------------------

// kw yields "if" once, then "elif", so a chain can be built in a loop.
func kw(first *bool) string {
	if *first {
		*first = false
		return "if"
	}
	return "elif"
}

func indent(lines []string) []string {
	out := make([]string, len(lines))
	for i, ln := range lines {
		out[i] = "    " + ln
	}
	return out
}

// visitorNeeds reports which sofab names the emitted decode section references.
//
// Read off the EMITTED TEXT rather than re-deriving it from the schema: the
// import line and the code have to agree exactly, and a second walk that says
// "this schema needs FixlenSubtype" is a second implementation of the emitter's
// own conditions -- which is how the import drifted out of lockstep before
// (generator#246). Here they cannot disagree.
func visitorNeeds(section string) (field, wire, fixlen bool) {
	// Substring, not "WireType.": on_array_begin names the type as a bare
	// parameter annotation, with no member access after it.
	return strings.Contains(section, "def on_field("),
		usesName(section, "_WireType", ".", ","),
		usesName(section, "_FixlenSubtype", ".")
}

// usesName reports whether `text` uses the module-level `name` the way the
// emitters write it: not as part of a longer identifier (a class `WireType_`, a
// private `_WireType__Visitor`, an inline type `M_WireType`), not as an
// attribute (`self._o.WireType`), and followed by one of `next` -- `.` for a
// member access, `(` for a call, `,` for a parameter annotation. A name spelled
// by the schema can take none of those shapes in the decode section, so an
// import is never added for a use that is not one (pyflakes F401).
func usesName(text, name string, next ...string) bool {
	for i := 0; ; {
		j := strings.Index(text[i:], name)
		if j < 0 {
			return false
		}
		at := i + j
		i = at + len(name)
		if at > 0 {
			if c := text[at-1]; c == '.' || c == '_' || isIdentByte(c) {
				continue
			}
		}
		for _, n := range next {
			if strings.HasPrefix(text[i:], n) {
				return true
			}
		}
	}
}

func isIdentByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// isIntArrayElem reports whether a native array element rides the integer array
// wire types -- the ones on_array_begin is called for. fp32/fp64 arrays are
// fixlen-framed, carry no declared width to state, and are moved into their
// destination in one piece, so the corelib does not call the hook for them.
func isIntArrayElem(k ir.Kind) bool {
	switch k {
	case ir.KindFP32, ir.KindFP64:
		return false
	}
	return isNativeArrayElem(k)
}

// emitOnArrayBegin writes the integer-array header hook.
//
// It is the only point at which anything can be said about an array's ELEMENTS:
// the typed hook below it receives them already decoded, so a scan there is
// exact for an array that arrives and never runs for one that does not -- and a
// message truncated behind an out-of-width element is exactly the case where a
// malformed verdict must outrank a truncated one. The declared width is
// therefore STATED here and applied by the decoder at each element.
//
// The element WIDTH is all that is left here. The schema capacity is declared
// in on_schema_bound, which the corelib asks one hook earlier -- so the count
// verdict still lands before the first element, and it lands in the one place
// that applies a declared bound (CORELIB_PLAN §6.2.1).
func (g *gen) emitOnArrayBegin(f *pyfile, scopes []*pyScope) {
	type arm struct {
		sc   *pyScope
		body []string
	}
	var arms []arm
	for _, sc := range scopes {
		if g.bind.isBoundScope(sc.id) {
			continue
		}
		var body []string
		if sc.isArr {
			body = g.arrArrayBeginArm(sc)
		} else {
			body = g.objArrayBeginArm(sc)
		}
		if len(body) > 0 {
			arms = append(arms, arm{sc, body})
		}
	}
	if len(arms) == 0 {
		return
	}
	f.line("    def on_array_begin(self, fid: int, wtype: _WireType, count: int):")
	f.line("        \"\"\"An integer array's header, before any element is decoded.")
	f.line("")
	f.line("        Returns the element bound as the INTERVAL this hook carries, for the")
	f.line("        decoder to apply AT each element, so a value outside it is rejected")
	f.line("        whether the array completes or is cut short behind it. For an integer")
	f.line("        element that interval is the declared width; for an ``enum`` or a")
	f.line("        ``bitfield`` it is the width the declaration implies -- the smallest")
	f.line("        signed type holding every constant, the smallest unsigned type holding")
	f.line("        the highest ``pos``. The schema capacity is not checked here:")
	f.line("        ``on_schema_bound`` declares it one hook earlier.")
	f.line("        \"\"\"")
	f.line("        c = self._c")
	first := true
	for _, a := range arms {
		f.line("        %s c == %s:", kw(&first), a.sc.name)
		for _, ln := range a.body {
			f.line("            %s", ln)
		}
	}
	f.line("        return None")
	f.blank()
}

// objArrayBeginArm renders an object scope's integer-array arms.
func (g *gen) objArrayBeginArm(sc *pyScope) []string {
	var out []string
	inner := true
	for _, fld := range g.bind.unboundFields(sc) {
		if fld.Kind != ir.KindArray || !isIntArrayElem(fld.Elem) {
			continue
		}
		body := arrayBeginBody(fld.Elem, fld.ElemRef)
		if len(body) == 0 {
			continue
		}
		out = append(out, fmt.Sprintf("%s fid == %d:", kw(&inner), fld.ID))
		out = append(out, indent(body)...)
	}
	return out
}

// arrArrayBeginArm renders an array scope's integer ROW arm, keyed by row index.
func (g *gen) arrArrayBeginArm(sc *pyScope) []string {
	if sc.elem != ir.KindArray || !isIntArrayElem(sc.elemItems.Elem) {
		return nil
	}
	return arrayBeginBody(sc.elemItems.Elem, sc.elemItems.ElemRef)
}

// arrayBeginBody is the shared body: state the bound the decoder applies AT each
// element, as the (elem_min, elem_max) INTERVAL that hook can carry.
//
// That interval is the WHOLE bound now, for every kind. For an integer element it
// is the declared width; for an `enum` or a `bitfield` it is the width the
// declaration implies (MESSAGE_SPEC §1) -- the smallest signed type holding every
// constant, the smallest unsigned type holding the highest `pos`. It is worth
// stating here rather than scanning the assembled list, because it refuses an
// out-of-width element whether the array completes or is cut short behind that
// element, which is where §5.2 requires INVALID to dominate INCOMPLETE and where
// a scan cannot reach.
//
// Under the withdrawn closed-set bound (generator#530) the two named kinds could
// state only the HULL of their declaration here -- a gapped set and a mask are
// not intervals -- and storeNativeArray scanned for the rest, leaving the
// truncation case open. A width fits this channel exactly, which is the reason §1
// gives for binding them by one: an array's elements are consumed inside the
// corelib loop, so a bound must cross it as an interval.
//
// Empty where the implied width IS the value domain the element arrives in --
// u64/i64, an enum needing i64, a bitfield whose highest `pos` is 32 or above --
// because there is nothing to narrow, so the base class's default answer will do
// and no arm is worth a dispatch.
func arrayBeginBody(elem ir.Kind, ref *ir.TypeRef) []string {
	lo, hi, ok := ir.NarrowRange(elem)
	switch elem {
	case ir.KindEnum:
		// BOTH sides, always. An enum array travels as WT_ARRAY_SIGNED, so a
		// negative element is expressible on the wire, and the implied width is
		// signed whatever the constants are -- an enum bounded as an i8 must refuse
		// -129 as surely as 128. Handing the hook `elem_min=None` dropped the lower
		// half of a bound ir.EnumWidthRange already knows.
		lo, hi, ok = ir.EnumWidthRange(ref)
	case ir.KindBitfield:
		// One-sided: a bitfield array is WT_ARRAY_UNSIGNED, whose own floor is 0.
		var max uint64
		max, ok = ir.BitfieldWidthMax(ref)
		if ok {
			return []string{fmt.Sprintf("return (None, None, %d)", max)}
		}
	}
	if !ok {
		return nil
	}
	if lo < 0 {
		return []string{fmt.Sprintf("return (None, %d, %d)", lo, hi)}
	}
	return []string{fmt.Sprintf("return (None, None, %d)", hi)}
}
