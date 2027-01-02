package zig

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sofa-buffers/generator/internal/analysis"
	"github.com/sofa-buffers/generator/internal/ir"
	"github.com/sofa-buffers/generator/internal/model"
	"github.com/sofa-buffers/generator/internal/parser"
)

func exampleSchema(t *testing.T) *ir.Schema {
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
	return s
}

func exampleFiles(t *testing.T, cfg map[string]any) map[string]string {
	t.Helper()
	s := exampleSchema(t)
	files, err := (&Backend{}).Generate(s, cfg)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	out := map[string]string{}
	for _, f := range files {
		out[f.Path] = string(f.Content)
	}
	return out
}

func TestZigStructural(t *testing.T) {
	m := exampleFiles(t, map[string]any{})["src/message.zig"]
	if m == "" {
		t.Fatal("no src/message.zig")
	}
	for _, want := range []string{
		"const sofab = @import(\"sofab\");",
		"pub const Myfirstmessage = struct {",
		"pub fn serialize(self: *const Myfirstmessage, os: *sofab.OStream) sofab.Error!void {",
		"pub fn encode(self: *const Myfirstmessage, alloc: std.mem.Allocator)",
		"pub const DecodeError = sofab.Error || error{IncompleteMessage};",
		"pub fn decode(alloc: std.mem.Allocator, data: []const u8) DecodeError!Myfirstmessage {",
		"const st = try sofab.decode(data, &v);",                 // corelib-zig feed(chunk)->Status: bind it (generator#120)
		"if (st == .incomplete) return error.IncompleteMessage;", // truncated input rejected, distinct from INVALID
		"const _Myfirstmessage__Visitor = struct {",              // flat-visitor decoder
		"pub fn sequenceBegin(self: *_Myfirstmessage__Visitor",   // location-stack nesting
		"pub const MAX_SIZE: usize =",
		"someu64: u64 = 18446744073709551615,",                                           // schema default in the declaration
		"someuintarray: sofab.FixedArray(u32, 4) = .init(&.{ 0, 1, 1000, 4294967295 }),", // count:N native array: the corelib storage, value and length together
		"somefloatarray: sofab.FixedArray(f32, 3) =",                                     // count:N fp array
		// a 3-element default is 3 long: `maxcount` is a capacity, never padded to (§3)
		"someboolarray: sofab.FixedArray(bool, 8) = .init(&.{ true, true, false }),",
		"somestring: []const u8 = \"\",",                                                     // slice storage: the bytes are the message's, allocated by decode
		"someblob: []const u8 = &.{ 72, 101, 108, 108, 111 },",                               // blob default bytes
		"somemap: []const Myfirstmessage_Somemap",                                            // dynamic composite array -> slice
		"if (!std.mem.eql(u32, self.someuintarray.slice(), &.{ 0, 1, 1000, 4294967295 })) {", // omit-guard vs default, over the VALUE (items[0..len])
		"std.mem.sliceAsBytes",                                                               // bool array 0/1 lowering
		"self.m.someuintarray.push(@intCast(value), &self.inv)",                              // capacity-checked store on the corelib storage (generator#100)
		"if (v.inv) return error.InvalidMessage;",                                            // over-count array rejected as INVALID (generator#100)
		// One contiguous payload, whatever the chunking -- and bound INSIDE the arm
		// that decodes it, never above the switch (generator#432).
		"const chunk = self._take(total, offset, _chunk) orelse return;",
		// The borrow/copy/stitch decision is the corelib's (sofab.PayloadAcc.take),
		// not a hand-rolled generated one. `borrow` is pinned FALSE on both paths
		// (CORELIB_PLAN §6.7/§6.7.1, generator#412): streaming cannot borrow, because
		// a delivered slice may point into the corelib's reused carry buffer, which
		// the next stitched item overwrites (generator#295); decode() must not
		// either, or a message's lifetime would depend on which entry point produced
		// it. A split payload comes back as its OWN allocation (generator#293 /
		// F-0058) on both.
		"return self.acc.take(self.alloc, total, offset, chunk, false) catch { self.inv = true; return null; };",
		"return .{ .v = .{ .m = out, .alloc = alloc } };",
		// The user-facing prose says the same thing as the code above it. It has
		// drifted before -- the Decoder doc still taught the borrow for a release
		// after the streaming path stopped borrowing -- so one sentence of it is
		// pinned here.
		"/// stitched item overwrites it. And decode() copies too, though it could",
		// Bounded string: over-maxlen -> INVALID (§7.1) was decided on the
		// announced `total` at the LENGTH WORD, in fixlenBegin, and nowhere else
		// (#594). The arm is the string bind alone, which decides strict UTF-8 ->
		// INVALID (issue #85) and hands back the copy; else stored.
		"11 => { const chunk = self._takeStr(total, offset, _chunk) orelse return; self.m.somestring = chunk; },",
		"/// Unsigned 8-bit integer", // descriptions as doc comments
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing %q", want)
		}
	}
	// A sequence-typed field is opened LAZILY and closed with the dropping end
	// (MESSAGE_SPEC S2): the write stays unconditional -- there is no generated
	// omit-guard -- but the corelib drops the frame when the nested marshal wrote
	// no child, i.e. when the object equals its declared default.
	if !containsCode(m, "try os.writeSequenceBeginLazy(20);") {
		t.Error("nested struct field must be opened with writeSequenceBeginLazy")
	}
	if !containsCode(m, "try os.writeSequenceBeginLazy(20);\n        try self.somestruct.serialize(os);\n        try os.writeSequenceEnd();") {
		t.Error("nested struct field must close with the dropping writeSequenceEnd")
	}
	// The eager begin is gone from the corelib; no call site may still use it.
	if containsCode(m, "os.writeSequenceBegin(") {
		t.Error("eager writeSequenceBegin must not be emitted any more")
	}
	// The shared scratch buffer must never reach a destination directly: that is
	// the exact shape of generator#293, and it reads as a harmless one-liner.
	if containsCode(m, "return self.acc._buf.items;") {
		t.Error("the payload bind must hand out a copy, not a view into the shared acc buffer (generator#293)")
	}
	// No heap containers in the message type: storage is fixed arrays + slices.
	// The check is on the MESSAGE STRUCT, not the file: two pieces of codec
	// machinery legitimately hold a list and are not field storage -- the encode
	// sink's output buffer (sofab.CollectingSink) and the decoder's chunk-reassembly
	// buffer (_dec_*.acc, which only a payload split across feed chunks reaches).
	if body, ok := structBody(m, "pub const Myfirstmessage = struct {"); !ok {
		t.Error("message.zig: could not locate the Myfirstmessage struct")
	} else if containsCode(body, "ArrayList(") {
		t.Errorf("message.zig uses a heap container for field storage:\n%s", body)
	}
}

// structBody returns the text between `header` and the matching closing brace at
// the same nesting depth, so an invariant about a type's own members is not
// fooled by machinery declared elsewhere in the file.
func structBody(src, header string) (string, bool) {
	i := strings.Index(src, header)
	if i < 0 {
		return "", false
	}
	rest := src[i+len(header):]
	depth := 1
	for j, r := range rest {
		switch r {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return rest[:j], true
			}
		}
	}
	return "", false
}

// TestZigDecodeLimits: the max_dyn_* config keys bake receiver-side decode
// limits (generator#102) into the generated module — private constants plus a
// per-field guard on every schema-unbounded field, feeding the sticky `lim`
// flag that decode() turns into error.LimitExceeded (after the generator#100
// InvalidMessage check). The configured value is emitted as-is (enforcement is
// per-field, so schema-bounded fields keep only their own #100 guard), an
// unset key emits nothing, and a key whose kind has no unbounded field is
// inert. Independently of the config, the dynamic-array decode path must go
// through the corelib's capped eager allocation (a lying wire count must not
// force a huge allocation).
// buildSchema compiles an inline YAML schema for a focused backend test.
func buildSchema(t *testing.T, src string) *ir.Schema {
	t.Helper()
	doc, err := parser.Parse([]byte(src), "t.yaml")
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
	return s
}

// TestZigOverIndexWrapperArray: a fixed-count wrapper array (string/blob/struct
// elements) rejects an element id >= N as INVALID (self.inv, surfaced as
// error.InvalidMessage) before the slice grows (issue #142 / MESSAGE_SPEC
// §5.1/§7). A dynamic array (no count) keeps every index.
func TestZigOverIndexWrapperArray(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  m:
    payload:
      bs: { id: 0, type: array, maxcount: 4, items: { type: string, maxlen: 16 } }
      bb: { id: 1, type: array, maxcount: 3, items: { type: blob,   maxlen: 16 } }
      bp: { id: 2, type: array, maxcount: 2, items: { type: struct, fields: { x: { id: 0, type: i32 } } } }
      ds: { id: 3, type: array, items: { type: string } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)
	for _, want := range []string{
		// The count:N over-index bound (#142) travels INTO the placement as a
		// comptime .{ .schema = N }, so the comparison is the corelib's and only
		// the refusal is emitted; the maxlen:16 over-length element reject
		// (MESSAGE_SPEC §7.1) is taken at the element's LENGTH WORD and nowhere
		// else (#594), so the payload arm carries no length test at all.
		`.root_bs => { const chunk = self._takeStr(total, offset, _chunk) orelse return; sofab.arrays.placeElem([]const u8, .{ .schema = 4 }, self.alloc, &(self.m.bs), id, "", chunk) catch { self.inv = true; }; },`, // string element: strict UTF-8 inside the string bind
		`.root_bb => { const chunk = self._take(total, offset, _chunk) orelse return; sofab.arrays.placeElem([]const u8, .{ .schema = 3 }, self.alloc, &(self.m.bb), id, "", chunk) catch { self.inv = true; }; },`,    // blob element: opaque, stored verbatim
		// bounded struct: reserveElem bounds the index BEFORE it grows, and `id`
		// reaches it unincremented -- forming id + 1 in front of the bound is
		// exactly what §6.2.1 rules out.
		`.root_bp => blk: { if (!(sofab.arrays.reserveElem(M_Bp, .{ .schema = 2 }, self.alloc, &(self.m.bp), id, .{}) catch { self.inv = true; break :blk .dead; })) break :blk .dead;`,
		// and the same bound is still latched at the element's LENGTH WORD, where
		// §5.2 wants the verdict for a message truncated right after it.
		`.root_bs => { try sofab.arrays.overIndex(.{ .schema = 4 }, id); if (total > 16) return sofab.Error.InvalidMessage; },`,
		`if (v.inv) return error.InvalidMessage;`, // surfaced as INVALID
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing over-index guard %q", want)
		}
	}
	// The comparison has ONE implementation and it is not here (§6.2.1,
	// ARCHITECTURE §8): a schema count is a number the generated layer passes,
	// never a test it spells out.
	for _, gone := range []string{"id >= 4", "id >= 3", "id >= 2"} {
		if containsCode(m, gone) {
			t.Errorf("the schema index bound must ride the corelib call, not be emitted as %q:\n%s", gone, m)
		}
	}
	// The dynamic string array is bounded too, and at the same point -- what
	// differs is the bound, the category, and who compares. Its length is its
	// highest INDEX, so the receiver cap binds the index (self.lim, generator#387)
	// where a count:N binds it as INVALID; the element's own length is capped
	// beside it (§9.5, generator#385). BOTH caps are handed to a corelib call --
	// the index to placeElem, which refuses before it grows the destination,
	// the length to _takeCapped, which refuses before it buffers a byte
	// (CORELIB_PLAN §6.2.1, generator#432) -- so no guard is emitted in front of
	// either. Its bind is the string one, which decides strict UTF-8 (issue
	// #85) before the element is materialized.
	if !containsCode(m, `.root_ds => { const chunk = self._takeStrCapped(total, offset, _chunk, max_dyn_string_len) orelse return; sofab.arrays.placeElem([]const u8, .{ .receiver = max_dyn_array_count }, self.alloc, &(self.m.ds), id, "", chunk) catch { self.lim = true; }; },`) {
		t.Errorf("a dynamic wrapper array must cap its element index:\n%s", m)
	}
	// And the rule has ONE implementation (§6.2.1): with the cap passed in, the
	// generated layer must not test the index a second time.
	if containsCode(m, "id >= max_dyn_array_count") {
		t.Errorf("the receiver index cap must be the corelib's alone, not also a generated guard:\n%s", m)
	}
}

