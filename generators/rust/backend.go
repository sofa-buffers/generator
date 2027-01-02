// Package rust is the Rust backend (PLAN §6.2, embedded/no_std-capable): structs
// with serialize() over OStream and a flat-visitor decode. The corelib's Visitor
// is flat (sequence_begin/end events, no child visitors), so decode is a
// (location, id) state machine with a location stack — every assignment targets
// self.m.<path> directly, which keeps the borrow checker happy.
//
// The `corelib` config key selects the Rust corelib: "rs-no-std" (default,
// corelib-rs-no-std — #![no_std], heap-free, wire types behind Cargo features;
// the generated decoder enables the full wire-type set so it can §7.3-skip any
// wire type regardless of the schema (generator#215), with a require!() guard
// asserting them) or "rs" (corelib-rs — std, high-throughput, every wire type
// always compiled in, so no features and no require! guard).
// Both expose the same sofab:: interface and produce identical wire bytes.
package rust

import (
	"fmt"

	"strings"

	"github.com/sofa-buffers/generator/internal/generator"
	"github.com/sofa-buffers/generator/internal/ir"
)

func init() { generator.Register(&Backend{}) }

// Backend implements generator.Backend for Rust.
type Backend struct{}

func (*Backend) Lang() string { return "rust" }

// Generate emits src/message.rs; project mode adds Cargo.toml + a serde-json
// harness.
func (*Backend) Generate(s *ir.Schema, cfg map[string]any) ([]generator.File, error) {
	corelib := cfgString(cfg, "corelib", "rs")
	// The no_std/heap-free profile is the point of corelib-rs-no-std, so it is on by
	// default there (opt out with no_std: false); it is never on for the std corelib.
	noStd := corelib == "rs-no-std" && cfgBoolDefault(cfg, "no_std", true)
	// Storage for schema-bounded fields, and the default differs by corelib for the
	// same reason it does in C++ (target_cpp.allow_dynamic): a firmware target has
	// no heap to spare, a server target would rather hold what a message carries
	// than its declared worst case.
	allowDynamic := cfgBoolDefault(cfg, "allow_dynamic", corelib != "rs-no-std")
	heapless, err := cfgEnum(cfg, "heapless", heapless09, heapless08, heapless09)
	if err != nil {
		return nil, err
	}
	g := &gen{
		schema:       s,
		banner:       cfgString(cfg, "tool_banner", "sofabgen"),
		license:      generator.LicenseID(cfg),
		corelib:      corelib,
		noStd:        noStd,
		allowDynamic: allowDynamic,
		staticStore:  !allowDynamic,
		heapless:     heapless,
		size:         generator.NewSizePolicy(cfg),
		reserveCap:   generator.ServerDynLimits.Resolve(cfg).ArrayCount,
	}
	// Receiver-side decode limits (generator#102) apply only to the std
	// corelib-rs: corelib-rs-no-std has no Error::LimitExceeded, and its heapless
	// storage is statically schema-bounded anyway, so the keys are inert there.
	if g.std() {
		g.limits = resolveLimits(s, cfg)
	}
	if corelib == "rs-no-std" {
		// corelib-rs-no-std has no receiver cap to stand in for a schema bound, so
		// every field must be bounded by the schema whether or not the crate is
		// #![no_std]: the heap-free profile sizes heapless storage from it, and the
		// std crate over the same corelib has nothing else to bound decode with.
		if err := g.checkBounded(s); err != nil {
			return nil, err
		}
	}
	files := []generator.File{{Path: "src/message.rs", Content: g.module(s)}}
	if cfgString(cfg, "emit", "sources") == "project" {
		files = append(files, g.projectFiles(s, cfg)...)
	}
	if g.sizeErr != nil {
		return nil, g.sizeErr
	}
	return files, nil
}

type gen struct {
	schema  *ir.Schema
	banner  string
	license string // SPDX id, "" to omit the header line
	// corelib selects the Rust corelib: "rs" (default, corelib-rs — std,
	// high-throughput, every wire type always compiled in, no feature flags and no
	// require! capability guard) or "rs-no-std" (corelib-rs-no-std — #![no_std],
	// heap-free, Cargo feature flags to shrink the binary).
	corelib string
	// noStd is the genuinely heap-free profile (corelib-rs-no-std + no_std): emit a
	// #![no_std] lib crate, heapless::String<N>/Vec<T,N> fixed-capacity fields sized
	// from the schema, a bounded decode stack, and serde gated behind a cargo
	// feature. When false the crate is ordinary std (String/Vec/serde), even against
	// the no-std corelib (a std consumer can still link it).
	noStd bool
	// allowDynamic selects DYNAMIC storage for schema-bounded fields. Default true
	// against corelib-rs, false against corelib-rs-no-std — the same corelib-keyed
	// default target_cpp.allow_dynamic carries.
	//
	// Under no_std it additionally keeps an alloc::String/alloc::Vec fallback for
	// genuinely unbounded fields instead of failing generation.
	allowDynamic bool
	// staticStore is the inverse, named for what it selects: a field WITH a schema
	// bound is lowered to fixed-capacity heapless storage sized from that bound.
	//
	// It is deliberately NOT the same axis as noStd, though the two coincide in the
	// firmware profile. noStd is about the ENVIRONMENT — #![no_std], alloc:: paths,
	// feature-gated serde, a heap-free decode stack. staticStore is about where a
	// MESSAGE FIELD's bytes live, and is available on std as well.
	//
	// It applies PER FIELD, wherever a bound exists: an unbounded field keeps its
	// dynamic container rather than being a generate-time error, so the switch can
	// be turned on against corelib-rs without touching a schema. (The firmware
	// profile is stricter for its own reason: checkBounded requires the bound.)
	staticStore bool
	// heapless is the heapless major the generated crate depends on: heapless08
	// (default) or heapless09. It changes the generated Cargo.toml only -- the
	// crate's own `heapless` dependency and the corelib feature carrying the
	// matching sofab::seq::SeqVec impl. The generated code spells heapless::Vec /
	// heapless::String the same way under both majors (0.9's extra length-type
	// parameter defaults to usize), so src/ is byte-identical between them.
	heapless string
	// limits are the receiver-side decode limits (generator#102); resolved only
	// for the std corelib-rs (empty — all inert — under corelib-rs-no-std).
	limits limitSet
	// reserveCap is the CEILING on a pre-sizing reserve_exact — the largest
	// element count generated code will hand the allocator on the strength of a
	// wire count header alone (see reserveCount). It is the resolved
	// max_dyn_array_count, the number this project already treats as its
	// amplification barrier, and it is resolved for EVERY profile rather than only
	// where limits is: limits is populated only when the schema has an unbounded
	// array (otherwise MAX_DYN_ARRAY_COUNT is never emitted) and is skipped
	// entirely on corelib-rs-no-std, while a schema-bounded array can be pre-sized
	// on any profile with a dynamic container. It bounds no verdict and rejects
	// nothing — capacity is a hint, and a Vec whose wire really delivers more than
	// the ceiling still grows to hold it (generator#505).
	reserveCap int64
	// size is the max_message_size policy; sizeErr carries a violation out of
	// the emit path, which has no error channel of its own.
	size    generator.SizePolicy
	sizeErr error
}

