// Package java is the Java throughput backend (PLAN §6.4): classes with
// serialize over OStream and a flat-visitor decode (Visitor) against corelib-java.
// The Visitor is flat (sequenceBegin/end, no child visitors), so decode is a
// (location, id) state machine with a location stack — same as Rust/C#. Java has
// no unsigned ints, so all integers map to long (u64 and bitfield handled via
// Long.toUnsignedString / parseUnsignedLong in the JSON harness).
package java

import (
	"fmt"
	"strings"

	"github.com/sofa-buffers/generator/internal/generator"
	"github.com/sofa-buffers/generator/internal/ir"
)

func init() { generator.Register(&Backend{}) }

// Backend implements generator.Backend for Java.
type Backend struct{}

func (*Backend) Lang() string { return "java" }

func (*Backend) Generate(s *ir.Schema, cfg map[string]any) ([]generator.File, error) {
	g := &gen{schema: s, pkg: cfgString(cfg, "package", "message"), banner: cfgString(cfg, "tool_banner", "sofabgen"), license: generator.LicenseID(cfg), limits: resolveLimits(s, cfg), size: generator.NewSizePolicy(cfg)}
	dir := "src/main/java/" + strings.ReplaceAll(g.pkg, ".", "/") + "/"
	var files []generator.File
	// Every named struct/union/enum/bitfield gets its OWN file, so it can be public: Java
	// allows one public top-level class per file, and the message owns that slot
	// in <Message>.java (generator#305). Emitting them per message would also
	// declare a shared type twice, which does not compile at all.
	for _, key := range g.namedTypes() {
		nt := s.Named[key]
		files = append(files, generator.File{
			Path:    dir + typeIdent(nt) + ".java",
			Content: g.namedTypeFile(key, nt),
		})
	}
	for _, m := range s.Messages {
		files = append(files, generator.File{Path: dir + messageIdent(m.Name) + ".java", Content: g.messageFile(m)})
	}
	if cfgString(cfg, "emit", "sources") == "project" {
		files = append(files, g.projectFiles(s, cfg, dir)...)
	}
	if g.sizeErr != nil {
		return nil, g.sizeErr
	}
	return files, nil
}

type gen struct {
	schema  *ir.Schema
	pkg     string
	banner  string
	license string // SPDX id, "" to omit the header line
	limits  limitSet
	// limArr is the ARRAY cap's liveness for the visitor being emitted right now,
	// as activeLimits decided it. The cap CONSTANT is per-visitor (a message with
	// no unbounded array must not carry one), so every guard that names it has to
	// take the same decision, and the deepest of them -- indexBound -- has no
	// path to `fs`. Set by emitVisitor before it emits anything.
	limArr bool
	// size is the max_message_size policy; sizeErr carries a violation out of
	// the emit path, which has no error channel of its own.
	size    generator.SizePolicy
	sizeErr error
	// tmpN names the narrowed-wrapper-array locals (`_t0`, `_t1`, ...) a serialize
	// body declares. It is reset per emitted method so the names stay short and
	// stable, and it counts per method rather than per nesting depth because two
	// array FIELDS of one class share a scope and would otherwise collide.
	tmpN int
	// qual prefixes every generated class a type expression names: empty in the
	// generated package, "<package>." while the harness (its own package) is
	// emitted -- see harnessType.
	qual string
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

// limitSet is the receiver-side decode-limit configuration (generator#102).
// Every cap is always set — the target carries a finite default that the config
// key only overrides (§9.5, generator#385) — so an entry is active exactly when
// the schema actually has an unbounded field of that kind; otherwise the cap
// would be inert and no limit plumbing is emitted. Unlike backends whose corelib enforces the limits
// globally per decode (Go, Python, TypeScript), the Java visitor guards each
// unbounded field individually, so the configured value is emitted as-is —
// schema-bounded fields never see it (they keep their generator#100 guard).
type limitSet struct {
	arrayCount, stringLen, blobLen int64
	arrayHas, stringHas, blobHas   bool
}

// resolveLimits resolves the max_dyn_* caps over the target's finite defaults
// and gates them on the schema's bounds (see limitSet).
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

// header writes the @generated banner and, when a license is set, an SPDX line.
func (g *gen) header(f *jfile) {
	f.line("// Code generated by %s; DO NOT EDIT.", g.banner)
	if g.license != "" {
		f.line("// SPDX-License-Identifier: %s", g.license)
	}
}

type jfile struct{ b strings.Builder }

func (f *jfile) line(format string, args ...any) {
	fmt.Fprintf(&f.b, format, args...)
	f.b.WriteByte('\n')
}
func (f *jfile) blank()        { f.b.WriteByte('\n') }
func (f *jfile) bytes() []byte { return []byte(f.b.String()) }

// javadoc writes a Javadoc doc comment for text at the given indent, or nothing
// when text is empty. Single-line text becomes `/** text */`; multi-line text is
// expanded across lines. Any `*/` in the text is neutralised to `* /` so it can
// never close the comment early; UTF-8 passes through byte-for-byte.
func (f *jfile) javadoc(indent, text string) {
	if text == "" {
		return
	}
	text = strings.ReplaceAll(text, "*/", "* /")
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) == 1 {
		f.line("%s/** %s */", indent, lines[0])
		return
	}
	f.line("%s/**", indent)
	for _, ln := range lines {
		if ln == "" {
			f.line("%s *", indent)
		} else {
			f.line("%s * %s", indent, ln)
		}
	}
	f.line("%s */", indent)
}

// fieldDoc is the Javadoc body for a field: its description, with a unit suffix
// appended (or used alone), plus a Javadoc @deprecated tag on a trailing line
// when the field is deprecated. Empty when the field carries none of these.
func fieldDoc(fld *ir.Field, note string) string {
	d := fld.Description
	if fld.Unit != "" {
		if d == "" {
			d = "(unit: " + fld.Unit + ")"
		} else {
			d += " (unit: " + fld.Unit + ")"
		}
	}
	// The schema bound belongs with the description, ahead of the @deprecated
	// tag: Javadoc block tags have to come last (generator#308).
	d = generator.AppendDoc(d, note)
	// An enum/bitfield field is a bare long; @see leads from it to the holder
	// class that names its values. A block tag, so it goes after the text and
	// ahead of @deprecated (the javadoc tag order).
	if h := constHolder(fld); h != "" {
		if d == "" {
			d = "@see " + h
		} else {
			d += "\n\n@see " + h
		}
	}
	if fld.Deprecated {
		const tag = "@deprecated This field is deprecated and may be removed in a future version."
		if d == "" {
			d = tag
		} else {
			d += "\n\n" + tag
		}
	}
	return d
}

