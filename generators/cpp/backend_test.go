package cpp

import (
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/sofa-buffers/generator/internal/analysis"
	"github.com/sofa-buffers/generator/internal/model"
	"github.com/sofa-buffers/generator/internal/parser"
)

func exampleHeader(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../examples/messages/example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parser.Parse(b, "example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	resolved, _ := doc.Resolve()
	if errs := parser.Validate(resolved); errs != nil {
		t.Fatalf("invalid: %v", errs)
	}
	s, err := model.Build(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := analysis.Analyze(s); err != nil {
		t.Fatal(err)
	}
	files, err := (&Backend{}).Generate(s, map[string]any{"namespace": "sofabuffers"})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	for _, f := range files {
		if f.Path == "myfirstmessage.hpp" {
			return string(f.Content)
		}
	}
	t.Fatal("no header")
	return ""
}

func TestCppStructural(t *testing.T) {
	h := exampleHeader(t)
	for _, want := range []string{
		`#include "sofab/sofab.hpp"`,
		"static_assert(sofab::API_VERSION == 1,",
		"struct Myfirstmessage : sofab::Message {", // the pair, aliased in the corelib
		"sofab::OStreamImpl::Result serialize(sofab::OStreamImpl &_os) const noexcept override",
		"void deserialize(sofab::IStreamImpl &_is, sofab::id _id,",
		"static constexpr std::size_t _maxSize =",
		"[[nodiscard]] sofab::Error encode(std::vector<std::uint8_t> &_out) const", // the status is the return value (generator#736)
		"static Myfirstmessage decode(",
		"static sofab::IStreamImpl::Result try_decode(const std::uint8_t *_data, std::size_t _len, Myfirstmessage &_out)",
		"enum class Myfirstmessage_Someenum : std::int8_t {", // smallest signed backing
		"std::uint64_t someu64 = 18446744073709551615ULL;",
		"_is.read(",              // nested decode via is.read
		"float somefp32 = 0.0f;", // valid float literal
		"sofab::readArray(_is, someuintarray, 4, sofab::ElemBound::of<std::uint32_t>());", // the over-count reject (generator#100) rides into readArray
	} {
		if !strings.Contains(h, want) {
			t.Errorf("header missing %q", want)
		}
	}
	if strings.Contains(h, " 0f;") {
		t.Error("invalid C++ float literal '0f'")
	}
}

func TestCppDeterministic(t *testing.T) {
	if exampleHeader(t) != exampleHeader(t) {
		t.Fatal("C++ generation not deterministic")
	}
}

// headerFromYAML generates a single message header from an inline definition.
func headerFromYAML(t *testing.T, src, msgFile string) string {
	t.Helper()
	doc, err := parser.Parse([]byte(src), "in.yaml")
	if err != nil {
		t.Fatal(err)
	}
	resolved, _ := doc.Resolve()
	if errs := parser.Validate(resolved); errs != nil {
		t.Fatalf("invalid: %v", errs)
	}
	s, err := model.Build(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := analysis.Analyze(s); err != nil {
		t.Fatal(err)
	}
	files, err := (&Backend{}).Generate(s, map[string]any{"namespace": "sofabuffers"})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	for _, f := range files {
		if f.Path == msgFile {
			return string(f.Content)
		}
	}
	t.Fatalf("no header %s", msgFile)
	return ""
}

// fixedHeader generates a message header under the fixed-capacity (embedded)
// profile — i.e. corelib: c-cpp, which always uses fixed containers — with the
// given extra config.
func fixedHeader(t *testing.T, src, msgFile string, extra map[string]any) (string, error) {
	t.Helper()
	doc, err := parser.Parse([]byte(src), "in.yaml")
	if err != nil {
		t.Fatal(err)
	}
	resolved, _ := doc.Resolve()
	if errs := parser.Validate(resolved); errs != nil {
		t.Fatalf("invalid: %v", errs)
	}
	s, err := model.Build(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := analysis.Analyze(s); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{"namespace": "sofabuffers", "corelib": "c-cpp"}
	for k, v := range extra {
		cfg[k] = v
	}
	files, err := (&Backend{}).Generate(s, cfg)
	if err != nil {
		return "", err
	}
	for _, f := range files {
		if f.Path == msgFile {
			return string(f.Content), nil
		}
	}
	t.Fatalf("no header %s", msgFile)
	return "", nil
}

// TestCppHeapUnboundedArray: on the heap (corelib: cpp) profile a schema-
// unbounded array (no count) must lower to a growable std::vector<T> — like the
// unbounded string->std::string and blob->std::vector<uint8_t> already do — not a
// fixed std::array<T, 0>, which cannot hold any element and silently drops the
// whole array on decode (#112). A bounded native array is length-carrying too --
// a std::vector on the heap profile, sofab::InlineVector<T, N> on the heap-free
// one -- because `maxcount` is a capacity and the wire count is the length (§3).
func TestCppHeapUnboundedArray(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      arr:    { id: 0, type: array, items: { type: u32 } }\n" + // unbounded native
		"      en:     { id: 1, type: array, items: { type: enum, enum: { a: 0, b: 1 } } }\n" + // unbounded enum
		"      bl:     { id: 2, type: array, items: { type: boolean } }\n" + // unbounded bool
		"      fixed:  { id: 3, type: array, maxcount: 4, items: { type: u32 } }\n" + // bounded native
		"      matrix: { id: 4, type: array, items: { type: array, items: { type: u32 } } }\n" // matrix, unbounded rows
	h, err := genHeader(t, src, "m.hpp", map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	for _, want := range []string{
		"std::vector<std::uint32_t> arr = {};",                                                                // unbounded native -> vector (was std::array<T,0>)
		"std::vector<std::uint8_t> bl = {};",                                                                  // unbounded bool -> vector of the WIRE element
		"std::vector<std::uint32_t> fixed = {};",                                                              // a bounded native array is length-carrying too
		"std::vector<std::vector<std::uint32_t>> matrix",                                                      // matrix rows are dynamic vectors too
		"sofab::readArrayCapped(_is, arr, SOFAB_MAX_DYN_ARRAY_COUNT, sofab::ElemBound::of<std::uint32_t>());", // readArray sizes the vector to the wire count, bounded by the finite default cap
		"if (!arr.empty()) {",                                                                                 // whole-omit: no declared default -> empty()
		"sofab::MessageSeq<std::vector<std::vector<std::uint32_t>>>",                                          // matrix rows collected by the corelib placer
	} {
		if !strings.Contains(h, want) {
			t.Errorf("heap header missing %q:\n%s", want, h)
		}
	}
	// Neither delivered header word is NAMED on this leg: sofab::readArray reads
	// the count off the stream and sizes the destination itself, and since #420
	// the string/blob length is readString/readBlob's business too. A named _size
	// or _count here is the raw material of a check in front of the read, which is
	// where CORELIB_PLAN §6.2.1 forbids one -- the tag test lives inside the call.
	if !strings.Contains(h, "sofab::id _id, std::size_t, std::size_t) noexcept override") {
		t.Errorf("the pure path must take both header words unnamed:\n%s", h)
	}
	// The zero-length fixed array must never appear — that is the bug.
	if strings.Contains(h, "std::array<std::uint32_t, 0>") {
		t.Errorf("unbounded array must not lower to std::array<T, 0>:\n%s", h)
	}
	// enum vector: member is a vector of the scoped enum element type, and the
	// decode binds THAT vector through the element view -- never a temporary,
	// which a resumed field would refill from scratch on every chunk.
	if !strings.Contains(h, "std::vector<M_En> en = {};") {
		t.Errorf("unbounded enum array should be a std::vector of the enum element:\n%s", h)
	}
	if !strings.Contains(h, "sofabgen::RawArray<std::vector<M_En>, std::int8_t> _t0{&en};") {
		t.Errorf("unbounded enum array decode should bind the member through RawArray:\n%s", h)
	}
}

// TestCppOverIndexWrapperArray: a fixed-count wrapper array (string/blob/struct
// elements) rejects an element id >= N as INVALID before growing the heap
// container (issue #142 / MESSAGE_SPEC §5.1/§7). A dynamic wrapper array (no
// count) keeps every delivered index, so its collector cap is -1.
// The measure-phase descriptors are gone: header-first delivery reaches every
// §5.2 verdict through the reads themselves, so nothing is deposited in advance.
// TestCppWireTypeGuard pins that no generated header mentions sofab::schema.

func TestCppOverIndexWrapperArray(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      bs: { id: 0, type: array, maxcount: 4, items: { type: string, maxlen: 16 } }\n" + // bounded string wrapper
		"      bb: { id: 1, type: array, maxcount: 3, items: { type: blob,   maxlen: 16 } }\n" + // bounded blob wrapper
		"      bp: { id: 2, type: array, maxcount: 2, items: { type: struct, fields: { x: { id: 0, type: i32 } } } }\n" + // bounded struct wrapper
		"      ds: { id: 3, type: array, items: { type: string } }\n" + // dynamic string wrapper
		"      dp: { id: 4, type: array, items: { type: struct, fields: { x: { id: 0, type: i32 } } } }\n" // dynamic struct wrapper
	h, err := genHeader(t, src, "m.hpp", map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	// The string/blob bounds are handed to the corelib's collectors, whose guards
	// live in corelib-cpp (sofab::StringSeq / BlobSeq); the object path collects
	// through the generated placer, which carries the same bound as `cap`. Either
	// way this asserts what the generator DECLARES rather than the check itself.
	for _, want := range []string{
		"{ sofab::StringSeq _r0{bs, 4, 16, -1, -1}; sofab::read(_is, _r0); }", // bounded string -> cap 4, elem maxlen 16, never refilled
		"{ sofab::BlobSeq _r0{bb, 3, 16, -1, -1}; sofab::read(_is, _r0); }",   // bounded blob -> cap 3, elem maxlen 16, never refilled
		"_r0.cap = 2;", // bounded struct -> placer cap 2
		// Schema-unbounded: no `maxcount` and no element `maxlen`, so both schema
		// arguments stay -1 and the two §6.2.1 receiver caps behind them are what
		// bounds the element index and the element length instead.
		"{ sofab::StringSeq _r0{ds, -1, -1, SOFAB_MAX_DYN_ARRAY_COUNT, SOFAB_MAX_DYN_STRING_LEN}; sofab::read(_is, _r0); }",
		"_r0.cap = -1; _r0.dynCap = SOFAB_MAX_DYN_ARRAY_COUNT;", // dynamic struct -> the index cap governs
	} {
		if !strings.Contains(h, want) {
			t.Errorf("heap over-index bound missing %q:\n%s", want, h)
		}
	}
	// The leaf collectors are corelib types: a generated header must not define
	// its own copies of those on the pure path.
	for _, notWant := range []string{"struct _StrSeq", "struct _BlobSeq", "struct _MsgSeq"} {
		if strings.Contains(h, notWant) {
			t.Errorf("the pure path must use the corelib collector, not emit %q:\n%s", notWant, h)
		}
	}
}

// TestCppWrapperArrayReceiverCaps: a schema-unbounded WRAPPER array states both
// of its §6.2.1 receiver caps to the collector that compares them — the element
// INDEX cap and, for string/blob elements, the element LENGTH cap.
//
// The index is the whole point. A wrapper array carries no count header: its
// length is *highest present id + 1* (MESSAGE_SPEC §5.1) and the collector grows
// the destination to `id + 1`, so one element at a large id is an arbitrarily
// large allocation out of a nine-byte message. Unstated, that decode returned
// Complete. The conformance harness runs it; this pins what is emitted.
//
// The exclusivity is asserted alongside it, per axis: a `maxcount:` takes the index
// cap out (the schema bound governs, INVALID), an element `maxlen:` takes the
// length cap out, and each is independent of the other.
func TestCppWrapperArrayReceiverCaps(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      a: { id: 0, type: array, items: { type: string } }\n" + // unbounded on both axes
		"      b: { id: 1, type: array, items: { type: blob } }\n" + // ditto, blob length cap
		"      c: { id: 2, type: array, maxcount: 4, items: { type: string } }\n" + // count: index cap out
		"      d: { id: 3, type: array, items: { type: string, maxlen: 8 } }\n" + // maxlen: length cap out
		"      e: { id: 4, type: array, items: { type: struct, fields: { x: { id: 0, type: i32 } } } }\n" + // object elements: index only
		"      f: { id: 5, type: array, items: { type: array, items: { type: string } } }\n" // corelib row collector
	h, err := genHeader(t, src, "m.hpp", map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	for _, want := range []string{
		// {out, schema count, schema elem maxlen, index cap, elem length cap}
		"{ sofab::StringSeq _r0{a, -1, -1, SOFAB_MAX_DYN_ARRAY_COUNT, SOFAB_MAX_DYN_STRING_LEN}; sofab::read(_is, _r0); }",
		"{ sofab::BlobSeq _r0{b, -1, -1, SOFAB_MAX_DYN_ARRAY_COUNT, SOFAB_MAX_DYN_BLOB_LEN}; sofab::read(_is, _r0); }",
		"{ sofab::StringSeq _r0{c, 4, -1, -1, SOFAB_MAX_DYN_STRING_LEN}; sofab::read(_is, _r0); }",
		"{ sofab::StringSeq _r0{d, -1, 8, SOFAB_MAX_DYN_ARRAY_COUNT, -1}; sofab::read(_is, _r0); }",
		"_r0.cap = -1; _r0.dynCap = SOFAB_MAX_DYN_ARRAY_COUNT;",
		// A row that is itself a wrapper sequence is collected by sofab::RowSeq,
		// which takes the same cap the same way StringSeq does: as a constructor
		// argument beside the schema `maxcount`.
		"sofab::RowSeq _r0{f, -1, SOFAB_MAX_DYN_ARRAY_COUNT, _R0{}}; sofab::read(_is, _r0);",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("wrapper-array receiver cap missing %q:\n%s", want, h)
		}
	}
}

// TestCppWrapperArrayCapsAreExclusive: a wrapper array the schema bounds on both
// axes states NEITHER receiver cap. §6.2.1: a receiver limit "MUST NOT be applied
// to a field the schema already bounds. There the schema bound governs and its
// violation is INVALID" — a cap emitted beside it would be a second bound in the
// wrong category.
func TestCppWrapperArrayCapsAreExclusive(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      s: { id: 0, type: array, maxcount: 4, items: { type: string, maxlen: 8 } }\n" +
		"      p: { id: 1, type: array, maxcount: 2, items: { type: struct, fields: { x: { id: 0, type: i32 } } } }\n"
	h, err := genHeader(t, src, "m.hpp", map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if !strings.Contains(h, "{ sofab::StringSeq _r0{s, 4, 8, -1, -1}; sofab::read(_is, _r0); }") {
		t.Errorf("a fully bounded wrapper array must state its schema bounds alone:\n%s", h)
	}
	if strings.Contains(h, "SOFAB_MAX_DYN") {
		t.Errorf("a fully bounded schema must emit no receiver cap at all:\n%s", h)
	}
}

// TestCppMaxlenReject: on the heap profile a bounded string/blob (scalar or
// wrapper-array element) rejects a wire byte length above its schema maxlen as
// INVALID before the read (MESSAGE_SPEC §7.1). Unbounded fields get no such guard.
func TestCppMaxlenReject(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      s:  { id: 0, type: string, maxlen: 8 }\n" + // bounded scalar string
		"      b:  { id: 1, type: blob,   maxlen: 8 }\n" + // bounded scalar blob
		"      sa: { id: 2, type: array, maxcount: 3, items: { type: string, maxlen: 5 } }\n" + // bounded wrapper string
		"      ds: { id: 3, type: string }\n" // unbounded string
	h, err := genHeader(t, src, "m.hpp", map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	for _, want := range []string{
		// The bound rides INTO the read. Header-first delivers a field before its
		// payload is known to be present, so a bound checked after the read would
		// fold an over-maxlen truncated field to INCOMPLETE (§5.2); inside the
		// read it is applied after the tag and before the payload, which is the
		// only order that satisfies both §7.3 and §5.2.
		"sofab::readString(_is, s, 8);",
		"sofab::readBlob(_is, b, 8);",
		"{ sofab::StringSeq _r0{sa, 3, 5, -1, -1}; sofab::read(_is, _r0); }", // wrapper string: cap 3, elem maxlen 5 handed to the corelib collector
	} {
		if !strings.Contains(h, want) {
			t.Errorf("heap maxlen guard missing %q:\n%s", want, h)
		}
	}
	// The unbounded string field must not carry a maxlen guard.
	if strings.Contains(h, "sofab::read(_is, ds)") && strings.Contains(h, "_size > -1") {
		t.Error("unbounded string must not carry a maxlen guard")
	}
}

// TestCppFixedContainers: corelib: c-cpp lowers bounded strings, blobs, and
// struct/matrix/string/blob sequences to heap-free, schema-sized storage. Wire
// bytes are unchanged (proven separately by the conformance run) — this asserts
// the emitted member types.
func TestCppFixedContainers(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      bl: { id: 0, type: blob, maxlen: 16 }\n" +
		"      s: { id: 1, type: string, maxlen: 8 }\n" +
		"      nums: { id: 2, type: array, maxcount: 4, items: { type: u32 } }\n" +
		"      blobs: { id: 3, type: array, maxcount: 3, items: { type: blob, maxlen: 8 } }\n" +
		"      strs: { id: 4, type: array, maxcount: 5, items: { type: string, maxlen: 16 } }\n" +
		"      pts: { id: 5, type: array, maxcount: 2, items: { type: struct, fields: { x: { id: 0, type: i32 } } } }\n"
	h, err := fixedHeader(t, src, "m.hpp", nil)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	for _, want := range []string{
		"sofab::FixedBytes<16> bl = {};",                                                    // scalar blob -> fixed
		"sofab::FixedString<8> s = \"\";",                                                   // bounded string -> FixedString
		"sofab::InlineVector<std::uint32_t, 4> nums = {};",                                  // native array is inline + length-carrying
		"sofab::InlineVector<sofab::FixedBytes<8>, 3> blobs = {};",                          // blob sequence -> inline, EMPTY (count is a capacity)
		"sofab::InlineVector<sofab::FixedString<16>, 5> strs = {};",                         // string sequence -> inline, EMPTY (count is a capacity)
		"sofab::InlineVector<M_Pts",                                                         // struct sequence -> inline (prefix)
		"if (!bl.empty()) {",                                                                // blob, no declared default -> empty()
		"_is.readString(s, _size, 8);",                                                      // FixedString decode, bound carried into the corelib read
		"_is.readBlob(bl, _size, 16);",                                                      // FixedBytes decode, likewise (issue #95)
		"_seq.use<sofab::FixedBlobSeq<sofab::InlineVector<sofab::FixedBytes<8>, 3>>>()",     // blob-seq collector
		"_seq.use<sofab::FixedStringSeq<sofab::InlineVector<sofab::FixedString<16>, 5>>>()", // string-seq collector
		"_seq.use<sofab::FixedMessageSeq<sofab::InlineVector<",                              // struct-seq collector (places by element index)
		// over-index element rejected INVALID (generator#149), no infinite loop (issue #126)
		"[[nodiscard]] sofab::Error encodeTo(std::uint8_t *_dst, std::size_t _cap, std::size_t &_used) const noexcept", // heap-free encode
	} {
		if !strings.Contains(h, want) {
			t.Errorf("fixed header missing %q", want)
		}
	}
	// The clib wrapper emits no scalar over-count field guard: the C runtime itself
	// rejects a count/capacity mismatch with SOFAB_RET_E_INVALID_MSG (generator#100).
	// (String/blob fixed fields decode via the inline collectors, whose own
	// >= capacity() guard now rejects an over-index element via is.invalidate()
	// — the callback→decoder abort channel c-cpp gained in corelib-c-cpp#92
	// (generator#149) — instead of #126's silent drop.)
	if strings.Contains(h, "if (_count >") {
		t.Error("corelib: c-cpp must not emit a scalar over-count guard (C runtime already rejects over-count)")
	}
	// No std::string / std::vector member for the bounded string/blob fields.
	if strings.Contains(h, "std::string s ") || strings.Contains(h, "std::vector<std::uint8_t> bl") ||
		strings.Contains(h, "std::vector<std::string> strs") {
		t.Error("fixed profile must not emit std::string/std::vector for bounded string/blob members")
	}
	// The containers now live in the corelib (sofab::FixedBytes / sofab::InlineVector);
	// the generator references them and must no longer hand-roll the definitions.
	if strings.Contains(h, "struct FixedBytes {") || strings.Contains(h, "struct InlineVector {") {
		t.Error("fixed profile must not emit its own FixedBytes/InlineVector; they come from the corelib")
	}
	// FixedBytes decode must never feed the unclamped wire length to the raw
	// read(void*, size_t) overload — that overflows the inline N-byte buffer
	// (issue #95). The bounded form uses .size() (clamped by set_len).
	if strings.Contains(h, "sofab::read(_is, bl.data(), _size);") {
		t.Error("FixedBytes decode uses unclamped _size — buffer overflow (issue #95)")
	}
}

// TestCppFixedUnbounded: an unbounded field (array without count) is a hard error
// under the embedded profile in BOTH storage modes. allow_dynamic selects the
// container a bounded field lives in; it never makes a bound optional, so one
// schema stays valid for every c-cpp target.
func TestCppFixedUnbounded(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      m: { id: 0, type: array, items: { type: struct, fields: { k: { id: 0, type: i32 } } } }\n"
	for _, dyn := range []bool{false, true} {
		cfg := map[string]any{"allow_dynamic": dyn}
		if _, err := fixedHeader(t, src, "m.hpp", cfg); err == nil {
			t.Fatalf("allow_dynamic=%v: expected unbounded-field error", dyn)
		} else if !strings.Contains(err.Error(), "has no maxcount") {
			t.Errorf("allow_dynamic=%v: unexpected error: %v", dyn, err)
		}
	}
	// Bounded, it generates in both modes — inline by default, heap under
	// allow_dynamic.
	bounded := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      m: { id: 0, type: array, maxcount: 4, items: { type: struct, fields: { k: { id: 0, type: i32 } } } }\n"
	h, err := fixedHeader(t, bounded, "m.hpp", nil)
	if err != nil {
		t.Fatalf("bounded should generate: %v", err)
	}
	if !strings.Contains(h, "sofab::InlineVector<") {
		t.Error("default storage should be inline")
	}
	h, err = fixedHeader(t, bounded, "m.hpp", map[string]any{"allow_dynamic": true})
	if err != nil {
		t.Fatalf("bounded under allow_dynamic should generate: %v", err)
	}
	if !strings.Contains(h, "std::vector<") || strings.Contains(h, "sofab::InlineVector<") {
		t.Error("allow_dynamic should put the bounded sequence in a std::vector")
	}
}

// TestCppFixedUnboundedAnywhere: the embedded profile refuses an unbounded
// field wherever it sits -- in a struct nested in the only message, and in a
// message after the first -- and the error names the type that owns it. Every
// owner is keyed by its type identifier, so the walk must run once the names
// are assigned: before, every owner was "", the first one walked marked all
// of them seen, and std::string/std::vector reached the no-heap profile.
func TestCppFixedUnboundedAnywhere(t *testing.T) {
	for _, tc := range []struct{ name, src, file, owner, field string }{
		{"nested struct", "version: 1\nmessages:\n  M:\n    payload:\n" +
			"      x: { id: 0, type: u8 }\n" +
			"      inner: { id: 1, type: struct, fields: { s: { id: 0, type: string } } }\n",
			"m.hpp", "M_Inner", "s"},
		{"second message", "version: 1\nmessages:\n  A:\n    payload:\n" +
			"      x: { id: 0, type: u8 }\n" +
			"  B:\n    payload:\n" +
			"      s: { id: 0, type: string }\n",
			"a.hpp", "B", "s"},
		{"struct in second message", "version: 1\nmessages:\n  A:\n    payload:\n" +
			"      x: { id: 0, type: u8 }\n" +
			"  B:\n    payload:\n" +
			"      inner: { id: 0, type: struct, fields: { a: { id: 0, type: array, items: { type: u16 } } } }\n",
			"a.hpp", "B_Inner", "a"},
	} {
		for _, dyn := range []bool{false, true} {
			_, err := fixedHeader(t, tc.src, tc.file, map[string]any{"allow_dynamic": dyn})
			if err == nil {
				t.Errorf("%s, allow_dynamic=%v: the unbounded field was not refused", tc.name, dyn)
				continue
			}
			want := fmt.Sprintf("field %q in %q", tc.field, tc.owner)
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s, allow_dynamic=%v: error does not name %s: %v", tc.name, dyn, want, err)
			}
		}
	}
}

// TestCppFixedUnboundedNativeArray: a count-less NATIVE scalar array was the gap
// in checkBounded — its walkArray switch only covered string/blob/struct/union/
// nested-array elements, so a native scalar array slipped through and silently
// became std::array<T, 0> even under allow_dynamic: false (generator#104 pt 3).
// It must now be a hard error naming the field, exactly like the composite-array
// and string cases.
func TestCppFixedUnboundedNativeArray(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      a: { id: 0, type: array, items: { type: u32 } }\n"
	if _, err := fixedHeader(t, src, "m.hpp", nil); err == nil {
		t.Fatal("expected unbounded native-array error under fixed profile")
	} else if !strings.Contains(err.Error(), "has no maxcount") || !strings.Contains(err.Error(), `"a"`) {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestCppFixedUnboundedString: a string without maxlen is an unbounded field (no
// string exemption) and a hard error in both storage modes.
func TestCppFixedUnboundedString(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      s: { id: 0, type: string }\n"
	for _, dyn := range []bool{false, true} {
		cfg := map[string]any{"allow_dynamic": dyn}
		if _, err := fixedHeader(t, src, "m.hpp", cfg); err == nil {
			t.Fatalf("allow_dynamic=%v: expected unbounded-string error", dyn)
		} else if !strings.Contains(err.Error(), "has no maxlen") {
			t.Errorf("allow_dynamic=%v: unexpected error: %v", dyn, err)
		}
	}
}

// TestCppDynamicStorage: with every bound in place, allow_dynamic swaps the
// storage and nothing else. The maxlen/maxcount that were the inline container's
// capacity become explicit rejects on the decode path, so the same schema keeps
// the same wire contract on a target that has a heap.
func TestCppDynamicStorage(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      s: { id: 0, type: string, maxlen: 12 }\n" +
		"      b: { id: 1, type: blob, maxlen: 8 }\n" +
		"      a: { id: 2, type: array, maxcount: 4, items: { type: u32 } }\n" +
		"      t: { id: 3, type: array, maxcount: 2, items: { type: string, maxlen: 5 } }\n"

	fix, err := fixedHeader(t, src, "m.hpp", nil)
	if err != nil {
		t.Fatalf("inline: %v", err)
	}
	for _, want := range []string{
		"sofab::FixedString<12> s", "sofab::FixedBytes<8> b",
		"sofab::InlineVector<std::uint32_t, 4> a", "sofab::InlineVector<sofab::FixedString<5>, 2> t",
	} {
		if !strings.Contains(fix, want) {
			t.Errorf("inline storage: missing %q", want)
		}
	}

	dyn, err := fixedHeader(t, src, "m.hpp", map[string]any{"allow_dynamic": true})
	if err != nil {
		t.Fatalf("dynamic: %v", err)
	}
	for _, want := range []string{
		"std::string s", "std::vector<std::uint8_t> b",
		"std::vector<std::uint32_t> a", "std::vector<std::string> t",
	} {
		if !strings.Contains(dyn, want) {
			t.Errorf("dynamic storage: missing %q", want)
		}
	}
	if strings.Contains(dyn, "sofab::Fixed") || strings.Contains(dyn, "sofab::InlineVector") {
		t.Error("dynamic storage should use no inline container")
	}
	// Each bound survives as a check — it rides into the corelib read, which
	// applies it after the §7.3 tag match and before it sizes the destination.
	// The two storage modes emit the same calls; only the members differ.
	for _, want := range []string{
		"_is.readString(s, _size, 12);",
		"_is.readBlob(b, _size, 8);",
		"_is.readArray(a, _count, 4);",
		"_r0.cap = 2; _r0.elemMax = 5;",
	} {
		if !strings.Contains(dyn, want) {
			t.Errorf("dynamic decode: missing bound check %q", want)
		}
	}
}

// genHeader generates a single header with an explicit config (no defaults added
// beyond the backend's own), returning the header body.
func genHeader(t *testing.T, src, msgFile string, cfg map[string]any) (string, error) {
	t.Helper()
	doc, err := parser.Parse([]byte(src), "in.yaml")
	if err != nil {
		t.Fatal(err)
	}
	resolved, _ := doc.Resolve()
	if errs := parser.Validate(resolved); errs != nil {
		t.Fatalf("invalid: %v", errs)
	}
	s, err := model.Build(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := analysis.Analyze(s); err != nil {
		t.Fatal(err)
	}
	files, err := (&Backend{}).Generate(s, cfg)
	if err != nil {
		return "", err
	}
	for _, f := range files {
		if f.Path == msgFile {
			return string(f.Content), nil
		}
	}
	t.Fatalf("no header %s", msgFile)
	return "", nil
}

// TestCppContainersByCorelib: the container representation is chosen solely by
// corelib — c-cpp (embedded) always uses fixed-capacity storage, pure cpp always
// uses dynamic std::vector/std::string. There is no separate knob.
func TestCppContainersByCorelib(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n      bl: { id: 0, type: blob, maxlen: 16 }\n"
	// corelib: c-cpp -> fixed containers.
	h, err := genHeader(t, src, "m.hpp", map[string]any{"namespace": "sofabuffers", "corelib": "c-cpp"})
	if err != nil {
		t.Fatalf("c-cpp generate: %v", err)
	}
	if !strings.Contains(h, "sofab::FixedBytes<16> bl") {
		t.Error("c-cpp should use fixed containers (expected sofab::FixedBytes member)")
	}
	// pure cpp (default) -> dynamic std::vector.
	h, err = genHeader(t, src, "m.hpp", map[string]any{"namespace": "sofabuffers"})
	if err != nil {
		t.Fatalf("cpp generate: %v", err)
	}
	if !strings.Contains(h, "std::vector<std::uint8_t> bl") {
		t.Error("pure cpp should use dynamic std::vector")
	}
}

// TestCppSparse: the C++ serialize is always sparse-canonical (MESSAGE_SPEC S2),
// with no config toggle. A scalar/string/blob leaf is written under an
// "if (v != default)" guard; a native scalar array (leaf) is whole-omitted vs a
// materialized default; a struct/union field and a composite-array field are
// framed LAZILY, so an all-default one is omitted rather than emitted as an empty
// wrapper -- the corelib decides that from "was any child written".
func TestCppSparse(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      a: { id: 0, type: u32, default: 7 }\n" +
		"      s: { id: 1, type: string, maxlen: 8 }\n" +
		"      bl: { id: 2, type: blob, maxlen: 8 }\n" +
		"      nums: { id: 3, type: array, maxcount: 3, items: { type: i32 }, default: [1, 2, 3] }\n" +
		"      strs: { id: 4, type: array, maxcount: 2, items: { type: string, maxlen: 4 } }\n" +
		"      st: { id: 5, type: struct, fields: { x: { id: 0, type: i32 } } }\n"
	h := headerFromYAML(t, src, "m.hpp")
	for _, want := range []string{
		"if (a != 7) { (void)_os.write(0, a); }",      // scalar guard
		"if (!s.empty()) {",                           // string guard (empty default -> empty())
		"if (!bl.empty()) {",                          // blob guard (empty default -> empty())
		"std::vector<std::int32_t> nums = {1, 2, 3};", // native array default materialized
		"if (!std::ranges::equal(nums, std::initializer_list<std::int32_t>{1, 2, 3})) {", // native array whole-omit
		"(void)_os.writeLazy(5, st);", // struct framed lazily (no guard)
	} {
		if !strings.Contains(h, want) {
			t.Errorf("header missing %q", want)
		}
	}
	// A composite array carries no whole-omission guard in generated code: the
	// wrapper frame is opened lazily and the corelib drops it when no element was
	// written (S2). Its field declares no default, so the lazy form is correct.
	if strings.Contains(h, "if (strs !=") {
		t.Error("composite array must not carry a whole-omission guard")
	}
	if !strings.Contains(h, "(void)_os.sequenceBeginLazy(4);") {
		t.Error("composite array field must be framed via sequenceBeginLazy")
	}
}

// TestCppDecodeLimits: the max_dyn_* config keys bake receiver-side decode
// limits (generator#102) into the generated header on the pure-corelib-cpp
// path: guarded macros, the cap PASSED INTO the read of each unbounded field
// (never checked in front of it -- CORELIB_PLAN §6.2.1, generator#420), and the
// derived streaming reassembly cap passed as sofab::Limits into the one-shot
// decode entry points. Unset keys or the c-cpp profile emit none of it.
func TestCppDecodeLimits(t *testing.T) {
	const src = `
version: 1
messages:
  dyn:
    payload:
      s:    { id: 0, type: string }
      bs:   { id: 1, type: string, maxlen: 8000 }
      arr:  { id: 2, type: array, items: { type: u64 } }
      barr: { id: 3, type: array, maxcount: 3, items: { type: i32 } }
`
	cfg := map[string]any{
		"max_dyn_array_count": 65536,
		"max_dyn_string_len":  4096,
		"max_dyn_blob_len":    2048, // no unbounded blob -> inert
	}
	h, err := genHeader(t, src, "dyn.hpp", cfg)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	for _, want := range []string{
		"#define SOFAB_MAX_DYN_ARRAY_COUNT 65536",
		"#define SOFAB_MAX_DYN_STRING_LEN 4096",
		// Derived cap: the largest BYTE span one top-level field can legitimately
		// reach (#228). Here that is arr — 65536 elements (the configured count
		// cap) at up to 10 varint bytes each, plus header and count word — not the
		// 8000-byte bs, and emphatically not the count 65536 itself: a count is an
		// element count, never a byte budget.
		"#define SOFAB_MAX_DYN_BUFFERED_FIELD 655364",
		// The cap rides INTO the read, behind the §7.3 tag test that lives there,
		// exactly as it already does for readArray. The schema-bounded twin keeps
		// its maxlen and states no cap: §6.2.1 forbids applying one to a field the
		// schema already bounds.
		"sofab::readStringCapped(_is, s, SOFAB_MAX_DYN_STRING_LEN);",
		"sofab::readString(_is, bs, 8000);",
		"sofab::readArrayCapped(_is, arr, SOFAB_MAX_DYN_ARRAY_COUNT, sofab::ElemBound::of<std::uint64_t>());",
		"sofab::IStreamObject<Dyn> _in{sofab::Limits{SOFAB_MAX_DYN_BUFFERED_FIELD}};",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("dyn.hpp missing %q", want)
		}
	}
	if strings.Contains(h, "SOFAB_MAX_DYN_BLOB_LEN") {
		t.Error("inert blob limit must not be emitted (no unbounded blob)")
	}
	// No cap may be tested in FRONT of a read. Such a guard runs before the tag
	// test inside readString/readBlob/readArray, so it caps a field MESSAGE_SPEC
	// §7.3 requires to be skipped -- and it also sizes nothing, which is the half
	// §6.2.1 wants decided before the allocation (generator#420, #410's class).
	if strings.Contains(h, "_is.exceedLimit()") {
		t.Errorf("no cap may be checked in generated code in front of the read (§6.2.1):\n%s", h)
	}
	// The bounded string (maxlen 8000) must not carry a cap at all: exactly one
	// string cap argument, on the unbounded s.
	if n := strings.Count(h, "SOFAB_MAX_DYN_STRING_LEN)"); n != 1 {
		t.Errorf("want exactly 1 string cap argument (unbounded field only), got %d", n)
	}

	// No keys configured -> the target's finite DEFAULTS, not "unlimited"
	// (§9.5, generator#385). Pure corelib-cpp is on the server tier.
	plain, err := genHeader(t, src, "dyn.hpp", map[string]any{})
	if err != nil {
		t.Fatalf("generate plain: %v", err)
	}
	for _, want := range []string{
		"#define SOFAB_MAX_DYN_ARRAY_COUNT 65536",
		"#define SOFAB_MAX_DYN_STRING_LEN 1048576",
		"sofab::readStringCapped(_is, s, SOFAB_MAX_DYN_STRING_LEN);",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("default limits missing %q", want)
		}
	}
	// Liveness is still a property of the schema, not of the configuration.
	if strings.Contains(plain, "SOFAB_MAX_DYN_BLOB_LEN") {
		t.Error("inert blob limit must not be emitted (no unbounded blob)")
	}
}

// TestCppBufferedFieldCapIsBytes pins the dimension of the derived reassembly cap
// (#228): SOFAB_MAX_DYN_BUFFERED_FIELD is a BYTE budget, so it must be derived
// from the worst-case byte SPAN of a field, never from an element count. Deriving
// it from counts made the corelib's exceedsBuffer reject messages the per-field
// guards accept — a valid at-cap array, and even a fully schema-bounded wrapper
// array — through try_decode, where a bare feed accepted them.
func TestCppBufferedFieldCapIsBytes(t *testing.T) {
	// A fully schema-bounded wrapper array: 5 string elements of maxlen 16 span 97
	// bytes on the wire (1 + 5*(1 id + 2 length word + 16) + 1). The cap must
	// cover it. Deriving from the count gave 50 (count 5 * 10) and rejected it.
	bounded := "version: 1\nmessages:\n  m:\n    payload:\n" +
		"      sa: { id: 0, type: array, maxcount: 5, items: { type: string, maxlen: 16 } }\n" +
		"      s:  { id: 1, type: string }\n"
	h, err := genHeader(t, bounded, "m.hpp", map[string]any{"max_dyn_string_len": 16})
	if err != nil {
		t.Fatalf("generate bounded: %v", err)
	}
	// 97, not 98: the field's own header IS the sequence_begin, so a wrapper
	// array costs `elements + terminator`, not `begin + elements + terminator`.
	// The assertion previously pinned the surplus byte the per-backend cost
	// models all carried; the comment above computed the right number all along.
	if !strings.Contains(h, "#define SOFAB_MAX_DYN_BUFFERED_FIELD 97") {
		t.Errorf("the cap must cover a fully bounded wrapper array's 97-byte span:\n%s", h)
	}

	// A dynamic array capped at 8 elements: the cap must charge 8 * the widest
	// varint element plus framing (82), not the count 8. This config sets only
	// max_dyn_array_count, which previously derived no cap at all — so the array
	// caps now buy reassembly protection they did not before.
	dyn := "version: 1\nmessages:\n  m:\n    payload:\n" +
		"      a: { id: 0, type: array, items: { type: u32 } }\n"
	h, err = genHeader(t, dyn, "m.hpp", map[string]any{"max_dyn_array_count": 8})
	if err != nil {
		t.Fatalf("generate dyn: %v", err)
	}
	for _, want := range []string{
		"#define SOFAB_MAX_DYN_BUFFERED_FIELD 82",
		"sofab::IStreamObject<M> _in{sofab::Limits{SOFAB_MAX_DYN_BUFFERED_FIELD}};",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("dynamic-array cap missing %q:\n%s", want, h)
		}
	}

	// "A field kind left uncapped" no longer exists on this target: every cap has
	// a finite default (§9.5, generator#385), so the span is derivable for any
	// schema. A key set on ONE kind therefore leaves the others at their default
	// rather than suppressing the derivation, and the cap is the byte span of the
	// widest field -- here the defaulted 4 MiB blob, not the configured 16-byte
	// string.
	mixed := "version: 1\nmessages:\n  m:\n    payload:\n" +
		"      s: { id: 0, type: string }\n" +
		"      b: { id: 1, type: blob }\n"
	h, err = genHeader(t, mixed, "m.hpp", map[string]any{"max_dyn_string_len": 16})
	if err != nil {
		t.Fatalf("generate mixed: %v", err)
	}
	for _, want := range []string{
		"#define SOFAB_MAX_DYN_STRING_LEN 16",
		"#define SOFAB_MAX_DYN_BLOB_LEN 4194304",
		"sofab::readStringCapped(_is, s, SOFAB_MAX_DYN_STRING_LEN);",
		"sofab::readBlobCapped(_is, b, SOFAB_MAX_DYN_BLOB_LEN);",
		// blob span: the widest-form header and fixlen word plus the 4 MiB payload.
		"#define SOFAB_MAX_DYN_BUFFERED_FIELD 4194309",
		"sofab::Limits{SOFAB_MAX_DYN_BUFFERED_FIELD}",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("mixed config missing %q:\n%s", want, h)
		}
	}
}

// TestCppMetadataDocs verifies the metadata doc-comment contract: enum-constant
// descriptions, bitfield-flag descriptions plus their default note, and a
// deprecated field's [[deprecated]] attribute, @deprecated doc note, and the
// warning-suppression pragma that keeps the generated encode/decode clean.
func TestCppMetadataDocs(t *testing.T) {
	src := "version: 1\n" +
		"$defs:\n" +
		"  enum:\n" +
		"    Mode:\n" +
		"      Off:    { value: 0, description: \"Node is powered down.\" }\n" +
		"      Active: { value: 1, description: \"Node is sampling and transmitting.\" }\n" +
		"      Fault:  { value: 2, description: \"Node detected an unrecoverable fault.\" }\n" +
		"  bitfield:\n" +
		"    StatusFlags:\n" +
		"      ready:      { pos: 0, default: true, description: \"Node has completed initialization.\" }\n" +
		"      overheated: { pos: 1, description: \"Core temperature exceeded the safe threshold.\" }\n" +
		"messages:\n" +
		"  Telemetry:\n" +
		"    payload:\n" +
		"      legacyId: { id: 1, type: u32, description: \"Old identifier retained for backward compatibility.\", deprecated: true }\n" +
		"      mode:     { id: 2, type: enum, enum: { $ref: \"#/$defs/enum/Mode\" }, description: \"Current operating mode.\" }\n" +
		"      status:   { id: 3, type: bitfield, bits: { $ref: \"#/$defs/bitfield/StatusFlags\" }, description: \"Health flags for this sample.\" }\n"
	// The enum and the bitfield are $defs types: the shared header defines them.
	h := headerFromYAML(t, src, "telemetry.hpp") + headerFromYAML(t, src, "sofab-defs.hpp")
	for _, want := range []string{
		// enum-constant descriptions
		"Off = 0,  ///< Node is powered down.",
		"Active = 1,  ///< Node is sampling and transmitting.",
		"Fault = 2,  ///< Node detected an unrecoverable fault.",
		// bitfield-flag descriptions + default note
		"StatusFlags_Ready = 1ULL,  ///< Node has completed initialization. (default: true)",
		"StatusFlags_Overheated = 2ULL,  ///< Core temperature exceeded the safe threshold.",
		// deprecated field: native attribute + doc note
		"[[deprecated]] std::uint32_t legacyId = 0;  ///< Old identifier retained for backward compatibility. @deprecated",
		// warning-suppression pragma around the generated member functions
		"#pragma GCC diagnostic push",
		"#pragma GCC diagnostic ignored \"-Wdeprecated-declarations\"",
		"#pragma GCC diagnostic pop",
		// the default constructor is explicitly defaulted inside the suppressed
		// span so its use of the deprecated member's initializer never warns
		"Telemetry() = default;",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("header missing %q:\n%s", want, h)
		}
	}
	// A flag without a default must NOT get a default note.
	if strings.Contains(h, "safe threshold. (default:") {
		t.Errorf("flag without a schema default must not carry a default note:\n%s", h)
	}
}

// trimSrc is a def covering every native element family behind a `maxcount: N`
// (trimmed) plus a nested matrix row and, on the heap profile, a count-less
// array (both untrimmed).
const trimSrc = "version: 1\nmessages:\n  M:\n    payload:\n" +
	"      u32s: { id: 0, type: array, maxcount: 5, items: { type: u32 } }\n" +
	"      f32s: { id: 1, type: array, maxcount: 3, items: { type: fp32 } }\n" +
	"      ens: { id: 2, type: array, maxcount: 3, items: { type: enum, enum: { a: 0, b: 1 } } }\n" +
	"      bls: { id: 3, type: array, maxcount: 4, items: { type: boolean } }\n" +
	"      matrix: { id: 4, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: u32 } } }\n"

// TestCppNativeArrayWritesEveryElement: `maxcount: N` is a CAPACITY, not a length
// (MESSAGE_SPEC §3 as tightened by documentation#29): the wire count M IS the
// array's length, so nothing that carries it may be elided. The
// trailing-default-run trim this backend used to apply (sofab::trimTail) was
// correct only under the superseded fixed-length reading and is gone -- with it
// [1,2,3,0,0] would encode exactly like [1,2,3] and decode two elements short.
// Both corelibs write through the same templated span overload, so both profiles
// hand over the whole container.
func TestCppNativeArrayWritesEveryElement(t *testing.T) {
	for _, corelib := range []string{"cpp", "c-cpp"} {
		t.Run(corelib, func(t *testing.T) {
			h, err := genHeader(t, trimSrc, "m.hpp", map[string]any{"namespace": "sofabuffers", "corelib": corelib})
			if err != nil {
				t.Fatalf("generate: %v", err)
			}
			wants := []string{
				// Numeric + float fields hand the container over whole.
				"(void)_os.write(0, u32s);",
				"(void)_os.write(1, f32s);",
				// An enum array hands its container over whole too: both corelibs
				// take a container of scoped enums since corelib-cpp#138 /
				// corelib-c-cpp#166, converting per element as they encode.
				"(void)_os.write(2, ens);",
			}
			// A boolean array's element is std::uint8_t on BOTH legs, so the member
			// already holds the wire bytes and is handed over whole -- no temp.
			wants = append(wants, "(void)_os.write(3, bls);")
			for _, want := range wants {
				if !strings.Contains(h, want) {
					t.Errorf("[%s] header missing %q:\n%s", corelib, want, h)
				}
			}
			// The superseded helper must not be called at all any more. The corelibs
			// still ship it (marked deprecated) so older generated code compiles;
			// this generator must not reach for it.
			if strings.Contains(h, "trimTail") {
				t.Errorf("[%s] a native array must not be trimmed (count is a capacity):\n%s", corelib, h)
			}
			// A nested matrix ROW is an array ELEMENT, so it takes the positional
			// rule: an interior row equal to the element default is not written and
			// leaves an id gap; the last row always is. The row has no frame of its
			// own (it is one count-prefixed value), so the rule lands on the write.
			rowType := "std::vector<std::uint32_t>"
			if corelib == "c-cpp" {
				rowType = "sofab::InlineVector<std::uint32_t, 3>"
			}
			if !strings.Contains(h, "if (_e0 != "+rowType+"{} || _i0 + 1 == _n0) {") {
				t.Errorf("[%s] a matrix row must be omitted in the interior when default:\n%s", corelib, h)
			}
			if !strings.Contains(h, "(void)_os.write(static_cast<sofab::id>(_i0), _e0);") {
				t.Errorf("[%s] a matrix row must still be written whole:\n%s", corelib, h)
			}
			// The member carries a LENGTH: a `maxcount: 5` array with no default is
			// EMPTY, not five zeros, so the profiles cannot disagree about what
			// [1, 2] means on this field.
			wantMember := "std::vector<std::uint32_t> u32s = {};"
			if corelib == "c-cpp" {
				wantMember = "sofab::InlineVector<std::uint32_t, 5> u32s = {};"
			}
			if !strings.Contains(h, wantMember) {
				t.Errorf("[%s] a count:N array must be length-carrying (%s):\n%s", corelib, wantMember, h)
			}
			// Both corelibs read through readArray, which carries the bound and
			// performs the reset behind the tag match; the c-cpp signature also
			// takes the wire count, since it sizes a dynamic destination. Nothing
			// follows it: there is no fill-back to N (§3).
			wantRead := "sofab::readArray(_is, u32s, 5, sofab::ElemBound::of<std::uint32_t>());"
			if corelib == "c-cpp" {
				wantRead = "_is.readArray(u32s, _count, 5);"
			}
			if !strings.Contains(h, wantRead) {
				t.Errorf("[%s] fixed-count decode must read the whole array (%s):\n%s", corelib, wantRead, h)
			}
			if strings.Contains(h, "fillTo") {
				t.Errorf("[%s] decode must not refill a count:N array (count is a capacity):\n%s", corelib, h)
			}
		})
	}
}

// TestCppDynamicArrayNotTrimmed: neither a count-less nor a `maxcount: N` array is
// narrowed on encode -- since documentation#29 the two are the same rule, so the
// counted one lost its carve-out too.
func TestCppDynamicArrayNotTrimmed(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      dyn: { id: 0, type: array, items: { type: u32 } }\n" +
		"      dynf: { id: 1, type: array, items: { type: fp32 } }\n" +
		"      dynen: { id: 2, type: array, items: { type: enum, enum: { a: 0, b: 1 } } }\n" +
		"      dynbl: { id: 3, type: array, items: { type: boolean } }\n" +
		"      fixed: { id: 4, type: array, maxcount: 4, items: { type: u32 } }\n"
	h, err := genHeader(t, src, "m.hpp", map[string]any{"namespace": "sofabuffers", "corelib": "cpp"})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	for _, want := range []string{
		"(void)_os.write(0, dyn);",
		"(void)_os.write(1, dynf);",
		"(void)_os.write(2, dynen);",
		"(void)_os.write(3, dynbl);", // bool elements ARE the wire bytes -- no temp
		"(void)_os.write(4, fixed);", // the counted one no longer trims either
	} {
		if !strings.Contains(h, want) {
			t.Errorf("header missing %q:\n%s", want, h)
		}
	}
	if strings.Contains(h, "trimTail") {
		t.Errorf("no array may be trimmed any more:\n%s", h)
	}
}

// TestCppFixedCountResetsSchemaDefaultTail: a `maxcount: N` array decodes to exactly
// the M elements the wire carried — `maxcount` is a capacity, so nothing is filled in
// at [M, N) (MESSAGE_SPEC §3). The member starts at the field's *declaration*
// default, so without a reset a non-zero SCHEMA default would leak past what the
// read delivered: `default: [1,2,3]` on `maxcount: 5` decoding a 2-element wire [1,2]
// would yield the three-element [1,2,3] instead of the two-element [1,2] — a
// different value, not merely a different tail.
//
// The reset is gated on a non-zero schema default: every other schema's decode
// stays byte-identical.
func TestCppFixedCountResetsSchemaDefaultTail(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      a: { id: 0, type: array, maxcount: 5, items: { type: u32 } }\n" + // no default
		"      b: { id: 1, type: array, maxcount: 3, items: { type: u32 }, default: [0, 0, 0] }\n" + // all-zero default
		"      c: { id: 2, type: array, maxcount: 5, items: { type: u32 }, default: [1, 2, 3] }\n" + // non-zero default
		"      d: { id: 3, type: array, maxcount: 3, items: { type: fp32 }, default: [1.5, 0.0] }\n" + // non-zero fp default
		"      e: { id: 4, type: array, maxcount: 3, items: { type: boolean }, default: [true, false] }\n" // non-zero bool default
	for _, corelib := range []string{"cpp", "c-cpp"} {
		t.Run(corelib, func(t *testing.T) {
			h, err := genHeader(t, src, "m.hpp", map[string]any{"namespace": "sofabuffers", "corelib": corelib})
			if err != nil {
				t.Fatalf("generate: %v", err)
			}
			// The member still declares the schema default: an ABSENT field must
			// reconstruct to it (sparse-omission contract, MESSAGE_SPEC S2).
			wantC := "std::vector<std::uint32_t> c = {1, 2, 3};"
			if corelib == "c-cpp" {
				wantC = "sofab::InlineVector<std::uint32_t, 5> c = {1, 2, 3};"
			}
			if !strings.Contains(h, wantC) {
				t.Errorf("[%s] schema default must stay the member's declaration default:\n%s", corelib, h)
			}
			// A non-zero schema default must be reset on decode so the M elements the
			// wire carried are the whole value, rather than landing on top of the
			// declaration default and leaving its longer tail behind (MESSAGE_SPEC
			// S3) -- `maxcount` is a capacity, so nothing is filled in at [M, N) and
			// there is no encoder trim any more. Both corelibs now do it inside
			// readArray — behind the tag match and the bound, which is the order
			// that makes a §7.3-skipped or rejected occurrence leave the target
			// alone. Neither profile resets in the arm any more.
			{
				for _, bad := range []string{"\n            c = {};", "\n            d = {};", "\n            e = {};"} {
					if strings.Contains(h, bad) {
						t.Errorf("[%s] the arm must not reset %q — readArray does it behind the bound:\n%s", corelib, bad, h)
					}
				}
				wantRead := "sofab::readArray(_is, c, 5, sofab::ElemBound::of<std::uint32_t>());"
				if corelib == "c-cpp" {
					wantRead = "_is.readArray(c, _count, 5);"
				}
				if !strings.Contains(h, wantRead) {
					t.Errorf("[%s] the bound must ride into readArray (%s):\n%s", corelib, wantRead, h)
				}
			}
			// A field with no schema default, or an all-zero one, already declares an
			// all-zero array: no reset, generated code unchanged.
			for _, bad := range []string{"\n            a = {};", "\n            b = {};"} {
				if strings.Contains(h, bad) {
					t.Errorf("[%s] zero/absent-default array must not emit a reset, found %q:\n%s", corelib, bad, h)
				}
			}
		})
	}
}

// TestCppDynamicArrayNoReset: a count-less array lowers to a std::vector that
// decode resizes to the wire count, so it has no stale tail and needs no reset.
func TestCppDynamicArrayNoReset(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      dyn: { id: 0, type: array, items: { type: u32 }, default: [1, 2, 3] }\n"
	h, err := genHeader(t, src, "m.hpp", map[string]any{"namespace": "sofabuffers", "corelib": "cpp"})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if strings.Contains(h, "\n            dyn = {};") {
		t.Errorf("dynamic array must not emit a reset:\n%s", h)
	}
	// The wire count is bounded by the target's finite default cap (§9.5,
	// generator#385); readArray still sizes the vector from it.
	if !strings.Contains(h, "sofab::readArrayCapped(_is, dyn, SOFAB_MAX_DYN_ARRAY_COUNT, sofab::ElemBound::of<std::uint32_t>());") {
		t.Errorf("dynamic array should read through readArray (which sizes it):\n%s", h)
	}
}

// g_containsInOrder reports whether the needles appear in s in the given order.
func g_containsInOrder(s string, needles ...string) bool {
	for _, n := range needles {
		i := strings.Index(s, n)
		if i < 0 {
			return false
		}
		s = s[i+len(n):]
	}
	return true
}

// TestCppWireTypeGuard pins where the MESSAGE_SPEC §7.3 decision lives on the
// pure-corelib-cpp path. It used to be a generated compare in every case arm
// (generator#174); the corelib now makes it inside the typed read itself, which
// compares the delivered field's whole wire tag against the one the read declares
// and leaves a contradicting field unconsumed for the driver to skip (the seam).
//
// So a scalar, fixlen or struct/union arm carries NO guard, and the fixlen kinds
// state their subtype by calling readString/readBlob rather than a bare read().
// Array arms keep theirs: the arm resets its destination before the read, and that
// reset must not run for a field §7.3 skips (§7.4 — a skipped occurrence is not an
// occurrence).
func TestCppWireTypeGuard(t *testing.T) {
	h := headerFromYAML(t, `
version: 1
messages:
  M:
    payload:
      a: { id: 0, type: u8 }
      b: { id: 1, type: i32 }
      c: { id: 2, type: boolean }
      d: { id: 3, type: fp32 }
      e: { id: 4, type: fp64 }
      f: { id: 5, type: string, maxlen: 8 }
      g: { id: 6, type: blob, maxlen: 8 }
      h: { id: 7, type: struct, fields: { x: { id: 0, type: u8 } } }
      i: { id: 8, type: array, maxcount: 2, items: { type: u32 } }
      j: { id: 9, type: array, maxcount: 2, items: { type: i32 } }
      k: { id: 10, type: array, maxcount: 2, items: { type: fp64 } }
      l: { id: 11, type: array, maxcount: 2, items: { type: string, maxlen: 4 } }
`, "m.hpp")
	// Every kind states its expectation through the call it makes, and the corelib
	// compares the tag: readString/readBlob name the fixlen subtype, readArray the
	// array kind (and carries the bounds), read() the rest.
	for _, want := range []string{
		"sofab::readString(_is, f, 8);",
		"sofab::readBlob(_is, g, 8);",
		"sofab::readArray(_is, i, 2, sofab::ElemBound::of<std::uint32_t>());",
		"sofab::readArray(_is, j, 2, sofab::ElemBound::of<std::int32_t>());",
		"sofab::readArray(_is, k, 2);",
		"sofab::read(_is, h);", // nested struct
	} {
		if !strings.Contains(h, want) {
			t.Errorf("m.hpp missing %q\n%s", want, h)
		}
	}
	// NOTHING in a pure-corelib-cpp deserialize compares a wire type any more —
	// that is the point of the seam. A single leftover comparison is a regression.
	//
	// Scoped to the message types: the shared wrapper-array collector emitted
	// ahead of the namespace does compare one, because an ELEMENT skipped for a
	// contradicting wire type must leave the container untouched and only the
	// collector can see that (there is no typed read to fold the decision into).
	body := h
	if i := strings.Index(body, "#endif // SOFABGEN_WRAPPER_SEQ_HELPERS"); i >= 0 {
		body = body[i:]
	}
	if strings.Contains(body, "_is.wire() !=") || strings.Contains(body, "_is.fixType() !=") {
		t.Errorf("the pure-cpp deserialize must carry no wire comparison at all\n%s", h)
	}
}

// TestCppWireTypeGuardOnCCpp: corelib-c-cpp now exposes IStreamImpl::wire() /
// fixType() with the same sofab::Wire/sofab::Fix surface as corelib-cpp
// (corelib-c-cpp#104), so the §7.3 guard is emitted for the c-cpp profile too —
// the same shape as the pure-C++ path. Emitting it is also what makes the §7.4
// interaction rule hold there: the guard's `break` precedes the array-wrapper
// clear, so a mis-typed later occurrence cannot wipe a valid earlier array.
func TestCppWireTypeGuardOnCCpp(t *testing.T) {
	h, err := fixedHeader(t, `
version: 1
messages:
  M:
    payload:
      a: { id: 0, type: u8 }
      b: { id: 1, type: string, maxlen: 8 }
`, "m.hpp", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	// No profile emits a wire comparison any more. The c-cpp wrapper was the last
	// one to: its C decoder now unbinds a contradicting read and skips the field,
	// and the arms that must touch their destination before binding it go through
	// readString/readBlob/readArray/readSequence, which settle the tag first.
	for _, bad := range []string{"_is.wire()", "_is.fixType()"} {
		if strings.Contains(h, bad) {
			t.Errorf("c-cpp deserialize must carry no %q comparison:\n%s", bad, h)
		}
	}
	for _, want := range []string{"_is.read(a);", "_is.readString(b, _size, 8);"} {
		if !strings.Contains(h, want) {
			t.Errorf("c-cpp profile must emit %q\n%s", want, h)
		}
	}
}

// TestCppWrapperArrayCleared pins the MESSAGE_SPEC §7.4 array-wrapper half
// (generator#175): an array wrapper IS the array's value (§5), so a repeated
// field id replaces it whole. The collectors place by element index / emplace in
// arrival order and never reset, so the case arm must clear the target first —
// otherwise a second opening merges into the first one's elements. Native scalar
// arrays read the whole array in one call and already replace, so they get no
// clear.
func TestCppWrapperArrayCleared(t *testing.T) {
	h := headerFromYAML(t, `
version: 1
messages:
  M:
    payload:
      strs:   { id: 0, type: array, maxcount: 3, items: { type: string, maxlen: 4 } }
      blobs:  { id: 1, type: array, maxcount: 3, items: { type: blob, maxlen: 4 } }
      msgs:   { id: 2, type: array, maxcount: 2, items: { type: struct, fields: { x: { id: 0, type: u8 } } } }
      native: { id: 3, type: array, maxcount: 3, items: { type: u32 } }
`, "m.hpp")
	// The replace-whole reset moved out of the case arm entirely: it is prepare()
	// on the corelib collectors (sofab::StringSeq / BlobSeq for the leaves,
	// sofab::MessageSeq for the object path), which IStreamImpl::read calls once
	// the SequenceStart tag matched — so it can no longer wipe a valid earlier
	// occurrence on a §7.3-skipped one. The arms must therefore carry no clear at
	// all, and must name a collector.
	for _, want := range []string{
		"sofab::StringSeq _r0{strs, ",
		"sofab::BlobSeq _r0{blobs, ",
		"sofab::MessageSeq<",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("m.hpp missing corelib collector %q\n%s", want, h)
		}
	}
	// Scoped to deserialize(): reset() clears the very same members, by design
	// and in the only place a clear belongs (generator#744).
	arms := deserializeBody(t, h)
	for _, notWant := range []string{"strs.clear();", "blobs.clear();", "msgs.clear();", "native.clear();"} {
		if strings.Contains(arms, notWant) {
			t.Errorf("the arm must not clear %q — prepare() does it behind the tag match:\n%s", notWant, arms)
		}
	}
}

// deserializeBody is the generated deserialize() of the FIRST message in h --
// the decode arms, and nothing else of the header. Several checks are about
// what an arm may not do, which a whole-header search cannot tell from the same
// statement in reset().
func deserializeBody(t *testing.T, h string) string {
	t.Helper()
	const open = "void deserialize("
	i := strings.Index(h, open)
	if i < 0 {
		t.Fatalf("no deserialize() in:\n%s", h)
	}
	rest := h[i:]
	// The member functions are emitted one per block at a fixed indent, so the
	// first line that closes at that indent ends the body.
	j := strings.Index(rest, "\n    }\n")
	if j < 0 {
		t.Fatalf("deserialize() does not end:\n%s", rest)
	}
	return rest[:j]
}

// TestCppNativeArrayIsNotPaddedToCount pins the construction value of a
// `maxcount: N` native array in BOTH storage modes, now that `maxcount` is a CAPACITY
// rather than a length (MESSAGE_SPEC §3 / documentation#29).
//
// The growable storage (allow_dynamic) carries its own length, so it expresses
// 0..N: a fresh array is EMPTY and a declared `default` shorter than N is
// materialized exactly as written, never tail-padded. That is what keeps
// [10, 20] a two-element value distinct from [10, 20, 0, 0].
//
// The heap-free storage says the same thing: sofab::InlineVector<T, N> is inline
// slots plus a logical length, so [10, 20] on a `maxcount: 4` field is a two-element
// value there too. No native array member is a bare std::array<T,N> any more --
// that container has no logical length, so it could only ever hold N elements and
// the same schema would have had two different wire images.
func TestCppNativeArrayIsNotPaddedToCount(t *testing.T) {
	src := "version: 1\nmessages:\n  m:\n    payload:\n" +
		"      zeros:   { id: 0, type: array, maxcount: 4, items: { type: u32 } }\n" +
		"      partial: { id: 1, type: array, maxcount: 4, items: { type: u32 }, default: [10, 20] }\n" +
		"      floats:  { id: 2, type: array, maxcount: 3, items: { type: fp32 } }\n" +
		"      flags:   { id: 3, type: array, maxcount: 2, items: { type: boolean } }\n"

	dyn, err := genHeader(t, src, "m.hpp", map[string]any{"corelib": "c-cpp", "allow_dynamic": true})
	if err != nil {
		t.Fatalf("generate allow_dynamic: %v", err)
	}
	for _, want := range []string{
		"std::vector<std::uint32_t> zeros = {};",
		"std::vector<std::uint32_t> partial = {10, 20};",
		"std::vector<float> floats = {};",
		// A boolean array's element is std::uint8_t on the c-cpp leg: the C
		// decoder writes into the destination's own bytes and std::vector<bool>
		// is the bit-packed specialisation, which has none.
		"std::vector<std::uint8_t> flags = {};",
	} {
		if !strings.Contains(dyn, want) {
			t.Errorf("a bounded array in dynamic storage must not be padded to its count, missing %q:\n%s", want, dyn)
		}
	}
	// The JSON harness index-assigns into the container, so a growable one has to
	// be sized to the input first -- otherwise an empty member swallows every
	// element (the same MAX_SIZE fill symptom the padding used to hide).
	dynJSON, err := genHeader(t, src, "harness/_json.hpp", map[string]any{"corelib": "c-cpp", "allow_dynamic": true, "emit": "project"})
	if err != nil {
		t.Fatalf("generate allow_dynamic project: %v", err)
	}
	if !strings.Contains(dynJSON, "o.zeros.resize(sofab_json_array_size(c));") {
		t.Errorf("a growable native array must be sized from the JSON input:\n%s", dynJSON)
	}

	// The heap-free storage mode expresses the SAME values, in sofab::InlineVector
	// -- inline slots plus a logical length. That is the whole point: without a
	// length it could only ever hold N elements, so [10, 20] on a maxcount: 4 field
	// would be a different value (and a different wire image) here than under
	// allow_dynamic, for one and the same schema.
	fixed, err := genHeader(t, src, "m.hpp", map[string]any{"corelib": "c-cpp"})
	if err != nil {
		t.Fatalf("generate fixed: %v", err)
	}
	for _, want := range []string{
		"sofab::InlineVector<std::uint32_t, 4> zeros = {};",
		"sofab::InlineVector<std::uint32_t, 4> partial = {10, 20};",
	} {
		if !strings.Contains(fixed, want) {
			t.Errorf("heap-free storage must carry a length, missing %q:\n%s", want, fixed)
		}
	}
	if strings.Contains(fixed, "std::array<std::uint32_t, 4>") {
		t.Errorf("no native array member may be a bare std::array any more:\n%s", fixed)
	}
	// The JSON path sizes BOTH containers now: InlineVector has a resize() too
	// (corelib-c-cpp), so neither leg index-assigns into a container that is the
	// wrong length.
	fixedJSON, err := genHeader(t, src, "harness/_json.hpp", map[string]any{"corelib": "c-cpp", "emit": "project"})
	if err != nil {
		t.Fatalf("generate fixed project: %v", err)
	}
	if !strings.Contains(fixedJSON, "o.zeros.resize(sofab_json_array_size(c));") {
		t.Errorf("an inline native array must be sized from the JSON input too:\n%s", fixedJSON)
	}
}

// TestCppDeprecatedSuppressionSpansTheClass: the deprecation-suppression pragma
// must enclose the whole class definition, not just its member functions.
//
// A [[deprecated]] member is touched by the implicitly-defined special member
// functions — destructor, copy/move constructor, assignment — and those
// definitions are located AT THE CLASS. With the region starting after the
// member declarations, a consumer that merely declared a message value got a
// deprecation warning for a field it never named, pointing at a header line it
// cannot edit. The attribute then fires for everyone instead of for the one
// caller still using the field, which is the opposite of what marking it
// deprecated is for.
//
// The attribute itself stays on the member: a consumer writing msg.oldField
// must still be warned, at its own line.
func TestCppDeprecatedSuppressionSpansTheClass(t *testing.T) {
	src := "version: 1\nmessages:\n  m:\n    payload:\n" +
		"      keep: { id: 0, type: u32 }\n" +
		"      old:  { id: 1, type: u32, deprecated: true }\n"
	h, err := genHeader(t, src, "m.hpp", map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	push := strings.Index(h, "#pragma GCC diagnostic ignored \"-Wdeprecated-declarations\"")
	open := strings.Index(h, "struct M : sofab::Message {")
	pop := strings.Index(h, "#pragma GCC diagnostic pop")
	if push < 0 || open < 0 || pop < 0 {
		t.Fatalf("expected a suppressed span around the class:\n%s", h)
	}
	if push > open {
		t.Errorf("the suppression must start BEFORE the class, or the implicit "+
			"destructor/copy members warn at every consumer:\n%s", h)
	}
	if pop < strings.LastIndex(h[:pop+1], "};") {
		t.Errorf("the suppression must end after the class closes:\n%s", h)
	}
	// The attribute survives, so a consumer touching the field is still warned.
	if !strings.Contains(h, "[[deprecated]] std::uint32_t old") {
		t.Errorf("the member must keep its [[deprecated]] attribute:\n%s", h)
	}
	// A message with nothing deprecated emits no pragma at all.
	plain, err := genHeader(t, "version: 1\nmessages:\n  m:\n    payload:\n      keep: { id: 0, type: u32 }\n", "m.hpp", map[string]any{})
	if err != nil {
		t.Fatalf("generate plain: %v", err)
	}
	if strings.Contains(plain, "diagnostic") {
		t.Errorf("no deprecated field: no pragma should be emitted:\n%s", plain)
	}
}

// TestCppResetPutsEveryFieldBackInPlace pins the generated reset() and the reuse
// contract it exists for.
//
// A field whose value equals its declared default is omitted from the encoded
// bytes entirely - a sequence-typed one included. An omitted field delivers no
// deserialize() callback, so nothing on the callback side can clear a reused
// destination: the array-replaces-whole clear inside the wrapper collectors
// hangs off the sequence header, which an absent field never sends. The clear
// therefore has to happen at the START of the decode, which is what reset() is.
func TestCppResetPutsEveryFieldBackInPlace(t *testing.T) {
	src := "version: 1\nmessages:\n  m:\n    payload:\n" +
		"      items:  { id: 0, type: array, maxcount: 4, items: { type: struct, fields: { x: { id: 0, type: i32 } } } }\n" +
		"      names:  { id: 1, type: array, maxcount: 4, items: { type: string, maxlen: 16 } }\n" +
		"      nums:   { id: 2, type: array, maxcount: 3, items: { type: u16 }, default: [7, 8, 9] }\n" +
		"      nested: { id: 3, type: struct, fields: { a: { id: 0, type: i32, default: -4 }, s: { id: 1, type: string, maxlen: 8, default: \"hi\" } } }\n" +
		"      tag:    { id: 4, type: i32, default: 3 }\n"
	h, err := genHeader(t, src, "m.hpp", map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	for _, want := range []string{
		"    void reset() noexcept {",
		// Every member goes back to the value its DECLARATION carries, so the
		// reset and the wire-absent value cannot drift apart. A `maxcount: N` array
		// is EMPTY at rest -- `maxcount` is a capacity, not a length (MESSAGE_SPEC
		// §3) -- and a declared default shorter than the count stands as written.
		"        items.clear();",
		"        names.clear();",
		"        nums = {7, 8, 9};",
		"        tag = 3;",
		// A struct member recurses instead of being assigned a fresh temporary:
		// in place, so the nested containers keep their capacity too.
		"        nested.reset();",
		// The nested type carries its own reset, with its own declared defaults.
		"        a = -4;",
		"        s = \"hi\";",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("reset() missing %q:\n%s", want, h)
		}
	}
	// Public: a caller driving the stream itself owns its destination and needs
	// the same call. It must not be tucked below a private:.
	if strings.Contains(h, "private:") {
		t.Errorf("reset() must stay public - generated messages have no private section:\n%s", h)
	}
	// The reuse entry point resets the caller's destination and then decodes
	// straight into it, through IStreamInto (generator#744) -- the same three
	// lines the fixed profile emits. Staging in a second instance and copying
	// across would mask the staleness but throw away every buffer `out` already
	// holds, which is the only reason to pass a destination in.
	for _, want := range []string{
		"static sofab::IStreamImpl::Result try_decode(const std::uint8_t *_data, std::size_t _len, M &_out) {",
		"        _out.reset();",
		"        sofab::IStreamInto<M> _in{_out, sofab::Limits{SIZE_MAX}};",
		"        return _in.feed(_data, _len);",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("try_decode missing %q:\n%s", want, h)
		}
	}
	if strings.Contains(h, "_out = *_in;") {
		t.Errorf("try_decode must decode into the caller's destination, not copy into it:\n%s", h)
	}
	// The callback knot IStreamInto untied: no stream reached through a pointer
	// patched in after its own construction.
	if strings.Contains(h, "sofab::IStreamInline *_isp") {
		t.Errorf("try_decode must not need a self-reference fixup any more:\n%s", h)
	}
	// The reset runs before the bytes are fed - after would undo the decode.
	if strings.Index(h, "_out.reset();") > strings.Index(h, "return _in.feed(_data, _len);") {
		t.Errorf("out.reset() must precede the feed:\n%s", h)
	}
	// The sequence-start clear is untouched: a re-opened wrapper still replaces
	// the array whole rather than merging into the earlier occurrence.
	if !strings.Contains(h, "sofab::MessageSeq<std::vector<M_Items>> _r0; _r0.out = &items;") {
		t.Errorf("the wrapper collector (and its replace-whole clear) must be unchanged:\n%s", h)
	}
}

// TestCppReinitResetLeavesTheUnionAlone: the message's reset() reconstructs on
// the static c-cpp profile (generator#744), which puts a union member back to
// its default option through the union's own constructor. The union class keeps
// its per-option reset: it is not a message, and an option is selected, not
// cleared.
func TestCppReinitResetLeavesTheUnionAlone(t *testing.T) {
	src := "version: 1\nmessages:\n  m:\n    payload:\n" +
		"      pick:\n        id: 0\n        type: union\n        default_id: 1\n        oneof:\n" +
		"          a: { id: 0, type: u32, default: 7 }\n" +
		"          b: { id: 1, type: string, maxlen: 8 }\n" +
		"      n: { id: 1, type: u16, default: 3 }\n"
	h, err := genHeader(t, src, "m.hpp", map[string]any{"corelib": "c-cpp"})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if !strings.Contains(h, "        ::new (static_cast<void *>(this)) M();") {
		t.Errorf("the message must reconstruct:\n%s", h)
	}
	// The union's reset selects its default option; it is not reconstructed.
	if !strings.Contains(h, `void reset() noexcept { mutable_b() = ""; }`) {
		t.Errorf("the union must keep its per-option reset:\n%s", h)
	}
	if strings.Contains(h, "::new (static_cast<void *>(this)) M_Pick();") {
		t.Errorf("a union is not a message and must not reconstruct itself:\n%s", h)
	}
}

// TestCppTryDecodeCarriesTheDerivedReassemblyCap: IStreamInto takes the
// destination first, so a configured cap rides in as a TRAILING argument - the
// IStreamObject spelling (the cap as the only argument) does not compile there.
func TestCppTryDecodeCarriesTheDerivedReassemblyCap(t *testing.T) {
	src := "version: 1\nmessages:\n  m:\n    payload:\n" +
		"      a: { id: 0, type: array, items: { type: u32 } }\n"
	h, err := genHeader(t, src, "m.hpp", map[string]any{"max_dyn_array_count": 8})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if !strings.Contains(h, "_in{_out, sofab::Limits{SOFAB_MAX_DYN_BUFFERED_FIELD}};") {
		t.Errorf("try_decode's stream must carry the cap after the destination:\n%s", h)
	}
	// The uncapped case passes the callback alone (the fixed profile's
	// IStreamInline has no limits parameter at all). It is now reachable only
	// through corelib: c-cpp, which is statically bounded and where the keys are
	// inert -- on pure corelib-cpp every cap has a finite default (§9.5,
	// generator#385), so a cap is always derived.
	bounded := "version: 1\nmessages:\n  m:\n    payload:\n" +
		"      a: { id: 0, type: array, maxcount: 4, items: { type: u32 } }\n"
	plain, err := genHeader(t, bounded, "m.hpp", map[string]any{"corelib": "c-cpp"})
	if err != nil {
		t.Fatalf("generate plain: %v", err)
	}
	if strings.Contains(plain, "sofab::Limits") {
		t.Errorf("no cap configured: no Limits argument:\n%s", plain)
	}
}

// TestCppFixedProfileDecodesIntoTheDestination: the heap-free profile decodes
// into the caller's object too (generator#744).
//
// It used to decode into a freshly constructed IStreamObject and copy the result
// over the destination, which put a SECOND whole message on the stack of every
// decode plus a copy of it -- on the profile with the least stack to spare. What
// kept it that way was the heap profile's shape, not the staging: IStreamInline
// holds a std::function, which has no business in .text here. IStreamInto has
// none (the same C-ABI field callback IStreamObject uses, pointed at the
// caller's object), so the copy is gone and the callback plumbing stays out.
func TestCppFixedProfileDecodesIntoTheDestination(t *testing.T) {
	src := "version: 1\nmessages:\n  m:\n    payload:\n" +
		"      names: { id: 0, type: array, maxcount: 4, items: { type: string, maxlen: 16 } }\n" +
		"      tag:   { id: 1, type: i32, default: 3 }\n"
	h, err := genHeader(t, src, "m.hpp", map[string]any{"corelib": "c-cpp"})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	for _, want := range []string{
		"    void reset() noexcept {",
		// Every field is inline on this profile, so reset() is the constructor
		// again rather than a second copy of the defaults (generator#744).
		"        this->M::~M();",
		"        ::new (static_cast<void *>(this)) M();",
		"        _out.reset();",
		"        sofab::IStreamInto<M> _in{_out};",
		"        return _in.feed(_data, _len);",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("fixed profile missing %q:\n%s", want, h)
		}
	}
	// The defaults are still declared once, on the members themselves.
	for _, want := range []string{"names = {};", "tag = 3;"} {
		if !strings.Contains(h, want) {
			t.Errorf("fixed profile lost a member default %q:\n%s", want, h)
		}
	}
	// The staging instance and its copy are what #744 removed.
	if strings.Contains(h, "if (_r.ok()) { _out = *_in; }") {
		t.Errorf("try_decode must decode into the caller's destination, not copy into it:\n%s", h)
	}
	// Still no callback plumbing: IStreamInto needs none, and std::function does
	// not exist in a freestanding build. (reset()'s doc comment names
	// IStreamInline as the thing a caller might be driving; what must not appear
	// is a stream instantiated here.)
	if strings.Contains(h, "sofab::IStreamInline _is") {
		t.Errorf("the fixed profile must not route try_decode through a std::function:\n%s", h)
	}
	// The reset runs before the bytes are fed - after would undo the decode.
	if strings.Index(h, "        _out.reset();") > strings.Index(h, "        return _in.feed(_data, _len);") {
		t.Errorf("out.reset() must precede the feed:\n%s", h)
	}
	// decode() returns by value, so IT still owns an instance: the by-value API
	// is unchanged, only the one that is handed a destination moved.
	if !strings.Contains(h, "        sofab::IStreamObject<M> _in;") {
		t.Errorf("decode() must still stage in its own IStreamObject:\n%s", h)
	}
}

// TestCppDecodeMovesTheResultOut: decode() returns the message out of a local
// IStreamObject that dies on return, so it must MOVE it. NRVO cannot apply to
// *in (a member of that local, not the local itself); a plain `return *in;`
// copy-constructs every std::string/std::vector of the message, allocating each
// container a second time per decode. Every profile and storage mode emits the
// same line, and <utility> is included for it rather than left to transitive
// includes.
func TestCppDecodeMovesTheResultOut(t *testing.T) {
	src := "version: 1\nmessages:\n  m:\n    payload:\n" +
		"      names: { id: 0, type: array, maxcount: 4, items: { type: string, maxlen: 16 } }\n" +
		"      tag:   { id: 1, type: i32, default: 3 }\n"
	for _, tc := range []struct {
		name string
		cfg  map[string]any
	}{
		{"cpp", map[string]any{}},
		{"cpp allow_dynamic=false", map[string]any{"allow_dynamic": false}},
		{"c-cpp", map[string]any{"corelib": "c-cpp"}},
		{"c-cpp allow_dynamic=true", map[string]any{"corelib": "c-cpp", "allow_dynamic": true}},
	} {
		h, err := genHeader(t, src, "m.hpp", tc.cfg)
		if err != nil {
			t.Fatalf("%s: generate: %v", tc.name, err)
		}
		if !strings.Contains(h, "        return std::move(*_in);") {
			t.Errorf("%s: decode must move the result out of its local stream:\n%s", tc.name, h)
		}
		if strings.Contains(h, "return *in;") {
			t.Errorf("%s: decode must not copy the result out of its local stream:\n%s", tc.name, h)
		}
		if !strings.Contains(h, "#include <utility>") {
			t.Errorf("%s: std::move needs <utility>:\n%s", tc.name, h)
		}
	}
}

// nestedWrapperRowsSrc is the shape of generator#250: a nested array whose ROW
// is itself a wrapper sequence (string / blob / struct elements), at depth 2 and
// depth 3, alongside a native-row control that must keep its existing lowering.
const nestedWrapperRowsSrc = "version: 1\nmessages:\n  M:\n    payload:\n" +
	"      strrows:    { id: 0, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: string, maxlen: 8 } } }\n" +
	"      blobrows:   { id: 1, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: blob,   maxlen: 8 } } }\n" +
	"      structrows: { id: 2, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: struct, fields: { a: { id: 0, type: u32 } } } } }\n" +
	"      deep:       { id: 3, type: array, maxcount: 2, items: { type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: string, maxlen: 8 } } } }\n" +
	"      urows:      { id: 4, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: u32 } } }\n"

// TestCppNestedWrapperRowsHeap: a row of strings/blobs/structs is a wrapper
// SEQUENCE — neither a span of scalars nor an IStreamMessage — so handing the
// ROW CONTAINER to sofab::MessageSeq<T> makes its sofab::read(is, row) fail the
// corelib's "Unsupported span element type in IStream::read()" static_assert and
// the whole header stops compiling (generator#250). Such a row goes to the
// corelib's sofab::RowSeq, which places the row at its element id and calls a
// generated reader for it; the reader is the SAME emission the first level uses
// (StringSeq / BlobSeq / MessageSeq over the ELEMENT type). A row of native
// scalars is unaffected: MessageSeq reads it directly.
func TestCppNestedWrapperRowsHeap(t *testing.T) {
	h, err := genHeader(t, nestedWrapperRowsSrc, "m.hpp", map[string]any{"namespace": "sofabuffers"})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	for _, want := range []string{
		// string rows: the corelib row collector with the schema count as its cap,
		// and a reader that reads the ROW through the corelib's string collector.
		"struct _R0 {",
		"static constexpr sofab::detail::Wire wire() noexcept { return sofab::detail::Wire::SequenceStart; }",
		"void operator()(sofab::IStreamImpl &_is, std::vector<std::string> &_e0) const noexcept {",
		"{ sofab::StringSeq _r1{_e0, 3, 8, -1, -1}; sofab::read(_is, _r1); }",
		"sofab::RowSeq _r0{strrows, 2, -1, _R0{}}; sofab::read(_is, _r0);",
		// blob rows
		"{ sofab::BlobSeq _r1{_e0, 3, 8, -1, -1}; sofab::read(_is, _r1); }",
		// struct rows: the corelib collector over the ROW's container, one level in
		"{ sofab::MessageSeq<std::vector<M_Structrows>> _r1; _r1.out = &_e0; _r1.cap = 3; sofab::read(_is, _r1); }",
		// depth 3: the reader nests a row collector of its own, one level further
		"struct _R1 {",
		"void operator()(sofab::IStreamImpl &_is, std::vector<std::string> &_e1) const noexcept {",
		"sofab::RowSeq _r1{_e0, 2, -1, _R1{}}; sofab::read(_is, _r1);",
		"{ sofab::StringSeq _r2{_e1, 3, 8, -1, -1}; sofab::read(_is, _r2); }",
		// native rows keep the corelib collector -- and carry BOTH axes of the
		// matrix: `cap` is the OUTER array's `maxcount: 2` (the row id, §5.1) and
		// `rowCap` is the ROW's own `maxcount: 3`. The row used to state nothing at
		// all, so with the outer array bounded the collector had no number for
		// the row and refused every one of them InvalidArgument -- this shape
		// could not decode its own encoder's output (corelib-cpp#124).
		"{ sofab::MessageSeq<std::vector<std::vector<std::uint32_t>>> _r0; _r0.out = &urows; _r0.cap = 2; _r0.rowCap = 3; sofab::read(_is, _r0); }",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("nested wrapper rows missing %q:\n%s", want, h)
		}
	}
	// The bug itself: a row that is ITSELF a wrapper sequence is not something the
	// corelib collector can read — its elements are neither an IStreamMessage nor a
	// span of scalars — so handing the OUTER container to sofab::MessageSeq is the
	// "Unsupported span element type" static_assert. None of these may appear.
	for _, notWant := range []string{
		"sofab::MessageSeq<std::vector<std::vector<std::string>>>",
		"sofab::MessageSeq<std::vector<std::vector<std::vector<std::uint8_t>>>>",
		"sofab::MessageSeq<std::vector<std::vector<std::vector<M_Structrows>>>>",
	} {
		if strings.Contains(h, notWant) {
			t.Errorf("wrapper row must not be read as %q (static_assert in IStream::read):\n%s", notWant, h)
		}
	}
}

// TestCppNativeRowBothAxes walks all four bound combinations of a native nested
// row (array<array<u32>>), because which one you pick decides which of the two
// numbers is emitted -- and the bug was visible in only one of them.
//
// A matrix has two axes. The OUTER array's length is the element id (MESSAGE_SPEC
// §5.1, no count header), bounded by `cap` (schema `maxcount:` -> InvalidMessage) or
// `dynCap` (receiver cap -> LimitExceeded). The ROW is a native array announcing
// a real count header, bounded by `rowCap` / `rowDynCap` on exactly the same
// terms. ARCHITECTURE §9.5 makes the receiver cap govern only what the schema
// left unbounded, so on each axis exactly ONE of the pair is ever spelled.
//
// The row pair did not exist: the row borrowed the OUTER array's `dynCap`
// (corelib-cpp#124). That is why only the outer-bounded rows broke -- with a
// `maxcount:` on the outer array §9.5 states no `dynCap` at all, leaving the row
// with no number, and corelib-cpp refuses a read with no bound rather than
// letting the wire count size the row. With the outer array unbounded the row
// silently borrowed a number that was neither its bound nor its category.
func TestCppNativeRowBothAxes(t *testing.T) {
	const tmpl = "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      m: { id: 0, type: array%s, items: { type: array%s, items: { type: u32 } } }\n"
	for _, tc := range []struct {
		name       string
		outer, row string // the `maxcount:` clause on each axis, or ""
		want       string
	}{
		{
			// The corpus's own nested_rows.yaml `numrows`, and the shape that
			// could not round-trip: schema on both axes, no receiver cap on either.
			name: "both bounded", outer: ", maxcount: 2", row: ", maxcount: 3",
			want: "_r0.cap = 2; _r0.rowCap = 3;",
		},
		{
			// Outer bounded, row not: the row is the only axis a cap governs.
			name: "row unbounded", outer: ", maxcount: 2", row: "",
			want: "_r0.cap = 2; _r0.rowDynCap = SOFAB_MAX_DYN_ARRAY_COUNT;",
		},
		{
			// Outer unbounded, row bounded: the row's `maxcount:` is a §7.1 statement
			// and must NOT be replaced by the index cap the outer axis carries.
			name: "outer unbounded", outer: "", row: ", maxcount: 3",
			want: "_r0.cap = -1; _r0.dynCap = SOFAB_MAX_DYN_ARRAY_COUNT; _r0.rowCap = 3;",
		},
		{
			name: "both unbounded", outer: "", row: "",
			want: "_r0.cap = -1; _r0.dynCap = SOFAB_MAX_DYN_ARRAY_COUNT; _r0.rowDynCap = SOFAB_MAX_DYN_ARRAY_COUNT;",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := genHeader(t, fmt.Sprintf(tmpl, tc.outer, tc.row), "m.hpp", map[string]any{})
			if err != nil {
				t.Fatalf("generate: %v", err)
			}
			if !strings.Contains(h, tc.want) {
				t.Errorf("native row bounds missing %q:\n%s", tc.want, h)
			}
			// Exactly one number per axis: a receiver cap beside a schema bound
			// would be the §6.2.1 violation ("MUST NOT be applied to a field the
			// schema already bounds"), and the wrong category with it.
			if tc.outer != "" && strings.Contains(h, "_r0.dynCap") {
				t.Errorf("schema-bounded outer axis must state no receiver cap:\n%s", h)
			}
			if tc.row != "" && strings.Contains(h, "_r0.rowDynCap") {
				t.Errorf("schema-bounded row axis must state no receiver cap:\n%s", h)
			}
		})
	}
}

// TestCppNestedWrapperRowsFixed: the same shape on the footprint leg
// (corelib: c-cpp). The collector is sofab::FixedRowSeq, kept in the message — the
// C decoder dereferences it after the callback returns — and a row's own collector
// in the reader (its sofab::RowState base). It is read through readSequence (which
// clears the destination for §7.4); it takes its §5.1 over-index bound from the
// inline container's capacity, which also stops InlineVector's saturating
// emplace_back() from spinning on an over-index id (issue #126). The reader takes
// the announced element count as its third parameter, unnamed where the row read
// does not need it.
func TestCppNestedWrapperRowsFixed(t *testing.T) {
	h, err := fixedHeader(t, nestedWrapperRowsSrc, "m.hpp", nil)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	for _, want := range []string{
		"struct _R0 : sofab::RowState<sofab::FixedStringSeq<sofab::InlineVector<sofab::FixedString<8>, 3>>> {",
		"static constexpr sofab::Wire wire() noexcept { return sofab::Wire::SequenceStart; }",
		"void operator()(sofab::IStreamImpl &_is, sofab::InlineVector<sofab::FixedString<8>, 3> &_e0, std::size_t) noexcept {",
		"_is.readSequence(state.use<sofab::FixedStringSeq<sofab::InlineVector<sofab::FixedString<8>, 3>>>(), _e0);",
		"_is.readSequence(_seq.use<sofab::FixedRowSeq<sofab::InlineVector<sofab::InlineVector<sofab::FixedString<8>, 3>, 2>, _R0>>(), strrows);",
		"state.use<sofab::FixedBlobSeq<sofab::InlineVector<sofab::FixedBytes<8>, 3>>>()",
		"state.use<sofab::FixedMessageSeq<sofab::InlineVector<M_Structrows, 3>>>()",
		"struct _R1 : sofab::RowState<sofab::FixedStringSeq<sofab::InlineVector<sofab::FixedString<8>, 3>>> {",
		"_is.readSequence(state.use<sofab::FixedRowSeq<sofab::InlineVector<sofab::InlineVector<sofab::FixedString<8>, 3>, 2>, _R1>>(), _e0);",
		"_is.readSequence(state.use<sofab::FixedStringSeq<sofab::InlineVector<sofab::FixedString<8>, 3>>>(), _e1);",
		// the message sizes its room by the readers' stand-ins, one per level
		"sofab::FixedRowSeq<sofab::InlineVector<sofab::InlineVector<sofab::FixedString<8>, 3>, 2>, sofab::RowState<sofab::FixedStringSeq<sofab::InlineVector<sofab::FixedString<8>, 3>>>>",
		// native rows keep the corelib collector
		"_seq.use<sofab::FixedMessageSeq<sofab::InlineVector<sofab::InlineVector<std::uint32_t, 3>, 2>>>()",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("fixed nested wrapper rows missing %q:\n%s", want, h)
		}
	}
	for _, notWant := range []string{
		"sofab::FixedMessageSeq<sofab::InlineVector<sofab::InlineVector<sofab::FixedString<8>, 3>, 2>>",
		"sofab::FixedMessageSeq<sofab::InlineVector<sofab::InlineVector<sofab::FixedBytes<8>, 3>, 2>>",
		"sofab::FixedMessageSeq<sofab::InlineVector<sofab::InlineVector<M_Structrows, 3>, 2>>",
	} {
		if strings.Contains(h, notWant) {
			t.Errorf("wrapper row must not be read as %q (static_assert in IStream::read):\n%s", notWant, h)
		}
	}
	// The heap storage mode of the same leg: the bound is no longer a container
	// capacity, so it rides in as sofab::RowSeq's Count argument, and the row vector is
	// reserved so placing a later row never moves a still-bound earlier one.
	d, err := fixedHeader(t, nestedWrapperRowsSrc, "m.hpp", map[string]any{"allow_dynamic": true})
	if err != nil {
		t.Fatalf("generate dynamic: %v", err)
	}
	for _, want := range []string{
		"strrows.reserve(2);\n                _is.readSequence(_seq.use<sofab::RowSeq<std::vector<std::vector<std::string>>, _R0, 2>>(), strrows);",
		"auto &_r1 = state.use<sofab::StringSeq>(); _r1.cap = 3; _r1.elemMax = 8;",
	} {
		if !strings.Contains(d, want) {
			t.Errorf("c-cpp allow_dynamic nested wrapper rows missing %q:\n%s", want, d)
		}
	}
}

// wrapperSeqSrc: a `maxcount: N` struct array next to a dynamic one and a
// `maxcount: N` string array, so one header shows every narrowing decision.
const wrapperSeqSrc = "version: 1\nmessages:\n  vec:\n    payload:\n" +
	"      fixed:   { id: 0, type: array, maxcount: 5, items: { type: struct, fields: { k: { id: 0, type: u32 } } } }\n" +
	"      dynamic: { id: 1, type: array, items: { type: struct, fields: { k: { id: 0, type: u32 } } } }\n" +
	"      fstrs:   { id: 2, type: array, maxcount: 3, items: { type: string, maxlen: 8 } }\n"

// TestCppWrapperElementsArePlacedByID: a wrapper array's element id IS the array
// index (MESSAGE_SPEC §5.1), so an element is PLACED at dest[id] after
// gap-filling -- never appended. Appending shortens the array by the size of any
// interior id gap and decodes a REOPENED id as a second element instead of
// merging into the first (§7.4).
//
// Both corelibs own that placer now (corelib-cpp#117, corelib-c-cpp#139), so
// what is asserted here is the ROUTING: the object path names the corelib
// collector, with the destination container as its template argument and the
// schema count as its bound -- and nothing re-implements the placement in the
// generated header. The rule itself is pinned by the corelibs' own suites, which
// is where an appending regression now fails.
func TestCppWrapperElementsArePlacedByID(t *testing.T) {
	for _, tc := range []struct {
		corelib string
		cfg     map[string]any
		want    []string
	}{
		// The heap profile: one growable collector, the count carried in `cap`.
		{"cpp", map[string]any{}, []string{
			"sofab::MessageSeq<std::vector<Vec_Fixed>> _r0; _r0.out = &fixed; _r0.cap = 5;",
			"sofab::MessageSeq<std::vector<Vec_Dynamic>> _r0; _r0.out = &dynamic; _r0.cap = -1;",
		}},
		// The footprint profile's default storage: the inline container's capacity
		// IS the schema count, so the Fixed twin reads its bound off the type and
		// takes no cap at all -- exactly as sofab::FixedStringSeq does above it.
		{"c-cpp", map[string]any{"corelib": "c-cpp"}, []string{
			"_is.readSequence(_seq.use<sofab::FixedMessageSeq<sofab::InlineVector<Vec_Fixed, 5>>>(), fixed);",
			"_is.readSequence(_seq.use<sofab::FixedMessageSeq<sofab::InlineVector<Vec_Dynamic, 2>>>(), dynamic);",
		}},
		// The footprint profile with a heap: back to the growable collector, plus
		// the reserve that keeps a still-bound element from moving under the
		// deferred decoder.
		{"c-cpp-dyn", map[string]any{"corelib": "c-cpp", "allow_dynamic": true}, []string{
			"auto &_r0 = _seq.use<sofab::MessageSeq<std::vector<Vec_Fixed>>>(); _r0.cap = 5; fixed.reserve(5); _is.readSequence(_r0, fixed);",
		}},
	} {
		t.Run(tc.corelib, func(t *testing.T) {
			src := wrapperSeqSrc
			if strings.HasPrefix(tc.corelib, "c-cpp") {
				// The embedded profile requires a maxcount on every array.
				src = strings.Replace(src, "type: array, items: { type: struct, fields:", "type: array, maxcount: 2, items: { type: struct, fields:", 1)
			}
			h, err := genHeader(t, src, "vec.hpp", tc.cfg)
			if err != nil {
				t.Fatalf("generate: %v", err)
			}
			for _, want := range tc.want {
				if !strings.Contains(h, want) {
					t.Errorf("[%s] vec.hpp missing %q:\n%s", tc.corelib, want, h)
				}
			}
			// No generated placer survives: neither the collector template nor its
			// include guard nor any instantiation of it.
			for _, notWant := range []string{"sofabgen::WrapperSeq", "SOFABGEN_WRAPPER_SEQ_HELPERS"} {
				if strings.Contains(h, notWant) {
					t.Errorf("[%s] %q is the corelib's now and must not be emitted:\n%s", tc.corelib, notWant, h)
				}
			}
			// `maxcount: N` is a CAPACITY: it bounds the element id and nothing else.
			// The refill to N that used to follow every wrapper read turned ["a"]
			// into ["a", "", ""] on a maxcount: 3 field -- a different value, since
			// the length is highest present id + 1 (§3/§5.1).
			if strings.Contains(h, "fillTo") {
				t.Errorf("[%s] a decoded wrapper array must never be refilled to its count:\n%s", tc.corelib, h)
			}
		})
	}
}

// TestCppWrapperArrayInteriorIsSparseLastElementKept: one rule for both element
// kinds, positional in the VALUE (MESSAGE_SPEC §2 as tightened by
// documentation#29). An element before the last one that equals its element
// default is omitted and leaves an id GAP -- a string leaf simply not written, a
// struct element not framed either -- while the LAST element is always written,
// as its value or as an empty frame.
//
// The superseded reading trimmed the trailing default run of a `maxcount: N` array
// and framed every interior sequence element unconditionally. Both are gone, and
// a declared count changes nothing: the counted and count-less arrays below emit
// the identical loop.
func TestCppWrapperArrayInteriorIsSparseLastElementKept(t *testing.T) {
	h, err := genHeader(t, wrapperSeqSrc, "vec.hpp", map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	// A struct element: the CLOSER is what carries the rule. writeLazy drops a
	// contentless interior frame; write keeps it at the last index.
	for _, want := range []string{
		"const std::size_t _n0 = fixed.size(); for (std::size_t _i0 = 0; _i0 < _n0; ++_i0) { if (_i0 + 1 == _n0) { (void)_os.write(static_cast<sofab::id>(_i0), fixed[_i0]); } else { (void)_os.writeLazy(static_cast<sofab::id>(_i0), fixed[_i0]); } }",
		"const std::size_t _n0 = dynamic.size(); for (std::size_t _i0 = 0; _i0 < _n0; ++_i0) { if (_i0 + 1 == _n0) { (void)_os.write(static_cast<sofab::id>(_i0), dynamic[_i0]); } else { (void)_os.writeLazy(static_cast<sofab::id>(_i0), dynamic[_i0]); } }",
		// A string element: the same rule on the write itself, since the leaf has
		// no frame. The counted array gets the same guard as a count-less one.
		"const std::size_t _n0 = fstrs.size(); for (std::size_t _i0 = 0; _i0 < _n0; ++_i0) { const auto &_e0 = fstrs[_i0]; if (_e0.size() > 8) { return _os.rejectArgument(); } if (!_e0.empty() || _i0 + 1 == _n0) {",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("element rule missing %q:\n%s", want, h)
		}
	}
	// The FIELD wrapper still closes with the dropping end: an EMPTY array is
	// omitted and absence reconstructs it (§2).
	if !strings.Contains(h, "(void)_os.sequenceBeginLazy(0);") || !strings.Contains(h, "(void)_os.sequenceEnd();") {
		t.Errorf("the field wrapper must stay lazily opened and dropped by its closer:\n%s", h)
	}
	// _isDefault is the exact negation of what serialize writes. The writer emits
	// a child for every element it holds, so "no child written" is exactly "the
	// array is empty" -- with or without a count. Narrowing on one side only is
	// the drift that omits a field which is on the wire.
	for _, want := range []string{
		"if (!(fixed.size() == 0)) { return false; }",
		"if (!(dynamic.size() == 0)) { return false; }",
		"if (!(fstrs.size() == 0)) { return false; }",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("_isDefault must be computed from the same expression as serialize, missing %q:\n%s", want, h)
		}
	}
	// The superseded narrowing helpers must not be emitted at all.
	for _, bad := range []string{"trimObjs", "trimEmpty", "trimTail", "fillTo"} {
		if strings.Contains(h, bad) {
			t.Errorf("the superseded helper %q must be gone:\n%s", bad, h)
		}
	}
}

// TestCppCountIsACapacityNotALength pins the length a `maxcount: N` array has at
// rest, in all three storage kinds.
//
// documentation#29 settles it on the schema's side: `maxcount` is a CAPACITY. It
// never reaches the wire, it bounds the array, it lets fixed-storage targets
// pre-size -- and it never adds an element. A fresh count: N wrapper array is
// therefore EMPTY, not N element defaults, in every storage kind that can say so:
// the heap profile's std::vector, the c-cpp allow_dynamic std::vector, and the
// c-cpp inline sofab::InlineVector, whose logical length is separate from its N
// inline slots.
//
// The native arrays say so too, in the same containers: the bare std::array<T,N>
// they used to keep has no logical length, so its value could only ever be N
// elements -- one storage kind disagreeing with the other three about the value of
// one and the same schema. It is gone from every array member.
func TestCppCountIsACapacityNotALength(t *testing.T) {
	src := "version: 1\nmessages:\n  m:\n    payload:\n" +
		"      strs:  { id: 0, type: array, maxcount: 3, items: { type: string, maxlen: 8 } }\n" +
		"      blobs: { id: 1, type: array, maxcount: 2, items: { type: blob, maxlen: 4 } }\n" +
		"      pts:   { id: 2, type: array, maxcount: 2, items: { type: struct, fields: { x: { id: 0, type: i32 } } } }\n" +
		"      nums:  { id: 3, type: array, maxcount: 3, items: { type: u32 } }\n"
	for _, tc := range []struct {
		name string
		cfg  map[string]any
		want []string
	}{
		{"heap", map[string]any{}, []string{
			"std::vector<std::string> strs = {};",
			"std::vector<std::vector<std::uint8_t>> blobs = {};",
			"std::vector<std::uint32_t> nums = {};",
		}},
		{"c-cpp-inline", map[string]any{"corelib": "c-cpp"}, []string{
			"sofab::InlineVector<sofab::FixedString<8>, 3> strs = {};",
			"sofab::InlineVector<sofab::FixedBytes<4>, 2> blobs = {};",
			"sofab::InlineVector<std::uint32_t, 3> nums = {};",
		}},
		{"c-cpp-dynamic", map[string]any{"corelib": "c-cpp", "allow_dynamic": true}, []string{
			"std::vector<std::string> strs = {};",
			"std::vector<std::vector<std::uint8_t>> blobs = {};",
			"std::vector<std::uint32_t> nums = {};",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := genHeader(t, src, "m.hpp", tc.cfg)
			if err != nil {
				t.Fatalf("generate: %v", err)
			}
			// A struct element's member type is a generated row name, so only its
			// initializer is pinned; reset() must agree with the declaration --
			// except where reset() IS the declaration, i.e. the c-cpp static
			// profile, which reconstructs instead of clearing (generator#744).
			want := append(tc.want, " pts = {};")
			if !strings.Contains(h, "::new (static_cast<void *>(this))") {
				want = append(want, "        strs.clear();")
			}
			for _, w := range want {
				if !strings.Contains(h, w) {
					t.Errorf("[%s] missing %q:\n%s", tc.name, w, h)
				}
			}
			// The construction default is what an ABSENT field reconstructs to, so
			// materializing N elements here would make absence mean the length-N
			// all-default array rather than the empty one.
			for _, bad := range []string{"strs = {{}, {}, {}};", "blobs = {{}, {}};", "pts = {{}, {}};"} {
				if strings.Contains(h, bad) {
					t.Errorf("[%s] a count:N wrapper array must be constructed EMPTY, found %q:\n%s", tc.name, bad, h)
				}
			}
			// §2 is untouched: an empty array is omitted whole -- and since every
			// element the value holds is written, empty is exactly "no child".
			if !strings.Contains(h, "if (!(strs.size() == 0)) { return false; }") {
				t.Errorf("[%s] the omission predicate must be the array's emptiness:\n%s", tc.name, h)
			}
		})
	}

	// A count-less array behaves identically -- which is the point: one rule.
	dyn, err := genHeader(t, "version: 1\nmessages:\n  m:\n    payload:\n"+
		"      strs: { id: 0, type: array, items: { type: string } }\n", "m.hpp", map[string]any{})
	if err != nil {
		t.Fatalf("generate dynamic: %v", err)
	}
	if !strings.Contains(dyn, "std::vector<std::string> strs = {};") {
		t.Errorf("a count-less wrapper array must stay empty:\n%s", dyn)
	}
}

// The last element of a wrapper array is always written, whatever its value, and
// a declared `maxcount: N` makes no difference (MESSAGE_SPEC §2, documentation#29).
// Such an array recovers its length as highest-present-id + 1 (§5.1), so the
// element at the highest index is the only one whose PRESENCE carries the
// length: dropping a trailing default leaf encodes ["a", ""] exactly like ["a"]
// and decodes one element short, and ["", ""] as nothing at all. The counted
// array used to be exempt -- it elided its whole trailing run and the decoder
// refilled to N -- which `maxcount` being a capacity makes non-conformant.
//
// Only the heap profile (corelib: cpp) can carry a count-less field at all: the
// embedded profile requires a `maxcount` on every array in BOTH storage modes --
// asserted at the end -- which is exactly why the counted array has to obey the
// same rule for the two profiles to agree on the bytes.
func TestCppWrapperArrayAlwaysWritesLastElement(t *testing.T) {
	src := "version: 1\nmessages:\n  vec:\n    payload:\n" +
		"      dynstr:   { id: 0, type: array, items: { type: string, maxlen: 8 } }\n" +
		"      dynblob:  { id: 1, type: array, items: { type: blob, maxlen: 8 } }\n" +
		"      fixedstr: { id: 2, type: array, maxcount: 3, items: { type: string, maxlen: 8 } }\n"
	h, err := genHeader(t, src, "vec.hpp", map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	for _, want := range []string{
		// Dynamic: the element loop runs over the whole container, and the last
		// index escapes the omit test.
		// (The element's maxlen is refused at encode first: a std::string element
		// can hold more than its bound.)
		"const std::size_t _n0 = dynstr.size(); for (std::size_t _i0 = 0; _i0 < _n0; ++_i0) { const auto &_e0 = dynstr[_i0]; if (_e0.size() > 8) { return _os.rejectArgument(); } if (!_e0.empty() || _i0 + 1 == _n0) {",
		"const std::size_t _n0 = dynblob.size(); for (std::size_t _i0 = 0; _i0 < _n0; ++_i0) { const auto &_e0 = dynblob[_i0]; if (_e0.size() > 8) { return _os.rejectArgument(); } if (!_e0.empty() || _i0 + 1 == _n0) {",
		// Counted: the SAME loop and the same guard -- no carve-out left.
		"const std::size_t _n0 = fixedstr.size(); for (std::size_t _i0 = 0; _i0 < _n0; ++_i0) { const auto &_e0 = fixedstr[_i0]; if (_e0.size() > 8) { return _os.rejectArgument(); } if (!_e0.empty() || _i0 + 1 == _n0) {",
		// The all-default predicate has to follow the writer: a dynamic [""] now
		// puts an element on the wire, so the field is NOT default and must not be
		// omitted. Narrowing it here would drop a field the serialize loop writes.
		"if (!(dynstr.size() == 0)) { return false; }",
		"if (!(dynblob.size() == 0)) { return false; }",
		// The counted one is measured the same way.
		"if (!(fixedstr.size() == 0)) { return false; }",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("vec.hpp missing %q:\n%s", want, h)
		}
	}
	if strings.Contains(h, "trimEmpty") {
		t.Errorf("no leaf array may be narrowed any more:\n%s", h)
	}

	for _, cfg := range []map[string]any{
		{"corelib": "c-cpp"},
		{"corelib": "c-cpp", "allow_dynamic": true},
	} {
		if _, err := genHeader(t, src, "vec.hpp", cfg); err == nil {
			t.Errorf("cfg %v: the embedded profile must reject a count-less array", cfg)
		}
	}
}

// TestCppClibEnumBoolArrayNeverCastsTheContainer is the regression guard for the
// memory corruption the c-cpp enum/boolean array decode used to emit.
//
// It was:
//
//	std::vector<Color> cols;                                   // three pointers
//	sofab::read(is, reinterpret_cast<std::array<std::int8_t, 3> &>(cols));
//
// The cast reinterprets the vector's OWN begin/end/capacity words as its first N
// elements, so a received message's bytes overwrite the begin pointer and the
// destructor then frees a pointer partly assembled from the wire. It is reachable
// from any message that fills an enum or boolean array on
// `corelib: c-cpp` + `allow_dynamic: true`.
//
// The two element kinds are fixed differently, and the fix is the same on BOTH
// C++ legs, because neither may read into a temporary of the wire element type:
// corelib-c-cpp is DEFERRED (it records the destination's address and fills it
// after the field callback returns, so the temporary would dangle), and
// corelib-cpp RESUMES a field split across feed chunks into the destination it
// was handed, delivering it once per chunk that carries part of it -- so a fresh
// temporary per delivery keeps only the last chunk's elements and silently drops
// the rest:
//
//   - boolean: the member's element type is std::uint8_t -- std::vector<bool>
//     could never have been a destination: it is the bit-packed specialisation
//     and has no data(). readArray binds it through sofabgen::RawArray viewed
//     as bool on both legs, so the corelib reads each element under
//     CORELIB_PLAN §4.4 (generator#581).
//   - enum: the member keeps its scoped enum element (the generated API and JSON
//     stay value-typed) and readArray binds it through sofabgen::RawArray, which
//     reinterprets the ELEMENTS -- the same narrow cast the scalar enum arm makes
//     -- and forwards resize()/size() so readArray still owns the tag check, the
//     schema-bound check and the reset, in that order.
func TestCppEnumBoolArrayNeverCastsTheContainer(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      cols: { id: 0, type: array, maxcount: 3, items: { type: enum, enum: { RED: 0, GREEN: 1 } } }\n" +
		"      flags: { id: 1, type: array, maxcount: 4, items: { type: boolean } }\n"

	for _, tc := range []struct {
		name string
		cfg  map[string]any
		want []string
	}{
		{
			name: "allow_dynamic",
			cfg:  map[string]any{"corelib": "c-cpp", "allow_dynamic": true},
			want: []string{
				"std::vector<std::uint8_t> flags = {};",
				"{ sofabgen::RawArray<std::vector<std::uint8_t>, bool> _t0{&flags}; _is.readArray(_t0, _count, 4); }",
				"{ sofabgen::RawArray<std::vector<M_Cols>, std::int8_t> _t0{&cols}; _is.readArray(_t0, _count, 3); }",
			},
		},
		{
			name: "inline",
			cfg:  map[string]any{"corelib": "c-cpp"},
			want: []string{
				"sofab::InlineVector<std::uint8_t, 4> flags = {};",
				"{ sofabgen::RawArray<sofab::InlineVector<std::uint8_t, 4>, bool> _t0{&flags}; _is.readArray(_t0, _count, 4); }",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := genHeader(t, src, "m.hpp", tc.cfg)
			if err != nil {
				t.Fatalf("generate: %v", err)
			}
			// The whole point: no decode destination is ever reached through a cast
			// of its CONTAINER.
			if strings.Contains(h, "reinterpret_cast<std::array<") {
				t.Errorf("an array member must never be decoded through a container cast:\n%s", h)
			}
			for _, want := range tc.want {
				if !strings.Contains(h, want) {
					t.Errorf("missing %q:\n%s", want, h)
				}
			}
			// The u8 read of the boolean member is exactly the §4.4 defect.
			if strings.Contains(h, "_is.readArray(flags,") {
				t.Errorf("a boolean array must not be read as a u8 array on c-cpp:\n%s", h)
			}
			// RawArray reinterprets the elements, never the container, and it never
			// takes ownership of the ordering readArray documents.
			if strings.Contains(h, "RawArray") && !strings.Contains(h, "reinterpret_cast<Wire *>(out->data())") {
				t.Errorf("RawArray must view the member's ELEMENTS:\n%s", h)
			}
		})
	}

	// The corelib-cpp leg takes the same two shapes: no temporary of the wire
	// element type on either side of the family.
	pure, err := genHeader(t, src, "m.hpp", map[string]any{"allow_dynamic": true})
	if err != nil {
		t.Fatalf("generate cpp: %v", err)
	}
	for _, want := range []string{
		"std::vector<std::uint8_t> flags = {};",
		// The bool view on this leg too (corelib-cpp#143), and no element bound:
		// a boolean has none (§4.4).
		"{ sofabgen::RawArray<std::vector<std::uint8_t>, bool> _t0{&flags}; sofab::readArray(_is, _t0, 4); }",
		// The implied width rides along on this leg: an `enum` is bound by the
		// smallest SIGNED type holding every declared constant (MESSAGE_SPEC §1),
		// which for {RED: 0, GREEN: 1} is an i8 — NOT the 0..1 hull of the
		// constants, since 5 is a valid wire value for this field (generator#516).
		"{ sofabgen::RawArray<std::vector<M_Cols>, std::int8_t> _t0{&cols}; sofab::readArray(_is, _t0, 3, sofab::ElemBound{-128, 127}); }",
	} {
		if !strings.Contains(pure, want) {
			t.Errorf("the corelib-cpp leg is missing %q:\n%s", want, pure)
		}
	}
	// The decode-through-a-temporary shape is what a resumed field loses; it must
	// be gone. (The ENCODE side keeps a temp -- it is a local conversion buffer
	// with no wire state in it, and nothing resumes across it.)
	if strings.Contains(pure, "if (sofab::readArray(_is, _t0") {
		t.Errorf("an enum array must not decode through a temporary:\n%s", pure)
	}
}

// TestCppBoolRowReadsThroughTheBoolView pins generator#581 one level down: an
// array<array<boolean>> row must reach the corelib as bool elements, or the row
// is read as a u8 array (2 kept; 256 INVALID on c-cpp, a silent false on
// corelib-cpp). MessageSeq would hand the std::uint8_t row to is.read(), so a
// boolean row takes sofab::RowSeq / FixedRowSeq, whose generated reader is the
// flat boolean arm -- the enum row's path -- on both legs.
func TestCppBoolRowReadsThroughTheBoolView(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      rows: { id: 0, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: boolean } } }\n"
	for _, dyn := range []bool{false, true} {
		h, err := genHeader(t, src, "m.hpp", map[string]any{"corelib": "c-cpp", "allow_dynamic": dyn})
		if err != nil {
			t.Fatalf("generate (allow_dynamic=%v): %v", dyn, err)
		}
		for _, want := range []string{
			"&_e0, std::size_t _count) const noexcept {",
			", bool> _t1{&_e0}; _is.readArray(_t1, _count, 3); }",
			"#define SOFABGEN_RAW_ARRAY_HELPER",
		} {
			if !strings.Contains(h, want) {
				t.Errorf("allow_dynamic=%v: missing %q:\n%s", dyn, want, h)
			}
		}
		if strings.Contains(h, "MessageSeq<") {
			t.Errorf("allow_dynamic=%v: a boolean row must not use the corelib row collector:\n%s", dyn, h)
		}
	}
	for _, dyn := range []bool{false, true} {
		pure, err := genHeader(t, src, "m.hpp", map[string]any{"allow_dynamic": dyn})
		if err != nil {
			t.Fatalf("generate cpp (allow_dynamic=%v): %v", dyn, err)
		}
		if !strings.Contains(pure, ", bool> _t1{&_e0}; sofab::readArray(_is, _t1, 3); }") {
			t.Errorf("corelib-cpp allow_dynamic=%v: the row must read through the bool view:\n%s", dyn, pure)
		}
		if strings.Contains(pure, "MessageSeq<") {
			t.Errorf("corelib-cpp allow_dynamic=%v: a boolean row must not use the corelib row collector:\n%s", dyn, pure)
		}
	}
}

