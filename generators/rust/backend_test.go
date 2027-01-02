package rust

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/sofa-buffers/generator/internal/analysis"
	"github.com/sofa-buffers/generator/internal/generator"
	"github.com/sofa-buffers/generator/internal/ir"
	"github.com/sofa-buffers/generator/internal/model"
	"github.com/sofa-buffers/generator/internal/parser"
)

func exampleSchema(t *testing.T) *ir.Schema { return exampleSchemaOpt(t, false) }

// exampleSchemaBounded is the same example with a capacity on the deliberately
// count-less `somemap`, which the no_std profile requires in both storage modes.
// `maxcount` never reaches the wire, so nothing about the encoding changes — the
// same adjustment tests/conformance/c/run.sh makes for the C target.
func exampleSchemaBounded(t *testing.T) *ir.Schema { return exampleSchemaOpt(t, true) }

func exampleSchemaOpt(t *testing.T, bound bool) *ir.Schema {
	t.Helper()
	b, err := os.ReadFile("../../examples/messages/example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if bound {
		b = []byte(strings.Replace(string(b),
			"      somemap:\n", "      somemap:\n        maxcount: 8\n", 1))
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

func exampleModule(t *testing.T, cfg map[string]any) string {
	t.Helper()
	s := exampleSchema(t)
	if cfg["corelib"] == "rs-no-std" {
		s = exampleSchemaBounded(t)
	}
	files, err := (&Backend{}).Generate(s, cfg)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	for _, f := range files {
		if f.Path == "src/message.rs" {
			return string(f.Content)
		}
	}
	t.Fatal("no module")
	return ""
}

func TestRustStructural(t *testing.T) {
	// Default corelib is the std corelib-rs: no feature flags, no require! guard.
	m := exampleModule(t, map[string]any{})
	for _, want := range []string{
		"impl<'a> sofab::Visitor for _V<'a> {", // the corelib is spelled as a path, never imported
		"pub struct Myfirstmessage {",
		"pub fn serialize<_F: sofab::Flush>(&self, os: &mut sofab::OStream<'_, _F>)",
		"pub fn encode(&self) -> Result<Vec<u8>, sofab::Error>",
		"pub fn decode(data: &[u8]) -> Self",
		"pub fn try_decode(data: &[u8], out: &mut Self) -> Result<(), DecodeError>", // fallible entry point (generator#79), into the caller's destination (generator#755)
		"fed = is.feed(data, &mut v);",                                              // feed's verdict captured, not propagated (generator#190)
		"if invalid { return Err(DecodeError::Sofab(sofab::Error::InvalidMsg)); }",  // INVALID checked BEFORE feed's error (§5.2, generator#190)
		// Then feed's own verdict. `?` alone would DROP it since corelib-rs#101
		// moved Complete/Incomplete into the Ok arm, and this entry point holds the
		// whole buffer -- so a trailing Incomplete is truncation and is rejected
		// here, not handed back half-filled (generator#461).
		"if fed? == sofab::Status::Incomplete { return Err(DecodeError::Incomplete); }",
		"if overflow { return Err(DecodeError::Sofab(sofab::Error::BufferFull)); }", // fixed-capacity overflow surfaced (generator#82)
		// The verdict type itself: `sofab::Error` has no INCOMPLETE variant by
		// design (§5.2.1 makes it an outcome), so the crate names the one outcome
		// the corelib's error channel does not model, beside the corelib's own.
		"pub enum DecodeError {",
		"    Incomplete,",
		"    Sofab(sofab::Error),",
		"impl From<sofab::Error> for DecodeError {",
		"err: bool,",                                  // sticky overflow flag on the visitor (generator#82)
		"inv: bool,",                                  // sticky malformed-message flag (generator#100)
		"mod _Myfirstmessage__Decode {",               // isolated decode module (the private channel)
		"fn sequence_begin(&mut self, id: sofab::Id)", // flat-visitor nesting
		"sofab::ArrayKind",                            // example has arrays -> array_begin imports it
		"pub someu64: u64,",
		"#[serde(default)]",
		"pub someuintarray: Vec<u32>,",                                // bounded native array -> the profile's dynamic container
		"pub somefloatarray: Vec<f32>,",                               // bounded fp array
		"pub someboolarray: Vec<bool>,",                               // bounded bool array
		"someuintarray: vec![0, 1, 1000, 4294967295],",                // default is an N-element array literal
		"someboolarray: vec![true, true, false],",                     // the declared default exactly as written -- `maxcount` never pads it
		"if self.someuintarray[..] != [0, 1, 1000, 4294967295][..] {", // omit-guard is a default compare
		// Over-count rejects (generator#100/#216), then the container is sized to the
		// count the reject just approved and the wire's M elements are collected into
		// it (generator#505).
		"if count > 4 { self.inv = true; self.afill = 0; return; }; self.m.someuintarray.clear(); self.m.someuintarray.reserve_exact(count) ",
		"acc: sofab::PayloadAcc,", // the corelib owns chunk reassembly (generator#345)
		"let _p = match self.acc.feed(total, offset, chunk) { Some(_v) => _v, None => return };", // ...and generated code only calls it
		"match core::str::from_utf8(_p) { Ok(_v) => _v, Err(_) => { self.inv = true; \"\" } }",   // written into the destination's String (generator#755); strict UTF-8 on the ASSEMBLED payload: invalid -> INVALID (issue #85, subsumes #80)
	} {
		if !strings.Contains(m, want) {
			t.Errorf("message.rs (rs) missing %q", want)
		}
	}
	// String/blob arrays and array-of-array stay heap Vec (not fixed).
	// Lossy from_utf8_lossy (U+FFFD) is forbidden in every mode (MESSAGE_SPEC §8);
	// strict from_utf8 -> INVALID makes std and no_std agree (issue #85, subsumes #80).
	// The hand-rolled accumulator is gone with it: a helper the corelib now owns
	// must not also be emitted, or the two can drift apart (generator#345).
	for _, notWant := range []string{
		"String::from_utf8_lossy",
		"self.acc.extend_from_slice(chunk)",
		"if offset == 0 && chunk.len() >= total {",
		"if offset == 0 { self.acc.clear(); }",
	} {
		if strings.Contains(m, notWant) {
			t.Errorf("message.rs (rs) should not contain %q ", notWant)
		}
	}
	if strings.Contains(m, "require!") {
		t.Error("std corelib-rs must not emit a require! capability guard")
	}

	// corelib-rs-no-std: require! guard asserting the example's capabilities.
	// Default storage is heapless; the example is taken bounded, since this
	// profile requires a bound whatever storage it uses.
	n := exampleModule(t, map[string]any{"corelib": "rs-no-std"})
	if !strings.Contains(n, "sofab::require!(") {
		t.Error("rs-no-std must emit a require! capability guard")
	}
	for _, cap := range []string{"fixlen", "sequence", "value64", "array"} {
		if !strings.Contains(n, cap) {
			t.Errorf("expected require!(... %s ...)", cap)
		}
	}
	// The no_std profile lowers bounded fields to fixed-capacity heapless storage
	// (serde gated behind a feature), and keeps an alloc fallback for unbounded ones.
	for _, want := range []string{
		"#[cfg_attr(feature = \"serde\", derive(serde::Serialize, serde::Deserialize))]", // serde derive gated
		"pub somestring: heapless::String<50>,",                                          // bounded string -> heapless
		"pub someblob: heapless::Vec<u8, 16>,",                                           // bounded blob -> heapless
		"pub somestringarray: heapless::Vec<heapless::String<16>, 5>,",                   // string array -> inline
		"pub somemap: heapless::Vec<",                                                    // bounded -> heapless (default no_std storage)
		"pub fn encode(&self) -> Result<heapless::Vec<u8,",                               // heap-free encode
		"stack: heapless::Vec<_Loc,",                                                     // bounded decode stack
		"if !self.somestring.is_empty() {",                                               // string omit: empty default -> is_empty
		"acc: sofab::PayloadAcc<",                                                        // the corelib's accumulator, over storage this crate names (generator#345)
		"match self.acc.feed(total, offset, chunk) { Ok(Some(_v)) => _v, Ok(None) => return, Err(_) => { self.err = true; return; } };", // ...whose finite storage adds the BufferFull arm
		"match core::str::from_utf8(_p) { Ok(_v) => _v, Err(_) => { self.inv = true; \"\" } }",                                          // strict UTF-8 -> INVALID, agrees with std (issue #85)
		"self.err = true;", // fixed-capacity overflow flagged in the fill (generator#82)
	} {
		if !strings.Contains(n, want) {
			t.Errorf("no_std message.rs missing %q", want)
		}
	}
	// No heap String/Vec, no serde-always-derive under no_std; the string/blob
	// visitor must no longer bail on a non-initial chunk (generator#81).
	for _, notWant := range []string{
		"pub somestring: String,",
		"#[derive(Debug, Clone, PartialEq, serde::Serialize, serde::Deserialize)]",
		"String::from_utf8_lossy",
		"if offset != 0 || chunk.len() < total { return; }",
		"self.acc.extend_from_slice(chunk)",
		"if offset == 0 && chunk.len() >= total {",
		"if offset == 0 { self.acc.clear(); }",
	} {
		if strings.Contains(n, notWant) {
			t.Errorf("no_std message.rs should not contain %q", notWant)
		}
	}

	// no_std: an unbounded field without allow_dynamic is a hard error.
	if _, err := (&Backend{}).Generate(exampleSchema(t), map[string]any{"corelib": "rs-no-std"}); err == nil {
		t.Error("expected unbounded-field error under no_std without allow_dynamic")
	} else if !strings.Contains(err.Error(), "somemap") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestRustNoStdCorelibRequiresBounds: corelib-rs-no-std has no receiver cap, so a
// field the schema leaves unbounded is a generation error under every no_std
// setting -- never a panic in the emitter.
func TestRustNoStdCorelibRequiresBounds(t *testing.T) {
	for _, cfg := range []map[string]any{
		{"corelib": "rs-no-std", "no_std": false},
		{"corelib": "rs-no-std", "no_std": false, "allow_dynamic": true},
	} {
		_, err := (&Backend{}).Generate(exampleSchema(t), cfg)
		if err == nil {
			t.Fatalf("(%v) expected an unbounded-field error", cfg)
		}
		if !strings.Contains(err.Error(), "somemap") || !strings.Contains(err.Error(), "no maxcount") {
			t.Errorf("(%v) unexpected error: %v", cfg, err)
		}
	}
}

// TestRustDecodeLimits: the max_dyn_* config keys bake receiver-side decode
// limits (generator#102) into the generated module — constants plus per-field
// guards on schema-unbounded fields only (an unbounded array's wire count is
// checked in array_begin, an unbounded string/blob's declared total at the top
// of its callback, all before any accumulation). A bounded field gets no limit
// guard: it is governed by its own schema bound (+ the generator#100 guard).
// try_decode surfaces the sticky lim flag as Error::LimitExceeded, after
// InvalidMsg and before BufferFull. Unset keys emit nothing; the keys are inert
// for corelib-rs-no-std (statically bounded, no LimitExceeded in that corelib).
func TestRustDecodeLimits(t *testing.T) {
	const src = `
version: 1
messages:
  dyn:
    payload:
      s:    { id: 0, type: string }
      arr:  { id: 1, type: array, items: { type: u64 } }
      barr: { id: 2, type: array, maxcount: 3, items: { type: i32 } }
      b:    { id: 3, type: blob }
      sa:   { id: 4, type: array, items: { type: string } }
      mat:  { id: 5, type: array, items: { type: array, items: { type: u32 } } }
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
		t.Helper()
		files, err := (&Backend{}).Generate(s, cfg)
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		for _, f := range files {
			if f.Path == "src/message.rs" {
				return string(f.Content)
			}
		}
		t.Fatal("no module")
		return ""
	}
	limitsCfg := map[string]any{
		"max_dyn_array_count": 4,
		"max_dyn_string_len":  16,
		"max_dyn_blob_len":    8,
	}

	m := gen(limitsCfg)
	for _, want := range []string{
		// Constants baked as configured (no raise: guards are per-field).
		"const MAX_DYN_ARRAY_COUNT: usize = 4;",
		"const MAX_DYN_STRING_LEN: usize = 16;",
		"const MAX_DYN_BLOB_LEN: usize = 8;",
		// Sticky flag on the visitor, sibling of inv.
		"lim: bool,",
		// Unbounded array: count checked in array_begin before any elements land,
		// and the element store is dropped once the flag is set. The store's test
		// is NOT redundant with #508's disarm and must not be dropped for the
		// −0.36% it costs: three arms set the flag with no fill to disarm, so a
		// later count-less array still arrives armed. See limArrayStore, and
		// tests/conformance/rust/post_limit_fill.rs, which measures both halves
		// of what it buys (generator#511).
		"(sofab::ArrayKind::Unsigned, _Loc::Root, 1) => { if count > MAX_DYN_ARRAY_COUNT { self.lim = true; self.afill = 0; return; }; self.m.arr.clear() },",
		"(_Loc::Root, 1) => { if self.afill == 0 { return; } self.afill -= 1; { if !self.lim { self.m.arr.push(value as u64); } }; },",
		// Unbounded nested native inner array: same guard on its array_begin arm
		// (the inner-Vec push is skipped, so the store must be lim-gated too).
		// A count-less matrix: the ROW's id is the outer array's length, so the cap
		// binds it (generator#387), and the row's own element count is capped
		// beside it -- two bounds, id first, both LimitExceeded. The row is still
		// CLEARED on open even here: §7.4 replacement is a semantics rule, so it does
		// not depend on the bound being a schema `maxcount` (generator#509). What the
		// missing bound suppresses is the pre-size, and only that.
		"(sofab::ArrayKind::Unsigned, _Loc::Root_mat, _) => { if let Err(_e) = sofab::seq::check_index(id, sofab::seq::Bound::Cap(MAX_DYN_ARRAY_COUNT)) { self.refuse(_e); self.afill = 0; return; }; if count > MAX_DYN_ARRAY_COUNT { self.lim = true; self.afill = 0; return; }; if self.lim { return; }; if let Err(_e) = sofab::seq::reuse_row(&mut self.m.mat, &mut self.lv[1], id, sofab::seq::Bound::Cap(MAX_DYN_ARRAY_COUNT)) { self.refuse(_e); self.afill = 0; return; } self._ix0 = id as usize; },",
		"(_Loc::Root_mat, _) => { if self.afill == 0 { return; } self.afill -= 1; if value > 4294967295 { self.inv = true; self.afill = 0; return; }; { if !self.lim { if let Some(_r) = self.m.mat.get_mut(self._ix0) { _r.push(value as u32); }; } }; },",
		// Unbounded string/blob: declared total checked at the top of the callback,
		// scalar fields and wrapper-sequence string elements alike.
		"(_Loc::Root, 0) => if total > MAX_DYN_STRING_LEN { self.lim = true; return; },",
		"(_Loc::Root_sa, _) => if total > MAX_DYN_STRING_LEN { self.lim = true; return; },",
		"(_Loc::Root, 3) => if total > MAX_DYN_BLOB_LEN { self.lim = true; return; },",
		// try_decode surfaces the flag as LimitExceeded.
		"if limited { return Err(DecodeError::Sofab(sofab::Error::LimitExceeded)); }",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("message.rs (limits) missing %q", want)
		}
	}
	// Precedence order in try_decode: inv first, then lim, then err.
	invIdx := strings.Index(m, "if invalid { return Err(DecodeError::Sofab(sofab::Error::InvalidMsg)); }")
	limIdx := strings.Index(m, "if limited { return Err(DecodeError::Sofab(sofab::Error::LimitExceeded)); }")
	errIdx := strings.Index(m, "if overflow { return Err(DecodeError::Sofab(sofab::Error::BufferFull)); }")
	if invIdx < 0 || limIdx < 0 || errIdx < 0 || !(invIdx < limIdx && limIdx < errIdx) {
		t.Errorf("try_decode checks out of order: inv=%d lim=%d err=%d (want inv < lim < err)", invIdx, limIdx, errIdx)
	}
	// ...and AHEAD of feed's own verdict, so a message that declares an over-cap
	// count/length and then STOPS reports LimitExceeded rather than Incomplete.
	// The cap was decided at the header (§6.2.1) and the rejection is terminal
	// (§6.3): no continuation can lift it, so Incomplete would tell the caller to
	// feed bytes that cannot help -- which is precisely what a hostile sender
	// wants, a connection held open at the cost of a truncated header. A
	// structural INVALID from feed still dominates the cap (§5.2.3), so that
	// check stays in front of it.
	fedIdx := strings.Index(m, "\n        if fed? == sofab::Status::Incomplete {")
	fedInvIdx := strings.Index(m, "if let Err(sofab::Error::InvalidMsg) = fed { return Err(DecodeError::Sofab(sofab::Error::InvalidMsg)); }")
	if fedIdx < 0 || fedInvIdx < 0 || !(invIdx < fedInvIdx && fedInvIdx < limIdx && limIdx < fedIdx) {
		t.Errorf("try_decode must report LimitExceeded before feed's Incomplete, and a structural InvalidMsg before both: inv=%d fedInv=%d lim=%d fed=%d", invIdx, fedInvIdx, limIdx, fedIdx)
	}
	// The same order on the streaming surface. feed() must surface the crossed cap
	// on the very chunk that crossed it -- §6.3 calls the rejection terminal, and a
	// decoder that answers Ok(()) and waits for finish() keeps a refused stream
	// alive for exactly as long as the sender likes.
	feedFn := m[strings.Index(m, "pub fn feed(&mut self, chunk: &[u8])"):]
	feedFn = feedFn[:strings.Index(feedFn, "pub fn finish(")]
	if !strings.Contains(feedFn, "if self.lim { return Err(sofab::Error::LimitExceeded); }") {
		t.Errorf("Decoder::feed must surface a crossed cap on the feed that crossed it:\n%s", feedFn)
	}
	finishFn := m[strings.Index(m, "pub fn finish("):]
	finishFn = finishFn[:strings.Index(finishFn, "Ok(self.m)")]
	finLim := strings.Index(finishFn, "if self.lim { return Err(DecodeError::Sofab(sofab::Error::LimitExceeded)); }")
	finProbe := strings.Index(finishFn, "if self.feed(&[])? == sofab::Status::Incomplete {")
	if finLim < 0 || finProbe < 0 || finLim > finProbe {
		t.Errorf("Decoder::finish must check the cap ahead of the end-of-input probe: lim=%d probe=%d\n%s", finLim, finProbe, finishFn)
	}
	// The BOUNDED array (barr, id 2, fixed [i32; 3]) must NOT get a limit guard:
	// its schema count governs it (generator#100 over-count guard).
	if strings.Contains(m, "(_Loc::Root, 2) => { if count > MAX_DYN_ARRAY_COUNT") {
		t.Error("bounded array barr must not get a limit guard")
	}

	// No keys configured -> the target's finite DEFAULTS, not "unlimited"
	// (§9.5, generator#385). Rust std is on the server tier.
	plain := gen(map[string]any{})
	for _, want := range []string{
		"const MAX_DYN_ARRAY_COUNT: usize = 65536;",
		"const MAX_DYN_STRING_LEN: usize = 1048576;",
		"const MAX_DYN_BLOB_LEN: usize = 4194304;",
		"if limited { return Err(DecodeError::Sofab(sofab::Error::LimitExceeded)); }",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("default limits missing %q", want)
		}
	}

	// corelib-rs-no-std: the keys are inert there (every field is schema-bounded,
	// and that corelib has no Error::LimitExceeded) — no constants, no guards.
	// The schema is the bounded one, since no_std requires a bound in both storage
	// modes; the caps being inert is exactly what makes that consistent.
	noStdCfg := map[string]any{"corelib": "rs-no-std", "allow_dynamic": true}
	for k, v := range limitsCfg {
		noStdCfg[k] = v
	}
	boundedSrc := `version: 1
messages:
  dyn:
    payload:
      s:    { id: 0, type: string, maxlen: 16 }
      arr:  { id: 1, type: array, maxcount: 4, items: { type: u64 } }
      barr: { id: 2, type: array, maxcount: 3, items: { type: i32 } }
      b:    { id: 3, type: blob, maxlen: 8 }
      sa:   { id: 4, type: array, maxcount: 4, items: { type: string, maxlen: 16 } }
`
	n := moduleFromYAML(t, boundedSrc, noStdCfg)
	for _, notWant := range []string{"MAX_DYN_", "LimitExceeded"} {
		if strings.Contains(n, notWant) {
			t.Errorf("rs-no-std must ignore max_dyn_* keys, found %q", notWant)
		}
	}
}

// TestRustMetadataComments checks that message-definition metadata is rendered
// into the generated source: enum-constant descriptions and bitfield-flag
// descriptions (plus a `(default: true/false)` note when the flag has a schema
// default) as rustdoc `///` lines, and a deprecated field carrying both the
// native `#[deprecated]` attribute and a `**Deprecated.**` doc note, with
// `#[allow(deprecated)]` over the impl blocks that read it so the crate stays
// warning-clean.
func TestRustMetadataComments(t *testing.T) {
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
      legacyId: { id: 0, type: u32, description: "Old identifier.", deprecated: true }
      mode:     { id: 1, type: enum, enum: { $ref: "#/$defs/enum/Mode" } }
      status:   { id: 2, type: bitfield, bits: { $ref: "#/$defs/bitfield/StatusFlags" } }
`
	doc, err := parser.Parse([]byte(src), "meta.yaml")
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
		t.Helper()
		files, err := (&Backend{}).Generate(s, cfg)
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		for _, f := range files {
			if f.Path == "src/message.rs" {
				return string(f.Content)
			}
		}
		t.Fatal("no module")
		return ""
	}

	// Both profiles must render the metadata identically.
	for _, cfg := range []map[string]any{{}, {"corelib": "rs-no-std", "allow_dynamic": true}} {
		m := gen(cfg)
		for _, want := range []string{
			// Enum-constant descriptions.
			"    /// Node is powered down.\n    pub const OFF: i8 = 0;",
			"    /// Node is sampling and transmitting.\n    pub const ACTIVE: i8 = 1;",
			// Bitfield-flag description + default note (and no note when no default).
			"    /// Node has completed initialization. (default: true)\n    pub const READY: u8 = 1 << 0;",
			"    /// Core temperature exceeded the safe threshold.\n    pub const OVERHEATED: u8 = 1 << 1;",
			// Deprecated field: doc note + native attribute on the field.
			"    /// Old identifier.\n    ///\n    /// **Deprecated.**\n    #[deprecated]\n    pub legacyId: u32,",
			// Warning suppression over the impl blocks that read the field.
			"#[allow(deprecated)]\nimpl Default for Telemetry {",
			"#[allow(deprecated)]\nimpl Telemetry {",
			"#[allow(deprecated)]\nimpl<'a> sofab::Visitor for _V<'a> {",
		} {
			if !strings.Contains(m, want) {
				t.Errorf("message.rs (%v) missing %q", cfg, want)
			}
		}
		// A default-less flag must not gain a (default: ...) note.
		if strings.Contains(m, "Core temperature exceeded the safe threshold. (default") {
			t.Errorf("message.rs (%v): flag with no schema default must not carry a default note", cfg)
		}
	}
}

func TestRustDeterministic(t *testing.T) {
	if exampleModule(t, map[string]any{}) != exampleModule(t, map[string]any{}) {
		t.Fatal("Rust generation not deterministic")
	}
}

// moduleFromYAML runs the full parse->validate->IR pipeline over an inline
// schema and returns the generated src/message.rs.
func moduleFromYAML(t *testing.T, src string, cfg map[string]any) string {
	t.Helper()
	for _, f := range filesFromYAML(t, src, cfg) {
		if f.Path == "src/message.rs" {
			return string(f.Content)
		}
	}
	t.Fatal("no module")
	return ""
}

// filesFromYAML generates every file of an inline schema under cfg.
func filesFromYAML(t *testing.T, src string, cfg map[string]any) []generator.File {
	t.Helper()
	doc, err := parser.Parse([]byte(src), "inline.yaml")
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
		t.Fatalf("generate: %v", err)
	}
	return files
}

// TestRustReservedTypeNames: a schema type whose identifier lands on a name the
// module spends itself -- `DecodeError`, a prelude name, the keyword `Self` --
// takes the escape (a trailing `_`), and is never refused (ARCHITECTURE §8,
// "Naming"). A corelib or serde name is not reserved at all: the module spells
// those as paths. Roles are built from the unescaped identifier.
func TestRustReservedTypeNames(t *testing.T) {
	m := moduleFromYAML(t, `
version: 1
messages:
  decode_error: { payload: { a: { id: 0, type: u32 } } }
  vec: { payload: { a: { id: 0, type: u32 } } }
  self: { payload: { a: { id: 0, type: u32 } } }
  i_stream: { payload: { a: { id: 0, type: u32 } } }
  decode_errors: { payload: { a: { id: 0, type: u32 } } }
`, map[string]any{})
	for _, want := range []string{
		"pub struct DecodeError_ {",
		"pub struct Vec_ {",
		"pub struct Self_ {",
		"pub struct IStream {",
		"pub struct DecodeErrors {",
		"pub use _DecodeError__Decode::_Decoder as DecodeError__Decoder;",
		"pub use _Vec__Decode::_Decoder as Vec__Decoder;",
		"pub enum DecodeError {",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("missing %q", want)
		}
	}
}

// A `maxcount: N` array is fixed-length: the encoder emits only the elements up to
// the last non-default one and the decoder rebuilds the trailing default run
// from N (MESSAGE_SPEC §3). A dynamic (count-less) array has no N to refill
// from, so its trailing default elements are significant and must survive.
// TestRustOverIndexWrapperArray: on the std profile a fixed-count wrapper array
// (string/blob/struct elements) rejects an element id >= N as INVALID (self.inv,
// surfaced as Error::InvalidMsg) before the Vec grows (issue #142 / MESSAGE_SPEC
// §5.1/§7). A dynamic array keeps every index. On the no_std (heapless) profile a
// string/blob element now rejects the same way — the guard fires ahead of the
// heapless capacity drop, so the verdict matches std instead of silently dropping
// (issue #149 / F-0013 / MESSAGE_SPEC §7.1). A dynamic array still keeps every
// index. Since generator#247 a STRUCT element rejects through the same clause on
// both profiles: it is placed at out[id], so the reject has to run before the
// gap-fill — which converges the last over-index axis and, on no_std, keeps the
// index inside the heapless capacity instead of dropping the element silently.
func TestRustOverIndexWrapperArray(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      bs: { id: 0, type: array, maxcount: 4, items: { type: string, maxlen: 16 } }
      bb: { id: 1, type: array, maxcount: 3, items: { type: blob,   maxlen: 16 } }
      bp: { id: 2, type: array, maxcount: 2, items: { type: struct, fields: { x: { id: 0, type: i32 } } } }
      ds: { id: 3, type: array, items: { type: string } }
`
	// std profile: rejects.
	m := moduleFromYAML(t, src, map[string]any{})
	// The count-less `ds` resolves a receiver cap for the module, so every one of
	// these arms also carries the generator#518 refusal of an ALREADY-crossed cap,
	// between the schema reject and the gap fill it fronts. Spelled out rather
	// than elided: the ORDER is the property -- the inv reject first, so a
	// doubly-bad message keeps answering InvalidMsg.
	for _, want := range []string{
		"if self.lim { if let Err(_e) = sofab::seq::check_index(id, sofab::seq::Bound::Schema(4)) { self.refuse(_e); } return; }; match sofab::seq::reuse_leaf(&mut self.m.bs, &mut self.lv[0], id, sofab::seq::Bound::Schema(4), <String>::clear)",          // bounded string
		"if self.lim { if let Err(_e) = sofab::seq::check_index(id, sofab::seq::Bound::Schema(3)) { self.refuse(_e); } return; }; match sofab::seq::reuse_leaf(&mut self.m.bb, &mut self.lv[1], id, sofab::seq::Bound::Schema(3), <Vec<u8>>::clear)",         // bounded blob
		"if self.lim { if let Err(_e) = sofab::seq::check_index(id, sofab::seq::Bound::Schema(2)) { self.refuse(_e); } return; }; if let Err(_e) = sofab::seq::reuse_elem(&mut self.m.bp, &mut self.lv[2], id, sofab::seq::Bound::Schema(2), <M_Bp>::reset)", // bounded struct
	} {
		if !strings.Contains(m, want) {
			t.Errorf("std message.rs missing over-index guard %q", want)
		}
	}
	// The dynamic string array is bounded by the receiver cap, never by a
	// schema count it does not have (§6.2.1: exactly one of the two).
	if !strings.Contains(m, "sofab::seq::reuse_leaf(&mut self.m.ds, &mut self.lv[3], id, sofab::seq::Bound::Cap(MAX_DYN_ARRAY_COUNT), <String>::clear)") {
		t.Errorf("dynamic string array must be bounded by the receiver cap:\n%s", m)
	}
	// no_std profile: a string/blob element rejects an over-index id ahead of the
	// heapless capacity drop, converging with std (issue #149 / F-0013).
	// no_std requires a bound on every array in both storage modes, so its leg
	// drops the deliberately count-less `ds` — a dynamic array is a std-profile
	// shape by construction, and the guard under test here is the bounded one.
	srcNoStd := strings.Replace(src, "      ds: { id: 3, type: array, items: { type: string } }\n", "", 1)
	mn := moduleFromYAML(t, srcNoStd, map[string]any{"corelib": "rs-no-std", "allow_dynamic": true})
	for _, want := range []string{
		"(_Loc::Root_bs, _) => { match sofab::seq::reserve_elem(&mut self.m.bs, id, sofab::seq::Bound::Schema(4)) { Ok(_e) => { _e.clear(); let _ = _e.push_str(_s);",          // bounded string
		"(_Loc::Root_bb, _) => { match sofab::seq::reserve_elem(&mut self.m.bb, id, sofab::seq::Bound::Schema(3)) { Ok(_e) => { _e.clear(); let _ = _e.extend_from_slice(_b);", // bounded blob
		"(_Loc::Root_bp, _) => { if let Err(_e) = sofab::seq::reserve_elem(&mut self.m.bp, id, sofab::seq::Bound::Schema(2))",                                                  // bounded struct (generator#247)
	} {
		if !strings.Contains(mn, want) {
			t.Errorf("no_std message.rs missing over-index guard %q:\n%s", want, mn)
		}
	}
	// Dynamic string array (ds) is the alloc fallback under allow_dynamic (cap -1),
	// so it still carries no over-index guard.
	if strings.Contains(mn, "self.m.ds") {
		t.Errorf("no_std leg must not carry the dropped count-less array:\n%s", mn)
	}
}

// TestRustPostLimitMaterialisation: once a receiver cap has been crossed, every
// arm that MATERIALISES a container refuses before it grows one (generator#518).
//
// The sticky `lim` flag has stopped a later count-less array's ELEMENTS since
// generator#102, and until this it stopped nothing else: the gap fill in
// array_begin/sequence_begin, a wrapper element's own store and the growth those
// drive all ran on for the rest of a refused message's bytes, so the refused
// decode allocated to the byte what an accepted one does -- 1,572,875 bytes for a
// single array<string> element at index 65535 under a 65536 cap, measured, breach
// or no breach. tests/conformance/rust/post_limit_fill.rs measures the outcome;
// this pins the shape and, above all, the ORDER.
//
// THE ORDER IS THE PROPERTY. `self.inv` dominates `self.lim` at finish, so the
// refusal must sit AFTER the arm's own index/count rejects: ahead of them it
// would move a doubly-bad message's verdict from InvalidMsg to LimitExceeded.
func TestRustPostLimitMaterialisation(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      s:    { id: 0, type: string }
      nums: { id: 1, type: array, items: { type: u32 } }
      mat:  { id: 2, type: array, items: { type: array, items: { type: u32 } } }
      strs: { id: 3, type: array, items: { type: string } }
      blbs: { id: 4, type: array, items: { type: blob } }
      objs: { id: 5, type: array, items: { type: struct, fields: { x: { id: 0, type: u32 } } } }
      rows: { id: 6, type: array, items: { type: array, items: { type: string } } }
      bstr: { id: 7, type: array, maxcount: 4, items: { type: string } }
`
	m := moduleFromYAML(t, src, map[string]any{})
	for _, want := range []string{
		// A wrapper element's own store, string and blob: the refusal sits between
		// the over-index reject and the gap fill it fronts.
		"(_Loc::Root_strs, _) => { if self.lim { return; }; match sofab::seq::reuse_leaf(&mut self.m.strs, &mut self.lv[1], id, sofab::seq::Bound::Cap(MAX_DYN_ARRAY_COUNT), <String>::clear)",
		"(_Loc::Root_blbs, _) => { if self.lim { return; }; match sofab::seq::reuse_leaf(&mut self.m.blbs, &mut self.lv[2], id, sofab::seq::Bound::Cap(MAX_DYN_ARRAY_COUNT), <Vec<u8>>::clear)",
		// A struct element and a wrapper ROW are placed by sequence_begin, which
		// grows the outer container before descending; refusing there is what keeps
		// the gap fill from running.
		"(_Loc::Root_objs, _) => { if self.lim { return; }; if let Err(_e) = sofab::seq::reuse_elem(&mut self.m.objs, &mut self.lv[3], id, sofab::seq::Bound::Cap(MAX_DYN_ARRAY_COUNT), <M_Objs>::reset)",
		"(_Loc::Root_rows, _) => { if self.lim { return; }; if let Err(_e) = sofab::seq::reuse_row(&mut self.m.rows, &mut self.lv[4], id, sofab::seq::Bound::Cap(MAX_DYN_ARRAY_COUNT))",
		// The inner string element of that row, one level down -- below an array
		// element, so it is not a reused array and keeps reserve_elem (generator#755).
		"(_Loc::Root_rows_e, _) => { if self.lim { return; }; match sofab::seq::reserve_elem(&mut self.m.rows[self._ix",
		// A NATIVE row header: both of its own rejects first (each disarming the
		// fill, generator#508), then the refusal, then the reservation.
		"_Loc::Root_mat, _) => { if let Err(_e) = sofab::seq::check_index(id, sofab::seq::Bound::Cap(MAX_DYN_ARRAY_COUNT)) { self.refuse(_e); self.afill = 0; return; }; if count > MAX_DYN_ARRAY_COUNT { self.lim = true; self.afill = 0; return; }; if self.lim { return; }; if let Err(_e) = sofab::seq::reuse_row(&mut self.m.mat, &mut self.lv[0], id, sofab::seq::Bound::Cap(MAX_DYN_ARRAY_COUNT))",
		// A schema-COUNTED wrapper array keeps its own InvalidMsg bound INSIDE
		// the refusal: the index is still checked through the corelib, so an
		// over-count element keeps answering InvalidMsg in a refused message,
		// and nothing grows.
		"(_Loc::Root_bstr, _) => { if self.lim { if let Err(_e) = sofab::seq::check_index(id, sofab::seq::Bound::Schema(4)) { self.refuse(_e); } return; }; match sofab::seq::reuse_leaf(&mut self.m.bstr, &mut self.lv[5], id, sofab::seq::Bound::Schema(4), <String>::clear)",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("message.rs missing post-limit refusal %q:\n%s", want, m)
		}
	}
	// It never precedes a reject that would have set inv, which is what keeps the
	// verdict where it was.
	for _, bad := range []string{
		"if self.lim { return; }; if let Err(_e) = sofab::seq::check_index(",
		"if self.lim { return; }; if count >",
	} {
		if strings.Contains(m, bad) {
			t.Errorf("post-limit refusal must follow the arm's own rejects, found %q", bad)
		}
	}
	// The count-less NATIVE leaf array is untouched: its elements have been dropped
	// at the store since generator#102 and its array_begin arm allocates nothing,
	// so there is no container there to refuse (generator#511 keeps that test).
	if !strings.Contains(m, "(sofab::ArrayKind::Unsigned, _Loc::Root, 1) => { if count > MAX_DYN_ARRAY_COUNT { self.lim = true; self.afill = 0; return; }; self.m.nums.clear() },") {
		t.Errorf("the count-less native leaf arm must be unchanged:\n%s", m)
	}
	if !strings.Contains(m, "{ if !self.lim { self.m.nums.push(value as u32); } }") {
		t.Errorf("the count-less native element store must keep its lim test (generator#511):\n%s", m)
	}

	// No cap, no refusal: a schema that leaves nothing unbounded resolves no
	// limits, has no `lim` slot at all, and must emit none of this.
	const bounded = `
version: 1
messages:
  m:
    payload:
      strs: { id: 0, type: array, maxcount: 4, items: { type: string, maxlen: 8 } }
      objs: { id: 1, type: array, maxcount: 2, items: { type: struct, fields: { x: { id: 0, type: u32 } } } }
`
	b := moduleFromYAML(t, bounded, map[string]any{})
	if strings.Contains(b, "self.lim") {
		t.Errorf("a fully bounded schema must carry no lim state at all:\n%s", b)
	}
	// And neither does the no_std profile, where checkBounded has already refused
	// every unbounded field and no cap exists to cross.
	n := moduleFromYAML(t, bounded, map[string]any{"corelib": "rs-no-std", "no_std": true})
	if strings.Contains(n, "self.lim") {
		t.Errorf("no_std must carry no lim refusal:\n%s", n)
	}
}

// TestRustMaxlenReject: a bounded string/blob (scalar or wrapper-array element)
// rejects a wire byte length above its schema maxlen as INVALID (self.inv) before
// the read, never truncated (MESSAGE_SPEC §7.1). The comparison happens ONCE, in
// fixlen_begin at the LENGTH WORD (#594), on BOTH profiles — on no_std `inv` is
// what outranks the heapless BufferFull the accumulator would otherwise report
// for the same payload, at feed() and at finish() alike, so the outcome stays
// INVALID.
func TestRustMaxlenReject(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      s:  { id: 0, type: string, maxlen: 8 }
      b:  { id: 1, type: blob,   maxlen: 8 }
      sa: { id: 2, type: array, maxcount: 3, items: { type: string, maxlen: 5 } }
      ds: { id: 3, type: string }
`
	// no_std requires a maxlen on every string in both storage modes, so its leg
	// drops the deliberately unbounded `ds`; the bounded rejects are the point.
	srcNoStd := strings.Replace(src, "      ds: { id: 3, type: string }\n", "", 1)
	for _, cfg := range []map[string]any{
		{},                                       // std
		{"corelib": "rs-no-std", "no_std": true}, // no_std must also reject as INVALID
	} {
		in := src
		if cfg["corelib"] == "rs-no-std" {
			in = srcNoStd
		}
		m := moduleFromYAML(t, in, cfg)
		for _, want := range []string{
			"(_Loc::Root, 0) => if total > 8 { self.inv = true; return; },", // scalar string
			"(_Loc::Root, 1) => if total > 8 { self.inv = true; return; },", // scalar blob
			// The wrapper element's bound rides the same length-word arm as its
			// array's over-index bound, over-index first.
			"(_Loc::Root_sa, _) => { if let Err(_e) = sofab::seq::check_index(id, sofab::seq::Bound::Schema(3)) { self.refuse(_e); return; }; if total > 5 { self.inv = true; return; }; },",
		} {
			if !strings.Contains(m, want) {
				t.Errorf("message.rs (%v) missing maxlen guard %q", cfg, want)
			}
		}
		// Each bound is compared exactly once, and only in fixlen_begin (#594):
		// the payload callbacks restate none of them.
		if n := strings.Count(m, "if total > 5"); n != 1 {
			t.Errorf("(%v) the element maxlen must be compared exactly once, got %d", cfg, n)
		}
		if n := strings.Count(m, "if total > 8"); n != 2 {
			t.Errorf("(%v) want one comparison per bounded scalar (2), got %d", cfg, n)
		}
		// The unbounded string field ds carries no SCHEMA maxlen guard -- what it
		// does carry is the receiver cap, which is a different bound with a
		// different verdict (LimitExceeded, not INVALID).
		if strings.Contains(m, "(_Loc::Root, 3) => if total > 8") {
			t.Errorf("(%v) unbounded string must not carry a maxlen guard", cfg)
		}
		if cfg["corelib"] != "rs-no-std" &&
			!strings.Contains(m, "(_Loc::Root, 3) => if total > MAX_DYN_STRING_LEN { self.lim = true; return; },") {
			t.Errorf("(%v) unbounded string must carry the default receiver cap", cfg)
		}
	}
}

// MESSAGE_SPEC §3 (af536c4): `maxcount: N` is a CAPACITY, so the wire count M IS the
// array's length and nothing that carries a length may be elided. The
// trailing-default-run trim a fixed-count array used to apply is therefore gone,
// for every element family and both storage modes -- the value goes to the wire
// exactly as it stands. The corelib still ships the helpers; the generator simply
// stops calling them.
func TestRustNativeArraysAreNeverTrimmed(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      fixedu:  { id: 0, type: array, maxcount: 5, items: { type: u32 } }
      fixedi:  { id: 1, type: array, maxcount: 4, items: { type: i16 } }
      fixedf32: { id: 2, type: array, maxcount: 3, items: { type: fp32 } }
      fixedf64: { id: 3, type: array, maxcount: 3, items: { type: fp64 } }
      fixedb:  { id: 4, type: array, maxcount: 3, items: { type: boolean } }
      dynu:    { id: 5, type: array, items: { type: u32 } }
      dynf32:  { id: 6, type: array, items: { type: fp32 } }
`
	// The count-less arrays belong to corelib-rs only: corelib-rs-no-std requires a
	// bound on every array whatever no_std says, so its legs take the same schema
	// minus those two fields.
	srcBounded := strings.Replace(src, "      dynu:    { id: 5, type: array, items: { type: u32 } }\n", "", 1)
	srcBounded = strings.Replace(srcBounded, "      dynf32:  { id: 6, type: array, items: { type: fp32 } }\n", "", 1)

	for _, cfg := range []map[string]any{
		{},                       // std corelib-rs
		{"corelib": "rs-no-std"}, // #![no_std], heapless storage
		{"corelib": "rs-no-std", "allow_dynamic": true}, // #![no_std], alloc storage
		{"corelib": "rs-no-std", "no_std": false},       // no-std corelib, std crate
	} {
		in := src
		if cfg["corelib"] == "rs-no-std" {
			in = srcBounded
		}
		m := moduleFromYAML(t, in, cfg)
		if in == src {
			for _, want := range []string{
				"os.write_array_unsigned(5, &self.dynu)",
				"os.write_array_fp32(6, &self.dynf32)",
			} {
				if !strings.Contains(m, want) {
					t.Errorf("message.rs (%v) missing %q", cfg, want)
				}
			}
		}
		// A `maxcount: N` array writes exactly what it holds, like a count-less one.
		for _, want := range []string{
			"os.write_array_unsigned(0, &self.fixedu)",
			"os.write_array_signed(1, &self.fixedi)",
			"os.write_array_fp32(2, &self.fixedf32)",
			"os.write_array_fp64(3, &self.fixedf64)",
			"os.write_array_unsigned(4, &_t0)", // bool via its 0/1 u8 image
		} {
			if !strings.Contains(m, want) {
				t.Errorf("message.rs (%v) missing %q", cfg, want)
			}
		}
		// No trim of any kind, from the corelib or a local prelude.
		for _, bad := range []string{"trim_tail", "_trim_seq", "fn is_default"} {
			if strings.Contains(m, bad) {
				t.Errorf("message.rs (%v) must not contain %q -- `maxcount` is a capacity, so nothing is elided", cfg, bad)
			}
		}
	}
}

// A nested array-of-array row is written exactly as it stands too: the only
// thing the interior may drop is a row indistinguishable from absence (the empty
// one), never a trailing default ELEMENT inside a row.
func TestRustNestedArrayRowsNotTrimmed(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      grid: { id: 0, type: array, items: { type: array, maxcount: 3, items: { type: u32 } } }
`
	m := moduleFromYAML(t, src, map[string]any{})
	if strings.Contains(m, "trim_tail") || strings.Contains(m, "_trim_seq") {
		t.Errorf("nested array row must not be trimmed:\n%s", m)
	}
	// The row itself takes the positional rule: an interior EMPTY row is skipped,
	// the last row is written whatever it holds.
	if !strings.Contains(m, "if !_e0.is_empty() || _i0 + 1 == self.grid.len() {") {
		t.Errorf("a native row must take the interior-sparse / last-always rule:\n%s", m)
	}
}

// `maxcount: N` is a CAPACITY, never a length (MESSAGE_SPEC §3), so it materializes
// nothing: a fresh count:N array is EMPTY, and a declared `default` shorter than N
// stands exactly as written rather than being tail-padded out to N. The omit
// guard compares against that same unpadded literal, so a field sitting on its
// default is still omitted.
func TestRustCountDoesNotPadTheDefault(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      short: { id: 0, type: array, maxcount: 5, items: { type: u32 }, default: [1, 2] }
      none:  { id: 1, type: array, maxcount: 3, items: { type: u32 } }
      fullf: { id: 2, type: array, maxcount: 2, items: { type: fp32 }, default: [1.5] }
      boolp: { id: 3, type: array, maxcount: 3, items: { type: boolean }, default: [true] }
`
	for _, tc := range []struct {
		name  string
		cfg   map[string]any
		wants []string
	}{
		{"std", map[string]any{}, []string{
			"short: vec![1, 2],",
			"none: Vec::new(),",
			"fullf: vec![1.5],",
			"boolp: vec![true],",
		}},
		{"no-std-static", map[string]any{"corelib": "rs-no-std"}, []string{
			"short: { let mut _v = heapless::Vec::new(); let _ = _v.extend_from_slice(&[1, 2]); _v },",
			"none: heapless::Vec::new(),",
			"fullf: { let mut _v = heapless::Vec::new(); let _ = _v.extend_from_slice(&[1.5]); _v },",
			"boolp: { let mut _v = heapless::Vec::new(); let _ = _v.extend_from_slice(&[true]); _v },",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := moduleFromYAML(t, src, tc.cfg)
			for _, want := range tc.wants {
				if !strings.Contains(m, want) {
					t.Errorf("message.rs missing %q:\n%s", want, m)
				}
			}
			// The write guard reads the SAME unpadded literal.
			if !strings.Contains(m, "if self.short[..] != [1, 2][..] {") {
				t.Errorf("the omit guard must compare against the unpadded default:\n%s", m)
			}
			// A default-less count:N array is default only when EMPTY: an all-zero
			// N-element value is a length-N array and stays on the wire.
			if !strings.Contains(m, "if !self.none.is_empty() {") {
				t.Errorf("a default-less count:N array must be omitted only when empty:\n%s", m)
			}
		})
	}
}

// The wrapper half of the same rule: a `maxcount: N` wrapper array is constructed
// EMPTY on every profile. `maxcount` sizes the container's capacity (heapless::Vec<_,
// N> under no_std) and bounds the decode, but it never adds elements, so the
// field's initial value is the empty array -- the same value an absent field
// decodes back to, and the same one its dropping closer omits.
func TestRustCountNWrapperArrayStartsEmpty(t *testing.T) {
	const src = `
version: 1
$defs:
  struct:
    Kv:
      k: { id: 0, type: u32 }
messages:
  m:
    payload:
      strs:    { id: 0, type: array, maxcount: 3, items: { type: string, maxlen: 8 } }
      blobs:   { id: 1, type: array, maxcount: 2, items: { type: blob, maxlen: 4 } }
      structs: { id: 2, type: array, maxcount: 2, items: { type: struct, fields: { $ref: '#/$defs/struct/Kv' } } }
      rows:    { id: 3, type: array, maxcount: 2, items: { type: array, maxcount: 2, items: { type: string, maxlen: 4 } } }
      nums:    { id: 4, type: array, maxcount: 3, items: { type: u32 } }
`
	for _, tc := range []struct {
		name string
		cfg  map[string]any
		ctor string
	}{
		{"std", map[string]any{}, "Vec::new()"},
		{"no-std-static", map[string]any{"corelib": "rs-no-std"}, "heapless::Vec::new()"},
		{"no-std-dynamic", map[string]any{"corelib": "rs-no-std", "allow_dynamic": true}, "alloc::vec::Vec::new()"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := moduleFromYAML(t, src, tc.cfg)
			for _, field := range []string{"strs", "blobs", "structs", "rows", "nums"} {
				want := fmt.Sprintf("%s: %s,", field, tc.ctor)
				if !strings.Contains(m, want) {
					t.Errorf("message.rs missing %q:\n%s", want, m)
				}
			}
			// No fill of any kind, at construction or when the scope closes.
			if strings.Contains(m, "while _v.len() <") {
				t.Errorf("a count:N array must not be pre-filled -- count is a capacity:\n%s", m)
			}
			for _, field := range []string{"strs", "structs"} {
				if strings.Contains(m, fmt.Sprintf("while self.m.%s.len() < ", field)) {
					t.Errorf("a count:N array must not be filled to N on sequence_end:\n%s", m)
				}
			}
		})
	}
}

// The count-less half of the same rule: a DYNAMIC wrapper array has no N to
// materialize and must stay empty (std profile only -- no_std requires a bound).
func TestRustDynamicWrapperArrayStaysEmpty(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      dyns: { id: 0, type: array, items: { type: string, maxlen: 8 } }
`
	m := moduleFromYAML(t, src, map[string]any{})
	if !strings.Contains(m, "dyns: Vec::new(),") {
		t.Errorf("a dynamic wrapper array must default to the empty container:\n%s", m)
	}
}

// Decode side of MESSAGE_SPEC §3: the wire count M IS the array's length, so a
// present native array is CLEARED and then collects exactly the M elements that
// arrived -- no pre-size to N, no wipe of a schema-default tail, no refill of
// [M, N). The over-count reject stays at the count header (generator#216): it must
// be decided before the elements are read, so INVALID dominates a truncated tail
// (§5.2). Both storage modes take the same shape now that a count:N native array
// is a capacity-bounded container rather than an inline [T; N].
func TestRustNativeArrayDecodeClearsAndCollects(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      defd:   { id: 0, type: array, maxcount: 5, items: { type: u32 }, default: [1, 2, 3] }
      nodef:  { id: 2, type: array, maxcount: 3, items: { type: u32 } }
      fdef:   { id: 3, type: array, maxcount: 3, items: { type: fp32 }, default: [1.5] }
`
	// The clear is followed by a reserve_exact of the just-checked count on a
	// DYNAMIC container and by nothing at all on a heapless one, whose capacity is
	// already in its type (generator#505). TestRustBoundedArrayReservesTheWireCount
	// owns that split; here it is only spelled so these arms stay pinned whole.
	for _, tc := range []struct {
		cfg  map[string]any
		size func(field string) string
	}{
		{map[string]any{}, func(f string) string { return "; self.m." + f + ".reserve_exact(count)" }},
		{map[string]any{"corelib": "rs-no-std"}, func(string) string { return "" }},
	} {
		cfg := tc.cfg
		m := moduleFromYAML(t, src, cfg)
		for _, want := range []string{
			"(sofab::ArrayKind::Unsigned, _Loc::Root, 0) => { if count > 5 { self.inv = true; self.afill = 0; return; }; self.m.defd.clear()" + tc.size("defd") + " },",
			"(sofab::ArrayKind::Unsigned, _Loc::Root, 2) => { if count > 3 { self.inv = true; self.afill = 0; return; }; self.m.nodef.clear()" + tc.size("nodef") + " },",
			// The fp32 array's arm is keyed to its own subtype, so an fp64 header
			// at id 3 never reaches this bound (generator#259).
			"(sofab::ArrayKind::Fp32, _Loc::Root, 3) => { if count > 3 { self.inv = true; self.afill = 0; return; }; self.m.fdef.clear()" + tc.size("fdef") + " },",
		} {
			if !strings.Contains(m, want) {
				t.Errorf("message.rs (%v) missing %q:\n%s", cfg, want, m)
			}
		}
		// The elements are collected, not written into a pre-sized tail: no resize,
		// no indexed store, and no fill index on the visitor at all.
		for _, bad := range []string{".resize(", "self.ai", "= [0; 5]"} {
			if strings.Contains(m, bad) {
				t.Errorf("message.rs (%v) must not contain %q -- M is the length:\n%s", cfg, bad, m)
			}
		}
		if !strings.Contains(m, "self.m.defd.push(value as u32)") {
			t.Errorf("message.rs (%v) must collect elements by push:\n%s", cfg, m)
		}
	}
}

// A NESTED ROW's own `maxcount` must bound its elements, exactly like the
// top-level over-count reject above (generator#216 / F-0032).
//
// The defect this pins: array_begin's row arm checked only the ROW id against the
// OUTER count and then opened the row, so the row's inner `count: M` was not a
// decode bound at all. On corelib-rs a `maxcount: 3` row filled to whatever element
// count the header announced (measured: 200_000 elements from a 583 KB message,
// accepted); on rs-no-std the elements past the heapless capacity were dropped
// and the message was ALSO accepted -- the two profiles disagreeing on the same
// bytes, which §7.1 convergence (issue #149 / F-0013) forbids. Both must be
// INVALID, decided at the count header so it dominates a truncated tail (§5.2).
//
// The reject must also DISARM the fill: array_begin arms afill with the announced
// count before the arm runs, so a reject that only returned left the rejected
// row's elements streaming into whatever row the index slot still named (measured:
// an over-index row's 64 elements grew the legal row 0 from 3 to 67).
func TestRustNestedRowInnerCountBoundsItsElements(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      mat:  { id: 0, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: u32 } } }
      fmat: { id: 1, type: array, maxcount: 2, items: { type: array, maxcount: 4, items: { type: fp32 } } }
`
	for _, cfg := range []map[string]any{{}, {"corelib": "rs-no-std"}} {
		m := moduleFromYAML(t, src, cfg)
		for _, want := range []string{
			// row id vs the OUTER count, then element count vs the INNER count,
			// both before the row is opened or grown, both disarming the fill.
			"(sofab::ArrayKind::Unsigned, _Loc::Root_mat, _) => { if let Err(_e) = sofab::seq::check_index(id, sofab::seq::Bound::Schema(2)) { self.refuse(_e); self.afill = 0; return; }; if count > 3 { self.inv = true; self.afill = 0; return; }; ",
			"(sofab::ArrayKind::Fp32, _Loc::Root_fmat, _) => { if let Err(_e) = sofab::seq::check_index(id, sofab::seq::Bound::Schema(2)) { self.refuse(_e); self.afill = 0; return; }; if count > 4 { self.inv = true; self.afill = 0; return; }; ",
		} {
			if !strings.Contains(m, want) {
				t.Errorf("message.rs (%v) missing %q:\n%s", cfg, want, m)
			}
		}
		// The reject is at the header, not at the element store: the store stays a
		// plain guarded push (a per-element bound would let a truncated over-count
		// row report INCOMPLETE instead of INVALID).
		if !strings.Contains(m, "if let Some(_r) = self.m.mat.get_mut(self._ix0) {") {
			t.Errorf("message.rs (%v) row store must stay unconditional:\n%s", cfg, m)
		}
	}
}

// TestRustArrayAtScalarIdSkips: an ARRAY header delivered to a SCALAR-declared
// field id is a wire-type contradiction and must be skipped like an unknown id
// (MESSAGE_SPEC §7.3, issues #183 for integers and #193 for fp). corelib-rs
// streams array elements through the very unsigned()/signed()/fp32()/fp64()
// callbacks a lone scalar uses, so the id dispatch alone cannot tell them apart;
// array_begin arms `askip` with the announced count and the scalar callbacks
// discard exactly that many. A legitimately declared array of the matching
// element kind disarms it (integer arrays under Unsigned/Signed, fp32 arrays
// under Fp32, fp64 arrays under Fp64 -- generator#259), and a schema with no
// native array at all still emits the guard so a stray array header is skipped.
func TestRustArrayAtScalarIdSkips(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      u:  { id: 0, type: u8 }
      i:  { id: 1, type: i32 }
      ua: { id: 2, type: array, maxcount: 4, items: { type: u32 } }
      ia: { id: 3, type: array, maxcount: 4, items: { type: i32 } }
      fa: { id: 4, type: array, maxcount: 4, items: { type: fp32 } }
`
	for _, cfg := range []map[string]any{{}, {"corelib": "rs-no-std", "allow_dynamic": true}} {
		m := moduleFromYAML(t, src, cfg)
		for _, want := range []string{
			"askip: usize,", // the discard counter
			"if self.askip > 0 { self.askip -= 1; return; }", // consumed by unsigned/signed/fp32/fp64
			"self.askip = match kind {",
			"sofab::ArrayKind::Unsigned => match (self.cur, id) {",
			"(_Loc::Root, 2) => 0,",                            // declared u32 array: elements store normally
			"(_Loc::Root, 3) => 0,",                            // declared i32 array: likewise
			"sofab::ArrayKind::Fp32 => match (self.cur, id) {", // subtype-keyed fixlen arm (#259)
			"_ => count,", // every other id (scalar or unknown) discards
		} {
			if !strings.Contains(m, want) {
				t.Errorf("message.rs (%v) missing §7.3 array-at-scalar guard %q:\n%s", cfg, want, m)
			}
		}
		// The guard sits in every callback a scalar shares with array elements:
		// unsigned(), signed() and, on corelib-rs-no-std, fp32(). corelib-rs
		// delivers float array elements through fp32_run() instead, so there the
		// declared fp32 array needs no disarm either.
		wantN, wantDisarm := 2, false
		if cfg["corelib"] == "rs-no-std" {
			wantN, wantDisarm = 3, true
		}
		if n := strings.Count(m, "if self.askip > 0 { self.askip -= 1; return; }"); n != wantN {
			t.Errorf("message.rs (%v): want the §7.3 guard %d times, got %d", cfg, wantN, n)
		}
		if got := strings.Contains(m, "(_Loc::Root, 4) => 0,"); got != wantDisarm {
			t.Errorf("message.rs (%v): fp32 array disarms askip = %v, want %v", cfg, got, wantDisarm)
		}
	}

	// A schema with no native array at all still needs the guard on the std
	// profile: corelib-rs compiles every wire type in, so an array header can
	// still arrive at a scalar id. array_begin is emitted purely to arm it.
	scalarOnly := moduleFromYAML(t, `
version: 1
messages:
  m: { payload: { u: { id: 0, type: u8 } } }
`, map[string]any{})
	for _, want := range []string{
		"fn array_begin(&mut self, id: sofab::Id, kind: sofab::ArrayKind, count: usize) {",
		"self.askip = match kind {",
	} {
		if !strings.Contains(scalarOnly, want) {
			t.Errorf("scalar-only message.rs missing %q:\n%s", want, scalarOnly)
		}
	}

	// no_std, scalar-only schema: the decoder still needs the guard. §7.3 requires
	// skipping an array wire type that arrives at any id (an unknown id may carry
	// one), so the no_std decoder provisions the full wire-type set including
	// `array` regardless of the schema (generator#215 / Crucible F-0027) — same as
	// std. array_begin is emitted purely to arm the guard.
	nostdScalar := moduleFromYAML(t, `
version: 1
messages:
  m: { payload: { u: { id: 0, type: u8 } } }
`, map[string]any{"corelib": "rs-no-std"})
	for _, want := range []string{
		"fn array_begin(&mut self, id: sofab::Id, kind: sofab::ArrayKind, count: usize) {",
		"self.askip = match kind {",
	} {
		if !strings.Contains(nostdScalar, want) {
			t.Errorf("no_std scalar-only message.rs missing §7.3 array-skip guard %q (generator#215):\n%s", want, nostdScalar)
		}
	}
	// ...and the require!() guard asserts the FULL wire-type set even though the
	// schema declares no array/fp64/64-bit field: the decoder is provisioned to
	// skip any of them (generator#215).
	for _, cap := range []string{"array", "fixlen", "fp64", "sequence", "value64"} {
		if !strings.Contains(nostdScalar, "require!") || !strings.Contains(nostdScalar, cap) {
			t.Errorf("no_std scalar-only require!() must assert full wire-type set incl %q (generator#215):\n%s", cap, nostdScalar)
		}
	}
}

// TestRustFixlenArrayArmsAreKeyedByElementSubtype: a fixlen array header is
// routed by its ELEMENT SUBTYPE, not by a collapsed "fixlen" category
// (CORELIB_PLAN §4.8, generator#259 / Crucible F-0042).
//
// The corelib now reads count -> fixlen_word -> array_begin, so `kind` names the
// subtype actually on the wire (ArrayKind::Fp32 / ArrayKind::Fp64, ordinals 2 and
// 3). A declared fp32[N] must therefore appear ONLY under the Fp32 arm and a
// declared fp64[N] ONLY under Fp64, in all three of array_begin's matches.
//
// The defect this pins: with one collapsed fp arm, an fp64 header arriving at a
// declared fp32[N] id disarmed the discard counter, cleared the declared
// container and applied that field's schema `maxcount` as a bound — so a header that
// §7.3 says is a SKIPPED field could both wipe the field's value and reject the
// whole message as INVALID on a bound that was never its bound. The count word is
// read before the fixlen_word, so the bound has to sit INSIDE the kind-matched
// arm; ahead of the kind test it decides on evidence the subtype later
// contradicts.
func TestRustFixlenArrayArmsAreKeyedByElementSubtype(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      f32s: { id: 1, type: array, maxcount: 4, items: { type: fp32 } }
      f64s: { id: 2, type: array, maxcount: 6, items: { type: fp64 } }
      ints: { id: 3, type: array, maxcount: 8, items: { type: u32 } }
`
	// The dynamic profile appends a reserve_exact of the just-checked count to the
	// clear (generator#505); the heapless one appends nothing. Spelled per profile
	// rather than truncating the expectation, so these arms stay pinned to their
	// closing brace on BOTH — a prefix match would let a future edit append a
	// second statement to them unnoticed.
	for _, tc := range []struct {
		cfg  map[string]any
		size func(field string) string
	}{
		{map[string]any{}, func(f string) string { return "; self.m." + f + ".reserve_exact(count)" }},
		{map[string]any{"corelib": "rs-no-std"}, func(string) string { return "" }},
	} {
		cfg := tc.cfg
		m := moduleFromYAML(t, src, cfg)
		// Skip counter: each fp field disarms only under its own subtype's arm,
		// so the other subtype falls through to `_ => count` and is discarded.
		// corelib-rs delivers no fp element to a callback a scalar shares, so
		// there an fp header arms no discard at all.
		skip := []string{"            },\n            _ => 0,\n        };\n        self.afill"}
		if cfg["corelib"] == "rs-no-std" {
			skip = []string{
				"sofab::ArrayKind::Fp32 => match (self.cur, id) {\n                (_Loc::Root, 1) => 0,\n                _ => count,\n            },",
				"sofab::ArrayKind::Fp64 => match (self.cur, id) {\n                (_Loc::Root, 2) => 0,\n                _ => count,\n            },",
			}
		}
		for _, want := range append(skip,
			// Fill counter: same keying, so a contradicting header arms nothing.
			"sofab::ArrayKind::Fp32 => match (self.cur, id) {\n                (_Loc::Root, 1) => count,\n                _ => 0,\n            },",
			"sofab::ArrayKind::Fp64 => match (self.cur, id) {\n                (_Loc::Root, 2) => count,\n                _ => 0,\n            },",
			// Target match: keyed by (kind, loc, id), with the schema `maxcount` bound
			// and the clear both INSIDE the kind-matched arm.
			"match (kind, self.cur, id) {",
			"(sofab::ArrayKind::Fp32, _Loc::Root, 1) => { if count > 4 { self.inv = true; self.afill = 0; return; }; self.m.f32s.clear()"+tc.size("f32s")+" },",
			"(sofab::ArrayKind::Fp64, _Loc::Root, 2) => { if count > 6 { self.inv = true; self.afill = 0; return; }; self.m.f64s.clear()"+tc.size("f64s")+" },",
			// Integer arrays are unaffected: no second header word, so no subtype to
			// contradict.
			"(sofab::ArrayKind::Unsigned, _Loc::Root, 3) => { if count > 8 { self.inv = true; self.afill = 0; return; }; self.m.ints.clear()"+tc.size("ints")+" },",
		) {
			if !strings.Contains(m, want) {
				t.Errorf("message.rs (%v) missing subtype-keyed fixlen arm %q:\n%s", cfg, want, m)
			}
		}
		// The declared fp32 field must not be reachable from an Fp64 header, and
		// vice versa — the whole point of the split.
		for _, bad := range []string{
			"(sofab::ArrayKind::Fp64, _Loc::Root, 1)",
			"(sofab::ArrayKind::Fp32, _Loc::Root, 2)",
			"(_, _Loc::Root, 1)",
			"(_, _Loc::Root, 2)",
			"sofab::ArrayKind::Fixlen",
		} {
			if strings.Contains(m, bad) {
				t.Errorf("message.rs (%v) must not contain %q -- a fixlen arm is keyed to one subtype:\n%s", cfg, bad, m)
			}
		}
		// Both subtypes named => {Unsigned, Signed, Fp32, Fp64} is exhaustive, so
		// no trailing wildcard (it would be an unreachable pattern warning in the
		// generated crate).
		if strings.Contains(m, "            _ => count,\n        };") {
			t.Errorf("message.rs (%v) must not emit an unreachable catch-all when both fp arms are named:\n%s", cfg, m)
		}
	}

	// A schema that declares only ONE fp subtype must name only that variant and
	// keep the catch-all. Under corelib-rs-no-std both Fp32 and Fp64 are
	// #[cfg(feature = "fixlen")], so naming a variant the crate has no array for
	// is a needless dependency on a feature the schema does not otherwise force.
	//
	// The catch-all arms the counter at 0, NOT at count (generator#440): this
	// crate declares no fp64 anywhere, so it overrides no fp64() -- the counter
	// would never be spent, and the next unsigned()/signed() field would drain it
	// and be swallowed. Nothing is delivered for that header, so nothing is owed a
	// discard. See TestRustSkippedFpArrayDoesNotEatTheNextField.
	only32 := moduleFromYAML(t, `
version: 1
messages:
  m: { payload: { f: { id: 1, type: array, maxcount: 4, items: { type: fp32 } } } }
`, map[string]any{"corelib": "rs-no-std"})
	if !strings.Contains(only32, "sofab::ArrayKind::Fp32 => match (self.cur, id) {") {
		t.Errorf("fp32-only message.rs must name the Fp32 arm:\n%s", only32)
	}
	if strings.Contains(only32, "sofab::ArrayKind::Fp64") {
		t.Errorf("fp32-only message.rs must not name Fp64 (feature-gated under no_std):\n%s", only32)
	}
	if !strings.Contains(only32, "            _ => 0,\n        };\n        self.afill") {
		t.Errorf("fp32-only message.rs must arm the skip counter at 0 for the undelivered fp64 header:\n%s", only32)
	}

	// A schema with NO fp at all names neither variant: the generated crate must
	// compile under no_std whatever fixlen provisioning it ends up with. It
	// overrides neither fp32() nor fp64(), so BOTH fp headers arm the counter at 0
	// and one catch-all covers them (generator#440).
	noFP := moduleFromYAML(t, `
version: 1
messages:
  m: { payload: { a: { id: 1, type: array, maxcount: 4, items: { type: u16 } } } }
`, map[string]any{"corelib": "rs-no-std"})
	for _, bad := range []string{"sofab::ArrayKind::Fp32", "sofab::ArrayKind::Fp64"} {
		if strings.Contains(noFP, bad) {
			t.Errorf("fp-free message.rs must not name %q:\n%s", bad, noFP)
		}
	}
	if !strings.Contains(noFP, "            _ => 0,\n        };\n        self.afill") {
		t.Errorf("fp-free message.rs must arm the skip counter at 0 for an undeliverable fp header:\n%s", noFP)
	}
}

// TestRustSkippedFpArrayDoesNotEatTheNextField: the §7.3 discard counter is armed
// only for an array kind whose element callback the generated visitor actually
// OVERRIDES (generator#440, the rust face of the zig defect in PR #439).
//
// `Visitor` gives fp32() and fp64() default no-op bodies, and the impl emits one
// only for an fp kind the schema uses (visitorUse). Arming askip for the other
// one is not merely redundant: nothing can spend it. It survives the array, and
// the next field of a kind that IS overridden -- unsigned() and signed() always
// are -- drains it and is lost. Reproduced end to end as silent data loss on a
// fully bounded schema: `f: fp32 @2, keep: u32 @4` given an fp64 ARRAY at id 2
// followed by keep = 7 decoded COMPLETE as {"f":0.0,"keep":0} (audit 2026-09-01).
// That is also why only the fp kinds were ever affected.
func TestRustSkippedFpArrayDoesNotEatTheNextField(t *testing.T) {
	// fp32 used (so fp32() is overridden), fp64 not: the two undeclared fp kinds
	// want DIFFERENT counter values, which is the one shape that has to name a
	// variant to separate them.
	const asym = `
version: 1
messages:
  m:
    payload:
      f:    { id: 2, type: fp32 }
      keep: { id: 4, type: u32 }
`
	for _, cfg := range []map[string]any{{}, {"corelib": "rs-no-std"}} {
		m := moduleFromYAML(t, asym, cfg)
		if !strings.Contains(m, "fn fp32(&mut self, id: sofab::Id, value: f32) {") {
			t.Fatalf("message.rs (%v) should override fp32():\n%s", cfg, m)
		}
		if strings.Contains(m, "fn fp64(") {
			t.Fatalf("message.rs (%v) should NOT override fp64():\n%s", cfg, m)
		}
		// On corelib-rs-no-std Fp32 elements arrive at the overridden fp32(), so
		// they must be counted out; the fp64 header delivers nothing, so it arms
		// nothing. corelib-rs hands them to fp32_run(), which drops them, so
		// neither fp header arms anything.
		fp32Arm := ""
		if cfg["corelib"] == "rs-no-std" {
			fp32Arm = "            sofab::ArrayKind::Fp32 => count,\n"
		} else if !strings.Contains(m, "fn fp32_run(&mut self, _id: sofab::Id, _run: &[[u8; 4]]) {}") {
			t.Errorf("message.rs (%v) must drop an fp32 array at the scalar's id:\n%s", cfg, m)
		}
		want := "        self.askip = match kind {\n" +
			"            sofab::ArrayKind::Unsigned => match (self.cur, id) {\n" +
			"                _ => count,\n" +
			"            },\n" +
			"            sofab::ArrayKind::Signed => match (self.cur, id) {\n" +
			"                _ => count,\n" +
			"            },\n" +
			fp32Arm +
			"            _ => 0,\n" +
			"        };"
		if !strings.Contains(m, want) {
			t.Errorf("message.rs (%v) must arm askip only for a delivered kind; want:\n%s\ngot:\n%s", cfg, want, m)
		}
	}

	// The mirror: fp64 used, fp32 not. The named variant follows the DELIVERED
	// kind, so here it is the undelivered Fp32 that has to be named out.
	mirror := moduleFromYAML(t, `
version: 1
messages:
  m:
    payload:
      f:    { id: 2, type: fp64 }
      keep: { id: 4, type: u32 }
`, map[string]any{"corelib": "rs-no-std"})
	if !strings.Contains(mirror, "            sofab::ArrayKind::Fp32 => 0,\n            _ => count,\n        };") {
		t.Errorf("fp64-only message.rs must arm 0 for the undelivered Fp32 header:\n%s", mirror)
	}

	// A DECLARED fp array still arms normally at every id that is not its own:
	// declaring the array is what makes the callback exist.
	arr := moduleFromYAML(t, `
version: 1
messages:
  m:
    payload:
      f:    { id: 2, type: array, maxcount: 4, items: { type: fp64 } }
      keep: { id: 4, type: u32 }
`, map[string]any{"corelib": "rs-no-std"})
	if !strings.Contains(arr, "sofab::ArrayKind::Fp64 => match (self.cur, id) {\n                (_Loc::Root, 2) => 0,\n                _ => count,\n            },") {
		t.Errorf("declared fp64[] must keep arming the discard counter at other ids:\n%s", arr)
	}
	if !strings.Contains(arr, "            _ => 0,\n        };\n        self.afill") {
		t.Errorf("the undeclared, unoverridden Fp32 header must arm 0:\n%s", arr)
	}
}

// TestRustIncrementalDecoder pins the public incremental decoder: the corelib's
// IStream is incremental by design, but decode/try_decode own it for the length
// of one call, so without this type the caller must hold the whole message as a
// single contiguous slice — at a transport that means buffering it entirely
// before decoding, which is what streaming exists to avoid.
//
// The decoder owns the message and the visitor's persistent state as plain
// fields, and V borrows them for the duration of one feed, so the type is not
// self-referential and needs no unsafe.
func TestRustIncrementalDecoder(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      a: { id: 0, type: u32 }
      s: { id: 1, type: string, maxlen: 16 }
      arr: { id: 2, type: array, maxcount: 4, items: { type: u32 } }
`
	for _, cfg := range []map[string]any{
		{},                      // no_std, heapless
		{"allow_dynamic": true}, // no_std, alloc
		{"corelib": "rs"},       // std
	} {
		m := moduleFromYAML(t, src, cfg)
		for _, want := range []string{
			// Re-exported under the message's role name; the decoder module stays private.
			"pub use _M__Decode::_Decoder as M__Decoder;",
			"pub fn decoder() -> M__Decoder {",
			"pub struct _Decoder {",
			// feed mirrors the corelib since corelib-rs#101: Complete and Incomplete
			// are BOTH ordinary outcomes and share the Ok arm, because only the
			// caller's framing knows whether more bytes come (§5.2.1/§5.2.4). The
			// error channel is left carrying nothing but refusals (generator#461).
			"pub fn feed(&mut self, chunk: &[u8]) -> Result<sofab::Status, sofab::Error> {",
			// finish IS that framing, so it is where the status turns into a verdict
			// and the signature changes with it.
			"pub fn finish(mut self) -> Result<M, DecodeError> {",
			// finish must probe end-of-input, or a stream cut mid-field would be
			// handed back as a half-filled value instead of rejected. The corelib
			// exposes no finalize(); an empty chunk is the documented probe, and its
			// Incomplete has to be TESTED -- `?` no longer rejects it for us.
			"if self.feed(&[])? == sofab::Status::Incomplete {",
			"return Err(DecodeError::Incomplete);",
			// The state the visitor needs across chunks lives in the decoder, not
			// in a borrow: a self-referential struct would need unsafe.
			"let mut v = _V { m: &mut self.m,",
			"let r = self.is.feed(chunk, &mut v);",
			"let _V {",
			// INVALID dominates a truncated tail, so it is checked before feed's
			// own Incomplete verdict is returned. In feed it stays a plain
			// sofab::Error -- feed has no truncation verdict to give.
			"if self.inv { return Err(sofab::Error::InvalidMsg); }",
		} {
			if !strings.Contains(m, want) {
				t.Errorf("message.rs (%v) missing %q", cfg, want)
			}
		}
	}
}

// MESSAGE_SPEC §2 (af536c4): ONE sparse rule for both element kinds, and it is
// POSITIONAL IN THE VALUE, not static from the schema. An element before the last
// one that equals its element default is omitted and leaves an id GAP -- a
// string/blob leaf is not written, a struct/union/nested element is not framed --
// while the LAST element is always written, as its value or as an empty frame.
// `maxcount: N` changes nothing: it is a capacity, so it can never restore an elided
// tail. Sequence-form elements previously had a carve-out and were framed
// unconditionally, and a count:N array elided its whole trailing run instead.
func TestRustWrapperElementSparsityIsPositional(t *testing.T) {
	src := `
version: 1
messages:
  vec:
    payload:
      fixed:   { id: 0, type: array, maxcount: 5, items: { type: struct, fields: { k: { id: 0, type: u32 } } } }
      dynamic: { id: 1, type: array, items: { type: struct, fields: { k: { id: 0, type: u32 } } } }
      fstrs:   { id: 2, type: array, maxcount: 3, items: { type: string, maxlen: 8 } }
      dstrs:   { id: 3, type: array, items: { type: string, maxlen: 8 } }
      dblobs:  { id: 4, type: array, items: { type: blob, maxlen: 8 } }
`
	// std only: the no_std profile rejects the deliberately count-less fields.
	got := moduleFromYAML(t, src, map[string]any{"corelib": "rs"})

	// Both struct arrays loop over the value itself -- no narrowing, count or not.
	for _, want := range []string{
		"for (_i0, _e0) in self.fixed.iter().enumerate() {",
		"for (_i0, _e0) in self.dynamic.iter().enumerate() {",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("a wrapper array must loop over its own elements, missing %q:\n%s", want, got)
		}
	}
	// The element's CLOSER is chosen at run time from its index: the keeping one at
	// the last index, the dropping one in the interior (which is what turns an
	// all-default interior element into an id gap). The field's own wrapper still
	// always takes the dropping closer.
	for _, want := range []string{
		"os.write_sequence_begin_lazy(_i0 as sofab::Id)?; _e0.serialize(os)?;\n            if _i0 + 1 == self.fixed.len() { os.write_sequence_end_keep()?; } else { os.write_sequence_end()?; }\n        }\n        os.write_sequence_end()?;",
		"os.write_sequence_begin_lazy(_i0 as sofab::Id)?; _e0.serialize(os)?;\n            if _i0 + 1 == self.dynamic.len() { os.write_sequence_end_keep()?; } else { os.write_sequence_end()?; }\n        }\n        os.write_sequence_end()?;",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("positional closer expected:\n%s", got)
		}
	}
	// The leaf elements take the same rule through the same expression, count:N and
	// count-less alike.
	for _, want := range []string{
		"for (_i0, _e0) in self.fstrs.iter().enumerate() {\n            if _e0.len() > 8 { return Err(sofab::Error::Argument); }\n            if !_e0.is_empty() || _i0 + 1 == self.fstrs.len() { os.write_str(_i0 as sofab::Id, _e0)?; }\n        }",
		"for (_i0, _e0) in self.dstrs.iter().enumerate() {\n            if _e0.len() > 8 { return Err(sofab::Error::Argument); }\n            if !_e0.is_empty() || _i0 + 1 == self.dstrs.len() { os.write_str(_i0 as sofab::Id, _e0)?; }\n        }",
		"for (_i0, _e0) in self.dblobs.iter().enumerate() {\n            if _e0.len() > 8 { return Err(sofab::Error::Argument); }\n            if !_e0.is_empty() || _i0 + 1 == self.dblobs.len() { os.write_blob(_i0 as sofab::Id, _e0)?; }\n        }",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("message.rs missing %q:\n%s", want, got)
		}
	}
	// Nothing is narrowed and no all-default predicate survives: the writer emits a
	// child for every element it holds, so "no child written" IS "the array is
	// empty" and the two can no longer drift.
	for _, bad := range []string{"_trim_seq", "fn is_default"} {
		if strings.Contains(got, bad) {
			t.Errorf("message.rs must not contain %q:\n%s", bad, got)
		}
	}
	if !strings.Contains(got, "os.write_sequence_begin_lazy(0)?;\n        for (_i0, _e0) in self.fixed") {
		t.Errorf("the field wrapper is still opened lazily:\n%s", got)
	}
}

// generator#509: a repeated NATIVE ROW id REPLACES the row (MESSAGE_SPEC §7.4).
//
// §7.4 makes an array wrapper the exception to scope-merging -- the wrapper IS the
// value of its array field, so a later occurrence discards the earlier one -- and a
// matrix row is an array. The row arm was the one position in this backend that
// did not honour it: the growth pushed Default::default() rows only UP TO the
// index, so a repeating row id found the previous occurrence's elements still
// there and pushed on top of them.
//
// Measured on `corelib: rs` before the fix, `mat: array<array<u32>>` carrying row
// id 0 twice -- [1,2,3] then [4,5,6] -- decoded as [[1, 2, 3, 4, 5, 6]] where go
// (measured), csharp, java and zig produced [[4, 5, 6]]. The behaviour itself is
// pinned by tests/conformance/rust/repeated_id.rs, which builds such a message
// with sofab::OStream; this asserts the emitted SHAPE, on every profile, because
// the clear is easy to lose again in whichever branch the next sizing change adds.
// The clear itself now lives in the corelib (sofab::seq::reserve_row, pinned by
// its own seq_tests); what is pinned here is that every profile opens a row
// through reserve_row -- never reserve_elem, which merges -- and sizes it after.
//
// All three shapes are checked, because the clear must NOT follow the pre-size:
//
//	bounded + dynamic storage   clear, then reserve_exact(count)
//	bounded + fixed capacity    clear only (heapless::Vec has no reserve_exact)
//	count-LESS row              clear only (the count is a refusal threshold, not
//	                            a size hint -- reserveCount says why)
//
// A profile that emitted no clear would leave exactly one merging shape behind,
// which is how this survived eleven green conformance suites in the first place.
func TestRustRepeatedRowIdReplaces(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      mat:  { id: 0, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: u32 } } }
      free: { id: 1, type: array, maxcount: 2, items: { type: array, items: { type: u32 } } }
`
	for _, tc := range []struct {
		cfg            map[string]any
		bounded, unbnd string
	}{
		{
			map[string]any{"corelib": "rs"},
			"match sofab::seq::reuse_row(&mut self.m.mat, &mut self.lv[0], id, sofab::seq::Bound::Schema(2)) { Ok(_r) => _r.reserve_exact(count), Err(_e) => { self.refuse(_e); self.afill = 0; return; } } self._ix0 = id as usize; },",
			"if let Err(_e) = sofab::seq::reuse_row(&mut self.m.free, &mut self.lv[1], id, sofab::seq::Bound::Schema(2)) { self.refuse(_e); self.afill = 0; return; } self._ix1 = id as usize; },",
		},
		{
			map[string]any{"corelib": "rs", "allow_dynamic": false},
			"if let Err(_e) = sofab::seq::reuse_row(&mut self.m.mat, &mut self.lv[0], id, sofab::seq::Bound::Schema(2)) { self.refuse(_e); self.afill = 0; return; } self._ix0 = id as usize; },",
			"", // a count-less row cannot exist on a fixed-capacity profile
		},
		{
			map[string]any{"corelib": "rs-no-std", "allow_dynamic": true},
			"match sofab::seq::reserve_row(&mut self.m.mat, id, sofab::seq::Bound::Schema(2)) { Ok(_r) => _r.reserve_exact(count), Err(_e) => { self.refuse(_e); self.afill = 0; return; } } self._ix0 = id as usize; },",
			"if let Err(_e) = sofab::seq::reserve_row(&mut self.m.free, id, sofab::seq::Bound::Schema(2)) { self.refuse(_e); self.afill = 0; return; } self._ix1 = id as usize; },",
		},
	} {
		yaml := src
		if tc.unbnd == "" {
			// checkBounded refuses an unbounded field on this profile at all, so the
			// count-less row is not a shape it can be asked about.
			yaml = strings.Replace(yaml, "      free: { id: 1, type: array, maxcount: 2, items: { type: array, items: { type: u32 } } }\n", "", 1)
		}
		m := moduleFromYAML(t, yaml, tc.cfg)
		if !strings.Contains(m, tc.bounded) {
			t.Errorf("(%v) a bounded row must be CLEARED on open, then sized:\n%s", tc.cfg, m)
		}
		if tc.unbnd != "" && !strings.Contains(m, tc.unbnd) {
			t.Errorf("(%v) a count-less row must be CLEARED on open, and left unsized:\n%s", tc.cfg, m)
		}
		// The guard #505 put in front of the reserve existed only because this arm
		// did not clear; with the clear it can only ever be true.
		if strings.Contains(m, "if _r.is_empty()") {
			t.Errorf("(%v) the is_empty guard is dead once the row is cleared:\n%s", tc.cfg, m)
		}
	}

	// The OTHER half of §7.4, in the same backend: a re-opened SEQUENCE continues
	// its scope, so a struct ELEMENT must NOT be reset -- children set by an earlier
	// opening whose ids do not recur are retained. Its sequence_begin arm places by
	// index and descends, and that is all it may do.
	o := moduleFromYAML(t, `
version: 1
messages:
  m:
    payload:
      objs: { id: 0, type: array, maxcount: 2, items: { type: struct, fields: { x: { id: 0, type: u32 }, y: { id: 1, type: u32 } } } }
`, map[string]any{"corelib": "rs"})
	if !strings.Contains(o, "self._ix0 = id as usize; _Loc::Root_objs_e },") {
		t.Errorf("a struct element must be placed and descended into, nothing more:\n%s", o)
	}
	// On corelib-rs through reuse_elem (generator#755): an element THIS decode
	// already made is handed back as it is, exactly as reserve_elem hands it.
	if !strings.Contains(o, "sofab::seq::reuse_elem(&mut self.m.objs, &mut self.lv[0], id, sofab::seq::Bound::Schema(2), <M_Objs>::reset)") ||
		strings.Contains(o, "sofab::seq::reserve_row(&mut self.m.objs") || strings.Contains(o, "sofab::seq::reuse_row(&mut self.m.objs") {
		t.Errorf("a re-opened struct element MERGES (§7.4) and must not be reset:\n%s", o)
	}
}

// generator#523: a repeated WRAPPER ROW id REPLACES the row too (MESSAGE_SPEC §7.4).
//
// The twin of TestRustRepeatedRowIdReplaces above, at the array position #509
// deliberately left on the table: a row whose own elements are string/blob/struct
// or a further nested array, which arrives through a SCOPE of its own rather than
// through the scalar array callbacks. §7.4 does not distinguish -- a row is an
// array field either way, so it is the replacing kind -- but the two shapes are
// different arms in this backend (fkNestedNative vs fkArrArr), and only the first
// was fixed. That left rust internally inconsistent, replacing an
// array<array<u32>> row while merging an array<array<string>> one.
//
// Measured on `corelib: rs` before the fix, `matstr: array<array<string>>` carrying
// element id 0 twice -- ["a","z"] then ["y"] -- decoded as [["y", "z"]] where §7.4
// wants [["y"]], and `deep: array<array<array<u32>>>` re-opening element 0 as
// [[[9], [3, 4]]] where it wants [[[9]]]. go, dart, zig and python merged the same
// way; c, cpp, csharp, java, kotlin and typescript did not.
//
// The clear lives in the corelib now (sofab::seq::reserve_row), which runs it only
// after its index check passed and the container grew: in front of the check it
// would wipe a valid earlier row on a refused element id -- the §7.3 interaction
// that turns a loud failure into silent data loss. Its seq_tests pin that order;
// what is asserted here is that every profile opens a wrapper row through
// reserve_row, never through reserve_elem (which merges).
//
// Every profile, because the clear is semantics and not sizing: a fixed-capacity
// heapless::Vec row must clear exactly as a Vec row does, or the two profiles
// disagree about a decoded value, which is what §7.1 forbids.
func TestRustRepeatedWrapperRowIdReplaces(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      matstr: { id: 0, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: string, maxlen: 8 } } }
      deep:   { id: 1, type: array, maxcount: 2, items: { type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: u32 } } } }
`
	for _, cfg := range []map[string]any{
		{"corelib": "rs"},
		{"corelib": "rs", "allow_dynamic": false},
		{"corelib": "rs-no-std", "allow_dynamic": true},
		{"corelib": "rs-no-std"},
	} {
		m := moduleFromYAML(t, src, cfg)
		for _, want := range []string{
			// The string row: the corelib checks the element id, grows to it and
			// clears the row; then the index is recorded and the element descended.
			seqFor(cfg, "(_Loc::Root_matstr, _) => { if let Err(_e) = sofab::seq::reserve_row(&mut self.m.matstr, id, sofab::seq::Bound::Schema(2)) { self.refuse(_e); return; } self._ix0 = id as usize; _Loc::Root_matstr_e },", "self.m.matstr", 0, ""),
			// ...and one level down, where the row's own elements are native rows:
			// re-opening the MIDDLE wrapper element replaces it whole, so the native
			// row it held at some other id goes with it.
			seqFor(cfg, "(_Loc::Root_deep, _) => { if let Err(_e) = sofab::seq::reserve_row(&mut self.m.deep, id, sofab::seq::Bound::Schema(2)) { self.refuse(_e); return; } self._ix1 = id as usize; _Loc::Root_deep_e },", "self.m.deep", 1, ""),
		} {
			if !strings.Contains(m, want) {
				t.Errorf("(%v) a wrapper row must be opened through reserve_row (reuse_row on corelib-rs); missing %q:\n%s", cfg, want, m)
			}
		}
		// There is no pre-size to pair with the clear here, and there must not be: a
		// wrapper row carries no count anywhere on the wire -- its length is highest
		// present element id + 1 (§5.1) -- so at the moment the row opens there is no
		// number to reserve. A reserve_exact on this arm would be reserving the OUTER
		// array's count for the inner one.
		if strings.Contains(m, "(&mut self.m.matstr, id, sofab::seq::Bound::Schema(2)) { Ok(_r) => _r.reserve_exact") ||
			strings.Contains(m, "(&mut self.m.matstr, &mut self.lv[0], id, sofab::seq::Bound::Schema(2)) { Ok(_r) => _r.reserve_exact") {
			t.Errorf("(%v) a wrapper row has no count to pre-size from:\n%s", cfg, m)
		}
	}
}

// generator#247, extended: a wrapper array's element id IS the array index (§5.1),
// so an element is PLACED at dest[id] after gap-filling -- never appended. Under
// the af536c4 rule an interior gap is REACHABLE for every element kind (an
// all-default interior element is omitted), so the matrix-row and wrapper-row
// collectors -- which appended id-blind -- would shift every later row down by
// one. They place by id now, bounded by the outer array's count, which also closes
// the over-index hole they had.
func TestRustWrapperElementsArePlacedByID(t *testing.T) {
	src := `
version: 1
messages:
  vec:
    payload:
      objs: { id: 0, type: array, maxcount: 4, items: { type: struct, fields: { k: { id: 0, type: u32 } } } }
      strs: { id: 1, type: array, maxcount: 3, items: { type: string, maxlen: 8 } }
      mat:  { id: 2, type: array, maxcount: 4, items: { type: array, maxcount: 3, items: { type: u32 } } }
      rows: { id: 3, type: array, maxcount: 4, items: { type: array, maxcount: 3, items: { type: string, maxlen: 8 } } }
`
	for _, cfg := range []map[string]any{
		{"corelib": "rs"}, // std
		{},                // no_std, heapless
		{"corelib": "rs-no-std", "allow_dynamic": true}, // no_std, alloc
	} {
		got := moduleFromYAML(t, src, cfg)
		// Struct elements: the corelib gap-fills to id under the index bound, then descend
		// into out[id].
		if !strings.Contains(got, seqFor(cfg, "(_Loc::Root_objs, _) => { if let Err(_e) = sofab::seq::reserve_elem(&mut self.m.objs, id, sofab::seq::Bound::Schema(4)) { self.refuse(_e); return; }", "self.m.objs", 0, "<Vec_Objs>::reset")) {
			t.Errorf("(%v) struct element must be reserved through sofab::seq under its schema bound:\n%s", cfg, got)
		}
		if !strings.Contains(got, "self._ix0 = id as usize; _Loc::Root_objs_e },") {
			t.Errorf("(%v) struct element must record the element id as its index:\n%s", cfg, got)
		}
		if !strings.Contains(got, "self.m.objs[self._ix0].k") {
			t.Errorf("(%v) element fields must be addressed by index:\n%s", cfg, got)
		}
		// Matrix rows: array_begin opens the row the id names, and elements push into
		// THAT row rather than into the last one appended.
		if !strings.Contains(got, "(sofab::ArrayKind::Unsigned, _Loc::Root_mat, _) => { if let Err(_e) = sofab::seq::check_index(id, sofab::seq::Bound::Schema(4)) { self.refuse(_e); self.afill = 0; return; }; if count > 3 { self.inv = true; self.afill = 0; return; }; ") ||
			// Pinned to the closing brace: all three configs here have DYNAMIC rows,
			// so all three CLEAR the row through reserve_row -- a repeated row id
			// replaces rather than merges (§7.4, generator#509) -- and then size it
			// from the inner count the guard above just approved (generator#505).
			!strings.Contains(got, seqFor(cfg, "match sofab::seq::reserve_row(&mut self.m.mat, id, sofab::seq::Bound::Schema(4)) { Ok(_r) => _r.reserve_exact(count), Err(_e) => { self.refuse(_e); self.afill = 0; return; } } self._ix1 = id as usize; },", "self.m.mat", 2, "")) {
			t.Errorf("(%v) a matrix row must be opened at out[id], bounded by the outer count:\n%s", cfg, got)
		}
		if !strings.Contains(got, "if let Some(_r) = self.m.mat.get_mut(self._ix1) {") {
			t.Errorf("(%v) matrix elements must land in the row the id named:\n%s", cfg, got)
		}
		// Wrapper rows: same, through the row's own sequence_begin -- and pinned to
		// the closing brace, because the row is also CLEARED there. A wrapper row is
		// an array field, so a repeated element id REPLACES it rather than merging
		// into it (§7.4, generator#523); reserve_row clears only after its index
		// check passed, so a refused element id cannot wipe a valid earlier row.
		// There is no pre-size to pair with it: a wrapper row announces no count
		// anywhere on the wire (§5.1).
		if !strings.Contains(got, seqFor(cfg, "(_Loc::Root_rows, _) => { if let Err(_e) = sofab::seq::reserve_row(&mut self.m.rows, id, sofab::seq::Bound::Schema(4)) { self.refuse(_e); return; } self._ix2 = id as usize; _Loc::Root_rows_e },", "self.m.rows", 3, "")) {
			t.Errorf("(%v) a wrapper row must be placed at out[id] and cleared there:\n%s", cfg, got)
		}
		if !strings.Contains(got, "self.m.rows[self._ix2]") {
			t.Errorf("(%v) wrapper-row elements must address the row by index:\n%s", cfg, got)
		}
		// The defect this replaced: append + last_mut() ignored the id entirely.
		if strings.Contains(got, ".last_mut().unwrap()") {
			t.Errorf("(%v) no collector may append id-blind any more:\n%s", cfg, got)
		}
		// The indices survive between feed calls -- an element can straddle a chunk.
		for _, ix := range []string{"_ix0", "_ix1", "_ix2"} {
			if !strings.Contains(got, ix+": usize,") || !strings.Contains(got, "self."+ix+" = "+ix+";") {
				t.Errorf("(%v) %s must be part of the persistent state:\n%s", cfg, ix, got)
			}
		}
		// No fill-to-N when a scope closes: `maxcount` is a capacity, and the elements
		// the wire carried are the whole value.
		if strings.Contains(got, "while self.m.objs.len() < 4") || strings.Contains(got, "while self.m.strs.len() < 3") {
			t.Errorf("(%v) a count:N wrapper array must not be filled to N:\n%s", cfg, got)
		}
	}
}

// A count-less wrapper array is treated identically -- placement by id was never
// about the count, and there is nothing to fill on either kind.
func TestRustDynamicWrapperArrayIsNeverFilled(t *testing.T) {
	got := moduleFromYAML(t, `
version: 1
messages:
  vec:
    payload:
      objs: { id: 0, type: array, items: { type: struct, fields: { k: { id: 0, type: u32 } } } }
`, map[string]any{"corelib": "rs"})
	if strings.Contains(got, "_Loc::Root_objs => { while self.m.objs.len() <") {
		t.Errorf("a wrapper array must not be filled:\n%s", got)
	}
	if !strings.Contains(got, "self._ix0 = id as usize; _Loc::Root_objs_e },") {
		t.Errorf("a dynamic wrapper array must still place elements by id:\n%s", got)
	}
}

// TestRustSkippedStringIsNotValidated: a `string` payload the visitor will not
// materialize must be skipped whole — its bytes jumped over, never inspected
// (CORELIB_PLAN §6.4, generator#257 / Crucible F-0038). corelib-rs hands EVERY
// fixlen-string field to the generated `string()` callback, unknown ids and
// §7.3 wire-type contradictions included, so the callback itself is what decides
// whether a payload is read. It used to transcode first and dispatch second, so
// a lone continuation byte at an id the scope does not declare set the sticky
// `inv` flag and turned an otherwise valid message into INVALID.
//
// The fix is order: resolve the destination first and return when nothing
// matches, so no byte is buffered into `acc`, transcoded, or checked.
func TestRustSkippedStringIsNotValidated(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      s:  { id: 0, type: string, maxlen: 16 }
      n:
        id: 1
        type: struct
        fields:
          t: { id: 2, type: string, maxlen: 8 }
      sa: { id: 3, type: array, maxcount: 4, items: { type: string, maxlen: 8 } }
`
	for _, cfg := range []map[string]any{{}, {"corelib": "rs-no-std"}} {
		m := moduleFromYAML(t, src, cfg)
		fn := sliceFn(t, m, "    fn string(")
		// The destination guard is the FIRST statement of string(), ahead of the
		// maxlen guard and ahead of every from_utf8.
		guard := fn[:strings.Index(fn, "_ => return,")+len("_ => return,")]
		for _, want := range []string{
			"(_Loc::Root, 0) => {},",    // the scalar string
			"(_Loc::Root_n, 2) => {},",  // the nested struct's string
			"(_Loc::Root_sa, _) => {},", // every id of the string-array row
		} {
			if !strings.Contains(guard, want) {
				t.Errorf("string() (%v) missing destination arm %q:\n%s", cfg, want, fn)
			}
		}
		gi, ui := strings.Index(fn, "_ => return,"), strings.Index(fn, "from_utf8")
		if gi < 0 || ui < 0 || gi > ui {
			t.Errorf("string() (%v): the destination guard must precede every UTF-8 check:\n%s", cfg, fn)
		}
		// ...and ahead of the accumulator, so a skipped payload can never leave
		// bytes behind for a later declared field to inherit.
		if ai := strings.Index(fn, "self.acc"); ai >= 0 && gi > ai {
			t.Errorf("string() (%v): the destination guard must precede the accumulator:\n%s", cfg, fn)
		}
		// The schema maxlen is not restated here at all (#594): fixlen_begin
		// already set `inv` at the LENGTH WORD, which is what keeps a declared
		// over-maxlen payload INVALID -- and `inv` outranks the accumulator's own
		// refusal at both feed() and finish().
		if strings.Contains(fn, "self.inv = true; return; },") {
			t.Errorf("string() (%v): the schema maxlen must be compared only at the length word:\n%s", cfg, fn)
		}
	}
}