// namedTypes lists every struct/union/enum/bitfield the schema's messages
// reach, deduplicated and in a stable order: each message's reachable set in
// message order, which keeps a type ahead of whatever refers to it.
//
// Deduplication is the point. A type reached from two messages is ONE class in
// the package; emitting it into each message's file declared it twice and the
// package did not compile.
func (g *gen) namedTypes() []string {
	var order []string
	seen := map[string]bool{}
	for _, m := range g.schema.Messages {
		for _, key := range g.reachable(m) {
			if !seen[key] {
				seen[key] = true
				order = append(order, key)
			}
		}
	}
	return order
}

// namedTypeFile emits <Type>.java: one public class for a schema struct/union,
// or the constant holder of an enum/bitfield (emitEnumHolder).
//
// It is public because a caller outside the generated package has to be able to
// touch it — a message's struct-typed field is a public member, and a type the
// caller may not name makes that member unusable (generator#305). Every other
// target exports these types; Java could not, only because they shared the
// message's file.
func (g *gen) namedTypeFile(key string, nt *ir.NamedType) []byte {
	f := &jfile{}
	g.header(f)
	f.line("package %s;", g.pkg)
	switch nt.Category {
	case ir.CatEnum:
		f.blank()
		emitEnumHolder(f, nt)
		return f.bytes()
	case ir.CatBitfield:
		f.blank()
		emitBitfieldHolder(f, nt)
		return f.bytes()
	}
	f.line("import org.sofabuffers.sofab.*;")
	f.line("import java.io.IOException;")
	f.line("import java.util.*;")
	f.blank()
	if nt.Category == ir.CatUnion {
		g.emitUnionClass(f, key, nt)
		return f.bytes()
	}
	g.emitClass(f, typeIdent(nt), "", nt.Fields, nt.Summary, false, true)
	return f.bytes()
}

// messageFile emits <Message>.java: the public message class and the decode
// visitor that fills it. The named types it refers to are their own files.
func (g *gen) messageFile(m *ir.Message) []byte {
	f := &jfile{}
	g.header(f)
	f.line("package %s;", g.pkg)
	f.line("import org.sofabuffers.sofab.*;")
	f.line("import java.io.IOException;")
	f.line("import java.util.*;")
	f.blank()

	g.emitClass(f, messageIdent(m.Name), visitorIdent(m.Name), m.Fields, m.Summary, true, true)
	return f.bytes()
}

