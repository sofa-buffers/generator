package rust

import (
	"fmt"
	"strings"

	"github.com/sofa-buffers/generator/internal/ir"
)

// frameKind classifies a sequence container reachable from a message.
type frameKind int

const (
	fkStruct       frameKind = iota // root / struct / union / struct-array element: named fields
	fkSeqArr                        // array of string/blob: elements pushed in string()/blob()
	fkStructArr                     // array of struct/union: per-element sequence descends into the element the id names
	fkNestedNative                  // array of native array: array_begin opens the row the id names, elements push into it
	fkArrArr                        // array of (string/blob/struct/nested) array: per-element sequence descends into the row the id names
)

// frame is one sequence container reachable from a message. loc is the _Loc
// variant; path is the Rust accessor (e.g. "self.m.somestruct.nestedstruct").
type frame struct {
	loc      string
	path     string
	kind     frameKind
	fields   []*ir.Field // fkStruct
	elemLoc  string      // fkStructArr, fkArrArr: location to descend to on a per-element sequence_begin
	elemKind ir.Kind     // fkSeqArr: string/blob element; fkNestedNative: inner native element kind
	elemRef  *ir.TypeRef // fkNestedNative: enum/bitfield backing type
	// elemDyn marks a schema-unbounded element, the target of the receiver-side
	// decode limits (generator#102): fkSeqArr — the string/blob element has no
	// maxlen; fkNestedNative — the inner native array has no count.
	elemDyn bool
	// cap is the wrapper array's schema fixed-count bound N (-1 == dynamic/no
	// count): a wrapper element id >= N is a schema-bound violation (MESSAGE_SPEC
	// §5.1/§7), rejected as INVALID (self.inv = true) before the Vec grows — which
	// also bounds an over-index heap-amplification fill. Set on every array frame
	// (fkSeqArr / fkStructArr / fkNestedNative / fkArrArr).
	cap int64
	// ixVar is the visitor-state field holding the CURRENT element index of a
	// fkStructArr / fkArrArr / fkNestedNative frame (generator#247). The element id
	// IS the array index (§5.1), and the flat visitor has no child-visitor object
	// to hold that index for it, so the element's own location addresses it as
	// `<path>[self.<ixVar>]`. One field per frame rather than a shared stack: a
	// location can only be active once at a time, so its index needs no depth
	// arithmetic. It is part of the persistent visitor state because an element can
	// straddle a chunk boundary in the incremental decoder.
	ixVar string
	// emax is the fkSeqArr string/blob element's schema maxlen L (-1 == no bound):
	// an element whose wire byte length exceeds L is INVALID (MESSAGE_SPEC §7.1),
	// rejected before the read, never truncated.
	emax int64
	// ecap is the fkNestedNative ROW's own schema count M (-1 == dynamic/no
	// count) — the bound on the elements INSIDE one row, as distinct from cap,
	// which bounds the rows. A row whose wire element count exceeds M is INVALID
	// (MESSAGE_SPEC §3+§7), rejected at the count header exactly like a top-level
	// native array (generator#216 / F-0032), which is what keeps the row's fill
	// inside its declared capacity on both profiles.
	ecap int64
	// depth is the number of sequences the decoder has entered to reach this
	// frame: 0 for the root, parent + 1 for a struct/union field, a wrapper array
	// and a wrapper element alike, since each is one sequence_begin further down.
	// A native row opens no sequence (array_begin), so it adds no frame and no
	// depth. The std decode stack is sized from the maximum (stdStackCap).
	depth int
	// union is set on the fkStruct frame of a UNION value (a field, an option or
	// an element): its fields are the options, held as enum variants. A leaf
	// option is stored by assigning its variant to `place` (setLeaf) -- the
	// switch and the store are one statement -- and every other access goes
	// through the option's select-if-not-held `<opt>_mut()` (member). utype is
	// the enum's Rust name.
	union *ir.NamedType
	utype string
	// place is the assignable spelling of a union frame's value: path itself, or
	// `*path` where path is a `<opt>_mut()` call (a union option of a union).
	place string
	// live is the slot in the visitor's `lv` array holding this wrapper array's
	// live count (generator#755): how many of its slots the decode in progress has
	// made, beside an array whose slots past it still hold an earlier decode's
	// storage. -1 for every frame that has none: a struct/union frame, any array
	// on corelib-rs-no-std (gen.reuse), and an array that is not on a fixed path
	// (see fixedPath). Set by frames().
	live int
	// elemReset is the element reset an fkStructArr frame hands
	// sofab::seq::reuse_elem: the element type's reset(), or a union's _reset().
	elemReset string
}

// fixedPath reports whether a frame's path reaches its container through plain
// fields only -- no union accessor (`<opt>_mut()`) and no array element
// (`[self._ixN]`). Only such an array is the SAME container from one decode to
// the next, so only it carries a live count; one inside an element or an option
// is reset with its owner (the corelib's reuse is one level deep).
func fixedPath(path string) bool {
	return !strings.ContainsAny(path, "([")
}

// isArrayFrame reports whether a frame is a wrapper array's.
func isArrayFrame(k frameKind) bool {
	return k == fkSeqArr || k == fkStructArr || k == fkNestedNative || k == fkArrArr
}

// liveCount is the live-count slot of an array frame, as a `&mut` argument.
func liveCount(fr frame) string { return fmt.Sprintf("&mut self.lv[%d]", fr.live) }

// liveFrames lists the frames that carry a live count, in slot order.
func liveFrames(fs []frame) []frame {
	var out []frame
	for _, fr := range fs {
		if fr.live >= 0 {
			out = append(out, fr)
		}
	}
	return out
}

// member is the expression naming field fld of frame fr, for a method call on
// it (clear, push, reserve_exact) or a field access below it. A union option is
// reached through its `<opt>_mut()`, which selects it at its default unless it
// is held (MESSAGE_SPEC §7.4.1) and never resets a held one -- so a repeated or
// resumed call keeps what was decoded, and a store is correct even where no
// begin hook selected the option first.
func member(fr frame, fld *ir.Field) string {
	if fr.union != nil {
		return fmt.Sprintf("%s.%s()", fr.path, optMut(fld.Name))
	}
	return fr.path + "." + rustIdent(fld.Name)
}

// viaOption reports whether reaching field fld of frame fr calls a union
// option's `<opt>_mut()`: fld is an option itself, or the frame lies below one.
// A path is built from identifiers, `[self._ixN]` and those calls only, so a
// call in it is always an accessor.
func viaOption(fr frame, fld *ir.Field) bool {
	return fr.union != nil || strings.Contains(fr.path, "()")
}

// memberRef is member(fr, fld) as a `&mut` place, for binding it once
// (`let _d = …;`). An arm that touches a member more than once binds it when
// reaching it calls an accessor: each spelled-out access is a call, which the
// no_std build keeps out of line, and a repeated call cannot be merged.
func memberRef(fr frame, fld *ir.Field) string {
	if fr.union != nil {
		return member(fr, fld)
	}
	return "&mut " + member(fr, fld)
}

// setLeaf is the store of a whole leaf value into field fld of frame fr. In a
// union it assigns the option's variant: selecting the option and storing its
// value are one statement, reached only past the §7.3 gate of that callback.
func setLeaf(fr frame, fld *ir.Field, rhs string) string {
	if fr.union != nil {
		return fmt.Sprintf("%s = %s::%s(%s)", fr.place, fr.utype, optVariant(fld.Name), rhs)
	}
	return fmt.Sprintf("%s.%s = %s", fr.path, rustIdent(fld.Name), rhs)
}

// unionOf returns the union named type a struct/union reference points at, or
// nil for a struct.
func unionOf(ref *ir.TypeRef) *ir.NamedType {
	if ref != nil && ref.Target != nil && ref.Target.Category == ir.CatUnion {
		return ref.Target
	}
	return nil
}

// capOf maps a schema fixed-count bound to a frame's cap: N when the array
// declares a count, -1 (dynamic/unbounded) otherwise.
func capOf(hasCount bool, count int64) int64 {
	if hasCount {
		return count
	}
	return -1
}

// boundOf maps a schema maxlen/maxcount presence+value to its bound: L when
// present, -1 (unbounded) otherwise.
func boundOf(has bool, v int64) int64 {
	if has {
		return v
	}
	return -1
}

// seqBound renders the bound on a wrapper array's element index as the
// `sofab::seq::Bound` every seq call takes (generator#587).
//
// A wrapper array carries no count HEADER: its elements are keyed by an
// unbounded varint index and the destination grows to id + 1, so the index IS
// the array's length (MESSAGE_SPEC §5.1 — two elements at id 0 and id 16383 are
// a 16384-slot Vec). It is the INDEX that has to be bounded, before the
// container grows, and that comparison, the growth, the gap fill and the
// verdict category all live in the corelib's `sofab::seq` layer, identical in
// corelib-rs and corelib-rs-no-std (ARCHITECTURE §8). What stays generated is
// the one per-field fact: WHICH bound governs this array.
//
//   - `maxcount: N` -> Bound::Schema(N): a breach is Error::InvalidMsg (§7.1), the
//     bytes contradict the schema both peers agreed on. The literal N folds
//     after inlining exactly as the `id >= N` this backend used to emit did.
//   - no count -> Bound::Cap(MAX_DYN_ARRAY_COUNT): the receiver cap, passed in
//     per call and never held by the corelib; a breach is Error::LimitExceeded
//     (CORELIB_PLAN §6.2.1). std only: corelib-rs-no-std refuses an unbounded
//     field at validation (checkBounded) and g.limits stays zero there.
//
// Exactly one of the two, never both: the enum makes that a type rule.
//
// The bound is a ceiling, never a size: a growable destination is NOT reserved
// to the schema `maxcount` up front. `maxcount` is a capacity (MESSAGE_SPEC §5.1), so
// reserving it would allocate the declared worst case on every decode, which is
// what allow_dynamic: true exists to avoid; the corelib grows to what the
// message actually holds.
func (g *gen) seqBound(cap int64) string {
	switch {
	case cap >= 0:
		return fmt.Sprintf("sofab::seq::Bound::Schema(%d)", cap)
	case g.limits.arrayHas:
		return "sofab::seq::Bound::Cap(MAX_DYN_ARRAY_COUNT)"
	}
	panic("rust: a count-less wrapper array with no receiver cap (checkBounded should have refused it)")
}

// seqRefuse is the clause a failed seq call routes its verdict through: the
// corelib decides the category, `refuse` records it in the sticky flags.
const seqRefuse = "self.refuse(_e);"

// visitorClippyAllow sits on the flat visitor's impl. Its arms are stamped
// from one template per field kind and storage mode, so a shape clippy's style
// lints would rewrite for one field is the shape every field shares: a match
// with one live arm (single_match, match_single_binding, collapsible_match), a
// guard that ends the arm (needless_return), a cast that is a no-op only for
// the widest element type (unnecessary_cast), and a container push that returns
// () under alloc and a Result under heapless (let_unit_value,
// unnecessary_operation). manual_range_contains stays allowed on purpose: two
// compares keep thumbv6m .text smaller than RangeInclusive::contains. Every lint
// named here is a clippy::style/complexity lint; nothing in correctness or
// suspicious is allowed.
const visitorClippyAllow = "#[allow(clippy::single_match, clippy::match_single_binding, clippy::collapsible_match, clippy::needless_return, clippy::unnecessary_cast, clippy::let_unit_value, clippy::unnecessary_operation, clippy::manual_range_contains)] // arms are stamped per field from one template"

// limGate returns the clause that turns an ALREADY-crossed receiver cap into a
// refusal of the arm that follows it: the wrapper-element arms and the native-row
// header, every one of which MATERIALISES a container before it stores anything.
//
// generator#518. The sticky `lim` flag has stopped a later count-less array's
// ELEMENTS since generator#102 (limArrayStore), and nothing else: the gap fill in
// front of a wrapper element (now sofab::seq's), the element's own store, and the
// container growth those two drive all ran on for the rest of a refused message's bytes. Measured on
// corelib-rs 7599f9a at max_dyn_array_count 65536, bytes handed out by a counting
// GlobalAlloc per try_decode, behind an 11-byte over-cap string -- the left column
// is the refused message, the right the same tail with no breach in front of it:
//
//	array<string> element        at 65535   1,572,875 B   1,572,875 B
//	array<blob> element          at 65535   1,572,875 B   1,572,875 B
//	array<array<string>> row     at 65535   1,572,970 B   1,572,970 B
//	native mat row header        at 65535   1,572,872 B   1,572,888 B
//	array<struct{u32}> element   at 65535     262,152 B     262,152 B
//
// A refused decode allocated, to the byte, what an accepted one does. Each of
// those readings is the generator#512 ceiling -- cap x sizeof(slot), verdict Ok,
// bounded by the receiver cap -- reached by a message that also happens to be
// refused, so this is EFFORT and not a new amplification class, and it had to be
// settled on throughput rather than on safety.
//
// THE COST IS PER CONTAINER, NOT PER VALUE, which is the whole reason it is
// affordable on a maxspeed target where generator#511 had to weigh a single
// per-element test at -0.36%. These arms fire once per wrapper element and once
// per array HEADER, never once per scalar; a flag already in a register decides
// them, and in every non-attack decode the branch is false and predicted.
//
// PLACED AFTER the arm's own index/count rejects, never before. Those set
// `self.inv`, which DOMINATES `self.lim` at finish, so refusing ahead of them
// would move a doubly-bad message's verdict from InvalidMsg to LimitExceeded.
// What the refusal does change is the tail it no longer walks into: an element
// that is never placed is never descended into either, so an over-width field
// INSIDE such an element no longer sets `inv`. That is the established behaviour
// of the over-index guard directly above -- which has returned without descending
// since generator#247 -- and it moves the one-shot verdict TOWARDS the
// incremental one rather than away from it: `feed` answers LimitExceeded on the
// very chunk that crosses the cap and never reads the tail, so byte-by-byte
// feeding of those same messages already answered LimitExceeded where try_decode
// answered InvalidMsg.
//
// Emitted only where a cap can be crossed at all -- the std profile with at least
// one unbounded field, which is exactly when the `lim` slot exists.
//
// `cap` is the governing array's schema count (-1 for none). A schema-bounded
// index is still checked in front of the refusal, through the corelib, so an
// over-count element keeps its INVALID verdict (which dominates `lim`) even in a
// message a cap already refused; a cap-bounded index needs no check, because its
// breach would only set the `lim` that is already set. A native row passes -1:
// its index was checked at the top of the arm.
func (g *gen) limGate(cap int64) string {
	if !g.limits.any() {
		return ""
	}
	if cap < 0 {
		return "if self.lim { return; }; "
	}
	return fmt.Sprintf("if self.lim { if let Err(_e) = sofab::seq::check_index(id, %s) { %s } return; }; ", g.seqBound(cap), seqRefuse)
}

// reserveCount emits the sizing half of a schema-bounded native array's
// array_begin arm: `; <target>.reserve_exact(count)`, to be appended after the
// container's `clear()`.
//
// The wire count M IS the array's length (MESSAGE_SPEC §3), so at this point the
// decoder knows exactly how many elements are about to arrive through the scalar
// callbacks — and before generator#505 it threw that number away. `clear()` only
// resets the length, so a freshly defaulted `Vec::new()` (capacity 0) grew under
// the pushes that followed. Go has always spelled this `make([]T, 0, count)` and
// C# `new T[count]`; this is the Rust half of the same
// single-allocation-in-the-exact-size shape (ARCHITECTURE §9.5 shape A).
//
// What growing actually cost is worth stating precisely, because Vec's first
// allocation is not 1. RawVec floors it at MIN_NON_ZERO_CAP — 8 for a byte-sized
// element, 4 for anything up to 1 KiB — and doubles from there, measured:
//
//	Vec<u32>, four pushes    caps 4, 4, 4, 4          one alloc, of 4
//	Vec<u32>, eight pushes   caps 4, 4, 4, 4, 8, ...  two allocs, one copy
//	Vec<u16>, eight pushes   caps 4, 4, 4, 4, 8, ...  two allocs, one copy
//
// So a `maxcount: 4` u32 array was already one allocation and the doubling only bit
// past the floor — a `maxcount: 8` row paid a second allocation and a copy of the
// first four elements. Both are wrong in the same way and the reserve fixes both:
// one allocation, of exactly M, for every bound.
//
// `reserve_exact`, not `reserve`: `reserve` leaves amortized-growth headroom
// (and a 4- or 8-element floor), which is dead weight here because M is the
// final length and not a running total — no further growth follows. It is also
// what makes the allocation *exactly* the wire count, matching the sibling
// backends rather than merely bounding it.
//
// ORDER IS LOAD-BEARING. This must only ever be appended AFTER the over-count
// reject, never before it: `count` is attacker-controlled, and reserving it
// unchecked would turn a three-byte header into an arbitrary allocation. For the
// same reason there is no call for the count-LESS arm, whose receiver cap
// (MAX_DYN_ARRAY_COUNT, generator#102) is a refusal threshold and not a size
// hint — reserving 65536 elements because a message was *allowed* to carry that
// many is precisely the eager allocation that arm exists to prevent. The split is
// the one TestCsDecodeLimits records for csharp: pre-size the schema-bounded
// array, keep the count-less arm lazy.
//
// THE BOUND IS NOT A CEILING BY ITSELF, which is the second half of the same
// argument and the one the first cut of generator#505 missed. `count > N` only
// establishes that the wire asked for no more than the SCHEMA's N, and N is
// capped by the schema language at 2147483647 — so a truncated prefix of a
// message whose field declares `maxcount: 2000000, items: u64` would reserve 16 MB
// and then return Incomplete, having allocated the whole announced array before a
// single element arrived. Measured against corelib-rs 7599f9a, that prefix is
// FOUR bytes: the array header and its count word, and not one element byte
// (0 allocated before generator#505, 16,000,000 unclamped, 524,288 clamped, all
// three Incomplete). Rust's allocation-failure path is handle_alloc_error, a
// process abort rather than a catchable error, so that is not a cost to leave to
// the schema author. reserveArg therefore clamps the reserve at reserveCap; see
// there for why clamping is free of semantic effect.
//
// A fixed-capacity heapless::Vec has no reserve_exact and needs none, so on those
// profiles this emits nothing (boundedSeqIsDynamic).
func (g *gen) reserveCount(target string, bound int64) string {
	if !g.boundedSeqIsDynamic() {
		return ""
	}
	return fmt.Sprintf("; %s.reserve_exact(%s)", target, g.reserveArg(bound))
}

