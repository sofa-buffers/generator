package cpp

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	"github.com/sofa-buffers/generator/internal/ir"
	"github.com/sofa-buffers/generator/internal/naming"
)

func cfgString(cfg map[string]any, key, dflt string) string {
	if v, ok := cfg[key].(string); ok && v != "" {
		return v
	}
	return dflt
}

func cfgBool(cfg map[string]any, key string, dflt bool) bool {
	if v, ok := cfg[key].(bool); ok {
		return v
	}
	return dflt
}

// typeName is the C++ identifier of the named type under a graph key
// (assignNames).
func (g *gen) typeName(key string) string {
	return g.types[key]
}

// msgType is the C++ identifier of a message's struct (assignNames).
func (g *gen) msgType(m *ir.Message) string {
	return g.msgTypes[m]
}

// qualified is a message's struct as the project harness names it, from the
// global namespace: fully qualified, so neither a global name of the C library
// (a message `FILE`) nor the namespace itself can make it ambiguous.
func (g *gen) qualified(m *ir.Message) string {
	return "::" + g.ns + "::" + g.msgType(m)
}

// headerFile is the header a message's types land in: the message name
// lower-cased, underscores kept. Messages share one scope whose folds differ,
// so no two names share a lower-case spelling, and no two headers share a path
// on any filesystem. A stem Windows reserves as a device name (con, nul, com1,
// ...) takes a trailing underscore -- con_.hpp -- which no other message's
// header can have: a schema name never ends with "_". The name always ends in
// ".hpp" in the output root, where no header the build includes lives (the
// corelibs include theirs as "sofab/...", the harness's own is
// harness/_json.hpp).
// defsHeaderFile is the shared $defs header: every $defs type the messages use
// is defined there once, whichever messages use it. A message's header is its
// lower-cased name (or a device stem + "_"), and a schema name holds no "-", so
// no message header can be spelled like it; no header the build includes is,
// and its stem is not a Windows device name.
const defsHeaderFile = "sofab-defs.hpp"

func headerFile(m *ir.Message) string {
	stem := strings.ToLower(m.Name)
	if naming.IsDeviceStem(stem) {
		stem += "_"
	}
	return stem + ".hpp"
}

func (g *gen) cppType(f *ir.Field) string {
	switch f.Kind {
	case ir.KindU8:
		return "std::uint8_t"
	case ir.KindU16:
		return "std::uint16_t"
	case ir.KindU32:
		return "std::uint32_t"
	case ir.KindU64:
		return "std::uint64_t"
	case ir.KindI8:
		return "std::int8_t"
	case ir.KindI16:
		return "std::int16_t"
	case ir.KindI32:
		return "std::int32_t"
	case ir.KindI64:
		return "std::int64_t"
	case ir.KindFP32:
		return "float"
	case ir.KindFP64:
		return "double"
	case ir.KindBool:
		return "bool"
	case ir.KindString:
		// Static storage: a bounded string becomes sofab::FixedString<N>, heap-free
		// inline storage. Under allow_dynamic the same bounded field lives in a
		// std::string instead, sized to what the message carries; the maxlen then
		// rides into the decode path as an explicit reject rather than as the
		// container's capacity.
		//
		// An UNBOUNDED string has no N to size an inline buffer with, so it keeps
		// std::string whatever the switch says. On c-cpp that case cannot arise
		// (checkBounded); on cpp it is the per-field fallback that lets static
		// storage be turned on without touching the schema.
		if g.fixed && f.HasMaxlen {
			return fmt.Sprintf("sofab::FixedString<%d>", f.Maxlen)
		}
		return "std::string"
	case ir.KindBlob:
		// Static storage: a bounded blob becomes fixed-capacity inline storage (no
		// heap); allow_dynamic puts the same bounded blob in a std::vector, and an
		// unbounded one stays there regardless — as for strings above.
		if g.fixed && f.HasMaxlen {
			return fmt.Sprintf("sofab::FixedBytes<%d>", f.Maxlen)
		}
		return "std::vector<std::uint8_t>"
	case ir.KindEnum, ir.KindStruct, ir.KindUnion:
		return g.typeName(f.Ref.Key)
	case ir.KindBitfield:
		return bitfieldBacking(f.Ref.Target)
	case ir.KindArray:
		return g.cppArrayContainer(f.Elem, f.ElemRef, f.ElemItems, f.Count, f.ElemMaxHas, f.ElemMax)
	}
	return "void"
}

// cppExpectedWire returns the sofab::Wire member a field's header must carry for
// its schema-typed read() to be the right one, mirroring the encode side:
// unsigned integers, bool and bitfield -> Unsigned; signed integers and enum ->
// Signed; fp32/fp64, string and blob -> Fixlen; nested messages and composite
// (wrapper) arrays -> SequenceStart; native scalar arrays -> the matching
// Array* wire type.
func cppExpectedWire(fld *ir.Field) string {
	switch fld.Kind {
	case ir.KindU8, ir.KindU16, ir.KindU32, ir.KindU64, ir.KindBool, ir.KindBitfield:
		return "sofab::Wire::Unsigned"
	case ir.KindI8, ir.KindI16, ir.KindI32, ir.KindI64, ir.KindEnum:
		return "sofab::Wire::Signed"
	case ir.KindFP32, ir.KindFP64, ir.KindString, ir.KindBlob:
		return "sofab::Wire::Fixlen"
	case ir.KindStruct, ir.KindUnion:
		return "sofab::Wire::SequenceStart"
	case ir.KindArray:
		if !isNativeArrayElem(fld.Elem) {
			return "sofab::Wire::SequenceStart"
		}
		switch fld.Elem {
		case ir.KindI8, ir.KindI16, ir.KindI32, ir.KindI64, ir.KindEnum:
			return "sofab::Wire::ArraySigned"
		case ir.KindFP32, ir.KindFP64:
			return "sofab::Wire::ArrayFixlen"
		default: // u8/u16/u32/u64, bool, bitfield
			return "sofab::Wire::ArrayUnsigned"
		}
	}
	return "sofab::Wire::SequenceStart" // unreachable: keeps the switch total
}

