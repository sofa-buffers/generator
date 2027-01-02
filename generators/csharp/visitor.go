package csharp

import (
	"fmt"
	"strings"

	"github.com/sofa-buffers/generator/internal/ir"
)

// frame is one location in the flat-visitor state machine: either an object
// scope (root / struct / union / array-element object, with fields) or an array
// scope (the wrapper sequence collecting elements of one array field into the
// List `path`). Array scopes cover every wrapper-sequence element kind:
// string/blob (primitive collectors), struct/union (element object descends via
// childLoc), and nested arrays (native inner collected in place, sequence inner
// descends via childLoc).
type frame struct {
	loc    string
	path   string
	fields []*ir.Field // object scope
	// utype is the C# type name of an object scope that is a UNION ("" for any
	// other scope): its fields are the options, and every store into one goes
	// through the union's property or mutable accessor, which is what selects the
	// option (MESSAGE_SPEC §7.4.1).
	utype string
	// array scope (fields == nil, isArr == true):
	isArr    bool
	elem     ir.Kind       // element kind of this array
	ref      *ir.TypeRef   // enum/bitfield/struct/union element
	items    *ir.ArrayElem // nested-array element descriptor
	childLoc string        // struct/union element or sequence-nested inner-array scope
	// cap is the wrapper array's schema count bound N (-1 == no count). N is a
	// CAPACITY, not a length: it never reaches the wire and never adds elements the
	// wire did not carry. All it does here is bound the array — a wrapper element id
	// >= N is a schema-bound violation (MESSAGE_SPEC §5.1/§7 — issue #142), rejected
	// as INVALID by corelib-cs's Seq before the List grows, which also bounds an over-index
	// heap-amplification fill.
	cap int64
	// emax is a string/blob element's schema maxlen L (-1 == no bound): an element
	// whose wire byte length exceeds L is malformed input, INVALID (MESSAGE_SPEC
	// §7.1), rejected at the length header before any bytes accumulate — never
	// truncated.
	emax int64
}

// capOf maps a schema count bound to a frame's cap: N when the array declares a
// count, -1 (unbounded) otherwise. N is a CAPACITY: the visitor uses it only to
// reject an out-of-range element id, never to size the result.
func capOf(hasCount bool, count int64) int64 {
	if hasCount {
		return count
	}
	return -1
}

// boundOf maps a schema maxlen presence+value to its bound: L when present, -1
// (unbounded) otherwise.
func boundOf(has bool, v int64) int64 {
	if has {
		return v
	}
	return -1
}

// seqCap renders the schema half of a wrapper array's index bound as the
// argument corelib-cs's Seq.PlaceElem / Seq.ReserveElem / Seq.ReserveRow /
// Seq.CheckIndex take: the schema `count`, or -1 where the schema declares none.
//
// A wrapper array carries no count HEADER: its elements are keyed by an
// unbounded varint index and the List grows to id + 1, so the index IS the
// array's length (MESSAGE_SPEC §5.1 -- two elements at id 0 and id 16383 are a
// 16384-slot List). A single over-index element is therefore an amplification
// vector by itself, and it is the INDEX that is bounded, before the List grows
// (CORELIB_PLAN §7.2 item 8). The corelib compares it against exactly one of two
// numbers, both passed in beside each other (ARCHITECTURE §9.5): a schema
// `maxcount: N` makes id >= N InvalidMessage (the bytes contradict the agreed
// schema), no count makes id >= MaxDynArrayCount LimitExceeded (the bytes are
// well formed and decode under a looser cap -- §6.2.1, never both, never
// folded). Generated code emits no index compare of its own.
func seqCap(fr frame) string { return fmt.Sprintf("%d", fr.cap) }

// seqCall renders one call into corelib-cs's Seq with the two index bounds
// appended. It is qualified: a schema type named `seq` would otherwise shadow the
// corelib class (the global::sofab.Utf8 precedent).
func seqCall(method, args string, fr frame) string {
	return fmt.Sprintf("global::sofab.Seq.%s(%s, %s, MaxDynArrayCount);", method, args, seqCap(fr))
}

func (g *gen) frames(m *ir.Message) []frame {
	var out []frame
	var walkObj func(loc, path string, fields []*ir.Field, utype string)
	var walkArr func(loc, list string, elem ir.Kind, ref *ir.TypeRef, items *ir.ArrayElem, cap, emax int64)

	walkObj = func(loc, path string, fields []*ir.Field, utype string) {
		out = append(out, frame{loc: loc, path: path, fields: fields, utype: utype})
		for _, fld := range fields {
			switch {
			case fld.Kind == ir.KindStruct || fld.Kind == ir.KindUnion:
				walkObj(locChild(loc, fld.Name), memberPath(path, fld, utype), fld.Ref.Target.Fields, g.unionTypeOf(fld.Kind, fld.Ref))
			case fld.Kind == ir.KindArray && seqArrayElem(fld.Elem):
				walkArr(locChild(loc, fld.Name), memberPath(path, fld, utype), fld.Elem, fld.ElemRef, fld.ElemItems, capOf(fld.HasCount, fld.Count), boundOf(fld.ElemMaxHas, fld.ElemMax))
			}
		}
	}

	// walkArr registers the array scope entered on SequenceBegin(field/index),
	// plus any child scope its elements descend into. cap is the array's schema
	// fixed-count bound (-1 == dynamic); emax is the string/blob element's schema
	// maxlen (-1 == unbounded), and `emax < 0` is what marks an element scope the
	// receiver cap governs -- one bound, read one way, rather than a second
	// boolean saying the same thing.
	walkArr = func(loc, list string, elem ir.Kind, ref *ir.TypeRef, items *ir.ArrayElem, cap, emax int64) {
		fr := frame{loc: loc, path: list, isArr: true, elem: elem, ref: ref, items: items, cap: cap, emax: emax}
		switch elem {
		case ir.KindStruct, ir.KindUnion:
			fr.childLoc = loc + "_e"
			out = append(out, fr)
			// The element id IS the array index (MESSAGE_SPEC §5.1), so the element
			// scope decodes into the element that id names — never into "the one just
			// appended" (generator#247). SequenceBegin records the id in this scope's
			// own index variable, which the whole child sub-tree's paths hang off.
			walkObj(fr.childLoc, elemAt(list, loc), ref.Target.Fields, g.unionTypeOf(elem, ref))
		case ir.KindArray:
			if seqArrayElem(items.Elem) {
				fr.childLoc = loc + "_e"
				out = append(out, fr)
				// Like the struct/union element above, a wrapper ROW is decoded into the
				// element its id names, never into "the one just appended": an interior
				// row equal to the element default is omitted by a conformant encoder
				// (§2), so an id gap is ordinary and appending would shift every later
				// row down by one.
				walkArr(fr.childLoc, elemAt(list, loc), items.Elem, items.ElemRef, items.ElemItems, capOf(items.HasCount, items.Count), boundOf(items.ElemMaxHas, items.ElemMax))
			} else {
				out = append(out, fr) // native inner rows collected in place
			}
		default: // string/blob
			out = append(out, fr)
		}
	}

	walkObj("Root", "m", m.Fields, "")
	return out
}

// unionTypeOf is the frame utype of an object scope of kind k: the union's C#
// type name, or "" for a struct.
func (g *gen) unionTypeOf(k ir.Kind, ref *ir.TypeRef) string {
	if k == ir.KindUnion {
		return g.typeName(ref.Key)
	}
	return ""
}

