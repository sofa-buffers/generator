package rust

import (
	"strings"

	"github.com/sofa-buffers/generator/internal/generator"
	"github.com/sofa-buffers/generator/internal/ir"
)

// emitBench emits the Callgrind workload entry points (tests/bench, ARCHITECTURE
// §15). Each run_<workload> performs EXACTLY ONE op and is #[inline(never)] +
// #[no_mangle], so
//
//	valgrind --tool=callgrind --collect-atstart=no --toggle-collect=run_<workload>
//
// collects that single op and nothing else — process start, JSON parsing and the
// decode input's pre-encode all happen in bench_main, before collection is toggled
// on. Same shape as corelib-rs-no-std/benches/bench.rs.
//
// black_box keeps the op from being elided or const-folded. inline(never) is on the
// wrapper only, so encode/try_decode and the corelib still inline into it — that
// inlining is the cost being measured.
func (g *gen) emitBench(f *rfile, s *ir.Schema) {
	for _, m := range s.Messages {
		mt := "message::" + msgIdent(m)
		low := strings.ToLower(m.Name)
		// Returns the byte count, not the buffer: encode()'s type differs by profile
		// (Vec<u8> with corelib rs, heapless::Vec<u8, MAX_SIZE> with rs-no-std), and
		// usize is the same in both. black_box(&out) keeps the buffer live so the
		// encode cannot be reduced to just its length. bench_main re-encodes outside
		// the collected region for the sink/hex.
		f.line("#[inline(never)]")
		f.line("#[no_mangle]")
		f.line("pub fn run_encode_%s(obj: &%s) -> usize {", low, mt)
		f.line("    let out = black_box(obj).encode().expect(\"encode\");")
		f.line("    black_box(&out);")
		f.line("    out.len()")
		f.line("}")
		f.blank()
		f.line("#[inline(never)]")
		f.line("#[no_mangle]")
		if g.reuse() {
			// The decode into a destination the caller hands back on every call
			// (generator#755) -- the receive loop the signature exists for.
			// bench_main fills `out` with one decode of the same wire before the
			// collected one, so the measured op is the steady state: the storage
			// the destination holds is written into, not allocated again.
			f.line("pub fn run_decode_%s(wire: &[u8], out: &mut %s) {", low, mt)
			f.line("    %s::try_decode(black_box(wire), black_box(out)).expect(\"decode\");", mt)
			f.line("}")
		} else {
			f.line("pub fn run_decode_%s(wire: &[u8]) -> %s {", low, mt)
			f.line("    black_box(%s::try_decode(black_box(wire)).expect(\"decode\"))", mt)
			f.line("}")
		}
		f.blank()
	}

	f.line("// bench_main runs one op of <workload>. Everything here is setup and")
	f.line("// observation; only the run_* call is collected.")
	// A schema without a message has no workload to decode, so the input goes
	// unread; the underscore says so instead of leaving an unused variable.
	input := "input"
	if len(s.Messages) == 0 {
		input = "_input"
	}
	f.line("fn bench_main(w: &str, %s: &[u8]) -> i32 {", input)
	for _, m := range s.Messages {
		mt := "message::" + msgIdent(m)
		low := strings.ToLower(m.Name)
		f.line("    if w == \"encode_%s\" || w == \"decode_%s\" {", low, low)
		f.line("        let obj: %s = serde_json::from_slice(input).expect(\"json\");", mt)
		f.line("        let wire = obj.encode().expect(\"encode\"); // setup: the decode input (not collected)")
		f.line("        let mut sink: u64 = 0;")
		f.line("        if w == \"encode_%s\" {", low)
		f.line("            sink = sink.wrapping_add(run_encode_%s(&obj) as u64);", low)
		f.line("        } else {")
		if g.reuse() {
			f.line("            let mut out = %s::default();", mt)
			f.line("            %s::try_decode(&wire, &mut out).expect(\"decode\"); // setup: the destination holds one decode (not collected)", mt)
			f.line("            run_decode_%s(&wire, &mut out);", low)
		} else {
			f.line("            let out = run_decode_%s(&wire);", low)
		}
		f.line("            sink = sink.wrapping_add(serde_json::to_vec(&out).map(|v| v.len() as u64).unwrap_or(0));")
		f.line("        }")
		f.line("        eprintln!(\"sink={} BYTES={}\", sink, wire.len());")
		f.line("        let hex: String = wire.iter().map(|b| format!(\"{:02x}\", b)).collect();")
		f.line("        eprintln!(\"wire_hex={}\", hex);")
		f.line("        return 0;")
		f.line("    }")
	}
	f.line("    eprintln!(\"unknown workload: {}\", w);")
	f.line("    2")
	f.line("}")
	f.blank()
}