// The blob twin of the test above, and the correction of an earlier reading of
// it: the destination guard was called "a string-only concern" because UTF-8 is
// the only thing a blob has nothing of. But validation was never all the guard
// bought. Without it a blob at an id this scope does not declare still reached
// `self.acc.feed(total, ..)`, which sizes its buffer from the wire `total` and
// copies the payload in, and only the match below found no arm and dropped it --
// a payload MATERIALIZED for a field MESSAGE_SPEC §7.3 says is walked over, and a
// buffer sized from the wire for a value never delivered (CORELIB_PLAN §6.2.1,
// §6.6, §6.7.2).
//
// ARCHITECTURE §9.5.2 exempts Rust std from moving the receiver CAP into the
// corelib. It exempts nothing from this: where the comparison lives is a separate
// question from whether a skipped field is materialized at all -- so both Rust
// profiles are checked.
func TestRustSkippedBlobIsNotMaterialized(t *testing.T) {
	for _, cfg := range []map[string]any{{}, {"corelib": "rs-no-std", "allow_dynamic": true}} {
		m := moduleFromYAML(t, `
version: 1
messages:
  m:
    payload:
      b:  { id: 0, type: blob, maxlen: 16 }
      ba: { id: 1, type: array, maxcount: 4, items: { type: blob, maxlen: 8 } }
      n:
        id: 2
        type: struct
        fields:
          t: { id: 3, type: blob, maxlen: 8 }
`, cfg)
		fn := sliceFn(t, m, "    fn blob(")
		gi := strings.Index(fn, "_ => return,")
		if gi < 0 {
			t.Fatalf("blob() (%v) missing the §6.2.1 destination guard:\n%s", cfg, fn)
		}
		guard := fn[:gi+len("_ => return,")]
		for _, want := range []string{
			"(_Loc::Root, 0) => {},",    // the scalar blob
			"(_Loc::Root_ba, _) => {},", // every id of the blob-array row
			"(_Loc::Root_n, 3) => {},",  // the nested struct's blob
		} {
			if !strings.Contains(guard, want) {
				t.Errorf("blob() (%v) missing destination arm %q:\n%s", cfg, want, fn)
			}
		}
		// The whole point: the guard precedes the accumulator, so an undeclared id
		// never sizes a buffer from the wire and never copies a byte into it.
		ai := strings.Index(fn, "self.acc")
		if ai < 0 {
			t.Fatalf("blob() (%v) does not feed the accumulator at all:\n%s", cfg, fn)
		}
		if gi > ai {
			t.Errorf("blob() (%v): the destination guard must precede the accumulator:\n%s", cfg, fn)
		}
		// The schema maxlen is not restated here at all (#594) -- it belongs to the
		// length word, in fixlen_begin.
		if strings.Contains(fn, "self.inv = true; return; },") {
			t.Errorf("blob() (%v): the schema maxlen must be compared only at the length word:\n%s", cfg, fn)
		}
	}
}