// messageSize resolves a message's worst-case encoded size via the shared walk
// (ir.MaxWireSize), falling back to the configured max_message_size ceiling when
// a field is unbounded. The emit path has no error channel, so a violation of an
// explicitly configured ceiling is recorded here and surfaced by Generate.
func (g *gen) messageSize(name string, fields []*ir.Field) generator.MessageSize {
	ms, err := g.size.Resolve(name, fields)
	if err != nil && g.sizeErr == nil {
		g.sizeErr = err
	}
	return ms
}

// limitSet is the receiver-side decode-limit configuration (generator#102),
// resolved against the schema. Every cap is always set — the target carries a
// finite default that the max_dyn_* key only overrides (§9.5, generator#385) —
// so an entry is active exactly when the schema actually has an unbounded field
// of that kind; otherwise the cap would be inert and no plumbing is emitted.
// Resolution is skipped entirely on corelib-rs-no-std, which rejects an
// unbounded field at schema validation and has nothing for a cap to govern. The
// guards are per-field on unbounded fields only (a schema-bounded field keeps
// its own generator#100 schema guard instead), so the configured value is
// emitted as-is, with no raise to the largest schema bound.
type limitSet struct {
	arrayCount, stringLen, blobLen int64
	arrayHas, stringHas, blobHas   bool
}

func (l limitSet) any() bool { return l.arrayHas || l.stringHas || l.blobHas }

// resolveLimits resolves the max_dyn_* caps over the target's finite defaults
// and against the schema's bounds (see limitSet).
func resolveLimits(s *ir.Schema, cfg map[string]any) limitSet {
	var all []*ir.Field
	for _, m := range s.Messages {
		all = append(all, m.Fields...)
	}
	b := ir.Bounds(all)
	d := generator.ServerDynLimits.Resolve(cfg)
	var l limitSet
	if b.HasDynArray {
		l.arrayCount, l.arrayHas = d.ArrayCount, true
	}
	if b.HasDynString {
		l.stringLen, l.stringHas = d.StringLen, true
	}
	if b.HasDynBlob {
		l.blobLen, l.blobHas = d.BlobLen, true
	}
	return l
}

// std reports whether the std corelib-rs is selected (vs corelib-rs-no-std).
func (g *gen) std() bool { return g.corelib != "rs-no-std" }

// reuse reports whether the backend emits the decode into a reused destination
// (generator#755): `reset()`, `try_decode(data, &mut out)` and the visitor that
// writes into the storage a destination already holds, through corelib-rs's
// `sofab::seq::reuse_*` collectors.
//
// corelib-rs only. corelib-rs-no-std is the footprint profile and does not take
// it (corelib-rs-no-std#133): the reuse collectors and live counts cost flash on
// every embedded target measured -- +348 B with heapless, +372-380 B with alloc,
// for a decoder with four wrapper arrays -- and heapless storage holds no heap
// to keep, so nothing offsets it. Flash wins over Ir there, so that profile's
// output is unchanged, its `try_decode(data) -> Result<Self, _>` included.
func (g *gen) reuse() bool { return g.std() }

// fixedFields reports whether a MESSAGE container may be fixed-capacity, so a
// push/extend can fail and its Result must be consumed rather than assumed away.
//
// True whenever static storage is selected, and under no_std regardless: there
// the containers are heapless or alloc, and the Result-consuming form is correct
// for both. It is correct for a plain Vec too (push returns unit, which `let _ =`
// accepts), which is what lets ONE emitted form serve a message that mixes
// fixed-capacity bounded fields with dynamic unbounded ones.
func (g *gen) fixedFields() bool { return g.noStd || g.staticStore }

// usesAlloc reports whether the crate needs `extern crate alloc`: true when the
// no_std profile was asked for alloc storage (allow_dynamic) and the schema has
// any variable-length field to put there.
func (g *gen) usesAlloc(s *ir.Schema) bool {
	if !g.noStd || !g.allowDynamic {
		return false
	}
	found := false
	var walk func(fields []*ir.Field)
	seen := map[string]bool{}
	walk = func(fields []*ir.Field) {
		for _, f := range fields {
			switch f.Kind {
			case ir.KindString, ir.KindBlob, ir.KindArray:
				// Every variable-length field lives in an alloc container in this
				// mode, bounded or not — the bound became a decode-path check
				// rather than the container's capacity.
				found = true
			case ir.KindStruct, ir.KindUnion:
				if !seen[f.Ref.Key] {
					seen[f.Ref.Key] = true
					walk(f.Ref.Target.Fields)
				}
			}
		}
	}
	for _, m := range s.Messages {
		walk(m.Fields)
	}
	// Every named struct/union is emitted, reachable from a message or not, so
	// its containers need alloc too -- a schema of shared types alone (no
	// message) is still a crate that has to build.
	for _, key := range s.NamedOrder {
		if nt := s.Named[key]; nt.Category == ir.CatStruct || nt.Category == ir.CatUnion {
			walk(nt.Fields)
		}
	}
	return found
}

type rfile struct{ b strings.Builder }

func (f *rfile) line(format string, args ...any) {
	fmt.Fprintf(&f.b, format, args...)
	f.b.WriteByte('\n')
}
func (f *rfile) blank()        { f.b.WriteByte('\n') }
func (f *rfile) bytes() []byte { return []byte(f.b.String()) }

func (g *gen) module(s *ir.Schema) []byte {
	f := &rfile{}
	f.line("// Code generated by %s; DO NOT EDIT.", g.banner)
	if g.license != "" {
		f.line("// SPDX-License-Identifier: %s", g.license)
	}
	f.blank()
	// Nothing is imported: the corelib, serde and the standard crates are
	// spelled as paths (sofab::OStream, serde::Serialize, core::fmt), so no
	// schema type can shadow one of them (ARCHITECTURE §8, "Naming").
	g.moduleBody(f, s)
	return f.bytes()
}

