package zig

import (
	"fmt"
	"strings"

	"github.com/sofa-buffers/generator/internal/ir"
)

// frameKind classifies a sequence container reachable from a message.
type frameKind int

const (
	fkStruct       frameKind = iota // root / struct / union / struct-array element: named fields
	fkSeqArr                        // array of string/blob: elements placed in string()/blob()
	fkStructArr                     // array of struct/union: per-element sequence grows and descends
	fkNestedNative                  // array of native array: arrayBegin places an inner slice at the row's id
	fkArrArr                        // array of (string/blob/struct/nested) array: per-element sequence descends
)

// frame is one sequence container reachable from a message. loc is the _Loc
// variant; path is the Zig lvalue expression (e.g. "self.m.somestruct.deep" or
// "sofab.arrays.at(self.m.points, self.ei_root_points).tags").
type frame struct {
	loc    string
	path   string
	kind   frameKind
	fields []*ir.Field // fkStruct
	// union marks an fkStruct frame whose fields are the OPTIONS of the tagged
	// union at path (an lvalue of the union type): a leaf option is stored by
	// assigning the whole union, and every path into an option goes through its
	// select-if-not-held accessor (memberAcc).
	union    bool
	elemLoc  string      // fkStructArr, fkArrArr: location to descend to on a per-element sequenceBegin
	elemKind ir.Kind     // fkSeqArr: string/blob element; fkNestedNative: inner native element kind
	elemRef  *ir.TypeRef // fkNestedNative: enum/bitfield backing type
	elemType string      // fkStructArr/fkArrArr/fkNestedNative: Zig type of one element (for _grow)
	elemFill string      // fkStructArr/fkArrArr/fkNestedNative: fill literal for the grow helper

	// idx is the decoder register holding the element index this frame is
	// currently decoding into (fkStructArr/fkArrArr/fkNestedNative). The element
	// id IS the array index (MESSAGE_SPEC §5.1), so sequenceBegin (arrayBegin for
	// a native row) places at that index and the child stores address it through
	// sofab.arrays.at(path, self.<idx>) — never through the last appended element.
	idx string

	// Schema-unbounded element markers, for the receiver-side decode limits
	// (generator#102): only unbounded fields are guarded.
	elemDynLen   bool // fkSeqArr: element string/blob has no schema maxlen
	elemDynCount bool // fkNestedNative: inner native array has no schema count
	// elemCap is the inner native array's own schema count N (-1 == none) -- the
	// bound on a ROW's element count, which `cap` below does not give: cap bounds
	// the row's ID against the outer array's capacity. Both are needed, for
	// different reasons: the id bound stops an over-index gap-fill, this one stops
	// a row header claiming more elements than the schema allows it (§7.1).
	elemCap int64

	// cap is the wrapper array's schema count bound N (-1 == no count). N is a
	// CAPACITY, not a length: it never reaches the wire and never adds elements the
	// wire did not carry. All it does here is bound the array — an element id >= N
	// is a schema-bound violation (MESSAGE_SPEC §5.1/§7), rejected as INVALID
	// (self.inv) before the slice grows, which also bounds an over-index
	// heap-amplification fill. Set on fkSeqArr / fkStructArr / fkArrArr /
	// fkNestedNative.
	cap int64

	// emax is the fkSeqArr string/blob element's schema maxlen L (-1 == no bound):
	// a wire byte length above L is malformed input, rejected as INVALID
	// (self.inv) before the value is stored, never truncated (MESSAGE_SPEC §7.1) —
	// the wrapper-element twin of the scalar-field maxlen reject.
	emax int64
}

// memberAcc is the lvalue of field fld in frame fr. In a union frame it is the
// option reached through <opt>Mut(), which selects the option at its own default
// unless it is the one held (MESSAGE_SPEC §7.4.1, "select if not held") -- so a
// store below an option is right even without a begin arm in front of it, and a
// repeated or resumed call keeps what was decoded.
func memberAcc(fr frame, fld *ir.Field) string {
	if fr.union {
		return fr.path + "." + optMut(fld.Name) + "().*"
	}
	return fr.path + "." + zigIdent(fld.Name)
}

// leafStore renders the store of a whole value into field fld of frame fr. In a
// union frame it assigns the tagged union: selecting the option and storing its
// value are one statement, which discards the option held before.
func leafStore(fr frame, fld *ir.Field, val string) string {
	if fr.union {
		return fmt.Sprintf("%s = .{ .%s = %s }", fr.path, optIdent(fld.Name), val)
	}
	return fr.path + "." + zigIdent(fld.Name) + " = " + val
}

// capOf maps a schema count bound to a frame's cap: N when the array declares a
// count, -1 (unbounded) otherwise. N is a CAPACITY: a frame uses it only to
// reject an out-of-range element id, never to size the result.
func capOf(hasCount bool, count int64) int64 {
	if hasCount {
		return count
	}
	return -1
}

// boundOf maps a schema maxlen presence+value to a frame's emax bound: L when
// the element declares a maxlen, -1 (unbounded) otherwise.
func boundOf(has bool, v int64) int64 {
	if has {
		return v
	}
	return -1
}

// frames walks a message and returns every sequence container, root first.
func (g *gen) frames(m *ir.Message) []frame {
	var out []frame
	var walkFields func(loc, path string, fields []*ir.Field, union bool)
	var addArray func(loc, path string, elem ir.Kind, ref *ir.TypeRef, items *ir.ArrayElem, elemMaxHas bool, elemMax int64, cap int64)

	walkFields = func(loc, path string, fields []*ir.Field, union bool) {
		fr := frame{loc: loc, path: path, kind: fkStruct, fields: fields, union: union}
		out = append(out, fr)
		for _, fld := range fields {
			switch {
			case fld.Kind == ir.KindStruct || fld.Kind == ir.KindUnion:
				cl := locChild(loc, fld.Name)
				walkFields(cl, memberAcc(fr, fld), fld.Ref.Target.Fields, fld.Kind == ir.KindUnion)
			case fld.Kind == ir.KindArray && isWrapperElem(fld.Elem):
				addArray(locChild(loc, fld.Name), memberAcc(fr, fld), fld.Elem, fld.ElemRef, fld.ElemItems, fld.ElemMaxHas, fld.ElemMax, capOf(fld.HasCount, fld.Count))
			}
		}
	}

	// addArray builds the frame(s) for a wrapper-sequence array whose slice is
	// at (loc, path) and whose element is (elem, ref, items); elemMaxHas is the
	// element's schema maxlen presence (string/blob elements only); cap is the
	// array's schema count bound (-1 == no count).
	addArray = func(loc, path string, elem ir.Kind, ref *ir.TypeRef, items *ir.ArrayElem, elemMaxHas bool, elemMax int64, cap int64) {
		switch elem {
		case ir.KindString, ir.KindBlob:
			out = append(out, frame{loc: loc, path: path, kind: fkSeqArr, elemKind: elem, elemDynLen: !elemMaxHas, cap: cap, emax: boundOf(elemMaxHas, elemMax)})
		case ir.KindStruct, ir.KindUnion:
			el := loc + "_e"
			idx := "ei_" + loc
			// A union element's gap fill is the type's `init` -- default_id at its
			// own default, per (union, default_id) type -- and its path is the
			// element itself (`.*`), since a leaf option is stored by assigning the
			// whole tagged union.
			fill, elPath := ".{}", "sofab.arrays.at("+path+", self."+idx+")"
			if elem == ir.KindUnion {
				fill, elPath = ".init", elPath+".*"
			}
			out = append(out, frame{
				loc: loc, path: path, kind: fkStructArr, elemLoc: el, idx: idx,
				elemType: typeIdent(ref.Target), elemFill: fill, cap: cap,
			})
			walkFields(el, elPath, ref.Target.Fields, elem == ir.KindUnion)
		case ir.KindArray:
			// The element is an inner array (items). A native inner array is
			// handled by a single wrapper frame (arrayBegin places a fresh inner
			// slice at the row's element id, elements land in that one); a
			// wrapper inner array descends recursively with its own count bound.
			inner := g.zigArrayElem(items.Elem, items.ElemRef, items.ElemItems)
			if isNativeArrayElem(items.Elem) {
				out = append(out, frame{
					loc: loc, path: path, kind: fkNestedNative, idx: "ei_" + loc,
					elemKind: items.Elem, elemRef: items.ElemRef,
					elemType: "[]const " + inner, elemFill: "&.{}",
					elemDynCount: !items.HasCount, elemCap: capOf(items.HasCount, items.Count), cap: cap,
				})
			} else {
				el := loc + "_e"
				idx := "ei_" + loc
				out = append(out, frame{
					loc: loc, path: path, kind: fkArrArr, elemLoc: el, idx: idx,
					elemType: "[]const " + inner, elemFill: "&.{}", cap: cap,
				})
				addArray(el, "sofab.arrays.at("+path+", self."+idx+").*", items.Elem, items.ElemRef, items.ElemItems, items.ElemMaxHas, items.ElemMax, capOf(items.HasCount, items.Count))
			}
		}
	}

	walkFields("root", "self.m", m.Fields, false)
	return out
}

// visitorUse records which visitor callbacks a message actually needs; the
// corelib's comptime duck typing turns a missing method into an automatic
// skip, so only used callbacks are emitted.
type visitorUse struct {
	unsigned, signed, str, blob, sequence bool
	// fp32, fp64: the message has a scalar or an array of that kind. fp32Scalar
	// and fp64Scalar: it has a scalar of it.
	fp32, fp64, fp32Scalar, fp64Scalar bool
	// intArray, floatArray: the message has a native array of integers (bool,
	// enum and bitfield included) or of floats.
	intArray, floatArray bool
	// dynInt, dynFloat: at least one of those arrays is slice-backed (a count-less
	// direct field or a nested native element array), so its storage is allocated
	// from the wire count and the visitor keeps the announced count `an`. Integer
	// elements arrive one by one and also need the fill index `ai`.
	dynInt, dynFloat bool
}

func (u visitorUse) dyn() bool { return u.dynInt || u.dynFloat }