// A message that declares no blob binds no destination anywhere, so the guard
// would have nothing but its `_ => return` -- and rust emits the callback only
// when the message uses the kind at all. Pinned so the empty-arms path of
// emitDestGuard can never silently degrade into "no guard, materialize
// everything".
func TestRustBlobFreeSchemaHasNoBlobCallback(t *testing.T) {
	m := moduleFromYAML(t, `
version: 1
messages:
  m: { payload: { a: { id: 0, type: u32 }, s: { id: 1, type: string, maxlen: 8 } } }
`, map[string]any{})
	if strings.Contains(m, "    fn blob(") {
		t.Errorf("a blob-free schema must not emit blob() at all:\n%s", m)
	}
}

// sliceFn returns the generated function body starting at `head` up to the next
// top-level `    fn ` line, so an assertion about ordering inside one callback
// cannot accidentally match text from a neighbouring one.
func sliceFn(t *testing.T, module, head string) string {
	t.Helper()
	i := strings.Index(module, head)
	if i < 0 {
		t.Fatalf("no %q in:\n%s", head, module)
	}
	rest := module[i+len(head):]
	if j := strings.Index(rest, "\n    fn "); j >= 0 {
		return module[i : i+len(head)+j]
	}
	return module[i:]
}

// widthSrc: one field per declared integer width plus a narrow array — the shape
// every backend's §7.1 test uses.
const widthSrc = `
version: 1
messages:
  W:
    payload:
      a_u8:   { id: 0, type: u8 }
      b_u16:  { id: 1, type: u16 }
      c_u32:  { id: 2, type: u32 }
      d_u64:  { id: 3, type: u64 }
      e_i8:   { id: 4, type: i8 }
      f_i16:  { id: 5, type: i16 }
      g_i32:  { id: 6, type: i32 }
      h_i64:  { id: 7, type: i64 }
      arr_u8: { id: 8, type: array, maxcount: 4, items: { type: u8 } }
`