// TestCppNativeCountArrayCarriesALength pins the container decision for a
// `maxcount: N` array of NATIVE scalars across all three profiles.
//
// Since `maxcount` became a CAPACITY and the wire count became the array's LENGTH
// (MESSAGE_SPEC §3, documentation#29), an array member that cannot be shorter
// than N cannot represent what the wire can say. std::array<T, N> is exactly
// such a member, and it was what two of the three profiles used -- so the same
// schema had two wire images and, worse, two DECODE results: `7b 02 01 02`
// (wire count 2) came back as [1, 2] on one leg and [1, 2, 0, 0] on the other.
// That is the byte-identity promise in docs/generator/cpp.md and in
// checkBounded -- "the storage switch never changes the wire" -- broken.
//
// So every native array member is length-carrying now: std::vector<T> on the
// heap profiles, sofab::InlineVector<T, N> (inline slots + len_) on the
// heap-free c-cpp storage mode. std::array is gone from array members entirely.
func TestCppNativeCountArrayCarriesALength(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      nums: { id: 0, type: array, maxcount: 4, items: { type: u32 } }\n" +
		"      part: { id: 1, type: array, maxcount: 4, items: { type: i32 }, default: [10, 20] }\n" +
		"      rows: { id: 2, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: u32 } } }\n"

	for _, tc := range []struct {
		name string
		cfg  map[string]any
		want []string
	}{
		{
			// maxspeed: the decision that changed here. A bounded native array was
			// std::array<T, N> on this profile too.
			name: "cpp-maxspeed",
			cfg:  map[string]any{},
			want: []string{
				"std::vector<std::uint32_t> nums = {};",
				"std::vector<std::int32_t> part = {10, 20};",
				"std::vector<std::vector<std::uint32_t>> rows = {};",
				"sofab::readArray(_is, nums, 4, sofab::ElemBound::of<std::uint32_t>());",
			},
		},
		{
			// heap-free: inline storage, but with a logical length.
			name: "c-cpp-inline",
			cfg:  map[string]any{"corelib": "c-cpp"},
			want: []string{
				"sofab::InlineVector<std::uint32_t, 4> nums = {};",
				"sofab::InlineVector<std::int32_t, 4> part = {10, 20};",
				"sofab::InlineVector<sofab::InlineVector<std::uint32_t, 3>, 2> rows = {};",
				"_is.readArray(nums, _count, 4);",
			},
		},
		{
			// unchanged by this commit -- pinned so the three legs cannot drift.
			name: "c-cpp-dynamic",
			cfg:  map[string]any{"corelib": "c-cpp", "allow_dynamic": true},
			want: []string{
				"std::vector<std::uint32_t> nums = {};",
				"std::vector<std::int32_t> part = {10, 20};",
				"std::vector<std::vector<std::uint32_t>> rows = {};",
				"_is.readArray(nums, _count, 4);",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := genHeader(t, src, "m.hpp", tc.cfg)
			if err != nil {
				t.Fatalf("generate: %v", err)
			}
			for _, want := range tc.want {
				if !strings.Contains(h, want) {
					t.Errorf("missing %q:\n%s", want, h)
				}
			}
			// The whole point: no array member is a fixed-extent container any more.
			// A std::array<T,N> member is precisely the thing that cannot express a
			// value shorter than N.
			if strings.Contains(h, "std::array<std::uint32_t, 4>") ||
				strings.Contains(h, "std::array<std::int32_t, 4>") ||
				strings.Contains(h, "std::array<std::uint32_t, 3>") {
				t.Errorf("a count:N native array must not be a fixed-extent std::array:\n%s", h)
			}
			// A declared default shorter than N stays shorter than N -- on every
			// profile. Under std::array the initializer was zero-filled out to N, so
			// [10, 20] and [10, 20, 0, 0] named the same construction value.
			if strings.Contains(h, "part = {10, 20, 0, 0}") {
				t.Errorf("a short default must not be padded to the count:\n%s", h)
			}
		})
	}

	// An enum array is written straight from its member, on BOTH profiles: no
	// converted temporary, no allocation on the heap-free one, and nothing that
	// could put the schema `maxcount` on the wire in place of the value's length.
	//
	// Until corelib-cpp#138 / corelib-c-cpp#166 the container had to be converted
	// first, because both corelibs dispatched write() on std::is_integral_v and a
	// scoped enum failed it. They take the container itself now and convert per
	// element as they encode, so the temp is gone (generator#548) -- and this
	// asserts its absence, since a reintroduced one would be invisible on the wire
	// and only show up as an allocation.
	enumSrc := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      cols: { id: 0, type: array, maxcount: 3, items: { type: enum, enum: { A: 0, B: 1 } } }\n"
	for _, corelib := range []string{"c-cpp", "cpp"} {
		cfg := map[string]any{}
		if corelib == "c-cpp" {
			cfg["corelib"] = corelib
		}
		h, err := genHeader(t, enumSrc, "m.hpp", cfg)
		if err != nil {
			t.Fatalf("generate enum (%s): %v", corelib, err)
		}
		if !strings.Contains(h, "(void)_os.write(0, cols);") {
			t.Errorf("[%s] an enum array must be written straight from its member:\n%s", corelib, h)
		}
		if strings.Contains(h, "_t0.resize(cols.size())") {
			t.Errorf("[%s] the withdrawn enum encode temporary is back:\n%s", corelib, h)
		}
	}
}