func visitorUseOf(fs []frame) visitorUse {
	u := visitorUse{}
	if len(fs) > 1 { // any nested struct/union or wrapper-array frame
		u.sequence = true
	}
	for _, fr := range fs {
		switch fr.kind {
		case fkSeqArr:
			u.str = u.str || fr.elemKind == ir.KindString
			u.blob = u.blob || fr.elemKind == ir.KindBlob
		case fkNestedNative:
			float := isFloatElem(fr.elemKind)
			u.floatArray, u.dynFloat = u.floatArray || float, u.dynFloat || float
			u.intArray, u.dynInt = u.intArray || !float, u.dynInt || !float
			switch {
			case fr.elemKind == ir.KindFP32:
				u.fp32 = true
			case fr.elemKind == ir.KindFP64:
				u.fp64 = true
			case isSignedElem(fr.elemKind) || fr.elemKind == ir.KindEnum:
				u.signed = true
			default: // unsigned numeric, bool, bitfield
				u.unsigned = true
			}
		}
		for _, fld := range fr.fields {
			if fld.Kind == ir.KindArray && isNativeArrayElem(fld.Elem) && !fld.HasCount {
				if isFloatElem(fld.Elem) {
					u.dynFloat = true
				} else {
					u.dynInt = true
				}
			}
			switch fld.Kind {
			case ir.KindU8, ir.KindU16, ir.KindU32, ir.KindU64, ir.KindBool, ir.KindBitfield:
				u.unsigned = true
			case ir.KindI8, ir.KindI16, ir.KindI32, ir.KindI64, ir.KindEnum:
				u.signed = true
			case ir.KindFP32:
				u.fp32, u.fp32Scalar = true, true
			case ir.KindFP64:
				u.fp64, u.fp64Scalar = true, true
			case ir.KindString:
				u.str = true
			case ir.KindBlob:
				u.blob = true
			case ir.KindArray:
				switch {
				case fld.Elem == ir.KindString:
					u.str = true
				case fld.Elem == ir.KindBlob:
					u.blob = true
				case fld.Elem == ir.KindFP32:
					u.fp32, u.floatArray = true, true
				case fld.Elem == ir.KindFP64:
					u.fp64, u.floatArray = true, true
				case fld.Elem == ir.KindStruct || fld.Elem == ir.KindUnion || fld.Elem == ir.KindArray:
					// wrapper element -- handled by its own sub-frame
				case isSignedElem(fld.Elem) || fld.Elem == ir.KindEnum:
					u.signed, u.intArray = true, true
				default: // unsigned numeric, bool, bitfield
					u.unsigned, u.intArray = true, true
				}
			}
		}
	}
	return u
}

// usesFloats reports whether any message has a scalar or an array of floats.
func (g *gen) usesFloats(s *ir.Schema) bool {
	for _, m := range s.Messages {
		if u := visitorUseOf(g.frames(&ir.Message{Fields: m.Fields})); u.fp32 || u.fp64 {
			return true
		}
	}
	return false
}

// isFloatElem reports whether elements of kind k arrive in runs, through
// fp32Run / fp64Run, and not one by one.
func isFloatElem(k ir.Kind) bool { return k == ir.KindFP32 || k == ir.KindFP64 }

// dynNativeArray reports whether a field is a dynamic (count-less) native
// array, which needs an arrayBegin allocation driven by the wire count.
func (g *gen) dynNativeArray(f *ir.Field) bool {
	return f.Kind == ir.KindArray && isNativeArrayElem(f.Elem) && !f.HasCount
}

// msgLimitGuards reports whether the message's decoder emits at least one
// decode-limit guard (generator#102) — i.e. whether it needs the sticky `lim`
// flag and the decode() LimitExceeded check. It mirrors the guard emission
// exactly: an active limit only guards fields the schema left unbounded.
func (g *gen) msgLimitGuards(fields []*ir.Field) bool {
	if !g.limits.any() {
		return false
	}
	for _, fr := range g.frames(&ir.Message{Fields: fields}) {
		// Any wrapper array the schema leaves uncounted needs the flag: since
		// generator#387 the array cap bounds that array's element INDEX, which is
		// the array's length (§9.5). Checked ahead of the per-kind conditions
		// below, and separately from them -- a message whose only unbounded array
		// is a string wrapper has no count header anywhere, so none of them fires
		// while the index guard still sets self.lim.
		if g.limits.arrayHas && fr.kind != fkStruct && fr.cap < 0 {
			return true
		}
		switch fr.kind {
		case fkNestedNative:
			if g.limits.arrayHas && fr.elemDynCount {
				return true
			}
		case fkSeqArr:
			if fr.elemDynLen && ((fr.elemKind == ir.KindString && g.limits.stringHas) ||
				(fr.elemKind == ir.KindBlob && g.limits.blobHas)) {
				return true
			}
		case fkStruct:
			for _, fld := range fr.fields {
				switch {
				case g.limits.arrayHas && g.dynNativeArray(fld):
					return true
				case g.limits.stringHas && fld.Kind == ir.KindString && !fld.HasMaxlen:
					return true
				case g.limits.blobHas && fld.Kind == ir.KindBlob && !fld.HasMaxlen:
					return true
				}
			}
		}
	}
	return false
}

// putCall renders the element store for a direct native array field: the
// capacity-checked push into a count:N field's inline storage -- an element
// past the capacity flags the message INVALID -- or sofab.arrays.putGrowing
// into a dynamic (count-less) slice.
//
// putGrowing no longer grows anything here, and cannot: arrayBegin sizes that
// slice at exactly the announced count `n` after bounding it against the cap
// (ARCHITECTURE §9.5, shape A), so `i >= s.len` implies `i >= n` and the helper
// has already returned on its first line. It stays the call because it is still
// the corelib's store for this destination shape; reducing it to the bounded put
// it has become is corelib-zig's half of #386.
//
// A count:N field carries its own index, so its store needs none of the
// visitor's: the wire count M IS the array's length (MESSAGE_SPEC §3), so the
// length follows the elements that actually arrive, counting up from the
// `clear` arrayBegin issued. `maxcount` bounds them but adds none, and nothing is
// filled in at [M, N).
// Integer arrays only: float elements arrive in runs (emitFloatRunVisit).
//
// `guard` is the element's §7.1 declared-width rejection (widthGuard), placed
// INSIDE the fill guard: an over-width scalar arriving at this id with no
// arrayBegin in front of it (afill == 0) is a §7.3 skip and must not be rejected.
func (g *gen) putCall(fr frame, fld *ir.Field, guard, val string) string {
	acc := memberAcc(fr, fld)
	var inner string
	if _, _, ok := g.fixedNativeArray(fld); ok {
		inner = fmt.Sprintf("%s.push(%s, &self.inv)", acc, val)
	} else {
		inner = fmt.Sprintf("sofab.arrays.putGrowing(&%s, self.alloc, &self.ai, self.an, %s)", acc, val)
	}
	// §7.3 fill guard (generator#188): only fill while arrayBegin has this array
	// armed; a bare scalar at this id (afill == 0) falls through and is skipped.
	return fmt.Sprintf("{ if (self.afill != 0) { self.afill -= 1; %s%s; } }", guard, inner)
}

// storeCast renders the visitor value expression for a numeric destination
// type: u64/i64 pass through, narrower integers are cast down.
//
// The cast is only ever reached for a value that FITS, because widthGuard runs
// first at every store it can be reached from. What the schema declares is what
// binds, and every declaration binds a WIDTH (MESSAGE_SPEC §1/§7.1,
// documentation#32) — for an integer the one it names, for an enum or a bitfield
// the one its constants or its highest `pos` imply — and an out-of-range value is
// rejected as INVALID before the store, because `@truncate` here would be exactly
// the masking §7.1 forbids.
//
// `@intCast` rather than `@truncate` makes that contract explicit: it is checked
// in safe build modes, so a guard that ever failed to precede a store is a panic
// in Debug/ReleaseSafe rather than a silently masked value. That is not a
// theoretical property. Until generator#516 the enum and bitfield stores reached
// this cast with no guard at all, and the two build modes disagreed about what
// an over-width value did: a Debug harness aborted with "integer does not fit in
// destination type" while the --release=fast build the conformance suite ships
// stored the truncated value and reported Ok (generator#517). One missing guard,
// two defects; the guard is the fix for both.
func storeCast(dest string, value string) string {
	if dest == "u64" || dest == "i64" {
		return value
	}
	return "@intCast(" + value + ")"
}

// guardedStore wraps a scalar store arm in the block a guard needs. Zig prong
// bodies are expressions, so a guarded store becomes `{ if (...) {...} store; }`
// while an unguarded one stays the bare expression it was.
func guardedStore(guard, stmt string) string {
	if guard == "" {
		return stmt
	}
	return "{ " + guard + stmt + "; }"
}

// widthGuard renders the §7.1 rejection for a store into a destination the
// schema declares as Kind k — with ref carrying the named type when k is a
// composite one — or "" when nothing reachable can breach the bound: a kind
// whose declared width IS the 64-bit accumulator the value arrives in. `self.inv`
// is the same sticky INVALID flag the over-count and over-index guards set,
// surfaced by decode() as error.InvalidMessage.
//
// The unsigned side needs no negative term: sofab.Unsigned is a u64.
//
// An `enum` and a `bitfield` declare their width indirectly, and
// declaredWidthGuard derives it — see there. Every one of these guards runs on
// the RAW accumulator, ahead of the narrowing @intCast, which is what makes one
// clause enough: an over-width value is rejected before the cast that would
// otherwise have masked it into range.
func widthGuard(k ir.Kind, ref *ir.TypeRef) string {
	lo, hi, ok := ir.NarrowRange(k)
	if !ok {
		return declaredWidthGuard(k, ref)
	}
	if lo < 0 {
		return fmt.Sprintf("if (value < %d or value > %d) %s", lo, hi, invReject)
	}
	return fmt.Sprintf("if (value > %d) %s", hi, invReject)
}

// invReject is the rejection tail every §7.1 guard shares: flag the message
// INVALID and leave the callback without storing.
const invReject = "{ self.inv = true; return; } "

// declaredWidthGuard renders the rejection for an `enum` and a `bitfield`,
// MESSAGE_SPEC §1: each is bound by the WIDTH its declaration IMPLIES — for an
// enum the smallest SIGNED type holding every declared constant, for a bitfield
// the smallest UNSIGNED type holding its highest declared `pos`. It answers ""
// for every other kind (widthGuard owns those) and wherever the implied width is
// the 64-bit accumulator itself, where the comparison would be dead code.
//
// A value INSIDE that width is valid even when the schema names no constant for
// it and even when it carries an undeclared bit; only a value outside it is
// malformed input. So an enum declaring {0, 1, 2, 10} admits 5 and refuses 128,
// and a bitfield declaring positions 0, 1 and 3 admits 4 — the undeclared bit 2 —
// and refuses 256. An undeclared bit is NOT masked away: masking would turn
// malformed-looking input into a DECLARED combination and report it Ok.
//
// This replaces the set/mask bound of generator#530, which implemented the
// closed-type reading MESSAGE_SPEC carried for six days (doc PR #89, `a50db95`)
// and doc PR #95 (`382159e`) withdrew. Both bounds are ordinary intervals now,
// which is §1's own reason for the change: an array's elements are consumed
// inside the corelib loop, so a bound must cross that channel as an interval,
// and a width fits where a set does not. For zig it also costs less — the
// membership `switch` a gapped enum needed collapses to the same two-sided
// comparison every narrow integer already emits.
//
// Storage is still not the bound, and the direction matters here: enumBacking /
// bitfieldBacking pick the smallest integer holding the declared
// constants/positions, which for an enum is the SAME width §1 implies but for a
// bitfield can be NARROWER (positions 0, 1 and 3 give a `u8` member, and u8 is
// also the implied width — but an enum whose constants are {0, 1, 2, 10} gets an
// `i8` member and an i8 bound alike). §1's fourth consequence covers the general
// case either way: a receiver that cannot hold the field at exactly the declared
// width holds it wider and MUST then enforce the width as an explicit check. The
// comparison therefore runs on the raw accumulator, ahead of the @intCast — a
// cast that is only ever reached by a value that fits.
//
// The bitfield side is spelled as a plain `>` rather than java's mask of the
// width: `value` arrives as an unsigned sofab.Unsigned here, so there is no sign
// bit to fold in and one comparison says it all.
func declaredWidthGuard(k ir.Kind, ref *ir.TypeRef) string {
	switch k {
	case ir.KindEnum:
		lo, hi, ok := ir.EnumWidthRange(ref)
		if !ok {
			return ""
		}
		return fmt.Sprintf("if (value < %d or value > %d) %s", lo, hi, invReject)
	case ir.KindBitfield:
		hi, ok := ir.BitfieldWidthMax(ref)
		if !ok {
			return ""
		}
		return fmt.Sprintf("if (value > %d) %s", hi, invReject)
	}
	return ""
}