// cppFixSubtype returns the sofab::Fix member a fixlen-framed kind must carry,
// or "" for a kind the wire type alone already settles.
func cppFixSubtype(k ir.Kind) string {
	switch k {
	case ir.KindFP32:
		return "sofab::Fix::Fp32"
	case ir.KindFP64:
		return "sofab::Fix::Fp64"
	case ir.KindString:
		return "sofab::Fix::String"
	case ir.KindBlob:
		return "sofab::Fix::Blob"
	}
	return ""
}

// cppNeedsWireGuard reports whether a field still needs a generated §7.3 guard.
//
// It never does any more. The comparison belongs in the corelib, where a typed
// read knows both the tag it declares and the one that was delivered, and both
// C++ corelibs now make it there: corelib-cpp inside every typed read (the seam),
// and the corelib-c-cpp wrapper either in
// the C decoder — which unbinds a contradicting read and skips the field like an
// unknown id — or, where the arm has to touch its destination before binding it,
// in readString/readBlob/readArray/readSequence, which check the tag before that
// first side effect.
//
// Kept as a function rather than deleted so the reasoning above stays attached to
// the decision, and so a future shape that genuinely needs a generated guard has
// somewhere to say so.
func cppNeedsWireGuard(_ *ir.Field, _ bool) bool {
	return false
}

// cppWireGuard renders the §7.3 condition guarding one case arm: the wire type
// the declared type maps to, plus the fixlen subtype where the wire type alone
// is ambiguous (fp32/fp64/string/blob and the fp32/fp64 native arrays, which
// share Wire::Fixlen / Wire::ArrayFixlen). Returns "" when no guard is needed.
func cppWireGuard(fld *ir.Field) string {
	cond := "_is.wire() != " + cppExpectedWire(fld)
	sub := cppFixSubtype(fld.Kind)
	if fld.Kind == ir.KindArray && isNativeArrayElem(fld.Elem) {
		sub = cppFixSubtype(fld.Elem)
	}
	if sub != "" {
		cond += " || _is.fixType() != " + sub
	}
	return cond
}

// isNativeArrayElem reports whether an array element lowers to a native array
// wire type (numeric/enum/boolean/bitfield): those are read in one count-prefixed
// call. String/blob/struct/union/nested-array elements lower to a wrapper
// sequence and are collected element by element. Both kinds land in the same
// length-carrying container (cppArrayContainer) -- `maxcount` is a capacity for
// both, and the wire count is the length for both.
func isNativeArrayElem(k ir.Kind) bool {
	switch k {
	case ir.KindU8, ir.KindU16, ir.KindU32, ir.KindU64,
		ir.KindI8, ir.KindI16, ir.KindI32, ir.KindI64,
		ir.KindFP32, ir.KindFP64, ir.KindBool, ir.KindEnum, ir.KindBitfield:
		return true
	}
	return false
}

// dynNativeArray reports whether a native scalar array is stored in a growable
// std::vector rather than the corelib's heap-free sofab::InlineVector<T, N>.
//
// Since `maxcount: N` became a CAPACITY and the wire count became the array's
// LENGTH (MESSAGE_SPEC §3, documentation#29), EVERY native array has to carry a
// logical length of its own: without one it cannot hold a value shorter than N,
// so [1, 2] on a `maxcount: 4` field would encode as four elements on one profile
// and two on another — the same schema, two different wire images. So the only
// question left is WHERE the elements live, which is the heap-free decision and
// nothing else: inline storage under static storage on either corelib, the heap
// under allow_dynamic. std::array<T, N> is not an answer to either question and
// is no longer used for an array member.
//
// A count-less array has no N to size inline storage with, so it stays on the
// heap whatever the switch says. That case cannot reach a c-cpp build
// (checkBounded rejects it); on cpp it is the per-field fallback.
func (g *gen) dynNativeArray(elem ir.Kind, count int64) bool {
	if !isNativeArrayElem(elem) {
		return false
	}
	return !(g.fixed && count > 0)
}

// cppArrayContainer is the C++ member type for an array with the given element.
// Every array member is length-carrying: a growable std::vector<T>, or — on the
// heap-free c-cpp storage mode, for a bounded array — the corelib's
// InlineVector<T, count>, which is inline storage plus a separate logical
// length. That is uniform across element kinds now: a native scalar array is
// sized exactly like a wrapper array, because `maxcount` is a capacity for both and
// the wire count is the length for both (MESSAGE_SPEC §3). A string/blob element
// additionally needs its element maxlen to be sized inline; without it the array
// stays std::vector.
func (g *gen) cppArrayContainer(elem ir.Kind, ref *ir.TypeRef, items *ir.ArrayElem, count int64, elemMaxHas bool, elemMax int64) string {
	et := g.cppArrayElem(elem, ref, items, elemMaxHas, elemMax)
	if isNativeArrayElem(elem) {
		if g.dynNativeArray(elem, count) {
			return "std::vector<" + et + ">"
		}
		return fmt.Sprintf("sofab::InlineVector<%s, %d>", et, count)
	}
	if g.fixed && count > 0 {
		switch elem {
		case ir.KindString, ir.KindBlob:
			if elemMaxHas {
				return fmt.Sprintf("sofab::InlineVector<%s, %d>", et, count)
			}
		case ir.KindStruct, ir.KindUnion, ir.KindArray:
			return fmt.Sprintf("sofab::InlineVector<%s, %d>", et, count)
		}
	}
	return "std::vector<" + et + ">"
}