// MESSAGE_SPEC §7.1 + documentation#32 (issue #266, Crucible F-0033 / G-0026):
// the declared integer width is a normative VALIDITY bound.
//
// corelib-cpp's typed read() ends in `value = static_cast<T>(raw)` — the mask
// §7.1 forbids, applied where generated code cannot see the raw value. So a
// narrow destination reads through a 64-bit temporary and range-checks before the
// store. §7.3 is unaffected: read() picks its expected wire type from signedness
// alone, so u8 and u64 frame identically and a contradicting tag still returns
// false and stores nothing.
func TestCppDeclaredWidthIsAValidityBound(t *testing.T) {
	const src = `
version: 1
messages:
  W:
    payload:
      a_u8:   { id: 0, type: u8 }
      c_u32:  { id: 2, type: u32 }
      d_u64:  { id: 3, type: u64 }
      e_i8:   { id: 4, type: i8 }
      g_i32:  { id: 6, type: i32 }
      h_i64:  { id: 7, type: i64 }
`
	got := headerFromYAML(t, src, "w.hpp")
	for _, want := range []string{
		"{ std::uint64_t _v; if (_is.read(_v)) { if (_v > 255) { _is.invalidate(); return; } a_u8 = static_cast<std::uint8_t>(_v); } }",
		"{ std::uint64_t _v; if (_is.read(_v)) { if (_v > 4294967295) { _is.invalidate(); return; } c_u32 = static_cast<std::uint32_t>(_v); } }",
		"{ std::int64_t _v; if (_is.read(_v)) { if (_v < -128 || _v > 127) { _is.invalidate(); return; } e_i8 = static_cast<std::int8_t>(_v); } }",
		"{ std::int64_t _v; if (_is.read(_v)) { if (_v < -2147483648 || _v > 2147483647) { _is.invalidate(); return; } g_i32 = static_cast<std::int32_t>(_v); } }",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("w.hpp missing width guard %q:\n%s", want, got)
		}
	}
	// 64-bit destinations keep the direct typed read: nothing to bound.
	for _, want := range []string{"sofab::read(_is, d_u64);", "sofab::read(_is, h_i64);"} {
		if !strings.Contains(got, want) {
			t.Errorf("w.hpp: a 64-bit destination must keep its direct read (%q):\n%s", want, got)
		}
	}
}