func (g *gen) emitDecoder(f *zfile, name, vis string, fields []*ir.Field) {
	fs := g.frames(&ir.Message{Name: name, Fields: fields})
	use := visitorUseOf(fs)
	g.msgLim = g.msgLimitGuards(fields) // for the emitters that cannot reach fields

	f.line("/// Flat-visitor decoder for %s: a (location, id) state machine over the", name)
	f.line("/// corelib's streaming callbacks, with a bounded location stack.")
	f.line("const %s = struct {", vis)
	f.line("    m: *%s,", name)
	f.line("    alloc: std.mem.Allocator,")
	// Always present, even for a message that declares no sequence of its own:
	// sequenceBegin is emitted unconditionally so an unknown sequence's CHILDREN
	// are skipped rather than bound into the enclosing scope (generator#268), and
	// it needs somewhere to push. The corelib rejects nesting deeper than
	// MAX_DEPTH (255), so 256 slots always suffice -- no heap, no overflow
	// handling.
	f.line("    stack: [256]_Loc = undefined,")
	f.line("    sp: usize = 0,")
	f.line("    cur: _Loc = .root,")
	// Reassembly buffer for a string/blob payload split across feed chunks. A
	// payload that arrives whole skips it and is copied straight out of the
	// chunk instead; either way the value the destination keeps is this
	// decoder's, never a window into the bytes the caller fed (CORELIB_PLAN §6.7).
	f.line("    acc: sofab.PayloadAcc = .{}, // only a payload split across feed chunks lands here")
	// Sticky malformed-message flag: a fixed native array received more
	// elements than its schema count (generator#100); decode() then rejects
	// with error.InvalidMessage. Always present so decode() can check it.
	f.line("    inv: bool = false, // a scalar array over its schema count, or a wrapper element id >= count -> INVALID")
	// Sticky decode-limit flag (generator#102): an unbounded field exceeded a
	// configured max_dyn_* cap; decode() then rejects with error.LimitExceeded.
	if g.msgLimitGuards(fields) {
		f.line("    lim: bool = false, // an unbounded field exceeded a configured decode limit")
	}
	// Only a slice-backed array needs the visitor to carry the fill index: a
	// count:N field keeps its own length, and pushes into it.
	if use.dynInt {
		f.line("    ai: usize = 0, // index into the native array currently being filled")
	}
	if use.dyn() {
		f.line("    an: usize = 0, // announced wire count of that array (untrusted until its elements arrive)")
	}
	// §7.3 array-vs-scalar skip counter (generator#183), for integers only:
	// corelib-zig streams an integer array element-by-element through the same
	// unsigned()/signed() callbacks a lone scalar uses, so a
	// SCALAR-declared id that receives an ARRAY header would otherwise store the
	// elements. arrayBegin arms this with the announced count and the callbacks
	// discard exactly that many.
	arrSkip := use.unsigned || use.signed
	if arrSkip {
		f.line("    askip: usize = 0, // elements left to discard from a wire-type-contradictory array")
	}
	// §7.3 mirror (generator#188): a bare scalar delivered at a native-array id
	// would otherwise land in that array's fill arm as element 0. arrayBegin arms
	// this with the announced count at legitimate native-array positions; a fill
	// runs only while it is positive, so an unarmed bare scalar (afill == 0) is
	// skipped like an unknown id.
	if use.intArray {
		f.line("    afill: usize = 0, // elements still expected by an armed native-array fill (S7.3)")
	}
	// One element-index register per struct/nested-array wrapper frame: the
	// element id IS the array index (MESSAGE_SPEC §5.1), so sequenceBegin records
	// the id it placed at and the child stores address that element through
	// sofab.arrays.at(path, self.<idx>). Nesting needs no stack — a frame's register is only
	// read while that frame's element scope is open.
	for _, fr := range fs {
		if fr.idx != "" {
			f.line("    %s: usize = 0, // index of the element %s is decoding into (S5.1)", fr.idx, fr.loc)
		}
	}
	f.blank()
	f.line("    const _Loc = enum {")
	for _, fr := range fs {
		f.line("        %s,", fr.loc)
	}
	f.line("        dead, // skipped subtree: an undeclared sequence id, a S7.3 wire-type mismatch, or a failed per-element allocation")
	f.line("    };")

	if use.unsigned {
		g.emitIntVisit(f, fs, vis, false)
	}
	if use.signed {
		g.emitIntVisit(f, fs, vis, true)
	}
	if use.fp32 {
		g.emitFloatVisits(f, fs, vis, ir.KindFP32, "fp32", "f32", 4)
	}
	if use.fp64 {
		g.emitFloatVisits(f, fs, vis, ir.KindFP64, "fp64", "f64", 8)
	}
	// Every schema bound the LENGTH WORD already decides, latched at that word.
	g.emitFixlenBegin(f, fs, vis)

	if use.str {
		g.emitPayloadVisit(f, fs, vis, ir.KindString, "string")
	}
	if use.blob {
		g.emitPayloadVisit(f, fs, vis, ir.KindBlob, "blob")
	}
	// arrayBegin is emitted for its own array-target work, and additionally
	// whenever the §7.3 guard needs a place to arm itself. The corelib calls it
	// through @hasDecl, so emitting it for the guard alone is enough.
	if use.intArray || use.floatArray || arrSkip {
		g.emitArrayBegin(f, fs, vis, arrSkip)
	}
	// Unconditional: corelib-zig only checks @hasDecl for the callback, it does NOT
	// skip the subtree on its own (istream.zig T_SEQUENCE_START), so a visitor
	// without sequenceBegin would let an unknown sequence's children arrive with
	// `cur` still on the enclosing scope and bind there (generator#268 / F-0044).
	g.emitSequence(f, fs, vis)
	f.line("};")
	f.blank()
}

// intArm renders one match arm body for an unsigned/signed store, or "" when
// the field does not belong to this callback.
func (g *gen) intArm(fr frame, fld *ir.Field, signed bool) string {
	if signed {
		switch {
		case isSignedElem(fld.Kind):
			return guardedStore(widthGuard(fld.Kind, fld.Ref), leafStore(fr, fld, storeCast(numZigType(fld.Kind), "value")))
		case fld.Kind == ir.KindEnum:
			return guardedStore(widthGuard(fld.Kind, fld.Ref), leafStore(fr, fld, storeCast(enumBacking(fld.Ref.Target), "value")))
		case fld.Kind == ir.KindArray && isSignedElem(fld.Elem):
			return g.putCall(fr, fld, widthGuard(fld.Elem, fld.ElemRef), storeCast(numZigType(fld.Elem), "value"))
		case fld.Kind == ir.KindArray && fld.Elem == ir.KindEnum:
			return g.putCall(fr, fld, widthGuard(fld.Elem, fld.ElemRef), storeCast(enumBacking(fld.ElemRef.Target), "value"))
		}
		return ""
	}
	switch {
	case isUnsignedElem(fld.Kind):
		return guardedStore(widthGuard(fld.Kind, fld.Ref), leafStore(fr, fld, storeCast(numZigType(fld.Kind), "value")))
	case fld.Kind == ir.KindBool:
		return leafStore(fr, fld, "value != 0")
	case fld.Kind == ir.KindBitfield:
		return guardedStore(widthGuard(fld.Kind, fld.Ref), leafStore(fr, fld, storeCast(bitfieldBacking(fld.Ref.Target), "value")))
	case fld.Kind == ir.KindArray && isUnsignedElem(fld.Elem):
		return g.putCall(fr, fld, widthGuard(fld.Elem, fld.ElemRef), storeCast(numZigType(fld.Elem), "value"))
	case fld.Kind == ir.KindArray && fld.Elem == ir.KindBool:
		return g.putCall(fr, fld, "", "value != 0")
	case fld.Kind == ir.KindArray && fld.Elem == ir.KindBitfield:
		return g.putCall(fr, fld, widthGuard(fld.Elem, fld.ElemRef), storeCast(bitfieldBacking(fld.ElemRef.Target), "value"))
	}
	return ""
}

// nestedNativeArm renders the store into the innermost slice of a nested
// native array frame ("" when the element kind belongs to another callback).
func (g *gen) nestedNativeArm(fr frame, signed bool) string {
	var cast string
	if signed {
		switch {
		case isSignedElem(fr.elemKind):
			cast = storeCast(numZigType(fr.elemKind), "value")
		case fr.elemKind == ir.KindEnum:
			cast = storeCast(enumBacking(fr.elemRef.Target), "value")
		default:
			return ""
		}
	} else {
		switch {
		case isUnsignedElem(fr.elemKind):
			cast = storeCast(numZigType(fr.elemKind), "value")
		case fr.elemKind == ir.KindBool:
			cast = "value != 0"
		case fr.elemKind == ir.KindBitfield:
			cast = storeCast(bitfieldBacking(fr.elemRef.Target), "value")
		default:
			return ""
		}
	}
	// §7.3 fill guard (generator#188), plus the placement guard: the row lives at
	// the index arrayBegin recorded, not at the end of the outer slice, and that
	// index is only addressable if the row's allocation succeeded. The §7.1 width
	// guard sits inside the fill guard for the same reason it does in putCall.
	return fmt.Sprintf("{ if (self.afill != 0) { self.afill -= 1; %sif (self.%s < %s.len) sofab.arrays.putGrowing(sofab.arrays.at(%s, self.%s), self.alloc, &self.ai, self.an, %s); } }", widthGuard(fr.elemKind, fr.elemRef), fr.idx, fr.path, fr.path, fr.idx, cast)
}

// emitArraySkipArm arms the §7.3 discard counter in arrayBegin (generator#183,
// integers only). Every array kind whose elements land in a callback a scalar
// shares is armed: .unsigned and .signed. Every (scope, id) that genuinely
// declares a native array of the matching element kind disarms it (=> 0), so a
// legitimate array stores normally; everything else — a scalar-declared id, an
// unknown id — discards exactly `count` elements, after which a real scalar at the same id
// still decodes. Mirrors emitArrayFillArm.

// arraySkipUsesID reports whether the §7.3 skip arm switches on `id`, i.e.
// whether the message declares any integer array to disarm for. Zig rejects an unused function parameter, so arrayBegin's signature
// has to know this before the body is emitted.
func arraySkipUsesID(fs []frame) bool {
	for _, fr := range fs {
		if fr.kind != fkStruct {
			continue
		}
		for _, fld := range fr.fields {
			if fld.Kind == ir.KindArray && isNativeArrayElem(fld.Elem) && !isFloatElem(fld.Elem) {
				return true
			}
		}
	}
	return false
}

// arrayFillUsesID reports whether the §7.3 fill arm switches on `id`, i.e. the
// message declares any integer array in a struct scope to arm for.
func arrayFillUsesID(fs []frame) bool {
	for _, fr := range fs {
		if fr.kind != fkStruct {
			continue
		}
		for _, fld := range fr.fields {
			if fld.Kind == ir.KindArray && isNativeArrayElem(fld.Elem) && !isFloatElem(fld.Elem) {
				return true
			}
		}
	}
	return false
}

