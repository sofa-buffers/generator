package java

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/sofa-buffers/generator/internal/ir"
)

// frameKind classifies a decode location in the flat-visitor state machine.
type frameKind int

const (
	fkNormal    frameKind = iota // object location: scalar/composite field routing
	fkSeqLeaf                    // string/blob array: elements via string/blob cb
	fkSeqObj                     // struct/union array: sequenceBegin adds an element
	fkNativeMat                  // nested array, native inner: arrayBegin/arrayXxx per row
	fkSeqMat                     // nested array, sequence inner: sequenceBegin adds a row
)

type frame struct {
	idx    int
	kind   frameKind
	loc    string
	path   string      // fkNormal: object path
	fields []*ir.Field // fkNormal
	// uni marks an fkNormal frame whose object is a UNION: its fields are the
	// options, and every store into one goes through the union's setter or
	// mutable accessor, which is what selects the option (MESSAGE_SPEC §7.4.1).
	uni bool
	// array (fkSeqLeaf/fkSeqObj/fkNativeMat/fkSeqMat):
	listExpr  string      // the List<...> accessor this frame collects into
	elemKind  ir.Kind     // fkSeqLeaf: KindString / KindBlob
	childLoc  string      // fkSeqObj: element loc; fkSeqMat: inner-row loc
	elemType  string      // fkSeqObj: java class for `new X()`
	innerElem ir.Kind     // fkNativeMat: inner element kind
	innerRef  *ir.TypeRef // fkNativeMat: inner element ref (an enum/bitfield's declared width)
	// schema bounds, for the receiver-side decode limits (generator#102):
	elemMaxHas    bool // fkSeqLeaf: the string/blob element declares a maxlen
	innerHasCount bool // fkNativeMat: the inner array declares a count
	// innerCap is the inner array's own schema count N (-1 == none) -- the bound on
	// a ROW's element count, which `cap` above does not give: cap bounds the row's
	// ID against the outer array's capacity. Both are needed, and for different
	// reasons: the id bound stops an over-index gap-fill, this one stops a row
	// header claiming more elements than the schema allows it (§7.1).
	innerCap int64
	// cap is the wrapper array's schema count bound N (-1 == no count). N is a
	// CAPACITY, not a length (MESSAGE_SPEC §3): it never reaches the wire and never
	// adds elements the wire did not carry. All it does here is bound the array --
	// an element id >= N is a schema-bound violation (§5.1/§7 — issue #142),
	// rejected as INVALID before the List grows, which also bounds the id-keyed gap
	// fill against an over-index heap-amplification DoS. Set on every array frame.
	cap int64
	// emax is the fkSeqLeaf string/blob element's schema maxlen L (-1 == no
	// bound): an element whose wire byte length exceeds L is malformed input,
	// rejected as INVALID (MESSAGE_SPEC §7.1) before any bytes accumulate, never
	// truncated. Set on fkSeqLeaf.
	emax int64
}

// capOf maps a schema fixed-count bound to a frame's cap: N when the array
// declares a count, -1 (dynamic/unbounded) otherwise.
func capOf(hasCount bool, count int64) int64 {
	if hasCount {
		return count
	}
	return -1
}

// boundOf maps a schema string/blob maxlen to a frame's emax: L when the
// element declares a maxlen, -1 (unbounded) otherwise.
func boundOf(hasMax bool, max int64) int64 {
	if hasMax {
		return max
	}
	return -1
}

func (g *gen) frames(m *ir.Message) []frame {
	var out []frame
	var walk func(loc, path string, fields []*ir.Field, uni bool)
	var addArray func(loc, listExpr string, elem ir.Kind, ref *ir.TypeRef, items *ir.ArrayElem, elemMaxHas bool, elemMax, cap int64)
	walk = func(loc, path string, fields []*ir.Field, uni bool) {
		out = append(out, frame{kind: fkNormal, loc: loc, path: path, fields: fields, uni: uni})
		for _, fld := range fields {
			switch {
			case fld.Kind == ir.KindStruct || fld.Kind == ir.KindUnion:
				walk(locChild(loc, fld.Name), memberPath(path, fld, uni), fld.Ref.Target.Fields, fld.Kind == ir.KindUnion)
			case fld.Kind == ir.KindArray && seqArrayElem(fld.Elem):
				addArray(locChild(loc, fld.Name), memberPath(path, fld, uni), fld.Elem, fld.ElemRef, fld.ElemItems, fld.ElemMaxHas, fld.ElemMax, capOf(fld.HasCount, fld.Count))
			}
		}
	}
	// addArray registers the frame(s) entered inside the wrapper sequence of a
	// sequence-typed array (string/blob/struct/union/nested). listExpr is the List
	// accessor the frame collects into; `row` reaches the element the current
	// element id names (never the last-appended one -- see the placement notes on
	// sequenceBegin/arrayBegin); cap is the array's schema count bound (-1 == none).
	addArray = func(loc, listExpr string, elem ir.Kind, ref *ir.TypeRef, items *ir.ArrayElem, elemMaxHas bool, elemMax, cap int64) {
		row := listExpr + ".get(" + elemIdxVar(loc) + ")"
		switch elem {
		case ir.KindString, ir.KindBlob:
			out = append(out, frame{kind: fkSeqLeaf, loc: loc, listExpr: listExpr, elemKind: elem, elemMaxHas: elemMaxHas, cap: cap, emax: boundOf(elemMaxHas, elemMax)})
		case ir.KindStruct, ir.KindUnion:
			elemLoc := loc + "_e"
			out = append(out, frame{kind: fkSeqObj, loc: loc, listExpr: listExpr, childLoc: elemLoc, elemType: g.refType(ref), cap: cap})
			// The element id IS the array index (MESSAGE_SPEC §5.1), so the element
			// a child field writes into is the one sequenceBegin PLACED at that
			// index -- NOT the last one appended. Java's flat visitor has no
			// per-element child visitor to carry the position (a nested-visitor
			// backend just returns a pointer to dest[id]), so the index is parked in
			// a visitor field and the child accessor path reads it back.
			walk(elemLoc, listExpr+".get("+elemIdxVar(loc)+")", ref.Target.Fields, elem == ir.KindUnion)
		case ir.KindArray:
			// A row of a matrix / an array-of-wrapper-arrays is placed at the index
			// its element id names, exactly like every other element kind, so the
			// row accessor reads that index back out of a visitor field rather than
			// reaching for the last-appended row. Appending would shift every later
			// row down by one across an interior id gap -- which an omitted
			// all-default row now makes reachable (§2).
			if nativeArrayElem(items.Elem) {
				out = append(out, frame{kind: fkNativeMat, loc: loc, listExpr: listExpr, innerElem: items.Elem, innerRef: items.ElemRef, innerHasCount: items.HasCount, innerCap: capOf(items.HasCount, items.Count), cap: cap})
			} else {
				innerLoc := loc + "_e"
				out = append(out, frame{kind: fkSeqMat, loc: loc, listExpr: listExpr, childLoc: innerLoc, cap: cap})
				addArray(innerLoc, row, items.Elem, items.ElemRef, items.ElemItems, items.ElemMaxHas, items.ElemMax, capOf(items.HasCount, items.Count))
			}
		}
	}
	walk("Root", "m", m.Fields, false)
	for i := range out {
		out[i].idx = i
	}
	return out
}

// emitSequenceEnd writes sequenceEnd(): pop the location stack, and nothing else.
//
// A wrapper array's decoded length is *highest present id + 1* (MESSAGE_SPEC
// §5.1) -- the elements that arrived are the whole value. A declared `maxcount: N` is
// a CAPACITY (§3): it bounds the element ids (see indexBound) but never adds
// elements the wire did not carry, so there is nothing to fill in when the scope
// closes.
func (g *gen) emitSequenceEnd(f *jfile) {
	f.line("    public void sequenceEnd() { cur = sp > 0 ? stk[--sp] : 0; }")
}