// The c-cpp (footprint) profile was ALREADY conformant — its deferred descriptor
// carries the declared width to the corelib, which rejects there — so it must not
// grow a second, generator-side guard.
func TestCppCCppKeepsItsOwnWidthReject(t *testing.T) {
	const src = `
version: 1
messages:
  W:
    payload:
      a_u8:  { id: 0, type: u8 }
      c_u32: { id: 2, type: u32 }
`
	got, err := fixedHeader(t, src, "w.hpp", map[string]any{"corelib": "c-cpp", "allow_dynamic": true})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	for _, gone := range []string{"std::uint64_t _v;", "_is.invalidate(); return; } a_u8"} {
		if strings.Contains(got, gone) {
			t.Errorf("c-cpp must not gain a generator-side width guard (%q):\n%s", gone, got)
		}
	}
}

// generator#279 (Crucible F-0052): MESSAGE_SPEC §1/§7.1 makes the declared
// element width a validity bound, and corelib-cpp enforces it inside readArray —
// but only once the fourth argument is ARMED. Left at its default the unbounded
// decode ran and an over-width element was masked to the width and kept: 5208
// into a `u8` array came back as 88.
//
// The scalar position was already correct (generated code checks that one inline,
// generator#266). This is the array half, which lives in the corelib because
// readArray converts the elements itself.
func TestCppReadArrayArmsTheElementWidthBound(t *testing.T) {
	const src = `
version: 1
messages:
  W:
    payload:
      u8s:  { id: 0, type: array, maxcount: 5, items: { type: u8 } }
      i8s:  { id: 1, type: array, maxcount: 5, items: { type: i8 } }
      u64s: { id: 2, type: array, maxcount: 5, items: { type: u64 } }
      f32s: { id: 3, type: array, maxcount: 5, items: { type: fp32 } }
`
	got := headerFromYAML(t, src, "w.hpp")
	for _, want := range []string{
		// A narrow element carries its bound...
		"sofab::readArray(_is, u8s, 5, sofab::ElemBound::of<std::uint8_t>());",
		"sofab::readArray(_is, i8s, 5, sofab::ElemBound::of<std::int8_t>());",
		// ...and so does a 64-bit one: ElemBound::of comes back UNARMED there, so
		// the corelib's own helper decides, not an emission-time special case.
		"sofab::readArray(_is, u64s, 5, sofab::ElemBound::of<std::uint64_t>());",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("w.hpp missing armed element bound %q:\n%s", want, got)
		}
	}
	// A FLOAT element must NOT get one. This is not an optimization:
	// ElemBound::of<float>() would cast numeric_limits<float>::max() to int64_t in
	// a constexpr function — out of range, so a hard compile error. The corelib
	// ignores the argument for a non-integral element anyway.
	if strings.Contains(got, "ElemBound::of<float>") || strings.Contains(got, "ElemBound::of<double>") {
		t.Errorf("a floating-point element must not be given an ElemBound:\n%s", got)
	}
	if !strings.Contains(got, "sofab::readArray(_is, f32s, 5);") {
		t.Errorf("an fp32 array must keep the unbounded read:\n%s", got)
	}
}