// emitArrayFillArm arms the §7.3 fill counter in arrayBegin (generator#188), the
// mirror of emitArraySkipArm. It is armed at a legitimate native-array position
// matching the wire array kind — integer arrays under .unsigned/.signed — and 0
// elsewhere, so a bare scalar at an array id (afill == 0) falls through its fill
// arm and is skipped. Float arrays need no arming: their runs reach a callback of
// their own, which no scalar shares.
func (g *gen) emitArrayFillArm(f *zfile, fs []frame, fillArm bool) {
	if !fillArm {
		return
	}
	emit := func(kinds string, want func(ir.Kind) bool) {
		f.line("            %s => switch (self.cur) {", kinds)
		for _, fr := range fs {
			switch fr.kind {
			case fkStruct:
				var arms []string
				for _, fld := range fr.fields {
					if fld.Kind == ir.KindArray && want(fld.Elem) {
						arms = append(arms, fmt.Sprintf("%d => count,", fld.ID))
					}
				}
				if len(arms) > 0 {
					f.line("                .%s => switch (id) {", fr.loc)
					for _, a := range arms {
						f.line("                    %s", a)
					}
					f.line("                    else => 0,")
					f.line("                },")
				}
			case fkNestedNative:
				if want(fr.elemKind) {
					f.line("                .%s => count,", fr.loc)
				}
			}
		}
		f.line("                else => 0,")
		f.line("            },")
	}
	f.line("        self.afill = switch (kind) {")
	// One arm per wire kind, never a collapsed integer family: a declared `i8[]`
	// must disarm only for .signed, so an .unsigned header at that id is skipped
	// AND leaves the fill counter at 0 -- otherwise the NEXT bare scalar is
	// absorbed into the array (generator#270 / Crucible F-0045).
	emit(".unsigned", wantUnsignedArrayElem)
	emit(".signed", wantSignedArrayElem)
	f.line("            .fp32, .fp64 => 0,")
	f.line("        };")
}

// wantUnsignedArrayElem / wantSignedArrayElem split the integer element kinds by
// the wire ARRAY KIND they map to (§1): signed integers and enum travel as
// .signed, unsigned integers, bool and bitfield as .unsigned. Keeping them apart
// is what makes the §7.3 kind check decide before the counters are armed
// (generator#270).
func wantUnsignedArrayElem(k ir.Kind) bool {
	return isNativeArrayElem(k) && !wantSignedArrayElem(k) && k != ir.KindFP32 && k != ir.KindFP64
}

func wantSignedArrayElem(k ir.Kind) bool {
	return isSignedElem(k) || k == ir.KindEnum
}

func (g *gen) emitArraySkipArm(f *zfile, fs []frame, arrSkip bool) {
	if !arrSkip {
		return
	}
	use := visitorUseOf(fs)
	emit := func(kinds string, drained bool, want func(ir.Kind) bool) {
		// A wire kind whose element callback this visitor does not declare is
		// never delivered at all: corelib-zig guards every element call on
		// @hasDecl, so those elements go nowhere and there is nothing to
		// discard. Arming the counter for such a kind is not merely redundant,
		// it is WRONG -- nothing can drain it, so the next field of a kind that
		// IS declared drains it and is swallowed. Silent data loss on a fully
		// bounded schema: a signed array at an `array<u32>` id armed askip, no
		// signed() existed to spend it, and the u32 scalar that followed was
		// eaten, decoding COMPLETE with the wrong value (audit 2026-09-01).
		if !drained {
			f.line("            %s => 0,", kinds)
			return
		}
		f.line("            %s => switch (self.cur) {", kinds)
		for _, fr := range fs {
			switch fr.kind {
			case fkStruct:
				var arms []string
				for _, fld := range fr.fields {
					if fld.Kind == ir.KindArray && want(fld.Elem) {
						arms = append(arms, fmt.Sprintf("%d => 0,", fld.ID))
					}
				}
				if len(arms) > 0 {
					f.line("                .%s => switch (id) {", fr.loc)
					for _, a := range arms {
						f.line("                    %s", a)
					}
					f.line("                    else => count,")
					f.line("                },")
				}
			case fkNestedNative:
				if want(fr.elemKind) {
					f.line("                .%s => 0,", fr.loc)
				}
			}
		}
		f.line("                else => count,")
		f.line("            },")
	}
	f.line("        self.askip = switch (kind) {")
	// One arm per wire kind, never a collapsed integer family: a declared `i8[]`
	// must disarm only for .signed, so an .unsigned header at that id is skipped
	// AND leaves the fill counter at 0 -- otherwise the NEXT bare scalar is
	// absorbed into the array (generator#270 / Crucible F-0045).
	emit(".unsigned", use.unsigned, wantUnsignedArrayElem)
	emit(".signed", use.signed, wantSignedArrayElem)
	// Float runs never reach a scalar callback, so none needs discarding.
	f.line("            .fp32, .fp64 => 0,")
	f.line("        };")
}

func (g *gen) emitIntVisit(f *zfile, fs []frame, name string, signed bool) {
	cb, vt := "unsigned", "sofab.Unsigned"
	if signed {
		cb, vt = "signed", "sofab.Signed"
	}
	// Collect arms first: parameter names depend on whether any arm switches
	// on the field id (Zig rejects unused parameters).
	type frameArms struct {
		fr   frame
		arms []string // fkStruct: "id => body" lines
		body string   // fkNestedNative: single body
	}
	var all []frameArms
	idUsed := false
	for _, fr := range fs {
		switch fr.kind {
		case fkStruct:
			fa := frameArms{fr: fr}
			for _, fld := range fr.fields {
				if body := g.intArm(fr, fld, signed); body != "" {
					fa.arms = append(fa.arms, fmt.Sprintf("%d => %s,", fld.ID, body))
				}
			}
			if len(fa.arms) > 0 {
				idUsed = true
				all = append(all, fa)
			}
		case fkNestedNative:
			if body := g.nestedNativeArm(fr, signed); body != "" {
				all = append(all, frameArms{fr: fr, body: body})
			}
		}
	}
	idParam := "id"
	if !idUsed {
		idParam = "_"
	}
	f.blank()
	f.line("    pub fn %s(self: *%s, %s: sofab.Id, value: %s) void {", cb, name, idParam, vt)
	// §7.3 (generator#183): discard the elements of an integer array delivered to
	// a scalar-declared id. arrayBegin armed the count; this self-terminates
	// without an array-end callback and survives feed chunk boundaries.
	f.line("        if (self.askip > 0) { self.askip -= 1; return; }")
	f.line("        switch (self.cur) {")
	for _, fa := range all {
		if fa.fr.kind == fkNestedNative {
			f.line("            .%s => %s,", fa.fr.loc, fa.body)
			continue
		}
		f.line("            .%s => switch (id) {", fa.fr.loc)
		for _, arm := range fa.arms {
			f.line("                %s", arm)
		}
		f.line("                else => {},")
		f.line("            },")
	}
	f.line("            else => {},")
	f.line("        }")
	f.line("    }")
}

// emitFloatVisits emits the callbacks of one float kind: cb() stores scalar
// fields, cbRun() appends a run of array elements, given as wire bytes, to the
// destination through the corelib. An array never reaches cb(), nor a scalar
// cbRun(), so neither needs a §7.3 counter: which of the two fires already is the
// answer. A refused header leaves `an` at 0 (slice-backed) or `inv` set.
//
// cbRun() is emitted even where the message has no array of this kind: without
// it the corelib passes every element to cb(), which would store an array that
// arrives at a scalar's id.
func (g *gen) emitFloatVisits(f *zfile, fs []frame, name string, kind ir.Kind, cb, ztype string, width int) {
	type frameArms struct {
		fr   frame
		arms []string
		body string
	}
	emit := func(fn, param string, all []frameArms) {
		idParam := "_"
		for _, fa := range all {
			if fa.body == "" {
				idParam = "id"
			}
		}
		f.blank()
		f.line("    pub fn %s(self: *%s, %s: sofab.Id, %s) void {", fn, name, idParam, param)
		f.line("        switch (self.cur) {")
		for _, fa := range all {
			if fa.body != "" {
				f.line("            .%s => %s,", fa.fr.loc, fa.body)
				continue
			}
			f.line("            .%s => switch (id) {", fa.fr.loc)
			for _, arm := range fa.arms {
				f.line("                %s", arm)
			}
			f.line("                else => {},")
			f.line("            },")
		}
		f.line("            else => {},")
		f.line("        }")
		f.line("    }")
	}
	var scalars, runs []frameArms
	for _, fr := range fs {
		if fr.kind == fkNestedNative && fr.elemKind == kind {
			// The row lives at the index arrayBegin recorded, addressable only if
			// the outer array could be grown to hold it.
			body := fmt.Sprintf("if (self.%s < %s.len) sofab.arrays.putRun(%s, sofab.arrays.at(%s, self.%s), self.alloc, self.an, run)", fr.idx, fr.path, ztype, fr.path, fr.idx)
			runs = append(runs, frameArms{fr: fr, body: body})
			continue
		}
		scalar, run := frameArms{fr: fr}, frameArms{fr: fr}
		for _, fld := range fr.fields {
			switch {
			case fld.Kind == kind:
				scalar.arms = append(scalar.arms, fmt.Sprintf("%d => %s,", fld.ID, leafStore(fr, fld, "value")))
			case fld.Kind == ir.KindArray && fld.Elem == kind:
				acc := memberAcc(fr, fld)
				store := fmt.Sprintf("sofab.arrays.putRun(%s, &%s, self.alloc, self.an, run)", ztype, acc)
				if _, _, ok := g.fixedNativeArray(fld); ok {
					store = fmt.Sprintf("%s.pushRun(run, &self.inv)", acc)
				}
				run.arms = append(run.arms, fmt.Sprintf("%d => %s,", fld.ID, store))
			}
		}
		if len(scalar.arms) > 0 {
			scalars = append(scalars, scalar)
		}
		if len(run.arms) > 0 {
			runs = append(runs, run)
		}
	}
	if len(scalars) > 0 {
		emit(cb, "value: "+ztype, scalars)
	}
	if len(runs) > 0 {
		emit(cb+"Run", fmt.Sprintf("run: []const [%d]u8", width), runs)
		return
	}
	f.blank()
	f.line("    pub fn %sRun(_: *%s, _: sofab.Id, _: []const [%d]u8) void {} // an array at a scalar id is skipped", cb, name, width)
}