// widthThrow renders the §7.1 rejection for a store into a destination the
// schema declares with Kind k — and, for a composite kind, `ref` carries the
// rest of that declaration. "" when nothing reachable can breach the bound: the
// 64-bit kinds, whose range IS the accumulator, and the enum/bitfield
// declarations that imply one — an enum needing more than i32, a bitfield whose
// highest declared `pos` is 32 or above.
//
// What the schema declares is what binds, and every declaration binds a WIDTH
// (MESSAGE_SPEC §7.1, documentation#32): a `u8`/`u16`/`u32`/`i8`/`i16`/`i32`
// destination receiving a value outside its declared range is malformed input
// and fails the decode with InvalidMessage — never masked to the width by the
// `(byte)value` cast that follows, never kept. An `enum` and a `bitfield` bind
// the width their declaration IMPLIES (§1) — the smallest signed type holding
// every constant, the smallest unsigned type holding the highest `pos` — and
// declaredWidthCond answers for those.
//
// One clause serves every position. The scalar, struct-member, struct-array
// member and union-member stores are ONE arm per kind serving four positions
// (walkObj visits each scope, the arm text does not change), and the native
// array element and matrix row element carry the same clause, so a value the
// schema does not declare gets one verdict wherever it lands (generator#516).
//
// C# needs no negative-value term on the unsigned side: Unsigned delivers a
// `ulong`, so the comparison is already unsigned (unlike Java's `long`).
func widthThrow(k ir.Kind, ref *ir.TypeRef, name string) string {
	cond, what := widthCond(k), "width "+k.String()
	if cond == "" {
		cond, what = declaredWidthCond(k, ref), declaredWidthWhat(k)
	}
	if cond == "" {
		return ""
	}
	return fmt.Sprintf("if (%s) throw new global::sofab.SofabException(global::sofab.SofabError.InvalidMessage, \"%s: value outside declared %s\"); ", cond, name, what)
}