// c-cpp was already conformant — it rejects an over-width element through its own
// descriptor path — and its readArray has a different signature, so it must not
// gain the argument.
func TestCppCCppReadArrayKeepsItsOwnShape(t *testing.T) {
	const src = `
version: 1
messages:
  W:
    payload:
      u8s: { id: 0, type: array, maxcount: 5, items: { type: u8 } }
`
	got, err := fixedHeader(t, src, "w.hpp", map[string]any{"corelib": "c-cpp", "allow_dynamic": true})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if strings.Contains(got, "ElemBound") {
		t.Errorf("c-cpp must not gain the corelib-cpp element bound:\n%s", got)
	}
}

// TestCppStaticStorageOnPureCorelib: allow_dynamic is a storage switch on BOTH
// C++ corelibs, not a c-cpp-only one. On `corelib: cpp` it defaults to true (the
// long-standing behaviour), and false selects the same heap-free containers the
// embedded profile uses -- but per field, and without the embedded profile's
// demand that every field be bounded.
func TestCppStaticStorageOnPureCorelib(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      s: { id: 0, type: string, maxlen: 12 }\n" +
		"      b: { id: 1, type: blob, maxlen: 8 }\n" +
		"      a: { id: 2, type: array, maxcount: 4, items: { type: u32 } }\n" +
		"      t: { id: 3, type: array, maxcount: 2, items: { type: string, maxlen: 5 } }\n" +
		"      fl: { id: 4, type: array, maxcount: 3, items: { type: boolean } }\n"

	// The default on corelib: cpp is unchanged -- dynamic containers.
	def, err := genHeader(t, src, "m.hpp", nil)
	if err != nil {
		t.Fatalf("default: %v", err)
	}
	if strings.Contains(def, "sofab::Fixed") || strings.Contains(def, "sofab::InlineVector") {
		t.Error("corelib: cpp must still default to dynamic storage")
	}

	stat, err := genHeader(t, src, "m.hpp", map[string]any{"allow_dynamic": false})
	if err != nil {
		t.Fatalf("static: %v", err)
	}
	for _, want := range []string{
		"sofab::FixedString<12> s", "sofab::FixedBytes<8> b",
		"sofab::InlineVector<std::uint32_t, 4> a",
		"sofab::InlineVector<sofab::FixedString<5>, 2> t",
		// A boolean array element is the wire's std::uint8_t on every cpp profile:
		// the member itself has to be the decode destination, and std::vector<bool>
		// -- the container the dynamic mode would use -- cannot be one.
		"sofab::InlineVector<std::uint8_t, 3> fl",
	} {
		if !strings.Contains(stat, want) {
			t.Errorf("static storage on corelib: cpp: missing %q", want)
		}
	}
	// The decode side is the pure-corelib one in BOTH storage modes: corelib-cpp's
	// readString/readBlob and its deduced StringSeq/BlobSeq take either
	// destination, so nothing here may reach for the C wrapper's API.
	for _, bad := range []string{"FixedStringSeq", "FixedBlobSeq", "_is.readSequence("} {
		if strings.Contains(stat, bad) {
			t.Errorf("static storage on corelib: cpp must not emit the c-cpp collector API: %q", bad)
		}
	}
	if !strings.Contains(stat, "sofab::StringSeq _r0{t, 2, 5, -1, -1};") {
		t.Errorf("expected the deduced StringSeq collector:\n%s", stat)
	}
}