// emitFixlenBegin latches every schema bound a fixlen field's LENGTH WORD already
// decides, at that word (CORELIB_PLAN §5.2, generator#267).
//
// The bounds are not new -- a scalar/element `maxlen` and a wrapper element's
// `id >= count` were both already rejected -- but in the payload callback, which
// only fires once payload bytes arrive. A message truncated immediately after the
// length word never reached them and reported INCOMPLETE, while the same bytes
// read whole are INVALID; §5.2 makes INVALID dominate INCOMPLETE because the
// violation is already established by the bytes seen. corelib-zig#37 added the
// hook.
//
// Zig's hook is the only one in the family that RETURNS AN ERROR rather than
// setting a sticky flag, so the reject is `return error.InvalidMessage` here
// instead of `self.inv = true`. Both surface as INVALID; the corelib fails the
// field on a raised error, which is exactly the latch this needs.
//
// Everything sits inside the DECLARED-subtype switch: the hook fires for whatever
// subtype arrived at a field id, and a contradicting one is a §7.3 skip rather
// than this field's length (#224/#259, one position over).
//
// This is the ONLY place a schema maxlen is compared in generated Zig. The
// payload callbacks used to repeat it; they no longer do (#594). The repeat was
// unreachable -- this hook RETURNS an error, which fails the field and ends the
// decode, so the payload callback is never entered for a length word it refused
// -- and ARCHITECTURE §8 does not count a second copy at the call site as
// defence in depth.
func (g *gen) emitFixlenBegin(f *zfile, fs []frame, name string) {
	str, strID, strTotal := g.fixlenBeginArms(fs, ir.KindString)
	blob, blobID, blobTotal := g.fixlenBeginArms(fs, ir.KindBlob)
	if len(str) == 0 && len(blob) == 0 {
		return
	}
	// Zig rejects an unused function parameter, and not every schema uses both:
	// an array with a `maxcount` but no element `maxlen` reads `id` and never
	// `total`. Name each parameter only when some arm below actually reads it --
	// the same rule emitPayloadVisit follows for its own `total`. The arms report
	// it rather than being scanned for it: a field literally named `id` would make
	// a text scan claim a read that no arm performs, and an unread `id` parameter
	// does not compile.
	idP, totalP := "_", "_"
	if strID || blobID {
		idP = "id"
	}
	if strTotal || blobTotal {
		totalP = "total"
	}
	f.blank()
	f.line("    /// Latch a schema bound at the fixlen LENGTH WORD, before any payload byte.")
	f.line("    /// S5.2 makes INVALID dominate INCOMPLETE, so truncating right after this")
	f.line("    /// word must not downgrade the verdict. The subtype switch is S7.3 -- a")
	f.line("    /// contradicting fixlen kind at this id is a SKIPPED field, not this")
	f.line("    /// field's length.")
	f.line("    pub fn fixlenBegin(self: *%s, %s: sofab.Id, subtype: sofab.FixlenType, %s: usize) sofab.Error!void {", name, idP, totalP)
	f.line("        switch (subtype) {")
	for _, a := range []struct {
		variant string
		arms    []string
	}{{"string", str}, {"blob", blob}} {
		if len(a.arms) == 0 {
			continue
		}
		f.line("            .%s => switch (self.cur) {", a.variant)
		for _, arm := range a.arms {
			f.line("%s", arm)
		}
		f.line("                else => {},")
		f.line("            },")
	}
	f.line("            else => {},")
	f.line("        }")
	f.line("    }")
}

// arrayBound renders an array field's element bound as the `comptime
// sofab.arrays.Bound` every bounded corelib array helper takes, and reports
// which of the two rules it states.
//
// A wrapper array carries no count HEADER: its elements are keyed by an
// unbounded varint index and the destination grows to id + 1, so the index IS
// the array's length (MESSAGE_SPEC §5.1 -- two elements at id 0 and id 16383 are
// a 16384-slot slice). A single over-index element is therefore an amplification
// vector by itself, and it is the INDEX that has to be bounded: capping how many
// elements arrived would not bound the allocation, because a sparse array
// allocates by its highest id. A native array states the same bound about its
// announced COUNT instead, at the count word.
//
// Which bound applies depends on whether the schema bounds the field, and the
// two differ only in that and in what the failure is called (ARCHITECTURE §9.5):
// `maxcount: N` makes an over-index element INVALID (the bytes contradict the
// agreed schema, issue #142), no count makes it LimitExceeded against
// max_dyn_array_count (the bytes are well formed and the same message decodes
// under a looser cap, issue #387 -- folding the two together is forbidden by
// CORELIB_PLAN §6.2.1).
//
// NEITHER IS EMITTED AS A TEST ANY MORE. The comparison has one implementation,
// in corelib-zig (`sofab.arrays.overIndex` and the helpers that call it):
// generated code passes the number and the category in, and the corelib answers
// the matching error (ARCHITECTURE §8 -- a helper whose schema dependence is
// carried entirely by arguments and type parameters belongs in the corelib). The
// bound is a `comptime` parameter, so `.{ .schema = 5 }` folds to exactly the
// `if (id >= 5)` this used to emit, with no runtime tag test and no call frame --
// which is why the move costs nothing on this maxspeed target.
//
// What stays generated is only the REFUSAL, which differs per call site: a
// sticky flag, an error return, a break to the dead scope. isCap says which flag
// that is, because the two verdicts are separate sticky flags on the decoder
// (self.inv vs self.lim) and MESSAGE_SPEC §7.1 / CORELIB_PLAN §6.2.1 keep them
// apart all the way out to decode()'s status.
//
// A field the schema leaves unbounded always has a live cap: ir.Bounds sets
// HasDynArray for any array without a `maxcount`, so resolveLimits turns the cap on
// for the whole schema. The panic is the invariant, not a fallback.
func (g *gen) arrayBound(cap int64) (lit string, isCap bool) {
	if cap >= 0 {
		return fmt.Sprintf(".{ .schema = %d }", cap), false
	}
	if !g.limits.arrayHas {
		panic("zig: count-less array with no cap -- every target has a finite default (§9.5)")
	}
	return ".{ .receiver = max_dyn_array_count }", true
}

// boundFlag is the sticky decoder flag a refused bound sets: INVALID for a
// schema `maxcount` (MESSAGE_SPEC §7.1), LimitExceeded for a receiver cap
// (CORELIB_PLAN §6.2.1). Never both -- a cap is never applied to a field the
// schema already bounds, so exactly one of the two is live per field.
func boundFlag(isCap bool) string {
	if isCap {
		return "self.lim"
	}
	return "self.inv"
}

// fixlenBeginArms builds the per-scope arms for one fixlen subtype. A wrapper
// element carries its array's SCHEMA over-index bound AND its element length
// bound, in that order: an element that is not this array's element at all must
// not have its length measured against the element bound. A scalar field carries
// its own length bound, keyed by field id inside its scope.
//
// The array's RECEIVER cap on the index is not here: it is passed to the
// corelib call that places the element (`placeElem`) and compared there, so this
// hook emits no test for it (CORELIB_PLAN §6.2.1, arrayBound).
//
// The length bound is the schema `maxlen` where the schema declares one
// (INVALID, MESSAGE_SPEC §7.1) and the configured receiver cap where it does not
// (LimitExceeded, CORELIB_PLAN §6.2.1). The two are mutually exclusive by
// construction -- §6.2.1 forbids applying a cap to a field the schema already
// bounds -- and lenBound returns whichever governs.
func (g *gen) fixlenBeginArms(fs []frame, kind ir.Kind) (arms []string, usesID, usesTotal bool) {
	// lenBound: the test a fixlen LENGTH WORD faces at this field/element, and
	// the error it raises. ok is false when neither a schema maxlen nor a live
	// receiver cap governs the length.
	capActive, capName := g.limits.stringHas, "max_dyn_string_len"
	if kind == ir.KindBlob {
		capActive, capName = g.limits.blobHas, "max_dyn_blob_len"
	}
	lenBound := func(maxlen int64, dynLen bool) (stmt string, ok bool) {
		if maxlen >= 0 {
			return fmt.Sprintf("if (total > %d) return sofab.Error.InvalidMessage;", maxlen), true
		}
		if capActive && dynLen {
			return fmt.Sprintf("if (total > %s) return sofab.Error.LimitExceeded;", capName), true
		}
		return "", false
	}
	for _, fr := range fs {
		elemLen, elemLenOK := lenBound(fr.emax, fr.elemDynLen)
		// Only the SCHEMA count is latched here, and it is latched by CALLING the
		// corelib's index rule rather than by restating it: `overIndex` is the one
		// implementation of the comparison (CORELIB_PLAN §6.2.1) and is exposed on
		// its own precisely for this site, which has no container operation to ride.
		// A receiver cap on an unbounded array is not latched here at all -- it
		// rides the `placeElem` this element's payload callback issues, and
		// §6.2.1's "one implementation, wherever it runs" forbids a second copy.
		//
		// The schema bound cannot move there with it: MESSAGE_SPEC §7.1 is a
		// validity verdict, and §5.2.3 wants it decided at the LENGTH WORD so a
		// message truncated right after it is INVALID, not INCOMPLETE. Hence the
		// call here as well as inside placeElem -- the same folded comparison, at
		// the two points the spec fixes.
		//
		// The element LENGTH bound has no corelib call of its own to ride and stays
		// an emitted test here for both flavours (#438): deciding it at the length
		// word is what keeps a truncated over-cap payload LimitExceeded rather than
		// INCOMPLETE.
		latchIdx := fr.kind == fkSeqArr && fr.cap >= 0
		if fr.kind == fkSeqArr && fr.elemKind == kind && (latchIdx || elemLenOK) {
			body := ""
			if latchIdx {
				bound, _ := g.arrayBound(fr.cap)
				body += fmt.Sprintf("try sofab.arrays.overIndex(%s, id); ", bound)
				usesID = true
			}
			if elemLenOK {
				body += elemLen + " "
				usesTotal = true
			}
			arms = append(arms, fmt.Sprintf("                .%s => { %s},", fr.loc, body))
			continue
		}
		if fr.kind != fkStruct {
			continue
		}
		var inner []string
		for _, fld := range fr.fields {
			if fld.Kind != kind {
				continue
			}
			maxlen := int64(-1)
			if fld.HasMaxlen {
				maxlen = fld.Maxlen
			}
			// A scalar string/blob the schema leaves unbounded is exactly the
			// field a receiver cap governs, so it is dyn-length by definition.
			if stmt, ok := lenBound(maxlen, true); ok {
				inner = append(inner, fmt.Sprintf("%d => %s", fld.ID, strings.TrimSuffix(stmt, ";")+","))
			}
		}
		if len(inner) > 0 {
			arm := fmt.Sprintf("                .%s => switch (id) { ", fr.loc)
			arm += strings.Join(inner, " ")
			arm += " else => {}, },"
			arms = append(arms, arm)
			usesID, usesTotal = true, true
		}
	}
	return arms, usesID, usesTotal
}