// TestZigMaxlenReject: a bounded string/blob whose wire byte length exceeds its
// schema maxlen is malformed input, rejected as INVALID (self.inv, surfaced as
// error.InvalidMessage) at the length header before the value is stored, never
// truncated (MESSAGE_SPEC §7.1). Covers a scalar string and blob, a bounded
// wrapper string element, and asserts an unbounded string carries no maxlen
// guard.
func TestZigMaxlenReject(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  m:
    payload:
      bs: { id: 0, type: string, maxlen: 8 }
      bb: { id: 1, type: blob,   maxlen: 8 }
      ws: { id: 2, type: array,  items: { type: string, maxlen: 5 } }
      us: { id: 3, type: string }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)
	for _, want := range []string{
		// Bounded scalar string and blob: over-maxlen is rejected at the LENGTH
		// WORD (fixlenBegin), so the payload arm is the bind and the store.
		`0 => { const chunk = self._takeStr(total, offset, _chunk) orelse return; self.m.bs = chunk; },`, // string: strict UTF-8 inside the bind
		`1 => { const chunk = self._take(total, offset, _chunk) orelse return; self.m.bb = chunk; },`,    // blob: opaque, verbatim
		// Bounded wrapper string element in an UNCOUNTED array: the schema-bounded
		// string bind (strict UTF-8 inside it), then the placement -- which carries
		// the array's receiver cap on the element index as an argument
		// (CORELIB_PLAN §6.2.1). The element maxlen is the length word's, not here.
		`.root_ws => { const chunk = self._takeStr(total, offset, _chunk) orelse return; sofab.arrays.placeElem([]const u8, .{ .receiver = max_dyn_array_count }, self.alloc, &(self.m.ws), id, "", chunk) catch { self.lim = true; }; },`,
		// And the bounds themselves, each compared exactly once, at its length word.
		`0 => if (total > 8) return sofab.Error.InvalidMessage,`,
		`1 => if (total > 8) return sofab.Error.InvalidMessage,`,
		`.root_ws => { if (total > 5) return sofab.Error.InvalidMessage; },`,
		// Surfaced as INVALID.
		`if (v.inv) return error.InvalidMessage;`,
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing maxlen guard %q:\n%s", want, m)
		}
	}
	// The unbounded scalar string (no maxlen, no configured limit) has no length
	// guard, but it still binds through the string bind (issue #85): invalid
	// UTF-8 is INVALID (self.inv), never lossy — applies to unbounded strings too.
	if !containsCode(m, `3 => { const chunk = self._takeStrCapped(total, offset, _chunk, max_dyn_string_len) orelse return; self.m.us = chunk; },`) {
		t.Errorf("unbounded string must store straight through (utf8-checked):\n%s", m)
	}
	// What it does carry is the receiver cap, at the target's finite default
	// (§9.5, generator#385) -- a separate bound with a separate verdict: over the
	// cap is self.lim (LimitExceeded), never self.inv.
	if !containsCode(m, "3 => { const chunk = self._takeStrCapped(total, offset, _chunk, max_dyn_string_len) orelse return;") {
		t.Errorf("unbounded string must carry the default receiver cap:\n%s", m)
	}
	// ...and no schema maxlen guard, which is what the 8 above would be.
	if containsCode(m, "3 => if (total > 8)") {
		t.Errorf("unbounded string must not carry a maxlen guard:\n%s", m)
	}
}

// TestZigNativeArrayCarriesItsLength: `maxcount: N` is a CAPACITY, never a length
// (MESSAGE_SPEC §3, documentation af536c4). The wire count M IS a compact array's
// length, so nothing that carries the length may be elided: the trailing-default
// run stays on the wire for every native element kind, with or without a
// declared count, and there is no trim helper left in the emitted code.
//
// The storage follows: a count:N field is sofab.FixedArray(T, N) -- N of inline
// capacity PLUS the length -- because a bare `[N]T` can only ever BE N long and
// so cannot express M < N. The value it encodes is `.slice()`, the elements it
// actually carries.
func TestZigNativeArrayCarriesItsLength(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  m:
    payload:
      fu:    { id: 1, type: array, maxcount: 5, items: { type: u32 } }
      fi:    { id: 2, type: array, maxcount: 5, items: { type: i32 } }
      ff:    { id: 3, type: array, maxcount: 3, items: { type: fp32 } }
      fd:    { id: 4, type: array, maxcount: 3, items: { type: fp64 } }
      fb:    { id: 5, type: array, maxcount: 4, items: { type: boolean } }
      fe:    { id: 6, type: array, maxcount: 3, items: { type: enum, enum: { RED: 0, GREEN: 1 } } }
      fbf:   { id: 7, type: array, maxcount: 3, items: { type: bitfield, bits: { a: { pos: 0 }, b: { pos: 1 } } } }
      dyn:   { id: 8, type: array, items: { type: u32 } }
      dynf:  { id: 9, type: array, items: { type: fp32 } }
      nest:  { id: 10, type: array, maxcount: 2, items: { type: array, maxcount: 4, items: { type: u32 } } }
      strs:  { id: 11, type: array, maxcount: 3, items: { type: string, maxlen: 8 } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)

	// A count:N native array of every kind writes its VALUE whole -- the wire
	// count IS the length, so no trailing run may be dropped.
	for _, want := range []string{
		"fu: sofab.FixedArray(u32, 5) = .{},",
		"try os.writeArrayUnsigned(1, self.fu.slice());",
		"try os.writeArraySigned(2, self.fi.slice());",
		"try os.writeArrayFp32(3, self.ff.slice());",
		"try os.writeArrayFp64(4, self.fd.slice());",
		// bool lowers to its 0/1 byte image over the same value slice.
		"try os.writeArrayUnsigned(5, std.mem.sliceAsBytes(self.fb.slice()));",
		"try os.writeArraySigned(6, self.fe.slice());",
		"try os.writeArrayUnsigned(7, self.fbf.slice());",
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing %q", want)
		}
	}

	// A dynamic (count-less) array is unchanged: it was never trimmed.
	for _, want := range []string{
		"try os.writeArrayUnsigned(8, self.dyn);",
		"try os.writeArrayFp32(9, self.dynf);",
	} {
		if !containsCode(m, want) {
			t.Errorf("dynamic array must write its value whole: missing %q", want)
		}
	}

	// A nested array row writes the loop variable straight through.
	if !containsCode(m, "try os.writeArrayUnsigned(@intCast(_i0), _e0);") {
		t.Error("nested array row must be written whole")
	}
	// The trailing-run trim is gone from every call site (the corelib still ships
	// sofab.arrays.trimTail; the generator simply stops calling it).
	if containsCode(m, "trimTail") {
		t.Errorf("no trailing-default-run trim may survive:\n%s", m)
	}
	// So is the fixed-count wrapper narrowing that went with it.
	for _, notWant := range []string{"_trimObjs", "_trimSlices"} {
		if containsCode(m, notWant) {
			t.Errorf("the count:N wrapper trim %q must be gone:\n%s", notWant, m)
		}
	}
}

// TestZigCountIsCapacityStorage: `maxcount: N` is a capacity, so a count:N native
// array is sofab.FixedArray(T, N) -- N of inline storage plus the length -- and
// its declared `default` stands exactly as written, never padded out to N.
//
// Decode follows: the array header clears the value (the wire count IS the
// length, §3 -- an explicitly empty array decodes to the EMPTY array, not to N
// element defaults and not to the previous value), and the element stores
// advance it. The reset is gated on the announced wire kind, so a header whose
// kind contradicts the declared element type is skipped like an unknown id and
// leaves a correctly typed earlier occurrence intact (§7.3/§7.4).
func TestZigCountIsCapacityStorage(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  m:
    payload:
      d:     { id: 1, type: array, maxcount: 5, items: { type: u32 }, default: [1, 2, 3] }
      zeros: { id: 2, type: array, maxcount: 5, items: { type: u32 }, default: [0, 0] }
      plain: { id: 3, type: array, maxcount: 5, items: { type: u32 } }
      f:     { id: 4, type: array, maxcount: 3, items: { type: fp32 }, default: [1.5] }
      e:     { id: 5, type: array, maxcount: 2, items: { type: i16 } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)

	for _, want := range []string{
		// The declared default is the VALUE, elements and length together, and only
		// the inline storage behind it is N wide. A 3-element default on maxcount:5 is
		// a 3-element array, not a 5-element one.
		"d: sofab.FixedArray(u32, 5) = .init(&.{ 1, 2, 3 }),",
		"f: sofab.FixedArray(f32, 3) = .init(&.{1.5}),",
		"zeros: sofab.FixedArray(u32, 5) = .init(&.{ 0, 0 }),",
		// No default at all: the EMPTY array, which is what a fresh count:N array
		// now is (it used to be N element defaults).
		"plain: sofab.FixedArray(u32, 5) = .{},",
		// The over-count reject stays at the count header (generator#216), now
		// followed by the clear and gated on the wire kind.
		"1 => if (kind == .unsigned) { if (count > 5) { self.inv = true; return; } self.m.d.clear(); },",
		"4 => if (kind == .fp32) { if (count > 3) { self.inv = true; return; } self.m.f.clear(); },",
		"5 => if (kind == .signed) { if (count > 2) { self.inv = true; return; } self.m.e.clear(); },",
		// The store advances the length: M elements arrive, M is the length. The
		// §7.1 width guard for the u32 element sits inside the fill guard and ahead
		// of the store, and the cast is @intCast because the value provably fits by
		// then (see TestZigDeclaredWidthIsAValidityBound).
		"1 => { if (self.afill != 0) { self.afill -= 1; if (value > 4294967295) { self.inv = true; return; } self.m.d.push(@intCast(value), &self.inv); } },",
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing %q:\n%s", want, m)
		}
	}
	// Nothing refills the tail any more: the [M, N) slots are spare capacity.
	if containsCode(m, "@splat(") {
		t.Errorf("a count:N array must not be splat-reset (that was the fill-to-N):\n%s", m)
	}
}

func TestZigDecodeLimits(t *testing.T) {
	const src = `
version: 1
messages:
  dyn:
    payload:
      s:    { id: 0, type: string }
      arr:  { id: 1, type: array, items: { type: u64 } }
      barr: { id: 2, type: array, maxcount: 100000, items: { type: i32 } }
`
	doc, err := parser.Parse([]byte(src), "dyn.yaml")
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
	gen := func(cfg map[string]any) string {
		files, err := (&Backend{}).Generate(s, cfg)
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		return string(files[0].Content)
	}

	m := gen(map[string]any{
		"max_dyn_array_count": 65536,
		"max_dyn_string_len":  4096,
		"max_dyn_blob_len":    2048, // no unbounded blob in the schema -> inert
	})
	for _, want := range []string{
		// Constants carry the configured values as-is (never raised to the
		// schema count of barr; that field is governed by its own bound).
		"const max_dyn_array_count: usize = 65536;",
		"const max_dyn_string_len: usize = 4096;",
		// Unbounded fields are guarded at the count/length header, before the
		// field's storage is taken.
		"1 => if (kind == .unsigned) { self.m.arr = sofab.arrays.allocCounted(u64, .{ .receiver = max_dyn_array_count }, self.alloc, count) catch { self.lim = true; self.an = 0; return; }; },",
		"0 => { const chunk = self._takeStrCapped(total, offset, _chunk, max_dyn_string_len) orelse return; self.m.s = chunk; },",
		// The length cap rides the corelib bind for the same reason the count cap
		// rides allocCounted: it is compared at the announced length, before a byte
		// is copied or appended, and generated code emits no test of its own
		// (CORELIB_PLAN §6.2.1, generator#432).
		"return self.acc.takeCapped(self.alloc, total, offset, chunk, false, cap) catch |e| {",
		// The string form compares the same two numbers through the corelib's
		// beginCapped, ahead of the UTF-8 verdict and the copy.
		"self.acc.beginCapped(total, cap) catch { self.lim = true; return null; };",
		// InvalidMessage (generator#100) takes precedence over LimitExceeded.
		"if (v.inv) return error.InvalidMessage;",
		"if (v.lim) return error.LimitExceeded;",
		// The schema-bounded array keeps its generator#100 guard, now behind the
		// generator#188 fill guard (a bare scalar at this array id is skipped).
		"2 => { if (self.afill != 0) { self.afill -= 1; if (value < -2147483648 or value > 2147483647) { self.inv = true; return; } self.m.barr.push(@intCast(value), &self.inv); } },",
		// The cap bounds the untrusted wire count INSIDE the allocation call --
		// allocCounted refuses above it and allocates exactly it below
		// (CORELIB_PLAN §6.2.1, ARCHITECTURE §9.5 shape A). One comparison, in
		// the corelib, on a call the decode path already made.
		"self.m.arr = sofab.arrays.allocCounted(u64, .{ .receiver = max_dyn_array_count }, self.alloc, count)",
	} {
		if !containsCode(m, want) {
			t.Errorf("limits message.zig missing %q", want)
		}
	}
	if containsCode(m, "max_dyn_blob_len") {
		t.Error("inert blob limit must not be emitted (no unbounded blob)")
	}
	// Exactly the two unbounded fields are guarded (bounded barr is not): the
	// array at allocCounted, the string length in its bind. The length cap's
	// LimitExceeded maps to lim in both bind forms, _takeCapped (blob) and
	// _takeStrCapped (string), hence three sites for two guards.
	if got := countCode(m, "self.lim = true"); got != 3 {
		t.Errorf("want exactly 3 limit-flag sites (2 guards), got %d", got)
	}
	// One implementation of the length cap, and it is not a generated comparison
	// in the payload callback (CORELIB_PLAN §6.2.1). A `total > max_dyn_*` test
	// spelled out in string()/blob() would be the second route the section
	// forbids -- and, sitting where the payload is materialized, it could only
	// ever fire AFTER the bytes it exists to refuse were already committed
	// (generator#432). The number now travels into _takeCapped instead.
	cb := m[strings.Index(m, "pub fn string("):]
	cb = cb[:strings.Index(cb, "\n    }")]
	if containsCode(cb, "total > max_dyn") {
		t.Errorf("the payload callback must not re-implement the length cap:\n%s", cb)
	}

	// No keys configured -> the target's finite DEFAULTS, not "unlimited"
	// (§9.5, generator#385). Zig is on the server tier.
	plain := gen(map[string]any{})
	for _, want := range []string{
		"const max_dyn_array_count: usize = 65536;",
		"const max_dyn_string_len: usize = 1048576;",
		"if (v.lim) return error.LimitExceeded;",
	} {
		if !containsCode(plain, want) {
			t.Errorf("default limits missing %q", want)
		}
	}
	// Liveness is still a property of the schema, not of the configuration.
	if containsCode(plain, "max_dyn_blob_len") {
		t.Error("inert blob limit must not be emitted (no unbounded blob)")
	}
	// The cap is what bounds the count, so the allocation is exact with the
	// default cap exactly as with a configured one -- and the capped reservation
	// is gone entirely (§9.5, shape A).
	if !containsCode(plain, "sofab.arrays.allocCounted(u64, .{ .receiver = max_dyn_array_count }, self.alloc, count)") || containsCode(plain, "allocCapped") {
		t.Error("no-config output must allocate the checked count exactly")
	}
}