// TestCppStaticStorageFallsBackPerField: unlike the embedded profile, static
// storage on `corelib: cpp` never fails a build over an unbounded field -- there
// is simply no N to size inline storage with, so that one field keeps its
// dynamic container while its bounded neighbours go inline. Turning the switch
// on therefore never forces a schema migration.
func TestCppStaticStorageFallsBackPerField(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      bs: { id: 0, type: string, maxlen: 8 }\n" +
		"      us: { id: 1, type: string }\n" +
		"      bb: { id: 2, type: blob, maxlen: 4 }\n" +
		"      ub: { id: 3, type: blob }\n" +
		"      ba: { id: 4, type: array, maxcount: 3, items: { type: u32 } }\n" +
		"      ua: { id: 5, type: array, items: { type: u32 } }\n" +
		"      bt: { id: 6, type: array, maxcount: 2, items: { type: string, maxlen: 4 } }\n" +
		"      ut: { id: 7, type: array, items: { type: string } }\n"

	h, err := genHeader(t, src, "m.hpp", map[string]any{"allow_dynamic": false})
	if err != nil {
		t.Fatalf("mixed schema must generate, not fail: %v", err)
	}
	for _, want := range []string{
		"sofab::FixedString<8> bs", "std::string us",
		"sofab::FixedBytes<4> bb", "std::vector<std::uint8_t> ub",
		"sofab::InlineVector<std::uint32_t, 3> ba", "std::vector<std::uint32_t> ua",
		"sofab::InlineVector<sofab::FixedString<4>, 2> bt", "std::vector<std::string> ut",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("per-field fallback: missing %q\n%s", want, h)
		}
	}

	// The embedded profile still refuses the same schema, in BOTH its storage
	// modes: there the bound is mandatory, not an optimisation.
	for _, dyn := range []bool{false, true} {
		if _, err := genHeader(t, src, "m.hpp", map[string]any{"corelib": "c-cpp", "allow_dynamic": dyn}); err == nil {
			t.Errorf("c-cpp allow_dynamic=%v: expected an unbounded-field error", dyn)
		}
	}
}