// moduleBody renders everything in src/message.rs below the header.
func (g *gen) moduleBody(f *rfile, s *ir.Schema) {
	// capability guard for the whole crate. corelib-rs-no-std gates wire types
	// behind Cargo features and exposes require!() to assert them; corelib-rs
	// (std) always compiles every wire type in and has no such macro.
	if !g.std() {
		caps := g.capabilities(s)
		if len(caps) > 0 {
			f.line("sofab::require!(%s);", strings.Join(caps, ", "))
			f.blank()
		}
	}
	// Receiver-side decode limits (generator#102), baked from the sofabgen config.
	if g.limits.any() {
		f.line("// Receiver-side decode limits, from the sofabgen config")
		f.line("// (max_dyn_array_count / max_dyn_string_len / max_dyn_blob_len). They govern")
		f.line("// only schema-unbounded fields (array without maxcount, string/blob without")
		f.line("// maxlen); schema-bounded fields stay governed by their own bound. Exceeding")
		f.line("// a cap fails try_decode with DecodeError::Sofab(LimitExceeded), never a clamp.")
		if g.limits.arrayHas {
			f.line("const MAX_DYN_ARRAY_COUNT: usize = %d;", g.limits.arrayCount)
		}
		if g.limits.stringHas {
			f.line("const MAX_DYN_STRING_LEN: usize = %d;", g.limits.stringLen)
		}
		if g.limits.blobHas {
			f.line("const MAX_DYN_BLOB_LEN: usize = %d;", g.limits.blobLen)
		}
		f.blank()
	}

	// The decode verdict type. Only a message has a fallible decode entry point,
	// so a schema of pure named types needs none.
	if len(s.Messages) > 0 {
		g.emitDecodeError(f)
	}

	for _, key := range s.NamedOrder {
		nt := s.Named[key]
		switch nt.Category {
		case ir.CatEnum:
			g.emitEnum(f, nt)
		case ir.CatBitfield:
			g.emitBitfieldConsts(f, nt)
		}
	}
	for _, key := range s.NamedOrder {
		nt := s.Named[key]
		switch nt.Category {
		case ir.CatStruct:
			g.emitStruct(f, namedIdent(nt), nt.Fields, nil, "")
		case ir.CatUnion:
			g.emitUnion(f, namedIdent(nt), nt)
		}
	}
	for _, m := range s.Messages {
		g.emitStruct(f, msgIdent(m), m.Fields, m, m.Summary)
	}
}

// emitDecodeError emits the crate's decode verdict type.
//
// `sofab::Error` cannot carry the whole verdict on its own. CORELIB_PLAN §5.2.1
// makes INCOMPLETE a decode OUTCOME and not an error, so corelib-rs deliberately
// has no variant for it (`src/error.rs`: "INCOMPLETE is not here, by design");
// `IStream::feed` reports it as `Ok(Status::Incomplete)` because only the
// caller's framing knows whether more bytes can still come (generator#461).
//
// `try_decode` and `Decoder::finish` ARE that framing: the first is handed the
// whole buffer, the second is called when the caller says the input is over. For
// them a trailing INCOMPLETE is truncation, and §7 forbids hiding it behind a
// half-filled value. That is the same ruling the Zig backend reached with
// `DecodeError = sofab.Error || error{IncompleteMessage}` and the Kotlin backend
// with a non-corelib exception type: a distinct name, so the §7 outcomes never
// collapse into InvalidMsg. This is its Rust spelling — an enum union of
// `sofab::Error` and the one outcome it does not model.
func (g *gen) emitDecodeError(f *rfile) {
	// Plain code spans, not intra-doc links: `try_decode` is an inherent method on
	// every message type and `finish` lives in a private per-message module, so a
	// link would be unresolvable and `cargo doc` would warn on every crate.
	f.line("/// Why a whole-buffer decode was refused: the error half of a message's")
	f.line("/// `try_decode` and of `Decoder::finish`.")
	f.line("///")
	f.line("/// `sofab::Error` has no INCOMPLETE variant on purpose: running out of")
	f.line("/// bytes mid-field is an outcome rather than a failure, so `IStream::feed`")
	f.line("/// hands it back as `Ok(Status::Incomplete)` -- only the caller's framing")
	f.line("/// can say whether more bytes are still coming. The two entry points above")
	f.line("/// ARE that framing, so for them a trailing INCOMPLETE is truncation. It")
	f.line("/// stays distinct from `InvalidMsg`: a truncated message is unfinished,")
	f.line("/// not malformed, and more bytes would complete it.")
	f.line("#[derive(Debug, Clone, Copy, PartialEq, Eq)]")
	f.line("pub enum DecodeError {")
	f.line("    /// The bytes ended inside a field, or with a sequence still open, and")
	f.line("    /// there are no more: `Status::Incomplete` where that is final.")
	f.line("    Incomplete,")
	f.line("    /// Whatever the decode itself refused, in the corelib's own vocabulary:")
	f.line("    /// malformed bytes, a receiver-side cap (S6.2.1/S6.3), an overflowed")
	f.line("    /// fixed-capacity field.")
	f.line("    Sofab(sofab::Error),")
	f.line("}")
	f.blank()
	// The From impl is what keeps `?` working through the corelib's own errors:
	// the generated bodies propagate feed's terminal verdicts with a bare `?`, and
	// a caller can write `try_decode(b)?` in a function over DecodeError.
	f.line("impl From<sofab::Error> for DecodeError {")
	f.line("    fn from(e: sofab::Error) -> Self { DecodeError::Sofab(e) }")
	f.line("}")
	f.blank()
	// Debug is derived and is what the conformance harness prints; Display is what
	// makes the type usable in a caller's own error chain. core::fmt so the no_std
	// profile gets it too -- and {:?} for the wrapped value rather than a Display
	// bound, which corelib-rs-no-std's Error does not implement.
	f.line("impl core::fmt::Display for DecodeError {")
	f.line("    fn fmt(&self, f: &mut core::fmt::Formatter<'_>) -> core::fmt::Result {")
	f.line("        match self {")
	f.line("            DecodeError::Incomplete => f.write_str(\"incomplete message\"),")
	f.line("            DecodeError::Sofab(e) => write!(f, \"{:?}\", e),")
	f.line("        }")
	f.line("    }")
	f.line("}")
	f.blank()
	if !g.noStd {
		f.line("impl std::error::Error for DecodeError {}")
		f.blank()
	}
}

// leafModAllow sits on the module an enum or bitfield becomes. The module is
// named with the type identifier -- modules and types share Rust's type
// namespace, so the identifier channel keeps it apart from every other type --
// which is not snake_case.
const leafModAllow = "#[allow(non_snake_case)] // named like the schema type it stands for"

func (g *gen) emitEnum(f *rfile, nt *ir.NamedType) {
	f.line(leafModAllow)
	f.line("pub mod %s {", namedIdent(nt))
	for _, c := range nt.Consts {
		f.emitDoc("    ", c.Description)
		f.line("    pub const %s: %s = %d;", strings.ToUpper(c.Name), enumBacking(nt), c.Value)
	}
	f.line("}")
	f.blank()
}