// emitClass writes one class. vis names a message's decode visitor (empty for a
// named struct, which has none).
func (g *gen) emitClass(f *jfile, name, vis string, fields []*ir.Field, summary string, isMessage, isPublic bool) {
	mod := ""
	if isPublic {
		mod = "public "
	}
	f.javadoc("", summary)
	f.line("%sclass %s {", mod, name)
	for _, fld := range fields {
		f.javadoc("    ", fieldDoc(fld, generator.AppendDoc(generator.BoundNote(fld, generator.StorageDynamic), javaWideU64Note(fld))))
		if fld.Deprecated {
			f.line("    @Deprecated")
		}
		f.line("    public %s %s%s;", g.javaType(fld), javaIdent(fld.Name), g.javaInit(fld))
	}
	// Hoist each native array's omit-compare default into a static: serialize only
	// ever reads it (Arrays.equals / List.equals), so one shared instance suffices
	// and encode stops allocating a fresh `new T[n]` literal on every call (issue
	// #146). The mutable per-object initializer above stays a fresh allocation;
	// this static is read-only. Mirrors the C# backend's `_arrdef_*` statics.
	for _, fld := range fields {
		if def, ok := g.javaArrayCompareDefault(fld); ok {
			f.line("    private static final %s %s = %s;", g.javaType(fld), javaArrDefName(fld), def)
		}
	}
	f.blank()

	// serialize
	g.tmpN = 0
	emitSerializeRefusalDoc(f, fields, "Write every field that differs from its default into {@code os}.", "a field holds")
	f.line("    public void serialize(OStream os) throws IOException {")
	for _, fld := range fields {
		g.emitMarshal(f, fld)
	}
	f.line("    }")

	g.emitIsDefault(f, fields)

	g.emitReset(f, fields)

	if isMessage {
		ms := g.messageSize(name, fields)
		if !ms.Bounded {
			f.line("    // Configured ceiling (max_message_size): an unbounded field means this")
			f.line("    // size is imposed, not derived from the schema.")
			f.line("    public static final int MAX_SIZE_LIMIT = %d;", ms.Size)
			f.line("    public static final int MAX_SIZE = MAX_SIZE_LIMIT;")
		} else {
			f.line("    public static final int MAX_SIZE = %d;", ms.Size)
		}
		// CORELIB_PLAN §5.1 leaves the buffer to the generated layer. A bounded
		// message gets one exactly-sized buffer, the corelib's reusable
		// OStream.overScratch; do not call encode() reentrantly from a serialize()
		// override on the same thread -- the inner call would write over the outer
		// one's bytes. An unbounded one is not sized by MAX_SIZE (an imposed
		// ceiling, not a bound): a fixed scratch drains into a growing output, so a
		// message above the ceiling still encodes.
		// A refusal leaves by the CHECKED exception, the clause `serialize` and
		// `encodeTo` already carry (generator#748). Wrapping it in a bare
		// RuntimeException made a refusal indistinguishable from a genuine bug in
		// the same call and put the SofabError one getCause() away.
		// SofabException extends IOException, so `catch (SofabException e) {
		// e.error(); }` reads the code off this clause directly, while an NPE
		// stays unchecked and distinct.
		// The clause is IOException, not the narrower SofabException, because
		// `serialize` declares IOException: narrowing would need a two-arm catch
		// here (SofabException through, any other IOException wrapped), which is
		// the try/catch this change removes. corelib-java throws no IOException
		// that is not a SofabException today, so the wider clause costs a caller
		// a catch arm it can never enter -- the price of keeping generated code
		// free of exception handling.
		// The clause does not vary with the schema: one shape for every message
		// is worth more than sparing the bound-less ones their try block. Only
		// the javadoc varies (canRefuse), because only it can be read as a
		// promise that a refusal is reachable. `serialize` documents its own
		// refusal separately (emitSerializeRefusalDoc).
		canRefuse := hasEncodeBound(fields)
		f.line("    /**")
		f.line("     * Encode this message into a new array.")
		f.line("     *")
		if canRefuse {
			f.line("     * @throws IOException a field past its schema bound: {@link #serialize}")
			f.line("     *         refuses and no bytes are returned. Every refusal is a")
			f.line("     *         {@link SofabException}, whose {@code error()} is the code.")
		} else {
			// No field of this message can be refused, so the clause is here
			// only because `serialize` declares it -- say that rather than
			// document a refusal that cannot arrive.
			f.line("     * @throws IOException the clause {@link #serialize} carries; this")
			f.line("     *         schema bounds no field, so nothing on this path raises one.")
		}
		f.line("     */")
		f.line("    public byte[] encode() throws IOException {")
		if ms.Bounded {
			f.line("        OStream os = OStream.overScratch(MAX_SIZE);")
			f.line("        serialize(os);")
			f.line("        return os.copyOfBytesUsed();")
		} else {
			f.line("        java.io.ByteArrayOutputStream out = new java.io.ByteArrayOutputStream();")
			f.line("        OStream os = new OStream(new byte[512], 0, out::write);")
			f.line("        serialize(os);")
			f.line("        os.flush();")
			f.line("        return out.toByteArray();")
		}
		f.line("    }")
		// Streaming encode. `serialize` writes the fields and nothing else, so a
		// nested message can be written into an open frame; this is the entry
		// point for a caller who owns the stream, and it flushes the tail the
		// last write left in the buffer. With a FlushSink on `os` the buffer may
		// be smaller than the message.
		f.line("    /**")
		f.line("     * Encode into a stream the caller owns, then flush the tail.")
		f.line("     *")
		f.line("     * <p>With a {@code FlushSink} on {@code os} the buffer may be smaller")
		f.line("     * than the message: it is drained as it fills, so what bounds memory is")
		f.line("     * the buffer, not the message.")
		if canRefuse {
			f.line("     *")
			f.line("     * <p>A field past its schema bound makes {@link #serialize} throw; with")
			f.line("     * a sink, bytes of the fields before it may already have been drained.")
		}
		f.line("     */")
		f.line("    public void encodeTo(OStream os) throws IOException {")
		f.line("        serialize(os);")
		f.line("        os.flush();")
		f.line("    }")
		// Best-effort decode: kept for back-compat. feed() suspends without
		// throwing on a truncated message, so this cannot tell COMPLETE from
		// INCOMPLETE — prefer tryDecode when that verdict matters
		// (generator#105).
		// It declares what feed declares and catches nothing (generator#748):
		// since corelib-java#129 every refusal leaves feed as the checked
		// SofabException, so re-wrapping it could only hide the SofabError behind
		// a getCause(). The old `catch (Exception e)` swept up unchecked
		// throwables as well, which re-labelled a genuine bug as a decode failure.
		f.line("    /**")
		f.line("     * Decode a whole message into a fresh instance. This cannot tell")
		f.line("     * COMPLETE from INCOMPLETE -- {@code feed} suspends rather than throw")
		f.line("     * on truncated bytes; use {@link #tryDecode} when that verdict matters.")
		f.line("     *")
		f.line("     * @throws SofabException the bytes were refused; {@code e.error()} is the")
		f.line("     *         code (INVALID_MSG, LIMIT_EXCEEDED, ARGUMENT)")
		f.line("     */")
		f.line("    public static %s decode(byte[] data) throws SofabException {", name)
		f.line("        %s m = new %s();", name, name)
		f.line("        new IStream().feed(data, new %s(m));", vis)
		f.line("        return m;")
		f.line("    }")
		// Status-surfacing one-shot decode (MESSAGE_SPEC §7): fills the
		// caller-provided instance with the fields decoded so far and returns
		// the corelib's terminal DecodeStatus — COMPLETE at a clean field
		// boundary, INCOMPLETE when the bytes end inside a field or an open
		// sequence. Malformed input throws SofabException (INVALID) from feed;
		// the caller owns end-of-input and decides whether a trailing
		// INCOMPLETE is a truncation error.
		// `out` is caller-supplied and may carry a previous decode. Absence is the
		// encoding of an all-default field (MESSAGE_SPEC §2), and an absent field
		// fires no callback at all, so the destination is re-armed HERE — the last
		// point at which absence is still observable.
		f.line("    public static DecodeStatus tryDecode(byte[] data, %s out) throws SofabException {", name)
		f.line("        out.reset();")
		f.line("        IStream is = new IStream();")
		f.line("        return is.feed(data, new %s(out));", vis)
		f.line("    }")
		// Streaming decode (PLAN §5.6). The corelib's IStream is resumable, so
		// the only thing missing was a public handle on it: `decoder()` binds a
		// fresh destination and hands back an object whose feed() takes chunks
		// of any size. Mirrors the Rust backend's decoder()/feed()/finish().
		f.line("    /**")
		f.line("     * An incremental decoder for this message: hold it and feed chunks as")
		f.line("     * they arrive, instead of buffering the whole message first.")
		f.line("     */")
		f.line("    public static Decoder decoder() {")
		f.line("        return new Decoder();")
		f.line("    }")
		f.blank()
		g.emitDecoder(f, name, vis)
	}
	f.line("}")
	f.blank()

	if isMessage {
		g.emitVisitor(f, name, vis, fields)
	}
}