// TestCppEncodeRespectsTheCeilingDistinction is generator#322: encode() sized its
// buffer from _maxSize and never read os.ok(). For a BOUNDED schema that is
// harmless — the size is derived and cannot be exceeded — but for an UNBOUNDED
// one _maxSize aliases the CONFIGURED ceiling, and a larger message came back
// silently truncated, indistinguishable from a successful encode.
//
// The two arms differ the way Rust's backend already differs: bounded keeps the
// exact buffer and checks the verdict; unbounded drains a scratch through a flush
// callback, so the ceiling never binds an encode at all.
func TestCppEncodeRespectsTheCeilingDistinction(t *testing.T) {
	bounded := headerFromYAML(t, "version: 1\nmessages:\n  B:\n    payload:\n"+
		"      s: { id: 1, type: string, maxlen: 16 }\n", "b.hpp")
	for _, want := range []string{
		// the destination is the caller's vector, sized to the derived worst case
		"_out.assign(_maxSize, 0);",
		"sofab::OStreamView _os{_out.data(), _out.size()};",
		// the check that was missing: returning what was written as if it were the
		// message is what the buffer-ownership contract forbids. The code is
		// RETURNED (generator#736) -- "no bytes" is also a legal encoding.
		"if (!_os.ok()) { _out.clear(); return _os.error(); }",
	} {
		if !strings.Contains(bounded, want) {
			t.Errorf("bounded encode missing %q:\n%s", want, bounded)
		}
	}
	if strings.Contains(bounded, "scratch") {
		t.Errorf("bounded encode must not drain through a scratch — the size is derived:\n%s", bounded)
	}

	unbounded := headerFromYAML(t, "version: 1\nmessages:\n  U:\n    payload:\n"+
		"      s: { id: 1, type: string }\n", "u.hpp")
	for _, want := range []string{
		// the ceiling is still declared, and still must not size the buffer
		"static constexpr std::size_t _maxSizeLimit =",
		"_out.clear();",
		"std::uint8_t _scratch[512];",
		"_out.insert(_out.end(), _chunk.begin(), _chunk.end());",
		"_os.flush();",
		"if (!_os.ok()) { _out.clear(); return _os.error(); }",
	} {
		if !strings.Contains(unbounded, want) {
			t.Errorf("unbounded encode missing %q:\n%s", want, unbounded)
		}
	}
	// The defect itself: an unbounded message must never be capped at the ceiling.
	if strings.Contains(unbounded, "_out.assign(_maxSize, 0);") {
		t.Errorf("unbounded encode still sizes its buffer from the configured ceiling:\n%s", unbounded)
	}
}

// TestCppObjectArraysCollectInTheCorelib: the object path names
// sofab::MessageSeq and emits no collector of its own.
//
// The generated sofabgen::WrapperSeq used to sit in every header that read a
// struct, union or matrix array -- 68 lines of template whose code had the same
// shape for every schema, with the schema count riding in as an ordinary `cap`.
// Both corelibs took it (corelib-cpp#117 re-templated MessageSeq on the
// CONTAINER so it collects into an InlineVector too; corelib-c-cpp#139 added the
// pair it never had), so the generator emits the call and nothing else
// (generator#345).
//
// The matrix below is the routing one, kept from the gate this replaces: a
// string or blob element goes to sofab::StringSeq / sofab::BlobSeq, a row that is
// itself a wrapper sequence goes to sofab::RowSeq with a generated reader, and
// only a struct/union element or a native-scalar row reaches the object
// collector. Whichever arm runs, no header may name the generated one.
func TestCppObjectArraysCollectInTheCorelib(t *testing.T) {
	for _, tc := range []struct {
		name  string
		field string
		want  bool
	}{
		{"string elements go to sofab::StringSeq",
			"a: { id: 0, type: array, maxcount: 2, items: { type: string, maxlen: 4 } }", false},
		{"blob elements go to sofab::BlobSeq",
			"a: { id: 0, type: array, maxcount: 2, items: { type: blob, maxlen: 4 } }", false},
		{"native scalars need no collector at all",
			"a: { id: 0, type: array, maxcount: 3, items: { type: u32 } }", false},
		{"struct elements are placed by sofab::MessageSeq",
			"a: { id: 0, type: array, maxcount: 2, items: { type: struct, fields: { x: { id: 0, type: i32 } } } }", true},
		{"a matrix row is placed by sofab::MessageSeq",
			"a: { id: 0, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: u32 } } }", true},
		{"a row of strings goes to sofab::RowSeq",
			"a: { id: 0, type: array, maxcount: 2, items: { type: array, maxcount: 2, items: { type: string, maxlen: 4 } } }", false},
		{"but a row of structs reaches sofab::MessageSeq one level down",
			"a: { id: 0, type: array, maxcount: 2, items: { type: array, maxcount: 2, items: { type: struct, fields: { x: { id: 0, type: i32 } } } } }", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := headerFromYAML(t, "version: 1\nmessages:\n  M:\n    payload:\n      "+tc.field+"\n", "m.hpp")
			if got := strings.Contains(h, "sofab::MessageSeq<"); got != tc.want {
				t.Errorf("corelib object collector called = %v, want %v\n%s", got, tc.want, h)
			}
			// The block, its include guard and every instantiation are gone -- and
			// with them the <type_traits> include that backed only them.
			for _, notWant := range []string{
				"sofabgen::WrapperSeq",
				"SOFABGEN_WRAPPER_SEQ_HELPERS",
				"#include <type_traits>",
			} {
				if strings.Contains(h, notWant) {
					t.Errorf("%q must no longer be emitted\n%s", notWant, h)
				}
			}
		})
	}
}

// TestCppCCppGrowableRowCarriesItsBound: on the c-cpp wrapper under
// allow_dynamic, a matrix row lowers to std::vector<T>, which publishes no
// capacity of its own. The row's schema `maxcount` is then the ONLY ceiling it has,
// and the collector is the only place to state it: without it corelib-c-cpp's
// MessageSeq would size the row straight from the wire count -- a number the
// SENDER chose (CORELIB_PLAN §6.6) -- and since corelib-c-cpp#159 it refuses
// such a read rather than reading the omission as unlimited (§6.2.1: "no unset
// state and no unlimited mode").
//
// An INLINE row needs none of it: its capacity IS the bound, so the static
// storage mode must NOT emit elemCount, and neither must a struct/union element,
// which is not a row at all.
func TestCppCCppGrowableRowCarriesItsBound(t *testing.T) {
	// c-cpp requires a bound on every array level in both storage modes.
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      matrix: { id: 0, type: array, maxcount: 4, items: { type: array, maxcount: 3, items: { type: u32 } } }\n" +
		"      objs:   { id: 1, type: array, maxcount: 2, items: { type: struct, fields: { k: { id: 0, type: u32 } } } }\n"

	dyn, err := genHeader(t, src, "m.hpp", map[string]any{"corelib": "c-cpp", "allow_dynamic": true})
	if err != nil {
		t.Fatalf("generate (dynamic): %v", err)
	}
	if !strings.Contains(dyn, "sofab::MessageSeq<std::vector<std::vector<std::uint32_t>>>") {
		t.Fatalf("expected a growable row collector:\n%s", dyn)
	}
	if !strings.Contains(dyn, "_r0.elemCount = 3;") {
		t.Errorf("a growable row must carry its own schema count, or the corelib refuses the read:\n%s", dyn)
	}
	// A struct element is not a row and has no element count to state.
	if strings.Contains(dyn, "_r1.elemCount") {
		t.Errorf("a struct-element sequence must not carry a row bound:\n%s", dyn)
	}

	fixed, err := genHeader(t, src, "m.hpp", map[string]any{"corelib": "c-cpp", "allow_dynamic": false})
	if err != nil {
		t.Fatalf("generate (fixed): %v", err)
	}
	if strings.Contains(fixed, ".elemCount") {
		t.Errorf("an inline row states its bound as its capacity, not as elemCount:\n%s", fixed)
	}
}

// A bitfield flag at position 63 has the mask 2^63, which fits no SIGNED integer
// type. An unsuffixed decimal literal takes the first signed type that holds it,
// so without a suffix GCC and Clang emit "integer constant is so large that it is
// unsigned" — a warning that is an ERROR for anyone building the generated header
// with -Werror. The mask carries ULL, at every position.
func TestCppWideBitfieldMaskIsUnsigned(t *testing.T) {
	src := "version: 1\n" +
		"messages:\n" +
		"  wide:\n" +
		"    payload:\n" +
		"      flags: { id: 1, type: bitfield, bits: { low: { pos: 0 }, top: { pos: 63 } } }\n"
	h := headerFromYAML(t, src, "wide.hpp")
	for _, want := range []string{
		"enum Wide_Flags : std::uint64_t {",
		"Wide_Flags_Low = 1ULL,",
		"Wide_Flags_Top = 9223372036854775808ULL,",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("header missing %q:\n%s", want, h)
		}
	}
	// The bare spelling is the one the compiler rejects; it must not survive
	// anywhere, including inside a documented flag.
	if strings.Contains(h, "= 9223372036854775808,") {
		t.Errorf("a 2^63 mask was emitted without an unsigned suffix:\n%s", h)
	}
}

// intConstRE matches a decimal integer literal and the suffix glued to it, the
// way a C++ compiler tokenizes one: a run of digits not preceded by an
// identifier character, a hex prefix or a decimal point, followed by its
// unsigned/long suffix letters. The optional leading sign is captured only so a
// NEGATIVE spelling can be recognised and dropped — C++ has no negative
// literals, so "-9223372036854775808" is the unary minus of a literal whose
// magnitude the rules below would otherwise judge on its own and report as
// untyped. (This backend never emits that spelling — cppI64Lit writes INT64_MIN
// as `(-9223372036854775807LL - 1)` — but a caller must not have to know that.)
var intConstRE = regexp.MustCompile(`(?:^|[^0-9A-Za-z_.])(-?)([0-9]+)([uUlL]*)`)

// intConsts yields each decimal literal in src as (value, full text), skipping
// the ones these rules cannot judge: a negated spelling (see intConstRE) and a
// magnitude wider than uint64, which is a different defect.
func intConsts(src string, fn func(v uint64, lit string)) {
	for _, m := range intConstRE.FindAllStringSubmatch(src, -1) {
		if m[1] == "-" {
			continue
		}
		v, err := strconv.ParseUint(m[2], 10, 64)
		if err != nil {
			continue
		}
		fn(v, m[2]+m[3])
	}
}

// hugeSignedlessConstants returns every decimal literal in src that is above
// INT64_MAX and carries no unsigned suffix — that is, every literal [lex.icon]
// finds no type for, because an unsuffixed decimal is looked up in the SIGNED
// list only.
//
// This applies the compiler's own rule to the emitted text. A substring
// assertion cannot: "9223372036854775808ULL" contains "9223372036854775808", so
// a grep for the good spelling passes just as happily on the broken one.
func hugeSignedlessConstants(src string) []string {
	var bad []string
	intConsts(src, func(v uint64, lit string) {
		if v > math.MaxInt64 && !strings.ContainsAny(lit, "uU") {
			bad = append(bad, lit)
		}
	})
	return bad
}

// constantsSpelling returns the full text of every decimal literal in src whose
// digits spell want, suffix included.
func constantsSpelling(src string, want uint64) []string {
	var out []string
	intConsts(src, func(v uint64, lit string) {
		if v == want {
			out = append(out, lit)
		}
	})
	return out
}

// The guard above judges MAGNITUDES, so it has to know a minus sign when it sees
// one: 9223372036854775808 is untyped on its own but is exactly how INT64_MIN's
// magnitude is written, and reporting that as a defect would be a phantom
// finding on any schema with an i64-min default. This backend does not emit that
// spelling (cppI64Lit writes `(-9223372036854775807LL - 1)`), which is why the
// case is pinned here rather than left to the emitted text to disprove.
func TestCppHugeSignedlessConstantsIgnoresNegatives(t *testing.T) {
	for _, src := range []string{
		"std::int64_t x = -9223372036854775808;",
		"std::int64_t x = (-9223372036854775807LL - 1);",
	} {
		if bad := hugeSignedlessConstants(src); len(bad) != 0 {
			t.Errorf("%q: a negated magnitude is not an untyped literal, got %v", src, bad)
		}
	}
	// ...and the unsigned spellings it does exist to judge.
	if bad := hugeSignedlessConstants("std::uint64_t x = 9223372036854775808;"); len(bad) != 1 {
		t.Errorf("an unsuffixed 2^63 must be reported, got %v", bad)
	}
	if bad := hugeSignedlessConstants("std::uint64_t x = 9223372036854775808ULL;"); len(bad) != 0 {
		t.Errorf("a suffixed 2^63 is well-typed, got %v", bad)
	}
}

// The flag masks were already suffixed (the test above); the DEFAULT VALUE
// assembled from those flags was not. A bitfield whose highest defaulted flag
// sits at position 63 has the default 2^63, and cppDefault spelled it as a bare
// decimal at all four sites the string is reused at — the member initializer,
// reset(), the _isDefault() compare and the omission compare in serialize().
// Measured before the fix, g++ 15.2.0 -std=c++20 -pedantic-errors: four
// "integer constant is so large that it is unsigned" errors (generator#480).
func TestCppBitfieldDefaultAtBit63IsUnsignedConstant(t *testing.T) {
	src := "version: 1\n" +
		"messages:\n" +
		"  bf:\n" +
		"    payload:\n" +
		"      flags: { id: 0, type: bitfield, bits: { low: { pos: 0 }, high: { pos: 63, default: true } } }\n"
	h := headerFromYAML(t, src, "bf.hpp")

	// One enumerator plus the four reuses of the default value.
	lits := constantsSpelling(h, 1<<63)
	if len(lits) != 5 {
		t.Fatalf("expected the 2^63 mask at 5 sites (the flag enumerator, the member "+
			"initializer, reset(), _isDefault() and serialize()'s omission compare), got %d: %v\n%s",
			len(lits), lits, h)
	}
	for _, lit := range lits {
		if !strings.ContainsAny(lit, "uU") {
			t.Errorf("2^63 spelled as %q: an unsuffixed decimal is looked up in the "+
				"SIGNED list only, so this constant has no type\n%s", lit, h)
		}
	}
	if bad := hugeSignedlessConstants(h); len(bad) != 0 {
		t.Errorf("constants above INT64_MAX with no unsigned suffix: %v\n%s", bad, h)
	}
}

// The same hole one level in, and the repro above does not reach it: an ARRAY of
// bitfield renders its default element by element through cppArrayElemLit, whose
// bitfield element fell through to the bare `scalarLit(v)` default arm. That is
// the shape generator#477's review found in the java twin after the scalar half
// had been fixed, so it is pinned here rather than assumed.
func TestCppBitfieldArrayDefaultAtBit63IsUnsignedConstant(t *testing.T) {
	src := "version: 1\n" +
		"messages:\n" +
		"  bf3:\n" +
		"    payload:\n" +
		"      masks: { id: 0, type: array, maxcount: 2, items: { type: bitfield, bits: { low: { pos: 0 }, high: { pos: 63 } } }, default: [1, 9223372036854775808] }\n"
	h := headerFromYAML(t, src, "bf3.hpp")

	// One enumerator plus the four container initializers the default appears in.
	lits := constantsSpelling(h, 1<<63)
	if len(lits) != 5 {
		t.Fatalf("expected the 2^63 element mask at 5 sites, got %d: %v\n%s", len(lits), lits, h)
	}
	for _, lit := range lits {
		if !strings.ContainsAny(lit, "uU") {
			t.Errorf("2^63 array element spelled as %q: no signed type holds it\n%s", lit, h)
		}
	}
	if bad := hugeSignedlessConstants(h); len(bad) != 0 {
		t.Errorf("constants above INT64_MAX with no unsigned suffix: %v\n%s", bad, h)
	}
	// The braced initializer is where the element literal lands; check the whole
	// list came out through the mask renderer, not just the element that happens
	// to overflow.
	if !strings.Contains(h, "{1ULL, 9223372036854775808ULL}") {
		t.Errorf("array default not rendered through the mask literal:\n%s", h)
	}
}

// widthSixSrc declares an `enum` and a `bitfield` at all SIX positions a value
// can land in, and both definitions are GAPPED on purpose: the enum declares
// {0, 1, 2, 10}, so 5 sits inside the implied width and is not a constant, and
// the bitfield declares positions 0, 1 and 3, so 4 sets a bit no flag declares.
// Both of those values are VALID under the width rule and were INVALID under the
// withdrawn closed-set one, which is what makes a gapped definition the shape
// that tells the two rules apart.
const widthSixSrc = `
version: 1
messages:
  Closed:
    payload:
      cen:  { id: 0, type: enum, enum: { A: 0, B: 1, C: 2, Z: 10 } }
      cbf:  { id: 1, type: bitfield, bits: { A: { pos: 0 }, B: { pos: 1 }, D: { pos: 3 } } }
      cena: { id: 2, type: array, maxcount: 4, items: { type: enum, enum: { A: 0, B: 1, C: 2, Z: 10 } } }
      cbfa: { id: 3, type: array, maxcount: 4, items: { type: bitfield, bits: { A: { pos: 0 }, B: { pos: 1 }, D: { pos: 3 } } } }
      cst:
        id: 4
        type: struct
        fields:
          st_en: { id: 0, type: enum, enum: { A: 0, B: 1, C: 2, Z: 10 } }
          st_bf: { id: 1, type: bitfield, bits: { A: { pos: 0 }, B: { pos: 1 }, D: { pos: 3 } } }
      csa:
        id: 5
        type: array
        maxcount: 2
        items:
          type: struct
          fields:
            sa_en: { id: 0, type: enum, enum: { A: 0, B: 1, C: 2, Z: 10 } }
            sa_bf: { id: 1, type: bitfield, bits: { A: { pos: 0 }, B: { pos: 1 }, D: { pos: 3 } } }
      cun:
        id: 6
        type: union
        default_id: 0
        oneof:
          un_en: { id: 0, type: enum, enum: { A: 0, B: 1, C: 2, Z: 10 } }
          un_bf: { id: 1, type: bitfield, bits: { A: { pos: 0 }, B: { pos: 1 }, D: { pos: 3 } } }
      cmat: { id: 7, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: enum, enum: { A: 0, B: 1, C: 2, Z: 10 } } } }
      cmbf: { id: 8, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: bitfield, bits: { A: { pos: 0 }, B: { pos: 1 }, D: { pos: 3 } } } } }
`

// MESSAGE_SPEC §1 binds an `enum` to the width of the smallest SIGNED type
// holding every declared constant and a `bitfield` to the width of the smallest
// UNSIGNED type holding its highest declared `pos`. Here that is i8 (−128..127)
// for {0, 1, 2, 10} and u8 (0..255) for positions 0, 1 and 3.
//
// All six positions are pinned by name — scalar, native array element, struct
// member, struct-array element member, union member, matrix row element — for
// both kinds. The bound travels two different ways, and both are asserted:
//
//   - the four scalar-family positions read a 64-bit temporary, compare, then
//     narrow. The comparison has to precede the static_cast because the cast IS
//     the mask §7.1 forbids — it would turn 1000 into -24 and report it Ok, which
//     is the defect generator#513 named.
//   - every ARRAY element position hands the interval to the corelib as
//     sofab::ElemBound, which is the whole of the rule there: under the width
//     rule the bound IS an interval, so the second pass over the destination the
//     withdrawn set/mask bound needed is gone.
//
// The one cell that carries nothing is the BITFIELD matrix row; see
// TestCppBitfieldMatrixRowIsStorageMasked for what that costs and why.
func TestCppEnumAndBitfieldWidthBoundAtEverySixPositions(t *testing.T) {
	h := headerFromYAML(t, widthSixSrc, "closed.hpp")

	const enRej = "{ std::int64_t _v; if (_is.read(_v)) { if (_v < -128 || _v > 127) { _is.invalidate(); return; } "
	const bfRej = "{ std::uint64_t _v; if (_is.read(_v)) { if (_v > 255ULL) { _is.invalidate(); return; } "
	for _, want := range []string{
		// 1. scalar
		enRej + "cen = static_cast<Closed_Cen>(_v); } }",
		bfRej + "cbf = static_cast<std::uint8_t>(_v); } }",
		// 3. struct member
		enRej + "st_en = static_cast<Closed_Cst_StEn>(_v); } }",
		bfRej + "st_bf = static_cast<std::uint8_t>(_v); } }",
		// 4. member of a struct-array element
		enRej + "sa_en = static_cast<Closed_Csa_SaEn>(_v); } }",
		bfRej + "sa_bf = static_cast<std::uint8_t>(_v); } }",
		// 5. union option: the same temporary and guard; the store is the
		// option's select (mutable_<opt>()), reached only past both.
		enRej + "mutable_un_en() = static_cast<Closed_Cun_UnEn>(_v); } }",
		bfRej + "mutable_un_bf() = static_cast<std::uint8_t>(_v); } }",
		// 2. native array element. The elements are converted inside
		// sofab::readArray, so the bound rides in as its ElemBound argument, and
		// NOTHING follows the call: the interval states the width whole.
		"{ sofabgen::RawArray<std::vector<Closed_Cena>, std::int8_t> _t0{&cena}; sofab::readArray(_is, _t0, 4, sofab::ElemBound{-128, 127}); }",
		"sofab::readArray(_is, cbfa, 4, sofab::ElemBound{0, 255});",
		// 6a. matrix row element, enum rows. The row is placed by a GENERATED row
		// placer, which reads it with sofab::readArray and so can arm the same
		// interval one level in.
		"{ sofabgen::RawArray<std::vector<Closed_Cmat>, std::int8_t> _t1{&_e0}; sofab::readArray(_is, _t1, 3, sofab::ElemBound{-128, 127}); }",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("an enum/bitfield position stores without its §1 width bound, missing %q:\n%s", want, h)
		}
	}
	// Storage is at exactly the implied width, which is what lets the narrowing
	// cast be harmless once the guard in front of it has run — but never the bound
	// itself: the guard is emitted whether or not the member happens to be narrow.
	for _, want := range []string{"enum class Closed_Cen : std::int8_t", "std::uint8_t cbf = "} {
		if !strings.Contains(h, want) {
			t.Errorf("storage must follow the implied width, missing %q:\n%s", want, h)
		}
	}
	// The pre-#516 shapes. Note they also stored the zero-initialized temporary
	// on a §7.3 SKIP, which `if (is.read(_v))` fixes along the way.
	for _, bad := range []string{
		"{ std::int64_t _v = 0; _is.read(_v);",
		"{ std::uint64_t _v = 0; _is.read(_v);",
		"sofab::ElemBound::of<std::uint8_t>()",
	} {
		if strings.Contains(h, bad) {
			t.Errorf("an enum/bitfield position still decodes through the pre-#516 shape (%q):\n%s", bad, h)
		}
	}
}