// TestZigDecoderAsksTheStreamForItsVerdict pins issue #541: the generated Decoder
// remembers no STATUS. A refusal raised inside the corelib is terminal and the
// stream latches it (CORELIB_PLAN §5.2, §6.3), re-throwing the code it was refused
// with from every later call — so #461's copy in `st`, and the errdefer that
// mapped a refusal onto it, could only restate what the stream already held.
//
// The two generated guards are the documented exception: `v.inv` and `v.lim` are
// read AFTER `is.feed` returns, so the stream never sees those errors and cannot
// latch them. Those sticky flags are the generated latch, and finish re-tests them
// in the same order feed does — which is also what makes the whole path compile:
// Zig only semantically analyses a function something calls.
func TestZigDecoderAsksTheStreamForItsVerdict(t *testing.T) {
	m := exampleFiles(t, map[string]any{})["src/message.zig"]
	for _, want := range []string{
		// feed forwards, then reads the generated flags. No errdefer, no write.
		"            const st = try self.is.feed(chunk, &self.v);\n" +
			"            if (self.v.inv) return error.InvalidMessage;",
		"            return st;",
		// finish tests the same flags first, then asks the stream.
		"        pub fn finish(self: *Decoder) DecodeError!void {\n" +
			"            if (self.v.inv) return error.InvalidMessage;",
		"            const st = try self.is.feed(&.{}, &self.v);\n" +
			"            if (st == .incomplete) return error.IncompleteMessage;",
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing terminal-refusal shape %q", want)
		}
	}
	// Nothing remembers a status, and nothing maps a refusal onto one.
	for _, gone := range []string{
		"st: sofab.Status = .complete,",
		"self.st = .invalid;",
		"self.st = .incomplete;",
		"pub fn status(self: *const Decoder) sofab.Status {",
	} {
		if containsCode(m, gone) {
			t.Errorf("message.zig still carries the removed status latch %q (generator#541)", gone)
		}
	}
	// The removed accessor must not come back: asking the stream a second time no
	// longer compiles (corelib-zig#84).
	if containsCode(m, "self.is.status()") {
		t.Error("IStream.status() is gone (corelib-zig#84); feed's return is the only answer")
	}
}

// TestZigMetadataDocs: enum-constant descriptions, bitfield-flag descriptions
// with a default note, and a deprecated field's `///` note all reach the
// generated source as clean Zig doc comments (Zig has no native deprecation
// attribute, so the doc line is the only marker).
func TestZigMetadataDocs(t *testing.T) {
	const src = `
version: 1

$defs:
  enum:
    Mode:
      Off:    { value: 0, description: "Node is powered down." }
      Active: { value: 1, description: "Node is sampling and transmitting." }
  bitfield:
    StatusFlags:
      ready:      { pos: 0, default: true, description: "Node has completed initialization." }
      overheated: { pos: 1, description: "Core temperature exceeded the safe threshold." }

messages:
  Telemetry:
    payload:
      legacyId: { id: 0, type: u32, description: "Old identifier retained for backward compatibility.", deprecated: true }
      mode:     { id: 1, type: enum, enum: { $ref: "#/$defs/enum/Mode" } }
      status:   { id: 2, type: bitfield, bits: { $ref: "#/$defs/bitfield/StatusFlags" } }
`
	doc, err := parser.Parse([]byte(src), "meta.yaml")
	if err != nil {
		t.Fatal(err)
	}
	doc.Resolve()
	s, err := model.Build(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := analysis.Analyze(s); err != nil {
		t.Fatal(err)
	}
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)
	for _, want := range []string{
		// Enum-constant descriptions.
		"/// Node is powered down.",
		"/// Node is sampling and transmitting.",
		// Bitfield-flag description; a flag with a default carries the note,
		// one without does not.
		"/// Node has completed initialization. (default: true)",
		"/// Core temperature exceeded the safe threshold.",
		// Deprecated field: description kept, plus the `///` deprecation note.
		"/// Old identifier retained for backward compatibility.",
		"/// Deprecated.",
	} {
		if !containsCode(m, want) {
			t.Errorf("metadata message.zig missing %q", want)
		}
	}
	// A flag without a default must NOT get a default note.
	if containsCode(m, "safe threshold. (default:") {
		t.Error("flag without a default must not carry a (default: ...) note")
	}
}

func TestZigProjectMode(t *testing.T) {
	files := exampleFiles(t, map[string]any{"emit": "project"})
	for _, path := range []string{"src/message.zig", "src/main.zig", "build.zig", "build.zig.zon", "README.md"} {
		if files[path] == "" {
			t.Errorf("project mode missing %s", path)
		}
	}
	if !containsCode(files["build.zig.zon"], "${SOFAB_ZIG_CORELIB}") {
		t.Error("build.zig.zon must carry the corelib path placeholder")
	}
	if !containsCode(files["build.zig.zon"], ".name = .sofabuffers_generated") {
		t.Error("build.zig.zon must pin the fixed package name (its fingerprint depends on it)")
	}
	h := files["src/main.zig"]
	for _, want := range []string{
		"fromJson_Myfirstmessage(alloc, v)",
		"toJson_Myfirstmessage(&obj, out)",
		".number_string => |s| return std.fmt.parseInt(u64, s, 10) catch 0,", // u64 > 2^53 stays exact
		"std.json.Stringify.encodeJsonString",
		// The chunked decode surface (generator#456): the same raw wire bytes
		// `decode` takes, fed ONE BYTE PER feed by default (the chunk size is an argument), so every position inside every
		// skipped payload becomes a suspend/resume boundary. It prints what
		// `decode` prints, and the conformance runner replays the shared vectors
		// through both and compares.
		"std.mem.eql(u8, mode, \"streamdecode\")",
		"var dec = message.Myfirstmessage.decoder(&obj, alloc);",
		"_ = dec.feed(input[off..@min(off + step, input.len)]) catch |e| {",
		// The refusal path is the half a passing suite cannot otherwise see: a
		// reject vector exits non-zero either way, so the harness names what
		// FINISH answered after the refusal and run.sh greps for it
		// (generator#541). `catch` here also forces semantic analysis of that
		// path, which Zig performs only for code something reaches -- and `try`
		// would have left it to a caller that never reads it.
		"                    var fin: []const u8 = \"RETURNED\";",
		"                    dec.finish() catch |fe| { fin = @errorName(fe); };",
		"                    std.debug.print(\"decode error: {s} [finish={s}]\\n\",",
		"            dec.finish() catch |e| {",
	} {
		if !containsCode(h, want) {
			t.Errorf("main.zig missing %q", want)
		}
	}
	// The remembered status and its per-byte agreement check are gone with it.
	for _, gone := range []string{
		"if (dec.status() != fed) return error.StatusDisagreesWithFeed;",
		"[status=",
	} {
		if containsCode(h, gone) {
			t.Errorf("main.zig still carries the retired status-latch shape %q (generator#541)", gone)
		}
	}
	// Sources mode emits no project scaffolding.
	src := exampleFiles(t, map[string]any{})
	if len(src) != 1 {
		t.Errorf("sources mode should emit only src/message.zig, got %d files", len(src))
	}
}

func TestZigKeywordEscaping(t *testing.T) {
	b, err := os.ReadFile("../../tests/matrix/corpus/defs/keywords.yaml")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parser.Parse(b, "keywords.yaml")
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
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)
	for _, want := range []string{
		"@\"const\": u32 = 0,", // Zig keyword -> quoted identifier
		"@\"fn\": u32 = 0,",
		"@\"switch\": u32 = 0,",
		"type: u32 = 0,", // primitive-type names are legal field names
	} {
		if !containsCode(m, want) {
			t.Errorf("keywords message.zig missing %q", want)
		}
	}
}

// The words that are NOT Zig keywords in field position, although they read
// like reserved ones. Quoting them would fail a user's `zig fmt --check`, since
// zig fmt strips a quote that is not needed -- and the corpus cannot carry this
// case, because `true` and `null` are reserved words in other targets
// (keywords.yaml is generated for all of them). Hence a unit test here.
func TestZigNonKeywordsAreNotQuoted(t *testing.T) {
	names := []string{"true", "false", "null", "undefined", "usingnamespace", "async", "await"}
	src := "version: 1\nmessages:\n  m:\n    payload:\n"
	for i, n := range names {
		// Quoted in the YAML: `true`, `false` and `null` are YAML scalars, so
		// an unquoted key would not even reach the schema as a name.
		src += fmt.Sprintf("      %q: { id: %d, type: u32 }\n", n, i)
	}
	files, err := (&Backend{}).Generate(buildSchema(t, src), map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)
	for _, n := range names {
		if !containsCode(m, n+": u32 = 0,") {
			t.Errorf("field %q is not emitted as a plain identifier", n)
		}
		if containsCode(m, `@"`+n+`"`) {
			t.Errorf("field %q is quoted; zig fmt strips an unnecessary @\"...\" and a user's `zig fmt --check` then fails", n)
		}
	}
}