// emitDecoder writes the public incremental decoder: a handle on the corelib's
// resumable IStream plus the destination it fills. The corelib already suspends
// and resumes at any byte boundary (a field split across chunks is buffered in
// the IStream), so this class carries no parse state of its own -- it exists to
// make that reachable from outside the generated package, which a
// package-private Visitor was not (PLAN §5.6).
func (g *gen) emitDecoder(f *jfile, name, vis string) {
	f.line("    /**")
	f.line("     * Incremental decoder for {@link %s}: hold one and feed the message as", name)
	f.line("     * bytes arrive.")
	f.line("     *")
	f.line("     * <p>The wire format has no end marker at the top level -- a message ends")
	f.line("     * where its bytes end -- so a feed cannot report that the MESSAGE is")
	f.line("     * complete, only that the bytes handed in ended on a field boundary")
	f.line("     * ({@code COMPLETE}) or mid-field ({@code INCOMPLETE}). Neither is a")
	f.line("     * failure mid-stream; the caller's own framing decides when the input is")
	f.line("     * over, and {@link #finish()} then gives the verdict for the message as")
	f.line("     * a whole.")
	f.line("     */")
	f.line("    public static final class Decoder {")
	f.line("        private final %s m = new %s();", name, name)
	f.line("        private final IStream is = new IStream();")
	f.line("        private final %s v = new %s(m);", vis, vis)
	f.blank()
	f.line("        /**")
	f.line("         * Feed the next chunk, of any size. Returns {@code COMPLETE} if it")
	f.line("         * ended on a field boundary, {@code INCOMPLETE} if it ended mid-field")
	f.line("         * -- see the class docs: neither answers whether the MESSAGE is done.")
	f.line("         *")
	f.line("         * @throws SofabException the bytes are malformed (INVALID); terminal.")
	f.line("         */")
	f.line("        public DecodeStatus feed(byte[] chunk) throws SofabException {")
	f.line("            return feed(chunk, 0, chunk.length);")
	f.line("        }")
	f.blank()
	f.line("        /** As {@link #feed(byte[])}, over a slice of {@code chunk}. */")
	// No catch, and no remembered status. A refusal is terminal and the STREAM
	// latches it (CORELIB_PLAN §5.2 for malformed bytes, §6.3 for a receiver
	// limit), re-throwing the very code it was refused with from every later
	// call. IStream.feed catches BOTH carriers for exactly that -- the bare
	// SofabException and the UncheckedIOException a Visitor's guard arrives in --
	// so the two arms that used to live here could only restate what it already
	// held, and flattened LIMIT_EXCEEDED into an INCOMPLETE that says something
	// untrue about the wire. finish asks the stream instead; see below.
	f.line("        public DecodeStatus feed(byte[] chunk, int off, int len) throws SofabException {")
	f.line("            return is.feed(chunk, off, len, v);")
	f.line("        }")
	f.blank()
	f.line("        /** The destination, holding whatever has been decoded so far. */")
	f.line("        public %s message() { return m; }", name)
	f.blank()
	f.line("        /**")
	f.line("         * Take the decoded message once the caller's framing says the input is")
	f.line("         * over. Rejects a stream that ended mid-field rather than returning a")
	f.line("         * half-filled value; use {@link #message()} to read it anyway.")
	f.line("         *")
	f.line("         * <p>Ending mid-field is an {@code IllegalStateException} and not a")
	f.line("         * {@code SofabException} on purpose: an incomplete message is not a")
	f.line("         * malformed one. Nothing is wrong with the bytes -- the caller")
	f.line("         * declared end-of-input at a point they did not agree with.")
	f.line("         *")
	f.line("         * <p>A stream that was REFUSED is the other case, and it keeps the")
	f.line("         * refusal's own code: the rejection is terminal, so asking the stream")
	f.line("         * again re-throws {@code INVALID_MSG} or {@code LIMIT_EXCEEDED} as")
	f.line("         * itself. A decoder that rejected a message cannot hand one back.")
	f.line("         *")
	f.line("         * @throws IllegalStateException the message ended inside a field or an open sequence.")
	f.line("         * @throws SofabException the stream had already refused these bytes; terminal.")
	f.line("         */")
	f.line("        public %s finish() throws SofabException {", name)
	// One call answers both halves. If the stream refused, its terminal guard runs
	// before a byte is looked at and re-throws that refusal's own code -- so a
	// decoder that was refused cannot hand back a message, and the caller sees
	// LIMIT_EXCEEDED as itself. If it did not, the return value is the outcome for
	// everything fed so far, computed from the stream's own state at this field
	// boundary; an empty chunk moves that state nowhere.
	f.line("            // The stream latched any refusal and re-throws it here,")
	f.line("            // consuming no byte and driving no visitor callback;")
	f.line("            // otherwise this is the outcome for everything fed so far.")
	f.line("            DecodeStatus st = is.feed(new byte[0], 0, 0, v);")
	f.line("            if (st != DecodeStatus.COMPLETE) {")
	f.line("                throw new IllegalStateException(")
	f.line("                    \"%s: stream ended mid-field (\" + st + \")\");", name)
	f.line("            }")
	f.line("            return m;")
	f.line("        }")
	f.line("    }")
}

// emitIsDefault writes `isDefault()`: the object's all-default predicate, and the
// exact negation of what serialize writes -- the object is default iff serialize would
// emit no child at all, evaluated per field and recursively, never as a byte image
// (MESSAGE_SPEC §2).
//
// Keep this in lockstep with emitMarshal: every arm below is written as the
// negation of that field's write guard, from the very same expressions, so the two
// cannot state different truth tables. A predicate that disagrees with the writer
// either omits a field that is on the wire or keeps one that is not.
//
// Package-private on purpose: it is an encoder-internal predicate, never part of
// the public message API.
func (g *gen) emitIsDefault(f *jfile, fields []*ir.Field) {
	f.line("    /** True when every field still equals its declared default, compared per field and recursively -- i.e. serialize would write nothing at all. */")
	f.line("    boolean isDefault() {")
	for _, fld := range fields {
		f.line("        if (%s) return false;", g.fieldWritesExpr(fld, "this."+javaIdent(fld.Name)))
	}
	f.line("        return true;")
	f.line("    }")
}

// fieldWritesExpr is the boolean expression "serialize would put this field on the
// wire", i.e. literally emitMarshal's write guard for the same field. isDefault is
// built from it rather than from a hand-written "equals its default" twin so that
// the two cannot state different truth tables: the object is default exactly when
// no arm below fires. acc is the expression holding the value: the field itself,
// or a union's option slot.
func (g *gen) fieldWritesExpr(fld *ir.Field, acc string) string {
	switch fld.Kind {
	case ir.KindBlob:
		// emitMarshal's two blob guards, verbatim.
		if def := g.javaDefaultValue(fld); def == "new byte[0]" || def == "Seq.EMPTY_BYTES" {
			return fmt.Sprintf("%s == null || %s.length != 0", acc, acc)
		}
		return fmt.Sprintf("!java.util.Arrays.equals(%s, %s)", acc, javaArrDefName(fld))
	case ir.KindStruct, ir.KindUnion:
		// Lazily framed, so the frame survives iff the nested serialize wrote a child
		// -- exactly "the nested object is not default". A null field marshals as a
		// fresh instance, whose fields are their declared defaults by construction,
		// so a null is never written.
		return fmt.Sprintf("%s != null && !%s.isDefault()", acc, acc)
	case ir.KindArray:
		return g.arrayWritesExpr(fld, acc)
	}
	// Scalar/string/enum/bitfield leaf: the writer's own omit condition.
	return g.javaOmitCond(fld, acc)
}