// MESSAGE_SPEC §7.1 + documentation#32 (issue #266, Crucible F-0033 / G-0026):
// the declared integer width is a normative VALIDITY bound, not a storage hint.
// A value outside it is INVALID — never masked to the width by the `as u8` cast,
// never kept. u64/i64 span the delivery accumulator, so they get no guard at all.
func TestRustDeclaredWidthIsAValidityBound(t *testing.T) {
	for _, corelib := range []string{"rs", "rs-no-std"} {
		got := moduleFromYAML(t, widthSrc, map[string]any{"corelib": corelib})
		for _, want := range []string{
			"if value > 255 { self.inv = true; return; }; self.m.a_u8 = value as u8",
			"if value > 65535 { self.inv = true; return; }; self.m.b_u16 = value as u16",
			"if value > 4294967295 { self.inv = true; return; }; self.m.c_u32 = value as u32",
			"if value < -128 || value > 127 { self.inv = true; return; }; self.m.e_i8 = value as i8",
			"if value < -32768 || value > 32767 { self.inv = true; return; }; self.m.f_i16 = value as i16",
			"if value < -2147483648 || value > 2147483647 { self.inv = true; return; }; self.m.g_i32 = value as i32",
			// An ARRAY element carries the same bound, and the guard follows the fill
			// guard: an over-width scalar at an array id with no array_begin is a
			// §7.3 skip, which must not become an INVALID.
			"if self.afill == 0 { return; } self.afill -= 1; if value > 255 { self.inv = true; self.afill = 0; return; }",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("[%s] message.rs missing width guard %q:\n%s", corelib, want, got)
			}
		}
		// The 64-bit destinations must NOT be guarded: their range IS the u64/i64
		// the value arrives in, so a comparison would be dead code (and Clippy
		// would say so). Their arms carry the store and nothing else.
		for _, want := range []string{
			"(_Loc::Root, 3) => { self.m.d_u64 = value as u64 },",
			"(_Loc::Root, 7) => { self.m.h_i64 = value as i64 },",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("[%s] a 64-bit destination must store unguarded (%q):\n%s", corelib, want, got)
			}
		}
	}
}