// elemIdxVar is the visitor field holding the array index of the wrapper-array
// element currently being decoded at loc -- the struct/union element of a
// fkSeqObj, or the row of a fkSeqMat / fkNativeMat. Java's flat visitor has no
// per-element child visitor to carry the position (a nested-visitor backend just
// returns a pointer to dest[id]), so the index is parked in a visitor field and
// the child accessor path reads it back. Non-identifier characters in loc are
// folded to '_' so the name is always a legal Java identifier.
func elemIdxVar(loc string) string {
	var b strings.Builder
	b.WriteString("_ex_")
	for _, r := range loc {
		switch {
		case r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// indexBound settles a wrapper array's element INDEX: which of the two bounds of
// CORELIB_PLAN §6.2.1 governs it, and where that bound is taken.
//
// A wrapper array carries no count HEADER: its elements are keyed by an
// unbounded varint index, and an id-keyed collector grows the container to
// id + 1, so the index IS the array's length (MESSAGE_SPEC §5.1 — two elements
// at id 0 and id 16383 are a 16384-slot container). That makes a single
// over-index element an amplification vector by itself, and it is the INDEX that
// has to be bounded: capping how many elements arrived would not bound the
// allocation at all, because a sparse array allocates by its highest id.
//
// It returns the Bound to pass INTO the corelib call, and exactly one of the two
// bounds is ever live (ARCHITECTURE §9.5):
//
//   - schema `maxcount: N` — Bound.schema(N), and a breach is INVALID_MSG (issue
//     #142, MESSAGE_SPEC §7.1): the bytes contradict the schema both peers agreed
//     on. A `maxcount` is a CAPACITY, so the corelib refuses `id >= N`.
//   - no count — the receiver cap, Bound.receiver(MAX_DYN_ARRAY_COUNT), and a
//     breach is LIMIT_EXCEEDED (issue #387): the bytes are well-formed and the
//     same message decodes under a looser cap, so folding this into INVALID is
//     forbidden by §6.2.1.
//
// Either way the comparison is the corelib's and nothing is emitted in front of
// the call: the verdict travels with the number inside the Bound, so there is one
// implementation of each rule and never both on one field. Every wrapper-array
// placement goes through the corelib — Seq.placeElem for a string or blob
// element, Seq.reserveElem for a struct, union or nested-array element,
// Seq.reserveRow and the primitive reserveRow* factories for a matrix row — and
// each compares the bound it is handed BEFORE it grows anything (CORELIB_PLAN §7.2
// item 8). The sites with no placement to ride — the length word of a string or
// blob element, and a native row's header ahead of its element count — name the
// same Bound on Seq.checkIndex (see fixlenBeginArms and emitArrayBegin).
//
// Both are static final constants of the visitor (schemaCountConst, and the
// CAP_DYN_ARRAY_COUNT emitted beside MAX_DYN_ARRAY_COUNT), built once rather than
// per call, so the JIT folds each into the comparison it guards.
//
// A row's own element COUNT is a different number and stays in generated code
// beside this: one argument cannot carry both, and an inner array the schema
// bounds can sit inside an outer one it does not.
func (g *gen) indexBound(cap int64) string {
	if cap >= 0 {
		return schemaCountConst(cap)
	}
	if !g.limArr {
		panic("java: dynamic wrapper array with no array cap -- every target has a finite default (§9.5)")
	}
	return "CAP_DYN_ARRAY_COUNT"
}

// schemaCountConst names the visitor's `Bound.schema(n)` constant for a wrapper
// array whose schema declares `count: n`. One per distinct count, shared by every
// array that declares it (see schemaCounts).
func schemaCountConst(n int64) string {
	return fmt.Sprintf("SCHEMA_COUNT_%d", n)
}

// schemaCounts returns, ascending and without repeats, the `maxcount` of every
// wrapper array in this message the schema bounds — exactly the set of
// schemaCountConst constants indexBound will name, because every non-normal frame
// is placed through one Seq call that takes its index bound. The twin of
// needsArrayCapBound for the schema half.
func schemaCounts(fs []frame) []int64 {
	seen := map[int64]bool{}
	var out []int64
	for _, fr := range fs {
		if fr.kind != fkNormal && fr.cap >= 0 && !seen[fr.cap] {
			seen[fr.cap] = true
			out = append(out, fr.cap)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// needsArrayCapBound reports whether any wrapper-array placement in this message
// actually takes the receiver cap as an argument — a string/blob element, a
// struct/union element, a matrix row or a native matrix row the schema leaves
// uncounted. Only then is the `Bound` constant emitted: the array cap can be live
// for a message whose every array guard is generated (an unbounded native array's
// COUNT is one), and a Bound nothing references is a constant nobody can read the
// purpose of.
func needsArrayCapBound(fs []frame) bool {
	for _, fr := range fs {
		if fr.kind != fkNormal && fr.cap < 0 {
			return true
		}
	}
	return false
}

// locIndex maps a loc name to its index (for sequenceBegin targets).
func locIndex(fs []frame, loc string) int {
	for _, fr := range fs {
		if fr.loc == loc {
			return fr.idx
		}
	}
	return 0
}

// activeLimits reports which receiver-side decode limits (generator#102) apply
// to this visitor: the limit must be configured AND the message must reach at
// least one schema-unbounded field of that kind — an unbounded native array
// (count header via arrayBegin), an unbounded string/blob (length via the
// `total` parameter), or a wrapper array the schema leaves uncounted. Otherwise
// the constant is not emitted at all, and neither is anything that would name
// it: no guard, and no cap on a corelib call (see payloadCap, indexBound).
// An unset or inert key leaves the output byte-identical.
func (g *gen) activeLimits(fs []frame) (limArr, limStr, limBlob bool) {
	for _, fr := range fs {
		switch fr.kind {
		case fkNormal:
			for _, fld := range fr.fields {
				switch {
				case fld.Kind == ir.KindArray && nativeArrayElem(fld.Elem) && !fld.HasCount:
					limArr = true
				case fld.Kind == ir.KindString && !fld.HasMaxlen:
					limStr = true
				case fld.Kind == ir.KindBlob && !fld.HasMaxlen:
					limBlob = true
				}
			}
		case fkSeqLeaf:
			if !fr.elemMaxHas {
				if fr.elemKind == ir.KindString {
					limStr = true
				} else {
					limBlob = true
				}
			}
		case fkNativeMat:
			if !fr.innerHasCount {
				limArr = true
			}
		}
		// Any wrapper array the schema leaves uncounted makes the array cap live:
		// since generator#387 it bounds that array's element INDEX, which is the
		// array's length (§9.5). This is separate from the count conditions above
		// -- a message whose only unbounded array is a string wrapper has no count
		// header anywhere and still needs the constant.
		if fr.kind != fkNormal && fr.cap < 0 {
			limArr = true
		}
	}
	return limArr && g.limits.arrayHas, limStr && g.limits.stringHas, limBlob && g.limits.blobHas
}

// limitThrow renders the generator#102 rejection: the same unchecked wrapper the
// schema guards reach through Sofab.invalid (a Visitor callback cannot throw the
// checked SofabException), but spelled out here because its category is
// LIMIT_EXCEEDED — a receiver policy error, kept distinct from wire malformation,
// and deliberately not covered by Sofab.invalid.
func limitThrow(name, noun string, limit int64) string {
	return fmt.Sprintf("throw new java.io.UncheckedIOException(new SofabException(SofabError.LIMIT_EXCEEDED, \"%s: %s %d\"));",
		name, noun, limit)
}

// limitThrowGuard is limitThrow behind a condition, for arms that also do work
// when the guard passes.
func limitThrowGuard(cond, name, noun string, limit int64) string {
	return fmt.Sprintf("if (%s) %s", cond, limitThrow(name, noun, limit))
}

// locName is the human-readable field path of a frame loc for error details:
// the loc minus its "Root_" prefix (element hops keep their "_e" suffix).
func locName(loc string) string {
	if len(loc) > 5 && loc[:5] == "Root_" {
		return loc[5:]
	}
	return loc
}

// maxlenThrow renders the schema-maxlen rejection (MESSAGE_SPEC §7.1): a bounded
// string/blob whose wire byte length exceeds its declared maxlen is malformed
// input, so it fails the decode with INVALID_MSG — Sofab.invalid, the corelib's
// unchecked channel for exactly this (a Visitor callback cannot throw the checked
// SofabException), kept distinct from the generator#102 LIMIT_EXCEEDED
// receiver-policy cap on schema-unbounded fields.
func maxlenThrow(name, noun string, max int64) string {
	return fmt.Sprintf("throw Sofab.invalid(\"%s: %s above schema maxlen %d\");", name, noun, max)
}

// widthThrow renders the §7.1 rejection for a store into a destination the schema
// declares with Kind k — and, for a composite kind, `ref` carries the rest of
// that declaration. Rejected through the same unchecked INVALID_MSG channel as
// maxlenThrow. "" when nothing reachable can breach the bound: the 64-bit kinds,
// whose range IS the accumulator the value arrives in, and a bitfield declaring
// all 64 positions.
//
// What the schema declares is what binds, and every declaration binds a WIDTH
// (MESSAGE_SPEC §7.1, documentation#32): a `u8`/`u16`/`u32`/`i8`/`i16`/`i32`
// destination receiving a value outside its declared range is malformed input —
// never masked to the width, never kept. An `enum` and a `bitfield` bind the
// width their declaration IMPLIES (§1) — the smallest signed type holding every
// constant, the smallest unsigned type holding the highest `pos` — and
// declaredWidthCond answers for those.
//
// One clause serves every position. The scalar, struct-member, struct-array
// member and union-member stores are ONE arm per kind serving four positions
// (emitScalarCb walks each scope, the arm text does not change), and the native
// array element and matrix row element carry the same clause, so a value the
// schema does not declare gets one verdict wherever it lands (generator#516).
//
// The `value < 0` term is not redundant on the unsigned side of a WIDTH. The
// corelib delivers an unsigned wire value as a Java `long`, which has no unsigned
// type: a u64 at or above 2^63 arrives with its sign bit set, so `value > 255`
// alone would read it as negative and let precisely the largest values through
// the guard. Treating negative as out-of-range is correct for every narrow kind,
// since all of their maxima are below 2^63. A bitfield needs no such term at all:
// its test is a mask on the raw bits, and a value with bit 63 set is refused by
// exactly the same expression unless position 63 is declared.
func widthThrow(k ir.Kind, ref *ir.TypeRef, name string) string {
	cond, what := widthTest(k, ref, "value")
	if cond == "" {
		return ""
	}
	return fmt.Sprintf("if (%s) throw Sofab.invalid(\"%s: value outside declared %s\"); ", cond, name, what)
}

// widthTest is the out-of-width comparison on the expression v, and the name of
// the declaration it breaches; ("", "") when the kind's range IS the long it is
// held in. The decode store (widthThrow, on the delivered `value`) and the encode
// guard (encodeWidthGuard, on the field itself) share it, so a value the decoder
// refuses is exactly a value the encoder refuses.
func widthTest(k ir.Kind, ref *ir.TypeRef, v string) (cond, what string) {
	if cond = widthCond(k, v); cond != "" {
		return cond, "width " + k.String()
	}
	if cond = declaredWidthCond(k, ref, v); cond != "" {
		return cond, declaredWidthWhat(k)
	}
	return "", ""
}

// widthCond is the declared-integer-width half of widthThrow's comparison.
//
// Spelled as the pair of comparisons the declared width IS, not as the
// equivalent one-operation forms ((value & ~255L) != 0 for an unsigned width,
// (byte) value != value for a signed one). Those were tried: worth 42 Ir on
// the arena's fifty elements and −40 on vehicle_telemetry, i.e. nothing, and
// generated code is read by people who have the schema and nothing else.
func widthCond(k ir.Kind, v string) string {
	lo, hi, ok := ir.NarrowRange(k)
	if !ok {
		return ""
	}
	if lo < 0 {
		return fmt.Sprintf("%s < %dL || %s > %dL", v, lo, v, hi)
	}
	return fmt.Sprintf("%s < 0 || %s > %dL", v, v, hi)
}

// declaredWidthCond is the reject comparison for an `enum` and a `bitfield`,
// MESSAGE_SPEC §1: each is bound by the WIDTH its declaration implies — for an
// enum the smallest SIGNED type holding every declared constant, for a bitfield
// the smallest UNSIGNED type holding its highest declared `pos`. It returns ""
// for every other kind (widthCond owns those) and wherever the implied width is
// the 64-bit accumulator itself, where the test is a tautology and the clause
// would be dead code.
//
// A value INSIDE that width is valid even when the schema names no constant for
// it and even when it carries an undeclared bit; only a value outside it is
// malformed input. So an enum {RED=1, GREEN=2, BLUE=3} admits 5 and refuses 200,
// and a bitfield declaring positions 0, 1 and 3 admits 4 — the undeclared bit 2 —
// and refuses 256. An undeclared bit is NOT masked away: masking would turn
// malformed-looking input into a DECLARED combination and report it Ok.
//
// This replaces the set/mask bound of generator#530, which implemented the
// closed-type reading MESSAGE_SPEC carried for six days (doc PR #89, `a50db95`)
// and doc PR #95 (`382159e`) withdrew. Both bounds are ordinary intervals now,
// which is §1's own reason for the change: an array's elements are consumed
// inside the corelib loop, so a bound must cross that channel as an interval,
// and a width fits where a set does not.
//
// Storage is still never the bound. Java holds both kinds in a `long` — §1
// leaves the carrier to the target — so the comparison runs on the RAW
// accumulator, ahead of any narrowing, and a field whose declared positions are
// 0..3 does not become 0..2^63 valid because of it. §1's fourth consequence
// names this case directly: a receiver that cannot hold the field at exactly the
// declared width holds it wider and MUST then enforce the width as an explicit
// check, because nothing about its storage will.
func declaredWidthCond(k ir.Kind, ref *ir.TypeRef, v string) string {
	switch k {
	case ir.KindEnum:
		lo, hi, ok := ir.EnumWidthRange(ref)
		if !ok {
			return ""
		}
		return fmt.Sprintf("%s < %dL || %s > %dL", v, lo, v, hi)
	case ir.KindBitfield:
		// Spelled as a mask rather than `value < 0 || value > hi`: the corelib
		// delivers an unsigned wire value as a Java `long`, so a u64 at or above
		// 2^63 arrives with its sign bit set, and one mask on the raw bits
		// refuses both an over-width value and that sign-bit case in a single
		// operation. widthThrow's doc comment covers the same hazard.
		hi, ok := ir.BitfieldWidthMax(ref)
		if !ok {
			return ""
		}
		return fmt.Sprintf("(%s & ~0x%xL) != 0", v, hi)
	}
	return ""
}

// declaredWidthWhat names the breached declaration in the INVALID_MSG text, so
// the message says which declaration implied the width that was breached.
func declaredWidthWhat(k ir.Kind) string {
	if k == ir.KindEnum {
		return "enum width"
	}
	return "bitfield width"
}

// emitStringCb writes the string() visitor callback: the destination gate, the
// schema and receiver bounds, then the corelib accumulator that reassembles a
// split payload and validates it.
//
// A message that declares no string at all still gets the callback — Visitor
// declares it, and the corelib still delivers string fields to a message that
// has none — but its body is EMPTY. Every string reaching it is by definition
// skipped, and an empty body is what skipping means: decoding one only to drop
// it would validate a payload nobody reads, which is what CORELIB_PLAN §6.4
// forbids (generator#257). Java rejects unreachable statements, so this is a
// separate shape rather than a guard placed in front of dead code.
func (g *gen) emitStringCb(f *jfile, fs []frame, limStr bool) {
	f.line("    public void string(int id, int total, int offset, byte[] data, int chunkOffset, int chunkLength) {")
	defer f.line("    }")

	dests := kindDests(fs, ir.KindString)
	if len(dests) == 0 {
		f.line("        // No field of this message is a string, so every string payload the")
		f.line("        // decoder delivers is skipped whole -- its bytes are never inspected.")
		return
	}
	// The receiver cap rides ON the accumulator call (§6.2.1); where it has to be
	// resolved per destination it rides on the destination gate below, which
	// already dispatches on exactly that.
	decl, capArg := payloadCap(dests, "CAP_DYN_STRING_LEN", limStr)
	capConst := ""
	if decl {
		emitCapDecl(f, "CAP_DYN_STRING_LEN")
		capConst = "CAP_DYN_STRING_LEN"
	}
	g.emitDestGuard(f, fs, dests, capConst)
	// The accumulator answers a whole-in-one-chunk payload straight out of the
	// input array and buffers only a split one, validates UTF-8 once the payload
	// is complete, and refuses an announced length above the cap it is handed
	// before it does either; null means more chunks are still to come.
	f.line("        String _s = acc.string(total, offset, data, chunkOffset, chunkLength, %s);", capArg)
	f.line("        if (_s == null) return;")
	f.line("        switch (cur) {")
	for _, fr := range fs {
		if fr.kind == fkSeqLeaf && fr.elemKind == ir.KindString {
			// Elements are keyed by index id (MESSAGE_SPEC S2): a default (empty)
			// element is omitted on the wire, so the value is placed at its id and any
			// gap below it filled with the element default (""). That is Seq.placeElem's
			// whole job -- the same code for every schema, its schema dependence carried
			// by the bound, the element type and the default (ARCHITECTURE §8) -- and it
			// takes the array's index bound as its last argument, so both verdicts --
			// INVALID past a schema count, LIMIT_EXCEEDED past the cap -- are the
			// corelib's and never appear here.
			f.line("        case %d: Seq.placeElem(%s, id, \"\", _s, %s); break;", fr.idx, fr.listExpr, g.indexBound(fr.cap))
			continue
		}
		if fr.kind != fkNormal {
			continue
		}
		var arms []string
		for _, fld := range fr.fields {
			if fld.Kind == ir.KindString {
				arms = append(arms, jcase(fld.ID, memberStore(&fr, fld, "_s")))
			}
		}
		if len(arms) > 0 {
			g.frameSwitch(f, fr.idx, arms)
		}
	}
	f.line("        }")
}

// emitBlobCb writes the blob() visitor callback: the destination gate, the
// schema and receiver bounds, then the corelib accumulator that reassembles a
// split payload.
//
// It is the twin of emitStringCb minus the UTF-8 validation, and that now
// includes the destination gate. The gate used to be string-only, on the
// reasoning that a blob carries no encoding and so has nothing to validate --
// but validation was never the only thing behind it. A blob at an id this scope
// does not declare was still fed to acc.blob(), which sizes a byte[] from the
// wire `total` and copies the payload into it, only for the switch below to find
// no arm and drop it. A 1 MiB blob at an unknown id therefore cost 1 MiB of heap
// for a field nobody reads: a payload MATERIALIZED where MESSAGE_SPEC §7.3 says
// the bytes are walked over, and storage sized from the wire for a value that is
// never delivered (CORELIB_PLAN §6.2.1, §6.6, §6.7.2). Kotlin has gated both
// callbacks since it was written; this is Java catching up.
//
// A message that declares no blob at all still gets the callback -- Visitor
// declares it, and the corelib still delivers blob fields to a message that has
// none -- but its body is EMPTY, for the same reason emitStringCb's is: an empty
// body IS the skip. Java rejects unreachable statements, so this is a separate
// shape rather than a guard placed in front of dead code.
func (g *gen) emitBlobCb(f *jfile, fs []frame, limBlob bool) {
	f.line("    public void blob(int id, int total, int offset, byte[] data, int chunkOffset, int chunkLength) {")
	defer f.line("    }")

	dests := kindDests(fs, ir.KindBlob)
	if len(dests) == 0 {
		f.line("        // No field of this message is a blob, so every blob payload the decoder")
		f.line("        // delivers is skipped whole -- its bytes are never copied out.")
		return
	}
	// The receiver cap rides ON the accumulator call (§6.2.1), and where it has to
	// be resolved per destination it rides on the destination gate below — the
	// same shape emitStringCb takes, which is only available here because that
	// gate now covers blobs too.
	decl, capArg := payloadCap(dests, "CAP_DYN_BLOB_LEN", limBlob)
	capConst := ""
	if decl {
		emitCapDecl(f, "CAP_DYN_BLOB_LEN")
		capConst = "CAP_DYN_BLOB_LEN"
	}
	g.emitDestGuard(f, fs, dests, capConst)
	// The accumulator answers a whole-in-one-chunk payload straight out of the
	// input array and buffers only a split one, and refuses an announced length
	// above the cap it is handed before it does either; null means more chunks
	// are still to come.
	f.line("        byte[] _b = acc.blob(total, offset, data, chunkOffset, chunkLength, %s);", capArg)
	f.line("        if (_b == null) return;")
	f.line("        switch (cur) {")
	for _, fr := range fs {
		if fr.kind == fkSeqLeaf && fr.elemKind == ir.KindBlob {
			// The twin of the string element above, down to the call: Seq.placeElem
			// is generic, so one corelib method body serves both (Java erases the type
			// parameter, so this costs no code size however many element types a schema
			// uses). The gap value is the shared Seq.EMPTY_BYTES rather than a fresh
			// `new byte[0]` per gap -- a zero-length array has no state to share.
			f.line("        case %d: Seq.placeElem(%s, id, Seq.EMPTY_BYTES, _b, %s); break;", fr.idx, fr.listExpr, g.indexBound(fr.cap))
			continue
		}
		if fr.kind != fkNormal {
			continue
		}
		var arms []string
		for _, fld := range fr.fields {
			if fld.Kind == ir.KindBlob {
				arms = append(arms, jcase(fld.ID, memberStore(&fr, fld, "_b")))
			}
		}
		if len(arms) > 0 {
			g.frameSwitch(f, fr.idx, arms)
		}
	}
	f.line("        }")
}

// destFrame is one frame that can materialize a value of the scanned kind:
// `ids` empty means every id lands there (a wrapper-sequence row).
//
// `dynIds` / `dyn` split those destinations by whether the SCHEMA bounds them.
// The receiver cap governs only the unbounded ones (CORELIB_PLAN §6.2.1: it
// "MUST NOT be applied to a field the schema already bounds"), and the cap is
// now an argument to the corelib call rather than a guard in front of it, so the
// split has to be resolved per destination before that call is made.
type destFrame struct {
	idx    int
	ids    []int64 // every destination id in this frame
	dynIds []int64 // the subset the schema leaves unbounded (no maxlen)
	dyn    bool    // wrapper-sequence row whose element declares no maxlen
}

// allDyn reports whether every destination in this frame is schema-unbounded.
func (d destFrame) allDyn() bool {
	if len(d.ids) == 0 {
		return d.dyn
	}
	return len(d.dynIds) == len(d.ids)
}

// kindDests collects the frames that can materialize `kind`, in emission order.
// An empty result means the message never materializes a value of that kind.
func kindDests(fs []frame, kind ir.Kind) []destFrame {
	var dests []destFrame
	for _, fr := range fs {
		if fr.kind == fkSeqLeaf && fr.elemKind == kind {
			dests = append(dests, destFrame{idx: fr.idx, dyn: !fr.elemMaxHas})
			continue
		}
		if fr.kind != fkNormal {
			continue
		}
		var ids, dyn []int64
		for _, fld := range fr.fields {
			if fld.Kind == kind {
				ids = append(ids, fld.ID)
				if !fld.HasMaxlen {
					dyn = append(dyn, fld.ID)
				}
			}
		}
		if len(ids) > 0 {
			dests = append(dests, destFrame{idx: fr.idx, ids: ids, dynIds: dyn})
		}
	}
	return dests
}

// emitDestGuard writes the skip gate at the very top of the string() and blob()
// callbacks (CORELIB_PLAN §6.4, generator#257): "skipped fields are never
// validated", and — the half that made it a blob gate too — never materialized.
// Skipping is a length jump over bytes that are not inspected (§5.2), so the
// destination is resolved FIRST: every (cur, id) that declares a payload of this
// kind, plus the wrapper-sequence rows whose element kind matches, falls through;
// anything else returns right here.
//
// Returning here is what makes the skip a true skip: an unknown id, or a §7.3
// wire-type contradiction routed down the same path, is never validated and never
// enters the shared accumulator — so a later declared field cannot inherit its
// bytes, and no byte[] is sized from the wire for a value nobody reads (§6.6).
// Without it a lone continuation byte at an undeclared id turned an otherwise
// valid message into INVALID_MSG, and a 1 MiB blob at an undeclared id was copied
// out of the input whole.
//
// Placed ahead of the accumulator call, so §5.2's INVALID-over-INCOMPLETE
// ordering is unaffected: the schema bound was already decided one hook earlier,
// at the length word.
//
// A schema with no field of this kind at all has no destination *anywhere*, so
// the callback body is empty rather than guarded — see kindDests, whose empty
// result is what the caller keys that on. (The callback itself is still emitted:
// Visitor declares it, and the corelib still delivers strings and blobs to a
// message that declares none.)
//
// `capConst` non-empty makes this switch carry the receiver cap as well: the
// destination it already resolves is exactly what the cap depends on (§6.2.1 —
// the cap governs a schema-unbounded field and nothing else), so an arm falling
// through to a dynamic destination sets `_lim` to the constant and a
// schema-bounded one leaves it at its Bound.SCHEMA_BOUNDED initializer. That
// costs one store on a dispatch already here, which is why the cap is not a
// switch of its own — and because the gate has already returned for everything
// that is not a destination, an undeclared id and a §7.3 contradiction reach the
// accumulator with no cap by construction (§6.2.1: a skipped field is never
// capped).
func (g *gen) emitDestGuard(f *jfile, fs []frame, dests []destFrame, capConst string) {
	f.line("        // A payload this scope does not declare is skipped: its bytes are jumped")
	f.line("        // over, never inspected. Resolve the destination first and leave before a")
	f.line("        // byte is buffered, decoded or checked.")
	f.line("        switch (cur) {")
	set := ""
	if capConst != "" {
		set = "_lim = " + capConst + "; "
	}
	for _, d := range dests {
		if len(d.ids) == 0 {
			if d.dyn {
				f.line("        case %d: %sbreak;", d.idx, set)
			} else {
				f.line("        case %d: break;", d.idx)
			}
			continue
		}
		// Two label groups per frame at most: the ids the cap governs, then the
		// ids a schema maxlen governs instead. With no cap in play (capConst empty)
		// they collapse into the single fall-through arm this used to emit.
		var arms []string
		if capConst != "" && len(d.dynIds) > 0 {
			arms = append(arms, caseLabels(d.dynIds)+" "+set+"break;")
		}
		if rest := boundedIDs(d, capConst != ""); len(rest) > 0 {
			arms = append(arms, caseLabels(rest)+" break;")
		}
		f.line("        case %d: switch (id) { %s default: return; } break;", d.idx, strings.Join(arms, " "))
	}
	f.line("        default: return;")
	f.line("        }")
}

// caseLabels renders ids as consecutive `case N:` switch labels.
func caseLabels(ids []int64) string {
	var out []string
	for _, id := range ids {
		out = append(out, fmt.Sprintf("case %d:", id))
	}
	return strings.Join(out, " ")
}

// boundedIDs returns the frame's destination ids minus the schema-unbounded ones
// when the two are being split, and all of them otherwise.
func boundedIDs(d destFrame, split bool) []int64 {
	if !split {
		return d.ids
	}
	dyn := map[int64]bool{}
	for _, id := range d.dynIds {
		dyn[id] = true
	}
	var out []int64
	for _, id := range d.ids {
		if !dyn[id] {
			out = append(out, id)
		}
	}
	return out
}

// payloadCap resolves the receiver cap for one payload callback: what to hand
// acc.string / acc.blob as its `max` argument, and whether a `_lim` local has to
// be declared and filled in per destination first.
//
// Since corelib-java 0.12.0 the comparison lives in PayloadAcc, against the
// announced `total` at the top of the method — before the whole-in-one-chunk
// path materializes anything and before the split path takes a byte into the
// accumulator (CORELIB_PLAN §6.2.1: "A corelib MAY take a limit as an argument
// and perform the check itself, and a port that does is conformant"). So this
// layer states the NUMBER and nothing else; there is no guard in front of the
// call, because §6.2.1 admits one implementation of the rule and that is it.
//
// Three shapes, cheapest first:
//
//   - no cap live for this kind — every destination is schema-bounded, so the
//     schema's maxlen governs and there is no second number:
//     Bound.SCHEMA_BOUNDED. That is not "unlimited"; it says which of the two
//     rules applies, and fixlenBegin's length-word guard is what enforces it
//     (INVALID, §7.1).
//   - every destination unbounded AND the callback has already gated
//     non-destinations away — the constant travels as a literal, no dispatch.
//   - mixed — `_lim`, initialized to Bound.SCHEMA_BOUNDED and raised to the cap
//     on the destinations the schema leaves open.
//
// The second shape has a PRECONDITION: it is sound only because both callers
// emit the destination gate ahead of the call, so everything that is not a
// destination has already returned and the literal cannot reach it. Blob had no
// gate until generator#436 and could not take it — a bare constant there would
// have capped an undeclared id and a §7.3 contradiction, which §6.2.1's "a
// skipped field is never capped" forbids. A payload callback added without a
// gate must not use this.
func payloadCap(dests []destFrame, constName string, lim bool) (decl bool, arg string) {
	if !lim {
		return false, "Bound.SCHEMA_BOUNDED"
	}
	all := true
	for _, d := range dests {
		if !d.allDyn() {
			all = false
		}
	}
	if all {
		return false, constName
	}
	return true, "_lim"
}

// emitCapDecl writes the `_lim` local the mixed shape needs. It starts at
// Bound.SCHEMA_BOUNDED so that anything the arms below do not name — a
// schema-bounded destination, or (in blob(), which has no destination gate) a
// payload this message never reads — carries no receiver cap at all.
func emitCapDecl(f *jfile, constName string) {
	f.line("        // The receiver cap for the destination this payload is headed for,")
	f.line("        // handed to the corelib accumulator, which compares it against the")
	f.line("        // announced length before it buffers or materializes a byte (S6.2.1).")
	f.line("        // It stays SCHEMA_BOUNDED where a schema maxlen governs instead, and")
	f.line("        // for a payload this message does not read at all -- a skipped field")
	f.line("        // is never capped.")
	f.line("        Bound _lim = Bound.SCHEMA_BOUNDED;   // raised to %s where the schema declares no maxlen", constName)
}

// emitFixlenBegin latches every schema bound a fixlen field's LENGTH WORD already
// decides, at that word (CORELIB_PLAN §5.2, generator#267).
//
// The bounds are not new -- a scalar/element `maxlen` and a wrapper element's
// `id >= count` were both already rejected -- but they were rejected in the
// PAYLOAD callback, which only fires once payload bytes arrive. A message
// truncated immediately after the length word therefore never reached them and
// reported INCOMPLETE, while the same bytes read whole are INVALID. §5.2 makes
// INVALID dominate INCOMPLETE precisely because the violation is already
// established by the bytes seen; corelib-java#62 added the hook.
//
// Every guard sits inside the DECLARED-subtype test. The hook fires for whatever
// fixlen subtype arrived at a field id -- the corelib resolves what arrived but
// cannot know what was declared -- so a contradicting subtype is a §7.3 skip and
// must not be measured against this field's bound (#224/#259, one position over).
//
// This is the ONLY place a schema maxlen is compared in generated Java. The
// payload callbacks used to repeat it; they no longer do (#594). The repeat was
// unreachable -- this hook throws, which ends the decode, so string()/blob() are
// never entered for a field it refused -- and ARCHITECTURE §8 does not count a
// second copy at the call site as defence in depth.
func (g *gen) emitFixlenBegin(f *jfile, fs []frame) {
	_, limStr, limBlob := g.activeLimits(fs)
	str := g.fixlenBeginArms(fs, ir.KindString, "string length", capConstFor(limStr, "CAP_DYN_STRING_LEN"))
	blob := g.fixlenBeginArms(fs, ir.KindBlob, "blob length", capConstFor(limBlob, "CAP_DYN_BLOB_LEN"))
	if len(str) == 0 && len(blob) == 0 {
		return
	}
	f.line("    @Override")
	f.line("    public void fixlenBegin(int id, FixlenType subtype, int total) {")
	f.line("        // Decided at the LENGTH WORD, not once payload bytes arrive: a message")
	f.line("        // that ends right after this word reaches no payload callback at all, and")
	f.line("        // both verdicts outrank the INCOMPLETE it would otherwise report -- a")
	f.line("        // schema maxlen because S5.2 makes INVALID dominate, a receiver cap")
	f.line("        // because S6.2.1 puts it \"at the count/length header, before the")
	f.line("        // allocation it is meant to prevent\" and S6.3 makes the refusal terminal.")
	f.line("        // The subtype test is S7.3 -- a contradicting fixlen kind at this id is a")
	f.line("        // SKIPPED field, not this field's length, and a skipped field is never")
	f.line("        // capped.")
	for _, a := range []struct {
		variant string
		arms    []string
	}{{"STRING", str}, {"BLOB", blob}} {
		if len(a.arms) == 0 {
			continue
		}
		f.line("        if (subtype == FixlenType.%s) {", a.variant)
		f.line("            switch (cur) {")
		for _, arm := range a.arms {
			f.line("%s", arm)
		}
		f.line("            default: break;")
		f.line("            }")
		f.line("        }")
	}
	f.line("    }")
}

// capConstFor names the Bound constant that carries a kind's receiver cap, or ""
// where this project configured none for it -- so a caller can ask for the cap
// arms without also re-deriving whether they exist.
func capConstFor(live bool, name string) string {
	if !live {
		return ""
	}
	return name
}

// capCheck renders the §6.2.1 receiver-cap comparison AT THE LENGTH WORD: the
// corelib's own check, reached on its own rather than through a payload chunk.
//
// It is the same routine PayloadAcc.string/.blob run at the top of themselves,
// so this is one implementation of the rule applied at two points, not two
// implementations of it -- what §6.2.1 forbids ("one implementation, wherever it
// runs") is a second copy in another layer, and this layer states the number and
// makes the call, as it already did. corelib-go's collectors have the same shape
// for the same reason.
func capCheck(kind ir.Kind, capConst string) string {
	if kind == ir.KindBlob {
		return fmt.Sprintf("PayloadAcc.checkBlobLength(total, %s);", capConst)
	}
	return fmt.Sprintf("PayloadAcc.checkStringLength(total, %s);", capConst)
}

// fixlenBeginArms builds the per-scope arms for one fixlen subtype: a wrapper
// element carries its array's over-index bound AND its element bound, a scalar
// field carries its own. Over-index first -- an element that is not this array's
// element at all must not have its length measured against the element bound.
//
// Which bound a destination gets is §6.2.1's exclusivity rule, and it settles the
// CATEGORY with the number: a schema `maxlen` is a statement about validity, so
// its breach is INVALID_MSG and it is thrown here; a schema-unbounded field is
// governed by the receiver's configured cap, whose breach is LIMIT_EXCEEDED and
// which is compared by the corelib call. Never both on one field, and never one
// answering in the other's category.
//
// capConst is "" for a kind this project configured no cap for; those
// destinations get no arm at all rather than an arm that caps nothing.
func (g *gen) fixlenBeginArms(fs []frame, kind ir.Kind, noun, capConst string) []string {
	var arms []string
	for _, fr := range fs {
		elemCapped := capConst != "" && fr.emax < 0
		if fr.kind == fkSeqLeaf && fr.elemKind == kind && (fr.cap >= 0 || fr.emax >= 0 || elemCapped) {
			// The one index bound with no placement to ride: the element's index is
			// settled HERE, at the length word, so a message that ends right after it
			// is refused rather than reported INCOMPLETE (MESSAGE_SPEC §5.2). The
			// bound is named on Seq.checkIndex, the same comparison Seq.placeElem
			// makes a moment later against the same folded constant, so the two
			// sites cannot drift apart.
			body := "Seq.checkIndex(id, " + g.indexBound(fr.cap) + "); "
			switch {
			case fr.emax >= 0:
				body += fmt.Sprintf("if (total > %d) %s ", fr.emax, maxlenThrow(locName(fr.loc)+" element", noun, fr.emax))
			case elemCapped:
				body += capCheck(kind, capConst) + " "
			}
			arms = append(arms, fmt.Sprintf("            case %d: %sbreak;", fr.idx, body))
			continue
		}
		if fr.kind != fkNormal {
			continue
		}
		var inner []string
		for _, fld := range fr.fields {
			if fld.Kind != kind {
				continue
			}
			switch {
			case fld.HasMaxlen:
				inner = append(inner, fmt.Sprintf("case %d: if (total > %d) %s break;", fld.ID, fld.Maxlen, maxlenThrow(fld.Name, noun, fld.Maxlen)))
			case capConst != "":
				inner = append(inner, fmt.Sprintf("case %d: %s break;", fld.ID, capCheck(kind, capConst)))
			}
		}
		if len(inner) > 0 {
			arm := fmt.Sprintf("            case %d: switch (id) { ", fr.idx)
			arm += strings.Join(inner, " ")
			arm += " default: break; } break;"
			arms = append(arms, arm)
		}
	}
	return arms
}

// emitArraySkipArm arms the §7.3 discard counter at the top of arrayBegin
// (generator#183). Native arrays are armed: their elements land in
// unsigned()/signed()/fp32()/fp64(), the very callbacks a lone scalar shares, so an
// array header at an id whose declared type is a scalar would otherwise be decoded
// instead of skipped — the one wire-type contradiction the id dispatch cannot
// detect on its own (MESSAGE_SPEC §7.3: skip it like an unknown id). Every
// (scope, id) that genuinely declares a native array of the matching element
// kind disarms the counter, so a legitimate array stores normally; everything
// else — a scalar-declared id, an unknown id — discards exactly `count` elements,
// after which a real scalar at the same id still decodes.
//
// One arm per wire ArrayKind, and each arm disarms ONLY at the ids whose declared
// element type maps to that very kind (generator#254): UNSIGNED covers u*/boolean/
// bitfield, SIGNED covers i*/enum, FP32 covers fp32 and FP64 covers fp64. Treating
// UNSIGNED and SIGNED as one case let an array-signed header at an
// unsigned-declared array id disarm the counter, i.e. decode a header §7.3 says to
// skip; the same reasoning splits the two fixlen subtypes (generator#259 /
// Crucible F-0042). The counter self-terminates on `count`, so no array-end
// callback is needed, and it lives in the visitor, so it survives a feed chunk
// boundary.
func (g *gen) emitArraySkipArm(f *jfile, fs []frame) {
	f.line("        // A native array delivered at an id that does not declare one")
	f.line("        // of the SAME array kind is a wire-type contradiction -- arm a discard")
	f.line("        // counter so the element callbacks drop exactly `count` elements. Every id")
	f.line("        // that really declares an array of that element kind disarms it below.")
	f.line("        askip = 0;")
	f.line("        afill = 0;")
	arm := func(lead, wireKind string, want func(ir.Kind) bool) {
		f.line("        %s (kind == ArrayKind.%s) {", lead, wireKind)
		f.line("            askip = count;")
		f.line("            switch (cur) {")
		for _, fr := range fs {
			switch fr.kind {
			case fkNativeMat:
				// A nested-native row: elements arrive without an id switch, so the
				// whole frame disarms the skip and arms the fill — but only when the
				// row's kind on the wire is the one the inner element declares.
				if want(fr.innerElem) {
					f.line("            case %d: askip = 0; afill = count; break;", fr.idx)
				}
			case fkNormal:
				var ids []string
				for _, fld := range fr.fields {
					if fld.Kind == ir.KindArray && want(fld.Elem) {
						ids = append(ids, fmt.Sprintf("case %d:", fld.ID))
					}
				}
				if len(ids) > 0 {
					f.line("            case %d: switch (id) {", fr.idx)
					f.line("                %s askip = 0; afill = count; break;", strings.Join(ids, " "))
					f.line("            } break;")
				}
			}
		}
		f.line("            }")
		f.line("        }")
	}
	arm("if", "UNSIGNED", unsignedArrayElem)
	arm("else if", "SIGNED", signedArrayElem)
	// Fixlen arrays deliver through fp32()/fp64(), the callbacks a lone fp scalar
	// shares (generator#193), so they are armed exactly like the integer arms — but
	// with ONE ARM PER SUBTYPE (generator#259 / Crucible F-0042). corelib-java used
	// to collapse fp32 and fp64 into a single ArrayKind.FIXLEN, announced on the
	// count word before the fixlen_word had even been read; per CORELIB_PLAN §4.8 it
	// now announces the array after the fixlen_word and names FP32 or FP64. That
	// makes an fp64 header at a declared fp32[] slot (and vice versa) a wire-type
	// contradiction this hook can see: the field's own arm is not entered, so the
	// discard counter stays armed and the declared array is never sized from the
	// skipped header's count (§7.3).
	arm("else if", "FP32", fp32ArrayElem)
	arm("else if", "FP64", fp64ArrayElem)
}

// emitArraySkipGuard prepends the §7.3 discard clause to unsigned()/signed()
// (generator#183) and fp32()/fp64() (generator#193): while arrayBegin has an
// array armed at a scalar id, each delivered element is dropped rather than
// routed by id. Emitted for those four callbacks — the ones an array shares with
// a lone scalar; string()/blob() are unaffected.
func (g *gen) emitArraySkipGuard(f *jfile) {
	f.line("        // Drop an element of an array whose id does")
	f.line("        // not declare one -- armed by arrayBegin, self-terminating on count.")
	f.line("        if (askip > 0) { askip--; return; }")
}

// framesTouchDeprecated reports whether any field the visitor writes -- in the
// root or in any nested struct/union/element scope -- is marked deprecated.
func framesTouchDeprecated(fs []frame) bool {
	for _, fr := range fs {
		for _, fld := range fr.fields {
			if fld.Deprecated {
				return true
			}
		}
	}
	return false
}

func (g *gen) emitVisitor(f *jfile, name, vis string, fields []*ir.Field) {
	fs := g.frames(&ir.Message{Name: name, Fields: fields})
	limArr, limStr, limBlob := g.activeLimits(fs) // per-visitor decode limits (generator#102)
	g.limArr = limArr                             // for indexBound, which cannot reach fs

	if framesTouchDeprecated(fs) {
		// The visitor is a separate top-level class, so writing a @Deprecated
		// field from it is a javac [deprecation] warning; decoding it is intended.
		f.line("@SuppressWarnings(\"deprecation\") // decode must still fill deprecated fields")
	}
	f.line("class %s implements Visitor {", vis)
	f.line("    private final %s m;", name)
	f.line("    private int cur = 0;")
	// The SKIPPED-SUBTREE scope. sequenceBegin moves here for any (scope, id) the
	// schema does not declare, and every callback dispatches on `cur` with a case
	// per real scope -- so nothing matches while cur is _DEAD and the whole subtree
	// is discarded, children included (generator#268 / #272).
	f.line("    private static final int _DEAD = -1;")
	f.line("    private int ai = 0;                 // index into the primitive array currently being filled")
	// §7.3 array-vs-scalar skip counter (generator#183): an integer array whose id
	// is declared as a SCALAR is a wire-type contradiction and must be skipped like
	// an unknown id. corelib-java delivers array elements one-by-one through the
	// same unsigned()/signed() callbacks a lone scalar uses, so the id dispatch
	// alone cannot tell them apart; arrayBegin arms this with the announced element
	// count and the two callbacks discard exactly that many.
	f.line("    private int askip = 0;              // elements left to discard from a wire-type-contradictory array (S7.3)")
	// §7.3 mirror (generator#188): a bare scalar delivered at an id whose declared
	// type is an ARRAY of that scalar's element type is the opposite wire-type
	// contradiction — the id dispatch would route it into the array-fill arm and
	// store it as element 0. arrayBegin arms this with the announced element count
	// at legitimate native-array positions only; a fill arm acts only while it is
	// positive and decrements it, so a real array (armed by its own arrayBegin)
	// fills normally while a bare scalar (afill == 0) falls through and is skipped.
	f.line("    private int afill = 0;              // elements still expected by an armed native-array fill (S7.3)")
	// The armed fill's destination, resolved once per array by arrayBegin instead
	// of once per element by the (scope, id) switches. Emitted only when the
	// message has a native array at all.
	if hasFill(fs) {
		f.line("    private int atgt = 0;               // which destination the armed fill writes into")
	}
	// The destination handed to the corelib's bulk offer, and which field it is.
	// Set by the same arrayBegin arm that arms the fill, so the offer itself is a
	// field read rather than a third dispatch over (scope, id).
	if hasBulk(fs) {
		f.line("    private Object abulk;               // destination offered to Visitor.arrayBulk, null when not offered")
	}
	// A message without a nested scope only ever stacks sequences it does not know,
	// so it starts with room for one and grows if such a sequence nests: zeroing
	// sixteen slots per decode is a measurable part of decoding two scalars.
	stk := 16
	if len(fs) == 1 {
		stk = 1
	}
	f.line("    private int[] stk = new int[%d];    // sequence scope stack (unboxed, was ArrayDeque<Integer>)", stk)
	f.line("    private int sp = 0;")
	// One per wrapper array whose elements have inner state: the index
	// sequenceBegin/arrayBegin placed the element at, which its child field or row
	// accessors read back (MESSAGE_SPEC §5.1).
	for _, fr := range fs {
		switch fr.kind {
		case fkSeqObj, fkSeqMat, fkNativeMat:
			f.line("    private int %s = 0;  // index of the element being decoded in %s (S5.1: the element id IS the index)", elemIdxVar(fr.loc), fr.loc)
		}
	}
	// The primitive matrix row being filled, parked by arrayBegin. Only one native
	// array fill is ever open at a time (arrays do not nest on the wire), so one
	// cursor per element base serves every matrix in the message.
	for _, base := range primRowBasesUsed(fs) {
		f.line("    private %s[] %s = %s;  // primitive matrix row currently being filled", base, rowCursor(base), emptyPrimFor(base))
	}
	// One accumulator per visitor, as PayloadAcc documents: a payload arriving in
	// one chunk never touches its buffer, so holding it costs nothing until a
	// string or blob is actually split. A message with no string and no blob has
	// nothing to accumulate.
	if len(kindDests(fs, ir.KindString)) > 0 || len(kindDests(fs, ir.KindBlob)) > 0 {
		f.line("    private final PayloadAcc acc = new PayloadAcc();")
	}
	if limArr || limStr || limBlob {
		// Emitted only for the limits that are configured AND have at least one
		// schema-unbounded field in this message, so an unset or inert key changes
		// nothing in the output.
		f.line("    // Receiver-side decode limits, baked from the sofabgen")
		f.line("    // config: caps on fields the schema left unbounded (no maxcount / maxlen).")
		f.line("    // Exceeding one fails the decode with SofabError.LIMIT_EXCEEDED at the")
		f.line("    // wire count/length header, before any allocation or accumulation --")
		f.line("    // never a clamp. Schema-bounded fields are not governed by these caps;")
		f.line("    // they keep their own schema-capacity guard.")
		// Beside each number, the sofab.Bound that carries it INTO the corelib
		// call that compares it (§6.2.1). Bound.receiver is the only way to make
		// one, so every number reaching a cap comparison is a receiver cap the
		// deployment configured -- there is no sentinel a forgotten argument and
		// "the schema bounds this field" could share. Built once into a static
		// final, never per call: a cap is a constant of the deployment.
		if limArr {
			f.line("    static final long MAX_DYN_ARRAY_COUNT = %dL;", g.limits.arrayCount)
			if needsArrayCapBound(fs) {
				f.line("    private static final Bound CAP_DYN_ARRAY_COUNT = Bound.receiver(MAX_DYN_ARRAY_COUNT);")
			}
		}
		if limStr {
			f.line("    static final long MAX_DYN_STRING_LEN = %dL;", g.limits.stringLen)
			f.line("    private static final Bound CAP_DYN_STRING_LEN = Bound.receiver(MAX_DYN_STRING_LEN);")
		}
		if limBlob {
			f.line("    static final long MAX_DYN_BLOB_LEN = %dL;", g.limits.blobLen)
			f.line("    private static final Bound CAP_DYN_BLOB_LEN = Bound.receiver(MAX_DYN_BLOB_LEN);")
		}
	}
	// The schema half of the same argument: a wrapper array's declared `maxcount`,
	// handed to the Seq call that places its elements, which compares the index
	// against it and answers INVALID_MSG past it (MESSAGE_SPEC §7.1). One constant
	// per distinct count, built once like the caps above.
	if counts := schemaCounts(fs); len(counts) > 0 {
		f.line("    // Schema capacities of this message's wrapper arrays: an element index at")
		f.line("    // or past its array's count is INVALID_MSG, compared by the corelib call")
		f.line("    // that places the element, before the list grows.")
		for _, n := range counts {
			f.line("    private static final Bound %s = Bound.schema(%d);", schemaCountConst(n), n)
		}
	}
	f.line("    %s(%s msg) { m = msg; }", vis, name)
	f.blank()

	// unsigned: u*/bitfield scalars, bool, unsigned/bool array elements, and
	// unsigned/bool native-matrix rows.
	g.emitScalarCb(f, fs, "unsigned", "long", func(fld *ir.Field) (string, bool) {
		switch {
		case fld.Kind == ir.KindU8 || fld.Kind == ir.KindU16 || fld.Kind == ir.KindU32 || fld.Kind == ir.KindU64 || fld.Kind == ir.KindBitfield:
			return "= value", true
		case fld.Kind == ir.KindBool:
			return "= value != 0", true
		case fld.Kind == ir.KindArray:
			switch {
			case isUnsignedElem(fld.Elem) || fld.Elem == ir.KindBitfield:
				return "index", true // primitive long[] fill
			case fld.Elem == ir.KindBool:
				// A boolean array stays a List<Boolean>, cleared at arrayBegin and
				// grown by the M elements the wire carries -- M IS the length, with
				// or without a declared count (MESSAGE_SPEC §3).
				return "addBool", true
			}
		}
		return "", false
	})

	g.emitScalarCb(f, fs, "signed", "long", func(fld *ir.Field) (string, bool) {
		switch {
		case fld.Kind == ir.KindI8 || fld.Kind == ir.KindI16 || fld.Kind == ir.KindI32 || fld.Kind == ir.KindI64 || fld.Kind == ir.KindEnum:
			return "= value", true
		case fld.Kind == ir.KindArray && (isSignedElem(fld.Elem) || fld.Elem == ir.KindEnum):
			return "index", true // primitive long[] fill
		}
		return "", false
	})

	g.emitScalarCb(f, fs, "fp32", "float", func(fld *ir.Field) (string, bool) {
		if fld.Kind == ir.KindFP32 {
			return "= value", true
		}
		if fld.Kind == ir.KindArray && fld.Elem == ir.KindFP32 {
			return "index", true // primitive float[] fill
		}
		return "", false
	})
	g.emitScalarCb(f, fs, "fp64", "double", func(fld *ir.Field) (string, bool) {
		if fld.Kind == ir.KindFP64 {
			return "= value", true
		}
		if fld.Kind == ir.KindArray && fld.Elem == ir.KindFP64 {
			return "index", true // primitive double[] fill
		}
		return "", false
	})

	// Strict UTF-8 decode (MESSAGE_SPEC §8 / CORELIB_PLAN §6.4) is the corelib's
	// Utf8.decode, reached through the accumulator: a `string` is UTF-8 and Java's
	// String is a Unicode type, so the platform `new String(bytes, UTF_8)` -- which
	// substitutes U+FFFD -- can never be what a payload is materialized with.

	// Every schema bound the LENGTH WORD already decides, latched at that word
	// rather than once payload bytes arrive.
	g.emitFixlenBegin(f, fs)

	g.emitStringCb(f, fs, limStr)

	// blob, through the same accumulator and behind the same destination gate.
	g.emitBlobCb(f, fs, limBlob)

	// arrayBegin: one dispatch, not two.
	//
	// It used to run the §7.3 skip/fill arming and the destination reset as two
	// separate (cur, id) walks, the first behind a four-way `kind ==` chain. Both
	// are keyed on the same (scope, id, kind) triple, so they are one switch: each
	// arm tests its own field's array kind, rejects an over-capacity count, disarms
	// the skip, arms the fill, parks the fill target and resets the destination.
	// Measured on the arena message (ten arrays per decode) the two-pass shape was
	// 9.7 % of decode — more than the element callbacks that follow it.
	//
	// SKIPPING IS THE DEFAULT (MESSAGE_SPEC §7.3). `askip = count` up front is what
	// an id this scope does not declare, or declares with a different array kind,
	// falls through to: its elements are dropped one by one and a real scalar at
	// that id still decodes afterwards. Every arm that runs disarms it. This is
	// exactly what the old first pass computed, since ArrayKind has no fifth value.
	//
	// A primitive array is allocated at exactly the wire count, once (§9.5 shape
	// A), after that count has been bounded by the schema capacity or the
	// configured cap, and is filled by index (ai reset here); a boolean array
	// clears its List; a native-matrix row is placed at the index its element id
	// names.
	f.line("    public void arrayBegin(int id, ArrayKind kind, int count) {")
	f.line("        ai = 0;")
	f.line("        // An array delivered at an id that does not declare one of the SAME")
	f.line("        // array kind is a wire-type contradiction: drop exactly `count` elements")
	f.line("        // and leave the declared field untouched (S7.3). Every arm below that")
	f.line("        // runs is a declared array at a matching kind, and disarms this.")
	f.line("        askip = count;")
	f.line("        afill = 0;")
	if hasBulk(fs) {
		f.line("        abulk = null;      // no bulk destination unless an arm below offers one")
	}
	f.line("        switch (cur) {")
	for i := range fs {
		fr := &fs[i]
		if fr.kind == fkNativeMat {
			// A native-matrix row is itself a native array, and its own element
			// count needs its own bound -- `cap` above bounds the row's ID, not
			// how many elements the row claims. A row the schema counts is bounded
			// by that count (INVALID above it, §7.1); one the schema leaves
			// unbounded is governed by the configured cap (LIMIT_EXCEEDED,
			// generator#102). Either way the row is bounded BEFORE it is sized,
			// which is what lets the sizing below be exact.
			guard := ""
			switch {
			case fr.innerHasCount:
				guard = fmt.Sprintf("if (count > %d) throw Sofab.invalid(\"%s element: array count above schema capacity %d\"); ",
					fr.innerCap, locName(fr.loc), fr.innerCap)
			case limArr:
				guard = limitThrowGuard("count > MAX_DYN_ARRAY_COUNT", locName(fr.loc), "array count above configured limit", g.limits.arrayCount) + " "
			}
			// A row whose header carries a different array kind than the inner
			// element declares is skipped whole (§7.3, generator#254). Checked
			// FIRST, so a bound below can only ever reject a row that survives the
			// kind test.
			kindGuard := arrayKindGuard(fr.innerElem)
			// The row's ID is bounded before its element count, matching the order
			// every other backend takes the two verdicts in -- both are INVALID, so
			// only the message differs, and a family that words the same rejection
			// differently is a conformance diff waiting to happen. A SCHEMA count
			// is therefore named on Seq.checkIndex ahead of the count guard; a
			// receiver cap is compared by the reserveRow call alone (§6.2.1), before
			// it allocates the row or grows the outer list. The reserveRow call is
			// handed the same Bound either way and re-runs the comparison against
			// the same folded constant.
			idxCap := g.indexBound(fr.cap)
			idxCheck := ""
			if fr.cap >= 0 {
				idxCheck = "Seq.checkIndex(id, " + idxCap + "); "
			}
			arm := kindGuard + idxCheck + guard + armFill(fs, fr, nil)
			// The row's element id IS its index in the outer array (§5.1), so it is
			// PLACED there after gap-filling with empty rows -- never appended.
			// Appending ignored the id, which an interior gap (an omitted all-default
			// row, §2) turns into a one-off shift of every later row. The outer
			// array's count bounds the id, which also bounds the gap fill.
			if primitiveArrayElem(fr.innerElem) {
				// A primitive row is placed as a right-sized (capped) array and parked
				// in its cursor, so the element fill neither re-reads it out of the
				// List nor boxes a value into one.
				base := primArrayBase(fr.innerElem, fr.innerRef)
				// Sized at exactly the wire count, once: the guard above has just
				// bounded it against the row's schema count or against the cap
				// (ARCHITECTURE §9.5, shape A). The wire already said how big the row
				// is, so growing into it would only add copies.
				if guard == "" {
					panic("java: unbounded matrix row with no cap -- every target has a finite default (§9.5)")
				}
				f.line("        case %d: %s%s = Seq.%s(%s, id, count, %s); %s = id; break;",
					fr.idx, arm, rowCursor(base), reserveRowFn(base), fr.listExpr, idxCap, elemIdxVar(fr.loc))
				continue
			}
			f.line("        case %d: %sSeq.reserveRow(%s, id, %s); %s = id; break;", fr.idx, arm, fr.listExpr, idxCap, elemIdxVar(fr.loc))
			continue
		}
		if fr.kind != fkNormal {
			continue
		}
		var arms []string
		for _, fld := range fr.fields {
			if fld.Kind != ir.KindArray || !nativeArrayElem(fld.Elem) {
				continue
			}
			// §7.3 comes FIRST (generator#254): a header whose array kind is not the
			// one this field's declared element type maps to must be skipped exactly
			// like an unknown id -- the declared field must not be touched at all,
			// which includes not being RESIZED from the skipped header's count.
			// Ordering matters as much as the test: the schema bound below applies
			// only to a field that survives this check, so an over-count MIS-TYPED
			// array is skipped, not a false INVALID. Since the fixlen kinds are per
			// subtype (generator#259 / Crucible F-0042), that now covers an fp64
			// header at a declared fp32[N] too: it is skipped, never bounded and
			// never sized.
			kindGuard := arrayKindGuard(fld.Elem)
			// A wire element count above the schema `maxcount` capacity is INVALID
			// per MESSAGE_SPEC §3+§7 — reject up front, never clamp or keep-all
			// (generator#100). Unchecked wrapper: Visitor callbacks cannot throw
			// the checked SofabException, so the guard wraps one; IStream.feed is
			// the boundary that unwraps it (corelib-java#129), and decode() lets
			// that checked exception out as it stands (generator#748).
			// An UNBOUNDED array (no schema count) is instead governed by the
			// configured max_dyn_array_count when set (generator#102): exceeding
			// it is LIMIT_EXCEEDED — a receiver policy error, not INVALID_MSG.
			guard := ""
			if fld.HasCount {
				guard = fmt.Sprintf("if (count > %d) throw Sofab.invalid(\"%s: array count above schema capacity %d\"); ",
					fld.Count, fld.Name, fld.Count)
			} else if limArr {
				guard = limitThrowGuard("count > MAX_DYN_ARRAY_COUNT", fld.Name, "array count above configured limit", g.limits.arrayCount) + " "
			}
			// The wire count M IS the array's length (MESSAGE_SPEC §3): the M
			// elements that arrived are the whole value, so the container is grown
			// as they come and ends exactly M long. A declared `maxcount: N` is a
			// CAPACITY and bounds M (the guard above); it never adds elements, so
			// there is nothing to materialize at [M, N) and a count:N array is
			// filled exactly like a count-less one.
			arm := kindGuard + guard + armFill(fs, fr, fld)
			// Allocated at exactly the wire count, once (ARCHITECTURE §9.5, shape
			// A): the guard above has already bounded that count against the
			// schema capacity or the configured cap, so the wire has said how big
			// the array is and a bound has said the claim is allowed. Growing into
			// it from a capped reservation -- the #96/#98 shape, written the day
			// before the caps of #102 existed -- would only add doubling and copies.
			if primitiveArrayElem(fld.Elem) {
				if guard == "" {
					panic("java: native array with neither a schema count nor a cap -- every target has a finite default (§9.5)")
				}
				alloc := memberStore(fr, fld, "new "+primArrayBase(fld.Elem, fld.ElemRef)+"[count]")
				if bulkCapable(fld) {
					// The field's own array IS the bulk destination, at whatever width
					// it was declared: the corelib writes the elements into it and
					// bounds them by that width. It is allocated here either way, so
					// the per-element arm stays the fallback for a decoder that
					// declines the offer.
					if fr.uni {
						// A union option is selected by its setter -- here, behind the
						// kind gate and the count bound -- and offered through the slot
						// the setter just filled.
						alloc += "; abulk = " + memberArray(fr, fld)
					} else {
						alloc = "abulk = " + alloc
					}
				}
				arms = append(arms, jcase(fld.ID, arm+alloc))
			} else { // boolean List
				arms = append(arms, jcase(fld.ID, arm+memberPath(fr.path, fld, fr.uni)+".clear()"))
			}
		}
		if len(arms) > 0 {
			g.frameSwitch(f, fr.idx, arms)
		}
	}
	f.line("        }")
	f.line("    }")

	g.emitBulkCbs(f, fs)

	// sequenceBegin / sequenceEnd
	f.line("    public void sequenceBegin(int id) {")
	f.line("        if (sp == stk.length) stk = java.util.Arrays.copyOf(stk, sp * 2);")
	f.line("        stk[sp++] = cur;")
	f.line("        switch (cur) {")
	for _, fr := range fs {
		switch fr.kind {
		case fkSeqObj:
			// MESSAGE_SPEC §5.1: the element id IS the array index, exactly as on the
			// string/blob leaf-element paths above, so the slot the element decodes
			// into is RESERVED at list.get(id) after gap-filling -- never appended.
			// Appending shortened the array by the size of any interior id gap and
			// decoded a REOPENED id as a second element instead of merging into the
			// first (§7.4 struct-merge, which reservation gives for free: a slot
			// already present is left alone and the reopened frame's fields land on
			// the object its earlier fields built).
			//
			// Seq.reserveElem owns the bound and the growth, and stops at the slot.
			// What follows is the ROUTING, which has a different shape per schema and
			// stays here: the element index parked in its own register, and the scope
			// switch the child's field arms decode under. The factory is a method
			// reference to a GENERATED type -- the schema dependence §8 allows a type
			// parameter to carry -- and javac lowers a non-capturing one to a
			// constant, so it allocates nothing per call.
			f.line("        case %d: Seq.reserveElem(%s, id, %s::new, %s); %s = id; cur = %d; break;",
				fr.idx, fr.listExpr, fr.elemType, g.indexBound(fr.cap), elemIdxVar(fr.loc), locIndex(fs, fr.childLoc))
		case fkSeqMat:
			// A row of an array-of-wrapper-arrays is placed at the index its element
			// id names, for the same reason as the struct element above and the
			// native-matrix row in arrayBegin: appending ignored the id, and an
			// interior gap (an omitted all-default row, §2) then shifts every later
			// row down by one. An array wrapper IS the array's value, so a REOPENED
			// row id replaces the row rather than merging into it (§7.4).
			// Placed by the corelib, so the index bound -- schema count or receiver
			// cap -- is that call's argument and nothing guards in front of it.
			f.line("        case %d: Seq.reserveRow(%s, id, %s); %s = id; cur = %d; break;", fr.idx, fr.listExpr, g.indexBound(fr.cap), elemIdxVar(fr.loc), locIndex(fs, fr.childLoc))
		case fkNormal:
			var arms []string
			for _, fld := range fr.fields {
				switch {
				case fld.Kind == ir.KindStruct || fld.Kind == ir.KindUnion:
					// A union's struct/union option is SELECTED here (MESSAGE_SPEC
					// §7.4.1): past the §7.3 gate, since only a sequence reaches this
					// callback. Select if not held -- a held option continues its scope
					// (§7.4 merge), another one is discarded and this one starts from
					// its default.
					sel := ""
					if fr.uni {
						sel = memberPath(fr.path, fld, true) + "; "
					}
					arms = append(arms, jcase(fld.ID, sel+"cur = "+itoa(locIndex(fs, locChild(fr.loc, fld.Name)))))
				case fld.Kind == ir.KindArray && seqArrayElem(fld.Elem):
					// A wrapper array IS its field's value, so a later occurrence
					// replaces it (§7.4); in a union the mutable accessor selects the
					// option first.
					arms = append(arms, jcase(fld.ID, memberPath(fr.path, fld, fr.uni)+".clear(); cur = "+itoa(locIndex(fs, locChild(fr.loc, fld.Name)))))
				}
			}
			// A skipping default even when this scope declares no sequence at all:
			// reaching sequenceBegin here at all means an id that is not one of them.
			if len(arms) == 0 {
				f.line("        case %d: cur = _DEAD; break;", fr.idx)
			} else {
				arms = append(arms, "default: cur = _DEAD; break;")
				g.frameSwitch(f, fr.idx, arms)
			}
		}
	}
	// And the same for a scope with no case above -- a leaf array scope, say --
	// where the switch would otherwise fall straight through and leave `cur` on the
	// enclosing frame (generator#272).
	f.line("        default: cur = _DEAD; break;")
	f.line("        }")
	f.line("    }")
	g.emitSequenceEnd(f)
	f.line("}")
	f.blank()
}

// primArrayBasesUsed returns the distinct Java primitive element bases
// ("long"/"float"/"double") of the primitive-array fields across all frames, in
// a stable order. Non-empty means the visitor fills a primitive array at all.
func primArrayBasesUsed(fs []frame) []string {
	seen := map[string]bool{}
	var out []string
	for _, order := range primBaseOrder {
		for _, fr := range fs {
			// A native-matrix ROW is a primitive array too (List<long[]>), sized by
			// the same arrayBegin and indexed by the same ai as a top-level one.
			if fr.kind == fkNativeMat && primitiveArrayElem(fr.innerElem) &&
				primArrayBase(fr.innerElem, fr.innerRef) == order && !seen[order] {
				seen[order] = true
				out = append(out, order)
				continue
			}
			if fr.kind != fkNormal {
				continue
			}
			for _, fld := range fr.fields {
				if fld.Kind == ir.KindArray && primitiveArrayElem(fld.Elem) && primArrayBase(fld.Elem, fld.ElemRef) == order && !seen[order] {
					seen[order] = true
					out = append(out, order)
				}
			}
		}
	}
	return out
}

// primBaseOrder is every Java primitive an array field can be backed by, in a
// fixed order so the emitted row cursors come out stable.
var primBaseOrder = []string{"byte", "short", "int", "long", "float", "double"}

// primRowBasesUsed is primArrayBasesUsed restricted to native-matrix ROWS: the
// bases needing a `_arow<B>` cursor field and a Seq.reserveRow<B>s factory.
func primRowBasesUsed(fs []frame) []string {
	seen := map[string]bool{}
	var out []string
	for _, order := range primBaseOrder {
		for _, fr := range fs {
			if fr.kind == fkNativeMat && primitiveArrayElem(fr.innerElem) &&
				primArrayBase(fr.innerElem, fr.innerRef) == order && !seen[order] {
				seen[order] = true
				out = append(out, order)
			}
		}
	}
	return out
}

// emitBulkCbs writes the two halves of the corelib's bulk-array offer
// (Visitor.arrayBulk / arrayBulkEnd), the fast path for an integer or float array.
//
// arrayBegin has resolved and sized the destination, so the offer is a field read
// -- not a third walk over (scope, id) -- and the decoder then writes the elements
// straight into the field's own array. For integers the array's WIDTH is what tells the decoder
// the declared width: handing back a byte[] says "u8/i8 elements", and a value
// that does not fit is INVALID (§7.1) rather than truncated, checked in the same
// pass that decodes. So all arrayBulkEnd has left to do is clear the fill counter,
// which no element callback was there to count down.
func (g *gen) emitBulkCbs(f *jfile, fs []frame) {
	if !hasBulk(fs) {
		return
	}
	// Deliberately NOT @Override. Visitor declares both with a default, so a
	// corelib that has them calls these and takes the fast path, while one that
	// predates them simply never does -- and the generated code still compiles
	// against it, with the per-element arms above filling the very same array.
	// @Override would make the newer corelib a hard requirement for code that
	// works either way.
	f.line("    public Object arrayBulk(int id, ArrayKind kind, int count) {")
	f.line("        // Offered iff arrayBegin sized a schema-bounded destination just now.")
	f.line("        // Its element type IS the declared one, so the decoder checks and")
	f.line("        // narrows an integer in the pass that decodes.")
	f.line("        return abulk;")
	f.line("    }")
	f.line("    public void arrayBulkEnd(int id, int n) {")
	f.line("        afill = 0;   // the elements never went through the element callbacks")
	f.line("        abulk = null;")
	f.line("    }")
}

// fillTargetsFor lists, in frame order, every destination an armed native-array
// fill can write into whose elements arrive through callback cb, numbering them
// densely from 1. arrayBegin parks a target's number in `atgt`; the callback
// switches on it.
//
// The numbering is PER CALLBACK, and may repeat across callbacks, because only
// one native-array fill is ever open at a time and its element kind decides which
// callback delivers it: while an UNSIGNED array is armed, signed()/fp32()/fp64()
// cannot be called at all. Dense numbers keep each callback's switch a
// tableswitch.
func fillTargetsFor(fs []frame, cb string) map[*frame]map[int64]int {
	out := map[*frame]map[int64]int{}
	n := 0
	for i := range fs {
		fr := &fs[i]
		switch fr.kind {
		case fkNativeMat:
			// A matrix row has no id switch of its own: the whole frame is one target.
			if nativeElemCb(fr.innerElem) == cb {
				n++
				out[fr] = map[int64]int{-1: n}
			}
		case fkNormal:
			for _, fld := range fr.fields {
				if fld.Kind != ir.KindArray || !nativeArrayElem(fld.Elem) || nativeElemCb(fld.Elem) != cb {
					continue
				}
				n++
				if out[fr] == nil {
					out[fr] = map[int64]int{}
				}
				out[fr][fld.ID] = n
			}
		}
	}
	return out
}

// hasBulk reports whether the message has any array the corelib's bulk offer can
// be taken for.
//
// The integer and float arrays: the offer needs a destination sized to `count` up
// front, which every native array now has -- the count is checked against the
// schema bound or the cap before it is allocated from, so the untrusted-count
// objection that once restricted this to SCHEMA-BOUNDED arrays (#96) is answered
// by the check rather than by the reservation (ARCHITECTURE §9.5, shape A). That
// leaves out boolean arrays (a List) and
// matrix rows (whose destination is a row cursor, not a field).
func hasBulk(fs []frame) bool {
	for i := range fs {
		fr := &fs[i]
		if fr.kind != fkNormal {
			continue
		}
		for _, fld := range fr.fields {
			if bulkCapable(fld) {
				return true
			}
		}
	}
	return false
}

// bulkCapable reports whether a field is one of those arrays.
//
// For an integer element the only bound the offer can carry is the destination array's WIDTH -- handing
// back a short[] says "these elements are declared 16 bits wide", and the corelib
// then refuses a value that does not fit (IStream.narrowU16 / narrowI16, on both
// the element loop and the byte-at-a-time path). So the test is one question: does
// the primitive primArrayBase picked STATE the width the schema declared? For
// every integer element it does, the two composite kinds included -- primArrayBase
// derives an enum's and a bitfield's from the declaration (MESSAGE_SPEC §1), so an
// enum over {0,1,2,3,4} hands back a byte[] and the corelib bounds its elements at
// i8 exactly as it bounds an array<i8>. Where that implied width is the
// accumulator's own -- an enum needing i64, a bitfield whose highest `pos` is 32 or
// above -- long[] states 64 bits, which is again the declared width, and there is
// no bound for the offer to lose: widthThrow emits nothing for those, because no
// value arriving in a 64-bit accumulator can breach them. That is the same
// position u64 and i64 have always been in.
//
// Both kinds were declined outright while they had no declared width to state
// (generator#530's withdrawn closed-set rule): the offer had to be refused because
// a long[] said nothing about an i8-wide field, and the elements were routed
// through widthThrow one at a time. Giving them the narrow destination answers the
// objection at its root -- the destination now carries the bound -- rather than
// trading it for throughput.
//
// The per-element arms keep their widthThrow either way. They are the fallback for
// a corelib that declines the offer (Visitor.arrayBulk defaults to null), so the
// bound holds at this position whichever path the elements take.
//
// A float array has no bound to state: the corelib copies the payload into the
// float[] or double[] in one go. A corelib that makes the offer for integer arrays
// only fills the same array through the fp32/fp64 arms.
//
// What it is worth was MEASURED, not asserted. tests/bench's vehicletelemetry row
// declares two such arrays (gear_history, array<enum> count 8, and wheel_faults,
// array<bitfield> count 4) and the bench payload populates both, so the row prices
// exactly this decision. Same corelib checkout, declining vs this: decode 32207 ->
// 31503 Ir/op, -704 (-2.2%); encode 17007 both ways, i.e. held. That is a little
// over half of the +4.2% the decline cost when the rule landed. What the rest is
// has not been measured -- the guards at the ten non-array positions and the
// narrowing conversions both sit in that path, and nothing here tells them apart.
func bulkCapable(fld *ir.Field) bool {
	if fld.Kind != ir.KindArray || !primitiveArrayElem(fld.Elem) {
		return false
	}
	switch primArrayBase(fld.Elem, fld.ElemRef) {
	case "byte", "short", "int", "long", "float", "double":
		return true
	}
	return false
}

// hasFill reports whether the message declares any native array at all, i.e.
// whether an armed fill can ever be open.
func hasFill(fs []frame) bool {
	for _, cb := range []string{"unsigned", "signed", "fp32", "fp64"} {
		if len(fillTargetsFor(fs, cb)) > 0 {
			return true
		}
	}
	return false
}

// armFill is the arrayBegin statement that hands a declared native array over to
// the element callbacks: disarm the §7.3 skip, arm the fill for exactly the
// announced count, and park which destination the elements belong to.
func armFill(fs []frame, fr *frame, fld *ir.Field) string {
	cb, key := "", int64(-1)
	if fld == nil {
		cb = nativeElemCb(fr.innerElem)
	} else {
		cb, key = nativeElemCb(fld.Elem), fld.ID
	}
	return fmt.Sprintf("askip = 0; afill = count; atgt = %d; ", fillTargetsFor(fs, cb)[fr][key])
}

// rowCursor is the visitor field holding the primitive matrix row currently being
// filled. The row also lives in the message's List<T[]> at its element index, but
// reading it back through List.get on every element -- and storing the grown array
// back through List.set -- is per-element work for a reference that changes at most
// log2(count) times. arrayBegin parks it here; only a growth writes it back.
func rowCursor(base string) string { return "_arow" + strings.ToUpper(base[:1]) + base[1:] }

// reserveRowFn is the corelib factory that places a primitive matrix row of the
// given element base: Seq.reserveRowBytes, reserveRowShorts and so on. The corelib
// spells the suffix in the plural, after the element type rather than the array.
func reserveRowFn(base string) string {
	if base == "byte" {
		return "reserveRowBytes"
	}
	return "reserveRow" + strings.ToUpper(base[:1]) + base[1:] + "s"
}

// emitScalarCb writes a callback that routes (cur,id) to a field assignment or a
// list .add. action() returns "= value" / "add" / "addBool" / "setBool" /
// "index" / "= value != 0".
//
// An ARRAY ELEMENT does not go through that (cur,id) routing at all. Its
// destination was already resolved by the arrayBegin that armed the fill, so the
// element arms hang off `atgt` — one dense switch — ahead of the scalar routing,
// which the array ids then leave entirely. Before, every element of every array
// re-derived its destination through a switch on the scope and a second switch on
// the id, and the scalar switches carried the array ids as well; on the arena
// message (fifty array elements per decode) unsigned()+signed() were 14 % of
// decode. Only a fill that arrayBegin armed can be open when a callback runs, so
// `afill != 0` is the whole test.
func (g *gen) emitScalarCb(f *jfile, fs []frame, cb, vtype string, action func(*ir.Field) (string, bool)) {
	f.line("    public void %s(int id, %s value) {", cb, vtype)
	// The §7.3 discard guard heads every callback an array shares with a lone
	// scalar: unsigned/signed for integer arrays, fp32/fp64 for fp arrays (#193).
	isElemCb := cb == "unsigned" || cb == "signed" || cb == "fp32" || cb == "fp64"
	if isElemCb {
		g.emitArrayFillArm(f, fs, cb)
		g.emitArraySkipGuard(f)
	}
	f.line("        switch (cur) {")
	for _, fr := range fs {
		if fr.kind != fkNormal {
			continue
		}
		var arms []string
		for _, fld := range fr.fields {
			act, ok := action(fld)
			if !ok {
				continue
			}
			// Array fills live in the atgt arm above, not here.
			if fld.Kind == ir.KindArray {
				continue
			}
			arms = append(arms, jcase(fld.ID, widthThrow(fld.Kind, fld.Ref, fld.Name)+memberStore(&fr, fld, strings.TrimPrefix(act, "= "))))
		}
		if len(arms) > 0 {
			g.frameSwitch(f, fr.idx, arms)
		}
	}
	f.line("        }")
	f.line("    }")
}

// emitArrayFillArm writes the armed-fill prologue of an element callback: while
// arrayBegin has a native array armed, every value is an element of THAT array,
// so it is stored against the target arrayBegin parked rather than routed by
// (scope, id) again.
//
// The width guard sits inside the arm, never in front of it: an over-width scalar
// arriving at an array id with no arrayBegin in front of it is a §7.3 skip, not an
// INVALID, and it never reaches this arm because afill is zero.
func (g *gen) emitArrayFillArm(f *jfile, fs []frame, cb string) {
	tgts := fillTargetsFor(fs, cb)
	if len(tgts) == 0 {
		return
	}
	// Emit in frame order so the switch labels come out dense and sorted.
	type arm struct {
		code int
		stmt string
	}
	var arms []arm
	for i := range fs {
		fr := &fs[i]
		ids, ok := tgts[fr]
		if !ok {
			continue
		}
		if fr.kind == fkNativeMat {
			if primitiveArrayElem(fr.innerElem) {
				// Fill the row through the cursor arrayBegin parked. The row was sized
				// at exactly the announced count, so there is no growth and no
				// reference to write back into the List (§9.5, shape A).
				cur := rowCursor(primArrayBase(fr.innerElem, fr.innerRef))
				arms = append(arms, arm{ids[-1], fmt.Sprintf("%s%s[ai++] = %svalue",
					widthThrow(fr.innerElem, fr.innerRef, fr.loc+" element"), cur, primArrayCast(fr.innerElem, fr.innerRef))})
				continue
			}
			// A boxed row (boolean): the row arrayBegin PLACED at the element id, not
			// the last-appended one -- an interior id gap must leave an empty row, not
			// shift the values into the wrong row.
			row := fr.listExpr + ".get(" + elemIdxVar(fr.loc) + ")"
			arms = append(arms, arm{ids[-1], fmt.Sprintf("%s%s.add(%s)",
				widthThrow(fr.innerElem, fr.innerRef, fr.loc+" element"), row, matConv(fr.innerElem))})
			continue
		}
		for _, fld := range fr.fields {
			code, ok := ids[fld.ID]
			if !ok {
				continue
			}
			if fld.Elem == ir.KindBool {
				target := memberPath(fr.path, fld, fr.uni)
				// A boolean array stays a List<Boolean>, cleared at arrayBegin and
				// grown by the M elements the wire carries -- M IS the length, with
				// or without a declared count (MESSAGE_SPEC §3).
				arms = append(arms, arm{code, target + ".add(value != 0)"})
				continue
			}
			// A plain indexed store. arrayBegin allocated the destination at exactly
			// the announced count, having first bounded that count against the schema
			// capacity or the configured cap (§9.5, shape A), so nothing here can
			// run past the end and nothing has to grow: no doubling, no copies, and
			// no reference store into the message object per element.
			arms = append(arms, arm{code, widthThrow(fld.Elem, fld.ElemRef, fld.Name+" element") +
				memberArray(fr, fld) + "[ai++] = " + primArrayCast(fld.Elem, fld.ElemRef) + "value"})
		}
	}
	f.line("        // An element of the array arrayBegin armed: its destination is already")
	f.line("        // resolved, so it is stored against that target rather than routed by")
	f.line("        // (scope, id) again. Self-terminating on the announced count.")
	f.line("        if (afill != 0) {")
	f.line("            afill--;")
	f.line("            switch (atgt) {")
	for _, a := range arms {
		f.line("            case %d: %s; return;", a.code, a.stmt)
	}
	f.line("            }")
	f.line("            return;")
	f.line("        }")
}

// frameSwitch emits `case <idx>: switch(id){ <arms> } break;`.
func (g *gen) frameSwitch(f *jfile, idx int, arms []string) {
	f.line("        case %d: switch (id) {", idx)
	for _, a := range arms {
		f.line("            %s", a)
	}
	f.line("        } break;")
}

func jcase(id int64, stmt string) string {
	return fmt.Sprintf("case %d: %s; break;", id, stmt)
}

func isUnsignedElem(k ir.Kind) bool {
	return k == ir.KindU8 || k == ir.KindU16 || k == ir.KindU32 || k == ir.KindU64
}
func isSignedElem(k ir.Kind) bool {
	return k == ir.KindI8 || k == ir.KindI16 || k == ir.KindI32 || k == ir.KindI64
}

// unsignedArrayElem / signedArrayElem / fp32ArrayElem / fp64ArrayElem partition
// the native array element kinds by the wire ArrayKind an array of them maps to
// (MESSAGE_SPEC §1/§3): unsigned-array for u*/boolean/bitfield, signed-array for
// i*/enum, and — since the fixlen header names its element subtype (CORELIB_PLAN
// §4.8) — FP32 for fp32 and FP64 for fp64, one kind each rather than a single
// collapsed "fixlen" bucket. A header carrying any OTHER kind at such a field is a
// wire-type contradiction and must be skipped whole (§7.3, generator#254 and
// generator#259 / Crucible F-0042) — never stored, and never sized into the
// declared field.
func unsignedArrayElem(k ir.Kind) bool {
	return isUnsignedElem(k) || k == ir.KindBool || k == ir.KindBitfield
}
func signedArrayElem(k ir.Kind) bool {
	return isSignedElem(k) || k == ir.KindEnum
}
func fp32ArrayElem(k ir.Kind) bool {
	return k == ir.KindFP32
}
func fp64ArrayElem(k ir.Kind) bool {
	return k == ir.KindFP64
}

// arrayWireKind is the ArrayKind constant an array of `k` is encoded with — the
// only kind whose header may decode into that field.
func arrayWireKind(k ir.Kind) string {
	switch {
	case unsignedArrayElem(k):
		return "UNSIGNED"
	case signedArrayElem(k):
		return "SIGNED"
	case fp32ArrayElem(k):
		return "FP32"
	case fp64ArrayElem(k):
		return "FP64"
	}
	return ""
}

// arrayKindGuard is the leading clause of an arrayBegin arm: leave the arm
// untouched unless the header's array kind is the one this element type maps to
// (§7.3). Emitted BEFORE the schema-bound guard so a mis-typed header is skipped
// rather than rejected (generator#254).
func arrayKindGuard(k ir.Kind) string {
	wk := arrayWireKind(k)
	if wk == "" {
		return ""
	}
	return "if (kind != ArrayKind." + wk + ") break; "
}

// nativeArrayElem reports whether an array element is carried by the native array
// wire type (numeric/enum/boolean/bitfield) rather than a wrapper sequence.
func nativeArrayElem(k ir.Kind) bool {
	switch k {
	case ir.KindU8, ir.KindU16, ir.KindU32, ir.KindU64,
		ir.KindI8, ir.KindI16, ir.KindI32, ir.KindI64,
		ir.KindFP32, ir.KindFP64, ir.KindEnum, ir.KindBool, ir.KindBitfield:
		return true
	}
	return false
}

// seqArrayElem reports whether an array element lowers to a wrapper sequence
// (string/blob/struct/union, or a nested array).
func seqArrayElem(k ir.Kind) bool {
	switch k {
	case ir.KindString, ir.KindBlob, ir.KindStruct, ir.KindUnion, ir.KindArray:
		return true
	}
	return false
}

// nativeElemCb maps a native array element kind to the corelib callback that
// delivers its values.
func nativeElemCb(k ir.Kind) string {
	switch k {
	case ir.KindFP32:
		return "fp32"
	case ir.KindFP64:
		return "fp64"
	case ir.KindI8, ir.KindI16, ir.KindI32, ir.KindI64, ir.KindEnum:
		return "signed"
	default: // unsigned, bool, bitfield
		return "unsigned"
	}
}

// matConv converts a native-matrix inner value to its boxed member type: boolean
// compares against 0, everything else autoboxes.
func matConv(k ir.Kind) string {
	if k == ir.KindBool {
		return "value != 0"
	}
	return "value"
}

func itoa(i int) string     { return strconv.Itoa(i) }
func itoa64(i int64) string { return strconv.FormatInt(i, 10) }