// cppArrayElem is the C++ type of a single array element, recursing for nested
// arrays. Enum/bitfield map to their backing/underlying type only where the
// element is stored raw; enum keeps its scoped type so JSON stays value-typed.
func (g *gen) cppArrayElem(elem ir.Kind, ref *ir.TypeRef, items *ir.ArrayElem, elemMaxHas bool, elemMax int64) string {
	switch elem {
	case ir.KindString:
		// Same rule as a scalar string field: inline storage by default, a
		// std::string under allow_dynamic, with the element maxlen still declared
		// and still enforced — on the decode path rather than as a capacity.
		if g.fixed && elemMaxHas {
			return fmt.Sprintf("sofab::FixedString<%d>", elemMax)
		}
		return "std::string"
	case ir.KindBlob:
		if g.fixed && elemMaxHas {
			return fmt.Sprintf("sofab::FixedBytes<%d>", elemMax)
		}
		return "std::vector<std::uint8_t>"
	case ir.KindBool:
		// A boolean array's element is the wire's own std::uint8_t, not bool, on
		// BOTH C++ corelibs and in both storage modes -- one element type, so the
		// four cpp profiles share one generated API.
		//
		// The reason is that the member itself has to be the decode destination,
		// with one addressable byte per element. std::vector<bool> is the
		// bit-packed specialisation -- no data(), no byte per element -- so it
		// cannot be one at all, and each corelib needs it for its own reason:
		// corelib-c-cpp is a DEFERRED decoder that records the destination's
		// ADDRESS and fills it after the field callback returns, and corelib-cpp
		// RESUMES a field split across feed chunks into the destination it was
		// given, delivering it once per chunk that carries part of it. Both make a
		// temporary of the wire element type wrong: the c-cpp one dangles, and the
		// corelib-cpp one is empty again on the next chunk, so every element an
		// earlier chunk delivered is lost.
		//
		// The byte storage must not make the decode a u8 one, though: the elements
		// are booleans (§4.4), which the decode reaches through a bool view of this
		// member -- see viewedElem.
		return "std::uint8_t"
	case ir.KindEnum, ir.KindStruct, ir.KindUnion:
		return g.typeName(ref.Key)
	case ir.KindBitfield:
		return bitfieldBacking(ref.Target)
	case ir.KindArray:
		return g.cppArrayContainer(items.Elem, items.ElemRef, items.ElemItems, items.Count, items.ElemMaxHas, items.ElemMax)
	default:
		return numCppType(elem)
	}
}

func numCppType(k ir.Kind) string {
	switch k {
	case ir.KindU8:
		return "std::uint8_t"
	case ir.KindU16:
		return "std::uint16_t"
	case ir.KindU32:
		return "std::uint32_t"
	case ir.KindU64:
		return "std::uint64_t"
	case ir.KindI8:
		return "std::int8_t"
	case ir.KindI16:
		return "std::int16_t"
	case ir.KindI32:
		return "std::int32_t"
	case ir.KindI64:
		return "std::int64_t"
	case ir.KindFP32:
		return "float"
	case ir.KindFP64:
		return "double"
	}
	return "std::uint8_t"
}

func (g *gen) cppDefault(f *ir.Field) string {
	switch f.Kind {
	case ir.KindU64:
		if f.Default != nil {
			return scalarLit(f.Default) + "ULL"
		}
		return "0"
	case ir.KindI64:
		if f.Default != nil {
			return cppI64Lit(f.Default)
		}
		return "0"
	case ir.KindU8, ir.KindU16, ir.KindU32, ir.KindI8, ir.KindI16, ir.KindI32:
		if f.Default != nil {
			return scalarLit(f.Default)
		}
		return "0"
	case ir.KindBool:
		if b, ok := f.Default.(bool); ok && b {
			return "true"
		}
		return "false"
	case ir.KindFP32:
		if f.Default != nil {
			return floatLit(f.Default) + "f"
		}
		return "0.0f"
	case ir.KindFP64:
		if f.Default != nil {
			return floatLit(f.Default)
		}
		return "0.0"
	case ir.KindString:
		if s, ok := f.Default.(string); ok {
			return fmt.Sprintf("%q", s)
		}
		return `""`
	case ir.KindBlob:
		if s, ok := f.Default.(string); ok {
			if raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(s), "")); err == nil {
				return fmt.Sprintf("{%s}", byteList(raw))
			}
		}
		return "{}"
	case ir.KindEnum:
		tn := g.typeName(f.Ref.Key)
		if f.Default != nil {
			if name, ok := g.enumMember(f.Ref.Target, f.Default); ok {
				return tn + "::" + name
			}
			return fmt.Sprintf("static_cast<%s>(%s)", tn, scalarLit(f.Default))
		}
		return fmt.Sprintf("static_cast<%s>(0)", tn)
	case ir.KindBitfield:
		return cppMaskLit(g.bitfieldDefault(f))
	case ir.KindStruct, ir.KindUnion:
		return "{}"
	case ir.KindArray:
		// A native scalar array is a leaf: materialize its schema default at
		// construction (zero-filled when none) so an omitted default array
		// reconstructs correctly and serialize can compare against it.
		if isNativeArrayElem(f.Elem) {
			return g.cppNativeArrayBraces(f)
		}
		// A composite-element array is a wrapper sequence, and its construction
		// value is the EMPTY array — with or without a declared `maxcount: N`.
		//
		// `maxcount` is a CAPACITY, not a length (MESSAGE_SPEC §3): it never reaches
		// the wire and never adds an element, so a fresh count: N array holds
		// nothing, exactly like a count-less one. Both std::vector and
		// sofab::InlineVector<T,N> carry their own logical length, so both express
		// that directly — which is also what makes 0..N all representable here,
		// and what "the wire count M IS the length" needs of the storage.
		//
		// The declared `default` is still not materialized (§2); absent and
		// explicitly-empty therefore denote the same value, which is what lets
		// emitSerializeArray close the field wrapper with the dropping end.
		return "{}"
	}
	return "{}"
}