// arrayWritesExpr mirrors emitMarshalArray arm for arm: a native array is a leaf
// field compared whole against its declared default, and a wrapper array puts
// something on the wire iff it holds an element at all.
//
// A declared `maxcount: N` takes no part in either test. `maxcount` is a CAPACITY, never
// a length (MESSAGE_SPEC §3): it never reaches the wire, so the value is compared
// against the declared default exactly as written -- neither side padded to N --
// and against the empty collection when no default is declared. A count:N array is
// therefore default only when it is EMPTY; an all-zero N-element value is a
// length-N array, which differs from the empty one and stays on the wire.
func (g *gen) arrayWritesExpr(fld *ir.Field, acc string) string {
	if primitiveArrayElem(fld.Elem) {
		if _, ok := g.javaPrimArrayLiteral(fld); ok {
			return fmt.Sprintf("!java.util.Arrays.equals(%s, %s)", acc, javaArrDefName(fld))
		}
		return fmt.Sprintf("%s != null && %s.length != 0", acc, acc)
	}
	if nativeArrayElem(fld.Elem) { // boolean array (boxed List<Boolean>)
		if _, ok := g.javaNativeArrayLiteral(fld); ok {
			return fmt.Sprintf("!%s.equals(%s)", javaArrDefName(fld), acc)
		}
		return fmt.Sprintf("%s != null && !%s.isEmpty()", acc, acc)
	}
	// Wrapper array: the writer emits a child for every element it holds, because
	// the LAST element is written whatever its value (§2) -- so "no child is
	// written" is exactly "the array is empty", and the two cannot drift apart.
	return fmt.Sprintf("!%s.isEmpty()", elemListExpr(acc))
}

// emitReset writes `reset()`: every field back to its declared default, in place.
//
// It exists because MESSAGE_SPEC §2 made ABSENCE the encoding of an all-default
// sequence. The visitor's §7.4 clear (a wrapper array is replaced whole by a later
// occurrence) hangs off sequenceBegin/arrayBegin — a callback an omitted field
// never fires. Decoding into a REUSED destination therefore left the previous
// decode's elements standing, so the decoded array held data that was not in the
// message. Absence is only observable before the feed starts, so the reset has to
// happen there: tryDecode(data, out) calls out.reset() first, and the §7.4 clear
// stays exactly as it is for the re-opened-wrapper case it actually covers.
//
// "In place" is the point of a reuse API: a List is cleared (keeping its capacity)
// and a nested object is reset recursively rather than re-allocated, and a
// primitive array is refilled from the shared default when its length already
// matches. It is public so a caller who drives the Visitor directly — feeding
// chunks itself, with no tryDecode to hook — can re-arm a destination the same way
// (corelib-cpp exposes IStreamImpl::reset() for the same reason).
func (g *gen) emitReset(f *jfile, fields []*ir.Field) {
	f.line("    /** Restores every field to its declared default, in place; call before reusing an instance as a decode destination. */")
	f.line("    public void reset() {")
	for _, fld := range fields {
		g.emitResetField(f, fld)
	}
	f.line("    }")
}

func (g *gen) emitResetField(f *jfile, fld *ir.Field) {
	acc := "this." + javaIdent(fld.Name)
	switch fld.Kind {
	case ir.KindStruct, ir.KindUnion:
		// Recurse rather than re-allocate; a null field is materialized once.
		f.line("        if (%s == null) %s = new %s(); else %s.reset();", acc, acc, g.refType(fld.Ref), acc)
	case ir.KindArray:
		if primitiveArrayElem(fld.Elem) {
			// A declared default is copied back over the existing storage when the
			// length already matches, so the reuse path allocates nothing. An array
			// with no declared default is the shared zero-length constant, which is
			// exactly its field initializer.
			if _, ok := g.javaPrimArrayLiteral(fld); ok {
				d := javaArrDefName(fld)
				f.line("        if (%s != null && %s.length == %s.length) System.arraycopy(%s, 0, %s, 0, %s.length);", acc, acc, d, d, acc, d)
				f.line("        else %s = %s.clone();", acc, d)
				return
			}
			f.line("        %s = %s;", acc, emptyPrimConst(fld.Elem, fld.ElemRef))
			return
		}
		// List-backed: the boolean array (which may carry a materialized default) and
		// every wrapper sequence (whose declared per-element default is not
		// materialized, so the element defaults ARE its default — the same rule the
		// dropping closer relies on).
		f.line("        %s = Seq.reset(%s);", acc, acc)
		if nativeArrayElem(fld.Elem) {
			if _, ok := g.javaNativeArrayLiteral(fld); ok {
				f.line("        %s.addAll(%s);", acc, javaArrDefName(fld))
			}
		}
	default:
		// Scalar/string/blob leaf: assign the same literal the field initializer uses.
		f.line("        %s = %s;", acc, g.javaDefaultValue(fld))
	}
}

// emptyPrimConst is the shared zero-length primitive-array constant backing a
// dynamic (count-less, default-less) array field — the same value javaInit gives it.
func emptyPrimConst(elem ir.Kind, ref *ir.TypeRef) string {
	return emptyPrimFor(primArrayBase(elem, ref))
}

func (g *gen) emitMarshal(f *jfile, fld *ir.Field) {
	g.emitMarshalAt(f, "        ", fld, "this."+javaIdent(fld.Name), false)
}