// projectFiles scaffolds a buildable Cargo binary with a serde-json encode/decode
// harness over the selected Rust corelib: corelib-rs-no-std with only the wire
// types the schema needs (default), or the always-on std corelib-rs.
func (g *gen) projectFiles(s *ir.Schema, cfg map[string]any) []generator.File {
	files := []generator.File{
		{Path: "Cargo.toml", Content: []byte(g.cargoToml(s))},
		{Path: "src/main.rs", Content: g.harness(s)},
		{Path: "README.md", Content: []byte(rustReadme)},
	}
	if g.noStd {
		// The no_std profile ships a lib crate root that carries the crate-level
		// #![no_std] (a bin cannot be no_std on a hosted target — it needs a panic
		// handler); the harness is a separate std bin over that lib.
		files = append(files, generator.File{Path: "src/lib.rs", Content: g.libRoot(s)})
	}
	return files
}

// libRoot is the crate root for the no_std profile: it applies #![no_std] (unless
// the `std` feature, which the harness needs, is on) and re-exports the message
// module. `extern crate alloc` is pulled only when allow_dynamic put an alloc
// container in the generated types.
func (g *gen) libRoot(s *ir.Schema) []byte {
	f := &rfile{}
	f.line("// Code generated by %s; DO NOT EDIT.", g.banner)
	if g.license != "" {
		f.line("// SPDX-License-Identifier: %s", g.license)
	}
	f.line("#![cfg_attr(not(feature = \"std\"), no_std)]")
	if g.usesAlloc(s) {
		f.line("extern crate alloc;")
	}
	f.line("mod message;")
	f.line("pub use message::*;")
	return f.bytes()
}

const rustReadme = "# Generated SofaBuffers Rust crate\n\n" +
	"`@generated by sofabgen`. Encode/decode harness over a Rust corelib -\n" +
	"`corelib-rs-no-std` (default) or `corelib-rs` (`corelib: rs`).\n\n" +
	"```sh\n# set the sofab path in Cargo.toml, then:\n" +
	"echo '{...}' | cargo run -- encode <Message>\n" +
	"cargo run -- decode <Message> < bytes.bin\n```\n"