func (g *gen) emitBitfieldConsts(f *rfile, nt *ir.NamedType) {
	f.line(leafModAllow)
	f.line("pub mod %s {", namedIdent(nt))
	for _, fl := range nt.Flags {
		f.emitDoc("    ", flagDoc(fl))
		f.line("    pub const %s: %s = 1 << %d;", strings.ToUpper(fl.Name), bitfieldBacking(nt), fl.Pos)
	}
	f.line("}")
	f.blank()
}

// flagDoc builds a bitfield flag's rustdoc text from its Description and, when
// the flag has a schema default, an appended `(default: true/false)` note.
func flagDoc(fl *ir.BitfieldFlag) string {
	doc := fl.Description
	if fl.HasDefault {
		note := "(default: false)"
		if fl.Default {
			note = "(default: true)"
		}
		if doc != "" {
			doc += " " + note
		} else {
			doc = note
		}
	}
	return doc
}

// emitDoc writes a rustdoc `///` comment (one line per line of text) at the
// given indent. Empty text emits nothing, so it never leaves a dangling `///`.
func (f *rfile) emitDoc(indent, text string) {
	if text == "" {
		return
	}
	for _, ln := range strings.Split(text, "\n") {
		if ln == "" {
			f.line("%s///", indent) // no trailing space on a blank doc line
			continue
		}
		f.line("%s/// %s", indent, ln)
	}
}

// fieldDoc builds a field's rustdoc text from its Description and Unit. A
// deprecated field gets a trailing `**Deprecated.**` note (on its own line);
// the `#[deprecated]` attribute emitted alongside is what rustdoc renders as
// the deprecation banner, but the prose note keeps the reason legible in source.
// storage reports how this backend lowered fld, for the schema-bound doc note
// (generator#308). It is per FIELD, not per crate: under static storage a
// bounded field is heapless while an unbounded one stays String/Vec.
func (g *gen) storage(fld *ir.Field) generator.FieldStorage {
	if !g.staticStore && !g.noStd {
		return generator.StorageDynamic
	}
	switch fld.Kind {
	case ir.KindString, ir.KindBlob:
		if fld.HasMaxlen && !(g.noStd && g.allowDynamic) {
			return generator.StorageFixed
		}
	case ir.KindArray:
		if fld.HasCount && !(g.noStd && g.allowDynamic) {
			return generator.StorageFixed
		}
	}
	return generator.StorageDynamic
}

func fieldDoc(fld *ir.Field, note string) string {
	var doc string
	switch {
	case fld.Description != "" && fld.Unit != "":
		doc = fld.Description + " (unit: " + fld.Unit + ")"
	case fld.Description != "":
		doc = fld.Description
	case fld.Unit != "":
		doc = "(unit: " + fld.Unit + ")"
	}
	// The schema bound belongs with the description, ahead of the deprecation
	// paragraph: it says what the field IS, not what its future is.
	doc = generator.AppendDoc(doc, note)
	if fld.Deprecated {
		if doc != "" {
			doc += "\n\n**Deprecated.**"
		} else {
			doc = "**Deprecated.**"
		}
	}
	return doc
}

// fieldsHaveDeprecated reports whether any of the given fields is deprecated, so
// the generated impl blocks that read the field can carry #[allow(deprecated)].
func fieldsHaveDeprecated(fields []*ir.Field) bool {
	for _, fld := range fields {
		if fld.Deprecated {
			return true
		}
	}
	return false
}

// approxConstantAllow sits on the impl blocks that spell a float default
// (Default, and serialize's omit test). clippy::approx_constant is deny by
// default and fires on a literal near a std constant, such as a schema default
// of 3.141592653589793; the literal is the schema's value, written as declared.
const approxConstantAllow = "#[allow(clippy::approx_constant)] // float defaults are the schema's values, written as declared"

// derivableImplsAllow sits on every generated `impl Default`. Default is spelled
// out even where each field sits at its type default, so one shape serves a
// struct with declared defaults and one without; clippy::derivable_impls would
// have the second derive it instead.
const derivableImplsAllow = "#[allow(clippy::derivable_impls)] // one Default shape whether or not the schema declares defaults"

// fieldsHaveFloatDefault reports whether any of the fields spells a declared
// floating-point default: an fp32/fp64 scalar, or a native fp array.
func (g *gen) fieldsHaveFloatDefault(fields []*ir.Field) bool {
	for _, fld := range fields {
		switch {
		case (fld.Kind == ir.KindFP32 || fld.Kind == ir.KindFP64) && fld.Default != nil:
			return true
		case fld.Kind == ir.KindArray && (fld.Elem == ir.KindFP32 || fld.Elem == ir.KindFP64):
			if _, ok := g.rustNativeArrayParts(fld); ok {
				return true
			}
		}
	}
	return false
}