// reserveArg renders the element count a reserve_exact is taken on, clamped so a
// pre-size can never exceed reserveCap however large the schema `bound` is.
//
// Clamping is free: capacity is a HINT with no semantic effect. The Vec still
// grows correctly if the wire really delivers more than the ceiling — it just
// pays the growth it would have paid anyway before generator#505 — so nothing is
// truncated, no verdict moves, and this is not the "clamping" CORELIB_PLAN
// §6.2.1 forbids (that is about clamping a VALUE, or holding a cap in place of
// the peer's).
//
// The clamp is resolved at GENERATE time, so it costs nothing in the overwhelming
// case: a bound at or below the ceiling emits a bare `maxcount` and the emitted arm
// is byte-identical to the unclamped one. Only a schema that declares an array
// bigger than the receiver's own amplification barrier pays a `usize::min`.
func (g *gen) reserveArg(bound int64) string {
	if bound <= g.reserveCap {
		return "count"
	}
	return fmt.Sprintf("count.min(%d)", g.reserveCap)
}

// rowReserve opens a NATIVE ROW frame's row (fkNestedNative) for the occurrence
// that just announced itself: the row a nested array's array_begin opens at
// out[id] is itself a native array, and its elements arrive through the same
// scalar callbacks. `sofab::seq::reserve_row` grows the outer container to the
// index and CLEARS the row; this adds -- where the profile and the bound allow --
// the pre-size to the count the header carries.
//
// THE CLEAR IS §7.4 (generator#509): MESSAGE_SPEC §7.4 makes an ARRAY WRAPPER
// the exception to scope-merging, so a repeated row id REPLACES the row rather
// than pushing on top of the previous occurrence -- which would also let the row
// grow past its declared `count: M` across repeats. The corelib's reserve_row
// owns that now; the wrapper-row frame (fkArrArr, generator#523) takes the same
// call, and only the struct element (fkStructArr), which merges, takes
// reserve_elem instead.
//
// THE PRE-SIZE follows the clear, so the row's length is 0 and reserve_exact
// asks for exactly M. It is emitted only when the row's inner bound is a schema
// `maxcount` (fr.ecap >= 0) and the container is dynamic: a count-less row's
// elements are bounded by MAX_DYN_ARRAY_COUNT, a refusal threshold and not a
// size hint (see reserveCount), and a fixed-capacity heapless::Vec has no
// reserve_exact and needs none.
//
// ORDER IS LOAD-BEARING. The row id, the inner count and the lim refusal
// (rowGuards) run BEFORE this and return, so an over-index or over-count header
// cannot wipe a valid earlier row -- the §7.3 interaction where a destructive
// reset in front of the decision turns a loud failure into silent data loss.
// reserve_row compares the index once more; with the bound a literal the second
// compare folds against the first. A refusal here is a full fixed-capacity
// container (Error::Argument -> err); it disarms the fill like any other reject.
func (g *gen) rowReserve(fr frame) string {
	call := fmt.Sprintf("sofab::seq::reserve_row(&mut %s, id, %s)", fr.path, g.seqBound(fr.cap))
	if fr.live >= 0 {
		// A reused destination (generator#755): the row an earlier decode left at
		// this index is emptied in place and keeps its buffer; same bound, same
		// verdicts, same §7.4 replace as reserve_row.
		call = fmt.Sprintf("sofab::seq::reuse_row(&mut %s, %s, id, %s)", fr.path, liveCount(fr), g.seqBound(fr.cap))
	}
	fail := fmt.Sprintf("%s self.afill = 0; return;", seqRefuse)
	if fr.ecap >= 0 && g.boundedSeqIsDynamic() {
		return fmt.Sprintf("match %s { Ok(_r) => _r.reserve_exact(%s), Err(_e) => { %s } }", call, g.reserveArg(fr.ecap), fail)
	}
	return fmt.Sprintf("if let Err(_e) = %s { %s }", call, fail)
}

// fillReject builds one reject clause for a NATIVE ARRAY — a leaf field's own
// array_begin arm, a native ROW frame's (fkNestedNative), or an element store
// that breaches its declared width: it sets the sticky verdict flag, DISARMS the
// fill counter and returns before anything is stored.
//
// The disarm is what makes the clause a reject, and it is the whole of
// generator#508. `self.inv` / `self.lim` are STICKY FLAGS SURFACED AT THE END of
// the decode, not an abort channel: the corelib cannot see either one, so it goes
// on delivering every element the wire announced. array_begin arms afill with
// that announced count BEFORE these arms run (emitArrayFillArm), and the elements
// arrive afterwards through the plain unsigned()/signed()/fp callbacks, which
// store while afill > 0. A clause that only returned would therefore reject the
// header and then let the very elements it rejected stream into the destination —
// the fill the reject exists to stop. Measured on `corelib: rs`, a forged
// `count=1000000` at a field whose declared storage is 32 bytes peaked at 8 MB of
// heap while returning the correct InvalidMsg. Zeroing afill routes those
// elements into the fillGuard's `afill == 0` skip instead, so they are discarded
// like a bare scalar at an array id.
//
// This is the SHAPE the guard wants, rather than an `if !self.inv` at the store:
// the store already opens with `afill == 0`, so a disarm reuses a branch that is
// ALREADY THERE and costs nothing per element. A flag test at the store would be
// a branch on every element of every array on a maxspeed target, for a condition
// false in every non-attack decode.
func fillReject(cond, flag string) string {
	return fmt.Sprintf("if %s { self.%s = true; self.afill = 0; return; }; ", cond, flag)
}

// rowGuards returns the reject clauses that front a native row's array_begin arm,
// in the order §5.2 needs them decided: the ROW id against the outer array's
// count (cap) — or, for a count-less outer array, against the receiver's
// configured array limit — then the row's own element count against the row's
// count (ecap), or again against that limit. Both bounds are decided at the header, before the row is opened
// or filled, so INVALID dominates a truncated tail (generator#216).
func (g *gen) rowGuards(fr frame) string {
	var out string
	// The row id: the corelib compares it against the outer count, or -- for a
	// count-less matrix, whose row ID is the outer array's length -- the
	// receiver cap, exactly as it bounds a leaf wrapper element (see seqBound).
	out += fmt.Sprintf("if let Err(_e) = sofab::seq::check_index(id, %s) { %s self.afill = 0; return; }; ", g.seqBound(fr.cap), seqRefuse)
	switch {
	case fr.ecap >= 0:
		out += fillReject(fmt.Sprintf("count > %d", fr.ecap), "inv")
	case g.limits.arrayHas:
		out += fillReject("count > MAX_DYN_ARRAY_COUNT", "lim")
	}
	// ...and last, the cap that was crossed BEFORE this header: the gap fill and
	// the row reserve that follow are the largest single allocation a refused
	// message still paid for (generator#518, see limGate). It comes after both
	// rejects so neither verdict moves, and it does not disarm the fill -- the
	// row's element store carries limArrayStore, so the elements that keep
	// arriving are already dropped there.
	out += g.limGate(-1)
	return out
}

// ixVarsOf lists the element-index state slots the message's frames need
// (frame.ixVar), in the order frames() handed them out.
func ixVarsOf(fs []frame) []string {
	var out []string
	for _, fr := range fs {
		if fr.ixVar != "" {
			out = append(out, fr.ixVar)
		}
	}
	return out
}

// isWrapperElem reports whether an array element lowers to a wrapper sequence
// (vs a native array), i.e. it needs its own decode frame.
func isWrapperElem(k ir.Kind) bool {
	switch k {
	case ir.KindString, ir.KindBlob, ir.KindStruct, ir.KindUnion, ir.KindArray:
		return true
	}
	return false
}

// isNativeArrayElem reports whether an array element uses a native array wire
// type (numeric/fp/enum/boolean/bitfield), delivered via array_begin + scalar
// callbacks rather than a wrapper sequence.
func isNativeArrayElem(k ir.Kind) bool {
	switch k {
	case ir.KindU8, ir.KindU16, ir.KindU32, ir.KindU64,
		ir.KindI8, ir.KindI16, ir.KindI32, ir.KindI64,
		ir.KindFP32, ir.KindFP64, ir.KindEnum, ir.KindBool, ir.KindBitfield:
		return true
	}
	return false
}

// frames walks a message and returns every sequence container, root first.
func (g *gen) frames(m *ir.Message) []frame {
	var out []frame
	nix := 0 // running number of element-index slots handed out (see frame.ixVar)
	var walkFields func(depth int, loc, path, place string, fields []*ir.Field, un *ir.NamedType)
	var addArray func(depth int, loc, path string, elem ir.Kind, ref *ir.TypeRef, items *ir.ArrayElem, elemMaxHas bool, elemMax int64, cap int64)

	walkFields = func(depth int, loc, path, place string, fields []*ir.Field, un *ir.NamedType) {
		fr := frame{loc: loc, path: path, kind: fkStruct, fields: fields, depth: depth}
		if un != nil {
			fr.union, fr.utype, fr.place = un, namedIdent(un), place
		}
		out = append(out, fr)
		for _, fld := range fields {
			switch {
			case fld.Kind == ir.KindStruct || fld.Kind == ir.KindUnion:
				cl := locChild(loc, fld.Name)
				// Below a union option every path goes through <opt>_mut(); a
				// union reached that way is assigned through the reference it
				// returns.
				cp, cplace := member(fr, fld), member(fr, fld)
				if un != nil {
					cplace = "*" + cp
				}
				walkFields(depth+1, cl, cp, cplace, fld.Ref.Target.Fields, unionOf(fld.Ref))
			case fld.Kind == ir.KindArray && isWrapperElem(fld.Elem):
				// An array frame's path is taken by reference (`&mut path`) and
				// indexed, so a union option's is the dereferenced accessor.
				ap := member(fr, fld)
				if un != nil {
					ap = "(*" + ap + ")"
				}
				addArray(depth+1, locChild(loc, fld.Name), ap, fld.Elem, fld.ElemRef, fld.ElemItems, fld.ElemMaxHas, fld.ElemMax, capOf(fld.HasCount, fld.Count))
			}
		}
	}

	// addArray builds the frame(s) for a wrapper-sequence array whose Vec is at
	// (loc, path) and whose element is (elem, ref, items). elemMaxHas is the
	// string/blob element's maxlen presence (unused for other element kinds); cap
	// is the array's schema fixed-count bound (-1 == dynamic).
	addArray = func(depth int, loc, path string, elem ir.Kind, ref *ir.TypeRef, items *ir.ArrayElem, elemMaxHas bool, elemMax int64, cap int64) {
		switch elem {
		case ir.KindString, ir.KindBlob:
			out = append(out, frame{loc: loc, path: path, kind: fkSeqArr, elemKind: elem, elemDyn: !elemMaxHas, cap: cap, emax: boundOf(elemMaxHas, elemMax), depth: depth})
		case ir.KindStruct, ir.KindUnion:
			el := loc + "_e"
			// The element id IS the array index (§5.1), so the element location
			// addresses out[id] through the frame's index slot -- it is NOT the last
			// element pushed. Appending would shorten the array by the size of any
			// interior id gap, and would decode a REOPENED id as a second element
			// instead of merging into the first (§7.4). generator#247.
			ix := fmt.Sprintf("_ix%d", nix)
			nix++
			reset := fmt.Sprintf("<%s>::reset", namedIdent(ref.Target))
			if elem == ir.KindUnion {
				reset = fmt.Sprintf("<%s>::_reset", namedIdent(ref.Target))
			}
			out = append(out, frame{loc: loc, path: path, kind: fkStructArr, elemLoc: el, cap: cap, ixVar: ix, depth: depth, elemReset: reset})
			ep := fmt.Sprintf("%s[self.%s]", path, ix)
			walkFields(depth+1, el, ep, ep, ref.Target.Fields, unionOf(ref))
		case ir.KindArray:
			// The element is an inner array (items). A native inner row is handled by
			// a single wrapper frame (array_begin opens the row the id names, elements
			// push into it); a wrapper inner row descends recursively with its own
			// inner count bound.
			// Both row collectors place the row at out[id] (§5.1) through their own
			// index slot, exactly like the struct-element frame above: an interior
			// row equal to the element default is omitted (§2), so appending would
			// close that gap and shift every later row down by one.
			ix := fmt.Sprintf("_ix%d", nix)
			nix++
			if isNativeArrayElem(items.Elem) {
				out = append(out, frame{loc: loc, path: path, kind: fkNestedNative, elemKind: items.Elem, elemRef: items.ElemRef, elemDyn: !items.HasCount, cap: cap, ixVar: ix, ecap: boundOf(items.HasCount, items.Count), depth: depth})
			} else {
				el := loc + "_e"
				out = append(out, frame{loc: loc, path: path, kind: fkArrArr, elemLoc: el, cap: cap, ixVar: ix, depth: depth})
				addArray(depth+1, el, fmt.Sprintf("%s[self.%s]", path, ix), items.Elem, items.ElemRef, items.ElemItems, items.ElemMaxHas, items.ElemMax, capOf(items.HasCount, items.Count))
			}
		}
	}

	walkFields(0, "Root", "self.m", "self.m", m.Fields, nil)
	nlive := 0
	for i := range out {
		out[i].live = -1
		if g.reuse() && isArrayFrame(out[i].kind) && fixedPath(out[i].path) {
			out[i].live = nlive
			nlive++
		}
	}
	return out
}

// visitorUse records which optional Visitor callbacks a message actually needs.
// The corelib-rs-no-std Visitor gates fp32/string/blob (fixlen), fp64 (fp64),
// array_begin (array) and sequence_begin/end (sequence) behind Cargo features,
// so the generated impl must override only the callbacks the schema uses —
// unused ones fall back to the trait's default no-op and never reference a
// gated-out method. unsigned/signed are always present, so always emitted.
type visitorUse struct {
	fp32, fp64, str, blob, scalarArray, sequence bool
}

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
			u.scalarArray = true
			switch fr.elemKind {
			case ir.KindFP32:
				u.fp32 = true
			case ir.KindFP64:
				u.fp64 = true
			}
		}
		for _, fld := range fr.fields {
			switch fld.Kind {
			case ir.KindFP32:
				u.fp32 = true
			case ir.KindFP64:
				u.fp64 = true
			case ir.KindString:
				u.str = true
			case ir.KindBlob:
				u.blob = true
			case ir.KindArray:
				switch fld.Elem {
				case ir.KindString:
					u.str = true
				case ir.KindBlob:
					u.blob = true
				case ir.KindFP32:
					u.fp32, u.scalarArray = true, true
				case ir.KindFP64:
					u.fp64, u.scalarArray = true, true
				case ir.KindStruct, ir.KindUnion, ir.KindArray:
					// wrapper element — handled by its own sub-frame
				default: // numeric/enum/bool/bitfield native leaf
					u.scalarArray = true
				}
			}
		}
	}
	return u
}