// enumBitfieldElemSrc pairs an enum and a bitfield ARRAY element with the plain
// narrow element that always carried the guard, so the three are read side by
// side. Both named types are deliberately GAPPED — the enum declares 0, 1, 2 and
// 10, so 5 sits inside the implied i8 and is not a constant; the bitfield
// declares pos 0 and 2, so bit 1 is undeclared and 2 sits inside the implied u8.
// Those two values are exactly the ones the width rule ADMITS and the withdrawn
// set/mask rule refused, which makes a gapped definition the shape that tells the
// two rules apart. Both are narrow (`i8`, `u8`) as well, so the assertions also
// show which number the bound is derived from.
const enumBitfieldElemSrc = `
version: 1
messages:
  r:
    payload:
      es: { id: 0, type: array, maxcount: 4, items: { type: enum, enum: { RED: 0, GREEN: 1, BLUE: 2, Z: 10 } } }
      bs: { id: 1, type: array, maxcount: 4, items: { type: bitfield, bits: { A: { pos: 0 }, C: { pos: 2 } } } }
      u1: { id: 3, type: array, maxcount: 4, items: { type: u8 } }
      nes: { id: 6, type: array, maxcount: 4, items: { type: array, maxcount: 4, items: { type: enum, enum: { RED: 0, GREEN: 1, BLUE: 2, Z: 10 } } } }
      nbs: { id: 7, type: array, maxcount: 4, items: { type: array, maxcount: 4, items: { type: bitfield, bits: { A: { pos: 0 }, C: { pos: 2 } } } } }
      w64: { id: 8, type: array, maxcount: 4, items: { type: bitfield, bits: { A: { pos: 0 }, Z: { pos: 63 } } } }
`

// MESSAGE_SPEC §1 (doc `382159e`, PR #95) bounds an ARRAY element of either kind
// at the WIDTH its declaration implies: the smallest signed type holding every
// enum constant, the smallest unsigned type holding the bitfield's highest `pos`.
// Before generator#513 the enum element was emitted bare, so a wire element of
// 1000 was masked by the `as` cast into `es: [-24]` and the message decoded Ok —
// that defect is what the guard exists for, and it stays.
//
// What changed with #516 is the BOUND, from the set/mask of generator#530 back to
// an interval: `es` now admits 5 and `bs` admits 2, and both refuse anything past
// the i8 / u8 the declaration implies. The clause still runs on the raw
// accumulator ahead of the narrowing cast, and placement is unchanged — behind
// fillGuard, so a bare scalar at an array id stays a §7.3 skip, and the reject
// still DISARMS the fill (generator#508).
func TestRustEnumAndBitfieldArrayElementsCarryTheirDeclaredWidth(t *testing.T) {
	// The two corelibs spell the push differently -- heapless returns a Result the
	// no_std store discards -- so the store half is per-corelib; the guard half,
	// which is what this test is about, is identical for both.
	for _, c := range []struct{ corelib, es, bs, u1, w64 string }{
		{"rs", "self.m.es.push(value as i8);", "self.m.bs.push(value as u8);", "self.m.u1.push(value as u8);", "self.m.w64.push(value as u64);"},
		{"rs-no-std", "{ let _ = self.m.es.push(value as i8); };", "{ let _ = self.m.bs.push(value as u8); };", "{ let _ = self.m.u1.push(value as u8); };", "{ let _ = self.m.w64.push(value as u64); };"},
	} {
		got := moduleFromYAML(t, enumBitfieldElemSrc, map[string]any{"corelib": c.corelib})
		const fill = "if self.afill == 0 { return; } self.afill -= 1; "
		const u8Rej = "if value > 255 { self.inv = true; self.afill = 0; return; }; "
		const bfRej = "if value > 255 { self.inv = true; self.afill = 0; return; }; "
		const enRej = "if value < -128 || value > 127 { self.inv = true; self.afill = 0; return; }; "
		for _, want := range []string{
			// The bitfield element: the highest declared pos is 2, so the implied
			// width is u8 and 256 is the first refused value. 2 and 4 are in.
			fill + bfRej + c.bs,
			// The enum element: {0,1,2,10} implies i8, so 5 and -1 are in and 128 is
			// out. The constants' own hull (0..10) is NOT the bound.
			fill + enRej + c.es,
			// The plain narrow element is unchanged, and now spells the identical
			// clause: a WIDTH was always a width.
			fill + u8Rej + c.u1,
			// A nested-native ROW element is the same element one level down and
			// takes the same clause, for both kinds.
			"self.afill -= 1; " + bfRej + "if let Some(_r) = self.m.nbs.get_mut(self._ix1)",
			"self.afill -= 1; " + enRej + "if let Some(_r) = self.m.nes.get_mut(self._ix0)",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("[%s] message.rs missing element width guard %q:\n%s", c.corelib, want, got)
			}
		}
		// A bitfield declaring pos 63 implies u64 — the accumulator the value
		// arrives in — so nothing reachable can breach the bound and the element
		// stores unguarded. Under the withdrawn mask rule the same declaration
		// emitted `!0x8000000000000001_u64`, the literal-rendering trap of #470;
		// deriving the bound from the highest position retires both.
		if !strings.Contains(got, fill+c.w64) {
			t.Errorf("[%s] a bitfield element implying the full u64 width must store unguarded:\n%s", c.corelib, got)
		}
		if strings.Contains(got, "0x8000000000000001") {
			t.Errorf("[%s] the withdrawn flag-mask guard was emitted:\n%s", c.corelib, got)
		}
	}
}

// The elisions under the width rule: a guard is emitted only where the implied
// width is NARROWER than the accumulator the value arrives in. A bitfield
// declaring all 64 positions implies u64, so the clause would be dead code in
// every generated crate — and Clippy would say so.
//
// Note what is NOT an elision any more: whether an enum's constants are
// contiguous no longer matters at all. The width is derived from the extremes, so
// {0,1,2} and {0,1,2,10} produce the identical i8 guard and the membership chain
// a gapped set used to need is gone.
func TestRustEnumBitfieldWidthElisions(t *testing.T) {
	var bits []string
	for i := 0; i < 64; i++ {
		bits = append(bits, fmt.Sprintf("F%d: { pos: %d }", i, i))
	}
	src := "version: 1\nmessages:\n  r:\n    payload:\n" +
		"      f: { id: 0, type: bitfield, bits: { " + strings.Join(bits, ", ") + " } }\n" +
		"      fa: { id: 1, type: array, maxcount: 2, items: { type: bitfield, bits: { " + strings.Join(bits, ", ") + " } } }\n" +
		"      e: { id: 2, type: enum, enum: { R: 0, G: 1, B: 2 } }\n"
	got := moduleFromYAML(t, src, map[string]any{"corelib": "rs"})
	for _, want := range []string{
		"(_Loc::Root, 0) => { self.m.f = value as u64 },",
		"if self.afill == 0 { return; } self.afill -= 1; self.m.fa.push(value as u64);",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("a bitfield implying the full u64 width must store unguarded (%q):\n%s", want, got)
		}
	}
	if strings.Contains(got, "!0xffffffffffffffff") || strings.Contains(got, "value > 18446744073709551615") {
		t.Errorf("a tautological u64 guard was emitted:\n%s", got)
	}
	// {R:0, G:1, B:2} implies i8, NOT the 0..2 hull of its constants: 5 is a valid
	// wire value for this field and must decode.
	if !strings.Contains(got, "(_Loc::Root, 2) => { if value < -128 || value > 127 { self.inv = true; return; }; self.m.e = value as i8 },") {
		t.Errorf("a contiguous enum must take the implied i8 width, not its constant hull:\n%s", got)
	}
}

// The bitfield bound is the width the highest declared `pos` implies, and rust
// stores the field in exactly that width (bitfieldBackingKind) — so here the two
// numbers agree. That agreement is a consequence, not the derivation: the guard
// is reached through ir.BitfieldWidthMax from the DECLARATION, because §1 leaves
// the carrier to the target and a backend holding the field wider would owe the
// same interval.
//
// This inverts what the test asserted under generator#530, where the bound was
// the flag mask (`!0x80`, one undeclared bit at a time) and the point was that
// the two numbers must NOT agree.
func TestRustBitfieldWidthFollowsTheHighestDeclaredPos(t *testing.T) {
	const src = `
version: 1
messages:
  r:
    payload:
      b8:  { id: 3, type: array, maxcount: 2, items: { type: bitfield, bits: { A: { pos: 7 } } } }
      b16: { id: 4, type: array, maxcount: 2, items: { type: bitfield, bits: { A: { pos: 8 } } } }
      b32: { id: 5, type: array, maxcount: 2, items: { type: bitfield, bits: { A: { pos: 16 } } } }
`
	got := moduleFromYAML(t, src, map[string]any{"corelib": "rs"})
	for _, want := range []string{
		"if value > 255 { self.inv = true; self.afill = 0; return; }; self.m.b8.push(value as u8);",
		"if value > 65535 { self.inv = true; self.afill = 0; return; }; self.m.b16.push(value as u16);",
		"if value > 4294967295 { self.inv = true; self.afill = 0; return; }; self.m.b32.push(value as u32);",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("message.rs missing %q:\n%s", want, got)
		}
	}
	// The withdrawn flag masks must be gone: each refused every undeclared bit
	// below the highest declared one, which §1 now admits.
	for _, gone := range []string{"!0x80 ", "!0x100 ", "!0x10000 "} {
		if strings.Contains(got, gone) {
			t.Errorf("the withdrawn flag-mask bound is still emitted (%q):\n%s", gone, got)
		}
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

// MESSAGE_SPEC §1 binds an `enum` to the width of the smallest SIGNED type
// holding every declared constant and a `bitfield` to the width of the smallest
// UNSIGNED type holding its highest declared `pos`. Here that is i8 (−128..127)
// for {0, 1, 2, 10} and u8 (0..255) for positions 0, 1 and 3.
//
// The bound reaches ALL SIX positions a value can land in: a scalar field, a
// native array element, a struct member, a member of a struct-array element, a
// union member, and a matrix row element. The first four are one match arm per
// kind serving four frames, and the two array positions route the same condition
// through arrayWidthGuard — but "the arm is shared" is exactly the kind of claim
// that stops being true after a refactor, so each frame is pinned by name.
func TestRustEnumAndBitfieldWidthBoundAtEverySixPositions(t *testing.T) {
	const enRej = "if value < -128 || value > 127 { self.inv = true; return; }; "
	const bfRej = "if value > 255 { self.inv = true; return; }; "
	const enFill = "if value < -128 || value > 127 { self.inv = true; self.afill = 0; return; }; "
	const bfFill = "if value > 255 { self.inv = true; self.afill = 0; return; }; "
	const fill = "if self.afill == 0 { return; } self.afill -= 1; "
	for _, corelib := range []string{"rs", "rs-no-std"} {
		got := moduleFromYAML(t, widthSixSrc, map[string]any{"corelib": corelib})
		for _, want := range []string{
			// 1. scalar
			"(_Loc::Root, 0) => { " + enRej,
			"(_Loc::Root, 1) => { " + bfRej,
			// 2. native array element
			"(_Loc::Root, 2) => { " + fill + enFill,
			"(_Loc::Root, 3) => { " + fill + bfFill,
			// 3. struct member
			"(_Loc::Root_st, 0) => { " + enRej,
			"(_Loc::Root_st, 1) => { " + bfRej,
			// 4. struct-array element member
			"(_Loc::Root_sa_e, 0) => { " + enRej,
			"(_Loc::Root_sa_e, 1) => { " + bfRej,
			// 5. union member
			"(_Loc::Root_un, 0) => { " + enRej,
			"(_Loc::Root_un, 1) => { " + bfRej,
			// 6. matrix row element
			"(_Loc::Root_mat, _) => { " + fill + enFill,
			"(_Loc::Root_mbf, _) => { " + fill + bfFill,
		} {
			if !strings.Contains(got, want) {
				t.Errorf("[%s] a position stores without its §1 width bound, missing %q:\n%s", corelib, want, got)
			}
		}
		// Storage follows the same declaration the bound does, so the member stays
		// narrow and holds every value the guard admits.
		for _, want := range []string{"pub en: i8", "pub bf: u8"} {
			if !strings.Contains(got, want) {
				t.Errorf("[%s] the member must be the integer the declaration implies, missing %q:\n%s", corelib, want, got)
			}
		}
	}
}

// The behavioural difference the width rule makes, stated as the values
// themselves: a gapped enum admits a value between its constants, and a bitfield
// admits an undeclared bit — both INVALID under the withdrawn closed-set rule of
// generator#530. Pinned on the emitted bound so a silent reversion is loud.
func TestRustWidthAdmitsUndeclaredValues(t *testing.T) {
	for _, corelib := range []string{"rs", "rs-no-std"} {
		got := moduleFromYAML(t, widthSixSrc, map[string]any{"corelib": corelib})
		// enum {0,1,2,10}: the guard must admit 5 — i.e. be the i8 interval, never a
		// membership test over the constants.
		if strings.Contains(got, "matches!(value,") {
			t.Errorf("[%s] the withdrawn membership test over enum constants was emitted:\n%s", corelib, got)
		}
		// bitfield pos{0,1,3}: the guard must admit 4 — i.e. bound the WIDTH (255),
		// never mask against the flag mask (0xb).
		if strings.Contains(got, "!0xb ") {
			t.Errorf("[%s] the withdrawn flag-mask guard was emitted:\n%s", corelib, got)
		}
	}
}

// generator#270 (Crucible F-0045) and generator#271 (F-0046) are one slip seen
// from two sides: array_begin keyed its arms on the kind FAMILY
// (`sofab::ArrayKind::Unsigned | sofab::ArrayKind::Signed` in a single arm) and applied the
// schema `maxcount` through a wildcard-kind arm. Both let a header whose wire kind
// §7.3 says to skip reach machinery that belongs to a field it is not.
//
//	#270: an ARRAY_UNSIGNED header at a declared `i8[]` was skipped but left the
//	      fill counter armed, so the NEXT bare scalar was absorbed into the array.
//	#271: an ARRAY_FIXLEN header at a declared `i8[]` was measured against that
//	      field's `maxcount`, rejecting the message on a bound that was never its.
//
// Every arm is now keyed to exactly one wire kind, so the §7.3 check is decided
// by the match itself — before the counter is armed and before any bound.
func TestRustArrayBeginArmsAreKeyedByWireKind(t *testing.T) {
	const src = `
version: 1
messages:
  probe:
    payload:
      arrays:
        id: 100
        type: struct
        fields:
          u8s: { id: 0, type: array, maxcount: 5, items: { type: u8 } }
          i8s: { id: 1, type: array, maxcount: 5, items: { type: i8 } }
`
	// The clear is followed by a reserve_exact of the just-checked count on the
	// dynamic profile and by nothing on the heapless one (generator#505); spelled
	// per profile so these arms stay pinned to their closing brace on both.
	for _, tc := range []struct {
		cfg  map[string]any
		size func(field string) string
	}{
		{map[string]any{"corelib": "rs"}, func(f string) string { return "; self.m.arrays." + f + ".reserve_exact(count)" }},
		{map[string]any{"corelib": "rs-no-std"}, func(string) string { return "" }},
	} {
		cfg := tc.cfg
		got := moduleFromYAML(t, src, cfg)
		for _, want := range []string{
			// One arm per wire kind: never `sofab::Unsigned | sofab::Signed` collapsed together.
			"sofab::ArrayKind::Unsigned => match (self.cur, id) {",
			"sofab::ArrayKind::Signed => match (self.cur, id) {",
			// The u8 array disarms the discard counter ONLY under Unsigned, the i8
			// array ONLY under Signed — that is the §7.3 kind check (#270).
			"            sofab::ArrayKind::Unsigned => match (self.cur, id) {\n                (_Loc::Root_arrays, 0) => 0,\n                _ => count,\n            },",
			"            sofab::ArrayKind::Signed => match (self.cur, id) {\n                (_Loc::Root_arrays, 1) => 0,\n                _ => count,\n            },",
			// ... and the fill counter is armed under the same keying, so a
			// kind-mismatched header leaves it at 0 and the next bare scalar is not
			// absorbed (#270).
			"            sofab::ArrayKind::Unsigned => match (self.cur, id) {\n                (_Loc::Root_arrays, 0) => count,\n                _ => 0,\n            },",
			// The schema `maxcount` bound names the declared kind, so a fixlen header
			// at an integer id matches no arm and is never measured (#271).
			"(sofab::ArrayKind::Unsigned, _Loc::Root_arrays, 0) => { if count > 5 { self.inv = true; self.afill = 0; return; }; self.m.arrays.u8s.clear()" + tc.size("u8s") + " },",
			"(sofab::ArrayKind::Signed, _Loc::Root_arrays, 1) => { if count > 5 { self.inv = true; self.afill = 0; return; }; self.m.arrays.i8s.clear()" + tc.size("i8s") + " },",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("(%v) array_begin must key on the wire kind, missing %q:\n%s", cfg, want, got)
			}
		}
		// The defects themselves: a collapsed integer family, and a bound reachable
		// through a wildcard kind.
		if strings.Contains(got, "sofab::ArrayKind::Unsigned | sofab::ArrayKind::Signed") {
			t.Errorf("(%v) the integer kinds must not share one arm (#270):\n%s", cfg, got)
		}
		if strings.Contains(got, "(_, _Loc::Root_arrays,") {
			t.Errorf("(%v) a schema bound must not be reachable through a wildcard kind (#271):\n%s", cfg, got)
		}
	}
}

// generator#273 (Crucible F-0048): the no_std wrapper-array element sinks
// appended into the destination where every sibling sink replaces it. A repeated
// element id therefore concatenated instead of overwriting — violating
// MESSAGE_SPEC §7.4 last-occurrence-wins — and the capacity check on the same
// line, written for an empty destination, misfired into Error::BufferFull on any
// repeat at any size. Chunk reassembly is handled upstream in `acc`, so every arm
// here receives one complete value and appending is never correct.
func TestRustNoStdWrapperElementIsReplacedNotAppended(t *testing.T) {
	const src = `
version: 1
messages:
  probe:
    payload:
      string_array: { id: 200, type: array, maxcount: 5, items: { type: string, maxlen: 64 } }
      blob_array:   { id: 201, type: array, maxcount: 5, items: { type: blob,   maxlen: 64 } }
      scalar_str:   { id: 202, type: string, maxlen: 64 }
`
	got := moduleFromYAML(t, src, map[string]any{"corelib": "rs-no-std"})
	for _, want := range []string{
		"match sofab::seq::reserve_elem(&mut self.m.string_array, id, sofab::seq::Bound::Schema(5)) { Ok(_e) => { _e.clear(); let _ = _e.push_str(_s);",
		"match sofab::seq::reserve_elem(&mut self.m.blob_array, id, sofab::seq::Bound::Schema(5)) { Ok(_e) => { _e.clear(); let _ = _e.extend_from_slice(_b);",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("a wrapper element must be replaced, not appended to, missing %q:\n%s", want, got)
		}
	}
	// The defect: a push into an element that was never cleared.
	for _, bad := range []string{
		"Ok(_e) => { let _ = _e.push_str(_s);",
		"Ok(_e) => { let _ = _e.extend_from_slice(_b);",
	} {
		if strings.Contains(got, bad) {
			t.Errorf("a wrapper element must not be appended to (%q):\n%s", bad, got)
		}
	}
	// The scalar sink already got this right and must keep doing so.
	if !strings.Contains(got, "self.m.scalar_str.clear(); let _ = self.m.scalar_str.push_str(_s);") {
		t.Errorf("the scalar string sink must still clear before writing:\n%s", got)
	}
}

// generator#268 (Crucible F-0044) and generator#272 (F-0047): sequence_begin's
// default arm was `_ => self.cur`, i.e. "stay where you are". A sequence the
// schema does not declare at this position was therefore ENTERED, and its
// children bound into the ENCLOSING scope:
//
//	#268: an unknown sequence id carrying a child id 3 set the ROOT's field 3.
//	#272: a sequence opened at a string-array ELEMENT position (a §7.3 wire-type
//	      contradiction) bound its string as that element.
//
// Both are one missing default: an undeclared (scope, id) must move to a dead
// scope that matches no arm, so the whole subtree — children included — is
// discarded. The live scope is restored at the matching end by the stack, or by
// the `dead` depth counter for the levels inside the skipped subtree
// (generator#283).
func TestRustUnknownSequenceIsSkippedWhole(t *testing.T) {
	const src = `
version: 1
messages:
  probe:
    payload:
      a:            { id: 3, type: i16 }
      known:        { id: 10, type: struct, fields: { k: { id: 0, type: u32 } } }
      string_array: { id: 200, type: array, maxcount: 5, items: { type: string, maxlen: 64 } }
`
	for _, cfg := range []map[string]any{{"corelib": "rs"}, {"corelib": "rs-no-std"}} {
		got := moduleFromYAML(t, src, cfg)
		if !strings.Contains(got, "    Dead,\n}") {
			t.Errorf("(%v) _Loc needs a Dead scope for skipped subtrees:\n%s", cfg, got)
		}
		// The declared positions still descend...
		if !strings.Contains(got, "(_Loc::Root, 10) => _Loc::Root_known,") {
			t.Errorf("(%v) a declared nested struct must still be entered:\n%s", cfg, got)
		}
		// ... and everything else is discarded whole.
		if !strings.Contains(got, "            _ => _Loc::Dead,") {
			t.Errorf("(%v) sequence_begin's default arm must skip, not stay:\n%s", cfg, got)
		}
		// The defect itself.
		if strings.Contains(got, "_ => self.cur,") {
			t.Errorf("(%v) `_ => self.cur` lets a skipped subtree's children bind into the enclosing scope (#268/#272):\n%s", cfg, got)
		}
	}
}

// The same skip has to exist for a message that declares NO sequence of its own.
// The corelib cannot know which ids the schema declares, so it delivers every
// sequence; a message with no sequence_begin override at all would let the
// children of an unknown sequence arrive with `cur` still on root and bind there.
func TestRustScalarOnlyMessageStillSkipsAnUnknownSequence(t *testing.T) {
	const src = `
version: 1
messages:
  probe:
    payload:
      a: { id: 3, type: i16 }
`
	for _, cfg := range []map[string]any{{"corelib": "rs"}, {"corelib": "rs-no-std"}} {
		got := moduleFromYAML(t, src, cfg)
		// Emitted even though nothing here is a sequence, and `id` is named _id so
		// the generated crate stays warning-clean with no arms to read it.
		want := "    fn sequence_begin(&mut self, _id: sofab::Id) {\n" +
			"        // Inside a skipped subtree: count the level and stay Dead.\n" +
			"        if self.cur == _Loc::Dead { self.dead = self.dead.saturating_add(1); return; }\n" +
			"        if let Some(_slot) = self.stack.get_mut(self.sp) { *_slot = self.cur; self.sp += 1; } else { self.err = true; self.dead = self.dead.saturating_add(1); self.cur = _Loc::Dead; return; }\n" +
			"        self.cur = _Loc::Dead;\n" +
			"    }"
		if cfg["corelib"] == "rs-no-std" {
			want = strings.Replace(want, "        if let Some(_slot) = self.stack.get_mut(self.sp) { *_slot = self.cur; self.sp += 1; } else { self.err = true; self.dead = self.dead.saturating_add(1); self.cur = _Loc::Dead; return; }\n",
				"        if self.stack.push(self.cur).is_err() { self.err = true; self.dead = self.dead.saturating_add(1); self.cur = _Loc::Dead; return; }\n", 1)
		}
		if !strings.Contains(got, want) {
			t.Errorf("(%v) a scalar-only message must still override sequence_begin to skip:\n%s", cfg, got)
		}
		// A wildcard-only match would be a Clippy match_single_binding.
		if strings.Contains(got, "match (self.cur, id) {\n            _ => _Loc::Dead,") {
			t.Errorf("(%v) with no arms, emit the assignment rather than a single-binding match:\n%s", cfg, got)
		}
	}
}