// emitStruct emits a struct type; msg is the message it is, nil for a $defs or
// inline struct.
func (g *gen) emitStruct(f *rfile, name string, fields []*ir.Field, msg *ir.Message, summary string) {
	isMessage := msg != nil
	// rustdoc summary attaches to the struct that immediately follows.
	f.emitDoc("", summary)
	// Encoding is sparse-canonical (MESSAGE_SPEC S2): a field equal to its default
	// is omitted, so decode must reconstruct schema defaults. A manual Default impl
	// carries them (native scalar arrays and blobs materialize their default too),
	// so derive(Default) type-zeros are never correct here.
	// Under no_std, serde is optional: derive it (and #[serde(default)]) only behind
	// the `serde` cargo feature so the firmware build carries no serde. The std
	// profile always derives it.
	if g.noStd {
		f.line("#[derive(Debug, Clone, PartialEq)]")
		f.line("#[cfg_attr(feature = \"serde\", derive(serde::Serialize, serde::Deserialize))]")
		f.line("#[cfg_attr(feature = \"serde\", serde(default))]")
	} else {
		f.line("#[derive(Debug, Clone, PartialEq, serde::Serialize, serde::Deserialize)]")
		f.line("#[serde(default)]")
	}
	// On the struct, not the field: a field-level allow does not reach the
	// lint rustc raises for that field (measured: Self_ still failed -D warnings).
	for _, fld := range fields {
		if a := nonSnakeAllow(rustIdent(fld.Name)); a != "" {
			f.line("%s", a)
			break
		}
	}
	if a := typeNameAllow(name); a != "" {
		f.line("%s", a)
	}
	f.line("pub struct %s {", name)
	for _, fld := range fields {
		// rustdoc attaches to the item that follows, so the doc must precede
		// any #[serde(rename = ...)] attribute and the field itself.
		f.emitDoc("    ", fieldDoc(fld, generator.BoundNote(fld, g.storage(fld))))
		if fld.Deprecated {
			f.line("    #[deprecated]")
		}
		if rustNeedsRename(fld.Name) {
			if g.noStd {
				f.line("    #[cfg_attr(feature = \"serde\", serde(rename = %q))]", fld.Name)
			} else {
				f.line("    #[serde(rename = %q)]", fld.Name)
			}
		}
		f.line("    pub %s: %s,", rustIdent(fld.Name), g.rustType(fld))
	}
	f.line("}")
	f.blank()
	// The generated Default, serialize, and decode read deprecated fields directly,
	// which would trip the deprecated lint; suppress it over the impl blocks that
	// touch them so the generated crate stays warning-clean.
	deprecated := fieldsHaveDeprecated(fields)
	floatDefault := g.fieldsHaveFloatDefault(fields)
	f.line(derivableImplsAllow)
	if deprecated {
		f.line("#[allow(deprecated)]")
	}
	if floatDefault {
		f.line(approxConstantAllow)
	}
	f.line("impl Default for %s {", name)
	f.line("    fn default() -> Self {")
	f.line("        Self {")
	for _, fld := range fields {
		f.line("            %s: %s,", rustIdent(fld.Name), g.rustFieldDefault(fld))
	}
	f.line("        }")
	f.line("    }")
	f.line("}")
	f.blank()

	if deprecated {
		f.line("#[allow(deprecated)]")
	}
	if floatDefault {
		f.line(approxConstantAllow)
	}
	f.line("impl %s {", name)
	ms := g.messageSize(name, fields)
	if isMessage {
		if !ms.Bounded {
			f.line("    /// Configured ceiling (max_message_size): an unbounded field means this")
			f.line("    /// size is imposed, not derived from the schema.")
			f.line("    pub const MAX_SIZE_LIMIT: usize = %d;", ms.Size)
			f.line("    pub const MAX_SIZE: usize = Self::MAX_SIZE_LIMIT;")
		} else {
			f.line("    /// Worst-case encoded size of this message, derived from the schema.")
			f.line("    pub const MAX_SIZE: usize = %d;", ms.Size)
		}
	}
	// serialize is generic over the stream's flush sink, so a caller can write
	// into a buffer (NoFlush) or straight into a transport that drains the
	// buffer as it fills -- the corelib supports both, and pinning the signature
	// to NoFlush made the streaming half unreachable from generated code.
	if !g.staticStore {
		f.line("    /// Write every field into `os`. A value past its schema bound -- a string or")
		f.line("    /// blob over its `maxlen` in UTF-8 bytes, an array over its `maxcount` -- is")
		f.line("    /// refused with `sofab::Error::Argument` before any of it is written; a flush")
		f.line("    /// sink may already hold the fields written ahead of it.")
		if !g.std() {
			f.line("    /// The `%s` feature compiles that check out.", encodeBoundsFeature)
		}
	}
	// A type with no fields writes nothing, so the stream is unused -- `_os`,
	// the idiomatic spelling, rather than a warning in the user's build
	// (generator#738: `payload: {}` is a legal schema, MESSAGE_SPEC §2 making the
	// all-default message the empty byte string).
	osName := "os"
	if len(fields) == 0 {
		osName = "_os"
	}
	f.line("    pub fn serialize<_F: sofab::Flush>(&self, %s: &mut sofab::OStream<'_, _F>) -> Result<(), sofab::Error> {", osName)
	for _, fld := range fields {
		g.emitSerialize(f, fld)
	}
	f.line("        Ok(())")
	f.line("    }")
	if g.reuse() {
		g.emitReset(f, fields)
	}

	if isMessage {
		if !g.staticStore {
			f.line("    /// Encode the message. A value past its schema bound is refused with")
			f.line("    /// `sofab::Error::Argument` (see `serialize`), and no bytes are returned.")
		}
		if g.noStd {
			// Heap-free encode into a fixed-capacity heapless::Vec sized by MAX_SIZE.
			size := g.messageSize(name, fields).Size
			f.line("    pub fn encode(&self) -> Result<heapless::Vec<u8, %d>, sofab::Error> {", size)
			f.line("        let mut buf: heapless::Vec<u8, %d> = heapless::Vec::new();", size)
			f.line("        let _ = buf.resize_default(%d);", size)
			f.line("        let used = { let mut os = sofab::OStream::new(&mut buf); self.serialize(&mut os)?; os.bytes_used() };")
			f.line("        buf.truncate(used);")
			f.line("        Ok(buf)")
			f.line("    }")
		} else if ms.Bounded {
			// MAX_SIZE is derived from the schema, so one exactly-sized buffer
			// holds every message that respects its declared bounds. A value the
			// caller filled past its own bound does not fit: the write reports
			// BufferFull and encode() returns it, never a short, malformed message
			// (ARCHITECTURE §9.6).
			f.line("    pub fn encode(&self) -> Result<Vec<u8>, sofab::Error> {")
			f.line("        let mut buf = vec![0u8; Self::MAX_SIZE];")
			f.line("        let used = { let mut os = sofab::OStream::new(&mut buf); self.serialize(&mut os)?; os.bytes_used() };")
			f.line("        buf.truncate(used);")
			f.line("        Ok(buf)")
			f.line("    }")
		} else {
			// A field with no schema bound has no worst case, so MAX_SIZE here is
			// the configured ceiling -- a policy number, not a size this message
			// cannot exceed. Sizing the buffer from it would silently truncate a
			// larger message. This profile has a heap, so the buffer grows with
			// the message instead and the ceiling never applies to a value the
			// caller legitimately built; the sink is an infallible Vec push, so
			// the only failures left are the ones the writes themselves report.
			f.line("    pub fn encode(&self) -> Result<Vec<u8>, sofab::Error> {")
			f.line("        let mut out: Vec<u8> = Vec::new();")
			f.line("        {")
			f.line("            let mut scratch = [0u8; 512];")
			// with_flush reports the MIN_OUTPUT_BUFFER precondition as a status in
			// both Rust corelibs, so it is propagated rather than unwrapped and
			// this stays panic-free. It cannot fire here: the scratch is a fixed
			// 512 bytes, far above any MIN_OUTPUT_BUFFER (<= 20 by §5.1), and the
			// offset is 0.
			f.line("            let mut os = sofab::OStream::with_flush(&mut scratch, 0, |_d: &[u8]| out.extend_from_slice(_d))?;")
			f.line("            self.serialize(&mut os)?;")
			f.line("            os.flush()?;")
			f.line("        }")
			f.line("        Ok(out)")
			f.line("    }")
		}
		f.line("    pub fn decode(data: &[u8]) -> Self {")
		f.line("        %s::decode(data)", privateIdent(msg, "Decode"))
		f.line("    }")
		if g.reuse() {
			// The decode into a caller-owned destination (generator#755): the one
			// spelling CORELIB_PLAN §6.1.1 blesses, taking the destination the way
			// C++'s try_decode does. A receive loop hands the same `out` back every
			// time, and the strings, blobs, arrays and array elements it already
			// holds are written into rather than allocated again.
			f.line("    /// Decode a whole buffer into `out`, surfacing the accept/reject verdict --")
			f.line("    /// a truncated tail included, which is `DecodeError::Incomplete`.")
			f.line("    ///")
			f.line("    /// `out` is reset first, so it reads as a fresh decode of `data` and never")
			f.line("    /// as a field of the message it held before. The storage it holds is")
			f.line("    /// written into, not dropped: a string, a blob and an array keep their")
			f.line("    /// buffers, and so do the elements of an array of strings, blobs, rows,")
			f.line("    /// structs or unions up to the length the new message gives it, the")
			f.line("    /// strings and blobs of a struct element included. Elements past that")
			f.line("    /// length are dropped. What is not kept: the elements of an array inside")
			f.line("    /// an array element or a row (it is emptied and grows again), and the")
			f.line("    /// storage of a union option other than the one the union falls back to.")
			f.line("    ///")
			f.line("    /// On `Err`, `out` holds the fields decoded before the refusal, and none")
			f.line("    /// of the message it held before.")
			f.line("    pub fn try_decode(data: &[u8], out: &mut Self) -> Result<(), DecodeError> {")
			f.line("        %s::try_decode(data, out)", privateIdent(msg, "Decode"))
			f.line("    }")
		} else {
			f.line("    /// Decode a whole buffer, surfacing the accept/reject verdict --")
			f.line("    /// a truncated tail included, which is `DecodeError::Incomplete` and")
			f.line("    /// not a half-filled value.")
			f.line("    pub fn try_decode(data: &[u8]) -> Result<Self, DecodeError> {")
			f.line("        %s::try_decode(data)", privateIdent(msg, "Decode"))
			f.line("    }")
		}
		f.line("    /// An incremental decoder for this message: hold it and feed chunks as")
		f.line("    /// they arrive, instead of buffering the whole message first.")
		f.line("    pub fn decoder() -> %s {", roleIdent(msg, "Decoder"))
		f.line("        %s::new()", roleIdent(msg, "Decoder"))
		f.line("    }")
	}
	f.line("}")
	f.blank()

	if isMessage {
		g.emitVisitor(f, msg, name, fields)
	}
}