// emitArraySkipGuard prepends the §7.3 discard clause to unsigned()/signed()
// (generator#183) and fp32()/fp64() (generator#193). The corelib delivers an
// array element-by-element through the very callback a lone scalar uses, so a
// field id declared as a SCALAR that receives an ARRAY header (integer arrays via
// unsigned/signed, fp arrays via fp32/fp64 where !floatRuns) would otherwise
// store the elements —
// the one wire-type contradiction the id dispatch cannot detect on
// its own. array_begin arms askip with the announced element count; here they
// are discarded one by one, which self-terminates without an array-end callback
// and works across feed chunk boundaries (askip lives in the visitor).
func (g *gen) emitArraySkipGuard(f *rfile, arrSkip bool) {
	if !arrSkip {
		return
	}
	f.line("        if self.askip > 0 { self.askip -= 1; return; } // array delivered at a scalar id")
}

// emitScalarVisit emits the Visitor method for one integer wire type (unsigned
// or signed) around the match arms the caller collected. A schema with no field
// of that wire type has no arm: the method is then left to the trait's default
// when nothing needs draining, and otherwise only drains a wire-type-contradictory
// array -- never a match with nothing but a wildcard, and never a named but
// unused parameter.
func (g *gen) emitScalarVisit(f *rfile, name, typ string, arms *rfile, arrSkip bool) {
	if arms.b.Len() == 0 {
		if arrSkip {
			f.line("    fn %s(&mut self, _id: sofab::Id, _value: %s) {", name, typ)
			f.line("        if self.askip > 0 { self.askip -= 1; } // array delivered at a scalar id")
			f.line("    }")
		}
		return
	}
	f.line("    fn %s(&mut self, id: sofab::Id, value: %s) {", name, typ)
	g.emitArraySkipGuard(f, arrSkip)
	f.line("        match (self.cur, id) {")
	f.b.WriteString(arms.b.String())
	f.line("            _ => {}")
	f.line("        }")
	f.line("    }")
}

// wantUnsignedArrayElem / wantSignedArrayElem / wantFP32Elem / wantFP64Elem are
// the four element-kind predicates that key an array_begin arm to a wire
// ArrayKind. They partition the native array element kinds exactly as the
// corelib's ArrayKind partitions the wire — one predicate per kind, so the §7.3
// kind check is decided by the match itself. (The first two live beside
// arrayKindPat, which spells the same partition as a pattern.)
func wantFP32Elem(k ir.Kind) bool { return k == ir.KindFP32 }
func wantFP64Elem(k ir.Kind) bool { return k == ir.KindFP64 }

// anyArrayElem reports whether the message declares at least one native array
// whose element kind satisfies want — i.e. whether an arm keyed to that kind
// would carry any field at all.
//
// This is also the emission condition for naming ArrayKind::Fp32 /
// ArrayKind::Fp64 in generated code. Under the no_std profile both variants are
// `#[cfg(feature = "fixlen")]`, so naming one in a crate built without `fixlen`
// would not compile. A schema that declares an fp array necessarily provisions
// `fixlen` (capabilities(), which today provisions the full wire-type set
// unconditionally), and a schema that declares none never names the variant —
// the catch-all arm covers that wire kind instead. That keeps the emission
// correct even if the provisioned feature set is ever narrowed again.
func anyArrayElem(fs []frame, want func(ir.Kind) bool) bool {
	for _, fr := range fs {
		switch fr.kind {
		case fkStruct:
			for _, fld := range fr.fields {
				if fld.Kind == ir.KindArray && want(fld.Elem) {
					return true
				}
			}
		case fkNestedNative:
			if want(fr.elemKind) {
				return true
			}
		}
	}
	return false
}

// arrayKindPat is the ArrayKind pattern that fronts a native array field's arm
// in array_begin's target match. A fixlen array is keyed to its own declared
// element subtype, so a header of the *other* fp subtype never reaches the
// field's arm; an integer array stays kind-agnostic (`_`), see the target
// match's own comment.
func arrayKindPat(k ir.Kind) string {
	switch {
	case k == ir.KindFP32:
		return "sofab::ArrayKind::Fp32"
	case k == ir.KindFP64:
		return "sofab::ArrayKind::Fp64"
	case wantSignedArrayElem(k):
		return "sofab::ArrayKind::Signed"
	default:
		return "sofab::ArrayKind::Unsigned"
	}
}

// wantUnsignedArrayElem / wantSignedArrayElem split the integer element kinds by
// the wire ARRAY KIND they map to (§1): signed integers and enum travel as
// ArraySigned, unsigned integers, bool and bitfield as ArrayUnsigned.
//
// Keeping the two apart is what makes the §7.3 kind check decide before anything
// else in array_begin. Collapsing them into one "integer array" family let an
// ArrayUnsigned header disarm the discard counter of a declared `i8[]` — so the
// mistyped array was skipped but left the fill counter armed, and the NEXT bare
// scalar was absorbed into the array (generator#270 / Crucible F-0045) — and let
// an ArrayFixlen header match an integer field's count bound, rejecting a message
// on a bound belonging to a field that header is not (generator#271 / F-0046).
func wantUnsignedArrayElem(k ir.Kind) bool {
	return isNativeArrayElem(k) && !wantSignedArrayElem(k) && k != ir.KindFP32 && k != ir.KindFP64
}

func wantSignedArrayElem(k ir.Kind) bool {
	return isSignedElem(k) || k == ir.KindEnum
}

// emitArraySkipArm arms the §7.3 discard counter in array_begin
// (generator#183, extended to fp by generator#193). Every array kind whose
// elements land in a callback a scalar shares is armed: integers land in
// unsigned()/signed(), fp lands in fp32()/fp64(). Every (scope, id) that
// genuinely declares a native array of that element kind disarms it (=> 0), so a
// legitimate array stores normally; everything else — a scalar-declared id, an
// unknown id, an fp64 header at a declared fp32 array — discards exactly `maxcount`
// elements, after which a real scalar at the same id still decodes.
//
// The fixlen arm is keyed by element SUBTYPE (Fp32 / Fp64), not by a collapsed
// "some fixlen array" (CORELIB_PLAN §4.8, generator#259 / Crucible F-0042): the
// corelib now delivers array_begin only after the fixlen_word, so `kind` names
// the subtype actually on the wire, and a declared fp32[N] must disarm only for
// an Fp32 header. See emitArrayKindArms for why the catch-all is conditional.
//
// A kind is armed only when this visitor actually OVERRIDES the callback that
// spends the counter (generator#440). `Visitor` gives fp32()/fp64() default
// no-op bodies, and the impl emits them only for a schema that uses that fp kind
// (visitorUse), so arming for an unemitted one is not merely redundant — nothing
// can drain it. The counter survives the array and the NEXT field of a kind that
// IS overridden drains it and is swallowed: silent data loss, COMPLETE, on a
// fully bounded schema (audit 2026-09-01). unsigned()/signed() are always
// overridden, which is exactly why only the fp kinds were affected.
func (g *gen) emitArraySkipArm(f *rfile, fs []frame, use visitorUse, arrSkip bool) {
	if !arrSkip {
		return
	}
	// count only where the element callback exists to spend it; 0 is both correct
	// and cheaper everywhere else.
	rest := func(k ir.Kind) string {
		if (k == ir.KindFP32 && use.fp32) || (k == ir.KindFP64 && use.fp64) {
			return "count"
		}
		return "0"
	}
	emit := func(pat string, want func(ir.Kind) bool) {
		f.line("            %s => match (self.cur, id) {", pat)
		for _, fr := range fs {
			switch fr.kind {
			case fkStruct:
				for _, fld := range fr.fields {
					if fld.Kind == ir.KindArray && want(fld.Elem) {
						f.line("                (_Loc::%s, %d) => 0,", fr.loc, fld.ID)
					}
				}
			case fkNestedNative:
				if want(fr.elemKind) {
					f.line("                (_Loc::%s, _) => 0,", fr.loc)
				}
			}
		}
		f.line("                _ => count,")
		f.line("            },")
	}
	f.line("        self.askip = match kind {")
	if g.floatRuns() {
		// No fp element ever reaches a scalar callback, so none needs discarding.
		emit("sofab::ArrayKind::Unsigned", wantUnsignedArrayElem)
		emit("sofab::ArrayKind::Signed", wantSignedArrayElem)
		f.line("            _ => 0,")
	} else {
		g.emitArrayKindArms(f, fs, emit, rest)
	}
	f.line("        };")
}

// emitArrayKindArms lays out the ArrayKind-keyed arms shared by the skip and
// fill counters: the integer arm (always emitted, since it also carries the
// "nothing declared here" default for integer headers), then an Fp32 and an Fp64
// arm for each fp element subtype the schema actually declares, then a tail
// covering the fp kinds no arm named.
//
// `rest` gives the tail value for one such unnamed fp kind. The fill counter
// wants 0 for both; the skip counter wants `count` only where the element
// callback that spends it is actually overridden (see emitArraySkipArm), so the
// two undeclared kinds can want DIFFERENT values and the tail is not always a
// single catch-all.
//
// The tail is omitted entirely when both fp arms were named, because
// {Unsigned, Signed, Fp32, Fp64} is then already exhaustive and a trailing `_`
// would be an unreachable pattern (a Rust warning in generated code).
func (g *gen) emitArrayKindArms(f *rfile, fs []frame, emit func(pat string, want func(ir.Kind) bool), rest func(k ir.Kind) string) {
	// One arm per wire kind, never a collapsed integer family: a declared `i8[]`
	// must disarm only for ArraySigned, so an ArrayUnsigned header at that id is
	// skipped AND leaves the fill counter at 0 (generator#270 / F-0045).
	emit("sofab::ArrayKind::Unsigned", wantUnsignedArrayElem)
	emit("sofab::ArrayKind::Signed", wantSignedArrayElem)
	fp32, fp64 := anyArrayElem(fs, wantFP32Elem), anyArrayElem(fs, wantFP64Elem)
	if fp32 {
		emit("sofab::ArrayKind::Fp32", wantFP32Elem)
	}
	if fp64 {
		emit("sofab::ArrayKind::Fp64", wantFP64Elem)
	}
	switch {
	case fp32 && fp64:
		// exhaustive already; a `_` arm here would be unreachable.
	case fp32:
		f.line("            _ => %s,", rest(ir.KindFP64))
	case fp64:
		f.line("            _ => %s,", rest(ir.KindFP32))
	case rest(ir.KindFP32) == rest(ir.KindFP64):
		f.line("            _ => %s,", rest(ir.KindFP32))
	default:
		// The two undeclared fp kinds want different values, so one has to be
		// named. Reaching here means the schema uses one of the two fp kinds as a
		// SCALAR (that is the only way visitorUse and anyArrayElem disagree), and
		// an fp scalar is a fixlen wire type — so `fixlen`, the one feature both
		// ArrayKind fp variants sit behind under no_std, is provisioned and naming
		// the variant compiles.
		f.line("            sofab::ArrayKind::Fp32 => %s,", rest(ir.KindFP32))
		f.line("            _ => %s,", rest(ir.KindFP64))
	}
}

// emitArrayFillArm arms the §7.3 fill counter in array_begin (generator#188), the
// mirror of emitArraySkipArm: armed with the element count at a legitimate
// native-array position matching the wire array kind (integer arrays under
// Unsigned/Signed, fp32 arrays under Fp32, fp64 arrays under Fp64), 0 everywhere
// else, so a bare scalar at an array id (afill == 0) falls through its fill arm
// and is skipped — and so does an fp64 array header that lands on a declared
// fp32 array, which is a §7.3 skip, not that field's value (generator#259).
func (g *gen) emitArrayFillArm(f *rfile, fs []frame, fillArm bool) {
	if !fillArm {
		return
	}
	emit := func(pat string, want func(ir.Kind) bool) {
		f.line("            %s => match (self.cur, id) {", pat)
		for _, fr := range fs {
			switch fr.kind {
			case fkStruct:
				for _, fld := range fr.fields {
					if fld.Kind == ir.KindArray && want(fld.Elem) {
						f.line("                (_Loc::%s, %d) => count,", fr.loc, fld.ID)
					}
				}
			case fkNestedNative:
				if want(fr.elemKind) {
					f.line("                (_Loc::%s, _) => count,", fr.loc)
				}
			}
		}
		f.line("                _ => 0,")
		f.line("            },")
	}
	f.line("        self.afill = match kind {")
	g.emitArrayKindArms(f, fs, emit, func(ir.Kind) string { return "0" })
	f.line("        };")
}

// emitPayloadFeed hands one string/blob chunk to the corelib's PayloadAcc and
// binds `name` to the whole payload, returning while bytes are still outstanding.
// Reassembly itself carries no schema knowledge -- (total, offset, chunk) in,
// the field's bytes out -- which is why it is the corelib's and not emitted here
// (ARCHITECTURE §8, generator#345).
//
// The no_std accumulator holds finite storage, so it has a third answer: a split
// payload larger than that storage can never be assembled and is BufferFull, the
// same verdict a fixed-capacity destination gives when it overflows. fixlen_begin
// has already latched every declared field's schema maxlen at its LENGTH WORD and
// set `inv`, which outranks this arm at both feed() and finish(), so the arm is a
// backstop rather than a reachable verdict -- and a backstop that rejects, where
// the previous inline form would have waited for a completion that could not
// arrive and dropped the field in silence.
//
// Keyed on the CORELIB rather than the no_std build flag, for the same reason the
// accumulator's TYPE is: corelib-rs-no-std returns the Result whichever way the
// crate is built, so `corelib: rs-no-std` with `no_std: false` needs this arm too.
func (g *gen) emitPayloadFeed(f *rfile, name string) {
	if g.corelib == "rs-no-std" {
		f.line("        let %s = match self.acc.feed(total, offset, chunk) { Ok(Some(_v)) => _v, Ok(None) => return, Err(_) => { self.err = true; return; } };", name)
		return
	}
	f.line("        let %s = match self.acc.feed(total, offset, chunk) { Some(_v) => _v, None => return };", name)
}

// decodeModAllow sits on a message's private decoder module, whose name is the
// private channel `_<Message>__Decode` and so not snake_case.
const decodeModAllow = "#[allow(non_snake_case)] // the private channel: _<Message>__Decode"