func (g *gen) cargoToml(s *ir.Schema) string {
	// corelib-rs (std) has no wire-type Cargo features — every wire type is always
	// compiled in and the value type is always 64-bit. Its crate is published as the
	// package "sofa-buffers-corelib" (importable as `sofab`).
	dep := `sofab = { package = "sofa-buffers-corelib", path = "${SOFAB_RS_CORELIB}" }`
	if g.staticStore {
		// The corelib-rs container feature adds no wire code: it implements
		// sofab::seq::SeqVec for heapless::Vec, the destination every
		// schema-bounded wrapper array has under static storage -- for the
		// heapless major this crate depends on.
		dep = `sofab = { package = "sofa-buffers-corelib", path = "${SOFAB_RS_CORELIB}", features = ["` + g.heaplessFeature() + `"] }`
	}
	if !g.std() {
		// corelib-rs-no-std gates every wire type behind a Cargo feature. Provision
		// the full wire-type set (not just the wire types the schema declares): the
		// generated decoder must be able to §7.3-skip any wire type an unknown id may
		// carry — array, fp64, 64-bit value — and corelib-rs-no-std gates skip, not
		// just field storage, behind these features, so a schema-derived subset would
		// make the decoder reject a well-formed skippable field (generator#215 /
		// Crucible F-0027). require!() in the module asserts the same set.
		feats := ""
		caps := g.capabilities(s)
		// The container half of sofab::seq (generator#587): the SeqVec impl for the
		// wrapper-array destination this crate declares -- heapless::Vec under
		// static storage, alloc::vec::Vec under allow_dynamic. Neither adds wire
		// code; an impl the crate never calls is not monomorphised.
		switch {
		case g.staticStore:
			caps = append(caps, g.heaplessFeature())
		case g.usesAlloc(s):
			caps = append(caps, "alloc")
		}
		if len(caps) > 0 {
			quoted := make([]string, len(caps))
			for i, c := range caps {
				quoted[i] = `"` + c + `"`
			}
			feats = ", features = [" + strings.Join(quoted, ", ") + "]"
		}
		dep = `sofab = { package = "sofa-buffers-corelib-no-std", path = "${SOFAB_RS_CORELIB}", default-features = false` + feats + ` }`
	}
	if g.noStd {
		// Heap-free profile: a lib crate (the firmware artifact, buildable as
		// #![no_std] via `--no-default-features`) plus a std harness bin gated on the
		// `std` feature. serde is optional, pulled by `std` for the JSON harness.
		//
		// serde is declared without default features, so its impls for
		// alloc::string::String / alloc::vec::Vec sit behind serde's own `alloc`
		// feature. A crate whose types use those containers (allow_dynamic, see
		// usesAlloc) enables it with its `serde` feature; otherwise
		// `--no-default-features --features serde` would not build. A heap-free
		// crate leaves it off and keeps serde alloc-free.
		serdeAlloc := ""
		if g.usesAlloc(s) {
			serdeAlloc = `"serde/alloc", `
		}
		return `# @generated by sofabgen
[package]
name = "sofabuffers-generated"
version = "0.0.0"
edition = "2021"
` + g.rustVersionLine() + `
[lib]
name = "sofabuffers_generated"
path = "src/lib.rs"

[[bin]]
name = "harness"
path = "src/main.rs"
required-features = ["std"]

[dependencies]
` + dep + `
heapless = { version = "` + g.heaplessVersion() + `", default-features = false }
serde = { version = "1", default-features = false, features = ["derive"], optional = true }
serde_json = { version = "1", optional = true }

[features]
default = ["std"]
# std pulls serde + serde_json so the JSON harness builds; a bare-metal consumer
# uses --no-default-features for a genuinely #![no_std], heap-free lib.
std = ["serde", "dep:serde_json"]
serde = ["dep:serde", ` + serdeAlloc + `"heapless/serde"]
` + g.encodeBoundsFeatureDecl()
	}
	// heapless is pulled in ONLY when static storage is actually selected, so a
	// default std crate keeps depending on the corelib and serde alone -- adding a
	// third-party container crate to every generated project would be a cost paid
	// by projects that never asked for inline storage.
	heap := ""
	if g.staticStore {
		heap = "\nheapless = { version = \"" + g.heaplessVersion() + "\", features = [\"serde\"] }"
	}
	return `# @generated by sofabgen
[package]
name = "sofabuffers-generated"
version = "0.0.0"
edition = "2021"
` + g.rustVersionLine() + `
[dependencies]
` + dep + heap + `
serde = { version = "1", features = ["derive"] }
serde_json = "1"

[[bin]]
name = "harness"
path = "src/main.rs"
` + g.encodeBoundsFeatureSection()
}

// The heapless majors the `heapless` option selects between.
const (
	heapless08 = "0.8"
	heapless09 = "0.9"
)

// heaplessVersion is the minimum the generated manifest declares. 0.9.4 is the
// first release without the 2026 RustSec soundness advisories; no 0.8 release
// has the fixes, so 0.8 stays only as an explicit choice for older compilers.
func (g *gen) heaplessVersion() string {
	if g.heapless == heapless09 {
		return "0.9.4"
	}
	return g.heapless
}

// heapless09MSRV is the oldest rustc heapless 0.9 builds with.
const heapless09MSRV = "1.88"