// generator#283 (Crucible F-0055): the visitor's scope stack held one entry per
// OPENED sequence, so its depth was a property of the WIRE (up to MAX_DEPTH ==
// 255, §4.9/§6.2) while its no_std capacity was sized from the SCHEMA (the
// reachable frame count). A legal message that nested deeper overran it, the
// no_std push dropped the surplus silently, and the matching pops then restored
// the wrong scope — a field written after the unwind bound nowhere, and the
// message decoded ACCEPTED but missing that field.
//
// The fix is that only real scopes are stacked: a sequence opened while `cur` is
// already Dead is depth-counted instead, because every scope inside a skipped
// subtree is Dead and the stack would record nothing but the level to come back
// to. That makes the frame count a true bound on the stack, whatever the wire
// nests, on both profiles.
func TestRustSkippedSubtreeDepthIsCountedNotStacked(t *testing.T) {
	const src = `
version: 1
messages:
  probe:
    payload:
      known: { id: 10, type: struct, fields: { k: { id: 0, type: u32 } } }
`
	for _, cfg := range []map[string]any{{"corelib": "rs"}, {"corelib": "rs-no-std"}} {
		got := moduleFromYAML(t, src, cfg)
		if !strings.Contains(got, "    dead: u16,") {
			t.Errorf("(%v) the visitor needs a skipped-subtree depth counter:\n%s", cfg, got)
		}
		// It has to survive between feed calls: an unknown subtree can straddle a
		// chunk boundary in the incremental decoder.
		if !strings.Contains(got, "self.dead = dead;") {
			t.Errorf("(%v) `dead` must be part of the Decoder's persistent state:\n%s", cfg, got)
		}
		// Nothing is pushed for a level inside a skipped subtree...
		if !strings.Contains(got, "        if self.cur == _Loc::Dead { self.dead = self.dead.saturating_add(1); return; }") {
			t.Errorf("(%v) a sequence opened inside a skipped subtree must be counted, not stacked:\n%s", cfg, got)
		}
		// ... so nothing may be popped for it either.
		pop := "        self.cur = if self.sp > 0 { self.sp -= 1; self.stack[self.sp] } else { _Loc::Root };"
		if cfg["corelib"] == "rs-no-std" {
			pop = "        self.cur = self.stack.pop().unwrap_or(_Loc::Root);"
		}
		if !strings.Contains(got, "    fn sequence_end(&mut self) {\n"+
			"        // Closing a level of a skipped subtree: nothing was stacked for it.\n"+
			"        if self.dead > 0 { self.dead -= 1; return; }\n"+pop) {
			t.Errorf("(%v) sequence_end must unwind the counted levels before popping:\n%s", cfg, got)
		}
	}
	// The overflow that used to be silent is now reportable: no_std's push returns
	// a Result, and dropping it is what turned a capacity overrun into a wrong
	// value. (It is unreachable with the counter in place — this pins that the
	// belt-and-braces path stays.)
	got := moduleFromYAML(t, src, map[string]any{"corelib": "rs-no-std"})
	if !strings.Contains(got, "if self.stack.push(self.cur).is_err() { self.err = true;") {
		t.Errorf("a no_std scope-stack overflow must set the sticky err flag, not be discarded:\n%s", got)
	}
	if strings.Contains(got, "let _ = self.stack.push(self.cur);") {
		t.Errorf("the scope-stack push must not discard its Result (#283):\n%s", got)
	}
}

// TestRustStaticStorageOnStd: allow_dynamic: false against corelib-rs lowers
// schema-bounded fields to fixed-capacity heapless storage WITHOUT turning the
// crate into a no_std one, and without requiring the schema to bound everything.
//
// That last part is the whole difference from the no_std profile, and the reason
// the switch is adoptable: it applies PER FIELD wherever a bound exists, so a
// schema with one deliberately unbounded field still generates. no_std rejects
// the same schema at generate time (asserted in TestRustStructural), because a
// firmware target cannot fall back to a heap it does not have.
func TestRustStaticStorageOnStd(t *testing.T) {
	// The UNMODIFIED example: `somemap` carries no count on purpose.
	m := exampleModule(t, map[string]any{"allow_dynamic": false})

	for _, want := range []string{
		// Bounded fields take their bound as capacity.
		"pub somestring: heapless::String<50>,",
		"pub someblob: heapless::Vec<u8, 16>,",
		"pub someuintarray: heapless::Vec<u32, 4>,",
		"pub somestringarray: heapless::Vec<heapless::String<16>, 5>,",
		// Still a std crate: serde derived unconditionally. staticStore governs
		// message fields, not the environment; the decode stack is a fixed array
		// on std whatever the storage (TestRustStdDecodeStackIsFixed).
		"#[derive(Debug, Clone, PartialEq, serde::Serialize, serde::Deserialize)]",
		"stack: [_Loc; ",
		// A fixed-capacity destination is filled in place and its overflow is
		// reported, rather than being moved into as an owned String.
		"self.err = true;",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("std static-storage message.rs missing %q", want)
		}
	}
	// The unbounded field keeps a dynamic container instead of failing generation.
	if !strings.Contains(m, "pub somemap: Vec<") {
		t.Error("an unbounded field must stay in Vec under static storage on std (per-field, not all-or-nothing)")
	}
	for _, notWant := range []string{
		"#![no_std]",
		"alloc::string::String",
		"#[cfg_attr(feature = \"serde\", derive(serde::Serialize, serde::Deserialize))]",
	} {
		if strings.Contains(m, notWant) {
			t.Errorf("static storage on std must not make the crate no_std; found %q", notWant)
		}
	}

	// Same schema, same generator, dynamic storage: the DEFAULT against corelib-rs
	// is unchanged, so turning the switch on is opt-in and turning it off restores
	// byte-identical output.
	d := exampleModule(t, map[string]any{})
	if !strings.Contains(d, "pub somestring: String,") || strings.Contains(d, "heapless::") {
		t.Error("the corelib-rs default must stay String/Vec with no heapless anywhere")
	}
	if d == m {
		t.Error("allow_dynamic: false must actually change the emitted storage")
	}
}

// TestRustDecodeVerdictCarriesTruncation: corelib-rs#101 / corelib-rs-no-std#114
// moved INCOMPLETE out of `sofab::Error` and into `feed`'s success arm, where
// CORELIB_PLAN §5.2.1 says it belongs — it is an outcome, not a failure, and only
// the caller's framing can turn it into one. `sofab::Error::Incomplete` is gone,
// so the generated `Decoder::feed` mirrors the corelib and the two entry points
// that DO hold the framing keep rejecting truncation through a verdict type of
// their own (generator#461).
//
// The point of pinning this is that the wrong fix compiles. With `feed` returning
// `Result<Status, _>` the old `fed?;` / `self.feed(&[])?;` still build — `?` just
// drops the Status — and `try_decode` then accepts a truncated message and hands
// back a half-filled value. rustc says so only as an `unused must_use` warning,
// and nothing in CI runs `-D warnings`.
func TestRustDecodeVerdictCarriesTruncation(t *testing.T) {
	for _, cfg := range []map[string]any{
		{"corelib": "rs"},                               // std
		{"corelib": "rs-no-std"},                        // no_std, heapless
		{"corelib": "rs-no-std", "allow_dynamic": true}, // no_std, alloc
		{"corelib": "rs", "allow_dynamic": false},       // std, static storage
	} {
		m := exampleModule(t, cfg)
		for _, want := range []string{
			// One verdict type per crate, an enum union of the corelib's errors and
			// the single outcome its error channel deliberately does not model. This
			// is the Rust spelling of the Zig backend's
			// `DecodeError = sofab.Error || error{IncompleteMessage}` and of Kotlin's
			// non-corelib exception: a distinct name, so the §7 outcomes never
			// collapse into InvalidMsg.
			"pub enum DecodeError {",
			"    Incomplete,",
			"    Sofab(sofab::Error),",
			// `?` on a corelib error has to keep working inside the generated bodies.
			"impl From<sofab::Error> for DecodeError {",
			"impl core::fmt::Display for DecodeError {",
			// feed mirrors the corelib exactly: both ordinary outcomes in Ok, every
			// refusal in Err.
			"pub fn feed(&mut self, chunk: &[u8]) -> Result<sofab::Status, sofab::Error> {",
			// The two framing-holding entry points reject a trailing Incomplete, and
			// they must TEST it rather than lean on `?`.
			"if fed? == sofab::Status::Incomplete { return Err(DecodeError::Incomplete); }",
			"if self.feed(&[])? == sofab::Status::Incomplete {",
			"                return Err(DecodeError::Incomplete);",
		} {
			if !strings.Contains(m, want) {
				t.Errorf("message.rs (%v) missing decode-verdict shape %q", cfg, want)
			}
		}
		// The removed variant must not come back in any spelling: it no longer
		// exists on either corelib, and folding truncation onto InvalidMsg would
		// collapse two of the three §7 outcomes.
		if strings.Contains(m, "sofab::Error::Incomplete") {
			t.Errorf("message.rs (%v) still names sofab::Error::Incomplete, which both corelibs removed", cfg)
		}
		// `impl std::error::Error` is the std half only — the no_std crate has no
		// std to name, and Display (core::fmt) is what both share.
		if got, want := strings.Contains(m, "impl std::error::Error for DecodeError {}"), cfg["corelib"] != "rs-no-std"; got != want {
			t.Errorf("message.rs (%v): std::error::Error impl = %v, want %v", cfg, got, want)
		}
	}
}

// TestRustHarnessTreatsBothStatusesAsOrdinary: the streamdecode harness used to
// match `Ok(()) | Err(sofab::Error::Incomplete)`, which no longer compiles. Both
// statuses are ordinary mid-stream — an Incomplete chunk says the BYTES ended
// there, not that the message is bad — so the loop ignores the status entirely
// and lets finish() give the verdict, while every Err is fatal on the spot
// because since corelib-rs#101 the error channel carries only refusals.
func TestRustHarnessTreatsBothStatusesAsOrdinary(t *testing.T) {
	files, err := (&Backend{}).Generate(exampleSchema(t), map[string]any{"corelib": "rs", "emit": "project"})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	var main string
	for _, f := range files {
		if f.Path == "src/main.rs" {
			main = string(f.Content)
		}
	}
	if main == "" {
		t.Fatal("no src/main.rs")
	}
	for _, want := range []string{
		"                    match dec.feed(chunk) {",
		"                        Ok(_) => {}",
		"                        Err(e) => {",
		"                            let again = match dec.finish() {",
		"                            eprintln!(\"decode error: {:?} [finish={}]\", e, again);",
	} {
		if !strings.Contains(main, want) {
			t.Errorf("main.rs missing %q", want)
		}
	}
	if strings.Contains(main, "sofab::Error::Incomplete") {
		t.Error("main.rs still matches the removed sofab::Error::Incomplete variant")
	}
}

// TestRustStaticStorageCargoDep: heapless reaches the generated std crate only
// when static storage is selected. A project that never asked for inline storage
// should not gain a third-party container dependency.
func TestRustStaticStorageCargoDep(t *testing.T) {
	cargo := func(cfg map[string]any) string {
		t.Helper()
		cfg["emit"] = "project"
		files, err := (&Backend{}).Generate(exampleSchema(t), cfg)
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		for _, f := range files {
			if f.Path == "Cargo.toml" {
				return string(f.Content)
			}
		}
		t.Fatal("no Cargo.toml")
		return ""
	}
	if c := cargo(map[string]any{"allow_dynamic": false}); !strings.Contains(c, "heapless") {
		t.Error("static storage on std must declare the heapless dependency")
	}
	if c := cargo(map[string]any{}); strings.Contains(c, "heapless") {
		t.Error("the corelib-rs default must not pull in heapless")
	}
}

// TestRustHeaplessMajor: the `heapless` option picks the heapless major the
// generated crate depends on (generator#727). It moves exactly two things in
// Cargo.toml -- the crate's own heapless dependency and the corelib feature
// that implements sofab::seq::SeqVec for that major -- and nothing in src/: a
// heapless::Vec of 0.9 has a defaulted length-type parameter, so the generated
// code spells it the same way under both.
func TestRustHeaplessMajor(t *testing.T) {
	gen := func(cfg map[string]any) map[string]string {
		t.Helper()
		cfg["emit"] = "project"
		files, err := (&Backend{}).Generate(exampleSchemaBounded(t), cfg)
		if err != nil {
			t.Fatalf("generate %v: %v", cfg, err)
		}
		out := map[string]string{}
		for _, f := range files {
			out[f.Path] = string(f.Content)
		}
		return out
	}
	for _, tc := range []struct {
		name string
		cfg  func() map[string]any
		// The corelib feature this profile enables for its wrapper-array
		// destination under each major ("" = no heapless feature at all).
		feat08, feat09 string
		dep08, dep09   string
	}{
		{"rs-static", func() map[string]any { return map[string]any{"allow_dynamic": false} },
			`features = ["heapless"]`, `features = ["heapless09"]`,
			`heapless = { version = "0.8", features = ["serde"] }`, `heapless = { version = "0.9.4", features = ["serde"] }`},
		{"no-std-static", func() map[string]any { return map[string]any{"corelib": "rs-no-std"} },
			`"value64", "heapless"]`, `"value64", "heapless09"]`,
			`heapless = { version = "0.8", default-features = false }`, `heapless = { version = "0.9.4", default-features = false }`},
		// allow_dynamic: alloc::Vec destinations, so no corelib heapless feature;
		// the crate still depends on heapless for its decode stack and encode buffer.
		{"no-std-dynamic", func() map[string]any { return map[string]any{"corelib": "rs-no-std", "allow_dynamic": true} },
			`"value64", "alloc"]`, `"value64", "alloc"]`,
			`heapless = { version = "0.8", default-features = false }`, `heapless = { version = "0.9.4", default-features = false }`},
		{"no-std-std", func() map[string]any { return map[string]any{"corelib": "rs-no-std", "no_std": false} },
			`"value64", "heapless"]`, `"value64", "heapless09"]`,
			`heapless = { version = "0.8", features = ["serde"] }`, `heapless = { version = "0.9.4", features = ["serde"] }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := gen(tc.cfg())
			c08 := tc.cfg()
			c08["heapless"] = "0.8"
			v08 := gen(c08)
			c09 := tc.cfg()
			c09["heapless"] = "0.9"
			v09 := gen(c09)
			if def["Cargo.toml"] != v09["Cargo.toml"] {
				t.Error(`heapless: "0.9" must be the default`)
			}
			for _, w := range []string{tc.feat08, tc.dep08} {
				if !strings.Contains(v08["Cargo.toml"], w) {
					t.Errorf("0.8 Cargo.toml missing %q:\n%s", w, v08["Cargo.toml"])
				}
			}
			for _, w := range []string{tc.feat09, tc.dep09} {
				if !strings.Contains(v09["Cargo.toml"], w) {
					t.Errorf("0.9 Cargo.toml missing %q:\n%s", w, v09["Cargo.toml"])
				}
			}
			// heapless 0.9 raises the crate's MSRV; 0.8 keeps the corelib's and
			// declares none.
			if !strings.Contains(v09["Cargo.toml"], "edition = \"2021\"\nrust-version = \"1.88\"\n") {
				t.Errorf("0.9 Cargo.toml must declare rust-version 1.88:\n%s", v09["Cargo.toml"])
			}
			if strings.Contains(v08["Cargo.toml"], "rust-version") {
				t.Errorf("0.8 Cargo.toml must not declare a rust-version:\n%s", v08["Cargo.toml"])
			}
			if strings.Contains(v09["Cargo.toml"], `"0.8"`) || strings.Contains(v09["Cargo.toml"], `"heapless"]`) {
				t.Errorf("0.9 Cargo.toml still names heapless 0.8:\n%s", v09["Cargo.toml"])
			}
			for path, src := range v08 {
				if path == "Cargo.toml" {
					continue
				}
				if v09[path] != src {
					t.Errorf("%s differs between heapless 0.8 and 0.9; the generated code must not depend on the major", path)
				}
			}
		})
	}

	// Inert where the crate holds no heapless container at all.
	dyn := gen(map[string]any{"heapless": "0.9"})["Cargo.toml"]
	if strings.Contains(dyn, "heapless") {
		t.Errorf("corelib-rs with dynamic storage must not pull in heapless, whatever the major:\n%s", dyn)
	}
	if strings.Contains(dyn, "rust-version") {
		t.Errorf("a crate without heapless must not take heapless 0.9's rust-version:\n%s", dyn)
	}

	// A bad value is a config error, never a silent fallback to the default:
	// an unquoted YAML 0.9 arrives as a float.
	for _, bad := range []any{"1.0", "", 0.9, 0.8, 9, true} {
		_, err := (&Backend{}).Generate(exampleSchemaBounded(t), map[string]any{"heapless": bad})
		if err == nil {
			t.Errorf("heapless: %#v must be refused", bad)
			continue
		}
		if !strings.Contains(err.Error(), "heapless") {
			t.Errorf("heapless: %#v: error does not name the option: %v", bad, err)
		}
		if _, isString := bad.(string); !isString && !strings.Contains(err.Error(), "quote") {
			t.Errorf("heapless: %#v: a non-string error must tell the user to quote it: %v", bad, err)
		}
	}
}

// TestRustSerdeAllocFeature: a no_std crate declares serde without default
// features, so serde's impls for alloc::string::String / alloc::vec::Vec are
// reachable only through serde's `alloc` feature (generator#729). The crate's
// `serde` feature enables it exactly when the generated types hold an alloc
// container (allow_dynamic with a variable-length field); a heap-free crate
// keeps serde alloc-free, and the hosted Cargo.toml shapes, whose serde keeps
// its default `std`, never name it.
func TestRustSerdeAllocFeature(t *testing.T) {
	const withAlloc = `serde = ["dep:serde", "serde/alloc", "heapless/serde"]`
	const without = `serde = ["dep:serde", "heapless/serde"]`
	for _, tc := range []struct {
		def  string
		cfg  map[string]any
		want string // the crate's serde feature line ("" = none at all)
	}{
		{"seq_elements.yaml", map[string]any{"corelib": "rs"}, ""},
		{"seq_elements.yaml", map[string]any{"corelib": "rs", "allow_dynamic": false}, ""},
		{"seq_elements.yaml", map[string]any{"corelib": "rs-no-std"}, without},
		{"seq_elements.yaml", map[string]any{"corelib": "rs-no-std", "heapless": "0.9"}, without},
		{"seq_elements.yaml", map[string]any{"corelib": "rs-no-std", "allow_dynamic": true}, withAlloc},
		{"seq_elements.yaml", map[string]any{"corelib": "rs-no-std", "allow_dynamic": true, "heapless": "0.9"}, withAlloc},
		{"strings_blobs.yaml", map[string]any{"corelib": "rs-no-std", "allow_dynamic": true}, withAlloc},
		// allow_dynamic over a schema with no variable-length field: no alloc
		// container, so no alloc anywhere.
		{"enums.yaml", map[string]any{"corelib": "rs-no-std", "allow_dynamic": true}, without},
		{"seq_elements.yaml", map[string]any{"corelib": "rs-no-std", "no_std": false}, ""},
		{"seq_elements.yaml", map[string]any{"corelib": "rs-no-std", "no_std": false, "allow_dynamic": true}, ""},
	} {
		tc.cfg["emit"] = "project"
		files, ok := generateFile(t, "../../tests/matrix/corpus/defs/"+tc.def, tc.cfg)
		if !ok {
			t.Fatalf("%s %v: generation failed", tc.def, tc.cfg)
		}
		toml := files["Cargo.toml"]
		got := ""
		for _, line := range strings.Split(toml, "\n") {
			if strings.HasPrefix(line, "serde = [") {
				got = line
			}
		}
		if got != tc.want {
			t.Errorf("%s %v: serde feature = %q, want %q", tc.def, tc.cfg, got, tc.want)
		}
		if tc.want == "" && strings.Contains(toml, "serde/alloc") {
			t.Errorf("%s %v: a hosted crate must not name serde/alloc:\n%s", tc.def, tc.cfg, toml)
		}
		if (tc.want == withAlloc) != strings.Contains(files["src/lib.rs"], "extern crate alloc;") {
			t.Errorf("%s %v: serde/alloc must follow extern crate alloc:\n%s", tc.def, tc.cfg, files["src/lib.rs"])
		}
	}
}

// A schema bound that the fixlen LENGTH WORD already decides must be latched at
// that word, not once payload bytes arrive (CORELIB_PLAN §5.2, generator#267).
//
// The bounds are not new -- a scalar/element `maxlen` and a wrapper element's
// `id >= count` were both already rejected -- but they lived in the PAYLOAD
// callback, which never fires for a message truncated immediately after the
// length word. That reported INCOMPLETE where the same bytes read whole are
// INVALID, and §5.2 makes INVALID dominate precisely because the violation is
// already established by the bytes seen.
//
// The assertions below pin the three things that make this correct rather than
// merely present: the hook exists, both bounds are inside it, and every guard
// sits behind the DECLARED-subtype test -- the hook fires for whatever subtype
// arrived at a field id, and a contradicting one is a §7.3 skip, not this
// field's length.
func TestRustFixlenBeginLatchesBoundsAtTheLengthWord(t *testing.T) {
	m := moduleFromYAML(t, `version: 1
messages:
  m:
    payload:
      s:  { id: 0, type: string, maxlen: 8 }
      b:  { id: 1, type: blob, maxlen: 4 }
      sa: { id: 2, type: array, maxcount: 3, items: { type: string, maxlen: 6 } }
`, map[string]any{})

	if !strings.Contains(m, "fn fixlen_begin(&mut self, id: sofab::Id, subtype: sofab::FixlenType, total: usize)") {
		t.Fatal("no fixlen_begin override")
	}
	// Scalar maxlen, keyed by (scope, field id), under the declared subtype.
	if !strings.Contains(m, "sofab::FixlenType::Str => match (self.cur, id) {") ||
		!strings.Contains(m, "(_Loc::Root, 0) => if total > 8 { self.inv = true; return; },") {
		t.Error("a scalar string maxlen must be latched under sofab::FixlenType::Str")
	}
	if !strings.Contains(m, "sofab::FixlenType::Blob => match (self.cur, id) {") ||
		!strings.Contains(m, "(_Loc::Root, 1) => if total > 4 { self.inv = true; return; },") {
		t.Error("a scalar blob maxlen must be latched under sofab::FixlenType::Blob")
	}
	// A wrapper element carries BOTH bounds, over-index first: an element that is
	// not this array's element at all must not be measured against its bound.
	if !strings.Contains(m, "(_Loc::Root_sa, _) => { if let Err(_e) = sofab::seq::check_index(id, sofab::seq::Bound::Schema(3)) { self.refuse(_e); return; }; if total > 6 { self.inv = true; return; }; },") {
		t.Error("a wrapper element must latch over-index then element maxlen")
	}
	// And each bound is compared exactly once, at that word (#594): the payload
	// callbacks restate none of them.
	if !strings.Contains(m, "fn string(&mut self, id: sofab::Id, total: usize, offset: usize, chunk: &[u8]) {") {
		t.Error("the string callback must still be emitted")
	}
	if n := strings.Count(m, "total > 8"); n != 1 {
		t.Errorf("a scalar maxlen must be compared exactly once, got %d", n)
	}
	if n := strings.Count(m, "total > 6"); n != 1 {
		t.Errorf("an element maxlen must be compared exactly once, got %d", n)
	}
}

// TestRustWrapperIndexCap: a DYNAMIC wrapper array's element index is bounded by
// the receiver cap, checked before the Vec grows (ARCHITECTURE §9.5,
// generator#387).
//
// A wrapper array carries no count header, so `max_dyn_array_count` never
// reached it: its elements are keyed by an unbounded varint index and the
// collector grows to id + 1. Gap filling (§5.1) is why the INDEX and not the
// element count is the bound -- two delivered elements at id 0 and id 16383 are
// a 16384-slot Vec, so the index IS the length.
//
// The category is LimitExceeded, not InvalidMsg: the bytes are well formed and
// the same message decodes under a looser cap (CORELIB_PLAN §6.2.1).
func TestRustWrapperIndexCap(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      dstrs: { id: 0, type: array, items: { type: string } }
      dblbs: { id: 1, type: array, items: { type: blob } }
      dobjs: { id: 2, type: array, items: { type: struct, fields: { x: { id: 0, type: u32 } } } }
      dmat:  { id: 3, type: array, items: { type: array, items: { type: u32 } } }
      bstrs: { id: 4, type: array, maxcount: 4, items: { type: string } }
`
	doc, err := parser.Parse([]byte(src), "m.yaml")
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
	var m string
	for _, f := range files {
		if f.Path == "src/message.rs" {
			m = string(f.Content)
		}
	}

	for _, want := range []string{
		"(_Loc::Root_dstrs, _) => { if self.lim { return; }; match sofab::seq::reuse_leaf(&mut self.m.dstrs, &mut self.lv[0], id, sofab::seq::Bound::Cap(MAX_DYN_ARRAY_COUNT), <String>::clear)",
		"(_Loc::Root_dblbs, _) => { if self.lim { return; }; match sofab::seq::reuse_leaf(&mut self.m.dblbs, &mut self.lv[1], id, sofab::seq::Bound::Cap(MAX_DYN_ARRAY_COUNT), <Vec<u8>>::clear)",
		"(_Loc::Root_dobjs, _) => { if self.lim { return; }; if let Err(_e) = sofab::seq::reuse_elem(&mut self.m.dobjs, &mut self.lv[2], id, sofab::seq::Bound::Cap(MAX_DYN_ARRAY_COUNT), <M_Dobjs>::reset)",
		// A native matrix ROW takes the index cap too: its id is the outer array's
		// length. Its own element count is capped beside it, id first.
		"_Loc::Root_dmat, _) => { if let Err(_e) = sofab::seq::check_index(id, sofab::seq::Bound::Cap(MAX_DYN_ARRAY_COUNT)) { self.refuse(_e); self.afill = 0; return; }; if count > MAX_DYN_ARRAY_COUNT",
		// The corelib's LimitExceeded is filed as `lim`, never folded into inv...
		"sofab::Error::LimitExceeded => self.lim = true,",
		// and the flag is surfaced as the policy category, never as InvalidMsg.
		"if limited { return Err(DecodeError::Sofab(sofab::Error::LimitExceeded)); }",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("message.rs missing wrapper index cap %q:\n%s", want, m)
		}
	}
	// The cap governs only what the schema left unbounded (§9.5): a count:N array
	// keeps its own bound and its own category.
	if !strings.Contains(m, "(_Loc::Root_bstrs, _) => { if self.lim { if let Err(_e) = sofab::seq::check_index(id, sofab::seq::Bound::Schema(4)) { self.refuse(_e); } return; }; match sofab::seq::reuse_leaf(&mut self.m.bstrs, &mut self.lv[4], id, sofab::seq::Bound::Schema(4), <String>::clear)") {
		t.Errorf("a count:N wrapper array must keep its InvalidMsg schema bound:\n%s", m)
	}
}