func (g *gen) emitSerialize(f *rfile, fld *ir.Field) {
	acc := "self." + rustIdent(fld.Name)
	var write string
	switch fld.Kind {
	case ir.KindU8, ir.KindU16, ir.KindU32, ir.KindU64, ir.KindBitfield:
		write = fmt.Sprintf("os.write_unsigned(%d, %s as sofab::Unsigned)?;", fld.ID, acc)
	case ir.KindI8, ir.KindI16, ir.KindI32, ir.KindI64, ir.KindEnum:
		write = fmt.Sprintf("os.write_signed(%d, %s as sofab::Signed)?;", fld.ID, acc)
	case ir.KindBool:
		write = fmt.Sprintf("os.write_boolean(%d, %s)?;", fld.ID, acc)
	case ir.KindFP32:
		write = fmt.Sprintf("os.write_fp32(%d, %s)?;", fld.ID, acc)
	case ir.KindFP64:
		write = fmt.Sprintf("os.write_fp64(%d, %s)?;", fld.ID, acc)
	case ir.KindString:
		g.emitMaxlenGuard(f, fld, acc)
		write = fmt.Sprintf("os.write_str(%d, &%s)?;", fld.ID, acc)
	case ir.KindBlob:
		g.emitMaxlenGuard(f, fld, acc)
		// blob is a leaf: omit when equal to its default. Compare as slices so the
		// same form works for std Vec and no_std heapless/alloc Vec alike.
		if raw, ok := g.blobBytes(fld); ok {
			f.line("        if %s[..] != %s[..] { os.write_blob(%d, &%s)?; }", acc, byteSliceLit(raw), fld.ID, acc)
		} else {
			f.line("        if !%s.is_empty() { os.write_blob(%d, &%s)?; }", acc, fld.ID, acc)
		}
		return
	case ir.KindStruct, ir.KindUnion:
		// MESSAGE_SPEC S2: the != default test is per field and a sequence is no
		// exception, so the frame is opened LAZILY -- the corelib writes the header
		// only once a child field appears. The nested serialize omits each child
		// that equals its default, so "no child was written" IS "the object equals
		// its declared default", evaluated per field and recursively. An all-default
		// nested object is therefore dropped, not emitted as an empty wrapper.
		f.line("        os.write_sequence_begin_lazy(%d)?; %s.serialize(os)?; os.write_sequence_end()?;", fld.ID, acc)
		return
	case ir.KindArray:
		g.emitSerializeArray(f, fld, acc)
		return
	}
	// Scalar/string/enum/bitfield leaf: always omit when equal to the default;
	// sparse encoding is canonical (MESSAGE_SPEC S2) and the decoder reconstructs
	// the omitted field from its default.
	f.line("        if %s { %s }", g.rustLeafNe(acc, fld), write)
}

// encodeBoundsFeature is the Cargo feature of a corelib-rs-no-std crate that
// compiles every encode-side bound guard out (the footprint opt-out, spelled
// SOFAB_DISABLE_ENCODE_BOUNDS on the C family). Off by default: the guards are on.
const encodeBoundsFeature = "disable_encode_bounds"

// boundGuard is the encode-side guard for one schema bound (ARCHITECTURE §9.6):
// a value the caller filled past its declared maxlen (UTF-8 bytes) or count is
// refused with the corelib's argument error before any of it is written, never
// emitted as a message the decoder would reject. It is emitted only where the
// storage is a growable container: a heapless String<N>/Vec<T, N> cannot hold
// more than its bound, so the type already guarantees it. Under corelib-rs-no-std
// the guard carries the cfg that the opt-out feature removes.
func (g *gen) boundGuard(val string, bound int64) string {
	guard := fmt.Sprintf("if %s.len() > %d { return Err(sofab::Error::Argument); }", val, bound)
	if !g.std() {
		return fmt.Sprintf("#[cfg(not(feature = %q))] %s", encodeBoundsFeature, guard)
	}
	return guard
}

// hasEncodeBoundsFeature reports whether the crate declares encodeBoundsFeature:
// a corelib-rs-no-std crate whose bounded fields live in growable containers.
func (g *gen) hasEncodeBoundsFeature() bool { return !g.std() && !g.staticStore }

// emitMaxlenGuard emits the maxlen guard of a string or blob field, if it has one.
func (g *gen) emitMaxlenGuard(f *rfile, fld *ir.Field, acc string) {
	if fld.HasMaxlen && !g.staticStore {
		f.line("        %s", g.boundGuard(acc, fld.Maxlen))
	}
}