// emitPayloadVisit emits the string or blob callback. The generated decode()
// feeds the whole buffer at once, so payloads always arrive single-shot
// (offset 0, whole chunk) and are copied straight out of that chunk; the
// streaming decoder is the case that has to buffer, and only when a payload
// straddles a feed boundary. Copied either way (CORELIB_PLAN §6.7.1).
//
// Every arm binds its own payload, and binds it LAST (generator#432): the id has
// matched, the location is this field's, and the arm's bound -- a schema
// `maxlen` decided at the length word, a receiver cap handed to the corelib --
// has already been applied to the announced `total`. Nothing above the switch
// touches the bytes, so a payload MESSAGE_SPEC §7.3 walks over costs nothing and
// a payload CORELIB_PLAN §6.2.1 refuses is never committed.
//
// Which bind an arm takes follows the same split as everywhere else in this
// backend:
//
//   - `_take` -- the uncapped entry point, for a field the SCHEMA bounds. Its
//     `maxlen` is a validity bound (MESSAGE_SPEC §7.1 -> INVALID) and was
//     already decided one hook earlier, at the LENGTH WORD in fixlenBegin, whose
//     refusal is an error return and therefore terminal. No arm here repeats it
//     (#594).
//   - `_takeCapped` -- for a field the schema leaves unbounded, carrying
//     max_dyn_string_len / max_dyn_blob_len (generator#102) as an ARGUMENT. The
//     corelib compares it at the announced length and refuses with
//     error.LimitExceeded before a byte is copied or appended, which is the
//     enforcement point §6.2.1 names; generated code emits no length test of its
//     own, so the rule has one implementation.
//
// The length-word latch in fixlenBegin is not a second implementation of either
// rule: it owns the VERDICT's timing (a message truncated right after an
// over-bound header is INVALID / LimitExceeded, not INCOMPLETE -- #267, #438),
// while the bind owns the bytes.
func (g *gen) emitPayloadVisit(f *zfile, fs []frame, name string, kind ir.Kind, cb string) {
	active, capName := g.limits.stringHas, "max_dyn_string_len"
	if kind == ir.KindBlob {
		active, capName = g.limits.blobHas, "max_dyn_blob_len"
	}
	// The two ways an arm binds its payload. Both are emitted INSIDE the arm,
	// after the id has matched and after the arm's own bound has been decided
	// (generator#432); `_take` is the schema-bounded entry point and
	// `_takeCapped` carries the receiver cap into the corelib comparison.
	//
	// A `string` arm binds through the _takeStr pair instead (emitTakeStr): the
	// same two entry points, but with strict UTF-8 decided on the SOURCE bytes
	// before the copy rather than on the copy afterwards.
	takeFn, cappedFn := "_take", "_takeCapped"
	if kind == ir.KindString {
		takeFn, cappedFn = "_takeStr", "_takeStrCapped"
	}
	bindTake := fmt.Sprintf("const chunk = self.%s(total, offset, _chunk) orelse return;", takeFn)
	bindCapped := fmt.Sprintf("const chunk = self.%s(total, offset, _chunk, %s) orelse return;", cappedFn, capName)
	// Which binds this callback actually emits, so emitTakeStr writes only
	// the helpers something calls.
	usedTake, usedCapped := false, false
	type frameArms struct {
		fr   frame
		arms []string // fkStruct: "id => body" lines
		body string   // fkSeqArr: single body
	}
	var all []frameArms
	// Strict UTF-8 (MESSAGE_SPEC §8 / CORELIB_PLAN §6.4): a `string` payload is
	// UTF-8. Zig's string is a `[]const u8` byte container (the bytes are the
	// message's own since CORELIB_PLAN §6.7.1 / generator#412), so the corelib
	// exposes `utf8Valid(bytes)` and generated code emits an UNCONDITIONAL call to
	// it inside the string bind (_takeStr / _takeStrCapped, see emitTakeStr) --
	// the SOFAB_STRICT_UTF8 gate lives inside the primitive (folds to true when
	// compiled off), so this code is identical across build configs. Invalid
	// UTF-8 is the INVALID outcome (self.inv) and the bind returns null, so the
	// arm's store never runs. `blob` is opaque bytes and is stored verbatim.
	// Skipped fields hit the switch `else` arms and never reach a bind, so they
	// are never validated (§6.4).
	bind := func(capped bool) string {
		if capped {
			usedCapped = true
			return bindCapped
		}
		usedTake = true
		return bindTake
	}
	for _, fr := range fs {
		if fr.kind == fkSeqArr && fr.elemKind == kind {
			// The element INDEX bound rides the placement call itself, whichever of
			// the two rules governs: placeElem compares `id` against the comptime
			// bound and refuses before it grows the destination (CORELIB_PLAN
			// §6.2.1, "a corelib MAY take a limit as an argument and perform the
			// check itself"). One implementation, in one place -- generated code
			// emits no index test here, only the refusal, which is the sticky flag
			// the bound's category names (INVALID for a schema `maxcount`,
			// LimitExceeded for a receiver cap).
			bound, isCap := g.arrayBound(fr.cap)
			set := fmt.Sprintf("sofab.arrays.placeElem([]const u8, %s, self.alloc, &(%s), id, \"\", chunk) catch { %s = true; }", bound, fr.path, boundFlag(isCap))
			// The element's payload is bound HERE, inside its own arm. An
			// unbounded element takes the capped entry point, so the receiver cap
			// is compared by the corelib at the announced length and nothing is
			// buffered for a payload it refuses -- generated code adds no length
			// test of its own (CORELIB_PLAN §6.2.1, generator#432).
			// A string element is UTF-8-validated inside its bind; blob is
			// stored verbatim.
			// A bounded element (schema maxlen) carries no length test here: its
			// bound was decided at the element's LENGTH WORD by the fixlenBegin arm,
			// which RETURNS an error and so ends the decode -- this callback is not
			// reached for a payload it refused (#594). A bounded element takes the
			// uncapped `_take` because the schema bound and the receiver cap are
			// mutually exclusive (CORELIB_PLAN §6.2.1).
			body := "{ " + bind(active && fr.elemDynLen) + " " + set + "; }"
			// No index test is emitted here for either flavour: placeElem holds the
			// comparison (see arrayBound), and for a schema-counted array the same
			// bound was already decided at the element's LENGTH WORD by the
			// fixlenBegin arm -- where a refused decode is terminal, so this
			// callback is not even reached for an over-index element.
			all = append(all, frameArms{fr: fr, body: body})
		}
		if fr.kind != fkStruct {
			continue
		}
		fa := frameArms{fr: fr}
		for _, fld := range fr.fields {
			if fld.Kind != kind {
				continue
			}
			// The completion store: the bind returns the payload only once it is
			// whole, so a union option is selected here and never per chunk.
			store := leafStore(fr, fld, "chunk") + ";"
			switch {
			case fld.HasMaxlen:
				// Bounded scalar string/blob: no length test here either. The schema
				// maxlen was decided at the LENGTH WORD by fixlenBegin, whose refusal
				// is an error return and therefore terminal, so this arm only ever
				// runs for a `total` that already cleared the bound (#594). It takes
				// the uncapped `_take` because a schema bound and a receiver cap are
				// mutually exclusive (CORELIB_PLAN §6.2.1). A string is UTF-8-validated
				// inside its bind; blob is stored verbatim.
				fa.arms = append(fa.arms, fmt.Sprintf("%d => { %s %s },", fld.ID, bind(false), store))
			case active:
				// Unbounded scalar under a configured cap (#102): the number rides
				// the corelib call, which compares it at the announced length and
				// buffers nothing for a payload it refuses. One implementation of
				// the rule, and it sits at the length header rather than after a
				// materializing call (CORELIB_PLAN §6.2.1, generator#432).
				fa.arms = append(fa.arms, fmt.Sprintf("%d => { %s %s },", fld.ID, bind(true), store))
			default:
				fa.arms = append(fa.arms, fmt.Sprintf("%d => { %s %s },", fld.ID, bind(false), store))
			}
		}
		if len(fa.arms) > 0 {
			all = append(all, fa)
		}
	}
	f.blank()
	f.line("    pub fn %s(self: *%s, id: sofab.Id, total: usize, offset: usize, _chunk: []const u8) void {", cb, name)
	// The corelib delivers a payload in as many pieces as the feed chunks split
	// it into, and `_take` / `_takeCapped` hand the arm ONE contiguous slice so
	// none of the stores below has to know about chunking.
	//
	// §7.3 + §6.6 + §6.2.1: nothing is buffered above this switch. The bind sits
	// inside the terminal arm, after the id has matched and after the arm's own
	// bound has been decided, so a payload at an undeclared id or a wire-type
	// contradiction is walked rather than copied, and an over-cap payload is
	// refused at its announced length instead of after a copy sized 1:1 from the
	// wire. Reassembling above the switch cost a megabyte on both -- measured,
	// generator#432.
	f.line("        switch (self.cur) {")
	for _, fa := range all {
		if fa.body != "" {
			f.line("            .%s => %s,", fa.fr.loc, fa.body)
			continue
		}
		f.line("            .%s => switch (id) {", fa.fr.loc)
		for _, arm := range fa.arms {
			f.line("                %s", arm)
		}
		f.line("                else => {},")
		f.line("            },")
	}
	f.line("            else => {},")
	f.line("        }")
	f.line("    }")
	if kind == ir.KindString {
		g.emitTakeStr(f, name, usedTake, usedCapped)
	}
}

// emitTakeStr emits the string binds: _take / _takeCapped with strict UTF-8
// (MESSAGE_SPEC §8, CORELIB_PLAN §6.4) folded in, decided on the SOURCE bytes
// before they are copied.
//
// Validate-then-copy rather than copy-then-validate: an invalid payload is
// never allocated, and the validator reads the bytes where they already are
// instead of re-reading the copy it just stored. What is returned is still
// the message's own copy (CORELIB_PLAN §6.7.1, generator#412) on both paths:
//
//   - a payload that arrived WHOLE is validated in the chunk and then copied
//     with one alloc.dupe -- the copy PayloadAcc.take would have made;
//   - a payload that arrived SPLIT only exists contiguously once
//     PayloadAcc.push has stitched it, into its own allocation; there is no
//     source slice to validate first, so that path validates the stitched
//     result, exactly as before.
//
// The whole-chunk decision is the one PayloadAcc.push documents for a caller
// that handles the whole-payload case itself; the stitch stays the
// corelib's. The capped form puts the receiver cap in front through
// PayloadAcc.beginCapped -- the corelib's comparison, the same one
// takeCapped makes, so generated code still emits no length test of its own
// (CORELIB_PLAN §6.2.1) and an over-cap payload is refused before a byte is
// read, validated or copied.
func (g *gen) emitTakeStr(f *zfile, name string, usedTake, usedCapped bool) {
	if !usedTake && !usedCapped {
		return
	}
	f.blank()
	f.line("    /// _take for a `string`: strict UTF-8 is decided on the SOURCE bytes")
	f.line("    /// before they are copied, so an invalid payload is never allocated and")
	f.line("    /// the validator does not re-read a copy it just stored. Invalid UTF-8")
	f.line("    /// is INVALID and returns null. A payload split across feed chunks is")
	f.line("    /// stitched first -- it has no contiguous source until then.")
	f.line("    fn _takeStr(self: *%s, total: usize, offset: usize, chunk: []const u8) ?[]const u8 {", name)
	f.line("        if (offset == 0 and chunk.len >= total) {")
	f.line("            const src = chunk[0..total];")
	f.line("            if (!sofab.utf8Valid(src)) { self.inv = true; return null; }")
	f.line("            return self.alloc.dupe(u8, src) catch { self.inv = true; return null; };")
	f.line("        }")
	f.line("        const p = (self.acc.push(self.alloc, total, offset, chunk) catch { self.inv = true; return null; }) orelse return null;")
	f.line("        if (!sofab.utf8Valid(p)) { self.inv = true; return null; }")
	f.line("        return p;")
	f.line("    }")
	if usedCapped {
		f.blank()
		f.line("    /// _takeStr for a string the schema leaves unbounded: the receiver cap")
		f.line("    /// is compared at the ANNOUNCED length, on every chunk, before a byte is")
		f.line("    /// read, validated or copied -- the comparison _takeCapped makes.")
		f.line("    fn _takeStrCapped(self: *%s, total: usize, offset: usize, chunk: []const u8, cap: usize) ?[]const u8 {", name)
		f.line("        self.acc.beginCapped(total, cap) catch { self.lim = true; return null; };")
		f.line("        return self._takeStr(total, offset, chunk);")
		f.line("    }")
	}
}