func (g *gen) emitVisitor(f *rfile, msg *ir.Message, name string, fields []*ir.Field) {
	fs := g.frames(&ir.Message{Name: name, Fields: fields})
	use := visitorUseOf(fs)

	// §7.3 array-vs-scalar skip (generator#183). Emitting it needs an array_begin
	// override, which requires the `array` Cargo feature under no_std. The decoder
	// now provisions the full wire-type set unconditionally (generator#215), so the
	// feature is always on and hasCap("array") is always true — but keep the guard
	// so the emit stays tied to the feature it depends on. corelib-rs (std) compiles
	// every wire type in unconditionally, so it always needs the guard too.
	arrSkip := !g.noStd || g.hasCap("array")
	// array_begin is emitted for its own array-target work, and additionally
	// whenever the §7.3 guard needs a place to arm itself.
	emitArrayBegin := use.scalarArray || arrSkip

	// String/blob chunk reassembly is the corelib's `PayloadAcc` (corelib-rs#88,
	// corelib-rs-no-std#92): the same handful of lines for every schema, so the
	// crate holds one instead of inlining it per callback. Carried only when the
	// message actually has a string or blob field to reassemble.
	//
	// The no-std twin keeps its storage in the caller, so its capacity is named
	// here: the message's max encoded size, which bounds any single payload
	// inside it. corelib-rs-no-std requires a maxlen on every string/blob in BOTH
	// storage modes, so that bound always resolves from the schema, and
	// fixlen_begin has already refused an over-long payload at its LENGTH WORD
	// before a byte reaches the accumulator. A payload that gets past that word
	// therefore fits; the accumulator's own Err(Argument) arm below stays a
	// backstop, and `inv` outranks it wherever both could be set.
	//
	// Keyed on the CORELIB, not on the no_std build flag: PayloadAcc<N> is what
	// corelib-rs-no-std declares whichever way the crate is built, so
	// `corelib: rs-no-std` with `no_std: false` needs the parameter too. Reading
	// g.noStd here emitted the std spelling for that configuration and did not
	// compile (caught by the _review corpus, which is the only place that pairs
	// this corelib with an allocating build).
	needAcc := use.str || use.blob
	accType, accNew := "sofab::PayloadAcc", "sofab::PayloadAcc::new()"
	if g.corelib == "rs-no-std" {
		accType = fmt.Sprintf("sofab::PayloadAcc<%d>", g.messageSize(name, fields).Size)
	}

	// Wrap the decoder in a private module so _Loc / _V don't clash across
	// messages in a multi-message crate. The module is the private channel
	// (_M__Decode) and everything it declares starts with `_`, so the
	// `use super::*` that brings in the schema's types never loses one of them
	// to a local of the same name (ARCHITECTURE §8, "Naming"); the corelib is
	// spelled sofab:: throughout. The incremental decoder is part of the public
	// API, so it is re-exported under the message's role name (M__Decoder).
	mod := privateIdent(msg, "Decode")
	f.line("pub use %s::_Decoder as %s;", mod, roleIdent(msg, "Decoder"))
	f.line(decodeModAllow)
	f.line("mod %s {", mod)
	f.line("    use super::*;")
	f.blank()
	// Bounded decode stack for the no_std profile. Only LIVE scopes are stacked --
	// a sequence opened inside a skipped subtree is depth-counted in `dead` instead
	// (see sequence_begin) -- so a chain of live scopes, one entry per reachable
	// frame, is what has to fit. Without that, the stack was sized from the SCHEMA
	// while its depth came from the WIRE (up to MAX_DEPTH == 255, §4.9/§6.2, since
	// an unknown sequence may nest arbitrarily), and the surplus pushes were
	// dropped: the matching pops then restored the wrong scope and a field written
	// after the unwind bound nowhere (generator#283 / Crucible F-0055). The min-4
	// floor is slack: a message with no sequence of its own needs exactly one entry
	// (the root, held while its skipped subtree is open).
	//
	// One path can still push repeatedly without descending: an over-index wrapper
	// element (a refused sofab::seq::reserve_elem) returns with cur left on the array frame so its own
	// sequence_end pops the entry back off. It has set self.inv by then, so such a
	// message is InvalidMsg whatever the stack does -- and an overflow there is
	// reported (err) rather than silently dropped.
	stackCap := len(fs)
	if stackCap < 4 {
		stackCap = 4
	}
	if !g.noStd {
		stackCap = stdStackCap(fs)
	}
	// The sticky lim flag exists only when a receiver-side decode limit is
	// active (generator#102) — std profile only, so the no_std inits never carry it.
	limInit := ""
	if g.limits.any() {
		limInit = ", lim: false"
	}
	askipInit := ""
	if arrSkip {
		askipInit = ", askip: 0"
	}
	if use.scalarArray {
		askipInit += ", afill: 0"
	}
	// Element-index slots (generator#247); the field order in a struct literal is
	// free, so they simply follow the rest of the state.
	ixVars := ixVarsOf(fs)
	for _, ix := range ixVars {
		askipInit += ", " + ix + ": 0"
	}
	// Live counts of the reused wrapper arrays (generator#755), one slot each.
	lives := liveFrames(fs)
	if len(lives) > 0 {
		askipInit += fmt.Sprintf(", lv: [0; %d]", len(lives))
	}
	accInit := ""
	if needAcc {
		accInit = ", acc: " + accNew
	}
	vInit := fmt.Sprintf("let mut v = _V { m: &mut m, stack: [_Loc::Root; %d], sp: 0, cur: _Loc::Root, dead: 0%s, err: false, inv: false%s%s };", stackCap, accInit, limInit, askipInit)
	if g.noStd {
		vInit = fmt.Sprintf("let mut v = _V { m: &mut m, stack: heapless::Vec::new(), cur: _Loc::Root, dead: 0%s, err: false, inv: false%s };", accInit, askipInit)
	}
	// Infallible, best-effort decode: kept for back-compat. It discards feed's
	// Result and returns whatever was filled, so it can never reject malformed
	// input — prefer try_decode when the accept/reject verdict matters.
	f.line("    pub fn decode(data: &[u8]) -> %s {", name)
	f.line("        let mut m = %s::default();", name)
	if len(lives) > 0 {
		f.line("        let lv;")
	}
	f.line("        {")
	f.line("            %s", vInit)
	f.line("            let mut is = sofab::IStream::new();")
	f.line("            let _ = is.feed(data, &mut v);")
	if len(lives) > 0 {
		f.line("            lv = v.lv;")
	}
	f.line("        }")
	if len(lives) > 0 {
		f.line("        _trim(&mut m, lv);")
	}
	f.line("        m")
	f.line("    }")
	f.blank()
	if g.reuse() {
		g.emitTryDecodeInto(f, name, strings.Replace(vInit, "m: &mut m,", "m: &mut *m,", 1), fields, lives)
		g.emitTrim(f, fs, name, lives)
		g.emitRearm(f, fs, name, fields, lives)
	} else {
		g.emitTryDecodeOwned(f, name, vInit)
	}

	// --- incremental decoder -------------------------------------------------
	//
	// decode/try_decode above own the IStream and the visitor for the length of
	// one call, so the caller must have the whole message as one contiguous
	// slice. The corelib does not require that -- IStream::feed is incremental
	// and reports Incomplete so it can be called again -- but the generated API
	// gave no way to hold the parse state across calls. At a transport that
	// means buffering the entire message before decoding it, which is what
	// streaming exists to avoid, and on a constrained target it means RAM for
	// the whole message.
	//
	// The decoder owns the message and the visitor's persistent state as plain
	// fields; _V borrows them for the duration of one feed and is destructured
	// afterwards, so nothing here is self-referential.
	g.emitDecoder(f, name, fs, stackCap, needAcc, accType, accNew, arrSkip, use.scalarArray, ixVars, lives)
	g.emitVisitorBody(f, fs, name, fields, use, stackCap, needAcc, accType, arrSkip, emitArrayBegin, ixVars, lives)
}

// emitTryDecodeOwned is corelib-rs-no-std's try_decode: a fresh message per
// call, handed back on success (see gen.reuse).
func (g *gen) emitTryDecodeOwned(f *rfile, name, vInit string) {
	// Fallible decode: surfaces the corelib's accept/reject decision. IStream::feed
	// detects malformed input and returns Err, but the infallible decode above drops
	// it, so the public Rust API could otherwise never reject (generator#79).
	f.line("    pub fn try_decode(data: &[u8]) -> Result<%s, DecodeError> {", name)
	f.line("        let mut m = %s::default();", name)
	g.emitTryDecodeBody(f, vInit, nil)
	f.line("        Ok(m)")
	f.line("    }")
	f.blank()
}

// emitTryDecodeBody is the part of try_decode both signatures share: one feed
// over the whole buffer, then the verdict, in the order §5.2 ranks them. With
// live counts (generator#755) the reused arrays are cut to them first, on a
// refusal as on success -- an omitted array, a cut-off input and an error never
// reach the arrays' own end, so their earlier decode's tail would otherwise stay.
func (g *gen) emitTryDecodeBody(f *rfile, vInit string, lives []frame) {
	f.line("        let overflow;")
	f.line("        let invalid;")
	if g.limits.any() {
		f.line("        let limited;")
	}
	// feed's structural verdict is captured, NOT propagated with `?` here: a
	// message that is both malformed (a schema-bound violation the visitor flagged
	// in v.inv) AND truncated must report INVALID, because §5.2 makes INVALID
	// dominate INCOMPLETE ("malformed regardless of what follows"). Propagating the
	// feed error first would surface the truncation and discard the INVALID signal
	// (generator#190). So read the sticky flags, apply the INVALID check, and only
	// then surface feed's Incomplete/InvalidMsg.
	f.line("        let fed;")
	if len(lives) > 0 {
		f.line("        let lv;")
	}
	f.line("        {")
	f.line("            %s", vInit)
	f.line("            let mut is = sofab::IStream::new();")
	f.line("            fed = is.feed(data, &mut v);")
	f.line("            overflow = v.err;")
	f.line("            invalid = v.inv;")
	if g.limits.any() {
		f.line("            limited = v.lim;")
	}
	if len(lives) > 0 {
		f.line("            lv = v.lv;")
	}
	f.line("        }")
	if len(lives) > 0 {
		f.line("        _trim(m, lv);")
	}
	f.line("        // A scalar array carried more elements than its schema `maxcount`, an")
	f.line("        // invalid-UTF-8 string, an over-length string/blob, or an over-index")
	f.line("        // wrapper element: INVALID, and it dominates a truncated tail (S5.2).")
	f.line("        if invalid { return Err(DecodeError::Sofab(sofab::Error::InvalidMsg)); }")
	if g.limits.any() {
		f.line("        // A structural INVALID from feed still dominates: those bytes are")
		f.line("        // malformed regardless of what follows (S5.2.3).")
		f.line("        if let Err(sofab::Error::InvalidMsg) = fed { return Err(DecodeError::Sofab(sofab::Error::InvalidMsg)); }")
		f.line("        // An unbounded field exceeded a configured receiver-side decode")
		f.line("        // limit: reject, never clamp -- and report it AHEAD of a truncated")
		f.line("        // tail. The cap was decided at the count/length header (S6.2.1), the")
		f.line("        // rejection is terminal (S6.3), and no continuation can lift it, so")
		f.line("        // Incomplete would tell the caller to feed bytes that cannot help.")
		f.line("        if limited { return Err(DecodeError::Sofab(sofab::Error::LimitExceeded)); }")
	}
	f.line("        // Nothing refused above: now surface feed's own verdict. A structural")
	f.line("        // InvalidMsg rides `?`; Status::Incomplete does NOT -- the corelib leaves")
	f.line("        // the end-of-input judgement to the caller (S5.2.4) because only the")
	f.line("        // caller's framing knows whether more bytes come, and this entry point IS")
	f.line("        // that framing: it was handed the whole buffer, so an Incomplete here is")
	f.line("        // a truncated message and is rejected, not returned half-filled (S7).")
	f.line("        if fed? == sofab::Status::Incomplete { return Err(DecodeError::Incomplete); }")
	f.line("        // A fixed-capacity field overflowed during the fill:")
	f.line("        // report it rather than return a silently-truncated value.")
	f.line("        if overflow { return Err(DecodeError::Sofab(sofab::Error::BufferFull)); }")
}

// emitDecoder emits the incremental decoder (see emitVisitor).
func (g *gen) emitDecoder(f *rfile, name string, fs []frame, stackCap int, needAcc bool, accType, accNew string, arrSkip, scalarArray bool, ixVars []string, lives []frame) {
	stateFields := g.visitorState(stackCap, needAcc, accType, accNew, arrSkip, scalarArray, ixVars, len(lives))
	f.line("    /// Incremental decoder: hold one and feed the message as bytes arrive.")
	f.line("    ///")
	f.line("    /// The wire format has no end marker at the top level -- a message ends")
	f.line("    /// where its bytes end -- so `feed` cannot tell you the message is")
	f.line("    /// complete, and does not try to. Its verdict is about the bytes handed")
	f.line("    /// in, and it is a `Status`, not an error: `Status::Complete` means they")
	f.line("    /// ended on a clean field boundary (the message COULD end here),")
	f.line("    /// `Status::Incomplete` means they ended mid-field. Neither is a failure")
	f.line("    /// mid-stream, which is why both live in the success arm (S5.2.1). The")
	f.line("    /// caller's own framing -- a length prefix, a datagram boundary, a closed")
	f.line("    /// socket -- decides when to stop; `finish` then gives the verdict for the")
	f.line("    /// message as a whole, and is the only place a trailing `Status::Incomplete`")
	f.line("    /// becomes the rejection `DecodeError::Incomplete`.")
	f.line("    ///")
	f.line("    /// Every `Err` from `feed` is terminal: discard the decoder.")
	f.line("    pub struct _Decoder {")
	f.line("        m: %s,", name)
	f.line("        is: sofab::IStream,")
	for _, sf := range stateFields {
		f.line("        %s: %s,", sf.name, sf.typ)
	}
	f.line("    }")
	f.blank()
	f.line("    impl _Decoder {")
	f.line("        pub fn new() -> Self {")
	inits := make([]string, 0, len(stateFields))
	for _, sf := range stateFields {
		inits = append(inits, fmt.Sprintf("%s: %s", sf.name, sf.init))
	}
	f.line("            Self { m: %s::default(), is: sofab::IStream::new(), %s }", name, strings.Join(inits, ", "))
	f.line("        }")
	f.blank()
	f.line("        /// Feed the next chunk. `Ok(Status::Complete)` if it ended on a field")
	f.line("        /// boundary, `Ok(Status::Incomplete)` if it ended mid-field -- see the")
	f.line("        /// type docs: neither answers whether the MESSAGE is done, only whether")
	f.line("        /// these bytes were. `Err` is a refusal, and it is terminal.")
	f.line("        pub fn feed(&mut self, chunk: &[u8]) -> Result<sofab::Status, sofab::Error> {")
	f.line("            let fed = {")
	takes := make([]string, 0, len(stateFields))
	names := make([]string, 0, len(stateFields))
	for _, sf := range stateFields {
		names = append(names, sf.name)
		if sf.copy {
			takes = append(takes, fmt.Sprintf("%s: self.%s", sf.name, sf.name))
		} else {
			takes = append(takes, fmt.Sprintf("%s: core::mem::take(&mut self.%s)", sf.name, sf.name))
		}
	}
	f.line("                let mut v = _V { m: &mut self.m, %s };", strings.Join(takes, ", "))
	f.line("                let r = self.is.feed(chunk, &mut v);")
	f.line("                // `..` covers `m`, ending its borrow before the write-back.")
	f.line("                let _V { %s, .. } = v;", strings.Join(names, ", "))
	for _, sf := range stateFields {
		f.line("                self.%s = %s;", sf.name, sf.name)
	}
	f.line("                r")
	f.line("            };")
	f.line("            // INVALID dominates a truncated tail (S5.2), so it is reported")
	f.line("            // ahead of feed's own Incomplete verdict.")
	f.line("            if self.inv { return Err(sofab::Error::InvalidMsg); }")
	if g.limits.any() {
		f.line("            // A crossed receiver cap is TERMINAL (S6.3): surface it on the very")
		f.line("            // feed that crossed it rather than at finish(), so a caller does not")
		f.line("            // keep reading a stream this decoder has already refused.")
		f.line("            if self.lim { return Err(sofab::Error::LimitExceeded); }")
	}
	f.line("            fed")
	f.line("        }")
	f.blank()
	f.line("        /// Take the decoded message once the caller's framing says the input")
	f.line("        /// is over. Applies the same checks as try_decode, including that the")
	f.line("        /// stream actually ended at a clean boundary -- a truncated message")
	f.line("        /// must be rejected, not returned half-filled.")
	f.line("        pub fn finish(mut self) -> Result<%s, DecodeError> {", name)
	f.line("            if self.inv { return Err(DecodeError::Sofab(sofab::Error::InvalidMsg)); }")
	if g.limits.any() {
		f.line("            // Ahead of the end-of-input probe: a crossed cap is terminal and")
		f.line("            // was decided at a header, so it must not be downgraded to the")
		f.line("            // Incomplete a truncated tail would report (S6.2.1/S6.3).")
		f.line("            if self.lim { return Err(DecodeError::Sofab(sofab::Error::LimitExceeded)); }")
	}
	f.line("            // An empty chunk probes end-of-input without supplying any: Complete")
	f.line("            // only when nothing is half-read. The caller's framing has said the")
	f.line("            // input is over, so an Incomplete here is truncation -- rejected,")
	f.line("            // never handed back as a silently partial value (S7).")
	f.line("            if self.feed(&[])? == sofab::Status::Incomplete {")
	f.line("                return Err(DecodeError::Incomplete);")
	f.line("            }")
	f.line("            if self.err { return Err(DecodeError::Sofab(sofab::Error::BufferFull)); }")
	if len(lives) > 0 {
		// A repeated wrapper started its live count over (§7.4); the slots
		// its earlier occurrence filled past it go now.
		f.line("            _trim(&mut self.m, self.lv);")
	}
	f.line("            Ok(self.m)")
	f.line("        }")
	f.line("    }")
	f.blank()
	f.line("    impl Default for _Decoder {")
	f.line("        fn default() -> Self { Self::new() }")
	f.line("    }")
	f.blank()
}