func (g *gen) emitSerializeArray(f *rfile, fld *ir.Field, acc string) {
	// A native scalar array is a leaf field: omit it when equal to its default
	// (materialized in Default), else when empty. A composite/dynamic-element
	// array is a wrapper sequence: opened lazily, closed with the dropping end at
	// field level, so an empty one is omitted (MESSAGE_SPEC §2).
	//
	// A declared `maxcount: N` takes no part in either test. `maxcount` is a CAPACITY,
	// never a length (§3): it never reaches the wire, so the value is compared
	// against the declared default exactly as written -- neither side padded to N
	// -- and against the empty container when no default is declared. A count:N
	// array is therefore default only when it is EMPTY; an all-zero N-element
	// value is a length-N array, which differs from the empty one and stays on the
	// wire.
	if isNativeArrayElem(fld.Elem) {
		f.line("        if %s {", g.nativeArrayNe(fld, acc))
		g.serializeArray(f, "            ", fmt.Sprintf("%d", fld.ID), acc, fld.Elem, fld.ElemRef, fld.ElemItems, fld.Count, fld.HasCount, fld.ElemMaxHas, fld.ElemMax, 0, "")
		f.line("        }")
		return
	}
	// The field-level wrapper frame is dropped when no element is written, and
	// absence then reconstructs the field's default. That is correct because a
	// wrapper array's declared `default` is not materialized today (the generated
	// Default is the empty collection), so absent and explicitly-empty denote the
	// same value. If that gap is ever closed, this call needs a guard --
	// `if value != default { ... write_sequence_end_keep() }` -- so that a value
	// differing from a non-empty default still reaches the wire as the empty
	// wrapper, the only encoding of "explicitly empty" (MESSAGE_SPEC §2, §3).
	g.serializeArray(f, "        ", fmt.Sprintf("%d", fld.ID), acc, fld.Elem, fld.ElemRef, fld.ElemItems, fld.Count, fld.HasCount, fld.ElemMaxHas, fld.ElemMax, 0, "")
}

// nativeArrayNe is the `!= default` write guard for a native scalar array field
// (MESSAGE_SPEC §2): the value compared against its declared default exactly as
// written, or -- with no declared default -- against the empty container.
func (g *gen) nativeArrayNe(fld *ir.Field, acc string) string {
	if parts, ok := g.rustNativeArrayParts(fld); ok {
		// Slice compare, so one form works for a std Vec and a no_std
		// heapless/alloc Vec alike. The literal is the default exactly as declared
		// -- the same one the field is constructed with -- or a field sitting on
		// its default would never compare equal and §2 would never omit it.
		//
		// A float array is compared by BIT PATTERN through the corelib helper
		// (CORELIB_PLAN §4.6): an IEEE slice compare reads [-0.0, 1.5] as the
		// default [0.0, 1.5] and drops the sign.
		if fld.Elem == ir.KindFP32 || fld.Elem == ir.KindFP64 {
			return fmt.Sprintf("!%s(&%s[..], &[%s][..])", g.floatBitsEqual(fld.Elem), acc, parts)
		}
		return fmt.Sprintf("%s[..] != [%s][..]", acc, parts)
	}
	return fmt.Sprintf("!%s.is_empty()", acc)
}

// floatBitsEqual is the corelib's bit-pattern slice compare for a float element
// kind: one generic function in corelib-rs, one per width in corelib-rs-no-std.
func (g *gen) floatBitsEqual(k ir.Kind) string {
	switch {
	case g.std():
		return "sofab::float_bits::bits_equal"
	case k == ir.KindFP32:
		return "sofab::floats::bits_equal_f32"
	}
	return "sofab::floats::bits_equal_f64"
}

// lastElemExpr is the "this element is the array's last" test, at loop position
// iv over the value val.
//
// It is the whole of the positional half of MESSAGE_SPEC §2's element rule. A
// wrapper array carries no length field: its decoded length is *highest present
// id + 1* (§5.1), so the element at the highest index is the only one whose
// PRESENCE carries the length, and nothing that carries the length may be elided.
// Everything before it may be: an interior element equal to the element default
// is indistinguishable from an absent one, because the decoder restores an absent
// id from that same default. Hence: interior sparse, last always written.
//
// A declared `maxcount: N` changes nothing here. N is a capacity, not a length (§3),
// so it can never restore an elided tail -- the same test applies with or without
// one. The `+ 1 ==` form keeps the comparison off an underflowing `len() - 1`.
func lastElemExpr(iv, val string) string {
	return fmt.Sprintf("%s + 1 == %s.len()", iv, val)
}

// emitSeqEnd closes the wrapper sequence opened at ind, choosing between the two
// closers the corelib offers. Every sequence is opened LAZILY (the corelib holds
// the header back until a child is written), so the closer alone decides whether
// a contentless one survives: write_sequence_end drops it, write_sequence_end_keep
// forces the empty frame out.
//
// keepIf is the condition under which an empty frame must survive:
//   - "" -- never. A sequence-typed FIELD (a struct/union field, an array
//     wrapper): an all-default one is omitted and absence reconstructs it (§2).
//   - a lastElemExpr -- a sequence-form array ELEMENT, kept only at the array's
//     last index. In the interior it is dropped and leaves an id GAP, which is
//     what makes an all-default element sparse like any other default value.
//     Note this is decided from the position in the VALUE, at run time; the
//     schema cannot answer it.
//   - keepAlways -- always. A wrapper-array union option other than default_id
//     is written even when empty (MESSAGE_SPEC §4.2): an omitted option would
//     read back as default_id.
func emitSeqEnd(f *rfile, ind, keepIf string) {
	switch keepIf {
	case "":
		f.line("%sos.write_sequence_end()?;", ind)
		return
	case keepAlways:
		f.line("%sos.write_sequence_end_keep()?;", ind)
		return
	}
	f.line("%sif %s { os.write_sequence_end_keep()?; } else { os.write_sequence_end()?; }", ind, keepIf)
}