// emitArrayBegin emits the arrayBegin callback: reset the element fill index,
// allocate a dynamic native array from the wire count (capped eagerly, grown
// as elements actually arrive), and append a fresh inner slice for a
// nested native array element.
//
// With an active max_dyn_array_count (generator#102) every schema-unbounded
// array checks the announced count first: an over-limit count flags `lim` and
// skips the field, and decode() then fails with error.LimitExceeded.
func (g *gen) emitArrayBegin(f *zfile, fs []frame, name string, arrSkip bool) {
	type frameArms struct {
		fr   frame
		arms []string
		body string
	}
	var all []frameArms
	idUsed, countUsed := false, false
	for _, fr := range fs {
		switch fr.kind {
		case fkStruct:
			fa := frameArms{fr: fr}
			for _, fld := range fr.fields {
				if _, n, ok := g.fixedNativeArray(fld); ok {
					// Over-count reject at the count header (generator#216 / F-0032):
					// a wire element count above the schema `maxcount` N is INVALID
					// (MESSAGE_SPEC 3+7), and setting the sticky `inv` HERE — before
					// the elements are read — makes INVALID dominate a truncated tail
					// (§5.2), since decode() reads `inv` before surfacing `.incomplete`.
					// The store-side push bound only fires when the N+1th element
					// actually arrives, which a truncated over-count array never reaches.
					guard := fmt.Sprintf("if (count > %d) { self.inv = true; return; }", n)
					// Then the value is cleared: the wire count M IS the array's length
					// (§3), so the value is exactly what this array header delivers --
					// an explicitly empty one (count 0) decodes to the EMPTY array, not
					// to the previous value and not to N element defaults. The stores
					// refill it from here (see putCall); the spare capacity past the
					// length is not part of the value, so it needs no clearing.
					//
					// Gated on the announced wire KIND, so a header whose kind
					// contradicts the declared element type is skipped like an unknown
					// id and a correctly typed earlier occurrence survives it (§7.3,
					// §7.4) -- this arm must not clear an array it will not refill.
					//
					// For a fixlen array the kind names the ELEMENT SUBTYPE (.fp32 /
					// .fp64), not just "fixlen" (CORELIB_PLAN §4.8, generator#259).
					// That matters for where the over-count guard sits: it is INSIDE
					// the kind test, so an fp64 header at a declared fp32[N] slot is
					// never measured against N. Bounding first would turn a skippable
					// contradiction into INVALID -- §7.3 decides the subtype BEFORE
					// any schema bound, and only a field that survives that test is
					// bounded at all.
					//
					// A union option is selected here, behind the kind gate and the
					// over-count reject: <opt>Mut() (memberAcc) keeps a held option and
					// selects one that is not, and the clear then replaces its value.
					arm := fmt.Sprintf("if (kind == .%s) { %s %s.clear(); }",
						wireArrayKind(fld.Elem), guard, memberAcc(fr, fld))
					fa.arms = append(fa.arms, fmt.Sprintf("%d => %s,", fld.ID, arm))
					// The guard reads the wire count; the switch reads id.
					idUsed, countUsed = true, true
					continue
				}
				if g.dynNativeArray(fld) {
					idUsed, countUsed = true, true
					elem := g.zigArrayElem(fld.Elem, fld.ElemRef, fld.ElemItems)
					if !g.limits.arrayHas {
						panic("zig: count-less native array with no cap -- every target has a finite default (§9.5)")
					}
					// A count-less array is always unbounded, so every direct
					// dynamic native array is capped. The bound is passed INTO the
					// allocation it exists to prevent: allocCounted compares the
					// wire count against it and refuses before it allocates
					// (CORELIB_PLAN §6.2.1 -- "a corelib MAY take a limit as an
					// argument and perform the check itself"), so generated code
					// emits no guard of its own and the rule has one implementation.
					// The number is still ours: it is a constant of this file,
					// passed per call and not retained anywhere.
					//
					// an = 0 drops the rejected array's elements, and the
					// destination keeps the value it had -- rejected, never
					// clamped, and never half-filled.
					//
					// A count that clears the cap is allocated at EXACTLY that
					// count, once (ARCHITECTURE §9.5, shape A). The capped
					// reservation this replaces -- a doubling reservation grown by
					// putGrowing -- existed because nothing had bounded the count
					// yet; the cap bounds it, so the reservation only added doubling
					// and copies.
					bound, isCap := g.arrayBound(-1)
					alloc := fmt.Sprintf("%s = sofab.arrays.allocCounted(%s, %s, self.alloc, count) catch { %s = true; self.an = 0; return; };",
						memberAcc(fr, fld), elem, bound, boundFlag(isCap))
					if isFloatElem(fld.Elem) {
						// Runs bring their own allocation: putRun makes it, at exactly
						// this count, when the first elements are there.
						alloc = fmt.Sprintf("sofab.arrays.overCount(%s, count) catch { %s = true; self.an = 0; return; }; %s = &.{};",
							bound, boundFlag(isCap), memberAcc(fr, fld))
					}
					// A count-less array has no schema bound to misapply, but it
					// still must not ALLOCATE from a header that is being skipped
					// (CORELIB_PLAN §4.8 / MESSAGE_SPEC §7.3, generator#259). The
					// wire count of a contradicting header is not this field's
					// length, so sizing from it is an eager allocation for elements
					// that will never arrive -- the same hazard the receiver-limit
					// work closed for legitimate headers. Gate on the declared
					// element kind, exactly like the counted arm above.
					fa.arms = append(fa.arms, fmt.Sprintf("%d => if (kind == .%s) { %s },", fld.ID, wireArrayKind(fld.Elem), alloc))
				}
			}
			if len(fa.arms) > 0 {
				all = append(all, fa)
			}
		case fkNestedNative:
			// A row's element id IS its index in the outer array (MESSAGE_SPEC
			// §5.1), so the row is PLACED at that index — never appended. Appending
			// was unreachable while every row was framed; the §2 interior-sparse
			// rule makes an omitted all-default row reachable, and an appending
			// collector then shifts every later row down by one. The outer array's
			// `maxcount` bounds the id (an id >= N is INVALID, §5.1/§7), which also
			// bounds the id-keyed gap-fill against an over-index amplification.
			inner := strings.TrimPrefix(fr.elemType, "[]const ")
			// One call does the whole reservation: sofab.arrays.reserveRow bounds
			// the row INDEX, then the row's own announced COUNT, then grows the
			// outer slice to id + 1 and sizes the row at exactly that count. The
			// order is the normative one (CORELIB_PLAN §7.2 item 8 / §6.2.1) and it
			// is the corelib's now, so this arm emits neither comparison.
			//
			// The two bounds are SEPARATE arguments because they bound different
			// things and can be governed by different rules: fr.cap bounds the row's
			// id in the outer array, fr.elemCap how many elements the row claims. An
			// inner array the schema counts inside an outer one it does not is the
			// mixed case, and the refusal below then has to sort the two verdicts
			// apart -- which it can do statically, since it knows both categories.
			idxBound, idxIsCap := g.arrayBound(fr.cap)
			cntBound, cntIsCap := g.arrayBound(fr.elemCap)
			// The refusal is what stays generated (arrayBound): an = 0 drops the
			// rejected array's elements, and the destination keeps the value it had
			// -- rejected, never clamped, and never half-filled.
			var refuse string
			switch {
			case idxIsCap == cntIsCap:
				refuse = fmt.Sprintf("catch { %s = true; self.an = 0; return; }", boundFlag(idxIsCap))
			default:
				refuse = "catch |e| { if (e == error.LimitExceeded) { self.lim = true; } else { self.inv = true; } self.an = 0; return; }"
			}
			// self.<idx> is bound only once the row exists. An allocation failure
			// inside reserveRow leaves the row (or the outer slice) short rather
			// than raising, which the element store's own `self.<idx> < len` guard
			// absorbs exactly as it absorbs a short destination anywhere else.
			reserve := "reserveRow"
			if isFloatElem(fr.elemKind) {
				reserve = "reserveRunRow" // left empty: putRun allocates the row
			}
			body := fmt.Sprintf("{ sofab.arrays.%s(%s, %s, %s, self.alloc, &(%s), id, count) %s; self.%s = id; }",
				reserve, inner, idxBound, cntBound, fr.path, refuse, fr.idx)
			// Same rule as the leaf arms: a row is grown and sized only for a
			// header whose element kind matches the one this row declares. A
			// contradicting header is skipped whole, so it must not grow the outer
			// slice nor size the row it would land in (generator#259).
			body = fmt.Sprintf("if (kind == .%s) %s", wireArrayKind(fr.elemKind), body)
			idUsed, countUsed = true, true
			all = append(all, frameArms{fr: fr, body: body})
		}
	}
	idParam, kindParam, countParam := "_", "_", "_"
	if idUsed {
		idParam = "id"
	}
	if countUsed {
		kindParam, countParam = "kind", "count" // every arm tests the kind first
	}
	// The §7.3 guard always reads kind and count, and reads id only when the
	// message has an integer array to disarm for (Zig rejects
	// an unused parameter, so a message without one keeps `_`).
	if arrSkip {
		kindParam, countParam = "kind", "count"
		if arraySkipUsesID(fs) {
			idParam = "id"
		}
	}
	// The §7.3 fill arm (generator#188) reads kind and count, and id whenever the
	// message has any integer array to arm for.
	use := visitorUseOf(fs)
	fillArm := use.intArray
	if fillArm {
		kindParam, countParam = "kind", "count"
		if arrayFillUsesID(fs) {
			idParam = "id"
		}
	}
	f.blank()
	f.line("    pub fn arrayBegin(self: *%s, %s: sofab.Id, %s: sofab.ArrayKind, %s: usize) void {", name, idParam, kindParam, countParam)
	if use.dynInt {
		f.line("        self.ai = 0;")
	}
	g.emitArraySkipArm(f, fs, arrSkip)
	g.emitArrayFillArm(f, fs, fillArm)
	if use.dyn() {
		f.line("        self.an = count;")
	}
	if len(all) > 0 {
		f.line("        switch (self.cur) {")
		for _, fa := range all {
			if fa.body != "" {
				f.line("            .%s => %s,", fa.fr.loc, fa.body)
				continue
			}
			f.line("            .%s => switch (id) {", fa.fr.loc)
			for _, arm := range fa.arms {
				f.line("                %s", arm)
			}
			f.line("                else => {},")
			f.line("            },")
		}
		f.line("            else => {},")
		f.line("        }")
	}
	f.line("    }")
}

// wireArrayKind is the corelib ArrayKind a native array element type is
// delivered under: integers (and bool, enum, bitfield) as .unsigned / .signed by
// signedness of the backing type, fp as .fp32 / .fp64 by element width.
//
// The fp kinds name the ELEMENT SUBTYPE, not merely "a fixlen array"
// (CORELIB_PLAN §4.8, generator#259 / Crucible F-0042). A fixlen array's count
// word precedes its fixlen_word, so a receiver that only learns "fixlen" cannot
// tell a contradicting fp64 array from a declared fp32 array's value, and would
// apply the declared field's schema bound to an array it must instead skip
// (MESSAGE_SPEC §7.3). corelib-zig fires arrayBegin past the fixlen_word and
// reports .fp32 / .fp64, so the id arm can key on the subtype.
func wireArrayKind(elem ir.Kind) string {
	switch {
	case elem == ir.KindFP32:
		return "fp32"
	case elem == ir.KindFP64:
		return "fp64"
	case isSignedElem(elem) || elem == ir.KindEnum:
		return "signed"
	default: // unsigned numeric, bool, bitfield
		return "unsigned"
	}
}