// emitMarshalAt writes the field fld whose value is acc, at indent ind.
//
// forced is a union's held option other than default_id (MESSAGE_SPEC §4.2): it
// is written EVEN AT ITS OWN DEFAULT, because the receiver's fresh union holds
// default_id and absence would read back as that. So there is no ≠-default guard
// -- a scalar is written as its value, a string/blob/compact array in its
// explicit empty form -- and a struct, union or wrapper-array option is closed
// with the KEEPING end, so an option at its default still leaves a present,
// empty frame. Inside the option the ordinary per-field omission applies.
func (g *gen) emitMarshalAt(f *jfile, ind string, fld *ir.Field, acc string, forced bool) {
	var write string
	switch fld.Kind {
	case ir.KindU8, ir.KindU16, ir.KindU32, ir.KindU64, ir.KindBitfield:
		write = encodeWidthGuard(fld.Kind, fld.Ref, acc, fld.Name) + fmt.Sprintf("os.writeUnsigned(%d, %s);", fld.ID, acc)
	case ir.KindI8, ir.KindI16, ir.KindI32, ir.KindI64, ir.KindEnum:
		write = encodeWidthGuard(fld.Kind, fld.Ref, acc, fld.Name) + fmt.Sprintf("os.writeSigned(%d, %s);", fld.ID, acc)
	case ir.KindBool:
		write = fmt.Sprintf("os.writeBoolean(%d, %s);", fld.ID, acc)
	case ir.KindFP32:
		write = fmt.Sprintf("os.writeFp32(%d, %s);", fld.ID, acc)
	case ir.KindFP64:
		write = fmt.Sprintf("os.writeFp64(%d, %s);", fld.ID, acc)
	case ir.KindString:
		write = writeStringCall(fmt.Sprintf("%d", fld.ID), fmt.Sprintf("%s == null ? \"\" : %s", acc, acc), fld.HasMaxlen, fld.Maxlen)
	case ir.KindBlob:
		// A blob is a leaf: omit when equal to its default (empty when none).
		// With an empty default the content compare degenerates to a length
		// check, sparing an Arrays.equals against a fresh byte[0] per call.
		guard := ""
		if fld.HasMaxlen {
			guard = blobMaxlenGuard(acc, fld.Name, fld.Maxlen)
		}
		if forced {
			f.line("%s%sos.writeBlob(%d, %s == null ? Seq.EMPTY_BYTES : %s);", ind, guard, fld.ID, acc, acc)
			return
		}
		if def := g.javaDefaultValue(fld); def == "new byte[0]" || def == "Seq.EMPTY_BYTES" {
			f.line("%sif (%s == null || %s.length != 0) { %sos.writeBlob(%d, %s == null ? new byte[0] : %s); }", ind, acc, acc, guard, fld.ID, acc, acc)
			return
		}
		f.line("%sif (!Arrays.equals(%s, %s)) { %sos.writeBlob(%d, %s == null ? new byte[0] : %s); }", ind, acc, javaArrDefName(fld), guard, fld.ID, acc, acc)
		return
	case ir.KindStruct, ir.KindUnion:
		// MESSAGE_SPEC S2: the != default test is per field and a sequence-typed
		// field is no exception, so the frame is opened LAZILY -- the corelib holds
		// the header back until a child field actually appears. The nested serialize
		// omits every child that equals its default, so "no child was written" IS
		// "the object equals its declared default", evaluated per field and
		// recursively, with no byte image ever compared. An all-default nested
		// object is therefore dropped, not emitted as an empty wrapper.
		end := "os.writeSequenceEnd();"
		if forced {
			end = "os.writeSequenceEndKeep();"
		}
		f.line("%sos.writeSequenceBeginLazy(%d); (%s == null ? new %s() : %s).serialize(os); %s", ind, fld.ID, acc, g.refType(fld.Ref), acc, end)
		return
	case ir.KindArray:
		g.emitMarshalArray(f, ind, fld, acc, forced)
		return
	}
	if forced {
		f.line("%s%s", ind, write)
		return
	}
	// Scalar/string/enum/bitfield leaf: always omit when equal to the default;
	// sparse encoding is canonical (MESSAGE_SPEC S2) and the decoder reconstructs
	// the omitted field from its default.
	f.line("%sif (%s) { %s }", ind, g.javaOmitCond(fld, acc), write)
}

func (g *gen) emitMarshalArray(f *jfile, ind string, fld *ir.Field, acc string, forced bool) {
	if forced {
		// A union's held non-default option: no guard. A compact array is written
		// as its count even when that is 0 (an fp array keeps its fixlen_word), and
		// a wrapper array's frame survives empty through the keeping end.
		switch {
		case primitiveArrayElem(fld.Elem):
			v := fmt.Sprintf("(%s == null ? %s : %s)", acc, emptyPrimConst(fld.Elem, fld.ElemRef), acc)
			g.marshalArray(f, ind, fmt.Sprintf("%d", fld.ID), v, fld.Elem, fld.ElemRef, fld.ElemItems, fieldArrBound(fld), 0, "")
		case nativeArrayElem(fld.Elem): // boolean array (boxed List<Boolean>)
			g.marshalArray(f, ind, fmt.Sprintf("%d", fld.ID), elemListExpr(acc), fld.Elem, fld.ElemRef, fld.ElemItems, fieldArrBound(fld), 0, "")
		default:
			g.marshalArray(f, ind, fmt.Sprintf("%d", fld.ID), acc, fld.Elem, fld.ElemRef, fld.ElemItems, fieldArrBound(fld), 0, keepAlways)
		}
		return
	}
	// A native scalar array is a leaf field: omit it when equal to its default,
	// else when empty. A composite/dynamic-element array is a wrapper sequence:
	// opened lazily, closed with the dropping end at field level, so an empty one
	// is omitted rather than framed empty (MESSAGE_SPEC §2).
	//
	// A declared `maxcount: N` takes no part in either test. `maxcount` is a CAPACITY,
	// never a length (§3): it never reaches the wire, so the value is compared
	// against the declared default exactly as written -- neither side padded to N
	// -- and against the empty collection when no default is declared.
	if primitiveArrayElem(fld.Elem) {
		// Primitive array (long[]/float[]/double[]): omit when equal to its default
		// (Arrays.equals), else when empty; write straight to the OStream primitive
		// overload with no box/unbox temporary.
		if _, ok := g.javaPrimArrayLiteral(fld); ok {
			f.line("%sif (!java.util.Arrays.equals(%s, %s)) {", ind, acc, javaArrDefName(fld))
		} else {
			f.line("%sif (%s != null && %s.length != 0) {", ind, acc, acc)
		}
		g.marshalArray(f, ind+"    ", fmt.Sprintf("%d", fld.ID), acc, fld.Elem, fld.ElemRef, fld.ElemItems, fieldArrBound(fld), 0, "")
		f.line("%s}", ind)
		return
	}
	if nativeArrayElem(fld.Elem) { // boolean array (boxed List<Boolean>)
		if _, ok := g.javaNativeArrayLiteral(fld); ok {
			f.line("%sif (!%s.equals(%s)) {", ind, javaArrDefName(fld), acc)
		} else {
			f.line("%sif (%s != null && !%s.isEmpty()) {", ind, acc, acc)
		}
		g.marshalArray(f, ind+"    ", fmt.Sprintf("%d", fld.ID), acc, fld.Elem, fld.ElemRef, fld.ElemItems, fieldArrBound(fld), 0, "")
		f.line("%s}", ind)
		return
	}
	// The field-level wrapper frame is dropped when no element is written, and
	// absence then reconstructs the field's default. That is correct because a
	// wrapper array's declared `default` is not materialized today (the generated
	// field initializer is the empty collection), so absent and explicitly-empty
	// denote the same value. If that gap is ever closed, this call needs a guard --
	// `if (value != default) { ... os.writeSequenceEndKeep(); }` -- so that a value
	// differing from a non-empty default still reaches the wire as the empty
	// wrapper, the only encoding of "explicitly empty" (MESSAGE_SPEC S2, S3).
	g.marshalArray(f, ind, fmt.Sprintf("%d", fld.ID), acc, fld.Elem, fld.ElemRef, fld.ElemItems, fieldArrBound(fld), 0, "")
}

// javaArrDefName is the static field holding a native array field's omit-compare
// default (issue #146).
func javaArrDefName(fld *ir.Field) string { return "_arrdef_" + fld.Name }