// cppNativeArrayBraces renders a native scalar array's schema default as a braced
// initializer ({v0, v1, ...}).
//
// It is NOT padded out to a declared `maxcount: N`: that is a capacity, not a length
// (MESSAGE_SPEC §3), so the default stands exactly as written — and so does the
// value it is compared against, which is what keeps a shorter array distinct from
// the padded one.
//
// The storage no longer has a say in it: both containers a native array can land
// in — std::vector<T> and sofab::InlineVector<T, N> — take the initializer
// verbatim and carry the resulting length themselves, so a default shorter than
// N stays shorter than N on every profile. That is what the container change
// bought: previously a std::array<T,N> zero-filled whatever the initializer left
// out, and the same schema then had two different construction values (and two
// different wire images).
func (g *gen) cppNativeArrayBraces(f *ir.Field) string {
	vals, _ := f.Default.([]any)
	return "{" + strings.Join(g.cppArrayElemLits(f, vals), ", ") + "}"
}

func (g *gen) cppArrayElemLits(f *ir.Field, vals []any) []string {
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = g.cppArrayElemLit(f.Elem, f.ElemRef, v)
	}
	return parts
}

// cppArrayElemLit renders one native-array element default as a C++ literal typed
// for the array's element type (u64/i64 get width suffixes; fp a decimal point;
// enum its scoped member/cast; bool true/false).
func (g *gen) cppArrayElemLit(elem ir.Kind, ref *ir.TypeRef, v any) string {
	switch elem {
	case ir.KindU64:
		return scalarLit(v) + "ULL"
	case ir.KindI64:
		return cppI64Lit(v)
	case ir.KindFP32:
		return floatLit(v) + "f"
	case ir.KindFP64:
		return floatLit(v)
	case ir.KindBool:
		if b, ok := v.(bool); ok && b {
			return "true"
		}
		return "false"
	case ir.KindEnum:
		tn := g.typeName(ref.Key)
		if name, ok := g.enumMember(ref.Target, v); ok {
			return tn + "::" + name
		}
		return fmt.Sprintf("static_cast<%s>(%s)", tn, scalarLit(v))
	case ir.KindBitfield:
		// The same hole as the scalar default, one level in: an element mask with
		// bit 63 set is written as a bare decimal, which [lex.icon] finds no type
		// for, so the initializer is ill-formed (GCC: "integer constant is so
		// large that it is unsigned", an error under -pedantic-errors).
		if bits, err := strconv.ParseUint(scalarLit(v), 10, 64); err == nil {
			return cppMaskLit(bits)
		}
		// Nothing reaches this from a validated definition: internal/parser's
		// checkArrayElem grew a "bitfield" arm (generator#482), and every spelling
		// that survives it is a non-negative decimal ParseUint accepts, so the
		// branch above always wins. Kept correct so that a future change to the
		// validator or to element lowering cannot silently turn -1 into 0 — parsing
		// a stray spelling as a mask would change the VALUE, so the text is carried
		// through unaltered and the C++ compiler judges it.
		return scalarLit(v)
	default: // u8..i32
		return scalarLit(v)
	}
}

// cppMaskLit renders a bitfield mask — or the ceiling of a bitfield's implied
// width, which is the same unsigned 64-bit quantity — as a C++ integer literal.
//
// The "ULL" suffix is not decoration. [lex.icon] looks an UNSUFFIXED decimal
// literal up in the SIGNED list only, so the mask for position 63 —
// 9223372036854775808 — has no type at all and the program is ill-formed: GCC
// accepts it as an extension with "integer constant is so large that it is
// unsigned", a warning under -pedantic and an ERROR under -pedantic-errors. The
// suffix is harmless on a narrower backing type, where the constant converts to
// it as usual.
//
// Every place this backend turns such a value into C++ source text goes through
// here — the flag enumerators, the scalar default, the element of an
// array-of-bitfield default and the §1 width ceiling — so a fifth site cannot
// drift from the first four, which is how generator#480 existed at all: the
// enumerators were already suffixed while the two default renderers, in the same
// header, were not.
func cppMaskLit(bits uint64) string {
	return fmt.Sprintf("%dULL", bits)
}