// rustVersionLine declares the crate's minimum rustc when the heapless major it
// depends on raises it past the corelibs' own: a crate holding heapless 0.9
// containers needs rustc 1.88, and saying so lets cargo name the cause instead
// of failing inside heapless. A heapless 0.8 crate, or one with no heapless
// dependency, keeps the corelib's MSRV and declares nothing.
func (g *gen) rustVersionLine() string {
	if g.heapless != heapless09 || (!g.noStd && !g.staticStore) {
		return ""
	}
	return "rust-version = \"" + heapless09MSRV + "\"\n"
}

// heaplessFeature is the corelib feature that implements sofab::seq::SeqVec for
// the heapless major this crate depends on. Both corelibs name them alike:
// `heapless` for 0.8, `heapless09` for 0.9 (a renamed dependency there, so the
// generated crate's own dependency keeps the plain name and the generated code
// keeps spelling heapless::Vec).
func (g *gen) heaplessFeature() string {
	if g.heapless == heapless09 {
		return "heapless09"
	}
	return "heapless"
}

// encodeBoundsFeatureDecl declares the footprint opt-out that compiles the
// encode-side bound guards out (encodeBoundsFeature), in a crate that has them.
func (g *gen) encodeBoundsFeatureDecl() string {
	if !g.hasEncodeBoundsFeature() {
		return ""
	}
	return "# Off by default: encode refuses a value past its schema bound. On, the\n" +
		"# guards are compiled out (smaller .text) and such a value is the caller's to avoid.\n" +
		encodeBoundsFeature + " = []\n"
}

// encodeBoundsFeatureSection is encodeBoundsFeatureDecl for a crate that has no
// [features] table of its own (corelib-rs-no-std with no_std: false).
func (g *gen) encodeBoundsFeatureSection() string {
	if d := g.encodeBoundsFeatureDecl(); d != "" {
		return "\n[features]\n" + d
	}
	return ""
}