// The behavioural difference the width rule makes, stated as the values
// themselves: a gapped enum admits a value between its constants, and a bitfield
// admits an undeclared bit — both INVALID under the withdrawn closed-set rule.
// Pinned on the emitted bound so a silent reversion is loud.
func TestCppWidthAdmitsUndeclaredValues(t *testing.T) {
	h := headerFromYAML(t, widthSixSrc, "closed.hpp")
	// enum {0,1,2,10}: the guard must admit 5 — i.e. be the i8 interval, never a
	// membership chain over the constants, and never their 0..10 hull.
	for _, bad := range []string{"_v != 10", "sofab::ElemBound{0, 10}"} {
		if strings.Contains(h, bad) {
			t.Errorf("the withdrawn enum constant-set bound was emitted (%q):\n%s", bad, h)
		}
	}
	// bitfield pos{0,1,3}: the guard must admit 4 — i.e. bound the WIDTH (255),
	// never the flag mask (0b1011 == 11).
	for _, bad := range []string{"~11ULL", "sofab::ElemBound{0, 11}"} {
		if strings.Contains(h, bad) {
			t.Errorf("the withdrawn bitfield flag-mask bound was emitted (%q):\n%s", bad, h)
		}
	}
	// And the per-element rescan the set/mask bound needed, at either level.
	if strings.Contains(h, "_sv0") || strings.Contains(h, "_sr0") {
		t.Errorf("the width bound is an interval and needs no second pass over the destination:\n%s", h)
	}
}

// The SIXTH position's weaker half: a BITFIELD matrix row, array<array<bitfield>>.
//
// It is the one cell of the twelve that carries no bound. sofab::MessageSeq
// places the row and reads it with sofab::readArray itself, passing no element
// bound, and corelib-cpp offers none to pass. Under the width rule that costs
// exactly one row of the shared fixture: the row is a container of the
// bitfield's backing integer, which is the implied width, so every value INSIDE
// the bound decodes and keeps its value, and only a value PAST it is wrong —
// masked by readArray's unbounded static_cast before any generated line could
// look, which §7 forbids in terms ("never silently truncated to the bound, and
// never silently masked"). The conformance suite declines that cell by name
// (--storage-masked matrix:bitfield) rather than leaving it silent.
//
// Pinned here because the fix is a corelib change, not a generator one: a rescan
// of the destination would only re-test values the cast has already put back
// inside the bound, so emitting one would look like enforcement and be none.
func TestCppBitfieldMatrixRowIsStorageMasked(t *testing.T) {
	h := headerFromYAML(t, widthSixSrc, "closed.hpp")
	const want = "{ sofab::MessageSeq<std::vector<std::vector<std::uint8_t>>> _r0; _r0.out = &cmbf; _r0.cap = 2; _r0.rowCap = 3; sofab::read(_is, _r0); }"
	if !strings.Contains(h, want) {
		t.Errorf("the bitfield matrix row must read straight through the collector, missing %q:\n%s", want, h)
	}
	// The row container is the implied width, so an in-width value survives it.
	if !strings.Contains(h, "std::vector<std::vector<std::uint8_t>> cmbf") {
		t.Errorf("the row must be stored at the width the declaration implies:\n%s", h)
	}
}

// The c-cpp leg cannot make the check itself and must not pretend to. Its read
// binds the destination by ADDRESS and the C runtime fills it after the field
// callback returns, so generated code never holds the value; a wide local
// temporary is the dangling-destination trap this backend already documents.
//
// Under the WIDTH rule that leg is no longer short of a bound, only of the
// ability to state one: the only thing sofab_istream_read_field carries is
// sizeof(the destination), and this backend stores both kinds at exactly the
// implied width, so that size IS the §1 bound. What it could not express was the
// withdrawn set/mask form, which no destination size can.
func TestCppCCppEnumBitfieldStayCorelibEnforced(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      e: { id: 0, type: enum, enum: { A: 0, B: 1, C: 2, Z: 10 } }\n" +
		"      f: { id: 1, type: bitfield, bits: { A: { pos: 0 }, B: { pos: 1 }, D: { pos: 3 } } }\n"
	h, err := genHeader(t, src, "m.hpp", map[string]any{"corelib": "c-cpp"})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	for _, want := range []string{
		"_is.read(reinterpret_cast<std::int8_t &>(e));",
		"_is.read(f);",
		// The storage the C runtime measures against is the implied width. The
		// type is M_E_: M_E is a macro of <math.h>, which libc++ headers include.
		"enum class M_E_ : std::int8_t",
		"std::uint8_t f = 0ULL;",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("the c-cpp leg must bind the member directly at the implied width, missing %q:\n%s", want, h)
		}
	}
	if strings.Contains(h, "_is.invalidate()") {
		t.Errorf("the c-cpp leg has no raw value to judge and must emit no guard:\n%s", h)
	}
}

// The elisions under the width rule: a guard is emitted only where the implied
// width is NARROWER than the 64-bit accumulator the value arrives in. A bitfield
// whose highest declared position is 32 or above implies u64, which IS the
// accumulator, so nothing reachable can breach the bound and both the comparison
// and the element bound would be dead code.
//
// Note what is NOT an elision any more: whether an enum's constants are
// contiguous no longer matters at all. The width is derived from the extremes,
// so {-1, 0, 1} and {0, 1, 2, 10} produce the identical i8 guard, and the
// membership chain a gapped set used to need is gone. An enum can never reach the
// elision either — the validator bounds every constant to signed 32 bits, so the
// widest an enum declaration can imply is i32, which is narrower than the
// accumulator.
func TestCppEnumBitfieldWidthElisions(t *testing.T) {
	var bits []string
	for i := 0; i < 64; i++ {
		bits = append(bits, fmt.Sprintf("F%d: { pos: %d }", i, i))
	}
	all := strings.Join(bits, ", ")
	src := "version: 1\nmessages:\n  W:\n    payload:\n" +
		"      e: { id: 0, type: enum, enum: { A: -1, B: 0, C: 1 } }\n" +
		"      f: { id: 1, type: bitfield, bits: { " + all + " } }\n" +
		"      fa: { id: 2, type: array, maxcount: 2, items: { type: bitfield, bits: { " + all + " } } }\n" +
		"      t: { id: 3, type: bitfield, bits: { low: { pos: 0 }, top: { pos: 63 } } }\n" +
		"      ta: { id: 4, type: array, maxcount: 2, items: { type: bitfield, bits: { low: { pos: 0 }, top: { pos: 63 } } } }\n" +
		"      w: { id: 5, type: bitfield, bits: { low: { pos: 0 }, hi: { pos: 20 } } }\n"
	h := headerFromYAML(t, src, "w.hpp")
	for _, want := range []string{
		// A CONTIGUOUS enum takes the implied i8 width, NOT the -1..1 hull of its
		// constants: 5 is a valid wire value for this field and must decode.
		"{ std::int64_t _v; if (_is.read(_v)) { if (_v < -128 || _v > 127) { _is.invalidate(); return; } e = static_cast<W_E>(_v); } }",
		// A declaration reaching position 63 implies u64 — the accumulator's own
		// width — so scalar and element alike carry nothing. This also retires the
		// bit-63 mask literal that sofab::ElemBound's int64_t `hi` could not state
		// at all (generator#470).
		"{ std::uint64_t _v; if (_is.read(_v)) { f = static_cast<std::uint64_t>(_v); } }",
		"sofab::readArray(_is, fa, 2);",
		"{ std::uint64_t _v; if (_is.read(_v)) { t = static_cast<std::uint64_t>(_v); } }",
		"sofab::readArray(_is, ta, 2);",
		// Position 20 implies u32, which is narrower than the accumulator, so the
		// guard stays — the elision is about the WIDTH, not about the mask having
		// holes in it.
		"{ std::uint64_t _v; if (_is.read(_v)) { if (_v > 4294967295ULL) { _is.invalidate(); return; } w = static_cast<std::uint32_t>(_v); } }",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("missing %q:\n%s", want, h)
		}
	}
	// The withdrawn mask forms, neither of which is derivable from a width.
	for _, bad := range []string{"0xffffffffffffffff", "~9223372036854775809ULL", "18446744073709551615ULL) != 0"} {
		if strings.Contains(h, bad) {
			t.Errorf("a withdrawn flag-mask guard was emitted (%q):\n%s", bad, h)
		}
	}
}

// A matrix whose row element is a plain integer keeps its ungated read, as does
// every other wrapper sequence: under the width rule NOTHING follows a
// collector's read any more, so the gate the set/mask rescan needed is gone from
// the emitter entirely.
func TestCppMatrixOfPlainIntegersKeepsTheUngatedRead(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      m: { id: 0, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: u32 } } }\n"
	h := headerFromYAML(t, src, "m.hpp")
	if !strings.Contains(h, "sofab::read(_is, _r0); }") {
		t.Errorf("a plain integer matrix must keep its ungated read:\n%s", h)
	}
	if strings.Contains(h, "_sv0") {
		t.Errorf("no element scan belongs on a plain integer row:\n%s", h)
	}
}

// TestValueWidthIdGuard: corelib-c-cpp may be built with a 32-bit value type
// (SOFAB_DISABLE_INT64_SUPPORT), and the field header (id<<3)|type is
// accumulated in it, so SOFAB_ID_MAX drops to UINT32_MAX>>3 (CORELIB_PLAN §6.2,
// generator#529). A C++ header includes no generated C header, so the wrapper
// carries its own guard — and only there: corelib-cpp is 64-bit-only and spells
// its ceiling sofab::ID_MAX, with no SOFAB_ID_MAX macro for #if to read. An
// undefined macro evaluates to 0, so emitting the guard on the pure leg would
// reject every id, including 0.
func TestValueWidthIdGuard(t *testing.T) {
	src := `
version: 1
messages:
  m:
    payload:
      a: { id: 1, type: u32 }
      nested:
        id: 2
        type: struct
        fields:
          deep: { id: 536870912, type: u32 }
`
	h, err := genHeader(t, src, "m.hpp", map[string]any{"corelib": "c-cpp"})
	if err != nil {
		t.Fatal(err)
	}
	// Nested ids count: they ride the same header as the top message's.
	if !strings.Contains(h, "#if 536870912 > SOFAB_ID_MAX") {
		t.Errorf("corelib: c-cpp must carry the value-width id guard:\n%s", h)
	}

	pure, err := genHeader(t, src, "m.hpp", map[string]any{"corelib": "cpp"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(pure, "SOFAB_ID_MAX") {
		t.Errorf("corelib: cpp defines no SOFAB_ID_MAX macro; the guard must not be emitted:\n%s", pure)
	}
}

// TestCppClibSizeParamNamedOnlyWhenRead: on the c-cpp profile deserialize names
// its field-length parameter only when a string or blob arm reads it. Named in a
// message without one it is an unused parameter, which -Wextra reports and a
// user's -Werror build refuses.
func TestCppClibSizeParamNamedOnlyWhenRead(t *testing.T) {
	const noLen = `
version: 1
messages:
  M:
    payload:
      a: { id: 0, type: u8 }
`
	h, err := fixedHeader(t, noLen, "m.hpp", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(h, "_size") {
		t.Errorf("a message with no string or blob must leave the size parameter unnamed:\n%s", h)
	}
	for _, kind := range []string{"string", "blob"} {
		h, err := fixedHeader(t, noLen+"      b: { id: 1, type: "+kind+", maxlen: 8 }\n", "m.hpp", map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(h, "sofab::id _id, std::size_t _size,") {
			t.Errorf("a %s arm reads _size, so the parameter must be named:\n%s", kind, h)
		}
	}
}

// TestCppHarnessWithoutMessagesDeclaresNoSink: a schema of shared types alone
// has no bench workload, so bench_main folds nothing into a sink; declaring one
// anyway is an unused variable, a failed -Werror build.
func TestCppHarnessWithoutMessagesDeclaresNoSink(t *testing.T) {
	harness := func(src string) string {
		t.Helper()
		doc, err := parser.Parse([]byte(src), "in.yaml")
		if err != nil {
			t.Fatal(err)
		}
		s, err := model.Build(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := analysis.Analyze(s); err != nil {
			t.Fatal(err)
		}
		files, err := (&Backend{}).Generate(s, map[string]any{"namespace": "sofabuffers", "emit": "project"})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if f.Path == "harness/main.cpp" {
				return string(f.Content)
			}
		}
		t.Fatal("no harness/main.cpp")
		return ""
	}
	if h := harness("version: 1\n$defs:\n  struct:\n    P: { x: { id: 0, type: u8 } }\n"); strings.Contains(h, "sink") {
		t.Errorf("message-less harness declares a sink:\n%s", h)
	}
	if h := harness("version: 1\nmessages:\n  m: { payload: { a: { id: 0, type: u32 } } }\n"); !strings.Contains(h, "unsigned long long sink = 0;") {
		t.Error("a harness with a message lost its bench sink")
	}
}

// TestCppHarnessFixedStringArrayElements: the element type of a string array is
// decided by the element's own maxlen, not by the container. With
// allow_dynamic false a count-less array of bounded strings is a
// std::vector<sofab::FixedString<N>> -- a std::vector whose elements have no
// (const char *, std::size_t) constructor -- so the harness must build every
// string element by default-constructing a slot and assigning a
// std::string_view, the one call std::string and FixedString share. Found as
// generator#583: the corpus loop is -fsyntax-only on the headers, so the
// harness's hard error never surfaced.
func TestCppHarnessFixedStringArrayElements(t *testing.T) {
	const src = `version: 1
messages:
  m:
    payload:
      dyn_strs:   { id: 0, type: array, items: { type: string, maxlen: 8 } }
      fixed_strs: { id: 1, type: array, maxcount: 4, items: { type: string, maxlen: 8 } }
      free_strs:  { id: 2, type: array, items: { type: string } }
`
	for _, dynamic := range []bool{false, true} {
		doc, err := parser.Parse([]byte(src), "in.yaml")
		if err != nil {
			t.Fatal(err)
		}
		s, err := model.Build(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := analysis.Analyze(s); err != nil {
			t.Fatal(err)
		}
		files, err := (&Backend{}).Generate(s, map[string]any{
			"namespace": "sofabuffers", "emit": "project", "allow_dynamic": dynamic,
		})
		if err != nil {
			t.Fatal(err)
		}
		var json string
		for _, f := range files {
			if f.Path == "harness/_json.hpp" {
				json = string(f.Content)
			}
		}
		if json == "" {
			t.Fatal("no harness/_json.hpp")
		}
		if strings.Contains(json, "emplace_back(_s, _l)") {
			t.Errorf("allow_dynamic=%v: harness builds a string element from (ptr, len), which FixedString has no constructor for:\n%s", dynamic, json)
		}
		if n := strings.Count(json, ".assign(std::string_view{_s, _l});"); n != 3 {
			t.Errorf("allow_dynamic=%v: want all 3 string arrays assigned through a string_view, got %d:\n%s", dynamic, n, json)
		}
	}
}

// TestCppRowReaderNamesTheRowWire: a row collector applies the MESSAGE_SPEC
// §7.3 wire-type test BEFORE the element-index bound (generator#627), and since
// generator#629 that collector is the corelib's -- sofab::RowSeq, or
// sofab::FixedRowSeq on the heap-free c-cpp leg -- whose own suites pin the
// order. What the generated code still decides is WHICH wire type a row of this
// schema carries, through its reader's wire(); a wrong one would skip every row.
// So that is pinned here, on every profile, together with the absence of the
// placement the generator used to emit itself.
func TestCppRowReaderNamesTheRowWire(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      srows: { id: 0, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: string, maxlen: 8 } } }\n" +
		"      erows: { id: 1, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: enum, enum: { A: 0, B: 1 } } } }\n" +
		"      brows: { id: 2, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: boolean } } }\n"
	pure := []string{
		"static constexpr sofab::detail::Wire wire() noexcept { return sofab::detail::Wire::SequenceStart; }",
		"static constexpr sofab::detail::Wire wire() noexcept { return sofab::detail::Wire::ArraySigned; }",
		"static constexpr sofab::detail::Wire wire() noexcept { return sofab::detail::Wire::ArrayUnsigned; }",
	}
	clib := []string{
		"static constexpr sofab::Wire wire() noexcept { return sofab::Wire::SequenceStart; }",
		"static constexpr sofab::Wire wire() noexcept { return sofab::Wire::ArraySigned; }",
		"static constexpr sofab::Wire wire() noexcept { return sofab::Wire::ArrayUnsigned; }",
	}
	for _, tc := range []struct {
		name      string
		cfg       map[string]any
		fixed     bool
		wires     []string
		collector string
	}{
		{"cpp", map[string]any{}, false, pure, "sofab::RowSeq _r0{srows, 2, -1, _R0{}}; sofab::read(_is, _r0);"},
		{"cpp allow_dynamic=false", map[string]any{"allow_dynamic": false}, false, pure, "sofab::RowSeq _r0{srows, 2, -1, _R0{}}; sofab::read(_is, _r0);"},
		{"c-cpp", nil, true, clib, "_is.readSequence(_seq.use<sofab::FixedRowSeq<sofab::InlineVector<sofab::InlineVector<sofab::FixedString<8>, 3>, 2>, _R0>>(), srows);"},
		{"c-cpp allow_dynamic=true", map[string]any{"corelib": "c-cpp", "allow_dynamic": true}, false, clib, "srows.reserve(2);\n                _is.readSequence(_seq.use<sofab::RowSeq<std::vector<std::vector<std::string>>, _R0, 2>>(), srows);"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h string
			var err error
			if tc.fixed {
				h, err = fixedHeader(t, src, "m.hpp", tc.cfg)
			} else {
				h, err = genHeader(t, src, "m.hpp", tc.cfg)
			}
			if err != nil {
				t.Fatalf("generate: %v", err)
			}
			for _, w := range append(tc.wires, tc.collector) {
				if !strings.Contains(h, w) {
					t.Errorf("row read missing %q:\n%s", w, h)
				}
			}
			// The rule itself is the corelib's: no generated collector, no
			// generated index bound, no generated gap fill.
			for _, notWant := range []string{
				"struct _S0",
				"static_cast<std::size_t>(_id) >= ",
				"out->emplace_back()",
			} {
				if strings.Contains(h, notWant) {
					t.Errorf("the row collector must come from the corelib, found %q:\n%s", notWant, h)
				}
			}
		})
	}
}

// TestCppNoWritableStatics: generated code keeps no state outside the message and
// the stream, on any profile, so two decoders of one type never touch the same
// memory (generator#822). Constants and static functions are not state.
func TestCppNoWritableStatics(t *testing.T) {
	state := regexp.MustCompile(`^\s*(\{ )?(static|thread_local) `)
	allowed := regexp.MustCompile(`static const(expr)? |static [^=;]*\(`)
	src := unionShapeYAML + unionArmShapesYAML
	for _, cfg := range []map[string]any{
		{}, {"allow_dynamic": false},
		{"corelib": "c-cpp"}, {"corelib": "c-cpp", "allow_dynamic": true},
	} {
		rows, err := genHeader(t, nestedWrapperRowsSrc, "m.hpp", cfg)
		if err != nil {
			t.Fatalf("%v: generate: %v", cfg, err)
		}
		for _, h := range []string{rows, unionFiles(t, src, cfg)["m.hpp"]} {
			for _, l := range strings.Split(h, "\n") {
				if state.MatchString(l) && !allowed.MatchString(l) {
					t.Errorf("%v: writable static in generated code: %s", cfg, l)
				}
			}
			if cfg["corelib"] == "c-cpp" && !strings.Contains(h, "> _seq;") {
				t.Errorf("%v: the message must hold the state of its collectors:\n%s", cfg, h)
			}
		}
	}
}

// TestCppSeqStateOnlyWhereUsed: a type without a wrapper array carries no state.
func TestCppSeqStateOnlyWhereUsed(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      a: { id: 0, type: array, maxcount: 3, items: { type: u32 } }\n" +
		"      s: { id: 1, type: string, maxlen: 8 }\n"
	h, err := fixedHeader(t, src, "m.hpp", nil)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if strings.Contains(h, "_seq") || strings.Contains(h, "private:") {
		t.Errorf("no wrapper array, no collector state:\n%s", h)
	}
}