// A bitfield that declares no flag is legal (its width is u8) and its constant
// holder has no member; `zig fmt` writes that empty container on one line.
func TestZigFlaglessBitfieldIsFormatterClean(t *testing.T) {
	files, err := (&Backend{}).Generate(buildSchema(t,
		"version: 1\nmessages: { M: { payload: { a: { id: 0, type: bitfield, bits: {} } } } }\n"), map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := files[0].Content
	if !strings.Contains(string(m), "pub const M_A = struct {};\n") {
		t.Errorf("the flag-less bitfield holder is not the one-line empty container zig fmt writes:\n%s", m)
	}
	zig, err := exec.LookPath("zig")
	if err != nil {
		t.Skip("zig not found")
	}
	path := filepath.Join(t.TempDir(), "message.zig")
	if err := os.WriteFile(path, m, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(zig, "fmt", "--check", path).CombinedOutput(); err != nil {
		t.Fatalf("zig fmt --check rejects the generated file: %v\n%s", err, out)
	}
}

func TestZigDeterministic(t *testing.T) {
	a := exampleFiles(t, map[string]any{"emit": "project"})
	b := exampleFiles(t, map[string]any{"emit": "project"})
	for path, content := range a {
		if b[path] != content {
			t.Fatalf("Zig generation not deterministic (%s)", path)
		}
	}
}

// TestZigArrayAtScalarSkip: an ARRAY header delivered to a SCALAR-declared field
// id is a wire-type contradiction and must be skipped like an unknown id
// (MESSAGE_SPEC §7.3, issue #183 for integers, #193 for fp). corelib-zig streams
// integer elements through the very unsigned()/signed() callbacks a lone scalar
// uses, so the id dispatch alone cannot tell them apart; arrayBegin arms `askip`
// with the announced count and the scalar callbacks discard exactly that many. A
// declared array of the matching element kind disarms it — and a message with no
// native array at all still emits arrayBegin purely to arm the guard, with `_` for
// the unused id, which Zig requires. Float elements arrive at fp32Run()/fp64Run(),
// which no scalar shares, so they arm nothing.
func TestZigArrayAtScalarSkip(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  m:
    payload:
      u:  { id: 0, type: u8 }
      i:  { id: 1, type: i32 }
      ua: { id: 2, type: array, maxcount: 4, items: { type: u32 } }
      ia: { id: 3, type: array, maxcount: 4, items: { type: i32 } }
      fa: { id: 4, type: array, maxcount: 4, items: { type: fp32 } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)
	for _, want := range []string{
		"askip: usize = 0,", // the discard counter
		"if (self.askip > 0) { self.askip -= 1; return; }",
		"pub fn arrayBegin(self: *_M__Visitor, id: sofab.Id, kind: sofab.ArrayKind, count: usize) void {",
		"self.askip = switch (kind) {",
		"            .unsigned => switch (self.cur) {",
		"            .fp32, .fp64 => 0,",
		"                    2 => 0,", // declared u32 array disarms under .unsigned/.signed
		"                    3 => 0,", // declared i32 array disarms
		"                    else => count,",
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing §7.3 array-at-scalar guard %q:\n%s", want, m)
		}
	}
	// The guard sits in every callback a scalar shares with array elements:
	// unsigned() and signed().
	if n := countCode(m, "if (self.askip > 0) { self.askip -= 1; return; }"); n != 2 {
		t.Errorf("want the §7.3 guard in unsigned() and signed(), got %d", n)
	}

	// A message with no native array still needs the guard (corelib-zig can
	// deliver an array header at any id), and Zig rejects an unused parameter, so
	// arrayBegin takes `_` for the id it never switches on.
	sc := buildSchema(t, `
version: 1
messages:
  m: { payload: { u: { id: 0, type: u8 } } }
`)
	scf, err := (&Backend{}).Generate(sc, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	scalarOnly := string(scf[0].Content)
	if !containsCode(scalarOnly, "pub fn arrayBegin(self: *_M__Visitor, _: sofab.Id, kind: sofab.ArrayKind, count: usize) void {") {
		t.Errorf("scalar-only message.zig must emit arrayBegin with an unused id:\n%s", scalarOnly)
	}
}

// TestZigFixlenArrayKindBySubtype: a fixlen array's `count` word precedes its
// `fixlen_word`, so a receiver cannot know whether the array that arrived IS the
// declared field's value until the element subtype is in hand. CORELIB_PLAN §4.8
// therefore fires arrayBegin past the fixlen_word and reports the SUBTYPE —
// ArrayKind is {unsigned = 0, signed = 1, fp32 = 2, fp64 = 3}, the collapsed
// `fixlen` member is gone (generator#259 / Crucible F-0042).
//
// What the generated arms must do with that:
//
//   - a declared fp32[N] is stored ONLY by fp32Run(), a declared fp64[N] ONLY by
//     fp64Run();
//   - the schema `count > N` bound sits INSIDE the kind test, so an fp64 header
//     at the fp32 slot is never measured against the fp32 field's N. Bounding
//     first would turn a skippable wire-type contradiction (§7.3) into INVALID;
//   - under the non-matching kind the run matches no arm, so the elements are
//     discarded, and the declared field is not sized, cleared or otherwise touched — a correctly typed earlier
//     occurrence survives (§7.4).
func TestZigFixlenArrayKindBySubtype(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  m:
    payload:
      s32: { id: 0, type: fp32 }
      s64: { id: 1, type: fp64 }
      a32: { id: 2, type: array, maxcount: 5, items: { type: fp32 } }
      a64: { id: 3, type: array, maxcount: 7, items: { type: fp64 } }
      au:  { id: 4, type: array, maxcount: 3, items: { type: u32 } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)

	for _, want := range []string{
		// The bound lives behind the kind test, keyed by the field's OWN subtype.
		"2 => if (kind == .fp32) { if (count > 5) { self.inv = true; return; } self.m.a32.clear(); },",
		"3 => if (kind == .fp64) { if (count > 7) { self.inv = true; return; } self.m.a64.clear(); },",
		// Integer arrays are untouched by all of this: there is no second word on
		// that path, so .unsigned/.signed stay one prong.
		"4 => if (kind == .unsigned) { if (count > 3) { self.inv = true; return; } self.m.au.clear(); },",
		// Three prongs cover all four ArrayKind members, so no else prong (Zig
		// rejects an unreachable one).
		"        self.askip = switch (kind) {",
		"        self.afill = switch (kind) {",
		"            .unsigned => switch (self.cur) {",
		"            .fp32, .fp64 => 0,",
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing %q:\n%s", want, m)
		}
	}
	// The collapsed kind is gone from the emitted code entirely.
	if containsCode(m, ".fixlen") {
		t.Errorf("ArrayKind.fixlen no longer exists in corelib-zig; emitted code must not name it:\n%s", m)
	}

	// The four float callbacks each store their own id and nothing else.
	for _, tc := range []struct{ from, to, want string }{
		{"pub fn fp32(self: *_M__Visitor, id: sofab.Id, value: f32) void {", "pub fn fp32Run", "0 => self.m.s32 = value,"},
		{"pub fn fp32Run(self: *_M__Visitor, id: sofab.Id, run: []const [4]u8) void {", "pub fn fp64(", "2 => self.m.a32.pushRun(run, &self.inv),"},
		{"pub fn fp64(self: *_M__Visitor, id: sofab.Id, value: f64) void {", "pub fn fp64Run", "1 => self.m.s64 = value,"},
		{"pub fn fp64Run(self: *_M__Visitor, id: sofab.Id, run: []const [8]u8) void {", "pub fn arrayBegin", "3 => self.m.a64.pushRun(run, &self.inv),"},
	} {
		body := between(t, m, tc.from, tc.to)
		if !containsCode(body, tc.want) {
			t.Errorf("%s must hold %q:\n%s", tc.from, tc.want, body)
		}
		if n := strings.Count(body, "self.m."); n != 1 {
			t.Errorf("%s must store one field, not %d:\n%s", tc.from, n, body)
		}
	}
}

// TestZigFloatRunWithoutArrayField: a message with a float scalar and no float
// array still declares the run callback, with an empty body. Without it the
// corelib hands array elements to the scalar callback, which would store an array
// that arrives at the scalar's id (§7.3). The module refuses to compile against a
// corelib that has no runs, and a schema without floats asks for nothing.
func TestZigFloatRunWithoutArrayField(t *testing.T) {
	gen := func(fields string) string {
		t.Helper()
		files, err := (&Backend{}).Generate(buildSchema(t, "\nversion: 1\nmessages:\n  m: { payload: { "+fields+" } }\n"), map[string]any{})
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		return string(files[0].Content)
	}
	m := gen("d: { id: 0, type: fp64 }")
	for _, want := range []string{
		"pub fn fp64Run(_: *_M__Visitor, _: sofab.Id, _: []const [8]u8) void {}",
		"_ = sofab.arrays.putRun;",
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing %q:\n%s", want, m)
		}
	}
	for _, notWant := range []string{"fp32", "askip", "afill"} {
		if strings.Contains(m, notWant) {
			t.Errorf("message.zig must not emit %q:\n%s", notWant, m)
		}
	}
	if m := gen("u: { id: 0, type: u8 }"); strings.Contains(m, "putRun") || strings.Contains(m, "fp64Run") {
		t.Errorf("a schema without floats must not mention runs:\n%s", m)
	}
}

// between returns the slice of s strictly between the first occurrence of from
// and the first occurrence of to after it, failing the test if either is absent.
func between(t *testing.T, s, from, to string) string {
	t.Helper()
	i := strings.Index(s, from)
	if i < 0 {
		t.Fatalf("missing %q in:\n%s", from, s)
	}
	rest := s[i+len(from):]
	j := strings.Index(rest, to)
	if j < 0 {
		t.Fatalf("missing %q after %q in:\n%s", to, from, s)
	}
	return rest[:j]
}

// TestZigLazySequenceFraming: MESSAGE_SPEC §2 omits a sequence-typed FIELD whose
// value equals its declared default; a wrapper-array ELEMENT follows the same
// rule POSITIONALLY — the interior is sparse (an all-default element is not
// framed and leaves an id gap), the LAST element is always written, as an empty
// frame if that is all it is. All of it rests on corelib-zig's hold-back
// framing: every sequence opens with writeSequenceBeginLazy and the CLOSER
// decides whether a contentless one survives — writeSequenceEnd drops it,
// writeSequenceEndKeep forces it onto the wire.
//
// The classification under test:
//
//	struct/union FIELD                       -> writeSequenceEnd
//	wrapper array FIELD (depth 0)            -> writeSequenceEnd
//	wrapper-array ELEMENT (struct/union)     -> Keep at the last index, End before
//	wrapper-array ELEMENT (nested array row) -> Keep at the last index, End before
//
// Getting a FIELD wrong costs two bytes; getting an ELEMENT wrong changes the
// decoded array LENGTH, so the element frames are the load-bearing assertions.
// The element choice is made from the position in the VALUE, at run time — the
// schema cannot answer it, which is why it is an emitted `if`, not a constant.
func TestZigLazySequenceFraming(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  m:
    payload:
      s:    { id: 1, type: array, items: { type: string } }
      b:    { id: 2, type: array, items: { type: blob } }
      st:   { id: 3, type: array, items: { type: struct, fields: { a: { id: 0, type: u8 } } } }
      nest: { id: 4, type: array, items: { type: array, items: { type: string } } }
      nst:  { id: 5, type: array, items: { type: array, items: { type: struct, fields: { a: { id: 0, type: u8 } } } } }
      mat:  { id: 6, type: array, maxcount: 4, items: { type: array, maxcount: 4, items: { type: u32 } } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)

	// Every sequence opens lazily: the eager begin no longer exists in the corelib.
	if containsCode(m, "os.writeSequenceBegin(") {
		t.Error("eager writeSequenceBegin must not be emitted any more")
	}
	// 6 field wrappers + 4 element frames (st, nest row, nst row, nst struct); a
	// native `mat` row has no frame of its own.
	if n := countCode(m, "os.writeSequenceBeginLazy("); n != 10 {
		t.Errorf("want 10 lazy sequence opens, got %d:\n%s", n, m)
	}

	for _, want := range []string{
		// FIELD wrappers, one per array field: closed with the dropping end, so an
		// empty array is omitted and absence reconstructs it. A leaf element is
		// omitted in the interior when it equals the element default, and written
		// at the last index whatever its value.
		"try os.writeSequenceBeginLazy(1);\n        for (self.s, 0..) |_e0, _i0| {\n            if (_e0.len != 0 or _i0 == self.s.len - 1) try os.writeString(@intCast(_i0), _e0);\n        }\n        try os.writeSequenceEnd();",
		"try os.writeSequenceBeginLazy(2);\n        for (self.b, 0..) |_e0, _i0| {\n            if (_e0.len != 0 or _i0 == self.b.len - 1) try os.writeBlob(@intCast(_i0), _e0);\n        }\n        try os.writeSequenceEnd();",
		// A struct ELEMENT takes the SAME rule through its closer: the keeping one
		// at the last index, the dropping one (an id gap) in the interior.
		"            try os.writeSequenceBeginLazy(@intCast(_i0));\n            try _e0.serialize(os);\n            if (_i0 == self.st.len - 1) {\n                try os.writeSequenceEndKeep();\n            } else {\n                try os.writeSequenceEnd();\n            }\n        }\n        try os.writeSequenceEnd();",
		// A wrapper nested row is an ELEMENT too, with its own frame and the same
		// positional closer; the field wrapper around the rows still drops.
		"try os.writeSequenceBeginLazy(4);\n        for (self.nest, 0..) |_e0, _i0| {\n            try os.writeSequenceBeginLazy(@intCast(_i0));",
		"                if (_e1.len != 0 or _i1 == _e0.len - 1) try os.writeString(@intCast(_i1), _e1);\n            }\n            if (_i0 == self.nest.len - 1) {\n                try os.writeSequenceEndKeep();\n            } else {\n                try os.writeSequenceEnd();\n            }\n        }\n        try os.writeSequenceEnd();",
		// Array of arrays of structs: the rule applies independently at both depths.
		"                try os.writeSequenceBeginLazy(@intCast(_i1));\n                try _e1.serialize(os);\n                if (_i1 == _e0.len - 1) {\n                    try os.writeSequenceEndKeep();\n                } else {\n                    try os.writeSequenceEnd();\n                }\n            }\n            if (_i0 == self.nst.len - 1) {",
		// A NATIVE row has no frame of its own, so the rule lands on the write: an
		// interior empty row is not written at all, the last one always is.
		"        for (self.mat, 0..) |_e0, _i0| {\n            if (_e0.len != 0 or _i0 == self.mat.len - 1) {\n                if (_e0.len > 4) return error.InvalidArgument;\n                try os.writeArrayUnsigned(@intCast(_i0), _e0);\n            }\n        }",
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing lazy-framing shape %q:\n%s", want, m)
		}
	}

	// One keeping closer per wrapper-array ELEMENT site (st, nest row, nst row,
	// nst struct), and one dropping closer per element site PLUS one per array
	// FIELD wrapper -- the element sites now emit both arms of the positional
	// choice. ("...EndKeep();" is not a substring of "...End();".)
	if n := countCode(m, "os.writeSequenceEndKeep();"); n != 4 {
		t.Errorf("want 4 keeping closers (one per wrapper-array element site), got %d", n)
	}
	if n := countCode(m, "os.writeSequenceEnd();"); n != 10 {
		t.Errorf("want 10 dropping closers (6 field wrappers + 4 element interiors), got %d", n)
	}

	// A struct/union FIELD is a sequence too: lazily opened, dropping closer.
	sf := buildSchema(t, `
version: 1
messages:
  m:
    payload:
      inner: { id: 1, type: struct, fields: { a: { id: 0, type: u8 } } }
`)
	sff, err := (&Backend{}).Generate(sf, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	sm := string(sff[0].Content)
	if !containsCode(sm, "try os.writeSequenceBeginLazy(1);\n        try self.inner.serialize(os);\n        try os.writeSequenceEnd();") {
		t.Errorf("a struct FIELD must be opened lazily and closed with the dropping end:\n%s", sm)
	}
	if containsCode(sm, "writeSequenceEndKeep") {
		t.Error("a struct FIELD must not keep an all-default frame")
	}
}

// One sparse rule for both element kinds, with or without a declared `maxcount`
// (MESSAGE_SPEC §2, documentation af536c4): the element loop runs over every
// element the value holds -- no trailing run is narrowed away, because the
// highest wrapper id IS the array's last index (§5.1) -- and what the INTERIOR
// may drop is the value that is indistinguishable from absence.
func TestZigWrapperArrayIsInteriorSparse(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  vec:
    payload:
      fixed:   { id: 0, type: array, maxcount: 5, items: { type: struct, fields: { k: { id: 0, type: u32 } } } }
      dynamic: { id: 1, type: array, items: { type: struct, fields: { k: { id: 0, type: u32 } } } }
      fstrs:   { id: 2, type: array, maxcount: 3, items: { type: string, maxlen: 8 } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)

	// Both arrays loop over the value itself: a `maxcount: N` is a capacity, so it
	// narrows nothing.
	for _, want := range []string{
		"for (self.fixed, 0..) |*_e0, _i0| {",
		"for (self.dynamic, 0..) |*_e0, _i0| {",
		"for (self.fstrs, 0..) |_e0, _i0| {",
	} {
		if !containsCode(m, want) {
			t.Errorf("the element loop must run over the whole value: missing %q:\n%s", want, m)
		}
	}
	// The count:N struct array's closer is positional, exactly like the dynamic
	// one's: dropped in the interior (an id gap), kept at the last index.
	if !containsCode(m, "            try os.writeSequenceBeginLazy(@intCast(_i0));\n            try _e0.serialize(os);\n            if (_i0 == self.fixed.len - 1) {\n                try os.writeSequenceEndKeep();\n            } else {\n                try os.writeSequenceEnd();\n            }\n") {
		t.Errorf("a count:N struct element must take the positional closer:\n%s", m)
	}
	// A count:N string element gets the same last-index escape as a dynamic one.
	if !containsCode(m, "if (_e0.len != 0 or _i0 == self.fstrs.len - 1) try os.writeString(@intCast(_i0), _e0);") {
		t.Errorf("a count:N string element must keep the last-index write:\n%s", m)
	}

	// isDefault is the exact negation of what marshal writes. The writer emits a
	// child for every element it holds (the last one whatever its value), so "no
	// child is written" is exactly "the array is empty" -- for either kind, with
	// or without a count. The two cannot drift apart any more.
	for _, want := range []string{
		"if (self.fixed.len != 0) return false;",
		"if (self.dynamic.len != 0) return false;",
		"if (self.fstrs.len != 0) return false;",
	} {
		if !containsCode(m, want) {
			t.Errorf("isDefault must test emptiness alone: missing %q:\n%s", want, m)
		}
	}
	// The element predicate itself: the explicit form of the "no child was
	// written" test the lazy framing only encodes implicitly for a FIELD.
	if !containsCode(m, "pub fn isDefault(self: *const Vec_Fixed) bool {\n        if (self.k != 0) return false;\n        return true;\n    }") {
		t.Errorf("every struct type must carry the all-default predicate:\n%s", m)
	}
}