func (g *gen) harness(s *ir.Schema) []byte {
	f := &rfile{}
	hasMsg := len(s.Messages) > 0
	f.line("// Code generated by %s; DO NOT EDIT.", g.banner)
	if g.noStd {
		// The message module is the crate's lib (src/lib.rs); this std harness bin
		// (built only with the `std` feature) consumes it as a dependency.
		if hasMsg {
			f.line("use sofabuffers_generated as message;")
		}
	} else {
		// pub: the module is the generated API, which the harness exercises only
		// in part. Declared private, every item the harness does not touch would
		// be dead code to rustc; declared pub, it is checked like a library's
		// public surface, and only genuinely unreachable code still warns.
		f.line("pub mod message;")
	}
	// The generated types are reached as message::<Type>, never glob-imported:
	// a message is free to be named like anything the harness itself uses
	// (Read, Write, black_box, Vec), and a path cannot be shadowed.
	//
	// Only a message gives the harness something to encode (Write) and a
	// run_* body to keep opaque (black_box); a message-less schema imports
	// neither, so no import goes unused.
	if hasMsg {
		f.line("use std::io::{Read, Write};")
		f.line("use std::hint::black_box;")
	} else {
		f.line("use std::io::Read;")
	}
	f.blank()
	if hasMsg {
		emitInfSpelling(f)
	}
	g.emitBench(f, s)
	f.line("fn main() {")
	f.line("    let args: Vec<String> = std::env::args().collect();")
	f.line("    let mode = args.get(1).map(|s| s.as_str()).unwrap_or(\"\");")
	if hasMsg {
		f.line("    let name = args.get(2).map(|s| s.as_str()).unwrap_or(%q);", defaultMessage(s))
	}
	f.line("    let mut input = Vec::new();")
	f.line("    std::io::stdin().read_to_end(&mut input).unwrap();")
	f.line("    // `bench <workload>` takes a workload, not a message name.")
	f.line("    if mode == \"bench\" {")
	f.line("        std::process::exit(bench_main(args.get(2).map(|s| s.as_str()).unwrap_or(\"\"), &input));")
	f.line("    }")
	if !hasMsg {
		// Nothing to dispatch on: a match whose only arm is the wildcard is a
		// clippy::match_single_binding, so the fallback stands alone.
		f.line("    eprintln!(\"unknown message\");")
		f.line("    std::process::exit(2);")
		f.line("}")
		return f.bytes()
	}
	f.line("    match name {")
	for _, m := range s.Messages {
		mt := "message::" + msgIdent(m)
		f.line("        %q => {", m.Name)
		f.line("            if mode == \"encode\" {")
		f.line("                let obj: %s = from_json(&input);", mt)
		// An Err from encode() (a value filled past its declared bound is
		// BufferFull) leaves stdout empty and exits non-zero, so a refusal cannot
		// be mistaken for a message.
		f.line("                match obj.encode() {")
		f.line("                    Ok(b) => std::io::stdout().write_all(&b).unwrap(),")
		f.line("                    Err(e) => { eprintln!(\"encode error: {:?}\", e); std::process::exit(1); }")
		f.line("                }")
		// The encode twin of streamdecode: the same message through a sink, drained
		// into a Vec the harness owns. Window 0 is the generated one-shot `encode()`;
		// any other window is a scratch of that size (raised to the corelib's floor)
		// driven through `serialize`, so a drain lands on every kind of boundary.
		// tests/conformance/lib/check_stream_encode.py sweeps it.
		f.line("            } else if mode == \"streamencode\" {")
		f.line("                let obj: %s = from_json(&input);", mt)
		f.line("                let win: usize = args.get(3).and_then(|s| s.parse().ok()).unwrap_or(0);")
		f.line("                if win == 0 {")
		f.line("                    match obj.encode() {")
		f.line("                        Ok(b) => std::io::stdout().write_all(&b).unwrap(),")
		f.line("                        Err(e) => { eprintln!(\"encode error: {:?}\", e); std::process::exit(1); }")
		f.line("                    }")
		f.line("                } else {")
		f.line("                    let mut out: Vec<u8> = Vec::new();")
		f.line("                    let mut buf = vec![0u8; win.max(sofab::MIN_OUTPUT_BUFFER)];")
		f.line("                    {")
		f.line("                        let mut os = match sofab::OStream::with_flush(&mut buf, 0, |d: &[u8]| out.extend_from_slice(d)) {")
		f.line("                            Ok(os) => os,")
		f.line("                            Err(_) => { eprintln!(\"window refused\"); std::process::exit(1); }")
		f.line("                        };")
		f.line("                        if let Err(e) = obj.serialize(&mut os) {")
		f.line("                            eprintln!(\"encode error: {:?}\", e);")
		f.line("                            std::process::exit(1);")
		f.line("                        }")
		// flush() is a Result in corelib-rs and a count in corelib-rs-no-std; the
		// sink is an infallible Vec push, so there is nothing to report either way.
		f.line("                        let _ = os.flush();")
		f.line("                    }")
		f.line("                    std::io::stdout().write_all(&out).unwrap();")
		f.line("                }")
		// Wire -> object -> wire, no JSON in between: JSON has no one rendering for a
		// NaN. tests/conformance/lib/check_nan.py drives it.
		f.line("            } else if mode == \"recode\" {")
		if g.reuse() {
			f.line("                let mut obj = %s::default();", mt)
			f.line("                let res = %s::try_decode(&input, &mut obj);", mt)
			f.line("                if let Err(e) = res { eprintln!(\"decode error: {:?}\", e); std::process::exit(1); }")
		} else {
			f.line("                let obj = match %s::try_decode(&input) {", mt)
			f.line("                    Ok(o) => o,")
			f.line("                    Err(e) => { eprintln!(\"decode error: {:?}\", e); std::process::exit(1); }")
			f.line("                };")
		}
		f.line("                match obj.encode() {")
		f.line("                    Ok(b) => std::io::stdout().write_all(&b).unwrap(),")
		f.line("                    Err(e) => { eprintln!(\"encode error: {:?}\", e); std::process::exit(1); }")
		f.line("                }")
		f.line("            } else if mode == \"decode\" {")
		// try_decode, not the best-effort decode: the harness must surface the
		// accept/reject verdict (a malformed input exits non-zero) so the
		// conformance run can assert rejects, e.g. over-count arrays (#100).
		if g.reuse() {
			f.line("                let mut obj = %s::default();", mt)
			f.line("                if let Err(e) = %s::try_decode(&input, &mut obj) {", mt)
			f.line("                    eprintln!(\"decode error: {:?}\", e);")
			f.line("                    std::process::exit(1);")
			f.line("                }")
		} else {
			f.line("                let obj = match %s::try_decode(&input) {", mt)
			f.line("                    Ok(o) => o,")
			f.line("                    Err(e) => { eprintln!(\"decode error: {:?}\", e); std::process::exit(1); }")
			f.line("                };")
		}
		f.line("                println!(\"{}\", serde_json::to_string(&obj).unwrap());")
		if g.reuse() {
			// The decode into a reused destination (generator#755), for
			// tests/conformance/lib/check_reused_destination.py: the hex in the
			// argument is decoded into a destination first, then stdin into that
			// SAME destination; printed are the verdict, the destination as JSON
			// and its re-encode as hex ("-" if the encode refused).
			f.line("            } else if mode == \"reusedecode\" {")
			f.line("                let held = args.get(3).map(|s| s.as_str()).unwrap_or(\"\");")
			f.line("                let held: Vec<u8> = (0..held.len() / 2).map(|i| u8::from_str_radix(&held[2 * i..2 * i + 2], 16).expect(\"hex\")).collect();")
			f.line("                let mut obj = %s::decode(&held);", mt)
			f.line("                let verdict = match %s::try_decode(&input, &mut obj) {", mt)
			f.line("                    Ok(()) => \"COMPLETE\".to_string(),")
			f.line("                    Err(message::DecodeError::Incomplete) => \"INCOMPLETE\".to_string(),")
			f.line("                    Err(message::DecodeError::Sofab(e)) => format!(\"{:?}\", e),")
			f.line("                };")
			f.line("                let hex: String = match obj.encode() {")
			f.line("                    Ok(b) => b.iter().map(|b| format!(\"{:02x}\", b)).collect(),")
			f.line("                    Err(_) => \"-\".to_string(),")
			f.line("                };")
			f.line("                println!(\"{}\", verdict);")
			f.line("                println!(\"{}\", serde_json::to_string(&obj).unwrap());")
			f.line("                println!(\"{}\", hex);")
		}
		// The same bytes through the incremental decoder (§5.6), fed ONE BYTE per
		// feed by default. A whole-buffer feed would exercise the Decoder's signature without
		// ever making it suspend and resume, which is the half that can actually be
		// wrong; drip-feeding turns every byte offset -- inside a skipped payload
		// included -- into a boundary the parse state has to survive. The JSON
		// printed here is compared against `decode`'s by the conformance runner.
		f.line("            } else if mode == \"streamdecode\" {")
		f.line("                let mut dec = %s::decoder();", mt)
		// Incomplete mid-stream is the normal verdict for a chunk that ended
		// mid-field -- it says the BYTES ended there, not that the message is bad.
		// Only finish() decides whether the message as a whole is acceptable, so
		// BOTH statuses are ignored here and every Err is fatal: since
		// corelib-rs#101 the two normal outcomes share the Ok arm and the error
		// channel carries nothing but refusals (generator#461).
		// The chunk size is an argument (default 1; 0 = the whole message in one
		// feed), swept by tests/conformance/lib/check_chunk_invariance.py.
		f.line("                let csz: usize = args.get(3).and_then(|s| s.parse().ok()).unwrap_or(1);")
		f.line("                let step = if csz > 0 { csz } else { input.len().max(1) };")
		f.line("                for chunk in input.chunks(step) {")
		// A refusal is terminal (CORELIB_PLAN §5.2, §6.3): the decoder is asked for
		// the message anyway and the answer is printed as `[finish=X]`, `none` if it
		// handed one back, for tests/conformance/lib/check_terminal_refusal.py.
		f.line("                    match dec.feed(chunk) {")
		f.line("                        Ok(_) => {}")
		f.line("                        Err(e) => {")
		f.line("                            let again = match dec.finish() {")
		f.line("                                Ok(_) => \"none\".to_string(),")
		f.line("                                Err(a) => format!(\"{:?}\", a),")
		f.line("                            };")
		f.line("                            eprintln!(\"decode error: {:?} [finish={}]\", e, again);")
		f.line("                            std::process::exit(1);")
		f.line("                        }")
		f.line("                    }")
		f.line("                }")
		f.line("                let obj = match dec.finish() {")
		f.line("                    Ok(o) => o,")
		f.line("                    Err(e) => { eprintln!(\"decode error: {:?}\", e); std::process::exit(1); }")
		f.line("                };")
		f.line("                println!(\"{}\", serde_json::to_string(&obj).unwrap());")
		f.line("            } else { eprintln!(\"unknown mode\"); std::process::exit(2); }")
		f.line("        }")
	}
	f.line("        _ => { eprintln!(\"unknown message\"); std::process::exit(2); }")
	f.line("    }")
	f.line("}")
	return f.bytes()
}