func (g *gen) enumMember(nt *ir.NamedType, def any) (string, bool) {
	v, ok := asInt(def)
	if !ok {
		return "", false
	}
	for _, c := range nt.Consts {
		if c.Value == v {
			return constIdent(c.Name), true
		}
	}
	return "", false
}

func (g *gen) bitfieldDefault(f *ir.Field) uint64 {
	var bits uint64
	for _, fl := range f.Ref.Target.Flags {
		if fl.HasDefault && fl.Default {
			bits |= 1 << uint(fl.Pos)
		}
	}
	return bits
}

func enumBacking(nt *ir.NamedType) string {
	var lo, hi int64
	for _, c := range nt.Consts {
		if c.Value < lo {
			lo = c.Value
		}
		if c.Value > hi {
			hi = c.Value
		}
	}
	switch {
	case lo >= -128 && hi <= 127:
		return "std::int8_t"
	case lo >= -32768 && hi <= 32767:
		return "std::int16_t"
	default:
		return "std::int32_t"
	}
}

func bitfieldBacking(nt *ir.NamedType) string {
	var max int64
	for _, fl := range nt.Flags {
		if fl.Pos > max {
			max = fl.Pos
		}
	}
	switch {
	case max <= 7:
		return "std::uint8_t"
	case max <= 15:
		return "std::uint16_t"
	case max <= 31:
		return "std::uint32_t"
	default:
		return "std::uint64_t"
	}
}

func asInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		return int64(x), true
	}
	return 0, false
}

// cppI64Lit renders an i64 default. INT64_MIN needs a form of its own: C++ has
// no negative literals, so -9223372036854775808LL parses as the unary minus of
// 9223372036854775808LL, and that magnitude does not fit a signed 64-bit type.
// The compiler gives it an unsigned type and warns, which breaks any consumer
// building generated headers with -Wall -Werror. Writing it as (min+1)-1 keeps
// every intermediate value in range.
func cppI64Lit(v any) string {
	// The IR carries an i64 default as int64 or, when the schema wrote it as a
	// string (which is how a value at the edge of the range is expressed safely
	// in YAML/JSON), as that string. Both reach here.
	if scalarLit(v) == "-9223372036854775808" {
		return "(-9223372036854775807LL - 1)"
	}
	return scalarLit(v) + "LL"
}

func scalarLit(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

// floatVal is a float default as a float64 (0 when absent).
func floatVal(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case int64:
		return float64(x)
	}
	return 0
}

// floatLit renders a numeric default as a C++ floating literal (always with a
// decimal point so "0" becomes "0.0", which is a valid float when suffixed).
func floatLit(v any) string {
	fv := floatVal(v)
	s := fmt.Sprintf("%g", fv)
	if !strings.ContainsAny(s, ".eE") {
		s += ".0"
	}
	return s
}

func byteList(b []byte) string {
	parts := make([]string, len(b))
	for i, x := range b {
		parts[i] = fmt.Sprintf("0x%02x", x)
	}
	return strings.Join(parts, ", ")
}

// _StrSeq / _BlobSeq collect the elements of a string / blob wrapper-sequence
// array. Elements are keyed by index id (MESSAGE_SPEC S2): a default (empty)
// element is omitted on the wire, so each value is placed at its id and any gap
// is grown with the element default ("" / empty blob) rather than appended in
// arrival order.
//
// cap is the schema fixed-count bound N (-1 == dynamic/unbounded): an element id
// >= N is a schema-bound violation (MESSAGE_SPEC S5.1/S7 — an index at or past
// the fixed count is INVALID, never grown-into), rejected before the container
// grows, which also caps the allocation against an over-index heap-amplification
// DoS. A dynamic array (no schema count) keeps every delivered index.
// _emax is the element's schema maxlen (-1 == no bound): an element whose wire
// byte length exceeds it is INVALID (MESSAGE_SPEC S7.1), rejected before the
// read, never truncated -- the wrapper-element analogue of the scalar maxlen
// reject.

// cppElemBound renders the readArray() element-width argument for a NUMERIC
// array element, or "" where no bound applies (generator#279 / Crucible F-0052).
//
// MESSAGE_SPEC §1/§7.1 makes the declared element width a validity bound, and
// corelib-cpp enforces it -- but only when the argument is armed. Left at its
// default the unbounded decode runs and an over-width element is masked to the
// width and kept: 5208 into a `u8` array came back as 88. The scalar position was
// already correct (generated code checks that one inline, generator#266); this is
// the array half, and it lives in the corelib because readArray converts the
// elements itself.
//
// ElemBound::of<E>() is the corelib's own helper and is documented as safe to
// hand in unconditionally: it comes back UNARMED for a 64-bit element, whose
// range is the accumulator's own, so a u64/i64 array pays nothing.
//
// Floating-point elements are excluded, and not merely as an optimization.
// ElemBound::of<float>() would cast std::numeric_limits<float>::max() to int64_t
// inside a constexpr function -- out of range, so a hard compile error rather
// than a wrong bound. The corelib ignores the argument for a non-integral element
// anyway (its bounded path sits behind `if constexpr (std::is_integral_v<Elem>)`),
// so there is nothing to express here.
func (g *gen) cppElemBound(elem ir.Kind, ref *ir.TypeRef) string {
	switch elem {
	case ir.KindU8, ir.KindU16, ir.KindU32, ir.KindU64,
		ir.KindI8, ir.KindI16, ir.KindI32, ir.KindI64:
		return fmt.Sprintf("sofab::ElemBound::of<%s>()", numCppType(elem))
	case ir.KindEnum:
		// An `enum` and a `bitfield` are bound by the WIDTH their declaration
		// implies (MESSAGE_SPEC §1), so their bound IS an interval and ElemBound
		// carries the whole of it. That is what retires the per-element rescan the
		// withdrawn set/mask bound needed: an interval could only ever be the hull
		// of a set, and the gap had to be closed by a second pass.
		if lo, hi, ok := ir.EnumWidthRange(ref); ok {
			return fmt.Sprintf("sofab::ElemBound{%d, %d}", lo, hi)
		}
	case ir.KindBitfield:
		// ElemBound's `hi` is an int64_t, and every width this can answer for fits
		// it: an implied u64 comes back ok == false, that width being the
		// accumulator's own, so no reachable element can breach it and the bound is
		// rightly left unarmed. The bit-63 literal that could not be stated as a
		// mask at all (generator#470) never arises.
		if hi, ok := ir.BitfieldWidthMax(ref); ok {
			return fmt.Sprintf("sofab::ElemBound{0, %d}", hi)
		}
	}
	return ""
}