// TestRustCapGuardsSitInsideKeyedArms: a §7.3-skipped field must never be capped
// (CORELIB_PLAN §6.2.1, generator#410). Rust keeps every receiver cap in the
// generated visitor (ARCHITECTURE §9.5.2), so nothing but this repo decides where
// the guard sits — and the property that makes the skip safe is structural: every
// cap lives inside a match arm keyed by the wire callback it is written in plus
// `(location, id)`, so an unknown id, or a wire type that contradicts the declared
// one, reaches no arm at all and is walked past uncapped.
//
// The test is on the arms, not on a decode, because the failure it guards against
// is a widened arm: a cap hoisted to the top of a callback, or an arm relaxed to
// match any location, still compiles, still passes every substring assertion about
// the cap being present, and silently caps the field §7.3 requires to be skipped.
// tests/conformance/rust/run.sh decodes the bytes that prove the same property end
// to end; this pins the shape that keeps it true.
func TestRustCapGuardsSitInsideKeyedArms(t *testing.T) {
	const src = `
version: 1
messages:
  dyn:
    payload:
      s:   { id: 0, type: string }
      b:   { id: 1, type: blob }
      arr: { id: 2, type: array, items: { type: u64 } }
      sa:  { id: 3, type: array, items: { type: string } }
      bs:  { id: 4, type: string, maxlen: 32 }
`
	doc, err := parser.Parse([]byte(src), "dyn.yaml")
	if err != nil {
		t.Fatal(err)
	}
	resolved, _ := doc.Resolve()
	if errs := parser.Validate(resolved); errs != nil {
		t.Fatalf("invalid: %v", errs)
	}
	sc, err := model.Build(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := analysis.Analyze(sc); err != nil {
		t.Fatal(err)
	}
	files, err := (&Backend{}).Generate(sc, map[string]any{
		"max_dyn_array_count": 4,
		"max_dyn_string_len":  16,
		"max_dyn_blob_len":    8,
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	var m string
	for _, f := range files {
		if f.Path == "src/message.rs" {
			m = string(f.Content)
		}
	}
	if m == "" {
		t.Fatal("no module")
	}

	seen := 0
	for _, line := range strings.Split(m, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.Contains(trimmed, "MAX_DYN_") ||
			strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "const ") {
			continue
		}
		seen++
		// Every remaining occurrence is a comparison, and it must be the body of a
		// match arm whose pattern names the location (and, for arrays, the wire
		// kind) this field decodes at. A guard that is not one caps whatever the
		// callback was handed, skipped or not.
		if !strings.HasPrefix(trimmed, "(_Loc::") && !strings.HasPrefix(trimmed, "(sofab::ArrayKind::") {
			t.Errorf("a receiver cap outside a keyed match arm (§7.3-skipped fields would be capped):\n%s", trimmed)
		}
	}
	if seen < 4 {
		t.Fatalf("expected a cap on each unbounded kind (string, blob, array, wrapper array), found %d", seen)
	}

	// The schema-bounded twin is compared against its own maxlen and never against
	// the cap: §6.2.1 forbids a cap on a field the schema already bounds, and the
	// verdict differs too (InvalidMsg, not LimitExceeded).
	if strings.Contains(m, "(_Loc::Root, 4) => if total > MAX_DYN_STRING_LEN") {
		t.Error("a maxlen-bounded string must not be measured against the receiver cap")
	}
	if !strings.Contains(m, "(_Loc::Root, 4) => if total > 32 { self.inv = true; return; },") {
		t.Errorf("the maxlen-bounded string must keep its own INVALID guard:\n%s", m)
	}
}

// The RECEIVER CAP is latched at the same length word, and with its own
// category (CORELIB_PLAN §6.2.1 "Enforcement point", ARCHITECTURE §9.5).
//
// The schema-maxlen half above was already latched there; the cap half was not,
// and stayed in the payload callback. So `02 a2 06` -- a length word declaring
// 100 bytes on a field capped at 8, then end of input -- reached no callback at
// all and answered INCOMPLETE, inviting a caller to keep feeding a stream this
// decoder had already refused. §6.3 makes the refusal terminal, so no
// continuation can lift it.
//
// What this pins beyond "a comparison exists": the CATEGORY split (a schema
// maxlen sets inv/InvalidMsg, a cap sets lim/LimitExceeded, never swapped), the
// EXCLUSIVITY of §6.2.1 (a schema-bounded field gets no cap arm at all), and the
// §7.3 subtype gate the arms sit behind.
func TestRustFixlenBeginLatchesTheReceiverCapAtTheLengthWord(t *testing.T) {
	m := moduleFromYAML(t, `version: 1
messages:
  m:
    payload:
      ds: { id: 0, type: string }
      bs: { id: 1, type: string, maxlen: 32 }
      db: { id: 2, type: blob }
      sa: { id: 3, type: array, items: { type: string } }
`, map[string]any{"max_dyn_string_len": 8, "max_dyn_blob_len": 8, "max_dyn_array_count": 4})

	fx := m[strings.Index(m, "fn fixlen_begin("):strings.Index(m, "fn string(")]
	if fx == "" {
		t.Fatal("no fixlen_begin override")
	}
	for _, want := range []string{
		// A schema-unbounded string/blob: the receiver cap, as LimitExceeded.
		"(_Loc::Root, 0) => if total > MAX_DYN_STRING_LEN { self.lim = true; return; },",
		"(_Loc::Root, 2) => if total > MAX_DYN_BLOB_LEN { self.lim = true; return; },",
		// A schema-bounded one keeps INVALID and its own number: §6.2.1 forbids
		// the cap on a field the schema bounds, even a maxlen far above the cap.
		"(_Loc::Root, 1) => if total > 32 { self.inv = true; return; },",
		// A wrapper element's own length is capped here too. (Its element INDEX
		// is a separate §6.2.1 bound, still applied in the payload callback --
		// out of scope here and noted so a reader does not mistake its absence
		// for a rule this test covers.)
		"(_Loc::Root_sa, _) => { if total > MAX_DYN_STRING_LEN { self.lim = true; return; }; },",
		// ...all of it behind the §7.3 declared-subtype gate.
		"sofab::FixlenType::Str => match (self.cur, id) {",
		"sofab::FixlenType::Blob => match (self.cur, id) {",
	} {
		if !strings.Contains(fx, want) {
			t.Errorf("fixlen_begin missing %q\ngot:\n%s", want, fx)
		}
	}
	// The cap never wears the schema bound's category, nor the reverse.
	if strings.Contains(fx, "MAX_DYN_STRING_LEN { self.inv") || strings.Contains(fx, "total > 32 { self.lim") {
		t.Error("a receiver cap is LimitExceeded and a schema maxlen is InvalidMsg (§6.2.1/§6.3); the two must not be swapped")
	}
	// no_std configures no cap at all, so nothing is capped there and the arms
	// must not appear -- the constants do not exist in that crate.
	ns := moduleFromYAML(t, `version: 1
messages:
  m:
    payload:
      ds: { id: 0, type: string, maxlen: 8 }
`, map[string]any{"corelib": "rs-no-std"})
	if strings.Contains(ns, "MAX_DYN_STRING_LEN") {
		t.Error("the no_std profile names no receiver cap")
	}
}

// A schema-bounded native array must be SIZED from the wire count its own bound
// check just approved, not grown into -- and never beyond a ceiling
// (generator#505).
//
// The defect: array_begin read the count, compared it against the schema `maxcount`
// and then discarded it. `Vec::clear()` only resets the length, so a field that
// starts life as `Vec::new()` (capacity 0) grew under the pushes that followed --
// measured, a `maxcount: 8` u16 array took two allocations and a copy, and a
// `maxcount: 4` u32 array took one allocation of capacity 4 whatever the wire count
// was. (Vec floors its first allocation at 4, or 8 for a byte-sized element, so
// the doubling only bites past that floor -- the issue's "1, 2, 4" is not what
// Vec does.) The two sibling backends never grew at all: go writes
// `make([]uint32, 0, count)` and csharp `new int[count]`, one allocation in the
// exact size, which is what ARCHITECTURE §9.5 shape A asks for.
//
// The SCOPE boundary is the load-bearing half, and it is the one TestCsDecodeLimits
// records: a schema-bounded array is pre-sized because its bound already caps what
// the wire may ask for, while the count-LESS arm is deliberately left lazy. Its
// MAX_DYN_ARRAY_COUNT is a refusal threshold, not a size hint -- reserving 65536
// elements because a message was permitted to carry that many is exactly the eager
// allocation from an untrusted count that that arm exists to prevent.
//
// The SECOND boundary is the ceiling, and it is what the first cut of #505 got
// wrong: `count > N` only proves the wire stayed inside the SCHEMA's N, and the
// schema language caps N at 2147483647. Measured against corelib-rs 7599f9a on
// `arr: array<u64>, maxcount: 2000000`, a FOUR-byte truncated prefix -- the array
// header and its count word, nothing else -- allocated 16,000,000 bytes and then
// returned Incomplete; the same input costs 0 without the pre-size and 524,288
// with the clamp. So the reserve is capped at the resolved max_dyn_array_count,
// the number this project already treats as its amplification barrier.
func TestRustBoundedArrayReservesTheWireCount(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      nums: { id: 0, type: array, maxcount: 4, items: { type: u32 } }
      fps:  { id: 1, type: array, maxcount: 3, items: { type: fp32 } }
      s:
        id: 2
        type: struct
        fields:
          vals: { id: 0, type: array, maxcount: 5, items: { type: u32 } }
      mat:  { id: 3, type: array, maxcount: 2, items: { type: array, maxcount: 6, items: { type: u32 } } }
      rows:
        id: 4
        type: array
        maxcount: 2
        items:
          type: struct
          fields:
            vs: { id: 0, type: array, maxcount: 7, items: { type: u64 } }
`
	// Every profile whose bounded array lands in a container that HAS a
	// reserve_exact: std (Vec), and the no_std profile asked for alloc storage
	// (alloc::vec::Vec), which grows exactly like the std one. The axis is
	// staticStore, not no_std.
	for _, cfg := range []map[string]any{
		{},
		{"corelib": "rs"},
		{"corelib": "rs-no-std", "allow_dynamic": true},
	} {
		m := moduleFromYAML(t, src, cfg)
		for _, want := range []string{
			// Whole arms, so the ORDER is pinned too: the reserve can only ever
			// follow the over-count reject. Reserving first would hand an
			// attacker-controlled count straight to the allocator.
			"(sofab::ArrayKind::Unsigned, _Loc::Root, 0) => { if count > 4 { self.inv = true; self.afill = 0; return; }; self.m.nums.clear(); self.m.nums.reserve_exact(count) },",
			// A fixlen (fp) array is the same arm, reached through its own subtype.
			"(sofab::ArrayKind::Fp32, _Loc::Root, 1) => { if count > 3 { self.inv = true; self.afill = 0; return; }; self.m.fps.clear(); self.m.fps.reserve_exact(count) },",
			// Under a struct, addressed through the frame's path -- the bound is not
			// a property of being at Root.
			"(sofab::ArrayKind::Unsigned, _Loc::Root_s, 0) => { if count > 5 { self.inv = true; self.afill = 0; return; }; self.m.s.vals.clear(); self.m.s.vals.reserve_exact(count) },",
			// ...and inside a struct that is the ELEMENT of a wrapper sequence, where
			// the arm is addressed through the element index and fires once per
			// element rather than once per message. That is the fourth reach of the
			// leaf arm, and the first cut of #505 left it out of its own surface
			// claim; csharp emits `new ulong[count]` at the identical shape.
			"(sofab::ArrayKind::Unsigned, _Loc::Root_rows_e, 0) => { if count > 7 { self.inv = true; self.afill = 0; return; }; self.m.rows[self._ix1].vs.clear(); self.m.rows[self._ix1].vs.reserve_exact(count) },",
			// A nested row is the same field one level down: its INNER count is
			// checked by the row guards, so the row reserve_row just opened -- and
			// CLEARED -- is sized from it, on the Ok arm only: a full fixed-capacity
			// outer container refuses instead. The reserve is UNCONDITIONAL: it once
			// sat behind an `is_empty()` guard, which existed only because this arm
			// did not clear and a repeated row id would otherwise have reserved
			// len + M -- with the clear in front, len is always 0 here (see
			// rowReserve, generator#509).
			seqFor(cfg, "if count > 6 { self.inv = true; self.afill = 0; return; }; match sofab::seq::reserve_row(&mut self.m.mat, id, sofab::seq::Bound::Schema(2)) { Ok(_r) => _r.reserve_exact(count), Err(_e) => { self.refuse(_e); self.afill = 0; return; } } self._ix0 = id as usize; },", "self.m.mat", 0, ""),
		} {
			if !strings.Contains(m, want) {
				t.Errorf("message.rs (%v) missing %q:\n%s", cfg, want, m)
			}
		}
	}

	// The count-LESS arms keep their hardening: rejected against the receiver cap,
	// and then grown on demand. A reserve here would let a three-byte header cost
	// a 64K-element allocation. Both faces are checked -- the LEAF (`free`) and the
	// nested ROW (`matfree`), whose inner array carries no count either and whose
	// guard is therefore rowReserve's `fr.ecap < 0` branch.
	//
	// `huge` is the ceiling case: a schema bound two orders of magnitude past the
	// resolved max_dyn_array_count, which must be pre-sized to the CEILING and not
	// to whatever the header asked for.
	const unbounded = `
version: 1
messages:
  m:
    payload:
      bounded: { id: 0, type: array, maxcount: 4, items: { type: u32 } }
      free:    { id: 1, type: array, items: { type: u32 } }
      matfree: { id: 2, type: array, maxcount: 2, items: { type: array, items: { type: u32 } } }
      huge:    { id: 3, type: array, maxcount: 2000000, items: { type: u64 } }
      wrapped:
        id: 4
        type: array
        items:
          type: struct
          fields:
            vs: { id: 0, type: array, maxcount: 7, items: { type: u64 } }
`
	d := moduleFromYAML(t, unbounded, map[string]any{})
	if !strings.Contains(d, "(sofab::ArrayKind::Unsigned, _Loc::Root, 1) => { if count > MAX_DYN_ARRAY_COUNT { self.lim = true; self.afill = 0; return; }; self.m.free.clear() },") {
		t.Errorf("the count-less arm must stay lazy -- clear and nothing else:\n%s", d)
	}
	if strings.Contains(d, "self.m.free.reserve") {
		t.Errorf("an unbounded array must never be pre-sized from an untrusted count:\n%s", d)
	}
	// The count-less ROW: the outer array is bounded (maxcount: 2) and the INNER one
	// is not, so the row is opened and CLEARED but must not be SIZED -- a three-byte
	// row header reserving MAX_DYN_ARRAY_COUNT elements is the same eager allocation
	// one level down. Pinned to the closing brace, because the whole assertion is
	// that the clear is all that follows the index store.
	//
	// The clear is not optional here. §7.4 replacement does not depend on the row
	// carrying a schema bound, so dropping it on the count-less arm would leave
	// exactly one shape in the backend that still merges a repeated row id
	// (generator#509).
	if !strings.Contains(d, "if let Err(_e) = sofab::seq::reuse_row(&mut self.m.matfree, &mut self.lv[0], id, sofab::seq::Bound::Schema(2)) { self.refuse(_e); self.afill = 0; return; } self._ix0 = id as usize; },") {
		t.Errorf("a count-less row must be opened and cleared, and left unsized:\n%s", d)
	}
	if strings.Contains(d, "(&mut self.m.matfree, &mut self.lv[0], id, sofab::seq::Bound::Schema(2)) { Ok(_r) => _r.reserve") {
		t.Errorf("a count-less row must never be pre-sized from an untrusted count:\n%s", d)
	}
	// ...while the bounded field in the very same message still is.
	if !strings.Contains(d, "self.m.bounded.clear(); self.m.bounded.reserve_exact(count)") {
		t.Errorf("a bounded array beside an unbounded one must still be sized:\n%s", d)
	}
	// The ceiling. 2000000 is far past the resolved cap, so the reserve is clamped
	// -- capacity is a hint, so the Vec still grows to hold a wire that really
	// delivers more, but a truncated prefix can no longer buy the schema's whole
	// declared worst case.
	if !strings.Contains(d, "if count > 2000000 { self.inv = true; self.afill = 0; return; }; self.m.huge.clear(); self.m.huge.reserve_exact(count.min(65536)) },") {
		t.Errorf("a schema count past the ceiling must be pre-sized to the ceiling:\n%s", d)
	}
	// The wrapper-sequence element arm is the one that fires up to
	// MAX_DYN_ARRAY_COUNT times per message; it is bounded per firing by its own
	// schema count, and now by the ceiling as well.
	if !strings.Contains(d, "(sofab::ArrayKind::Unsigned, _Loc::Root_wrapped_e, 0) => { if count > 7 { self.inv = true; self.afill = 0; return; }; self.m.wrapped[self._ix1].vs.clear(); self.m.wrapped[self._ix1].vs.reserve_exact(count) },") {
		t.Errorf("a bounded array under an unbounded wrapper sequence must be sized:\n%s", d)
	}

	// The ceiling follows the CONFIG, not a constant: max_dyn_array_count is what
	// resolves it, and it is resolved even in a schema that has no unbounded array
	// at all -- where MAX_DYN_ARRAY_COUNT is never emitted, so the clamp could not
	// be spelled with it.
	c := moduleFromYAML(t, `
version: 1
messages:
  m:
    payload:
      big: { id: 0, type: array, maxcount: 500, items: { type: u64 } }
`, map[string]any{"max_dyn_array_count": 100})
	if strings.Contains(c, "MAX_DYN_ARRAY_COUNT") {
		t.Errorf("a fully bounded schema emits no receiver cap to clamp with:\n%s", c)
	}
	if !strings.Contains(c, "self.m.big.clear(); self.m.big.reserve_exact(count.min(100)) },") {
		t.Errorf("the clamp must be the resolved max_dyn_array_count:\n%s", c)
	}

	// The fixed-capacity profiles emit no reserve at all: a heapless::Vec<T, N>
	// carries its capacity in its type, is already the exact allocation the bound
	// describes, and has no reserve_exact to call.
	for _, cfg := range []map[string]any{
		{"corelib": "rs-no-std"},
		{"corelib": "rs", "allow_dynamic": false},
	} {
		m := moduleFromYAML(t, src, cfg)
		if strings.Contains(m, "reserve_exact") {
			t.Errorf("message.rs (%v) must not reserve into fixed-capacity storage:\n%s", cfg, m)
		}
		if !strings.Contains(m, "(sofab::ArrayKind::Unsigned, _Loc::Root, 0) => { if count > 4 { self.inv = true; self.afill = 0; return; }; self.m.nums.clear() },") {
			t.Errorf("message.rs (%v) fixed-capacity arm must be clear-only:\n%s", cfg, m)
		}
	}
}

// generator#508: EVERY branch that rejects a native array must disarm the fill
// budget, not merely set the sticky flag and return.
//
// `self.inv` / `self.lim` are read at the END of the decode; the corelib cannot
// see either, so it goes on delivering every element the wire announced. The
// element store runs while `afill > 0`, so a reject that only returned left the
// rejected elements streaming into the destination — measured at 8 MB of heap for
// a forged `count=1000000` on a `corelib: rs` field whose declared storage is 32
// bytes, with the verdict correctly InvalidMsg throughout.
//
// The disarm reuses the `afill == 0` test the store ALREADY opens with, so it
// costs nothing per element. That is why it is the mechanism rather than an
// `if !self.inv` at the store, which would be a branch on every element of every
// array on a maxspeed target for a condition false in every honest decode.
func TestRustRejectDisarmsTheFill(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      bigs:   { id: 0, type: array, maxcount: 4, items: { type: u64 } }
      fx:     { id: 2, type: array, maxcount: 4, items: { type: fp64 } }
      narrow: { id: 3, type: array, maxcount: 8, items: { type: u32 } }
      signed: { id: 4, type: array, maxcount: 8, items: { type: i16 } }
      scalar: { id: 5, type: u8 }
      mat:    { id: 6, type: array, maxcount: 2, items: { type: array, maxcount: 4, items: { type: u32 } } }
`
	// Both std profiles whose destination is a growable Vec<T>: `corelib: rs` and
	// the no_std crate asked for alloc storage. The heapless profiles were never
	// exposed — `heapless::Vec::push` returns Err past N and the store discards it
	// — but they emit the same arms, and the disarm is free there too.
	var mods []string
	for _, cfg := range []map[string]any{
		{"corelib": "rs"},
		{"corelib": "rs-no-std", "allow_dynamic": true},
		{"corelib": "rs-no-std"},
	} {
		m := moduleFromYAML(t, src, cfg)
		mods = append(mods, m)
		for _, want := range []string{
			// The schema-bounded count header — the shape the issue measured. The
			// disarm precedes #505's reserve, which is untouched and still only ever
			// reached by a count the reject has already approved.
			"(sofab::ArrayKind::Unsigned, _Loc::Root, 0) => { if count > 4 { self.inv = true; self.afill = 0; return; }; self.m.bigs.clear()",
			// The fixlen (fp) twin, reached through its own subtype: the issue never
			// measured it and it was exposed identically.
			"(sofab::ArrayKind::Fp64, _Loc::Root, 2) => { if count > 4 { self.inv = true; self.afill = 0; return; }; self.m.fx.clear()",
			// A native ROW's two bounds — the row id against the outer count, and the
			// row's own element count against the inner one. These already disarmed;
			// pinned so they stay that way.
			"(sofab::ArrayKind::Unsigned, _Loc::Root_mat, _) => { if let Err(_e) = sofab::seq::check_index(id, sofab::seq::Bound::Schema(2)) { self.refuse(_e); self.afill = 0; return; }; if count > 4 { self.inv = true; self.afill = 0; return; }",
			// The MID-ARRAY width trip: an element that breaches its declared width
			// invalidates the message, and every later element of that same array
			// still arrives. Unsigned and signed forms both; the push that follows is
			// spelled differently per profile, so the assertion stops at the reject.
			"self.afill -= 1; if value > 4294967295 { self.inv = true; self.afill = 0; return; }",
			"self.afill -= 1; if value < -32768 || value > 32767 { self.inv = true; self.afill = 0; return; }",
		} {
			if !strings.Contains(m, want) {
				t.Errorf("message.rs (%v) missing %q:\n%s", cfg, want, m)
			}
		}
		// A SCALAR field's width reject keeps the plain form: there is no fill to
		// disarm, nothing further is delivered for it, and writing afill there would
		// claim a relationship that does not exist.
		if !strings.Contains(m, "(_Loc::Root, 5) => { if value > 255 { self.inv = true; return; }; self.m.scalar = value as u8 },") {
			t.Errorf("message.rs (%v) a scalar width reject must not touch afill:\n%s", cfg, m)
		}
	}

	// The receiver-cap reject on a count-LESS array, which only the std profile
	// configures. It was already safe by a different mechanism (`if !self.lim` at
	// the store, generator#102) and stays so; the disarm is what makes the two
	// arms agree on the mechanism and not merely on the outcome.
	// A count-LESS field cannot appear in the schema above: no_std refuses one in
	// either storage mode, so it needs its own std-only schema. It also carries a
	// STRING array and an array of STRUCTS, which the scan below has to be narrow
	// enough not to trip over — see there.
	d := moduleFromYAML(t, `
version: 1
messages:
  m:
    payload:
      bigs:   { id: 0, type: array, maxcount: 4, items: { type: u64 } }
      free:   { id: 1, type: array, items: { type: u32 } }
      narrow: { id: 3, type: array, maxcount: 8, items: { type: u32 } }
      strs:   { id: 4, type: array, maxcount: 3, items: { type: string, maxlen: 8 } }
      objs:   { id: 5, type: array, maxcount: 2, items: { type: struct, fields: { x: { id: 0, type: u32 } } } }
      mat:    { id: 6, type: array, maxcount: 2, items: { type: array, maxcount: 4, items: { type: u32 } } }
`, map[string]any{"corelib": "rs", "max_dyn_array_count": 64})
	if !strings.Contains(d, "(sofab::ArrayKind::Unsigned, _Loc::Root, 1) => { if count > MAX_DYN_ARRAY_COUNT { self.lim = true; self.afill = 0; return; }; self.m.free.clear() },") {
		t.Errorf("the over-cap count header must disarm the fill too:\n%s", d)
	}
	for _, m := range append(mods, d) {
		scanForArmedRejects(t, m)
	}
}

// scanForArmedRejects fails if any line of an emitted visitor latches a verdict
// flag and returns while a NATIVE-ARRAY FILL BUDGET IS STILL ARMED — the whole of
// generator#508, stated as a scan rather than as a list of arms, so a reject added
// later has to answer the question rather than inherit silence.
//
// The scan is keyed on `self.afill`, and that narrowness is the point rather than
// an accident. A reject only owes a disarm where a fill exists to disarm, and
// exactly the lines that carry one mention afill: the element stores (`self.afill
// -= 1`) and the array_begin count/index arms (`self.afill = 0` once they reject).
// Keying on "mentions a bound and latches a flag" instead would flag two arms that
// are correct as written and have no fill to switch off — a string-array element
// store, `(_Loc::Root_strs, _) => { if id as usize >= 3 { self.inv = true; return; }
// ... }`, and the wrapper `sequence_begin` over-index arm an array of structs emits.
// Both are in the scanned schema above for that reason. Flagging them would push
// the next author into writing a meaningless `self.afill = 0` onto a payload path.
//
// A rejecting arm that HAS disarmed reads `self.inv = true; self.afill = 0; return;`
// and so does not contain `= true; return;`; one that has not reads
// `self.inv = true; return;` on a line that also mentions afill, and is caught.
func scanForArmedRejects(t *testing.T, module string) {
	t.Helper()
	disarms := 0
	for _, arm := range strings.Split(module, "\n") {
		if !strings.Contains(arm, "self.afill") {
			continue
		}
		if strings.Contains(arm, "self.afill = 0;") {
			disarms++
		}
		if !strings.Contains(arm, "self.inv = true;") && !strings.Contains(arm, "self.lim = true;") {
			continue
		}
		if strings.Contains(arm, "= true; return;") {
			t.Errorf("a native-array reject returns with the fill still armed:\n  %s", strings.TrimSpace(arm))
		}
	}
	// A scan that matched nothing proves nothing: if the emitted spelling of the
	// disarm ever changes, this test must fail rather than quietly pass over a
	// module it no longer understands.
	if disarms == 0 {
		t.Errorf("no disarming reject found at all — the scan is keyed on a spelling the backend no longer emits:\n%s", module)
	}
}

// TestRustStdDecodeStackIsFixed: on std the decoder's scope stack is a fixed
// `[_Loc; D+1]` (D = the deepest frame's depth), not a Vec that allocates at the
// first sequence_begin of every decode. The size is counted the way the decoder
// pushes -- one level per sequence_begin that enters a live scope: a struct/union
// field, a wrapper array, a wrapper element; a native row opens no sequence -- so
// each schema below adds one of those kinds on top of the last. One too few
// answers BufferFull on the longest well-formed chain, which
// tests/conformance/rust/decode_stack_depth.rs runs; this pins the arithmetic.
func TestRustStdDecodeStackIsFixed(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		want          int
	}{
		{"scalars only", `      a: { id: 0, type: u32 }`, 1},
		{"native row adds nothing", `      mat: { id: 0, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: u32 } } }`, 2},
		{"string array", `      s: { id: 0, type: array, maxcount: 3, items: { type: string, maxlen: 8 } }`, 2},
		{"struct in struct", `      a: { id: 0, type: struct, fields: { b: { id: 0, type: struct, fields: { v: { id: 0, type: u32 } } } } }`, 3},
		{"struct element", `      o: { id: 0, type: array, maxcount: 2, items: { type: struct, fields: { v: { id: 0, type: u32 } } } }`, 3},
		{"union arm in struct element", `      o: { id: 0, type: array, maxcount: 2, items: { type: struct, fields: { u: { id: 0, type: union, default_id: 0, oneof: { x: { id: 0, type: u32 }, y: { id: 1, type: struct, fields: { v: { id: 0, type: u32 } } } } } } } }`, 5},
		{"wrapper rows of strings", `      r: { id: 0, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: string, maxlen: 8 } } }`, 3},
		{"wrapper rows of wrapper rows of blobs", `      r: { id: 0, type: array, maxcount: 2, items: { type: array, maxcount: 2, items: { type: array, maxcount: 2, items: { type: blob, maxlen: 8 } } } }`, 4},
	} {
		src := "version: 1\nmessages:\n  probe:\n    payload:\n" + tc.payload + "\n"
		for _, cfg := range []map[string]any{{"corelib": "rs"}, {"corelib": "rs", "allow_dynamic": false}, {"corelib": "rs-no-std", "no_std": false}} {
			got := moduleFromYAML(t, src, cfg)
			for _, want := range []string{
				fmt.Sprintf("    stack: [_Loc; %d],\n    sp: usize,\n", tc.want),         // V
				fmt.Sprintf("        stack: [_Loc; %d],\n        sp: usize,\n", tc.want), // Decoder
				fmt.Sprintf("stack: [_Loc::Root; %d], sp: 0,", tc.want),                  // every init
				"stack: self.stack, sp: self.sp,",                                        // copied, not mem::take'n
				"if let Some(_slot) = self.stack.get_mut(self.sp) { *_slot = self.cur; self.sp += 1; } else { self.err = true; self.dead = self.dead.saturating_add(1); self.cur = _Loc::Dead; return; }",
				"self.cur = if self.sp > 0 { self.sp -= 1; self.stack[self.sp] } else { _Loc::Root };",
			} {
				if !strings.Contains(got, want) {
					t.Errorf("%s (%v): missing %q:\n%s", tc.name, cfg, want, got)
				}
			}
			if strings.Contains(got, "Vec<_Loc>") || strings.Contains(got, "self.stack.push(") {
				t.Errorf("%s (%v): the std decode stack must not be a Vec", tc.name, cfg)
			}
		}
		// no_std keeps its heapless stack sized from the frame count: the
		// bare-metal footprint does not move.
		got := moduleFromYAML(t, src, map[string]any{"corelib": "rs-no-std"})
		if !strings.Contains(got, "stack: heapless::Vec<_Loc,") || strings.Contains(got, "sp: usize") {
			t.Errorf("%s: no_std must keep its heapless::Vec stack:\n%s", tc.name, got)
		}
	}
}

// TestRustWrapperStringArrayNoPresize: a string/blob wrapper array on growable
// storage grows (sofab::seq, Vec::resize_with) to what the message carries. It is NOT reserved to its
// schema `maxcount` up front: `maxcount` is a capacity (MESSAGE_SPEC §5.1), so doing
// that would allocate the declared worst case on every decode -- up to
// max_dyn_array_count elements for one element on the wire -- which is what
// allow_dynamic: true exists to avoid.
func TestRustWrapperStringArrayNoPresize(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      bs:  { id: 0, type: array, maxcount: 5, items: { type: string, maxlen: 16 } }
      bb:  { id: 1, type: array, maxcount: 3, items: { type: blob,   maxlen: 16 } }
      big: { id: 2, type: array, maxcount: 100000, items: { type: string, maxlen: 4 } }
`
	m := moduleFromYAML(t, src, map[string]any{"corelib": "rs"})
	for _, want := range []string{
		"(_Loc::Root_bs, _) => { match sofab::seq::reuse_leaf(&mut self.m.bs, &mut self.lv[0], id, sofab::seq::Bound::Schema(5), <String>::clear) { Ok(_e) => _e.push_str(_s), Err(_e) => { self.refuse(_e); } } }",
		"(_Loc::Root_bb, _) => { match sofab::seq::reuse_leaf(&mut self.m.bb, &mut self.lv[1], id, sofab::seq::Bound::Schema(3), <Vec<u8>>::clear) { Ok(_e) => _e.extend_from_slice(_b), Err(_e) => { self.refuse(_e); } } }",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("std dynamic message.rs missing %q:\n%s", want, m)
		}
	}
	for _, f := range []string{"bs", "bb", "big"} {
		if strings.Contains(m, "self.m."+f+".reserve") {
			t.Errorf("wrapper array %s must grow to what the message carries, not reserve its schema count:\n%s", f, m)
		}
	}
}

// TestRustNoBlanketAllow: the generated module carries no crate- or module-wide
// lint allow. Every warning rustc would raise is fixed where it is emitted, and
// the only allows left are narrow ones on the item that needs them, so a user
// building with `-D warnings` sees exactly what the generator is answerable for.
func TestRustNoBlanketAllow(t *testing.T) {
	narrow := map[string]bool{
		"#[allow(deprecated)]": true,
		"#[allow(non_camel_case_types)] // variants spell the schema path (Root_a_b), not a type name": true,
		approxConstantAllow:  true,
		derivableImplsAllow:  true,
		visitorClippyAllow:   true,
		unionEnumAllow:       true,
		leafModAllow:         true,
		decodeModAllow:       true,
		typeNameAllow("M_A"): true,
	}
	for _, cfg := range []map[string]any{
		{"corelib": "rs"},
		{"corelib": "rs", "allow_dynamic": false},
		{"corelib": "rs-no-std"},
		{"corelib": "rs-no-std", "allow_dynamic": true},
	} {
		m := exampleModule(t, cfg)
		if strings.Contains(m, "#![allow") {
			t.Errorf("%v: module-wide #![allow] is back", cfg)
		}
		for _, ln := range strings.Split(m, "\n") {
			ln = strings.TrimSpace(ln)
			if strings.HasPrefix(ln, "#[allow") && !narrow[ln] {
				t.Errorf("%v: unexpected allow %q", cfg, ln)
			}
		}
	}
}

// TestRustUnarmedScalarVisitHasNoUnusedParams: a message with no signed field
// has no arm for signed(). The method then only drains an array delivered at a
// scalar id, with its parameters marked unused -- not a wildcard-only match over
// an id and a value nothing reads.
func TestRustUnarmedScalarVisitHasNoUnusedParams(t *testing.T) {
	m := moduleFromYAML(t, "version: 1\nmessages:\n  u: { payload: { a: { id: 0, type: u32 } } }\n", map[string]any{"corelib": "rs"})
	want := "    fn signed(&mut self, _id: sofab::Id, _value: sofab::Signed) {\n" +
		"        if self.askip > 0 { self.askip -= 1; } // array delivered at a scalar id\n" +
		"    }\n"
	if !strings.Contains(m, want) {
		t.Errorf("unarmed signed() not in its drain-only form:\n%s", sliceFn(t, m, "    fn signed("))
	}
	if !strings.Contains(m, "    fn unsigned(&mut self, id: sofab::Id, value: sofab::Unsigned) {") {
		t.Error("armed unsigned() lost its named parameters")
	}
}

// TestRustModuleImportsNothing: src/message.rs spells the corelib, serde and
// the standard crates as paths, so a schema type can never shadow an import --
// neither at module level nor in a per-message decoder module, whose own items
// all start with `_` (ARCHITECTURE §8, "Naming").
func TestRustModuleImportsNothing(t *testing.T) {
	for _, cfg := range []map[string]any{{"corelib": "rs"}, {"corelib": "rs-no-std", "no_std": true}} {
		m := exampleModule(t, cfg)
		for _, ln := range strings.Split(m, "\n") {
			ln = strings.TrimSpace(ln)
			if strings.HasPrefix(ln, "use ") && ln != "use super::*;" {
				t.Errorf("%v: unexpected import %q", cfg, ln)
			}
		}
		if !strings.Contains(m, "fn array_begin(&mut self, id: sofab::Id, kind: sofab::ArrayKind, count: usize)") {
			t.Errorf("%v: array_begin does not spell the corelib as a path", cfg)
		}
	}
}

// TestRustHarnessDeclaresTheModulePub: the std harness declares the generated
// module `pub`. It exercises only part of the generated API; declared private,
// everything else in it would be dead code to rustc and fail a -D warnings build.
func TestRustHarnessDeclaresTheModulePub(t *testing.T) {
	files, err := (&Backend{}).Generate(exampleSchema(t), map[string]any{"corelib": "rs", "emit": "project"})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.Path == "src/main.rs" {
			if !strings.Contains(string(f.Content), "\npub mod message;\n") {
				t.Error("harness does not declare `pub mod message;`")
			}
			return
		}
	}
	t.Fatal("no src/main.rs")
}

// TestRustFloatDefaultsCarryTheApproxConstantAllow: a float default near a std
// constant (the example's somefp64 is 3.141592653589793) trips
// clippy::approx_constant, which is deny by default -- a user's `cargo clippy`
// fails on it outright. The allow sits on exactly the items that spell the
// literal -- the two impl blocks (Default, and serialize + reset) and the decode
// module's _rearm (generator#755) -- and only on a struct that has one.
func TestRustFloatDefaultsCarryTheApproxConstantAllow(t *testing.T) {
	m := exampleModule(t, map[string]any{"corelib": "rs"})
	for _, head := range []string{"impl Default for Myfirstmessage {", "impl Myfirstmessage {"} {
		if !strings.Contains(m, approxConstantAllow+"\n"+head) {
			t.Errorf("%q is not preceded by the approx_constant allow", head)
		}
	}
	if strings.Contains(m, approxConstantAllow+"\nimpl Default for Myfirstmessage_Somemap {") {
		t.Error("a struct with no float default carries the approx_constant allow")
	}
	if !strings.Contains(m, approxConstantAllow+"\n    fn _rearm(m: &mut Myfirstmessage) {") {
		t.Error("_rearm, which spells the float default, is not preceded by the approx_constant allow")
	}
	if n := strings.Count(m, approxConstantAllow); n != 3 {
		t.Errorf("approx_constant allow emitted %d times, want 3 (Default, the impl and _rearm of the one struct with a float default)", n)
	}
}

// TestRustClippyAllowsSitOnTheirItem: the two clippy allows the generated code
// needs sit on the item that needs them -- every `impl Default`, and the flat
// visitor's impl -- and nowhere else.
func TestRustClippyAllowsSitOnTheirItem(t *testing.T) {
	m := exampleModule(t, map[string]any{"corelib": "rs"})
	if n, d := strings.Count(m, derivableImplsAllow+"\n"), strings.Count(m, "\nimpl Default for "); n != d || n == 0 {
		t.Errorf("derivable_impls allow on %d items, want one per impl Default (%d)", n, d)
	}
	if !strings.Contains(m, visitorClippyAllow+"\n#[allow(deprecated)]\nimpl<'a> sofab::Visitor for _V<'a> {") {
		t.Error("the flat visitor impl is not preceded by its clippy allow")
	}
	if strings.Count(m, visitorClippyAllow) != strings.Count(m, "impl<'a> sofab::Visitor for _V<'a> {") {
		t.Error("the visitor clippy allow sits somewhere other than a visitor impl")
	}
}

// TestRustGuardsDoNotReadAsMissingElse: a reject guard is followed on the same
// line by the arm's next statement. Ended by `}` alone, `} if` and `} {` read as
// an `else` left out (clippy::possible_missing_else, suspicious_else_formatting);
// the guard ends its statement with `;`.
func TestRustGuardsDoNotReadAsMissingElse(t *testing.T) {
	for _, cfg := range []map[string]any{{"corelib": "rs"}, {"corelib": "rs-no-std"}} {
		m := exampleModule(t, cfg)
		for _, bad := range []string{"return; } if ", "return; } { ", "return; } while "} {
			if strings.Contains(m, bad) {
				t.Errorf("%v: a guard is followed by %q with no statement end", cfg, bad)
			}
		}
	}
	// The encode-side bound guards, inline in an element loop or a union arm.
	for _, cfg := range []map[string]any{{"corelib": "rs"}, {"corelib": "rs-no-std", "allow_dynamic": true}} {
		m := moduleFromYAML(t, encodeBoundSrc, cfg)
		// Each guard is a line of its own: nothing follows its `}` on the line,
		// neither a statement (`} if` reads as a missing else) nor a `;` that the
		// opt-out cfg would leave behind as an empty statement.
		for _, bad := range []string{"Argument); } ", "Argument); };"} {
			if strings.Contains(m, bad) {
				t.Errorf("%v: an encode guard is followed by %q with no statement end", cfg, bad)
			}
		}
	}
}

// TestRustNestedNativeRowIsNotReborrowed: a row of a matrix is an element of the
// outer .iter(), so it is a reference already; it is passed as is, not &-ed
// again (clippy::needless_borrow). The top-level field is still borrowed.
func TestRustNestedNativeRowIsNotReborrowed(t *testing.T) {
	m := exampleModule(t, map[string]any{"corelib": "rs"})
	if !strings.Contains(m, "os.write_array_unsigned(_i0 as sofab::Id, _e0)?;") {
		t.Error("the matrix row is not passed as the reference it already is")
	}
	if strings.Contains(m, "as sofab::Id, &_e0);") {
		t.Error("a matrix row is borrowed again")
	}
	if !strings.Contains(m, "os.write_array_unsigned(15, &self.someuintarray)?;") {
		t.Error("a top-level native array is no longer borrowed")
	}
}

// TestRustHarnessWithoutMessagesLeavesNothingUnread: a schema of shared types
// alone has nothing for the harness to dispatch on. Its main.rs imports neither
// the module's names, Write nor black_box, marks the bench input unread, and has
// no wildcard-only match -- each would fail a `-D warnings` build or clippy.
func TestRustHarnessWithoutMessagesLeavesNothingUnread(t *testing.T) {
	src := "version: 1\n$defs:\n  struct:\n    Point:\n      x: { id: 0, type: i32 }\n      tag: { id: 1, type: string, maxlen: 8 }\n"
	for _, cfg := range []map[string]any{
		{"corelib": "rs", "emit": "project"},
		{"corelib": "rs-no-std", "emit": "project"},
		{"corelib": "rs-no-std", "allow_dynamic": true, "emit": "project"},
	} {
		var main, lib string
		files := filesFromYAML(t, src, cfg)
		for _, f := range files {
			switch f.Path {
			case "src/main.rs":
				main = string(f.Content)
			case "src/lib.rs":
				lib = string(f.Content)
			}
		}
		for _, bad := range []string{"use message::*;", "use sofabuffers_generated::*;", "Write", "black_box", "match name", " input: &[u8]"} {
			if strings.Contains(main, bad) {
				t.Errorf("%v: message-less harness still has %q:\n%s", cfg, bad, main)
			}
		}
		if !strings.Contains(main, "_input: &[u8]") {
			t.Errorf("%v: the unread bench input is not marked unused:\n%s", cfg, main)
		}
		if cfg["allow_dynamic"] == true && !strings.Contains(lib, "extern crate alloc;") {
			t.Errorf("%v: a shared struct with an alloc String needs extern crate alloc:\n%s", cfg, lib)
		}
	}
}

// An explicitly empty default (`default: []` on a native array) IS the empty
// value, so it takes the no-default path: the omit guard is the empty test. A slice compare against a bare `[]` literal has no element type
// to infer and does not compile once a second PartialEq impl is in scope.
func TestRustExplicitEmptyDefaultIsTheEmptyTest(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      a: { id: 0, type: array, maxcount: 2, items: { type: u8 }, default: [] }
`
	for _, cfg := range []map[string]any{{}, {"corelib": "rs-no-std"}} {
		m := moduleFromYAML(t, src, cfg)
		for _, want := range []string{"if !self.a.is_empty() {"} {
			if !strings.Contains(m, want) {
				t.Errorf("cfg %v: message.rs missing %q:\n%s", cfg, want, m)
			}
		}
		if strings.Contains(m, "[][..]") {
			t.Errorf("cfg %v: an empty default must not become a `[]` slice compare:\n%s", cfg, m)
		}
	}
}

