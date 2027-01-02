// Package zig is the Zig backend (corelib-zig, the max-speed port): structs
// with schema defaults in the type declaration, marshal() over OStream, and a
// flat-visitor decode. The corelib's visitor is comptime duck typing
// (sequenceBegin/sequenceEnd events, no child visitors), so decode is a
// (location, id) state machine with a location stack -- the same shape as the
// Rust backend, monomorphized with zero dispatch overhead.
//
// The generated code follows the corelib's speed contract: encode() streams
// through a caller-owned scratch buffer into a growable list via the flush
// sink; decode() copies every string and blob into the caller's allocator, so
// the decoded message owns its bytes and outlives the input buffer
// (CORELIB_PLAN §6.7.1) -- pass an arena and free everything at once.
package zig

import (
	"fmt"
	"strings"

	"github.com/sofa-buffers/generator/internal/generator"
	"github.com/sofa-buffers/generator/internal/ir"
)

func init() { generator.Register(&Backend{}) }

// Backend implements generator.Backend for Zig.
type Backend struct{}

func (*Backend) Lang() string { return "zig" }

// Generate emits src/message.zig; project mode adds build.zig + build.zig.zon
// and a JSON encode/decode harness (src/main.zig).
func (*Backend) Generate(s *ir.Schema, cfg map[string]any) ([]generator.File, error) {
	g := &gen{
		schema:  s,
		banner:  cfgString(cfg, "tool_banner", "sofabgen"),
		license: generator.LicenseID(cfg),
		limits:  resolveLimits(s, cfg),
		size:    generator.NewSizePolicy(cfg),
	}
	files := []generator.File{{Path: "src/message.zig", Content: g.module(s)}}
	if cfgString(cfg, "emit", "sources") == "project" {
		files = append(files, g.projectFiles(s)...)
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
	limits  limitSet
	// msgLim is the `lim` flag's liveness for the decoder being emitted right
	// now, as msgLimitGuards decided it. The flag is declared per MESSAGE (a
	// message with no unbounded field must not carry one), so every guard that
	// sets it has to take the same decision, and the deepest of them has no path
	// to the field list. Set by emitDecoder.
	msgLim bool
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
// resolved against the schema: every cap is always set — the target carries a
// finite default that the config key only overrides (§9.5, generator#385) — so
// an entry is active exactly when the schema has an unbounded field of that
// kind; otherwise the cap is inert and no plumbing is emitted. Enforcement is per-field in
// the generated decoder (schema-bounded fields keep only their generator#100
// guard), so the configured value is emitted as-is, never raised to a schema
// bound.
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

type zfile struct{ b strings.Builder }

func (f *zfile) line(format string, args ...any) {
	fmt.Fprintf(&f.b, format, args...)
	f.b.WriteByte('\n')
}
func (f *zfile) blank() { f.b.WriteByte('\n') }

// bytes renders the file in `zig fmt` layout (layoutZig) and closes it on
// exactly one newline. Sections separate themselves with a trailing blank line,
// so whichever happens to come last would otherwise leave a blank line at EOF
// -- which `zig fmt` removes, and a `zig fmt --check` in a user's own tree then
// fails on.
func (f *zfile) bytes() []byte {
	return []byte(layoutZig(strings.TrimRight(f.b.String(), "\n")) + "\n")
}

// emitDoc writes a Zig doc comment (`///`, one line per line of text) at the
// given indent. Empty text emits nothing, so it never leaves a dangling `///`.
func (f *zfile) emitDoc(indent, text string) {
	if text == "" {
		return
	}
	for _, ln := range strings.Split(text, "\n") {
		f.line("%s/// %s", indent, ln)
	}
}

// fieldDoc builds a field's doc-comment text from its Description and Unit.
// A deprecated field gets a trailing "Deprecated." note (Zig has no native
// deprecation attribute, so the doc line is the only marker).
// zigStorage reads the storage back off the member type: a count-bounded native
// array lowers to sofab.FixedArray(T, N) (the capacity is in the type), while
// strings, blobs and wrapper arrays stay slices (it is not).
func zigStorage(zigType string) generator.FieldStorage {
	if strings.HasPrefix(zigType, "sofab.FixedArray(") {
		return generator.StorageFixed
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
	doc = generator.AppendDoc(doc, note)
	if fld.Deprecated {
		if doc != "" {
			doc += "\n"
		}
		doc += "Deprecated."
	}
	return doc
}

func (g *gen) module(s *ir.Schema) []byte {
	f := &zfile{}
	f.line("// Code generated by %s; DO NOT EDIT.", g.banner)
	if g.license != "" {
		f.line("// SPDX-License-Identifier: %s", g.license)
	}
	f.line("//! SofaBuffers message types over the `sofab` Zig corelib (max-speed build).")
	f.line("//! A decoded message owns its bytes: strings, blobs and array storage all")
	f.line("//! come from the caller's allocator, on the one-shot path as on the streaming")
	f.line("//! one, so the input buffer may be reused the moment decode() returns. Pass")
	f.line("//! an arena and free the whole message at once.")
	f.blank()
	f.line("const std = @import(\"std\");")
	f.line("const sofab = @import(\"sofab\");")
	f.blank()
	f.line("/// Error set of the one-shot decode() wrappers: the corelib baseline plus")
	f.line("/// IncompleteMessage. The corelib reports INCOMPLETE as a")
	f.line("/// non-error decode Status -- the caller owns end-of-input -- and for a")
	f.line("/// one-shot decode over a whole buffer, end-of-input is here: a trailing")
	f.line("/// .incomplete means the message was truncated. Kept distinct from")
	f.line("/// error.InvalidMessage so INCOMPLETE and INVALID never collapse.")
	f.line("pub const DecodeError = sofab.Error || error{IncompleteMessage};")
	f.blank()

	if g.usesFloats(s) {
		// The corelib finds fp32Run / fp64Run through @hasDecl, so one that does
		// not know them would decode every float array as empty, without an error.
		f.line("comptime {")
		f.line("    _ = sofab.arrays.putRun; // needs a corelib that delivers float arrays in runs")
		f.line("}")
		f.blank()
	}

	if g.limits.any() {
		f.line("// Receiver-side decode limits, baked from the sofabgen config")
		f.line("// (max_dyn_*): they govern only schema-unbounded fields (an array without")
		f.line("// `maxcount`, a string/blob without `maxlen`) and are checked at the count or")
		f.line("// length header, before the field's storage is allocated. Exceeding a cap")
		f.line("// fails decode() with error.LimitExceeded -- a policy rejection, never a clamp.")
		if g.limits.arrayHas {
			f.line("const max_dyn_array_count: usize = %d;", g.limits.arrayCount)
		}
		if g.limits.stringHas {
			f.line("const max_dyn_string_len: usize = %d;", g.limits.stringLen)
		}
		if g.limits.blobHas {
			f.line("const max_dyn_blob_len: usize = %d;", g.limits.blobLen)
		}
		f.blank()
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
			g.emitStruct(f, typeIdent(nt), "", nt.Fields, false, "")
		case ir.CatUnion:
			g.emitUnion(f, typeIdent(nt), nt)
		}
	}
	for _, m := range s.Messages {
		g.emitStruct(f, msgIdent(m), visitorName(msgBase(m)), m.Fields, true, m.Summary)
	}
	for _, m := range s.Messages {
		g.emitDecoder(f, msgIdent(m), visitorName(msgBase(m)), m.Fields)
	}
	return f.bytes()
}

func (g *gen) emitEnum(f *zfile, nt *ir.NamedType) {
	backing := enumBacking(nt)
	f.line("pub const %s = struct {", typeIdent(nt))
	for _, c := range nt.Consts {
		f.emitDoc("    ", c.Description)
		f.line("    pub const %s: %s = %d;", strings.ToUpper(c.Name), backing, c.Value)
	}
	f.line("};")
	f.blank()
}

func (g *gen) emitBitfieldConsts(f *zfile, nt *ir.NamedType) {
	backing := bitfieldBacking(nt)
	if len(nt.Flags) == 0 {
		// A bitfield may declare no flag (`bits: {}`); `zig fmt` writes the
		// empty container on one line.
		f.line("pub const %s = struct {};", typeIdent(nt))
		f.blank()
		return
	}
	f.line("pub const %s = struct {", typeIdent(nt))
	for _, fl := range nt.Flags {
		doc := fl.Description
		if fl.HasDefault {
			if doc != "" {
				doc += " "
			}
			if fl.Default {
				doc += "(default: true)"
			} else {
				doc += "(default: false)"
			}
		}
		f.emitDoc("    ", doc)
		f.line("    pub const %s: %s = 1 << %d;", strings.ToUpper(fl.Name), backing, fl.Pos)
	}
	f.line("};")
	f.blank()
}

func (g *gen) emitStruct(f *zfile, name, vis string, fields []*ir.Field, isMessage bool, summary string) {
	f.emitDoc("", summary)
	f.line("pub const %s = struct {", name)
	// Field defaults ARE the schema defaults: a plain `.{}` message carries
	// them, and sparse-canonical decode (MESSAGE_SPEC S2) reconstructs an
	// omitted field simply by leaving the default in place.
	for _, fld := range fields {
		typ := g.zigType(fld)
		f.emitDoc("    ", fieldDoc(fld, generator.BoundNote(fld, zigStorage(typ))))
		f.line("    %s: %s = %s,", zigIdent(fld.Name), typ, g.zigFieldDefault(fld))
	}
	// The blank line separates the member list from the declarations below it.
	// A type with no fields has no list to separate, and `zig fmt` removes a
	// blank line that opens a container (generator#738, gate 10).
	if len(fields) > 0 {
		f.blank()
	}
	if isMessage {
		ms := g.messageSize(name, fields)
		if !ms.Bounded {
			f.line("    /// Configured ceiling (max_message_size): an unbounded field means this")
			f.line("    /// size is imposed, not derived from the schema.")
			f.line("    pub const MAX_SIZE_LIMIT: usize = %d;", ms.Size)
			f.line("    pub const MAX_SIZE: usize = MAX_SIZE_LIMIT;")
		} else {
			f.line("    /// Worst-case encoded size of this message, derived from the schema.")
			f.line("    pub const MAX_SIZE: usize = %d;", ms.Size)
		}
		f.blank()
	}

	// marshal: sparse-canonical (MESSAGE_SPEC S2) -- a leaf equal to its
	// default is omitted; a sequence is opened lazily and, at field level, closed
	// with the dropping end (MESSAGE_SPEC §2).
	bounded := hasEncodeGuard(fields, map[*ir.NamedType]bool{})
	if bounded {
		f.line("    /// Write this value's fields to `os` (sparse-canonical encoding). A value")
		f.line("    /// past its schema bound fails with error.InvalidArgument before that value")
		f.line("    /// is written; fields and elements before it may already be in `os`.")
	} else {
		f.line("    /// Write this value's fields to `os` (sparse-canonical encoding).")
	}
	f.line("    pub fn serialize(self: *const %s, os: *sofab.OStream) sofab.Error!void {", name)
	needsSelf := len(fields) > 0
	if !needsSelf {
		f.line("        _ = self;")
		f.line("        _ = os;")
	}
	for _, fld := range fields {
		g.emitMarshal(f, fld)
	}
	f.line("    }")

	g.emitIsDefault(f, name, fields)

	if isMessage {
		f.blank()
		if ms := g.messageSize(name, fields); ms.Bounded {
			// One exactly sized buffer (ARCHITECTURE §9.6). A value past its own
			// schema bound is refused by serialize's per-field guards before it is
			// written, so MAX_SIZE is never the check that catches it.
			f.line("    /// Encode into a fresh buffer allocated from `alloc`, sized to MAX_SIZE and")
			if bounded {
				f.line("    /// trimmed to the bytes written. A value past its schema bound (a string or")
				f.line("    /// blob over maxlen, an array over maxcount) is refused with")
				f.line("    /// error.InvalidArgument, nothing returned.")
			} else {
				f.line("    /// trimmed to the bytes written.")
			}
			f.line("    pub fn encode(self: *const %s, alloc: std.mem.Allocator) (sofab.Error || std.mem.Allocator.Error)![]u8 {", name)
			f.line("        const buf = try alloc.alloc(u8, MAX_SIZE);")
			f.line("        errdefer alloc.free(buf);")
			f.line("        var os = sofab.OStream.init(buf);")
			f.line("        try self.serialize(&os);")
			f.line("        return alloc.realloc(buf, os.bytesUsed());")
		} else {
			if bounded {
				f.line("    /// Encode into a fresh buffer allocated from `alloc`. A value past its schema")
				f.line("    /// bound (a string or blob over maxlen, an array over maxcount) is refused with")
				f.line("    /// error.InvalidArgument, nothing returned.")
			} else {
				f.line("    /// Encode into a fresh buffer allocated from `alloc`.")
			}
			f.line("    pub fn encode(self: *const %s, alloc: std.mem.Allocator) (sofab.Error || std.mem.Allocator.Error)![]u8 {", name)
			f.line("        var sink: sofab.CollectingSink = .{ .alloc = alloc };")
			f.line("        defer sink.deinit();")
			f.line("        var scratch: [512]u8 = undefined;")
			f.line("        var os = sofab.OStream.initFlush(&scratch, 0, &sink, sofab.CollectingSink.push);")
			f.line("        try self.serialize(&os);")
			f.line("        _ = os.flush();")
			f.line("        return sink.toOwnedSlice();")
		}
		f.line("    }")
		f.blank()
		f.line("    /// Decode a complete message. The result OWNS its bytes: strings, blobs")
		f.line("    /// and array storage are all copied out of `data` into `alloc` (an arena")
		f.line("    /// frees everything at once), so `data` may be reused, overwritten or")
		f.line("    /// freed the moment this returns. Decoding a whole buffer costs the same")
		f.line("    /// copies as feeding it in pieces: the message's lifetime must not depend")
		f.line("    /// on which entry point produced it.")
		f.line("    /// Truncated input (the corelib's .incomplete decode Status) fails with")
		f.line("    /// error.IncompleteMessage; malformed input with error.InvalidMessage.")
		f.line("    pub fn decode(alloc: std.mem.Allocator, data: []const u8) DecodeError!%s {", name)
		f.line("        var m: %s = undefined;", name)
		f.line("        sofab.setDefaults(&m);")
		f.line("        var v: %s = .{ .m = &m, .alloc = alloc };", vis)
		f.line("        const st = try sofab.decode(data, &v);")
		f.line("        // A scalar array over its schema count, or a wrapper-array element")
		f.line("        // id at/beyond the schema count: an index above the schema capacity")
		f.line("        // is invalid and is rejected, never clamped.")
		f.line("        if (v.inv) return error.InvalidMessage;")
		if g.msgLimitGuards(fields) {
			f.line("        // An unbounded field exceeded a receiver-configured decode limit")
			f.line("        // (max_dyn_*): a policy rejection, never a clamp.")
			f.line("        if (v.lim) return error.LimitExceeded;")
		}
		f.line("        // The bytes end inside a field or an open sequence: INCOMPLETE.")
		f.line("        // This wrapper decodes a whole buffer, so a trailing .incomplete")
		f.line("        // is a truncated message.")
		f.line("        if (st == .incomplete) return error.IncompleteMessage;")
		f.line("        return m;")
		f.line("    }")
		g.emitStreamDecoder(f, name, vis, fields)
	}
	f.line("};")
	f.blank()
}

// emitIsDefault emits the object's all-default predicate. It is the exact
// negation of what marshal writes: the object is default iff marshal would emit
// no child at all, evaluated per field and recursively (MESSAGE_SPEC §2). Each
// term IS the field's marshal write guard (fieldNeExpr), so the predicate and
// the writer cannot drift apart: one that disagrees either drops a non-default
// element or keeps a default one.
func (g *gen) emitIsDefault(f *zfile, name string, fields []*ir.Field) {
	f.blank()
	f.line("    /// True when every field equals its declared default, compared per field")
	f.line("    /// and recursively -- i.e. when serialize would write no child at all (S2).")
	f.line("    pub fn isDefault(self: *const %s) bool {", name)
	if len(fields) == 0 {
		f.line("        _ = self;")
		f.line("        return true;")
		f.line("    }")
		return
	}
	for _, fld := range fields {
		f.line("        if (%s) return false;", g.fieldNeExpr(fld, "self."+zigIdent(fld.Name)))
	}
	f.line("        return true;")
	f.line("    }")
}

// fieldNeExpr is the boolean "this field differs from its declared default" --
// the very guard emitMarshal writes the field under. A nested sequence is framed
// lazily, so its frame survives iff the nested marshal wrote a child, which is
// exactly "the nested object is not default".
func (g *gen) fieldNeExpr(fld *ir.Field, acc string) string {
	switch fld.Kind {
	case ir.KindStruct, ir.KindUnion:
		return fmt.Sprintf("!%s.isDefault()", acc)
	case ir.KindArray:
		return g.arrayNeExpr(fld, acc)
	}
	return g.zigLeafNe(acc, fld)
}

// arrayNeExpr is the boolean "this array field differs from its declared
// default", shared by emitMarshalArray and emitIsDefault so the write guard and
// the predicate are ONE expression.
//
// A declared `maxcount: N` takes no part in the test. `maxcount` is a CAPACITY, never
// a length (MESSAGE_SPEC §3), so the value is compared against the declared
// default exactly as written -- neither side padded to N -- and against the
// empty collection when no default is declared. A count:N array is therefore
// default only when it is EMPTY: an all-zero N-element value is a length-N
// array, which differs from the empty one and stays on the wire.
func (g *gen) arrayNeExpr(fld *ir.Field, acc string) string {
	if isNativeArrayElem(fld.Elem) {
		if parts, ok := g.zigNativeArrayParts(fld); ok {
			elem := g.zigArrayElem(fld.Elem, fld.ElemRef, fld.ElemItems)
			// A float array is compared by bit pattern (CORELIB_PLAN 4.6), so -0.0
			// differs from a default of 0.0; the corelib owns that compare.
			if fld.Elem == ir.KindFP32 || fld.Elem == ir.KindFP64 {
				return fmt.Sprintf("!sofab.floats.bitsEqual(%s, %s, &%s)", elem, g.arrayValExpr(fld, acc), anonList(parts))
			}
			return fmt.Sprintf("!std.mem.eql(%s, %s, &%s)", elem, g.arrayValExpr(fld, acc), anonList(parts))
		}
		// A count:N field keeps its length behind an accessor -- the inline
		// capacity past it is not part of the value; a dynamic one is a slice and
		// carries its own `.len`.
		if _, _, ok := g.fixedNativeArray(fld); ok {
			return fmt.Sprintf("%s.len() != 0", acc)
		}
		return fmt.Sprintf("%s.len != 0", acc)
	}
	// Wrapper array: the writer emits a child for every element it holds, because
	// the LAST element is written whatever its value (§2) -- so "no child is
	// written" is exactly "the array is empty", and the two cannot drift apart.
	return fmt.Sprintf("%s.len != 0", acc)
}

// arrayValExpr is the array field's VALUE as a slice expression. A dynamic array
// is already one; a count:N native array is inline sofab.FixedArray(T, N) storage,
// whose value is its first `.len` elements -- `maxcount` is a capacity, so the
// spare tail is not part of the value and never reaches the wire (§3).
func (g *gen) arrayValExpr(fld *ir.Field, acc string) string {
	if _, _, ok := g.fixedNativeArray(fld); ok {
		return acc + ".slice()"
	}
	return acc
}

func (g *gen) emitMarshal(f *zfile, fld *ir.Field) {
	g.emitMarshalAt(f, "        ", fld, "self."+zigIdent(fld.Name), false)
}

// emitMarshalAt writes the field fld held at acc, one statement per line at ind.
//
// forced is the union rule for an option other than default_id (MESSAGE_SPEC
// §4.2): the value is written even when it equals its own default -- a leaf
// without its ≠-default guard, a native array as its (possibly zero) count, and a
// sequence-framed option (struct, union, wrapper array) closed with the keeping
// end, so that an option at its default still reaches the wire as a present
// frame. Everything else (a struct/message field, default_id) is written exactly
// as an ordinary field of its kind.
func (g *gen) emitMarshalAt(f *zfile, ind string, fld *ir.Field, acc string, forced bool) {
	var write string
	switch fld.Kind {
	case ir.KindU8, ir.KindU16, ir.KindU32, ir.KindU64, ir.KindBitfield:
		write = fmt.Sprintf("try os.writeUnsigned(%d, %s);", fld.ID, acc)
	case ir.KindI8, ir.KindI16, ir.KindI32, ir.KindI64, ir.KindEnum:
		write = fmt.Sprintf("try os.writeSigned(%d, %s);", fld.ID, acc)
	case ir.KindBool:
		write = fmt.Sprintf("try os.writeBoolean(%d, %s);", fld.ID, acc)
	case ir.KindFP32:
		write = fmt.Sprintf("try os.writeFp32(%d, %s);", fld.ID, acc)
	case ir.KindFP64:
		write = fmt.Sprintf("try os.writeFp64(%d, %s);", fld.ID, acc)
	case ir.KindString:
		emitLenGuard(f, ind, acc, fld.HasMaxlen, fld.Maxlen)
		write = fmt.Sprintf("try os.writeString(%d, %s);", fld.ID, acc)
	case ir.KindBlob:
		emitLenGuard(f, ind, acc, fld.HasMaxlen, fld.Maxlen)
		write = fmt.Sprintf("try os.writeBlob(%d, %s);", fld.ID, acc)
	case ir.KindStruct, ir.KindUnion:
		// MESSAGE_SPEC S2: the != default test is per field and a sequence-typed
		// FIELD is no exception, so the frame is opened LAZILY -- the corelib
		// holds the header back until a child field actually appears. The nested
		// marshal omits every child that equals its default, so "no child was
		// written" IS "the object equals its declared default", evaluated per
		// field and recursively. writeSequenceEnd therefore drops an all-default
		// nested object entirely instead of emitting an empty wrapper. A forced
		// union option keeps it instead: present, empty.
		f.line("%stry os.writeSequenceBeginLazy(%d);", ind, fld.ID)
		f.line("%stry %s.serialize(os);", ind, acc)
		if forced {
			f.line("%stry os.writeSequenceEndKeep();", ind)
		} else {
			f.line("%stry os.writeSequenceEnd();", ind)
		}
		return
	case ir.KindArray:
		g.emitMarshalArray(f, ind, fld, acc, forced)
		return
	}
	if forced {
		f.line("%s%s", ind, write)
		return
	}
	// Scalar/string/blob/enum/bitfield leaf: omit when equal to the default;
	// sparse encoding is canonical (MESSAGE_SPEC S2) and the decoder
	// reconstructs the omitted field from its default.
	f.line("%sif (%s) %s", ind, g.zigLeafNe(acc, fld), write)
}

func (g *gen) emitMarshalArray(f *zfile, ind string, fld *ir.Field, acc string, forced bool) {
	// A native scalar array is a leaf field: omit it when equal to its default
	// (materialized in the field initializer), else when empty. A composite/
	// dynamic-element array is a wrapper sequence, opened lazily: writing no
	// element drops the frame, so an empty array is omitted (MESSAGE_SPEC §2).
	//
	// A declared `maxcount: N` takes no part in either test, and nothing is elided
	// from either form: `maxcount` is a capacity, never a length (§3), so the wire
	// count IS the array's length.
	//
	// A forced union option (see emitMarshalAt) drops the guard of the native
	// form -- an empty one is written as count 0 -- and keeps the wrapper frame.
	//
	// A native array with a `maxcount` is sofab.FixedArray(T, N): its type cannot
	// hold more than N elements (set() keeps the first N, a documented clamp at
	// assignment), so no count guard is emitted for it. Every other bounded
	// array is a slice and gets one (see marshalArray).
	a := ir.ArrayElem{Elem: fld.Elem, ElemRef: fld.ElemRef, HasCount: fld.HasCount, Count: fld.Count,
		ElemMaxHas: fld.ElemMaxHas, ElemMax: fld.ElemMax, ElemItems: fld.ElemItems}
	if isNativeArrayElem(fld.Elem) {
		a.HasCount = false // FixedArray (or unbounded): the type is the bound
		if forced {
			g.marshalArray(f, ind, fmt.Sprintf("%d", fld.ID), g.arrayValExpr(fld, acc), &a, 0, "")
			return
		}
		// One expression, shared with isDefault (see arrayNeExpr).
		f.line("%sif (%s) {", ind, g.arrayNeExpr(fld, acc))
		g.marshalArray(f, ind+"    ", fmt.Sprintf("%d", fld.ID), g.arrayValExpr(fld, acc), &a, 0, "")
		f.line("%s}", ind)
		return
	}
	// The field-level wrapper frame is dropped when no element is written, and
	// absence then reconstructs the field's default. That is correct because a
	// wrapper array's declared `default` is not materialized today -- the
	// generated field initializer is the empty collection with or without a
	// `maxcount` -- so absent and explicitly-empty denote the same value. If that gap
	// is ever closed, this call needs a guard -- `if (value != default) { ...
	// writeSequenceEndKeep(); }` -- so that a value differing from a non-empty
	// default still reaches the wire as the empty wrapper, the only encoding of
	// "explicitly empty" (MESSAGE_SPEC §2, §3). A forced union option is exactly
	// that case, and keeps its frame.
	keep := ""
	if forced {
		keep = keepAlways
	}
	g.marshalArray(f, ind, fmt.Sprintf("%d", fld.ID), acc, &a, 0, keep)
}

// hasEncodeGuard reports whether serializing fields can reach an emitted
// encode bound guard (emitLenGuard), directly or through a nested struct, union
// or array element -- it decides only whether the doc comments promise
// error.InvalidArgument. seen stops a recursive type.
func hasEncodeGuard(fields []*ir.Field, seen map[*ir.NamedType]bool) bool {
	ref := func(r *ir.TypeRef) bool {
		if r == nil || r.Target == nil || seen[r.Target] {
			return false
		}
		seen[r.Target] = true
		return hasEncodeGuard(r.Target.Fields, seen)
	}
	for _, fld := range fields {
		switch fld.Kind {
		case ir.KindString, ir.KindBlob:
			if fld.HasMaxlen {
				return true
			}
		case ir.KindStruct, ir.KindUnion:
			if ref(fld.Ref) {
				return true
			}
		case ir.KindArray:
			// A native array's count is its FixedArray type, not a guard.
			if (fld.HasCount && !isNativeArrayElem(fld.Elem)) || fld.ElemMaxHas || ref(fld.ElemRef) {
				return true
			}
			for e := fld.ElemItems; e != nil; e = e.ElemItems {
				if e.HasCount || e.ElemMaxHas || ref(e.ElemRef) {
					return true
				}
			}
		}
	}
	return false
}

// emitLenGuard writes the encode-side schema bound of one string/blob value or
// one slice-backed array (ARCHITECTURE §9.6): a value past it is refused with
// error.InvalidArgument -- the corelib's code for a bad encode call -- before that
// value is written, never truncated. The bound is the schema literal and the
// length is the slice's own `.len` (UTF-8 bytes for a string), so the guard is
// one comparison, no pass over the data. Nothing is emitted when the schema
// declares no bound.
func emitLenGuard(f *zfile, ind, acc string, has bool, bound int64) {
	if has {
		f.line("%sif (%s.len > %d) return error.InvalidArgument;", ind, acc, bound)
	}
}

// keepAlways is emitSeqEnd's keepIf for a frame that must always survive: a
// wrapper-array union option other than default_id, written even when empty.
const keepAlways = "true"

// lastElemExpr is the "this element is the array's last" test, at loop position
// iv over the value val.
//
// It is the whole of the positional half of MESSAGE_SPEC §2's element rule. A
// wrapper array carries no length field: its decoded length is *highest present
// id + 1* (§5.1), so the element at the highest index is the only one whose
// PRESENCE carries the length, and nothing that carries the length may be
// elided. Everything before it may be: an interior element equal to the element
// default is indistinguishable from an absent one, because the decoder restores
// an absent id from that same default. Hence: interior sparse, last always
// written.
//
// A declared `maxcount: N` changes nothing here. N is a capacity, not a length
// (§3), so it can never restore an elided tail -- the same test applies with or
// without one.
//
// val is the very slice the loop runs over and the test is only ever evaluated
// from inside the loop body (len >= 1), so `.len - 1` cannot underflow.
func lastElemExpr(iv, val string) string {
	return fmt.Sprintf("%s == %s.len - 1", iv, val)
}

// emitSeqEnd closes the wrapper sequence opened at ind, choosing between the two
// closers the corelib offers. Every sequence is opened LAZILY (the corelib holds
// the header back until a child is written), so the closer alone decides whether
// a contentless one survives: writeSequenceEnd drops it, writeSequenceEndKeep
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
//   - keepAlways -- always. A wrapper-array union option other than default_id,
//     written even when empty (MESSAGE_SPEC §4.2).
func emitSeqEnd(f *zfile, ind, keepIf string) {
	if keepIf == "" {
		f.line("%stry os.writeSequenceEnd();", ind)
		return
	}
	if keepIf == keepAlways {
		f.line("%stry os.writeSequenceEndKeep();", ind)
		return
	}
	f.line("%sif (%s) {", ind, keepIf)
	f.line("%s    try os.writeSequenceEndKeep();", ind)
	f.line("%s} else {", ind)
	f.line("%s    try os.writeSequenceEnd();", ind)
	f.line("%s}", ind)
}

// marshalArray writes the array val (a slice-like expression) as field idExpr.
// Numeric/enum/bitfield elements use the native array wire type (numeric/enum
// by signedness, bitfield -> unsigned); boolean lowers to a 0/1 unsigned array
// via its byte representation; string/blob/struct/union/array elements lower
// to a wrapper sequence whose child ids are the 0-based index (MESSAGE_SPEC
// §5.1). Recurses for nested arrays, depth-suffixing loop vars.
//
// Every element the value holds is written -- no trailing run is elided, of
// either element kind, because the wire count IS the array's length (§3) and the
// highest wrapper id IS its last index (§5.1). What the interior may drop is a
// value that is indistinguishable from absence, and only that.
//
// keepIf is the closer this call's own wrapper takes (see emitSeqEnd); the
// native element kinds open no sequence and ignore it.
//
// a describes the array: a.HasCount asks for the count guard on val (the caller
// clears it where the storage type already is the bound), and a.ElemMaxHas for
// the maxlen guard on each string/blob element. Both refuse the value with
// error.InvalidArgument before the offending value is written; elements before
// it (and the array's sequence begin) may already be in os.
func (g *gen) marshalArray(f *zfile, ind, idExpr, val string, a *ir.ArrayElem, depth int, keepIf string) {
	iv := fmt.Sprintf("_i%d", depth)
	ev := fmt.Sprintf("_e%d", depth)
	elem, items := a.Elem, a.ElemItems
	emitLenGuard(f, ind, val, a.HasCount, a.Count)
	switch elem {
	case ir.KindU8, ir.KindU16, ir.KindU32, ir.KindU64, ir.KindBitfield:
		// bitfield backing is an unsigned int, so it writes directly.
		f.line("%stry os.writeArrayUnsigned(%s, %s);", ind, idExpr, val)
	case ir.KindI8, ir.KindI16, ir.KindI32, ir.KindI64, ir.KindEnum:
		// enum backing is a signed int, so it writes directly.
		f.line("%stry os.writeArraySigned(%s, %s);", ind, idExpr, val)
	case ir.KindBool:
		// bool has no array wire type; it lowers to a 0/1 unsigned array. A
		// Zig bool is one byte holding exactly 0 or 1, so the slice's byte
		// view is already the element list -- no temporary, no allocator.
		f.line("%stry os.writeArrayUnsigned(%s, std.mem.sliceAsBytes(%s));", ind, idExpr, val)
	case ir.KindFP32:
		f.line("%stry os.writeArrayFp32(%s, %s);", ind, idExpr, val)
	case ir.KindFP64:
		f.line("%stry os.writeArrayFp64(%s, %s);", ind, idExpr, val)
	case ir.KindString:
		// A string element is a leaf: in the array's INTERIOR it is omitted when it
		// equals the element default (empty), leaving an id gap the decoder
		// restores from that same default -- the ordinary sparse-field rule of
		// MESSAGE_SPEC §2, applied to an element. At the LAST index it is written
		// whatever its value: see lastElemExpr.
		f.line("%stry os.writeSequenceBeginLazy(%s);", ind, idExpr)
		f.line("%sfor (%s, 0..) |%s, %s| {", ind, val, ev, iv)
		emitLenGuard(f, ind+"    ", ev, a.ElemMaxHas, a.ElemMax)
		f.line("%s    if (%s.len != 0 or %s) try os.writeString(@intCast(%s), %s);", ind, ev, lastElemExpr(iv, val), iv, ev)
		f.line("%s}", ind)
		emitSeqEnd(f, ind, keepIf)
	case ir.KindBlob:
		// A blob element is a leaf, exactly like the string element above.
		f.line("%stry os.writeSequenceBeginLazy(%s);", ind, idExpr)
		f.line("%sfor (%s, 0..) |%s, %s| {", ind, val, ev, iv)
		emitLenGuard(f, ind+"    ", ev, a.ElemMaxHas, a.ElemMax)
		f.line("%s    if (%s.len != 0 or %s) try os.writeBlob(@intCast(%s), %s);", ind, ev, lastElemExpr(iv, val), iv, ev)
		f.line("%s}", ind)
		emitSeqEnd(f, ind, keepIf)
	case ir.KindStruct, ir.KindUnion:
		// A sequence-form element obeys the SAME rule as the leaf elements above --
		// one rule for both kinds -- and the lazily-held frame is where it is
		// applied. The nested marshal writes no child exactly when the element
		// equals its declared default, so the CLOSER alone decides: the dropping
		// one in the interior, where an all-default element vanishes into an id
		// gap; the keeping one at the last index, where it survives as an empty
		// frame because that presence is what fixes the array's length.
		f.line("%stry os.writeSequenceBeginLazy(%s);", ind, idExpr)
		f.line("%sfor (%s, 0..) |*%s, %s| {", ind, val, ev, iv)
		f.line("%s    try os.writeSequenceBeginLazy(@intCast(%s));", ind, iv)
		f.line("%s    try %s.serialize(os);", ind, ev)
		emitSeqEnd(f, ind+"    ", lastElemExpr(iv, val))
		f.line("%s}", ind)
		emitSeqEnd(f, ind, keepIf)
	case ir.KindArray:
		f.line("%stry os.writeSequenceBeginLazy(%s);", ind, idExpr)
		f.line("%sfor (%s, 0..) |%s, %s| {", ind, val, ev, iv)
		if isNativeArrayElem(items.Elem) {
			// A native row is a single count-prefixed value with no frame of its
			// own, so the rule lands on the WRITE rather than on a closer: an
			// interior row equal to the element default (the empty row) is not
			// written at all, and the last row always is.
			f.line("%s    if (%s.len != 0 or %s) {", ind, ev, lastElemExpr(iv, val))
			g.marshalArray(f, ind+"        ", fmt.Sprintf("@intCast(%s)", iv), ev, items, depth+1, "")
			f.line("%s    }", ind)
		} else {
			// A wrapper row has its own frame, so it takes the closer instead -- the
			// same interior/last choice, expressed the same way as for a struct
			// element above.
			g.marshalArray(f, ind+"    ", fmt.Sprintf("@intCast(%s)", iv), ev, items, depth+1, lastElemExpr(iv, val))
		}
		f.line("%s}", ind)
		emitSeqEnd(f, ind, keepIf)
	}
}

// emitStreamDecoder writes the public incremental decoder: a handle on the
// corelib's resumable IStream plus the visitor state that has to survive
// between chunks. The corelib already suspends and resumes at any byte
// boundary; what was missing was a public handle, since the visitor `_<Msg>__Visitor` is not
// `pub` (PLAN S5.6).
//
// The DESTINATION is the caller's, not a field of the Decoder. A Decoder that
// owned its message would have to point its visitor at its own field, and Zig
// moves structs by value -- returning one from a factory would leave that
// pointer dangling. Taking `out: *Msg` keeps the decoder trivially movable.
func (g *gen) emitStreamDecoder(f *zfile, name, vis string, fields []*ir.Field) {
	f.blank()
	f.line("    /// Incremental decoder: hold one and feed the message as bytes arrive,")
	f.line("    /// instead of buffering it whole first.")
	f.line("    ///")
	f.line("    /// The wire format has no end marker at the top level -- a message ends")
	f.line("    /// where its bytes end -- so a feed cannot report that the MESSAGE is")
	f.line("    /// complete, only that the bytes handed in ended on a field boundary")
	f.line("    /// (.complete) or mid-field (.incomplete). Neither is a failure")
	f.line("    /// mid-stream; the caller's own framing decides when the input is over,")
	f.line("    /// and `finish` then gives the verdict for the message as a whole.")
	f.line("    ///")
	f.line("    /// STORAGE: this path COPIES every string and blob into `alloc` -- a fed")
	f.line("    /// chunk does not have to outlive the message, and the decoded value never")
	f.line("    /// points into a buffer the caller may reuse.")
	f.line("    ///")
	f.line("    /// Neither path borrows, and this one could not even if it wanted to: a")
	f.line("    /// payload stitched across a chunk boundary is completed inside the")
	f.line("    /// corelib's own reusable carry buffer, and the delivered slice then points")
	f.line("    /// THERE, not into any chunk the caller passed. Nothing in the callback")
	f.line("    /// distinguishes that slice from one in the caller's buffer, and the next")
	f.line("    /// stitched item overwrites it. And decode() copies too, though it could")
	f.line("    /// borrow: a message's lifetime must not depend on which entry point")
	f.line("    /// produced it.")
	f.line("    pub const Decoder = struct {")
	f.line("        is: sofab.IStream = sofab.IStream.init(),")
	f.line("        v: %s,", vis)
	f.blank()
	f.line("        /// Feed the next chunk, of any size. `.complete` means the bytes")
	f.line("        /// ended on a field boundary, `.incomplete` mid-field -- neither")
	f.line("        /// answers whether the MESSAGE is done.")
	// No errdefer, and no remembered status. A refusal raised INSIDE the corelib is
	// terminal and the stream latches it (CORELIB_PLAN §5.2, §6.3), re-throwing the
	// very code it was refused with from every later call -- so a copy here could
	// only restate what it already held, and it flattened LimitExceeded into an
	// .incomplete that says something untrue about the wire.
	//
	// The two generated guards are the exception, and they are why `finish` below
	// re-tests them: `v.inv` and `v.lim` are set by the visitor but READ here,
	// after `is.feed` has already returned, so the stream never sees the error and
	// cannot latch it. Those flags are the generated latch, they are sticky by
	// construction (set, never cleared), and they are per-field schema knowledge --
	// ARCHITECTURE §8's own test for what stays in generated code.
	f.line("        pub fn feed(self: *Decoder, chunk: []const u8) DecodeError!sofab.Status {")
	f.line("            const st = try self.is.feed(chunk, &self.v);")
	f.line("            if (self.v.inv) return error.InvalidMessage;")
	if g.msgLimitGuards(fields) {
		f.line("            if (self.v.lim) return error.LimitExceeded;")
	}
	f.line("            return st;")
	f.line("        }")
	f.blank()
	f.line("        /// Declare end-of-input. Fails a stream that ended mid-field rather")
	f.line("        /// than leaving the destination half-filled; the destination is the")
	f.line("        /// caller's either way. A stream that was REFUSED fails with that")
	f.line("        /// refusal's own code: the rejection is terminal, so a decoder that")
	f.line("        /// rejected a message cannot hand one back.")
	f.line("        pub fn finish(self: *Decoder) DecodeError!void {")
	// Same order as feed, and for the same reason: the generated guards are read
	// on this side of the corelib call, so they are tested here rather than left
	// to the stream. The zero-length feed then re-raises anything the stream
	// itself latched, and otherwise reports the outcome for everything fed so
	// far -- computed from the stream's own state, which an empty chunk does not
	// move.
	f.line("            if (self.v.inv) return error.InvalidMessage;")
	if g.msgLimitGuards(fields) {
		f.line("            if (self.v.lim) return error.LimitExceeded;")
	}
	f.line("            const st = try self.is.feed(&.{}, &self.v);")
	f.line("            if (st == .incomplete) return error.IncompleteMessage;")
	f.line("        }")
	f.line("    };")
	f.blank()
	f.line("    /// An incremental decoder filling `out`: hold it and feed chunks as they")
	f.line("    /// arrive, instead of buffering the whole message first. A chunk is read")
	f.line("    /// only during the `feed` call it is passed to: reuse, overwrite or free it")
	f.line("    /// as soon as feed returns.")
	f.line("    /// `out` is reset to the schema defaults first, so it reads as a fresh")
	f.line("    /// decode of the fed message whatever it held before: a field the message")
	f.line("    /// omits fires nothing, and must not keep an older message's value. The")
	f.line("    /// storage it held is not freed; it stays with the allocator it came from.")
	f.line("    pub fn decoder(out: *%s, alloc: std.mem.Allocator) Decoder {", name)
	// Nothing distinguishes this path from decode() any more: both copy every
	// payload into `alloc`. It used to be the only one that did (generator#295);
	// §6.7.1 then removed the one-shot path's exemption (generator#412).
	//
	// The reset is `.{}`, the same start decode() takes: every field initializer
	// already carries its schema default (a union's is `.init`), so no per-schema
	// reset() is emitted for it (generator#784). setDefaults is that assignment
	// without a pass over the unused capacity of the FixedArray fields, which
	// costs more than decoding a short array.
	f.line("        sofab.setDefaults(out);")
	f.line("        return .{ .v = .{ .m = out, .alloc = alloc } };")
	f.line("    }")
}