// generator#247: a wrapper array's element id IS the array index (§5.1), so an
// element is PLACED at dest[id] after gap-filling -- never appended. Appending
// shortened the array by the size of any interior id gap and decoded a REOPENED
// id as a second element instead of merging into the first (§7.4). The leaf
// string/blob path next to it (sofab.arrays.setElem) always got this right.
//
// Nothing is filled in on the way out: the highest present id + 1 IS the decoded
// length (§5.1), and a declared `maxcount: N` is a capacity that bounds the ids and
// adds no elements (§3).
// generator#523: a repeated WRAPPER ROW id REPLACES the row (MESSAGE_SPEC §7.4).
//
// §7.4 has two halves and this backend emits ONE arm for both kinds of element
// that open a scope, because placement-at-id is what they have in common. The
// reset is what they do not: an element that is itself an ARRAY is the replacing
// kind -- the wrapper *is* the value of its field, so a later occurrence of the
// element id discards the earlier one -- while a re-opened STRUCT element
// continues its scope and merges, retaining children whose ids do not recur.
//
// The growth default-fills only UP TO the index, so before the fix a re-opened
// row found the previous occurrence's elements still in place and wrote on top of
// them. Measured on `matstr: array<array<string>>` carrying element id 0 twice --
// ["a","z"] then ["y"] -- as [["y", "z"]] where §7.4 wants [["y"]], and one level
// down on array<array<array<u32>>> as [[[9], [3, 4]]] where it wants [[[9]]].
//
// The whole arm is asserted, so the ORDER is pinned with it: the reset may only
// follow the reservation -- which refuses an over-index element before it grows,
// so a refused element id cannot wipe a valid earlier row (the §7.3 interaction
// that turns a loud failure into silent data loss) and the slot it writes to
// exists.
func TestZigRepeatedWrapperRowIdReplaces(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  vec:
    payload:
      matstr: { id: 0, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: string, maxlen: 8 } } }
      objs:   { id: 1, type: array, maxcount: 2, items: { type: struct, fields: { k: { id: 0, type: u32 } } } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)

	// The WRAPPER row: reserve (which rejects, then grows), record the index,
	// then clear the row.
	want := "                if (!(sofab.arrays.reserveElem([]const []const u8, .{ .schema = 2 }, self.alloc, &(self.m.matstr), id, &.{}) catch { self.inv = true; break :blk .dead; })) break :blk .dead;\n" +
		"                self.ei_root_matstr = id;\n" +
		"                sofab.arrays.at(self.m.matstr, @as(usize, id)).* = &.{};\n" +
		"                break :blk .root_matstr_e;"
	if !containsCode(m, want) {
		t.Errorf("a wrapper row must be RESET on open, after the reject and the grow:\n%s", m)
	}

	// The MERGING half, from the same arm one field over: a struct element is
	// placed and descended into, and nothing else. A backend that reset every
	// re-opened element id would zero the fields the second opening does not
	// mention, which is the other half of §7.4 broken.
	if !containsCode(m, "                self.ei_root_objs = id;\n                break :blk .root_objs_e;") {
		t.Errorf("a struct element must be placed and descended into, nothing more:\n%s", m)
	}
	if containsCode(m, "sofab.arrays.at(self.m.objs, @as(usize, id)).* =") {
		t.Errorf("a re-opened struct element MERGES (§7.4) and must not be reset:\n%s", m)
	}
}

func TestZigWrapperElementsArePlacedByID(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  vec:
    payload:
      objs: { id: 0, type: array, maxcount: 4, items: { type: struct, fields: { k: { id: 0, type: u32 } } } }
      dyn:  { id: 1, type: array, items: { type: struct, fields: { k: { id: 0, type: u32 } } } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)

	for _, want := range []string{
		// placement, not append -- and the gap-fill that precedes it
		"                if (!(sofab.arrays.reserveElem(Vec_Objs, .{ .schema = 4 }, self.alloc, &(self.m.objs), id, .{}) catch { self.inv = true; break :blk .dead; })) break :blk .dead;\n                self.ei_root_objs = id;\n                break :blk .root_objs_e;",
		// the child stores address that element, never the last appended one
		"sofab.arrays.at(self.m.objs, self.ei_root_objs).k = @intCast(value); },",
		// the schema bound still rejects an out-of-range element id, which also
		// bounds the gap-fill above -- it rides the reservation as a comptime
		// .{ .schema = 4 } and is decided before `id + 1` is ever formed
		// (CORELIB_PLAN §6.2.1), which is why the call takes `id` itself
		"self.alloc, &(self.m.objs), id, .{})",
		// the unbounded twin takes the other category, at the same position
		"sofab.arrays.reserveElem(Vec_Dyn, .{ .receiver = max_dyn_array_count }, self.alloc, &(self.m.dyn), id, .{})",
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing %q:\n%s", want, m)
		}
	}
	// The defect this replaced: appending ignored the id entirely.
	if containsCode(m, "self.m.objs.len + 1") || containsCode(m, "sofab.arrays.last(self.m.objs)") {
		t.Errorf("a wrapper element must not be appended id-blind:\n%s", m)
	}
	// No fill-to-N survives, for either kind: `maxcount` never adds elements.
	if containsCode(m, "&(self.m.objs), 4") || containsCode(m, "=> _ = sofab.arrays.reserveElem") {
		t.Errorf("a count:N wrapper array must not be default-filled to N:\n%s", m)
	}
}

// TestZigMatrixRowsArePlacedByID: an array whose elements are NATIVE arrays
// collected its rows through arrayBegin, which appended one per header and
// ignored the element id. That was unreachable while every row was framed; §2's
// interior-sparse rule makes an omitted all-default (empty) row reachable, and an
// appending collector then shifts every later row down by one. Rows are placed at
// out[id] like every other element kind, bounded by the outer array's `maxcount`.
func TestZigMatrixRowsArePlacedByID(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  vec:
    payload:
      mat: { id: 0, type: array, maxcount: 4, items: { type: array, maxcount: 4, items: { type: u32 } } }
      dyn: { id: 1, type: array, items: { type: array, items: { type: fp32 } } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)

	for _, want := range []string{
		// The row is placed at its element id, after the gap-fill, and the index is
		// recorded so the element stores address THAT row.
		// One call: the row INDEX is bounded, then the row's own COUNT, then the
		// outer slice grows to id + 1 and the row is sized at exactly that count.
		// The order is normative and it is now the corelib's (CORELIB_PLAN §7.2
		// item 8); what stays here is the refusal and the index register.
		".root_mat => if (kind == .unsigned) { sofab.arrays.reserveRow(u32, .{ .schema = 4 }, .{ .schema = 4 }, self.alloc, &(self.m.mat), id, count) catch { self.inv = true; self.an = 0; return; }; self.ei_root_mat = id; },",
		// the unbounded twin: the same call, both bounds in the other category,
		// so the refusal is LimitExceeded and never INVALID (§6.2.1)
		".root_dyn => if (kind == .fp32) { sofab.arrays.reserveRunRow(f32, .{ .receiver = max_dyn_array_count }, .{ .receiver = max_dyn_array_count }, self.alloc, &(self.m.dyn), id, count) catch { self.lim = true; self.an = 0; return; }; self.ei_root_dyn = id; },",
		"self.ei_root_mat < self.m.mat.len) sofab.arrays.putGrowing(sofab.arrays.at(self.m.mat, self.ei_root_mat), self.alloc, &self.ai, self.an,",
		// The fp row takes whole runs, and is allocated by the first one.
		"if (self.ei_root_dyn < self.m.dyn.len) sofab.arrays.putRun(f32, sofab.arrays.at(self.m.dyn, self.ei_root_dyn), self.alloc, self.an, run)",
		// The index registers exist, one per collecting frame.
		"    ei_root_mat: usize = 0,",
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing %q:\n%s", want, m)
		}
	}
	// The defect: appending at the end of the outer slice, id unread.
	if containsCode(m, "self.m.mat.len + 1") || containsCode(m, "sofab.arrays.last(self.m.mat)") {
		t.Errorf("a matrix row must not be appended id-blind:\n%s", m)
	}
}

// A `maxcount: N` array is not materialized to N elements anywhere: `maxcount` is a
// capacity, not a length (MESSAGE_SPEC §3), so a fresh one -- native or wrapper
// -- is the EMPTY array. It used to be N element defaults, to match a
// fixed-length reading of `maxcount` that the spec no longer takes.
func TestZigCountNArrayIsNotMaterialized(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  vec:
    payload:
      strs:  { id: 0, type: array, maxcount: 3, items: { type: string, maxlen: 8 } }
      blobs: { id: 1, type: array, maxcount: 2, items: { type: blob, maxlen: 4 } }
      objs:  { id: 2, type: array, maxcount: 2, items: { type: struct, fields: { k: { id: 0, type: u32 } } } }
      rows:  { id: 3, type: array, maxcount: 2, items: { type: array, maxcount: 2, items: { type: string, maxlen: 4 } } }
      nums:  { id: 4, type: array, maxcount: 3, items: { type: u32 } }
      dstrs: { id: 5, type: array, items: { type: string, maxlen: 8 } }
      dobjs: { id: 6, type: array, items: { type: struct, fields: { k: { id: 0, type: u32 } } } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)

	for _, want := range []string{
		// A count:N wrapper array is the empty slice, exactly like a count-less one.
		`    strs: []const []const u8 = &.{},`,
		`    blobs: []const []const u8 = &.{},`,
		"    objs: []const Vec_Objs = &.{},",
		"    rows: []const []const []const u8 = &.{},",
		"    dstrs: []const []const u8 = &.{},",
		"    dobjs: []const Vec_Dobjs = &.{},",
		// The native twin agrees: N of inline capacity, length 0.
		"    nums: sofab.FixedArray(u32, 3) = .{},",
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing %q:\n%s", want, m)
		}
	}
	// The `**` repetition literal was the materialization; it must be gone.
	if containsCode(m, "** 3)") || containsCode(m, "** 2)") {
		t.Errorf("no count:N array may be materialized to N element defaults:\n%s", m)
	}

	// sequenceBegin still resets the field first: an explicit empty wrapper must
	// override a non-empty value (§7.4, the array wrapper is REPLACED whole).
	for _, want := range []string{
		"0 => blk: { self.m.strs = &.{}; break :blk .root_strs; },",
		"2 => blk: { self.m.objs = &.{}; break :blk .root_objs; },",
		"3 => blk: { self.m.rows = &.{}; break :blk .root_rows; },",
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing the sequenceBegin reset %q:\n%s", want, m)
		}
	}
}

// The LAST element of a wrapper array is always written, whatever its value, and
// with or without a declared `maxcount` (MESSAGE_SPEC §2, documentation af536c4).
// An array recovers its length as highest-present-id + 1 (§5.1), so the element
// at the highest index is the only one whose PRESENCE carries the length:
// dropping it encodes ["a", ""] exactly like ["a"] and decodes one element short.
// A `maxcount: N` is no exemption -- N is a capacity and can never restore an
// elided tail.
func TestZigArrayAlwaysWritesLastElement(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  vec:
    payload:
      dynstr:   { id: 0, type: array, items: { type: string, maxlen: 8 } }
      dynblob:  { id: 1, type: array, items: { type: blob, maxlen: 8 } }
      fixedstr: { id: 2, type: array, maxcount: 3, items: { type: string, maxlen: 8 } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)

	for _, want := range []string{
		"for (self.dynstr, 0..) |_e0, _i0| {\n            if (_e0.len > 8) return error.InvalidArgument;\n            if (_e0.len != 0 or _i0 == self.dynstr.len - 1) try os.writeString(@intCast(_i0), _e0);",
		"for (self.dynblob, 0..) |_e0, _i0| {\n            if (_e0.len > 8) return error.InvalidArgument;\n            if (_e0.len != 0 or _i0 == self.dynblob.len - 1) try os.writeBlob(@intCast(_i0), _e0);",
		// the count:N array takes the very same guard -- one rule, one shape
		"for (self.fixedstr, 0..) |_e0, _i0| {\n            if (_e0.len > 8) return error.InvalidArgument;\n            if (_e0.len != 0 or _i0 == self.fixedstr.len - 1) try os.writeString(@intCast(_i0), _e0);",
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing %q:\n%s", want, m)
		}
	}
	// The all-default predicate has to follow the writer: [""] puts an element on
	// the wire, so the field is NOT default and must not be omitted.
	for _, want := range []string{
		"if (self.dynstr.len != 0) return false;",
		"if (self.dynblob.len != 0) return false;",
		"if (self.fixedstr.len != 0) return false;",
	} {
		if !containsCode(m, want) {
			t.Errorf("isDefault must test emptiness alone: missing %q:\n%s", want, m)
		}
	}
}