// serializeArray writes the array val as field idExpr. Numeric/enum/bitfield
// elements use the native array wire type (numeric/enum by signedness, bitfield
// -> unsigned); boolean lowers to a 0/1 unsigned array; string/blob/struct/union/
// array elements lower to a wrapper sequence whose child ids are the 0-based
// index (per MESSAGE_SPEC). Recurses for nested arrays, depth-suffixing loop vars
// to avoid collisions.
//
// Every element the value holds is written -- no trailing run is elided, of
// either element kind, because the wire count IS the array's length (§3) and the
// highest wrapper id IS its last index (§5.1). What the interior may drop is a
// value that is indistinguishable from absence, and only that.
//
// count/hasCount describe the container's declared capacity, which the no_std
// boolean lowering needs to name its heapless temporary; keepIf is the closer
// this call's own wrapper takes (see emitSeqEnd), ignored by the native element
// kinds, which open no sequence.
func (g *gen) serializeArray(f *rfile, ind, idExpr, val string, elem ir.Kind, ref *ir.TypeRef, items *ir.ArrayElem, count int64, hasCount bool, elemMaxHas bool, elemMax int64, depth int, keepIf string) {
	iv := fmt.Sprintf("_i%d", depth)
	ev := fmt.Sprintf("_e%d", depth)
	tv := fmt.Sprintf("_t%d", depth)
	// At depth 0 val is a field (self.x) and is borrowed; below it, val is an
	// element of an outer .iter() and is a reference already -- borrowing it
	// again is a needless_borrow.
	borrowed := "&" + val
	if depth > 0 {
		borrowed = val
	}
	// The count guard (ARCHITECTURE §9.6): an array the caller filled past its
	// declared capacity is refused before any of it is written.
	if hasCount && !g.staticStore {
		f.line("%s%s", ind, g.boundGuard(val, count))
	}
	// leafLoop writes a string/blob element loop. An element's maxlen guard leads
	// the element's write, on a line of its own: inline, `} if` reads as a missing
	// `else`, and a `};` would leave a stray `;` once the opt-out cfg removes it.
	leafLoop := func(write string) {
		body := fmt.Sprintf("if !%s.is_empty() || %s { %s }", ev, lastElemExpr(iv, val), write)
		if !elemMaxHas || g.staticStore {
			f.line("%sfor (%s, %s) in %s.iter().enumerate() { %s }", ind, iv, ev, val, body)
			return
		}
		f.line("%sfor (%s, %s) in %s.iter().enumerate() {", ind, iv, ev, val)
		f.line("%s    %s", ind, g.boundGuard(ev, elemMax))
		f.line("%s    %s", ind, body)
		f.line("%s}", ind)
	}
	switch elem {
	case ir.KindU8, ir.KindU16, ir.KindU32, ir.KindU64, ir.KindBitfield:
		// bitfield backing is an unsigned int (UnsignedElem), so it writes directly.
		f.line("%sos.write_array_unsigned(%s, %s)?;", ind, idExpr, borrowed)
	case ir.KindI8, ir.KindI16, ir.KindI32, ir.KindI64, ir.KindEnum:
		// enum backing is a signed int (SignedElem), so it writes directly.
		f.line("%sos.write_array_signed(%s, %s)?;", ind, idExpr, borrowed)
	case ir.KindBool:
		// bool is not an array element type; lower to a 0/1 unsigned array. The
		// temporary matches the field's own container, so a heap-free profile stays
		// heap-free: a heapless::Vec of the declared capacity under static storage,
		// otherwise the environment's dynamic container.
		typ := g.rustSeq("u8", hasCount, count)
		f.line("%s{ let %s: %s = %s.iter().map(|_v| *_v as u8).collect(); os.write_array_unsigned(%s, &%s)?; }", ind, tv, typ, val, idExpr, tv)
	case ir.KindFP32:
		f.line("%sos.write_array_fp32(%s, %s)?;", ind, idExpr, borrowed)
	case ir.KindFP64:
		f.line("%sos.write_array_fp64(%s, %s)?;", ind, idExpr, borrowed)
	case ir.KindString:
		// A string element is a leaf: in the array's INTERIOR it is omitted when it
		// equals the element default (empty), leaving an id gap the decoder restores
		// from that same default -- the ordinary sparse-field rule of MESSAGE_SPEC
		// §2, applied to an element. At the LAST index it is written whatever its
		// value: see lastElemExpr.
		f.line("%sos.write_sequence_begin_lazy(%s)?;", ind, idExpr)
		leafLoop(fmt.Sprintf("os.write_str(%s as sofab::Id, %s)?;", iv, ev))
		emitSeqEnd(f, ind, keepIf)
	case ir.KindBlob:
		// A blob element is a leaf, exactly like the string element above.
		f.line("%sos.write_sequence_begin_lazy(%s)?;", ind, idExpr)
		leafLoop(fmt.Sprintf("os.write_blob(%s as sofab::Id, %s)?;", iv, ev))
		emitSeqEnd(f, ind, keepIf)
	case ir.KindStruct, ir.KindUnion:
		// A sequence-form element obeys the SAME rule as the leaf elements above --
		// one rule for both kinds -- and the lazily-held frame is where it is
		// applied. The nested serialize writes no child exactly when the element
		// equals its declared default, so the CLOSER alone decides: the dropping one
		// in the interior, where an all-default element vanishes into an id gap; the
		// keeping one at the last index, where it survives as an empty frame because
		// that presence is what fixes the array's length.
		f.line("%sos.write_sequence_begin_lazy(%s)?;", ind, idExpr)
		f.line("%sfor (%s, %s) in %s.iter().enumerate() {", ind, iv, ev, val)
		f.line("%s    os.write_sequence_begin_lazy(%s as sofab::Id)?; %s.serialize(os)?;", ind, iv, ev)
		emitSeqEnd(f, ind+"    ", lastElemExpr(iv, val))
		f.line("%s}", ind)
		emitSeqEnd(f, ind, keepIf)
	case ir.KindArray:
		f.line("%sos.write_sequence_begin_lazy(%s)?;", ind, idExpr)
		f.line("%sfor (%s, %s) in %s.iter().enumerate() {", ind, iv, ev, val)
		if isNativeArrayElem(items.Elem) {
			// A native row is a single count-prefixed value with no frame of its own,
			// so the rule lands on the WRITE rather than on a closer: an interior row
			// equal to the element default (the empty row) is not written at all, and
			// the last row always is.
			f.line("%s    if !%s.is_empty() || %s {", ind, ev, lastElemExpr(iv, val))
			g.serializeArray(f, ind+"        ", fmt.Sprintf("%s as sofab::Id", iv), ev, items.Elem, items.ElemRef, items.ElemItems, items.Count, items.HasCount, items.ElemMaxHas, items.ElemMax, depth+1, "")
			f.line("%s    }", ind)
		} else {
			// A wrapper row has its own frame, so it takes the closer instead -- the
			// same interior/last choice, expressed the same way as for a struct
			// element above.
			g.serializeArray(f, ind+"    ", fmt.Sprintf("%s as sofab::Id", iv), ev, items.Elem, items.ElemRef, items.ElemItems, items.Count, items.HasCount, items.ElemMaxHas, items.ElemMax, depth+1, lastElemExpr(iv, val))
		}
		f.line("%s}", ind)
		emitSeqEnd(f, ind, keepIf)
	}
}