// emitVisitorBody emits the visitor itself: _Loc, _V and the Visitor impl.
func (g *gen) emitVisitorBody(f *rfile, fs []frame, name string, fields []*ir.Field, use visitorUse, stackCap int, needAcc bool, accType string, arrSkip, emitArrayBegin bool, ixVars []string, lives []frame) {

	// _Loc enum. Dead is the SKIPPED-SUBTREE scope: sequence_begin moves here for
	// any (scope, id) the schema does not declare, and every callback arm is keyed
	// to a real scope, so nothing matches while cur is Dead and the whole subtree
	// is discarded. See the sequence_begin default arm (generator#268/#272).
	f.line("#[derive(Clone, Copy, PartialEq)]")
	// A variant spells the schema path it stands for (Root_a_b): the field names
	// stay readable in the dispatch arms, and the enum is private to the module.
	// An underscore inside a field name is doubled (locChild), so the path a.b
	// and a field a_b are two variants, not one defined twice.
	f.line("#[allow(non_camel_case_types)] // variants spell the schema path (Root_a_b), not a type name")
	f.line("enum _Loc {")
	for _, fr := range fs {
		f.line("    %s,", fr.loc)
	}
	f.line("    Dead,")
	f.line("}")
	f.blank()

	f.line("struct _V<'a> {")
	// A message with no fields binds nothing, so no arm ever reads `m`
	// (generator#738). The borrow still has to be held -- the visitor is handed
	// the destination -- so the field stays and says why it is unread.
	if len(fs) == 0 || len(fields) == 0 {
		f.line("    #[allow(dead_code)] // a type with no fields binds nothing")
	}
	f.line("    m: &'a mut %s,", name)
	if g.noStd {
		// Heap-free: bounded location stack.
		f.line("    stack: heapless::Vec<_Loc, %d>,", stackCap)
	} else {
		// Fixed, sized from the schema (stdStackCap): no heap allocation per decode.
		f.line("    stack: [_Loc; %d],", stackCap)
		f.line("    sp: usize,")
	}
	f.line("    cur: _Loc,")
	f.line("    dead: u16, // depth of the skipped subtree cur sits in (see sequence_begin)")
	if needAcc {
		f.line("    acc: %s,", accType)
	}
	// Sticky decode-failure flag: a no_std fixed-capacity fill that overflows
	// (heapless String/Vec push past capacity) sets this so try_decode can report
	// it instead of silently truncating (generator#82). The std profile has no
	// fixed capacity, so it never sets it.
	f.line("    err: bool,")
	// Sticky malformed-message flag: a native array delivered more elements than
	// its schema `maxcount` capacity (generator#100). MESSAGE_SPEC 3+7 make this
	// INVALID, so try_decode must reject — clamping is non-conformant.
	f.line("    inv: bool,")
	// Sticky limit-exceeded flag: an unbounded field's declared wire count/length
	// exceeded a configured max_dyn_* receiver cap (generator#102); try_decode
	// rejects with LimitExceeded. Emitted only when a limit is active (std profile).
	if g.limits.any() {
		f.line("    lim: bool,")
	}
	// §7.3 array-vs-scalar skip counter (generator#183): an integer array whose id
	// is declared as a SCALAR is a wire-type contradiction and must be skipped like
	// an unknown id. corelib-rs delivers array elements through the same
	// unsigned()/signed() callbacks a lone scalar uses, so the id dispatch alone
	// cannot tell them apart; array_begin arms this with the announced element
	// count and the callbacks discard exactly that many.
	if arrSkip {
		f.line("    askip: usize, // elements left to discard from a wire-type-contradictory array")
	}
	// §7.3 mirror (generator#188): a bare scalar delivered at a native-array id
	// would land in that array's fill arm as element 0. array_begin arms this with
	// the announced count at legitimate native-array positions; a fill runs only
	// while it is positive, so an unarmed bare scalar (afill == 0) is skipped.
	if use.scalarArray {
		f.line("    afill: usize, // elements still expected by an armed native-array fill (S7.3)")
	}
	// The array index of the element each struct/union wrapper array is currently
	// decoding (generator#247): the element id IS that index (S5.1), and a flat
	// visitor has no child-visitor object to carry it, so the element location
	// addresses its object through this slot instead of the last one pushed.
	for _, ix := range ixVars {
		f.line("    %s: usize, // index of the wrapper-array element currently decoding", ix)
	}
	// The live count of each reused wrapper array (generator#755): how many of
	// its slots this decode has made; the slots past it hold an earlier decode's
	// storage until sofab::seq::reuse_* resets them or _trim cuts them.
	if len(lives) > 0 {
		f.line("    lv: [usize; %d], // live counts of the reused wrapper arrays", len(lives))
	}
	f.line("}")
	f.blank()

	// refuse records a sofab::seq verdict in the sticky flags try_decode surfaces.
	// The corelib decides the CATEGORY (Schema bound -> InvalidMsg, receiver cap ->
	// LimitExceeded, a full fixed-capacity container -> Argument); the generated
	// code only files it. Emitted only where a wrapper array exists, so a message
	// without one carries no dead method.
	if hasSeqFrame(fs) {
		f.line("impl _V<'_> {")
		f.line("    #[inline]")
		f.line("    fn refuse(&mut self, e: sofab::Error) {")
		f.line("        match e {")
		f.line("            sofab::Error::InvalidMsg => self.inv = true,")
		if g.limits.any() {
			f.line("            sofab::Error::LimitExceeded => self.lim = true,")
		}
		f.line("            _ => self.err = true,")
		f.line("        }")
		f.line("    }")
		f.line("}")
		f.blank()
	}

	f.line(visitorClippyAllow)
	// The flat visitor assigns into deprecated fields (self.m.<path>) directly, so
	// suppress the deprecated lint over the whole impl when any reachable field is
	// deprecated; keeps the generated crate warning-clean.
	for _, fr := range fs {
		if fieldsHaveDeprecated(fr.fields) {
			f.line("#[allow(deprecated)]")
			break
		}
	}
	f.line("impl<'a> sofab::Visitor for _V<'a> {")

	// unsigned: u*/bitfield scalars, bool, and unsigned/bool/bitfield array elements
	arms := &rfile{}
	for _, fr := range fs {
		switch fr.kind {
		case fkStruct:
			for _, fld := range fr.fields {
				switch {
				case fld.Kind == ir.KindU8 || fld.Kind == ir.KindU16 || fld.Kind == ir.KindU32 || fld.Kind == ir.KindU64 || fld.Kind == ir.KindBitfield:
					arms.line("            (_Loc::%s, %d) => { %s%s },", fr.loc, fld.ID, widthGuard(fld.Kind, fld.Ref), setLeaf(fr, fld, "value as "+g.rustType(fld)))
				case fld.Kind == ir.KindBool:
					arms.line("            (_Loc::%s, %d) => %s,", fr.loc, fld.ID, setLeaf(fr, fld, "value != 0"))
				case fld.Kind == ir.KindArray && isUnsignedElem(fld.Elem):
					g.emitNativeArrayStore(arms, fr, fld, fmt.Sprintf("value as %s", numRustType(fld.Elem)))
				case fld.Kind == ir.KindArray && fld.Elem == ir.KindBool:
					g.emitNativeArrayStore(arms, fr, fld, "value != 0")
				case fld.Kind == ir.KindArray && fld.Elem == ir.KindBitfield:
					g.emitNativeArrayStore(arms, fr, fld, fmt.Sprintf("value as %s", bitfieldBacking(fld.ElemRef.Target)))
				}
			}
		case fkNestedNative:
			var store string
			switch {
			case isUnsignedElem(fr.elemKind):
				store = g.rowStore(fr, "value as "+numRustType(fr.elemKind))
			case fr.elemKind == ir.KindBool:
				store = g.rowStore(fr, "value != 0")
			case fr.elemKind == ir.KindBitfield:
				store = g.rowStore(fr, "value as "+bitfieldBacking(fr.elemRef.Target))
			default:
				continue
			}
			if g.limits.arrayHas && fr.elemDyn {
				store = g.limArrayStore(store)
			}
			arms.line("            (_Loc::%s, _) => { %s%s%s; },", fr.loc, fillGuard, arrayWidthGuard(fr.elemKind, fr.elemRef), store)
		}
	}
	g.emitScalarVisit(f, "unsigned", "sofab::Unsigned", arms, arrSkip)

	// signed: i*/enum scalars + signed/enum array elements
	arms = &rfile{}
	for _, fr := range fs {
		switch fr.kind {
		case fkStruct:
			for _, fld := range fr.fields {
				switch {
				case fld.Kind == ir.KindI8 || fld.Kind == ir.KindI16 || fld.Kind == ir.KindI32 || fld.Kind == ir.KindI64:
					arms.line("            (_Loc::%s, %d) => { %s%s },", fr.loc, fld.ID, widthGuard(fld.Kind, fld.Ref), setLeaf(fr, fld, "value as "+g.rustType(fld)))
				case fld.Kind == ir.KindEnum:
					arms.line("            (_Loc::%s, %d) => { %s%s },", fr.loc, fld.ID, widthGuard(fld.Kind, fld.Ref), setLeaf(fr, fld, "value as "+enumBacking(fld.Ref.Target)))
				case fld.Kind == ir.KindArray && isSignedElem(fld.Elem):
					g.emitNativeArrayStore(arms, fr, fld, fmt.Sprintf("value as %s", numRustType(fld.Elem)))
				case fld.Kind == ir.KindArray && fld.Elem == ir.KindEnum:
					g.emitNativeArrayStore(arms, fr, fld, fmt.Sprintf("value as %s", enumBacking(fld.ElemRef.Target)))
				}
			}
		case fkNestedNative:
			var store string
			switch {
			case isSignedElem(fr.elemKind):
				store = g.rowStore(fr, "value as "+numRustType(fr.elemKind))
			case fr.elemKind == ir.KindEnum:
				store = g.rowStore(fr, "value as "+enumBacking(fr.elemRef.Target))
			default:
				continue
			}
			if g.limits.arrayHas && fr.elemDyn {
				store = g.limArrayStore(store)
			}
			arms.line("            (_Loc::%s, _) => { %s%s%s; },", fr.loc, fillGuard, arrayWidthGuard(fr.elemKind, fr.elemRef), store)
		}
	}
	g.emitScalarVisit(f, "signed", "sofab::Signed", arms, arrSkip)

	if use.fp32 {
		if g.floatRuns() {
			g.emitFloatRunVisit(f, fs, ir.KindFP32, "fp32", "f32", 4)
		} else {
			g.emitFloatVisit(f, fs, ir.KindFP32, "fp32", "f32", arrSkip)
		}
	}
	if use.fp64 {
		if g.floatRuns() {
			g.emitFloatRunVisit(f, fs, ir.KindFP64, "fp64", "f64", 8)
		} else {
			g.emitFloatVisit(f, fs, ir.KindFP64, "fp64", "f64", arrSkip)
		}
	}

	g.emitFixlenBegin(f, fs, use)

	if use.str {
		// string: scalar strings + string-array elements
		f.line("    fn string(&mut self, id: sofab::Id, total: usize, offset: usize, chunk: &[u8]) {")
		g.emitDestGuard(f, fs, ir.KindString)
		if g.limits.stringHas {
			g.emitLimitGuard(f, fs, ir.KindString, "MAX_DYN_STRING_LEN")
		}
		if g.fixedFields() {
			// Same strict rule as the std profile, and stated in the output for the
			// same reason: it is the decision a reader of the generated crate would
			// otherwise have to reconstruct.
			f.line("        // A Rust string type is Unicode, so a string is always strict. Invalid")
			f.line("        // UTF-8 is the INVALID decode outcome (self.inv -> Error::InvalidMsg),")
			f.line("        // never a lossy U+FFFD and never empty; the two Rust profiles agree")
			f.line("        // (subsumes #80). The verdict is passed on the ASSEMBLED payload, which")
			f.line("        // is why it sits after the feed and not per chunk.")
			g.emitPayloadFeed(f, "_p")
			f.line("        let _s = match core::str::from_utf8(_p) { Ok(_v) => _v, Err(_) => { self.inv = true; \"\" } };")
			f.line("        match (self.cur, id) {")
			for _, fr := range fs {
				if fr.kind == fkSeqArr && fr.elemKind == ir.KindString {
					// clear() FIRST: the element is REPLACED, not appended to. A repeated
					// element id is last-occurrence-wins (MESSAGE_SPEC §7.4), and chunk
					// reassembly already happened above (`acc`), so every arm here
					// receives one complete value. Without the clear a second occurrence
					// concatenated onto the first, and the capacity check below — written
					// for an empty destination — then tripped into Error::BufferFull on
					// any repeat at any size (generator#273 / Crucible F-0048).
					if fr.live >= 0 {
						// reuse_leaf resets the slot itself (the element type's
						// clear(), keeping its buffer), so the push needs no clear.
						f.line("            (_Loc::%s, _) => { %smatch %s { Ok(_e) => { let _ = _e.push_str(_s); if _e.len() != _s.len() { self.err = true; } } Err(_e) => { %s } } }", fr.loc, g.limGate(fr.cap), g.reuseLeaf(fr), seqRefuse)
						continue
					}
					f.line("            (_Loc::%s, _) => { %smatch sofab::seq::reserve_elem(&mut %s, id, %s) { Ok(_e) => { _e.clear(); let _ = _e.push_str(_s); if _e.len() != _s.len() { self.err = true; } } Err(_e) => { %s } } }", fr.loc, g.limGate(fr.cap), fr.path, g.seqBound(fr.cap), seqRefuse)
				}
				for _, fld := range fr.fields {
					if fld.Kind != ir.KindString {
						continue
					}
					if viaOption(fr, fld) {
						// A union option is selected here, at the completion store,
						// once the whole payload is assembled -- never per chunk.
						f.line("            (_Loc::%s, %d) => { let _d = %s; _d.clear(); let _ = _d.push_str(_s); if _d.len() != _s.len() { self.err = true; } }", fr.loc, fld.ID, memberRef(fr, fld))
						continue
					}
					f.line("            (_Loc::%s, %d) => { %s.%s.clear(); let _ = %s.%s.push_str(_s); if %s.%s.len() != _s.len() { self.err = true; } }", fr.loc, fld.ID, fr.path, rustIdent(fld.Name), fr.path, rustIdent(fld.Name), fr.path, rustIdent(fld.Name))
				}
			}
			f.line("            _ => {}")
			f.line("        }")
			f.line("    }")
		} else if g.reuse() {
			g.emitStringInPlace(f, fs)
		} else {
			f.line("        // A Rust string type is Unicode, so a string is always strict. Invalid")
			f.line("        // UTF-8 is the INVALID decode outcome (self.inv -> Error::InvalidMsg),")
			f.line("        // never a lossy U+FFFD and never empty; the two Rust profiles agree")
			f.line("        // (subsumes #80). The verdict is passed on the ASSEMBLED payload, which")
			f.line("        // is why it sits after the feed and not per chunk.")
			g.emitPayloadFeed(f, "_p")
			f.line("        let _s = match core::str::from_utf8(_p) { Ok(_v) => _v.to_owned(), Err(_) => { self.inv = true; String::new() } };")
			f.line("        match (self.cur, id) {")
			for _, fr := range fs {
				if fr.kind == fkSeqArr && fr.elemKind == ir.KindString {
					f.line("            (_Loc::%s, _) => { %sif let Err(_e) = sofab::seq::place_elem(&mut %s, id, %s, _s) { %s } }", fr.loc, g.limGate(fr.cap), fr.path, g.seqBound(fr.cap), seqRefuse)
				}
				for _, fld := range fr.fields {
					if fld.Kind == ir.KindString {
						f.line("            (_Loc::%s, %d) => %s,", fr.loc, fld.ID, setLeaf(fr, fld, "_s"))
					}
				}
			}
			f.line("            _ => {}")
			f.line("        }")
			f.line("    }")
		}
	}

	if use.blob {
		// blob: scalar blobs + blob-array elements.
		//
		// The destination gate is the string callback's, and it belongs here for
		// the half of its reason that has nothing to do with encoding. A blob at a
		// (loc, id) this message does not bind still went through emitPayloadFeed,
		// i.e. into `self.acc`, which sizes its buffer from the wire `total` and
		// copies the payload in -- and only then did the match below find no arm
		// and drop it. A 1 MiB blob at an unknown id therefore cost 1 MiB for a
		// field nobody reads: a payload MATERIALIZED where MESSAGE_SPEC §7.3 says
		// the bytes are walked over, and storage sized from the wire for a value
		// that is never delivered (CORELIB_PLAN §6.2.1, §6.6, §6.7.2). Under
		// rs-no-std it is worse than waste: the accumulator is a fixed arena, so a
		// skipped blob bigger than it answered Err(Argument) -- BufferFull for the
		// WHOLE MESSAGE, measured. A sender adding a field this receiver has not
		// been rebuilt for is the ordinary forward-compatibility case §7.3 exists
		// to make safe, so there the missing gate was a denial of service.
		//
		// §9.5.2 exempts Rust std from moving the receiver CAP into the corelib.
		// It exempts nothing from this: where the comparison lives is a separate
		// question from whether a skipped field is materialized at all.
		f.line("    fn blob(&mut self, id: sofab::Id, total: usize, offset: usize, chunk: &[u8]) {")
		g.emitDestGuard(f, fs, ir.KindBlob)
		if g.limits.blobHas {
			g.emitLimitGuard(f, fs, ir.KindBlob, "MAX_DYN_BLOB_LEN")
		}
		if g.fixedFields() {
			g.emitPayloadFeed(f, "_b")
			f.line("        match (self.cur, id) {")
			for _, fr := range fs {
				if fr.kind == fkSeqArr && fr.elemKind == ir.KindBlob {
					// The blob twin of the string arm above: replace, never append
					// (generator#273 / F-0048).
					if fr.live >= 0 {
						f.line("            (_Loc::%s, _) => { %smatch %s { Ok(_e) => { let _ = _e.extend_from_slice(_b); if _e.len() != total { self.err = true; } } Err(_e) => { %s } } }", fr.loc, g.limGate(fr.cap), g.reuseLeaf(fr), seqRefuse)
						continue
					}
					f.line("            (_Loc::%s, _) => { %smatch sofab::seq::reserve_elem(&mut %s, id, %s) { Ok(_e) => { _e.clear(); let _ = _e.extend_from_slice(_b); if _e.len() != total { self.err = true; } } Err(_e) => { %s } } }", fr.loc, g.limGate(fr.cap), fr.path, g.seqBound(fr.cap), seqRefuse)
				}
				for _, fld := range fr.fields {
					if fld.Kind != ir.KindBlob {
						continue
					}
					if viaOption(fr, fld) {
						f.line("            (_Loc::%s, %d) => { let _d = %s; _d.clear(); let _ = _d.extend_from_slice(_b); if _d.len() != total { self.err = true; } }", fr.loc, fld.ID, memberRef(fr, fld))
						continue
					}
					f.line("            (_Loc::%s, %d) => { %s.%s.clear(); let _ = %s.%s.extend_from_slice(_b); if %s.%s.len() != total { self.err = true; } }", fr.loc, fld.ID, fr.path, rustIdent(fld.Name), fr.path, rustIdent(fld.Name), fr.path, rustIdent(fld.Name))
				}
			}
			f.line("            _ => {}")
			f.line("        }")
			f.line("    }")
		} else if g.reuse() {
			g.emitBlobInPlace(f, fs)
		} else {
			g.emitPayloadFeed(f, "_p")
			f.line("        let _b = _p.to_vec();")
			f.line("        match (self.cur, id) {")
			for _, fr := range fs {
				if fr.kind == fkSeqArr && fr.elemKind == ir.KindBlob {
					f.line("            (_Loc::%s, _) => { %sif let Err(_e) = sofab::seq::place_elem(&mut %s, id, %s, _b) { %s } }", fr.loc, g.limGate(fr.cap), fr.path, g.seqBound(fr.cap), seqRefuse)
				}
				for _, fld := range fr.fields {
					if fld.Kind == ir.KindBlob {
						f.line("            (_Loc::%s, %d) => %s,", fr.loc, fld.ID, setLeaf(fr, fld, "_b"))
					}
				}
			}
			f.line("            _ => {}")
			f.line("        }")
			f.line("    }")
		}
	}

	if emitArrayBegin {
		// array_begin resets a native-array target (a scalar array field) or opens
		// the row an id names (a nested native array).
		//
		// Every native array is cleared, whatever its declared `maxcount`. The wire
		// count M IS the array's length (MESSAGE_SPEC §3) -- `maxcount: N` is a
		// capacity that bounds M and sizes the container, never a length that
		// pre-fills it -- so the M elements that arrive are the whole value and
		// there is no [M, N) tail to size, wipe or refill.
		//
		// The target match is keyed by (kind, loc, id), not just (loc, id): a
		// fixlen array announces its element SUBTYPE, and a declared fp32[N] is
		// only reached by an Fp32 header. An fp64 header at that id contradicts
		// the declared type, so the whole field is skipped (§7.3) -- it is not
		// that field's value, so its schema `maxcount` is not this header's bound
		// and its container is not cleared. Both of those live INSIDE the arm,
		// behind the kind test, for exactly that reason: the header must fall
		// through to the discard counter armed above, never to a reject.
		//
		// Integer arrays keep the kind-agnostic `_` pattern, and that is a KNOWN
		// GAP, not a claim that there is nothing to guard. An fp32/fp64 (or
		// mis-signed integer) header arriving at a declared integer array id still
		// reaches that field's arm here: it applies the field's schema `maxcount`
		// bound to a count that is not the field's, and clears the container --
		// while the discard counter armed above is simultaneously throwing the
		// elements away. The two halves contradict each other.
		//
		// Since generator#505 that arm PRE-ALLOCATES as well as clears, so a
		// mistyped header now also costs the declared field a reserve_exact it will
		// never fill. That is a widening of this gap rather than a new one — the
		// reserve rides the same already-wrong path, is bounded by the same schema
		// `maxcount`, and is bounded again by reserveArg's ceiling — but it is worth
		// naming here, because it is what the gap now costs.
		//
		// It is left alone deliberately. That face is generator#254 / Crucible
		// F-0039, which was fixed for java and csharp only and never for rust; it
		// is a different codegen path (its primary form is a non-fixlen
		// ARRAY_SIGNED header at a u8[] slot) and it is tracked on its own. Fixing
		// it here would change what an over-count MIS-TYPED header decodes to in
		// rust, which is outside what the fixlen-subtype work decides. rust is the
		// last of the six backends still carrying it: java, csharp, zig, go and
		// dart all key their integer arms by kind.
		f.line("    fn array_begin(&mut self, id: sofab::Id, kind: sofab::ArrayKind, count: usize) {")
		g.emitArraySkipArm(f, fs, use, arrSkip)
		g.emitArrayFillArm(f, fs, use.scalarArray)
		f.line("        match (kind, self.cur, id) {")
		for _, fr := range fs {
			switch fr.kind {
			case fkStruct:
				for _, fld := range fr.fields {
					if fld.Kind == ir.KindArray && isNativeArrayElem(fld.Elem) {
						kp := arrayKindPat(fld.Elem)
						// In a union this is also the switch: member() selects the
						// option, reached only past the kind-keyed pattern (§7.3).
						clear := member(fr, fld) + ".clear()"
						if fld.HasCount {
							// Over-count reject at the count header (generator#216 / F-0032):
							// a wire element count above the schema `maxcount` N is INVALID
							// (MESSAGE_SPEC §3+§7), and deciding it HERE — before the elements
							// are read — makes INVALID dominate a truncated tail per §5.2. A
							// check only at the element store never fires when truncation cuts
							// the array short of N, so an over-count-AND-truncated array would
							// misreport INCOMPLETE.
							//
							// It sits inside the kind-keyed arm (generator#259 / F-0042): the
							// count word is read before the fixlen_word, so a bound applied on
							// the strength of the count alone would reject a header that turns
							// out to belong to no declared field at all.
							//
							// And it DISARMS THE FILL (fillReject, generator#508). "Before the
							// elements are read" describes when the decision is taken, not what
							// the decision does to them: the flag it sets is read at the end of
							// the decode, so the corelib delivers all `count` of them anyway.
							// Without the disarm they were pushed into a container the schema
							// bounds at N -- 8 MB for a forged count of a million, on a field
							// whose declared storage is 32 bytes.
							reserve := g.reserveCount(member(fr, fld), fld.Count)
							if reserve != "" && viaOption(fr, fld) {
								// clear + pre-size: bind the accessor's result once.
								clear, reserve = fmt.Sprintf("let _d = %s; _d.clear()", memberRef(fr, fld)), g.reserveCount("_d", fld.Count)
							}
							f.line("            (%s, _Loc::%s, %d) => { %s%s%s },", kp, fr.loc, fld.ID, fillReject(fmt.Sprintf("count > %d", fld.Count), "inv"), clear, reserve)
							continue
						}
						// Unbounded array under an active receiver cap (generator#102):
						// reject an over-cap wire count at the header, before any
						// elements accumulate -- and disarm the fill, so "before any
						// elements accumulate" stays true of the elements that arrive
						// AFTER it (generator#508). This arm's store also carries the
						// `if !self.lim` drop, which has covered the same field since
						// #102; the disarm is what makes the two arms agree on the
						// mechanism rather than only on the outcome.
						if g.limits.arrayHas {
							f.line("            (%s, _Loc::%s, %d) => { %s%s },", kp, fr.loc, fld.ID, fillReject("count > MAX_DYN_ARRAY_COUNT", "lim"), clear)
							continue
						}
						f.line("            (%s, _Loc::%s, %d) => %s,", kp, fr.loc, fld.ID, clear)
					}
				}
			case fkNestedNative:
				// The row's element id IS its index in the outer array (§5.1), so the
				// row is OPENED AT out[id] -- grown into with empty rows, never
				// appended. Appending was id-blind: an interior row equal to the
				// element default (the empty row) is omitted by a conformant encoder
				// (§2) and leaves an id gap, which would then shift every later row
				// down by one. The over-index reject runs first, so it also bounds the
				// gap-fill against an amplification DoS -- a bound this collector did
				// not have before.
				//
				// Both of the row's schema bounds are decided here, at the header
				// (rowGuards): the ROW id against the outer `maxcount`, and the row's own
				// element count against the INNER `maxcount`. The inner bound is the twin
				// of the top-level over-count reject above -- without it a `count: M`
				// row is not a bound at all on decode, and a row grows to whatever
				// element count the wire announces (std) or silently drops the excess
				// past its heapless capacity (no_std), instead of INVALID per §3+§7.
				//
				// Keyed by the row's own element subtype for the same reason as the
				// leaf arms: an fp64 row header at a declared fp32 row is a skipped
				// field, so neither of these bounds is its bound.
				//
				// The row is RESET last (rowReserve, sofab::seq::reserve_row): cleared, because
				// §7.4 makes an array wrapper replace rather than merge and a repeated
				// row id used to push on top of the previous occurrence
				// (generator#509), then pre-sized to the count rowGuards just checked,
				// because the M elements that follow are the row's whole value and it
				// is the same field the leaf arms are, one level down (generator#505).
				// The clear is emitted for every profile; the pre-size is silent when
				// the inner bound is a receiver cap rather than a schema `maxcount`, for
				// the reason reserveCount gives.
				f.line("            (%s, _Loc::%s, _) => { %s%s self.%s = id as usize; },",
					arrayKindPat(fr.elemKind), fr.loc, g.rowGuards(fr), g.rowReserve(fr), fr.ixVar)
			}
		}
		f.line("            _ => {}")
		f.line("        }")
		f.line("    }")
	}

	// sequence_begin/sequence_end are emitted UNCONDITIONALLY, even for a message
	// that declares no sequence of its own. The corelib cannot know which ids the
	// schema declares, so it delivers every sequence and the generated code decides
	// -- which means a message with no override at all would let the CHILDREN of an
	// unknown sequence arrive with cur still on the enclosing scope and bind there
	// (generator#268 / Crucible F-0044). Overriding it is what makes the skip real.
	{
		// sequence_begin: push current, descend. String/blob/composite array fields
		// clear their Vec on entry; struct/nested-array wrapper frames push a fresh
		// element and descend on each per-element sequence_begin.
		var arms []string
		add := func(format string, a ...any) { arms = append(arms, fmt.Sprintf(format, a...)) }
		byLoc := map[string]frame{}
		for _, fr := range fs {
			byLoc[fr.loc] = fr
		}
		for _, fr := range fs {
			switch fr.kind {
			case fkStruct:
				for _, fld := range fr.fields {
					switch {
					case (fld.Kind == ir.KindStruct || fld.Kind == ir.KindUnion) && fr.union != nil:
						// A struct/union option is selected where its frame opens,
						// so an empty frame still switches (MESSAGE_SPEC §7.4.1); a
						// held one is kept and its scope continues (§7.4 merge).
						add("            (_Loc::%s, %d) => { %s; _Loc::%s },", fr.loc, fld.ID, member(fr, fld), locChild(fr.loc, fld.Name))
					case fld.Kind == ir.KindStruct || fld.Kind == ir.KindUnion:
						add("            (_Loc::%s, %d) => _Loc::%s,", fr.loc, fld.ID, locChild(fr.loc, fld.Name))
					case fld.Kind == ir.KindArray && isWrapperElem(fld.Elem):
						if af := byLoc[locChild(fr.loc, fld.Name)]; af.live >= 0 {
							// The wrapper replaces (§7.4) by starting the live count
							// over; the slots it held stay, as storage for the
							// elements that follow, and _trim cuts the rest at the end.
							add("            (_Loc::%s, %d) => { self.lv[%d] = 0; _Loc::%s },", fr.loc, fld.ID, af.live, af.loc)
							continue
						}
						add("            (_Loc::%s, %d) => { %s.clear(); _Loc::%s },", fr.loc, fld.ID, member(fr, fld), locChild(fr.loc, fld.Name))
					}
				}
			case fkStructArr:
				if fr.live >= 0 {
					// A reused destination (generator#755): an element an earlier
					// decode left at this index is reset in place, keeping its storage;
					// one this decode already made is handed back to merge into (§7.4).
					// Bound, verdicts and gap fill are reserve_elem's.
					add("            (_Loc::%s, _) => { %sif let Err(_e) = sofab::seq::reuse_elem(&mut %s, %s, id, %s, %s) { %s return; } self.%s = id as usize; _Loc::%s },",
						fr.loc, g.limGate(fr.cap), fr.path, liveCount(fr), g.seqBound(fr.cap), fr.elemReset, seqRefuse, fr.ixVar, fr.elemLoc)
					continue
				}
				// generator#247: the element id IS the array index (§5.1), so the
				// element is PLACED at out[id] after gap-filling with default
				// elements -- exactly like the leaf string/blob path above -- and
				// never appended. sofab::seq::reserve_elem checks the index FIRST, so
				// the bound also bounds the gap-fill (and, on no_std, keeps the index
				// inside the heapless capacity); an existing element is left alone, so
				// a re-opened struct merges (§7.4). Returning early on a refusal leaves
				// cur on the array frame, which the element's own sequence_end pops
				// back off the already-pushed stack.
				add("            (_Loc::%s, _) => { %sif let Err(_e) = sofab::seq::reserve_elem(&mut %s, id, %s) { %s return; } self.%s = id as usize; _Loc::%s },",
					fr.loc, g.limGate(fr.cap), fr.path, g.seqBound(fr.cap), seqRefuse, fr.ixVar, fr.elemLoc)
			case fkArrArr:
				if fr.live >= 0 {
					add("            (_Loc::%s, _) => { %sif let Err(_e) = sofab::seq::reuse_row(&mut %s, %s, id, %s) { %s return; } self.%s = id as usize; _Loc::%s },",
						fr.loc, g.limGate(fr.cap), fr.path, liveCount(fr), g.seqBound(fr.cap), seqRefuse, fr.ixVar, fr.elemLoc)
					continue
				}
				// Same rule as fkStructArr above: the element id IS the row's index
				// (§5.1), so the row is placed at out[id] rather than appended -- an
				// interior all-default row is omitted (§2) and leaves an id gap that
				// an appending collector would close, shifting every later row down.
				//
				// And then, unlike fkStructArr, the row is RESET (reserve_row rather
				// than reserve_elem, generator#523): this frame's element is itself an
				// ARRAY, so §7.4 makes a repeated element id REPLACE it whole, where
				// the struct element one arm up continues its scope and merges. The
				// corelib clears only after its index check passed, so a rejected
				// element id cannot wipe a valid earlier row.
				add("            (_Loc::%s, _) => { %sif let Err(_e) = sofab::seq::reserve_row(&mut %s, id, %s) { %s return; } self.%s = id as usize; _Loc::%s },",
					fr.loc, g.limGate(fr.cap), fr.path, g.seqBound(fr.cap), seqRefuse, fr.ixVar, fr.elemLoc)
			}
		}
		// The default arm is a SKIP, not "stay where you are". An id the schema does
		// not declare here -- an unknown sequence (§5.2/§4.9), or a sequence landing
		// on a position declared as something else (§7.3) -- must be discarded WHOLE,
		// children included. Keeping cur put let those children bind into the
		// enclosing scope: a child id 3 inside an unknown sequence set the root's own
		// field 3 (generator#268), and a sequence opened at a string-array element
		// position bound its string as that element (generator#272).
		//
		// A sequence opened while cur is already Dead is DEPTH-COUNTED, not stacked:
		// every scope inside a skipped subtree is Dead, so the stack would only
		// record which level to return to -- and `dead` records that in two bytes,
		// whatever the wire nests. That is what keeps the stack bounded by the
		// number of reachable frames rather than by MAX_DEPTH (255): the no_std
		// stack is a fixed-capacity heapless::Vec, and stacking dead levels let a
		// legal message overrun it, after which the surplus pops restored the WRONG
		// scope and a field written after the unwind bound nowhere -- accepted, and
		// silently missing a field (generator#283 / Crucible F-0055).
		// `id` is only read by the arms; without any, name it _id so the generated
		// crate stays warning-clean.
		idParam := "id"
		if len(arms) == 0 {
			idParam = "_id"
		}
		f.line("    fn sequence_begin(&mut self, %s: sofab::Id) {", idParam)
		f.line("        // Inside a skipped subtree: count the level and stay Dead.")
		f.line("        if self.cur == _Loc::Dead { self.dead = self.dead.saturating_add(1); return; }")
		if g.noStd {
			// The stack is sized for a chain of live scopes and dead levels are
			// counted rather than stacked, so a well-formed message cannot get here
			// (an over-index element chain can, and has already set inv). Either
			// way the push returns a Result, and DROPPING it is exactly what turned
			// an overrun into a silent wrong value. Report it instead: sticky err
			// surfaces as Error::BufferFull, and the level is entered as a skipped
			// subtree so a scope that was never stacked can never be popped into.
			f.line("        if self.stack.push(self.cur).is_err() { self.err = true; self.dead = self.dead.saturating_add(1); self.cur = _Loc::Dead; return; }")
		} else {
			// The std stack is a fixed array of stdStackCap entries, and the same
			// argument holds: only an over-index / over-cap wrapper element (inv or
			// lim already set, and both dominate err at every verdict) can push
			// past a chain of live scopes. The overflow is handled exactly like
			// no_std's -- reported, and entered as a skipped subtree -- rather than
			// indexing out of bounds.
			f.line("        if let Some(_slot) = self.stack.get_mut(self.sp) { *_slot = self.cur; self.sp += 1; } else { self.err = true; self.dead = self.dead.saturating_add(1); self.cur = _Loc::Dead; return; }")
		}
		if len(arms) == 0 {
			// The message declares no sequence at all, so every sequence that arrives
			// is unknown. A match with only a wildcard would be a Clippy
			// match_single_binding in generated code; the assignment says the same.
			f.line("        self.cur = _Loc::Dead;")
		} else {
			f.line("        self.cur = match (self.cur, id) {")
			for _, a := range arms {
				f.line("%s", a)
			}
			f.line("            _ => _Loc::Dead,")
			f.line("        };")
		}
		f.line("    }")
		f.line("    fn sequence_end(&mut self) {")
		f.line("        // Closing a level of a skipped subtree: nothing was stacked for it.")
		f.line("        if self.dead > 0 { self.dead -= 1; return; }")
		// Nothing to reconcile here: the wrapper array's decoded length is *highest
		// present id + 1* (MESSAGE_SPEC §5.1) and every element that carries it has
		// already been placed. A declared `maxcount: N` is a capacity, so there is no
		// fill-to-N -- filling would turn the M elements the wire carried into N,
		// which is a different value.
		if g.noStd {
			f.line("        self.cur = self.stack.pop().unwrap_or(_Loc::Root);")
		} else {
			f.line("        self.cur = if self.sp > 0 { self.sp -= 1; self.stack[self.sp] } else { _Loc::Root };")
		}
		f.line("    }")
	}

	f.line("}") // impl Visitor
	f.line("}") // mod _<Message>__Decode
	f.blank()
}