// widthCond is the declared-integer-width half of widthThrow's comparison.
func widthCond(k ir.Kind) string {
	lo, hi, ok := ir.NarrowRange(k)
	if !ok {
		return ""
	}
	if lo < 0 {
		return fmt.Sprintf("value < %d || value > %d", lo, hi)
	}
	return fmt.Sprintf("value > %d", hi)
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
// The comparison is the same shape widthCond emits for the plain integer of that
// width, and for the same reason: C# holds an enum in an `sbyte`/`short`/`int`
// and a bitfield in a `byte`/`ushort`/`uint` — exactly the implied width, which
// is why the guard MUST run on the RAW accumulator, ahead of the narrowing cast
// that would otherwise fold the over-width value into a representable one.
// Nothing here needs a mask: the bitfield arrives through Unsigned, as a `ulong`,
// so one unsigned comparison covers the whole bound (Java needs a mask there only
// because its carrier is signed and a u64 above 2^63 arrives negative).
func declaredWidthCond(k ir.Kind, ref *ir.TypeRef) string {
	switch k {
	case ir.KindEnum:
		lo, hi, ok := ir.EnumWidthRange(ref)
		if !ok {
			return ""
		}
		return fmt.Sprintf("value < %d || value > %d", lo, hi)
	case ir.KindBitfield:
		hi, ok := ir.BitfieldWidthMax(ref)
		if !ok {
			return ""
		}
		return fmt.Sprintf("value > %d", hi)
	}
	return ""
}

// declaredWidthWhat names the breached declaration in the exception message, so
// the message says which declaration implied the width that was breached.
func declaredWidthWhat(k ir.Kind) string {
	if k == ir.KindEnum {
		return "enum width"
	}
	return "bitfield width"
}

// primFill is the statement filling the next slot of the primitive array field
// `target`. ArrayBegin allocated it at exactly the WIRE count M — M IS the array's
// length (MESSAGE_SPEC §3), and it was bounded there against the schema capacity
// or the configured cap before the allocation (ARCHITECTURE §9.5, shape A) — so
// the elements land in place: nothing to grow into, nothing to fill in behind them.
//
// `guard` is the element's §7.1 width rejection (widthThrow), placed AFTER
// fillGuard and never before it: an over-width scalar at an array id with no
// ArrayBegin in front of it is a §7.3 skip, not an INVALID.
func primFill(target string, fld *ir.Field, guard, rhs string) string {
	return fillGuard + guard + fmt.Sprintf("%s[ai++] = %s;", target, rhs)
}

// fillGuard fronts every native-array fill arm (generator#188): the fill runs
// only while ArrayBegin has this array armed (afill > 0). A bare scalar delivered
// at an array id arrives with afill == 0 — no ArrayBegin preceded it — so it
// breaks out of the (cur, id) switch and is skipped like an unknown id, the
// mirror of the askip guard that skips an array at a scalar id (MESSAGE_SPEC §7.3).
const fillGuard = "if (afill == 0) break; afill--; "

// nativeListFill is the statement filling the next slot of a native List<T>
// array field `target` — the boolean array, the one native element kind with no
// shared width to put it in a primitive array (cf. primArrayElem). It appends,
// with or without a declared `maxcount: N`: the wire count M IS the array's length
// (MESSAGE_SPEC §3), so the M elements that arrived are the whole value and a
// capacity N never adds any behind them.
func nativeListFill(target, guard, rhs string) string {
	return fillGuard + guard + fmt.Sprintf("%s.Add(%s);", target, rhs)
}

// reserveRow is the statement that reserves a decoded ROW of a nested array (an
// array whose elements are themselves arrays) at the index its element id names
// and latches that index for the row's own callbacks. Seq.ReserveRow bounds the
// id first, then grows the outer List with empty rows so an id GAP decodes as an
// empty row instead of shifting every later row down by one: an interior row
// equal to the element default (the empty row) is omitted by a conformant
// encoder (MESSAGE_SPEC §2), and only the LAST row is guaranteed present. A
// re-opened id is emptied in place: an array wrapper IS the array's value and is
// replaced whole, not merged (§7.4).
func (g *gen) reserveRow(fr frame) string {
	return seqCall("ReserveRow", fr.path+", id", fr) + fmt.Sprintf(" %s = id; ", ixVar(fr.loc))
}

// hasSeqFrame reports whether the message has a wrapper-array or matrix frame --
// any frame whose element reaches a Seq call and so names MaxDynArrayCount.
func hasSeqFrame(fs []frame) bool {
	for _, fr := range fs {
		if fr.isArr {
			return true
		}
	}
	return false
}

// payloadCapArms builds the (scope, id) arms of the String/Blob callback's
// single dispatch: they resolve the DESTINATION and carry the bound that governs
// it into the PayloadAcc call that follows.
//
// One switch, two jobs, because both answer the same question -- *what is this
// (scope, id), and what is it read under?*
//
//   - Destination. An id this scope does not declare gets no arm, so the
//     `default: return` skips it before a byte is buffered, decoded or checked.
//     That is what makes a skip a true skip (CORELIB_PLAN §6.4.5, generator#257)
//     and it is also the MESSAGE_SPEC §7.3 tag test: a payload whose wire type
//     contradicts the declared one arrives at an id this callback does not bind
//     and leaves here -- ahead of everything below, so a skipped field is never
//     bounded and never capped (§6.2.1, "a skipped field is never capped").
//   - Bound. `_cap` is the number PayloadAcc compares `total` against. For a
//     schema-unbounded field it is the configured max_dyn_* constant; for a
//     bounded one it is that field's own `maxlen`, under which the corelib's
//     comparison can no longer fire -- FixlenBegin already threw InvalidMessage
//     at the LENGTH WORD for anything above it, and that throw ends the decode,
//     so this callback is not even entered (#594). No arm restates the schema
//     bound: its category is INVALID, not LimitExceeded (CORELIB_PLAN §6.3), and
//     it has one comparison, at the length word.
//
// Why the cap travels rather than being compared here: §6.2.1 fixes the
// PROVENANCE of the number (generated code's, always) separately from the SITE of
// the comparison ("a corelib MAY take a limit as an argument and perform the
// check itself, and a port that does is conformant"). PayloadAcc.String/.Blob is
// a call this callback already makes, with `total` in hand and before a byte is
// taken, so the compare folds in beside a bound test already on the path instead
// of standing as a branch in front of it. The number stays this layer's: passed
// per call, retained nowhere, and with no omitted-argument spelling of
// "unlimited" -- the parameter is required (corelib-cs#101).
func (g *gen) payloadCapArms(fs []frame, kind ir.Kind, constName string) []string {
	var arms []string
	bounded := func(loc, id string, max int64) string {
		return fmt.Sprintf("            case (%s, %s): _cap = %d; break;", loc, id, max)
	}
	for _, fr := range fs {
		if fr.isArr {
			if fr.elem != kind {
				continue
			}
			if fr.emax >= 0 {
				arms = append(arms, bounded(fr.loc, "_", fr.emax))
			} else {
				arms = append(arms, fmt.Sprintf("            case (%s, _): _cap = %s; break;", fr.loc, constName))
			}
			continue
		}
		for _, fld := range fr.fields {
			if fld.Kind != kind {
				continue
			}
			if fld.HasMaxlen {
				arms = append(arms, bounded(fr.loc, fmt.Sprintf("%d", fld.ID), fld.Maxlen))
			} else {
				arms = append(arms, fmt.Sprintf("            case (%s, %d): _cap = %s; break;", fr.loc, fld.ID, constName))
			}
		}
	}
	return arms
}

// emitPayloadDispatch writes the arms payloadCapArms built as the one switch at
// the top of the String/Blob callback.
func (g *gen) emitPayloadDispatch(f *cfile, arms []string) {
	f.line("        // Destination and the bound it is read under, resolved in one dispatch.")
	f.line("        // An id this scope does not declare leaves at `default` -- before a byte is")
	f.line("        // buffered and before any bound applies, which is the S7.3 skip and is")
	f.line("        // why a skipped field is never capped. _cap is what PayloadAcc measures")
	f.line("        // `total` against below: the configured receiver cap, or the field's own")
	f.line("        // schema maxlen, which FixlenBegin already enforced at the LENGTH WORD.")
	f.line("        long _cap;")
	f.line("        switch ((cur, id)) {")
	for _, a := range arms {
		f.line("%s", a)
	}
	f.line("            default: return;")
	f.line("        }")
}

// capLive reports whether this message reaches a schema-unbounded field of the
// given kind -- the only fields a max_dyn_* constant is emitted for and passed
// on. Derived from the same frames the arms are, so the constant and the arms
// referencing it can never disagree.
func (g *gen) capLive(fs []frame, kind ir.Kind) bool {
	for _, fr := range fs {
		if fr.isArr {
			if fr.elem == kind && fr.emax < 0 {
				return true
			}
			continue
		}
		for _, fld := range fr.fields {
			if fld.Kind == kind && !fld.HasMaxlen {
				return true
			}
		}
	}
	return false
}

// hasPayloadDest reports whether this message materializes a `string` or a
// `blob` anywhere — the only reason a visitor holds a PayloadAcc. A message with
// neither skips every payload the decoder delivers, so both callbacks have empty
// bodies and the accumulator would be a field nothing reads.
func hasPayloadDest(fs []frame) bool {
	for _, fr := range fs {
		if fr.isArr {
			if fr.elem == ir.KindString || fr.elem == ir.KindBlob {
				return true
			}
			continue
		}
		for _, fld := range fr.fields {
			if fld.Kind == ir.KindString || fld.Kind == ir.KindBlob {
				return true
			}
		}
	}
	return false
}

// emitStringCb writes the String visitor callback. Single-shot: when the whole
// payload arrives in one chunk, decode straight from the contiguous input slice;
// the per-byte List<byte> accumulator is only the fallback for a genuinely split
// payload.
//
// A message that declares no string at all still gets the callback — the Visitor
// interface declares it, and the corelib still delivers string fields to a
// message that has none — but its body is EMPTY. Every string reaching it is by
// definition skipped, and an empty body is what skipping means: decoding one
// only to drop it would validate a payload nobody reads, which is what
// CORELIB_PLAN §6.4 forbids (generator#257).
func (g *gen) emitStringCb(f *cfile, fs []frame) {
	g.emitFixlenBegin(f, fs)

	f.line("    public void String(int id, int total, int offset, byte[] data, int chunkOffset, int chunkLength) {")
	defer f.line("    }")

	arms := g.payloadCapArms(fs, ir.KindString, "MaxDynStringLen")
	if len(arms) == 0 {
		f.line("        // No field of this message is a string, so every string payload the")
		f.line("        // decoder delivers is skipped whole -- its bytes are never inspected.")
		return
	}
	g.emitPayloadDispatch(f, arms)
	// PayloadAcc.String reassembles a split payload and validates the UTF-8 once,
	// on the complete value -- a multi-byte sequence split across a feed is a
	// well-formed prefix, not a defect (CORELIB_PLAN §6.4). It also compares
	// `total` against _cap before it takes a byte (§6.2.1, corelib-cs#101).
	// The payload that arrives whole -- the common case -- is decoded here, with
	// the same cap check and the same Utf8.Decode PayloadAcc.String runs for it,
	// so the accumulator is only created for a payload actually split across
	// feeds (one allocation per decode saved). Utf8 is qualified: it is new to
	// generated code, and a schema type named `utf8` would otherwise shadow it.
	f.line("        string _s;")
	f.line("        if (offset == 0 && chunkLength >= total) { %s_s = global::sofab.Utf8.Decode(data, chunkOffset, total); }", wholeCapCheck(arms, ir.KindString, "MaxDynStringLen"))
	f.line("        else _s = (pay ??= new global::sofab.PayloadAcc()).String(total, offset, data, chunkOffset, chunkLength, _cap);")
	f.line("        if (_s == null) return;   // payload incomplete: more chunks to come")
	f.line("        switch ((cur, id)) {")
	for _, fr := range fs {
		if fr.isArr {
			if fr.elem == ir.KindString {
				// Elements are keyed by index id (MESSAGE_SPEC S2): a default (empty)
				// element is omitted on the wire, so place each value at its id and
				// grow the list, filling any gap with the element default ("").
				// Seq.PlaceElem bounds the index before it grows the list.
				f.line("            case (%s, _): %s break;", fr.loc, seqCall("PlaceElem", fr.path+", id, \"\", _s", fr))
			}
			continue
		}
		for _, fld := range fr.fields {
			if fld.Kind == ir.KindString {
				f.line("            case (%s, %d): %s = _s; break;", fr.loc, fld.ID, memberRef(fr.path, fld, fr.utype))
			}
		}
	}
	f.line("        }")
}

// emitBlobCb writes the Blob visitor callback: the twin of emitStringCb minus
// the UTF-8 validation, destination gate included.
//
// The gate used to be String-only, on the reasoning that a blob carries no
// encoding and so has nothing to validate -- but validation was never the only
// thing behind it. A blob at a (loc, id) this message does not bind was still
// handed to PayloadAcc.Blob, which sizes a byte[] from the wire `total` and
// copies the payload into it; only then did the switch below find no arm and
// drop it. A 1 MiB blob at an unknown id therefore cost 1 MiB of heap for a
// field nobody reads: a payload MATERIALIZED where MESSAGE_SPEC §7.3 says the
// bytes are walked over, and storage sized from the wire for a value that is
// never delivered (CORELIB_PLAN §6.2.1, §6.6, §6.7.2). Kotlin has gated both
// callbacks since it was written; this is C# catching up.
//
// Resolving the destination first is also what keeps the receiver cap off a
// skipped blob: the arm that binds an id is the arm that names its `_cap`, so an
// id with no arm is measured against nothing at all (CORELIB_PLAN §6.2.1, "a
// skipped field is never capped").
//
// A message with no blob field at all binds nothing anywhere, so its body is
// empty rather than guarded -- an empty body IS the skip.
func (g *gen) emitBlobCb(f *cfile, fs []frame) {
	f.line("    public void Blob(int id, int total, int offset, byte[] data, int chunkOffset, int chunkLength) {")
	defer f.line("    }")

	arms := g.payloadCapArms(fs, ir.KindBlob, "MaxDynBlobLen")
	if len(arms) == 0 {
		f.line("        // No field of this message is a blob, so every blob payload the decoder")
		f.line("        // delivers is skipped whole -- its bytes are never copied out.")
		return
	}
	g.emitPayloadDispatch(f, arms)
	// PayloadAcc.Blob reassembles a split payload and hands back a copy the caller
	// owns; it compares `total` against _cap before it takes a byte, at the length
	// header, ahead of the allocation the cap exists to prevent (§6.2.1).
	// Whole-payload fast path, as in emitStringCb: PayloadAcc.Blob's own
	// one-chunk branch (cap check, exact-size copy), inline, so the accumulator
	// exists only for a split payload.
	f.line("        byte[] _b;")
	f.line("        if (offset == 0 && chunkLength >= total) { %s_b = new byte[total]; global::System.Array.Copy(data, chunkOffset, _b, 0, total); }", wholeCapCheck(arms, ir.KindBlob, "MaxDynBlobLen"))
	f.line("        else _b = (pay ??= new global::sofab.PayloadAcc()).Blob(total, offset, data, chunkOffset, chunkLength, _cap);")
	f.line("        if (_b == null) return;   // payload incomplete: more chunks to come")
	f.line("        switch ((cur, id)) {")
	for _, fr := range fs {
		if fr.isArr {
			if fr.elem == ir.KindBlob {
				// Elements are keyed by index id (MESSAGE_SPEC S2): a default (empty)
				// element is omitted on the wire, so place each value at its id and
				// grow the list, filling any gap with the element default (empty bytes).
				f.line("            case (%s, _): %s break;", fr.loc, seqCall("PlaceElem", fr.path+", id, global::System.Array.Empty<byte>(), _b", fr))
			}
			continue
		}
		for _, fld := range fr.fields {
			if fld.Kind == ir.KindBlob {
				f.line("            case (%s, %d): %s = _b; break;", fr.loc, fld.ID, memberRef(fr.path, fld, fr.utype))
			}
		}
	}
	f.line("        }")
}

// wholeCapCheck is the receiver-cap call the inline whole-payload path of the
// String/Blob callback makes before it takes a byte: the check PayloadAcc runs at
// the top of String/Blob, applied to `_cap` (§6.2.1). It is emitted only when
// some arm hands over the configured constant. Where every destination is
// schema-bounded, `_cap` is always the maxlen that arm has just enforced, so the
// comparison could never fire -- and §6.2.1 keeps the cap off a field the schema
// bounds, so it is not written there at all.
func wholeCapCheck(arms []string, kind ir.Kind, constName string) string {
	for _, a := range arms {
		if strings.Contains(a, "_cap = "+constName+";") {
			if kind == ir.KindBlob {
				return "global::sofab.PayloadAcc.CheckBlobLength(total, _cap); "
			}
			return "global::sofab.PayloadAcc.CheckStringLength(total, _cap); "
		}
	}
	return ""
}

// emitFixlenBegin latches every schema bound a fixlen field's LENGTH WORD already
// decides, at that word (CORELIB_PLAN §5.2, generator#267).
//
// The bounds are not new -- a scalar/element `maxlen` and a wrapper element's
// `id >= count` were both already rejected -- but in the PAYLOAD callback, which
// only fires once payload bytes arrive. A message truncated immediately after the
// length word never reached them and reported INCOMPLETE, while the same bytes
// read whole are INVALID; §5.2 makes INVALID dominate INCOMPLETE because the
// violation is already established by the bytes seen. corelib-cs#53 added the
// hook.
//
// Every guard sits inside the DECLARED-subtype test: the hook fires for whatever
// subtype arrived at a field id, and a contradicting one is a §7.3 skip rather
// than this field's length (#224/#259, one position over).
//
// This is the ONLY place a schema maxlen is compared in generated C#. The
// payload callbacks used to repeat it; they no longer do (#594). The repeat was
// unreachable -- this hook throws, which ends the decode, so String()/Blob() are
// never entered for a length word it refused -- and ARCHITECTURE §8 does not
// count a second copy at the call site as defence in depth.
func (g *gen) emitFixlenBegin(f *cfile, fs []frame) {
	str := g.fixlenBeginArms(fs, ir.KindString, "string length", g.capConst(fs, ir.KindString))
	blob := g.fixlenBeginArms(fs, ir.KindBlob, "blob length", g.capConst(fs, ir.KindBlob))
	if len(str) == 0 && len(blob) == 0 {
		return
	}
	f.line("    public void FixlenBegin(int id, global::sofab.FixlenType subtype, int total) {")
	f.line("        // Decided at the LENGTH WORD, not once payload bytes arrive: a message")
	f.line("        // that ends right after this word reaches no payload callback at all, and")
	f.line("        // both verdicts outrank the Incomplete it would otherwise report -- a")
	f.line("        // schema maxlen because S5.2 makes INVALID dominate, a receiver cap")
	f.line("        // because S6.2.1 puts it \"at the count/length header, before the")
	f.line("        // allocation it is meant to prevent\" and S6.3 makes the refusal terminal.")
	f.line("        // The subtype test is S7.3 -- a contradicting fixlen kind at this id is a")
	f.line("        // SKIPPED field, not this field's length, and a skipped field is never")
	f.line("        // capped.")
	for _, a := range []struct {
		variant string
		arms    []string
	}{{"String", str}, {"Blob", blob}} {
		if len(a.arms) == 0 {
			continue
		}
		f.line("        if (subtype == global::sofab.FixlenType.%s) {", a.variant)
		f.line("            switch ((cur, id)) {")
		for _, arm := range a.arms {
			f.line("%s", arm)
		}
		f.line("            }")
		f.line("        }")
	}
	f.line("    }")
	f.blank()
}

// capConst names the constant carrying a kind's receiver cap, or "" where this
// project configured none that is live for this message -- read off the same
// frames the payload dispatch reads, so the declaration and its references
// cannot disagree (the generator#387 liveness bug).
func (g *gen) capConst(fs []frame, kind ir.Kind) string {
	switch {
	case kind == ir.KindString && g.limits.stringHas && g.capLive(fs, ir.KindString):
		return "MaxDynStringLen"
	case kind == ir.KindBlob && g.limits.blobHas && g.capLive(fs, ir.KindBlob):
		return "MaxDynBlobLen"
	}
	return ""
}

// capCheck renders the §6.2.1 receiver-cap comparison AT THE LENGTH WORD: the
// corelib's own check, reached on its own rather than through a payload chunk.
//
// It is the same routine PayloadAcc.String/.Blob run at the top of themselves,
// so this is one implementation of the rule applied at two points, not two
// implementations of it -- what §6.2.1 forbids ("one implementation, wherever it
// runs") is a second copy in another layer, and this layer states the number and
// makes the call, as it already did.
func capCheck(kind ir.Kind, constName string) string {
	if kind == ir.KindBlob {
		return fmt.Sprintf("global::sofab.PayloadAcc.CheckBlobLength(total, %s);", constName)
	}
	return fmt.Sprintf("global::sofab.PayloadAcc.CheckStringLength(total, %s);", constName)
}

// fixlenBeginArms builds the (scope, id) arms for one fixlen subtype. A wrapper
// element carries its array's over-index bound AND its element bound, in that
// order: an element that is not this array's element at all must not have its
// length measured against the element bound. The index bound is the corelib's
// (Seq.CheckIndex, both numbers passed in), so every wrapper element of this
// kind gets an arm; the element-length half stays here when it is a schema
// maxlen and is PayloadAcc's when it is the receiver cap.
//
// Which bound a destination gets is §6.2.1's exclusivity rule, and it settles the
// CATEGORY with the number: a schema `maxlen` is a statement about validity, so
// its breach is InvalidMessage and it is thrown here; a schema-unbounded field is
// governed by the receiver's configured cap, whose breach is LimitExceeded and
// which the corelib call compares. Never both on one field, and never one
// answering in the other's category.
//
// constName is "" for a kind this message has no live cap for; those destinations
// get no arm rather than an arm naming a constant that was never declared.
func (g *gen) fixlenBeginArms(fs []frame, kind ir.Kind, what, constName string) []string {
	var arms []string
	for _, fr := range fs {
		if fr.isArr {
			elemCapped := constName != "" && fr.emax < 0
			if fr.elem == kind {
				body := seqCall("CheckIndex", "id", fr) + " "
				switch {
				case fr.emax >= 0:
					body += fmt.Sprintf("if (total > %d) throw new global::sofab.SofabException(global::sofab.SofabError.InvalidMessage, \"%s element: %s above schema maxlen %d\"); ", fr.emax, fr.loc, what, fr.emax)
				case elemCapped:
					body += capCheck(kind, constName) + " "
				}
				arms = append(arms, fmt.Sprintf("            case (%s, _): %sbreak;", fr.loc, body))
			}
			continue
		}
		for _, fld := range fr.fields {
			if fld.Kind != kind {
				continue
			}
			switch {
			case fld.HasMaxlen:
				arms = append(arms, fmt.Sprintf("            case (%s, %d): if (total > %d) throw new global::sofab.SofabException(global::sofab.SofabError.InvalidMessage, \"%s: %s above schema maxlen %d\"); break;", fr.loc, fld.ID, fld.Maxlen, fld.Name, what, fld.Maxlen))
			case constName != "":
				arms = append(arms, fmt.Sprintf("            case (%s, %d): %s break;", fr.loc, fld.ID, capCheck(kind, constName)))
			}
		}
	}
	return arms
}

// emitArraySkipGuard prepends the S7.3 discard clause to Unsigned()/Signed()
// (generator#183) and Fp32()/Fp64() (generator#193). corelib-cs delivers an
// array element-by-element through the very callback a lone scalar uses, so a
// field id declared as a SCALAR that receives an ARRAY header (integer arrays via
// Unsigned/Signed, fp arrays via Fp32/Fp64) would otherwise store the elements —
// the one wire-type contradiction the (cur, id) dispatch cannot
// detect on its own. ArrayBegin arms askip with the announced element count;
// here they are discarded one by one, which self-terminates without an
// array-end callback and works across feed chunk boundaries (askip lives on
// the visitor).
func (g *gen) emitArraySkipGuard(f *cfile) {
	f.line("        if (askip > 0) { askip--; return; }   // discard a contradictory array at a scalar id")
}

// emitArraySkipArm arms the S7.3 discard counter in ArrayBegin (generator#183,
// extended to fp by generator#193). Every array kind whose elements land in a
// callback a scalar shares is armed: integers land in Unsigned()/Signed(), fp
// lands in Fp32()/Fp64(). Every (scope, id) that genuinely declares a native
// array of that element kind — plus every nested native-inner-array scope, whose
// rows arrive as ArrayBegin(index) — disarms it (=> 0), so a legitimate array
// stores normally; everything else (a scalar-declared id, an unknown id, a
// wrapper-sequence id) discards exactly `count` elements, after which a real
// scalar at the same id still decodes. Mirrors emitArrayFillArm.
//
// One arm per wire ArrayKind, and each arm disarms ONLY where the declared
// element type maps to that very kind (generator#254): Unsigned covers
// u*/boolean/bitfield, Signed covers i*/enum, Fp32 covers fp32 and Fp64 covers
// fp64. Folding Unsigned and Signed into one arm let an array-signed header at an
// unsigned-declared array id disarm the counter, i.e. decode a header S7.3 says
// to skip; folding fp32 and fp64 into one "fixlen" arm did the same for the two
// fixlen subtypes (generator#259).
func (g *gen) emitArraySkipArm(f *cfile, fs []frame) {
	arm := func(pat string, want func(ir.Kind) bool) {
		f.line("            %s => (cur, id) switch {", pat)
		for _, fr := range fs {
			if fr.isArr {
				if fr.elem == ir.KindArray && want(fr.items.Elem) {
					f.line("                (%s, _) => 0,", fr.loc)
				}
				continue
			}
			for _, fld := range fr.fields {
				if fld.Kind == ir.KindArray && want(fld.Elem) {
					f.line("                (%s, %d) => 0,", fr.loc, fld.ID)
				}
			}
		}
		f.line("                _ => count,")
		f.line("            },")
	}
	f.line("        // An array header at an id that does not declare a native array of the")
	f.line("        // matching element kind is a wire-type contradiction: discard its")
	f.line("        // `count` elements, exactly as an unknown id would be skipped.")
	f.line("        askip = kind switch {")
	arm("global::sofab.ArrayKind.Unsigned", unsignedArrayElem)
	arm("global::sofab.ArrayKind.Signed", signedArrayElem)
	// The fixlen SUBTYPE (fp32 vs fp64) IS visible in this hook: the corelib reads
	// the fixlen_word before announcing the array (CORELIB_PLAN §4.8), so an fp64
	// header arriving at an fp32-declared id lands in the Fp64 arm, matches nothing
	// there and arms the discard counter — the subtype contradiction is a §7.3 skip
	// decided here, not downstream (generator#259).
	arm("global::sofab.ArrayKind.Fp32", fp32ArrayElem)
	arm("global::sofab.ArrayKind.Fp64", fp64ArrayElem)
	f.line("            _ => 0,")
	f.line("        };")
}

// emitArrayFillArm arms the S7.3 fill counter in ArrayBegin (generator#188), the
// mirror of emitArraySkipArm. It is armed at a legitimate native-array position
// whose declared element kind matches the array kind on the wire — integer arrays
// under Unsigned/Signed, fp32 arrays under Fp32 and fp64 arrays under Fp64 — and
// stays 0 everywhere else, so a bare scalar delivered at an array id (no
// ArrayBegin, afill == 0) falls through its fill arm and is skipped. Every native
// element kind is covered because both the integer fills (Unsigned/Signed) and
// the fp fills (Fp32/Fp64) are gated.
func (g *gen) emitArrayFillArm(f *cfile, fs []frame) {
	arm := func(pat string, want func(ir.Kind) bool) {
		f.line("            %s => (cur, id) switch {", pat)
		for _, fr := range fs {
			if fr.isArr {
				if fr.elem == ir.KindArray && want(fr.items.Elem) {
					f.line("                (%s, _) => count,", fr.loc)
				}
				continue
			}
			for _, fld := range fr.fields {
				if fld.Kind == ir.KindArray && want(fld.Elem) {
					f.line("                (%s, %d) => count,", fr.loc, fld.ID)
				}
			}
		}
		f.line("                _ => 0,")
		f.line("            },")
	}
	f.line("        afill = kind switch {")
	// One arm per wire ArrayKind, exactly complementary to emitArraySkipArm: a
	// header whose kind is not the one the declared element maps to arms the skip
	// counter, never a fill (generator#254, extended to the two fixlen subtypes by
	// generator#259).
	arm("global::sofab.ArrayKind.Unsigned", unsignedArrayElem)
	arm("global::sofab.ArrayKind.Signed", signedArrayElem)
	arm("global::sofab.ArrayKind.Fp32", fp32ArrayElem)
	arm("global::sofab.ArrayKind.Fp64", fp64ArrayElem)
	f.line("            _ => 0,")
	f.line("        };")
}

func (g *gen) emitVisitor(f *cfile, name, vis string, fields []*ir.Field) {
	fs := g.frames(&ir.Message{Name: name, Fields: fields})
	// A configured max_dyn_* cap is live only when this message actually has a
	// schema-unbounded field of that kind — otherwise it is inert and no
	// constant or guard is emitted (generator#102).
	//
	// The string and blob caps read that liveness off the FRAMES rather than off
	// ir.Bounds, because the payload dispatch now names the constant from an arm
	// built out of the same walk: deriving the declaration and its references from
	// one source is what keeps them from disagreeing (the generator#387 liveness
	// bug, one shape over — there the constant was missing and the generated
	// source did not compile, which no substring assertion sees).
	b := ir.Bounds(fields)
	limArr := g.limits.arrayHas && b.HasDynArray
	// Every wrapper-array call into Seq (PlaceElem, ReserveElem, ReserveRow,
	// CheckIndex) states the receiver cap beside the schema count, including where
	// the count makes it inert: the argument is required and there is nothing for
	// the corelib to fall back to (§6.2.1). So a message with any wrapper frame
	// declares the constant even when the schema counts every array.
	seqArr := g.limits.arrayHas && hasSeqFrame(fs)
	limStr := g.limits.stringHas && g.capLive(fs, ir.KindString)
	limBlob := g.limits.blobHas && g.capLive(fs, ir.KindBlob)

	f.line("internal sealed class %s : global::sofab.IVisitor {", vis)
	f.line("    private readonly %s m;", name)
	f.line("    private int cur = 0;")
	// The SKIPPED-SUBTREE scope. SequenceBegin moves here for any (scope, id) the
	// schema does not declare, and every callback dispatches on (cur, id) with a
	// case per real scope -- so nothing matches while cur is _DEAD and the whole
	// subtree is discarded, children included (generator#268 / #272).
	f.line("    private const int _DEAD = -1;")
	// The fill index and the fill counter exist only for a message that has
	// something to fill: a visitor with neither reads them nowhere, and a field
	// that is written but never read is a compiler warning (CS0414) in a file the
	// consumer must not edit -- fatal under TreatWarningsAsErrors.
	primArr, nativeFill := hasPrimArray(fs), hasNativeFill(fs)
	if primArr {
		f.line("    private int ai = 0;                // index into the primitive array currently being filled")
	}
	// S7.3 array-vs-scalar skip counter (generator#183): an integer array whose id
	// is declared as a SCALAR is a wire-type contradiction and must be skipped like
	// an unknown id. corelib-cs delivers array elements through the same
	// Unsigned()/Signed() callbacks a lone scalar uses, so the (cur, id) dispatch
	// alone cannot tell them apart; ArrayBegin arms this with the announced element
	// count and the callbacks discard exactly that many.
	f.line("    private int askip = 0;             // elements left to discard from a wire-type-contradictory array")
	// S7.3 mirror (generator#188): a bare scalar at an array id would land in the
	// array-fill arm and be stored as element 0. ArrayBegin arms this with the
	// element count at legitimate native-array positions; a fill arm runs only
	// while it is positive, so an unarmed bare scalar (afill == 0) is skipped.
	if nativeFill {
		f.line("    private int afill = 0;             // elements still expected by an armed native-array fill (S7.3)")
	}
	// A message without a nested scope only ever stacks sequences it does not know,
	// so it starts with room for one and grows if such a sequence nests: every
	// decode allocates and zeroes this array.
	stk := 16
	if len(fs) == 1 {
		stk = 1
	}
	f.line("    private int[] stk = new int[%d];   // sequence scope stack (unboxed, was Stack<int>)", stk)
	f.line("    private int sp = 0;")
	if hasPayloadDest(fs) {
		f.line("    private global::sofab.PayloadAcc pay;            // lazy: only a string/blob payload split across feeds needs it")
	}
	f.line("    public %s(%s msg) { m = msg; }", vis, name)
	for i, fr := range fs {
		f.line("    private const int %s = %d;", fr.loc, i)
	}
	// One element-index latch per struct/union or nested-array scope
	// (generator#247): the element id IS the array index (MESSAGE_SPEC §5.1), and
	// the element's own callbacks arrive after SequenceBegin/ArrayBegin has placed
	// it, so the id is held here for the element's paths to address.
	for _, fr := range fs {
		if fr.isArr && (fr.elem == ir.KindStruct || fr.elem == ir.KindUnion || fr.elem == ir.KindArray) {
			f.line("    private int %s = 0;   // element index this array scope decodes into", ixVar(fr.loc))
		}
	}
	if limArr || seqArr || limStr || limBlob {
		// Receiver-side decode limits (generator#102): configured caps on the
		// fields the schema leaves unbounded (array without maxcount, string/blob
		// without maxlen). Exceeding a cap fails decode with LimitExceeded at
		// the count/total header, before any allocation.
		f.line("    // Receiver-side decode limits: caps on schema-unbounded")
		f.line("    // fields only; exceeding one throws SofabError.LimitExceeded.")
		if limArr || seqArr {
			f.line("    private const long MaxDynArrayCount = %d;", g.limits.arrayCount)
		}
		if limStr {
			f.line("    private const long MaxDynStringLen = %d;", g.limits.stringLen)
		}
		if limBlob {
			f.line("    private const long MaxDynBlobLen = %d;", g.limits.blobLen)
		}
	}
	f.blank()

	// Unsigned: u*/bitfield scalars, bool, unsigned array elements (numeric/
	// boolean/bitfield), and native-nested unsigned inner rows.
	f.line("    public void Unsigned(int id, ulong value) {")
	g.emitArraySkipGuard(f)
	var uArms []string
	for _, fr := range fs {
		if fr.isArr {
			if fr.elem == ir.KindArray && unsignedArrayElem(fr.items.Elem) {
				uArms = append(uArms, fmt.Sprintf("            case (%s, _): %s%s%s.Add(%s); break;", fr.loc, fillGuard, widthThrow(fr.items.Elem, fr.items.ElemRef, fr.loc+" element"), elemAt(fr.path, fr.loc), g.arrayElemAddRHS(fr.items.Elem, fr.items.ElemRef, "value")))
			}
			continue
		}
		for _, fld := range fr.fields {
			switch {
			case fld.Kind == ir.KindU8 || fld.Kind == ir.KindU16 || fld.Kind == ir.KindU32 || fld.Kind == ir.KindU64:
				uArms = append(uArms, fmt.Sprintf("            case (%s, %d): %s%s = (%s)value; break;", fr.loc, fld.ID, widthThrow(fld.Kind, fld.Ref, fld.Name), memberRef(fr.path, fld, fr.utype), g.csType(fld)))
			case fld.Kind == ir.KindBitfield:
				uArms = append(uArms, fmt.Sprintf("            case (%s, %d): %s%s = (%s)value; break;", fr.loc, fld.ID, widthThrow(fld.Kind, fld.Ref, fld.Name), memberRef(fr.path, fld, fr.utype), g.typeName(fld.Ref.Key)))
			case fld.Kind == ir.KindBool:
				uArms = append(uArms, fmt.Sprintf("            case (%s, %d): %s = value != 0; break;", fr.loc, fld.ID, memberRef(fr.path, fld, fr.utype)))
			case fld.Kind == ir.KindArray && primArrayElem(fld.Elem) && unsignedArrayElem(fld.Elem):
				uArms = append(uArms, fmt.Sprintf("            case (%s, %d): %s break;", fr.loc, fld.ID, primFill(memberRef(fr.path, fld, fr.utype), fld, widthThrow(fld.Elem, fld.ElemRef, fld.Name+" element"), primElemCast(fld.Elem, fld.ElemRef, "value"))))
			case fld.Kind == ir.KindArray && unsignedArrayElem(fld.Elem):
				uArms = append(uArms, fmt.Sprintf("            case (%s, %d): %s break;", fr.loc, fld.ID, nativeListFill(memberRef(fr.path, fld, fr.utype), widthThrow(fld.Elem, fld.ElemRef, fld.Name+" element"), g.arrayElemAddRHS(fld.Elem, fld.ElemRef, "value"))))
			}
		}
	}
	emitDispatch(f, uArms)
	f.line("    }")

	// Signed: i*/enum scalars, signed array elements (numeric/enum), and
	// native-nested signed inner rows.
	f.line("    public void Signed(int id, long value) {")
	g.emitArraySkipGuard(f)
	var sArms []string
	for _, fr := range fs {
		if fr.isArr {
			if fr.elem == ir.KindArray && signedArrayElem(fr.items.Elem) {
				sArms = append(sArms, fmt.Sprintf("            case (%s, _): %s%s%s.Add(%s); break;", fr.loc, fillGuard, widthThrow(fr.items.Elem, fr.items.ElemRef, fr.loc+" element"), elemAt(fr.path, fr.loc), g.arrayElemAddRHS(fr.items.Elem, fr.items.ElemRef, "value")))
			}
			continue
		}
		for _, fld := range fr.fields {
			switch {
			case fld.Kind == ir.KindI8 || fld.Kind == ir.KindI16 || fld.Kind == ir.KindI32 || fld.Kind == ir.KindI64:
				sArms = append(sArms, fmt.Sprintf("            case (%s, %d): %s%s = (%s)value; break;", fr.loc, fld.ID, widthThrow(fld.Kind, fld.Ref, fld.Name), memberRef(fr.path, fld, fr.utype), g.csType(fld)))
			case fld.Kind == ir.KindEnum:
				sArms = append(sArms, fmt.Sprintf("            case (%s, %d): %s%s = (%s)value; break;", fr.loc, fld.ID, widthThrow(fld.Kind, fld.Ref, fld.Name), memberRef(fr.path, fld, fr.utype), g.typeName(fld.Ref.Key)))
			case fld.Kind == ir.KindArray && primArrayElem(fld.Elem) && signedArrayElem(fld.Elem):
				sArms = append(sArms, fmt.Sprintf("            case (%s, %d): %s break;", fr.loc, fld.ID, primFill(memberRef(fr.path, fld, fr.utype), fld, widthThrow(fld.Elem, fld.ElemRef, fld.Name+" element"), primElemCast(fld.Elem, fld.ElemRef, "value"))))
			case fld.Kind == ir.KindArray && signedArrayElem(fld.Elem):
				sArms = append(sArms, fmt.Sprintf("            case (%s, %d): %s break;", fr.loc, fld.ID, nativeListFill(memberRef(fr.path, fld, fr.utype), widthThrow(fld.Elem, fld.ElemRef, fld.Name+" element"), g.arrayElemAddRHS(fld.Elem, fld.ElemRef, "value"))))
			}
		}
	}
	emitDispatch(f, sArms)
	f.line("    }")

	g.emitFloatVisit(f, fs, ir.KindFP32, "Fp32", "float")
	g.emitFloatVisit(f, fs, ir.KindFP64, "Fp64", "double")
	g.emitFloatArrayOffer(f, fs, ir.KindFP32, "Fp32Array", "float")
	g.emitFloatArrayOffer(f, fs, ir.KindFP64, "Fp64Array", "double")

	g.emitStringCb(f, fs)

	g.emitBlobCb(f, fs)

	// ArrayBegin: allocate a direct primitive array at the wire count (clear it,
	// where the field is still a List); place a fresh inner row for a
	// native-nested (array-of-array) scope (each row arrives as ArrayBegin(index),
	// and the index IS the row's position, see reserveRow).
	f.line("    public void ArrayBegin(int id, global::sofab.ArrayKind kind, int count) {")
	if primArr {
		f.line("        ai = 0;")
	}
	g.emitArraySkipArm(f, fs)
	if nativeFill {
		g.emitArrayFillArm(f, fs)
	}
	var aArms []string
	for _, fr := range fs {
		if fr.isArr {
			if fr.elem == ir.KindArray && nativeArrayElem(fr.items.Elem) {
				// An inner ROW is itself a native array, and its own element count
				// needs its own bound -- fr.cap bounds the row's ID against the
				// outer array's capacity, never how many elements the row claims.
				// A row the schema counts is bounded by that count (INVALID above
				// it, §7.1); one the schema leaves unbounded is governed by the
				// configured cap (LimitExceeded, generator#102).
				guard := ""
				switch {
				case fr.items.HasCount:
					guard = fmt.Sprintf("if (count > %d) throw new global::sofab.SofabException(global::sofab.SofabError.InvalidMessage, \"%s element: array count above schema capacity %d\"); ",
						fr.items.Count, fr.loc, fr.items.Count)
				case limArr:
					guard = fmt.Sprintf("if (count > MaxDynArrayCount) throw new global::sofab.SofabException(global::sofab.SofabError.LimitExceeded, \"%s element: array count above configured limit %d\"); ",
						fr.loc, g.limits.arrayCount)
				}
				// A row whose header carries a different array kind than the inner
				// element declares is skipped whole (S7.3, generator#254): its elements
				// are already discarded by the skip counter above, and the row itself
				// must not be materialized either. Checked FIRST, so any bound below
				// only ever rejects a row that survives the kind test.
				// Kind first (§7.3), then the row's ID (Seq.ReserveRow rejects it
				// before the outer List grows), then its element count -- the order
				// every backend takes the two verdicts in. The row is a List<T>, so
				// reserving it allocates nothing from the untrusted count.
				aArms = append(aArms, fmt.Sprintf("            case (%s, _): %s%s %s%s = id; break;", fr.loc, arrayKindGuard(fr.items.Elem),
					seqCall("ReserveRow", fr.path+", id", fr), guard, ixVar(fr.loc)))
			}
			continue
		}
		for _, fld := range fr.fields {
			// S7.3 comes FIRST (generator#254): a header whose array kind is not the
			// one this field's declared element type maps to must be skipped exactly
			// like an unknown id -- its elements are dropped by the skip counter
			// above, and the declared field must not be touched at all, which
			// includes not being RESIZED (or cleared) from the skipped header's
			// count. Ordering matters as much as the test: the schema bound below
			// applies only to a field that survives this check, so an over-count
			// MIS-TYPED array is skipped, not a false InvalidMessage.
			kindGuard := arrayKindGuard(fld.Elem)
			// A wire element count above the schema `count` capacity is INVALID
			// per MESSAGE_SPEC §3+§7 — reject up front, never clamp or keep-all
			// (generator#100). The guard also bounds the eager `new T[count]`
			// below to the schema capacity (the count is untrusted, cf. #96).
			// A count-less array instead gets the configured generator#102 cap
			// (when set) and a lazily-grown backing array, never new T[count].
			guard := ""
			switch {
			case fld.HasCount:
				guard = fmt.Sprintf("if (count > %d) throw new global::sofab.SofabException(global::sofab.SofabError.InvalidMessage, \"%s: array count above schema capacity %d\"); ",
					fld.Count, fld.Name, fld.Count)
			case limArr && fld.Kind == ir.KindArray && nativeArrayElem(fld.Elem):
				guard = fmt.Sprintf("if (count > MaxDynArrayCount) throw new global::sofab.SofabException(global::sofab.SofabError.LimitExceeded, \"%s: array count above configured limit %d\"); ",
					fld.Name, g.limits.arrayCount)
			}
			if fld.Kind == ir.KindArray && primArrayElem(fld.Elem) {
				// The wire count M IS the array's length (MESSAGE_SPEC §3), and the
				// guard above has just bounded M -- against the schema capacity N, or
				// against the configured cap where the schema declares none. So the
				// destination is allocated at exactly M, once (ARCHITECTURE §9.5,
				// shape A): the wire already said how big the array is and a bound
				// already said the claim is allowed, which leaves growth nothing to
				// protect against and only copies to add.
				if guard == "" {
					panic("csharp: native array with neither a schema count nor a cap -- every target has a finite default (§9.5)")
				}
				// In a union the store is the option's setter: the §7.4.1 switch, here
				// behind the kind gate and the count bound, never ahead of them.
				aArms = append(aArms, fmt.Sprintf("            case (%s, %d): %s%s%s = new %s[count]; break;", fr.loc, fld.ID, kindGuard, guard, memberRef(fr.path, fld, fr.utype), primArrayBase(fld.Elem, fld.ElemRef)))
			} else if fld.Kind == ir.KindArray && nativeArrayElem(fld.Elem) {
				// List<T> (the boolean array): cleared and appended to, with or
				// without a count -- the M elements the wire carried are the whole value.
				// In a union the mutable accessor selects the option first.
				aArms = append(aArms, fmt.Sprintf("            case (%s, %d): %s%s%s.Clear(); break;", fr.loc, fld.ID, kindGuard, guard, memberPath(fr.path, fld, fr.utype)))
			}
		}
	}
	emitDispatch(f, aArms)
	f.line("    }")

	// SequenceBegin / SequenceEnd. Object scope: descend into a struct/union
	// field, or into an array field's wrapper scope (clearing the list first).
	// Array scope: each element opens a sub-sequence -- struct/union appends a
	// fresh element then descends; a sequence-nested inner array appends a fresh
	// inner list then descends.
	f.line("    public void SequenceBegin(int id) {")
	f.line("        if (sp == stk.Length) global::System.Array.Resize(ref stk, sp * 2);")
	f.line("        stk[sp++] = cur;")
	f.line("        switch ((cur, id)) {")
	for _, fr := range fs {
		if fr.isArr {
			switch {
			case fr.elem == ir.KindStruct || fr.elem == ir.KindUnion:
				// The element id IS the array index (MESSAGE_SPEC §5.1), exactly as for
				// the String/Blob element arms above: gap-fill with default elements up
				// to id, then decode INTO element id -- never append (generator#247).
				// Appending shortened the array by the size of any interior id gap and
				// decoded a REOPENED id as a second element instead of merging into the
				// first (§7.4 -- placement gives that merge for free).
				//
				// Growth and the bound are the corelib's: Seq.ReserveElem checks the index
				// against the schema count (or the receiver cap) BEFORE the list grows,
				// then fills the gap with fresh elements. The element's constructor
				// travels as a `static` lambda, which the compiler caches, so a slot costs
				// one delegate call and no allocation beyond the element itself. That call
				// is the whole price of keeping the fill out of generated code, measured
				// at +0.77% decode Ir/op on the csharp bench row (ARCHITECTURE §9.5.5).
				// What stays generated is the routing: binding the element index and
				// switching into the element's scope.
				f.line("            case (%s, _): %s %s = id; cur = %s; break;",
					fr.loc, seqCall("ReserveElem", fmt.Sprintf("%s, id, static () => new %s()", fr.path, g.typeName(fr.ref.Key)), fr),
					ixVar(fr.loc), fr.childLoc)
			case fr.elem == ir.KindArray && seqArrayElem(fr.items.Elem):
				// A wrapper ROW is placed at the index its id names too (see reserveRow):
				// an interior all-default row is omitted, so appending would shift every
				// later row down by one.
				f.line("            case (%s, _): %scur = %s; break;", fr.loc, g.reserveRow(fr), fr.childLoc)
			}
			continue
		}
		for _, fld := range fr.fields {
			switch {
			case fld.Kind == ir.KindStruct || fld.Kind == ir.KindUnion:
				// A union's struct/union option is SELECTED here (MESSAGE_SPEC
				// §7.4.1): past the §7.3 gate, since only a sequence reaches this
				// callback. Select if not held -- a held option continues its scope
				// (§7.4 merge), another one is discarded and this one starts from
				// its default.
				sel := ""
				if fr.utype != "" {
					sel = memberPath(fr.path, fld, fr.utype) + "; "
				}
				f.line("            case (%s, %d): %scur = %s; break;", fr.loc, fld.ID, sel, locChild(fr.loc, fld.Name))
			case fld.Kind == ir.KindArray && seqArrayElem(fld.Elem):
				// A wrapper array IS its field's value, so a later occurrence replaces
				// it (§7.4); in a union the mutable accessor selects the option first.
				f.line("            case (%s, %d): %s.Clear(); cur = %s; break;", fr.loc, fld.ID, memberPath(fr.path, fld, fr.utype), locChild(fr.loc, fld.Name))
			}
		}
	}
	// The default arm is a SKIP, not "stay where you are". A sequence id the schema
	// does not declare in this scope -- an unknown id (§5.2/§4.9), or one landing on
	// a position declared as something else (§7.3) -- must be discarded WHOLE,
	// children included. Falling through left `cur` on the enclosing frame, so a
	// child id 3 inside an unknown sequence set the root's own field 3
	// (generator#268), and a sequence opened at a string-array element position
	// bound its string as that element (generator#272).
	f.line("            default: cur = _DEAD; break;")
	f.line("        }")
	f.line("    }")
	// The scope pop, and nothing else. There is no fill-to-N here: `maxcount: N` is a
	// CAPACITY (MESSAGE_SPEC §3), so a wrapper array's decoded length is exactly
	// highest present id + 1 -- the last element is never elided, so that is exact.
	f.line("    public void SequenceEnd() { cur = sp > 0 ? stk[--sp] : 0; }")
	f.line("}")
	f.blank()
}

// emitDispatch writes a callback's (cur, id) switch over the arms built for it,
// and nothing at all when there are none. A schema that declares no field of a
// callback's kind leaves it without a single arm, and `switch (...) { }` is
// CS1522 "Empty switch block" -- a warning in a file the consumer must not edit,
// fatal under TreatWarningsAsErrors. With no arm the switch would match nothing
// anyway, so leaving it out skips every value exactly as it did: the body is the
// skip, as it already is for String and Blob.
func emitDispatch(f *cfile, arms []string) {
	if len(arms) == 0 {
		return
	}
	f.line("        switch ((cur, id)) {")
	for _, a := range arms {
		f.line("%s", a)
	}
	f.line("        }")
}

// hasPrimArray reports whether this message declares a field held in a C#
// primitive array (see primArrayElem) -- the only thing the fill index `ai`
// indexes, so the only reason a visitor declares and resets it.
func hasPrimArray(fs []frame) bool {
	for _, fr := range fs {
		if fr.isArr {
			continue
		}
		for _, fld := range fr.fields {
			if fld.Kind == ir.KindArray && primArrayElem(fld.Elem) {
				return true
			}
		}
	}
	return false
}

// hasNativeFill reports whether any (scope, id) of this message is a native-array
// fill position -- a native array field, or a native inner row of a nested array.
// It is exactly the set emitArrayFillArm arms and fillGuard fronts, so it decides
// whether the visitor needs the afill counter at all.
func hasNativeFill(fs []frame) bool {
	for _, fr := range fs {
		if fr.isArr {
			if fr.elem == ir.KindArray && nativeArrayElem(fr.items.Elem) {
				return true
			}
			continue
		}
		for _, fld := range fr.fields {
			if fld.Kind == ir.KindArray && nativeArrayElem(fld.Elem) {
				return true
			}
		}
	}
	return false
}

// emitFloatArrayOffer writes the corelib's Fp32Array / Fp64Array hook, which hands
// over the destination of an fp array so that the corelib copies the payload in one
// go instead of calling Fp32 / Fp64 per element. Nothing is written for a message
// without such an array.
//
// ArrayBegin runs just before it with the same (scope, id) and has checked the kind
// and the count and allocated the array at exactly the wire count. Taking the offer
// also ends the element fill: no element callback follows, and a lone scalar at this
// id later on must find afill at 0 (MESSAGE_SPEC §7.3).
//
// The per-element arms stay emitted: a corelib without the hook uses them, and this
// is a public method and not an override, so both kinds compile. A matrix row keeps
// them too, because its destination is a List.
func (g *gen) emitFloatArrayOffer(f *cfile, fs []frame, elem ir.Kind, cb, ctype string) {
	var arms []string
	for _, fr := range fs {
		if fr.isArr {
			continue
		}
		for _, fld := range fr.fields {
			if fld.Kind == ir.KindArray && fld.Elem == elem {
				arms = append(arms, fmt.Sprintf("            case (%s, %d): afill = 0; return %s;", fr.loc, fld.ID, memberRef(fr.path, fld, fr.utype)))
			}
		}
	}
	if len(arms) == 0 {
		return
	}
	f.line("    public %s[] %s(int id, int count) {", ctype, cb)
	f.line("        // ArrayBegin has just checked the count and sized the destination.")
	emitDispatch(f, arms)
	f.line("        return null;")
	f.line("    }")
}

func (g *gen) emitFloatVisit(f *cfile, fs []frame, kind ir.Kind, cb, ctype string) {
	f.line("    public void %s(int id, %s value) {", cb, ctype)
	g.emitArraySkipGuard(f)
	var arms []string
	for _, fr := range fs {
		if fr.isArr {
			if fr.elem == ir.KindArray && fr.items.Elem == kind {
				arms = append(arms, fmt.Sprintf("            case (%s, _): %s%s.Add(value); break;", fr.loc, fillGuard, elemAt(fr.path, fr.loc)))
			}
			continue
		}
		for _, fld := range fr.fields {
			switch {
			case fld.Kind == kind:
				arms = append(arms, fmt.Sprintf("            case (%s, %d): %s = value; break;", fr.loc, fld.ID, memberRef(fr.path, fld, fr.utype)))
			case fld.Kind == ir.KindArray && fld.Elem == kind:
				arms = append(arms, fmt.Sprintf("            case (%s, %d): %s break;", fr.loc, fld.ID, primFill(memberRef(fr.path, fld, fr.utype), fld, "", "value")))
			}
		}
	}
	emitDispatch(f, arms)
	f.line("    }")
}