// cppDeclaredWidthCond is the reject comparison for an `enum` and a `bitfield`
// over the value named v, MESSAGE_SPEC §1: each is bound by the WIDTH its
// declaration implies — for an enum the smallest SIGNED type holding every
// declared constant, for a bitfield the smallest UNSIGNED type holding its
// highest declared `pos`. It returns "" for every other kind, and wherever that
// implied width is the 64-bit accumulator itself, where the clause would be dead
// code.
//
// A value INSIDE the width is valid even when the schema names no constant for it
// and even when it carries an undeclared bit: an enum declaring {0, 1, 2, 10}
// admits 5 and refuses 128, and a bitfield declaring positions 0, 1 and 3 admits
// 4 — the undeclared bit 2 — and refuses 256. Undeclared bits are NOT masked
// away; masking would turn malformed-looking input into a DECLARED combination
// and report it Ok.
//
// This replaces the set/mask bound of generator#530, which implemented the
// closed-type reading MESSAGE_SPEC carried for six days (doc PR #89, `a50db95`)
// and doc PR #95 (`382159e`) withdrew. Both bounds are ordinary intervals now,
// which is §1's own reason for the change: an array's elements are consumed
// inside the corelib loop, so a bound must cross that channel as an interval, and
// a width fits where a set does not.
//
// Storage is still never the bound, and the comparison still runs on the 64-bit
// temporary the value is read into, AHEAD of the narrowing static_cast. C++
// happens to hold both kinds at exactly the declared width — enumBacking and
// bitfieldBacking derive the same widths from the same declarations — but that
// coincidence is worth nothing here: the cast IS the mask §7.1 forbids, so it can
// only run once the raw value has been judged.
//
// The bitfield test is one comparison, not a mask of the width: the temporary is
// a std::uint64_t, so a value at or above 2^63 needs no sign-bit special case and
// `v > hi` states the bound exactly.
func cppDeclaredWidthCond(k ir.Kind, ref *ir.TypeRef, v string) string {
	switch k {
	case ir.KindEnum:
		lo, hi, ok := ir.EnumWidthRange(ref)
		if !ok {
			return ""
		}
		return fmt.Sprintf("%s < %d || %s > %d", v, lo, v, hi)
	case ir.KindBitfield:
		hi, ok := ir.BitfieldWidthMax(ref)
		if !ok {
			return ""
		}
		return fmt.Sprintf("%s > %s", v, cppMaskLit(hi))
	}
	return ""
}

// cppLenCall picks the sofab:: entry point that reads a scalar `string`/`blob`
// and renders its trailing bound argument: `readString(is, s, 32)` for a schema
// `maxlen`, `readStringCapped(is, s, SOFAB_MAX_DYN_STRING_LEN)` for the §6.2.1
// receiver cap. It is the string/blob twin of cppArrayCall, and the two answer
// the same shape of question for the same reason.
//
// Which of the two applies is decided by the SCHEMA, and choosing between them is
// all generated code has to do — CORELIB_PLAN §6.2.1 gives the corelib "the report
// and the category" and keeps the numbers here. A declared `maxlen` is a
// statement about VALIDITY, so exceeding it is INVALID (MESSAGE_SPEC §7.1) and a
// receiver cap "MUST NOT be applied to a field the schema already bounds": there
// is no call that takes both, so the two can never fire on one field and neither
// can be reported in the other's category.
//
// Why two entry points rather than one with an omittable argument: §6.2.1 forbids
// a codec to "supply a default for one it was not given" or to "read an omitted
// argument as unlimited", so corelib-cpp offers no signature a number can be left
// out of (corelib-cpp#128). A negative one is refused as InvalidArgument rather
// than obeyed — which is what the unreachable third case below renders, since
// resolveLimits marks a cap live exactly where the schema leaves a field of that
// kind unbounded, and always resolves a finite default for it (§9.5).
func cppLenCall(base string, hasMaxlen bool, maxlen int64, capHas bool, capMacro string) (string, string) {
	if hasMaxlen {
		return base, fmt.Sprintf(", %d", maxlen)
	}
	if capHas {
		return base + "Capped", ", " + capMacro
	}
	return base, ", -1"
}