// javaArrayCompareDefault is the literal a field's value is compared against for
// whole-field omission, and ("", false) when the field has no materialized default
// (a dynamic array with no schema default, or a wrapper-sequence array, which is
// never whole-omitted). It is exactly the field initializer, so an untouched field
// always compares equal and is omitted.
//
// A `blob` with a non-empty default is included for the same reason a native array
// is: its guard is an Arrays.equals against a literal, and the literal is a fresh
// `new byte[]{...}` unless it is hoisted -- one allocation per serialize() call, on
// a comparison that only ever READS it.
func (g *gen) javaArrayCompareDefault(fld *ir.Field) (string, bool) {
	if fld.Kind == ir.KindBlob {
		def := g.javaDefaultValue(fld)
		if def == "new byte[0]" || def == "Seq.EMPTY_BYTES" {
			// The empty default degenerates to a length check; nothing to hoist.
			return "", false
		}
		return def, true
	}
	if fld.Kind != ir.KindArray {
		return "", false
	}
	if primitiveArrayElem(fld.Elem) {
		return g.javaPrimArrayLiteral(fld)
	}
	if nativeArrayElem(fld.Elem) {
		return g.javaNativeArrayLiteral(fld)
	}
	return "", false
}

// elemListExpr is the list a WRAPPER array's serialize loop runs over, and the very
// same expression its all-default predicate tests: the value as written, with only
// a null absorbed to the empty list.
//
// Nothing is narrowed here and nothing may be. The wire count IS a compact array's
// length and the highest wrapper id IS its last index (MESSAGE_SPEC §3/§5.1), so
// dropping a trailing default element would not merely re-shape the bytes, it
// would SHORTEN the value -- with or without a declared `maxcount: N`, which is a
// capacity and can never restore an elided tail. What the interior may drop is
// decided per element inside the loop (see lastElemExpr), never over the whole
// array.
func elemListExpr(val string) string { return "Seq.orEmpty(" + val + ")" }

// lastElemExpr is the "this element is the array's last" test, at loop position iv
// over the list lv.
//
// It is the whole of the positional half of MESSAGE_SPEC §2's element rule. A
// wrapper array carries no length field: its decoded length is *highest present
// id + 1* (§5.1), so the element at the highest index is the only one whose
// PRESENCE carries the length, and nothing that carries the length may be elided.
// Everything before it may be: an interior element equal to the element default is
// indistinguishable from an absent one, because the decoder restores an absent id
// from that same default. Hence: interior sparse, last always written.
//
// A declared `maxcount: N` changes nothing here. N is a capacity, not a length (§3),
// so it can never restore an elided tail -- the same test applies with or without
// one. And the test is read off the position in the VALUE, at run time; the schema
// cannot answer it.
func lastElemExpr(iv, lv string) string {
	return fmt.Sprintf("%s == %s.size() - 1", iv, lv)
}

// keepAlways is the seqEndStmt condition of a frame that survives empty
// unconditionally.
const keepAlways = "always"

// seqEndStmt closes a lazily-opened wrapper sequence, choosing between the two
// closers the corelib offers. Every sequence is opened LAZILY (the corelib holds
// the header back until a child is written), so the closer alone decides whether a
// contentless one survives: writeSequenceEnd drops it, writeSequenceEndKeep forces
// the empty frame out.
//
// keepIf is the condition under which an empty frame must survive:
//   - "" -- never. A sequence-typed FIELD (a struct/union field, an array
//     wrapper): an all-default one is omitted and absence reconstructs it (§2).
//   - a lastElemExpr -- a sequence-form array ELEMENT, kept only at the array's
//     last index. In the interior it is dropped and leaves an id GAP, which is what
//     makes an all-default element sparse like any other default value.
//   - keepAlways -- always. A union's held wrapper-array option other than
//     default_id (MESSAGE_SPEC §4.2): its presence is what selects it.
func seqEndStmt(keepIf string) string {
	switch keepIf {
	case "":
		return "os.writeSequenceEnd();"
	case keepAlways:
		return "os.writeSequenceEndKeep();"
	}
	return fmt.Sprintf("if (%s) os.writeSequenceEndKeep(); else os.writeSequenceEnd();", keepIf)
}

// elemLoopList declares the local the serialize element loop runs over and returns
// its name. The local exists for two reasons: Java re-evaluates a for-condition on
// every iteration (Go's `range` evaluates its operand once), and the last-element
// test must measure the very list the loop indexes.
func (g *gen) elemLoopList(f *jfile, ind, val string, elem ir.Kind, ref *ir.TypeRef, items *ir.ArrayElem) string {
	name := fmt.Sprintf("_t%d", g.tmpN)
	g.tmpN++
	f.line("%sList<%s> %s = %s;", ind, g.javaArrayElemType(elem, ref, items), name, elemListExpr(val))
	return name
}