// MESSAGE_SPEC §7.1 + documentation#32 (issue #266, Crucible F-0033 / G-0026):
// the declared integer width is a normative VALIDITY bound. This is the backend
// where the defect was written down as intent — storeCast used to @truncate with
// the comment "the declared width is a storage hint" — so the test also pins the
// cast: @intCast, reached only for a value the guard has already let through.
func TestZigDeclaredWidthIsAValidityBound(t *testing.T) {
	s := buildSchema(t, `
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
      arr_u8: { id: 8, type: array, maxcount: 4, items: { type: u8 } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)
	for _, want := range []string{
		"0 => { if (value > 255) { self.inv = true; return; } self.m.a_u8 = @intCast(value); },",
		"2 => { if (value > 4294967295) { self.inv = true; return; } self.m.c_u32 = @intCast(value); },",
		"4 => { if (value < -128 or value > 127) { self.inv = true; return; } self.m.e_i8 = @intCast(value); },",
		"6 => { if (value < -2147483648 or value > 2147483647) { self.inv = true; return; } self.m.g_i32 = @intCast(value); },",
		// Array element: guard inside the fill guard, so a §7.3 skip stays a skip.
		"8 => { if (self.afill != 0) { self.afill -= 1; if (value > 255) { self.inv = true; return; }",
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing width guard %q:\n%s", want, m)
		}
	}
	// 64-bit destinations pass through with neither guard nor cast.
	for _, want := range []string{"3 => self.m.d_u64 = value,", "7 => self.m.h_i64 = value,"} {
		if !containsCode(m, want) {
			t.Errorf("message.zig: a 64-bit destination must store unguarded (%q):\n%s", want, m)
		}
	}
	// The masking cast is gone: nothing may @truncate a decoded scalar any more.
	if containsCode(m, "@truncate(value)") {
		t.Errorf("a decoded value must never be masked to the declared width (§7.1):\n%s", m)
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
      en:  { id: 0, type: enum, enum: { A: 0, B: 1, C: 2, Z: 10 } }
      bf:  { id: 1, type: bitfield, bits: { A: { pos: 0 }, B: { pos: 1 }, D: { pos: 3 } } }
      ea:  { id: 2, type: array, maxcount: 4, items: { type: enum, enum: { A: 0, B: 1, C: 2, Z: 10 } } }
      bfa: { id: 3, type: array, maxcount: 4, items: { type: bitfield, bits: { A: { pos: 0 }, B: { pos: 1 }, D: { pos: 3 } } } }
      st:
        id: 4
        type: struct
        fields:
          se:  { id: 0, type: enum, enum: { A: 0, B: 1, C: 2, Z: 10 } }
          sbf: { id: 1, type: bitfield, bits: { A: { pos: 0 }, B: { pos: 1 }, D: { pos: 3 } } }
      sa:
        id: 5
        type: array
        maxcount: 2
        items:
          type: struct
          fields:
            se:  { id: 0, type: enum, enum: { A: 0, B: 1, C: 2, Z: 10 } }
            sbf: { id: 1, type: bitfield, bits: { A: { pos: 0 }, B: { pos: 1 }, D: { pos: 3 } } }
      un:
        id: 6
        type: union
        default_id: 0
        oneof:
          ue:  { id: 0, type: enum, enum: { A: 0, B: 1, C: 2, Z: 10 } }
          ubf: { id: 1, type: bitfield, bits: { A: { pos: 0 }, B: { pos: 1 }, D: { pos: 3 } } }
      mat: { id: 7, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: enum, enum: { A: 0, B: 1, C: 2, Z: 10 } } } }
      mbf: { id: 8, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: bitfield, bits: { A: { pos: 0 }, B: { pos: 1 }, D: { pos: 3 } } } } }
`

// generator#516 + #517 are one missing guard seen from two sides. MESSAGE_SPEC
// §1 binds an `enum` to the width of the smallest SIGNED type holding every
// declared constant and a `bitfield` to the width of the smallest UNSIGNED type
// holding its highest declared `pos` — here i8 (−128..127) for {0, 1, 2, 10} and
// u8 (0..255) for positions 0, 1 and 3. Until generator#516 all twelve
// enum/bitfield stores reached a bare `@intCast` with no comparison in front of
// them, and the two build modes then disagreed about the same bytes: a Debug
// harness aborted with "integer does not fit in destination type" (#517) while
// the --release=fast build the conformance suite ships stored the truncated value
// and reported Ok. The guard makes it one verdict, INVALID, in both.
//
// All six positions are pinned by name — scalar, native array element, struct
// member, struct-array element member, union member, matrix row element — for
// both kinds. Four of them share one match arm per kind, which is exactly why
// "the arm is shared" is not worth trusting after the next refactor.
func TestZigEnumAndBitfieldWidthBoundAtEverySixPositions(t *testing.T) {
	s := buildSchema(t, widthSixSrc)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)
	const enRej = "if (value < -128 or value > 127) { self.inv = true; return; } "
	const bfRej = "if (value > 255) { self.inv = true; return; } "
	const fill = "if (self.afill != 0) { self.afill -= 1; "
	for _, want := range []string{
		// 1. scalar
		"0 => { " + enRej + "self.m.en = @intCast(value); },",
		"1 => { " + bfRej + "self.m.bf = @intCast(value); },",
		// 2. native array element -- guard INSIDE the fill guard, so a bare scalar
		// at an array id stays a §7.3 skip.
		"2 => { " + fill + enRej + "self.m.ea.push(@intCast(value), &self.inv); } },",
		"3 => { " + fill + bfRej + "self.m.bfa.push(@intCast(value), &self.inv); } },",
		// 3. struct member
		"0 => { " + enRej + "self.m.st.se = @intCast(value); },",
		"1 => { " + bfRej + "self.m.st.sbf = @intCast(value); },",
		// 4. struct-array element member
		"0 => { " + enRej + "sofab.arrays.at(self.m.sa, self.ei_root_sa).se = @intCast(value); },",
		"1 => { " + bfRej + "sofab.arrays.at(self.m.sa, self.ei_root_sa).sbf = @intCast(value); },",
		// 5. union member
		"0 => { " + enRej + "self.m.un = .{ .ue = @intCast(value) }; },",
		"1 => { " + bfRej + "self.m.un = .{ .ubf = @intCast(value) }; },",
		// 6. matrix row element
		".root_mat => { " + fill + enRej,
		".root_mbf => { " + fill + bfRej,
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig: an enum/bitfield position stores without its §1 width bound, missing %q:\n%s", want, m)
		}
	}
	// Storage is not the bound, in either direction: the member stays the
	// narrowest integer holding the declared constants/positions — §1 leaves the
	// carrier to the target — and the guard on the raw accumulator is what
	// enforces the declared width ahead of the @intCast into it.
	for _, want := range []string{"en: i8 = 0,", "bf: u8 = 0,"} {
		if !containsCode(m, want) {
			t.Errorf("message.zig: the §1 width bound must not widen storage, missing %q:\n%s", want, m)
		}
	}
	// No bare @intCast may remain on these paths: every one of the twelve is now
	// preceded by its comparison. Counted rather than spelled, so an arm added
	// later without a guard fails here even if it is not in the list above.
	for _, bad := range []string{
		"0 => self.m.en = @intCast(value),",
		"1 => self.m.bf = @intCast(value),",
		"0 => self.m.st.se = @intCast(value),",
		"1 => self.m.un.ubf = @intCast(value),",
		"1 => self.m.un = .{ .ubf = @intCast(value) },",
	} {
		if containsCode(m, bad) {
			t.Errorf("message.zig still stores an enum/bitfield through a bare @intCast (%q):\n%s", bad, m)
		}
	}
}

// The elisions under the width rule: a guard is emitted only where the implied
// width is NARROWER than the 64-bit accumulator the value arrives in. A bitfield
// whose highest declared position is 63 implies u64 — the accumulator's own
// width — so nothing reachable can breach it and the clause would be dead code.
//
// Note what is NOT an elision any more: whether an enum's constants are
// contiguous no longer matters at all. The width is derived from the extremes, so
// {0,1,2} and {0,1,2,10} produce the identical i8 guard, and the membership
// `switch` a gapped set used to need is gone.
func TestZigEnumBitfieldWidthElisions(t *testing.T) {
	var bits []string
	for i := 0; i < 64; i++ {
		bits = append(bits, fmt.Sprintf("F%d: { pos: %d }", i, i))
	}
	s := buildSchema(t, "version: 1\nmessages:\n  W:\n    payload:\n"+
		"      f: { id: 0, type: bitfield, bits: { "+strings.Join(bits, ", ")+" } }\n"+
		"      e: { id: 1, type: enum, enum: { R: 0, G: 1, B: 2 } }\n")
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)
	if !containsCode(m, "0 => self.m.f = value,") {
		t.Errorf("a bitfield implying the full u64 width must store unguarded:\n%s", m)
	}
	if containsCode(m, "0xffffffffffffffff") || containsCode(m, "18446744073709551615") {
		t.Errorf("a tautological u64 guard was emitted:\n%s", m)
	}
	// {R:0, G:1, B:2} implies i8, NOT the 0..2 hull of its constants: 5 is a
	// valid wire value for this field and must decode.
	if !containsCode(m, "1 => { if (value < -128 or value > 127) { self.inv = true; return; } self.m.e = @intCast(value); },") {
		t.Errorf("a contiguous enum must take the implied i8 width, not its constant hull:\n%s", m)
	}
}

// The behavioural difference the width rule makes, stated as the values
// themselves: a gapped enum admits a value between its constants, and a bitfield
// admits an undeclared bit — both INVALID under the withdrawn closed-set rule of
// generator#530. Pinned on the emitted bound so a silent reversion is loud.
func TestZigWidthAdmitsUndeclaredValues(t *testing.T) {
	s := buildSchema(t, widthSixSrc)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)
	// enum {0,1,2,10}: the guard must admit 5 — i.e. be the i8 interval, never a
	// membership switch over the constants.
	if containsCode(m, "switch (value) { 0, 1, 2, 10 =>") {
		t.Errorf("the withdrawn membership switch over enum constants was emitted:\n%s", m)
	}
	// bitfield pos{0,1,3}: the guard must admit 4 — i.e. bound the WIDTH (255),
	// never the flag mask (0xb).
	if containsCode(m, "~@as(u64, 0xb)") {
		t.Errorf("the withdrawn flag-mask guard was emitted:\n%s", m)
	}
	if !containsCode(m, "if (value > 255) { self.inv = true; return; } ") {
		t.Errorf("the bitfield width bound is missing:\n%s", m)
	}
}

// generator#268 (Crucible F-0044), #270 (F-0045) and #272 (F-0047) are the zig
// half of the skip family. Two causes:
//
//   - arrayBegin armed its counters on the kind FAMILY (`.unsigned, .signed` in
//     one arm), so an .unsigned header at a declared `i8[]` was skipped but left
//     the fill counter armed and the NEXT bare scalar was absorbed (#270).
//   - sequenceBegin's default arms were `else => self.cur` ("stay put"), so an
//     unknown sequence id (#268) and a §7.3-mistyped element sequence (#272)
//     were ENTERED and their children bound into the enclosing scope.
func TestZigSkippedSubtreeAndArrayKindKeying(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  probe:
    payload:
      a: { id: 3, type: i16 }
      arrays:
        id: 100
        type: struct
        fields:
          u8s: { id: 0, type: array, maxcount: 5, items: { type: u8 } }
          i8s: { id: 1, type: array, maxcount: 5, items: { type: i8 } }
      string_array: { id: 200, type: array, maxcount: 5, items: { type: string, maxlen: 64 } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)
	for _, want := range []string{
		// One arm per wire kind (#270).
		"            .unsigned => switch (self.cur) {",
		"            .signed => switch (self.cur) {",
		// The declared position still descends...
		"                100 => .root_arrays,",
		// ... everything else is discarded whole (#268/#272).
		"                else => .dead,",
		"            else => .dead,",
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing %q:\n%s", want, m)
		}
	}
	// The defects themselves.
	if containsCode(m, ".unsigned, .signed =>") {
		t.Errorf("the integer kinds must not share one arrayBegin arm (#270):\n%s", m)
	}
	if containsCode(m, "else => self.cur,") {
		t.Errorf("`else => self.cur` lets a skipped subtree's children bind into the enclosing scope (#268/#272):\n%s", m)
	}
}

// The same skip must exist for a message that declares NO sequence of its own.
// corelib-zig only checks @hasDecl for the callback (istream.zig
// T_SEQUENCE_START) — it does not skip the subtree on its own — so a visitor
// without sequenceBegin would let an unknown sequence's children arrive with
// `cur` still on root and bind there.
func TestZigScalarOnlyMessageStillSkipsAnUnknownSequence(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  probe:
    payload:
      a: { id: 3, type: i16 }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)
	want := "    pub fn sequenceBegin(self: *_Probe__Visitor, _: sofab.Id) void {\n" +
		"        if (self.sp < self.stack.len) {\n" +
		"            self.stack[self.sp] = self.cur;\n" +
		"            self.sp += 1;\n" +
		"        }\n" +
		"        self.cur = .dead;\n" +
		"    }"
	if !containsCode(m, want) {
		t.Errorf("a scalar-only message must still override sequenceBegin to skip:\n%s", m)
	}
	if !containsCode(m, "pub fn sequenceEnd(") {
		t.Errorf("sequenceEnd must accompany it, or the stack never unwinds:\n%s", m)
	}
}