// emitDestGuard emits the skip gate at the very top of the string and blob
// callbacks (CORELIB_PLAN §6.4, generator#257): "skipped fields are never
// validated", and — the half that made it a blob gate too — never materialized.
// Skipping is a length jump over bytes that are not inspected (§5.2), so the
// destination is resolved FIRST: every (loc, id) that declares a payload of
// this kind, plus the wrapper-sequence rows whose element kind matches, falls
// through; anything else returns right here.
//
// Returning here is what makes the skip a true skip: an unknown id, or a §7.3
// wire-type contradiction routed down the same path, never accumulates into
// the shared `acc` (so a later declared field cannot inherit its bytes and no
// buffer is sized from the wire for it, §6.6), never transcodes, and never
// trips the sticky `inv` flag. Without it a 3-byte isolate carrying a lone
// continuation byte at an undeclared id turned an otherwise valid message into
// INVALID, and a 1 MiB blob at an undeclared id was copied out whole.
//
// Placed ahead of the receiver-cap guard, which is already destination-scoped
// and therefore unaffected — §5.2's INVALID-over-INCOMPLETE ordering is
// preserved.
func (g *gen) emitDestGuard(f *rfile, fs []frame, kind ir.Kind) {
	var arms []string
	for _, fr := range fs {
		if fr.kind == fkSeqArr && fr.elemKind == kind {
			arms = append(arms, fmt.Sprintf("            (_Loc::%s, _) => {},", fr.loc))
		}
		for _, fld := range fr.fields {
			if fld.Kind == kind {
				arms = append(arms, fmt.Sprintf("            (_Loc::%s, %d) => {},", fr.loc, fld.ID))
			}
		}
	}
	if len(arms) == 0 {
		return
	}
	f.line("        // A payload this scope does not declare is skipped: its bytes are jumped")
	f.line("        // over, never inspected. Resolve the destination first and leave before a")
	f.line("        // byte is buffered, decoded or checked.")
	f.line("        match (self.cur, id) {")
	for _, a := range arms {
		f.line("%s", a)
	}
	f.line("            _ => return,")
	f.line("        }")
}