// marshalArray writes the array val as field idExpr. Numeric/enum/boolean/
// bitfield elements use the native array wire type (enum->signed, bool/bitfield->
// unsigned); string/blob/struct/union/array elements lower to a wrapper sequence
// whose child ids are the 0-based index (per MESSAGE_SPEC). Recurses for nested
// arrays, depth-suffixing loop vars to avoid collisions.
// Every numeric/fp element kind lowers to a PRIMITIVE array (primitiveArrayElem),
// so `val` at those arms is already the `byte[]`/`int[]`/`float[]` the OStream
// overload takes and nothing is boxed on the way out. `bool` is the one native
// element with no primitive overload of its own, and it is converted in its own
// arm.
//
// Every element the value holds is written -- no trailing run is elided, of either
// element kind, because the wire count IS the array's length (MESSAGE_SPEC §3) and
// the highest wrapper id IS its last index (§5.1). What the interior may drop is a
// value that is indistinguishable from absence, and only that.
//
// keepIf is the closer this call's own wrapper takes (see seqEndStmt); the native
// element kinds open no sequence and ignore it.
func (g *gen) marshalArray(f *jfile, ind, idExpr, val string, elem ir.Kind, ref *ir.TypeRef, items *ir.ArrayElem, b arrBound, depth int, keepIf string) {
	iv := fmt.Sprintf("_i%d", depth)
	// The capacity guard of a native array, on the value's own length: its
	// elements are held in the declared width's primitive (primArrayBase), so the
	// length is the only bound left to check. A wrapper array checks the list the
	// loop runs over, right after it is taken (lenGuard below).
	switch {
	case primitiveArrayElem(elem):
		if cg := b.countGuard(val + ".length"); cg != "" {
			f.line("%s%s", ind, cg)
		}
	case elem == ir.KindBool:
		if cg := b.countGuard(val + ".size()"); cg != "" {
			f.line("%s%s", ind, cg)
		}
	}
	lenGuard := func(lv string) {
		if cg := b.countGuard(lv + ".size()"); cg != "" {
			f.line("%s%s", ind, cg)
		}
	}
	switch elem {
	case ir.KindU8, ir.KindU16, ir.KindU32, ir.KindU64, ir.KindBitfield:
		f.line("%sos.writeArrayUnsigned(%s, %s);", ind, idExpr, val)
	case ir.KindI8, ir.KindI16, ir.KindI32, ir.KindI64, ir.KindEnum:
		f.line("%sos.writeArraySigned(%s, %s);", ind, idExpr, val)
	case ir.KindBool:
		f.line("%sos.writeArrayUnsigned(%s, %s);", ind, idExpr, "Seq.boolsToLongs("+val+")")
	case ir.KindFP32:
		f.line("%sos.writeArrayFp32(%s, %s);", ind, idExpr, val)
	case ir.KindFP64:
		f.line("%sos.writeArrayFp64(%s, %s);", ind, idExpr, val)
	case ir.KindString:
		// A string element is a leaf: in the array's INTERIOR it is omitted when it
		// equals the element default (empty), leaving an id gap the decoder restores
		// from that same default -- the ordinary sparse-field rule of MESSAGE_SPEC
		// §2, applied to an element. At the LAST index it is written whatever its
		// value: see lastElemExpr. A null element IS the element default, so it is
		// normalized to "" first, and at the last index written rather than skipped.
		ev := fmt.Sprintf("_e%d", depth)
		lv := g.elemLoopList(f, ind, val, elem, ref, items)
		lenGuard(lv)
		f.line("%sos.writeSequenceBeginLazy(%s);", ind, idExpr)
		f.line("%sfor (int %s = 0; %s < %s.size(); %s++) { String %s = %s.get(%s); if (%s == null) %s = \"\"; if (!%s.isEmpty() || %s) %s }", ind, iv, iv, lv, iv, ev, lv, iv, ev, ev, ev, lastElemExpr(iv, lv), writeStringCall(iv, ev, b.elemMaxHas, b.elemMax))
		f.line("%s%s", ind, seqEndStmt(keepIf))
	case ir.KindBlob:
		// A blob element is a leaf, exactly like the string element above.
		ev := fmt.Sprintf("_e%d", depth)
		lv := g.elemLoopList(f, ind, val, elem, ref, items)
		lenGuard(lv)
		guard := ""
		if b.elemMaxHas {
			guard = fmt.Sprintf("if (%s.length > %d) %s ", ev, b.elemMax, argThrowAt(b.name, b.rows, " element", fmt.Sprintf("blob length above schema maxlen %d", b.elemMax)))
		}
		f.line("%sos.writeSequenceBeginLazy(%s);", ind, idExpr)
		f.line("%sfor (int %s = 0; %s < %s.size(); %s++) { byte[] %s = %s.get(%s); if (%s == null) %s = Seq.EMPTY_BYTES; %sif (%s.length != 0 || %s) os.writeBlob(%s, %s); }", ind, iv, iv, lv, iv, ev, lv, iv, ev, ev, guard, ev, lastElemExpr(iv, lv), iv, ev)
		f.line("%s%s", ind, seqEndStmt(keepIf))
	case ir.KindStruct, ir.KindUnion:
		// A sequence-form element obeys the SAME rule as the leaf elements above --
		// one rule for both kinds -- and the lazily-held frame is where it is
		// applied. The nested serialize writes no child exactly when the element equals
		// its declared default, so the CLOSER alone decides: the dropping one in the
		// interior, where an all-default element vanishes into an id gap; the keeping
		// one at the last index, where it survives as an empty frame because that
		// presence is what fixes the array's length.
		lv := g.elemLoopList(f, ind, val, elem, ref, items)
		lenGuard(lv)
		f.line("%sos.writeSequenceBeginLazy(%s);", ind, idExpr)
		f.line("%sfor (int %s = 0; %s < %s.size(); %s++) { os.writeSequenceBeginLazy(%s); (%s.get(%s) == null ? new %s() : %s.get(%s)).serialize(os); %s }", ind, iv, iv, lv, iv, iv, lv, iv, g.refType(ref), lv, iv, seqEndStmt(lastElemExpr(iv, lv)))
		f.line("%s%s", ind, seqEndStmt(keepIf))
	case ir.KindArray:
		lv := g.elemLoopList(f, ind, val, elem, ref, items)
		lenGuard(lv)
		ev := fmt.Sprintf("_e%d", depth)
		f.line("%sos.writeSequenceBeginLazy(%s);", ind, idExpr)
		f.line("%sfor (int %s = 0; %s < %s.size(); %s++) {", ind, iv, iv, lv, iv)
		f.line("%s    %s %s = %s.get(%s);", ind, g.javaArrayElemType(elem, ref, items), ev, lv, iv)
		if primitiveArrayElem(items.Elem) {
			// A primitive row IS the OStream overload's argument: it goes to the wire
			// unboxed, with no conversion temporary. Otherwise as the boxed native
			// row below -- a single count-prefixed value with no frame of its own, so
			// the interior/last rule lands on the WRITE rather than on a closer.
			f.line("%s    if (%s == null) %s = %s;", ind, ev, ev, emptyPrimConst(items.Elem, items.ElemRef))
			f.line("%s    if (%s.length != 0 || %s) {", ind, ev, lastElemExpr(iv, lv))
			g.marshalArray(f, ind+"        ", iv, ev, items.Elem, items.ElemRef, items.ElemItems, b.inner(items, iv), depth+1, "")
			f.line("%s    }", ind)
		} else if nativeArrayElem(items.Elem) {
			// A native row is a single count-prefixed value with no frame of its own,
			// so the rule lands on the WRITE rather than on a closer: an interior row
			// equal to the element default (the empty row) is not written at all, and
			// the last row always is.
			f.line("%s    if (!%s.isEmpty() || %s) {", ind, ev, lastElemExpr(iv, lv))
			g.marshalArray(f, ind+"        ", iv, ev, items.Elem, items.ElemRef, items.ElemItems, b.inner(items, iv), depth+1, "")
			f.line("%s    }", ind)
		} else {
			// A wrapper row has its own frame, so it takes the closer instead -- the
			// same interior/last choice, expressed the same way as for a struct element
			// above.
			g.marshalArray(f, ind+"    ", iv, ev, items.Elem, items.ElemRef, items.ElemItems, b.inner(items, iv), depth+1, lastElemExpr(iv, lv))
		}
		f.line("%s}", ind)
		f.line("%s%s", ind, seqEndStmt(keepIf))
	}
}