// A schema bound that the fixlen LENGTH WORD already decides must be latched at
// that word, not once payload bytes arrive (CORELIB_PLAN §5.2, generator#267).
// The guards lived in the PAYLOAD callback, which never fires for a message
// truncated immediately after the length word -- so that reported INCOMPLETE
// where the same bytes read whole are INVALID.
func TestZigFixlenBeginLatchesBoundsAtTheLengthWord(t *testing.T) {
	sch := buildSchema(t, `version: 1
messages:
  m:
    payload:
      s:  { id: 0, type: string, maxlen: 8 }
      b:  { id: 1, type: blob, maxlen: 4 }
      sa: { id: 2, type: array, maxcount: 3, items: { type: string, maxlen: 6 } }
`)
	files, err := (&Backend{}).Generate(sch, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	var m string
	for _, f := range files {
		if strings.HasSuffix(f.Path, "message.zig") {
			m = string(f.Content)
		}
	}
	if m == "" {
		t.Fatal("no message.zig")
	}

	// Zig's hook is the only one in the family that RETURNS an error rather than
	// setting a sticky flag, so the reject is `return sofab.Error.InvalidMessage`.
	if !containsCode(m, "pub fn fixlenBegin(self: *_M__Visitor, id: sofab.Id, subtype: sofab.FixlenType, total: usize) sofab.Error!void {") {
		t.Fatal("no fixlenBegin, or the wrong signature (it must be fallible)")
	}
	if !containsCode(m, ".string => switch (self.cur) {") ||
		!containsCode(m, "0 => if (total > 8) return sofab.Error.InvalidMessage,") {
		t.Error("a scalar string maxlen must be latched under .string")
	}
	if !containsCode(m, ".blob => switch (self.cur) {") ||
		!containsCode(m, "1 => if (total > 4) return sofab.Error.InvalidMessage,") {
		t.Error("a scalar blob maxlen must be latched under .blob")
	}
	// The index bound is the corelib's comparison, called here rather than
	// restated: overIndex is exposed on its own for exactly this site, which has
	// no container operation to ride and still has to take the verdict at the
	// length word. The element maxlen follows it, and stays a generated test --
	// it has no corelib call at this word at all (#438).
	if !containsCode(m, ".root_sa => { try sofab.arrays.overIndex(.{ .schema = 3 }, id); if (total > 6) return sofab.Error.InvalidMessage; },") {
		t.Error("a wrapper element must latch over-index then element maxlen")
	}
	// Exactly one comparison per bound (#594): the length word's. The payload
	// callbacks restate none of them.
	if n := countCode(m, "total > 8"); n != 1 {
		t.Errorf("a scalar maxlen must be compared exactly once, got %d", n)
	}
	if n := countCode(m, "total > 6"); n != 1 {
		t.Errorf("an element maxlen must be compared exactly once, got %d", n)
	}
}

// TestZigAShapeCheckThenAllocate: the Zig half of ARCHITECTURE §9.5's shape A
// (generator#386) -- an array whose size arrives before its payload is bounded at
// the count header and then allocated at exactly that count, once.
//
// What this replaced was sofab.arrays.allocCapped: reserve ARRAY_INIT_CAP
// elements and let putGrowing extend the slice as elements arrive. That was the
// mitigation for an untrusted wire count, and the config caps of #102 replaced
// the need for it -- a count checked against a finite bound before the allocation
// can be allocated exactly.
//
// A `maxcount: N` field is inline storage and was never growing, so it must come out
// of this unchanged: its store is still the capacity-checked push.
func TestZigAShapeCheckThenAllocate(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  m:
    payload:
      dyn: { id: 0, type: array, items: { type: u32 } }
      bnd: { id: 1, type: array, maxcount: 8, items: { type: u32 } }
      fps: { id: 2, type: array, items: { type: fp32 } }
      mat: { id: 3, type: array, maxcount: 3, items: { type: array, maxcount: 4, items: { type: u32 } } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)

	for _, want := range []string{
		// Schema-unbounded: the cap rides the allocation call, which decides it
		// before it allocates (CORELIB_PLAN §6.2.1).
		"self.m.dyn = sofab.arrays.allocCounted(u32, .{ .receiver = max_dyn_array_count }, self.alloc, count) catch { self.lim = true; self.an = 0; return; };",
		// A float array checks the cap at the header and allocates with its first run.
		"sofab.arrays.overCount(.{ .receiver = max_dyn_array_count }, count) catch { self.lim = true; self.an = 0; return; }; self.m.fps = &.{};",
		"sofab.arrays.putRun(f32, &self.m.fps, self.alloc, self.an, run)",
		// A count:N field is INLINE storage: never allocated, never grown, and so
		// untouched by this -- it clears at the header and pushes with a capacity
		// check, exactly as before.
		"if (count > 8) { self.inv = true; return; } self.m.bnd.clear();",
		"self.m.bnd.push(@intCast(value), &self.inv)",
		// A ROW: its id first, then its own element count -- two different bounds,
		// carried as two separate comptime arguments in that order, and both
		// decided before anything is sized.
		"sofab.arrays.reserveRow(u32, .{ .schema = 3 }, .{ .schema = 4 }, self.alloc, &(self.m.mat), id, count) catch { self.inv = true; self.an = 0; return; };",
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing %q:\n%s", want, m)
		}
	}
	// The capped reservation is gone entirely: every allocation is now the exact
	// one, and a remaining allocCapped would be an arm that skipped its bound.
	if containsCode(m, "allocCapped") {
		t.Errorf("no array may still be reserved capped and grown into:\n%s", m)
	}
}

// TestZigWrapperIndexCap: a DYNAMIC wrapper array's element index is bounded by
// the receiver cap, checked before the slice grows (ARCHITECTURE §9.5,
// generator#387). See the Java twin for why the INDEX and not the element count:
// gap filling makes the array's length its highest present id, so two delivered
// elements can be an arbitrarily large slice.
//
// The comparison itself is the corelib's: the bound is passed to the helper the
// decode path already calls at that index -- placeElem for a string/blob
// element, reserveElem for a struct element, reserveRow for a native matrix row
// -- which refuses before it extends the destination (CORELIB_PLAN §6.2.1, "a
// corelib MAY take a limit as an argument and perform the check itself"). Generated code
// therefore emits NO index guard of its own for an unbounded array: §6.2.1's
// "one implementation, wherever it runs" makes a second test at the same index a
// defect, not belt and braces.
//
// What still differs per surface is how each site turns the refusal into this
// decoder's outcome -- the sticky self.lim in the payload callback, a break to
// the dead scope in sequenceBegin, an early return in arrayBegin -- so all three
// are asserted here; a site that spelled it wrong would be a silent divergence.
//
// The element LENGTH cap did not move with it (#438): it has no corelib call at
// the length word to ride, so it stays a generated guard in fixlenBegin, and
// fixlenBegin is asserted here for that and only that.
func TestZigWrapperIndexCap(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  m:
    payload:
      dstrs: { id: 0, type: array, items: { type: string } }
      dblbs: { id: 1, type: array, items: { type: blob } }
      dobjs: { id: 2, type: array, items: { type: struct, fields: { x: { id: 0, type: u32 } } } }
      dmat:  { id: 3, type: array, items: { type: array, items: { type: u32 } } }
      bstrs: { id: 4, type: array, maxcount: 4, items: { type: string } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)

	for _, want := range []string{
		// fixlenBegin: refuses by returning the error. What is left here is the
		// element LENGTH cap alone, and it is here for the VERDICT -- decided at
		// the length word so a message truncated right after it is LimitExceeded
		// rather than INCOMPLETE (#438, TestZigDynLenCapAtLengthWord). The index
		// cap that used to sit in front of it has moved into placeElem below.
		".root_dstrs => { if (total > max_dyn_string_len) return sofab.Error.LimitExceeded; },",
		".root_dblbs => { if (total > max_dyn_blob_len) return sofab.Error.LimitExceeded; },",
		// the payload callback: BOTH caps go into a corelib call, and each refusal
		// comes back as the sticky flag. The length cap rides the bind, so a
		// payload it refuses is never buffered even when the callback is reached
		// without the length-word hook in front of it (generator#432); the index
		// cap rides the placement.
		`.root_dstrs => { const chunk = self._takeStrCapped(total, offset, _chunk, max_dyn_string_len) orelse return; sofab.arrays.placeElem([]const u8, .{ .receiver = max_dyn_array_count }, self.alloc, &(self.m.dstrs), id, "", chunk) catch { self.lim = true; }; },`,
		`.root_dblbs => { const chunk = self._takeCapped(total, offset, _chunk, max_dyn_blob_len) orelse return; sofab.arrays.placeElem([]const u8, .{ .receiver = max_dyn_array_count }, self.alloc, &(self.m.dblbs), id, "", chunk) catch { self.lim = true; }; },`,
		// sequenceBegin: the cap goes into the reservation, and the refusal breaks
		// to the dead scope.
		"if (!(sofab.arrays.reserveElem(M_Dobjs, .{ .receiver = max_dyn_array_count }, self.alloc, &(self.m.dobjs), id, .{}) catch { self.lim = true; break :blk .dead; })) break :blk .dead;",
		// a native matrix ROW: its id is the outer array's length and its own
		// element count sizes the row, so reserveRow takes the cap twice -- once
		// per bound -- and decides the index before the count (#386).
		".root_dmat => if (kind == .unsigned) { sofab.arrays.reserveRow(u32, .{ .receiver = max_dyn_array_count }, .{ .receiver = max_dyn_array_count }, self.alloc, &(self.m.dmat), id, count) catch { self.lim = true; self.an = 0; return; }; self.ei_root_dmat = id; },",
		// and the flag is surfaced as the policy category, never as INVALID.
		"if (v.lim) return error.LimitExceeded;",
	} {
		if !containsCode(m, want) {
			t.Errorf("message.zig missing wrapper index cap %q:\n%s", want, m)
		}
	}
	// One implementation (§6.2.1): the index cap is compared in the corelib, so
	// nothing in the generated layer -- fixlenBegin included -- may test it too.
	if containsCode(m, "id >= max_dyn_array_count") {
		t.Errorf("a receiver index cap must not also be a generated guard:\n%s", m)
	}
	// There is no unbounded entry point left to reach: `Bound` has no third tag,
	// so growing or placing without a bound does not compile. What a defect would
	// look like now is the WRONG tag -- an unbounded array carrying .schema, which
	// would answer INVALID for bytes that are well formed (§6.2.1).
	for _, gone := range []string{
		"&(self.m.dstrs), id, \"\", chunk) catch { self.inv",
		"reserveElem(M_Dobjs, .{ .schema",
		"reserveRow(u32, .{ .schema = ", // both of dmat's bounds are the cap
	} {
		if containsCode(m, gone) {
			t.Errorf("an unbounded array must not be bounded as if the schema bounded it %q:\n%s", gone, m)
		}
	}
	// The cap governs only what the schema left unbounded (§9.5): a count:N array
	// keeps its own bound and its own category, in the same call shape.
	if !containsCode(m, `.root_bstrs => { const chunk = self._takeStrCapped(total, offset, _chunk, max_dyn_string_len) orelse return; sofab.arrays.placeElem([]const u8, .{ .schema = 4 }, self.alloc, &(self.m.bstrs), id, "", chunk) catch { self.inv = true; }; },`) {
		t.Errorf("a count:N wrapper array must keep its INVALID schema bound:\n%s", m)
	}
}

// A schema-unbounded string/blob length is capped at the fixlen LENGTH WORD, not
// at payload completion (CORELIB_PLAN §6.2.1 "Enforcement point", ARCHITECTURE
// §9.5).
//
// The cap used to live only in the string/blob payload callback, behind
// the payload reassembly, which returns nothing until the whole payload is in hand. Two
// consequences, both of them the thing the cap exists to stop:
//
//   - bytes the cap forbids were BUFFERED before it was consulted. A sender
//     could stream an arbitrarily long over-cap payload into the reassembly
//     accumulator one chunk at a time, and the rejection came only after the
//     last byte -- so max_dyn_string_len bounded nothing a chunked sender did;
//   - a message that declared an over-cap length and then STOPPED reported
//     INCOMPLETE, because the callback never fired at all. The verdict was
//     available at the length word and the decode was over, but the status
//     invited the sender to keep the connection open and feed more.
//
// The schema maxlen twin already sat at this hook (generator#267); the receiver
// cap is the same decision one category over -- §6.2.1 forbids folding them, so
// a bounded field keeps InvalidMessage and only an unbounded one reaches
// LimitExceeded.
//
// This hook owns the VERDICT and its timing. The ALLOCATION is bounded a second
// time, one layer down and by the corelib rather than by generated code: the
// payload callback binds through _takeCapped, which compares the same announced
// length before it copies or appends (generator#432). Neither is redundant --
// this one is what makes a truncated over-cap header LimitExceeded instead of
// INCOMPLETE, that one is what keeps the bytes uncommitted if a payload ever
// reaches the callback without passing here.
func TestZigDynLenCapAtLengthWord(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  m:
    payload:
      s:  { id: 0, type: string }
      b:  { id: 1, type: blob }
      bs: { id: 2, type: string, maxlen: 32 }
      es: { id: 3, type: array, items: { type: string } }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{
		"max_dyn_array_count": 4,
		"max_dyn_string_len":  8,
		"max_dyn_blob_len":    8,
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)

	hook := m[strings.Index(m, "pub fn fixlenBegin("):]
	hook = hook[:strings.Index(hook, "\n    }")]
	for _, want := range []string{
		// The scalar caps, at the length word, inside the ARRIVED subtype's arm
		// -- a §7.3-mismatched subtype lands in the other arm and is never
		// capped (generator#410).
		"0 => if (total > max_dyn_string_len) return sofab.Error.LimitExceeded,",
		"1 => if (total > max_dyn_blob_len) return sofab.Error.LimitExceeded,",
		// The schema-bounded field keeps its own bound and its own category.
		"2 => if (total > 32) return sofab.Error.InvalidMessage,",
		// A wrapper element's length is capped here too. Its array's INDEX cap is
		// not: that one rides setElemCapped (#423), so this arm carries the length
		// bound alone.
		".root_es => { if (total > max_dyn_string_len) return sofab.Error.LimitExceeded; },",
	} {
		if !containsCode(hook, want) {
			t.Errorf("fixlenBegin missing %q:\n%s", want, hook)
		}
	}
	// The bounded field must not pick the cap up as well: one length bound per
	// field, chosen by whether the schema declared one.
	if containsCode(hook, "2 => if (total > max_dyn_string_len)") {
		t.Errorf("a maxlen-bounded field must not also carry the receiver cap:\n%s", hook)
	}
}