// emitLimitGuard emits the receiver-side decode-limit pre-check (generator#102)
// at the top of the string/blob callback, before any accumulation: every
// schema-unbounded field of that kind (no maxlen — scalar fields and wrapper-
// sequence elements alike) gets a (loc, id) arm that rejects a declared `total`
// above the configured cap by setting the sticky lim flag and bailing out.
// Placing the check ahead of the single-shot/chunked split covers both paths,
// and on a chunked payload every later chunk re-hits the guard, so nothing is
// ever buffered. Bounded fields get no arm: their schema maxlen governs them.
// Emitted only when the limit is active, i.e. never under no_std.
func (g *gen) emitLimitGuard(f *rfile, fs []frame, kind ir.Kind, constName string) {
	var arms []string
	for _, fr := range fs {
		if fr.kind == fkSeqArr && fr.elemKind == kind && fr.elemDyn {
			arms = append(arms, fmt.Sprintf("            (_Loc::%s, _) => if total > %s { self.lim = true; return; },", fr.loc, constName))
		}
		for _, fld := range fr.fields {
			if fld.Kind == kind && !fld.HasMaxlen {
				arms = append(arms, fmt.Sprintf("            (_Loc::%s, %d) => if total > %s { self.lim = true; return; },", fr.loc, fld.ID, constName))
			}
		}
	}
	if len(arms) == 0 {
		return
	}
	f.line("        // Unbounded fields under an active receiver cap:")
	f.line("        // reject an over-cap declared total before any bytes accumulate.")
	f.line("        match (self.cur, id) {")
	for _, a := range arms {
		f.line("%s", a)
	}
	f.line("            _ => {}")
	f.line("        }")
}

// emitFixlenBegin latches every schema bound a fixlen field's LENGTH WORD already
// decides, at that word (CORELIB_PLAN §5.2, generator#267).
//
// The bounds themselves are not new -- a scalar/element `maxlen` and a wrapper
// element's `id >= count` were both already rejected. They were rejected in the
// PAYLOAD callback, which only fires once payload bytes arrive. So a message
// truncated immediately after the length word never reached them and reported
// INCOMPLETE, while the same bytes read whole are INVALID. §5.2 makes INVALID
// dominate INCOMPLETE precisely because the violation is already established by
// the bytes seen; corelib-rs#47 / corelib-rs-no-std#68 added the hook that makes
// the verdict available there.
//
// Everything sits inside the DECLARED-subtype match. The hook fires for whatever
// fixlen subtype arrived at a field id -- the corelib resolves what arrived but
// cannot know what was declared -- so a contradicting subtype must not be
// measured against this field's bound; that is a §7.3 skip. Same rule as #224 /
// #259, applied one position over.
//
// The payload-side guards STAY. They are unreachable for a message that gets this
// far, and they are the only thing still bounding a consumer built against a
// corelib whose hook predates this.
//
// The RECEIVER CAPS are latched here for the same reason and were the half left
// behind: `02 a2 06` -- a length word declaring 100 bytes on a field capped at 8,
// then end of input -- reached no payload callback at all and answered
// INCOMPLETE, telling a caller to keep feeding a stream this decoder had already
// refused. CORELIB_PLAN §6.2.1 puts the cap "at the count/length header, before
// the allocation it is meant to prevent", and §6.3 makes the rejection terminal;
// ARCHITECTURE §9.5 states the consequence outright -- "a claimed oversize fails
// fast even if the payload never arrives". The array count cap already fired at
// its own count header, so this closes the one kind that did not.
func (g *gen) emitFixlenBegin(f *rfile, fs []frame, use visitorUse) {
	str := g.fixlenBeginArms(fs, ir.KindString, g.strCapConst())
	blob := g.fixlenBeginArms(fs, ir.KindBlob, g.blobCapConst())
	if len(str) == 0 && len(blob) == 0 {
		return
	}
	f.line("    fn fixlen_begin(&mut self, id: sofab::Id, subtype: sofab::FixlenType, total: usize) {")
	f.line("        // Every bound below is fully established by the LENGTH WORD, so it is")
	f.line("        // decided here rather than once payload bytes arrive: a message that ends")
	f.line("        // right after this word reaches no payload callback at all, and both")
	f.line("        // verdicts outrank the INCOMPLETE it would otherwise report -- INVALID by")
	f.line("        // S5.2, an over-cap length by S6.2.1 (\"at the count/length header, before")
	f.line("        // the allocation it is meant to prevent\") and S6.3, which makes the")
	f.line("        // refusal terminal. The subtype match is S7.3 -- a contradicting fixlen")
	f.line("        // kind at this id is a SKIPPED field, not this field's length, and a")
	f.line("        // skipped field is never capped.")
	f.line("        match subtype {")
	for _, a := range []struct {
		variant string
		arms    []string
	}{{"Str", str}, {"Blob", blob}} {
		if len(a.arms) == 0 {
			continue
		}
		f.line("            sofab::FixlenType::%s => match (self.cur, id) {", a.variant)
		for _, arm := range a.arms {
			f.line("%s", arm)
		}
		f.line("                _ => {}")
		f.line("            },")
	}
	f.line("            _ => {}")
	f.line("        }")
	f.line("    }")
	_ = use
}

// strCapConst / blobCapConst name the receiver cap that governs a schema-
// unbounded field of that kind, or "" where this build configured none (the
// no_std profile, whose bounded containers carry the ceiling instead). They
// exist so the length-word check and the payload-callback check name the same
// constant rather than each spelling it out.
func (g *gen) strCapConst() string {
	if g.limits.stringHas {
		return "MAX_DYN_STRING_LEN"
	}
	return ""
}

func (g *gen) blobCapConst() string {
	if g.limits.blobHas {
		return "MAX_DYN_BLOB_LEN"
	}
	return ""
}

// fixlenBeginArms builds the (location, id) arms for one fixlen subtype: a
// wrapper element carries its array's over-index bound AND its element bound, a
// scalar field carries its own. The over-index reject comes first -- an element
// that is not this array's element at all must not have its length measured
// against the array's element bound.
//
// Which bound a field gets is the §6.2.1 exclusivity rule, and it decides the
// CATEGORY as well as the number: a schema `maxlen` is a statement about
// validity, so its breach is `inv` (InvalidMsg); a schema-unbounded field is
// governed by the receiver's configured cap, whose breach is `lim`
// (LimitExceeded, a policy verdict on well-formed bytes). Never both, and never
// one wearing the other's category.
func (g *gen) fixlenBeginArms(fs []frame, kind ir.Kind, capName string) []string {
	// The cap only exists where this build configured one; on no_std there is
	// none and every unbounded field falls through with no arm at all.
	capped := capName != ""
	var arms []string
	for _, fr := range fs {
		if fr.kind == fkSeqArr && fr.elemKind == kind && (fr.cap >= 0 || fr.emax >= 0 || (capped && fr.elemDyn)) {
			body := ""
			if fr.cap >= 0 {
				body += fmt.Sprintf("if let Err(_e) = sofab::seq::check_index(id, %s) { %s return; }; ", g.seqBound(fr.cap), seqRefuse)
			}
			switch {
			case fr.emax >= 0:
				body += fmt.Sprintf("if total > %d { self.inv = true; return; }; ", fr.emax)
			case capped && fr.elemDyn:
				body += fmt.Sprintf("if total > %s { self.lim = true; return; }; ", capName)
			}
			arms = append(arms, fmt.Sprintf("                (_Loc::%s, _) => { %s},", fr.loc, body))
		}
		for _, fld := range fr.fields {
			if fld.Kind != kind {
				continue
			}
			switch {
			case fld.HasMaxlen:
				arms = append(arms, fmt.Sprintf("                (_Loc::%s, %d) => if total > %d { self.inv = true; return; },", fr.loc, fld.ID, fld.Maxlen))
			case capped:
				arms = append(arms, fmt.Sprintf("                (_Loc::%s, %d) => if total > %s { self.lim = true; return; },", fr.loc, fld.ID, capName))
			}
		}
	}
	return arms
}

// emitNativeArrayStore emits one match arm for a direct native array element: a
// `.push(rhs)` into the field's container, which array_begin cleared. Every
// native array takes the same shape, `maxcount: N` or not -- the wire count M IS
// the array's length (MESSAGE_SPEC §3), so the elements that arrive are simply
// collected, and the container's capacity (a schema-sized heapless::Vec under
// no_std) is N. An over-count array was already rejected at its count header
// (INVALID per §3+§7, never clamped -- generator#100/#216), which is also what
// DISARMS THE FILL, so no element of a rejected array reaches this push at all
// (fillReject, generator#508). Before that disarm the sentence above was true of
// a heapless Vec<_, N> only -- its push drops what does not fit -- and false of
// the std Vec<T> this same arm serves, which grew to the whole announced count.
func (g *gen) emitNativeArrayStore(f *rfile, fr frame, fld *ir.Field, rhs string) {
	store := g.pushExpr(member(fr, fld), rhs)
	if g.limits.arrayHas && !fld.HasCount {
		store = g.limArrayStore(store)
	}
	// arrayWidthGuard AFTER fillGuard: an element only breaches the declared width
	// once it is actually being stored (§7.1). Ahead of the fill check it would
	// reject a bare scalar at an array id, which §7.3 says to skip.
	f.line("            (_Loc::%s, %d) => { %s%s%s; },", fr.loc, fld.ID, fillGuard, arrayWidthGuard(fld.Elem, fld.ElemRef), store)
}

// fillGuard fronts every native-array fill arm (generator#188): the fill runs
// only while array_begin has this array armed (afill > 0). A bare scalar at an
// array id arrives with afill == 0 — no array_begin preceded it — so it returns
// without storing and is skipped like an unknown id, the mirror of the askip
// guard that skips an array delivered at a scalar id (MESSAGE_SPEC §7.3).
const fillGuard = "if self.afill == 0 { return; } self.afill -= 1; "

// widthGuard returns the §7.1 reject clause for a store into a destination the
// schema declares with Kind k (and, for a composite kind, the named type ref
// carries the rest of the declaration), or "" when nothing reachable can breach
// the bound — the 64-bit kinds, whose range IS the accumulator's, and an enum or
// bitfield whose implied width is that same 64-bit accumulator.
//
// What the schema declares is what binds, and every declaration binds a WIDTH
// (MESSAGE_SPEC §1/§7.1, documentation#32): an out-of-range value is INVALID and
// must be neither masked to the width nor kept, and without this clause the
// `value as u8` that follows is exactly the mask the clause forbids. For an
// `enum` or a `bitfield` the width is the one the declaration IMPLIES — the
// smallest signed type holding every constant, the smallest unsigned type
// holding the highest `pos` (§1) — and declaredWidthCond answers for those.
// Either way it is the same sticky flag, and so the same Error::InvalidMsg, as
// the maxlen and count guards.
//
// Placement matters as much as the comparison. In an ARRAY arm the clause goes
// *after* fillGuard, never before: a value arriving at an array id with no
// array_begin in front of it is a §7.3 skip, and rejecting it ahead of the fill
// check would turn that skip into a spurious INVALID.
//
// The comparison form follows from the carrier: a u* destination and a bitfield
// are delivered through unsigned() as an Unsigned, where only the upper bound is
// reachable, while an i* destination and an enum arrive through signed() as a
// Signed and need both ends.
//
// Every position takes the same clause. The scalar, struct-member, struct-array
// member and union-member stores are ONE arm per kind serving four positions
// (the frames differ, the arm does not), and the two array positions route the
// same conditions through arrayWidthGuard — so a value the schema does not
// declare gets one verdict wherever it lands (generator#515/#516).
func widthGuard(k ir.Kind, ref *ir.TypeRef) string {
	cond := widthCond(k)
	if cond == "" {
		cond = declaredWidthCond(k, ref)
	}
	if cond == "" {
		return ""
	}
	return fmt.Sprintf("if %s { self.inv = true; return; }; ", cond)
}