// emitSequence emits sequenceBegin/sequenceEnd: push the current location and
// descend. Wrapper-array fields reset their slice on entry (an explicit empty
// wrapper must override a non-empty value); struct/nested-array element frames
// grow their slice to id + 1 and descend into the element that id names.
func (g *gen) emitSequence(f *zfile, fs []frame, name string) {
	type frameArms struct {
		fr   frame
		arms []string
		body string
	}
	var all []frameArms
	idUsed := false
	for _, fr := range fs {
		switch fr.kind {
		case fkStruct:
			fa := frameArms{fr: fr}
			for _, fld := range fr.fields {
				switch {
				case (fld.Kind == ir.KindStruct || fld.Kind == ir.KindUnion) && fr.union:
					// A struct/union OPTION is selected at its sequence begin, so an
					// empty frame still holds it at its own default (§7.4.1). The
					// select is <opt>Mut(): it keeps an option already held, so a
					// re-opened frame continues its scope (§7.4) instead of restarting.
					fa.arms = append(fa.arms, fmt.Sprintf("%d => blk: { _ = %s.%s(); break :blk .%s; },", fld.ID, fr.path, optMut(fld.Name), locChild(fr.loc, fld.Name)))
				case fld.Kind == ir.KindStruct || fld.Kind == ir.KindUnion:
					fa.arms = append(fa.arms, fmt.Sprintf("%d => .%s,", fld.ID, locChild(fr.loc, fld.Name)))
				case fld.Kind == ir.KindArray && isWrapperElem(fld.Elem):
					// A wrapper-array option is selected by the same accessor, then
					// reset: the wrapper IS the value and a repeated one replaces it.
					acc := memberAcc(fr, fld)
					fa.arms = append(fa.arms, fmt.Sprintf("%d => blk: { %s = &.{}; break :blk .%s; },", fld.ID, acc, locChild(fr.loc, fld.Name)))
				}
			}
			if len(fa.arms) > 0 {
				idUsed = true
				all = append(all, fa)
			}
		case fkStructArr, fkArrArr:
			// The element id IS the array index (MESSAGE_SPEC §5.1), exactly as for
			// the string/blob leaf elements sofab.arrays.placeElem places: grow to
			// id + 1 — default-filling the gaps left by omitted elements — record
			// the index, and descend INTO that element. Appending would shorten the
			// array by the size of any interior id gap and would decode a REOPENED
			// id as a second element instead of merging into the first (§7.4), which
			// placement gives for free. A failed allocation drops the subtree.
			idUsed = true
			var b strings.Builder
			b.WriteString("blk: {\n")
			// sofab.arrays.reserveElem bounds the element INDEX and only then grows
			// the destination to id + 1, which is what bounds the gap-fill against
			// an over-index heap amplification (see arrayBound). Whichever of the
			// two rules governs, the comparison is the corelib's and `id + 1` is
			// never formed in front of it -- the enforcement point §6.2.1 names for
			// an array with no count header, and the rule's single implementation.
			//
			// It returns false ONLY on an allocation failure, so out of memory keeps
			// its own channel and both outcomes still drop the subtree: a refused
			// index leaves the container unextended, and a lower id delivered
			// afterwards still lands (CORELIB_PLAN §7.2 item 8).
			bound, isCap := g.arrayBound(fr.cap)
			fmt.Fprintf(&b, "                if (!(sofab.arrays.reserveElem(%s, %s, self.alloc, &(%s), id, %s) catch { %s = true; break :blk .dead; })) break :blk .dead;\n",
				fr.elemType, bound, fr.path, fr.elemFill, boundFlag(isCap))
			fmt.Fprintf(&b, "                self.%s = id;\n", fr.idx)
			// A WRAPPER ROW is RESET here, and a struct element is not
			// (generator#523). The element this frame descends into is itself an
			// ARRAY field for fkArrArr, so MESSAGE_SPEC §7.4 makes it the replacing
			// kind: the wrapper *is* the value, and a repeated element id replaces
			// it whole. `grow` only default-fills up TO the index, so a re-opened row
			// used to find the previous occurrence's elements still in place and
			// write on top of them -- measured on `matstr: array<array<string>>`
			// carrying element id 0 twice (["a","z"] then ["y"]) as [["y", "z"]]
			// where §7.4 wants [["y"]], and on array<array<array<u32>>> one level
			// down as [[[9], [3, 4]]] where it wants [[[9]]].
			//
			// fkStructArr keeps merging, which is the OTHER half of §7.4: a
			// re-opened sequence continues its scope, so children of an earlier
			// opening whose ids do not recur are retained. The two kinds share this
			// arm precisely because placement-at-id is what they have in common; the
			// reset is what they do not, so it is the one line keyed on the kind.
			//
			// `&.{}` rather than a free: this backend decodes into an arena
			// (CORELIB_PLAN §6.7.1, ARCHITECTURE §10) and the whole message is
			// released at once, which is exactly what the field-level wrapper reset
			// in the struct arm above already relies on.
			//
			// Order: after the grow, so the slot exists, and after the over-index
			// reject's `break`, so a refused element id cannot wipe a valid earlier
			// row -- the §7.3 interaction where a destructive reset placed in front
			// of the decision turns a loud failure into silent data loss.
			if fr.kind == fkArrArr {
				fmt.Fprintf(&b, "                sofab.arrays.at(%s, @as(usize, id)).* = &.{};\n", fr.path)
			}
			fmt.Fprintf(&b, "                break :blk .%s;\n", fr.elemLoc)
			b.WriteString("            }")
			all = append(all, frameArms{fr: fr, body: b.String()})
		}
	}
	// The string/blob payload binds. Emitted next to the callbacks that use them
	// so the whole chunk-boundary story sits in one place.
	//
	// Both are thin wrappers over sofab.PayloadAcc: the borrow/copy/stitch
	// decision and the cap comparison are the corelib's (ARCHITECTURE §8 -- a
	// helper every backend would otherwise re-emit belongs there), and what stays
	// here is only the mapping from its errors onto this decoder's sticky flags.
	f.blank()
	f.line("    /// Give a string/blob arm ONE contiguous payload, whatever the feed")
	f.line("    /// chunking was. Returns null while the payload is still incomplete.")
	f.line("    ///")
	f.line("    /// `borrow` is always false: NEITHER path hands a chunk window to a")
	f.line("    /// destination. Streaming cannot -- a payload completing inside the")
	f.line("    /// corelib's fixed, REUSED carry buffer is indistinguishable in the callback")
	f.line("    /// from one in the caller's chunk, and the next stitched item overwrites it.")
	f.line("    /// One-shot does not either, so that a decoded message never has a shorter")
	f.line("    /// life than the caller thinks: the copy is what lets the input buffer be")
	f.line("    /// reused, overwritten or freed the moment decode() returns.")
	f.line("    ///")
	f.line("    /// This is the SCHEMA-BOUNDED entry point. A `maxlen` is a validity bound and")
	f.line("    /// stays the caller's, decided on `total` before this call; a field the")
	f.line("    /// schema leaves unbounded goes through _takeCapped instead.")
	f.line("    fn _take(self: *%s, total: usize, offset: usize, chunk: []const u8) ?[]const u8 {", name)
	f.line("        return self.acc.take(self.alloc, total, offset, chunk, false) catch { self.inv = true; return null; };")
	f.line("    }")
	if g.msgLim {
		f.blank()
		f.line("    /// _take for a field the schema leaves unbounded, carrying this build's")
		f.line("    /// receiver cap. The comparison is against the ANNOUNCED length and runs")
		f.line("    /// before anything is taken -- ahead of the copy, ahead of the")
		f.line("    /// accumulator's append -- so an over-cap payload costs zero bytes, on")
		f.line("    /// every chunk of it rather than only the first.")
		f.line("    ///")
		f.line("    /// The two failures stay apart: LimitExceeded is the receiver refusing a")
		f.line("    /// well-formed length, a policy verdict; OutOfMemory is the allocator")
		f.line("    /// having no room for one that was accepted.")
		f.line("    fn _takeCapped(self: *%s, total: usize, offset: usize, chunk: []const u8, cap: usize) ?[]const u8 {", name)
		f.line("        return self.acc.takeCapped(self.alloc, total, offset, chunk, false, cap) catch |e| {")
		f.line("            switch (e) {")
		f.line("                error.LimitExceeded => self.lim = true,")
		f.line("                error.OutOfMemory => self.inv = true,")
		f.line("            }")
		f.line("            return null;")
		f.line("        };")
		f.line("    }")
	}

	idParam := "_"
	if idUsed {
		idParam = "id"
	}
	f.blank()
	f.line("    pub fn sequenceBegin(self: *%s, %s: sofab.Id) void {", name, idParam)
	f.line("        if (self.sp < self.stack.len) {")
	f.line("            self.stack[self.sp] = self.cur;")
	f.line("            self.sp += 1;")
	f.line("        }")
	if len(all) == 0 {
		// Nothing is declared as a sequence anywhere in this message, so every
		// sequence that arrives is unknown; the switch would carry only its else.
		f.line("        self.cur = .dead;")
		f.line("    }")
		f.blank()
		g.emitSequenceEnd(f, name)
		return
	}
	f.line("        self.cur = switch (self.cur) {")
	for _, fa := range all {
		if fa.body != "" {
			f.line("            .%s => %s,", fa.fr.loc, fa.body)
			continue
		}
		f.line("            .%s => switch (id) {", fa.fr.loc)
		for _, arm := range fa.arms {
			f.line("                %s", arm)
		}
		f.line("                else => .dead,")
		f.line("            },")
	}
	// The default arms are a SKIP, not "stay where you are". A sequence id the
	// schema does not declare in this scope -- an unknown id (§5.2/§4.9) or one
	// landing on a position declared as something else (§7.3) -- must be discarded
	// WHOLE, children included. Staying put let those children bind into the
	// enclosing scope (generator#268 / F-0044, generator#272 / F-0047). No depth
	// counter is needed: every begin pushes and every end pops, and a nested
	// sequence inside a dead subtree matches no arm either, so it stays .dead.
	f.line("            else => .dead,")
	f.line("        };")
	f.line("    }")
	f.blank()
	g.emitSequenceEnd(f, name)
}

func (g *gen) emitSequenceEnd(f *zfile, name string) {
	f.line("    pub fn sequenceEnd(self: *%s) void {", name)
	// Nothing to fill in on the way out: the wire count M IS a compact array's
	// length and the highest present element id IS a wrapper array's last index
	// (MESSAGE_SPEC §3/§5.1), so what arrived is the whole value. A declared
	// `maxcount: N` is a capacity — it bounds the elements (see the id guards in
	// sequenceBegin) and never adds any.
	f.line("        if (self.sp > 0) {")
	f.line("            self.sp -= 1;")
	f.line("            self.cur = self.stack[self.sp];")
	f.line("        } else {")
	f.line("            self.cur = .root;")
	f.line("        }")
	f.line("    }")
}