// TestZigStringValidateBeforeCopy pins the ORDER inside the string bind:
// strict UTF-8 (MESSAGE_SPEC §8, CORELIB_PLAN §6.4) is decided on the source
// slice of a whole payload BEFORE it is copied, so an invalid string is never
// allocated and the validator does not re-read the copy. The split path has no
// contiguous source until the corelib stitches it, so it validates the stitched
// result. Blob stays on the plain bind with no UTF-8 call anywhere near it, and
// the capped string form keeps the receiver cap as the corelib's comparison,
// ahead of both the verdict and the copy (CORELIB_PLAN §6.2.1).
func TestZigStringValidateBeforeCopy(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  m:
    payload:
      bs: { id: 0, type: string, maxlen: 8 }
      us: { id: 1, type: string }
      bb: { id: 2, type: blob, maxlen: 8 }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)
	takeStr := strings.Join([]string{
		"    fn _takeStr(self: *_M__Visitor, total: usize, offset: usize, chunk: []const u8) ?[]const u8 {",
		"        if (offset == 0 and chunk.len >= total) {",
		"            const src = chunk[0..total];",
		"            if (!sofab.utf8Valid(src)) { self.inv = true; return null; }",
		"            return self.alloc.dupe(u8, src) catch { self.inv = true; return null; };",
		"        }",
		"        const p = (self.acc.push(self.alloc, total, offset, chunk) catch { self.inv = true; return null; }) orelse return null;",
		"        if (!sofab.utf8Valid(p)) { self.inv = true; return null; }",
		"        return p;",
		"    }",
	}, "\n")
	if !containsCode(m, takeStr) {
		t.Errorf("_takeStr must validate the source before it copies:\n%s", m)
	}
	takeStrCapped := strings.Join([]string{
		"    fn _takeStrCapped(self: *_M__Visitor, total: usize, offset: usize, chunk: []const u8, cap: usize) ?[]const u8 {",
		"        self.acc.beginCapped(total, cap) catch { self.lim = true; return null; };",
		"        return self._takeStr(total, offset, chunk);",
		"    }",
	}, "\n")
	if !containsCode(m, takeStrCapped) {
		t.Errorf("_takeStrCapped must refuse over-cap through the corelib before the string bind:\n%s", m)
	}
	// The arms carry no UTF-8 code of their own any more: every utf8Valid call
	// in the file is one of the two inside _takeStr.
	if got := countCode(m, "sofab.utf8Valid("); got != 2 {
		t.Errorf("want utf8Valid only inside _takeStr (2 calls), got %d:\n%s", got, m)
	}
	blob := m[strings.Index(m, "pub fn blob("):]
	blob = blob[:strings.Index(blob, "\n    }")]
	if !containsCode(blob, "2 => { const chunk = self._take(total, offset, _chunk) orelse return; self.m.bb = chunk; },") {
		t.Errorf("blob must stay on the plain _take bind, stored verbatim:\n%s", blob)
	}
}

// TestZigStringBindOnlyWhenUsed: the string binds are emitted only for a
// decoder whose string() callback calls them, and the capped one only when an
// unbounded string rides a receiver cap.
func TestZigStringBindOnlyWhenUsed(t *testing.T) {
	s := buildSchema(t, `
version: 1
messages:
  b:
    payload:
      bb: { id: 0, type: blob }
  s:
    payload:
      bs: { id: 0, type: string, maxlen: 8 }
`)
	files, err := (&Backend{}).Generate(s, map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)
	if containsCode(m, "fn _takeStr(self: *_B__Visitor,") || containsCode(m, "fn _takeStrCapped(self: *_B__Visitor,") {
		t.Errorf("a decoder without strings must not emit the string binds:\n%s", m)
	}
	if !containsCode(m, "fn _takeStr(self: *_S__Visitor,") {
		t.Errorf("a decoder with a bounded string must emit _takeStr:\n%s", m)
	}
	if containsCode(m, "fn _takeStrCapped(self: *_S__Visitor,") {
		t.Errorf("a decoder whose only string is schema-bounded must not emit _takeStrCapped:\n%s", m)
	}
}

// TestZigHarnessWithoutMessagesLeavesNothingUnused: a schema of shared types
// alone has no workload and nothing to write, so benchMain discards its
// parameters by name and main declares no stdout writer. In Zig an unused
// parameter or local is a compile error, not a warning.
func TestZigHarnessWithoutMessagesLeavesNothingUnused(t *testing.T) {
	harness := func(src string) string {
		t.Helper()
		files, err := (&Backend{}).Generate(buildSchema(t, src), map[string]any{"emit": "project"})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if f.Path == "src/main.zig" {
				return string(f.Content)
			}
		}
		t.Fatal("no src/main.zig")
		return ""
	}
	none := harness("version: 1\n$defs:\n  struct:\n    P: { x: { id: 0, type: u8 } }\n")
	if !containsCode(none, "fn benchMain(_: std.mem.Allocator, _: []const u8, _: []const u8) !void {") {
		t.Errorf("message-less benchMain does not discard its parameters:\n%s", none)
	}
	if containsCode(none, "const out = &stdout.interface;") {
		t.Errorf("message-less main declares a stdout writer nothing uses:\n%s", none)
	}
	one := harness("version: 1\nmessages:\n  m: { payload: { a: { id: 0, type: u32 } } }\n")
	for _, want := range []string{"fn benchMain(alloc: std.mem.Allocator, w: []const u8, input: []const u8) !void {", "const out = &stdout.interface;"} {
		if !containsCode(one, want) {
			t.Errorf("harness with a message lacks %q", want)
		}
	}
}

// flat collapses every run of whitespace, line breaks included, to one space.
// The emitted Zig is laid out the way `zig fmt` lays it out (layoutZig), so a
// block that the emitters compose on one line reaches the file spread over
// several; the assertions in this file are about the CODE -- which tokens, in
// which order -- and compare both sides flattened. The layout itself is held to
// zig fmt by tests/conformance/zig/run.sh.
func flat(s string) string { return strings.Join(strings.Fields(s), " ") }

// containsCode is strings.Contains over flattened code (see flat).
func containsCode(code, want string) bool { return strings.Contains(flat(code), flat(want)) }

// countCode is strings.Count over flattened code (see flat).
func countCode(code, want string) int { return strings.Count(flat(code), flat(want)) }

// TestZigEncodeBufferFollowsBound: a schema-bounded message encodes into one
// exactly MAX_SIZE-sized buffer, so a value filled past its bound is reported
// (error.BufferFull); an unbounded message keeps the flush sink, because its
// MAX_SIZE is an imposed ceiling that must not size a buffer (ARCHITECTURE §9.6).
func TestZigEncodeBufferFollowsBound(t *testing.T) {
	gen := func(src string) string {
		t.Helper()
		files, err := (&Backend{}).Generate(buildSchema(t, src), map[string]any{})
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		return string(files[0].Content)
	}
	bounded := gen(`
version: 1
messages:
  m:
    payload:
      s: { id: 0, type: string, maxlen: 4 }
`)
	for _, want := range []string{
		"alloc.alloc(u8, MAX_SIZE)",
		"sofab.OStream.init(buf)",
		"alloc.realloc(buf, os.bytesUsed())",
	} {
		if !strings.Contains(bounded, want) {
			t.Errorf("bounded message: encode() must contain %q", want)
		}
	}
	for _, bad := range []string{"CollectingSink", "scratch", "initFlush"} {
		if strings.Contains(bounded, bad) {
			t.Errorf("bounded message: encode() must not contain %q", bad)
		}
	}
	unbounded := gen(`
version: 1
messages:
  m:
    payload:
      s: { id: 0, type: string }
`)
	for _, want := range []string{"sofab.CollectingSink", "var scratch: [512]u8", "initFlush"} {
		if !strings.Contains(unbounded, want) {
			t.Errorf("unbounded message: encode() must keep %q", want)
		}
	}
	if strings.Contains(unbounded, "alloc.alloc(u8, MAX_SIZE)") {
		t.Error("unbounded message: MAX_SIZE is a ceiling and must not size a buffer")
	}
}

// TestZigEncodeRefusesOverBound: a value past its schema bound is refused at
// ENCODE with error.InvalidArgument, before that value is written (ARCHITECTURE
// §9.6); an element guard runs inside the element loop, so the elements before it
// may already be in the stream, but encode() returns no bytes. Each guard is one per-field comparison of the slice's own `.len` with the
// schema literal: string/blob maxlen, a slice-backed array's count, a string/blob
// element's maxlen, a nested row's count -- inside a union option too. A native
// count:N array is sofab.FixedArray(T, N), whose type is the bound (set() keeps
// the first N), so it gets no guard; neither does an unbounded field.
func TestZigEncodeRefusesOverBound(t *testing.T) {
	src := `
version: 1
messages:
  m:
    payload:
      s: { id: 0, type: string, maxlen: 4 }
      ws: { id: 1, type: array, maxcount: 5, items: { type: blob, maxlen: 9 } }
      st: { id: 2, type: array, maxcount: 2, items: { type: struct, fields: { x: { id: 0, type: u8 } } } }
      rows: { id: 3, type: array, maxcount: 3, items: { type: array, maxcount: 4, items: { type: u16 } } }
      srows: { id: 4, type: array, items: { type: array, maxcount: 2, items: { type: string, maxlen: 3 } } }
      nat: { id: 5, type: array, maxcount: 13, items: { type: u32 } }
      us: { id: 6, type: string }
      ua: { id: 7, type: array, items: { type: u32 } }
      un:
        id: 8
        type: union
        oneof:
          a: { id: 0, type: string, maxlen: 6 }
          b: { id: 1, type: blob, maxlen: 7 }
`
	files, err := (&Backend{}).Generate(buildSchema(t, src), map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	m := string(files[0].Content)
	for _, want := range []string{
		"if (self.s.len > 4) return error.InvalidArgument;\n        if (self.s.len != 0) try os.writeString(0, self.s);",
		"if (self.ws.len > 5) return error.InvalidArgument;\n        try os.writeSequenceBeginLazy(1);",
		"if (_e0.len > 9) return error.InvalidArgument;\n            if (_e0.len != 0 or _i0 == self.ws.len - 1) try os.writeBlob(@intCast(_i0), _e0);",
		"if (self.st.len > 2) return error.InvalidArgument;\n        try os.writeSequenceBeginLazy(2);",
		"if (self.rows.len > 3) return error.InvalidArgument;",
		"if (_e0.len > 4) return error.InvalidArgument;\n                try os.writeArrayUnsigned(@intCast(_i0), _e0);",
		"if (_e0.len > 2) return error.InvalidArgument;\n            try os.writeSequenceBeginLazy(@intCast(_i0));",
		"if (_e1.len > 3) return error.InvalidArgument;",
		"if (self.a.len > 6) return error.InvalidArgument;",
		"if (self.b.len > 7) return error.InvalidArgument;\n                try os.writeBlob(1, self.b);",
		"A value\n    /// past its schema bound fails with error.InvalidArgument",
		"is refused with\n    /// error.InvalidArgument, nothing returned.",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("message.zig missing encode bound guard %q:\n%s", want, m)
		}
	}
	for _, bad := range []string{
		"self.nat.len() > 13", "self.nat.len > 13", // FixedArray: the type is the bound
		"self.us.len >", "self.ua.len >", // unbounded: nothing to compare with
		"self.srows.len >", // the outer array declares no count
	} {
		if strings.Contains(m, bad) {
			t.Errorf("message.zig must not carry %q:\n%s", bad, m)
		}
	}
	// Exactly one guard per bound: s, ws, ws elem, st, rows, rows elem, srows row,
	// srows elem, un.a, un.b. No scalar width guard: every Zig scalar type is the
	// declared width.
	if n := strings.Count(m, "return error.InvalidArgument;"); n != 10 {
		t.Errorf("want 10 encode bound guards, got %d:\n%s", n, m)
	}

	// No bound reachable: neither guards nor the promise in the doc comments.
	files, err = (&Backend{}).Generate(buildSchema(t, `
version: 1
messages:
  m:
    payload:
      s: { id: 0, type: string }
      a: { id: 1, type: array, maxcount: 4, items: { type: u8 } }
`), map[string]any{})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if m := string(files[0].Content); strings.Contains(m, "InvalidArgument") {
		t.Errorf("unbounded message must not mention InvalidArgument:\n%s", m)
	}
}