// declaredWidthCond is the reject comparison for an `enum` and a `bitfield`,
// MESSAGE_SPEC §1: each is bound by the WIDTH its declaration implies — for an
// enum the smallest SIGNED type holding every declared constant, for a bitfield
// the smallest UNSIGNED type holding its highest declared `pos`. It returns ""
// for every other kind (widthCond owns those) and wherever the implied width is
// the 64-bit accumulator itself, where the test is a tautology and emitting it
// would be dead code a linter flags.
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
// Storage is still never the bound, even where the two coincide. Rust happens to
// hold each kind in exactly the integer its declaration implies (enumBackingKind,
// bitfieldBackingKind), but the value arrives in the corelib's 64-bit
// accumulator, so the comparison runs on the RAW carrier ahead of the narrowing
// `value as <backing>` cast — which is the only place it can catch anything at
// all, since that cast is itself the mask §7.1 forbids.
//
// Both literals stay unsuffixed, and that is now safe by construction:
// corelib-rs-no-std narrows Unsigned/Signed to 32 bits when its `value64`
// feature is off, and neither helper ever yields a bound outside i32 / u32 — the
// wider widths ARE the accumulator and answer ok == false.
func declaredWidthCond(k ir.Kind, ref *ir.TypeRef) string {
	switch k {
	case ir.KindEnum:
		lo, hi, ok := ir.EnumWidthRange(ref)
		if !ok {
			return ""
		}
		return fmt.Sprintf("value < %d || value > %d", lo, hi)
	case ir.KindBitfield:
		// One comparison, not a mask of the width: `value` is an unsigned carrier
		// here, so the lower end is unreachable and `value > hi` states the whole
		// bound. (Java spells the same bound as a mask because its `long` carries
		// an unsigned wire value with the sign bit set.)
		hi, ok := ir.BitfieldWidthMax(ref)
		if !ok {
			return ""
		}
		return fmt.Sprintf("value > %d", hi)
	}
	return ""
}

// widthCond is widthGuard's comparison alone, shared with arrayWidthGuard.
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

// elemWidthCond is widthCond over an ARRAY ELEMENT, and it answers for the two
// kinds widthCond cannot: `enum` and `bitfield`, whose declaration lives on the
// NAMED TYPE rather than on the Kind. ir.NarrowRange takes a Kind alone, so it
// returns !ok for both and the element store used to be emitted bare — a wire
// element of 1000 was truncated by the `as` cast into `[232]` / `[-24]` and the
// message decoded Ok, where every other narrow element (u8..i32) is InvalidMsg
// (generator#513).
//
// The bound is the width the DECLARATION implies (MESSAGE_SPEC §1), which in
// rust is the same number the element is stored in — but it is reached from the
// declaration, not read off the storage, because §1 leaves the carrier to the
// target and a backend that held the field wider would still owe the declared
// width. Deriving it in ir keeps every target on one number.
//
// An element is the position that makes the interval matter: it is consumed
// inside the corelib's array loop, so a bound has to cross that channel, and a
// width fits where the set/mask bound of generator#530 did not. That is §1's own
// stated reason for withdrawing the set reading.
func elemWidthCond(k ir.Kind, ref *ir.TypeRef) string {
	if cond := widthCond(k); cond != "" {
		return cond
	}
	return declaredWidthCond(k, ref)
}

// arrayWidthGuard is widthGuard inside a native-array FILL arm: the same §7.1
// comparison, but the reject also disarms the fill budget (generator#508).
//
// A scalar field's width reject can simply return — there is nothing left to
// deliver for it. An array element's cannot: the flag it sets is sticky and read
// at the end, so every REMAINING element of that array still arrives, still finds
// afill > 0, and still stores. The array's own count header was already checked,
// so this is not a second amplification class — the total stays inside the bound
// the receiver has already accepted — but it is the same defect one level down,
// and it makes the array collect a tail of elements past a value that invalidated
// it. Disarming here costs nothing: the branch already exists and already returns.
func arrayWidthGuard(k ir.Kind, ref *ir.TypeRef) string {
	cond := elemWidthCond(k, ref)
	if cond == "" {
		return ""
	}
	return fillReject(cond, "inv")
}

// limArrayStore wraps an unbounded-array element store so it is dropped once
// the sticky lim flag is set (generator#102): the over-cap array was rejected
// at its count header, so its elements must not accumulate either. For a
// nested-native array this also keeps the elements out of whatever row the index
// slot still names, after the tripped array_begin returned without opening a new
// one (rowStore's get_mut is what makes that a no-op rather than a panic).
//
// Since generator#508 the count header this describes ALSO disarms the fill, so
// for the field that tripped the cap the elements no longer reach this store at
// all. generator#511 asked whether that made the test redundant, at −0.36% of
// `rust-rs-unbounded` decode. IT DID NOT, and the redundancy is not even close to
// total — three arms set the sticky flag and disarm NOTHING, because no fill is
// armed at them: a wrapper element's over-cap index and a nested wrapper
// element's (the sofab::seq refusal, which returns rather than rejecting a fill that does
// not exist) and an over-cap string/blob length. After any of those, a
// well-formed count-less array LATER in the same message arrives with its own
// fill armed and the store is all that stands between it and the destination.
//
// What the test buys, both halves measured against corelib-rs 7599f9a and pinned
// by tests/conformance/rust/post_limit_fill.rs:
//
//   - `decode` — the infallible, best-effort entry point — hands back the message
//     it filled whatever the flags say, so this IS observable there: an over-cap
//     string at id 0 followed by a legal `nums` array returns `nums: []` with the
//     test and `nums: [1, 2, 3]` without it. `try_decode` and `Decoder` are
//     indifferent (LimitExceeded either way; `Decoder::m` is private and `finish`
//     consumes the decoder), which is exactly why the question could not be
//     settled on a verdict.
//   - A message ALREADY refused stops COLLECTING ELEMENTS into a later count-less
//     native array. The flags are surfaced at the end, not an abort channel, so
//     the corelib delivers the whole message regardless: 2000 legal matrix rows
//     behind an 11-byte breach cost 104 bytes/decode with the test and 32,104
//     without it.
//
// What it does NOT buy, because the two are easy to conflate: this wraps the
// ELEMENT store and nothing else. Container growth, the gap fill in
// array_begin/sequence_begin and a wrapper element's own store are a different
// question, and one it never answered — behind the same breach, at
// max_dyn_array_count 65536, a mat row header at index 65535 cost 1,572,872 bytes
// and an array<string> element there 1,572,875, breach or no breach. That is the
// generator#512 ceiling (cap × sizeof(slot), verdict Ok) reached by a message that
// also happens to be refused, not a bound this guard was ever holding. It is
// limGate that holds it now (generator#518), at the HEADER rather than per
// element; the two do not overlap, because a header refusal cannot reach a native
// array whose own header arrived before the breach.
//
// So the branch is not free, and it is not paying for nothing either. Emitted
// only on the std profile: rs-no-std resolves no limits at all and checkBounded
// refuses a count-less array there, allow_dynamic or not.
func (g *gen) limArrayStore(expr string) string {
	return fmt.Sprintf("{ if !self.lim { %s; } }", expr)
}

// floatRuns reports whether the corelib hands float array elements over in runs
// (corelib-rs: Visitor::fp32_run / fp64_run) instead of one by one through
// fp32() / fp64(). corelib-rs-no-std keeps the per-element delivery: it has one
// callback per kind, which is the smaller code.
func (g *gen) floatRuns() bool { return g.std() }

// emitFloatRunVisit emits the two callbacks of one float kind for a corelib with
// floatRuns: cb() stores scalar fields, cb_run() appends a run of array elements
// to the destination through sofab::arrays. An array never reaches cb(), nor a
// scalar cb_run(), so neither needs the askip discard (§7.3). The run callback
// stores only while array_begin has the array armed: a refused or mistyped
// header leaves afill at 0.
//
// cb_run() is emitted even where the message has no array of this kind: the
// trait's default passes every element on to cb(), which would store an array
// that arrives at a scalar's id.
func (g *gen) emitFloatRunVisit(f *rfile, fs []frame, kind ir.Kind, cb, rtype string, width int) {
	scalars, runs := &rfile{}, &rfile{}
	for _, fr := range fs {
		if fr.kind == fkNestedNative && fr.elemKind == kind {
			store := fmt.Sprintf("if let Some(_r) = %s.get_mut(self.%s) { sofab::arrays::append(_r, run); }", fr.path, fr.ixVar)
			if g.limits.arrayHas && fr.elemDyn {
				store = g.limArrayStore(store)
			}
			runs.line("            (_Loc::%s, _) => { %s; },", fr.loc, store)
			continue
		}
		for _, fld := range fr.fields {
			switch {
			case fld.Kind == kind:
				scalars.line("            (_Loc::%s, %d) => %s,", fr.loc, fld.ID, setLeaf(fr, fld, "value"))
			case fld.Kind == ir.KindArray && fld.Elem == kind:
				store := fmt.Sprintf("sofab::arrays::append(%s, run)", memberRef(fr, fld))
				if g.limits.arrayHas && !fld.HasCount {
					store = g.limArrayStore(store)
				}
				runs.line("            (_Loc::%s, %d) => { %s; },", fr.loc, fld.ID, store)
			}
		}
	}
	if scalars.b.Len() > 0 {
		f.line("    fn %s(&mut self, id: sofab::Id, value: %s) {", cb, rtype)
		f.line("        match (self.cur, id) {")
		f.b.WriteString(scalars.b.String())
		f.line("            _ => {}")
		f.line("        }")
		f.line("    }")
	}
	if runs.b.Len() == 0 {
		f.line("    fn %s_run(&mut self, _id: sofab::Id, _run: &[[u8; %d]]) {} // an array at a scalar id is skipped", cb, width)
		return
	}
	f.line("    fn %s_run(&mut self, id: sofab::Id, run: &[[u8; %d]]) {", cb, width)
	f.line("        if self.afill == 0 { return; }")
	f.line("        self.afill -= run.len();")
	f.line("        match (self.cur, id) {")
	f.b.WriteString(runs.b.String())
	f.line("            _ => {}")
	f.line("        }")
	f.line("    }")
}

func (g *gen) emitFloatVisit(f *rfile, fs []frame, kind ir.Kind, cb, rtype string, arrSkip bool) {
	f.line("    fn %s(&mut self, id: sofab::Id, value: %s) {", cb, rtype)
	g.emitArraySkipGuard(f, arrSkip)
	f.line("        match (self.cur, id) {")
	for _, fr := range fs {
		if fr.kind == fkNestedNative && fr.elemKind == kind {
			store := g.rowStore(fr, "value")
			if g.limits.arrayHas && fr.elemDyn {
				store = g.limArrayStore(store)
			}
			f.line("            (_Loc::%s, _) => { %s%s; },", fr.loc, fillGuard, store)
			continue
		}
		for _, fld := range fr.fields {
			switch {
			case fld.Kind == kind:
				f.line("            (_Loc::%s, %d) => %s,", fr.loc, fld.ID, setLeaf(fr, fld, "value"))
			case fld.Kind == ir.KindArray && fld.Elem == kind:
				g.emitNativeArrayStore(f, fr, fld, "value")
			}
		}
	}
	f.line("            _ => {}")
	f.line("        }")
	f.line("    }")
}

// rowStore pushes one element into the row of a nested-native array (an array
// whose elements are native arrays) that the element belongs to: the row at the
// index its own array_begin recorded, since the element id IS the row's index in
// the outer array (§5.1). `get_mut` rather than an index expression, so an
// element that arrives without its array_begin -- which is what a §7.3-skipped or
// limit-rejected header leaves behind -- is a no-op instead of a panic on
// untrusted input.
func (g *gen) rowStore(fr frame, val string) string {
	return fmt.Sprintf("if let Some(_r) = %s.get_mut(self.%s) { %s }", fr.path, fr.ixVar, g.pushFieldStmt("_r", val))
}

// pushExpr / pushFieldStmt handle the heapless-vs-heap container push: under
// no_std push returns a Result that must be consumed (let _ = ...); the std path
// uses a bare Vec push. A grown-into row is `Default::default()` on both, which
// is the empty container whichever one the profile chose.
func (g *gen) pushExpr(target, val string) string {
	if g.fixedFields() {
		return fmt.Sprintf("{ let _ = %s.push(%s); }", target, val)
	}
	return fmt.Sprintf("%s.push(%s)", target, val)
}

// pushFieldStmt is the same for a MESSAGE container, which follows the storage
// axis instead. The Result-consuming form is also correct for a Vec (push
// returns unit), so one form serves the mixed case a per-field bound produces.
func (g *gen) pushFieldStmt(target, val string) string {
	if g.fixedFields() {
		return fmt.Sprintf("let _ = %s.push(%s);", target, val)
	}
	return fmt.Sprintf("%s.push(%s);", target, val)
}

func isUnsignedElem(k ir.Kind) bool {
	return k == ir.KindU8 || k == ir.KindU16 || k == ir.KindU32 || k == ir.KindU64
}
func isSignedElem(k ir.Kind) bool {
	return k == ir.KindI8 || k == ir.KindI16 || k == ir.KindI32 || k == ir.KindI64
}

var _ = strings.TrimSpace
var _ = fmt.Sprintf

// vField is one field of the visitor's state that must survive between feed
// calls. `copy` marks a Copy type, which the decoder can read straight out of
// itself; the rest are moved out with core::mem::take.
type vField struct {
	name string
	typ  string
	init string
	copy bool
}

// visitorState lists the visitor's persistent fields — everything in V except
// the `&mut message` borrow. It is the single description used for the V
// construction inside decode/try_decode and for the incremental Decoder, so the
// two cannot drift apart.
func (g *gen) visitorState(stackCap int, needAcc bool, accType, accNew string, arrSkip, scalarArray bool, ixVars []string, nlive int) []vField {
	var out []vField
	if g.noStd {
		out = append(out, vField{"stack", fmt.Sprintf("heapless::Vec<_Loc, %d>", stackCap), "heapless::Vec::new()", false})
	} else {
		// A fixed array of a Copy type: copied in and out of V like the flags.
		out = append(out,
			vField{"stack", fmt.Sprintf("[_Loc; %d]", stackCap), fmt.Sprintf("[_Loc::Root; %d]", stackCap), true},
			vField{"sp", "usize", "0", true})
	}
	out = append(out,
		vField{"cur", "_Loc", "_Loc::Root", true},
		vField{"dead", "u16", "0", true})
	if needAcc {
		out = append(out, vField{"acc", accType, accNew, false})
	}
	out = append(out,
		vField{"err", "bool", "false", true},
		vField{"inv", "bool", "false", true})
	if g.limits.any() {
		out = append(out, vField{"lim", "bool", "false", true})
	}
	if arrSkip {
		out = append(out, vField{"askip", "usize", "0", true})
	}
	if scalarArray {
		out = append(out, vField{"afill", "usize", "0", true})
	}
	// One index slot per wrapper-array frame that decodes ELEMENTS at an id --
	// struct/union elements, wrapper rows and native rows: the array index of the
	// element currently being decoded (generator#247). It must survive between feed
	// calls, since an element can straddle a chunk boundary.
	for _, ix := range ixVars {
		out = append(out, vField{ix, "usize", "0", true})
	}
	// The live counts must survive between feed calls for the same reason: an
	// array can straddle a chunk boundary (generator#755).
	if nlive > 0 {
		out = append(out, vField{"lv", fmt.Sprintf("[usize; %d]", nlive), fmt.Sprintf("[0; %d]", nlive), true})
	}
	return out
}

// stdStackCap sizes the std decoder's location stack: the deepest frame's depth
// plus one. The stack holds one entry per live scope entered (dead levels are
// counted in `dead`, generator#283), so with cur on a frame of depth d it holds d
// entries, and a sequence_begin there pushes the d+1st -- whether it descends
// into a deeper frame or into a skipped subtree (Dead). The deepest frame's
// unknown child is therefore the longest chain a well-formed message can build.
//
// It used to be a Vec<_Loc>, which allocated at the first sequence_begin of
// EVERY decode -- the one allocation left in an allow_dynamic: false decode,
// which otherwise touches no heap. The bound is static, so the array costs
// nothing a Vec did not. The no_std profile keeps its heapless::Vec sized from
// the frame count (a looser bound, unchanged so the bare-metal footprint does not
// move).
func stdStackCap(fs []frame) int {
	d := 0
	for _, fr := range fs {
		if fr.depth > d {
			d = fr.depth
		}
	}
	return d + 1
}

// hasSeqFrame reports whether any frame is a wrapper array -- the frames whose
// arms call into sofab::seq and route a refusal through V::refuse.
func hasSeqFrame(fs []frame) bool {
	for _, fr := range fs {
		switch fr.kind {
		case fkSeqArr, fkStructArr, fkNestedNative, fkArrArr:
			return true
		}
	}
	return false
}