func defaultMessage(s *ir.Schema) string {
	if len(s.Messages) > 0 {
		return s.Messages[0].Name
	}
	return ""
}

var _ = ir.KindU8

// emitInfSpelling emits from_json, the harness's JSON front door (harness-only
// scaffolding, never part of emit: sources; see ARCHITECTURE §8 emit modes). serde_json has
// no number for an infinity, so the strings "inf" and "-inf" are accepted at a
// float position instead: that is how the shared vector file writes one and how
// the encode driver passes it on (tests/conformance/lib/check_vectors_encode.py).
// The parsed tree is handed to serde through a small Deserializer of its own, so
// the generated types are deserialized exactly as before and a string field that
// holds the text "inf" is left alone.
func emitInfSpelling(f *rfile) {
	for _, l := range []string{
		"/// A parsed JSON value that deserializes like serde_json's own, except that a",
		"/// float position also takes the strings \"inf\" and \"-inf\".",
		"struct Json(serde_json::Value);",
		"",
		"impl<'de> serde::de::IntoDeserializer<'de, serde_json::Error> for Json {",
		"    type Deserializer = Json;",
		"    fn into_deserializer(self) -> Json {",
		"        self",
		"    }",
		"}",
		"",
		"impl<'de> serde::Deserializer<'de> for Json {",
		"    type Error = serde_json::Error;",
		"",
		"    fn deserialize_any<V: serde::de::Visitor<'de>>(self, v: V) -> Result<V::Value, Self::Error> {",
		"        use serde_json::Value;",
		"        match self.0 {",
		"            Value::Null => v.visit_unit(),",
		"            Value::Bool(b) => v.visit_bool(b),",
		"            Value::Number(n) => {",
		"                if let Some(u) = n.as_u64() {",
		"                    v.visit_u64(u)",
		"                } else if let Some(i) = n.as_i64() {",
		"                    v.visit_i64(i)",
		"                } else {",
		"                    v.visit_f64(n.as_f64().unwrap_or(0.0))",
		"                }",
		"            }",
		"            Value::String(s) => v.visit_string(s),",
		"            Value::Array(a) => v.visit_seq(serde::de::value::SeqDeserializer::new(a.into_iter().map(Json))),",
		"            Value::Object(o) => v.visit_map(serde::de::value::MapDeserializer::new(",
		"                o.into_iter().map(|(k, x)| (k, Json(x))),",
		"            )),",
		"        }",
		"    }",
		"",
		"    fn deserialize_f32<V: serde::de::Visitor<'de>>(self, v: V) -> Result<V::Value, Self::Error> {",
		"        self.deserialize_f64(v)",
		"    }",
		"",
		"    fn deserialize_f64<V: serde::de::Visitor<'de>>(self, v: V) -> Result<V::Value, Self::Error> {",
		"        match self.0.as_str() {",
		"            Some(\"inf\") => v.visit_f64(f64::INFINITY),",
		"            Some(\"-inf\") => v.visit_f64(f64::NEG_INFINITY),",
		"            _ => self.deserialize_any(v),",
		"        }",
		"    }",
		"",
		"    fn deserialize_option<V: serde::de::Visitor<'de>>(self, v: V) -> Result<V::Value, Self::Error> {",
		"        if self.0.is_null() {",
		"            v.visit_none()",
		"        } else {",
		"            v.visit_some(self)",
		"        }",
		"    }",
		"",
		"    fn deserialize_newtype_struct<V: serde::de::Visitor<'de>>(",
		"        self,",
		"        _name: &'static str,",
		"        v: V,",
		"    ) -> Result<V::Value, Self::Error> {",
		"        v.visit_newtype_struct(self)",
		"    }",
		"",
		"    /// An enum is `{\"variant\": value}`, or the bare variant name for a unit one.",
		"    fn deserialize_enum<V: serde::de::Visitor<'de>>(",
		"        self,",
		"        _name: &'static str,",
		"        _variants: &'static [&'static str],",
		"        v: V,",
		"    ) -> Result<V::Value, Self::Error> {",
		"        use serde::de::Error;",
		"        match self.0 {",
		"            serde_json::Value::String(s) => v.visit_enum(JsonEnum(s, None)),",
		"            serde_json::Value::Object(o) if o.len() == 1 => {",
		"                let (k, x) = o.into_iter().next().unwrap();",
		"                v.visit_enum(JsonEnum(k, Some(Json(x))))",
		"            }",
		"            _ => Err(serde_json::Error::custom(\"expected an enum\")),",
		"        }",
		"    }",
		"",
		"    serde::forward_to_deserialize_any! {",
		"        bool i8 i16 i32 i64 i128 u8 u16 u32 u64 u128 char str string bytes byte_buf",
		"        unit unit_struct seq tuple tuple_struct map struct identifier ignored_any",
		"    }",
		"}",
		"",
		"struct JsonEnum(String, Option<Json>);",
		"",
		"impl<'de> serde::de::EnumAccess<'de> for JsonEnum {",
		"    type Error = serde_json::Error;",
		"    type Variant = Json;",
		"",
		"    fn variant_seed<S: serde::de::DeserializeSeed<'de>>(",
		"        self,",
		"        seed: S,",
		"    ) -> Result<(S::Value, Json), Self::Error> {",
		"        let name = serde::de::value::StringDeserializer::<serde_json::Error>::new(self.0);",
		"        Ok((seed.deserialize(name)?, self.1.unwrap_or(Json(serde_json::Value::Null))))",
		"    }",
		"}",
		"",
		"impl<'de> serde::de::VariantAccess<'de> for Json {",
		"    type Error = serde_json::Error;",
		"",
		"    fn unit_variant(self) -> Result<(), Self::Error> {",
		"        Ok(())",
		"    }",
		"",
		"    fn newtype_variant_seed<S: serde::de::DeserializeSeed<'de>>(",
		"        self,",
		"        seed: S,",
		"    ) -> Result<S::Value, Self::Error> {",
		"        seed.deserialize(self)",
		"    }",
		"",
		"    fn tuple_variant<V: serde::de::Visitor<'de>>(",
		"        self,",
		"        _len: usize,",
		"        v: V,",
		"    ) -> Result<V::Value, Self::Error> {",
		"        serde::Deserializer::deserialize_seq(self, v)",
		"    }",
		"",
		"    fn struct_variant<V: serde::de::Visitor<'de>>(",
		"        self,",
		"        _fields: &'static [&'static str],",
		"        v: V,",
		"    ) -> Result<V::Value, Self::Error> {",
		"        serde::Deserializer::deserialize_map(self, v)",
		"    }",
		"}",
		"",
		"fn from_json<T: serde::de::DeserializeOwned>(input: &[u8]) -> T {",
		"    let tree: serde_json::Value = serde_json::from_slice(input).expect(\"json\");",
		"    serde::Deserialize::deserialize(Json(tree)).expect(\"json\")",
		"}",
		"",
	} {
		f.line("%s", l)
	}
}