// cppArrayCall is cppLenCall for a native COUNT-prefixed array: it picks between
// sofab::readArray (the schema `maxcount: N`, INVALID when exceeded) and
// sofab::readArrayCapped (the configured max_dyn_array_count, LimitExceeded), and
// renders the bound followed by the element-width argument.
//
// The element-width bound rides along on whichever one was picked, and must be
// spelled even where it is the default: unarmed, corelib-cpp runs its unbounded
// decode and MASKS an over-width element to the width instead of rejecting it
// (generator#279).
func (g *gen) cppArrayCall(count int64, hasCount bool, elemBound string) (string, string) {
	tail := ""
	if elemBound != "" {
		tail = ", " + elemBound
	}
	if hasCount {
		return "readArray", fmt.Sprintf(", %d%s", count, tail)
	}
	if g.limArrHas {
		return "readArrayCapped", ", SOFAB_MAX_DYN_ARRAY_COUNT" + tail
	}
	return "readArray", ", -1" + tail
}

// cppSeqCaps renders the trailing sofab::StringSeq / sofab::BlobSeq constructor
// arguments carrying the two §6.2.1 receiver caps of a WRAPPER array: the
// element INDEX cap and the element LENGTH cap, in the order corelib-cpp
// declares them (`{out, count, elemMax, indexCap, elemLenCap}`).
//
// The index is what has to be checked, and it is the one shape the config caps
// could not reach before. A wrapper array carries no count header — its length
// is *highest present id + 1* (MESSAGE_SPEC §5.1) — so the collector grows the
// destination to `id + 1` and the INDEX **is** the allocation. §6.2.1 names
// exactly that: "for a sequence array it surfaces the index of the element in
// hand […] there being no count header to check", to be enforced "before the
// container it indexes into is extended". Left unstated it is an amplification
// vector of the first order: a nine-byte message naming one element at a large
// id allocated tens of megabytes and still decoded Complete.
//
// The element-length cap is the second half of the same shape: an index cap
// alone still admits two elements of a gigabyte each.
//
// Both are stated only where the SCHEMA states nothing — `maxcount:` for the index,
// the element `maxlen:` for the length. §6.2.1 forbids a receiver cap on a field
// the schema already bounds, so there the argument is -1 and corelib-cpp consults
// the schema bound alone, answering INVALID (MESSAGE_SPEC §7.1) instead of
// LimitExceeded. A -1 is "no cap was supplied", never "unlimited": corelib-cpp
// diagnoses a collector that ends up with neither number on an axis rather than
// running unbounded, which is why BOTH arguments are always spelled — the
// constructor takes five and a collector built without them does not compile
// (corelib-cpp#124/#128).
func (g *gen) cppSeqCaps(cap int64, elemMaxHas bool, elem ir.Kind) string {
	lenHas, lenMacro := g.limStrHas, "SOFAB_MAX_DYN_STRING_LEN"
	if elem == ir.KindBlob {
		lenHas, lenMacro = g.limBlobHas, "SOFAB_MAX_DYN_BLOB_LEN"
	}
	idx, length := "-1", "-1"
	if cap < 0 && g.limArrHas {
		idx = "SOFAB_MAX_DYN_ARRAY_COUNT"
	}
	if !elemMaxHas && lenHas {
		length = lenMacro
	}
	return ", " + idx + ", " + length
}

// cppSeqIndexCap is cppSeqCaps' index half for a collector that takes its bounds
// as MEMBERS rather than constructor arguments — sofab::MessageSeq, whose
// elements are objects or native rows and which therefore has no element-length
// axis of its own. "" where the schema's `maxcount:` governs the index instead, the
// member's own -1 default being what "no cap, because the schema bounds it"
// spells.
func (g *gen) cppSeqIndexCap(rv string, cap int64) string {
	if cap >= 0 || !g.limArrHas {
		return ""
	}
	return fmt.Sprintf(" %s.dynCap = SOFAB_MAX_DYN_ARRAY_COUNT;", rv)
}

// cppSeqRowCaps is the ROW half of the same shape, for a native nested row
// (array<array<u32>>) collected by sofab::MessageSeq.
//
// A matrix has two axes and each needs its own pair of numbers. cppSeqIndexCap
// above states the receiver cap for the row INDEX, which is the outer array's
// length (MESSAGE_SPEC §5.1); these state the row's own element COUNT, which the
// row announces as a real count header. Reusing the index cap for both was
// corelib-cpp#124, and it was wrong in both directions: where the OUTER array
// carries a `maxcount:` the index cap is (correctly) not stated at all, so the row
// was read with no number and refused InvalidArgument, and where the outer array
// was unbounded a row past the inner `maxcount:` was accepted under the index cap --
// a §7.1 INVALID gone missing.
//
// Same exclusivity as everywhere else (§6.2.1): `rowCap` where the schema states
// the inner `maxcount:`, answering INVALID; `rowDynCap` only where it does not,
// answering LimitExceeded. Both are spelled out; the corelib refuses a row with
// neither rather than reading the omission as unlimited. An INLINE row needs
// neither -- its container capacity is the bound the corelib reads off the type.
func (g *gen) cppSeqRowCaps(rv, elemType string, rowCount int64, nativeRow bool) string {
	if !nativeRow || strings.HasPrefix(elemType, "sofab::InlineVector") {
		return ""
	}
	if rowCount >= 0 {
		return fmt.Sprintf(" %s.rowCap = %d;", rv, rowCount)
	}
	if !g.limArrHas {
		return ""
	}
	return fmt.Sprintf(" %s.rowDynCap = SOFAB_MAX_DYN_ARRAY_COUNT;", rv)
}