// TestRustEncodeReportsEveryWrite: serialize and encode return a Result and no
// write status is discarded, so every status the corelib reports -- an
// over-bound value's Argument included (TestRustEncodeRefusesOverBound) --
// surfaces instead of a short, malformed message (§9.6). It covers each encode
// branch: heapless, bounded std, and the unbounded sink.
func TestRustEncodeReportsEveryWrite(t *testing.T) {
	for _, tc := range []struct {
		name    string
		bounded bool
		cfg     map[string]any
		encode  string
	}{
		{"std unbounded sink", false, map[string]any{"corelib": "rs"}, "pub fn encode(&self) -> Result<Vec<u8>, sofab::Error> {"},
		{"std bounded buffer", true, map[string]any{"corelib": "rs"}, "pub fn encode(&self) -> Result<Vec<u8>, sofab::Error> {"},
		{"std heapless", true, map[string]any{"corelib": "rs", "allow_dynamic": false}, "pub fn encode(&self) -> Result<Vec<u8>, sofab::Error> {"},
		{"no_std heapless", true, map[string]any{"corelib": "rs-no-std"}, "pub fn encode(&self) -> Result<heapless::Vec<u8,"},
		{"no_std dynamic", true, map[string]any{"corelib": "rs-no-std", "allow_dynamic": true}, "pub fn encode(&self) -> Result<heapless::Vec<u8,"},
	} {
		s := exampleSchema(t)
		if tc.bounded {
			s = exampleSchemaBounded(t)
		}
		files, err := (&Backend{}).Generate(s, tc.cfg)
		if err != nil {
			t.Fatalf("%s: generate: %v", tc.name, err)
		}
		for _, f := range files {
			if strings.HasSuffix(f.Path, ".rs") && strings.Contains(string(f.Content), "let _ = os.") {
				t.Errorf("%s: %s discards a write status (let _ = os.*)", tc.name, f.Path)
			}
			if f.Path != "src/message.rs" {
				continue
			}
			m := string(f.Content)
			for _, want := range []string{
				tc.encode,
				"-> Result<(), sofab::Error> {",
				"        Ok(())\n    }",
				"self.serialize(&mut os)?;",
			} {
				if !strings.Contains(m, want) {
					t.Errorf("%s: message.rs missing %q", tc.name, want)
				}
			}
			if strings.Contains(m, "self.serialize(&mut os);") {
				t.Errorf("%s: encode() ignores serialize's result", tc.name)
			}
		}
	}
}

// encodeBoundSrc carries every bound an encoder can see past: a string and a blob
// maxlen, a native array count, a string array's count and element maxlen, a
// nested struct's array, a matrix's outer and inner count, and a union's string
// option -- beside the same kinds unbounded, which must stay unguarded.
const encodeBoundSrc = `
version: 1
messages:
  m:
    payload:
      s: { id: 0, type: string, maxlen: 4 }
      b: { id: 1, type: blob, maxlen: 5 }
      au: { id: 2, type: array, maxcount: 3, items: { type: u32 } }
      as: { id: 3, type: array, maxcount: 6, items: { type: string, maxlen: 7 } }
      n:
        id: 4
        type: struct
        fields:
          arr: { id: 0, type: array, maxcount: 2, items: { type: u16 } }
      mat: { id: 5, type: array, maxcount: 8, items: { type: array, maxcount: 9, items: { type: u8 } } }
      ab: { id: 6, type: array, maxcount: 10, items: { type: blob, maxlen: 11 } }
      un:
        id: 7
        type: union
        default_id: 0
        oneof:
          us: { id: 0, type: string, maxlen: 12 }
          ub: { id: 1, type: blob, maxlen: 13 }
          ua: { id: 2, type: array, maxcount: 14, items: { type: i8 } }
`

const encodeUnboundSrc = `
version: 1
messages:
  m:
    payload:
      s: { id: 0, type: string }
      b: { id: 1, type: blob }
      a: { id: 2, type: array, items: { type: u32 } }
      as: { id: 3, type: array, items: { type: string } }
`

// TestRustEncodeRefusesOverBound (ARCHITECTURE §9.6): with String/Vec storage a
// value past its schema bound is refused with the corelib's Argument before it
// is written -- one guard per bound, at the field, the element or the union
// option. With heapless storage the type is the guarantee and nothing is
// emitted. Under corelib-rs-no-std every guard carries the cfg of the
// `disable_encode_bounds` opt-out, which the generated crate declares.
func TestRustEncodeRefusesOverBound(t *testing.T) {
	guards := []string{
		"if self.s.len() > 4 { return Err(sofab::Error::Argument); }",
		"if self.b.len() > 5 { return Err(sofab::Error::Argument); }",
		"if self.au.len() > 3 { return Err(sofab::Error::Argument); }",
		"if self.r#as.len() > 6 { return Err(sofab::Error::Argument); }",
		"if _e0.len() > 7 { return Err(sofab::Error::Argument); }",
		"if self.arr.len() > 2 { return Err(sofab::Error::Argument); }",
		"if self.mat.len() > 8 { return Err(sofab::Error::Argument); }",
		"if _e0.len() > 9 { return Err(sofab::Error::Argument); }",
		"if self.ab.len() > 10 { return Err(sofab::Error::Argument); }",
		"if _e0.len() > 11 { return Err(sofab::Error::Argument); }",
		"if v.len() > 12 { return Err(sofab::Error::Argument); }",
		"if v.len() > 13 { return Err(sofab::Error::Argument); }",
		"if v.len() > 14 { return Err(sofab::Error::Argument); }",
	}
	const optOut = `#[cfg(not(feature = "disable_encode_bounds"))] `
	for _, tc := range []struct {
		name    string
		cfg     map[string]any
		guarded bool
		cfgAttr bool
	}{
		{"rs", map[string]any{"corelib": "rs"}, true, false},
		{"rs static", map[string]any{"corelib": "rs", "allow_dynamic": false}, false, false},
		{"rs-no-std dynamic", map[string]any{"corelib": "rs-no-std", "allow_dynamic": true}, true, true},
		{"rs-no-std dynamic std", map[string]any{"corelib": "rs-no-std", "allow_dynamic": true, "no_std": false}, true, true},
		{"rs-no-std static", map[string]any{"corelib": "rs-no-std"}, false, false},
		{"rs-no-std static std", map[string]any{"corelib": "rs-no-std", "no_std": false}, false, false},
	} {
		cfg := map[string]any{"emit": "project"}
		for k, v := range tc.cfg {
			cfg[k] = v
		}
		var m, cargo string
		for _, f := range filesFromYAML(t, encodeBoundSrc, cfg) {
			switch f.Path {
			case "src/message.rs":
				m = string(f.Content)
			case "Cargo.toml":
				cargo = string(f.Content)
			}
		}
		if !tc.guarded {
			if strings.Contains(m, "sofab::Error::Argument") || strings.Contains(m, "disable_encode_bounds") {
				t.Errorf("%s: heapless storage guarantees the bound, yet a guard is emitted:\n%s", tc.name, m)
			}
			if strings.Contains(cargo, "disable_encode_bounds") {
				t.Errorf("%s: a crate without guards declares the opt-out:\n%s", tc.name, cargo)
			}
			continue
		}
		for _, g := range guards {
			want := g
			if tc.cfgAttr {
				want = optOut + g
			}
			if !strings.Contains(m, want) {
				t.Errorf("%s: missing guard %q", tc.name, want)
			}
		}
		if n := strings.Count(m, "return Err(sofab::Error::Argument)"); n != len(guards) {
			t.Errorf("%s: %d guards emitted, want exactly %d (one per bound)", tc.name, n, len(guards))
		}
		if got := strings.Count(m, optOut); tc.cfgAttr != (got == len(guards)) || (!tc.cfgAttr && got != 0) {
			t.Errorf("%s: %d guards carry the opt-out cfg", tc.name, got)
		}
		if tc.cfgAttr != strings.Contains(cargo, "\ndisable_encode_bounds = []\n") {
			t.Errorf("%s: Cargo.toml declares the opt-out feature: %v, want %v:\n%s",
				tc.name, !tc.cfgAttr, tc.cfgAttr, cargo)
		}
		// Each guard leads its write: the string field's guard precedes the write.
		if gi, wi := strings.Index(m, guards[0]), strings.Index(m, "os.write_str(0, &self.s)?;"); gi < 0 || wi < gi {
			t.Errorf("%s: the maxlen guard must precede the string write", tc.name)
		}
	}
	// An unbounded field has no bound to refuse at.
	for _, corelib := range []string{"rs"} {
		m := moduleFromYAML(t, encodeUnboundSrc, map[string]any{"corelib": corelib})
		if strings.Contains(m, "return Err(sofab::Error::Argument)") {
			t.Errorf("[%s] an unbounded field is guarded:\n%s", corelib, m)
		}
	}
}