// rowIndexCap is the same number for the GENERATED row placer, which declares
// its bounds as struct members and so has to spell the absent case too.
func (g *gen) rowIndexCap(cap int64) string {
	if cap >= 0 || !g.limArrHas {
		return "-1"
	}
	return "SOFAB_MAX_DYN_ARRAY_COUNT"
}

// resetLosesElementStorage reports whether putting @p fields back to their
// declared defaults gives heap storage back that the next decode has to take
// again.
//
// reset() clears containers in place, so a container keeps its OWN buffer, and
// so does a plain string/blob member. What a clear does NOT keep is the
// container's ELEMENTS: they are destroyed, and an element that owns storage of
// its own -- a std::string or std::vector element, or a struct/union element
// holding one -- hands that storage to the allocator.
//
// So the question is per FIELD SHAPE, and the two shapes answer it differently:
//
//   - an array field, and a union member (whose reset() selects the default
//     option, destroying whatever other option was held): the whole value is
//     destroyed, so storage ANYWHERE in its tree can go back -- namedOwnsStorage.
//   - a struct member: reset() recurses into that struct's own reset(), so its
//     members are cleared in place exactly as these are. Only what IT loses --
//     its own arrays' elements, its own union members -- is lost through it.
//
// Keeping the elements would take a container that holds a logical size beside
// a pool of cleared elements, which is a corelib type and a corelib collector
// (ARCHITECTURE §8) -- and a public member-type change here. Until that exists,
// the generated doc says which half is kept, and says it only where such an
// element exists at all.
func (g *gen) resetLosesElementStorage(fields []*ir.Field) bool {
	return g.anyElementOwnsStorage(fields, map[string]bool{})
}

// anyElementOwnsStorage walks fields under the IN-PLACE rule: this object is
// reset, not destroyed.
//
// `seen` keeps a type that reaches itself from recursing forever. Its keys carry
// the rule the type was visited under -- "m:" in place, "w:" whole value -- so a
// type that appears both as a struct member and as an array element is answered
// once per rule and not once in total.
func (g *gen) anyElementOwnsStorage(fields []*ir.Field, seen map[string]bool) bool {
	for _, f := range fields {
		switch f.Kind {
		case ir.KindStruct:
			// Reset in place through its own reset(), so the member rule again.
			if f.Ref == nil || f.Ref.Target == nil || seen["m:"+f.Ref.Key] {
				continue
			}
			seen["m:"+f.Ref.Key] = true
			if g.anyElementOwnsStorage(f.Ref.Target.Fields, seen) {
				return true
			}
		case ir.KindUnion:
			// reset() selects the default option, and selecting destroys the value
			// another option was holding -- the whole-value rule.
			if g.namedOwnsStorage(f.Ref, seen) {
				return true
			}
		case ir.KindArray:
			// Both container shapes destroy their elements on clear --
			// InlineVector no less than std::vector -- so the question is only
			// what ONE element owns.
			if g.elemOwnsStorage(f.Elem, f.ElemRef, f.ElemItems, f.ElemMaxHas, f.ElemMax, seen) {
				return true
			}
		}
	}
	return false
}

// elemOwnsStorage answers that question for a single array element, which IS
// destroyed: the whole-value rule throughout.
func (g *gen) elemOwnsStorage(elem ir.Kind, ref *ir.TypeRef, items *ir.ArrayElem, elemMaxHas bool, elemMax int64, seen map[string]bool) bool {
	switch elem {
	case ir.KindString, ir.KindBlob:
		// The storage mode decides: FixedString/FixedBytes own nothing.
		return !(g.fixed && elemMaxHas)
	case ir.KindArray:
		if items == nil {
			return false
		}
		// A row of a matrix: the inner container's own buffer counts, and so do
		// the inner elements when it has none.
		if strings.HasPrefix(g.cppArrayContainer(items.Elem, items.ElemRef, items.ElemItems, items.Count, items.ElemMaxHas, items.ElemMax), "std::vector<") {
			return true
		}
		return g.elemOwnsStorage(items.Elem, items.ElemRef, items.ElemItems, items.ElemMaxHas, items.ElemMax, seen)
	case ir.KindStruct, ir.KindUnion:
		return g.namedOwnsStorage(ref, seen)
	}
	return false
}

// namedOwnsStorage reports whether a value of this struct/union type owns heap
// storage anywhere in its tree -- the rule for a value that is DESTROYED rather
// than reset, so every member counts, a plain string included.
func (g *gen) namedOwnsStorage(ref *ir.TypeRef, seen map[string]bool) bool {
	if ref == nil || ref.Target == nil || seen["w:"+ref.Key] {
		return false
	}
	seen["w:"+ref.Key] = true
	for _, f := range ref.Target.Fields {
		switch f.Kind {
		case ir.KindString, ir.KindBlob:
			if !(g.fixed && f.HasMaxlen) {
				return true
			}
		case ir.KindArray:
			if strings.HasPrefix(g.cppType(f), "std::vector<") {
				return true
			}
			if g.elemOwnsStorage(f.Elem, f.ElemRef, f.ElemItems, f.ElemMaxHas, f.ElemMax, seen) {
				return true
			}
		case ir.KindStruct, ir.KindUnion:
			if g.namedOwnsStorage(f.Ref, seen) {
				return true
			}
		}
	}
	return false
}
