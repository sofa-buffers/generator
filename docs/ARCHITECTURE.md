# SofaBuffers Generator — Architecture & Requirements

> **Purpose of this document.** A complete, language-agnostic description of
> *what* the SofaBuffers code generator is and *how* it is structured —
> sufficient to **reimplement it from scratch in another language**. It specifies
> the contracts (input format, validation, IR, wire/corelib API, output) and the
> design decisions, not Go specifics. Where a contract is normatively defined
> elsewhere, this document points to it:
>
> - **Input definition format + validation rules** — `schema/README.md` and
>   `schema/sofabuffers-schema-v1.json` (authoritative; §4–§5 here summarise).
> - **Wire format** — the [SofaBuffers wire-format docs](https://github.com/sofa-buffers/documentation)
>   and any `corelib-*` repository (§9 here summarises the contract the generated
>   code targets).
> - **Config format** — `schema/sofabgen-config-schema.json` and `docs/generator/`.
>
> Status: all 11 language backends (C, C++, Rust, Go, Python, TypeScript, C#, Java,
> Kotlin, Zig, Dart)
> plus the non-code `docs` target (self-contained HTML reference page) are
> implemented and CI-green. Keep this file current — it is updated before
> every push to `main`.

---

## 1. Purpose, scope, and the firm boundary

The generator is a **definition → typed-wrapper compiler**. It reads a
SofaBuffers *message definition* (YAML/JSON), validates it, lowers it to a
language-neutral **Intermediate Representation (IR)**, and emits one idiomatic,
typed `encode`/`decode` type per object for a chosen target language.

**Firm boundary — the corelib owns the wire format.** The generator never
touches bytes: no varint encoding, byte order, framing, or field-skipping lives
in it. Generated code makes *typed calls* into a per-language runtime library
(the **corelib**) that implements the wire format (§9). Consequences:

- The entire core pipeline (parse → validate → IR) is wire-format- and
  language-independent.
- Cross-language interop is guaranteed by every corelib implementing the *same*
  wire format, verified by shared byte-exact vectors (§12) — not by the
  generator.
- A reimplementation must reproduce the **definition format**, the
  **validation**, the **IR semantics**, and the **typed calls each corelib
  expects** — but never a byte encoder.

**Fail closed.** Any parse, validation, or analysis error aborts with a clear,
located message, a non-zero exit, and **no output**. Invalid definitions are
never code-generated. All problems are reported at once.

### Design principles (the "why")

- **Per-target optimization mandate.** The generated wrapper must add *zero
  overhead* and steer each backend onto its corelib's fast/small path. There are
  really **two optimization axes**, and every backend sits on one: **minimal
  footprint** (the embedded targets — C, the C++ `c-cpp` wrapper, `no_std` Rust:
  optimize for code/RAM size, no heap) and **maximum speed / throughput**
  (everything else). "Max speed" (C++) and "high throughput" (Go/Python/Java/C#/
  TS) are the *same goal* at different ceilings — header-only C++20 can reach the
  metal (full inlining, zero-copy views, stack buffers), managed runtimes go as
  fast as their runtime allows (minimize allocations/boxing). This single mandate
  is *why* there are corelib options, multiple decode models, capability gating,
  and width-minimizing layout/writes.
- **The generator is a normal hosted program; only the *emitted* code carries
  target constraints.** The generator itself need not be `no_std`/embedded — it
  ships as a single, minimal-dependency, statically-linked, cross-compiled
  executable (Windows/Linux/macOS × x86/x86-64/ARM/ARM64). Only the Rust/C it
  *emits* is `no_std`/heap-free.
- **Hardest constraints first.** The IR and emitter were proven against the worst
  case (no-heap, no_std, static descriptors) before the throughput backends, so
  the IR carries everything the strictest target needs; the throughput languages
  then share an almost-identical `OStream`/`IStream`+Visitor shape and reuse it.
- **Closed for modification, open for extension.** The four patterns (§8) keep
  the core fixed while a new language is a new package — never a core edit.

---

## 2. System context

```
        definition file(s)  ─┐                         ┌─▶  generated source files
        (.yaml / .json)      │                         │    (one typed type per object;
                             ▼                         │     "sources" or full "project")
   config file ──▶ [ sofabgen generator ] ────────────┘
   (.yaml / .json)              │
                                └── targets one language per run (--lang)

   generated code ──calls──▶ corelib-<lang>  (owns the wire format; not produced here)
```

- **Inputs:** one definition file or a folder of them; a config file selecting
  the target and options; CLI flags (`--lang`, `--in`, `--out`, …).
- **Output:** for the selected language, either bare **sources** (the message
  types) or a buildable **project** (sources + build files + a JSON
  encode/decode harness).
- **External dependency at *runtime of the generated code*:** the corelib for
  that language. The generator itself has no runtime dependency on it.

### CLI surface (`cmd/sofabgen`)

| Flag | Meaning |
|---|---|
| `--config <file>` | Config file (carries all options; §7). |
| `--lang <target>` | Target backend (`c`, `cpp`, `rust`, `go`, `python`, `java`, `kotlin`, `csharp`, `typescript`, `zig`, `dart`, `docs`). |
| `--in <file\|dir>` | Definition input (overrides `generic.input_dir`). A directory is **one schema**: its definition files (`.yaml`/`.yml`/`.json`, not its subdirectories) are merged into one document, one IR is built, and each backend runs once (§3, "One input, one schema"). |
| `--out <dir>` | Output folder (overrides `generic.output_dir`). |
| `--print-defaults` | Print the effective resolved config for `--lang` and exit. |
| `--dump-ir` | Print the built IR as JSON and exit (no codegen) — the IR contract is observable/golden-tested. |
| `--version` | Print version and exit. |

---

## 3. The compilation pipeline

```
config (resolved: defaults → generic → per-target; --in/--out override paths)
   │
   ▼
[1] Parser     parse YAML/JSON, resolve $ref, HARD-GATE validate  → unresolved Document
[2] Model      lower validated doc → IR nodes, hoist inline types → ir.Schema (refs by key)
[3] Analysis   resolve shared-type graph + semantic checks, freeze → ir.Schema (refs resolved)
[4] IR         frozen, language-neutral Composite tree
══ Language Selection Point ══   ← the ONLY place a language is chosen
[5] Backend    Visitor(IR) + Builder                              → []File
[6] Formatter  deterministic formatting (inside the backend)      → source bytes
```

| # | Stage | Consumes | Produces |
|---|---|---|---|
| 1 | **Parser** | file bytes | `$ref`-resolved + **validated** unresolved `Document` |
| 2 | **Model** | validated `Document` | `ir.Schema` with unresolved `TypeRef`s + hoisted inline types |
| 3 | **Analysis** | `ir.Schema` | resolved shared-type graph + semantic checks; tree frozen |
| 4 | **IR** | — | the frozen Composite tree backends consume |
| 5 | **Backend** | frozen IR + effective config | `[]File` (path + bytes) |
| 6 | **Formatter** | builder output | deterministic source |

**One input, one schema.** A run builds exactly one IR and runs the backend
once, whether `--in` names a file or a directory — a backend's output is a
function of the whole schema (single-module targets write every message into
one `message.py` / `message.ts` / `Message.cs` / `src/message.rs` …, Go writes
one shared types file), so generating each file of a directory on its own into
one output would keep only the last. For a directory, stage [1] is
`parser.LoadDir`: every definition file is loaded (its cross-file refs inlined)
and validated **on its own**, so its errors are located in it exactly as in a
single-file run; then `parser.Merge` joins their messages and `$defs` into one
document under one namespace — naming rule 3 (§8) applied across files:

- the same definition reached from two files (a library file in the directory
  that a message file also imports) is one type — a definition's identity is its
  file and JSON pointer (`parser.Source`);
- two structurally identical definitions under one name and kind (deep-equal
  bodies, `$ref`s compared by pointer) are one type: generating it once loses
  nothing;
- two *different* definitions whose names fold to one — two `m` messages, a
  struct `P` and an enum `p`, a library's `P` and another file's imported `P` —
  are a located error naming both files and pointers. The directory is
  ambiguous: keeping either would silently give the other's users its layout.

Every `$defs` entry of every file enters the merged document, used by a message
or not — exactly what a single file's own unused `$defs` entry does (a backend
that emits only reachable types still does so). The merged document records
each element's file (`Document.Origins`), and the pipeline maps later
validation and model errors through `Document.Locate`, so they name the file
the user has to edit. A single-file input is unchanged, byte for byte.

**The language-independent core ends at stage [4].** A backend is selected only
after the IR is frozen, at the **Language Selection Point** — a registry lookup
by language key. Stages [1]–[4] know nothing about any target language.

**Two IR states.** The same Composite types carry two states: *post-Model*
(`TypeRef.Target == nil`, references by key only) and *post-Analysis* (every
`TypeRef.Target` points at the single shared `NamedType`, checks have run, tree
frozen). Backends only ever see the frozen post-Analysis state and must treat it
as immutable. The "freeze" is a **contract, not a mechanism** — nothing makes
the tree immutable at runtime; analysis itself performs exactly reference
resolution plus the nesting-depth check (§5).

---

## 4. Input contract: the definition format

Authoritative spec: **`schema/README.md`** (+ the JSON Schema). Summary:

A document has `version: 1` and at least one of `$defs` / `messages`. A message
has an optional `summary` and a required `payload` (its top-level **id scope**).
Every field requires **`id`** (0 … 2³¹−1) and **`type`**; common optional
metadata is `description` and `deprecated`. **`unit` is allowed only on the ten
numeric types** (`u8…u64`, `i8…i64`, `fp32`, `fp64`) — all other types reject
it; floats additionally allow `decimals` 0–15. An `array` field applies the same
rule to its **leaf element type** (the innermost element under nested arrays):
`unit` when the leaf is numeric, `decimals` when it is `fp32`/`fp64`, the value
describing each element. Both gates enforce it — the JSON Schema through the
recursive `numericLeafItems` / `floatLeafItems` definitions, the Go validator
through `checkArrayMetadata` — and the model reads both keys before its type
switch, so an array carries `Field.Unit` / `Field.Decimals` exactly like a scalar
and every backend's generic `(unit: …)` rendering applies unchanged. All identifiers match
`^[A-Za-z][A-Za-z0-9]*(_[A-Za-z0-9]+)*$` (no `__`, no trailing `_`), names in one
scope differ in more than case and underscores, and messages share one scope with
every `$defs` category — the three naming rules of §8, "Naming", which make every target's
identifiers distinct by construction; objects are **closed** (unknown keys are rejected).

**Field types and their declaration keys:**

| Category | Types / form | Key constraints |
|---|---|---|
| Unsigned int | `u8 u16 u32 u64` | optional `default` (range-checked; `u64` > 2⁵³ must be a quoted string) |
| Signed int | `i8 i16 i32 i64` | optional `default` (zig-zag on wire; `i64` past ±2⁵³ must be a quoted string) |
| Float | `fp32 fp64` | optional `default` (number), `decimals` 0–15 |
| Bool | `boolean` | optional `default` |
| String | `string` | optional `maxlen`, `default`; UTF-8 |
| Blob | `blob` | optional `maxlen` (caps **decoded** bytes), `default` is base64 |
| Enum | `type: enum` + `enum: {NAME: int \| {value,description}}` or `{$ref}` | values **signed 32-bit**, may be negative; `default` must be a declared value |
| Bitfield | `type: bitfield` + `bits: {FLAG: {pos 0–63, default?}}` or `{$ref}` | each `pos` unique |
| Array | `type: array` + `items: {type, count?, ...}` | element `type` ∈ numeric \| `string` \| `blob` \| `boolean` \| `enum` \| `bitfield` \| `struct` \| `union` \| `array` (composite/nested elements carry their own `fields`/`oneof`/`enum`/`bits`/`items`); `count` is **optional** — it is a **capacity**: the array may carry `0 .. count` elements and `count` never reaches the wire (§11 *`count` is a capacity*), so a `default` shorter than `count` stays that length and is **not** padded; without it the array is unbounded; `maxlen` only for string/blob elements |
| Struct | `type: struct` + `fields: {...}` or `{$ref}` | nested; **own id scope** |
| Union | `type: union` + `oneof: {...}` or `{$ref}`, optional `default_id` | holds **exactly one** option (MESSAGE_SPEC §4.2): a fresh union holds `default_id` at that option's own default; an omitted `default_id` means the option with the **lowest id**. `oneof` declares at least one option, and a `string`/`blob`/`array` option declares no non-empty `default`; **own id scope** (§11 *Tagged unions*) |

**Bounds and fixed-storage targets.** `maxlen` and array `count` are optional
at the schema level, but the fixed-storage backends (C, the C++ `c-cpp`
profile, Rust against `corelib: rs-no-std`, whatever `no_std` says) require every string/blob/array to be bounded so
storage can be sized at compile time — an unbounded field there is a generation
error (a `checkBounded` pass names the offending field before any code is
emitted). That holds in both C++ `c-cpp` storage modes: `allow_dynamic` chooses
the container a *bounded* field lives in, never whether a bound is required
(§9.3), and the `no_std` Rust profile follows the same rule. The pure `cpp`
profile also offers `allow_dynamic: false`, but there it is an optimisation
rather than a requirement: it applies per field wherever a bound exists and
leaves the rest dynamic, so it never turns an unbounded field into an error; the **C** target has
no such escape — the C
object model has no dynamic containers — so for C every string/blob needs a
`maxlen` and every array a `count`, unconditionally. Blob
`default` base64 tolerates embedded whitespace; numeric value-range semantics
beyond the declared width are left to the application.

**Id scopes.** `id` is the wire key a decoder uses to route/skip fields. Ids must
be unique **within each scope**, and **each struct/union opens a fresh scope**
(so nested ids never collide with the parent). The three scope kinds: a
message `payload`, a `struct`'s `fields`, a `union`'s `oneof`.

**Shared types (`$ref`).** A `{$ref: "#/$defs/<category>/<Name>"}` reuses a
definition from `$defs` so it becomes **one shared generated type** (inline
definitions duplicate). Cross-file refs `file.yaml#/$defs/...` are inlined at
load time and flattened transitively; **recursive refs are rejected** (a
recursive value member has no finite size).

Two `$ref` forms stand for something other than a type, and the model
(`builder.deref`) expands them in place while lowering:

- `payload: {$ref: "#/$defs/struct/Motor"}` — the message's payload **is** that
  struct's fields (same ids, units, defaults); the struct itself is still
  generated as its own type.
- `name: {$ref: "#/$defs/struct/Motor/enabled"}` — a field in any id scope is a
  copy of that field definition, **id included**, under the referencing key's
  name. A target that is itself a field `$ref` is followed; a cycle is refused.
  The usual per-scope id uniqueness is checked on the expanded fields.

Both are local-pointer forms; across files only the whole-definition
`file.yaml#/$defs/<category>/<Name>` form is accepted (so a cross-file payload
`$ref` works, a cross-file single-field `$ref` does not).

**A `$defs` entry may itself be a `$ref`** — an alias — and then declares the
members of the definition it names: a struct's or union's fields, and (since
generator#777) an enum's constants or a bitfield's flags. The alias stays its
own generated type with a copy of those members, which is what a struct alias
has always been. The enum and bitfield halves were built from the literal body
instead, so an alias became a type with one constant named `$ref` of value 0:
the Go backend refused its own output, and every other target sized the field
from that single value, so a declared constant decoded INVALID through the alias
while it was fine through the definition it aliases (§1's width rule reads the
declared constant set). `tests/matrix/corpus/defs/ref_aliases.yaml` carries all
four categories beside the definitions they alias.

**A `$ref` must name the category its site declares** (generator#776). The
`<category>` segment of the pointer is compared with what the site says it is —
a field's `type`, and `struct` for a whole payload or a `$defs` struct/union
entry whose body is a `$ref`, since both are id scopes of members:

```
#/messages/probe/payload/u/oneof: $ref "#/$defs/struct/Vec2" names a
$defs/struct, but the field is declared "union"
```

The check is in the **model** (`builder.checkRefCategory`) because that is the
only stage where both halves are visible: the validator runs on the
dereferenced tree (§3 \[1]), where a struct's field map and a union's option map
are the same shape, so `type: union` with a `$ref` to `$defs/struct/X` passed
every structural check and the model then keyed the shared type on the pointer
alone — the field silently took the TARGET's category. A struct writes every
non-default member where a union holds and writes exactly one option and is
omitted at its `default_id`'s default (MESSAGE_SPEC §2, §4.2), so the author got
a different wire contract on all eleven targets at once, with nothing said. The
enum↔bitfield and enum↔struct mismatches were already refused, but by their
body's shape failing in the validator rather than as the category error they
are; the model states the rule for all four categories in one place, and
`TestEnumBitfieldRefMismatchIsRefusedEarlier` pins which of the two guards each
mismatch meets.

An imported definition keeps its name and joins the importing document's one
namespace (§8, naming rule 3), and is identified by its file and pointer
(`internal/parser/external.go`). The same definition reached twice — directly
and through another file's definition — is imported once. A *different*
definition whose name folds to one already taken (a local message or `$defs`
entry, or a definition imported from another file) is a located error at the
importing `$ref`, naming the definition that holds the name and, if that one
was imported, the `$ref` it was imported for:

```
#/messages/m/payload/b/fields: $ref b.yaml#/$defs/struct/point: "point" is already
defined by a.yaml#/$defs/struct/point (imported for #/messages/m/payload/a/fields);
one schema has one namespace for messages and $defs — rename one
```

Two definitions from different files that are structurally identical (same
category and name, deep-equal bodies with `$ref`s compared by pointer) are one
type; a dependency that differs under one name is refused on its own import, so
"identical" covers the whole graph below. A local `$ref` inside an imported
definition names that definition's own file, and is followed there. An error
found later inside an imported definition (validation, model) is located in its
file (`lib/a.yaml#/$defs/struct/P/x`), not at a `#/$defs` pointer the user's
file does not have.

**How definition types lower onto the wire** (the generator must route these to
the corelib correctly — see §9): `struct`/`union` and *arrays of composite or
dynamic elements* (`string`/`blob`/`struct`/`union`/nested `array`) become
**sequences** — an array lowers to a **wrapper sequence** whose child ids are the
0-based element index (each opens a fresh id scope); arrays of numeric **and
`enum`/`boolean`/`bitfield`** elements become real **array** wire types
(`enum`→signed, `boolean`/`bitfield`→unsigned — value-converted, no new wire
form); `enum` becomes a **signed (zig-zag) varint** with a backing
width = smallest signed int covering its value range; `bitfield` becomes an
**unsigned varint** with a backing width = smallest unsigned int covering its
highest `pos`. Those two widths are what §1 **bounds the field by**: a wire value
outside the implied width is INVALID, and one inside it is valid even where the
schema names no constant for it or it sets an undeclared bit. A target MAY hold
the field wider than that — several do — and must then enforce the width as an
explicit check, because its storage will not (see the "Decode verdict"
subsection). `sequence` is a wire type only — there is no `sequence` keyword in
the definition language.

---

## 5. Validation contract (the hard gate)

Plain JSON-Schema (draft-07) validation is **not sufficient**; a conforming
validator must reproduce all of `schema/README.md` §Validation. Checklist:

1. **Structural** schema: types, per-width default ranges, closed objects,
   required `type`+`id`, identifier pattern.
2. **Dereference-then-validate, generate-from-unresolved**: resolve every `$ref`
   and validate the *resolved* tree (a dangling ref fails fast), but lower the
   *unresolved* document so a shared `$defs` type stays a single generated type.
3. **`$data` cross-field rules** (no stock validator runs these): string
   `default` length ≤ `maxlen`; array `default` length ≤ `items.count` (`count`
   is a **capacity**, not a length: it never reaches the wire and never adds an
   element, so a shorter `default` stands exactly as written — the array holds
   `0 .. count` elements and the wire count *is* its length, §11). All six custom keywords recurse into composite array
   elements (e.g. an array-of-struct element's fields get `uniqueIds`). Array
   `default` elements are additionally validated **per element** (type/range
   check, enum membership, and — for a
   `bitfield` element, the only place a bitfield default is written as a *number*
   rather than a set of per-flag booleans — a non-negative integer or quoted
   **decimal** string within the bitfield's **declared mask**, one bit per
   declared `pos`. That mask is a schema-AUTHORING bound and narrower than the
   wire one: §1 admits every value inside the width the highest declared `pos`
   implies, undeclared bits and all, while a `default` is what absence
   reconstructs (§2), so one carrying an undeclared bit would pin the field at a
   combination the schema gives no name to. Both the mask and the exact 64-bit top
   are generator-side — the mask is sibling-dependent and has gaps, so no
   `maximum` expresses it, and 2^64−1 is not representable as an IEEE-754 double —
   so the shipped JSON Schema states only the non-negative/decimal half;
   `schema/README.md` §8.1 has the full rule).
   A `u64`/`i64` element runs the **same** rule as a `u64`/`i64` *field* default,
   from the same helper (`int64Verdict`), so the two cannot drift: an integer, or
   a quoted **decimal** string for a value past the double-safe range, exact-range
   checked with a big integer, and for a `u64` no sign at all — `"-0"` is refused
   by *spelling*, because its value is zero and a value test would pass it
   (`schema/README.md` §8.2).
   The **decimal-point / exponent refusal** below is not a 64-bit rule: it guards
   every integer default in the schema — a `u8`…`i32` or `enum` field `default`
   and each of their array elements as well — from one helper
   (`integralFloatVerdict`), because the value is carried into the emitted source
   whatever its width and `1e+06` is not a literal a 32-bit member takes either
   (`schema/README.md` §8.3).
   All of the above applies only to an array whose element is **native**. An array
   whose `items.type` is lowered to a **wrapper sequence** — `string`, `blob`,
   `struct`, `union` or a nested `array`, the same five kinds the sequence-routing
   rule names — takes no `default` **at all**, empty sequence included. No backend
   emits an initializer for one: the member is constructed empty whatever the
   schema declares, and the serialize omission test compares it against empty
   rather than against the declared value, so only `docs` ever printed it. It is
   refused in `checkArrayField` (`wrapperArrayElem`) *and* in the shipped JSON
   Schema, which can express this one in stock keywords unlike §8.1–§8.3
   (`schema/README.md` §8.4). Consequently `checkArrayElem` has an arm for every
   native kind and none for those five; a parser test walks `arrayElem` and fails
   on any kind covered by neither, since a kind with no arm and no entry is
   precisely the hole this rule closed.
4. **Six custom keywords**:
   - `uniqueIds` — id unique in **every** scope (payload + each struct + each union).
   - `uniquePositions` — bitfield `pos` unique.
   - `defaultMatchesEnum` — enum `default` ∈ declared values (**presence** test, so `default: 0` is checked).
   - `defaultIdMatchesUnion` — union `default_id` matches an option id (presence test).
   - `blobDefaultLength` — base64-decode the blob `default`, compare **byte** length to `maxlen`.
   - `int64Range` — exact 64-bit range for `i64`/`u64` `default`, accepting an integer or a quoted **decimal** string, checked with a big-integer type. A number spelled with a decimal point or an exponent is refused even when its value is an exact integer: JSON cannot tell `1000000.0` from `1000000`, but YAML can, and the generator renders the float through the shortest decimal form, which becomes `1e+06` — a literal eight of the eleven targets reject (§8 of `schema/README.md`).
   - **Union options** (`checkUnionOptions`, not an Ajv keyword): `oneof` declares
     at least one option (a union holds exactly one), and an option of type
     `string`, `blob` or `array` declares no **non-empty** `default` (`""` and
     `[]` stay legal) — a held option other than `default_id` is always written
     (MESSAGE_SPEC §4.2/§6), so a non-empty default would be sent in full. Called
     from `checkUnionField` (which a union array element also reaches) and from the
     `union` branch of `validateDefs`, so a `$defs` violation is reported once at
     `#/$defs/…` and once per referencing site, never twice at one location
     (`schema/README.md` *Union options*).
5. **Enum values are signed 32-bit** (−2³¹ … 2³¹−1), values and `default` alike.
6. **Nesting-depth cap** (`ir.MaxSeqDepth = 255`, the wire `MAX_DEPTH`) and
   recursive-ref rejection. The cap counts the **sequences** a message opens,
   not struct levels: `ir.SeqDepth` is the one definition, shared by analysis
   and the Go, Dart and C backends (`<Msg>__MaxDepth` / `maxDepth` / the
   decoder's `dec[]` slots). A struct/union field opens 1 plus its deepest
   child; a native array (scalar/enum/bool/bitfield/float) 0; an array of
   string/blob 1 (the wrapper); an array of struct/union 2 (wrapper plus one
   sequence per element) plus the target's deepest child; an array of array 1
   per array level plus the innermost element's count (array of array of struct
   = 3). The error reports the real count and the field path. Because analysis
   rejects deeper schemas, the C decoder has at most 256 slots and its 8-bit
   depth counter cannot wrap.
   Recursive/dangling refs are rejected fail-fast during `$ref` resolution
   (stage [1]); the depth cap runs in the **analysis** stage ([3]) — both are
   pre-codegen hard gates.
7. **Fail closed** with `allErrors` (report every problem, sorted by location).

---

## 6. The Intermediate Representation (the backend data model)

The IR is the **frozen contract every backend consumes**. It is a Composite tree
traversed by the Visitor pattern — the four node types (`Schema`, `Message`,
`NamedType`, `Field`) implement `Accept`/`Children`/`NodeName`; enum consts,
bitfield flags, `TypeRef`, and `ArrayElem` are plain data, not nodes. A default
depth-first `Walk` helper exists alongside the Visitor. A reimplementation
needs equivalent data structures:

- **`Schema`** — the root: `Version`, an ordered list of `Message`, and the
  **shared named-type graph** `Named` (keyed by canonical name, e.g.
  `struct/Point`) with a deterministic `NamedOrder`.
- **`Message`** — `Name`, `Summary`, ordered `Fields`.
- **`NamedType`** — a shared `struct`/`union`/`enum`/`bitfield`: a `Category`,
  `Name`/`Key`, an optional `Summary`, an `Inline` flag (marks hoisted inline
  definitions), its schema `Path` and, for a split union, its `Variant` (both
  below and in §8, "Naming"), and one of `Fields` (struct/union), `Consts`
  (enum), `Flags` (bitfield). A `$defs` key is `<category>/<name>`; an inline
  key is its owner's key and the field name joined with `.` (`m.a`,
  `struct/P.f`), and an array field's inline element type takes the field's own
  key — the field declares no other inline type. `.` appears in no name, so keys
  are distinct by construction; they used to join with `_`, and `m.a_b` and
  `m_a.b` (or `$defs` struct `P`'s field `f` and a struct `P_f`) lowered to one
  key, one type silently replacing the other (generator#624). The model still
  refuses a key claimed twice (`model.Errors`, located at both elements) as an
  internal invariant. `Path` is what backends name a type after: its top-level
  name (the `$defs` name, or the message that declares it inline), then the
  field and option names down to the declaring site. A
  union's default option is a property of the **type**: `NamedType.DefaultID`
  is always set after analysis (the site's `default_id`, else the lowest option
  id), and `DefaultOption()` / `IsDefaultOption(f)` (`internal/ir/union.go`) are
  the only way a backend asks for it. Analysis (`bindUnionDefaults`) collects
  every union site — `Field.Ref`, `Field.ElemRef` and each nested
  `ArrayElem.ElemRef`, whose raw `default_id` the model carries on
  `TypeRef.DefaultID` — and a `$defs` union used with several distinct
  effective `default_id`s is **split** into one `NamedType` per id — keyed
  `<Key>~<option>`, with the original's `Name` and `Path` and the default
  option's name as `Variant` — registered at the original's `NamedOrder`
  position in ascending id order, with every site repointed; the variants share
  the original's `Fields`. Backends name a variant through `Variant` in the role
  channel (§8, "Naming"), which no schema name reaches, so a split never meets
  another type and is never refused. So a constructor, an
  array-of-union gap fill and an omission test all bake in the one default of
  their type. `Field.Default` on a union field is the raw schema `default_id`,
  kept for the `docs` target only.
- **`Field`** — `Name`, `ID`, `Kind`, metadata (`Description`/`Unit`/
  `Deprecated`), and kind-specific data: `Default` (typed per kind), `Maxlen`,
  `Decimals` (scalars/string/blob); `Elem`/`Count`/`ElemMax` (array) — the
  optional values `Maxlen`/`Count`/`ElemMax` each pair with a presence flag
  (`HasMaxlen`/`HasCount`/`ElemMaxHas`), since 0 is a valid value — plus
  `ElemRef` (composite element → shared `NamedType`) and `ElemItems` (recursive
  `ArrayElem`, array-of-array); `Ref` (composite → shared `NamedType`). A
  composite array element is hoisted to a shared `NamedType` exactly like a
  composite field, so backends resolve both the same way.
- **`Kind`** — the closed leaf/composite enum: `U8 U16 U32 U64 I8 I16 I32 I64
  FP32 FP64 Bool String Blob Array Enum Bitfield Struct Union` (plus a
  zero-value `Invalid` sentinel). Width per kind
  is intrinsic (1/2/4/8 bytes; enum/bitfield width derived from value range / max
  position) — see `internal/ir/layout.go` `AlignRank`.
- **`TypeRef`** — `{Key, Target, DefaultID}`; post-Analysis `Target` is always
  resolved. `DefaultID` is a union site's raw `default_id` (nil when omitted),
  consumed by analysis only — backends read `Target.DefaultID`.

**Determinism (required).** Model/analysis sort messages by name, fields by id
(name as tiebreak), enum consts by value, bitfield flags by pos. `NamedOrder`
is **registration order**, not key-sorted: `$defs` types in fixed category
order (struct → union → enum → bitfield), name-sorted within each category,
then inline-hoisted synthetics appended as encountered during lowering — still
fully deterministic. The IR — and therefore generated
output — is byte-stable, so golden-diff tests are meaningful. The IR is
observable via `--dump-ir` and locked by a golden snapshot.

---

## 7. Configuration model

`internal/config` loads YAML/JSON, **validates it against the embedded config
schema as a hard gate**, then resolves the **effective config per target** with
precedence **built-in default < `generic` < per-target**. Only `--in`/`--out`
override file paths from the CLI.

**The schema lists only honored keys.** Every key the config schema accepts is
consumed by the generator; the schema and the set of consumed keys are kept in
lockstep. (Planning-era reserved keys — `buffer`, `validation`, `naming`,
`file_layout`, `timestamp`, `timestamp_format`, `emit_deprecated`, and a batch
of per-target ones — validated but were never read; they have been pruned.)

**Generic options** (apply to every target; `generic:` block): `emit`
(built-in default `sources`), `namespace`, `input_dir`, `output_dir`,
`tool_banner`, `license`. `namespace` is deliberately *not* a generic default —
it is a per-language concern, so each backend supplies its own idiomatic
default (the unified base name `message`: C++ `message`, C# `Message`, Go/Java
package `message`, C `symbol_prefix` `message_`); set `generic.namespace` to
override.

**Per-target options** (`targets.<lang>:`), documented per language in
`docs/generator/<lang>.md`:

| Option | Targets | Effect |
|---|---|---|
| `corelib` | `cpp` (`cpp`\|`c-cpp`), `rust` (`rs`\|`rs-no-std`) | Selects which corelib the code targets (§9/§10). |
| `namespace` | cpp, csharp (also generic) | Wrapping namespace. |
| `package` | go, java, kotlin | Package name. |
| `module_path`, `go_version` | go | `go.mod` fields. |
| `symbol_prefix` | c | Prefix on generated C symbols. |
| `allow_dynamic` | cpp (both corelibs) | Storage for **bounded** fields: `true` = `std::string`/`std::vector`, `false` = inline `FixedString`/`FixedBytes`/`InlineVector`. Defaults `true` on `corelib: cpp`, `false` on `c-cpp`. On `c-cpp` bounds stay mandatory in both modes; on `cpp` an unbounded field simply keeps its dynamic container, so the switch applies per field and never fails a build (§9.3). |
| `allow_dynamic` | rust (both corelibs) | Storage for **bounded** fields: `true` = `String`/`Vec`, `false` = fixed-capacity `heapless::String<N>`/`heapless::Vec<T, N>`. Defaults `true` on `corelib: rs`, `false` on `rs-no-std` — the same corelib-keyed default the C++ switch carries. On `rs-no-std` bounds stay mandatory in both modes and become decode-path checks; on `rs` an unbounded field simply keeps its dynamic container, so the switch applies per field and never fails a build (§9.3). Selecting it on `rs` adds a `heapless` dependency to the generated crate. |
| `heapless` | rust | The heapless major (`"0.9"` default, `"0.8"`) of the generated crate's fixed-capacity containers, wherever it holds any (static storage, every `rs-no-std` crate). Project mode only moves `Cargo.toml` -- the crate's `heapless` dependency and the corelib feature with the matching `SeqVec` impl (`heapless` / `heapless09`); the generated source is identical for both (§9.5.6 *Two heapless majors*). `"0.9"` needs rustc 1.88, which its project-mode `Cargo.toml` declares as `rust-version`. A non-string or unknown value is a generation error. |
| `format` | docs (`html`) | Documentation output format of the non-code `docs` target; `html` is currently the only one. |
| `no_std` | rust | With `corelib: rs-no-std`, emit the `#![no_std]` crate profile (default `true`). |
| `max_message_size` | c, cpp, rust, go, java, kotlin, csharp, zig, dart, python, typescript | Ceiling on a message's encoded size (default 4096). Fills in for a message the schema cannot bound (emitted as `MAX_SIZE_LIMIT`); when set explicitly it is also a budget a computed worst case may not exceed (§9.6). |
| `emit` | all | `sources` vs `project`. |
| `license` (generic) | all | SPDX header id; default **none** (§11). |
| `tool_banner` (generic) | all | Tool name stamped in every generated file header (default `sofabgen`). |

A reimplementation should keep the config schema and the set of honored keys in
lockstep, and resolve with the same precedence.

---

## 8. Backend contract & code-generation model

A backend is a self-contained, additive plugin. The contract:

- **Interface**: `Lang() string` (the `--lang` key) and
  `Generate(schema, cfg) ([]File, error)` where `File = {Path, Content}`. The
  backend traverses the **read-only** frozen IR and returns files; it must never
  mutate the IR.
- **Optional capability — `Formatter`**: `Format(files, dir) (files, note, err)`.
  A target whose canonical formatter is an external *program* rather than a Go
  package implements it, and the **CLI** applies it between `Generate` and the
  writer (§12 item 10; today: rust → `rustfmt`, dart → `dart format`,
  python → `ruff format`, typescript → `prettier`). It is deliberately outside
  `Generate`, which stays a pure function of (IR, config) — the golden gate
  compares its bytes — so no
  backend's output depends on which tools the machine happens to have. A
  formatter that is not installed returns the files untouched plus a one-line
  note naming the reason: emitting code must never require the target toolchain.
  A formatter that runs and refuses is an error, because that means the emitter
  produced source the language cannot parse.
  **The pass never runs on its own.** sofabgen spawns no external tool unless
  the run asked for one: the `--format` switch (config key
  `generic.run_formatter`) selects `off` — the default, the capability is not
  called at all — `auto`, or `require`. The key is not called `format`: the docs
  target has a per-target option of that name (`format: html`), and
  `Config.Effective` merges `targets.<lang>` over `generic`, so a generic key
  reusing a per-target name is read as it in both directions. A generic key
  therefore may not take the name of any per-target one. §12 item 10 has the
  switch and why the default is off.
- **Registry / self-registration**: each backend registers itself by language
  key into a central registry at init; the CLI selects via `Lookup(lang)`.
  Duplicate registration panics at init (surfacing the first time a binary
  wiring both backends runs). The core imports the registry
  *interface* only, never a concrete backend — dependencies point inward.
- **Patterns**: **Visitor** over the IR for traversal; **Builder** for source
  construction (intent-level line/file builders, formatting separated from
  content — no ad-hoc string concatenation); **Strategy** for config-injected
  behaviour (corelib, namespace, omit, layout).
- **Emit modes** (`emit`): `sources` = just the message types; `project` = a
  buildable project (build files + an encode/decode **canonical-JSON harness**
  that the conformance tests drive).
  The harness is test scaffolding, not generated message code, and the §8
  "no silent static helpers" rule does not apply to its JSON front door. The Go
  and Rust harnesses carry a schema-independent block that maps the strings
  `"inf"`/`"-inf"` (how the shared vectors write an infinite float) onto a float
  position, because `encoding/json` and `serde_json` have no number for an
  infinity. It cannot live in `corelib-go` / `corelib-rs`: those libraries have
  no JSON layer (they never see JSON), and adding one only for a test harness
  would put test-only code into the library users ship. The Java harness's
  `Json.java` and the Kotlin and C# harness spellings are the same kind of code.
  A user building from `emit: sources` never receives it.
- **Determinism**: identical (definition, config) → byte-identical output.

### Generated-code principles (every backend follows these)

These shared rules keep the wrapper zero-overhead and the output interoperable —
a reimplementation should emit code that honors all of them:

- **Stay on the corelib's typed fast path.** Always call the dedicated typed
  writers/readers (`write_unsigned`, `write_fp32`, `write_array_*`, …); never
  touch the wire format from generated code (§1 firm boundary).
- **Emit fields in ascending id order** — deterministic output, and lets the
  decoder (and where applicable the encoder) dispatch optimally.
- **Use the closed public name set** (CORELIB_PLAN §6.1.1) — a generated type lands
  in the *user's* namespace, so the entry points are fixed and only the casing
  adapts: `encode()` / `decode(bytes)` / `try_decode(bytes)` for the one-shot
  convenience, `serialize(ostream)` / `deserialize(istream, …)` for the streaming
  pair the corelib drives, `encode_to(ostream)` for the streaming encode a caller
  drives, and `decoder()` → `feed(chunk)` / `finish()` for the streaming reader.
  No second spelling for either — no `serialize_to`, `to_bytes`, `from_bytes`,
  `decode_from`, `decode_into`, `marshal`/`unmarshal`. The `marshal`/`unmarshal`
  spelling is **gone family-wide** (generator#239 API pass), and so is
  TypeScript's `decodeFrom`/`decodeInto` pair (generator#384; with the cursor path
  itself withdrawn there is no intermediate step left to name — `decode(bytes)` runs
  the corelib's one-shot decode against the type's flat visitor, which is a module
  internal and not a member of the class). What is
  *still* not uniform is narrower and listed per backend in §10: `try_decode` is
  absent from C, Python and Zig.
  - **Caller-owned storage is a shape the set has no name for.** Every entry
    point above decides where the bytes live: `encode` allocates, `encode_to`
    drains into a stream the caller owns. A caller that owns the *buffer* —
    pooled, stack, or a DMA region — has neither, and reaches the corelib
    through its caller-buffer constructor plus `serialize` on most targets
    (`new OStream(new byte[n])`, `Encoder.over_buffer`). Where that dance cannot
    be spelled from outside the generated package, the backend gives it a name:
    C++ overloads `encodeTo(dst, cap, used)`, and Go — which has no overloading,
    and whose encoder options were unreachable — adds `EncodeInto(dst []byte)
    (int, error)` beside an exported `<Msg>__EncodeOptions()` (generator#747).
    These are the same *operation* as `encode_to`, not a second spelling of
    `encode`, and the rule they answer to is §5.1's: the destination is the
    caller's, the corelib allocates nothing, and a destination too short is
    `BufferFull` rather than a truncated message. (A refused `EncodeInto` writes
    no count and no image, but it does not leave `dst` untouched: the corelib
    encoder writes into the installed buffer and latches `BufferFull` when it
    runs out, so the bytes up to that point are undefined on return — the
    emitted doc comment says so.) The decoder handle of the same change deviates
    from the same closed set in the same way: §6.1.1 spells the streaming reader
    `decoder()`, but Go's handle is a *type*, `<Msg>__Decoder`, which takes the
    role channel's `T__` + role-word spelling, so the factory beside it has to be
    a second role word — `<Msg>__NewDecoder()`, after `<Msg>__New`. A
    single-underscore `<Msg>_Decoder` is not available for either: that is the
    *type* channel, where it is already the inline struct of a field named
    `decoder`.
  - **A caller-owned decode destination rides in `try_decode` too.** A receive
    loop that decodes into the message it already holds needs no new name:
    `try_decode` takes the destination as an argument, which is how C++ spells it
    (`try_decode(data, len, out)`, generator#744) and how Rust does on
    `corelib: rs` (`try_decode(data, &mut out) -> Result<(), DecodeError>`,
    generator#755), and how Go does in its role spelling
    (`<Msg>__TryDecode(data, out) error`, generator#756; Go had no `try_decode`,
    so no caller breaks, but the `Reset()` it rests on joins the struct/message
    member list, so a schema field `reset` regenerates as `Reset_`, the same kind
    of rename `EncodeInto` was in generator#747) -- `decode_into` stays on the
    forbidden list above, and so does a second push-decoder factory taking a
    destination (a `<Msg>__NewDecoderInto`): `TryDecode` already is the
    caller-owned-destination entry point §6.1.1 blesses, and a factory beside it
    would be a second spelling of the same operation. The Rust change breaks every `try_decode(data)` caller on that corelib, the same kind
    of break generator#673 was; corelib-rs-no-std keeps `try_decode(data) ->
    Result<Self, DecodeError>`, because the reuse behind the new signature costs
    flash there (§10 Rust row).
  - **The encode verdict rides in the entry point.** §6.1.1 blesses `try_decode`
    as the fallible twin of `decode`, and nothing of the kind for `encode` — so a
    `try_encode` would be exactly the second spelling the set is closed against.
    An encoder's report may therefore not be answered with "call something else":
    §5.1.2 names a one-shot helper that ignores it non-conformant, and the only
    place left to put it is the entry point's own signature. Rust changed
    `encode()`'s return for this (generator#673) and C++ changed both of its
    one-shot surfaces (generator#736, §9.6.1).
  - **`serialize` vs `encode_to`.** They are not two spellings of one thing.
    `serialize` writes *this object's fields and nothing else*, so a nested
    message can be written into a frame its parent already opened; it is the
    primitive the corelib and the parent both call. `encode_to` is the entry
    point for a caller who owns the stream: it serialises **and flushes the
    tail** the last write left in the buffer. Calling only `serialize` on a
    top-level message and forgetting the flush truncates the output, which is
    the whole reason the second name exists.
  - **A generated `feed(chunk)` is a handle on a *resumable* corelib decoder**
    and cannot be synthesised over one that is not, which is why the shape
    arrived backend by backend rather than at once. Every corelib is resumable
    today, and ten of the eleven backends emit a named handle on it — C's is
    `<msg>__decoder_init` / `<msg>__decoder_feed`; C++ is the one that emits
    none, its message exposing `deserialize` so a caller feeds corelib-cpp's own
    `IStreamObject<T>` directly, which is the same state machine `decode` uses
    two lines further down. So the clause this bullet used to carry ("where
    `feed()` is absent, the corelib is why") now describes no backend at all,
    and is kept here only as the reason the two late ones were late. Go and
    Python streamed **pull**-shaped (the caller supplies a reader, the corelib
    pulls) for as long as their corelibs did: Go had the
    encode half only until generator#312 added the reader entry point (today
    `<Msg>__DecodeFrom`), which drives corelib-go's `Decoder.FeedFrom` — a
    wrapper over `Feed`, so the reader path and the one-shot path are the same
    state machine (corelib-go#130, generator#403) — and grew the push half in
    generator#747: `<Msg>__NewDecoder()` returns a `<Msg>__Decoder` whose
    `Feed(chunk []byte) (sofab.Outcome, error)` is the corelib `Decoder.Feed`
    and nothing else, with `Message()` for the destination it fills. Python went
    the other way round: corelib-py retired its pull decoder outright, leaving
    `decoder(reassembly=…)` → `feed` as the one state machine `decode(data)`
    itself runs (§5.3.1, §10). **A missing `feed()` was never an excuse for an
    unbounded decode** while it lasted: §5.6 asks for the memory bound, not for a
    particular shape, and a reader-driven entry point delivers it. What the
    shapes are worth is that they cannot drift from each other: all four Go
    decode entry points are one `Feed` — only the way the bytes ARRIVE differs — which
    is what `tests/conformance/go/run.sh` pins by sweeping its whole fixture
    table through `streamdecode` and `pushdecode` alike, and TypeScript's
    generated `<Msg>__Decoder` drives corelib-ts's resumable `IStream` with the
    same flat visitor `decode(bytes)` uses. There is one implementation of every
    rule, which is what §5.3.1 is for.
- **Decode by `switch` on field id**, not an if-chain — compilers build a jump
  table; unknown ids fall through to the corelib's skip path, giving
  forward/backward compatibility for free.
- **A schema bound is checked in exactly one place: wherever it is decided
  earliest.** For every bound the corelib reader accepts as an argument — an
  array `count`, an element's declared width, a string/blob `maxlen` — that place
  is *inside the reader*, at the count or length word, before the payload. The
  reason is a verdict, not a saving: §5.2 makes INVALID dominate INCOMPLETE, and
  a check the generated code runs after the read cannot fire for a value the read
  never finished assembling, so it loses the verdict on exactly the truncated
  input the bound exists to reject (generator#216, #267).
  A second copy of that check at the call site is therefore **not** defense in
  depth — it is strictly later and strictly weaker than the one that already
  decided, and it is not free: re-walking every decoded string and every decoded
  array was 10% of the TypeScript decode (generator#339). Keep a call-site check
  only where the corelib has no argument to take the bound — on a visitor surface
  that is every bound, which is why `arrayBegin` / `fixlenBegin` exist and why the
  verdict is taken there rather than in the value callback behind it. What guards against a
  corelib that stops honouring an argument is the conformance suite, which
  exercises each reject and its truncated twin — not a duplicate branch on the
  hot path.
- **Resolve everything at generation time.** Field ids, type mappings, enum
  backing widths, array element kinds/counts, `maxlen` — all known statically, so
  bake them in as constants/literals; nothing is computed at runtime.
- **No reflection / no runtime schema** — all dispatch is concrete generated
  code. (The sole exception is C, which *deliberately* uses a static descriptor
  table for footprint.)
- **Static helpers belong in the corelib; generated code stays thin.** A corelib
  knows no schema — only what a call hands it, and it has no compile-time
  reference to any message. That is precisely why a *static* helper belongs
  there: one whose code has the **same shape for every schema**, with its schema
  dependence carried entirely by arguments and type parameters. A `count`,
  `maxlen`, element width or capacity is then a runtime value like any other.
  `sofab::StringSeq` / `sofab::MessageSeq` / `sofab::RowSeq`, `sofab.arrays.*`, corelib-ts's
  `PayloadAcc` / `StringSeq` / `BlobSeq` / `decodeUtf8` / `elementsEqual` / `fp32ArrayBitsEqual` /
  `fp64ArrayBitsEqual` and
  the `Seq.placeElem` / `reserveElem` / `checkIndex` / `reserveRow*` of
  corelib-java and corelib-kotlin-mp (`Seq.PlaceElem` / `ReserveElem` /
  `CheckIndex` / `ReserveRow` in corelib-cs, and `sofab::seq::place_elem` /
  `reserve_elem` / `reserve_row` / `check_index` in corelib-rs and
  corelib-rs-no-std) are the shape to copy — one collector in the corelib, the bounds passed per field; and
  `corelib-go/arrays.go` states the same test in its own file comment.
  Java is the cheapest version of the argument and the clearest: generics are
  **erased**, so `placeElem` has one body for every element type a schema can
  declare, where a monomorphising target pays for each. The bound that travels
  is one `Bound` carrying its number and its verdict — `Bound.schema(count)`
  (`INVALID`) or `Bound.receiver(cap)` (`LIMIT_EXCEEDED`) — the shape of Rust's
  `Bound::Schema`/`Bound::Cap` and Zig's comptime `Bound`, so Java emits no index
  compare of its own (§9.5.3). Kotlin's `Seq` twins take the schema `count` and
  the receiver cap as two arguments (`cap`, `rcap`, the first negative where the
  schema declares none), as TypeScript's collectors and Go's `Bounds`/`Caps` do,
  and emit none either (§9.5.4); C#'s `Seq` takes the same `cap`, `rcap` pair
  (§9.5.5).
  The generator emits only what has a **different shape per schema** — the field
  arms, the id routing, the per-field guards, the declared types, the
  sized-array descriptors of §11 — and what **names a generated symbol** (Go's
  `_isDefaulter` requires the generated `isDefault()`, so it stays). Reaching a
  generated type through a *type parameter* is not naming it.
  *Thin* means lines of logic, not lines of comment: a helper's rationale moves
  with it and is then written once in the corelib instead of re-emitted into
  every user's source tree.
  Three things override this, each **measured, never asserted** (§15): a move
  that costs `.text`/`.data` on a footprint target (`c`, `rs-no-std`, `c-cpp`); a
  move that costs instructions/op on a maxspeed target (the corelib boundary can
  defeat inlining); and output-buffer **allocation**, which CORELIB_PLAN §5.1
  assigns to the generated layer — the corelib may offer the mechanism, never the
  policy (`growingOStream` and `Encoder.encodeToBytes` allocate inside their
  corelibs and are therefore off-limits to generated code).
  **Never emitted silently.** When a backend change needs a helper of this kind,
  it does not quietly generate one. It says so — that the helper belongs in the
  corelib — and the helper goes there first, in its own file or namespace beside
  the family's existing ones, with its own tests; the backend then calls it. Where
  that corelib change is out of scope for the task at hand, the need is raised as
  an issue and named in the PR as a known gap, rather than shipped as generated
  code. An emitted helper is never a temporary shortcut: it lands in every user's
  source tree, the corelib's own test suite cannot reach it, and correcting it
  means every user regenerating. The test is mechanical — generate two schemas
  that differ in bounds, element types and field count; a block that is identical
  once literals, field names and element types are normalised is a static helper.
  generator#587 is the cleanup that followed from not applying it: five backends
  had re-emitted, per field, placement and bound logic their corelib either
  already held or should have. The aim is generated code a user can read — clean,
  small, and made only of what their schema says.
  **The literal `maxlen`/`count` guards stay generated, in every backend
  (generator#593, settled).** The rule above is not a direction of travel: §8
  keeps a call-site check wherever the corelib has no argument to take the bound,
  and a backend that keeps one owes a *measured* reason, not an argument. So every
  backend still emitting one was A/B-measured on `vehicle_telemetry` (Callgrind
  Ir/op, the same generated source with only the guard sites changed, every
  variant proved to still reject and to pass its conformance suite):
  | backend | best shape for handing the bound to the corelib | decode |
  |---|---|---|
  | rust `rs`, `rs-static` | `seq::check_len` | 0.00 % (binary identical) |
  | rust `rs-no-std`, `-dyn` | `seq::check_len` | 0.00 %, ROM −4 B / −16 B |
  | zig | counts on `FixedArray.reset`, lengths as the `arrays.exceedsLen` predicate | −0.11 % |
  | kotlin | lean `Seq.checkLength`/`checkCount`, refusal built out of line | −0.42 % |
  | typescript | the bound returned from `fixlenBegin`/`arrayBegin` into the corelib's header walk | −0.26 % |
  | go | `CheckLen` returning `error` | **+0.13 %** |
  | java | `PayloadAcc.check*Length` + `Seq.checkCount` | **+1.25 %** |
  | csharp | lean `CheckMaxlen`/`CheckCount`; every ride shape +0.24 % or worse | **+0.03 %** |
  | dart | `maxCount` on the array destination | **+0.32 %** |
  Four backends cost instructions outright, which §8's own override settles: the
  guard stays. The other five range from free to −0.42 % — and that is the whole
  case against moving them, because the price of collecting it is an API change in
  five corelib repos (`corelib-rs`, `-rs-no-std`, `-zig`, `-kotlin-mp`, `-ts`), one
  of them to a public `Visitor` signature, for a saving at or below the noise of a
  release. The number that would have justified it is not there, so the move was
  **dropped rather than deferred**: the guards are a per-schema field arm, the
  thing §8 tells the generator to emit, and this is the measured reason for
  keeping them, on record so the question is not reopened without a new number.
  What is left of the epic is the half that did pay: generator#594 deleted the
  *second*, unreachable copy of the same comparison.
  Two results generalise past the table. The **shape decides, not the language**:
  the same idea is free where it folds back to the literal compare (an inlined
  Rust/Zig helper, a Kotlin call whose refusal is built out of line) and costs
  where the call frame survives — an `error`-interface return, a message built
  inline, a bound loaded from a field. And on a **footprint** target there is no
  crossover to find: on Cortex-M0 the `bl` alone is already the size of the whole
  inline guard (4 B), so only shapes the compiler inlines back can compete, and
  `#[inline(never)]` costs +2.3…3.3 % ROM and +4.9…6.3 % decode.
  **One shape is excluded on correctness, at any price**: hanging the bound on
  the payload accumulator (Go's `Take`, Java/Kotlin's `acc.string`, C#'s
  `pay.String`, TypeScript's `PayloadAcc.take`). Those calls run only once the
  first payload byte arrives, so a message truncated immediately after an
  over-bound length word answers INCOMPLETE where §5.2 and CORELIB_PLAN §6.2.1
  require INVALID — reproduced on Go and Java. The verdict belongs at the
  length/count word whatever layer takes it.
  A helper that moves makes generated code require a corelib new enough to have
  it, and while SofaBuffers is `0.x` that needs no machinery: `API_VERSION` marks
  the *wire/API contract*, is 1 in every corelib, and is bumped only for a
  breaking contract change — so it cannot express "new enough to have
  `StringSeq`", and a floor built on it would never fire. An out-of-date corelib
  fails at compile time on the missing symbol, which is immediate and precise
  enough. Tracked as generator#345.
- **Pick the narrowest correct type** — map each integer to its exact width;
  enum → smallest *signed* backing, bitfield → smallest *unsigned* backing; avoid
  widening on the hot path (§11 natural-width writes).
- **Heap-free field storage is its own axis — offer it wherever the language can
  express it.** A schema bound (`maxlen`, `count`) is a *compile-time* size, so a
  target whose language can hold a bounded field inline — a fixed-capacity
  container, an inline array, a stack buffer — exposes that as an `allow_dynamic`
  switch instead of hard-wiring one representation. Four rules keep the axis
  honest, all of them already visible in the C++ and Rust backends:
  1. **It is orthogonal to the corelib/environment.** It selects storage, never
     wire format and never API: encode output is byte-identical in both modes and
     the corelib's typed reads take either destination. So the switch belongs on
     the **maxspeed** corelib as much as on the footprint one — a `corelib: rs`
     crate can hold its bounded fields in `heapless` while keeping serde and the
     ordinary std prelude (§10, Rust row).
  2. **The default is corelib-keyed, not global** — `false` where the profile is
     `footprint` (no heap to spare), `true` where it is `maxspeed` (allocate what
     the message carries, not its declared worst case).
  3. **It applies per field.** A bounded field goes inline, an unbounded one keeps
     its dynamic container, so enabling it never fails a build on a target that
     permits unbounded fields, and never demands a schema change (§9.3). Where the
     *profile* additionally makes bounds mandatory (`c-cpp`, `rs-no-std`) that is
     the profile's rule, not this switch's — it holds in both modes.
  4. **The container's capacity is not an enforcement path.** Exceeding a declared
     bound is a reject (`INVALID`, §7.1) in both modes; a fixed container must not
     silently truncate or drop where the dynamic one rejects.
  Where the language cannot express it the axis simply does not exist: Java, C#,
  Go, Dart, Python, TypeScript and Kotlin hold objects on the heap, and the
  reachable wins there are buffer *reuse* rather than inline storage (Java's
  `ThreadLocal byte[MAX_SIZE]`) and holding each value at its *declared* width
  rather than a widened one, which C# and Kotlin both do (§10). Where a target
  is statically bounded by construction it is not a switch but the only mode — C rejects unbounded fields
  outright and has no dynamic fallback to select (`generators/c/bounded.go`).
  Both of those are legitimate answers; what is not legitimate is leaving the
  question unstated, so `docs/generator/<lang>.md` says which case the target is.
  And the claim is **measured, not asserted**: a target carrying the switch
  carries a `tests/bench/rows.json` row for *each* side of it (§15) — `cpp` and
  `rust` each have four. Zig is the open case (generator#323): its `count: N`
  native arrays already lower to a stack `sofab.FixedArray(T, N)`, but bounded
  strings/blobs are still `[]const u8` views, so a schema whose every field is
  bounded still needs an allocator to decode.
- **Validate cheaply or not at all on the hot path** — bounds checks (`maxlen`,
  array `count`) are debug-only assertions, so release builds pay nothing.
  (There is no config knob for this today; a `validation` key existed in the
  schema but was never consumed and has been pruned.)
- **Escape reserved-word field names.** A schema field name may collide with a
  target-language keyword (`where`, `class`, `int`, …); the backend must make it a
  valid identifier. **Where the language has its own escape for a reserved word,
  that escape is used, always** (Rust `r#name`, C# `@name`, Kotlin `` `name` ``,
  Zig `@"name"`): it keeps the member spelled as the schema spells it. Only a
  language without one *mangles* with a trailing `_` (C/C++/Java/Python/Dart), and
  a language whose member position takes keywords as they are needs neither (Go
  exports/capitalises; TS accepts every keyword as a class member). A few
  words can't be escaped at all (Rust `self`/`Self`/`crate`/`super`; TS
  `constructor`, which a class body rejects in every spelling) and must be
  mangled. "Keyword" means whatever the member position rejects in a build the
  user may reasonably run, not only the current standard's list: C reserves the
  C23 keywords and the `<stdbool.h>` macros `bool`/`true`/`false`, which expand to
  a constant before C23. The **wire is unaffected** (keyed by id) and the **JSON name stays the
  original** — keep the raw name for JSON keys, and add a rename when the
  identifier was mangled (escapes like `r#`/`@` are serializer-transparent). The
  `keywords.yaml` corpus compiles a keyword-heavy schema in every backend to guard
  this (and any new backend); the C harness builds it once more as C23. Per-backend
  helpers: `cIdent`/`cppIdent`/`csIdent`/`dartIdent`/`javaIdent`/`ktIdent`/`pyIdent`/
  `rustIdent`/`tsIdent`/`zigIdent`. Kotlin carries a second rule beside
  the escape, and it generalises: a name colliding with a **generated member**
  (`encode`, `reset`, …) is *mangled*, because an escape answers the grammar and
  not another declaration.
- **One reserved-name list per language.** A keyword is only one way a name can
  be taken. A field must equally not take anything the generated class body
  already means by that spelling:
  - a member the class declares (C++ `encode()` — a redeclaration; Python
    `encode` — the attribute silently shadows the method);
  - a member it **inherits** (Go: the whole `sofab.Visitor` interface and what the
    embedded `sofab.StringCheck` promotes — a field hiding `SetStringCheck`
    compiles but silently drops the decode's UTF-8 policy; C#/TS/Dart: the
    `object`/`Object` members);
  - a name the class body **evaluates** at definition time (Python
    `classmethod`, `field`, `list`: a field bound earlier in the one class scope
    rebinds it);
  - an **outer name the body uses**, which a member of that spelling hides: a
    qualifier in an expression (Java/Kotlin/C# `Seq.x()`, `java.util.…`,
    `Long.MIN_VALUE` — JLS 6.4.2 obscuring and its Kotlin/C# equivalents), and in
    Dart every outer name at all, type annotations and the `sofab` import prefix
    included (a class member shadows it throughout the body); C: the object-like
    macros of the headers the code includes (`NULL`, `EOF`, `UINT8_MAX`, the C23
    `*_WIDTH` family, gnu17's `linux`/`unix`). C++: every macro, object-like and function-like, of the headers the generated
    code and its harness include, measured with `-dM -E` as the union over glibc and
    newlib (each with libstdc++), musl, MinGW and macOS (each with libc++, through
    `zig c++`), both corelibs, `c++20` and `gnu++20` — `TestHeaderMacrosAreListed`
    re-measures it wherever `g++`, `arm-none-eabi-g++`, `zig` and both corelibs are
    present and fails on a missing name, and the conformance suite compiles the
    collision schema for each of these platforms; plus every
    `SOFAB_*`/`SOFABGEN_*` name, escaped by prefix. Another C library (picolibc,
    the MSVC runtime) is covered only for the names it shares with them. The
    boundary is what the generated code **includes**: `<windows.h>` is a header the
    user brings, its 20,000+ macros include common words (`near`, `interface`,
    `ERROR`), and escaping them would rename members on every platform — so they
    are documented (`docs/generator/cpp.md`), not escaped.

  Each backend keeps these in **one list of its own**, `generators/<lang>/reserved.go`,
  read by the struct path and the union path alike; a union adds only the members
  it alone has. The list is per language and never shared: a shared list would be
  the union over every backend and rename, say, Python's `field` in all of them.
  Where the language has its own escape for a reserved word it is always used
  (Rust `r#`, C# `@`, Kotlin backticks, Zig `@"…"`); a clash with another
  *declaration* has no escape and takes a trailing `_`. A renamed member keeps the
  schema name as its JSON key (Rust `serde(rename)`, C# `[JsonPropertyName]`, the
  others spell JSON keys from the schema name anyway).

  Nothing a list cannot hold is refused any more (generator#624, "Naming"
  below). The naming rules make the old refusals unreachable — `int` + `int_`
  (no name ends with `_`), folded `a_b` + `aB` or `c` + `C` (no case twins) — and
  every member a backend *derives* from a name is spelled so it cannot meet a
  name the schema writes: C's length companion is `<member>__len`, union id
  constants and accessors carry a prefix or suffix a sibling option's own spelling
  cannot produce (C# `Id_A`/`Has_A`, Go `SetFoo_` for an option `set_foo`). Every
  such decision is made **by shape, from the name alone**: a field or option whose
  own spelling has a derived member's shape takes the escape, so the derived
  members keep their plain spelling whatever the siblings are, and adding a field
  or option never renames another one's members (TypeScript: a name ending in
  `Fp32Raw`, or in a union `has`/`mutable` followed by nothing, an upper-case
  letter or a digit; Dart: ending in `Fp32Bits`, for an option also in `Id` or
  shaped `has…`/`mutable…`, and every member starting upper-case; Zig: an option
  ending in `_id` or `Mut`; Rust: a getter ending in `_mut` or upper case ending
  in `_ID`). The one derived member that can land on an inherited one, TypeScript's
  `has<Opt>()` of `own_property`, is `hasOwnProperty__()`. Kotlin's JVM accessor
  clash (`isOpen` beside `open`, one `setOpen`) is resolved with `@set:JvmName` on
  the `is` property; that rename is the one place a sibling decides a spelling, and
  it is visible only to Java callers. A field spelled like its own class escapes
  the **class** (C# CS0542).

  **Names the decoder builds from schema paths** (Rust/Zig `_Loc` variants,
  Java/Kotlin frame names, C# location constants, TS scope constants) join the
  path with `_`, so each backend's `locChild` doubles an underscore *inside* a
  name: the path `a.b` is `Root_a_b`, a field `a_b` is `Root_a__b`. Without it the
  two were one name — a duplicate declaration in Rust/Zig/C#/TS, and in Java and
  Kotlin a **silent** misroute of `a_b`'s data into `a.b`.

  Every list is guarded twice. A **collision test** uses each listed name as a
  message field, a nested struct field and a union option, plus the path clash,
  and builds and round-trips the result against the real corelib — the generator
  exits 0 on broken output, so only building catches it. Where the backend's Go
  tests cannot reach the toolchain (npm, gradle, mvn, dotnet, dart, cargo, zig),
  the collision schema is a checked-in file the conformance suite builds
  (`tests/conformance/<lang>/reserved.{yaml,json}`), and `TestReservedSchemaFile`
  keeps it equal to what the list generates (`-update` regenerates it). For the
  languages whose class body resolves outer names (Java, Kotlin, C#, Dart), a
  **drift test** (`Test<Lang>NamesInScope`) generates the corpus, realworld set
  and example, reads the public class bodies, and requires every generated
  member and every outer name used there to be on the list — a backend that
  starts writing `Math.max(...)` fails it until the name is reserved.

  Type-level names — a message, a `$defs` type, an inline path, and a type
  spelled like a corelib, standard-library or harness name — follow the naming
  contract below; each backend's type-level escape list sits in the same
  `reserved.go` and is guarded by the same drift tests where the language has
  them.
- **Emit pure ASCII *that the generator authors*.** Every byte a backend writes
  on its own — banners, separators, Makefiles, READMEs, scaffolding — must be ASCII
  (`< 0x80`): use ASCII punctuation (`-`, not the em-dash `—`). `TestGeneratedOutputIsASCII`
  sweeps every backend over the corpus + example (whose descriptions are ASCII) in
  sources *and* project mode and fails on any non-ASCII byte. This is about
  generator-authored text — **user-supplied description text passes through
  verbatim**, including UTF-8 (see next).
- **Render all definition metadata as language-idiomatic doc comments.** Every
  metadata field the schema allows becomes a doc comment (or native annotation) in
  each language's documentation-generator format so Doxygen/rustdoc/godoc/Sphinx/
  TSDoc/Javadoc/docfx pick them up. The full set a backend must surface, on the
  matching generated symbol:
  - message `summary` → the generated type doc;
  - field `description` + `unit` → the field/member doc (`unit` appended as
    `(unit: …)`);
  - field `deprecated` → the language's **native deprecation marker** *and* a doc
    note, so both the compiler/IDE and the doc generator see it: `[[deprecated]]`
    (C++), `__attribute__((deprecated))` (C), `@Deprecated` + `@deprecated` (Java),
    `[Obsolete]` + note (C#), `#[deprecated]` (Rust), `@deprecated` TSDoc (TS), the
    godoc `Deprecated:` paragraph (Go), a Sphinx `.. deprecated::` directive
    (Python), a `/// Deprecated.` note (Zig). Because a deprecated field is still
    written/read by the generated encode/decode, the backends whose deprecation
    marker is compiler-enforced (C, C++, C#, Rust, Java, Kotlin) locally suppress
    the resulting self-use warning around the generated internal accesses
    (`#pragma GCC diagnostic`, `#pragma warning disable 612`,
    `#[allow(deprecated)]`, `@SuppressWarnings("deprecation")`,
    `@Suppress("DEPRECATION")`) so generated code stays warning-clean;
  - enum constant `description` and bitfield flag `description` (+ a
    `(default: true|false)` note from the flag's `default`) → a doc comment on each
    generated constant. C's bitfield FIELD stays a raw integer either way — §1 admits
    any value inside the declared width, named or not, so the field itself cannot
    narrow to a closed type — but each declared bit position gets a
    `#define <PREFIX>_<FLAG>` beside it (generator#606), the same relationship Go's
    typed consts, Kotlin's `const val`s and Java's holder-class `static final long`s
    (generator#758) already have with their own still-raw field, and Python's
    `IntEnum` / `IntFlag` classes beside an `int` field (generator#762). C's enum fields
    remain the one case with no symbol at all: they lower to a raw integer and
    carry only the field-level metadata above;
  - field **bounds** — an array's `count`, a string/blob's `maxlen`, and an array
    element's `maxlen` → a `Schema bound: …` line on the **field's own** doc. The
    bound is enforced in every target and used to be stated only in internal decode
    plumbing (the array collector, the visitor's cap parameter), which is not where
    a caller assigning to the field is looking; `count: N` then reads as "N
    elements" rather than as a capacity over a container that starts empty. The
    text is rendered by one shared helper (`internal/generator.BoundDoc`) and says
    the two things the type cannot: where the LENGTH starts, and that exceeding the
    bound is a rejection (`INVALID`) rather than a truncation. It is phrased per
    **storage**, which is a per-field property, not a per-target one:
    *dynamic* (the bound is nowhere in the type), *fixed* (a capacity-carrying
    container states it, the length still does not), and *companion* (C: the length
    is a second member, so the note names it — the one shape where forgetting it
    encodes a silently empty field). A field with no bound gets no note, so an
    unbounded schema's output is unchanged. The `docs` target renders the bound in
    its Type column (`u32[3]`, `string (maxlen 8)`) and puts the same statement in
    a legend under the field table instead.

  The doc syntaxes are language-idiomatic: Doxygen `/*! */` + trailing `/**<` (C),
  Doxygen + `///<` (C++), rustdoc `///` (Rust), godoc `//` (Go), class docstring +
  Sphinx `#:` (Python), TSDoc `/** */` (TS), Javadoc `/** */` (Java), XML
  `/// <summary>` (C#). The comment attaches immediately before (or trailing) the
  declaration so it lands inside the right namespace/package/module for the doc
  tool. **Generated comments carry only definition metadata** — never usage/example
  code, changelog history, internal issue/spec references, or other development
  notes. User text is passed through byte-for-byte (UTF-8 included); backends only
  neutralise comment-terminators (`*/` → `* /`) and XML-escape `&<>` (C#), and all
  generator-authored comment text is ASCII. `TestDescriptionsBecomeDocComments`
  (driven by the UTF-8 `testdata/descriptions.yaml`) verifies every backend emits
  the description/summary/unit text on a comment line with UTF-8 preserved and a
  deprecation marker for the deprecated field; `TestBoundsReachTheFieldDoc`
  (`testdata/bounds.yaml`) does the same for the bound note, and additionally
  pins that an unbounded field receives none; each backend's own unit test covers
  its enum-constant, flag, and native-annotation rendering (the `docs` target
  renders the same metadata as HTML-escaped page *content* instead, with `unit` and
  `deprecated` as their own column/badge; there only UTF-8 fidelity is checked).

### Naming: conflict-free identifiers

**Every schema the validator accepts generates in every target without a name
clash.** A backend never refuses a schema because two of its names collide, and
never emits two declarations of one name; the guarantee is structural, not a list
of checks. It rests on three pieces.

**1. Three naming rules** (`internal/parser`, the validator — so they bind every
target alike):

- a name matches `^[A-Za-z][A-Za-z0-9]*(_[A-Za-z0-9]+)*$` — no `__`, no trailing `_`;
- names in one scope (a payload, a struct, a union's options, an enum's constants,
  a bitfield's flags) have distinct **folds** (lowercased, `_` dropped): `foo_bar`
  and `fooBar`, or `x` and `X`, cannot be siblings;
- messages and every `$defs` category are **one** scope.

They exist because idiomatic identifiers are not injective: `foo_bar` and `fooBar`
are both `FooBar`, so no encoding can be idiomatic for both *and* keep them apart.
Tying the rule to the fold covers every case convention a target uses (Pascal,
camel, UPPER, lower) and case-insensitive filesystems. The same name in different
scopes stays legal — a field `a` in two messages, a message `m_a` beside a message
`m` with a field `a`. Measured against the 91 schemas (1890 names) in this repo,
only the reserved-name tests, which probe case twins on purpose, break a rule.

**2. Schema paths in the IR.** Every `NamedType` carries its `Path` — its
top-level name (a `$defs` name, or the message that declares it inline), then the
field and option names down to the declaring site — and a split union its
`Variant` (§6). An array field's inline element type takes the field's own path:
a field declares at most one inline type, so no `_elem` is needed. Graph keys join
with `.` and `~`, which no name contains, so they are distinct by construction.

**3. Channels.** Every identifier a backend emits is built from these, and each
channel's spellings are ones no other channel produces. `internal/naming` holds
the shared encodings; `TestEncodingsAreInjective` checks them over random
rule-abiding schemas.

| Channel | Spelling | Why nothing else produces it |
|---|---|---|
| **type** | `naming.TypeIdent(path)`: each segment `Pascal`, joined with `_` — `M_A` for the inline struct of field `a` in message `m`, `MA` for a message `m_a`, `Point` for a `$defs` struct `point` (no category prefix: rule 3) | `Pascal` never yields `_`, so the split at `_` recovers the segments, and each segment is unique in its scope |
| **child of a leaf** | enum constant, bitfield flag at namespace level: `T_` + `Pascal(name)` (Go `Color_Red`) | an enum or bitfield path has no child paths |
| **role** | a generated companion of type `T`: `T__` + a Pascal role word (`M__Decoder`, Go `M__New`, `M__MaxSize`); a split union variant: `T__Default` + `Pascal(Variant)` | a type identifier never contains `__`; each backend's role words are a fixed vocabulary in which no word starts with `Default` (the variant's) and none collides with another's prefix, so two roles never meet either |
| **private** | a name only generated code uses: `_` first (`_M__Visitor`, `_StreamDecoder`) — `_` + a type identifier + `__` + a role when it is per type | no schema name starts with `_` |
| **escape** | a type identifier equal to a name the module declares or uses unqualified (its fixed names, imports, language builtins and keywords): `T_` | a type identifier never ends with `_` |
| **member** | fields, methods, union accessors: the per-language lists and escapes of *One reserved-name list per language* above | one class scope; rule 2 removes the case twins those lists could not |
| **file** | per message or type: the type identifier (Java, Kotlin), the lowercased name (C, C++), or its fold (`naming.Lower`, Go — whose toolchain gives `_test` and `_<GOOS>` meaning); never a fixed generated file, a header the build includes, or a Windows device name (`naming.IsDeviceStem`: CON, PRN, AUX, NUL, COM0-9, LPT0-9 in any case and with any extension), which takes a spelling no other file of that backend can have (a trailing `_`: Go `con_.go`, C++ `con_.hpp`; Java/Kotlin escape the class, `Con_`). C and C++ add one fixed file for the `$defs` types, `sofab-defs.{h,c}` / `sofab-defs.hpp`: no schema name contains `-` | equal lowercase implies equal fold, which rule 2/3 forbid within a scope, so even a case-insensitive filesystem keeps them apart |

Two targets deviate where the language forbids a spelling:

- **C** keeps names verbatim (so segments contain `_`): a path is
  `naming.CPath` (segments joined with `___`), a role follows `__`, macros upper-case
  both — `message_m_t`, `message_m___a_t`, `message_m__init`, `message_m__decoder_t`,
  `MESSAGE_M__MAX_SIZE`, a flag `MESSAGE_M___FLAGS___ON`, a split variant
  `message_shape__default_pt_t`, a length companion `<member>__len`, files
  `<name>_sofab.{h,c}` (no header the build includes can be shadowed), the
  shared `$defs` files `sofab-defs.{h,c}` with the guard `MESSAGE__DEFS__H`
  (the prefix + `_defs`, which no name can follow the prefix with). A name
  has no `__`, so the run length of underscores tells a path (3) from a role (2)
  from a name (1). The guarantee assumes `symbol_prefix` starts with a letter.
- **C++** reserves identifiers containing `__`, so a namespace-level role there is
  `_` + a lower-case role word (`Shape_default_Pt`): a Pascal segment never starts
  with a lower-case letter. Everything else C++ generates per type is a member.
  The configured `namespace` is checked as configuration, not schema: a component
  that is not an identifier, is reserved to the implementation, a keyword, a
  macro, or one of the namespaces the code qualifies with (`std`, `sofab`,
  `sofabgen`) is a config error — inside `sofab` a message `OStream` would
  redefine the corelib's, and a component `std`/`sofab` further down would capture
  the qualified references. The first component is declared at global scope, so it
  is also refused when the included headers declare that name there (`printf`,
  `time`, `tm`): `generators/cpp/globals.go`, measured by compiling every identifier
  of the headers as a namespace on the same platforms as the macro list
  (`TestGlobalNamesAreListed`).

**Imports bound privately (Python).** A name the module imports is a name it
uses unqualified, so it would take the **escape** — and every name the corelib
line gains would then join the escape list, renaming a user type spelled like it
on a generator upgrade (generator#719: the encode refusal of #656 imported
`SofaArgumentError`, and a message `sofa_argument_error` became
`SofaArgumentError_`). Python binds every upper-case import in the **private**
channel instead — `from sofab import Decoder as _Decoder`, `from enum import
IntEnum as _IntEnum`, `from typing import ClassVar as _ClassVar` (dataclasses
still recognises the string annotation `_ClassVar[int]`: it resolves the name in
the module) — so its escape list (`pyTypeReserved`) is closed: the keywords and
the module's own public constants, never an import. Lower-case imports
(`reserve_elem`, `dataclass`, `field`) stay unaliased: no type identifier can
spell them, and a field spelled like one is the member list's business. A
module-global lookup costs the same under either name, so no hot path changes
(measured, `tests/bench/run.sh --rows python,python-native`, same corelib-py 255bdf6: Ir/op `python` encode 1068273 → 1068374 (+0.01 %), decode 1982946 → 1980446 (−0.13 %); `python-native` encode 111566 → 111568 (±0.00 %), decode 431755 → 432107 (+0.08 %)). The cost is that the module no longer re-exports sofab: a caller
reads `sofab.Status`, not `message.Status`. `TestTypeReservedCoversImports`
fails on any upper-case import bound under its own name, and
`TestImportedNamesAreFreeTypeNames` generates a type spelled like every name
the module can import and round-trips it on both engines.

Parameters and locals that share a scope with schema-derived members (C++
methods) are `_`-prefixed for the same reason, or — where every generated local
is a fixed lower-case word and every schema-derived declaration in reach starts
upper-case or carries a derived suffix (Zig) — provably out of reach.

**Tests.** `internal/naming` proves the encodings injective. The shared
`tests/conformance/lib/names.yaml` holds the type-level cases — every role word,
fixed name and imported or builtin name as a message, a `$defs` type and an
inline path, the path clashes (`m_a` beside `m.a`, `a.b_c` beside `a_b.c`, a
`$defs` type beside `struct_<name>`), the old split-variant spellings and the
Windows device names — and every conformance suite builds it against the real
corelib and round-trips `names.json`, because the generator exits 0 on broken
output and only building catches it. Each backend adds its own list's names on
top: as a checked-in collision schema (`tests/conformance/<lang>/reserved.{yaml,json}`,
kept equal to the lists by `TestReservedSchemaFile`) where its Go tests cannot
reach the toolchain, or in-process (C, Go, Python: `reserved_test.go`, Python's
`names_check.py`) where they can. Every backend also has a toolchain-free
`TestNamesSchemaDeclares…` that parses its generated `names.yaml` output and
requires each namespace-level declaration exactly once, and
`TestGeneratedFilesAreDistinct` fails when a target refuses the names schema,
writes two files that share a case-folded path, or names a file after a device.

**Rule 3 across files.** A cross-file `$ref` (§4, "Shared types") and a
directory input (§3, "One input, one schema") both join definitions from
several files into one namespace; both refuse two different definitions under
one fold with a located error naming both files, and keep one type for the same
or a structurally identical definition.

**One definition site per type (C, C++).** These two targets write a file per
message, and a header can only define what it holds. A `$defs` type — and
everything only it declares: its inline types, the element holders of its
array fields — is therefore defined in one shared file per run, never in the
message files: C `sofab-defs.h` + `sofab-defs.c` (typedefs, flag and option-id
macros, descriptors, each descriptor declared `extern` in the header for the
message descriptors that nest it), C++ `sofab-defs.hpp`. A message header holds
what the message declares inline and includes the shared header when its tree
reaches a `$defs` type. The split is by the first path segment (messages and
`$defs` are one scope), so it needs no usage count, and the files a schema
produces do not change when a second message starts using a type. The file name
is fixed, because a schema has no name of its own, so a second schema generated
into the same folder would replace the file under the first one's messages. The
CLI refuses that before it writes anything (`generator.CheckSharedFile`, for a
backend that implements `generator.SharedFile`): it looks for a generated file
that includes the shared one and is not part of the run. The shared
header is self-contained (a `$defs` type never uses a message's inline type)
and in dependency order (post-order per message, merged in message order); it
carries its own capability, API-version and id-width guards, over its own
objects. Footprint: the objects move between translation units and nothing is
added — no descriptor, function or table is duplicated or new. Measured
(`tests/bench/run.sh --rows c,cpp-c-cpp,cpp-c-cpp-dyn,cpp-cpp,cpp-cpp-static`,
same corelibs, before and after): `.text`/`.data`/`.bss` identical on every
arch of the three footprint rows (the bench schema reaches six `$defs` types);
Ir/op identical except `c` encode, 26068 → 26076 (+8, +0.03 %), from the
descriptors now sitting in another translation unit. A per-type file
(Java's layout) was the alternative: it needs no fixed name, but turns a C
build of a schema with N `$defs` structs into N more sources to list. The
`emit: project` harness includes every message header, so
`tests/matrix/corpus/defs/shared_defs.yaml` and `names.yaml` (every `$defs`
type in two messages) build the one-definition rule in every suite. The shared file has a fixed name, so one output directory holds one schema: several definition files belong in one run (`--in <dir>`, §3), not in several runs into the same directory.

**Adding a language is purely additive** — a new `generators/<lang>/` package + a
blank import + per-target schema keys + a `tests/conformance/<lang>/run.sh` + a CI job. No
edits to the core, IR, or message schema. See §14.

---

## 9. Wire-format & corelib API contract

This is the contract the generator targets: which **typed calls** it emits and
which **decode model** the generated code uses. The generator never encodes
bytes. The **byte-level wire format** (varint/zig-zag encoding, little-endian
order, FIXLEN length-subtype framing, the field header layout) is **not repeated
here** — it is normatively specified in the
[SofaBuffers wire-format documentation](https://github.com/sofa-buffers/documentation),
and each `corelib-*` README documents its own API surface. A generator
reimplementation needs §9.1–§9.4; a corelib port needs the wire-format docs.

### 9.1 Wire-type taxonomy (for routing)

The generator only needs the *mapping* from authoring types to the eight wire
types, to route each field to the right corelib call. Each field's header
carries the field `id` and a 3-bit wire type:

| Tag | Wire type | Authoring types routed to it |
|---|---|---|
| `0b000` | varint unsigned | `u8…u64`, `boolean`, `bitfield` |
| `0b001` | varint signed (zig-zag) | `i8…i64`, `enum` |
| `0b010` | fixed-length value | `fp32`, `fp64`, `string`, `blob` |
| `0b011` / `0b100` | array of unsigned / signed | numeric arrays |
| `0b101` | array of fixed-length | `fp32`/`fp64` arrays |
| `0b110` / `0b111` | sequence start / end | `struct`, `union`, arrays of string/blob |

`struct`/`union` and arrays of string/blob are routed through `sequence_begin …
sequence_end` (each opens a fresh id scope). Decoders route by id within the
current scope and **skip unknown fields** by wire type (forward/backward
compatibility). Full framing details: the wire-format docs above.

### 9.2 Encode API (OStream)

Encoding is **streaming**: an `OStream` writes into a caller buffer and invokes a
flush sink when full (so a message can exceed RAM). That property is only worth
anything if generated code *exposes* it, which is what `encode_to(ostream)` is
for — `encode()` is the same path with a buffer sized to hold the whole message
(`MAX_SIZE`, or the configured `max_message_size` ceiling when a field is
unbounded), so it is the convenience, not the capability. The generated
`serialize` writes each field in schema/id order via these operations (names per
corelib; canonical set):

`write_unsigned(id, v)` · `write_signed(id, v)` · `write_boolean(id, v)` ·
`write_fp32(id, v)` · `write_fp64(id, v)` · `write_string(id, s)` ·
`write_blob(id, ptr, len)` · `write_array_unsigned/signed(id, elems)` ·
`write_array_fp32/fp64(id, elems)` · `write_sequence_begin_lazy(id)` ·
`write_sequence_end()` · `write_sequence_end_keep()`.

**Sequence framing is lazy** (CORELIB_PLAN §6): `begin_lazy` holds the header back
until a field write proves the sequence non-default, `end` drops a frame that never
got content, `end_keep` forces it out for an array **element**. See *Lazy sequence
framing* in §11 for which closer goes where and why. The **C** backend does not use
this path at all — its descriptor decides omission per field before opening, so it
keeps the eager `sofab_ostream_write_sequence_begin`/`_end` pair.

Integers are written at their **natural width** (the varint output is
value-based, so the bytes are identical to a widened write; this lets
width-reduced corelib builds compile — §11).

### 9.3 Decode models

Decoding has **five families**; a backend picks the one its corelib exposes. All
route by `(scope, id)` and are forward-compatible (skip unknown ids).

1. **Flat visitor + location-stack** (Rust, C#, Java, Kotlin, Python, TypeScript, and
   the C++ `c-cpp` wrapper). The corelib drives a `Visitor` with flat callbacks; the generated
   visitor is a `(location, id)` state machine with a stack pushed/popped on
   sequence begin/end. Callbacks: `unsigned(id,v)`, `signed(id,v)`,
   `fp32/fp64(id,v)`, `string(id, total, offset, chunk)` and `blob(...)`
   (delivered in chunks; `total` is the full length), `array_begin(id, kind,
   count)` then element callbacks, `sequence_begin(id)`, `sequence_end()`. This
   is the **reusable template for any new flat-visitor corelib**.

   **Python is the same shape over a coarser corelib surface.** corelib-py's
   visitor delivers each array WHOLE (`on_unsigned_array(id, values)`) rather
   than element by element, so the generated visitor needs no `ai`/`askip`/
   `afill` element bookkeeping — it is the location stack and nothing else. It
   also needs no `_DEAD` location: `on_sequence_begin` returning `False` makes
   corelib-py skip the entire subtree, delivering nothing and firing no
   `on_sequence_end`, so the stack is only ever pushed for a scope the visitor
   entered. Every bound whose verdict must precede the payload moves to a header
   hook, and since generator#406 they are split by who owns the rule: the
   **schema's** `count:`/`maxlen:` is *declared* to the corelib in
   `on_schema_bound(field_id, n) -> int` and applied there (§9.5 below);
   `on_field` keeps the §7.3 tag test in front of it and the wrapper element
   index; `on_array_begin` keeps the declared element width, which the decoder
   applies per element.

   **Float arrays in runs (Rust `corelib: rs`, `Visitor::fp32_run`/`fp64_run`).**
   corelib-rs delivers the elements of a float array as slices of their wire
   bytes, as many at once as the chunk holds, and `sofab::arrays::append` adds a
   slice to the destination (`Vec` or `heapless::Vec`). On a little-endian host
   that is one block copy. The generated arm names the field's destination and
   nothing else; the count bound, the receiver cap and the §7.3 kind check stay in
   `array_begin`, which leaves `afill` at 0 for a refused or mistyped header. The
   trait's default passes each element on to `fp32()`/`fp64()`, so a visitor that
   uses a float kind only as a scalar overrides the run callback with an empty
   body. corelib-rs-no-std keeps the per-element delivery: one callback per kind
   is the smaller code. Integer elements stay per-element on both.

   **Float arrays in runs (Zig, `fp32Run`/`fp64Run`).** corelib-zig delivers the
   elements of a float array as slices of their wire bytes, as many at once as the
   chunk holds, to a visitor that declares the run callback. The generated arm
   names the field's destination and nothing else: `FixedArray.pushRun` for a
   counted field, `sofab.arrays.putRun` for a slice. The count bound, the receiver
   cap and the §7.3 kind check stay in `arrayBegin`. A slice is allocated by its
   first run, at exactly the announced count, and never shows an element that has
   not arrived, so it needs no zero fill. A message that uses a float kind only as
   a scalar declares the run callback with an empty body, because without it the
   corelib passes each element to `fp32()`/`fp64()`. The corelib finds the callbacks
   through `@hasDecl`, so an older one would silently decode every float array as
   empty; a `comptime` reference to `sofab.arrays.putRun` in the generated module
   turns that into a compile error. Integer elements stay per-element.

   A decode destination starts through `sofab.setDefaults(out)`, which is
   `out.* = .{}` without a pass over the unused capacity of large `FixedArray`
   fields. Without libc Zig clears those one byte at a time, about 1.4 µs for
   4000 bytes, against 0.05 µs to decode a short array.

   **Optional bulk element hand-off (Java and Kotlin, `Visitor.arrayBulk`/`arrayBulkEnd`).**
   A flat visitor pays its per-callback routing *per element*, which for a short
   integer array is the whole cost of decoding it. corelib-java therefore offers
   the destination once per array instead: right after `arrayBegin`, `arrayBulk(id,
   kind, count)` may return a `byte[]`, `short[]`, `int[]` or `long[]` of at least
   `count`, the decoder writes the elements straight into it (ZigZag already
   applied for a signed array) with no element callback at all, and
   `arrayBulkEnd(id, n)` closes the fill. Returning `null` — the default — decodes
   exactly as before, which is what makes it additive: generated code emits both
   the offer and the per-element arms, without `@Override`, so it compiles and runs
   against a corelib that predates the methods. Both write paths honour it, so a
   chunk boundary anywhere inside the array is invisible. **`count` is untrusted**
   (the wire's claim, bounded only by the format ceiling), so the offer is made
   only for arrays the schema already bounds with a `count: N`; an unbounded one
   keeps the capped-reservation, grow-as-you-go fill (#96). On both `java` and
   `kotlin` the offer covers **every** integer element, `enum` and `bitfield`
   included: those two are backed by the primitive whose width their declaration
   implies (MESSAGE_SPEC §1), so the destination states the declared width exactly
   as it does for a `u8`, and the corelib enforces it (generator#516; see
   "Decode verdict"). On `kotlin` the destination handed over is always the SIGNED
   array — an unsigned one is an inline class over it, so `asByteArray()` is a
   reinterpretation of the field's own storage — and the corelib takes the
   signedness from the array header's `ArrayKind`, not from the destination type.

   The offer covers **float arrays** too: an `array<fp32>` field hands over its
   `float[]` / `FloatArray`, an `array<fp64>` field its `double[]` / `DoubleArray`,
   and the corelib copies the payload in one go. There is no width to check, so
   nothing but the copy remains per element. The `fp32`/`fp64` element arms stay
   emitted for a corelib that offers integer arrays only. Both visitors also start
   with a scope stack of sixteen only for a message with a nested scope (one slot
   otherwise, growing if an unknown sequence nests), and a `java` one allocates the
   `PayloadAcc` only for a message with a string or blob.

   **The destination's width is a bound**, which is why the return type is
   `Object` rather than four overloads: handing back a narrower array than
   `long[]` says the elements are declared that wide, so a value that does not fit
   fails the decode with `INVALID_MSG` — zero-extended for an `UNSIGNED` array,
   sign-extended for a `SIGNED` one — and the decoder never truncates silently.
   That is what lets the §7.1 width check and the narrowing happen in the pass
   that decodes instead of a second one afterwards; four overloads would cost four
   virtual calls per array to find the one that is not null, which is more than
   the pass they save. It is also the one place a corelib judges a value against
   something the *consumer* supplied rather than against the format — a deliberate
   exception, paid for by the pass it removes, and the generated code keeps its
   own per-element guard for the path where the offer is declined. The same
   reasoning ports to any flat-visitor corelib; corelib-kotlin-mp is the second to
   take it, and there the hand-off costs nothing at all to arrange: Kotlin's
   unsigned arrays are inline classes over their signed peers, so the `asByteArray()`
   view a `UByteArray` field offers IS that field's backing array and there is no
   second pass to copy anything back. The remaining corelibs have not taken it.

   **Float arrays in blocks (Go, `Float32ArrayVisitor`/`Float64ArrayVisitor`).**
   A generated type with an fp32 or fp64 array implements `ArrayFloat32Dest(id)
   *[]float32` or its fp64 twin instead of the per-element callback. corelib-go
   asks once per array, right after `ArrayBegin` checked the count and opened the
   slice, and appends the elements in blocks, one copy per block on a
   little-endian host. The slice grows only by what arrived, so a truncated array
   reads as it did per element. Each such type asserts the interface, so a
   corelib-go without it fails to compile rather than dropping the elements. The
   matrix collectors do the same for a float row. Integer elements stay
   per-element: their declared width is checked in the generated arm.

   **Float arrays in one copy (C#, `IVisitor.Fp32Array`/`Fp64Array`).** corelib-cs
   asks for the destination of a float array right after `ArrayBegin`. The generated
   visitor returns the array `ArrayBegin` has just checked and sized, and the corelib
   copies the payload in one go, with no width to check. The element arms stay for a
   corelib without the hook and for matrix rows, whose destination is a `List<T>`. The
   visitor of a message without a nested scope starts with a scope stack of one slot,
   growing if an unknown sequence nests.

   String/blob
   callbacks take a **single-shot fast path** — when the whole payload arrives in
   one chunk (`offset == 0 && chunk_len >= total`) they build the value straight
   from the contiguous slice, keeping the byte accumulator only for split
   payloads. Reassembly carries no schema knowledge — `(total, offset, chunk)` in,
   the field's bytes out — so by §8 it belongs to the corelib rather than to every
   generated crate; both Rust ports have taken it (`sofab::PayloadAcc`, and
   `PayloadAcc<N>` on no_std, whose storage stays in the caller and whose overflow
   is `Error::BufferFull`), and the generator emits the call, not the buffer. **That accumulator is scratch, and what reaches a destination must
   be storage of its own.** It is one buffer per visitor, reused by the next
   split payload, while destinations keep what they are handed — wrapper-array
   elements outlive the callback that stored them. On a target where the
   destination holds a *view* rather than a copy (Zig `[]const u8`, a Rust
   `&[u8]`), handing out the accumulator therefore aliases every payload
   assembled earlier onto the newest, and growth reallocates the buffer out from
   under them, leaving a length that reads past the live bytes and — under an
   allocator that releases — a freed read. Copy out at completion; the borrow of
   a *whole-in-one-chunk* payload is unaffected, since those are disjoint regions
   of the caller's own buffer. Only Zig was ever exposed here (generator#293,
   Crucible F-0058 / codegen defect G-0036); a target whose string type owns its
   bytes copies at the store anyway.

   **On a resumable path, borrowing is not available at all for such a target.**
   The accumulator is only half the problem: a corelib that stitches an item
   straddling a chunk boundary into an internal carry buffer and parses out of it
   delivers that payload as a slice into *itself*, and the callback signature
   gives generated code no way to tell it from a slice into the caller's chunk.
   The next stitched item then overwrites it. So a view-storing target must copy
   **every** payload on the streaming path, not just the split ones, and can keep
   the borrow only on the contiguous path, where the corelib is handed one whole
   buffer and never stitches (generator#295). Both corelib-rs and corelib-zig
   carry this way; only Zig is exposed, because only its generated storage is a
   view. The cost is one copy per streamed payload, in exchange for a destination
   whose lifetime is independent of both the carry buffer and the fed chunk.

   **That independence is now the spec's rule, not just this design's
   (documentation#37 → documentation#38).** CORELIB_PLAN §6 states it normatively:
   a fed chunk is borrowed **only for the duration of the `feed` call** — once
   `feed` returns the caller may reuse, overwrite or free that memory, and the
   decoded message MUST NOT be affected. The one-shot `decode(buffer)` is exempt
   in the obvious way, since the caller supplies the whole buffer and keeps it
   alive across the call, which is exactly the split `own` already draws. §7.2
   item 4 adds the oracle that makes it checkable: scrub every chunk after `feed`
   returns and assert the decoded message is unchanged. Run against generated Zig
   at family tip — the only target that stores views — a `nested.str = "hello"`
   message fed out of a buffer the harness overwrites with `0xa5` immediately
   after each `feed` decodes to `"hello"` at chunk sizes 1, 2, 3, 5 and 16. **A
   new view-storing backend inherits this obligation**: borrow on the contiguous
   path, copy on the resumable one.

   Native arrays decode into a **length-carrying** member whose length is the
   wire count `M`, never the declared `count: N`: Java
   `byte[]/short[]/int[]/long[]/float[]/double[]` (`List<Boolean>` for a
   `boolean` array — Java widens *scalars* to `long`, not array elements), C#
   the exact declared width (`byte[]`/`short[]`/`uint[]`/`ulong[]`) — for an
   `enum` and a `bitfield` too, at the width their DECLARATION implies (§1), so
   an `array<enum>` over `{0,1,2,10}` is an `sbyte[]` exactly as an `array<i8>`
   is, and only the `boolean` array stays a `List<bool>` (its wire element is a
   `u8` and its member is not, so there is no shared width to put it in) — Rust
   `Vec<T>` or `heapless::Vec<T, N>`, C++ `std::vector<T>` or
   `sofab::InlineVector<T, N>`, Zig `sofab.FixedArray(T, N)`. Whether that
   destination is pre-sized to `M` and filled by index (Java, C#) or cleared at
   the array header and pushed into as the elements arrive (Rust, Zig, Go, and
   the C++ corelib's `readArray`, which sizes the destination to `M` itself) is a
   **per-target choice**; what §3 fixes is only that the member ends up exactly
   `M` long. A declared `count: N` picks the *capacity* — inline slots where the
   profile is heap-free — never the length; a **count-less** native array has no
   `N` to size inline storage with, so on a heap target it stays dynamic (C++
   `corelib: cpp` gives `std::vector<T>`, sized to the wire count on decode —
   never `std::array<T, 0>`, which would drop every element, #112), while the
   heap-free profiles (`c-cpp`, `rs-no-std`) **reject** it at generation rather
   than falling back to a heap container. The C++ `c-cpp` wrapper (the embedded target) goes
   further: it **always** uses fixed-capacity, heap-free containers
   (`docs/generator/cpp.md`) — bounded strings, blobs, and their wrapper-sequence
   arrays (plus struct/union/matrix sequences) decode into schema-sized inline
   storage (`sofab::FixedString<N>` / `sofab::FixedBytes<N>` /
   `sofab::InlineVector<T,N>`) instead of `std::string`/`std::vector`, removing
   message-path heap allocation (pure `corelib: cpp` keeps
   `std::string`/`std::vector`). This is a representation change only — the deferred
   flat-visitor decode model and the wire bytes are unchanged (inline storage is
   address-stable, so it is strictly safer under the deferred decoder). All three
   fixed containers live in the corelib-c-cpp wrapper (`sofab.hpp`) — the generator
   references them rather than emitting them — and are filled via the same
   `read_*` paths as their dynamic counterparts; genuinely
   unbounded fields (no `maxlen`/`count`) are rejected outright — in both storage
   modes, since one schema has to stay valid for every `c-cpp` target. What
   `allow_dynamic` changes is where a *bounded* field lives: `std::string` /
   `std::vector` sized to what the message carries, with the `maxlen`/`count`
   enforced as an explicit reject instead of as the container's capacity. Encode
   output is byte-identical between the two modes. **The same switch is available
   on `corelib: cpp`**, where it defaults the other way (`true`) and applies per
   field: bounded fields go inline, unbounded ones keep their dynamic container,
   so heap-free storage is reachable at maxspeed without the embedded profile's
   demand that every field be bounded. corelib-cpp's typed reads take either
   destination, so the generated decode is identical in both of its modes. **Rust `corelib: rs-no-std`
   (`no_std`, on by default) is the direct analog** (`docs/generator/rust.md`):
   bounded strings/blobs/sequence arrays lower to `heapless::String<N>` /
   `heapless::Vec<T,N>` (the `heapless` crate; the corelib stays storage-agnostic),
   `encode` fills a fixed `heapless::Vec<u8, MAX_SIZE>`, the location stack is a
   bounded `heapless::Vec` sized from the schema (sound only because *skipped*
   scopes are depth-counted rather than stacked — see "A skip must contain the
   whole subtree" below), `serde` is gated behind a cargo feature, and the crate
   root carries `#![no_std]` — same wire bytes, same `allow_dynamic` rule for
   unbounded fields (an `alloc` fallback). A binary can't be `no_std` on a hosted
   target, so the firmware artifact is the lib (`cargo build --lib
   --no-default-features`); the JSON harness bin is a separate `std` target.
2. **Push child-visitor** (Go, Dart). The generated object drives the corelib's
   visitor; `<Msg>__Decode` (Go) runs a zero-copy cursor over the in-memory buffer that
   calls a typed method per field
   (`Unsigned/Signed/Float32/Float64/String/Bytes`, `*Array` for native arrays
   delivered widened to 64-bit). Nested scopes descend via `BeginSequence(id)` /
   `onSequenceStart(id)`, which returns the child visitor: the nested object
   itself, or a small collector for a wrapper-sequence array
   (string/blob/struct/union/matrix elements). A no-op base supplies defaults so
   each type overrides only the callbacks it uses. **Go** — the generated struct
   *is* the `sofab.Visitor` (the corelib's no-op `sofab.VisitorBase`, embedded in
   every object), driven by **either** entry point: `sofab.AcceptBytes(buf, m)`
   for bytes the caller holds, or `sofab.NewDecoder(m).FeedFrom(r, scratch)` for
   an `io.Reader`, which feeds the decoder chunk by chunk so peak memory is the
   scratch buffer plus the largest single field rather than the wire image (§5.6,
   generator#312). Both are `Feed` on one resumable state machine, so they are
   **event-equivalent** by construction rather than by agreement — same
   callbacks, same verdicts at every byte boundary — which is why one emitted
   visitor serves both and neither can tell which is driving it.

   Since corelib-go#130 the codec **builds no aggregate** (§6.6.3), and that
   shapes what the generated visitor looks like. A `string`/`blob` arrives as
   `String(id, total, offset, chunk)` — one call per fed piece, the chunk a
   window into the caller's bytes — and is assembled by a `sofab.PayloadAcc` the
   object carries; one accumulator per object suffices, because a fixlen payload
   is contiguous on the wire and two of an object's fields can never be in flight
   at once. The object also embeds `sofab.StringCheck`, so the decode's own
   `WithStrictUTF8` policy reaches the destination's UTF-8 check (§6.4) instead of
   only the build tag. A native array arrives as `ArrayBegin(id, kind, count)`,
   one `Array*(id, index, v)` per element, `ArrayEnd(id)`: the destination is
   opened at the header (which is also what makes a repeated id REPLACE the array,
   §7.4) and each element is width-checked as it lands. Copying is still the rule
   — a decoded message owns its bytes and outlives the buffer it was decoded from
   (§9.6) — but it is now a copy out of the assembled payload rather than out of a
   value the codec built. **Dart** — a separate `_<Msg>__Visitor` class
   holds a reference to the object and a shared decode context;
   `sofab.Decoder.decode(data, visitor)`. Because Dart's corelib delivers a native
   array whole through a distinct `on*Array` callback (like Go, unlike the
   flat-visitor family that streams array elements through the scalar callbacks),
   an integer/fp array at a scalar id lands in a callback the id switch does not
   handle and skips **structurally** — no `askip` guard (§7.3). And because the
   Dart callbacks return `void`, the over-count/over-index/over-maxlen INVALID
   verdicts ride a **sticky `_inv` flag** the generated `tryDecode` converts to a
   terminal INVALID after the corelib returns (the Rust/Zig sticky-flag model);
   the receiver-side `max_dyn_*` limits are compared per field: in the same header
   hooks, one category over (`limitExceeded()`), for a scalar and a native array,
   and inside the corelib for a wrapper array's elements — the collectors take
   theirs beside the schema bound they are exclusive with. Every number is supplied
   by generated code, corelib-dart holding none (§9.5).
3. **Pull-parser** — *empty*. The generated `decode` used to loop
   `Decoder.Next()` → a field `{id, wire-type}`, switch on `id`, read the typed
   value and `Skip()` unknowns.

   **Python, TypeScript and Go all left this family in 2026-08**, when corelib-py,
   corelib-ts and corelib-go removed their pull APIs (CORELIB_PLAN §5.3.1, "the
   visitor is the only decode surface", now forbids a second one). All three moved
   to family 1 above. Go was the last, and its `Decoder.Accept` / `AcceptStream` /
   `NewDecoder(io.Reader)` went with it (corelib-go#130): the reader-driven entry
   point is a wrapper over the same `Feed`, not a surface of its own.
4. **Child-visitor** (pure C++ `corelib-cpp`). Nested objects decode via
   `sofab::read(is, child)` (a child `IStreamMessage`); scalars via
   `sofab::read(is, member)`.

   **The call goes through the `sofab::` helper layer, not through the stream's
   own members** (generator#404 / corelib-cpp#125). CORELIB_PLAN §6.6 forbids the
   codec growing a caller's destination from a wire number — "it moved the
   allocator call one type away, where a source-level audit no longer sees it" —
   so `IStreamImpl::read` / `readString` / `readBlob` / `readArray` now fill the
   room the destination already holds and refuse one too short with
   `InvalidArgument` (§6.3's third tier). The sizing moved into free functions
   beside them, `sofab::read(is, dst)` and friends, which size a growable
   destination for the announced value — clamped to what the bytes in hand could
   fill, and only once the tag (§7.3), the schema bound (§7.1) and the receiver
   cap (§6.2.1) admit the field, so neither a mistyped occurrence nor a hostile
   count reaches an allocator. **Generated code calls the free functions**; for a
   heap-free destination the sizing compiles away, so `allow_dynamic: false` pays
   nothing for going through them. The two-argument `is.read(dst, maxlen)`
   raw-blob copy is not part of this: it has no growable destination and keeps its
   member form.

   **The decoder is also resumable, which decides what a decode destination may
   be.** A field split across `feed` chunks is delivered once per chunk that
   carries part of it, with the same id, and each delivery continues where the
   last stopped — into the destination it was handed. So a generated arm must not
   reset its destination inside `deserialize` (that would throw away what earlier
   chunks delivered; `is.progress() == 0` is the guard if one is ever needed), and
   must not read into a **temporary** that dies with the call: a fresh temporary
   per delivery keeps only the last chunk's elements. That is what retired the two
   arms which used to convert through one — the same two the `c-cpp` leg had
   already had to change for its deferred decoder, so both C++ legs now emit the
   same shape:

   - a **boolean array**'s member element type is `std::uint8_t` on every `cpp`
     profile. `std::vector<bool>` could never have been a destination: it is the
     bit-packed specialisation and has no `data()`. The byte storage must not make
     the decode a `u8` one, though. CORELIB_PLAN §4.4 reads every non-zero element
     as `true`, normalizes it to `1`, and bounds no element by its width, while a
     `u8` read keeps `2`, and refuses (c-cpp) or silently masks to `false`
     (corelib-cpp) `256` (generator#581). So on both legs the member binds through
     `sofabgen::RawArray<Container, bool>`, the enum view below with `bool` as the
     element type. Each corelib's container-of-`bool` read (corelib-c-cpp#172,
     corelib-cpp#143) performs the §4.4 mapping and stores each element as a byte
     (the C store as a one-byte integer, corelib-cpp through an `unsigned char`
     lvalue), so the byte-backed member is a well-defined destination. A boolean
     **row** (`array<array<boolean>>`) takes the reader-based row collector
     (`sofab::RowSeq`, below) for the same reason, since `MessageSeq` would hand
     the `std::uint8_t` row to `is.read()` as a `u8` array. Encode writes the member as a `u8` array, so an
     element holding `0`/`1` is already the canonical form;
   - an **enum array**'s member keeps its scoped enum element (the generated API
     and the JSON harness stay value-typed) and binds through
     `sofabgen::RawArray`, which reinterprets the **elements** — never the
     container — and forwards `resize()`/`size()`, so `readArray` keeps ownership
     of the tag check, the bound check and the reset, in that order.
   - a **row that `MessageSeq` cannot read**, i.e. a wrapper-sequence row
     (`array<array<string|blob|struct>>`, and deeper) or an enum or boolean row,
     goes through the corelib's **reader-based row collector**: `sofab::RowSeq` on
     both corelibs, `sofab::FixedRowSeq` for the heap-free c-cpp profile
     (generator#629; corelib-cpp `sofab.hpp`, corelib-c-cpp `seq.hpp`). The
     collector is a static helper (§8): its shape is the same for every schema. In
     order it applies the §7.3 tag test, the §5.1 index bound in §6.3's
     categories, the gap fill and placement, and the §7.4 replace-whole. A
     mistyped element is not an element of the array at all. Put the bound first
     and a mistyped element past `count` is rejected as INVALID; put the placement
     first and one inside it leaves an empty row behind (generator#627, when this
     collector was still generated and got the order wrong where the corelib
     suites could not see it). What stays generated is the part that differs per
     schema, a local **reader** type next to the field:
     `static constexpr … wire()` names the row's §7.3 tag (`SequenceStart` for a
     wrapper row, the backing integer's array wire type for an enum or boolean
     row), and `operator()` is the same array emission one level down, so depth 3
     nests a depth-2 reader. `wire()` is a function because a local class may not
     have static data members. On corelib-cpp the collector publishes that tag as
     `elemWire`, so the stream itself runs §7.3 ahead of the bound at the element
     header, and it takes the schema `count` and the receiver index cap as
     constructor arguments, as `StringSeq` does. On corelib-c-cpp the reader also
     takes the row's announced element count (`readArray` needs it), and the
     growable `RowSeq` takes the schema `count` as a **template argument**: the
     footprint profile requires a `count` on every array level (`checkBounded`),
     so a receiver cap can never apply there, and a runtime `cap`/`dynCap` pair
     would be dead storage and a dead branch on every row. The runtime pair is
     still there for `Count = -1`, for hand-written callers.
     `tests/conformance/lib/check_skip_before_bound.py` pins the order on all four
     profiles. Every other suite runs the same driver too, on each of its profiles,
     engines and int64 modes, so no backend's row path can drift from this order.
     **On corelib-c-cpp the collector lives in the message being decoded.** The C
     decoder is deferred: it calls the collector after `deserialize` has returned,
     until the array ends, possibly several `feed`s later. A local is gone by then.
     A function-local `static`, which this leg emitted up to generator#822, is one
     object per *program*: two decoders of one message type, in two threads or fed
     in turns, wrote into each other's destination and could return a mixed message
     as valid. So a class (and a union class) with wrapper arrays has one private
     member, `sofab::SeqState<…> _seq`, naming the collectors its `deserialize`
     uses, and takes a fresh one from it per array: `_seq.use<FixedStringSeq<…>>()`.
     - One is enough for all arrays of a class: its fields arrive one after the
       other, and a nested message has its own. The room is that of the largest
       collector.
     - A row that needs a collector itself has it in its reader, which derives from
       `sofab::RowState<…>`, so it lives inside the outer collector, one per level.
       Outside `deserialize` nobody can name the reader, a local class, so `_seq`
       lists the outer collector over the plain `RowState<…>`, which has its size.
     - `SeqState` and `RowState` are corelib types (`seq.hpp`); the list of
       collectors is what differs per schema.
     - A message grows by its collector's 32 bytes on a 32-bit target (more for
       nested rows, nothing without a wrapper array). In return the static object
       and its guard are gone: on the bench message `.bss` 180 → 0 B, and 300 → 0 B
       with `allow_dynamic`.

     No generated code on any target may keep writable state outside the message and
     the stream; `TestCppNoWritableStatics` and `independence_check.cpp` (two
     decoders of one type, stopped at every byte and run in two threads) hold the
     C++ profiles to it.

     Measured on that driver's schema (5 nested row fields), against
     the generated collector it replaces:
     - **corelib-c-cpp, bench recipe** (`bench_size`, `-Os`):
       - static storage: `.text` −10 / −12 B (ARMv6-m / ARMv7-m), `.data`/`.bss`
         unchanged;
       - `allow_dynamic`: `.text` −180 / −168 B, `.bss` −40 B.
     - **corelib-cpp, Ir per decode** (`-O3`):
       - static storage: +11 (+0.2%);
       - default storage: +488 (+4.6%). The row collectors themselves got
         cheaper (−133 Ir at `-O2`). The cost is GCC no longer inlining the
         stream's `dispatchLevel<read<RowSeq<…>>>` into the message's
         `deserialize`, and at `-O3` also moving `std::string::resize` and
         `utf8Valid` out of `StringSeq`. Both are budget decisions for the
         function as a whole: a message with **one** such field measures +15 Ir
         (+0.4%).
     The bench schemas have no such row, and their generated code is
     byte-identical before and after.
5. **Descriptor-table callback** (C `corelib-c-cpp`). A static descriptor table
   (id → offset → wire type, generated per object) drives
   `sofab_object_encode`/`decode`; a field callback fills members by id. Member
   *layout* is decoupled from wire order (offsets via `offsetof`). A `blob` is a
   **sized blob**: an opaque byte field can be shorter than its `maxlen`, and a
   bare `uint8_t[maxlen]` has no way to recover the used length (it re-encodes
   zero-padded to `maxlen`, and an all-zero short blob collapses to empty —
   silent round-trip data loss, issue #128). So the generator emits a companion
   used-length member immediately before the buffer and the
   `SOFAB_OBJECT_FIELD_BLOB_SIZED` descriptor (the C counterpart of C++
   `sofab::FixedBytes<N>`); `_init` zeroes the struct first because the length
   member is not a descriptor field. A non-empty blob `default` puts its length
   in the const default image beside the bytes (`.b__len = n`), exactly as a
   compact array does (an all-zero default keeps its length; only its byte
   image is elided): `sofab_object_init` seeds the companion from the image at
   `offset - width`, at every nesting level, and the corelib's default test
   compares length and bytes against the same image. So a blob left at its
   default is omitted, and an explicit empty blob over a non-empty default is
   written and decodes back as empty (MESSAGE_SPEC §2). A
   blob **array** element is a sized blob too (issue #130): the wrapper-sequence
   holder stores each element as a `{ len; buf[maxlen]; }` slot and emits a
   per-element `SOFAB_OBJECT_FIELD_BLOB_SIZED`, so a sub-`maxlen` element keeps
   its exact length (an empty element is omitted by index, preserving the gap).
   A `boolean` is described as `SOFAB_OBJECT_FIELDTYPE_BOOLEAN`, and a boolean
   array or row as `_ARRAY_BOOLEAN` (corelib-c-cpp#172), never as `UNSIGNED`.
   The wire form is the same unsigned varint, but only the boolean tags make the
   corelib apply CORELIB_PLAN §4.4: every non-zero value is stored as `1`, and no
   width bound applies. Described as `UNSIGNED`, the one-byte `uint8_t` member
   kept `2` raw and refused `256` as `INVALID` (generator#581).

**TypeScript's move into family 1 (2026-08).** corelib-ts withdrew its `Cursor`
pull decoder, its child-visitor shape and its opt-in `Visitor.longs` channel in one
refactor, leaving a single flat `Visitor` driven by `IStream`/`decode`. The generated
backend followed exactly the shape family 1 describes, with four TypeScript-specific
points worth recording:

- **The scope stack is static.** The scopes of one generated type form a *tree* — a
  location is assigned per (type, path), so a scope is only ever entered from one
  parent — and corelib-ts fires `sequenceEnd` only for a scope the visitor accepted
  (a declined subtree reports nothing at all). `sequenceEnd` therefore restores the
  parent from a `switch (this._c)`, and the visitor carries no stack: one array less
  per decode, and no push/pop per nested scope. The same reasoning applies to every
  family-1 backend; TypeScript is the first to take it.
- **64-bit values come from `lo`/`hi`, without a flag.** Every integer hook carries
  the exact wire halves the varint reader already holds, so `int64: long` and
  `int64: number` build their destination with `Long.fromBits(lo, hi)` and never
  materialise a `bigint` on the decode path. This replaces the withdrawn `longs`
  channel, which was read once from the ROOT visitor and so covered every integer
  field alike — making 64-bit fields free and narrow ones dearer, a trade the
  backend had to guess from the schema (#344). There is no trade left to guess.
- **A narrow destination reads the hook value as a `number`, not through
  `Number(v)`.** The assertion is made true by the declared-width guard on the next
  line: corelib-ts hands over a `bigint` in exactly one case, a magnitude above
  2^53-1, and every narrow width tops out at 2^32-1, so such a value throws before
  it can be stored. Where no guard follows (a `bitfield`, an `enum`) the conversion
  stays.
- **A native array is filled through a destination, and that is the only way its
  elements arrive.** corelib-ts#177 removed `Visitor.arrayUnsigned`, `arraySigned`,
  `arrayFp32` and `arrayFp64` outright: `arrayBulk(id, kind, count)` returns the
  destination the decoder then fills directly, and returning `null` — or declaring
  no hook — walks the elements over without decoding them, the `skip` half of
  §6.7.2's two intents. Measured on that hand-off, 1000-element arrays, against the
  callbacks it replaced: `array<u16>` 235 433 → 184 023 Ir/op (−21.8 %),
  `array<u64>` into a `Long[]` 576 206 → 429 113 (−25.5 %), `array<fp64>` 93 520 →
  36 893 (−60.5 %).
  **There is no threshold and no eligible subset.** The fixed cost — the offer, the
  target's resolution, the bound's validation — is ~600 Ir and is paid ONCE per
  array, tail elements included, so four elements at the end of a 37-byte message
  cost 578 Ir against the 563 the callbacks cost, and everything longer is the
  table above. What a withheld arm would save is therefore nothing, and what it
  loses is the elements — silently, since TypeScript permits extra members on a
  class that implements an interface, so a stale per-element method compiles and is
  simply never called. Every declared native array gets an arm.
  **The member IS the destination, because the member is a typed array**
  (generator#550, corelib-ts#181). `u8`..`i32` are held as `Uint8Array`..`Int32Array`,
  `fp32`/`fp64` as `Float32Array`/`Float64Array`, a `boolean` array as a `Uint8Array`
  — §4.4 gives it no width of its own, so it is the `u8` the wire carries — an
  `enum` as the signed width its constants imply and a `bitfield` as the unsigned
  width its highest `pos` implies (§1). At 64 bits the carrier follows the `int64`
  mode: `bigint` takes `BigUint64Array`/`BigInt64Array`, which the corelib fills
  through a 32-bit halves view over the same buffer and so materialises no `bigint`
  at all; `long` and `number` keep `Long[]`, whose two 32-bit halves are the whole
  point of those modes, and take the `longs` destination. `arrayBulk` therefore
  points a reusable target at the member and returns — three or four lines per arm —
  and **no `arrayEnd` hook is generated at all**: there is no scratch to copy out,
  no widening pass, no per-element range check and no closed-kind residue. An `fp32`
  array is offered the member itself as `f32`. That destination is bit-exact since
  corelib-ts#188: the corelib stores every non-NaN as a value (an fp32 survives the
  double exactly) and a NaN by its wire word, so a signaling NaN is not quieted
  (§4.6/§6.5). It replaced a `bits` view over the member's buffer, which cost a
  `Uint32Array` per array per decode, and reading `.buffer` moves a small on-heap
  typed array's storage off the heap. Older corelibs quiet an sNaN through `f32`,
  so this output needs corelib-ts#188 or later. The member holds the wire words, so
  there is no fp32 **array** raw-bits companion and `writeFp32Array` copies them
  straight out. The scalar half stays — a JS number has nowhere to keep the bits.
  **Each target STATES which destination it sets** (`BulkMode`, corelib-ts#214,
  generator#775). `resolveTarget` used to answer the same four questions at every
  array of every message — which destination field is set, that only one is, that
  the bound is four well-formed halves inside a non-empty interval, and that a
  typed destination's width covers it — all of which the schema answered when the
  visitor was emitted. A tagged target is taken at its word; what still happens
  per array is the element count against the destination's length, which is about
  THIS array and not about the schema. The tag sits in the target's INITIALISER
  rather than in the hand-off, because the shapes are kept one per destination
  (§6.3) precisely so that each object's destination never changes: `_tt` is
  always `Typed`, `_tl` always `Longs`, `_tq` `Bool`, `_tf` `F32`, `_td` `F64`.
  `Typed` covers every width — the decoder keeps making the 32-bit-arm and
  halves-filled-store refinements itself, from the bound and from
  `BYTES_PER_ELEMENT`, and a generated `Values32` would have *refused* a legal
  element past 2^32, which is a wrong verdict about a message out of a mistake in
  the call. Measured on `vehicle_telemetry` (Callgrind subtract, int64 bigint,
  corelib-ts `5c955a0`, the same corelib in both legs): on the V8 optimizing tier
  `decode` 115 090 → 114 542 (−0.48 %) and `tryDecode` 99 898 → 99 012 (−0.89 %);
  on the baseline tier the `ts-*` bench rows run, `decode` 751 664 → 719 726
  (**−4.25 %**) and `tryDecode` 745 267 → 712 807 (−4.36 %). That is ~93 Ir and
  ~3 200 Ir per array respectively, which is the corelib's own per-array figure
  for the shortcut, times the ten hand-offs this message makes.

  **Every empty typed array is one shared instance per type.** A module declares
  `const _E_<Type> = new <Type>(0)` for each typed-array type it uses and puts it
  wherever an empty one is needed: a native array member with no schema default,
  a matrix row's gap padding, the visitor's per-array registers and each reusable
  bulk target's initial slot. A fresh instance per slot was about 20 allocations
  per decode of a message with ten native arrays. Sharing is sound because a
  zero-length typed array cannot be written through or resized, decode REPLACES a
  member with `new <Type>(count)` instead of filling the one it holds, and nothing
  generated compares arrays by identity (the omit test and `isDefault` go by
  length or `elementsEqual`). The one visible consequence is that two fresh
  messages' empty array members are the same object. A declared default stays a
  fresh array per message.
  **Measured, against the same code with `number[]` members and the same hand-off.**
  Both variants over `vehicle_telemetry` on one corelib (corelib-ts `f4c64c0`),
  byte-identical wire and identical decoded JSON, with only the container differing
  — every native array's capacity raised together so the length is the variable:

  | elements/array | decode | encode |
  |---|---|---|
  | 4 | +1.93 % | −1.60 % |
  | 16 | +1.16 % | −6.32 % |
  | 64 | +0.27 % | −15.47 % |
  | 256 | −1.84 % | −23.89 % |

  Encode wins everywhere and the margin grows with length, because the corelib's
  varint kernel takes a separate loop for an exact-width source: a `Uint16Array` can
  hold nothing but an integer in 0..65535, so the four per-element guards a
  `number[]` needs — `typeof`, sign, safe-integer bound, `Number.isInteger` — move
  out of the loop, the element load is unboxed, and the varint is emitted inline
  rather than through a call. It is a per-ELEMENT saving, which is why it scales.
  (An earlier version of this paragraph credited the gain to the writer reserving
  from the declared width instead of ten bytes per element. corelib-ts `f4c64c0`
  removed that estimate outright — a spoofed `constructor` could make it reserve
  too little — and the table above, re-measured against it, moved by at most a
  quarter point at any length, so the reservation was never where the gain came
  from.) Decode is the side that pays at the short end — the
  destination is an `ArrayBuffer` allocation where a plain array was a JSArray
  (`new Uint16Array(0)` 732 Ir against `[]` 211) — and that cost is fixed per
  array, so it is level by ~64 elements and ahead by 256. So the container is a
  round-trip win from 16 elements up and a wash below that;
  what makes it right at 4 elements is not the Ir column but what the table cannot
  show: the conversions, the widening passes and the fp32 companion that stop being
  generated at all, and a member that is the width the schema declared.
  **This replaced no working number.** generator#549 measured a typed mapping as a
  loss on all three ts rows, but that reading is not comparable to this one: it
  predates corelib-ts#177, so both of its sides wrote elements one at a time. The
  committed `results.txt` ts cells are likewise not a "before" for decode — they were
  taken against a corelib that has since deleted the per-element callbacks the
  generator on `main` still calls, and that pairing today decodes every native array
  of capacity < 16 as EMPTY, silently and with status Complete (generator#550).
  **One thing that was tried and did not pay.** corelib-ts fills every width through
  ONE loop whose single store site now sees `Uint8Array` through `Int32Array`. In
  isolation that is a cliff — six widths through one site measured 699 Ir/element
  against 205 for the same loop with one width, worse than the `number[]` it
  replaced — so the loop was split into six arms differing only in the map at the
  store. On a message declaring all six widths it measured **1.7 % worse**
  (789 314 against 776 378 Ir/op) and was reverted: inside the real fill the longer
  dispatch chain costs more than the monomorphic stores return. Recorded because the
  isolated number is convincing and wrong, and the next reader will find it again.
  **What this costs.** A typed destination is sized from the count word before a
  single element byte is read, so for an *unbounded* array at the default cap a
  six-byte message can ask for an allocation that is then discarded as INCOMPLETE.
  The count is bounded first (the schema `count`, else `max_dyn_array_count`), so
  this is not the unbounded eager allocation §6.2.1 is about; the lever is the cap,
  not the destination. And an element-bound violation is now the corelib's message —
  `array 0: element 1 outside the schema bound` — where a generated per-element
  guard named the field: the verdict, the code and the timing are identical, the
  field name is not, and it cannot be recovered without re-checking in generated
  code what the fill already checked.
  **The encoder stops converting too.** A `Uint16Array` is written by
  `writeUnsignedArray` as-is: no `.map()` to widen a `boolean[]` into 0/1, no
  per-element range check before the writer's own, and the corelib infers the source
  width from the container instead of being told. Masking is the *user's* problem at
  that point — `a[0] = 70000` on a `Uint16Array` is their store, not ours — while on
  the DECODE side the bound still travels and is still compared, because §7.1 forbids
  masking an over-width wire element away instead of refusing it.
  **Every bound is an interval, an `enum` and a `bitfield` included.** §1 binds both
  by the WIDTH their declaration implies — the smallest signed type holding every
  constant, the smallest unsigned type holding the highest `pos`, derived by
  `ir.EnumWidthRange` / `ir.BitfieldWidthMax`. So the hand-off carries the whole
  rule and there is nothing left to re-check when the array ends: a value inside the
  width that names no constant, or sets no declared bit, is valid. That is §1's own
  reason for the change — an array's elements are consumed inside the corelib loop,
  so a bound has to cross that channel as an interval, and a width fits where a set
  does not. It is also what makes the typed member exact rather than approximate:
  the container the enum array is held in *is* that interval, so the same width is
  enforced a second time for free.
  **An enum array keeps its type.** A typed array's elements read as `number`, so
  each enum emits a branded alias beside it —
  `export type ModeArray = Int8Array & { [index: number]: Mode };` — and the member
  is declared as that. The storage stays a plain `Int8Array` the codec fills without
  touching an element; `m.modes[0]` still reads as `Mode`.

- **Every wrapper array is collected by the corelib** (generator#587). `StringSeq`
  and `BlobSeq` own a `string`/`blob` element whole — the index rules, both bounds,
  the payload join and the strict UTF-8 decode. A *framed* element — a struct, a
  union, a nested row, a matrix row — takes the two index bounds and the gap fill
  from the corelib as well, through `reserve(id)` / `place(id, value)`, and what
  stays generated is the routing the shape needs: the index register, the scope
  switch, and the destination it names. The `_ObjSeq` / `_MatSeq` / `_RowSeq`
  classes the child-visitor shape needed are gone with it: a flat visitor routes
  the element scope itself.

  **Which collector an element takes is decided by one thing: whether its gap value
  may be SHARED.** A decoded wrapper array grows to the arriving index (§9.5 shape
  B), so a gap an omitted interior element left has to be filled with the element
  default. `ElementSeq<T>` writes one shared `def` into every gap, which is right
  for `""`, for a zero-length `Uint8Array` and for the module's shared empty typed
  array a native matrix row pads with — a zero-length typed array holds nothing,
  drops an indexed store and cannot be grown. It is *wrong* for a struct or union
  element, a wrapper row, and a `Long[]` matrix row under `int64: long`/`number`:
  those defaults are fresh mutable objects the caller can reach, so one instance
  would alias every gap of the array onto it and — since an arriving element decodes
  into the slot the reservation placed — every *element* onto it too. Those take
  `FramedSeq<T>`, `ElementSeq`'s twin with a `make: () => T` **factory** in `def`'s
  slot. The factory itself stays generated: it names a generated type, which is §8's
  own line between the layers, and it is emitted once per element type as a
  module-level `const` rather than a closure per array occurrence.

  **Decoding into a reused destination splits the same way** (generator#760,
  `M.tryDecode(bytes, out)`). Writing a message into the storage the destination
  already holds needs, per wrapper array, the slot arithmetic of a collector that
  claims the slots an earlier decode filled, cuts the previous tail and hands back
  what a slot held; per blob, a payload join into a caller-held buffer; and per
  call, a one-shot decode that RETURNS `Incomplete` instead of throwing it. All of
  it is the same for every schema, so it is corelib-ts's: the collectors' `reuse()`
  / `end()` / `staleAt()`, `PayloadAcc.takeInto` and its fit-or-allocate twin
  `takeReusing` (which `BlobSeq` and a generated blob field both call), the
  typed-array fit-or-allocate family `reuseU8` … `reuseFp64` (corelib-ts#210: one
  function per width, because one taking the constructor measured ~+270 Ir per
  array against ~+20), and
  `tryDecode(bytes, visitor)` beside `decode` (the throw-to-status mapping it
  replaces would also have built an `Error` per truncated message). What stays
  generated is what differs per schema: which fields have storage, a register per
  such field, the per-field arm that writes into it when it fits, each field's
  default, and an element reset per struct/union element type (`_<T>__Reset`, a
  `const` beside `_<T>__Make`, for the reason the factory is generated: it names a
  generated class).

  `reset()` cannot run first: it replaces every array and blob with a new default
  — the storage lost, and an allocation per field per call. So `_reuse()` moves each
  storage field into its register and resets every OTHER field as `reset()` would
  (a struct reached through struct fields field by field, a union through
  `clear()`); the arm that writes into a kept field takes its register (sets it to
  `null`); and `_end()`, in `tryDecode`'s `finally`, gives each field whose
  register was never taken the default `reset()` would have given it. That is the
  "reset the fields the decode did not see" of the issue, with the register as the
  seen-flag, and it holds when the decode is cut short or refused. A blob's
  register is taken only when its payload completes, so a §7.4 repeat writes a new
  buffer instead of the value the first occurrence left. Only fields whose object
  `reset()` keeps are kept — the message's and those of a struct reached through
  struct fields; a union option and anything inside an array element is rebuilt as
  `decode()` builds it. A kept typed array is handed back by `reuse<W>` as it is, and a decode cut
  short inside it still leaves zeros past the last element, as a new one would:
  the decoder zeroes the slots it never reached on the refusal or the release that
  ends the decode (corelib-ts#219, which took the per-fill `fill(0)` out of
  `reuse<W>` — ~200 Ir per array, paid for the rare case on every array). That is
  sound only because every kept array is a destination the decoder is handed:
  `arrayBulk` is raised right after `arrayBegin`, and the arm's exits before the
  reuse (kind test, count bound) are the offer's too. The corelib names that
  limit itself (corelib-ts#221): a visitor that pre-sizes with `reuse<W>` and fills
  from the per-element callbacks owns the tail. Generated code never does — every
  native array kind has a bulk plan (`planBulk`), and a `Long[]` is not kept. And because a kept string array is written in place, `toJSON()` hands
  out, and `fromJSON()` takes in, a COPY of one, as it already did for every other
  element kind.

  Two more static helpers left the backend in the same move: the fp32 raw-bits
  companion (`fp32RawBytes`, the §4.6 channel) and the `Long` flavour of the
  default compare (`longElementsEqual`) are corelib-ts functions now, so a
  generated module declares no top-level `function` at all. One function and not
  the `into(out, off, bits)` pair the backend carried: that second flavour existed
  for the fp32 *array* raw path, which §6.7 retired before this move, so moving it
  would have put a function in the corelib's public API that no generated module
  in the family calls — and API nothing calls is API that drifts.

  **What it cost, measured END TO END** (Callgrind, subtract method, §15,
  `vehicle_telemetry`). §8 makes a cost in instructions/op on a maxspeed target one
  of exactly three overrides that can block a helper move, *measured and never
  asserted* — so this is the number the move turns on, and the A leg has to be the
  state before **both** halves: generator `cb28dc5` with corelib-ts at the
  `origin/main` it had then.

  That is worth spelling out because the first reading here got it wrong. An A
  that holds the corelib at the NEW commit and reverts only `generators/typescript`
  measures the generator half of a two-half step, and on this target it reads about
  0.4 % high on decode — the corelib half is not inert under the old generator,
  because `StringSeq` / `BlobSeq` take their own element index through the same
  shared rule, so a change to that rule reaches them with no codegen change at all.
  A two-half step is measured against the state before both halves or not at all.

  | row | encode, A → B | decode, A → B |
  |---|---|---|
  | `ts-bigint` | 586 113 → 585 863 (−0.04 %) | 787 331 → 792 697 (**+0.68 %**) |
  | `ts-long` | 579 934 → 579 935 (+0.00 %) | 781 459 → 786 877 (**+0.69 %**) |
  | `ts-number` | 595 682 → 595 905 (+0.04 %) | 776 923 → 782 225 (**+0.68 %**) |

  Encode is flat, within the ±0.04 % this harness spreads over for these rows
  between builds — which is what a move with no encode path of its own has to
  read. The decode cost buys the §6.2.1 verdict rule and the §9.5 growth ONE
  implementation for the family instead of one per array occurrence per schema, and
  it is flat across all three `int64` representations.

  **Why it is that small, and what the first shape cost.** The `ts` rows measure
  the V8 **baseline** tier (`--max-opt=1`, and `tests/bench/lang/typescript.sh` says
  why), where nothing is inlined and a CALL is the expensive thing — about 200 Ir
  of it. On this target a helper move is therefore priced per call and not per line
  moved, and the first shape of the collectors made three calls per element
  (`reserve` → `checkIndex` → a shared `overIndex`) plus one per construction. It
  measured **+2.3 % on every row**, over the 2 % the move was given as its budget.

  What removed it was not taking the rule back out of the corelib. It was reading
  §6.2.1 once more: "never both" means exactly ONE of the schema `count` and the
  receiver cap is ever compared against, so which one is in force is known at
  construction. `indexBound` picks it there, every entry point is then the single
  `id >= this.bound` that remains, and the shared `rejectIndex` — which still owns
  the whole which-verdict rule, in one place — is reached only on the path that
  throws. The rule stayed exactly as shared as it was; what went away was paying
  for the sharing per element. The ~26 calls a `vehicle_telemetry` decode still
  adds account for the residual 5 300–5 400 Ir almost exactly.

  If a later change needs more of it back, the two fallbacks in order are hoisting
  the collector to a visitor field with a `bind(out)` instead of constructing one
  per array occurrence, and dropping the matrix row's duplicated `checkIndex` by
  taking its count bound first.

  `tests/bench/results.txt` is NOT updated by this. The numbers above come from a
  `--rows ts-bigint,ts-long,ts-number` run against a corelib-ts commit that is not
  on its `origin/main` yet, and a partial run's header cannot attribute the rows it
  did not carry (§15), so committing it would trade a stale cell for a false
  provenance. The `ts` decode cells move by more than the 0.3 % hysteresis band, so
  they are stale until the corelib half lands and a FULL run is taken — the B
  column above is what that run should read.

  **The visitor itself was the last per-decode allocation on that path**
  (generator#775). `tryDecode` built one per call — the visitor, its `PayloadAcc`,
  the array target objects it holds and every field initialiser of its constructor
  — which is the allocation the corelib's pooled `DecoderState` exists to remove,
  put back one level up. A visitor is bound to its destination (it holds `o`
  readonly), so the memo is keyed on the destination and lives in corelib-ts as
  `VisitorCache` (corelib-ts#216): normalised for names and types those three
  lines are the same for every schema, which is §8's test. What stays generated is
  one cache per message beside its visitor class, and the factory that names that
  visitor — §8's own line between the layers, as `_<T>__Make` is.

  §8's instructions/op override would have been the argument for keeping it
  inline, and it points the other way here (Callgrind, both V8 tiers,
  `vehicle_telemetry`, `tryDecode` into a held destination; repeat runs agree to
  ~0.1 %):

  | placement of the memo | optimizing | baseline |
  |---|---:|---:|
  | a visitor per call | 105 152 | 758 644 |
  | a `private` field on the generated message | 103 022 | 755 072 |
  | a `WeakMap` inline in the generated module | 103 153 | 755 251 |
  | `VisitorCache`, factory passed per call | 102 722 | 755 369 |
  | **`VisitorCache`, holding the factory** | **102 674** | 755 486 |

  Those five rows are the PLACEMENT question alone, measured on one probe at equal
  hygiene; the shipped code reads 102 748 / 756 041 (−2.29 % / −0.34 % against the
  per-call visitor), the difference being the registers and the accumulator the
  two hooks now put back — 38 Ir on the optimizing tier, 0.04 %.

  The helper is the fastest placement because of the MISS path: behind the call it
  is a branch in another module the hot path never enters, where inline it is a
  `new` in the middle of the function V8 is optimizing for the hit. The four cache
  rows are within 0.05 % of each other on the baseline tier, inside that tier's
  spread. A one-slot cache in front of the `WeakMap` is NOT the next step: it would
  hold the last destination strongly in a module-level singleton, which is what
  `DecoderState.release` exists not to do (§6.6/§6.7), and the field row is that
  lookup at its cheapest already losing to the helper.

  A kept visitor must start each decode where a fresh one would, and that is three
  more things for the two hooks — one of them a wrong value, the other two
  retention:
  `_reuse()` puts the scope cursor `_c` back at the root. That one is a DEFECT: a
  decode cut short or refused inside a nested sequence leaves `_c` pointing into
  that subtree, and the next decode into the same destination dispatches every
  hook there, so it decodes the next message into the wrong scope. The chain leg of
  `reuse_storage_check.ts` — every cut position of two images into one destination
  — is what catches it.
  `_end()` then drops everything the visitor holds storage through: the storage
  register (and the bulk destination that named the same storage) in the arm that
  gives an absent field its default, then every register the arms do not reach —
  each collector, cut first where it was re-armed, each typed row, each remaining
  bulk destination — and `PayloadAcc.release()`, which drops a payload a decode
  ended in the middle of (corelib-ts#216). None of it changes a decoded value: the
  array a left-behind collector would cut again is one the destination has already
  replaced, so cutting it is wasted work on an orphan, and mutating any of these
  drops is not observable from outside. What they buy is that a visitor sitting
  idle between decodes holds no storage the destination no longer has — which a
  per-call visitor could not hold at all, and which is now the whole previous
  message for as long as the destination lives. They are pinned by the backend's
  emitted-text tests rather than by the conformance leg. Two things are
  deliberately left: the array target objects (`_tt`, `_tl`, …) keep the last
  destination handed over until the next hand-off re-points them, and a `Long[]`
  bulk destination keeps what it last filled — the only empty value either has is
  a fresh `[]`, and an allocation per decode is what this change exists to remove,
  while a shared growable array would be worse than the retention. The field arms
  cost nothing on a field that arrived — they run for an absent field only — and
  the sweep after them is a store per register.

  The `PayloadAcc` is the visitor's too, and the one piece of this a generated
  module could not drop for itself: it resets at every payload's `offset === 0`,
  which a one-shot decode always delivers — it never continues a payload across
  calls, so no stale byte can reach a value — but a decode that ENDED mid-payload
  leaves that payload's buffer in it, sized by a `total` the sender declared and
  bounded only by the field's `maxlen` or receiver cap. Per call that buffer died
  with the visitor; per destination it would live as long as the destination.
  Hence `PayloadAcc.release()` (corelib-ts#216), called at the end of `_end` and
  only where an arm or a collector of this visitor reaches the accumulator at all
  — which for a schema whose payloads live only in wrapper arrays is the bare
  `this.a` a `StringSeq`/`BlobSeq` is constructed with, never a `this.a.` call.

  `decode(bytes)` keeps its own `new`: its destination is new per call, so a cache
  keyed on the destination would miss every time and pay an insert for it. The
  incremental `<M>__Decoder` keeps one visitor for its own lifetime already, and
  must not share it — two `IStream`s on one visitor would interleave — so it builds
  its own. The `ts-*` bench rows measure `decode` and `stream`, so `results.txt`
  does not move for this either.

**What the move cost, decomposed** (Callgrind, subtract method, §15,
`vehicle_telemetry`). The headline is +13.8 % on decode, 684 761 → 779 440 Ir/op,
and it is worth knowing where that sits because the obvious reading — "the corelib
got slower" — is wrong:

| | old (cursor) | new (visitor) |
|---|---:|---:|
| framing only (skip the whole message) | 491 252 | 491 411 (+0.03 %) |
| full decode | 684 761 | 779 440 |
| ⇒ value delivery (full − framing) | 193 509 | 288 029 (+48.8 %) |

The parse is **identical**; the whole regression is in handing values to the
generated class. Removing the schema's eight array fields shrinks it from +94 679
to +36 894 Ir, so **61 % of it is native array elements** — 54 of them, at ~1070 Ir
each, which a 200-element micro-schema confirms independently at 1067. The
remaining 39 % is per-field visitor dispatch. On a pure-scalar schema the new path
is 24 % *faster* than the cursor was. That is what the bulk hand-off above
addresses, and why it is the array path it addresses rather than the dispatch.

**Decode outcome (MESSAGE_SPEC §7).** Every corelib reports the finish-less
three-valued outcome — COMPLETE / INCOMPLETE / INVALID — and the generated
one-shot decode must not hide it. For corelibs that surface INCOMPLETE as an
error/exception (Go, C++, C, Python, TS) the fallible decode entry point (Go's
`(msg, error)`, thrown exceptions) already propagates all three. The
**status-returning** corelibs (C#, Java, Kotlin, Zig, Dart, Rust) treat
INCOMPLETE as a non-error status (C#/Java: `DecodeStatus` from `Feed`/`feed`;
Kotlin: `DecodeStatus` from its `status` property; Zig: `Status` from
`feed(chunk)`; Dart: `DecodeStatus` from `Decoder.decode`/`feed`; Rust: `Status`
from `Result<Status>`) and leave the end-of-input verdict to the caller, so their
backends must surface it explicitly:

- C#/Java emit an additional status-surfacing entry point next to the
  back-compat best-effort `Decode`/`decode`: C# `static DecodeStatus
  TryDecode(byte[] data, out T msg)` and Java `static DecodeStatus
  tryDecode(byte[] data, T out) throws SofabException` — the status is
  returned, malformed input still throws (generator#105 / G-0008).
  Project-mode harnesses expose this as a `trydecode` mode (status line, then
  JSON), which the conformance harnesses use to pin "lone `0x80` →
  INCOMPLETE, empty input → COMPLETE".
- Zig has no back-compat surface to preserve, so the single `decode(alloc,
  data)` wrapper itself converts the terminal status: it binds `feed`'s
  `Status` and fails a trailing `.incomplete` with `error.IncompleteMessage`
  from the generated module-level error set `DecodeError = sofab.Error ||
  error{IncompleteMessage}` — a one-shot whole-buffer decode *is* at
  end-of-input, so `.incomplete` means truncation (generator#120; the error
  is deliberately distinct from `error.InvalidMessage` so the §7 outcomes
  never collapse). The Zig conformance harness pins the same two vectors
  through the plain `decode` mode.
- Dart, like Zig, has no back-compat surface, but its corelib is exception-free
  for the decode path (it *returns* `DecodeStatus`), so the generated
  `static DecodeStatus tryDecode(Uint8List data, T out)` returns the corelib's
  terminal status directly — `invalid` when the sticky `_inv` flag (an
  over-count/index/maxlen violation) is set, else the corelib's verdict. The
  best-effort `static T decode(Uint8List)` discards it (the 90 % case). The
  project harness exposes `tryDecode` as a `trydecode` mode pinning the same two
  vectors; its `decode` mode sets a non-zero process exit on any non-`complete`
  status (Dart ignores an `int` returned from `main`, so the harness calls
  `exit()`).
- Kotlin has no back-compat surface either, and its corelib *does* throw for
  INVALID, so the split runs the other way from Dart's: `tryDecode(data, out)`
  returns COMPLETE/INCOMPLETE and malformed input raises (the C#/Java shape),
  while the one-shot `decode(bytes)` is **strict about both** non-COMPLETE
  outcomes — it raises `IllegalStateException` on a terminal INCOMPLETE, a
  deliberately different exception type from the corelib's `SofabException`,
  because an incomplete message is not a malformed one. That is the zig ruling
  reached through an exception language: a one-shot whole-buffer decode IS at
  end-of-input, so handing back a half-filled object would hide exactly the
  verdict §7 says generated code must not hide. `Decoder.finish()` draws the same
  line for the streaming path. The conformance harness pins all three channels —
  the two `trydecode` statuses, and a truncated `decode` that must not succeed.
- Rust joined this family in 2026-09 (see the next section): `IStream::feed`
  returns `Result<Status>`, and `sofab::Error` no longer has an `Incomplete`
  variant at all. So the generated crate names the missing outcome itself —
  `enum DecodeError { Incomplete, Sofab(sofab::Error) }`, with
  `From<sofab::Error>` so `?` still carries the corelib's own refusals — and
  `try_decode` and `Decoder::finish` return `Result<T, DecodeError>`. That is
  the Zig ruling in Rust spelling: Zig unions the corelib's error set with
  `error{IncompleteMessage}`, Kotlin raises a non-corelib exception type, and
  Rust unions the corelib's error enum with the one outcome its error channel
  deliberately does not model. `Decoder::feed` itself stays on
  `Result<sofab::Status, sofab::Error>` — mid-stream it holds no framing and has
  no verdict to give.

#### The stream answers once: `feed` is the only channel (generator#461, #541, #555)

A corelib's incremental decoder used to publish its outcome twice — as `feed`'s
return value *and* through a status accessor on the stream (`IStream.Status` /
`status()` / `.status`). The two could not disagree, but the accessor was a
second decode surface for one fact, and CORELIB_PLAN §5.2.4 allows only one: the
outcome belongs to the call that produced it. Five corelibs removed the accessor
in one sweep (2026-09-02) — C#, Java, TypeScript, Zig, Python — leaving `feed` as
the sole answer; a refusal, which is terminal and therefore not a status at all,
still travels the error channel with its own code. corelib-kotlin-mp was not in
that wave and kept `IStream.status`, so the Kotlin backend was correctly left
alone; it caught up on 2026-09-07 (corelib-kotlin-mp#44), which makes six
corelibs on this contract and Kotlin the last accessor-shaped backend to adopt
it (generator#521). The two Rust corelibs had no accessor to remove and made
the same move through the other surface: they took INCOMPLETE *off* the error
channel, which is the one break in the sweep that reaches generated code (last
subsection).

**The generated wrapper asks; it remembers nothing** (generator#541). The removal
is a corelib-side break, and #461/#521 first absorbed it by keeping each backend's
public accessor and backing it with a private field holding what the last `feed`
returned. That copy is gone. It could only ever restate what the corelib already
holds, and it cost two things to keep:

- **It was a second implementation of a rule the corelib states.** A refusal is
  **terminal** — §5.2 for malformed bytes, §6.3 for a receiver limit ("a terminal,
  receiver-local policy rejection") — and every corelib enforces that with a
  latched verdict checked at the top of `feed`, before a byte is looked at:
  `IStream.java`'s `terminal`, `IStream.cs`'s `State.Rejected`, kotlin-mp's
  `invalid`/`limitStopped`/`argRefused`, `istream.zig`'s `terminal`, corelib-ts's
  latched rejection, corelib-py's `_limit` + `_status`. It covers refusals raised
  *inside* the codec and those a generated guard raises in the visitor, which
  propagate out through `feed` — `IStream.java` catches the `UncheckedIOException`
  wrapper for exactly that. ARCHITECTURE §8 assigns code of the same shape for
  every schema to the corelib, and this is that code.
- **It flattened a category §6.3 requires kept apart.** `LimitExceeded` mapped to
  INCOMPLETE, because the three-valued outcome has no value for "valid, but more
  than I am configured to accept". That is true, and it is the reason not to put
  the answer on that channel at all: a caller reading the flattened status was told
  the bytes ran out when they did not.

So `finish` **asks the stream** instead, with a zero-length feed. One call answers
both halves: a stream that refused re-throws that refusal's own code before
looking at a byte, so a decoder that rejected a message cannot hand one back and
the caller sees `LimitExceeded` as itself; a stream that did not answers with the
outcome for everything fed so far, computed from its own state at this field
boundary, which an empty chunk does not move. `feed` becomes a forward and nothing
else — no assignment, no catch. Java's second catch, which existed only for the
`UncheckedIOException` carrier, goes with it.

What this costs on the public surface: `Status` / `status()` / `status` /
`get status()` are gone from generated decoders, and Java's `finish()` now
declares `throws SofabException` because it can surface the refusal's code.
CORELIB_PLAN mandates no such accessor — §5.2.4 is explicit that there is no
finish step and nothing to read back — so this removes the last copy of a fact
that always belonged to `feed`'s return value.

**Zig is the one documented exception, and it is not about the status.** Its two
generated guards, `v.inv` and `v.lim`, are *flags the visitor sets and the wrapper
reads after `is.feed` has already returned* — so the stream never sees those errors
and cannot latch them. The flags are sticky by construction, they are per-field
schema knowledge (§8's own test for what stays generated), and `finish` therefore
re-tests them in the same order `feed` does before asking the stream. That is a
generated latch; it is not a remembered status.

**Python is the other shape.** Its `feed` *returns* INVALID rather than throwing,
and it has no `finish` on the stream reader at all, so "the rejection sticks" is
observable there only by asking again: `decoder.py` guards `feed` at its top with
`raise self._limit` and `return Status.INVALID`, and a further feed repeats the
same answer without consuming a byte.

**Dart came last, and without the flattening** (generator#555). It was outside
both #463 and #541, so its generated `Decoder` kept `_st` and `get status` — the
only backend of eleven that did. corelib-dart's `feed` never throws: it returns
all four outcomes, and a refusal latches as `_terminal`/`_terminalStatus`,
checked at the top of `feed` before a byte is looked at. So the copy never
misreported a cap refusal as INCOMPLETE the way the six had. It was still a
second place to ask, which CORELIB_PLAN §5.2.1 rules out ("any other surface
holding a copy of the outcome"). `feed` now forwards `_d.feed(chunk)`, and
`finish()` keeps its non-throwing `T?` shape by asking the same way the others do:
`_d.feed(const <int>[]) == complete ? _out : null`. A caller who wants the reason
for a `null` already has it as `feed`'s return value, and can ask again with an
empty feed.

**How the suites see it.** A reject vector exits non-zero whatever the generated
layer did, so each harness **names what `finish` answered after the refusal** —
`decode error: … [finish=<code>]`, and `[refeed=<code>]` in python, whose route is
the return value. Dart prints both — `decode failed: <status> [refeed=<status>]
[finish=null]` — because its `finish` returns `T?` and so cannot name a code. `RETURNED` is the failure marker: it means `finish` handed back
a message from a decoder that had refused one. Five suites read three fixtures
each, covering both arrival routes — a corelib-raised malformation (a varint past
the 64-bit bound), a generated-guard rejection (an over-count array or an
over-maxlen length word) and a receiver-cap refusal, which now asserts
`LimitExceeded` rather than the INCOMPLETE the old mapping produced. Python gains
this leg for the first time; it was the one port of the six with no latch
assertion at all.

**This answer cannot be a leftover, which the old one could.** #528 recorded the
defect: the remembered status was also written by every ordinary `feed`, so under
one byte per feed an earlier call had already left the expected value in the field
by the time a refusal fired, and the assertion passed whether or not the mapping
arm existed. Deleting kotlin's `LIMIT_EXCEEDED` arm left the suite green.
Kotlin's `streamdecode1` — a second harness mode feeding the whole buffer in one
call, so the memory was still at its initial COMPLETE when the refusal fired —
existed only to work around that, and is deleted here along with the field it
observed. Nothing but the `finish` in question produces `finish`'s answer, so the
chunked replay alone discriminates, at every split width.

Measured on the C# pilot, deleting `IStream.cs`'s terminal guard and rebuilding:

| corelib terminal guard | generated layer | assertion | result |
|---|---|---|---|
| present | `_st` latch (#461) | `[status=Invalid]` | passes |
| **deleted** | `_st` latch (#461) | `[status=Invalid]` | **passes — blind** |
| present | `finish` asks (#541) | `[finish=InvalidMessage]` | passes |
| **deleted** | `finish` asks (#541) | `[finish=InvalidMessage]` | **fails** — reports `InvalidOperationException` |

In Zig the harness call does more than assert. **Zig only semantically analyses a
function something calls**, so a generated `pub fn` no harness reaches is never
compiled at all — when this was found, `zig build` reported a break inside
`finish()` and said nothing about the then-existing `status()`, and a fix
repairing only `finish()` would have taken the whole `lang-zig` suite green with
the accessor dead-broken for every user of generated code. The harness `catch` is
what puts a compiler behind the refusal path. The same blind spot applies to every
`pub fn` a generated Zig module exposes but no harness exercises.

**Rust is the one target where this is a break for generated code, and it is not
about an accessor.** corelib-rs and corelib-rs-no-std had no status accessor to
remove; what they did instead is move INCOMPLETE off the error channel —
`IStream::feed` now returns `Result<Status>` with `Status { Complete,
Incomplete }`, and `Error::Incomplete` is deleted ("INCOMPLETE is not here, by
design", `src/error.rs`). Three generated signatures follow from that, and they
are not the same signature:

- `Decoder::feed` becomes `Result<sofab::Status, sofab::Error>`, mirroring the
  corelib exactly. Both ordinary outcomes share the `Ok` arm because mid-stream
  the decoder holds no framing and has no verdict to give; the error arm is left
  carrying nothing but refusals. Collapsing the two into `Ok(())` would destroy
  the one bit a streaming caller reads. The precedence in front of it is
  unchanged: a structural `InvalidMsg` and a crossed receiver cap are still
  reported ahead of feed's own status (§5.2 / §6.2.1 / §6.3).
- `try_decode` and `Decoder::finish` become `Result<T, DecodeError>`. They *are*
  the framing — one is handed the whole buffer, the other is called when the
  caller says the input is over — so for them a trailing `Status::Incomplete` is
  truncation, and §7 forbids handing back a half-filled value instead. There is
  no `sofab::Error` variant left to carry that, which is why the crate declares
  `DecodeError` (see the §7 family list above). Returning `(T, Status)` instead
  was rejected: it would make Rust the only target whose whole-buffer decode
  hands back a truncated message and asks every caller, forever, to remember to
  check — the exact hiding §7 rules out.

The trap here is that the *wrong* fix compiles. With `feed` returning
`Result<Status, _>`, the old `fed?;` and `self.feed(&[])?;` still build — `?`
simply drops the `Status` — and `try_decode` then accepts a truncated message and
returns it half-filled. Measured on the suite's own in-bound-truncated vector:
exit 0 and partial JSON where the contract says reject. rustc reports it only as
`warning: unused Status that must be used`, `cargo build -q` hides warnings, and
no job runs `-D warnings`. So "it builds" proves nothing on this change; the
signatures are pinned by unit tests and the verdict by the conformance suite's
stderr categories, which separate `Incomplete` from `InvalidMsg` in fifteen
places. `tests/bench/lang/rust.sh`'s hand-written firmware harness needs no edit
under this shape — `match Msg::try_decode(..) { Ok(d) => .., Err(_) => .. }` is
signature-agnostic — which a `(T, Status)` return would have broken.

`DecodeError` is a new *module-scope* name in every generated crate, and the
crate already spends six more on the corelib import (`OStream`, `IStream`,
`Visitor`, `Id`, `Unsigned`, `Signed`). A schema element whose Rust name lands on
one of those emits two definitions of it — rustc E0428/E0255, with nothing in the
diagnostic pointing back at the schema. The backend therefore rejects the
collision itself, before emitting, naming the schema element and what the name is
already spent on. Only names that reach the top level qualify: a named enum or
bitfield emits a lowercase `pub mod`, and `ArrayKind`/`FixlenType` are imported
inside the per-message decoder module rather than crate-wide.

#### Decode verdict: over-count scalar arrays are INVALID (all families)

MESSAGE_SPEC §3 makes a scalar-array field's schema `count` its **capacity `N`**
(the wire carries `0..N` elements and that wire count IS the length — §11
*`count` is a capacity*), and §7 classifies "a
length or count above its maximum" as **INVALID** — silently accepting it is
non-conformant. Every generated decoder therefore **rejects** a scalar array
whose wire element count exceeds N: the whole decode fails with the backend's
malformed-message error (never clamp, never keep-all). Count-less (dynamic)
arrays have no N and keep every element. Who enforces it differs by family
(generator#100):

- **Corelib-enforced** — C and the C++ `c-cpp` wrapper: the object descriptor /
  `is.read` binds the member's capacity, and the C istream rejects a
  count/capacity mismatch with `SOFAB_RET_E_INVALID_MSG`. No generated guard.
- **Generated guard, corelib error hook** — pure C++ `corelib-cpp`: the
  generated `deserialize` compares the delivered count against N and calls
  `IStreamImpl::invalidate()`, so `feed()`/`try_decode` return
  `Error::InvalidMessage`.
- **Generated guard, sticky flag** — Rust (`inv` on the visitor, surfaced by
  `try_decode` as `Error::InvalidMsg`; distinct from the `err`/`BufferFull`
  capacity-overflow flag) and Zig (`inv` on the decoder; `decode` returns
  `error.InvalidMessage`).
- **Generated guard, error return / throw** — Go (`len(v) > N` in the array
  callback returns `sofab.ErrInvalidMsg` through `AcceptBytes`), Java
  (`arrayBegin` throws `SofabException(INVALID_MSG)` wrapped unchecked), Kotlin
  (the same guard, thrown *un*wrapped — Kotlin has no checked exceptions, so the
  corelib's own `SofabException` leaves a Visitor callback directly and the
  category reaching the caller is the one the format defines), C#
  (`ArrayBegin` throws `SofabException(InvalidMessage)` — the guard also bounds
  the eager `new T[count]` allocation), Python (`raise SofaDecodeError` from
  `on_array_begin`, at the count word), TypeScript (`throw SofabError(InvalidMsg)`
  from `arrayBegin`, at the count word).

The infallible best-effort entry points kept for back-compat (Rust/C++
`decode`) still discard the verdict; the fallible path is authoritative, and
the conformance harnesses assert the reject through it (§12).

**Ordering vs truncation (§5.2, generator#216 / F-0032).** A message that is
*both* over-count *and* truncated must report **INVALID**, not INCOMPLETE —
§5.2 makes INVALID "malformed regardless of what follows," so it dominates a
truncated tail. This holds only when the over-count is decided at the **count
header** (`count > N` at `array_begin`), before the cut-off elements: a guard
that compares only after consuming the elements (or at the element store) never
fires when truncation cuts the array short, so it misreports INCOMPLETE. The
Rust backend now checks at the header (the `array_begin` `if count > N { inv }`
arm) — the same "decide at the deciding word" rule as the over-`maxlen` guard
(checked at the fixlen length word) and the try_decode ordering that reads the
sticky `inv` flag before propagating `feed`'s `Incomplete`.

Whether the fix is generator-only splits by the corelib's decode model:
- **Header-first corelibs** (Rust, Zig `arrayBegin(id, kind, count)`; Python
  `fld.count` on the delivered field) surface the count *before* the elements, so
  the generator alone moves the guard to the header. **Done: Rust, Python, Zig**
  (generator#216).
- **Whole-unit / measure-then-deliver corelibs** surface the truncation
  `Incomplete` *before* the generated whole-value guard ever runs, so the guard
  alone cannot decide at the header. Each needed a small additive **corelib header
  hook** — a count/length callback fired at the deciding word, before the
  element/payload read — which the generator then implements/passes a bound into.
  Their `try_decode`/`tryDecode` ordering already lets a sticky INVALID (or a
  header-thrown INVALID) dominate the later `Incomplete`, so only the header wiring
  was missing. **Done via that hook:**
  - **Go** — corelib `sofab.HeaderVisitor` (optional interface: `ArrayBegin(id,
    kind, count)` at the array header, `FixlenHeader(id, subtype, length)` at the
    length word, both before the truncation check; for a fixlen array `ArrayBegin`
    fires *after* the `fixlen_word`, so `kind` names the element subtype — see
    §4.8 below). The generator emits these methods on a
    type whenever a field declares a `count`/`maxlen` bound (`if count > N { return
    sofab.ErrInvalidMsg }` / `if subtype == S && length > N …`), so a bound-free type
    does not implement the interface and the max-speed decode path is unchanged.
    Both methods are emitted together — the interface is all-or-nothing (see §7.3
    below) — and the `maxlen` guard is gated on the declared fixlen subtype.
  - **Dart** — corelib-dart makes ONE call per aggregate, at its header
    (`onString(id, length)`, `onBlob`, `onUnsignedArray(id, count)`,
    `onSignedArray`, `onFp32Array`, `onFp64Array`; corelib-dart#96, generator#570),
    and the generated arm calls `invalidate()` before it returns the field's
    destination, so the over-bound verdict is taken at the count/length word. The
    call is chosen by the WIRE kind and an arm exists only in the call of the
    declared one, so the subtype gate is structural rather than emitted.
  - **TypeScript** — the verdict is taken in the header hooks the flat visitor
    receives before any payload: `arrayBegin(id, kind, count)` for a bounded
    native array, `fixlenBegin(id, subtype, total)` for a bounded scalar
    string/blob, and `StringSeq`/`BlobSeq.begin` for a bounded wrapper element —
    each throwing `InvalidMsg` at the count/length word, ahead of the truncated
    field's `Incomplete` (precedence INVALID > LIMIT_EXCEEDED > INCOMPLETE). The
    payload callbacks re-take the same verdict against `total` rather than against
    the assembled value, so an over-bound field is never buffered. The generated
    harness has a `status` mode surfacing the `SofabError.code` so conformance can
    assert the INVALID-vs-INCOMPLETE distinction a bare non-zero exit hides.
  - **C++ `corelib-cpp`** — the pure profile *measures* a whole top-level field
    for completeness (`measureField`) before delivering it to `deserialize` where
    the `is.invalidate()` guards live, so those guards run too late once the field
    is truncated. corelib-cpp#50 added a **measure-phase schema** (`sofab::schema`:
    a static `SeqNode`/`FieldBound` tree consulted at the count varint / fixlen
    length word / element header, before truncation is surfaced) installed with
    `setSchema`. The generator emits that tree per message — one `FieldBound` per
    over-`count` native array (matched by array wire type), over-`maxlen`
    string/blob (`Fixlen` **plus the declared `subtype`**, see §7.3 below), and
    over-index wrapper array (`SequenceStart`, `wrapperArray`), plus a `child`
    descriptor for each nested struct/union field —
    and calls `in.setSchema(&…_schema)` in `decode`/`try_decode`. Emitted only when
    a message carries a bound anywhere in its tree, so a bound-free message keeps
    the corelib's schema-free (maxspeed) measure walk; element-level bounds inside a
    wrapper array are not expressible (element ids are wire indices, not fixed field
    ids), so a wrapper array carries only its over-index bound. Pure profile only:
    the c-cpp wrapper is statically schema-bounded and has no measure phase. The
    harness `status` mode surfaces the verdict, as for TypeScript.

  With C++ landed, **generator#216 is closed for every backend.**

**The same rule, in the positions #216 did not reach (generator#267).** #216 moved
the guard to the deciding word for a message's own **counted native array**. Three
neighbouring positions kept the late shape, and each is the identical defect —
a bound established by a word, checked after the bytes that word describes:

- **Wrapper-array elements.** The element collectors (`_strSeq`/`_bytesSeq` in go,
  since moved to corelib-go as `sofab.StringSeq`/`sofab.BlobSeq`; `_StrSeq`/
  `_BlobSeq` in dart) carried the over-index *and* element-`maxlen`
  checks in the payload callback, not in the header hook their enclosing message
  already implemented. Both corelibs offered the hook; only the scalar fields used
  it. Fixed by emitting `FixlenHeader`/`onFixlenHeader` on the collectors too
  (generator#277). Go needs `ArrayBegin` **alongside** `FixlenHeader` here for the
  all-or-nothing reason recorded under §7.3 below.
- **A scalar `blob`'s `maxlen` in python.** The string arm already peeked
  `d.fixlen_len()` before the read; the blob arm did not (generator#277).
- **A wrapper-array `blob` ELEMENT's `maxlen` in python** — the same arm one
  position deeper, and the site the bullet above did not carry over. It stayed
  late for another year of Crucible runs before F-0062 hit it with
  `ce 0c 22 e3 30`: element index 4 declares 780 bytes against a `maxlen` of 64
  and the message ends at the `fixlen_word`, so `d.bytes()` reached end-of-input
  and answered INCOMPLETE where the fourteen other drivers — the `string_array`
  element **one field earlier in the same generated file** included — answered
  INVALID. It was the one site of five in that `message.py` not using
  `fixlen_len()`. The late guard also left the element unbounded in the interval
  it mattered: the emitted `d.schema_bounded()` turns the receiver-side
  `max_blob_len` cap off (§6.2.1) on the promise that generated code enforces the
  schema bound instead, and until #377 nothing did so before the payload wait.
  Fixed by emitting the string arm's peek verbatim (generator#377). This entry is
  history: `fixlen_len()` and `schema_bounded()` are gone with corelib-py's pull
  API, and both sites are `on_field` arms now, so the two can no longer drift.
- **An array element's declared width in typescript.** A `u8[]`/`i16[]` element
  outside its type's range was found by a scan over the *assembled* array, which
  cannot fire for an array that never assembles. The bound now sits on the element
  callback, so it fires as each element arrives and a truncation behind an
  out-of-range element cannot downgrade the verdict. (It briefly lived inside the
  cursor readers, `readUnsignedArray(count, max)` / `readSignedArray(count, min,
  max)`, corelib-ts#90; that surface is withdrawn.) A **dynamic** array carries the
  width bound too and no count bound: width is a property of the element *type*,
  not of the array *length*.

TypeScript additionally had no counterpart to `arrayBegin` for a **scalar**
string/blob, so its visitor's `maxlen` check had nowhere earlier to live than the
payload callback. corelib-ts#89 added `Visitor.fixlenBegin(id, subtype, total)` and
the generator emits into it, **testing the announced subtype** — one callback
serves both kinds, so ignoring the subtype would measure a blob field's `maxlen`
against a string arriving at that id, a §7.3 skip rather than a bound
(generator#303, closing #300). With the cursor path withdrawn this is no longer one
of two surfaces to keep in step; it is the only place the verdict is taken.

**The remaining five were a corelib gap first, and that is worth keeping on the
record because it decided the sequencing.** `rust`, `rust-no-std`, `java`, `csharp`
and `zig` all announce an array at its count word (`array_begin`/`arrayBegin`) and
all five backends emitted against it, so the **count** position was already
latched. The **fixlen** position could not be, from the generator: none of those
five corelibs had a fixlen-header hook, and their only callback carrying `total`
sat inside the payload loop. Measured against corelib-rs with a recording visitor
— a `write_str` message truncated to end exactly at its length word (`1a 52`, tag
+ length word, nothing more) produced **no visitor event at all**, whole or fed
one byte at a time, while the untruncated message reported `(id 3, total 10,
offset 0, len 10)`. `deliver_payload` guarded the callback with `if avail > 0`;
java/csharp/zig/rs-no-std had the identical shape. That put them in the
**whole-unit corelib** category above, needing the same small additive hook
go/dart/py/ts already had.

**All five hooks landed** (corelib-rs#47, corelib-rs-no-std#68, corelib-java#62,
corelib-cs#53, corelib-zig#37), with one signature across the family:
`fixlen_begin(id, subtype, total)` — fired after the length word is read and
validated, before any payload byte, `total == 0` included. The generator emits
into all five, latching **both** bounds a fixlen header decides: a scalar's
`maxlen`, and for a wrapper element its array's `id >= count` **before** the
element `maxlen` — an element that is not this array's element at all must not
have its length measured against the element bound.

Two per-target details are load-bearing rather than incidental:

- **Zig's hook is the only fallible one in the family.** It returns
  `sofab.Error!void`, so the reject is `return error.InvalidMessage` rather than
  a sticky `inv` flag. Zig also rejects an unused function parameter, and not
  every schema reads both: an array with a `count` but no element `maxlen` reads
  `id` and never `total`, so each parameter is named only when some arm below
  actually reads it — the rule `emitPayloadVisit` already followed for its own
  `total`.
- **Java and C# surface INVALID as a throw, not as a returned status.** Their
  generated `tryDecode`/`TryDecode` return COMPLETE/INCOMPLETE and malformed input
  raises; the conformance legs therefore assert the two verdicts on *different
  channels* — the over-bound message must throw, the in-bound control must return
  INCOMPLETE. Reading that as a single status word is what a first attempt at
  those legs got wrong.

**The payload-side copies are gone** (generator#594). For a while every one of
these five backends compared the same `maxlen` twice — once at the length word
and once more at the top of `string()` / `blob()` — on the reasoning that the
second copy still bounded a consumer built against a corelib predating the hook.
That reasoning does not survive §8: generated code cannot even compile against a
corelib missing a symbol it calls, so the build it defended cannot exist, and §8
does not count a second copy at the call site as defence in depth. The second
copy was also unreachable by construction — the corelib calls `fixlen_begin`
first for the same field, and every one of the five refuses there terminally (a
throw in java/csharp/ts, an error return in zig, the sticky `inv` in rust, which
outranks every other flag at both `feed()` and `finish()`).

Deleting it is free of behaviour and cheap in instructions. Measured over the
whole `vehicle_telemetry` corpus — the over-bound scalar string, scalar blob,
wrapper string element, wrapper blob element and matrix row, each whole and each
truncated exactly at its length word, one-shot and byte-at-a-time — the verdicts
after the deletion are **identical, case for case, to the ones before it**, and
identical in category as well as in outcome. The rust legs carry the sharpest
version of that claim: on `rs-no-std` the destination is a fixed `heapless`
container and the `PayloadAcc` is a fixed arena, so an over-long payload that now
reaches them answers `BufferFull` where the deleted guard used to return first.
It changes nothing, because `inv` is read ahead of that flag on both surfaces —
including for a `total` announced past the arena's own size, which is the one
input where the accumulator, not the destination, is what refuses.

The one comparison left is the length word's, which is also where §5.2 wants it:
a message truncated immediately after an over-bound header is INVALID, not
INCOMPLETE. **Kotlin** never emitted the payload-side copy at all — it hands the
bound to `acc.string` / `acc.blob` instead — and **go** and **dart** have always
compared once.

**One position deeper: an array ELEMENT's declared width, in the four pull
corelibs.** With the fixlen positions closed, one row of Crucible F-0043 stayed
red — `width_elem_trunc.bin` (`a6 06 0c 05 b0 51`): `arrays.i8` declares five
elements, the first carries **5208**, and the message ends there. The element is
*fully on the wire*; only later elements are missing. `rust`, `java`, `csharp`,
`zig`, `c` and `cpp` reported INVALID, and `go`, `dart`, both python engines and
`typescript` reported INCOMPLETE.

The camps split exactly along the **decode model**, and this is the third time
that line has decided a #267 position. The push/visitor corelibs deliver an
element at a time, so generated code sees the offending value before anything
else happens. The four **pull** corelibs materialise the whole array and hand it
over in one callback, so the emitted `for _, x := range v` / `for (final _v in
values)` / `any(... for _v in ...)` scan is *exact for an array that arrives* and
**never runs for one that does not** — and §5.2 requires the verdict to be
INVALID precisely for the array that does not arrive. As with the fixlen header,
the decoder is the only party that sees the element in time and the schema the
only party that knows the bound, so the bound has to travel into the decoder:

- **typescript** already did (`readUnsignedArray(count, max)`, generator#304 — the
  bound now travels on `arrayBegin` and the element callback instead), but the
  cursor's `arrayCount` rejected a count larger than the bytes remaining as
  INCOMPLETE *before* the element loop — an allocation guard (corelib-ts#38)
  deciding the verdict from the count word alone. It is now a cap on the
  **allocation** (`min(count, bytes remaining)`) instead of a rejection, which is
  all it was ever for; the elements decide (corelib-ts#99). `skipArrayCount` had
  reached the same conclusion one path over and said so in its doc comment.
- **go** gained `ElemBoundVisitor.ArrayElemBound(id, kind) (min, max, ok)` — a
  **separate** optional interface, not a third method on `HeaderVisitor`, for the
  all-or-nothing reason recorded below: a new method there would silently switch
  `ArrayBegin`/`FixlenHeader` off for every visitor generated before it existed.
  **Both are retired** (corelib-go#130, generator#403). The elements go past one
  at a time now, so the width is checked in the `ArrayUnsigned`/`ArraySigned` arm
  where it lands, and `ArrayBegin`/`FixlenBegin` are ordinary `Visitor` methods —
  which also removes the all-or-nothing trap rather than working around it.
- **dart** carried it as `MessageVisitor.onArrayElemBound(id, kind) -> ElemRange?`
  until corelib-dart#96 folded it into the destination: the field's
  `InlineInt64Array` is constructed with `range: const sofab.ElemRange(lo, hi)`,
  and the codec applies it to every element as it is decoded, on both surfaces
  (generator#570).
- **python** took it as reader arguments, where the schema count and a blob's
  `maxlen` already went: `read_unsigned_array(elem_max)` /
  `read_signed_array(elem_min, elem_max)`. **That seam is gone** — corelib-py
  removed the pull API (§5.3.1), and its visitor surface has no per-element hook
  to replace it, so Python is the one backend where this bound is currently
  stated at the array header instead: corelib-py's `on_array_begin(id, wtype,
  count)` returns `(dst, elem_min, elem_max)`, and the decoder applies the width
  AT each element. `on_*_array` hands over a list that has already fully
  arrived, so a check there could only ever decide an array that *arrives* —
  which is the one case §5.2 is about. The same hook carries the schema count on
  its `count` argument and can hand over a destination buffer, so an integer
  array need never build a Python object per element. Its `count` argument is no
  longer *checked* there — generator#406 moved the schema count into
  `on_schema_bound`, which the decoder asks one hook earlier.

`kind` is what the **wire** declares and the bound applies only in the arm
matching the declared element type — the §7.3 rule `ArrayBegin` already carries,
one level down.

**Where each corelib applies it is a cost decision, and they differ on purpose.**
The bound only changes an outcome where the whole-array callback does not fire,
so three of the four apply it on the failure path and leave their element loops a
pure decode: go walks the prefix already filled (in `scanTruncatedArray` when the
count exceeds the bytes left, and in `fillUnsigned`/`fillSigned` when the count
fits but the elements do not — **both** branches, which is why the conformance
vector deliberately cuts at the second), dart walks the decoded prefix when the
contiguous array fails, and python-pure turns its `SofaIncompleteError` into a
`SofaDecodeError` at that point. The two that can afford exactness check at the
element: corelib-ts at the element callback, and python's Cython engine with
two typed compares before the value is boxed. Dart's *streaming* path also checks
at the element, because its state machine already decodes one at a time. The
verdicts are identical, which is what the shared vectors and the chunk-invariance
axis pin.

Measured after: `width_elem_trunc` is unanimous across the family, its control
(`ctl_width_elem_inrange_trunc`, an in-range element cut at the same offset)
stays unanimously INCOMPLETE, and TypeScript's chunk-invariance mismatches over
10 442 truncations × 6 chunk sizes went **100 → 8** — the whole
`whole=INCOMPLETE / chunked=INVALID` direction of generator#300, gone. go, dart
and both python engines measure 0 on the same axis.

**What is still open, and why it is not fixed here.** One F-0043 row remains: an
over-index wrapper element truncated *inside* its `fixlen_word`
(`overindex_trunc_in_fixlen_word.bin`, `c6 0c 2a c2`). It once split the family:
TypeScript's withdrawn cursor read the subtype from the low three bits of the
word's **first** byte, so the element had passed the §7.3 type test and its id was
over `count` before the length was known, and it rejected where the other drivers
reported INCOMPLETE. With that surface gone TypeScript takes the verdict where
every other driver does — at the completed word, in `fixlenBegin`, which
CORELIB_PLAN §4.1.1 makes normative ("the low 3 bits of an unfinished varint must
not influence an outcome even though they are already arithmetically fixed") — so
the family is unanimous and the divergence is closed by the spec having settled
rather than by a corelib callback (documentation#43, corelib-ts#97 withdrawn).

#### Decode verdict: over-index wrapper-array elements are INVALID (all targets)

The **sequence-form analogue** of the over-count scalar rule (generator#142).
A `string`/`blob`/`struct`/`union` element array with a schema `count: N` lowers
to a wrapper sequence whose child ids are the 0-based element index (§4, §9.2). An
element whose wire id is `≥ N` is a schema-bound violation: MESSAGE_SPEC §5.1
recovers a wrapper array's length as *highest present id + 1* and `count` bounds
it without ever adding elements the decoder did not receive, so §7 makes an
element id `≥ N` **`INVALID`**, *never silently truncated to `N`*. The
generated decoder therefore **rejects** an over-index element **before** growing
the container — which also bounds the fill: the id is an unbounded varint, so an
unguarded id-keyed grow materialised `id+1` elements and turned a ~9-byte message
into an arbitrarily large allocation (a heap-amplification DoS).

**§7.3 is decided first, and for a fixlen element that needs the fixlen word.**
An element header whose wire type — or, for a `string`/`blob`/fp element type,
whose fixlen subtype — contradicts the declared element type is *skipped* exactly
as an unknown id is (§7.3), so it never becomes an element and its id is not an
array index this bound could measure (§7.4: "an occurrence skipped under §7.3 is
not an occurrence"). For a fixlen element type the subtype is known only at the
fixlen word, so a message ending **between** the element header and that word is
`INCOMPLETE`, not `INVALID` — the analogue of §4.8's ruling for a fixlen array's
two words. From the fixlen word on the reject is immediate and never waits for
payload bytes. Format-level rejects still fire on a skipped element's own
metadata; §7.3 subordinates the *schema* bound only.

Who enforces it splits exactly like the scalar case:

- **Heap families reject** — the heap backends (`go`, `rust` std, `cpp`
  `corelib-cpp`, both Python, `java`, `kotlin`, `typescript`, `csharp`, `zig`,
  `dart`) emit a per-element `id >= N` guard using the same INVALID channel as
  the scalar over-count guard (`is.invalidate()` / sticky `inv` / `ErrInvalidMsg` /
  thrown `SofabException`/`SofabError` / `SofaDecodeError` / Dart's sticky
  `_inv`). A dynamic wrapper
  array (no `count`) has no `N` and keeps every delivered index — its length is
  *highest present id + 1* (§5.1).
- **`no_std` Rust also rejects (string/blob)** — the generated `id >= N` guard is
  now emitted on the no_std profile too for `string`/`blob` wrapper elements: it
  fires ahead of the heapless `Vec<_, N>` capacity drop (issue#126) and sets the
  sticky `inv` flag, so the outcome is `INVALID`, converging with the heap
  families (generator#149 / F-0013). This is the index-axis twin of the over-
  `maxlen` no_std reject below — the same "a declared bound binds every target,
  regardless of memory model" rule (§7.1). A `struct`/`union` over-index on no_std
  remains a drop (a separate axis, not part of F-0013).
  Why this needs a corelib affordance at all (and the over-`maxlen` case did not):
  an over-index is an element-*count* bound, not a byte bound. The over-`maxlen`
  reject (corelib-c-cpp#90) rides the C runtime's existing capacity check — a
  `maxlen` maps to the read's *buffer capacity*, and the core already rejects a wire
  `length > target_len` (`istream.c`), so the generated code just passes the bound
  as the capacity. But a fixed-count `string`/`blob` array lowers to a **wrapper
  sequence**, whose elements the core delivers one at a time by `id`; it never
  learns the schema `count`, so no capacity check fires. Only the callback knows
  `id >= N`, and it needs a channel to turn that into an `INVALID` verdict — the
  `sofab_istream_invalidate` abort primitive added in **corelib-c-cpp#92**.
- **C++ `c-cpp` now rejects** — with the #92 abort channel in place, the
  `_FixedStrSeq`/`_FixedBlobSeq` capacity guard calls `is.invalidate()` (in place of
  issue#126's silent `return`), so an over-index element is `INVALID`, converging
  with pure `cpp` and the heap families (generator#149). The reject still returns
  before the fill loop, so the issue#126 no-hang guarantee is preserved.
- **C now rejects** — the pure `c` target is descriptor-driven: its decode loop is
  the corelib's `object.c: sofab_object_field_cb`, which matches an element by
  scanning the descriptor's `field_list` for the id. A message skips an unmatched
  (unknown, forward-compat) id, but a fixed-count sequence **holder** — whose
  fields are exactly the element slots `0..N-1` — must reject an unmatched id as
  over-index. **corelib-c-cpp#94** added a `fixed_seq` descriptor flag (macro
  `SOFAB_OBJECT_DESCR_SEQ`) that makes `object.c` call `sofab_istream_invalidate`
  on an unmatched id; the generator now emits that macro for every holder
  (`buildHolder` sets `objectPlan.fixedSeq`), while messages and the elements' own
  struct/union type descriptors keep the plain `SOFAB_OBJECT_DESCR` skip form. So
  an over-index element is `INVALID`, converging the last F-0013 profile
  (generator#149). The reject is the corelib's, before any slot grows, so the
  issue#126 no-hang property is unaffected.

#### Decode verdict: over-`maxlen` strings/blobs are INVALID (every target)

The length axis of the same rule (generator "Option B"). MESSAGE_SPEC §7 + **§7.1
("a declared bound binds every target")** make a `maxlen: L` on a `string`/`blob`
a **wire-validity bound**, not a sizing hint: a value whose wire byte length
exceeds `L` is malformed input and **MUST** be reported as `INVALID` on *every*
target, **never silently truncated to `L`** — "two conformant implementations
MUST agree on which messages are valid," regardless of allocation strategy.

- **Heap families reject** — the heap backends now emit a per-field guard at
  the length header (`wire byte length > L → INVALID`) for every bounded
  string/blob, scalar field *and* wrapper-array element, using the same INVALID
  channel as the over-count/over-index guards (Dart reads `bytes.length` off the
  raw wire payload, which *is* the byte length, so nothing is re-transcoded to
  measure it). It is the **bounded-field twin**
  of the receiver-side `max_dyn_*` limit guards (§9.5): those reject an
  *unbounded* field's length as `LimitExceeded` (policy); this rejects a *bounded*
  field's length as `INVALID` (schema validity). A field is one or the other, so
  they never both fire. Byte length is compared, not character count (a multibyte
  UTF-8 string can exceed `L` bytes while under it in characters).
- **`no_std` Rust also rejects `INVALID`** — its `heapless::String<N>`/`Vec<u8,N>`
  already detected the over-capacity truncation (setting the `BufferFull`/`err`
  flag), but the generated maxlen guard now fires first and sets the `inv` flag,
  so the outcome is `INVALID` (not a capacity error) — converging with the heap
  families. No corelib change was needed.
- **C and C++ `c-cpp` reject too** — corelib-c-cpp's `FixedString`/`FixedBytes`
  decode path refuses an over-`maxlen` value (corelib-c-cpp#90, closed), so the
  outcome is `INVALID` and not a clamp to `N`. The `cpp` conformance suite runs
  the over-maxlen, truncation-ordering, subtype-gated and wire-type-skip legs on
  all four variants (`cpp`, `cpp-static`, `c-cpp-dynamic`, `c-cpp-static`), and
  the c-cpp harness names the §6.3 category (`decode error: <CATEGORY>` on both
  decode verbs, plus the `status` verb) from `Result::invalid()` /
  `incomplete()` / `limitExceeded()` / `code()`, so those legs assert the
  category and not only the exit status. The nested-row over-count leg is
  `INVALID` on all four variants (corelib-c-cpp#187 made `c-cpp-static` answer
  `INVALID` instead of `INVALID_ARGUMENT`).

#### Decode verdict: an over-width integer is INVALID (every target but `c`/`cpp-c-cpp`)

The **value** axis of the same rule, and the newest of the three. MESSAGE_SPEC
§1:45 used to call the declared integer width a *"storage hint"* and put
value-range *"outside this clause"* in §7, which left reject / mask / keep as
three defensible readings. `documentation` commit `70f9123` (documentation#32)
closed that hole: the declared width is now a **normative validity bound**, and
§7/§7.1 name an over-width scalar alongside `M > N` and `maxlen` as a
**schema-bound INVALID**. It **MUST NOT** be masked to the width and **MUST NOT**
be kept.

The check cannot live in the corelib. CORELIB_PLAN §4.1 accumulates every integer
into a ≥64-bit accumulator and delivers *that*; only the schema knows the
destination was declared `u8`. So this is §7's own division of labour — "the
corelib cannot know the schema, so schema-bound violations are detected, and
reported, by generated code" — and the guard belongs in the emitted store arm,
beside the `count`, wrapper-element-id and `maxlen` guards already there.

- **The narrow kinds only.** `u8`/`u16`/`u32` and `i8`/`i16`/`i32` are bounded;
  `u64`/`i64` span the delivery accumulator itself, so no reachable value can
  breach them and **no guard is emitted** for them. The one shared source of the
  ranges is `ir.NarrowRange` — backends import `ir` and nothing else, so the
  bound cannot drift between targets.
- **Every store, not just the scalar field.** A declared width binds wherever the
  schema declares it: message fields, struct/union members, and native array
  elements alike.
- **Placement inside an array arm is normative, not cosmetic.** The guard goes
  *after* the fill guard, never before. An over-width scalar arriving at an array
  id with no `array_begin` in front of it is a **§7.3 skip**; rejecting it ahead
  of the fill check would convert that skip into a spurious INVALID and make the
  two clauses contradict each other.
- **`c` and `cpp-c-cpp` were already conformant** and are deliberately untouched.
  Their descriptor-driven store path has the declared width at exactly the right
  point and already answers `INVALID`; adding a second guard would only duplicate
  it. This is the one decode verdict where the footprint pair led and the other
  eleven profiles followed.
- **`enum` and `bitfield` are bounded by the width their DECLARATION implies, and
  they sit outside `ir.NarrowRange` for that reason.** MESSAGE_SPEC §1 (doc
  `382159e`) derives their bound from what the schema declares rather than from
  the Kind: an `enum` is bounded by the smallest **signed** type holding every
  declared constant (`i8`..`i64`), a `bitfield` by the smallest **unsigned** type
  holding its highest declared `pos` (`u8`..`u64`). Constants `{0, 1, 2, 10}`
  imply an `i8`, so the field carries `-128..127`; positions `0, 1, 3` imply a
  `u8`, so the field carries `0..255`. A value INSIDE that width is **valid**
  even when the schema names no constant for it and even when it sets a bit no
  flag declares; only a value outside it is malformed input and **MUST** be
  reported INVALID (§7.1), exactly as an over-width `i8` is. The enum's width is
  signed whatever its constants are, because the *wire type* is (§1, CORELIB_PLAN
  §4.5): deriving signedness from the constants would make the encoding a
  function of them, so adding a negative constant later would change the bytes
  rather than only the range.
  - **Undeclared bits are NOT masked away.** Masking would turn malformed-looking
    input into a DECLARED combination and report it `Ok`, which is precisely the
    outcome §1 forbids. Whether an undeclared value survives a
    decode-and-re-encode round trip is a storage question §1 leaves to the target.
  - **A set/mask reading was withdrawn, and the shapes below are what replaced
    it.** MESSAGE_SPEC carried it for six days (documentation PR #89): an enum
    bound by its SET of constants, a bitfield by the MASK of its positions. Under
    it `5` against `{0, 1, 2, 10}` and `4` against positions `{0, 1, 3}` were
    INVALID; both decode now. §1 gives the channel as its reason, and that is why
    it shows in the emitted code: an array's elements are consumed inside the
    corelib loop, so a bound must cross that boundary as an **interval**, and a
    width fits where a set does not. Two consequences follow for schema authors —
    adding a constant or a flag is not a breaking change for a decoder, and a
    receiver still never stores something its declared type cannot represent.
  - **The bound changed; the need for a check did not.** Dropping the guard along
    with the set reinstates generator#513: `1000` into an `i8`-backed enum decoded
    as `-24` and `256` into a byte-backed bitfield decoded as `0`, both with the
    verdict `Ok`.
  - **Two facts, one source.** `ir.EnumWidthRange` and `ir.BitfieldWidthMax` live
    in `internal/ir/width.go` beside `ir.NarrowRange`, so the three width bounds
    are derived in one place and cannot drift between targets. Both answer
    `ok == false` where the implied width IS the 64-bit accumulator the value
    arrives in — an enum needing `i64`, a bitfield whose highest `pos` is 32 or
    above — and a backend then emits **nothing**, because no reachable value can
    breach it. An enum never reaches that elision from a valid schema: the
    validator caps a constant at signed 32 bits, so the widest declaration implies
    `i32`. An enum declaring no constant, and a bitfield declaring no flag, take
    the narrowest width rather than a special case: every signed width contains
    `0`, so folding it into the span can never widen the answer.
  - **Storage is never the bound, even where the two coincide.** §1 lets a target
    hold the field in the smallest integer covering the declaration, and `c`,
    `cpp`, `csharp`, `go`, `rust` and `zig` do — guard and member are then the
    same number, still reached by two routes, because a bound read off the member
    would silently follow a storage decision. The other five hold it wider (`java`
    in a `long`, `kotlin` in an `Int`/`ULong`, `dart` in its 64-bit `int`,
    `python` in an unbounded `int`, `typescript` in a `number`/`bigint`), and §1's
    fourth consequence binds exactly them: a receiver that cannot hold the field
    at the declared width **MUST** enforce that width as an explicit check,
    because nothing about its storage will.
  - **The check runs on the RAW accumulator, ahead of the narrowing cast.** That
    cast is itself the mask §7.1 forbids — `value as i8`, `@intCast`,
    `static_cast<T>`, `.toInt()` — so a comparison placed behind it can never see
    anything.
  - **All six positions, both kinds.** A value can land as a scalar field, a
    native array element, a struct member, a member of a struct-array element, a
    union member, or a matrix row element: twelve stores. Several of those share
    one emitted arm per kind, which is exactly why each is pinned by name in the
    backend tests — a fix covering only the scalar is a third of the job.
  - **Where the elements are consumed inside the corelib, the bound travels there
    as the interval it now is.** `cpp` hands `sofab::readArray` an explicit
    `sofab::ElemBound{-128, 127}` / `{0, 255}`; `go` passes the pair to
    `sofab.NewSignedMatrixSeq` / `NewUnsignedMatrixSeq`, exactly as a `u8` or
    `i16` row already did; `dart` constructs the field's `InlineInt64Array` with
    `range: const sofab.ElemRange(-128, 127)` and arms `sofab.IntMatrixSeq`'s own
    `lo`/`hi`; `python`
    returns `(None, -128, 127)` / `(None, None, 255)` from `on_array_begin`.
    Because each hook carries the WHOLE bound, an out-of-range element is refused
    **at** the element, so an array a truncation cuts short behind it is INVALID
    and not INCOMPLETE (§5.2). A scan of the assembled list cannot reach that
    case — it never runs for an array that does not arrive — so no such scan is
    emitted.
  - **Two generated collector shapes went with the set.** A matrix row's values
    never reach a generated store: the collector gathers the row and places it. To
    state a SET there, `go` emitted a `_row<T>` wrapper embedding
    `sofab.*MatrixSeq` and `dart` a subclass of `sofab.IntMatrixSeq`, each
    overriding the one element callback and delegating the placing. A width is
    what the collector's own `lo`/`hi` pair already carries, so both are gone and
    the row takes the ordinary native path.
  - **One position in the family is still not reached, and it is a corelib
    limit.** `cpp` with `corelib: cpp`, **bitfield** matrix row element:
    `sofab::MessageSeq` places the row and reads it with an unbounded
    `sofab::readArray`, passing no element bound and offering none to pass, so
    `256` into a one-byte row is `0` — an in-width value — before any generated
    line could look. Closing it needs an element bound on `sofab::MessageSeq`. A
    re-scan of the destination is not the fix and is not emitted, because it could
    only re-test values the cast has already put back inside the bound. The ENUM
    row beside it has no such gap: an enum row leaves the native fast path for the
    reader-based row collector (`sofab::RowSeq`) and binds through
    `sofabgen::RawArray<Container, Backing>`, which hands `readArray` the
    `ElemBound` like any flat enum array (generator#531). `corelib-c-cpp` has
    neither gap — its row destination carries its own size into the read.
  - **`corelib: c-cpp` needs nothing from its corelib, and that is the clearest
    illustration of the rule.** That backend's `read` binds the destination by
    ADDRESS and the C runtime fills it after the field callback returns, so
    generated code never holds the value; the only bound
    `sofab_istream_read_field` carries is `sizeof(destination)`, its option word
    being wire type, fixlen subtype and string termination and nothing else. No
    set or mask could cross that interface — but a width does not have to: this
    backend stores both kinds at exactly the implied width, so the destination
    size **is** the §1 bound. Measured: both `c-cpp` labels enforce all twelve
    stores, the two matrix-row cells included. `c` is conformant for the same
    reason one level down and emits no guard at all: its descriptor carries the
    storage width, which for these two kinds is the implied width, and the C
    runtime answers `INVALID` at the store.
  - **A bulk element offer is a question about the DESTINATION's width** (`java`,
    `kotlin`, `typescript`). Those corelibs let a visitor hand back a primitive
    array and have the decoder write the elements straight into it, skipping the
    element callback. On `java` and `kotlin` the only bound that path can carry is
    the destination array's width — handing back a `short[]` says "these elements
    are declared 16 bits wide" — so the offer may be taken exactly where the
    destination IS the declared width, and must be declined where it is wider.

    **`java` and `kotlin` both give the two kinds the narrow destination and take
    the offer.** An `array<enum>` over `{0,1,2,3,4}` and an `array<bitfield>`
    whose highest `pos` is 4 are backed by the width their declaration implies,
    derived by `ir.EnumWidthRange` / `ir.BitfieldWidthMax`: a `byte[]` for both on
    `java`, a `ByteArray` and a `UByteArray` on `kotlin`. The destination
    therefore states `i8` and `u8`, and `IStream`'s `narrowI8`/`narrowU8` refuse
    an element past it with `INVALID_MSG` — on the element loop and on the
    byte-at-a-time path both, so a chunk boundary does not change the verdict.
    Where the implied width is the accumulator's own (a bitfield whose highest
    `pos` is 32 or above) the destination is 64 bits wide, which is again the
    declared width and carries no bound to lose — the position `array<u64>` has
    always been in. The generated per-element guard stays emitted behind the
    offer, because `Visitor.arrayBulk` defaults to `null`: a corelib that declines
    it fills the same array through the callback, and the bound holds either way.
    The two ARRAY cells of this rule therefore exercise the corelib's half on both
    targets, and the other ten exercise generated code.

    The **signedness** does not travel with the destination on `kotlin`: an
    unsigned array is an inline class over its signed peer, so what `arrayBulk`
    hands back for a `UByteArray` field is that field's own storage viewed as a
    `ByteArray`, and the corelib picks `narrowU8` over `narrowI8` from the array
    header's `ArrayKind` — which `arrayWireKind` derives from the same
    declaration. Verified rather than assumed, against `corelib-kotlin-mp`
    directly: a `UNSIGNED` array into a `ByteArray` destination accepts 255 and
    refuses 256, a `SIGNED` one accepts −128 and refuses 128.

    `typescript` no longer declines (generator#550). Its members became typed
    arrays, so an enum array is held at the signed width its constants imply and a
    bitfield array at the unsigned width its highest `pos` implies — the same two
    facts `java` and `csharp` narrow to — and the member itself is the destination.
    The `ArrayTarget`'s four bound halves carry the interval, the fill compares it,
    and the container enforces the same width a second time for free.

    **`csharp` narrows the same two destinations and the enforcement does NOT
    move**, which is what makes the two facts independent. Its array fields are
    `sbyte[]`/`byte[]` at the implied width for the same reasons Java's are — one
    `.ToArray()` plus one `Array.ConvertAll` per field per encode, and an
    `Add`-grown list on decode where the wire count was already in hand — but
    `corelib-cs`'s `IVisitor` has **no bulk element offer at all**: every element
    arrives through `Signed(int, long)` / `Unsigned(int, ulong)` in the 64-bit
    accumulator, and the generated arm narrows into the array itself. So the
    generated per-element guard is the whole of the bound at those two cells and
    may never be traded for the cast behind it — the position every backend
    without such an offer is in.

    **What all this costs is measured, not asserted.** `tests/bench`'s
    `vehicletelemetry` row declares two such arrays (`gear_history`,
    `array<enum>` `count: 8`, and `wheel_faults`, `array<bitfield>` `count: 4`)
    and the bench payload populates both, so the row prices this decision
    directly. Against the same corelib checkouts, decode went 30891 → 32187 Ir/op
    on `java` (**+4.2 %**) and 32743 → 33674 on `kotlin` (**+2.8 %**) when both
    declined; encode held on both. Narrowing the destination gave most of that
    back — `java` 32207 → 31503, **−2.2 %**, encode unchanged at 17007; `kotlin`
    33683 → 33033, **−1.9 %**, encode 17201 both ways — leaving `java` **+2.0 %**
    and `kotlin` **+0.9 %** against where each sat before the rule. What that
    residue is has not been attributed: the guards at the ten non-array positions
    and the narrowing conversions are the candidates, and no measurement here
    separates them. The targets that keep
    the element callback anyway pay only for the comparison itself, which under a
    width bound is one or two relational tests — where the withdrawn reading
    needed a membership chain over the constants or a mask of the declared bits.
  - **Rollout.** All eleven backends enforce the bound. Ten emit it: `rust` (all
    four config combos), `zig`, `go`, `cpp` (both corelibs, both storage modes),
    `csharp`, `java`, `kotlin`, `dart`, `typescript` and `python`. `c` enforces it
    through its descriptor without emitting anything, as above. Every one of the
    ten reaches all twelve stores for a message that ARRIVES whole; the single
    element none of them can see — `cpp`'s pure-corelib bitfield row — is the
    corelib gap listed above.
  - **`kotlin` is the one target that had a bound before this rule, and it was the
    wrong one.** It checked an enum against the signed 32-bit range — the *wire
    type's* ceiling, which happens to coincide with the `Int` a scalar enum is
    held in, so the bound and the storage looked like one fact. §1 settles exactly
    that confusion: the field is bounded by the width its constants imply, not by
    its carrier's range, and the bitfield beside it, which had no check at all, is
    bounded by the `u8` its highest `pos` implies. Its ARRAY positions now hold the
    element at the implied width, which is the same two facts coinciding again —
    and the guard stays emitted there all the same, because what makes the storage
    narrow is a choice this backend made and not what the rule rests on.
  - **The `go` defect that sat next to this rule is closed (generator#609).** A
    wrapper-array element was materialised by `sofab.NewMessageSeq`, which
    appended a ZERO value, and generated code applied no defaults to it -- nor to
    a nested struct field at all: `New<Msg>` seeded the message's own fields
    only. The struct's `Serialize` compared its members against the SCHEMA
    defaults, so a fresh message was not empty on the wire, an absent nested
    member decoded as 0, and an interior element omitted for equalling its
    default (§5.1) came back as 0 (`[9, 1]` → `[0, 1]`). Every struct/union type
    whose members declare, at any depth, a default other than Go's zero value
    now gets an unexported `setDefaults()`; `<Msg>__New` calls it per such field,
    and a struct/union array hands it to corelib-go's `NewMessageSeqInit`
    (corelib-go#147), which seeds every slot it creates -- the gap and the slot
    at the id -- and never re-seeds a reopened one (§7.4). The gap fill stayed in
    the corelib (§8: the loop is schema-independent; only the defaults are the
    schema's), which is why this is not the generated collector wrapper this
    paragraph once proposed. A type whose declared defaults are all zero gets no
    method and keeps `NewMessageSeq`: its zero value IS its default, and the
    bench schemas generate byte-identical Go. The corelib's `init != nil` test
    costs +24 / +18 Ir per decode on the `go` / `go-unbounded` rows (45 056 →
    45 080, 39 526 → 39 544), inside the results.txt hysteresis.
- **The zig half closes generator#517 with the same guard.** Before it, all
  twelve enum/bitfield stores reached a bare `@intCast` and the two build modes
  disagreed about the same bytes: a Debug/ReleaseSafe harness **aborted** with
  "integer does not fit in destination type" while the `--release=fast` build the
  conformance suite ships stored the truncated value and reported `Ok`. Neither
  outcome is a verdict. One missing guard, two defects, one fix — and the reason
  a conformance case for it has to run in the ReleaseFast harness, where the
  verdict is observable, rather than in Debug, where it would report a crash.
- **One schema-validity rule sits beside the decode bound, and it is about naming
  rather than about validity.** An `enum` field **MUST** either declare a
  `default` naming one of its constants, or belong to an enum declaring a constant
  with the value `0`. `checkEnumField` in `internal/parser/validate.go` enforces
  it for every id scope, and `schema/README.md` §4 carries it as the
  absent-`default` half of `defaultMatchesEnum`. It follows from §2 and §4 rather
  than from §7.1: §2 initializes a field with no `default` to its type's zero
  value and a sparse encoder omits the field at exactly that value, so absence
  reconstructs `0` — a value the declared width admits, but one the schema gives
  the author no name for unless a constant carries it. It binds a **field**: an
  array of enum needs no counterpart, because `count` is a capacity and nothing is
  padded to it (§11), so an array with no `default` initializes empty rather than
  to a run of zeros. A `bitfield` needs none either — its zero is "no flags set".

  **An `enum` declaring NO constant is refused outright**, in `validateEnumDef`.
  A declaration that names no value is not a usable type: no field of it could be
  given a default, and every value it decoded would be unnameable. The bitfield
  twin is NOT an error — an empty `bits` map declares no flag, its implied width
  is `u8`, and `0` is the combination it does state.

  The same distinction governs an authored **array-of-bitfield element default**,
  which `internal/parser.checkMaskElem` compares against the DECLARED MASK
  (`v &^ mask`) and not against the implied width. That is deliberately narrower
  than the decode bound and deliberately not it: an element default setting a bit
  no flag declares is a combination the schema offers the author no way to name or
  read back, while the same value arriving on the wire is one every decoder in the
  family accepts.
- **`cpp` needed a different shape from the rest.** corelib-cpp's typed `read()`
  ends in `value = static_cast<T>(raw)` — the mask itself, applied where
  generated code cannot see the raw value. A narrow destination therefore reads
  through a 64-bit temporary and range-checks before the store. §7.3 is
  unaffected: `read()` derives its expected wire type from signedness alone, so
  `u64` and `u8` frame identically and a contradicting tag still stores nothing.
  A scalar `enum` and `bitfield` take that same shape for their declared-width
  check — including the `if (is.read(_v))`, which those two used to skip, writing
  the zero-initialized temporary into the member on a §7.3 skip.

**`cpp` array elements are covered by arming the corelib, not by inlining.**
`IStream::readArray` converts elements *inside* corelib-cpp
(`sp[i] = static_cast<Elem>(raw)`), so the raw value never reaches generated code
and the scalar temporary does not carry over; routing arrays through a wide
temporary would defeat the bulk/zero-copy path the maxspeed profile exists for.
corelib-cpp therefore takes the bound as an argument and the generator hands it
in (`ElemBound::of<E>()`), so the check runs at the point of conversion. Left at
its default the argument is unarmed and the unbounded decode runs — the defect
this closed. An `enum` and a `bitfield` element hand in an explicit
`ElemBound{lo, hi}` instead of the type-derived one — the width their declaration
implies, which the type of the destination container does not state (§1,
generator#516) — and the argument carries it whole, so nothing is left for a
second pass over the assembled array. Floating-point elements are excluded by construction: instantiating
the helper for a `float` would cast `numeric_limits<float>::max()` to `int64_t`
in a constexpr context, and the corelib ignores the argument for a non-integral
element in any case.

This is the shape worth reaching for whenever a bound cannot be observed from
generated code: hand the schema fact to the corelib rather than re-deriving the
wire in the backend. It is what `c` and `c-cpp` have always done through their
descriptors, and why those two were conformant from the start.

Reproducers (Crucible F-0033, codegen defect G-0026, generator#266): `00 ff 7f`
is id 0 / `u8` / value 16383 and must be `INVALID`, as must 256 into a `u8` and
70000 into a `u16`; the in-range control `00 ff 01` (value 255) must still decode
and round-trip unchanged.

#### Decode verdict: a contradictory wire type is SKIPPED, not fatal (§7.3)

MESSAGE_SPEC **§7.3** requires a field whose header wire type is not the one its
declared type maps to (§1) — for `fixlen`, including the **subtype** — to be
**skipped**, exactly as a field with an unknown id is skipped. It is a framing
mismatch, not a malformed message: the header itself is well-formed, so the
decoder stays synced and simply does not deliver that field. Note this is a
*type* check, never a value-range check — `u8`/`u16`/`u32`/`u64`/`boolean`/`enum`/
`bitfield` all map to the unsigned-integer wire type, so a header carrying it is
well-formed for any of them. The **value** carried by such a header is a separate
question, decided later and by a different rule: see the over-width verdict
above, whose guard deliberately sits *behind* this skip so that a §7.3 mismatch
never reaches it.

The generated readers are **schema-typed**: each case arm calls the reader for the
field's declared type. That reader assumes it is only invoked for its matching
wire type, so the dispatch must check before reading. Who does the check differs
by family (generator#174, Crucible F-0020):

- **Python** — the generated dispatch compares the delivered header against the
  expected wire type **plus the fixlen subtype** where the wire type alone is
  ambiguous (`fp32`/`fp64`/`string`/`blob` all share `Fixlen`, and the fp arrays
  share `ArrayFixlen`), and skips on a mismatch. Without it the *whole* decode
  fails, because corelib-py rightly raises `SofaStateError` when a caller asks
  for a type the field does not carry — a caller error the generated code should
  never provoke.
- **Both C++ paths** — the comparison lives in the **corelib**, inside the typed
  read itself: `is.read(x)` knows both the tag it declares and the one that was
  delivered, so a contradicting field is skipped there and the generated
  `deserialize` carries no wire comparison at all. `corelib-cpp` decides inside
  every read; the `c-cpp` wrapper's C decoder unbinds a contradicting read and
  skips the field like an unknown id. Where an arm must touch its destination
  *before* binding it — sizing a string or blob, resetting an array, emptying a
  wrapper sequence — that preparation moved into the read too
  (`readString`/`readBlob`/`readArray`/`readSequence`), because a check is only
  a check if it precedes the side effect it protects. §6.6 later moved the
  **sizing** half back out of the codec, into the `sofab::` helper the generated
  arm actually calls (§9.3 family 4), and the ordering survived the move intact:
  the helper consults the tag, the schema bound and the receiver cap itself before
  it sizes anything, so a mistyped or over-long occurrence still reaches no
  allocator and leaves the destination as it was. This is the "seam"; it
  replaced a generated guard per field arm, whose earlier failure mode in
  C++ was *silent*: `read<T>` zig-zags on
  `T`'s signedness rather than the wire type, so a `Signed` header on a `u8`
  field yielded the raw un-zig-zagged varint.
- **C** — the C object API is descriptor-driven, so the corelib makes the
  decision: `sofab_object_field_cb` compares the descriptor's expected wire opt
  against the delivered one and leaves `target_ptr` NULL on a mismatch, letting
  the istream skip the field (corelib-c-cpp#101). No generated guard, and none
  possible — the generator emits descriptors, not dispatch. Note this covers the
  **C** target only: C++ over `c-cpp` drives `istream.c` directly, not the object
  API, so it does not inherit the fix (see the gap below).
- **TypeScript** — settles it *structurally*, like the group below. corelib-ts
  resolves the fixlen word itself and dispatches to distinct typed callbacks, so a
  contradictory header lands in a callback whose id switch has no case for that
  field and evaporates. Two cases the wire type alone does not settle keep an
  explicit test: an ARRAY header, where `arrayBegin`'s `kind` separates the four
  element kinds that share one wire type, and a bounded fixlen SCALAR, where
  `fixlenBegin`'s `subtype` keeps a `string` arriving at a `blob` id from being
  bounded by that field's `maxlen`.
- **Go, Rust (std + `no_std`), C#, Java, Zig** — conformant *structurally* for
  every mismatch but one. Their corelibs resolve the fixlen word themselves and
  dispatch to *distinct typed callbacks* (`Float64` vs `String`, …), each
  defaulting to a no-op. A contradictory header therefore lands in a different
  callback, whose id switch has no case for that field, and evaporates — no
  generated check, nothing to get wrong. The **one** exception is an integer
  **array** delivered to a **scalar**-declared id of the same signedness, which
  needs an explicit guard on five of the six (see below).

#### A skip must contain the whole subtree, and leave no residue behind it

§7.3 says a contradicting field is skipped "exactly as a field with an unknown id
is skipped", and CORELIB_PLAN §5.2/§4.9 say what skipping a *sequence* means:
the entire sub-sequence is consumed and discarded, descending into nested
sequences. A skip is therefore not just "do not store this header" — it has two
further obligations that the flat-visitor backends each got wrong in a different
way (Crucible F-0044/F-0045/F-0046/F-0047, generator#268/#270/#271/#272).

**Containment: the children go with the parent.** A flat visitor tracks its
position in a `cur` scope variable, and its `sequence_begin` dispatch had no
default arm — an id the schema does not declare here left `cur` on the enclosing
scope, so the skipped sequence's *children* bound into it. A child id 3 inside an
unknown sequence set the root's own field 3; a sequence opened at a string-array
element position bound its string as that element. The fix is one shared shape: a
**dead scope** (`_Loc::Dead` in rust, `.dead` in zig, `_DEAD` in java/csharp,
`DEAD` in kotlin) that no callback arm matches, so the whole subtree is discarded — a nested sequence
inside a dead subtree matches no arm either, so it stays dead, and the live scope
is restored at the matching end. Dart reaches the same result one level up: its
collectors inherit a shared base whose `onSequenceStart` returns `null` instead
of the corelib's descending `this`, beside the `onStringBytes` no-op that is there for exactly the
same reason.

This has to hold **even for a message that declares no sequence at all**. Neither
corelib skips the subtree on its own — corelib-rs's trait default is a no-op and
corelib-zig only checks `@hasDecl` — so a visitor that omitted the override let an
unknown sequence's children arrive with `cur` still on root. Both backends now
emit `sequence_begin`/`sequence_end` unconditionally.

**No residue: the counters must not stay armed.** `array_begin` armed its §7.3
discard and fill counters on the wire kind *family* (`Unsigned | Signed` in one
arm), so an `ArrayUnsigned` header at a declared `i8[]` was skipped but left the
fill counter armed — and the next bare scalar was absorbed into that array. The
same collapsing let a schema `count` be applied through a wildcard-kind arm, so an
`ArrayFixlen` header at an integer id was measured against a bound belonging to a
field it is not. Both are fixed by keying **one arm per wire kind**, which makes
the §7.3 check decide in the match itself — before any counter is armed and before
any bound is applied, the order CORELIB_PLAN §4.8 requires.

**And it must cost nothing to come back from.** A skipped subtree is the one
place where wire depth is unbounded by the schema: `MAX_DEPTH` is 255
(CORELIB_PLAN §4.9/§6.2) and an unknown sequence — which forward compatibility
*requires* a decoder to accept — may nest arbitrarily inside a known one. A
backend whose scope stack is fixed-capacity and sized from the **schema** (the
reachable frame count) therefore had a bound that the **wire** could exceed:
`rust` `no_std` stacked every opened sequence into a `heapless::Vec<_Loc, N>` and
dropped the push's `Result`, so past `N` the push did nothing, the matching pop
restored the *wrong* scope, and a field written after the unwind bound nowhere —
accepted, and silently missing a field (generator#283 / Crucible F-0055).

The rule that removes the mismatch: **only live scopes are stacked.** Every scope
inside a dead subtree is dead, so the stack was recording nothing but the level to
return to; a `u16` counter (`dead`) records that for any depth, and what stays on
the stack is one entry per live scope entered — a chain the frame count bounds.

No other backend had the mismatch, for three different reasons: `c`/`cpp-c-cpp`
never push for a skipped subtree at all (an unknown id matches no descriptor
field, so no object decoder is taken and the istream skips the subtree itself),
`zig` sizes its stack by *wire* depth (`[256]_Loc`), and `java`/`csharp`/`kotlin`
grow theirs. The generalization for any new flat-visitor backend: if the scope
stack is bounded by the schema, skipped levels must not be stacked — and a bounded push
must never have its overflow discarded.

`rust` std now has a schema-sized stack too: a fixed `[_Loc; D+1]` plus an `sp`,
where D is the depth of the deepest frame (one per sequence_begin that enters a
live scope). It replaced a `Vec<_Loc>` that allocated at the first
`sequence_begin` of every decode — the one heap allocation left in an
`allow_dynamic: false` decode. D+1 is exact, not slack: with `cur` on a depth-d
frame the stack holds d entries, and the sequence opened there — deeper frame or
skipped subtree — pushes the (d+1)th. Only an over-index / over-cap wrapper element
(`inv`/`lim` already set, both dominating `err` at every verdict) keeps `cur` on
its array frame and so can push further; the push is a `get_mut`, and its overflow
takes the no_std arm — `err`, and the level entered as a skipped subtree — never an
out-of-bounds index. `tests/conformance/rust/decode_stack_depth.rs` pins the size
from both sides (the longest well-formed chain decodes; a stack one short answers
`BufferFull` on it).

The lesson generalizes: a skip is only correct if it is *scoped* (children go with
it), *inert* (it arms nothing that a later field will read), and *free to unwind*
(it consumes no schema-sized resource).

#### The one mismatch structural skip cannot catch: an array at a scalar id

For `rs`, `rs-no-std`, `cs`, `java`, `kotlin` and `zig` the structural skip has a
blind spot (generator#183, Crucible F-0021). Those corelibs stream an integer
array's elements **one by one through the very `unsigned(id, v)` / `signed(id, v)`
callbacks a lone scalar uses**, announcing `arrayBegin(id, kind, count)` first as
context. This is a deliberate zero-extra-allocation streaming design —
`corelib-rs-no-std` and `corelib-zig` depend on it for heap-free decode — but it
means an `ArrayUnsigned` header at an id declared `u8` delivers its elements into
the *matching* callback, where the id dispatch stores them. Every other mismatch
skips because it arrives at a *different* callback; an array of the same
signedness has no different callback to fall through to. (`go` is unaffected: its
corelib hands arrays to a distinct array-shaped visitor entry point.)

The fix is **generator-only** — all five corelibs already announce `arrayBegin`
with the count before any element, so the generated visitor only has to consult
it. Every backend emits the same two-part shape:

- in the generated `arrayBegin`, arm a per-visitor counter: `askip = count`
  unless the `(scope, id)` pair declares a native array **of the announced
  `kind`**; `0` otherwise. The fp kinds are armed too, not just the integer ones:
  an fp array's elements reach the `fp32`/`fp64` callbacks, which a scalar
  `fp32`/`fp64` field shares (generator#193), so the same blind spot exists there.
  The exceptions are `rust` with `corelib: rs` and `zig`: their float elements arrive
  at a run callback (`fp32_run`/`fp32Run` and the fp64 twins), which no scalar
  shares, so no fp header arms `askip`, nor `afill` on `zig`.
- in `unsigned` / `signed` (and `fp32` / `fp64`), discard while armed:
  `if askip > 0 { askip -= 1; return; }`.

**Arm only a kind whose element callback this visitor actually declares**
(generator PR #439 for `zig`, generator#440 for `rust`). The counter is spent by the
element callback, and the callback is *conditional*: `corelib-zig` guards every
element call on `@hasDecl`, and `corelib-rs`/`corelib-rs-no-std` give `fp32()` and
`fp64()` **default no-op bodies** that a generated visitor overrides only for an
fp kind the schema uses (in the `no_std` profile it must not override the others —
they are behind Cargo features). Arming for a kind the visitor does not declare is
therefore not merely redundant, it is *wrong*: nothing can spend the counter, it
survives the array, and the next field of a kind that **is** declared drains it and
is swallowed — silent data loss on a fully bounded schema, decoding `COMPLETE` with
a default where a value was sent. Nothing is delivered for such a header, so
nothing is owed a discard and `0` is both correct and cheaper. `unsigned`/`signed`
are always declared, which is why only the fp kinds were ever affected; `rust` was
the narrower of the two, needing a schema that mentions **one** fp kind and not the
other for the hole to open.

The blind spot this closes is a *second-order* one, and worth stating as a rule for
any new flat-visitor backend: a discard counter is only safe when the code that
spends it is emitted unconditionally, or when arming is gated on exactly the same
condition as the spender. A test that asserts only "the skipped field kept its
default" passes with the defect present — the loss lands on the *next* field, so
the assertion has to name that field's value, in **one** wire image.

It self-terminates on the announced count, so no array-end callback is needed; it
survives a feed chunk boundary because the counter lives in the generated visitor
object; a legitimately declared array is disarmed and stores normally; and a real
scalar at the same id *after* the array still decodes, because the counter has
reached zero by then. Two profile-specific wrinkles: under `rs-no-std` the guard
is emitted only when the schema turns on the `array` Cargo feature (without it
that corelib cannot decode an array wire type at all, so no element can reach a
scalar callback, and referencing the feature-gated `ArrayKind` would not
compile); and Zig rejects unused function parameters, so `arrayBegin` takes `id`
only when the message has an integer array to disarm for. On the four backends
whose `arrayBegin` was previously emitted only for messages that *have* a native
array, it is now emitted whenever the guard needs somewhere to arm itself.

#### A fixlen array's element subtype decides before any schema bound (§4.8)

An array header carries a wire *kind*; for the fixlen array wire type it carries
a second word, the `fixlen_word`, which says whether the elements are `fp32` (4
bytes) or `fp64` (8 bytes). CORELIB_PLAN §4.8 fixes the order in which those are
consumed: **count** (a format ceiling only) → **`fixlen_word`** → a §7.3 skip on
a contradicting subtype, *without* applying the schema `count` → the schema bound
only for a field that survives that test.

Generated code could not express that, because the array-header hook fired
before the `fixlen_word` and reported a collapsed `Fixlen` kind — which says the
array is a fixlen array but not whether its elements are `fp32` or `fp64`. An
`fp64` array arriving at a declared `fp32[N]` slot was therefore indistinguishable
from the real thing: it was measured against `N`, and an over-count turned a
*skippable* contradiction into `INVALID`. Sizing the declared container from it
was the same error in the other direction.

The push-API corelibs changed to make the rule implementable (Crucible F-0042,
generator#259). The hook now fires **after** the `fixlen_word`, and `ArrayKind`
is `{Unsigned = 0, Signed = 1, Fp32 = 2, Fp64 = 3}` — the collapsed `Fixlen`
member is gone. The ordinals are normative and shared family-wide; `corelib-ts`
is the reference. Two corelibs gained a `kind` parameter they never had
(`corelib-go`'s `ArrayBegin(id, kind, count)`, `corelib-dart`'s
`onArrayBegin(id, kind, count)`).

Every push-API backend therefore emits **one arm per wire array kind**, and a
declared fixlen array appears only under the arm for its *own* element subtype.
Three things live inside that arm and nowhere else: the schema `count > N`
reject, the receiver-side `max_dyn_array_count` reject, and any sizing or
clearing of the declared container. A header of a non-matching kind falls through
to the discard counter and is consumed without touching the field. Integer arrays
are unaffected — that path has no second word.

`c`, `cpp` and `python` need no change: their descriptor and pull APIs already
deliver a field after both words, which MESSAGE_SPEC §7.3 explicitly blesses, and
they are the differential control for this behaviour.

One gap is deliberately left open: **rust still keys its integer-array arms
kind-agnostically**, so an fp header arriving at a declared *integer* array id
still applies that field's bound and clears it. That is the generator#254 /
Crucible F-0039 face, fixed for `java` and `csharp` only and never for `rust`; it
is a different codegen path and is tracked on its own. The other five backends
key their integer arms too.

#### Who can satisfy §7.3, and why (audited)

The obligation lands differently depending on **who decides a field's type**, and
that is a property of the corelib, not of the backend. Three models exist:

| model | corelibs | who checks | §7.3 status |
|---|---|---|---|
| **corelib dispatches by type** — the corelib resolves wire type *and* fixlen subtype, then calls a distinctly-typed callback | go, dart, rs, rs-no-std, cs, java, kotlin, zig | nobody, *except* for an integer array at a scalar id: the six that stream array elements through the scalar callbacks need the generated `askip` guard (generator#183). `go` and `dart` are exempt even there — their corelibs deliver a native array *whole* through a distinct `on*Array` callback, so an array at a scalar id skips structurally too | structural ✅ (+ `askip` on rs/rs-no-std/cs/java/kotlin/zig) |
| **descriptor / object API** — the generator hands the schema to the corelib as a table | c (`c-cpp` object API) | corelib, against the descriptor (mask `0x3F` = wire type + subtype) | ✅ |
| **generated code pulls by id** — the corelib delivers `(id, …)` and generated code chooses the reader | python, typescript | **generated code**, so the corelib must expose the delivered type at the decision point | ✅ all |
| **corelib decides inside the typed read** (the seam) — generated code names the type it wants and the corelib compares before it acts | cpp, cpp-over-`c-cpp` | corelib, in `read`/`readString`/`readBlob`/`readArray`/`readSequence` | ✅ |

Only the third model puts the burden on the generator, and it is the only one
where a gap was possible — the corelib must surface enough type metadata for the
guard to be written at all. CORELIB_PLAN §5.2 already requires exactly that
("the decoder notifies the **field handler** … with the field's *identity and
type metadata*", with **Skip** as a first-class handler outcome), so the two
gaps that once existed here were shortfalls against that contract, not missing
features. Both are now closed:

- **python** — `Field.type` + `Field.subtype`. ✅
- **cpp** (`corelib-cpp`) — was `wire()` + `fixType()` (corelib-cpp#43); the
  decision has since moved inside the reads themselves, so generated code needs
  neither. ✅
- **typescript** — was `Cursor.wire` + `Cursor.fixSub` (corelib-ts#58); with the
  cursor withdrawn the decision moved into the visitor's own header hooks, which
  carry the announced `subtype` (`fixlenBegin`) and the announced element `kind`
  (`arrayBegin`, where `ArrayKind` names `Fp32`/`Fp64` directly). ✅
- **cpp over `c-cpp`** — likewise: `wire()` + `fixType()` were added with the
  same `sofab::Wire`/`sofab::Fix` surface as `corelib-cpp` (corelib-c-cpp#104),
  and are now used by the corelib's own reads rather than by generated guards.
  The C decoder underneath skips a contradicting read instead of reporting a
  usage error (corelib-c-cpp#111), which is what made that possible. ✅

All twelve target/corelib combinations now pass the four §7.3/§7.4 vectors (a
`fixlen`-subtype mismatch and its control, plus the two §7.4-interaction cases
below) — `dart` joins the group that settles them structurally (its corelib
dispatches by resolved type to distinct callbacks, including a distinct `on*Array`
for native arrays, so no generated guard is needed; §9.3 family 2). The two combinations that previously failed — TypeScript on the subtype
vector, and `cpp`/`c-cpp` on *any* contradictory wire type — are covered by the
corelib accessors above and the generator guards keyed off them; the conformance
harnesses assert all four on every target, no longer gated. The backends carrying
the `askip` guard (`rust`, `rust`/`no_std`, `csharp`, `java`, `kotlin`, `zig`)
additionally assert the array-at-a-scalar-id pair — an unsigned array at a `u8`
id and a signed array at an `i8` id, each with a correctly-typed control that
pins the counter's self-termination.

##### The §216 header hooks re-opened §7.3 for the "structural" backends

"The corelib dispatches by type, so §7.3 is structural" holds for the *value*
callbacks — it does **not** hold for the header hooks generator#216 added, because
those fire **before** dispatch, at the count/length word, which is the whole point
of them. A `maxlen` guard written there sees only `(id, subtype, length)`: the
corelib has resolved the wire subtype but cannot know the **declared** one, which
is schema knowledge only the generated code has. Comparing `length` alone
therefore measures a *contradicting* fixlen value against the declared field's
bound and rejects it, where §7.3 requires it be **skipped** (generator#224: an fp64
— 8 bytes — landing on a `blob` with `maxlen: 4` came back `INVALID`, and the same
un-gated shape rejects any string↔blob mismatch longer than the bound).

The rule for any header-hook guard: **gate the bound on the declared subtype**
(`subtype == string && length > N`), never on length alone. Applied to:

- **dart** — `if (subtype == sofab.FixlenType.string && length > N) e.inv = true;`
- **go** — `if subtype == 2 && length > N { return sofab.ErrInvalidMsg }`
  (corelib-go keeps its fixlen-subtype constants unexported, so the generated
  guard spells out the §4.6 wire values, which the format fixes).
- **cpp** — the descriptor row carries the subtype rather than the guard:
  `{.wire = sofab::Wire::Fixlen, .subtype = sofab::Fix::Blob, .bound = N, …}`,
  and `measureField` matches it alongside the wire type (generator#229, below).

The array hooks (`onArrayBegin`/`ArrayBegin`) get no analogue: an array's wire
type already selects the callback, and the fixlen-array *element* subtype is
checked by the element callbacks the corelib dispatches to.

That last point is a **known, deliberate asymmetry**, uniform across the family
rather than a per-backend gap. For a fixlen array the `count` word precedes the
`fixlen_word` on the wire, so at the moment the count bound is decided the element
subtype is not yet known — dart/go's hooks are handed `(id, count)` and nothing
else, and cpp's `measureField` would have to defer its `ArrayFixlen` count check
past the element-size word to see it. So an fp64 array arriving at a declared
`fp32[] count: N` is **skipped** when its count is within `N` (§7.3, measured
identical on cpp and go) but reported **INVALID** when its count is above `N` —
the over-count guard fires first, on a field §7.3 says is not that field's value
at all. Deciding whether §5.2 should defer here (with the subtype unknown, more
bytes genuinely could still make the field skippable) is a MESSAGE_SPEC question,
not a codegen one; until it is settled the family stays uniform. Tracked with the
measured vectors in **#232**.

Three adjacent findings from the same audit:

- **go, HeaderVisitor is all-or-nothing.** `sofab.HeaderVisitor` declares *both*
  `ArrayBegin` and `FixlenHeader`, and the cursor reaches them through a single
  `v.(HeaderVisitor)` assertion. Emitting only the method a message happens to
  need left that assertion **failing**, silently disabling every header reject —
  so a message with a `maxlen` but no counted array (or the reverse) still folded
  over-bound+truncated to `INCOMPLETE`, the generator#216 defect it was supposed
  to fix. A type with any bound now gets both methods; the one with no arms is an
  empty switch. A bound-free type still implements neither, so the max-speed path
  is unchanged.
- **cpp (pure profile) had the same §7.3 hole, in the measure-phase schema rather
  than a header hook — fixed in generator#229 + corelib-cpp#51.** `FieldBound`
  carried `id` + `wire` + `bound` and no subtype, and fp32/fp64/string/blob all
  share `Wire::Fixlen`, so the measure check (`fb->wire == Wire::Fixlen && len >
  fb->bound`) matched a *contradicting* subtype and rejected it — an fp64 landing
  on a `maxlen: 4` blob came back `INVALID` where the deliver path (which does
  gate on `is.fixType()`) and every other backend skip it. `FieldBound` gained a
  `subtype` member that `measureField` matches alongside the wire type, and the
  generator emits it on every `Wire::Fixlen` row. The member defaults to
  `Fix::Fp32` — a subtype no *bounded* fixlen field can declare, since only
  string/blob carry a `maxlen` — so an unset subtype disables that row's bound
  instead of misapplying it, and the array/sequence rows that never read it are
  unchanged. This is the whole §5.2-vs-§7.3 interaction: a skipped field carries
  **no** bound, so it is measured for completeness only (a truncated skipped field
  is `INCOMPLETE`, never `INVALID`), while a *matching* subtype keeps the full
  anti-folding order.
- **typescript is clean by construction** — the `maxlen` verdict lives in
  `fixlenBegin` and is gated on the announced `sub`, so a mismatched subtype is
  skipped and never measured against this field's bound at all.

#### Decode verdict: a repeated field id — scopes merge, wrappers replace (§7.4)

MESSAGE_SPEC **§7.4** defines what a decoder does when a field id repeats within
one scope: the **last occurrence wins, per field id**. The consequence differs by
what the field *is*:

- A re-opened **sequence continues its scope** — `struct` members therefore
  **merge**, and children set by an earlier opening whose ids do not recur are
  **retained**. A `union` continues only its **held** option: a re-opening that
  carries **another** option replaces it, and nothing of the old option is
  retained (§7.4.1, see *Decode verdict: a union holds one option*).
- An **array wrapper is the exception**: it *is* the array's value (§5), so a
  later occurrence **replaces it whole**.

Both halves are decode-side only; encode never emits a repeated id. Who enforces
them (generator#175, Crucible F-0019):

- **Nested `struct`/`union` must decode *into* the existing member** (for a
  union: into its held option, when the child continues that option). Most
  backends already did (C++ `is.read(nested)`, Go `return &m.Nested, nil`).
  **TypeScript** did not: its case arm assigned a *fresh* object built by the
  per-type from-decoder, so the earlier opening's children were discarded. The
  decode loop now lives in `_decodeInto<T>(c, o)` — `_decodeFrom<T>(c)` is the
  fresh-object entry point that delegates to it — and the nested case calls
  `_decodeInto<Child>(c, o.member)`. The member is always constructed (the class
  declares it with a `new T()` default), so nothing is allocated on that path.
  (Both were `static` methods on the generated class until generator#384 moved
  them to module level; the §7.4 shape is unchanged.)
- **Array wrappers must be cleared before filling.** The **C++** collectors
  (`_StrSeq`/`_BlobSeq`/`_MsgSeq` and their fixed `InlineVector` variants) place
  by element index or emplace in arrival order and never reset, so a second
  opening merged into the first one's elements; the generated case arm now emits
  a `clear()` before the read. Go already emitted the equivalent
  (`m.Field = m.Field[:0]`). Native scalar arrays need no clear — they read the
  whole array in one call, which already replaces.
- **C** distinguishes the two kinds by the `fixed_seq` flag the generator already
  emits for every wrapper array (`SOFAB_OBJECT_DESCR_SEQ`, required since
  corelib-c-cpp#96). That flag is what lets `object.c` reset a wrapper's slots on
  open while structs keep merging and a union continues its held option
  (corelib-c-cpp#101; the option switch is §7.4.1) — so this target
  needed **no generator change**, only the descriptor kind it already emits. This
  supersedes the "C needs a new descriptor kind" reading in generator#175.
- **A MATRIX ROW is an array too, and rust was replacing everywhere but there**
  (generator#509). The row a nested array's `array_begin` opens at `out[id]` is
  itself an array field, so §7.4 replaces it; rust's `fkNestedNative` arm grew the
  outer container to the row id and recorded the index but never reset the row, so
  the elements that followed pushed on top of the previous occurrence's. Measured
  on `corelib: rs`, `somematrix` (outer `count: 2`, inner `count: 4`) carrying row
  id 0 twice — `[1,2,3]` then `[4,5]` — decoded as `[[1, 2, 3, 4, 5]]` where go
  (measured), csharp, java and zig all produced `[[4, 5]]`. Two further
  consequences made it more than a value bug: the inner `count` is checked *per
  occurrence* at the header, so a merge carried a row past its own declared
  capacity (two legal occurrences of 3 and 4 summing to 7), and on the
  fixed-capacity profiles the surplus was silently dropped at the heapless
  capacity and the message **accepted** — `[[1, 2, 3, 4]]`, the cross-profile
  divergence §7.1 forbids. The arm now clears the row on open (`rowReset`), which
  restores the value, re-arms the bound and makes the `is_empty()` guard that
  generator#505 had put in front of the pre-size dead — with the clear ahead of it
  the length is always zero, so the reserve is unconditional and exactly `M` again.
  The clear is emitted on **every** profile, including the count-less arm that
  emits no pre-size at all: replacement is a semantics rule, not a sizing one.
  Pinned by `tests/conformance/rust/repeated_id.rs`, which builds the message with
  `sofab::OStream` — no shared vector can carry a repeated id, because §7.4 opens
  by forbidding producers to emit one.
- **AN ARRAY ELEMENT THAT IS ITSELF A WRAPPER ARRAY replaces too, and settling
  that took a family-wide pass** (generator#523). §7.4 does not distinguish the
  two row shapes — a row is an array field whether its elements arrive through the
  array callbacks or through a scope of their own — but every backend implements
  them in different code, and only the native row had been fixed. Re-measured on
  **all eleven** backends, on `matstr: array<array<string>>` carrying element id 0
  twice (`["a","z"]` then `["y"]`) and on `deep: array<array<array<u32>>>`
  re-opening element 0:

  | | wrapper row, before #523 |
  | --- | --- |
  | c, cpp, csharp, java, kotlin, typescript | **replace** (§7.4) |
  | rust, go, zig, dart, python | **merge** — `[["y", "z"]]` for `[["y"]]`, `[[[9], [3, 4]]]` for `[[[9]]]` |

  That corrects the tally #523 was filed with (three merge to two, "the majority
  is on the spec-wrong side"): **dart and python merged as well**, and cpp, c,
  typescript and kotlin were already right, so it was five to six the other way.
  Either way the spec decides and not the count — the interest of the tally is
  that four of the five were found only because the check runs everywhere rather
  than where the last bug was.

  Five fixes, in two layers, because the row index only exists where the row is
  placed:

  - **rust** grew a `wrapperRowReset` beside #509's `rowReset` — the `fkArrArr`
    arm now clears the row after the growth and behind the over-index reject. It
    has no pre-size to pair with the clear, and must not: a wrapper row announces
    no count anywhere on the wire, its length being highest present element id + 1
    (§5.1). This also ends the internal inconsistency #509 left, where
    `array<array<u32>>` replaced its row and `array<array<string>>` merged it.
  - **zig** resets the row slice (`sofab.arrays.at(path, id).* = &.{}`) in the arm
    `fkArrArr` shares with `fkStructArr` — one line keyed on the kind, because
    placement-at-id is what the two have in common and the reset is what they do
    not. No free: this backend decodes into an arena (§6.7.1), exactly as the
    field-level wrapper reset beside it already relies on.
  - **python** rebinds the slot (`_t[fid] = []`) in `arrSeqArm`, which serves both
    element kinds that open a scope; the child scope re-resolves its path through
    the index register, so it cannot be holding the old list.
  - **go** and **dart** needed no generator change at all: their row is placed by
    `corelib-go`'s `NestedSeq.BeginSequence` and `corelib-dart`'s
    `NestedSeq.onSequenceStart`, so the reset is the corelib's
    (`(*s.out)[id] = (*s.out)[id][:0]`, `out[id].clear()`). Go's truncation keeps
    the backing array, matching the `m.Field = m.Field[:0]` reset generated code
    already emits for a wrapper array's own field id.

  In every one of the five the reset sits **behind** the index decision and the
  growth, for the §7.3 reason below, and `MessageSeq`/`fkStructArr`/the struct arm
  beside it deliberately does **not** get one — that is the merging half, and the
  failure mode of each of these fixes is breaking it.

- **The coverage half, which generator#509 asked for and this section owed:**
  `tests/conformance/lib/check_repeated_id.py`, wired into all eleven suites
  (generator#523). It forges the repeated-id bytes itself — §7.4 opens by
  forbidding producers to emit one, so this is a decoder obligation no shared
  vector can carry — and drives each backend's `decode` and `streamdecode` verbs
  over one schema covering every array position at once: leaf native array, leaf
  value element, native row, wrapper row, a wrapper row one level down, and the
  struct element that must merge. Both halves in one run is the point: a backend
  that "fixed" replacement by resetting every re-opened element id passes the
  wrapper-row case and fails the merge. It runs on **every profile** of the
  multi-profile targets (four rust legs, four cpp legs, both python engines),
  because replacement is semantics and not storage — a heapless or inline-capacity
  row must clear exactly as a growing one does, and a profile-dependent §7.4
  answer is the cross-profile divergence §7.1 forbids. `tests/conformance/rust/repeated_id.rs`
  stays beside it, owning what the driver cannot reach: rust's typed
  `sofab::OStream`/`feed`/`finish` API against example.yaml's own field shapes.

**§7.4 interacts with §7.3, and the ordering is load-bearing.** The spec closes
the clause with:

> An occurrence skipped under §7.3 is **not** an occurrence for this clause: a
> correctly typed earlier occurrence survives a mis-typed later one.

For a struct this is free — a skipped occurrence simply never opens the scope.
For an **array wrapper it is a trap**, because the §7.4 fix is a destructive
`clear()`: if generated code clears the target *before* consulting the wire type,
a mis-typed later occurrence silently wipes a valid earlier array — turning a
loud failure into silent data loss. Every backend therefore places the reset
behind the type decision, though by different means:

- **cpp** (both corelibs) emits the §7.3 guard *above* the clear in the same case
  arm, so the guard's `break` skips it. This is why the c-cpp accessor and the
  guard had to land together (corelib-c-cpp#104): emitting the guard above the
  clear fixes the mis-typed-INVALID *and* the interaction at once — fixing only
  the INVALID would have converted a loud failure into the silent-data-loss
  variant.
- **typescript** collects into a fresh local and only publishes it (`o.f = arr`)
  after the loop, so a skipped occurrence never touches the member.
- **go, rust, zig, cs, java, kotlin, dart, python** put the reset *inside* the
  sequence-begin callback, which the corelib only invokes for an actual sequence
  header — so the wire-type dispatch shields it structurally. The same holds for
  the WRAPPER-ROW resets generator#523 added: each one sits behind its arm's
  over-index decision as well, which is the other direction the order is
  load-bearing in — a reset in front of a refused element id would wipe a valid
  earlier row on exactly the input that was supposed to be rejected loudly.
- **c** resets in `object.c`'s `FIELDTYPE_SEQUENCE` case, which sits after the
  descriptor wire-type check.

#### Decode verdict: a union holds one option (§7.4.1)

MESSAGE_SPEC §4.2 makes a union hold **exactly one** option and §7.4.1 says which
one a decoder keeps. A child whose id names option `o` and whose header **passed
the §7.3 gate for `o`'s declared kind** — wire type, fixlen subtype (`string` vs
`blob`, `fp32` vs `fp64`) **and** array kind (unsigned / signed / fixlen compact
array vs wrapper sequence):

1. if `o` is not the held option, `o` becomes held; a `struct`/`union` option is
   put at **its own** default (constructed or reset in place) before its payload.
   Every other kind is replaced whole by its payload anyway, so needs no reset.
2. the payload is applied exactly as for an ordinary field of that kind: a
   `struct`/`union` option continues its scope (the §7.4 merge), everything else
   is replaced.

A child skipped under §7.3 and a child with an unknown id **do nothing** — no
switch, no discard. Several children in one frame, a re-opened frame and an empty
frame are all legal, never `INVALID`.

**The switch is "select if not held".** It acts only when `o` is not held and
never resets, clears, re-emplaces or re-binds an option that already is, so it is
idempotent — which it must be, because the hook it lives in can fire **more than
once per occurrence**: per chunk (corelib-cpp delivers a split string/blob/array
once per chunk into the bound destination), on resume (corelib-cpp replays the ids
of the open sequence levels after a `feed` boundary; corelib-py replays
`on_*_begin`), and per delivery (Rust's `(total, offset, chunk)` callbacks). An
unconditional `emplace`/`set`/`reset()` there wipes the chunks already delivered —
the resumable-temporary trap. The §7.4 replacement of a held leaf or array option
by a *new* occurrence is not part of the switch: it stays that kind's existing,
already resume-safe per-occurrence logic.

**Placement.** The switch runs at the hook reached **only past the §7.3 gate**:

| option kind | hook that switches |
|---|---|
| scalar | the typed value callback, together with the store (after the width check); cpp over `c-cpp`: at the bind (`readMatch`), since the deferred value and its width check follow the callback — a width breach is INVALID for the whole message, so the early switch is never observed |
| string / blob, assembled then assigned (go, java, kotlin, csharp, rust, zig, typescript) | the completion store — never `fixlenBegin`, never a per-chunk branch |
| string / blob, bound in place (c via corelib, cpp, dart) | the header hook that binds the destination, after the subtype gate |
| any option, python | the typed value hook of that kind, or `on_sequence_begin` — never `on_field` / `on_schema_bound` / `on_array_begin` / `on_*_begin`, which a resumed read replays |
| compact array | the array header hook, after the kind/subtype gate |
| wrapper array, `struct`, `union` | the sequence-begin arm |

Where a corelib routes by id alone (TS `fixlenBegin`/`arrayBulk`, Go
`FixlenBegin`/`ArrayBegin`, Java/Kotlin/C# `afill`, cpp `is.fixType()`), the
generated subtype/kind gate runs **first** and the switch sits behind it. Where
the corelib can run that test itself and hand back the outcome — cpp over
`c-cpp`: `readMatch` for a scalar, the selecting `readString`/`readBlob`/
`readArray`/`readSequence` overloads that call a selector behind their own test —
the switch rides on the read and no gate is spelled: on a footprint target the
gate is paid per arm. A
zero-length string/blob must still switch; a corelib that does not call the
payload callback for `total == 0` switches at the header for that case only.
`tests/conformance/lib/check_union.py` (§12) forges every one of these shapes;
which backends pass it is the per-target table in §11 *Tagged unions*.

#### Decode verdict: invalid-UTF-8 strings are INVALID (strict, config-gated)

MESSAGE_SPEC §8 + CORELIB_PLAN §6.4 make a `string` **UTF-8 text** (`blob` is the
type for opaque bytes): an invalid-UTF-8 `string` that is *materialized* is the
`INVALID` decode outcome, enforced symmetrically (encode refuses non-UTF-8 with
`InvalidArgument`). The check is gated behind the corelib option **`SOFAB_STRICT_UTF8`
(default ON)** — a *validation policy, never a wire-format switch*, so peers with
different settings still interoperate on all valid data. **No silent U+FFFD in any
mode**: lossy replacement mutates the payload and breaks the byte-exact round-trip,
so it is forbidden. Skipped fields are never validated (validation runs only where a
string is read into a destination) — see *Placement* below, which is where the
codegen half of that rule lives. Where the string is materialized decides where
the generator carries responsibility:

- **Codegen-materialized Unicode targets (Rust, Java, C#, Kotlin) are always
  strict** — a Unicode string type cannot hold non-UTF-8 bytes, so its only non-mutating option
  is the strict constructor and the option is a documented no-op (always ON). The
  generator emits the strict path directly: Rust `core::str::from_utf8` (Err → the
  sticky `inv` flag → `InvalidMsg`; the two Rust profiles now agree, **subsuming
  #80**), Java an allocation-free `Utf8.valid` scan followed by the JVM-intrinsic
  `new String(…, UTF_8)` (the platform constructor alone is lossy), Kotlin the same
  pair against the corelib's `Utf8.valid` scanner and `ByteArray.decodeToString`
  (whose default settings substitute `U+FFFD`, which §8 forbids in every mode), C# a
  `UTF8Encoding(throwOnInvalidBytes: true)` (`Encoding.UTF8.GetString`
  is lossy) — invalid bytes throw the same `INVALID_MSG` channel as the over-count
  guards. No config key is threaded into generated code.
- **Codegen-materialized byte-container target (Zig)** — the destination is a
  `[]const u8` byte container (holding the message's own bytes since §6.7.1 /
  generator#412), so the corelib exposes a `utf8Valid(bytes)` primitive and the
  generator emits an **unconditional** call inside the string bind every storing
  arm goes through (`_takeStr`/`_takeStrCapped`: `!sofab.utf8Valid(src) →
  self.inv`, bind returns null, the store never runs). A payload that arrived
  whole is validated in the source chunk **before** it is copied, so an invalid
  string is never allocated and the validator does not re-read the copy; a
  payload split across feed chunks is validated once `PayloadAcc.push` has
  stitched it. The `SOFAB_STRICT_UTF8` gate lives
  inside the primitive (folds to `true` when compiled off), so generated code is
  identical across build configs and flipping the flag never regenerates it.
  `blob` elements are stored verbatim — the wrap is emitted only for `string`.
- **Corelib-materialized targets (c, cpp, py, ts)** build the string inside the
  corelib, so the check is corelib-internal; the generator emits no UTF-8 code for
  them. (`go` and `dart` were in this group until the skip-placement work moved
  them out — see *Placement* below.) Encode-side strictness is corelib-side for **every** target (the generator
  encodes via `os.writeString(id, value)` into the corelib's OStream).

**Placement — the destination is resolved first (normative, generator#257).** For
every codegen-materialized target the corelib delivers **all** string payloads to
the generated `string()` callback, an unknown id and a §7.3 wire-type contradiction
included: the push visitor, not the corelib, is what decides whether a payload is
materialized. So the callback must resolve the destination **before** it does
anything else — a `(scope, id)` match over the string-declaring fields and the
string wrapper-sequence rows, returning immediately when nothing matches. Only
inside a matched arm may it accumulate, transcode, validate, or set a sticky
invalid flag. Emitting the UTF-8 check ahead of that dispatch validates payloads
the message never reads, which is exactly what CORELIB_PLAN §6.4 forbids, and it
also lets a skipped payload's bytes enter the shared chunk accumulator where a
later declared field would inherit them. The schema-`maxlen` and receiver-limit
pre-checks are themselves destination-scoped, so they sit behind the guard and
§5.2's INVALID-over-INCOMPLETE ordering is unaffected. Zig had this order from the
start (as does kotlin, which was written to it); **rust, rust-no-std, java and
csharp were fixed to match** (Crucible F-0038, codegen defect G-0024). `blob` needs no such guard — it carries no encoding, so
there is nothing to validate on the way past.

The degenerate case is part of the rule: a message that declares **no string at
all** still gets the callback (the visitor interface declares it, and the corelib
still routes string fields at unknown ids to it), and every string reaching it is
skipped by definition — so its **body is empty**, not guarded. Decoding one only
to drop it is the same §6.4 violation with every string skipped instead of some.
Rust gets this for free (the callback is emitted only when the schema uses
strings); java, csharp and kotlin emit the empty body explicitly.

**go and dart moved too, as a two-half change.** Both corelibs used to hand the
visitor a *finished* language string, so the check sat inside the corelib and the
generator had no seam to guard. Each corelib gave up that check and exposed what
the destination needs instead, and each backend picked it up:

- **go** — `sofab.UTF8Valid(bytes) bool`, called in every arm that stores a
  string: the scalar fields. A wrapper-array element is materialized by the
  collector, which is corelib-go's `sofab.StringSeq` since generator#345 and
  validates it there. The primitive carries its own compile-time gate, so
  generated code calls it unconditionally and never depends on the corelib's
  build configuration.
- **dart** — the destination now comes first by construction: since
  corelib-dart#96 the visitor answers `onString(id, length)` with the field's
  `InlineString` (or `null` to skip), and the codec validates the bytes once the
  payload is whole — only for a destination it was handed, so a skipped string is
  never inspected. Generated Dart carries no UTF-8 code at all; the schema
  `maxlen` is a *byte* bound and is judged against the announced `length`.

Neither half is correct alone: the corelib half by itself accepts invalid UTF-8 at
a *declared* field, so the two land together.

Overriding the hook where a destination exists is still only half the property, as
dart showed (#265). A corelib's string hook has to keep a **validating default**
for hand-written visitors — they carry no schema, so every string they are handed
is one they wanted. Generated code is the opposite case, and a scope with *no*
string destination emitted no override at all and inherited that default: an
undeclared string reaching the top-level visitor of a string-free message was
rejected instead of skipped. The rule for any push backend is therefore that the
skip is emitted for **every** visitor scope, not only the ones with somewhere to
put a string — dart gets it from the corelib: since corelib-dart#96 every
`MessageVisitor` default, aggregates and sequences alike, is "skip", so a scope
with no string destination simply overrides nothing (`sofab.VisitorBase` carried
it before that, and an emitted base before corelib-dart#65);
java/csharp/kotlin emit the callback unconditionally with a
resolve-then-leave prologue (#258). Where a backend can make the property
structural rather than per-emission-site, it should: that is what stops the next collector class from
silently re-inheriting the default.

**A push backend has to decline the string, not just fail to store it
(generator#417).** The rule above — emit the skip for *every* visitor scope — is
about scopes with no string destination. Its mirror image is a scope that has
one: generated Python declined a header whose subtype contradicted the
declaration only on the ids it declared `string`, `blob` or a native array, and
let every other id through, on the reasoning that a value arriving at a typed
hook with no arm for it is dropped anyway. For a scalar that is true. For a
string it is not: on a visitor surface, *a field the visitor accepts is a field
it reads*, so accepting the header hands the codec a length to reassemble
against, bytes to copy, and — CORELIB_PLAN §6.4.4 — a UTF-8 verdict to take at
payload completion. §6.4.5 says validation runs only where a string is
materialized, "never on skip, in any mode", so the drop came one step too late:
measured against corelib-py on both engines and both decode surfaces, a fixlen
STRING payload at an id declared `fp64` (or `struct`) came back INVALID where
MESSAGE_SPEC §7.3 requires COMPLETE with the field at its default.

The first fix keyed on what the **wire** announces: one guard per scope that
declined a fixlen `string`/`blob` header unless the id declared one. That covered
the UTF-8 verdict and nothing else, and a string is not the only read that costs
something a skip does not (generator#575): every read is **capped** by the
receiver's `max_dyn_*` limits and, when the message ends inside it, held in the
**reassembly buffer**, which generated Python sizes to `MAX_FIELD_SPAN` — the
largest value the *schema* can carry, not the largest the wire can announce. An
unsigned array of 70000 entries at a `u32` id, at a struct id, at a wrapper
array's own id, or as an element of an array of structs was therefore read, and a
complete message came back `SofaLimitError`; truncated inside it, one 17 bytes
long came back `SofaArgumentError` instead of INCOMPLETE.

So the test is now **one arm per id, for every kind**, and the per-scope guard is
gone: every position the visitor handles — a field it declares and does not leave
to the destination table, or an array scope's element — declines a header whose
wire type (and, for fp32/fp64/string/blob, whose subtype) is not the one its
declared type maps to. A **sequence-framed** position (struct, union, wrapper
array) declines unconditionally: its well-formed header is a `SEQUENCE_START`,
which the corelib hands to `on_sequence_begin` and never to `on_field`, so
whatever reaches `on_field` there is mistyped — and a scope whose visitor-handled
ids are all sequence-framed collapses to a single `return False`. A string header
at a position declaring neither string nor blob is declined by that position's
own wire-type test, so `FixlenSubtype` is referenced — and imported — only where
a fixlen type is declared. The pull-style backends
(`go`, `dart`) resolve a destination before asking the corelib for bytes and
never had this shape; the push backends that already carry a #257/#258
destination guard in front of their string callback (`rust`, `java`, `csharp`,
`kotlin`) answer correctly for the same reason.

**The check-ON build has to be buildable, and for two targets it was not
(generator#417).** CORELIB_PLAN §6.4.2 lets a constrained profile default the
check OFF but still requires the target's CI to build and conformance-test the
check-ON configuration. The `c` target's emitted `Makefile` (`CORE :=`) and
`CMakeLists.txt` (`add_executable`), and the `cpp` target's `corelib: c-cpp`
`Makefile` (`COBJS`), listed `object.c`, `ostream.c` and `istream.c` and omitted
corelib-c-cpp's `src/utf8.c` — so `-DSOFAB_STRICT_UTF8=1` on a generated project
failed at **link**, with `undefined reference to 'sofab_utf8_valid'` raised from
`istream.c` *and* `ostream.c` (it breaks strict encoding too). corelib-c-cpp's own
`src/CMakeLists.txt` has carried `utf8.c` unconditionally throughout, so the
omission was the generator's. All three build files now list it unconditionally,
which is footprint-neutral: with the flag off every function in the translation
unit compiles away, and the emitted C++ `Makefile` already passes
`-ffunction-sections -Wl,--gc-sections`.

**Which builds a suite needs follows the corelib's DEFAULT, not the target's type
(generator#417).** Both `c`/`c-cpp` and `zig` are §6.4.1 byte-container targets,
both expose the switch, and in both the gate compiles the validator out of the
binary entirely — `#if SOFAB_STRICT_UTF8` around corelib-c-cpp's call sites in
`istream.c` and around the whole of its `utf8.c`, a comptime
`if (comptime !STRICT_UTF8) return true;` inside corelib-zig's `sofab.utf8Valid`.
What differs is which way each *defaults*. corelib-c-cpp is the footprint profile
and defaults it OFF, so the `c` suite and the two `c-cpp` legs of `cpp` build a
binary that cannot assert the declared half at all and need a second,
strict-built harness for the full table; corelib-zig defaults it ON, so one build
carries both halves. Neither target's opposite build earns a second harness for
the *skip* rows on its own: on both, generated code is byte-identical across the
two configurations — the emitted read calls the validator unconditionally and the
gate is entirely corelib-side — so a check-OFF harness re-runs the same generated
decision against a corelib arm the corelib's own suite owns. `c` and the `c-cpp`
legs still run the skip rows there, because it is the build they already have.

The validator is a real UTF-8 validator (rejects overlong forms incl. `C0 80`,
surrogates `U+D800`–`U+DFFF`, and code points above `U+10FFFF`; permits embedded
`U+0000`), and validity is a property of the **complete** payload — a multi-byte
sequence split at a chunk boundary stays `INCOMPLETE`, only a truncated-at-end or
malformed payload is `INVALID` (§5.2 anti-folding). This is tracked family-wide as
**issue #85**; conformance and the differential fuzzer run with the check ON.

**That timing is now normative, and the exception that allowed the other reading
is gone (documentation#33 → documentation#40).** CORELIB_PLAN §6.4 used to say a
decoder **MAY** report `INVALID` mid-payload for a byte that can never appear —
the one place §5.2's INVALID-dominates-INCOMPLETE precedence was allowed to pull a
verdict forward. It now says the opposite: a decoder **MUST NOT** report `INVALID`
before the declared length is reached; that input is `INCOMPLETE` until the payload
ends, and `INVALID` once it does. The reason is that this check is not a property
of the wire — `SOFAB_STRICT_UTF8` has a normative OFF mode, and validation runs
only where a string is *materialized* — so letting its timing decide the verdict
would make two conformant decoders disagree on accept-vs-reject.

**Nothing changes in the generator, and this is measured rather than assumed.**
Every backend's validation already sits behind reassembly: the check runs on the
value the accumulator returns, and the accumulator returns nothing while the
payload is short. Zig was the one implementation the finding named, so it is the
one worth pinning — generated `decode()` *and* the streaming `Decoder`, against
corelib-zig `main` with strict UTF-8 on:

```
mid-payload 0xa2, payload declares 2 bytes, 1 arrives
  whole -> INCOMPLETE      chunk 1/2/3/5/8 -> INCOMPLETE
control: the SAME byte in a payload that COMPLETES
  whole -> INVALID         chunk 1/3       -> INVALID
```

The control is what makes the first line mean something: without it, "INCOMPLETE
everywhere" is equally consistent with validation being compiled off.

### 9.4 Capability / value-width model

Footprint-tunable corelibs gate wire types behind build switches; the generator
must (a) only emit calls for the wire types a message uses, and (b) surface a
guard so a stripped corelib + a message needing a missing feature fails loudly.
The authoritative switch lists live in each corelib's README — the generator
only needs to mirror their *names* and gate on the schema's used features:

- **corelib-rs-no-std** — Cargo features (`fixlen`, `array`, `sequence`, `fp64`,
  `value64`); see its [README](https://github.com/sofa-buffers/corelib-rs-no-std).
  The generated crate sets `default-features = false` + the **full** wire-type set
  (not a schema-derived subset — see the §7.3 caveat below), emits the `Visitor`
  callbacks those types need, and a `require!` guard asserts the set.
- **corelib-c-cpp** — `SOFAB_DISABLE_*` macros (`FIXLEN`, `ARRAY`, `SEQUENCE`,
  `FP64`, `INT64`); see its [README](https://github.com/sofa-buffers/corelib-c-cpp).
  Generated C emits per-feature `#error` guards (only for features it uses); the
  C++ wrapper hard-requires FIXLEN+SEQUENCE and gates ARRAY/FP64/INT64.
  "Which features it uses" is read off the **lowered storage**, not off the schema
  kind, wherever the corelib gates on storage: `INT64` is needed by any
  `UNSIGNED`/`SIGNED` descriptor entry whose C member is 8 bytes wide, because
  that is what `element_size` carries and what `_load_uint` can no longer read.
  A kind list drifts away from that — `u64`/`i64` were on it while a bitfield
  backed by `uint64_t` (highest declared bit ≥ 32) was not, so such a schema built
  silently and failed per field at run time (generator#539). `fp64` is not part of
  it: a `double` is 8 bytes but its descriptor type is `FP64`, with a capability of
  its own. On the C++ leg the corelib carries this itself — `write<T>` static-asserts
  on any 64-bit `T` — so no generated guard is needed there.
- **Value width** — disabling 64-bit integers narrows the value type to 32-bit;
  a schema with no `u64`/`i64` field then builds against the smaller corelib.
- **Field ids narrow with the value width** — the field header is `(id << 3) | type`
  (MESSAGE_SPEC §4.3) and is accumulated in that same value type, so a 32-bit build
  caps the id at `UINT32_MAX >> 3` = **536,870,911** instead of the format's
  2,147,483,647 (CORELIB_PLAN §6.2). The corelib lowers the constant it exposes
  (`SOFAB_ID_MAX`) and refuses a larger id at run time, per field, with
  `InvalidArgument`. Generated C and generated C++ on `corelib: c-cpp` therefore
  carry a `#if <max id> > SOFAB_ID_MAX` guard, so the mismatch is a compile error
  rather than a runtime failure. This *cannot* be a generate-time check — the
  generator does not know which switches the consuming build sets. The descriptor
  width is a different ceiling and is the corelib's own check: every
  `SOFAB_OBJECT_FIELD*` entry tests its id, offset and size against the
  `SOFAB_OBJECT_DESCR_PROFILE` and fails to compile naming it
  (corelib-c-cpp#183), so generated C carries no descriptor-width guard of its
  own. That check does not stand in for the value-width one: on the `BIG`
  descriptor profile the id is 32 bits wide, four times the narrowed ceiling, so
  it passes and says nothing (generator#529). The value-width guard takes the
  maximum over **every** object in the header, nested ones included: a nested
  object has a descriptor of its own, and its field ids ride the same wire
  header.

> **§7.3 skip caveat (generator#215 / Crucible F-0027).** Point (a) — "gate on
> the schema's used features" — holds only where a feature gates *field storage /
> encode*. Where a corelib gates wire-type **parse/skip** behind the same switch
> (as corelib-rs-no-std and corelib-c-cpp do), a **decoder** must provision the
> full wire-type set regardless of the schema: §7.3 requires skipping any wire
> type an unknown id may carry (array, fp64, 64-bit value), so a schema-derived
> subset yields a decoder that *rejects* a well-formed skippable field instead of
> skipping it. The rust backend therefore emits the full feature set for
> corelib-rs-no-std.
>
> The feature-independent skip path this note previously named as the
> footprint-preserving alternative is **settled and not available**: corelib-rs-no-std
> built and measured it (corelib-rs-no-std#103/#104) and it grew the integer-only
> Cortex-M0 build from 614 B to 986 B (+61 %) and `IStream` from 12 B to 28 B — an
> unconditional parser for every wire type is most of what the flags save, so
> keeping it defeats their purpose. Both footprint corelibs therefore define a
> disabled flag as a **subset of the wire format**, not as narrower storage: a
> message carrying the construct is INVALID, terminally (corelib-c-cpp#145/#146
> made the verdict sticky, having found that feeding on past a rejection could
> resynchronize and report OK for a message already refused). Interop narrows to
> peers that never send the construct in *any* field, including ids the receiver
> does not know — which is exactly why a **generated** decoder, which cannot know
> its peers' schema, provisions the full set.

### 9.5 Decode resource bounds (receiver-side limits)

MESSAGE_SPEC §5.4 bounds the decode *stack* (`MAX_DEPTH`); this is the **heap
analogue** (generator#102). Schema `count`/`maxlen` are optional — a field
without one is dynamic/unbounded, and its decoder would otherwise allocate
whatever the wire claims (heap-exhaustion DoS; count-prefixed arrays are the
sharp *amplification* vector: a ~10-byte message claiming `count = 2^31`).

Three **sofabgen config** keys — `max_dyn_array_count`, `max_dyn_string_len`,
`max_dyn_blob_len` (`generic:`, per-target overridable) — bake receiver-side caps
into the generated code as named constants. **Every target MUST have a finite
default for all three**; there is no unset state and no unlimited mode. The
*values* are deliberately left to the target: an element count that is trivial on
a server is brutal in C, so a sensible cap is a per-language, per-use-case
judgement and never a family-wide constant.

**The defaults** (generator#385) live in one place, `internal/generator/dynlimits.go`,
as two tiers a backend picks from — the *values* are per-target, the *reasoning*
is not, and duplicating a number across ten backends is how they drift:

| Tier | Targets | `max_dyn_array_count` | `max_dyn_string_len` | `max_dyn_blob_len` |
|---|---|---|---|---|
| Server / native | `go`, `java`, `csharp`, `python`, `rust` (std), `cpp` (`corelib: cpp`), `zig` | 65536 | 1 MiB | 4 MiB |
| Client | `typescript`, `dart`, `kotlin` | 16384 | 256 KiB | 1 MiB |
| Statically bounded | `c`, `cpp` (`corelib: c-cpp`), `rust` (`rs-no-std`) | inert, provably | | |

The magnitudes are an **amplification barrier, not application policy**. The
attack is the one this section opens with — a ~10-byte message claiming
`count = 2^31`, i.e. 2 GB from nothing — and 65536 takes five orders of magnitude
off it. Going much lower buys almost nothing more against the DoS while rejecting
a great deal of ordinary traffic, and an application-tight bound belongs in the
**schema**, where it is wire-visible to both peers and enforced as `INVALID`
everywhere rather than as a receiver-local policy rejection. 4 MiB for a blob is
gRPC's default max receive message size, deliberately a number operators already
know as "the one you raise for large payloads"; a string is text and is kept an
order below it. The client tier sits one order down because a browser tab or a
phone process has a memory budget well under a server's — and TypeScript pays 2×
on strings, a byte cap on the wire becoming UTF-16 in memory.

There is deliberately **no third, smaller "firmware" tier**, because it would
apply to nothing: the statically bounded profiles reject an unbounded field at
schema-validation time (`checkBounded` in the `rust`, `c` and `cpp` backends, and
`rust` skips `resolveLimits` outright unless `std()`), so a field a cap could
govern cannot exist there. Their finite default satisfies "no unset state" on
paper and changes zero generated bytes in fact.

**A cap being set is not a cap being live.** Liveness is a property of the
*schema*: a backend emits the constant and the guard only where the message
actually reaches an unbounded field of that kind (`ir.Bounds`). That is why a
fully bounded schema still generates no limit plumbing at all.

An unset schema `count`/`maxlen` still means the *message* declares no bound — it
does not mean the receiver has none. The schema bound and the receiver cap answer
different questions (validity vs. capacity), and a field with neither is capped by
the target default rather than by `ARRAY_MAX`. The rules, normative for every
backend:

- The caps govern **only** fields the schema left unbounded. A schema-bounded
  field is governed by its own bound (#100); a field that legitimately needs
  more than the cap gets an explicit schema bound (the escape hatch).
- Exceeding a cap is a decode **error** in the corelib's `LimitExceeded`
  category — a *policy* rejection, deliberately distinct from `INVALID` (the
  bytes may be perfectly well-formed), and **never a clamp** (the #100 lesson:
  silent clamping is data corruption).
- The check runs at the count/length **header**, before any allocation or
  buffering — a claimed oversize fails fast even if the payload never arrives.
- The corelib surfaces what arrives — the count at the header, the index of the
  element in hand — and the number it is measured against always comes from
  generated code. **Which layer performs the comparison is a separate question**,
  answered per field kind and per port below ("Where the comparison runs"): a
  corelib may take the cap as an argument and check it itself, and most now do,
  but none holds, defaults or clamps to a limit of its own.
  A wrapper-sequence array carries no count *header*, but its elements
  are keyed by an unbounded varint **index** and an id-keyed collector grows the
  container to `id+1` — so a single over-index element **is** an amplification
  vector (a ~9-byte message forcing an arbitrarily large allocation), not the
  header-driven kind the config caps guard. Two cases, by whether the field is
  schema-bounded:
  - **Bounded (`count: N`)** — the over-index element is INVALID and rejected
    *before* the grow (generator#142, §9.3 above): this both fixes the verdict
    and bounds the allocation on the heap families. The fixed-storage profiles
    were already capacity-bounded and drop it: a fixed-capacity string/blob-array
    collector that placed an element at its wire index by growing an
    `InlineVector<T,N>` looped forever once full (its `emplace_back()` no-ops at
    `N`), so an untrusted `id >= N` hung the decoder (C++ `corelib: c-cpp`, issue
    #126); the generated per-element loop is now bounded by the container
    capacity and an over-capacity index is dropped (payload skipped, as for a
    native-array over-count, §5.1).
  - **Dynamic (no `count`)** — the array legitimately grows to *highest present
    id + 1* (§5.1), so the element **index is the array length** and therefore the
    amplification vector: two elements at id `0` and id `16383` are a 16384-slot
    container. `max_dyn_array_count` therefore binds the **index** here, not a
    count header: an element whose `id >= max_dyn_array_count` is `LimitExceeded`,
    checked **before** the container grows. Capping the index rather than the
    number of elements delivered is what closes this — a sparse array allocates by
    its highest id, not by how many elements arrived.

    **Landed in generator#387** for the six backends whose gap-fill is generated
    code: **Java**, **Kotlin**, **C#**, **Zig**, **Rust** (std) and **Python** —
    and in **Dart** since, where the gap-fill is the corelib's but the bound is
    not: `corelib-dart`'s collectors all take an `rcap` beside the schema `cap`,
    consulted only where the schema declared no `count:`, so generated code passes
    the deployment's number and the two can never both be in play. It travels
    **unraised**, as its own constant where the raise made one differ: a per-decode
    `DecoderLimits` had to clear the largest schema bound in the message or it
    rejected a field §6.2.1 forbids it to touch, while a per-array cap that cannot
    reach a bounded field needs no such loosening — and raising it would hand an
    unbounded array a looser cap because some sibling declared a large `count:`.
    The
    check goes in the same place as the `count: N` reject of #142, because the two
    are one decision with two answers — the bound (schema `count` vs. the cap) and
    the category (INVALID vs. `LimitExceeded`) — so each backend has ONE helper
    returning both, rather than a second guard beside the first. That the two must
    not be folded together is CORELIB_PLAN §6.2.1: the same bytes decode under a
    looser cap, so an over-index element is a policy rejection and not malformed
    input. A native matrix **row** takes the index cap too, ahead of the row's own
    element count from the A-shape work above — id first, then count, in every
    backend.

    Two points the implementation settled:

    - **Liveness now has a second source.** A cap's state is emitted only where the
      schema actually reaches an unbounded field of its kind, and three backends
      decided that by walking for an unbounded *count* — a native array with no
      `count`, or a matrix row with none. A message whose only unbounded array is a
      string wrapper has no count header anywhere, so nothing was emitted while the
      new guard named it: Java and Kotlin did not emit `MAX_DYN_ARRAY_COUNT`, and
      Zig did not declare the sticky `lim` field. All three now count a `cap < 0`
      wrapper frame as making the array cap live, and thread that per-message
      decision down to the guard, which sits too deep to re-derive it. **Both were
      caught by conformance and by neither unit test** — the generated source did
      not compile, which a codegen assertion on substrings cannot see. C#, Rust and
      Python were already right, deriving liveness from `ir.Bounds`, which marks
      any array without a schema count.
    - **Zig refuses in several different ways** — an error return from
      `fixlenBegin`, the sticky `self.lim` in the payload callback, a break to the
      dead scope in `sequenceBegin`, an early return from `arrayBegin` — so its
      helper returns the *category* and each site spells its own refusal. The
      *test* itself is corelib-zig's for **both** bounds (corelib-zig#81, then
      generator#587): the number and the category travel together as a `comptime
      arrays.Bound` — `.{ .schema = n }` or `.{ .receiver = n }` — into the call
      the decode path already makes (`arrays.placeElem`, `reserveElem`,
      `reserveRow`, `allocCounted`), and each site only translates that call's
      `error.InvalidMessage` / `error.LimitExceeded` into its own refusal. Because
      the bound is `comptime`, `.{ .schema = 5 }` folds to the same comparison
      against the same constant the emitted `if (id >= 5)` produced, which is why
      the move is free on this maxspeed target. What stays in `fixlenBegin` is the
      element **length** bound, which has no corelib call of its own at that word,
      beside a call to `arrays.overIndex` — exposed on its own for exactly that
      site, so the index verdict is still taken at the length word without the rule
      being stated twice.

    **Three backends could not take it generator-side at all**, because their
    gap-fill is not generated: **Go**, **Dart** and pure **C++** hand the whole
    wrapper array to a corelib collector, so neither an element's index nor its
    length word ever reaches generated code. The `cap`/`ElemMax` those collectors
    already took mean the *schema* bound and answer `INVALID`, so routing a
    receiver cap through them would have produced the category §6.2.1 forbids.
    Each corelib therefore grew a **second, separate** field for the policy bound —
    `Caps{ArrayCount, StringLen, BlobLen}` beside `Bounds` in corelib-go, `rcap`
    and its element-length sibling in corelib-dart, `indexCap`/`elemLenCap` on
    `sofab::StringSeq`/`BlobSeq` in corelib-cpp — and that is what turned that
    blocker into the split the family now has, rather than a compromise.

    **What the C++ half of that closed was not a rough edge.** Measured on the
    shipping pair, an **eight-byte** message naming one element at index 2,000,000
    decoded to **`Complete`** while allocating **134 MB** (`array<string>`; 100 MB
    for `array<struct>` and for a nested row). With `indexCap`/`elemLenCap` stated
    — `sofab::StringSeq _r0{w, -1, -1, SOFAB_MAX_DYN_ARRAY_COUNT,
    SOFAB_MAX_DYN_STRING_LEN}`, and `dynCap` beside `cap` on `sofab::MessageSeq` —
    the same bytes are `LimitExceeded` having allocated **0 bytes**, and the
    schema-bounded control stays `INVALID` at 0 bytes. Each is stated only where
    the schema states nothing on that axis, so the two can never both be in play.
    The verdict alone would not have shown this: the C++ conformance harness counts
    every global `operator new` across the decode, because a cap that rejects
    *after* materialising the container has prevented nothing.

    **A matrix has two axes, and each needs its own pair.** The whole of the above
    bounds an element **id**, which is what a wrapper array's length is. A NATIVE
    nested row (`array<array<u32>>`) has a second axis under it: the row is itself a
    count-prefixed array announcing a real count header, and that count needs the
    same two numbers — the row's schema `count:` answering `INVALID`, the row's
    receiver cap answering `LimitExceeded` — decided on exactly the terms the id
    axis is. corelib-go's matrix collectors always carried both (`b` for the id,
    `row` for the row, and `Caps` beside them); pure C++ carried one, `dynCap`, and
    used it for both axes.

    That mis-fire was **not symmetric, and only one half of it was visible**. The
    rule two bullets up — a receiver cap governs only what the schema left unbounded
    — means generated code states `dynCap` *only* where the outer array has no
    `count:`. So an outer `count:` left the row with **no number at all**, and
    `sofab::MessageSeq` refused each row `InvalidArgument` rather than reading the
    omission as unlimited: `array<array<u32>>` with a bounded outer array could not
    decode its own encoder's output, which is the corpus's own `nested_rows.yaml`.
    An **unbounded** outer array hid the other half: the row borrowed the id axis's
    cap, so a row longer than its inner `count:` decoded `COMPLETE` — a §7.1
    `INVALID` gone missing, and the wrong category had it fired. `sofab::MessageSeq`
    now carries `rowCap` / `rowDynCap` beside `cap` / `dynCap`, and the backend
    emits one of each pair per axis (corelib-cpp#124).

    The corpus had carried this shape since generator#250 and stayed green, because
    the corpus step is `-fsyntax-only`: it proved the header compiles, which is what
    that issue was about, and nothing ever fed it bytes. `tests/conformance/cpp`
    now round-trips `nested_rows.yaml` through the JSON harness on all four legs and
    compares the decoded **values**, the old failure having produced a truncated
    array beside its refusal — a status-only assert would have passed on it.

    **One C++ shape stays in generated code**, and it is the exception to the row in
    the table below: an array of wrapper **rows** (`array<array<string>>`) is
    gathered by a *generated* placer, since what a row costs to read is the schema's
    business rather than the wire format's. The stream bounds a collector's element
    index only for one that also publishes its element wire type, which a row placer
    cannot, so the same cap is compared there — before the grow, in the policy
    category — rather than a second time in the corelib.

**How high the barrier actually is, once it holds (generator#512).** Everything
above is about the cap *firing*. The number worth stating beside it is what a
message that stays **under** the cap can still buy, because that is the barrier's
real height and it is not one-to-one. A wrapper array's length is its highest
present id, so an element at index `cap - 1` legitimately describes a `cap`-slot
array: the gap below it is materialised in full, the verdict is **`Ok`**, and the
ceiling is `cap × sizeof(slot)` per unbounded field, per message, however few bytes
named it. Measured on this tree at `max_dyn_array_count: 65536` — bytes the
allocator handed out per decode, growth included, which is why the Go column runs
above the container's final size:

| shape (element at index 65535)          | wire bytes | Rust (`corelib: rs`) | Go |
|---|---:|---:|---:|
| native matrix row header                | 6 | 1,572,872 | 8,056,384 |
| count-less `array<struct{u32}>` element | 6 |   262,152 | 1,173,560 |
| count-less `array<string>` element, 1-byte payload | 7 | 1,572,873 | 5,543,052 |
| the same at index **65536** (one past the cap) | 7 | 18 | 192 |
| count-less `array<u32>`, count header of 65536, no element | 4 | 2 | 262,240 |

That is ~10⁵× — and it is the same ceiling the section opened with, reached from
the other side. `count = 2^31` is refused at the header and buys nothing; `cap - 1`
as an *index* is accepted and buys `cap × sizeof(slot)`, which is precisely the
residue the five-orders-of-magnitude claim above leaves standing. The cap bounds
both paths to one number, so the accept path is no worse than the reject path, and
what remains is the arithmetic of the design rather than a hole in it.

**It is a family property, not one port's.**
Every backend that admits an unbounded array grows the container to `id + 1` under
the same cap, and that growth is the corelib's in every one of them — no backend
emits it (generator#587): `for len(*s.out) <= int(id)` in corelib-go, `rcap`-bounded
collectors in corelib-dart, `reserveElem`/`placeElem` in corelib-zig, corelib-java
and corelib-kotlin-mp, `reserve_leaf`/`reserve_elem`/`reserve_row` in corelib-py,
`Seq.PlaceElem`/`ReserveElem`/`ReserveRow` in corelib-cs, `seq::place_elem`/
`reserve_elem`/`reserve_row` in corelib-rs and corelib-rs-no-std,
`ElementSeq`/`FramedSeq` in corelib-ts, `MessageSeq`/`StringSeq` in corelib-cpp;
the statically bounded profiles (`c`, `cpp` with
`corelib: c-cpp`, `rust` with `rs-no-std`) reject the field at schema validation and
never reach it. Go was measured as well as read, and amplifies *more* than Rust on
every shape. Rust is if anything the least amplifying of the family — the last row
above is a count-**less** array's header, which Rust leaves lazy (`reserveCount`)
where Go, C#, Java, Kotlin and Zig size the container from the untrusted count on
the spot, still under the cap but five orders up from Rust's two bytes.

**Lowering it is a schema decision, not a new knob.** The two levers that exist are
the ones already in this section: a schema `count: N`, which is wire-visible to both
peers and answers `INVALID` in every port, or a lower `max_dyn_array_count` for a
deployment that wants less headroom. A third bound — materialising a gap lazily, or
charging a container against the bytes actually seen — would change what
`count`-is-capacity means for every target at once and belongs in MESSAGE_SPEC
before it belongs in a backend. Nothing here is pinned by a conformance row on
purpose: the numbers are a consequence, and a row asserting them would fix as a
requirement the very thing such a change would move. What IS pinned is the cap
itself firing with nothing materialised behind it (the C++ measurement two
paragraphs up, and Rust's over-index rows).

**Where the comparison runs (normative).** §6.2.1 separates two questions that had
been treated as one, and the answers are not the same:

- **Provenance — always generated code.** The *numbers* come from the layer that
  knows the schema and the target. A codec **MUST NOT** hold a limit of its own,
  supply a default for one it was not given, read an omitted argument as
  *unlimited*, or clamp to one. A format ceiling (§6.2 `ARRAY_MAX` / `FIXLEN_MAX`)
  reached because no cap was stated is the **format's** bound and **MUST NOT** be
  presented as a receiver cap — reporting `LimitExceeded` against a ceiling nobody
  configured promises a limit to raise that never existed. A **missing** cap is a
  caller defect and belongs in §6.3's `InvalidArgument` category for the same
  reason. The strictest form of that, and the one the corelibs took, is to make the
  argument **required**: a struct literal's zero value is exactly the omission the
  API must not accept.
- **Site — wherever a call already exists to carry it.** §6.2.1 is explicit that a
  corelib **MAY** take a limit as an argument and perform the check itself. Where
  generated code already calls the corelib at the count/length header — the point
  the check must happen at anyway — the number rides that call and the comparison
  folds in beside a bound test already there. Where no such call exists for a field
  kind, the check stays in generated code.

**A number that cannot be left out.** The provenance rule above is only as strong
as the API that carries it, and an optional parameter quietly restores everything
it forbids: an omitted argument becomes a default, and a default is a limit the
codec supplied. corelib-cpp therefore offers **no signature a number can be left
out of** (corelib-cpp#128) — a schema-bounded field goes through `readString`, a
schema-unbounded one through `readStringCapped`, and there is no third spelling
that takes neither; `sofab::Limits` has no default constructor, so even the
reassembly budget has to be stated (generated code passes `SIZE_MAX` where the
worst-case walk derives no cap, which is a number the receiver stated rather than
a mode the library offers); and a wrapper collector that publishes a schema `cap`
must publish a `dynCap` beside it or the translation unit does not compile, since
a collector carrying only the first left the second silently at "no cap" and
nothing diagnosed it. Generated code is then not *trusted* to state the pair — it
cannot compile without doing so.

corelib-go and corelib-dart arrive at the same place from the other side, by making
the caps **constructor arguments rather than settable fields**. corelib-go#134
replaced `&sofab.StringSeq{Out: …, Cap: …}` with `sofab.NewStringSeq(out, bounds,
caps)` and unexported the fields; corelib-dart#90 makes all three `required`. A
struct literal's zero value is exactly the omission §6.2.1 says an API must not
accept — it reads as *unlimited* and decodes uncapped — so leaving a cap out is now
a **compile** error at the generated call site rather than a silent one at runtime.
Generated Go states them once, as a package-level `_caps` (`sofab.Caps{ArrayCount:,
StringLen:, BlobLen:}`) handed to every collector: three numbers repeated at a dozen
sites read as three independent policies, and they are one deployment's. Every entry
is filled even where the schema bound beside it makes it inert, because there is
nothing for an omitted one to mean.

**One implementation, wherever it runs.** A port whose corelib offers the check for
a kind **MUST NOT** also emit it into the generated layer, and vice versa. Two
routes to one rule is the divergence §5.3.1's one-implementation test is written
over, and the receiver caps are named in it.

**Moving the check does not move where it fires.** It stays at the count/length
header, *before* the allocation it exists to prevent, and *behind* the MESSAGE_SPEC
§7.3 tag test — a field whose wire type contradicts the declared one is skipped, and
a skipped field is never capped (§6.2.1). Riding an existing call is what makes both
conditions structural instead of a discipline every call site has to keep: on most
surfaces only the codec can see the tag before the destination is bound, so a caller
checking *in front of* its own read caps exactly the field it was required to skip.
The hazard to watch for is the destination being **sized** before the check runs —
corelib-cpp had that defect hidden behind the generated guard, its free
`readString` calling `fitDest()` on the announced length before any cap was
consulted, so an over-cap string was materialised and only then rejected. The Zig
backend had the same shape at its own layer: the string/blob cap sat in the payload
callback, *behind* the generated reassembly helper that returns nothing until the
whole payload is in hand, so a chunked sender could stream an arbitrarily long
over-cap payload into the accumulator and only the last byte triggered the
rejection. It now rides `fixlenBegin`, the hook the schema `maxlen` already used.

The reassembly itself moved with it (generator#432). The helper was generated code,
hand-rolled per message, and it ran *above* the callback's location/id switch — so a
payload §7.3 walks over was copied before anything decided nobody wanted it, and the
cap, when it was still spelled out in the arm, could only fire after the bytes it
existed to refuse were committed. Generated `string`/`blob` now bind inside the
terminal arm, through corelib-zig's `PayloadAcc.take` (schema-bounded) and
`.takeCapped` (cap as an argument, compared at the announced length before a byte is
copied or appended). That is the same two-layer shape Java, Kotlin and C# already
have (§9.5, the receiver-cap table): the length word owns the **verdict** and its
timing, the accumulator entry point owns the **bytes**. Measured on a 1 MiB payload
at 64 KiB feeds, with the length-word latch removed as a negative control:
3,015,016 bytes before, 0 after, verdicts unchanged.

**A skipped field is never capped, and §7.3 has TWO skip shapes.** Only one of them
is an unknown id. A decoder-wide cap could honour neither — it saw a count header,
not a schema — so an over-cap array at an id the receiver never reads failed the
decode; that was generator#410. Both shapes are now pinned end-to-end in the `go`,
`python`, `dart`, `rust`, `java`, `typescript`, `kotlin`, `csharp`, `cpp` and `zig`
suites — every target that carries a cap except `c`, which rejects unbounded fields
at generate time and so has none to mis-apply: an over-cap array at an **undeclared**
id, and the same array at a **declared** id whose wire kind contradicts the
declaration. One level
down, where the comparison is the collector's rather than generated code's, a third
case pins the same rule for a wrapper element whose fixlen subtype contradicts the
declared element type while sitting at an index above `max_dyn_array_count`. Each
sits beside the matching-kind control that must still answer `LimitExceeded` — a
build that accepted both would be indistinguishable from one that had simply lost
the cap. Python reaches the verdict from the other side, its codec parking the cap
and dropping it the moment `on_field` declines, which is why that hook has to
decline an undeclared id explicitly (§9.5.1).

**A truncated over-cap header reports `LimitExceeded`, never `INCOMPLETE`
(normative).** Bytes that declare a count or length above the cap and then end
before the field completes are a **policy rejection**, not a truncation. §6.2.1
puts the check at the count/length header *for the same reason `INVALID` is
decided there* (§5.2.3): the describing bytes have arrived, so the verdict is in,
and a decoder that waits for the payload reaches end-of-input first and reports
the wrong thing. §6.3 then makes the rejection **terminal** — no continuation can
lift it — while `INCOMPLETE` means precisely "more bytes can change this" and is
read by a streaming caller as *feed me the next chunk* (§5.2.4). Answering
`INCOMPLETE` therefore loses the category **and** tells a hostile sender its
connection is still wanted: a 4-byte message holds a receiver open indefinitely,
which is the amplification this whole section exists to close. The rule holds on
the streaming surface too — a crossed cap is surfaced by the `feed` that crossed
it, not deferred to a `finish`. §5.2.3's own precedence is unaffected: a
**structural `INVALID`** still dominates a crossed cap, because those bytes are
malformed regardless of what follows.

The answer is not a matter of taste per port: §6.2.1 says conformance compares
implementations configured with **identical** limits, so two ports disagreeing on
the same bytes under the same numbers is a conformance defect by that sentence
alone. Nine of the eleven ports already answered `LimitExceeded` — everywhere the
guard sits in a callback that can abort the feed (an error return, a raised
exception, an `exceedLimit()` latch), it terminates on the spot and the question
never arises. The two that answered `INCOMPLETE` are the ones whose callback is
infallible and whose generated code therefore has to **choose** an order: Rust std
(all three kinds, `try_decode` surfaced `fed?` ahead of the sticky `lim`) and Zig
(string/blob only, via the reassembly hazard above). Both now report the cap
first. That count was taken on images that carry a payload byte, and it did not
generalise: with the payload removed entirely, four ports answered `INCOMPLETE`
because their string/blob cap was not at the header at all — see "Java, Kotlin and
C# were read as exempt" below. The ordering fixed here and the enforcement point
fixed there are two different defects with one symptom, which is why fixing the
first did not close the second. Where a port has an existing conformance case for the schema-bound twin
("over-count + truncation must be INVALID, not INCOMPLETE", generator#216/#267),
the cap case belongs beside it — it is the same decision one category over.

**Which is why a scalar's cap does not ride on the payload accumulator.** It is the
obvious candidate for the "hang it on a call already there" rule — `PayloadAcc.Take`
in Go, `acc.feed` in Rust, the Java and C# twins — and it runs for every string and
blob. But it is reached from the **payload** callback, not the length header: the
codec calls it when payload bytes arrive, so for a message that ends immediately
after an over-cap length word it is never called at all. Moving the check there
turns exactly the input the cap exists for into the wrong answer. Verified on
generated Go against corelib-go: the three bytes `02 a2 06` — an unbounded `string`
at id 0 announcing 100 bytes under a `max_dyn_string_len` of 24, then end of input —
answer `sofab: decode limit exceeded` with the cap in the generated `FixlenBegin`
arm, and would answer `INCOMPLETE` with it on `Take`, the payload having been
buffered before anything was rejected. Go's scalar cap therefore stays in
`FixlenBegin` and its native-array count in `ArrayBegin`; neither is a *new* call
site, since the decoder invokes both hooks for every field regardless, so the
performance rule above is satisfied where it applies. §9.5.2 records the same
finding for corelib-rs's `acc.feed`, where it is also why the collector shape is
unavailable. Every conformance suite that has a cap now pins it with the three
bytes above plus an under-cap control, because a guard that has moved onto the
accumulator looks identical in review.

**Java, Kotlin and C# were read as exempt from that and were not.** The claim was
that their accumulator is reached *from the length header itself*; it is not. Their
`PayloadAcc.string`/`.blob` compares `total` before it buffers or materialises a
byte — a true statement, and a different one from "at the header", which is the
distinction the paragraph above draws and which was then dropped one sentence
later. The callback that reaches the accumulator still fires only once a payload
byte exists, so all three answered `INCOMPLETE` to `02 a2 06`, and Rust std did too
(its cap was in generated code, but in the payload callback). The tests did not
catch it because every row carried its payload: `0a 4a ABC` announces nine bytes on
a cap of eight and then *sends three*, which reaches the payload callback and
answers `LimitExceeded` whichever layer holds the guard. One byte less of input is
what tells the two apart, and no suite had that image.

The fix is the same shape in all four, and it is not a guard moved back into
generated code: the corelib now offers the **same comparison** on its own — a
`checkStringLength`/`checkBlobLength` (`CheckStringLength`/`CheckBlobLength` in C#)
that `string`/`blob` themselves call first — and the generated `fixlenBegin`, which
the decoder raises at the length word and which already carried the schema `maxlen`,
calls it for every schema-unbounded destination. One implementation of the rule
applied at two points (§6.2.1, "one implementation, wherever it runs"), which is
also how corelib-go's collectors have always been built: `overLen` runs from
`FixlenBegin` and from `String`, so a collector driven by hand without the header
call is still bounded. Rust std needed no corelib change — its cap was already
generated — only the arm moved to `fixlen_begin`, where the schema `maxlen` arm was
already sitting.

**Zig now has both points too, and got there from the other side.** #438 put its cap
in the generated `fixlenBegin` for the truncated-header reason above, and left the
payload arm's `total > max_dyn_*` test standing as a fallback. That fallback was the
wrong shape twice over: it was a second *implementation* of the rule rather than a
second call to one, and it sat behind the reassembly, so it could only fire once the
bytes were committed. generator#432 replaced it with `PayloadAcc.takeCapped`, the
corelib bind the payload now passes through, which compares the announced `total`
before it copies or appends. Same conclusion as Java/Kotlin/C#, reached by removing
a generated test rather than by adding a header one.

**And the gate that makes the skip structural has to cover every payload kind.**
The visitor surfaces (Java, Kotlin, C#, Rust) put a **destination gate** at the top
of the payload callbacks: resolve `(scope, id)` first and `return` when nothing
binds, so a skipped field leaves before a byte is buffered. It was written for
`string`, where the visible symptom was UTF-8 — a lone continuation byte at an
undeclared id turning a valid message INVALID — and in Java, C# and Rust it was
emitted for `string` **only**, on the reading that a blob carries no encoding and so
has nothing to validate. Validation was never all the gate bought. Without it a blob
at an undeclared id still reached the payload accumulator, which sizes its buffer
from the wire `total` and copies the payload in, and only the dispatch below found
no destination and dropped it: a measured 1 MiB of heap per decode for a field
nobody reads. That is §6.6 storage sized from the wire for a value never delivered,
and §6.7.2's walk-don't-materialise, quite apart from any cap. Kotlin gated both
callbacks from the start and is the shape the other three now match. Two properties
follow for any new target: the gate is **per payload kind, not per validation
need**, and a schema declaring no field of a kind gets an **empty** callback body
rather than a gate whose every arm returns. Note also that "the skipped field
decodes COMPLETE" does **not** test this — a decoder that materialises the payload
and then drops it passes that row, which is why the conformance suites measure the
allocation instead.

On a **footprint** profile the same defect is not waste but a wrong verdict.
corelib-rs-no-std's `PayloadAcc` is a fixed arena sized from the schema's largest
bounded payload, and `feed` refuses a `total` above it; feeding a skipped payload
through it therefore turned any undeclared field bigger than the arena into
`BufferFull` for the whole message. Adding a field a receiver has not been rebuilt
for is the ordinary forward-compatibility case §7.3 exists to make safe, so on that
profile the missing gate was a denial of service in one field. `tests/conformance/rust`
pins both halves: the std leg measures the allocation, the no_std leg asserts the
verdict.

**Dart's version of that gate is the destination itself.** corelib-dart's
`onBytesDest`/`onArrayDest` defaults used to allocate a destination sized from the
wire, which is right for a hand-written visitor and wrong for a schema-bound scope,
so every generated visitor overrode both with `return null` for every id it did not
bind. Since corelib-dart#96 the header call that announces the field is the one
that returns its destination, and its default is `null`: an id the scope does not
bind, or one whose wire kind contradicts what it binds, gets no destination at all,
structurally, and the generated visitor emits no stub (generator#570). That is a
tighter bound than any cap (nothing is allocated, not "at most N"), and it is the
guard for the one shape §6.2.1 calls uncappable *because* it allocates nothing. Go
needs none — an id with no arm materialises nothing — and Python's is the corelib's
`headroom` sizing, which bounds an undeclared array's destination by the bytes
actually fed rather than by the count claimed.

**The split is per field kind AND per port, deliberate, and this is the list.**
"In the corelib" below always means *passed in by generated code, compared there*;
never a number the corelib knows:

| target | compared in the corelib, on this existing call | compared in generated code |
|---|---|---|
| **C++** (`corelib: cpp`) | all three kinds, on the `…Capped` twin of the call that carries the schema bound — `readStringCapped`/`readBlobCapped`/`readArrayCapped` — plus `indexCap`/`elemLenCap` on the `StringSeq`/`BlobSeq` collectors, `dynCap` (element id) / `rowDynCap` (a native row's element count) on `MessageSeq`, and `indexCap` on `RowSeq` for an array of wrapper **rows** (generator#629) | none |
| **Zig** | array counts and wrapper element indices: `arrays.allocCounted` / `overCount` (float arrays) / `reserveElem` / `reserveRow` / `reserveRunRow` / `placeElem`, each taking the bound as a `comptime arrays.Bound` that also names the verdict; and string and blob lengths, in `PayloadAcc.takeCapped` — the bind the payload passes through, compared at the announced length before a byte is copied or appended (generator#432) | string and blob lengths a second time, but only as the length-word *verdict* in the generated `fixlenBegin` — what keeps a truncated over-cap header LimitExceeded rather than INCOMPLETE (#438); no generated arithmetic is left in the payload arm |
| **Go**, **Dart** | wrapper arrays — the element index, the element length and a matrix **row**'s own element count — as the collector's receiver-cap constructor arguments (`sofab.Caps`; `rcap`/`relemMax`/`rowCap`), beside the `sofab.Bounds` carrying the schema's | scalar string/blob lengths and native array counts: Go in the generated `FixlenBegin`/`ArrayBegin` — the accumulator is one callback too late, above; Dart in the one header call that also returns the field's destination (`onString`/`onBlob`/`on…Array`), before it is sized |
| **Java** | string and blob lengths, in `PayloadAcc` — `checkStringLength`/`checkBlobLength` from the generated `fixlenBegin`, and the same routine again inside the `acc.string`/`acc.blob` the payload passes through; plus **every** wrapper array's element index, on the `Seq` call that grows the list — `placeElem` for a string/blob element, `reserveElem` for a struct/union/nested-row element, `reserveRow*` for a matrix row, and `Seq.checkIndex` at the sites with no such call, the length word and a native row's header — each handed one `Bound`: `Bound.schema(count)` or `Bound.receiver(MAX_DYN_ARRAY_COUNT)`, so the schema verdict is compared there too (§9.5.3) | native array counts and a matrix row's own element count, neither of which has a corelib call at its header to ride |
| **Kotlin** | string and blob lengths, in `PayloadAcc` — `checkStringLength`/`checkBlobLength` from the generated `fixlenBegin`, and the same routine again inside the `acc.string`/`acc.blob` the payload passes through; plus **every** wrapper array's element index, on the `Seq` call that grows the list — `placeElem` for a string/blob element, `reserveElem` for a struct/union/nested-row element, `reserveRow*` / `reserveRowList` for a matrix row, and `Seq.checkIndex` at the length word — each handed the schema `count` beside the cap, so the schema verdict is compared there too — §9.5.4 | native array counts and a matrix row's own element count |
| **C#** | string and blob lengths, in `PayloadAcc` — `CheckStringLength`/`CheckBlobLength` from the generated `FixlenBegin`, and the same routine again inside the `PayloadAcc.String`/`.Blob` the payload passes through; wrapper element and matrix row indices, in `Seq.PlaceElem`/`ReserveRow`/`CheckIndex` (schema `count` and receiver cap both passed, exactly one compared) | native array counts and a matrix row's own element count |
| **Python** | all three kinds, in the corelib's own header walk: `Decoder(max_dyn_*=…)` takes the three numbers as **required** arguments (as it does the `reassembly` size, §9.5.1) and the schema bounds are *declared* to it (`on_schema_bound`, or a destination map's entry), so a bounded field is never capped — §9.5.1 | nothing: a wrapper array's element **index** — a field id and not a count word, so the codec never sees it as one — is compared by the corelib's `reserve_leaf`/`reserve_elem`/`reserve_row` helpers, which generated code calls from the array scope's `on_field`/`on_sequence_begin` arm with the schema `count` (or `UNBOUNDED`) and the cap beside it (generator#587, §9.5.1) |
| **TypeScript** | every wrapper array's element **index**, and a `string`/`blob` element's **length**, on the collector that receives those headers instead of the visitor — `StringSeq`/`BlobSeq` (`receiverCap`/`receiverElemMax`) for a leaf element, `ElementSeq`/`FramedSeq` (`receiverCap`) for a framed one (generator#587) | the other kinds, in the flat visitor's own `fixlenBegin`/`arrayBegin` — the hooks that already carry the schema bound, so the cap is its `else`; corelib-ts is handed no limits object at all |
| **Rust** (std) | every wrapper array's element **index**, on the `sofab::seq` call that grows the container — `place_elem` for a string/blob element, `reserve_elem` for a struct/union element, `reserve_row` for a matrix or wrapper row, and `check_index` at the length word and a native row's header — each handed one `Bound`: `Schema(count)` or `Cap(MAX_DYN_ARRAY_COUNT)` (§9.5.2) | string and blob lengths, native array counts and a matrix row's own element count (§9.5.2: the one corelib call on those paths, `acc.feed`, comes one callback too late) |
| **C**, **C++** `corelib: c-cpp`, **Rust** `no_std` | inert — the profile rejects an unbounded field at schema validation, so no field a cap could govern exists | inert |

**Which halves have landed.** The corelib side is done in every port that takes an
argument (corelib-cpp, -go, -dart, -zig, -java, -kotlin-mp, -cs, -py, -ts): each
made the cap a **required** parameter and holds none of its own. The generator side
lands per port, one PR each, in the generator#402 series — so a port whose PR is
still open keeps its previous shape until it merges, and the `-unbounded` bench rows
below are where that shows. **Go, Dart and Python** were the last three: their
corelibs could not carry a policy bound at all until corelib-go#134,
corelib-dart#90 and corelib-py#137, because `cap`/`ElemMax` on those collectors mean
the *schema* bound and answer `INVALID`, so routing a receiver cap through them
would have produced the category §6.2.1 forbids, and retiring the decoder-wide
options first would have left wrapper elements unguarded — strictly worse than the
imprecision being fixed. Go's `SchemaBoundVisitor`, the hook that kept a
decoder-wide cap off a schema-bounded field, went with the cap it existed to exempt.
Pure **C++** is the one shape still open: corelib-cpp#124 / generator#420 leave a
pure-C++ wrapper array's element index and element length bounded by the schema
alone.

**One bound this closed had never been passed on at all: a matrix ROW's own element
count.** The outer `count:` bounds the row *id*; the row's own count header rode on
the decoder-wide cap in Go and Dart, and the inner `count:` was dropped on the floor
where the collector was built. It now travels as the row's own `sofab.Bounds`
(`INVALID`, §7.1) with the same `max_dyn_array_count` behind it — a **new**
rejection inside a change that removes checks. One cap serves both axes: §6.2.1
states one `max_dyn_array_count`, and both axes are arrays. A wrapper string/blob
element's byte **length** was in the same position, bounded by the decoder-wide cap
and nothing else, and now rides the collector beside the index.

A deliberate split *within* one port is the normal case, not an anomaly: Zig's
arrays go one way and its strings the other because `arrays.allocCounted` exists at
the array's count header and nothing equivalent exists at a string's length word.
Inventing a new helper purely to hold a check is what this design rejects — it
costs 1–2.5 percentage points of decode and buys nothing that the guard in place
did not already give.

**Measured**, callgrind Ir/op on the decode path, identical generated source and one
corelib build per pair. Each pair was taken in its own port's PR rather than from
`results.txt`, because until the `-unbounded` rows below existed the committed file
could not see any of it:

| port | shape | decode |
|---|---|---:|
| C++ | guard emitted in front of `readString` | +3.39% |
| C++ | the cap passed into `readString` | **+0.11%** |
| Zig | generated guards | +5.10% |
| Zig | the cap on `arrays.allocN` / `grow` / `setElem` | **+1.00%** |
| Go | decoder-level `WithMax*` options | +3.14% |
| Go | the cap as a per-field collector argument | **~0%** |
| Rust std | generated inline guard (the §9.5.2 exemption) | +0.77% |

The pattern is the same everywhere: the cost is not the comparison, it is the
*place*. A check bolted in front of a call the code already makes duplicates that
call's setup and defeats its inlining; the same check inside it is a compare
against a register the callee already holds.

**The raise is gone, so a configured cap is binding rather than advisory.** This is
the user-visible half of the change. A decoder-level cap — Go's `WithMax*` options,
Dart's and TypeScript's module-wide limits object — was tested against *every*
field, including the schema-bounded ones §6.2.1 forbids it to touch. Keeping those
decodable meant raising the number generated code passed to at least the largest
schema bound of its kind in the message, which loosened it for exactly the
unbounded fields it existed to protect: a `maxlen: 4096` element in the module
lifted a configured 1024-byte string cap for every unbounded string beside it, and
`max_dyn_array_count: 64` could not coexist with a sibling's `count: 100000` at
all. Per-field enforcement needs no such loosening, so **every cap is now emitted as
configured**. `ir.Bounds.Max*` survives only as an input to the worst-case size walk
(§9.6), not as a floor under any cap.

**And it is measured rather than argued.** The bench schema
(`vehicle_telemetry`) bounds every array and every string/blob, so no row measured
on it emits a single `max_dyn_*` constant, cap argument or guard: for the whole life
of this section its cost was invisible to `tests/bench/results.txt` in both
directions. Four `-unbounded` rows — `cpp-cpp-unbounded`, `zig-unbounded`,
`go-unbounded`, `rust-rs-unbounded`, one per enforcement shape above — measure a
deliberately unbounded schema instead (§15).

Pure C++ additionally derives a
streaming reassembly cap (`sofab::Limits{max_buffered_field}`) for its `acc_`
buffer — the largest **byte span** one top-level field can legitimately reach, from
the same worst-case walk that sizes `_maxSize` with the configured caps standing in
for the missing schema bounds, so no message the per-field guards accept can trip
it. A count is an element count, never a byte budget: deriving the cap from counts
rejected a valid at-cap array — and even a fully schema-bounded wrapper array —
through `try_decode` where a bare `feed` accepted it (#228). A field left both
unbounded and uncapped yields no cap at all rather than one that would reject valid
traffic. **Statically bounded profiles** (C, C++ `corelib: c-cpp`,
Rust `no_std`) are capacity-bound by construction — the keys are inert.

That cap is a receiver cap like any other, so §6.2.1's closing rule binds it too:
*a skipped field is never capped* — "a decode that steps over an over-cap field it
was never going to read stays `COMPLETE`". A top-level field is measured from its
own first byte, so a skipped one costs the next field nothing; a **sequence** is
not, and accrues field by field so that many small children cannot slip past a
per-payload check. Those two facts had a gap between them: a sequence the receiver
*does* read, carrying a child it does *not* — an unknown id, or one §7.3 declines
— charged that child's bytes to the enclosing field's budget, so the next LIVE
field, the sequence's own end marker included, was refused `LimitExceeded` and
every declared field after it was lost. The bytes were walked, never materialized:
allocation was **zero** in every failing case, and `go`, `rust` and `python`
decoded the identical images `COMPLETE` with every field intact. corelib-cpp now
discounts what a skipped subtree spans — header and payload, in one window or
across ten, so the verdict cannot depend on the caller's chunking — and measures
the cap against the bulk this receiver actually took on.

The generator's own suite measures that from this side too (generator#442), and
reaching this cap at all takes a schema built for it. The project that pins the
**per-read** caps (generator#420) carries an array field precisely to push the
derived budget out of the way — measured, 42 bytes there — because otherwise its
images would be refused by the byte budget before the per-field cap they exist to
test was ever consulted. That choice makes those images structurally unable to
put a *skipped* field over the budget. So the span-cap case uses a **string-only**
schema, where the walk yields 11 bytes: an over-budget field at an undeclared id,
and a §7.3-mismatched one, each carrying a declared field **behind it in the same
message** — separate images could not tell a working skip from one that ate the
next field, and only the neighbour's exact value does. For a *declared* field the
two caps are inseparable by construction, the budget being derived so that nothing
within its per-field cap can exceed it; that is why a skipped field is the only
place this cap is observable on its own, and why the gap could exist unnoticed.

**Allocation shape: check first, then allocate once.** No generated decoder may
allocate from an untrusted wire count *before* checking it, and an over-cap count
is `LimitExceeded` — never a clamp to the cap, which is the #100 lesson again.
What follows the check depends on whether the size is known up front, and only two
shapes are conformant:

- **A — the size arrives before the payload** (native integer arrays §4.7, fixlen
  arrays §4.8, and `string`/`blob` lengths). Check the count/length against the
  schema bound or the cap, then allocate **exactly that count**, once. No growth,
  no reserve-and-extend: the wire already said how big it is, and the cap already
  bounded what that may be.
- **B — the size is only known at the end** (sequence/wrapper arrays, whose length
  is *highest present id + 1*). There is no count to allocate from and no second
  pass available in a streaming decode, so the container **grows** as elements
  arrive. Growth is bounded by construction: the index check above rejects
  `id >= max_dyn_array_count` before the grow. Grow geometrically to at least
  `id + 1` rather than exactly `id + 1`, so a sparse array does not cost O(n²)
  copies.

  This shape is the one the shared file's `sequence_growth` block measures, and
  since generator#449 every backend whose containers actually grow runs it
  (§12 item 1, *Growth*). It is worth being precise about what that reaches: the
  index check is **generated** code in all of them, so no corelib test can make
  it fail, and until then no tier did. What it still does not reach is the
  *geometry* — "to at least `id + 1`" is invisible to a length-and-outcome
  assertion, and stays a per-language allocation-counting concern.

Growth belongs to **B alone**. Its earlier appearance in the A shape (#96/#98 —
Java's lazy array growth, merged 2026-07-08) was a heap-exhaustion mitigation
written the day *before* the config caps of #102 existed, and the caps replaced the
need for it: once an untrusted count is checked against a finite bound before the
allocation, allocating it exactly is both safe and cheaper than growing into it.
Statically bounded profiles are unaffected — they were never growing.

**The A shape landed in generator#386**, in the four backends that had copied the
#96/#98 pattern: **Java**, **Kotlin**, **C#** and **Zig**. Each reserved a small
fixed capacity (`Seq.ARRAY_INIT_CAP` / `Seq.ArrayInitCap` = 16,
`sofab.arrays.ARRAY_INIT_CAP` = 1024) and grew toward the announced count as the
elements arrived; each now allocates the checked count exactly, and the per-element
store is a plain indexed write with no growth call, no per-element reference store
back into the message object, and no per-array growth ceiling to carry. Go's LEAF
arm was already in this shape; **Rust's was not, and this sentence is what hid
that** (generator#505, two weeks after #386 closed). Go's `make([]T, 0, count)`
reads like the reserve-and-extend the A shape replaced, but it is a single
allocation in the exact size and `append` never reallocates behind it — judged by
behaviour rather than by spelling, it satisfies A, as do the statically bounded
profiles whose capacity is in the container's type. Rust std *was* spelled like A
and behaved like B: `array_begin` checked the wire count against the schema
`count` and then discarded it, leaving a `Vec::new()` to grow under the element
pushes. Its schema-bounded arrays now reserve that checked count exactly,
`reserve_exact` after the reject and never before it — measured on
`vehicle_telemetry`, decode −1.50% on `rust-rs` and −0.91% on `rust-rs-no-std-dyn`
with every encode cell and both fixed-capacity profiles unchanged, and under a
counting allocator a decode of `u32[4] + u16[8] + u64[32]` falls from 7 allocator
calls (4 of them a growing realloc, 232 bytes memcpy'd) to 3 and none. The one
cost is `rust-rs-no-std-dyn`'s `.text`, +284 bytes: `allow_dynamic` under `no_std`
is the one profile that is both size-sensitive and heap-backed, and it is kept
because reallocation churn on a firmware heap is the worse of the two.

The **matrix ROW** is Rust-only, and the Go/C# parallel above does not extend to
it: at a row header the sibling backends install a fresh row and let it grow
(`corelib-go`'s `UnsignedMatrixSeq.ArrayBegin` clears `s.cur` and places the row
at `ArrayEnd`, csharp emits `new List<uint>()` with no capacity, zig allocates
only because its rows are slices). Rust CLEARS the row and then sizes it from
the inner `count` `rowGuards` has just checked.

The clear is generator#509 and is a §7.4 obligation rather than a sizing one — a
row is an array, so a repeated row id replaces it — and it is what makes the
pre-size unconditional. It briefly was not: the reserve landed first, behind an
`if _r.is_empty()`, because with no clear a repeating row id found the previous
occurrence's elements still there and `reserve_exact` is capacity *on top of the
current length*, so reserving would have asked for `len + M` and done it exactly —
one precise realloc per repeated header, slower than doing nothing. With the clear
ahead of it the length is always zero, the guard could only ever be true, and it
is gone.

**A wrapper string/blob array is NOT pre-sized.** It has no count header, so there
is no wire count to size it from: its length is the highest element id + 1 (§5.1)
and is known only at the end. Rust std places each element with
`sofab::seq::place_elem` (push defaults up to the id), so a `count: 5` `Vec<String>` goes 0 → 4 → 8, a
malloc plus a realloc. Reserving the schema `count` on the first element would
save that, and the arena's rust row measured +7.9 % for it on its one `count: 5`
string array — but `count` is a capacity, not the length the message carries, so
it would allocate the declared worst case on every decode (up to
`max_dyn_array_count` elements, ~1.5 MB of `String`s, for one element on the
wire, and again per row when nested). That is exactly what `allow_dynamic: true`
exists to avoid: it trades speed for allocating only what a message holds. The
native-array pre-size above is not the same move — it reserves the WIRE count,
which is the real length. `tests/conformance/rust/decode_stack_depth.rs` pins it:
a `count: 1000` string array carrying one element must not hold room for 1000.

**A schema bound is not a ceiling by itself.** `count > N` establishes only that
the wire stayed inside the *schema's* `N`, and `schema/sofabuffers-schema-v1.json`
caps `N` at 2147483647 — so a pre-size taken on `N` alone lets a truncated packet
buy the field's declared worst case. Measured on `arr: array<u64>, count:
2000000`: a **four-byte** prefix (the array header and its count word) allocated
16,000,000 bytes before returning `Incomplete`; the same input costs 0 with no
pre-size. Rust therefore clamps every reserve at the resolved
`max_dyn_array_count`, resolved at generate time so a bound at or under the
ceiling emits a bare `count` and pays nothing. Clamping is free of meaning:
capacity is a hint, and a `Vec` whose wire really delivers more still grows to
hold it — nothing is truncated and no verdict moves. The residual is honest and
worth stating: that same four-byte prefix still costs 524,288 bytes, the ceiling's
worth, where before generator#505 it cost none. That is the price of the
pre-size, and it is bounded by the number this project already calls its
amplification barrier. **Go and C# take no such clamp**, and whether they should
is the same open question one paragraph down.

**A reject decides the verdict; it does not stop the delivery** (generator#508).
The A shape's safety rests on "an untrusted count is checked against a finite
bound before the allocation", and in Rust that sentence was only half true: after
the check *failed*, the elements it refused went on arriving and went on being
stored. `self.inv` / `self.lim` are sticky flags read at the END of the decode,
not an abort channel — the corelib cannot see either, so it delivers every element
the wire announced — and `array_begin` arms the per-array fill counter from that
same untrusted count *before* the bound is compared. A reject that only returned
therefore left a fill budget of `count` behind. Measured on `corelib: rs`, a
forged `count = 1000000` on a field whose declared storage is 32 bytes peaked at
**8 MB** of heap while correctly answering `InvalidMsg`: the allocation was
governed by the wire count, not by the schema bound, which is precisely what the
bound exists to prevent. Every rejecting branch now zeroes the fill counter
(`self.afill = 0`, `fillReject`) — the schema-`count` header, the receiver-cap
header, a native row's id and inner-count bounds, and an element that trips its
declared width mid-array — which routes the elements that follow into the
`afill == 0` skip the element store already opens with.

**The disarm is the mechanism, rather than a flag test at the store, because it is
nearly free.** The store's first statement is already `if self.afill == 0 { return;
}`, so a reject that zeroes the counter reuses a branch on the path; an
`if !self.inv` at the store would be a branch on every element of every array on a
maxspeed target, for a condition false in every honest decode. All five rust Ir
cells HELD, but not at zero: encode is unchanged everywhere, decode read +3 Ir on
`rust-rs` (23016 → 23019) and on `rust-rs-no-std-dyn` (38455 → 38458), 0 on
`rust-rs-no-std` and `rust-rs-static`, and **+45 Ir on `rust-rs-unbounded`
(21187 → 21232, +0.21%)**. That last one is a real and reproducible cost, not
run-to-run spread: Callgrind Ir is deterministic for a fixed binary, and
`results-raw.txt` records what each run actually read — held cells included — which
is why the raw file carries 21232 while `results.txt` keeps the 21184 it was
holding. The cell holds because +0.21% is inside the 0.3% hysteresis band, not
because the reading is noise; the `unbounded_ingest` schema puts the new
`self.afill = 0` stores into width-guard branches in the hot decode loop and the
cost shows up as code layout there. In `.text` the change costs +48 bytes on
`rust-rs-no-std` and +12 on `rust-rs-no-std-dyn`.

Those 48 bytes are a **deliberate purchase on the strictest footprint row**. The
heapless profiles never had the defect — `heapless::Vec::push` returns `Err` past
`N`, so no forged count could grow that container — and the disarm buys them only
that a rejected array is left empty instead of holding the first `N` elements of
what it refused, which no `try_decode` caller can observe, since an `InvalidMsg`
hands back no message at all. They are bought anyway so that one sentence describes
every Rust profile: a reject stops the fill. Gating the disarm on growable storage
(the same predicate that already suppresses `reserve_exact`) would give the bytes
back and remains available; it is not taken here because a guard whose shape varies
per profile is exactly how a defect comes back on one profile only.

Two scope notes, both corrections to what the defect looked like from outside.
The **fixlen (fp) count header** is a separate emitted arm from the integer one,
reached through its own subtype, and was exposed identically — 8 MB for the same
forged count on an `array<fp64>, count: 4`. And **`rs-no-std` is not uniformly
safe**: with `allow_dynamic: true` its container is `alloc::vec::Vec` and it
measured exactly like `rs`. The safe profiles are the heapless ones, on either
corelib. `tests/conformance/rust/overcount_array_alloc.rs` counts the bytes on
both exposed profiles, because — as with the two rows above it — the verdict was
right before the fix and after it, and only the byte count tells the builds apart.

**Rust's count-LESS arm is the one place in the family that still grows**: the
four backends above allocate the cap-checked count there too, and generator#505
scoped Rust to the schema-bounded arms only. Whether that arm should follow is
open — the argument against is that `max_dyn_array_count` is a refusal threshold
and sizing from it lets a small message ask for 65536 elements; the argument for
is that this section already answers that objection with "checked before the
allocation", and that the clamp above now makes the bounded arm reserve *at most*
that same number anyway. Three things are worth recording about the conversion:

- **The A/B split is decided by the wire, not by the schema.** A native array
  *without* a schema `count` still has a wire count **header**, so it is shape A —
  the caps are what bound it, and the earlier wording ("count-less array arms")
  read as if it were B. Only a wrapper/sequence array, which has no count header at
  all, is B.
- **A row's own element count was unbounded in all four.** The outer array's
  `count: N` bounds a native matrix row's **id**; nothing bounded how many elements
  the row itself claimed unless the row was schema-unbounded and picked up the cap
  by accident. A row now takes both verdicts, id first, then count: INVALID against
  the inner schema `count`, `LimitExceeded` against the cap. This is not a cost
  change — it is the §7.1 bound the row was missing, and it is what makes the row's
  exact sizing safe.
- **Java and Kotlin's bulk offer widened as a consequence.** `Visitor.arrayBulk`
  needs a destination sized to `count` up front, which is why it was restricted to
  schema-bounded arrays: theirs was the only count that had been checked. Every
  native integer array is now sized that way, so the offer reaches the unbounded
  ones too — the untrusted-count objection is answered by the check rather than by
  the reservation. (It later narrowed again on a different axis: an `enum` or
  `bitfield` element declined it, because the only bound the offer carries is the
  destination array's width and neither target held those two at the width their
  declaration implies — generator#516. Both answered that at the root instead and
  now back the two kinds at the implied width, so the offer covers them again.)

One call site survives the conversion as a no-op: Zig's dynamic slices still store
through `sofab.arrays.putGrowing`, whose growth branch is now unreachable (the
slice is already `count` long, so `i >= s.len` implies `i >= n` and the helper
returns on its first line). Reducing it to the bounded put it has become is
corelib-zig's half, filed as corelib-zig#67.

#### 9.5.1 Python: declaring the schema bound, and what the declaration costs

corelib-py owns the schema-bound rule in one place (`Decoder._settle_bound`) and
reaches it from two routes: a destination map's entry, and
`Visitor.on_schema_bound(field_id, n) -> int`, asked at the count/length header
for a `string`, a `blob` or an array the handler accepted. Returning `n >= 0`
makes a wire count/length above it INVALID (§7.1). The `python` backend declares
through the hook (generator#406) instead of carrying a generated copy of the
comparison.

The hook carries a second half, and it is what makes handing the codec the caps
conformant: declaring a bound **spends** the receiver cap parked on that field.
corelib-py reads the cap at the count/length word and parks the verdict on the
pending value rather than raising it, so there is a window in which the handler
can say "the schema bounds this one" and take the cap off — §6.2.1's exclusivity,
honoured with the numbers in the `Decoder`. corelib-py#137 then made all three
caps **required arguments** of `Decoder(...)`: the codec holds none, defaults
none, and reads no omitted one as unlimited, so generated Python states them and
the comparison runs once, in the codec.

**What generated code owes in exchange is two DECLINES, and both are `on_field`'s.**
The parked verdict is dropped on a field the handler declines, and raised on one
it accepts — so a field the visitor accepts is a field it *reads*, whatever it
then does with the value:

- the **§7.3 tag mismatch**, below; and
- an id the scope **does not declare at all**. That field is not one this handler
  reads, §6.7.2 walks it, and §6.2.1 forbids a cap to reach it. Nothing else can
  say so: the decoder has no schema, and a visitor that simply ignores the value
  has still accepted the field. Measured, without the decline: an over-cap array at
  an undeclared id fails the decode with `SofaLimitError`, where §6.2.1 requires
  COMPLETE.

That decline is a set-membership test per scope (`fld.id not in {…}` — CPython
folds a set display of constants into a frozenset), which is cheap. What is not
cheap is that it makes `on_field` **unconditional**: a class of plain scalars used
to emit none at all. Measured against the same corelib, `decode`, best of seven:

| schema | before | after | delta |
|---|---:|---:|---:|
| `vehicle_telemetry` (79 B, `on_field` already emitted) | 31.1 µs/2000 | 32.5 | **+4.7%** |
| two scalars (7 B, `on_field` newly emitted) | 10.0 µs/5000 | 13.0 | **+29%** |

The second row is the cost of the hook itself — one Python call and one `Field`
object per field — on a message small enough that nothing else amortizes it, and
it is the same cost the table below already charges the schema-bound declaration
with. The table route removes both at once.

**The §7.3 tag test cannot go with it.** The hook is told the id and the
announced count/length and nothing else, so it cannot tell this field's value
from a header that merely reuses its id with a contradicting wire type — and
MESSAGE_SPEC §7.3 is explicit that against a schema bound the skip wins ("the
subtype is therefore decided first and the schema bound applied only to a field
that survives it"). Generated code therefore keeps the tag test one hook earlier,
in `on_field`, and **declines** a mis-tagged field outright. Without that, a
40-byte `blob` arriving at the id of a `string, maxlen: 32` is reported
`SofaDecodeError` where the spec says skip. The map route needs no such guard:
the corelib runs the tag test ahead of a table entry itself.

**Measured, and it is a loss.** Ir/op for `decode`, `tests/bench` row
`python-native`, `vehicle_telemetry`, one corelib-py build:

| generated handler shape | Ir/op | vs before |
|---|---:|---:|
| bound chain in `on_field`, count in `on_array_begin` | 522,503 | — |
| bound declared in `on_schema_bound`, tag test in `on_field` | 574,968 | **+10.0%** |
| *(the same without the §7.3 tag test — not conformant)* | 565,054 | +8.1% |

The cost is one **Python call per aggregate field** (+37,397 Ir on its own,
~1,300 Ir per call), which the two-integer signature reduces but cannot remove;
the attribute reads it replaces are worth a tenth of that, and the §7.3 tag test
is worth 9,914. `on_array_begin`'s count check was only 2,105 Ir to begin with.
The change is kept for what it fixes, not for what it costs: the §6.2.1 defect
above, and one implementation of the rule instead of two.

**The shape that pays is the table, and it is now the shape.** A destination map
declares its bounds **once**, at construction, so no hook is called per field
*and* the corelib's own §7.3 tag test sits ahead of the bound — both problems
above disappear together. The Python backend therefore emits a corelib-py
`Binding` per generated class, handed over through `Visitor.destinations()`
(`generators/python/binding.go`, generator#561): every field the table names is
written straight into a slot the module owns, with no typed hook, no `on_field`
and no `on_schema_bound` for it, and one straight-line `scatter()` moves the
slots onto the dataclass when the decode completes. The flat visitor is unchanged
for everything the table cannot carry, and the two compose in one decoder — the
table is reached *through* the one decode surface, never beside it (§5.3.1).

Measured, `tests/bench` on `vehicle_telemetry`, same corelib-py build both sides:

| row | encode | decode |
|---|---:|---:|
| `python-native` | 130,361 → 130,544 | 789,779 → **424,135 (−46.3%)** |
| `python` (pure) | 1,081,799 → 1,082,257 | 2,336,693 → **1,931,996 (−17.3%)** |

Encode is untouched — corelib-py has no encode-side table.

**What the table carries** is everything the schema declares, except three shapes
it has no entry for:

* a **union**, at any depth (§11 *Tagged unions*): a table maps each id to a
  FIXED slot once, at construction, so it cannot say "the last of several option
  ids wins, and a new one discards the held one" (MESSAGE_SPEC §7.4.1) — two
  options in one frame would both land. The union's scope stays open, so the
  visitor receives its `on_sequence_begin`, and a scope that contains a union is
  not bindable whole either;

* a **wrapper-sequence array** (elements of `string`, `blob`, `struct`, `union`
  or `array`), whose elements are per-index scopes rather than values;
* an array the schema leaves **unbounded**, whose destination would be as many
  slots as the wire asks for — which §6.6 forbids — and one whose declared count
  is over 32, which is a cost limit rather than a rule (below).

Every declared WIDTH rides the entry: `max_value` / `min_value` for a scalar
(corelib-py#149), `elem_max` / `elem_min` for an array's elements, `maxlen` for a
string or blob, `cap` for an array's count. The decoder applies each at the value,
before the store, which is where §7.1 has to be applied for a truncation behind an
out-of-width value to be INVALID rather than INCOMPLETE (§5.2). So generated code
carries no width comparison at all for a bound field, and `on_schema_bound` is not
asked for one either.

**A boolean is the one kind with no width to ride the entry**, and it takes a
binder of its own for it. CORELIB_PLAN §4.4 gives a boolean no wire type and no
declared width at all: it travels as an unsigned integer, an encoder MUST write
`true` as `1`, and a decoder MUST read **every** value other than `0` as `true` --
normalized away, so a re-encode emits `1`, and never INVALID however wide the
varint is. So a boolean binds through corelib-py's `boolean` (scalar) and
`boolean_array` (elements), the read kinds corelib-py#158 added, and neither entry
is given a `max_value` or an `elem_max` to carry: `bindScalarWidth` and
`bindElemWidth` name `KindBool` in the same arm as the floats and return before any
range is looked up, and `ir.NarrowRange` would answer `ok=false` for it anyway
(generator#590).

That the array half is a **separate binder rather than `unsigned_array` without a
width** is the point, not an implementation detail. `unsigned_array` HAS an
`elem_max`; binding a boolean through it with the ceiling its one legal pair of
values suggests makes `256` INVALID, which §4.4 forbids — and that is #581, found
in the C++ backend, where an `array of boolean` stored through a width-limited
unsigned element made a sender's `true` decode as `false` with the outcome still
COMPLETE. `boolean_array` takes no width argument, so the mistake is out of reach
here rather than merely unwritten.

The mapping lives in the corelib on the **bound** route only. The Visitor is
deliberately unchanged: `on_unsigned`/`on_unsigned_array` still hand over the RAW
value, because without a table the decoder cannot know a field is a boolean. A
boolean array reaches that route whenever it is not bound — a declared count over
32, no declared count, or a scope that is not bindable — so the generated
`[bool(_v) for _v in value]` there is what applies §4.4 for those fields and stays.
On the bound route the scatter's `U[at] != 0` no longer normalizes anything; it
CONVERTS an `int` slot to the `bool` the field is. It stays `!= 0` rather than
`== 1`, which is correct against the binder and would silently turn a
non-canonical `true` into `false` if that ever stopped holding. The two spellings
are INDISTINGUISHABLE at runtime while the binder normalizes -- no round trip,
conformance driver or shared vector can separate them -- so the spelling is pinned
in `binding_test.go`, which is the only place that can see it.

Measured (`tests/bench`, both engines, same corelib-py on either side): routing a
boolean array through the corelib costs decode **+5.6 Ir per element** on the
native engine and **+413 Ir per element** on the pure one -- the bound read still
converts `int` to `bool`, so this route got marginally dearer, and the gain is
structural rather than a speed-up. Encode goes the other way, the generated 0/1
list comprehension having gone: on a message dominated by an `array<boolean,
count: 32>`, **−38.8%** native and **−31.0%** pure. Across the whole
`vehicle_telemetry` bench row, whose boolean array is four elements among thirty
fields, that nets out at −1.27%/−0.35% encode and +0.27%/+0.12% decode.

**A nested scope is entered when its own subtree is bindable**, and its table is
then `closed`. The decoder descends into a bound sequence by itself and tells the
visitor nothing (corelib-py#146), so while the walk is inside the child the
visitor's `_c` still names the parent — and an id the child does not name would be
offered to it under the PARENT's location, where an arm would store someone else's
value. `Binding(closed=True)` (corelib-py#150) is what makes that impossible: a
closed table skips what it does not name, sequence and all, exactly as a decoder
with no visitor does. A scope that still holds an unbindable field cannot be
closed, so the table does not descend into it; a class the table covers **whole**
emits a handler with no hooks at all — storage, `destinations()`, `scatter()`.

Two cost thresholds, both measured rather than assumed:

* a class binding fewer than **three** fields emits no table at all — the words
  buffer, the objects list, the two views and the `scatter()` call cost about what
  two saved callbacks are worth (+12.6% at one bound field, +2.4% at two, −2.5% at
  three, −20.4% at six);
* a native array is bound only up to a declared **count of 32**. An array is the
  one kind a table materializes twice — the decoder fills `count` slots and the
  scatter builds the list out of them, where the typed hook receives the list the
  corelib already built — and it costs those slots whether the array arrives or
  not. Measured with the array on the wire: −9.9% at 8, −5.2% at 32, +0.6% at 64,
  +32% at 512, +69% at 4096; with it absent, the prefill alone is +1.7% at 32 and
  +147% at 4096. Nothing else has that shape: a bound string or blob is one object
  in the list and the scatter moves the reference.

**The element index went to the corelib too (generator#587), both bounds included.**
A wrapper array's index is the one bound the codec cannot see, and the backend used
to emit it inline — `if fld.id >= 4: raise SofaDecodeError(...)` or
`>= MAX_DYN_ARRAY_COUNT: raise SofaLimitError(...)`, then a
`while len(_t) <= fid: _t.append(...)` gap fill — at every wrapper array. That is
code with the same shape for every schema, so it is now three corelib-py functions
in `sofab.collectors`, each taking the schema `count` (or `UNBOUNDED`) and the
receiver cap as two exclusive arguments, bounding **before** it grows:

| element | call | emitted in | gap value |
|---|---|---|---|
| `string` / `blob` | `reserve_leaf(out, id, "" / b"", count, cap)` | `on_field`, at the element's header | the shared immutable default |
| `struct` / `union`, native matrix row | `reserve_elem(out, id, Elem / list, count, cap)` | `on_sequence_begin` (struct/union), `on_field` (row) | a fresh `make()` per slot |
| wrapper row | `reserve_row(rows, id, count, cap)` | `on_sequence_begin` | a fresh list; the row at `id` is rebound (§7.4) |

A leaf is *reserved* at its header rather than *placed* at its value, so the index
verdict still lands before the payload is read (§5.2: INVALID outranks INCOMPLETE)
and each element costs one corelib call; the value hook is left a plain
`out[fid] = value`. What stays generated is per-schema routing: the §7.3 decline in
front of the call, the field-level `= []` replace, the `_ixN` registers and the
scope stack. The cap argument is `MAX_DYN_ARRAY_COUNT` where the schema has an
unbounded array, else the configured number as a literal — the same rule
`capsArgs` follows, and there the corelib never compares it. Python has no
compile-time constant form, so the count is a literal argument (`LOAD_CONST`).
The old child-visitor collectors (`StringSeq`, `NestedSeq`, …) were deleted rather
than kept beside the functions: a flat visitor has no child to hand back, and a
held collector instance measured slower per element than a plain function.

This was the one target where the move adds a CPython-level call per wrapper
element, so both engines were measured (Callgrind, subtract, the `python` /
`python-native` rows on `vehicle_telemetry`, the same corelib-py build on both
sides): **pure** decode 1,941,506 → 1,951,946 Ir/op (+0.54 %), **native** 433,632 →
432,798 (−0.19 %, noise). The native engine pays nothing because corelib-py's
`_speedups` carries compiled twins of the three functions, re-exported whenever the
native engine is active; the pure functions alone cost it +2.5 %.

#### 9.5.2 Rust: which caps stay in the generated visitor

CORELIB_PLAN §6.2.1 (doc PR #86) settles that a corelib **MAY** take a receiver cap
as an argument and run the comparison itself, and that the cheap way to do it is to
hang the number on a call generated code already makes — the compare then folds in
beside a bound test already there. Every other target has such a call: C++
`readString`/`readBlob`/`readArray`, Zig `arrays.allocCounted`/`reserveElem`/`placeElem`, Go's, Dart's and
TypeScript's collectors, Java's, Kotlin's and C#'s `PayloadAcc`, Python's decode
entry — see the table in §9.5 for which kinds each one carries.

**Rust std had none, and for three of its four kinds still has none.** The generated
visitor holds the whole message mutably:

```rust
struct V<'a> { m: &'a mut VehicleTelemetry, acc: sofab::PayloadAcc, lim: bool, ... }
```

The collector shape Go and Dart use hands the corelib the *destination* to HOLD —
`sofab.NewStringSeq(&m.Warnings, bounds, caps)`. Its Rust equivalent, a collector
object kept across callbacks, would be `&mut self.m.warnings` alongside the
`&mut self.m` the visitor already holds: two overlapping mutable borrows, which the
language rejects. A **free function** that borrows one field for one call does not
alias, and that is what `sofab::seq` is (generator#587): `place_elem(&mut
self.m.warnings, id, Bound::Schema(4), s)` borrows the field only for the call. So
a wrapper array's element **index** — the one kind that has a corelib call to ride,
the call that grows the container — is compared in the corelib, against the
`Bound::Schema(count)` or `Bound::Cap(MAX_DYN_ARRAY_COUNT)` generated code passes
(§9.5.6). For the other kinds the argument stands: the one corelib call on a
string or blob's path, `acc.feed(total, offset, chunk)`, sits *after* the point a
cap must fire at; moving the check there would buffer the payload first and
reject it after, which is the eager-allocation §6.2.1 exists to prevent — and a
native array count has no corelib call at its header at all.

**The one route that stays open is not worth taking.** Limits handed in per decode,
with the corelib checking in its own header walk, borrows nothing and would work —
but the corelib knows no schema, so it would cap schema-bounded fields too unless a
`schema_bound` callback is added for it to consult. That is exactly the shape of
Go's retired `WithMax*` options: a global bound tested against every field, with a
dynamic call on breach. Measured, that shape costs **+3.14%** of decode in Go
against **+0.77%** for Rust's present inline guard — so the move would very likely
make Rust slower while adding a corelib feature and a generated bound table. (The
3.14% is measured in Go, not Rust; the transfer is reasoned, and no Rust
measurement was taken.)

**Rust std is therefore exempt for those kinds**: its string/blob length and native
count `max_dyn_*` guards stay in the generated visitor, per field, at the
count/length header, ahead of any accumulation. For a
string or a blob that header is `fixlen_begin`, not the payload callback: the arm
sat in `string`/`blob` for a release, which is one callback too late — a message
ending immediately after the length word reaches no payload callback at all, so
`02 a2 06` answered `Incomplete` while the exemption's own terms promise
`LimitExceeded` (the array count was always right, at `array_begin`). The arm now
sits beside the schema-`maxlen` arm that was already there, in `fixlen_begin`,
which is the only placement the sentence above actually licenses. This
concedes nothing to §6.2.1 — the numbers still come from generated code and
corelib-rs holds no limit of its own, which is the rule the section is about, and
it **MUST NOT** gain one. `rs-no-std` is out of scope for a different reason: its
profile rejects an unbounded field at schema-validation time, so no field a cap
could govern exists there.

**An exemption is a claim about where the guard sits, so conformance pins where it
sits.** The other ports inherit the placement from the corelib call they hang the
cap on; Rust's is generated, and only a decode of real bytes can show it is in the
right place. `tests/conformance/rust/run.sh` builds one project with all three
`max_dyn_*` keys set and asserts, per hand-built message:

* the cap fires on each unbounded kind and answers **`LimitExceeded`** — the §6.3
  category for a policy refusal of well-formed bytes — while a value at the cap
  still decodes;
* it fires **at the header**, on an image with **no payload byte at all**: `02 a2
  06` and the blob and 1 MiB twins. This is the row the payload-carrying rows
  cannot stand in for, because a cap held one callback too late still answers
  `LimitExceeded` for them, and its controls are what keep it honest — an in-cap
  length then EOF stays `Incomplete`, an over-cap length at an undeclared id stays
  `Incomplete`, and an over-`maxlen` length at that same word stays `InvalidMsg`;
* a **MESSAGE_SPEC §7.3 skip is never capped** (generator#410): a signed array at
  an unsigned-declared id, a blob at a string id, a string at a blob id, an
  unknown id, and the wrapper-array twins of all four. Every row is over its
  kind's cap and every row must decode **`COMPLETE`** with the declared field left
  at its default — a receiver that refuses a message whose only offence is a field
  it was never going to read is the defect the rule exists to prevent;
* a **schema-bounded field is governed by its own bound alone**, and the schema
  bound is deliberately set *above* the cap so the two cannot be confused:
  `maxlen: 32` under a string cap of 8 accepts 20 bytes and answers `InvalidMsg`
  at 40, `count: 6` under an array cap of 4 accepts 5 elements and rejects 7 the
  same way. Neither ever answers the cap's category, which is the precision a
  decoder-level cap cannot have (§6.2.1) and the reason §9.5's second family is
  being retired.
* and a **rejected count stops the fill**, which is the one property in this list
  that no verdict assertion can reach: over-count and over-cap headers alike
  return the right answer whether or not the elements behind them are still being
  collected, so `overcount_array_alloc.rs` counts allocator bytes instead
  (generator#508). It runs on both heap-backed profiles — `corelib: rs` and
  `rs-no-std` with `allow_dynamic` — and pins the accept path of all three arms in
  the same file, so a decoder that disarmed too eagerly fails it too. Each of its
  three budgets is written to sit BETWEEN the two builds rather than merely above
  the fixed one: a budget of twice the legitimate reserve also covers the pre-fix
  reading, and a row written that way passes against the defect it was added for.
* and, one level past that, **a crossed cap stops a LATER count-less array too**
  (`post_limit_fill.rs`, generator#511). The bullet above disarms the fill of the
  field that tripped the cap, which is why the per-element `if !self.lim` at an
  unbounded array's store looked redundant — it is not, and not marginally.
  Three arms set the sticky flag and disarm nothing, because no fill is armed at
  them: a wrapper element's over-cap index, a nested wrapper element's, and an
  over-cap string/blob length. A well-formed count-less array after any of those
  arrives with its own fill armed. Two properties turn on the store's test, and
  no verdict shows either: `decode`, the infallible entry point, hands back the
  message it filled — `nums: []` with the test, `nums: [1, 2, 3]` without it,
  behind the same over-cap string — and a refused message stops COLLECTING
  ELEMENTS into a later count-less native array (2000 legal matrix rows behind an
  11-byte breach: 8 bytes/decode against 32,104 — 104 until the bullet below
  refused the row HEADER as well). `try_decode` and `Decoder`
  answer `LimitExceeded` either way and neither hands back a partial message,
  which is precisely why the question needed measuring rather than reasoning. The
  test costs −0.36% of `rust-rs-unbounded` decode to remove; it stays.

* and, past the ELEMENTS, **a crossed cap refuses every CONTAINER behind it**
  (generator#518). The test above wraps the native element store and nothing else,
  so container growth, the gap fill in `array_begin` / `sequence_begin` and a
  wrapper-array element's own store all ran on for the rest of a refused message's
  bytes: measured at `max_dyn_array_count: 65536` behind the same 11-byte breach,
  per `try_decode`, a refused decode allocated to the byte what an accepted one
  does — an `array<string>` element at index 65535 cost 1,572,875 bytes, an
  `array<blob>` element the same, an `array<array<string>>` row 1,572,970, a
  native `mat` row header 1,572,872, and an `array<struct{u32}>` element 262,152.
  Each of those is the §9.5 ceiling ("How high the barrier actually is, once it
  holds" — `cap × sizeof(slot)`, verdict `Ok`, generator#512) reached by a message
  that happens also to be refused, so this was **effort and not a new
  amplification class**, and it had to be answered on throughput rather than on
  safety. It is answered by an `if self.lim { return; }` on each of those arms,
  which — unlike the per-element test above — sits at a wrapper element or an
  array HEADER, so it is paid once per container and never once per value: the
  five readings become 11, 11, 8, 8 and 8 bytes, and `decode` hands back an empty
  container for every one of them. Two rules govern where it goes:

  - **After the arm's own index/count rejects, never before.** `self.inv`
    dominates `self.lim` at `finish`, so refusing ahead of them would move a
    doubly-bad message from `InvalidMsg` to `LimitExceeded`.
  - **An element that is not placed is not descended into,** so an over-width
    field *inside* a refused struct or row element no longer sets `inv`. That is
    the over-index guard's own established behaviour (generator#247), and it moves
    the one-shot verdict TOWARDS the incremental one rather than away from it:
    `feed` answers `LimitExceeded` on the very chunk that crosses the cap and
    never reads the tail, so byte-by-byte feeding of those messages already
    answered `LimitExceeded` where `try_decode` answered `InvalidMsg`.

  Two shapes are deliberately **left materialising**, and measured saying so: a
  schema-`count:` NATIVE array still reserves and collects behind a refusal (32
  bytes for `count: 8` of `u32`), and so does a scalar field, whose payload the
  callback has already built before any arm sees it. Both are bounded by the
  schema rather than by the cap, so neither is the #512 ceiling; and refusing the
  native array would mean disarming its fill, which is exactly what would stop its
  elements reaching the width check — trading an `InvalidMsg` for a
  `LimitExceeded` to save a schema-bounded allocation. `post_limit_fill.rs` asserts
  a byte BUDGET only on the refused side, which can only ever move down; the
  unrefused counterweight asserts the VALUE arrived at its index and deliberately
  not a byte count, so no row of it pins the #512 ceiling as a requirement.

All of it but the last three bullets passed unchanged when the exemption was written —
those rows were written against the backend, not for a fix — and the reason is
structural: every guard is a match arm keyed by `(wire
callback, location, id)`, so a field the dispatch skips reaches no arm at all. The
arms are generated, though, and one widened to `_` would cap a skip silently with
no unit test able to see it. That is what the rows are for.

#### 9.5.3 Java: which caps ride a corelib call, and which do not

corelib-java 0.13.0 takes §6.2.1's option — "A corelib MAY take a limit as an
argument and perform the check itself" — on the calls this backend was already
making at the point each limit guards, and the guards in front of them are
deleted with it. **One implementation, wherever it runs** is what makes the
deletion mandatory rather than cosmetic: a cap is a guard here or an argument
there, never both.

Three call sites moved, and each already owned the header word the cap must fire
at:

| cap | call | compared against |
|---|---|---|
| `max_dyn_string_len` | `PayloadAcc.checkStringLength(total, bound)` from `fixlenBegin`, and `acc.string(total, offset, data, co, cl, bound)` | the announced `total`, at the length word and again before a byte is buffered or a `String` materialized |
| `max_dyn_blob_len` | `PayloadAcc.checkBlobLength(total, bound)` from `fixlenBegin`, and `acc.blob(total, offset, data, co, cl, bound)` | the same, on the blob accumulator |
| `max_dyn_array_count` | `Seq.reserveRow(rows, id, bound)`, `Seq.reserveRow<B>s(rows, id, n, bound)`, and since generator#587 `Seq.placeElem(out, id, def, value, bound)` and `Seq.reserveElem(out, id, make, bound)` | the element **index**, before anything is created and before the list grows to hold it |
| `max_dyn_array_count`, at the length word | `Seq.checkIndex(id, bound)` | the same index, one callback earlier — the one site with no reservation to ride (below) |

**The first two rows carry two call sites for one rule, and that is the point.**
`acc.string`/`acc.blob` alone is *before the buffer grows* but not *at the header*:
they fire only once a payload byte exists, so a message ending immediately after
the length word reached neither and answered `INCOMPLETE` — the defect corrected in
§9.5 above. `checkStringLength`/`checkBlobLength` is the same routine those two run
at the top of themselves, reached on its own from the hook the decoder raises at
the length word, so the rule still has exactly one implementation. Kotlin and C#
carry the identical pair (`PayloadAcc.checkStringLength`/`checkBlobLength`,
`PayloadAcc.CheckStringLength`/`CheckBlobLength`), and corelib-go's collectors have
always been built this way: `overLen` runs from `FixlenBegin` and from `String`.

**A schema `count` travels through the index calls; a schema `maxlen` does not
travel through the payload calls.** A wrapper array's declared `count` is handed to
the `Seq` call as `Bound.schema(count)` and compared there, with its own verdict
(INVALID, MESSAGE_SPEC §7.1) — see *What stays emitted* below. A `string`/`blob`
whose schema declares a `maxlen` has that bound thrown by the generated length-word
guard instead, and its `PayloadAcc` call is handed `Bound.SCHEMA_BOUNDED`, which
carries no number because the guard beside it already ran. That constant is
**not** an "unlimited" mode: it states which of the two rules governs the field,
so the two bounds can never both be in play and the format ceiling is never
presented as a receiver cap. It is also no longer accepted by any `Seq` call —
it has no count to compare, so an index handed it is `ARGUMENT` rather than a list
grown uncompared.

**The argument is a `sofab.Bound`, not a number**, and that is the corelib's half
of the §9.5 provenance rule made unwritable-around. The two answers shared one
`long` at first, with a negative sentinel for the schema case — so a call that had
*forgotten* to state a cap and a call asserting *the schema bounds this field*
handed over the identical bit pattern, and the forgotten one decoded uncapped and
unreported. `Bound.receiver(n)` is now the only way to make a number a cap and it
refuses both "forgot" values (`0`, `-1`) as §6.3 `ARGUMENT`, while
`Bound.SCHEMA_BOUNDED` carries no number at all; `Bound.schema(n)` is the schema's
number with the schema's verdict, and refuses the same two values (`Bound` is a
record so that a `static final` one folds into its compare; measured below). Generated code
builds one `private static final Bound` per live cap — `CAP_DYN_STRING_LEN`,
`CAP_DYN_BLOB_LEN`, `CAP_DYN_ARRAY_COUNT` — beside the `MAX_DYN_*` number it wraps,
and one `SCHEMA_COUNT_<n>` per distinct wrapper-array `count`, so nothing is
allocated per call and the JIT folds the constant into the comparison it guards.

**Two checks stay in generated code, deliberately, and the split is per field
kind.** A native array's own element **count** is written straight into the
message (`m.arr = new long[count]`) with no corelib call at that header at all,
and a matrix **row's** element count is a second number the one row-index argument
cannot carry (an inner array the schema bounds can sit inside an outer one it does
not). Inventing a `Cap.check()` helper to hold either would add a call to the
decode path, which is the shape §6.2.1's measurements reject — 1–2.5 points
against ~0–1% for a guard, and +0.11% for a cap folded into a call already there.

The third used to be a **flat** wrapper array of strings, blobs or sub-messages,
gap-filled by an inline `while (list.size() <= id) list.add(...)`. generator#587
moved that loop itself into `Seq.placeElem` / `Seq.reserveElem`, so the cap rides
those calls like every other array bound and no `Cap.check()` had to be invented
for it. The one site left with nothing to ride is the **length word** of a
string/blob element, where §5.2 wants the index verdict taken before the payload
so a message truncated right there is refused rather than reported `INCOMPLETE`;
it names `Seq.checkIndex` — the same routine `placeElem` runs a moment later
against the same folded constant, published for exactly that site, which is how
the rule is taken twice without being *written* twice.

**What stays emitted, for a wrapper array, is the routing — not the schema
verdict.** A declared `count` is handed to the same `Seq` call as
`Bound.schema(count)`, a `static final` of the visitor, and the corelib compares
`id >= count` itself and throws `INVALID_MSG`; nothing is emitted in front of the
call (generator#587 follow-up — before it, `Bound.SCHEMA_BOUNDED` carried no number,
so Java was the one target still emitting a literal `if (id >= N)` ahead of the
placement). The corelib compares before it grows (CORELIB_PLAN §7.2 item 8), so a
refused id leaves the list unextended and a lower id delivered afterwards still
lands. The two sites with no placement to ride — a string/blob element's length
word, and a native matrix row's header, where the row's id is judged before its
own element count — name the same constant on `Seq.checkIndex`. The refusal text
lost the field name with the move: it reads `array element index 7 above schema
capacity 4`, as Kotlin's does. What stays emitted is what has a different shape
per schema: the `cur` scope switch, the `_ex_<loc>` element-index register the
child's field arms read back, the element's own `maxlen`, and the generated
element type — reached by the corelib only through a type parameter and a
`SomeElem::new` method reference, which §8 allows. Java erasure makes this free in
code size: one `placeElem` body serves every element type a schema declares.

**Measured, because §8 makes a cost in instructions/op on a maxspeed target one of
exactly three things that can block a helper move** (Callgrind, subtract method,
§15, `vehicle_telemetry`, which exercises all three signatures on the
schema-bounded side). Against the same corelib build, so the generator half is
what moves:

| shape | `decode` Ir/op | `encode` Ir/op |
|---|---:|---:|
| both loops emitted (before) | 31,511 | 17,006 |
| `placeElem`, framed element still emitted | 31,230 | 17,006 |
| `placeElem` **and** `reserveElem` (shipped) | 31,683 | 17,005 |

Encode is the control: no wrapper-array growth runs on that path, and its ±2 Ir is
this method's noise floor (two repeats of the shipped shape read 31,686 and
31,679). The step as a whole is **+0.55 %** of decode, inside the ~0.7 % the family
has accepted for this move elsewhere and well under the 2 % that turned a
TypeScript shape down.

The split is worth recording because the two signatures do not cost the same
thing. Moving the **leaf** loop is *negative*: one call replaces a
`while`/`add`/`set` sequence emitted per array, and C2 inlines a sub-35-bytecode
static. Moving the **framed** loop costs about +1.45 % on its own, ~75 Ir per
element created, and the reason is the one the design predicted: `new SomeElem()`
inlined in the caller can have its allocation seen through, while the same
allocation behind `Supplier.get()` in a shared corelib method cannot. The lever, if
a future throughput push wants those points back, is to keep `placeElem` and hand
the framed case only its **bound** (`Seq.checkIndex` ahead of an emitted grow) —
which keeps §6.2.1's one implementation of the cap and gives up only §5.1's one
implementation of the gap fill. It is not taken here: the family wants one
recognisable shape per operation, and at +0.55 % the move is inside the budget
that choice is measured against.

Moving the schema `count` into the same call (the follow-up that deleted the last
literal `if (id >= N)`) was measured the same way, both corelib halves varied:

| shape | `decode` Ir/op | `encode` Ir/op |
|---|---:|---:|
| literal guard + `Bound.SCHEMA_BOUNDED` (step 3, re-measured locally) | 31,685 | 17,007 |
| `Bound.schema(n)`, `Bound` an ordinary class | 31,852 | 17,003 |
| `Bound.schema(n)`, `Bound` a **record** (shipped) | 31,745 | 17,004 |

The class shape cost +0.53 %, and the reason was not the call: C2's inlining
decisions were identical (`-XX:+PrintInlining`), and running both sides with
`-XX:+TrustFinalNonStaticFields` closed the gap to noise. HotSpot does not treat
an ordinary class's `final` instance fields as constants, so every compare against
a `static final Bound` loaded its number, where the literal guard had compared
against an immediate. It does trust a **record's**, which is why `Bound` is one:
`static final Bound SCHEMA_COUNT_4 = Bound.schema(4)` then folds to `id >= 4`
again. What is left is +0.19 % over step 3 and +0.74 % over the original
emitted loops (31,511). Encode is again the control.

**Where the cap is resolved matters as much as where it is compared.** The number
depends on the destination, so it is picked in the dispatch that already resolves
one: the **destination gate** at the top of `string()` and `blob()`, which
returns for every payload this message does not read. The cap rides that switch —
one store on a dispatch already there, no dispatch of its own — and collapses to a
bare constant when every destination of the kind is schema-unbounded. An arm the
gate falls through to for a `maxlen`'d field leaves `_lim` at its
`Bound.SCHEMA_BOUNDED` initializer, and an undeclared id or a MESSAGE_SPEC §7.3
wire-type contradiction never reaches the accumulator at all.

That the gate covers **both** payload kinds is what makes §6.2.1's *a skipped
field is never capped* structural here rather than a discipline. Until
generator#436 `blob()` had no gate — the reading was that a blob carries no
encoding and so has nothing to skip validating — and a cap resolved without one
has to name the schema-unbounded destinations in a switch of its own so that an
undeclared id keeps `SCHEMA_BOUNDED`. With the gate, the string shape simply
applies to both: the same defect this family has hit before (generator#410;
corelib-cpp's pre-guard sized a destination in front of `readString` and capped a
field it was required to skip) cannot be reintroduced by an arm that forgets it.
The Java conformance suite pins it end to end: an over-cap payload at an
undeclared id, and one whose wire type contradicts the declared one, both leave
the decode `COMPLETE` — and the skipped-blob row measures that it also allocates
nothing.

**Measured, and it is free.** The `java` bench row decodes `vehicle_telemetry`,
which is fully schema-bounded and emits no cap at all, so the comparison was run
separately on the **unbounded** variant of that schema — same `subtract` method,
same JVM pinning flags, one corelib build, two harnesses differing only in where
the compare lives (the old-shape one re-adds the guards and passes
`Bound.SCHEMA_BOUNDED`, so exactly one comparison runs either way):

| shape | `decode` Ir/op | `encode` Ir/op |
|---|---:|---:|
| guard in generated code | 30,636 | 17,003 |
| cap passed into `PayloadAcc` / `Seq.reserveRow*` | 30,630 | 17,005 |
| | **−0.02 %** | +0.01 % |

`encode` is the control: no cap exists on that path, so its ±0.01 % is this
method's noise floor and the decode figure sits inside it. Every run is affine in
reps to within 0.03 % (the harness gate is 1 %). That the difference is below
what the method resolves is the expected answer — the comparison did not appear
or disappear, it moved one call inwards. What the move buys is the correctness
the table above is really about: the check now sits behind the §7.3 tag test and
ahead of every sizing decision, as a property of the structure rather than of
each caller's discipline.

**One thing the move costs**, recorded because it is visible to users: the
rejection's detail line loses the field name. The corelib is handed a payload and
a number, not a schema, so it reports `string length 4096 above configured limit
1024` where generated code used to report `warnings: string length above
configured limit 1024`. Catching and re-raising to put the name back would wrap
the decode path in a `try` for a diagnostic, so the name stays out; the category,
the value and the limit — which is what a receiver acts on — all survive.

#### 9.5.4 Kotlin: the two bounds that ride a call already there

CORELIB_PLAN §6.2.1 fixes the *provenance* of a receiver cap and the *point* it
must fire at, and leaves the **site of the comparison** open: "a corelib **MAY**
take a limit as an argument and perform the check itself, and a port that does is
conformant." The cheap way to take that up is to hang the number on a call
generated code already makes, so the compare folds in beside a bound test already
there rather than standing in front of the call as a guard of its own.

corelib-kotlin-mp#30 puts the two arguments on the two support-layer calls the
generated visitor already makes on the decode path:

| what is bounded | the call | arguments |
|---|---|---|
| a `string`/`blob` payload's byte length | `PayloadAcc.string` / `.blob` | `maxlen`, `rmaxlen` |
| a wrapper array's row **index** | `Seq.reserveRow*` (11 widths), `Seq.reserveRowList` | `cap`, `rcap` |
| a wrapper array's element **index** (generator#587) | `Seq.placeElem` (string/blob), `Seq.reserveElem` (struct/union/nested row), `Seq.checkIndex` (the element's length word) | `cap`, `rcap` |

**Two arguments, not one, and the schema picks which applies.** §6.2.1 forbids a
receiver cap from touching a field the schema already bounds, and §6.3 gives the
two refusals different categories. So the generated visitor states *both* numbers:
the schema's `maxlen`/`count` (negative where the schema declares none) and the
deployment's cap. Over a declared bound is `INVALID_MSG` (MESSAGE_SPEC §7.1); over
the cap is `LIMIT_EXCEEDED`. Exactly one can ever be in play, which is why a
`maxlen: 4096` field needs no cap **raise** and a `max_dyn_string_len: 4` coexists
with it unchanged. Both arguments are required: there is no default, no sentinel
for *unlimited* and nothing retained past the call, so a schema-unbounded field
cannot be decoded uncapped.

**The generated visitor resolves the number; the corelib compares it.** The
visitor knows the schema and nothing about the length; the accumulator holds the
length and nothing about the schema. So the emitted `string`/`blob` callback
computes one `val maxlen = when (cur) { … else -> -1 }` from its own scope/id
routing and passes it. That `when` sits **behind** the destination guard, so a
§7.3 wire-type contradiction or an unknown id has already returned: a skipped
field is never capped (§6.2.1), which the callback got right before and still
does.

**The element index went the same way (generator#587), both bounds included.**
A flat wrapper array's string/blob element is placed by `Seq.placeElem`, a
struct/union/nested-row element reserved by `Seq.reserveElem` (an `inline fun`,
so the `{ Elem() }` factory lambda compiles to a direct constructor call), and a
string/blob element's index is bounded at its length word by `Seq.checkIndex`.
Each takes the same `(cap, rcap)` pair as `reserveRow*`, so the schema `count`'s
INVALID verdict is compared in the corelib too, and Kotlin — like Java (§9.5.3)
— emits no `if (id >= …)` of its own. The routing (`_ex_<loc> = id; cur = K`) stays
generated. So does the element's own `maxlen` at the length word, which sits with
the scalar fields' identical arms. The refusal message lost the field name here
too: it reads `array index 7 above declared count 4`.

Measured with the same method as Java's (Callgrind, subtract, the `kotlin` row on
`vehicle_telemetry`), with the generator varied against one corelib build:

| shape | `decode` Ir/op | `encode` Ir/op |
|---|---:|---:|
| literal guards and emitted loops (before) | 33,036 | 17,200 |
| string/blob leaf via `placeElem` only | 32,917 | 17,200 |
| … and the framed element via `reserveElem` | 33,019 | 17,200 |
| … and the length word via `checkIndex`, corelib `checkIndex` 48 bytes | 33,417 | 17,198 |
| same, `placeElem`/`checkIndex` made Kotlin `inline` | 34,007–34,018 | 17,202 |
| **shipped**: all three, corelib `checkIndex` 22 bytes | **32,922** | 17,201 |

The old generator on the shipped corelib reads 33,041, so the corelib change by
itself moves nothing. The whole step comes to **−0.35 %** of decode. The one
expensive move was the length word, and it was a JIT size limit rather than a
design problem. `checkIndex` used to build its exception in its own body (48 bytes
of bytecode), and HotSpot C2 inlines unconditionally only up to 35. At the
`fixlenBegin` arms,
`-XX:+PrintInlining` reported `Seq::checkIndex (48 bytes) too big`, and that
compare turned into a real call. corelib-kotlin-mp now takes one compare and hands
the throw to an out-of-line `refusal` that *returns* the exception (a
`Nothing`-typed call would not have helped: Kotlin follows one with a throw of its
own). At 22 bytes it is inlined at every site, and the cap folds there exactly as
the literal did. Kotlin-level `inline` is the wrong lever on the JVM. It copies the
body into every arm of the generated callbacks, and those callbacks then outgrow
what C2 inlines into the decoder loop.

**What deliberately stays a generated guard.** A native array's **count**. Its
count header arrives in `arrayBegin`, where generated code allocates the
destination itself, and no corelib call carries the number — inventing a
`Cap.check()` helper to hold it is what §6.2.1 does *not* license, and the
measurements behind this work put a new helper call at 1–2.5 percentage points of
decode. A split by **field kind** is allowed and this is it. A matrix row is the
one place both appear: its **index** rides `reserveRow*` and its own element
**count** stays in `arrayBegin`.

**Two consequences worth recording.**

- **A row's two verdicts swap order.** The index used to be checked before the
  row's element count; the count guard is now emitted ahead of the reservation
  that carries the index check. Neither allocates before its own bound, which is
  what §6.2.1 requires; only which category a doubly-bad row reports changes, and
  no spec text orders the two.
- **A cap constant is now emitted where it can never fire.** Liveness used to
  mean "the schema reaches an unbounded field of this kind". A required argument
  has to be *stated* even where the schema bound beside it makes it inert, so a
  fully bounded message emits `MAX_DYN_STRING_LEN` and never reads it. Omitting it
  is not "the corelib's default" — the corelib has none to fall back to — which is
  the same reasoning that makes Go's, Dart's and TypeScript's collector arguments
  unconditional.

**The one comparison that still exists twice, and why.** A scalar or wrapper
element's schema `maxlen` is also latched in `fixlenBegin`, at the length word. It
has to be: `PayloadAcc` is reached only once payload bytes arrive, so a message
truncated immediately after an over-`maxlen` length word would report INCOMPLETE
where §5.2.3 requires INVALID (generator#267, and the conformance leg that asserts
it). §6.2.1's "one implementation" is about which layer *owns a rule*, and the
receiver caps — the rule this section is about — now have exactly one site each.
The header-word latch answers a different obligation, and it is the reachable one:
the accumulator's `maxlen` arm is unreachable for any message that gets that far.

#### 9.5.5 C#: one resolved number, and the dispatch that resolves it

C# takes the same route as Kotlin for `string`/`blob` — the cap rides
`PayloadAcc.String`/`.Blob`, the call the generated `String()`/`Blob()` callback
already makes with the announced `total` in hand and before a byte is taken
(corelib-cs#101; both parameters are required, so there is no omitted-argument
spelling of *unlimited*). It differs in **what is passed**: one `_cap`, not a
`maxlen`/`rmaxlen` pair.

The reason is where the two bounds are decided. The callback opens with a single
`switch ((cur, id))` that answers all three questions the callback has, in the one
order §6.2.1 and MESSAGE_SPEC §7.3 permit:

1. **Destination.** An id this scope does not declare gets no arm and leaves at
   `default: return` — before a byte is buffered and before either bound applies.
   That is the §7.3 tag test, and it is why **a skipped field is never capped**.
2. **Schema bound.** A bounded field's arm throws `InvalidMessage` when `total`
   exceeds its own `maxlen` (§7.1) — at the length header, never truncated.
3. **Receiver cap.** The same arm closes by assigning `_cap`: the configured
   `max_dyn_*` constant for a schema-unbounded field, and for a bounded one that
   field's own `maxlen`, which the arm has *just* enforced. So the corelib's
   comparison is present on every call but can only fire where §6.2.1 permits it
   to, and the two categories (§6.3) stay distinct without a second argument.

Because the arm that binds an id is the arm that names its cap, the skip and the
cap cannot drift apart: there is no arm to reach the cap through that has not
already resolved a destination. The generated `if (total > MaxDynStringLen)` guard
that used to stand *in front of* the accumulator is gone, leaving one comparison
per rule rather than two (§6.2.1's "one implementation, wherever it runs"). The
blob callback is the exact twin of the string one, destination gate included — the
half generator#436 landed just ahead of this.

**Wrapper element indices ride the placement call (generator#587).** Placing a
string/blob element and reserving a matrix row have one shape for every schema,
so they are corelib-cs's `Seq.PlaceElem` and `Seq.ReserveRow`; `Seq.CheckIndex`
is the bare bound, for the length word in `FixlenBegin` and for a struct/union
element. Each takes the schema `count` (`-1` where the schema declares none) and
`MaxDynArrayCount` as its last two arguments and compares exactly one —
`InvalidMessage` against the count, `LimitExceeded` against the cap — before the
list grows (CORELIB_PLAN §7.2 item 8). So the generated visitor compares no
element index itself, and every message with a wrapper frame declares
`MaxDynArrayCount` even when the schema counts every array: the argument is
required. A native row keeps the order kind, row id (`ReserveRow`), row element
count.

**The struct/union gap fill is the corelib's too.** A struct or union element
is grown by `Seq.ReserveElem(L, id, static () => new Elem(), N, MaxDynArrayCount)`:
the corelib bounds the index and fills the gap, and generated code keeps only the
routing (binding the element index, switching into the element's scope). The
element's constructor has to travel as an argument, and that is the one thing this
costs, measured on the `csharp` bench row (decode Ir/op, `subtract`,
vehicle_telemetry): the baseline reads 69,603, the shipped shape 70,130 — +0.76 %,
encode flat at 29,166. The JIT inlines `ReserveElem` but not the delegate it calls
once per new element, and `AggressiveInlining` on the helpers changes nothing
(70,131). The `static` lambda is cached by the compiler, so a slot allocates
nothing beyond the element. Spellings that were measured and rejected: a
`where T : new()` overload, 71,508 (+2.7 %), because `new T()` in shared generic
code is `Activator.CreateInstance<T>()`; and keeping the fill generated
(`Seq.CheckIndex(...); while (L.Count <= id) L.Add(new Elem());`), 69,774
(+0.25 %) — cheaper by half a point, but a static helper emitted into every user's
tree (§8, "Never emitted silently"), and the same trade the java, kotlin and rust
backends already made the other way. A shape that would recover the half point —
a static abstract `Create()` on every generated element type, so the JIT sees
through the call — is not taken: it adds public API to every generated class.

**What stays a generated guard, and why.** Array **counts**: corelib-cs delivers
array elements one at a time through the same `Unsigned()`/`Signed()` callbacks a
lone scalar uses, so there is no per-array call to hang a count on, and inventing
one purely to hold a check is the shape the measurements in §9.5 put at 1–2.5
percentage points of decode. A string/blob element's schema `maxlen` also stays in
the arm (the receiver half is `PayloadAcc`'s). A split by field kind is allowed,
and this is C#'s.

**No arm, no switch; no reader, no field.** Every callback, not only
`String()`/`Blob()`, builds its `(cur, id)` arms first and opens the switch only
when there is at least one: a schema with no field of a callback's kind leaves
that callback's body as the bare `askip` guard, which is the skip. The visitor's
fill state follows the same rule: the primitive-array index `ai` (and its
`ArrayBegin` reset) exists only where a primitive-array field does, the `afill`
counter and its `ArrayBegin` arm only where some position is a native-array fill.
An empty `switch` is CS1522 and a written-never-read field CS0414 — warnings in a
file the consumer must not edit, fatal under `TreatWarningsAsErrors`.

**Liveness moved source.** `MaxDynStringLen`/`MaxDynBlobLen` are emitted from the
same frame walk that builds the dispatch arms, rather than from `ir.Bounds`. The
constant and the only references to it now come from one place, which is the
failure generator#387 hit from the other side: a constant the guard named and the
liveness test did not emit does not compile, and no substring assertion on the
generated source sees that.

**And the `fixlenBegin` latch stays**, for the same reason it does in Kotlin: a
schema `maxlen` must also be decided at the length *word*, because `PayloadAcc` is
reached only once payload bytes arrive and a message truncated immediately after an
over-`maxlen` word would report INCOMPLETE where §5.2.3 requires INVALID
(generator#267). That is a different obligation from the receiver caps, which have
exactly one site each.

#### 9.5.6 Rust: `sofab::seq`, one trait over four containers

corelib-rs and corelib-rs-no-std carry the same module, `sofab::seq` (`src/seq.rs`,
byte-identical but for the `alloc` gate), and every wrapper-array site the rust
backend emits calls it (generator#587). The generated code names the bound and
compares nothing: there is no `id as usize >=` left in any configuration, which
`TestRustWrapperIndexBoundLivesInTheCorelib` sweeps across all four storage
combinations.

**One `Bound`, exactly one of two.** `Bound::Schema(count)` breaches as
`Error::InvalidMsg`; `Bound::Cap(MAX_DYN_ARRAY_COUNT)` as `Error::LimitExceeded`,
and `Cap(0)` — no cap stated — as `Error::Argument`. An enum rather than a const
generic, so arrays of one container type share one monomorphised copy on the
footprint profile, and a literal bound still folds after inlining. The generated
visitor files the corelib's category through one emitted method, `V::refuse`,
into the sticky flags it already had (`inv`, `lim`, `err`): the category is
decided only in the corelib.

**One trait, four containers.** `SeqVec` abstracts the destination, because the
backend's two switches — `corelib` and `allow_dynamic` — are orthogonal and a
wrapper array can live in `Vec<T>`, `alloc::vec::Vec<T>` or `heapless::Vec<T, N>`
on either corelib. The one difference between them is that a fixed container can
be full, so `grow_to` returns `bool`; `Vec` returns `true`, which folds away. That
replaces the "push can fail" loop the backend used to emit on every fixed-field
profile. A full container answers `Error::Argument` (filed as `err`, the same
`BufferFull` the silent drop now reports) — unreachable today, since the heapless
capacity is the schema `count` and the index is checked first. The impls are
behind corelib features the generated `Cargo.toml` enables: `heapless` under
static storage (on either corelib) -- `heapless09` instead with
`heapless: "0.9"` -- and `alloc` for `rs-no-std` with `allow_dynamic: true`.

**Two heapless majors (generator#727).** heapless is part of the public surface of
every heapless-holding profile: a generated message's fields are `heapless::Vec` /
`heapless::String`, and a `heapless::Vec` of 0.8 is a different type from one of
0.9, so a project on the other major copies across and links both. The `heapless`
option therefore selects the major, and both corelibs carry one `SeqVec` impl per
major: feature `heapless` over heapless 0.8, feature `heapless09` over a
**renamed** optional dependency (`heapless09 = { package = "heapless", version =
"0.9" }`), so the two can be enabled together and neither displaces the other.
The rename lives only in the corelib. The generated crate depends on the selected
major under the plain name `heapless`, which is why the generated *source* is
byte-identical between majors: 0.9's `Vec<T, N, LenT = usize>` and
`String<N, LenT = usize>` default the new length-type parameter, and every method
the generated code calls (`new`, `push`, `push_str`, `extend_from_slice`,
`clear`, `as_str`, slices) keeps its shape, and the generated code consumes
their results without ever naming the error type, which 0.9 changed from `()` to
`CapacityError`. The 0.9
impl is generic over `LenT`, so a destination with a narrower length type is
covered too. The cost of 0.9 is its compiler floor: heapless 0.9 needs rustc 1.88,
while both corelibs keep `rust-version = "1.70"` for every build without
`heapless09` (their MSRV CI legs build the other features only, and a 1.88 leg
covers `heapless09`). The default is 0.9 all the same, declared as `0.9.4`: that
is the first release without the 2026 RustSec soundness advisories, no 0.8
release carries the fixes, and a default must not be a version with a published
advisory. 0.8 remains an explicit choice for older compilers. The conformance
suite runs the four heapless-holding legs (`rs-static`, `no-std-dynamic`,
`no-std-static`, `no-std-std`) a second time as `-hl08` legs, plus the bare
`#![no_std]` lib builds (static and dynamic, and serde without std on the static
one), and asserts each built against heapless 0.8 alone.
**Measured** (`tests/bench/run.sh --rows rust-rs,rust-rs-static,rust-rs-unbounded,rust-rs-no-std,rust-rs-no-std-dyn`,
main vs this change, same corelib checkouts): every default row is identical to
the instruction and the byte. Selecting 0.9 (one-off, the row configs plus
`heapless: "0.9"`): `rust-rs-no-std` `.text` (thumbv6m) 9971 -> 9895 B (-76),
encode Ir 9820 -> 9815, decode Ir 29695 -> 30145 (+1.5 %); `rust-rs-no-std-dyn`
unchanged (12073 B, 10229 / 38139 Ir -- its heapless use is the decode stack and
the encode buffer, not field storage); `rust-rs-static` encode 9630 -> 9625,
decode 16104 -> 16125 (+0.13 %). The difference is heapless's own code, not the
generator's: the generated source is the same.
**Measured again when 0.9 became the default** (same corelib checkouts for both
sides): `rust-rs-no-std` `.text` 9971 -> 9887 B (-84), encode Ir 9820 -> 9815,
decode Ir 29695 -> 30138 (+1.5 %); `rust-rs-static` encode 9630 -> 9625, decode
15846 -> 15653 (-1.2 %); the footprint row keeps the flash win over the Ir.

**What moved, and what did not.** `place_elem` (string/blob element),
`reserve_elem` (struct/union element — the corelib grows, the generated code keeps
binding `_ixN` and routing), `reserve_row` (a matrix row or a wrapper row: it
clears, because the array wrapper replaces, §7.4) and `check_index` (the length
word, and a native row's header ahead of its element-count check, so a rejected row
id still disarms the fill before anything is cleared). The native row keeps its
generated `count > M` check and its `reserve_exact(count)`; string/blob length caps
stay generated for §9.5.2's reason; writing a placed string into a
`heapless::String` in place stays generated because it is shared with plain scalar
string fields and is not one of the three signatures.

**Measured** (`tests/bench/run.sh --rows` for all five rust rows, before vs after,
against the same corelib checkouts):

| row | before | after |
|---|---|---|
| `rust-rs` decode Ir | 22,514 | 22,674 (+0.71 %) |
| `rust-rs-static` decode Ir | 16,080 | 16,134 (+0.34 %) |
| `rust-rs-unbounded` decode Ir | 20,845 | 21,166 (+1.54 %) |
| `rust-rs-no-std` decode Ir | 30,045 | 30,031 (−0.05 %) |
| `rust-rs-no-std-dyn` decode Ir | 38,495 | 38,546 (+0.13 %) |
| `rust-rs-no-std` thumbv6m `.text`/`.data`/`.bss` | 9,913 / 0 / 0 | 9,881 / 0 / 0 |
| `rust-rs-no-std-dyn` thumbv6m `.text`/`.data`/`.bss` | 11,641 / 0 / 4 | 11,705 / 0 / 4 |

Two corelib spellings were settled by these numbers, not by reading the code.
`Vec` grows with a push loop, not `resize_with`: ids arrive in order, so growth is
usually one slot, and `resize_with`'s setup cost `rust-rs-unbounded` +2.6 %. And
`check_index` is one flat match: a shared `(limit, verdict)` helper folded to the
same instructions but pushed the generated `fixlen_begin` over LLVM's inline
threshold, +3 % on `rust-rs-no-std-dyn`. What is left on the maxspeed rows is
`reserve_elem` on a struct element: the same checks spelled inline measured ~300 Ir
cheaper on `rust-rs`, and `#[inline(always)]` wins that back on `rust-rs` while
losing it on `rust-rs-unbounded`, so the corelib keeps `#[inline]`.

### 9.6 Worst-case message size (one walk, all backends)

Most targets emit a `MAX_SIZE` constant and size their encode buffer from it.
**That number is a property of the schema, not of the target.** The wire format
is language-agnostic — the same definition encodes to the same bytes everywhere —
so the walk that computes it lives **once**, in `internal/ir/wiresize.go`
(`ir.MaxWireSize`), alongside `ir.Bounds`. A backend must not compute it itself.

This is a correction, not a preference. Seven backends previously each carried
their own copy and they disagreed with each other:

| defect | scope | effect |
|---|---|---|
| every integer charged the full 64-bit varint width | 6 of 7 | a `u32` cost 10 bytes instead of 5 — 82 where the answer is 49 |
| a surplus framing byte per wrapper array | 7 of 7 | the field header **is** the `sequence_begin`; only the terminator is extra |
| the `fp32`/`fp64` array `fixlen_word` uncharged | C | 1 byte short per fixlen array |
| an array without `count` charged **zero** payload | Rust | a schema-unbounded `Vec<u32>` reported as bounded, at 2 bytes |

Only the last is unsafe, and only one backend had it — but no test could see any
of them, because each backend was only ever compared against itself.

**Every per-type maximum is exact; nothing is estimated.** `bool` 1, `u8`/`i8` 2,
`u16`/`i16` 3, `u32`/`i32`/`enum` 5, `u64`/`i64`/`bitfield` 10 (signed kinds are
ZigZag-mapped onto their unsigned peer's width, so they cost the same); `fp32`
1+4, `fp64` 1+8; `string`/`blob` the fixlen word plus `maxlen`. Plus each field's
`(id<<3)|wiretype` header, an array's element-count varint, a sequence's
one-byte terminator, and one `fixlen_word` per `fp32`/`fp64` array.

A `struct` is charged the **sum** of its fields, a `union` its **largest option**
— as a field, as an array element, and (`ir.MaxUnionWireSize`, Python's
per-class `MAX_SIZE`) as a union type encoded by itself. That is exact too: a
union holds one option and an encoder writes at most that one (§11 *Tagged
unions*); a held option other than `default_id` is written even at its own
default, but an option at its default is never larger than the same option at
its bound, so the forced write cannot pass the maximum.

**Encode size and decode span are different questions.** A second entry point,
`ir.MaxFieldDecodeSpan`, sizes a *reassembly window* and differs in two ways
forced by what a decoder must tolerate:

- it charges every varint its **widest** form (10 bytes) regardless of declared
  type, because CORELIB_PLAN §4.1 obliges a decoder to accept a non-minimal
  encoding — a conformant peer may legally pad a `u32` to ten bytes;
- it substitutes the receiver-side `max_dyn_*` caps (§9.5) for missing schema
  bounds, because those caps are exactly what this peer will accept;
- it charges a union the **sum** of its options, not the largest: a receiver
  must take a union frame carrying several options (MESSAGE_SPEC §7.4.1 — the
  last correctly-typed one wins, the others are not INVALID), and a peer still
  generating unions as product types sends exactly that, every option once.

Those caps must **never** reach the encode walk: a limit on what I accept says
nothing about what I may legitimately send, and sizing an encode buffer by it
would refuse a message the schema permits.

**When the schema cannot bound a message** — an array without `count`, a
string/blob without `maxlen` — there is no worst case, and the walk says so
rather than inventing one. The `max_message_size` config key then supplies a
ceiling, and generated code names the distinction so a reader can see which kind
of number they have:

| case | emitted |
|---|---|
| schema-bounded | `MAX_SIZE = <computed>` |
| schema-bounded, `max_message_size` set | `MAX_SIZE = <computed>`; generation **fails** if it exceeds the limit |
| unbounded | `MAX_SIZE_LIMIT = <limit>`, `MAX_SIZE = MAX_SIZE_LIMIT` |
| unbounded, statically-bounded target | rejected at generate time (C/`c-cpp`/`no_std` already reject unbounded fields) |

The explicit-limit check is the more useful half: a message that cannot fit the
target transport is caught while generating, not on the device. The default
(4096) never triggers it — it only fills the unbounded case.

**Why the number matters: the corelib never allocates.** CORELIB_PLAN §5.1 makes
every output buffer the **caller's**, and a corelib neither allocates nor grows
one. Generated code is that caller, so the allocation belongs in generated code —
and it needs a size, which is what `MAX_SIZE` supplies. The two cases therefore
produce two different generated shapes, and conflating them is a truncation bug:

- **bounded** — one exactly-sized buffer holds the whole message, handed to the
  corelib's buffer constructor (Rust `OStream::new`, Java `new OStream(buf)`, Go
  `sofab.NewEncoderBuffer`, Python `Encoder.over_buffer(buf, 0)`, TypeScript
  `new OStream(buf)`, Dart `Encoder.overBuffer(buf)`, Kotlin `OStream(buf)`, C#
  `new OStream(buf)`, Zig `sofab.OStream.init(buf)`).
  A value the caller filled past its own declared bound is **refused** at the
  field, before it is written (§9.6.1), not left for `MAX_SIZE` to catch: a single
  over-bound value in a small message never overflows the buffer. Whatever does
  fail a write is reported, never emitted short — §5.1 forbids returning partial
  output as if it were complete.
  Rust reports every write failure in the type: `serialize` and `encode()` return a
  `Result`, every `write_*` status is propagated with `?`, and the harness `encode`
  exits non-zero with nothing on stdout. `tests/conformance/lib/maxsize_fill.sh`
  (`check_maxsize_overfill`) feeds the max-fill message with `f_str` far past its
  `maxlen` and requires that refusal; a fixed-capacity container refuses the value
  at insert, so the static Rust variants assert instead that no write status is
  discarded.
  Measured cost of propagating every write status with `?` (`tests/bench/run.sh`,
  full run, same corelibs; main -> this change): encode Ir/op `rust-rs` 8182 -> 9731
  (+18.9 %), `rust-rs-static` 8029 -> 9630 (+19.9 %), `rust-rs-unbounded` 6762 -> 6850
  (+1.3 %), `rust-rs-no-std` 8012 -> 9665 (+20.6 %), `rust-rs-no-std-dyn` 8228 -> 9864
  (+19.9 %); thumbv6m `.text` `rust-rs-no-std` 9609 -> 10465 B (+856, +8.9 %),
  `rust-rs-no-std-dyn` 11407 -> 12135 B (+728, +6.4 %); decode Ir and `.data`/`.bss`
  unchanged. The cost is **accepted**: the alternative is a short, malformed message
  returned as complete (§5.1). A per-write `?` is the only shape available while the
  corelibs have no sticky error flag; a corelib that latched the first failure and
  reported it once at `finish` would let the generated code drop the per-write branch
  and recover most of this, and is the place to look if the footprint rows need it back.
  Zig spells the bounded shape in a few emitted lines in `encode()` (allocate
  `MAX_SIZE` from the caller's allocator with an `errdefer` free, `OStream.init`, `serialize`, `realloc` down
  to `bytesUsed()`), so the returned slice is owned and exactly the encoded size; a
  value past its bound returns `error.InvalidArgument` from `serialize` (§9.6.1).
  Measured (`tests/bench/run.sh
  --rows zig`, same corelib): `zig` encode Ir/op 10118 -> 9135 (-9.7 %), decode
  unchanged.
  C++ reports on both one-shot surfaces as a status (generator#736):
  `encode(std::vector<std::uint8_t> &)` and `encodeTo(std::uint8_t *, std::size_t,
  std::size_t &)` return a `sofab::Error` and take their destination as an
  out-parameter. They used to return the bytes and the byte count and fold a
  refusal into "no bytes" / `0` — which is also what the ALL-DEFAULT message
  produces, its encoding being legitimately zero bytes (MESSAGE_SPEC §2). So the
  refusal generator#656 made reachable from an ordinary setter was unobservable at
  the documented entry points, and the doc comment sent the caller to `encodeTo()`,
  which could not separate them either; only `serialize()` on a stream the caller
  built itself could. The verdict went into the entry points rather than into a
  `try_encode` twin because §6.1.1 closes the name set (§8, *the encode verdict
  rides in the entry point*), the same reason Rust's #673 changed a signature. Both
  are `[[nodiscard]]`, so discarding the status is a compile error in a `-Werror`
  build, and the out-parameter is emptied before the writes start, so a refused
  encode never hands back a partial message. `encode()` keeps the two shapes above
  — the bounded arm sizes the caller's vector to `_maxSize` and resizes down, the
  unbounded one drains a 512-byte scratch through a sink — and reusing the same
  vector across messages now keeps its buffer instead of allocating one per encode.
  `tests/conformance/cpp/encode_refusal_check.cpp` asserts in all four profiles
  that a refusal and the all-default message agree on their bytes and differ in
  their status, that `encodeTo()` answers both the same way, and that a buffer too
  small is `BufferFull` and not a refusal; the static-storage profiles, which clamp
  on assignment and never refuse, assert the clamp in the same leg.
  Measured (`tests/bench/run.sh --rows cpp-cpp,cpp-cpp-static,cpp-cpp-unbounded,cpp-c-cpp,cpp-c-cpp-dyn`,
  same corelibs, base vs this change): every footprint cell is byte-identical
  (`.text` 8694/8296 and 15834/14602 on ARMv6-m/ARMv7-m, `.data` 0, `.bss`
  180/300) and Ir/op moves within ±0.4 % — `cpp-cpp` encode 11546 -> 11512 raw
  (inside the hold band), decode 28254 -> 28116, `cpp-cpp-static` encode 10588 ->
  10625, the other three rows unchanged. The status costs nothing: it replaces a
  destination move-assignment that was a malloc/free pair per op, and the two
  cells that moved are GCC inlining in one TU rather than the check. results.txt
  is not updated from this measurement — a partial run cannot carry the header
  provenance for the rows it did not read.
- **unbounded** — `MAX_SIZE` is an imposed ceiling, so it must not size a buffer:
  a message above it is legal and would be silently refused. The shape is a fixed
  caller scratch plus a flush sink draining into caller-owned storage (Rust
  `OStream::with_flush`, Go `sofab.NewEncoderSink`, Python
  `Encoder.over_buffer(scratch, 0, sink)`, TypeScript
  `new OStream(scratch, 0, sink)`, Dart `Encoder(sink, buffer: scratch)`, Kotlin
  `OStream(scratch, 0, FlushSink { … })`, Zig
  `OStream.initFlush(&scratch, 0, &sink, CollectingSink.push)`, Java `new OStream(scratch, 0,
  out::write)` over a `ByteArrayOutputStream`, C# `new OStream(scratch, 0,
  ms.Write)` over a `MemoryStream`), which bounds memory by the scratch instead
  of by the message. A message above the ceiling therefore encodes on every heap
  target; `tests/conformance/lib/check_max_message_size.py` drives it.

A streaming entry point (`EncodeTo(writer)` and peers) is the sink shape for both
cases, the writer being the drain. Where the drain only *copies* what it is handed
— `io.Writer.Write` may not retain it — the sink returns without handing a
replacement buffer back, which §5.1 spells out as the take-vs-copy distinction.

One capability is worth naming because moving a target onto caller-owned buffers
can cost it: §5.1's optional **pass-through of a divisible run**, where a payload
at least as long as the buffer is handed to the sink directly instead of being
copied through. It is opt-in *at installation* ("the caller has granted it"), so
a corelib whose caller-owned constructor takes no permission parameter cannot
offer it to generated code at all — corelib-py, corelib-ts and corelib-dart are
in that position today, which costs a large single field a copy it used to avoid
on the library-allocated path.
§5.1 permits a port to always copy, so this is a corelib capability gap and never
a conformance one; a target noticing it should report it rather than keep the
library-allocated shape.

**The other direction: a decoded field owns its bytes.** The same rule read on the
decode side settles what a generated destination may store. A corelib that hands a
`string`/`blob` payload over as a *view* into the input buffer is doing its job —
it allocated nothing — but a destination that keeps that view makes the message's
lifetime the buffer's, silently. So a generated destination **copies** into
storage the message owns, on every target whose corelib offers a borrowing read
(Go's `AcceptBytes` cursor is the clearest case). Faster borrowing modes are
deliberately not offered and not configurable: the complexity of a second lifetime
regime is not worth what it buys. CORELIB_PLAN §6.7.1 removed the last exemption —
"`decode(buffer)` copies too", because a message whose lifetime depends on which
entry point produced it is the divergence §6.7 exists to end — and Zig, the one
target that still borrowed there, was brought in line with it (generator#412): its
`decode()` used to hand every payload back as a slice of the caller's buffer while
only `decoder()` copied, so a decoded message silently died with the bytes it came
from. Both paths now pass `borrow = false` to `sofab.PayloadAcc.take`, the flag
that told them apart is gone, and the property is a *test* rather than a claim in
a doc comment (§12).

**Verification**, in three legs, because no one of them is enough. (1)
`tests/matrix/maxsize_test.go` requires every target to emit the *same* number
and to match `ir.MaxWireSize` — the guard none of the seven copies ever had — but
it never builds or runs anything, so every target could agree on a wrong number.
(2) `check_maxsize_constant` reads the constant back out of the source each
backend generates for the fill schema. (3) `check_maxsize_fill` runs that
target's real encoder on a message with every bound exhausted and every varint at
its widest, and requires **exactly** `MAX_SIZE` bytes — and exactly the bytes
frozen in `maxsize_fill.hex`. Too small means a legal message does not fit its own
buffer; too large means every fixed-buffer target wastes that RAM silently. The
wrapper-array surplus byte above was found by leg (3) on its first run.

Legs (2) and (3) are both needed and in that order of subtlety: slack in an
over-sized buffer is never written, so an inflated `MAX_SIZE` encodes to the same
bytes and passes the encoder leg — only reading the constant sees it. And the
byte count alone cannot see a backend that mis-encodes at the *same* length
(swapped ids, a wrapper sequence framed wrong), which is why (3) compares bytes
and not just a count; the fill schema is the only place several of those shapes
meet an encoder at all. `tests/conformance/c/maxsize_fill.c` and the shared
`tests/conformance/lib/maxsize_fill.{yaml,json,hex,sh}` carry all of it, and
since generator#415 **all eleven** suites run both legs.
`check_maxsize_fill_decode` feeds the same frozen bytes back through each
suite's `decode` and `streamdecode` and compares the JSON with
`maxsize_fill.json` as data: the fixture's i64 min, u64 max (scalar, array
element, bitfield) sit above 2^53, so a decoder that routes a 64-bit integer
through a double fails there. The fill schema's own
coverage limits are recorded in the fixture's header: an enum is deliberately
over-charged and can never join it, and a wrapper array whose elements are
themselves ARRAYS is the last exactly-priced shape still missing. A union and an
array of unions joined once every backend wrote one option and the walk charged
the largest (269 → 310 bytes): each filled union holds its largest option at its
bound, so a target writing more than the held option, or a walk still charging
the sum, misses by a whole option.
The bitfield and the array-of-struct joined in generator#470, which moved the
count from 234 to 269 bytes and cost three backends a fix. Two were carriers:
TypeScript could not hold an all-flags-set mask in a `number` at all, and Dart's
`(x as num).toInt()` JSON arm silently CLAMPED one to 2^63-1 — a shortfall a `<=`
assertion would have accepted. The third was a literal: C++ emitted a flag mask
as an unsuffixed decimal, and the mask for position 63 fits no *signed* type, so
the header the generator wrote for its own fixture warned under `-Wall` and could
not be compiled by a user with `-Werror`. That one is the reminder that a fixture
reaches further than the check it was added for: it was the flag constant being
*emitted at all* that exposed it, not the byte count — no leg compiled the fill
project strictly, the two `-Werror` builds in `tests/conformance/cpp/run.sh`
using the *example* schema, which has no wide bitfield. Closing that is now a leg
of its own: every C++ profile compiles the generated `fill.hpp` under `-Wall
-Wextra -Werror -fsyntax-only`, so the next literal or attribute defect in the
one header that carries every wire shape fails the suite rather than a user's
build.

#### 9.6.1 Encode-side bounds: an over-bound value is refused

**The rule.** A schema bound binds the encoder exactly as it binds the decoder.
MESSAGE_SPEC §7.1 makes an over-count array, an over-`maxlen` string or blob and
an over-width integer, enum or bitfield INVALID on the wire. The encoder is the
other half: a value the caller put past its own declared bound is **refused at
encode**, before it is written. The encoder never clamps, truncates or masks it.
The bounds checked are:

- a `string` or `blob` past `maxlen`, counted in UTF-8 bytes;
- an array past `count`, at every declared level: nested rows, struct and union
  arrays, union options;
- the `maxlen` of each `array<string>` / `array<blob>` element;
- an integer, enum or bitfield past the width its declaration implies (§1:
  the declared width binds, not the constant set or the mask), wherever the
  storage type can hold such a value at all.

The refusal uses the corelib's existing bad-argument category: `InvalidArgument`
/ `ARGUMENT` / `invalidArgument` (CORELIB_PLAN §6.3). `encode()` then **reports
that code** — as a status return, an error value or an exception, whichever the
target's surface carries — and hands back no bytes. Reporting it is not
optional: "no bytes" is a legal outcome of its own, because an all-default
message encodes to nothing (MESSAGE_SPEC §2), so a surface that answers a
refusal with an empty result says two different things with one answer
(generator#736). A streaming encode into a flushing sink may already have drained the
fields before the refused one, as with any other write error, and the caller
discards the message. A scalar, a string, a blob and an array's count are
refused before any byte of the field. An integer array **element** whose width a
corelib checks inside its write loop (Python's `write_u8_array` … family) is
refused where the loop reaches it, after the array header and the elements
before it: the encoder's output is then a failed message, never a short one
handed back, and generated `encode()` raises and returns nothing.

**The refusal text names the level.** Where the category carries a message
written by the generated guard, the message starts with the position of the
value within the struct or union whose `serialize` emits it (a row of an array
nested in a struct that is itself an array element reads `inner[1]`, not
`sa[0].inner[1]`): the field name, then, for a value inside the rows of a nested array, the
index of every enclosing row (`srows: array over count 2` for the field itself,
`srows[1]: array over count 2` for its second row, `deep[1][0]: …` one level
further down). A row guard's text interpolates the loop indices the encode
already holds, and is formatted only on the failure path: a Python f-string in
the `raise`, a Dart non-`const` `SofabException` built in the `throw`, a Java
string concatenation (`"deep[" + _i0 + "]: …"`), a Kotlin string template
(`"deep[$_i0]: …"`), a C# interpolated string (`$"deep[{_i0}]: …"`) and a
TypeScript template literal (`` `deep[${_i0}]: …` ``), each in the `throw`
statement itself. The guard that does not fire builds no string and allocates
nothing, and a top-level guard keeps its constant text. A string or blob
element's maxlen refusal names the row that holds it the same way, followed by
the backend's own element marker (`deep[1][0] element: …` in Java, Kotlin and
C#, `deep[1][0][]: …` in TypeScript, `deep[1][0]: element over maxlen …` in
Dart). Backends whose refusal carries no generated text (Go `RejectArgument()`,
C++ `rejectArgument()`, Rust and Zig `Error::Argument` /
`error.InvalidArgument`, C's descriptor-driven refusal) emit none, so the
footprint profiles gain no `.rodata`.

Before generator#656 the only guard was accidental: a bounded target whose
buffer is exactly `MAX_SIZE` refused once the *whole message* overflowed it, and a
single over-bound value in a small message never gets that far. The same input
was, per backend, refused, written unchecked (and then rejected by the same
stack's own decoder), or silently clamped or masked.

**Where the check lives.** Only the generated code knows a schema bound. No
corelib holds one, defaults one or clamps to one (CORELIB_PLAN §6.2.1: a limit
is passed, not held). The check takes one of four forms, and each backend picks
by where the measured quantity exists:

1. **A generated per-field guard**, compared against the schema literal. It sits
   immediately before the write it protects and, where the field has a write
   branch (the omit-at-default test, interior-element sparsity), inside it, so a
   field at its default pays nothing. Its shape is
   `if (len(x) > N) <refuse>`, or the decode side's own width comparison
   (`widthCond` / `declaredWidthCond` / `widthTest`) for a narrow scalar held in
   a wider type, so the two directions cannot drift. It is one comparison per
   field with that field's literal, which is what differs per schema (CLAUDE.md
   "Generated code stays thin"), not a static helper.
2. **A bound passed to a corelib call as an argument**, only where the quantity is
   known only inside the corelib and computed there anyway:
   - the UTF-8 byte length of a string on the UTF-16 runtimes. Java, Kotlin, C#
     and TypeScript call `writeString(id, s, maxlen)`. The corelib compares in the
     measuring pass it already runs for the `fixlen_word`, first rejecting
     `chars > maxlen` without a scan, because UTF-8 is never shorter than
     UTF-16. That costs no second pass and no allocation.
   - Python's positional-only writers on both engines. A maxlen or count rides
     as an argument (`write_string_bounded`, `write_bytes_bounded`,
     `write_{bool,float32,float64}_array_bounded` from corelib-py#175, and the
     `cap` of `write_u8_array(id, values, cap)`; a negative `cap` is no count
     bound on every array writer). A declared integer width is a type and
     goes in the name: `write_u8` … `write_i32`, `write_u8_array` …
     `write_i64_array` (corelib-py#176). An extra argument costs every native
     call its unpacking; a constant compare costs nothing. The plain writers
     are unchanged. Generated code hands every value over as it is held, with
     no `int(...)` or `bytes(...)` in front (generator#718): each integer
     writer takes exactly what Python takes as an integer (`__index__`: `int`,
     `bool`, `IntEnum`, `IntFlag`) and refuses a `float` with
     `SofaArgumentError`, and `write_bytes` makes its own copy. A coercion
     there would truncate `3.7` to `3` or turn an `int` n into n zero bytes
     — the misuse this check exists to surface — and cost a call per field.
     A blob's value contract is a byte string: `bytes`, `bytearray` or a
     one-dimensional `memoryview` of format `'B'`, and the corelib's blob
     writers refuse anything else with `SofaArgumentError`. That one set does
     two jobs without a `bytes(...)` copy: its `len()` is the byte count, so
     `maxlen` is checked in the unit the wire carries (a buffer of wider items
     such as `array('H')` would be measured in items), and for every value in
     it `==` against a `bytes` compares byte content, which is what the
     generated omission tests (`self.b != <default>`, a blob element's
     `!= b""`) do — so the writer and the omission test agree on every value
     the writer takes. The omission test makes no type test (it would cost
     every field one on a maxspeed target), so the one value outside the set
     it can still match is a `memoryview` of another format: that compares
     ITEMS, and one whose items equal the default's bytes is omitted as the
     default (`memoryview(b"\x01\x00\x02\x00").cast("H")` at a default of
     `01 02`), even past `maxlen`; any other value outside the set reaches the
     writer and is refused. An enum's omission test compares with the
     default's integer value (`self.gear != 0`), which is also the field's
     dataclass default: an enum or bitfield field is an `int` (§10), never a
     member built per call (`Gear(0)` would run `EnumType.__call__` on every
     encode). A caller may still assign an `IntEnum` / `IntFlag` constant to
     the field; both engines take an `int` subclass on their fast path as the
     plain `int` it is, so it costs what an `int` does.
   - Dart's `writeUnsignedArrayInRange` / `writeSignedArrayInRange(id, values,
     count, lo, hi)` for a narrow integer, enum or bitfield array held in
     `Int64` elements. The element compare runs in the varint loop the writer
     already has.
3. **A corelib hook that only latches the error and takes no bound**: Go's
   `Encoder.RejectArgument()`, and C++'s `OStreamImpl::rejectArgument()` in both
   C++ corelibs. The generated guard decides, and the hook records the sticky
   error that `Encode`/`encode()`/`ok()` report.
4. **Descriptor-driven, in the corelib (C only).** C encodes through descriptors,
   so `sofab_object_encode` in corelib-c-cpp checks with data the generated
   descriptor already passes (`field->size` of the `char[maxlen + 1]` member),
   never a schema literal.

**Nothing is emitted where the storage type is the guarantee.** An integer stored
at exactly its declared width (`uint8_t`, `UByte`, `byte`, `i16`, …), an enum or
bitfield whose backing is the width its declaration implies, a primitive-array
element held at its declared width, and a fixed-capacity container all need no
check. Targets that hold a narrow value in a wider type do emit the width
comparison: TypeScript, Python and Dart `number`/`int`, Java's `long`-held
`u8`..`i32`/enum/bitfield, Kotlin's `Int`-held enum and `ULong`-held bitfield.

**The clamp contract** (decision of 2026-10-07). A fixed-capacity container that
clamps **on assignment**, before any encoder runs, keeps that behaviour as its
documented contract, and no guard is emitted for it:

- C++ `FixedString` / `FixedBytes` / `InlineVector` (`allow_dynamic: false`)
  carry the bound as their capacity. `InlineVector::push_back` drops past `N`;
  `emplace_back` keeps the last-slot reuse the decode binders depend on.
- Zig `sofab.FixedArray(T, N)`: `set()` / `init()` keep the first `N` elements.
- C's length and count companions: a blob's `__len` and an array or wrapper
  count past the capacity are clamped to it at encode, and decode reads the
  clamped value back.

The UTF-8 boundary rule: a string clamp **never cuts inside a UTF-8 character**.
C++ `FixedString` cuts at the last character boundary at or below `maxlen`
(`detail::utf8Prefix`, out of line only for the over-long case so a literal
still folds). Rust `heapless::String<N>` / `Vec<T, N>` refuse on assignment
instead of clamping, and a C `char[maxlen + 1]` string that fills its member
without a terminator is refused (`SOFAB_RET_E_ARGUMENT`). C reads that member
with a bounded loop instead of `strlen`, which also fixes a read past the
member. Scalars are never clamped by contract.

**The footprint opt-out.** On the footprint profiles a user who guarantees every
value fits may compile the encode checks out (a `SOFAB_DISABLE_*` knob is the
user's call, not a conformance gap):

- `corelib: c-cpp` (C and C++): `SOFAB_DISABLE_ENCODE_BOUNDS`, a CMake option
  applied `PUBLIC`. The C++ wrapper reads it as `sofab::ENCODE_BOUNDS`
  (`SOFAB_CPP_HAVE_ENCODE_BOUNDS`), and every generated check reads
  `if (sofab::ENCODE_BOUNDS && …)`, so the checks fold away. In C it removes the
  refusal but keeps the bounded read, so an unterminated value is emitted as the
  whole buffer, which can end inside a UTF-8 character.
- `corelib: rs-no-std` with `allow_dynamic: true`: the generated `Cargo.toml`
  declares the feature `disable_encode_bounds`, off by default, and each guard
  carries `#[cfg(not(feature = "disable_encode_bounds"))]`.

The maxspeed targets have no opt-out. With the checks compiled out, a value past
its bound is written as it is, and a decoder rejects the message.

**Per language.** Cost is measured with `tests/bench/run.sh --rows <rows>` on
`vehicle_telemetry`, before -> after. Decode Ir/op is unchanged on every row
(within the bench's 0.3 % hysteresis), and `.data`/`.bss` are unchanged on every
footprint row.

| Target | Where the check lives | Measured cost |
|---|---|---|
| **C** (`c-cpp`, footprint) | corelib `sofab_object_encode`: bounded string read and refusal, length/count clamp; generated code emits no guard | `.text` ARMv6-m 5594 -> 5606 B (+12), ARMv7-m 5588 -> 5592 (+4), RV32IMC 6134 -> 6158 (+24); `strlen` is no longer linked (92 B in newlib-nano); encode 25974 -> 26491 Ir/op (+2.0 %) |
| **C++** `corelib: cpp` (maxspeed) | generated `if (x.size() > N) { return _os.rejectArgument(); }` on `std::string`/`std::vector` only | `cpp-cpp` encode 11904 -> 11546 (-3.0 %); `-static` 10588 unchanged; `-unbounded` 8496 -> 8490 |
| **C++** `corelib: c-cpp` (footprint) | same guards behind `sofab::ENCODE_BOUNDS`; static storage clamps | static `.text` ARMv6-m 8694 / ARMv7-m 8296 unchanged; `-dyn` ARMv6-m 15632 -> 15834 B (+202, 18 guards), ARMv7-m 14370 -> 14602 (+232); opt-out restores both; `-dyn` encode +0.3 % |
| **Rust** `corelib: rs` (maxspeed) | generated `if x.len() > N { return Err(sofab::Error::Argument); }` on `String`/`Vec`, one per line; none under `heapless` | `rust-rs` encode 9731 -> 9573 (-1.6 %); `-static` 9630 unchanged; `-unbounded` 6850 -> 6856 (+0.09 %) |
| **Rust** `corelib: rs-no-std` (footprint) | same guards behind `disable_encode_bounds`, only with `allow_dynamic: true` | `heapless` row `.text` 10465 unchanged; `-dyn` `.text` thumbv6m 12135 -> 12455 B (+320, 18 guards), opt-out 12135; one joined condition per struct measured 12463 and was rejected |
| **Go** | generated `if len(x) > N { e.RejectArgument(); return }`; corelib-go#151 exports the hook | encode 18495 -> 18605 (+0.59 %); `-unbounded` unchanged |
| **Java** | generated guards (blob, count, width); `writeString(id, s, maxlen)` (corelib-java#127) | encode 17022 -> 17363 (+2.0 %), about 5-6 Ir per guard that runs |
| **Kotlin** | generated guards (blob, count, enum/bitfield width); `writeString(id, s, maxlen)` (corelib-kotlin-mp#59) | encode 17256 -> 17538 (+1.63 %): bounded strings +57..69 Ir, 22 guards about 10 Ir each |
| **C#** | generated guards (blob, count); `WriteString(id, s, maxlen)` (corelib-cs#118); no width guard (`byte`/`short`/`enum : sbyte`) | encode 29201 -> 29413 (+0.73 %) |
| **TypeScript** (all int64 modes) | generated guards (blob, count, width); `writeString(id, s, maxlen)` (corelib-ts#203) | encode `bigint` +0.95 %, `long` +0.93 %, `number` +0.90 % (V8 baseline tier) |
| **Python** (both engines) | width-typed writers (`write_u8`, `write_i16_array(id, values, cap)`, corelib-py#176) and `*_bounded` writers for maxlen/count (corelib-py#175); a generated count guard for wrapper arrays only | native encode 127486 -> 129129 (+1.3 %), pure 1076634 -> 1087834 (+1.0 %); the width as a writer argument measured +3.7 % native, generated `if`/`raise` guards +8.7 %, both rejected |
| **Dart** | generated guards (string/blob, count, width); `write{Unsigned,Signed}ArrayInRange` (corelib-dart#105) | encode 24592 -> 24713 (+0.49 %); an optional range argument on the existing writers measured +2.8 % and was rejected |
| **Zig** | generated `if (x.len > N) return error.InvalidArgument;` on slices; `FixedArray` clamps | encode 9135 -> 9330 (+2.1 %; about 70 Ir of compares, the rest is LLVM no longer inlining four corelib calls); `-unbounded` +0.15 % |

Two maxspeed rows got cheaper (`rust-rs` -1.6 %, `cpp-cpp` -3.0 %). The guards
only add compares there, so the drop is code layout and inlining in the grown
`serialize`, not the check itself. C++'s `rejectArgument` is
`[[gnu::cold, gnu::noinline]]` on purpose: inlined at every site it pushed
`serialize()` past GCC's inlining budget (`cpp-cpp` encode +4.4 %) and cost 300 B
instead of 202 B on ARMv6-m.

**Verification.** `tests/conformance/lib/check_encode_bounds.py` (§12) runs every
cell for every variant that generates different code. Each variant's `KNOWN_GAP`
is empty. `CLAMP_CONTRACT` lists the cells a container clamps by contract
(`cpp-static`, `c-cpp-static`: strings and arrays; `zig`: the native array
counts; `c`: the blob length and the counts) and asserts the clamped value,
including a cut at a UTF-8 character boundary. A cell the harness cannot hand to
the encoder (a JSON layer or a fixed-width type refuses or wraps the value first)
is `STORAGE_BLOCKED` with its reason, and each backend's unit tests assert the
emitted guard shape. An integer **array element** past its declared width, on
either side (`300` and `-1` in a `u8[]`, `±32768` in an `i16[]`, with and without
a count, after valid elements) has cells too (generator#721), and so has an
**enum or bitfield array element** past its declared width (`200` and `-129` in
an `i8`-wide enum array, `256` and `-1` in a `u8`-wide bitfield array; the width
binds, not the constant set or the mask). They are asserted where the array's storage is wider than its element
(Python's `list[int]`, Dart's `Int64` storage, both refused by the corelib's
ranged array writers) and storage-blocked wherever the element type is the
declared width (`byte[]`, `Int8Array`, `Uint8Array`, `Vec<u8>`, `[]uint8`,
`std::uint8_t`, an enum class over `std::int8_t`, ...). An over-width element past
the count is the clamping containers' cell: they cut it away with the count.

---

## 10. Per-language backend reference

| Lang | Corelib(s) | Decode model | Notes |
|---|---|---|---|
| **C** | `corelib-c-cpp` | descriptor-table callback | `object.h` struct + static descriptor; `<msg>__init` is `memset(msg, 0, sizeof(*msg))` and nothing else when no descriptor in the message's tree carries a default image, the walk being pure zero-writing then (generator#737: ~0.57 µs -> ~0.03 µs on a 608-byte message, 29 fields, and 14 B less `.text` on cortex-m0 -- its per-field clear has a RUNTIME size, so `-Os` emits a `rep stosb` per field while one `memset` is vectorised over the whole struct); a default anywhere in the tree -- a leaf default, a nested descriptor's image, or a union whose `default_id` is not option 0 -- keeps `sofab_object_init`, which is also the public way to select a union option at its default. The memset stays either way: the walk reaches neither a sized buffer's companion length nor the padding, and the padding is what makes a fresh object byte-deterministic (`tests/conformance/c/init_equivalence_check.c` pins both halves against the corelib); a `boolean` is `FIELDTYPE_BOOLEAN` / `_ARRAY_BOOLEAN` (§4.4 normalizing read); a `union` is a tag `which` (`sofab_object_descr_id_t`, offset 0) + a C `union u` of the options, described by `SOFAB_OBJECT_DESCR_UNION` — the corelib's object walk does init, the forced write and the §7.4.1 switch — with `<PREFIX><UNION PATH>___<OPTION>__ID` macros and a **prefix** default image (§11 *Tagged unions*) — the shape every object's image now has, generator#741: defaulted members are declared first so the image is the object's prefix and the descriptor carries `sizeof(*image)` as its extent (824 B -> 68 B of `.rodata` on `vehicle_telemetry`, -13.2 % on the `c` row's ARMv6-m `.text`, Ir/op unchanged), with `SOFAB_OBJECT_DESCR_WITH_DEFAULTS` kept for an image the extent byte cannot describe; `symbol_prefix`; auto capability + API-version guards (incl. `SOFAB_OBJECT_DESCR_UNION` for a union-bearing message; the descriptor-profile width is the corelib's own per-field check); analytic `MAX_SIZE`; project mode also emits `Makefile` + `CMakeLists.txt`, `run.sh`, and a devcontainer. |
| **C++** | `corelib-cpp` (default) / `corelib-c-cpp` (`corelib: c-cpp`) | child-visitor / flat-visitor wrapper | header-only `OStreamMessage`+`IStreamMessage`; both one-shot encode surfaces are `[[nodiscard]] sofab::Error` with the destination as an out-parameter — `encode(std::vector<std::uint8_t> &)` and `encodeTo(dst, cap, used)` — so a refusal is distinguishable from the all-default message, whose encoding is legitimately empty (generator#736, §9.6.1); decode on the `cpp` leg goes through the `sofab::read`/`readString`/`readBlob`/`readArray` **helper layer**, which sizes the destination the codec then fills (§6.6, §9.3 family 4); a boolean array's element is `std::uint8_t` and an enum array binds through `sofabgen::RawArray` on **both** legs, because neither a deferred nor a resumable decode may land in a temporary; a boolean array binds through `sofabgen::RawArray<…, bool>` too, so the corelib reads it under §4.4; a `union` is its own `sofab::Message` class — `std::variant` storage on `cpp`, a `Which` tag + C++ `union` on `c-cpp` — with `which()`/`has_`/getter/`set_`/`mutable_`/`reset()` (§11 *Tagged unions*); `try_decode` resets the caller's destination and decodes into it through `sofab::IStreamInto` on **both** legs (generator#744, corelib-c-cpp#197 + corelib-cpp#154) — one shape, one contract: on a rejected input the destination holds the fields decoded before the error, never an older message's. Each leg had its own reason not to, and neither was about the destination: `c-cpp` decoded into a second instance and copied it over (a whole extra message on the stack of every decode, on the profile with the least), `cpp` drove an `IStreamInline` whose callback cannot capture the stream it is installed on, so the generated code patched a pointer in afterwards. Where every member is inline (`c-cpp`, static storage — `checkBounded` refuses an unbounded field there, so nothing owns heap storage) `reset()` is the constructor again, ending the object's lifetime and beginning a new one in the same storage, which is why the defaults are in the image once instead of beside a per-field copy of themselves; everywhere else it clears each container in place. Measured, ARMv6-m `-Os`: `cpp-c-cpp` `.text` 8716 -> 8428 B with decode Ir flat, `cpp-c-cpp-dyn` 15856 -> 12764 B (-19.5 %) with decode -12.2 %, `cpp-cpp` decode -0.9 %, and one message less on the stack of every decode; `c-cpp` decode pre-sizes varlen fields + links the C sources. **Reuse reaches the container, not its elements** (generator#745): clearing keeps a container's OWN buffer — and a plain `string`/`blob` member's — but destroys the ELEMENTS, so a `std::vector<std::string>` hands every element's heap buffer back and the next decode takes it again. Measured on `vehicle_telemetry` against `corelib-cpp` main: 11 free + 11 alloc per decode into a reused destination, ~100 Ir per element pair (callgrind, collection toggled on the decode, 100 reps: 26719 Ir/op with the real allocator against 25617 with a bump allocator whose free is a no-op — 1102 Ir/op, 3.9 % of the committed `cpp-cpp` decode row; the same payload with its three heap-owning fields empty costs 0 allocations and the delta is noise). A generator-side fix is not available: the array collectors clear the same container from the corelib side (`StringSeq::prepare` and its siblings), so a `reset()` that kept the elements would be undone by the next present sequence — feeding that message into the steady state with no `reset()` in front of it costs the same 11 + 11. Keeping them needs a container that holds a logical size beside a pool of cleared elements — a corelib type and a corelib collector change (§8), plus a public member-type change for every C++ consumer; that corelib change is the open gap, and 3.9 % of one decode row does not settle it. The emitted `reset()` doc therefore states which half is kept, and states the element half only where the schema has an element that owns storage — which the STORAGE MODE decides, not the corelib: `allow_dynamic: false` makes every bounded element a `FixedString`/`FixedBytes`/`InlineVector` with no heap to hand back on EITHER corelib, while `corelib: c-cpp, allow_dynamic: true` holds `std::vector<std::string>` like the default and loses the same storage. Which fields can lose it is a question of SHAPE: an array element and a union member are destroyed (a union's `reset()` selects `default_id`, and selecting destroys what another option held), so storage anywhere in their tree can go back, while a struct MEMBER is reset through its own `reset()` and keeps its strings and blobs exactly as a top-level field does — only what it loses travels up. `tests/conformance/cpp/reuse_check.cpp` pins it on both dynamic profiles: the same container addresses and capacities across decodes, no allocation at all for a message of scalar containers, at most one block per heap-owning element. |
| **Rust** | `corelib-rs` (default) / `corelib-rs-no-std` (`corelib: rs-no-std`) | flat-visitor location-stack | std (throughput, no features) vs no_std (feature-gated, footprint); feature-clean codegen. Field storage is a SEPARATE axis from the environment: `allow_dynamic` selects `String`/`Vec` or fixed-capacity `heapless` on **either** corelib, so a std crate can hold its bounded fields inline while keeping serde and the ordinary std prelude. The std decode scope stack is a fixed `[_Loc; D+1]` (D = the schema's deepest frame) on either storage, so an `allow_dynamic: false` decode touches no heap; `no_std` keeps its `heapless::Vec` sized from the frame count. The `heapless` option picks the heapless major (0.8 / 0.9) of that storage; it moves the generated `Cargo.toml` only. String/blob chunk reassembly is the corelib's — `sofab::PayloadAcc`, and `PayloadAcc<MAX_SIZE>` on no_std where the storage is the caller's and an over-long split payload is `Error::BufferFull` (generator#345). Wrapper-array placement, growth and index bounds are the corelib's too — `sofab::seq` over a `SeqVec` trait spanning `Vec` and `heapless::Vec`, with the bound passed as `Bound::Schema`/`Bound::Cap` (§9.5.6, generator#587). **Decode into a reused destination, `corelib: rs` only** (generator#755): `try_decode(data, &mut out) -> Result<(), DecodeError>` -- C++'s shape, inside the §6.1.1 name set -- writes into the storage `out` holds, and `decode(data) -> Self` stays the convenience. Two halves, split by the §8 rule. PER SCHEMA, so emitted: a public `reset()` on every struct and message (each field back to its default IN PLACE -- a container cleared and refilled from its default, a struct `reset()`, a union `_reset()`, which resets `default_id` in place when it is held and assigns it otherwise; `_reset` sits in the `_` channel no schema name reaches, so it takes no option's getter name), a module `_rearm` (the message's reset minus the wrapper arrays on a FIXED path -- reached through plain fields, the message's own or a struct member's -- whose slots are the storage the decode writes into), the leaf stores as `clear()` + `push_str`/`extend_from_slice` into the member, and one live count per fixed-path wrapper array in the visitor's `lv: [usize; K]`, zeroed at each occurrence of the wrapper (§7.4 replace) and carried between feeds by the `Decoder`. The SAME FOR EVERY SCHEMA, so corelib-rs's (corelib-rs#117/#118): the element placement over existing slots -- `sofab::seq::reuse_leaf` / `reuse_elem` / `reuse_row`, with `reserve_*`'s bound, verdicts and gap fill, an existing slot reset in place through the element type's `clear` / `reset` / `_reset` -- and the cut to the live count, `SeqVec::truncate`, which every decode surface runs after the feed whatever the verdict (an omitted array, a cut-off input and a refusal never reach the array's end). The reuse is one level deep, as the corelib's protocol is: an array inside an array element or a union option is reset with its owner and keeps `reserve_*`. Contract, as C++'s: the destination reads as a fresh decode of the input; on `Err` it holds the fields decoded before the refusal and none of the older message's; it keeps the largest buffers it has held, and elements past an array's new length are dropped. Measured (`tests/bench/run.sh --rows`, both trees against corelib-rs `bff4f04` / corelib-rs-no-std `e23c7b9`, decode Ir/op; the `rs` rows now decode into a destination holding one decode of the same wire, the steady state the signature is for): `rust-rs` 22647 -> 16650 (-26.5 %), `rust-rs-unbounded` 21165 -> 12708 (-40.0 %), `rust-rs-static` 16080 -> 15846 (-1.5 %; heapless storage, nothing to keep), encode unchanged; a steady-state decode of either bench schema allocates nothing (29 resp. 38 allocations into a fresh destination, `reuse_alloc.rs`). The first decode into a FRESH destination -- `decode()`, the `Decoder`, the first call -- costs more than before: 22647 -> 24375 (+7.6 %) on `vehicle_telemetry`, the growth path `push_str` takes into an empty `String` instead of `to_owned`'s exact allocation, plus the live counts. Assigning a new container where the held capacity is short halves that (+3.9 %) but costs the steady state +1.2 %, and the steady state is what the change is for, so it is not done. **corelib-rs-no-std does not take it** (corelib-rs-no-std#133): the reuse collectors, live counts and resets cost flash on every Cortex-M/RISC-V target measured -- +348 B with heapless, +372-380 B with alloc, for a decoder with four wrapper arrays -- and heapless storage holds no heap to keep, so its output is byte-identical to before, `try_decode(data) -> Result<Self, DecodeError>` included (the `rust-rs-no-std*` rows: Ir and `.text` unchanged). A `union` is a native `enum`, one tuple variant per option, with `<OPT>_ID` constants, `which()`, `<opt>()` → `Option<&T>` and the select-if-not-held `<opt>_mut()`; `Default` is the `default_id` variant, so `sofab::seq`'s `T: Default` gap fill is right per type, and serde's externally tagged form is the JSON form (§11 *Tagged unions*). |
| **Go** | `corelib-go` | push child-visitor | struct implements `sofab.Visitor`; exported `Serialize(*sofab.Encoder)` + `EncodeTo(io.Writer)` + `EncodeInto(dst []byte) (int, error)` — generated code owns every encode buffer (§5.1): `EncodeInto` writes into storage the CALLER owns and allocates nothing at all (`NewEncoderBuffer(dst, 0)`, a short `dst` answered with `sofab.ErrBufferFull` rather than a truncated prefix), `Encode` allocates one exactly-sized `<Msg>__MaxSize` buffer and delegates to it for a bounded schema and drains a fixed 512-byte scratch into a caller `[]byte` (`NewEncoderSink`) for an unbounded one, and `EncodeTo` drains that same scratch into the writer, so a message never exists as one contiguous `[]byte`; every one of those encoders is constructed with `sofab.WithMaxDepth(<Msg>__MaxDepth)` — the deepest sequence nesting the marshal can open, walked from the IR exactly as the Encoder counts open frames (struct/union field +1, wrapper array +1, struct/union element +1 more, native array/row 0) and passed through a package-level `[]sofab.Option` so the call allocates nothing, and handed out by `<Msg>__EncodeOptions()` so a caller driving its own `Encoder` builds the one this message expects instead of restating `WithMaxDepth` and drifting (generator#747) — which lets the corelib size its lazy-sequence id stack (§6.0.1) to the schema, inline in the Encoder, instead of a 1 KB `MaxDepth` allocation per one-shot encode; ONE decode surface (§5.3.1) since corelib-go#130 retired the pull `Decoder` — `<Msg>__Decode` via `sofab.AcceptBytes` for bytes in hand, `<Msg>__DecodeFrom(io.Reader)` via `sofab.NewDecoder(m).FeedFrom(r, scratch)` for a byte stream, the PUSH handle `<Msg>__NewDecoder()` → `<Msg>__Decoder.Feed(chunk) (sofab.Outcome, error)` / `.Message()` for a transport that hands chunks over (generator#747), and `<Msg>__TryDecode(data, out) error` for a destination the caller owns (generator#756) are all one resumable `Feed`, so the four cannot drift (memory bounded by the 4 KiB scratch plus the largest single field, §5.6); the push handle carries no parse state and no rule of its own — it is the corelib `Decoder` plus the destination it fills, which is what keeps the third entry point from becoming a second implementation; the codec builds NO aggregate (§6.6.3), so a string/blob arrives in pieces (`String(id, total, offset, chunk)`) and is assembled by a `sofab.PayloadAcc` the object carries — one per object, since a fixlen payload is contiguous and two fields are never in flight at once — while a native array arrives as `ArrayBegin` / one `Array*(id, index, v)` per element / `ArrayEnd`, with the destination opened at the header (a repeated id REPLACES, §7.4) and each element width-checked as it lands (§5.2: an over-width element behind a truncation stays INVALID); every generated destination COPIES, so a decoded message owns its bytes and outlives the input buffer; **a destination decoded into again reuses its storage** (generator#756): every struct and message has a public `Reset()` -- one statement per field, the schema default, a nested struct's `Reset()`, a union's `Clear()` -- and `<Msg>__TryDecode` is `out.Reset()` + the same `AcceptBytes`; an array or blob field hands the storage it held to an unexported `_spare<Field>` member in that statement and takes its default (nil where it declares none, a non-empty default appended into the same storage), and the decode arms write into the spare through corelib-go's `sofab.ReuseSlice` (native `ArrayBegin`, and every wrapper array's `BeginSequence` with count 0) and `sofab.ReuseBytes` (a blob), whose collectors then refill the stale element and row slots index for index (corelib-go#152) -- the reuse-or-allocate and copy-into steps are the corelib's, the generated code only names which member; the spare is what keeps absent (`nil`) and arrived-empty (`[]`) apart on a reused destination exactly as on a fresh one, which a reslice of the field itself cannot -- and for that the wrapper arm is never nil, so an empty wrapper frame now reads `[]` on a fresh decode too, as a native array always did, in a union option (`ReuseSlice` over the slot itself) as in a struct, and a row of an array of wrapper arrays the same way (corelib-go `NestedSeq` opens it with `ReuseSlice(row, 0)`, corelib-go#154 -- before it, the row was the stale slot truncated: `[]` reused against `null` fresh); a union keeps `Clear()` (a new zero value) and its options keep no storage; measured on the steady state the `go` rows now record (`tests/bench/run.sh --rows go,go-unbounded`, corelib-go 6797cf1, against generator 02f1823f on the same corelib -- the committed 45116/39526 before it were corelib-go 5706066): decode Ir/op `go` 45557 → 39724 (−12.8 %), `go-unbounded` 40120 → 29532 (−26.4 %), encode unchanged; the `go` row is bimodal on the new op, reading 39724 or 41066 (−9.9 %) on an unchanged tree, two runs each in four -- 1342 Ir apart, the size of one allocator span refill, which is what #494 pinned for encode (benchAlignSpan) and nothing here pins for the strings the decode still allocates; the fresh `<Msg>__Decode` path, measured with that op in the harness, reads `go` 45626 (+0.15 %) and `go-unbounded` 40171 (+0.13 %), under the 0.3 % at which results.txt calls a value moved; what still allocates on the steady state is every string (immutable in Go), the fields of a struct array element and of a union option, and the corelib collector object per wrapper array -- one heap object per gathered sequence, which only a corelib change could pool; a struct type whose members declare, at any depth, a default other than Go's zero value — and a union type whose `default_id` option does — carries an unexported `setDefaults()`, called by `<Msg>__New` per such field and handed to `sofab.NewMessageSeqInit` for an array of it, so a fresh message, an absent nested member and an omitted interior element all read as the schema's defaults (generator#609, corelib-go#147); the object embeds `sofab.StringCheck`, so `WithStrictUTF8` reaches the destination's UTF-8 check (§6.4) rather than only the build tag; `BeginSequence` descends into nested objects / array collectors; the receiver-side `max_dyn_*` caps are applied per field, at that field's own count/length header (§9.5): as the *else* of the schema bound in the generated `FixlenBegin`/`ArrayBegin` for a scalar and a native array, and — for a wrapper array's element index, element length and matrix-row count, none of which reach the visitor — inside the collector, which takes them as a `sofab.Caps` constructor argument beside the schema's `sofab.Bounds`; a `union` is a struct holding an unexported tag (the held id XOR the `default_id` option's id, so the zero value holds `default_id`) plus one unexported typed slot per option, held by value, with package-level `<Type>_<Opt>__ID` constants, `Which()` / `Has<Opt>()` / `<Opt>()` / `Set<Opt>(v)` / `Mut<Opt>()` / `Clear()` and generated `MarshalJSON`/`UnmarshalJSON` (§11 *Tagged unions*); canonical-JSON tags. |
| **Python** | `corelib-py` | flat visitor, `(location, id)` dispatch | dataclasses + `encode()` / `serialize(Encoder)` (public since generator#239); ONE decode surface (§5.3.1) since corelib-py retired the pull decoder — generated `decode(data)` is literally one `Decoder(...).feed(data)`, the same resumable path `decoder(reassembly=…)` → `feed` drives, so the one-shot and chunked paths cannot drift and no `deserialize` is emitted at all; generated code owns every encode buffer (§5.1): `encode()` allocates one exactly-sized `MAX_SIZE` `bytearray` (`Encoder.over_buffer(buf, 0)`) for a bounded schema and drains a fixed 512-byte scratch into a caller list (`Encoder.over_buffer(scratch, 0, out.append)`) for an unbounded one, so `Encoder()`/`getvalue()` — the corelib installing and growing its own storage — is gone from generated code; the schema `count`/`maxlen` is *declared* to the corelib in `on_schema_bound` and the receiver-side `max_dyn_*` caps are *stated* to it as `Decoder(...)`'s three required arguments, which it compares at the count/length header; the reassembly buffer is a **fourth** required argument of the same kind (corelib-py#139) — the size decides which well-formed messages a receiver can stream, so §6.2.1 leaves the codec none to invent, and the backend derives it: `MAX_FIELD_SPAN` is the largest single CONSTRUCT the schema can carry (one string/blob payload, or one native array's element run, with each cap standing in for a missing schema bound), which is *not* C++'s summed field span — a sequence is read field by field and a wrapper array element by element, and here the number is an allocation rather than a refusal ceiling, so over-estimating costs memory; `decoder()` adds room for one fed chunk on top and takes a `reassembly=` of its own for a caller streaming larger pieces, while the one-shot `decode()` needs only the construct in flight; a field the receiver SKIPS enters the buffer at no size at all; `on_field` declines a mistyped header (§7.3) and any id the scope does not declare, which is what keeps the cap off a bounded, unknown or mistyped field, and the one bound the codec cannot see — a wrapper element's INDEX — is handed, with the schema `count` and the cap, to corelib-py's `reserve_leaf`/`reserve_elem`/`reserve_row`, which bound it and grow the list, so generated code emits no index test and no gap-fill loop (§9.5.1, #587); every decoded field COPIES, so a decoded message outlives the input buffer; a Python float is a double, but generated code overrides no raw-bits hook — `write_float32`/`on_float32` carry the ordinary widened channel and corelib-py preserves a signaling NaN bit-for-bit on it by hand (§4.6/§6.5), which the shared `tests/conformance/lib/check_fp32_nan.py` pins across re-encode over the harness's `recode` verb — wire → object → wire, emitted here since #468, the same verb ts and dart run — and `tests/conformance/python/fp32_nan_check.py` pins on both engines, on the materialized value (§6.5's second oracle) and on the streaming surface, through the public `decode()` and through `feed` at several chunk splits (#414); a `boolean` binds through corelib-py's own `boolean`/`boolean_array` read kinds and an array of them encodes through `write_bool_array` (corelib-py#158, #590), so CORELIB_PLAN §4.4's mapping is the corelib's on every bound route and generated code neither normalizes nor canonicalizes a boolean itself — the unbound array keeps its `[bool(_v) for _v in value]`, the Visitor being handed raw values by design — and `tests/conformance/python/bool_tolerant_check.py` drives the shared `boolean_tolerant` vectors through all three routes, on both engines and both decode surfaces; a `union` is a `@dataclass` of two fields, `_which` and ONE `_value` slot, with `<OPT>_ID: ClassVar[int]` constants and the `which` / `has_<opt>()` / the option property (its default when another option is held; assigning selects) / `mutable_<opt>()` for struct, union and array options (select-if-not-held) / `clear()` members; a union whose subtree the table can carry — every option, struct/union options and nested unions included — is a one-of destination table (`Binding(closed=True, which_at=N)`, corelib-py#165) read back through the which slot first, a re-selected option restarting from the `default=`/`default_id=` its rows state (corelib-py#167), while a union with a wrapper-array or unbounded-array option, or a struct-option member with a non-empty string/blob/array default, stays on the visitor, which switches in the option's typed hook or its `on_sequence_begin` arm (§11 *Tagged unions*); `to_jsonable()` prints only the held option; an `enum` or `bitfield` field — scalar, array element (`list[int]`), struct member, union option — is annotated and held as a plain `int`, its default the integer literal, so a fresh and a decoded message hold the same type and an in-width value no constant names (§1) is an ordinary value; the generated `IntEnum` (enum) / `IntFlag` (bitfield, whose value is a combination) only holds the named constants (`m.f == E.A` holds because a member is an `int`), and the field's doc comment names it (``Constants: :class:`E`.``), the same shape as Java's holder class, Kotlin's `object`, Dart's `abstract final class` and Rust's `pub mod` of constants beside a raw integer field (generator#762; `tests/conformance/python/enum_int_check.py` pins it on both engines). |
| **TypeScript** | `corelib-ts` | flat visitor + static scope map | classes + `serialize(os)` plus `encode()` — generated code owns every encode buffer (§5.1): `encode()` allocates one exactly-sized `MAX_SIZE` `Uint8Array` (`new OStream(buf)`) for a bounded schema and drains a fixed 512-byte scratch into a caller list for an unbounded one, where the sink is handed the INSTALLED buffer plus the region's coordinates (`(_b, _s, _e) => _out.push(_b.slice(_s, _e))`, §5.1.6 — a `subarray` would be an allocation per flush) and the corelib's own `growingOStream()`, which owns and doubles a slab of its own, is emitted nowhere; ONE decode surface (§5.3.1): `decode(bytes)` runs the corelib's `decode` against a per-type flat `Visitor`, and `decoder()` → `feed`/`finish` drives the very same visitor over the resumable `IStream`, so the chunked and one-shot paths cannot drift; dispatch keys on `(location, id)` with the parent restored from a static `switch` rather than a stack (the scopes of a type form a tree, and a declined subtree fires no `sequenceEnd`); the schema-free half is the corelib's — `PayloadAcc`, the four wrapper-array collectors (`StringSeq`/`BlobSeq` for a leaf element, `ElementSeq`/`FramedSeq` for a framed one, the latter taking a generated factory for a gap value that must be fresh per slot), `decodeUtf8`, `elementsEqual`/`longElementsEqual`, `fp32ArrayBitsEqual`/`fp64ArrayBitsEqual`, `fp32RawBytes` and `VisitorCache` are called, not re-emitted (#345 on corelib-ts#151, #587, #775), so a generated module declares no top-level `function` at all and the `_ObjSeq`/`_MatSeq`/`_RowSeq` collectors the withdrawn child-visitor shape needed are gone; 64-bit → `bigint` by default, `int64: long`/`number` backs u64/i64 arrays with corelib `Long[]` accessors — and the scalars too, as `Long` under `long` or `number` under `number` — built from the hooks' `lo`/`hi` wire halves (`Long.fromBits`), so the hot path materialises no `bigint` and needs no opt-in channel (corelib-ts#161 withdrew `Visitor.longs`, whose per-schema trade #344 had to guess); a narrow destination reads the hook value as a `number` with no conversion call, the declared-width guard on the next line being what makes that assertion true; a **bitfield** takes the same narrowest-carrier rule the table's common mapping states, with the two carriers this language has — a flag at position 31 or above makes the field a `bigint` (masks emitted as a literal-typed `const` object — `as const`, not `Object.freeze` — since a TS `enum` member can only be a number, and JSON-carried as a decimal string), everything below it stays a `number` enum; the boundary sits one position BELOW the carrier's storage limit because JavaScript narrows both operands of `|`/`&` to 32-bit SIGNED, so a mask with bit 31 set comes back negative and the encoder refuses it — and it is NOT an `int64` mode: a mask has no lossy-number reading (#470); alloc-free `writeString`; native arrays are typed arrays filled in place through `arrayBulk` (an `fp32` array through the bit-exact `f32` destination, corelib-ts#188 or later), and each reusable target STATES its destination in its initialiser (`BulkMode`, corelib-ts#214, #775 — one shape per destination, so the tag never changes: `decode` -0.48 % / `tryDecode` -0.89 % on the optimizing tier, -4.25 % / -4.36 % on the baseline one, which is the ~93 and ~3200 Ir per array the corelib measures for the shortcut times this schema's ten hand-offs), and every EMPTY one is the module's shared zero-length `_E_<Type>` instance, so two fresh messages' empty array members are the same object (§9.3); a `number` is a 64-bit double, so an fp32 NaN keeps the hook's 32-bit wire word in a `Uint8Array \| null` companion, captured only for a NaN, to preserve a signaling NaN bit-for-bit (§4.6, #235); `recode` harness mode (wire → object → wire) exercises it, driven by the shared `tests/conformance/lib/check_fp32_nan.py` (#468); the receiver-side `max_dyn_*` caps are applied by the generated visitor, per field, at each field's own count/length header (§9.5, #388), and a wrapper array's element index and a leaf element's length — the headers a collector receives instead of the visitor — take theirs as that collector's own `receiverCap`/`receiverElemMax` arguments (#405, #587: the index cap rides on all four collectors, the length cap on the two leaf ones), so the corelib is handed no `DecodeLimits` at all; every decoded value is COPIED out of the fed chunk (§6.7), so a message owns its bytes and outlives the input; a `union` is its own class holding a private `__which` plus one private typed slot `_<option>` per option (V8 keeps one representation per property, so no shared slot), with `static readonly <OPT>_ID` constants and `which` / `has<Opt>()` / the option getter (its default when another option is held) and setter (selects) / `mutable<Opt>()` for struct, union and wrapper-array options (select-if-not-held) / `clear()`; every decode store in a union scope goes through the option's setter or `mutable<Opt>()`, behind the §7.3 gate its kind already has (§11 *Tagged unions*); `toJSON()` prints only the held option; every message and struct class carries a public `reset()` — each field back to its declared default, a nested struct reset in place, a union through its own `clear()` (no second spelling on the union), every other field assigned its default value as `new M()` builds it (a fresh object, or the module's shared `_E_<Type>` for an empty native array) with nothing kept — and `<Msg>__Decoder`'s constructor runs `out?.reset()` on a destination it is handed before the first byte is applied (#754): an absent field fires no callback, so without it every field the new message omits kept the older message's value; decoding into a handed-in destination therefore equals a fresh decode, and a refused input leaves the fields decoded before the error — the field in flight at the refusal possibly partly filled, since an array or string array is bound at its header — never an older message's (`tests/conformance/lib/check_reused_destination.py`). A message also carries `static tryDecode(bytes, out): DecodeStatus` (§6.1.1's fallible twin, #760): the corelib's one-shot `tryDecode` returns `Complete`/`Incomplete` and a refusal stays a throw (`INVALID_MSG`, `LIMIT_EXCEEDED`), exactly IStream.feed's channels. Its visitor moves the storage of every field `reset()` would replace (typed arrays, blobs, wrapper arrays of strings, blobs, structs, unions and typed rows) into registers in `_reuse()` and resets the other fields, writes into the kept storage when the arriving value fits (a typed array of the wire count, its unreached tail zeroed by the decoder; a blob of the payload's length via `PayloadAcc.takeReusing`; a wrapper array whose collector is re-armed with `reuse()`, elements reset in place by `_<T>__Reset`), and `_end()` gives every field whose register no arm took its default and cuts every re-armed array to this decode's length, however the decode ended. Only fields `reset()` keeps in place are kept: the message's and a struct's reached through struct fields; union options and element internals are rebuilt. The Decoder's `out` resets without reuse, because a streaming caller may abandon it with no point at which to cut. Measured on `vehicle_telemetry` (int64 bigint, Callgrind subtract method of §15, corelib-ts with `tryDecode`, `takeReusing` and `reuse<W>`), Ir/op: on the V8 optimizing tier `decode` 105,947 → 106,384 (+0.4 %) and `tryDecode` into a held destination 98,150 (−7.4 % against `decode`); on the baseline tier the `ts-*` bench rows run (`--max-opt=1`) `decode` 793,696 → 798,323 (+0.6 %, the registers and their tests in every arm a plain decode passes through) and `tryDecode` 798,285, so `results.txt` shows the cost and not the gain — `tests/bench/run.sh --rows ts-bigint,ts-long,ts-number` reads decode +0.67 % / +0.58 % / +0.62 %, encode unchanged. The visitor is taken from a destination-keyed `VisitorCache` (corelib-ts#216, #775) instead of built per call, so a receive loop pays for the visitor, its `PayloadAcc` and its array targets once per destination and not once per message — nine allocations per decode on this schema, and on a schema whose every array is written in place nothing at all is left: `tryDecode` 105,158 → 102,748 Ir/op on the optimizing tier (−2.29 %), 758,656 → 756,041 on the baseline one, with `decode` and `encode` flat to ±0.00 %. A kept visitor is also what makes `_reuse()` reset the scope cursor — the one DEFECT in it otherwise, a decode cut short inside a nested sequence leaving the next one dispatching into that subtree — and `_end()` drop every register it holds storage through plus `PayloadAcc.release()`, which is liveness rather than value; `decode(bytes)` and `<Msg>__Decoder` keep a visitor of their own. |
| **C#** | `corelib-cs` | flat-visitor location-stack (`IVisitor`) | classes + `Serialize`/`EncodeTo`; nested `Msg.Decoder` (constructed with `new`, not a `Decoder()` factory — C# puts nested types and members in one declaration space) → `Feed`/`Finish` for chunked decode; `TryDecode(data, out msg)` returns the §7 `DecodeStatus` (#105), and its by-value overload `TryDecode(data, msg)` is the same decode into a destination the caller owns and reuses (generator#757): it calls `msg.Reset()` and then feeds a visitor over `msg`, so a field the bytes leave out reads as its default and a refusal leaves the fields decoded before the error and none of an older message's. `Reset()` is emitted on every struct and message class and is the field initializers again, except where a decode writes INTO the member: a nested struct is reset and a union `Clear()`ed in place, a `List` is cleared (capacity kept) and refilled from the hoisted default where the schema declares one; a scalar, string, blob or primitive array -- which a decode replaces whole -- is assigned its initializer. Its body is the schema's field list and defaults, nothing shared (§8), and `Reset` is on `csMembers`, so a field `Reset` is `Reset_` and a struct type `Reset` is `Reset_` (CS0542). The overload is additive: C# tells a by-value parameter from an `out` one, so `TryDecode(data, out var m)` binds the old overload, and `Decode` is unchanged. Storage reuse beyond that (pooling elements and arrays) is not done: it would need pooled-reuse helpers, which are corelib-cs's to own (§8), and a larger class for every fresh `Decode`. Measured on `tests/bench/run.sh --rows csharp` (corelib-cs afb6211), whose decode op is `Decode`: decode 70166 -> 70166 Ir/op. `check_reused_destination.py` (§12, the driver shared with every reuse surface) decodes each of its own forged images and of example.yaml's fixtures into a destination already holding every other one, the empty payload and two malformed tails included. `Encode()` keeps a per-thread scratch buffer AND a per-thread `OStream` that it `Reset`s for each message (corelib-cs#110), so the encoder's fixed state (§6.6: the open-sequence run, sized once at construction) is laid down once per thread rather than zeroed per message, and a message abandoned by an exception leaves nothing behind for the next; the re-entrancy caveat is the scratch buffer's (no `Encode()` from inside a `Serialize()` override on the same thread). The visitor decodes a string/blob that arrives in one chunk inline (the receiver-cap call first, where a configured cap is live) and creates its `PayloadAcc` only for a payload split across feeds; string/blob element placement, struct/union element growth, matrix row reservation and every wrapper index bound are the corelib's `Seq` (§9.5.5); a wrapper-array `List<T>` whose `count` is at most 64 is constructed with that capacity (`new(N)`, still empty — `count` is a capacity, not a length). Integers map to their EXACT declared width, unsigned included (`u8` is a `byte`, `u8[]` a `byte[]`), and so do the two named kinds: a SCALAR `enum`/`bitfield` is the generated `enum X : sbyte`/`: byte` at the width its declaration implies (MESSAGE_SPEC §1), and an ARRAY of either is the bare primitive of that same width — `sbyte[]` for an `array<enum>` over `{0,1,2,10}`, `byte[]` for an `array<bitfield>` over positions 0..3 — rather than the named type, because `OStream.WriteArraySigned`/`WriteArrayUnsigned` take the primitive and a `Gear[]` could only reach them through a converting temporary. Only the `boolean` array stays a `List<bool>`. `IVisitor` offers no bulk element hand-off, so every array element arrives in the 64-bit accumulator and the generated arm carries the §1 width guard ahead of its narrowing cast; a `union` is its own class holding a private `int _which` plus one private typed slot per option (primitives unboxed), with `<Opt>Id` constants and the `Which` / `Has<Opt>` / `<Opt>` (property: the getter answers the default while another option is held, the setter selects) / `Mutable<Opt>()` / `Clear()` members (§11 *Tagged unions*); System.Text.Json harness (a `byte[]` field, blob or bitfield array alike, goes through the harness's number-array converter rather than STJ's default base64; a union goes through a per-union `JsonConverter` that prints only its held option). |
| **Java** | `corelib-java` (Maven) | flat-visitor location-stack | one public class per file (`<Message>.java`, one `<Type>.java` per struct/union/enum/bitfield) — schema types are public like every other target's, and a type reached from two messages is emitted once (#305); an enum/bitfield field stays a `long` (an in-width value naming no constant still decodes and re-encodes as received, which a Java `enum` could not hold) and its type is a `public final class` constant holder beside it — one `public static final long` per enum value, one per bitfield flag as its mask `1L << pos` — named through the type channel like any other class (escaped by `javaTypeNames`, a keyword constant mangled with `_`) and linked from the field's javadoc by `@see` (MESSAGE_SPEC §1, #758); nothing generated uses it; no support file beside them: `Seq`, `PayloadAcc`, `Utf8.decode`, `Sofab.invalid`, `Bound` and `OStream.overScratch` are corelib API (corelib-java#97 / #345 / #105); classes + `serialize`/`encodeTo`; **every refusable entry point declares a checked exception and wraps nothing** (#748): `serialize`/`encodeTo`/`encode()` `throws IOException`, `decode()`/`tryDecode`/`Decoder.feed` `throws SofabException` (a subclass of `IOException`, so `catch (SofabException e)` reads `e.error()` off either clause) — `encode()`/`decode()` used to catch and rethrow a bare `RuntimeException`, which made a refusal indistinguishable from a bug in the same call and put the `SofabError` behind a `getCause()`; the clause does not vary with the schema, only the javadoc does; the decode guards still cross the `Visitor` interface wrapped in an `UncheckedIOException` and corelib-java's `IStream.feed` is the boundary that unwraps them (corelib-java#129), so the checked-`decode()` contract has a corelib FLOOR — against 0.13.0 or older the wrapper escapes past the declared clause; because the generated package no longer names `Exception` or `RuntimeException`, both left the Java reserved-type list (§8 *Naming*: the list is exactly what the package uses) and a message of either name is now that class unescaped — `TestJavaNamesInScope` matches the backend's TOKENS, not its text, so a name surviving only in a comment is still reported stale; nested `Msg.Decoder` via `decoder()` → `feed`/`finish` for chunked decode (`finish` throws `IllegalStateException`, not `SofabException`: `SofabError` has no INCOMPLETE, and an incomplete message is not a malformed one); ints → `long` (u64 **and bitfield** via `toUnsignedString` / `parseUnsignedLong` in the JSON harness — both are unsigned 64-bit values in a signed carrier, so the sign of the carrier must not reach the interchange format, #475); `tryDecode(data, out)` returns the §7 `DecodeStatus` (#105); a `union` is its own class holding a private `int which` plus one private typed slot per option (primitives unboxed), with `<OPT>_ID` constants and `which()` / `has<Opt>()` / `get<Opt>()` / `set<Opt>(v)` / `mutable<Opt>()` / `reset()` (§11 *Tagged unions*); Gson harness (a union prints only its held option). |
| **Kotlin** | `corelib-kotlin-mp` (Gradle/Maven Central) | flat-visitor location-stack | Kotlin Multiplatform: the emitted message sources are plain `commonMain` (stdlib + `sofab`, no JVM API), so one source set compiles for the JVM, Node/browser and native, and only the `emit: project` scaffolding is JVM-specific. One file per declaration (`<Message>.kt` + the internal `<Message>Visitor`, one `<Type>.kt` per struct/union) and no support file of its own -- element placement, array growth, payload reassembly and UTF-8 materialisation are the corelib's `Seq`/`PayloadAcc`/`Utf8` (#345); classes + `serialize`/`encodeTo`/`encode()`; nested `Msg.Decoder` via `decoder()` -> `feed`/`finish`. Integers map to their EXACT declared width, unsigned included (`u8` is a `UByte`, `u8[]` a `UByteArray`) -- the C# position, not Java's widen-to-`long`, since Java's reason for widening does not apply. What is Kotlin-specific is that this costs nothing at the corelib boundary: the unsigned arrays are inline classes over their signed peers, so `asIntArray()` is a reinterpretation and the field's own backing array reaches `writeArrayUnsigned`, while the `arrayBulk` offer hands that same view over as the destination, whose element width IS the declared width (§7.1 checked in the pass that decodes). A SCALAR `enum` -> `Int` and `bitfield` -> `ULong`, the widths that cannot lose a legal value; an ARRAY of either is backed by the width the DECLARATION implies (MESSAGE_SPEC §1), so an `array<enum>` over `{0,1,2,3,4}` is a `ByteArray` and an `array<bitfield>` over positions 0..4 a `UByteArray` -- the one place the unsigned array types make a derived width expressible rather than merely storable, since the element then IS the value and nothing has to be masked back out of raw bits. Both kinds carry the declared members as documented named constants in an `object` beside the field -- so per-constant metadata is rendered where a C enum has no symbol for it (Java's are `static final long`s in a holder class). `boolean[]` is a `BooleanArray` (no native array boxes). Keyword field names are BACKTICK-escaped, never mangled; a name colliding with a generated member is mangled instead. `tryDecode(data, out)` returns the §7 `DecodeStatus` and `decode(bytes)` is STRICT about both non-COMPLETE outcomes (`IllegalStateException` on a terminal INCOMPLETE, deliberately not `SofabException`). Guards throw the corelib's `SofabException` unwrapped -- Kotlin has no checked exceptions. The receiver caps are split by field kind (§9.5.4): a payload length and every wrapper array index travel as arguments into `PayloadAcc.string`/`.blob` and `Seq.placeElem`/`reserveElem`/`checkIndex`/`reserveRow*`, beside the schema bound they are exclusive with, so the check lands at the length/index header inside a call the visitor already makes; a native array's count keeps its generated guard in `arrayBegin`, there being no such call to carry it. A `union` is its own class holding a `which` tag (`private set`) plus one private slot per option at the option's exact Kotlin type, with `<OPT>_ID` companion constants, the option as a property (the getter answers the option's default when another is held; assigning selects), `has<Opt>()`, `mutable<Opt>()` for struct/union/list options and `reset()` (§11 *Tagged unions*). Hand-written JSON harness (exact u64 from the literal text; a union prints only its held option). |
| **Zig** | `corelib-zig` | flat-visitor location-stack (comptime duck-typed) | structs with schema defaults in the declaration + `serialize`; `decoder(out, alloc)` → `feed`/`finish` (the destination is the CALLER's: Zig moves structs by value, so a decoder owning its message would dangle its own visitor pointer; `decoder` resets it with `sofab.setDefaults(out)` first, i.e. `out.* = .{}`, since an absent field fires nothing -- the field initializers carry the schema defaults, so that IS the reset and no per-schema `reset()` is emitted, generator#784); a decoded message OWNS its bytes on BOTH paths (strings, blobs and array storage all from the caller's allocator, so the input may be reused the moment the call returns): `feed` has to copy, because a payload stitched across a chunk boundary completes inside the corelib's reused carry buffer and is delivered as a slice into the decoder itself, indistinguishable in the callback from one into the caller's chunk (generator#295); `decode()` copies for the same reason §6.7.1 gives — it borrowed until generator#412, which is what `tests/conformance/zig/ownership_check.zig` now pins; `sofab.FixedArray(T, N)` (inline slots plus a logical length) for counted native arrays; a `union` is a native `union(enum)`, one field per option, with `<opt>_id` constants, `init` (the `default_id` option at its own default, so a union field is declared `= .init` and `sofab.arrays.reserveElem` is handed `.init` as the gap fill of an array of unions), `which()` and the select-if-not-held `<opt>Mut()`, through which every decode path into an option goes (§11 *Tagged unions*); hand-rolled JSON harness (exact u64; a union prints only its held option). |
| **Dart** | `corelib-dart` | push child-visitor (`MessageVisitor`), one call per field | classes with per-field defaults + `serialize`/`encodeTo`/`encode()` — generated code owns every encode buffer (§5.1): `encode()` allocates one exactly-sized `maxSize` `Uint8List` (`Encoder.overBuffer(buf)`, returning the `written` view over it) for a bounded schema and drains a fixed 512-byte scratch into a caller `BytesBuilder(copy: true)` (`Encoder(sink, buffer: scratch)`) for an unbounded one; either encoder is built with `depth:` the message's `static const int maxDepth` — the deepest sequence nesting `serialize` can open, walked from the IR exactly as the Encoder counts open sequences (struct/union field +1, wrapper array +1, struct/union element +1 more, native array/row 0; a message that opens none passes 1, the corelib's floor) — so the corelib sizes its held-back sequence run (§6.6) to the schema at construction instead of a 1 KiB `maxDepth` run zeroed on every one-shot encode; the corelib's `Encoder.encodeToBytes` — the one place that package allocates output storage — is emitted nowhere; `decoder(out)` → `feed`/`finish` for chunked decode (`finish` returns `null` rather than throwing — this backend's decode path is deliberately exception-free). **Decode writes in place** (corelib-dart#96, generator#570): every string, blob and native array field is one of the corelib's `Inline…` destinations — `final sofab.InlineString`/`InlineBytes`/`InlineInt64Array` (every integer kind, bool/enum/bitfield included)/`InlineFloat32Array`/`InlineFloat64Array`, storage of a fixed capacity plus the `length` in use — and wrapper arrays and matrices hold `Inline…` elements. The visitor answers each aggregate's ONE header call (`onString(id, length)`, `onBlob`, `on{Unsigned,Signed,Fp32,Fp64}Array(id, count)`) with the field's destination after judging the bound there (`invalidate()` for a schema `maxlen`/`count`, §7.1; `limitExceeded()` for a `max_dyn_*` cap on a schema-unbounded field, §9.5); the codec sets `length` and writes the payload into `storage`, and nothing is called when the field is whole — so nothing is copied, no view is built and nothing is allocated per message. A destination whose schema bound fits in 1 KiB (`eagerDestBytes`) is allocated at that bound when the object is built; a larger or unbounded one starts empty and gets storage of exactly the announced count at the header, after the check — allocated once, never grown (§9.5), and never the schema maximum on every fresh `decode()` (an `array<i32, count: 100000>` would be 800 KB). Measured on `tests/bench` (all bounds small): eager decode 40 092 Ir/op vs 40 873 with everything sized at the header. §7.3 is structural twice over: the call is chosen by the WIRE kind and an arm exists only in the call of the declared one, and every corelib default answers `null` (skip) — including `onSequenceStart` — so a scope overrides only what it binds and a skipped field gets no destination at all. The declared element width rides on the destination (`range: const sofab.ElemRange(lo, hi)`) and on `sofab.IntMatrixSeq`'s `lo`/`hi`, applied by the codec per element on both surfaces (§5.2, #267, #516); UTF-8 is validated by the codec for a bound string and by `writeStringUtf8` on encode, so generated Dart carries no UTF-8 code. Encode writes each destination's `storage` and `length` uncopied (`writeStringUtf8`, `writeBlob`, `write*Array(id, storage, length)`); a bool array's destination is built with `range: sofab.ElemRange.boolean` (a bool matrix's `sofab.IntMatrixSeq` takes `boolean: true` and hands its rows the same), so the codec holds every non-zero element as 1 as it decodes, on both surfaces (CORELIB_PLAN §4.4, #616) — the decoded value is canonical before anything reads it, which the generated code cannot arrange itself because nothing is called once a native array is whole; on encode it is still compared with its default as booleans and normalized to 0/1 in place (`_bools01`), since a caller may store any non-zero `int`; a declared string/blob/array default is a `static final` typed list on the class (`_<field>Default`), so filling it at construction and in `reset()` is a typed memmove and the omission test (`_prefixEq`/`_boolsEq`; an fp32/fp64 array's default is instead a corelib `sofab.Float32ArrayDefault`/`Float64ArrayDefault` whose `matches(storage, length)` compares bit patterns, so `-0.0` and a NaN payload count as values) reads only the `length` in use. `reset()` sets lengths back and clears wrapper lists, keeping every byte of storage, so `tryDecode` into a reused object allocates nothing; `int` is 64-bit so a u64 >= 2^63 is emitted as its signed/hex bit pattern; a `double` is 64-bit so an fp32 NaN routes through the corelib raw-bits API (`onFp32Bits`/`writeFp32Bits` with a companion `int?` slot for a scalar; an fp32 array's `Float32List` storage holds the raw bits) to preserve a signaling NaN bit-for-bit (§4.6, #226), exercised through the `recode` harness mode by the shared `tests/conformance/lib/check_fp32_nan.py` (#468); `tryDecode` -> `DecodeStatus` (`decode` is the best-effort convenience); a decoded message owns its bytes on BOTH paths because every payload lands in the object's own storage (`tests/conformance/dart/ownership_check.dart`); the collectors are the corelib's (`sofab.StringSeq`/`BlobSeq`/`MessageSeq`/`NestedSeq`/`IntMatrixSeq`/`Float32MatrixSeq`/`Float64MatrixSeq`, §8, #345) and take a wrapper array's element index, element length and matrix-row count caps as their `rcap`/`relemMax`/`rowCap` **required** arguments; a `union` is its own class holding a private `int _which` plus one private typed slot per option (a reference slot — destination, list, struct/union — created on first selection, kept, and reset in place when re-selected), with `<opt>Id` constants and `which` / `has<Opt>` / the option getter (its default when another option is held) and setter (scalar, struct, union, wrapper list: selects) / `mutable<Opt>()` (select-if-not-held; the only way a string, blob or native-array option is written, so its destination always carries the declared element width) / `reset()` (§11 *Tagged unions*); JSON harness carries u64 as a string and reads a 64-bit scalar (u64 and i64) from a string or an exact number; a union prints only its held option. |
| **docs** | — (non-code) | — | single self-contained HTML reference page (`message.html`): message field tables + cross-linked named types; `format: html` (only format); a `union` section reads as "one of": it names the default option from `NamedType.DefaultID` (marked implicit when no site writes `default_id`), badges that option's row `default`, and states the forced-write and last-option-wins rules once, while a union field's Default column names its site's option (§11 *Tagged unions*); no conformance harness — nothing executes. |

**Common type mapping:** enum → smallest *signed* backing; bitfield → smallest
*unsigned* backing — a **storage** choice, granted as a MAY by MESSAGE_SPEC §1
and never the validity bound (both kinds are bounded by the WIDTH their
declaration implies, which the narrowest backing happens to coincide with; see
"Decode verdict" above, and note the targets that carry an enum or a bitfield at
full width are making the same MAY the other way and must then state the bound
as an explicit check); a counted
numeric array → the target's length-carrying
container, sized from the schema *capacity* (a growable container, or inline
slots plus a logical length — §11, "`count` is a capacity"); string/blob array &
struct/union → sequence framing.

**Metadata rendering (see §8 for the contract).** Every backend emits the
definition metadata as doc comments on the generated symbols — message `summary`
on the type; field `description`/`unit` on the member; enum-constant and
bitfield-flag `description` (plus the flag `default` as a `(default: true|false)`
note) on each generated constant. The `deprecated` flag additionally emits the
language's native deprecation marker: `[[deprecated]]` (C++),
`__attribute__((deprecated))` (C), `@Deprecated`+`@deprecated` (Java),
`[Obsolete]` (C#), `#[deprecated]` (Rust), `@deprecated` TSDoc (TS), the godoc
`Deprecated:` paragraph (Go), a Sphinx `.. deprecated::` directive (Python), a
`/// Deprecated.` note (Zig), and `@Deprecated("…")` (Kotlin). Because the
generated encode/decode still touches a deprecated field, C/C++/C#/Rust/Java/Kotlin locally suppress the resulting self-use
warning so generated code stays warning-clean. **C's enum fields lower to a raw
integer** and emit no named constants, so they carry only the field-level
metadata above. **Java's enum and bitfield fields lower to a raw `long` and
still carry the constants** (generator#758): MESSAGE_SPEC §1 names Java among
the targets whose native `enum` cannot hold an undeclared value, and requires
the declared integer with named constants beside it — so each enum/bitfield
type gets a `public final class <Type>` (private constructor) of documented
`public static final long` constants, a bitfield's as its flag MASK
(`1L << pos`), and the field's javadoc carries `@see <Type>`. **C's bitfield fields lower to
a raw integer too and still carry the constants** (generator#606): the field
stays whatever width the declared bit positions imply, while each position gets
a documented `#define <PREFIX>_<FLAG>` beside it, shifted in the field's own
width (at least `uint32_t`, so `~FLAG` never clears a uint64_t field's high
half); since C has one macro namespace across every included header, the
backend rejects a flag macro equal to any other generated macro schema-wide
(another message's include guard or `_MAX_SIZE`, or another flag). **Kotlin lowers enum and
bitfield fields to a raw integer too and still carries the constants**: the
field stays an `Int`/`ULong`, while the declared members are emitted as
documented `const val`s in an `object` beside it. A closed
`enum class` cannot hold a bitfield's flag COMBINATIONS at all, and it could not
hold an `enum` either: §1 admits every value inside the width the declaration
implies, named or not, so a raw integer is the only member type that can express
what the field carries. The declared-width guard is what bounds it, not the
Kotlin type (see "Decode verdict", generator#516). The `docs`
target renders the same metadata as HTML page content
(dedicated Unit column, `deprecated` badge). Both corelib variants of C++
(`cpp`/`c-cpp`) and Rust (`rs`/`rs-no-std`) render metadata identically.

---

## 11. Cross-cutting design decisions

- **`count` is a capacity, so the wire carries the length** (MESSAGE_SPEC §3,
  documentation#29 `af536c4`; supersedes the trailing-default-run rule of
  documentation#18 / generator#136 / Crucible F-0010). A field declared
  `count: N` may carry **`0 .. N` elements**. `N` is the maximum, it **never
  appears on the wire**, and it exists so a heap-less target can pre-size a
  buffer and so an over-long array is `INVALID`. The wire count `M` **is** the
  array's length.
  - **Encode.** Every element the value holds is written, trailing element
    defaults included — `[1,2,0,0]` in a `count: 4` u32 field is four elements,
    not two, because `[1,2,0,0]` and `[1,2]` are different values. There is no
    trailing-run elision. The ordinary §2 whole-field ≠-default test still
    applies: an array equal to the field's declared `default` (the empty
    collection when none is declared, compared element-wise, **never padded to
    `N`**) is omitted entirely.
  - **Decode.** The decoder materializes exactly the `M` elements it received.
    There is **no fill to `N`**. `M > N` is `INVALID` (§7), `M = 0` is the empty
    array.
  - **Every array member carries a length.** A storage that cannot express
    `M < N` — a bare fixed-size type (`T[N]`, `std::array<T,N>`, `[N]T`), whose
    only length is `N` — would always encode `N` and settle a received `M < N`
    at the element default, so the *same* schema would produce two different
    wire images depending on the target's storage. No backend lowers an array
    that way: the growable containers carry their length themselves, and the
    heap-free ones pair the inline slots with a logical length
    (`sofab::InlineVector<T,N>`, `heapless::Vec<T,N>`, `sofab.FixedArray(T,N)`).
    Where the storage is raw slots the length is a **companion member** — the C
    backend's `SOFAB_OBJECT_FIELD_ARRAY_SIZED`, and `SOFAB_OBJECT_DESCR_SEQ_SIZED`
    for a wrapper holder, following the sized-blob convention that already paired
    a buffer with its length. The companion must be at least as wide as the
    element's alignment or it is padded away from the slot; corelib-c-cpp asserts
    the adjacency at compile time. A new backend inherits the obligation: pick a
    container that says `0 .. N`, or carry the length beside it.
  - **The bit-pattern rule survives its cause.** The trim it protected is gone,
    but "equals the element default" is still decided on **bits**, not `==`,
    wherever the predicate is used (element sparsity below): `-0.0 == 0.0` holds
    in every target language, so a numeric compare would drop a `-0.0` element
    and rebuild it as `+0.0`. The shared vectors treat the two as distinct
    (`array_fp32_specials`).
- **Sparse-canonical encoding** — encoding is **always** sparse (no config
  toggle, MESSAGE_SPEC §2): a field equal to its effective default (schema
  `default:`, else type-zero) is skipped on encode and reconstructed on decode.
  The `!= default` test is applied **per field, and a `sequence`-typed field is
  no exception** (a `struct`/`union`, and the wrapper form of
  composite/dynamic-element arrays): an all-default sequence field is **omitted**,
  not emitted as an empty wrapper — see *Lazy sequence framing* below for how the
  backends express that in one forward pass. **Within a wrapper array the same rule
  reaches the elements** (id = index, MESSAGE_SPEC §2): a `string`/`blob`
  **element** is a leaf, so it is **omitted when it equals its element default
  (empty)** — leaving an id gap the decoder fills from the default, so trailing
  default elements collapse (`["a",""]` encodes as `["a"]`, `["",""]` as the
  empty wrapper). A `struct`/`union`/nested-array element is itself a sequence and
  **stays framed even when all-default** — element presence is what carries a
  dynamic array's length (*highest present id + 1*, MESSAGE_SPEC §5.1), so dropping
  one would change the decoded length, not merely the bytes. (The compact native
  scalar arrays are exempt — they carry no
  per-element header, so their elements are always serialized in full.) The
  corelibs are dumb codecs, so the
  rule lives in the **generated code**: every imperative backend emits per-field
  guards and, for wrapper-array string/blob elements, a per-element `!= empty`
  guard on encode plus an id-indexed decode collector that gap-fills with the
  element default; a native scalar array materializes its schema default and is
  whole-omitted when equal (else when empty); Rust gains a manual `impl Default`.
  Only the **C** backend defers omission to the `object.h` descriptor (same
  per-field rule; see corelib-c-cpp): when any leaf field has a non-zero
  default it emits a `static const` default image and points the descriptor at
  it via `SOFAB_OBJECT_DESCR_WITH_DEFAULTS` (the corelib seeds `_init` from the
  image and omits fields equal to it); an all-zero-default object keeps the
  plain `SOFAB_OBJECT_DESCR` (compares against zero, zero `.rodata` cost). The
  image is a `.rodata` struct, so the RAM cost is one pointer per descriptor.
  The image is the **prefix** of the object that carries defaults, not a copy of
  all of it (generator#741 + corelib-c-cpp#196): the corelib addresses it
  through each field's own offset, so a smaller image is only sound if the
  members it describes are contiguous from offset 0 — which is why the defaulted
  members are declared first. Its type repeats those members verbatim, and one
  `typedef char …[(offsetof(image, m) == offsetof(object, m)) ? 1 : -1]` per
  member makes the compiler check the claim rather than the reader. The
  descriptor records `sizeof(*image)` as the image's **extent**, and a field at
  or past it is seeded with and compared against zero, which is what "no
  declared default" means. Measured on the `c` bench row (29-field
  `vehicle_telemetry` with 16 B of real defaults, both halves against corelib
  main): the image fell from 824 B to 68 B and the row's `.text` from 5734 B to
  4978 B on ARMv6-m (-13.2 %), 5720 -> 4964 on ARMv7-m+fp.dp (-13.2 %) and
  6306 -> 5550 on RV32IMC (-12.0 %) — **-756 B on each**, exactly the image
  delta and nothing else, all of it `.rodata` the schema never asked for; Ir/op
  is unchanged (encode -0.6 %, decode +0.1 %, run-to-run noise). A schema with no
  default pays nothing either way. The same technique the union image has always
  used (§11 *Tagged unions*).
  The extent is one byte, so the two images are two macros and the backend picks
  per object: `SOFAB_OBJECT_DESCR_WITH_PREFIX_DEFAULTS` when the defaulted
  members fit 255 bytes, and `SOFAB_OBJECT_DESCR_WITH_DEFAULTS` — the
  whole-object image, extent 0, "all of it" — when they do not, which a defaulted
  `string<maxlen: 300>` or `array<u32, count: 64>` reaches. The backend sizes the
  prefix itself (`prefixExtent`: the C layout rule over the defaulted members,
  with alignments that are the real ones or wider, so the result is never
  smaller than the true `sizeof`), because the choice of macro is made before the
  compiler knows a `sizeof`. Giving up the `.rodata` win is the only cost of the
  fallback — a legal schema never stops compiling, which is what a prefix over
  the extent would do (corelib-c-cpp 9fecc98). The other ceiling the count word
  brings is 255 fields per object; `nested_count` was already a `uint8_t`, and a
  256-field object fails to compile naming the limit, the way every other
  descriptor ceiling does (corelib-c-cpp README, *Descriptor limits*).
  STRING fields are compared by null-terminated content, not raw buffer bytes.
  BLOB fields are **sized blobs**, whose omission is length-driven (omitted iff
  `used_len == 0`) rather than compared against the image — so a non-empty blob
  default is materialised on decode but transmitted, not omitted, at its default
  value (issue #128; `docs/generator/c.md`).
- **Lazy sequence framing** — the §2 rule above asks whether a sequence is emitted
  from *what its children turn out to be*, while its header must precede them. The
  backends never buffer a sub-message to find out; the corelib holds the header
  back instead (CORELIB_PLAN §6, "Sequence framing"):
  `begin_lazy(id)` pushes the id onto a pending run, the **first field write**
  emits the whole run (outermost header first), `end()` **drops** a frame that got
  no content, and `end_keep()` forces it out. Held-back ids are encoder state, not
  buffer content, so a flush cannot split a run and the bytes stay independent of
  the output-buffer size — the chunked-encode guarantee is untouched.
  The closer is chosen **statically**, from the position in the schema:
  | position | closer |
  |---|---|
  | `struct`/`union` field, array field (the wrapper) | `end` |
  | wrapper-array **element** (`struct`/`union`/nested row) | `end_keep` |
  | union **option** other than `default_id` (`struct`/`union`/wrapper array) | `end_keep` |
  The two failure directions are asymmetric, which makes `end_keep` the safe
  default: the wrong `end_keep` costs one non-canonical empty frame a decoder
  normalizes away, the wrong `end` silently changes an array's length. In C++ the
  distinction rides on the corelib's two message writes — `write(id, msg)` is the
  element form (keeps the frame), `writeLazy(id, msg)` the field form.
  **C is the exception**: its message layer is the `object.h` descriptor, which
  tests each field against its default *before* opening anything, so it keeps the
  plain eager `sequence_begin`/`sequence_end` pair and needs no hold-back at all.
  The guard that decides this in `sofab_object_encode` discriminates on the
  **role** (`info->fixed_seq` — a wrapper holder's "fields" are element slots),
  not on the field type: dropping the type check alone would elide interior array
  elements and break §5.1.
- **Wrapper-array elements: placement and positional sparsity** — inside a
  wrapper sequence the child id **is** the array index (MESSAGE_SPEC §5.1), and
  the array carries no length field, so the decoded length is *highest present
  id + 1*. From that single fact both rules follow: **nothing that carries the
  length may be elided, and everything else may be.**
  | rule | encode | decode |
  |---|---|---|
  | **placement** | element written at its index | element decoded **into** `dest[id]` after gap-filling with element defaults — never appended |
  | **interior sparsity** | an element before the last one that equals its element default is **omitted**, leaving an id gap — a `string`/`blob` is not written *and* a `struct`/`union`/nested-array element is **not framed** | the absent `dest[id]` is restored from the element default |
  | **the last element** | **always** written — a leaf as its value, a sequence element as an **empty frame** | its presence is what fixes the length |
  One rule governs both element kinds; the old carve-out ("a sequence element is
  never omitted") is gone, and so is any dependence on whether the field declares
  a `count`. `["a", ""]`, `["a"]` and `[]` are three distinct values with three
  distinct encodings; `[x, default, default]` is element 0 plus an empty/default
  element at id 2, with element 1 the gap.
  Placement is also what gives §7.4 struct-merge on a **reopened** element id for
  free: the second frame decodes into the element the first produced. Appending
  instead shortens the array by any interior gap *and* turns a reopened id into a
  second element (generator#247) — and once interior gaps became reachable, the
  same defect in the **row** collectors of a matrix/nested array started shifting
  every later row down by one, which is why those place by id too.
  The closer choice is therefore **positional in the value** (last vs. interior),
  not static from the schema position, and each backend generates the writer and
  its all-default predicate from **one** expression: a predicate that narrows
  where the writer does not, or the reverse, omits a field that is on the wire or
  keeps one that is not.
- **Widest-first member layout** — value-type backends declare struct members by
  alignment widest-first (8→4→2→1, stable within a width; composite/heap = 8) to
  cut native padding, via the shared `AlignRank`/`SortedForLayout`. Applied to C,
  C++, Go (where declaration order drives layout); skipped for Rust (compiler
  reorders) and managed C#/Java. **Declaration-only** — encode/descriptor stay in
  schema/id order, so the wire bytes are byte-identical. **C** sorts on one more
  key first: a member the schema gives a non-zero default leads, so that the
  default image can be the struct's prefix (see *Sparse omission* below). The two
  keys do not fight — same-width members end up adjacent either way, and on
  `vehicle_telemetry` grouping the defaults even shrank the object (`sizeof`
  824 -> 808 B).
- **Configurable SPDX license** — a single generic `license` option sets the
  `SPDX-License-Identifier` in every generated file's header, for all targets.
  Default is **no license** (no SPDX line); `MIT`/`Apache-2.0`/… emit one;
  `none` is the explicit omit.
- **Natural-width integer writes** — encode writes each integer at its natural
  width (not a forced 64-bit cast); byte-identical varint output, and lets a
  width-reduced corelib build compile.
- **Capability guards & analytic max-size** — backends derive required corelib
  capabilities and (for fixed-storage targets) a compile-time upper-bound buffer
  size from the IR.
- **Canonical-JSON harness** — `emit: project` includes a JSON encode/decode CLI
  used by the conformance tests; field-type ↔ JSON conventions are fixed per
  backend (a few known cross-language JSON discrepancies remain — see §13/open
  items).
- **Tagged unions** (MESSAGE_SPEC §4.2, §7.4.1; generator#608; the binding design
  is `docs/plans/tagged-union-608.md`). A union holds **exactly one** option. A
  fresh union holds `default_id` (`D`) at that option's own default; selecting
  another option discards the held one and the new option starts from its own
  default.
  - **One type per (union, `default_id`).** The default is carried by the union
    **type** (`NamedType.DefaultID`, §6), never by the site, so a `$defs` union
    referenced with different `default_id`s is split by analysis into one type
    per default (`NamedType.Variant`; spelled `Shape__DefaultPt` and the like,
    §8 "Naming"). That is what makes every type-level default
    correct without a site parameter: a constructor, Rust `T: Default`, a Go zero
    value plus `setDefaults`, a C default image, a GC corelib's element factory,
    and an array-of-union gap fill.
  - **Encode.** One `switch` over the held option, one arm per option:
    | held option | written inside the union frame |
    |---|---|
    | `D` | like an ordinary field of its kind: omitted iff equal to its default; a `struct`/`union`/wrapper-array `D` closes with `end` |
    | other, scalar (`u*`/`i*`/`fp*`/`boolean`/`enum`/`bitfield`) | the value, **no ≠-default guard** |
    | other, `string` / `blob` | the value, no guard — empty is a zero-length payload |
    | other, compact array | count + elements, no guard — empty is count 0 (an fp array keeps its `fixlen_word`) |
    | other, wrapper array / `struct` / `union` | `begin_lazy(id)` … **`end_keep`** (normal per-field omission inside) |
    `isDefault(union)` ≡ held is `D` **and** `D` equals its own default — the
    existing predicate of `D`'s kind, recursively for a union `D`. The union
    field keeps its framing (`begin_lazy … end`), a union element the §5.1 element
    rules, so a union frame is never empty on a conformant encoder's output. The
    forced write is why a `string`/`blob`/`array` option may declare no non-empty
    default (§5).
  - **Decode.** §9.3 *Decode verdict: a union holds one option*.
  - **JSON.** `{"<option name>": value}` with exactly the held option, printed
    even when it is `D` at its default; an omitted union member means the default.
  - **Storage.** Native tagged types where the language has one (C `which` +
    `union`, C++ variant storage, Rust `enum`, Zig `union(enum)`); Go holds
    options by value. Java/Kotlin/C#/Dart/TypeScript keep `which` plus **one
    typed private slot per option** — primitives stay unboxed and each property
    keeps one representation (V8 would otherwise generalise a shared slot to
    `Tagged` and allocate a HeapNumber per store); a reference option is created
    on first selection and, on the GC targets with a reuse path, reset in place
    when re-selected. Python keeps one `_value` slot (every attribute is an
    object reference there). No generic union helper is emitted per schema — only
    option arms, id routing and option types.
  - **`MAX_SIZE`** charges a union header + its **largest** option + terminator
    (§9.6), exact because every backend writes one option. Until the last
    backend did, it charged the sum of all options. The decode span
    (`ir.MaxFieldDecodeSpan`) keeps the sum: a received frame may carry several
    options (§7.4.1).
  - **Footprint first.** On a footprint target (`c`, `cpp` over `c-cpp`,
    `rust` over `rs-no-std`, and corelib-c-cpp itself) the union code takes the
    shape with the least `.text`/`.data`/`.bss`, even where another shape costs
    fewer cycles; `Ir/op` is measured and reported there, decides only between
    shapes of equal size, and a shape that costs cycles must buy flash. Ir
    budgets and triggers bind the maxspeed targets only. The C walk is the case
    in point: hoisting the union test out of the per-field loops kept a
    union-free schema at main's `Ir/op` but cost +238…+368 B of flash, so the
    per-field test is what ships (C row below). corelib-c-cpp has since
    dropped its union switch (the walk rides sequence support, and a switch
    whose two sides could disagree was a hazard), so a union-free schema can
    no longer opt out and pays the per-field test's +1.2 % / +2.8 % `Ir/op`
    too; the choice stands, because on a footprint target flash decides and
    the hoisted walk still costs the +238…+368 B.
  - **Per target** (every backend holds one option; none emits a record holding
    every option side by side any more):
    | target | representation | status |
    |---|---|---|
    | c | `which` (`sofab_object_descr_id_t`, offset 0) + C `union u`; a sized blob/array option is `struct { len; data/items[]; }` inside the overlay; descriptor `SOFAB_OBJECT_DESCR_UNION` (corelib-c-cpp#182), so init, the forced write of a non-`D` option and the switch at the "was bound" point past §7.3 are the corelib's walk, not generated code. That walk is shaped **footprint-first** (see *Footprint first* below): a per-field held test instead of narrowing each walk to the held option. `_field_is_default` decides the union rule for both of its callers — an option not held is absent (default), the held non-`D` option is never default (the forced write, and non-default one level up) — so encode is main's code; init seeds the image's tag (`NULL` = tag 0) and skips the options not held; decode re-initialises a switched-to sequence option where its frame opens and switches the tag at the end of `_seq_len_observe`. Measured (`tools/footprint.sh`, `libsofabuffers.a`, full config, ARMv6-m / ARMv7-m / RV32IMC / atmega8): +92 / +62 / +104 / +206 B over corelib main, 24 / 46 / 20 / 12 B **below** the tagged-union prototype (corelib-c-cpp 657d6ca) and 146 / 92 / 196 / 162 B below the hoisted walk the C milestone first landed (0127836); minimal configs (no sequence support, where the walk is compiled out) = main. Bench row `c` (generated code linked with the corelib, §15) moves by the same +92 / +62 / +104 B (ARMv6-m / ARMv7-m / RV32IMC) against corelib main, and all of it is the corelib: the generated C measures 1778 / 1778 / 1800 B under the product-type and the tagged-union generator alike (the descriptor gains a flag bit, not a byte). The cycles are the price: a union-free schema pays the per-field flag tests (C bench recipe on the bench schema without its unions, x86-64 `-O3`: +1.2 % encode / +2.8 % decode `Ir/op`), and with no union switch left in corelib-c-cpp every schema pays both, union or not (*Footprint first* above). A `blob` option is always `SOFAB_OBJECT_FIELD_BLOB_SIZED`: corelib-c-cpp forbids a capacity-only blob option — it has nowhere to record a shorter payload's length, so the previously held option's bytes would be re-encoded — and asserts it in `sofab_object_init`; `#define <PREFIX><UNION PATH>___<OPTION>__ID`, upper-cased (`MESSAGE_M___SHAPE___PT__ID`): the option extends the union's PATH (`___`) and `ID` is a role (`__`), so two options, a nested path and a role never spell one macro, by construction (§8 "Naming"); the split variants of a `$defs` union share their path and so their macros (defined once per header); the options are members of the `u` overlay beside the tag `which`, keyword-escaped like any member (`cIdent`); the header declares the descriptors of the sequence options, so a caller selects one at its default with `sofab_object_init`. **Default image = a prefix**: `NULL` iff `default_id` is 0 and `D` is a sequence or an all-zero leaf; the tag alone for a sequence `D`; else the tag + `D` in a union aligned like `u` (`offsetof` asserted in the `.c`). Only `D`'s bytes are ever read from it — the §4.2 empty-default rule for string/blob/array options is what makes one image enough. A header whose message reaches a union `#error`s on `SOFAB_DISABLE_SEQUENCE_SUPPORT` (the capability guard of any framed message; the corelib's `SOFAB_OBJECT_DESCR_UNION` refuses that build too) and on a corelib without `SOFAB_OBJECT_DESCR_UNION` (one that predates unions: the corelib signals an additive feature by what its headers define and bumps `SOFAB_API_VERSION` only on a break) | landed (corelib-c-cpp#182 merged) |
    | cpp | a `sofab::Message` class per union type with `enum class Which : sofab::id` (enumerator = option id) and `which()` / `has_<o>()` / `<o>()` / `set_<o>(v)` / `mutable_<o>()` / `reset()`; a getter of an option not held returns that option's default and stores nothing. Option names follow the member list (`member()`): an option on it takes the trailing `_` (getter and `Which` enumerator alike), and so does the getter (and enumerator) of an option named `which`/`Which` or starting with a role prefix (`set_`, `has_`, `mutable_`): options `a` and `set_a` give `set_a()` (setter of `a`) and `set_a_()` (getter of `set_a`). Role accessors are built from the plain schema name and never end with `_`, so every accessor of a union is spelled once whatever its sibling options are called; no option combination is refused. **`corelib: cpp`**: `std::variant` with one alternative per option in id order, accessed by index only (`std::get_if<I>`, `emplace<I>`), `which()` through a `static constexpr` id table. **`corelib: c-cpp`** (freestanding, no `<variant>`): a leading `Which _which = Which::<D>` tag (the C target's layout) + a C++ `union _Opts` whose `D` member carries a default member initializer (`<type> <D>{<default>};`) under a defaulted `_Opts() noexcept = default;`, so neither the union's nor the class's default constructor is user-provided and `T{}` stays a zero-initialization as for a struct — the corelib resets an `InlineVector` element with `buf_[i] = T{}`, and after a user-provided constructor that temporary's `IStreamMessage` decoder state is indeterminate when the move copies it (GCC `-Wmaybe-uninitialized`; value-initializing the base instead fixes it but zero-fills every union on construction, +114 B `.text` on `cpp-c-cpp`); where an option is not trivially copyable the copy operations switch on the tag and placement-new the held option — the copy constructor starts `_u` through `explicit _Opts(std::nullptr_t) : _none()`, which names a do-nothing member (`struct _None { _None() noexcept {} }`), because a union constructor naming no variant member would construct `D` from its default member initializer ([class.base.init]/9) and `_copy` would place the held option over a live `D` (a leak under `allow_dynamic`); `_none` costs no code; under `allow_dynamic` (options may own heap storage) a switch and the destructor end the held option with `std::destroy_at`, under static storage every option is trivially destructible and nothing is emitted for it. Encode: `serialize` switches on the held option — `D` is today's guarded write (`writeLazy` for a struct/union `D`), every other option the unguarded `write` (the keeping one for a struct/union, `sequenceEndKeep` for a wrapper array). Decode: the arm selects through `mutable_<o>()` (select-if-not-held, so a per-chunk re-delivery and a resume re-entry of the same occurrence keep what arrived), and only past the §7.3 test. On `cpp` a scalar is read into a temporary and selected inside the `if` the read returns; every other kind sits behind a generated `_is.wire()`/`_is.fixType()` test (spelled `sofab::detail::Wire`, which corelib-cpp's `wire()` returns; `fixType()` is valid at an `ArrayFixlen` callback on both corelibs, so the fp32/fp64 array subtype is gated too) — corelib-cpp is unchanged. On `c-cpp` (footprint) the test rides on the read wherever the corelib can make it, through three header-only additions to corelib-c-cpp's `sofab.hpp` (corelib-c-cpp#182; the C library and every union-free program stay byte-identical): a scalar arm is `if (_is.readMatch(_u.<o>)) { _which = Which::<o>; }` — `readMatch` binds as `read()` does and returns the tag test the stream applies to that bind, from one shared out-of-line copy (`bindMatch_`), and the deferred value is written only after the callback, so the tag is set behind the bind; scalar options of the same bind type share one arm and take the tag from the id (`static_cast<Which>(_id)`, the enumerators being the ids); a string/blob/array/wrapper-array option hands a selector (`[this]() -> auto & { return mutable_<o>(); }`) to the selecting `readString`/`readBlob`/`readArray`/`readSequence` overload, which calls it behind its own test — a gate spelled in front made the test twice, since the placement-new in between is a store GCC cannot prove leaves the stream state alone (22 B per string/blob arm, ARMv6-m); the rest (struct/union options, enum/boolean arrays bound through a view, a dynamic struct array that reserves its destination first) keep a gate, `_is.delivered(Wire[, Fix])`, one compare. A `c-cpp` header whose message reaches a union includes `sofab/object.h` and `#error`s on a corelib without `SOFAB_OBJECT_DESCR_UNION` — the C header's guard and wording: the macro lands with `readMatch` (corelib-c-cpp#182), `sofab.hpp` does not include `object.h`, and without the guard an older corelib fails on "no member named 'readMatch'", which names neither cause nor fix. Measured against the product-type generator, same corelibs: Ir/op within ±0.2 % on every row (`cpp-cpp` encode −1.07 %: one option written instead of three guarded ones; `cpp-c-cpp` −0.01 % / +0.03 %). `.text` (ARMv6-m / ARMv7-m): `cpp-c-cpp` 9118 → 9136 B (+18) / 8710 → 8732 B (+22), `cpp-c-cpp-dyn` 12296 → 12312 B (+16) / 12022 → 12044 B (+22) — on both rows the shared `bindMatch_` (26 B) and union arms at or below the product type's (−8 / −4 B static, −10 / −4 B `allow_dynamic`). Those figures are from the bench recipe before generator#611, which did not count the driver root `reset`, into which GCC inlines the message's constructor/encode/decode; the whole image's `.text` moves +24 / +24 B (static, `reset` unchanged) and −8 / +40 B (`allow_dynamic`, `reset` −24 / +16 B), and the corrected recipe (§15) reads the same change as +18 / +22 B and −8 / +38 B. The union's default constructor is what decides `reset`: a user-provided `_Opts() : <D>(<default>) {}` stopped GCC merging the inlined constructor's constant stores (byte/halfword stores in place of word stores, `reset` +60 / +120 B, image +80 / +144 B on `allow_dynamic`); the defaulted one with a default member initializer keeps them merged. Member order is neutral once it is (tag first or last: identical images, both rows), and the field offsets never were the cause (restoring them with a 4 B pad left `reset` +84 / +104 B). `.data`/`.bss` unchanged; `c` unchanged | landed (corelib-c-cpp#182 merged) |
    | rust | a native `enum` per union type (std and `no_std` alike), one tuple variant per option in PascalCase with `#[serde(rename = "<option>")]` (under `no_std` behind `cfg_attr(feature = "serde")`) — serde's externally tagged form is the §0 JSON form, so no JSON code is generated; the option types follow `no_std`/`allow_dynamic` as a struct member's do and the enum is held inline (never boxed: the heap-free profile has nothing to box into), carrying one narrow `#[allow(clippy::large_enum_variant, clippy::enum_variant_names)]`. API: `pub const <OPT>_ID: Id`, `which()`, `<opt>()` → `Option<&T>`, `<opt>_mut()` (select-if-not-held: `if !matches!(self, Self::<O>(_)) { *self = Self::<O>(<default>); }`, then the reference; a single-option union destructures irrefutably), `Default` = the `D` variant. A keyword option is a raw identifier (`r#box()`, `box_mut()`), option `self` is the variant `Self_`, an accessor (getter or `_mut`) whose name is a member every union has — its own API, its derives' methods (`clone`, `clone_from`, `eq`, `ne`, `fmt`, `default`, `serialize`, `deserialize`) or a std blanket-impl method (`to_owned`, `clone_into`, `borrow`, `borrow_mut`, `into`, `try_into`, `type_id`) — takes a trailing underscore (option `borrow` → `borrow_()`), so it never shadows the trait method at a call site. Every spelling depends on the option's own name only: a getter also takes the trailing underscore when the name ends in `_mut` or is upper case ending in `_ID` (the shapes of another option's accessor and id constant: options `x` and `x_mut` give `x_mut()` and `x_mut_()`), and the mutable accessor is `<opt>_mut` except where that is itself a member every union has (`as_mut`, `borrow_mut`, `deref_mut`), where it is `<opt>__mut` (`borrow__mut()`), a spelling no getter and no other accessor has. Variants are distinct `naming.Pascal` names, so nothing is refused. Encode: `serialize` is `match self`, one arm per option — `D` guarded by the ordinary field's ≠-default test (`rustLeafNe`; a struct/union `D` closes with `write_sequence_end`), every other option unguarded, a struct/union/wrapper-array option closed with `write_sequence_end_keep`. Decode (flat visitor): a union's frame carries the enum; a scalar option is stored by assigning its variant (`self.m.u = MU::Num(value as u16)`) after the width guard — switch and store are one statement; a string/blob option is assigned at the completion store, after `PayloadAcc` has the whole payload (never per chunk, never in `fixlen_begin`); a compact-array option is selected by `<opt>_mut().clear()` inside `array_begin`'s kind-keyed arm behind the over-count reject; a struct/union option is selected by `<opt>_mut()` in its `sequence_begin` arm and a wrapper-array option by `<opt>_mut().clear()` there; every path below an option goes through `<opt>_mut()`, and an arm that touches a member below an option more than once (the string/blob completion store, `clear` + `reserve_exact`) binds it once (`let _d = &mut …;`) instead of calling the accessor per touch. **`no_std` (footprint): every `<opt>_mut()` of a multi-option union is `#[inline(never)]`** — under `opt-level = "z"` LLVM otherwise inlines one copy of the select (tag test + the option's default construction) into every store below the option; out of line it exists once per option. `std` keeps the inliner's choice. Neither Rust corelib replays a `sequence_begin` on resume, and no decode path re-emplaces a sequence or array option. Measured against the product-type generator, same corelibs (`tests/bench/run.sh --rows rust-rs-no-std,rust-rs-no-std-dyn,rust-rs,rust-rs-static,rust-rs-unbounded`): `.text` (thumbv6m) `rust-rs-no-std` 9865 → 9877 B (+12: the `Default` of the message +8, `reset` +4), `rust-rs-no-std-dyn` 11657 → 11681 B (+24, all inside the inlined `reset`: the tag store of each variant-assigning scalar arm), `.data`/`.bss` unchanged; a merged single `write_fp32` call for the element union's two arms measured identical, since LLVM already merges them. Ir/op encode −0.07 % / −0.13 % / −0.13 % / −0.14 % and decode +0.01 % / +0.01 % / +0.02 % / +0.02 % (`no-std` / `no-std-dyn` / `rs` / `rs-static`); `rust-rs-unbounded` (no union) unchanged. **The bench unions have fp32 options only**, so those rows never reach a select; measured separately on unions with struct, string, blob, array and union options (thumbv6m `.text`, the bench's link recipe, product type → tagged, `rs-no-std` / `rs-no-std` + `allow_dynamic`): the `check_union.py` schema 8650 → 9034 B (+384) / 10440 → 11210 B (+770), a union-heavy review schema 8048 → 7946 B (−102) / 9594 → 9932 B (+338); `.data`/`.bss` unchanged. That cost is the select the product type never had: one out-of-line `<opt>_mut()` per non-scalar option (22–30 B, 32–36 B where selecting drops a heap-owning option) and, under `allow_dynamic`, a drop of the held option before a scalar option's store (drop glue 14–116 B per union type). The review schema lands below the product type because the message no longer zero-fills every option (`__aeabi_memclr8` −158 B) and encode compares one fp64 option instead of all (`__aeabi_dcmpeq` −84 B). Shapes measured and rejected on the same two schemas (static / dyn): the select inlined (the compiler's choice) with members reached per touch +44 / +52 B and +372 / +200 B; an inlined tag test calling an out-of-line select +420 / +356 B and +324 / +372 B; `if let` instead of the accessor below an option +100 / −32 B and +56 / +48 B. Ir of one decode on those schemas (host build of the `rs-no-std` harness, callgrind toggle) +1.7 % / +0.8 % and +2.0 % / −0.1 % against the inlined select, encode unchanged — flash wins on the footprint profile | landed |
    | zig | a native `union(enum)` per union type, one field per option (the option's own member type: `[]const u8`, `sofab.FixedArray(T, N)`, a slice, a generated struct or union); API: `pub const <opt>_id: sofab.Id`, `pub const init` = the `D` option at its own default (a union field is declared `= .init`, and an array of unions hands `.init` to `sofab.arrays.reserveElem` as its gap fill — per type, so the split `$defs` types fill with their own `D`), `which()`, and `<opt>Mut()` (select-if-not-held: `if (self.* != .<o>) self.* = .{ .<o> = <default> };`, then `&self.<o>`; a single-option union returns the pointer without a test). An option is spelled from its own name alone: one named like a union declaration (`init`, `which`, `serialize`, `isDefault`) or a struct's (`encode`, `decode`, `Decoder`, `decoder`, `MAX_SIZE`, `MAX_SIZE_LIMIT`), or ending in `_id` or `Mut` — the shape of a derived member — takes the trailing underscore whether or not the option it could meet exists (`x_id` → field `x_id_`, `xMut` → `xMut_`, with or without an option `x`); a keyword option is a quoted identifier (`@"error"`, `errorMut()`, `error_id`). The accessor is `<opt>Mut()` with the option's first letter lower-cased (option `Pt` → `ptMut()`), so it is never a type identifier. Zig puts a container's fields and declarations in one namespace; an escaped field ends with `_`, which no derived member or declaration does, so every spelling is distinct by construction and no schema is refused. Encode: `serialize` switches on the held option, one prong per option, each prong the ordinary field writer (`emitMarshalAt`) — `D` guarded (a struct/union `D` closed with `writeSequenceEnd`), every other option `forced`: unguarded, a compact array as its count, a struct/union/wrapper-array option closed with `writeSequenceEndKeep`; `isDefault` is `self.* == .<D> and <D at its default>`. Decode (flat visitor): a union's frame is an lvalue of the union type and its fields are the options; a scalar option is stored by assigning the tagged union (`self.m.u = .{ .num = @intCast(value) }`) after the width guard — switch and store are one statement; a string/blob option is assigned at the completion store, after `_take`/`_takeStr` returned the whole payload (never per chunk, never in `fixlenBegin`); a compact-array option is selected by `<opt>Mut().*.clear()` in `arrayBegin`'s kind-keyed arm behind the over-count reject; a struct/union option is selected by `_ = <opt>Mut();` in its `sequenceBegin` arm and a wrapper-array option by `<opt>Mut().* = &.{}` there; every path below an option goes through `<opt>Mut()` (reading an inactive field is illegal behaviour in Zig). No decode path re-emplaces a held option, so a repeated or resumed begin keeps what was decoded (driver cases D4, D5, D29, D31 fail when the accessor re-emplaces). The harness prints and reads `{"<option>": value}`. No corelib change. Measured against the product-type generator, same corelib (corelib-zig 8f920e8, `tests/bench/run.sh --rows zig,zig-unbounded`): Ir/op `zig` encode 9941 → 9924 (−0.17 %), decode 22269 → 22227 (−0.19 %) (the bench unions have scalar options only — fp32, boolean, u32 — so no `<opt>Mut()` is reached there; the struct-, string- and array-option paths are proven by `check_union.py`); `zig-unbounded` (no union) unchanged | landed |
    | go | a struct per union type: an unexported tag `which sofab.ID` + one unexported typed slot `opt<Opt>` per option (the option's own member type; struct/union options **by value**, never boxed or behind an interface, so selecting allocates nothing and the memory is today's). The tag stores the held id **XOR** the `D` option's id, so Go's zero value holds `D` (for `default_id: 0` the XOR is not emitted); `setDefaults()` is emitted only when `D`'s own default is not the zero value and seeds `D` alone, so `<Msg>__New()` and `sofab.NewMessageSeqInit` (the gap fill of an array of unions, per type — the split `$defs` types fill with their own `D`) need no corelib change. API: package-level `<Type>_<Opt>__ID sofab.ID` constants, `Which()`, `Has<Opt>()`, `<Opt>()` (the held value, else a fresh default; a struct option is returned as a copy), `Set<Opt>(v)`, `Mut<Opt>()` for struct/union/array options (select-if-not-held: `if m.which != <tag> { m.which = <tag>; m.opt<Opt> = T{}; m.opt<Opt>.setDefaults() }`, then `&m.opt<Opt>`), `Clear()`, and generated `MarshalJSON` (value receiver) / `UnmarshalJSON` — the slots are unexported, so these are the only JSON code the backend emits. Every spelling depends on the option's own name only: a getter landing on one of the union type's own members (`String`, `Which`, `Clear`, …) or reading as another option's accessor (option `set_x` → getter `SetX_`) takes the trailing underscore; an accessor that would spell a union member — the setter of an option `string_check` would shadow the promoted `SetStringCheck` — takes an inner `_` after its prefix (`Set_StringCheck`), a spelling no getter (its only `_` is its last byte) and no other accessor has; and the id constant is a role on the option's path, `<UnionPath>_<Opt>__ID` (`M_U_Pt__ID`), which no type or other derived name can spell. No schema is refused. Encode: `Serialize` switches on `Which()`, one arm per option, each the ordinary field writer (`emitMarshalFieldAt`) — `D` guarded, every other option `forced` (unguarded; a struct/union/wrapper-array option closed with `WriteSequenceEndKeep`); `isDefault` is `m.which == 0 && <D at its default>`. Decode: the union is its own child visitor, its arms the struct arms with a different destination — a scalar option is stored through `Set<Opt>` after the width guard, a string/blob option through `Set<Opt>` at the `PayloadAcc` completion (never in `FixlenBegin`, which only gates and bounds), a compact-array option is selected in `ArrayBegin` after the kind gate and the count bound where its slice is opened, a wrapper-array option in `BeginSequence` right before its §7.4 truncation, and a struct/union option descends through `Mut<Opt>()`. No decode path re-selects a held option. No corelib change. Measured against the product-type generator, same corelib (corelib-go 7dc2f68, `tests/bench/run.sh --rows go,go-unbounded`): Ir/op `go` encode 18495 → 18495 (±0), decode 45080 → 45083 (+0.01 %) (the bench unions have scalar options only — fp32, boolean, u32 — with `default_id: 0`, so no XOR and no `Mut<Opt>()` is reached there; the struct-, string- and array-option paths are proven by `check_union.py`); `go-unbounded` (no union) unchanged | landed |
    | java | a class per union type: a private `int which` (initialised to the `D` option's id constant) plus one private slot per option in the option's own member type — `long` for every integer kind, `float`/`double`/`boolean`, `String`, `byte[]`, the narrowed primitive array (`short[]`, `float[]`, …), a `List` for a wrapper or boolean array, the generated struct/union class — so no access boxes or casts. Only `D`'s slot is initialised: a fresh union constructs `D` and nothing else; a reference slot is created on its option's first selection and **kept** when another option is selected, and re-selecting it resets it in place (`reset()` / `Seq.reset`), so the reuse path (`tryDecode` → `reset()`) re-selects without allocating. API: `public static final int <OPT>_ID`, `which()`, `has<Opt>()`, `get<Opt>()` (the held slot, else the option's default — a fresh struct/union/`List`, the shared zero-length array constant — storing nothing), `set<Opt>(v)` (stores the reference given), `mutable<Opt>()` for struct/union/`List`-backed array options (select-if-not-held: `if (which != <O>_ID || <o> == null) { <reset or create <o>>; which = <O>_ID; }`, then the slot; a numeric array is replaced through its setter), `reset()` (`D` at its default, in place). The names are distinct by construction (§8 "Naming"): the slot is `_<option>` (no schema name starts with `_`, so no slot meets the tag `which` or another field), the accessor base is `naming.Pascal(<option>)` (options of one union differ in their fold, so do their bases), and the id constant is the upper-cased name + `_ID`; only an option named `class` takes the trailing underscore on its base (`getClass_()`: `getClass` is `Object`'s final method). Encode: `serialize` switches on `which`, one arm per option, each the ordinary field writer (`emitMarshalAt`) — `D` guarded (a struct/union `D` closed with `writeSequenceEnd`), every other option `forced`: unguarded, a null slot written as the empty value, a compact array as its count, a struct/union/wrapper-array option closed with `writeSequenceEndKeep`; `isDefault` is `which == <D>_ID && !(<D writes>)`. Decode (flat visitor): a union's frame is marked `uni`, and each store into it goes through the option's accessor — a scalar through `set<Opt>(value)` after the width guard, a string/blob through `set<Opt>` at the `PayloadAcc` completion (never in `fixlenBegin`, which only gates and bounds), a compact array through `set<Opt>(new T[count])` in `arrayBegin`'s kind-keyed arm behind the count bound (the bulk offer then takes the slot through `get<Opt>()`), a boolean array through `mutable<Opt>().clear()` there, a struct/union option by `mutable<Opt>()` and a wrapper-array option by `mutable<Opt>().clear()` in its `sequenceBegin` arm; every path below an option is `mutable<Opt>()`. An array of unions fills its gaps through `Seq.reserveElem(list, id, <Type>::new, bound)` — per type, so the split `$defs` types fill with their own `D`. The harness's `Json.to`/`from` for a union render and read `{"<option>": value}` (hand-written, like the rest of the harness; the library stays JSON-free). No corelib change. Measured against the product-type generator, same corelib (corelib-java 50a84b3, `tests/bench/run.sh --rows java`): Ir/op `java` encode 17003 → 16990 (−0.08 %), decode 31708 → 31709 (±0.00 %) (the bench unions have scalar options only — fp32, boolean, u32 — so no `mutable<Opt>()` is reached there; the struct-, string- and array-option paths are proven by `check_union.py`, which the suite runs one-shot and streamed at splits 1, 2, 3, 5 and whole) | landed |
    | kotlin | a class per union type: `which` (a `public var` with a `private set`, initialised to the `D` option's id constant) plus one private slot `_<option>` per option at the option's exact Kotlin type — `UShort`, `Int`, `ULong`, `Float`, `Boolean`, `String`, `ByteArray`, the narrowed primitive array (`UShortArray`, `FloatArray`, `BooleanArray`, …), a `MutableList` for a wrapper array, the generated struct/union class — so no access boxes or casts. Only the struct, union and `MutableList` slots are nullable, and only `D`'s is constructed: a fresh union allocates nothing for the options it does not hold; every other slot starts at its option's default literal or the corelib's shared zero-length constant (`Seq.EMPTY_*`). A nullable slot is created on its option's first selection and **kept** when another option is selected; re-selecting it resets it in place (`reset()` / `clear()`), so the reuse path (`tryDecode` → `reset()`) re-selects without allocating. API: `companion object { const val <OPT>_ID }`, `which`, the option as a property (`get()` = the held slot, else the option's default — a fresh struct/union/list, the shared zero-length array — storing nothing; `set(v)` selects and stores the reference given), `has<Opt>()`, `mutable<Opt>()` for struct/union/list options (select-if-not-held: `if (s == null) { create } else if (which != <O>_ID) s.reset()`, then `which = <O>_ID`; a primitive-array option is replaced through its property), `reset()` (`D` at its default, in place). Property syntax is what makes the decode and harness code unchanged at the scalar, string/blob and compact-array sites: `m.u.num = …` IS the setter. The names are distinct by construction (§8 "Naming"): the slot is `_<option>`, `has<Opt>`/`mutable<Opt>` carry `naming.Pascal(<option>)`, and the id constant is the upper-cased name + `_ID`. The property takes the trailing underscore when the option is named like one of the union's own members (`which`, `serialize`, `isDefault`, `reset`), like a generated member (`ktReservedMembers`), or like an id constant (upper case ending in `_ID`, which inside the class would outrank the companion's constant). A hard-keyword option is backtick-escaped. Each of these is decided on the option's own name alone. Encode: `serialize` is a `when (which)`, one arm per option, each the ordinary field writer (`emitMarshalAt`) — `D` guarded (a struct/union `D` closed with `writeSequenceEnd`), every other option `forced`: unguarded, a compact array as its count, a struct/union/wrapper-array option closed with `writeSequenceEndKeep`; `isDefault` is `which == <D>_ID && <D at its default>`. Decode (flat visitor): a union's frame is marked `uni`, and each store into it goes through the option's property or accessor — a scalar through the setter after the width guard, a string/blob through the setter at the `PayloadAcc` completion (never in `fixlenBegin`, which only gates and bounds), a compact array through `<opt> = T(count)` in `arrayBegin`'s kind-keyed arm behind the count bound (the bulk offer and the element fill then read the held slot through the getter), a struct/union option by `mutable<Opt>()` and a wrapper-array option by `mutable<Opt>().clear()` in its `sequenceBegin` arm; every path below an option is `mutable<Opt>()`. An array of unions fills its gaps through `Seq.reserveElem(list, id, cap, rcap) { <Type>() }` — per type, so the split `$defs` types fill with their own `D`. The harness's `Json.to`/`from` for a union render and read `{"<option>": value}`. No corelib change. Measured against the product-type generator, same corelib (corelib-kotlin-mp 71e27a2, JDK 21, `tests/bench/run.sh --rows kotlin`, raw reads): Ir/op `kotlin` encode 17197 → 17176 (−0.12 %), decode 32915 → 32913 (−0.01 %) (the bench unions have scalar options only — fp32, boolean, u32 — so no `mutable<Opt>()` is reached there; the struct-, string- and array-option paths are proven by `check_union.py`, which the suite runs one-shot and streamed at splits 1, 2, 3, 5 and whole) | landed |
    | csharp | a class per union type: a private `int _which` (initialised to the `D` option's id constant) plus one private slot `_<option>` per option in the option's exact member type — `ushort`, `long`, `float`, `bool`, the generated enum/bitfield, `string`, `byte[]`, the primitive array (`ushort[]`, `float[]`, an enum/bitfield array at its implied width), a `List<T>` for a wrapper or boolean array, the generated struct/union class — so no access boxes or casts. Only `D`'s slot is initialised (with an ordinary member's initializer, a `List` presized to a small count); a fresh union constructs `D` and nothing else. C# follows the TypeScript rule for reference options, a reused destination included (`TryDecode(data, msg)` resets the message, whose `Reset()` calls the union's `Clear()` -- `Clear()` stays the union's spelling of that operation, so a union class declares no `Reset()`): a **real** switch to a struct, union or `List` option — `Mutable_<Opt>()`, decode, `Clear()` for `D` — puts a fresh default instance in its slot, and a held option is never touched; an object obtained earlier is never reset behind the caller's back. API: `public const int Id_<Opt>`, `int Which`, the option as a PascalCase property (`get` = the held slot, else the option's default — a fresh struct/union/`List`, `Array.Empty<T>()` for a blob or a primitive array — storing nothing; `set` selects and stores the reference given), `bool Has_<Opt>`, `Mutable_<Opt>()` for struct/union/`List` options (select-if-not-held: `if (_which != Id_<Opt> \|\| _<o> == null) { _<o> = new …(); _which = Id_<Opt>; }`, then the slot; a primitive-array option is replaced through its property), `Clear()` (`D` at its default). The names are distinct by construction (§8 "Naming"): the property is `naming.Pascal(<option>)` (no `_`), and a derived member is a fixed word, `_` and the unescaped Pascal option (`Has_<Opt>`, `Mutable_<Opt>`, `Id_<Opt>`), so it holds exactly one `_` and never meets a property or another option's member. The slots are `_<option>` (`_which_` for an option `which`, off the tag `_which`). A property landing on the union's own members (`Which`, `Clear`, `Serialize`, `IsDefault`, an `object` member such as `ToString`) takes the trailing underscore. A union type whose own option would name a property like the type escapes the type instead (CS0542). The `_` spellings trip the opt-in analyzer rule CA1707, so every generated `.cs` file carries `// <auto-generated/>`, which the code-quality analyzers and the nullable context skip. Encode: `Serialize` is a `switch (_which)`, one arm per option, each the ordinary field writer (`emitMarshalAt`) — `D` guarded (a struct/union `D` closed with `WriteSequenceEnd`), every other option `forced`: unguarded, a null slot written as the empty value, a compact array as its count, a struct/union/wrapper-array option closed with `WriteSequenceEndKeep`; `IsDefault()` is `_which == <D>Id && (<D at its default>)`. Decode (flat visitor): a union's frame carries its type name (`utype`), and each store into it goes through the option's property or accessor — a scalar through the setter after the width guard, a string/blob through the setter at the completion store (never in `FixlenBegin`, which only gates and bounds), a compact array through `<Opt> = new T[count]` in `ArrayBegin`'s kind-keyed arm behind the count bound (the element fill then reads the held slot through the getter), a boolean array through `Mutable_<Opt>().Clear()` there, a struct/union option by `Mutable_<Opt>()` and a wrapper-array option by `Mutable_<Opt>().Clear()` in its `SequenceBegin` arm; every path below an option is `Mutable_<Opt>()`. An array of unions fills its gaps through `Seq.ReserveElem(list, id, static () => new <Type>(), cap, rcap)` — per type, so the split `$defs` types fill with their own `D`. The harness registers one `JsonConverter<T>` per union type in its `JsonSerializerOptions`, writing and reading `{"<option>": value}` (the library stays JSON-free). No corelib change. Measured against the product-type generator, same corelib (corelib-cs 9d6aa75, `tests/bench/run.sh --rows csharp`): Ir/op `csharp` encode 29166 → 29196 (+0.10 %), decode 70075 → 70165 (+0.13 %), raw reads (the bench unions have scalar options only — fp32, boolean, u32 — so no `Mutable_<Opt>()` is reached there; the struct-, string- and array-option paths are proven by `check_union.py`, which the suite runs one-shot and streamed at splits 1, 2, 3, 5 and whole) | landed |
    | dart | a class per union type: a private `int _which` (initialised to the `D` option's id constant) plus one private slot `_<option>` per option (`_` + the option's getter name, so an option `which` never lands on the tag) in the option's own member type — `int`, `double` (with a `_<option>Fp32Bits` companion for an fp32 option, §4.6), `bool`, the corelib's `Inline…` destination for a string, blob or native array, a `List` for a wrapper array, the generated struct/union class — so no access boxes or casts. Scalar slots hold their default literal; every reference slot is nullable and only `D`'s is constructed, so a fresh union allocates nothing for an option it does not hold — in particular no eager `maxlen`/`count` buffer per option: a destination exists only for an option that has been selected (at its bound when that fits `eagerDestBytes`, else empty and sized at the header, the member rule). A reference slot is created on its option's first selection and **kept** when another option is selected; re-selecting it resets it in place (`reset()`, `clear()`, `length = 0`), so the reuse path (`tryDecode` → `reset()`) re-selects without allocating. API: `static const int <opt>Id`, `int get which`, the option getter (the held slot, else the option's default — a fresh struct/union/list, a capacity-0 destination — storing nothing), a setter for scalar, struct, union and wrapper-list options (selects and stores the reference given; an fp32 setter clears the captured bits), `bool get has<Opt>`, `mutable<Opt>()` for every non-scalar option (select-if-not-held: `if (s == null) { create } else if (_which != <opt>Id) { reset in place }`, then `_which = <opt>Id`), the public `<opt>Fp32Bits` getter/setter for an fp32 option, and `reset()` (`D` at its default, in place). A string, blob or native-array option has **no setter** — like a struct's `final` destination member it is filled through `mutable<Opt>()`, which is the only place its destination is created, so the destination always carries the declared element width (`range:`) the codec checks every decoded element against. Every member of an option is spelled from that option's name alone: the getter is the name (plus `_` on a Dart keyword/core type, on the union's own members `which`/`reset`/`serialize`/Object's, when it starts upper-case — `__` where its type class is itself escaped — or when it has a derived member's shape: it ends in `Id` or `Fp32Bits`, or is `has`/`mutable` alone or followed by an upper-case letter); `<opt>Id` and `<opt>Fp32Bits` take the name with its first letter lower-cased, plus `_` for a shaped name (`aId_Id`); `has<Opt>`/`mutable<Opt>` take `Pascal(name)`; the slot is `_` + the getter (plus `_` where that is a library helper, `_bools01_`). The getters, slots, id constants, `has`/`mutable` members and raw-bits properties share one namespace and are distinct by construction (`TestMemberNamesInjective`), so nothing is refused and adding an option never renames another. Encode: `serialize` is a `switch (_which)`, one arm per option, each the ordinary field writer (`emitMarshalAt`) over the held slot — `D` guarded (a struct/union `D` closed with `endSequence`), every other option `forced`: unguarded, a destination as its (possibly empty) payload, a struct/union/wrapper-array option closed with `endSequenceKeep`; the union field keeps its `beginSequenceLazy … endSequence` frame, so no `isDefault` is needed — the lazy frame vanishes exactly when `serialize` wrote nothing. Decode (push child visitor, `_<Type>Visitor`): §7.3 is structural (the call is chosen by the wire kind and fixlen subtype, an arm exists only in the declared kind's call), and each store goes through the option's API — a scalar through the setter after the width guard, a string/blob/native array at its ONE header call through `mutable<Opt>()` after the bound check and before the hand-over (a zero-length payload still calls the header, so it switches), a struct/union option into `_<T>Visitor(o.mutable<Opt>())`, a wrapper-array option by `mutable<Opt>()` + `clear()` (§7.4 replace) in `onSequenceStart`. An array of unions fills its gaps through the corelib's `sofab.MessageSeq<T>(out, cap, () => T(), …)` — per type, so the split `$defs` types fill with their own `D`. The harness's `_toJson`/`_fromJson` for a union render and read `{"<option>": value}` (reading iterates the members, so the last one wins); its 64-bit scalar reader takes a string or an exact number for i64 as for u64, and `check_union.py` drives it with `--int64-json string`. No corelib change. Measured against the product-type generator, same corelib (corelib-dart 8d51a53, `tests/bench/run.sh --rows dart`, raw reads): Ir/op `dart` encode 23856 → 23847 (−0.04 %), decode 38968 → 38981 (+0.03 %) (the bench unions have scalar options only — fp32, boolean, u32 — so no `mutable<Opt>()` is reached there; the struct-, string- and array-option paths are proven by `check_union.py`, which the suite runs one-shot and streamed at splits 1, 2, 3, 5 and whole) | landed |
    | typescript | a class per union type: a private `__which: number` (initialised to the `D` option's id) plus one private slot `_<option>` per option (`_` + the option's getter name; the class's own private members — the tag `__which` and the release method `__leave()` — start with `__`, which `_` + a getter starting with a letter can never spell, so options `which` and `leave` are the slots `_which_` and `_leave`), each typed as a field of that kind is under the `int64` mode (`number`, `boolean`, `bigint`/`Long`/`number` for a 64-bit option, `string`, `Uint8Array`, the typed array, `Long[]`, `T[]`, the generated enum/struct/union class) and each initialised in the class body, so the hidden class is fixed at construction and every property keeps ONE V8 representation — no shared slot, whose generalisation to `Tagged` would allocate a HeapNumber per non-Smi double store (the bench's `aux_sensor` holds `3.875`). A scalar, string or typed-array slot starts at the option's default (a typed array at the module's shared empty `_E_<Type>`); a struct, union, wrapper-array, `Long[]` or blob slot is `null` unless it is `D`'s, so a fresh union builds `D` and nothing else. TypeScript has no destination-reuse path, so a **real** switch builds the selected reference option fresh and releases what the option left behind held: one emitted `__leave()` switch (arms per schema, emitted only when some option holds anything) puts an object slot back to `null`, a string to `""`, a typed array to its shared empty instance; a held option is never touched, and an object obtained earlier is never reset behind the caller's back. API: `static readonly <OPT>_ID`, `get which()`, the option getter (the held slot, else the option's default — a fresh object for an object kind — storing nothing), its setter (selects and stores the reference given; a Long-backed option takes `Long \| bigint \| number` and converts once, as a struct's Long member does; an fp32 setter drops captured NaN bytes), `has<Opt>()`, the public `<opt>Fp32Raw` getter/setter for an fp32 option (the option's getter name + `Fp32Raw`, with the private slot `_<opt>Fp32Raw`), `mutable<Opt>()` for struct, union and wrapper-array options (select-if-not-held: `if (this.__which !== N) { this.__leave(); this.__which = N; this._<o> = <default>; }`, then the slot; a native-array option is replaced through its setter), `clear()` (`D` at its default). No union is refused for its option names, and every member is a function of its own option's name alone (shape-based, never yield-until-free): an option spelled like one of the union's own members (`which`, `clear`, `serialize`, `isDefault`, `toJSON`, `constructor`, Object's) **or shaped like a member derived from another option** — ending with `Fp32Raw`, or `has`/`mutable` followed by nothing, an upper-case letter or a digit — takes the trailing underscore, so `has<Opt>()`, `mutable<Opt>()` and `<opt>Fp32Raw` keep their plain spelling whatever the siblings are (option `hasX` is `hasX_`, and option `x` keeps `hasX()` with or without it); the one derived member that can land on a fixed member, `has<Opt>()` of `own_property` (Object's `hasOwnProperty`), takes `__` (`hasOwnProperty__()`), which no getter (at most one trailing `_`) can end with. The injectivity proof is in `generators/typescript/reserved.go`; `TestTSUnionMembersAreShapeBased` generates every shape at once and each alone and requires identical, pairwise distinct spellings. The `_ID` constants share a second namespace with the class statics and are the option name upper-cased, so fold-unique. Encode: `serialize` is a `switch (this.__which)`, one arm per option, each the ordinary field writer (`emitMarshalAt`) over the held slot — `D` guarded (a struct/union `D` closed with `writeSequenceEnd`, a Long `D` with the `(low, high)` test), every other option `forced`: unguarded, the empty value as its empty payload, a compact array as count 0 (an fp array keeps its `fixlen_word`), a struct/union/wrapper-array option closed with `writeSequenceEndKeep`; `isDefault()` is `this.__which === <D> && (<D at its default>)`. Decode (flat visitor): a union's object scope carries its shape, and every store into it goes through the option's API, each behind the §7.3 gate its kind already has — a scalar through the setter after the width guard, an fp32 through the setter and then `<opt>Fp32Raw` for a NaN, a string/blob through the setter at the completion store (never in `fixlenBegin`, which is routed by id alone and only bounds; a zero-length payload is still delivered once, so it switches), a native array through the setter in `arrayBegin` behind the kind test and the count bound (`arrayBulk` then fills the register it kept; a `Long[]` option, whose setter copies, is assigned `[]` and read back through the getter), a struct/union option by `mutable<Opt>()` in its `sequenceBegin` arm and on every path below it, a wrapper-array option by assigning its fresh `[]` destination (§7.4 replace). An array of unions fills its gaps through `FramedSeq<T>(out, _MK_<T>, …)` — a factory per type, so the split `$defs` types fill with their own `D`. `toJSON()`/`fromJSON()` write and read `{"<option>": value}` (`fromJSON` tests a key with `Object.prototype.hasOwnProperty.call`, never `in`, so an option named after an `Object.prototype` member is not present in every object); `check_union.py` drives the harness in all three `int64` modes with `--int64-json string` (`number` with `--int64-safe`) and `--sizes 1` (the harness always drips one byte per feed), and `tests/conformance/typescript/union_api_check.ts` drives the accessors themselves. No corelib change. Measured against the product-type generator, same corelib (corelib-ts f6bc904, `tests/bench/run.sh --rows ts-bigint,ts-long,ts-number`, raw reads): Ir/op `ts-bigint` encode 585874 → 586274 (+0.07 %), decode 792391 → 792814 (+0.05 %); `ts-long` encode 579922 → 578482 (−0.25 %), decode 786566 → 786744 (+0.02 %); `ts-number` encode 595698 → 595538 (−0.03 %), decode 781915 → 782125 (+0.03 %) (the bench unions have scalar options only — fp32, boolean, u32 — so no `__leave()` and no `mutable<Opt>()` is reached there; the struct-, string- and array-option paths are proven by `check_union.py` and `union_api_check.ts`) | landed |
    | python | a `@dataclass` per union type with exactly two fields, `_which: int` (initialised to the `D` option's id) and `_value: object` (`D`'s default: the literal, or `field(default_factory=…)` for a struct/union/array `D`), under the same `@dataclass` options every generated class has, so `__eq__`/`__repr__` are the dataclass's and nothing is emitted for them. ONE value slot, not one per option: CPython stores every attribute as an object reference, so there is no representation to keep monomorphic and a slot per option would only add dataclass fields. API: `<OPT>_ID: ClassVar[int]` constants (`from typing import ClassVar`, which dataclasses needs to keep them out of the fields), the read-only property `which`, per option a property (the held `_value`, else the option's default — a fresh object for a struct, union or array option — storing nothing) with a setter that selects and stores the reference given, `has_<opt>()`, `mutable_<opt>()` for struct, union and array options (a Python list is edited in place; select-if-not-held: `if self._which != N: self._which = N; self._value = <default>`, then `return self._value`), and `clear()` (`D` at its default). Python has no destination-reuse path, so a real switch always builds the selected option fresh; an object obtained earlier is never reset behind the caller's back. A class has ONE namespace, so an option landing on the union's own members (`which`, `clear`, `serialize`, `encode`, `decode`, `decoder`, `to_jsonable`, `from_jsonable`, `MAX_SIZE`, `MAX_SIZE_LIMIT`) or on a builtin the class body evaluates while the class is defined (`property`, `classmethod` — the decorators; an option property of that name would rebind them for every later line of the body, and the module would fail at import) takes the trailing underscore, and so does an option shaped like a member another option derives (`has_<x>`, `mutable_<x>`, `<X>_ID`), whether or not that option exists: a derived member never ends with `_` and an escaped property always does, so properties, `has_`/`mutable_` methods and `_ID` constants are distinct by construction and no schema is refused. Encode: `serialize` is one `if/elif` over `_which`, one arm per option, each the ordinary field writer (`emitMarshalAt`, factored out of `emitMarshal`) over `_value` — `D` guarded, every other option `forced` (unguarded; an empty string/blob/compact array as its empty payload, an fp array keeping its `fixlen_word`; a struct/union option and a wrapper array closed with `write_sequence_end_keep`); `_is_default()` is `self._which == <D> and <D at its default>`. Decode, two paths. **A union whose subtree the table can carry** — every option a scalar, a `string`/`blob`, a native array the table admits (bounded, `count` ≤ 32), or a struct or union whose own subtree is bindable — is a **one-of destination table** (corelib-py#165): `bindableSubtree` admits the union's scope under the same rule as any scope, `bindScope` renders it as `Binding(closed=True, which_at=N)` with one row per leaf option and one `.sequence(id, child=…)` row per struct/union option, and the parent reaches it through `.sequence(id, child=…)`. The decoder writes the arriving option's id into `words[N]` behind the §7.3 tag test it already runs, so the last correctly-typed option wins (§7.4.1) and a mistyped or unknown option neither switches nor discards the held one. A **re-selected** option starts from its own default (§7.4.1): when a different option arrives, corelib-py replays a reset it precomputed over the option's whole subtree (corelib-py#167). The defaults come from the table: `default=<schema default>` on every scalar row inside an option's subtree whose default is not the all-zero pattern (a boolean as `1`, an enum/bitfield as its integer, an fp32 exactly as the schema writes it — the corelib rounds it through single precision), and `default_id=` on every union nested inside an option (the corelib resets its which slot to it and that option's storage to its defaults). Outside an option neither is emitted: the corelib ignores `default=` there, and an absent field must keep its slot at all ones. The reset starts every string/blob row at `""` and every array at count 0 — right for an option of those kinds, which §4.2 forbids a non-empty default, but wrong for a struct-option *member* that declares one — so `resetLosesDefault` keeps such a union on the visitor (a corelib-py limitation, not a spec rule). The which slot is seeded with `D` in the module-level prefill (`memoryview(_FILL_<C>).cast("Q")[N] = D`, nested unions included). The seed is **not** what makes absence decode correctly — every leaf arm of the scatter tests its own arrival and every struct/union arm only selects an option at its default, so a slot left at all ones would match no arm and leave the same default standing. It makes the slot state the value the corelib compares against: holding `D`, the first arrival of `D` continues the held option (§7.4) instead of counting as a switch and replaying the reset first — the same result, one reset saved. The scatter is emitted recursively, table by table: it reads the which slot FIRST and then only the held option's slots — a leaf arm `if _x == <id> and U[<count>] != _ABSENT: _u._which = <id>; _u._value = <slot>`, a struct/union arm `elif _x == <id>: _v = _u.mutable_<opt>()` followed by that option's own rows onto `_v` (and, for a nested union, its own which slot, under depth-suffixed locals `_u1`/`_x1`/`_v1` so an enclosing option's object is never clobbered). `mutable_<opt>()` is the held default object on the fresh message, else a new one at the option's default; a member the corelib reset reads as arrived at the default its row states, which is its value. A discarded option's slots are stale by design and never read. The public union API is unchanged — only the storage path is. A scope holding such a union is bindable whole, so its table closes and a message the table covers completely is table-only (no hook at all, so the decoder never calls `on_sequence_begin` for it). **A union the table cannot carry** — a wrapper-array or unbounded/>32 array option, at any depth of an option's subtree, or a struct-option member with a non-empty string/blob/array default — stays on the visitor, its scope open and so every scope holding it. A union as a wrapper-array element stays there too (per-index scopes, rule 1), and a union class decoded on its own builds no plan (its fields are its options, and the root is the visitor's own location). On the visitor path the union's object scope carries its shape and the switch sits only in the hooks that fire once per occurrence and only past the §7.3 gate `on_field` applies: the typed value hook (after the width check, `_u = <path>; _u._which = N; _u._value = value` — a scalar, string, blob or native array replaces the held value whole) and `on_sequence_begin` (`<path>.mutable_<opt>()` for a struct/union option, select-if-not-held; `<path>.<opt> = []` for a wrapper option, select plus the §7.4 replacement), never `on_field`/`on_schema_bound`/`on_array_begin`, which answer at the header. A path below an option names the union's one slot (`self._o.u._value.x`), made the option's by the sequence arm before anything inside it is delivered. An array of unions grows through `reserve_elem(out, id, <UnionType>, …)` — the class is the factory, so the split `$defs` types fill with their own `D`. `to_jsonable()`/`from_jsonable()` write and read `{"<option>": value}`. `check_union.py` and `tests/conformance/python/union_api_check.py` run on both engines. Corelib: corelib-py#165 (the which slot) and #167 (the option reset). Measured (`tests/bench/run.sh --rows python,python-native`, `vehicle_telemetry`, raw reads, one corelib-py build f37d1b3 with the native `.so` rebuilt, three generator states): product-type generator aa3609f (A0) → tagged unions with every union on the visitor (A1, 25ce2be) → leaf-option union on the one-of table (B, #614). `python-native` decode 432,801 → 444,959 → **432,933** (A1 +2.81 %, B **+0.03 %** vs A0, −2.70 % vs A1): the visitor path cost `aux_sensor` four Python-level calls per decode (`on_sequence_begin`, `on_field`, `on_float32`, `on_sequence_end`), and the one-of table takes all of it back. `python` decode 1,969,322 → 1,981,108 → 1,967,531 (A1 +0.60 %, B −0.09 % vs A0). Encode is untouched by the decode path: `python` 1,078,598 / 1,077,442 / 1,077,850, `python-native` 129,133 / 128,933 / 128,933 (all within 0.15 %). Binding every union (struct/union options, #614's second step) re-measured on one corelib-py build (0a7255a, `.so` rebuilt), raw Ir/op, 2519ff4 → this change: `python-native` decode 432,883 → 432,854, `python` decode 1,978,447 → 1,978,245, encodes 128,917 / 1,077,336 → 128,917 / 1,077,267 — a no-op, as expected: `vehicle_telemetry`'s one union is leaf-only and already bound | landed |
    | docs | not code: a `union` section per union type, rendered as "one of" — the note names the default option (`NamedType.DefaultOption()`, with its id, marked *implicit* when no site that uses the type writes `default_id`), that option's row carries a `default` badge, and the note states once that a held option other than the default is always written and that the last option received wins; a split `$defs` union renders one section per variant, titled `<name> (default <option>)` (every named type is titled by its dotted schema path), and a union field's Default column names the option its site holds (`<option> (id N)`, or `(id N, implicit)` when the site omits `default_id`); pinned by `generators/docs/backend_test.go` (`TestDocsUnionOneOf`, `TestDocsUnionImplicitDefault`); no conformance suite or bench row | landed |

---

### Dependency declarations in generated manifests

A manifest the generator emits names only what the generated code needs, and
names it as a **minimum** (`>=`), never as a fixed pin or a range that shuts out
newer majors: the versions in use are the consumer's choice, and keeping the
output working on newer ones is the generator's job. A floor is measured, not
assumed, and rises only when generated code starts to need more; for a corelib
it is the oldest release the conformance suite passes against. A language or
toolchain floor is the corelib's own, neither higher (it would shut users out for
nothing) nor lower (it could not work); `tests/conformance/versions` holds the
two together and runs generated projects on both ends of the range. Where the format
has no open minimum (Cargo's caret, Maven and Gradle plugin versions) the
declared number is read as the floor. A new release of a dependency is therefore
no reason to edit a template.

## 12. Testing & conformance strategy

A reimplementation is **conformant** when it reproduces these gates:

1. **The shared conformance file** — each corelib ships
   `assets/test_vectors.json` (authored by `corelib-c-cpp`). It has six
   top-level blocks, and every one of them has a driver in
   `tests/conformance/lib`. All eleven suites call every driver except
   `check_growth.py`, which runs in each suite whose target grows wrapper arrays
   (every suite but `c`):

   | block | rows | driver |
   | --- | --- | --- |
   | `vectors` | 131 positive vectors, two byte columns | `check_vectors_encode.py` (encode, byte-exact), `check_vectors_decode.py` (skip matrix, and `--typed` for the decoded values) |
   | `invalid_utf8` | 11 strings that are not UTF-8 | `check_invalid_utf8.py` |
   | `sequence_growth` | wrapper-array growth sequences | `check_growth.py` |
   | `header_limits` | 10 length/count words with no payload behind them | `check_header_limits.py` |
   | `header_limits_nested` | 8, the same inside open sequences | `check_header_limits.py` |
   | `boolean_tolerant` | §4.4 decode of every non-0 byte | `check_boolean_tolerant.py` |

   A conformant generator is checked against the vectors in **both** byte
   directions, against the decoded **values**, and against each side block.

   *Encode* (`tests/conformance/lib/check_vectors_encode.py`, one driver for all
   eleven backends): the generated encoder's output must be byte-identical to the
   file's **`serialized_sparse`** column. This is what guarantees cross-language
   interop. The driver derives, from each vector's `fields`, the message that op
   list is an instance of (`unsigned` to u64, `signed` to i64, `array` to a
   native array of its `element_type`, a `sequence` to a struct, or to a wrapper
   array when its last element carries the `element: true` marker), prints those
   messages with `--emit-schema` so the schema and the values fed to it cannot
   drift, and runs `<harness> encode <message>` for every vector it does not
   exclude. Each vector is either **checked** or **excluded by name or group in
   the driver, with a stated reason**; the run prints `checked`, `excluded` and
   a per-group breakdown, and fails when `checked + excluded != 131`, when
   `checked` falls below a floor, or when a required group (boolean, blob, id,
   every array kind, sequence, composite) has no byte-exact vector. Of the 131,
   52 are excluded as decode-only by design (groups `skip` and `skip/matrix`:
   fields a decoder must skip, which no schema-driven encoder emits) and 2 as
   written out of ascending id order (the C vectorgen writes ops in call order; a
   generated encoder writes a message's fields by ascending id), so **77 are
   byte-compared**. `--max-id` drops the two ids a 16-bit descriptor profile
   cannot declare (C: 75), and `--int64-safe` the vectors carrying a 64-bit value
   above 2^53-1 on a TypeScript `int64: number` build (67), each named in the
   output. `id_max` and `id_max_32bit` carry the value 0, so they are
   encoded from a field declared `default: 1` and compared with the dense
   `serialized` column. An infinite float goes in through the spelling each
   harness's JSON reader takes (`--inf-json`: `inf`, `Infinity`, the bare token,
   or the overflowing literal `1e999`); the Go and Rust harnesses, which had
   none, accept the strings `"inf"` / `"-inf"`, and the C# harness the named
   floating-point literals. Config variants that generate different encode code
   run the same driver: cpp over each corelib and storage mode, Rust std and
   no_std, TypeScript per `int64` mode, Python on both engines.

   *Decode* (`tests/conformance/lib/check_vectors_decode.py`, one driver for all
   eleven backends): the **`serialized`** (dense) column is what a decoder
   actually receives, and **every** one of the 131 vectors is fed through the
   generated `decode` path. The message they decode into, `vecskip`, is printed
   by that same driver (`--emit-schema`, so the schema and the expectations
   asserted against it cannot drift) and declares `u64` on the ids the vectors
   put their unsigned **anchors** on — and nothing else. Every other field on the
   wire is therefore either an **unknown id**, or a declared id carrying a
   **different wire type**, and both must be skipped (§5, §9.1, MESSAGE_SPEC
   §7.3) with the anchor behind the skip still decoding to its exact value.

   That second case is why this reaches past the file's own scenarios: a
   generator emits only well-typed messages, so a §7.3 mismatch cannot appear in
   any vector's `fields`, yet the schema-aware harness meets one on every backend
   from real bytes without a hand-built fixture. And group `skip/matrix` is the
   full wire-type cross product — every skippable construct skipped directly
   behind every other — so a skip that mis-computes its length by a byte is
   caught at the anchor instead of passing silently.

   Two knobs, both narrow. `--mode` selects the decode surface, and **every**
   backend runs both (generator#456): `decode` is the one-shot, whole-buffer
   entry point, and `streamdecode` drips the same bytes **one byte per feed**
   through that backend's incremental decoder, making every position inside every
   skipped payload a suspend/resume boundary. The two are different code — a
   one-shot decode never suspends, so nothing in it has to carry parse state
   across a boundary, whereas the chunked path has to resume mid-varint,
   mid-payload, mid-array-element and mid-sequence — and inside a *skipped* field
   that is where a resync bug hides: the skip's own length computation and its
   progress counter both have to survive the boundary, and the anchor behind the
   skip is the only thing that notices when they don't. Both surfaces are checked
   against **identical** expectations, so any difference between them is the
   finding. The per-language chunk checks that exist beside this
   (`streaming_check.rs`, zig's chunk-invariance probe, the TypeScript
   six-chunk-size comparison, Kotlin's `stream` mode) run against their own
   hand-built fixtures and none of them puts a skipped field of every wire type
   at a boundary. `tests/matrix/streamdecode_test.go` pins the mode into every
   registered backend's project harness, so a new target cannot land without it.
   `--max-id` lowers the
   declared-id ceiling for a target whose descriptor profile cannot hold the
   largest anchor (C's default 16-bit `SOFAB_OBJECT_DESCR_PROFILE`); lowering it
   drops no vector, the id merely joins those being skipped. The driver runs the
   whole file, treats a non-zero-exiting harness as a **failure** rather than a
   skipped case, and prints its vector count — for the same reason
   the encode driver asserts that checked plus excluded equals the file's total and enforces a floor and required groups, the decode driver asserts `checked == len(vectors)`, and the upstream C harness
   stopped silently truncating an over-long `skip_ids`: a driver that quietly
   narrows what it selects passes while testing less than it claims.

   *Typed decode* (`check_vectors_decode.py --typed`, generator#651): the skip
   matrix reads `u64` and nothing else, so on its own it never asserts a signed,
   float, string, blob, array or sequence value. This half feeds the same dense
   bytes into the message the encode driver derives from each vector (`venc<N>`,
   printed by `check_vectors_encode.py --emit-schema`, so **one schema serves both
   directions**) and compares the harness's JSON with the vector's `fields` as
   data, by the vector's types: 64-bit integers in either spelling, floats by
   value (an fp32 by its single-precision bits, NaN equal to NaN, signed zero
   kept, infinities through whichever spelling the harness uses --
   `harness_dialect.loads_out`), blobs and `u8` arrays as an array or base64, a
   struct by the keys the vector sets. A vector whose ops are not in ascending id
   order has no byte-exact encode but is a valid decode input, so it is compared
   here; every vector with a message is either compared or named in the excluded
   list. The run prints `compared + excluded = 131` and a per-group breakdown and
   fails when a required group has no compared vector (79 are compared; the
   `skip` and `skip/matrix` groups carry fields no message declares and stay with
   the skip matrix). It runs on both decode surfaces in every suite, with the same
   `--max-id` and `--int64-safe` as the other half.

   *Header ceilings* (`check_header_limits.py`, generator#651): the
   `header_limits` and `header_limits_nested` blocks hold bytes that declare a
   length or a count and then end. The ceiling is decided at that word, before any
   payload exists, and answers with its own category (`LimitExceeded` for a
   receiver cap, `INVALID` for a schema `maxlen`), terminally, never INCOMPLETE;
   every rejection is paired with an in-cap control that must stay INCOMPLETE, and
   the nested rows repeat each case inside one or two open sequence frames. The
   driver prints one message per distinct `(kind, schema-bounded, frames)` shape
   and the `max_dyn_*` caps the rows name (`--emit-limits`), so a suite builds one
   project for the whole table. A row whose `requires` names a capability the
   target lacks is **skipped by name and counted** (`--without receiver_caps`):
   the footprint profiles (C, C++ over c-cpp, Rust over rs-no-std) have no
   receiver caps and still run the schema-bounded rows. The category channel is a
   status verb or a pair of patterns, as in `check_refusal_category.py`, and
   terminality is asserted through the `[finish=X]` / `[refeed=X]` markers the
   chunked verb prints (the contract of `check_terminal_refusal.py`); a row with
   `chunks` is dripped a byte at a time on the chunked surface, which cuts the
   length varint itself.

   *Invalid UTF-8* (`check_invalid_utf8.py`, generator#651): every `invalid_utf8`
   row's `serialized_hex` is decoded into a `string` at id 0 and must answer
   INVALID. On the targets whose string is a byte container (C, C++, Go, Zig) the
   row's `string_hex` is also handed to the encoder, which must refuse it, and a
   valid multi-byte control in the same spelling must still encode to exactly the
   expected bytes. The check-ON configuration is what the rows need, so the
   footprint targets (C, C++ over c-cpp, which default `SOFAB_STRICT_UTF8` off per
   CORELIB_PLAN §6.4.2) build this project strict. The harnesses that cannot carry
   such a string in JSON text take it as raw bytes (C, C++, Zig) or, where the
   JSON decoder replaces them (Go), as `\xNN` escapes.

   *UTF-8 positions* (`check_utf8_positions.py`, generator#652): the two drivers
   above reach one string, the top-level one. Generated code renders the
   validation call once per scope (Go one `UTF8Valid` site per message, Zig one
   `_takeStr` per string arm), so a scope that forgets it is invisible to them.
   This driver reads `example.yaml` and asserts INVALID (`ff ff`, and `e2 82`
   which only fails at payload completion) plus a valid-bytes control at every
   string position: a wrapper-array element (first, and after a gap), a nested
   struct, a struct that also holds an array, a union option, a union inside a
   wrapper array, and a map key. Both decode surfaces run it. Its encode half
   byte-compares the encoding of a string with a 2-, 3- and two 4-byte characters
   (U+10FFFF is `F4 8F BF BF`) at every position, which fails for a UTF-16 target
   that emits CESU-8, and decodes it back. On the Unicode-string targets (Java,
   Kotlin, C#, TypeScript, Dart, Python) it also encodes a lone high surrogate, a
   lone low surrogate, a trailing high surrogate and a reversed pair and requires
   a refusal with the invalid-argument category and no output bytes (§6.4.1).
   C# runs that half as its own program (`SurrogateCheck.cs`) because
   System.Text.Json rejects a lone-surrogate escape before the corelib is
   reached, so a JSON-driven row would pass whatever the encoder did.
   Byte-container targets get their encode refusal from the `invalid_utf8` table;
   a Rust `String` cannot hold either input.

   *Growth* (`tests/conformance/lib/check_growth.py`): the `sequence_growth`
   block, CORELIB_PLAN §7.2 item 8, the shape-B allocation of §9.5.
   A wrapper array carries no element count, so its length is *highest present id
   + 1* and the container **grows** as elements arrive; two ports that grow
   differently emit **identical bytes**, which is why these cases are a delivery
   sequence of element ids rather than a byte string and why no vector can reach
   them. The driver builds the message from `deliver`, decodes it, and asserts
   only what the block says to assert — the **outcome** and the **container
   length**, no allocator instrumentation, which is what keeps the cases portable
   across eleven languages.

   It runs **per backend, not only for Rust** (generator#449). Rust is the case
   that has nowhere else to go: under the §8 rule only `PayloadAcc` moved into
   `corelib-rs` (corelib-rs#87), so that library owns no wrapper-array container
   and a test placed there would assert its own logic. But the *element-index
   check* — "bound the index before the container grows" — is generated code in
   **every** backend, so no corelib test can make it fail anywhere; this driver
   is the only place it is reachable.

   Indices are cap-relative (`id_from_cap`, `length_from_cap`) because §6.2.1
   fixes no family-wide `max_dyn_array_count`, so each leg passes `--cap` matching
   the number it generated with. Rust runs it on `rs` and on `rs-static`: the
   wrapper array there is unbounded, so it keeps a growable `Vec` under either
   storage and is governed by the receiver caps, but the two emit different arms.
   Statically bounded profiles — C, C++ `corelib: c-cpp` and `cpp-static`, Rust
   `no_std` — are
   capacity-bound by construction, never grow, and are excluded by the block's own
   `requires: ["dynamic_arrays"]`: an unsatisfied tag means **skip**, never
   reject, so those legs simply do not call the driver. One expectation is
   deliberately *not* asserted and said so out loud rather than counted as passed:
   `max_length` asks how far a container grew **before** a rejection, and a
   fallible decode returns an error rather than a partial container, so the JSON
   harness has no surface on which it is observable.

   *Repeated field id* (`tests/conformance/lib/check_repeated_id.py`):
   MESSAGE_SPEC §7.4 — the last occurrence wins per field id, and what that means
   depends on what the field is: a re-opened **sequence** continues its scope, so
   struct members merge and unrecurring children are retained (a union continues
   only its held option, and another option replaces it — §7.4.1), while an
   **array wrapper** *is* the value of its field and a later occurrence replaces it
   whole (generator#523). Like `check_growth.py` this builds its own message, and
   for a stronger reason than "no vector carries it": §7.4 opens by saying such an
   encoding is not well formed and that producers MUST NOT emit it, so **no encoder
   in the family will ever produce these bytes** and the case exists only for a
   decoder. The driver forges them out of varint headers (§4.3/§4.6/§4.7/§4.9) and
   drives `decode` plus `streamdecode` at several splits — the chunked path
   because every fix here is a destructive reset whose safety rests on the header
   hook firing exactly once per occurrence, which no shared-vector driver can
   probe.

   One schema covers every array position a repeated id means something different
   at — leaf native array, leaf value element, native row, wrapper row,
   `array<array<array<u32>>>`, and the struct element that must merge — and both
   halves run together deliberately: the failure mode of fixing replacement is
   breaking the merge. Every array is schema-bounded, so this is **not** gated on
   `dynamic_arrays` the way `sequence_growth` is; replacement is semantics rather
   than storage, and it runs on all four rust legs, all four cpp legs and both
   python engines for exactly that reason. Before it existed the family's only
   §7.4 guard was rust's own, and the family had drifted behind it: five of eleven
   backends merged a wrapper row, four of them found by this driver's first run.
   The schema also carries a union field `uni`, and two more cases check that a
   re-opened union continuing the same struct option merges and one carrying
   another option replaces it (§7.4.1), compared strictly at the union level: the
   decoded union must hold exactly the one expected option. They run in every
   suite.

   *Message-size ceiling* (`tests/conformance/lib/check_max_message_size.py`,
   generator#637): §9.6's two buffer shapes differ only above the ceiling, and no
   other driver ever set `max_message_size`, so a backend that sized its one-shot
   `encode()` from the imposed ceiling (Java and C# did) passed every suite. The
   driver prints a schema with an unbounded string, blob and native array, builds
   the wire for each itself (one field), and encodes sizes below, at and well
   above the ceiling through the harness `encode` verb — at the default 4096 and at
   an explicit 64 — requiring success, the exact bytes and a round trip. The
   generate-time half runs on every target: a bounded schema over an explicit key
   fails generation. The fixed-storage targets (c, cpp `corelib: c-cpp`, rust
   `no_std`) have no unbounded encode, so there it asserts only that half plus the
   generate-time rejection of an unbounded field.

   *Multi-drain encode* (`tests/conformance/lib/check_stream_encode.py`,
   generator#653): §9.2's streaming encode and §9.6's scratch-plus-sink one-shot
   `encode()` only prove anything once the scratch fills more than once, and every
   other fixture encodes to a few hundred bytes, below the 512-byte scratch, so a
   sink bug (wrong slice bounds, a buffer reused before it was copied, a lost tail
   at `flush`) passed every suite. The driver prints a schema (`--emit-schema`: an
   unbounded string, blob, u32 native array, fp64 native array, wrapper array of
   strings and a struct holding a large blob, so a frame spans drains;
   `--emit-bounded-schema` is the same message with large `maxlen`/`count` for the
   fixed-storage targets), builds the 45 423-byte wire itself and requires at least
   8 KiB. Every suite runs the one-shot `encode` against those bytes, then the
   harness `streamencode <Message> <window>` verb at windows 0, 1, 7, 511, 512 and
   513 (window 0 is the generated one-shot or streaming method with its own
   scratch; any other window is a sink buffer of that size, raised to the corelib's
   `MIN_OUTPUT_BUFFER`, driven through `encodeTo` where the backend has one and
   through `serialize` where it does not), each of which must equal the one-shot
   bytes and decode back as data. c, cpp (both corelibs) and rust (`no_std`
   profiles) run the bounded variant; rust and cpp also run the unbounded schema
   on their dynamic profile. `tests/matrix/streamencode_test.go` pins the quoted
   `"streamencode"` dispatch arm (the usage line does not count) into every
   registered backend's harness.

   *Tagged unions* (`tests/conformance/lib/check_union.py`, generator#608): a
   union holds exactly one option (MESSAGE_SPEC §4.2, §7.4.1; §11 *Tagged
   unions*). The driver prints its whole document (`--emit-schema`: a `$defs`
   union `Pick` used at three sites with two `default_id`s, so the split types
   run; union `D`s of every kind — struct, leaf, union, compact array, wrapper
   array; a union element two array levels down; 64-bit options), forges its
   wire images with its own builders, and checks those builders against
   hand-written hex (`--self-test`, which every run repeats). *Encode* cases put
   JSON in and compare the exact wire — `D` omitted at its default, every other
   option forced even at its own default, `end_keep` on a non-`D` sequence
   option, gaps in arrays of unions — and then decode that wire one-shot and
   streamed. *Decode* cases forge several children in one frame, re-opened and
   empty frames, a §7.3 mistype at a union option id (wire type, string/blob and
   fp32/fp64 subtype, array kind), an unknown id, and a switch followed by a
   payload split across feeds, where a non-idempotent switch would wipe earlier
   chunks. The whole decoded message is compared, strictly at every union level
   (exactly one member), tolerantly below it. `--int64-json number|string` names
   the harness's 64-bit input dialect (TypeScript reads `string`, everything else
   `number`), `--int64-safe` swaps the three values above 2^53 for a JS-`number`
   int64, and `--known-gap CASE=REASON` reports a case under KNOWN GAP instead of
   failing on it (and says so when it starts passing). It is wired into a
   language's run.sh by that language's #608 milestone, for every configuration
   the script builds.

   *Nested defaults* (`tests/conformance/lib/check_defaults.py`, generator#609):
   a default declared inside a struct — one and two levels down, and inside a
   struct array's element — is what absence means (MESSAGE_SPEC §2/§5.1). The
   driver asserts wire facts and takes every expectation from its OWN schema: a
   fresh message (`{}`) and the decoded empty input both encode to zero bytes,
   the empty input decodes to the declared defaults, `[default, x]` round-trips,
   and an explicit zero where the default is not zero is written and comes back
   as 0, as an exact byte string. Every leaf kind with a default is declared (fp32,
   fp64, enum, bitfield, blob, boolean, u64 max, i64 min; fp64, enum and blob again
   nested): a message with EVERY field explicitly at its default must encode to zero
   bytes (the case that catches a wrong default literal, which `{}` cannot, because
   a fresh object may be seeded from the same wrong literal), and one value next to
   each default encodes to the bytes the driver spells out from MESSAGE_SPEC §4.
   64-bit values go in per `harness_dialect.py` (`--int64-json`), and TypeScript
   runs under bigint, long and number (`--int64-safe` leaves the 64-bit fields out).
   It exists because every earlier check was self-referential: the
   round-trip baseline is `{}` encoded and decoded by the backend under test, and
   `check_nondefault.py` only compares the fixture against that baseline, so a
   backend wrong the same way on both sides passed — Go left nested defaults at
   the zero value while `example.yaml` declared `nestedint: 255` the whole time.
   Wired into all eleven suites, on all four rust and cpp legs and both python
   engines; on its first run only Go failed, on all three symptoms.

   *Float default by bit pattern* (`tests/conformance/lib/check_float_default.py`,
   generator#636): CORELIB_PLAN §4.6 makes floats round-trip bit-for-bit, so a
   float is compared with its default by **bit pattern**, not by IEEE `==`:
   `-0.0` is a value next to a default of `+0.0` and is written, `+0.0` at a zero
   default is omitted, and a non-zero default is omitted only for its exact bits.
   An IEEE `!=` in a generated encoder drops the field (`-0.0 == 0.0`) and the
   decoder hands back `+0.0`. Every expectation is a **wire byte literal** spelled
   out from MESSAGE_SPEC §4 (`{"f":-0.0,"d":-0.0}` is
   `02 20 00 00 00 80 0a 41 00 00 00 00 00 00 00 80`), never a decoded JSON value,
   because JavaScript prints `-0` as `0` and a JSON comparison cannot see the sign.
   The driver prints its own schema (`--emit-schema`: fp32/fp64 at default 0 and
   at 1.5, plus an fp32 array defaulting to `[0.0, 1.5]`) so no suite carries a
   copy. A per-backend `KNOWN_GAP` table (`--backend KEY`) lists the cells that
   fail today: a listed case that fails is reported as a known gap and the run
   stays green, a listed case that passes fails the run, so each backend fix
   removes its own entry and the table is empty when the last one lands. C
   already compares bytes and has no entry. It is wired into all eleven suites on
   every leg that generates different code: both cpp configs (`cpp` and `c-cpp`),
   the rust and rs-no-std legs, both python engines and each TypeScript int64 mode.

   The native backends compare a float SCALAR with its default as an integer:
   C++ `std::bit_cast<std::uint32_t/uint64_t>(x) != 0x<bits>` (the header then
   includes `<bit>`, so generated C++ is C++20), Rust `x.to_bits() != 0x<bits>`,
   Zig `@as(u32/u64, @bitCast(x)) != 0x<bits>`; the managed backends compare the
   raw bits: Go `math.Float32bits/Float64bits(x) != 0x<bits>`,
   Java `java.lang.Float.floatToRawIntBits` / `java.lang.Double.doubleToRawLongBits`,
   Kotlin `x.toRawBits()`, C# `BitConverter.SingleToInt32Bits` / `DoubleToInt64Bits`
   (a signed decimal literal in those three). The generator computes the
   default's bits (zero default: `0`) from the same literal the member is
   initialised with, and the omission test in `serialize` and the equality /
   `isDefault` helper share the one expression. The integer form needs no FPU
   compare, so footprint targets without one drop the soft-float routine behind
   it. The three backends whose float is a double with no integer view (TypeScript
   in all int64 modes, Python in both engines, Dart) only need the sign of a ZERO
   told apart, so a non-zero default keeps its plain `!=` and a zero default adds a
   sign read that runs only when the value is a zero: TypeScript `x !== 0 || 1 / x < 0`
   (`Object.is` measured +0.7% encode Ir on the bench row), Python
   `x != 0.0 or math.copysign(1.0, x) < 0.0` (a `-0.0` default is emitted as
   `-0.0`), Dart `x != 0.0 || x.isNegative`. Scalars are compared by bit pattern in
   every generated backend. Float ARRAYS are compared by bit pattern too, through a
   corelib helper that is called, never emitted per field (a static helper
   belongs in the corelib): C++ (`cpp` and `c-cpp`, both storage modes) calls
   `sofab::bitsEqual(field, std::initializer_list<float|double>{...})` (corelib-cpp
   `bits_equal.hpp`, corelib-c-cpp `floats.hpp`) with the default passed as a typed
   list; Rust calls `sofab::float_bits::bits_equal` (corelib-rs) and
   `sofab::floats::bits_equal_f32` / `bits_equal_f64` (rs-no-std); Zig calls
   `sofab.floats.bitsEqual(T, a, b)` in both the write guard and `isDefault`; C#
   calls `sofab.FloatBits.BitsEqual(float[] / double[], default)` (`ReadOnlySpan`
   overloads) in both the `Serialize` omission guard and `IsDefault`; Python holds
   each float array default in a corelib-py `FloatArrayDefault`, a module-level
   `_<Type>__Def__<field>` constant built once after its class, and calls its
   `matches(field)` in the write guard and in `_is_default` (the corelib decides
   per default how: the plain list `==` where it has no zero and no NaN, one sign
   read per zero after the lists compare equal, the element rule for a NaN; under
   the native engine one C loop over the bit patterns); the field's default list
   is a copy of that constant's values (`[*_X.values]`), so a field at its default
   holds the very float objects it is compared against, and a `-0.0` inside an
   array default keeps its sign. Measured against the plain `==` it replaced
   (median ns, 1 to 256 elements, both widths, equal / first / last / length):
   native engine 0.02x to 0.58x on every cell; pure engine 0.05x to 0.9x from 16
   elements on and 1.05x to 1.75x below, the one Python call the bit semantics
   cannot avoid there; TypeScript
   hoists each default into a module-level typed constant (`const _DEF_<n> = new
   Float32Array([...])` / `Float64Array`) and calls corelib-ts's
   `fp32ArrayBitsEqual` / `fp64ArrayBitsEqual(field, _DEF_<n>)` in both the omission
   guard and `isDefault` in all three int64 modes (one function per element type,
   so every call site stays monomorphic); Dart holds each
   default in a corelib `sofab.Float32ArrayDefault` / `Float64ArrayDefault`
   (`static final`, the field filled from its `list`) and calls
   `matches(x.storage, x.length)`, which runs one `!=` loop split at the default's
   first zero index (that element is read once and its sign tested there; further
   zeros and a NaN default are settled out of line). Go compares by bit pattern in both the
   omission guard and `isDefault`, an integer array keeping `slices.Equal`: a
   default of up to 16 elements through a generated function of its own
   (`_<Type>__<Field>IsDefault(a)`: the length, then one statement per element
   against a bit-pattern constant), a longer one through corelib-go's
   `sofab.BitsEqual` against a package-level `_<Type>__<Field>Default`.
   **This is the measured section 8 override of the static-helper rule** (maxspeed
   instructions per call, Callgrind, 1 to 256 elements, float32 and float64, equal
   / first-element mismatch / last-element mismatch / length mismatch):
   `sofab.BitsEqual(m.A, []float32{...})` cost 0.2x to 2.7x the instructions of the
   `slices.Equal` it replaced, and up to 2.9x its time, on the short defaults (a
   non-leaf call, a loop the compiler does not unroll, and the default literal
   rebuilt on the stack per call, even for a length mismatch); the function costs
   0.09x to 0.99x of it in instructions on every cell, and the Serialize guard
   is level with it. The terms are separate statements because the same terms
   joined by `&&` or `||` are materialised as bools with a bounds check per
   element and cannot leave at the first mismatch; the slice is a parameter
   because read through `m.A` its header is reloaded before every element; a
   one-element default is a single `return` because several returns leave a
   bool behind once inlined. Java and Kotlin compare an array's elements by bits
   already. No float-array cell is left in `KNOWN_GAP`.

   *Measured cost of the bit-pattern array compare* (#636 follow-up). Every
   backend that changed was re-measured on its generated omission test against
   the IEEE compare it replaced (generator `d798976`): fp32 and fp64, 1 to 256
   elements, equal / first element differs / last differs / length differs;
   instructions per call with Callgrind where the code is ahead-of-time compiled,
   interleaved median ns elsewhere. New ÷ old:

   | backend | result |
   |---|---|
   | C++ corelib-cpp, c-cpp dyn | 0.02x-0.22x Ir |
   | C++ c-cpp static (footprint) | Ir 1.02x at most; ns up to +1.5 ns at N <= 4 with fewer instructions |
   | Rust rs, rs-no-std dyn | 0.06x-0.80x Ir |
   | Rust rs-no-std static (footprint) | fp64 from 8 elements 1.26x-1.55x Ir: SSE2 has no 64-bit integer compare, and closing it needs an unsafe u32 view the crate forbids or flash this profile does not spend |
   | Zig | 0.13x-1.00x Ir |
   | Go | 85 of 88 cells better (0.11x-1.0x); one- and two-element length/first cases +1 to +6 Ir |
   | C#, TypeScript | 0.12x-0.46x and 0.02x-1.01x ns |
   | Dart | 1.00x-1.17x Ir: +14 Ir on equal/last for short arrays with a zero in the default (a sign test there costs at least +8); 1.04x at most from 16 elements |
   | Python native / pure | 0.02x-0.58x on every cell / 1.05x-1.75x below 16 elements (one Python call; even an inline `copysign` is 1.44x) |

   The footprint rows follow the profile rule: flash over instructions per
   operation, no unsafe.

   *Chunk invariance* (`tests/conformance/lib/check_chunk_invariance.py`):
   CORELIB_PLAN §5.2 makes the decode outcome computable at *any* byte boundary,
   §6.0 borrows a fed chunk only for the duration of `feed`, and §5.2.3 fixes the
   verdict precedence — together, one property: **the verdict and the decoded
   value must not depend on where the chunks were cut** (generator#413). A resume
   bug — a half-read varint, a payload accumulator that is not carried, a scope
   stack that unwinds one level too far — is invisible until the split lands in
   the wrong place, and the one-shot `decode` path never suspends at all.

   The driver re-feeds the fixtures the suite **already built** for its negative
   cases at six splits (1, 2, 3, 5, 16, whole) and requires the verdict *and* the
   decoded value to be identical at every one. The reference is the whole-buffer
   feed through the **same** streaming API, not the one-shot verb: Java's and C#'s
   `decode`/`Decode` is the documented back-compat *best-effort* surface, which
   hands back a half-filled object for a truncated message where
   `Decoder.finish()` rejects it, so comparing those two would report that
   contract difference on every truncation fixture as a chunking bug. `--oneshot`
   adds the cross-check where `decode` *is* fallible (python, dart). Loud, as the
   other drivers are: a missing fixture fails rather than shrinking the table,
   `--expect` pins the count, and a table that does not straddle accept/reject is
   rejected as no evidence at all.

   It runs in all eleven suites, in every cpp profile, every rust label, every
   typescript `int64` mode and both python engines (generator#648). `streamdecode`
   takes the chunk size as its optional third argument in every generated harness
   (default 1, `0` = the whole message in one feed), and
   `tests/matrix/streamdecode_test.go` pins the exact parse each backend emits.
   The weaker per-language legs it replaced — `go`'s verdict-only table over one
   split — are gone; what the driver cannot reach stays: the in-memory value
   checks that bypass JSON (`streaming_check.*`, zig's chunk probe, the
   TypeScript `stream_check.ts`), the truncation sweeps, the 40-deep skip and the
   ownership checks. Its fixtures are the suite's own, and none of them is an
   enum or bitfield array carrying an over-width element, which is why the
   declared-width driver replays its own table rather than handing fixtures here:
   this driver was built for accepting shapes, and the width rule's rejecting rows
   have to hold in all eleven.

   *Fixlen-array subtype* (`tests/conformance/lib/check_fixlen_array_subtype.py`):
   CORELIB_PLAN §4.8.1 fixes the fixlen-array decode order in five steps, and the
   order of the middle three is **normative** (generator#411). Step 3 — a subtype
   that is neither `fp32` nor `fp64`, i.e. a `string`, a `blob` or a reserved
   `0x4`–`0x7`, is **INVALID** *before any schema is consulted* — is a **format**
   verdict: §4.8 admits no fixlen array of `string` or `blob`, so no schema could
   have declared one and the bytes are malformed whatever follows. Step 4 — a
   fixed-width subtype that merely **contradicts** the declared element type — is
   a **schema** mismatch and MESSAGE_SPEC §7.3 **skips** it, with the schema
   `count` deliberately not applied. Routing step 3 into that skip would accept a
   construct the format does not have.

   Nothing in generated code can notice if a corelib does: the `fixlen_word` never
   reaches the backend, whose array arm reduces to "is this the element kind I
   declared? no → return", so a forwarded string-subtype header is skipped in
   silence. Seven suites carried a `generator#259` block covering steps 4 and 5,
   all seven hard-coding the same bytes against the same field; step 3 was in none
   of them, and `c`, `cpp`, `python` and `typescript` had no block at all. The
   eleven-row table this driver runs walks all three steps and straddles the
   accept/reject boundary in both directions on the *same* question: six bad
   subtypes are `INVALID` (step 3), three `fp64` arrays at the `fp32` id are
   **skipped** with the field still at its default (step 4), one well-typed `fp32`
   array over the declared `count` is `INVALID` (step 5), and one well-formed
   `fp32` array is **read back**. A decoder that rejects every fixlen array, one
   that accepts every subtype, one that never applies the bound and one that skips
   the field it should have read each fail a different row. Every payload is
   complete, so truncation can never explain a rejection.

   The ordering itself is carried by one pair: the *same* over-count is accepted
   under an `fp64` subtype and rejected under an `fp32` one, so a decoder that
   reaches for the schema `count` before it has decided the subtype fails one of
   them whichever way it leans. (The over-count `string` row does **not** show
   that on its own — a count-first decoder answers `INVALID` there too; what it
   shows is that the bound cannot *mask* the subtype verdict.) A matched pair on
   an **undeclared** id is the row no schema can explain at all.

   The whole table runs on both decode surfaces, `decode` and `streamdecode`.
   Several corelibs reach the `fixlen_word` from two independent arms —
   corelib-dart decides it in `_fixArray` for a whole-buffer decode and again in
   `_onArrFixWord` for the chunked one — so a one-shot-only driver stays green
   with the streaming copy mutated, which was measured.

   Two deliberate departures from its peers. It **reads** the suite's schema
   instead of printing one — the field's id becomes the header varint, its element
   count and default become the controls' expectations — which buys the same
   anti-drift property that `--emit-schema` buys elsewhere without the generate
   and build a twelfth message would cost every suite (four extra Cargo builds in
   `rust`, four in `cpp`, a Maven and a Gradle cycle in `java` and `kotlin`), and
   it fits a rule decided *before any schema is consulted* better than an own
   schema would. And the **category** assertion takes whichever of two shapes a
   harness has: `--status-verb` for a verb that prints `INVALID` on line 1,
   `--invalid-pattern` for one that names the category in its error text. It is
   not decoration — under a corelib mutated to skip instead of reject, `zig` and
   `rust` still *fail* the decode, just as `INCOMPLETE`, and only the category
   assertion sees that; a harness that answered `INCOMPLETE` to every step-3 row
   was measured to satisfy the exit-status leg on every row and to fail instantly
   under either flag. The `c` harness therefore grew the same `status` verb its
   C++ sibling already had (`generators/c/project.go`, printing
   `INVALID`/`INCOMPLETE`/`LIMIT_EXCEEDED`/`COMPLETE` on line 1 and always exiting
   0). The `corelib: c-cpp` C++ leg now names the category too: its harness
   derives it from the wrapper `Result` predicates and has the same `status`
   verb, so every variant asserts `INVALID` for the nested-row over-count (§7.1
   above). The `c` suite reaches the same C corelib through the C API, which
   separates `SOFAB_RET_E_INVALID_MSG` from `SOFAB_RET_INCOMPLETE`.

   Values are compared as JSON **numbers**, not greps: the same skipped field
   prints `[0,-1.5,3.25]`, `[0.0,-1.5,3.25]` and `[0, -1.5, 3.25]` across the
   eleven backends, and eleven hand-tuned patterns are eleven things to rot.


   *Skipped-string UTF-8* (`tests/conformance/lib/check_skipped_string_utf8.py`):
   CORELIB_PLAN §6.4.5 is one sentence — validation runs only where a `string` is
   **materialized**, never on a skip, in any mode — and §6.4.4 fixes when it runs
   when it does: at **payload completion**, so a chunk boundary cannot change the
   verdict. That draws a line with two sides, and a suite that walks only one of
   them is worse than no suite at all (generator#417): a backend that validates
   too eagerly passes the declared half and fails the skipped one, a backend that
   never validates passes the skipped half and fails the declared one, and neither
   failure is visible from the other side. So both halves are asserted on the
   **same bytes**: a declared `somestring` carrying them is `INVALID`, and the
   same payload at a position the decoder steps over decodes `COMPLETE` with every
   declared field still at its default.

   The pair was pinned in three suites before this driver (`go`, `dart`, `kotlin`),
   hand-rolled three different ways with three different undeclared ids, each
   discarding the decoded object and reading only the exit status, none of them on
   the chunked surface; `typescript` had the declared half alone, and `c`, `cpp`,
   `csharp`, `java`, `python`, `rust` and `zig` had neither. All eleven suites call
   the driver now and the three hand-rolled blocks are gone — leaving three copies
   of one concern standing beside the driver written to replace them would have
   been the §12 duplication this section exists to forbid, in a sharper form than
   before. The `invalid_utf8` shared-vector block
   does not close it — it is read only by the corelibs' own test suites
   (`grep -rn invalid_utf8 tests/conformance/` is empty), and it exercises the
   corelib's validator, not generated code's decision about which fields are read,
   which is where the #257/#258 destination guard lives.

   Nine rows. Four `INVALID` rows are four *kinds* of invalidity rather than four
   spellings of one: `ff` (a byte no sequence may contain anywhere), `c3 28` (a
   legal lead with an illegal continuation), `e2 82` (a sequence that runs out at
   payload completion — the §6.4.4 row, which a byte-at-a-time validator calls
   fine) and `c0 af` (an overlong `/`, well-formed byte by byte and still
   forbidden). Every payload is **complete**, so truncation can never explain a
   rejection. Four skip rows are four reasons to skip, in increasing sharpness: an
   **undeclared id**, where a decoder has nothing to validate into; a **`blob`
   subtype on the id that does declare a string** — not a UTF-8 row and not claimed
   as one, since no decoder validates a blob payload, but a §7.3 skip at a *live
   destination*, the place a backend can plausibly materialize first and dispatch
   second; a **well-formed string field on an id declared as a scalar**, which is a
   UTF-8 row and the one that found the Python defect above, refused by generated
   code's decline arm rather than by its string dispatcher; and **that last shape
   one scope down**, at a scalar id inside a sequence-framed struct. The nested row
   is not a spelling of the flat one: every backend renders one dispatch arm per
   scope, and both skip defects this family has had (generator#297, generator#300)
   were right at the message root and wrong inside a nested scope, so a root-only
   table cannot see a guard that was emitted in one place and not the other. A
   ninth row **reads the field back**, without which a backend that skipped
   everything satisfies all four skip rows.

   Every skip row and the read-back row carry a trailing `someu8 = 42`, a value
   that is not its declared default. A skip that swallowed the rest of the message
   or consumed one byte too few still leaves the string at its default and would
   pass a test asserting only that; it cannot leave `someu8` at 42. None of the
   three hand-rolled blocks had that control.

   Like its `check_fixlen_array_subtype.py` sibling it **reads** the suite's schema
   rather than printing one, derives every fixture byte from the `somestring` /
   `somefp64` / `someu8` declarations (plus `somestruct` / `nestedint` for the
   nested row), compares decoded fields as JSON **values**
   so `"somefp64":3.1415926535897931` (C, C++) and
   `"somefp64": 3.141592653589793` (Python) are one expectation rather than
   eleven greps that rot apart, and takes the category through `--status-verb` or
   `--invalid-pattern` — without one of them a wrongly-`INCOMPLETE` verdict passes
   on exit status alone. The whole table runs on `decode` **and** `streamdecode`,
   which §6.4.4 makes mandatory rather than tidy.

   Two escape hatches, both narrow. `--no-declared-leg` drops the four `INVALID`
   rows for a **footprint** build that compiles the validator out (§6.4.2 lets the
   `c` and `c-cpp` profiles default `SOFAB_STRICT_UTF8` OFF); the skip rows stay,
   because §6.4.5 holds "in any mode" and a build with no validator is exactly
   where a decoder could start validating skipped bytes with nothing going red.
   Such a suite is expected to run the *full* table against a second, strict-built
   harness as well, which is what `c` and the two `c-cpp` legs of `cpp` do.
   `--skip-row NAME` quarantines one row for a known, filed backend defect and
   nothing else; an unknown row name is a hard failure, so a quarantine cannot
   outlive the row it names.

   The category channel is chosen per **surface**, not per suite. `typescript`
   is the case that shows why: its `status` verb always runs the one-shot
   decoder, so passing it on the `streamdecode` row would assert the same
   decoder's verdict twice and the streaming one's never. That row takes its
   category from what the harness prints on its error path instead
   (`[finish=INVALID_MSG]`, generator#541) — the code the stream latched the
   refusal under and re-throws from the `finish` that follows. A suite whose
   `status` verb is surface-agnostic can use it for both.

   Where a harness had no channel on one surface, the harness grew one rather than
   the row being asserted on an exit status. The emitted `c` harness's
   `streamdecode` arm printed nothing and returned 1 for every non-OK
   `sofab_ret_t`, and its `status` verb runs the one-shot `_decode`, so pointing
   `--status-verb` at the streaming row would have asserted the wrong decoder;
   that arm now prints `decode error: <CATEGORY>` from the same `sofab_ret_t`
   mapping `status` prints, exactly as its C++ sibling already did. Every suite now names the
   category, the two `c-cpp` legs of `cpp` included: their harness derives it from
   the wrapper `Result` predicates, so their `INVALID` rows assert it too.

   Where a suite already owns a chunk-size sweep, the skip rows are worth running
   through it as well. `typescript`'s `stream_check.ts` pinned the *declared* half
   at six chunk sizes across both decoders (`checkReject("invalid utf-8")`) and
   had no counterpart for bytes that must be ACCEPTED — `check()` starts from an
   `Encodable` and encodes it, so it can only build wire this library would itself
   produce, and no encoder emits a field at an undeclared id. `checkAccept` is
   that counterpart: raw bytes in, both decoders must accept them, agree, and
   leave the named fields at the values given. The two skip defects this family
   has had (generator#297, generator#300) were both invisible on the one-shot path
   and one appeared only when a header and its payload landed in different feeds,
   which is more chunk boundaries than a harness verb that always drip-feeds one
   byte can reach.

   *Refusal category* (`tests/conformance/lib/check_refusal_category.py`):
   CORELIB_PLAN §6.3 keeps a **receiver-cap** refusal and a **schema-bound**
   breach in different categories, and forbids collapsing them in either
   direction (generator#416). A configured cap on a schema-*unbounded* field is
   `LimitExceeded`: the bytes are well formed and the same message decodes under a
   looser cap, so it is a **policy** verdict on the receiver's own configuration,
   and reporting it as `InvalidMessage` tells the caller the sender is broken.
   The mirror rule is §6.3's "never raised for a field the schema bounds": a
   `count`/`maxlen` breach is `InvalidMessage` and never the cap category.

   It runs in every suite except `c` (which has no receiver caps), on `decode` and
   on `streamdecode`, against one capped project built from `--emit-schema`
   (generator#648); `cpp` and `rust` run it on every profile that has caps. Each
   suite's own cap legs stay beside it, because they also cover what this table
   does not: over-cap-then-EOF precedence, a skipped field never being capped, the
   same bytes under a looser cap, the allocation budget and the latch.

   Neither half is visible on an exit status — both refusals exit non-zero — so
   the driver **refuses to run** without a category channel, and takes whichever
   of the two shapes a harness has: `--status-verb` for a verb printing the
   verdict name on line 1, or the `--limit-pattern`/`--invalid-pattern` pair for a
   harness that names the category in its error text. The pair is mandatory
   together, because each refusing row asserts its own pattern **matches** *and*
   that the other one does **not** — the assertion a single "does it mention a
   limit?" grep cannot make, which is how the `python` block used to read: its
   `grep -i limit` was matching the traceback's own `$WORK/limitproj` frames, and
   passed when the wrong category was raised.

   The table runs one printed schema (`--emit-schema`, so fixture ids cannot
   drift from declared ones) over **four shapes**, because a cap reaches four
   different pieces of machinery and a decoder can get the category right in one
   and wrong in another: `array<u32>` (the count cap), `string` and `blob` (two
   separate length caps that a suite testing only strings never tells apart), and
   the count-less **wrapper** array, where generated code compares nothing at all
   — the element index *is* the length, and every backend hands the number to a
   corelib collector (corelib-dart's `StringSeq.rcap`) that decides the category
   itself. The first three carry a schema-*bounded* twin — `array<u32> count 8`,
   `string maxlen 32`, `blob maxlen 32` — which is what pins the mirror rule; the
   wrapper has none, because the whole point of it is that the schema declares no
   count. `--shapes` selects them (default: all four), so a suite whose harness
   cannot build one declines it **by name** rather than by silence.

   *Terminal refusal* (`tests/conformance/lib/check_terminal_refusal.py`):
   CORELIB_PLAN §5.2 makes `INVALID` terminal and §6.3 makes `LimitExceeded` "a
   terminal, receiver-local policy rejection", so after either the decoder must
   refuse **again**, under the same category, and never hand back a message
   (generator#541, #555, #647). The property is asserted black-box on the
   harness, because which layer holds the latch differs per backend: the corelib
   in most, sticky `err`/`inv`/`lim` flags in the generated Rust decoder.

   The streaming arm of every generated harness therefore asks again after a
   refusal and prints the answer as a second-verdict marker: `[finish=X]` (a
   `finish()`, or an empty feed where the port has none: C, C++, Go) or
   `[refeed=X]` (an empty feed, Python and Dart), `none` when a message came
   back. The driver prints its own message (`--emit-schema`), builds its own
   fixtures and requires the marker to name the category the fixture breached:
   a varint past the 64-bit bound (refused by the corelib), an over-`count` array
   and an over-`maxlen` string, the latter also with the input ending at the
   length word (schema bound), and an over-cap array and string (`LimitExceeded`).
   What varies per suite is only the rendering, so the verdict names and the
   marker are arguments (`--marker`, `--invalid-name`, `--limit-name`).

   It runs in all eleven suites, in every profile: `cpp` per variant, `rust` per
   label, `python` under both engines. The footprint profiles (`c`, `cpp` over
   `corelib-c-cpp`, `rs-no-std`) take no receiver cap, so they run the `--bounded`
   table, which keeps the INVALID rows and has no `LimitExceeded` row.

   Generated with `max_dyn_array_count: 4, max_dyn_string_len: 8,
   max_dyn_blob_len: 8`, that is fourteen rows: four breach a cap
   (`LimitExceeded`), three breach a schema bound (`InvalidMessage`), and seven
   are accepted and read back — one *at* the cap and one *over the cap but inside
   the schema bound* per bounded shape, and both sides of the exact boundary for
   the wrapper (index 3 fills the cap, index 4 is one slot past it). The refusing
   rows differ only in **which** number the wire breached, so a decoder that
   collapses the categories fails one of each pair whichever way it leans; the
   accepting rows keep a refuse-everything decoder from passing and pin the cap's
   own value, failing loudly if a suite configures a cap the driver was not told
   about. The cap numbers and `--shapes` are therefore passed *identically* to
   `--emit-schema` and to the run, the `check_vectors_decode.py` discipline. Every
   payload is complete, so truncation explains nothing.

   It is wired in `dart` and `python`, on **both** decode surfaces in each: the
   verdict travels back through a corelib's one-shot and chunked paths
   separately, so a table that only ever ran the whole-buffer call passes with the
   streaming copy mis-routed. `dart` reads `trydecode`'s line 1 on the one-shot
   pass and the harness's `decode failed: <status>` line on the streaming one;
   `python` reads the exception class off `decode`'s traceback, and off the
   `decode error: <class>: <msg>` / `decode failed: <STATUS>` lines its
   `streamdecode` now prints (`str(e)` never carried the class, and `Status` is an
   `IntEnum` whose `%s` printed `2`). The `python` legs run on **both** engines,
   because the array-count cap is raised inside corelib-py and the Cython
   accelerator reimplements that path — and so does every other `python` leg
   that reaches the corelib (the section 7 battery, the receiver caps, growth,
   the `max_message_size` encode check and the shared ENCODE vectors; each Go
   test run asserts `sofab.IMPL`). The other nine suites make the assertion
   each in its own `generator#102` block and to its own depth — `rust` reads a
   category off its harness's `decode error:` line, `go` checks the exit status
   and nothing else, which both refusals satisfy — and moving them onto this
   table is what it exists for. Each suite owns the generate-and-build either
   way: the cap is a generate-time config key, so what the driver is handed is a
   capped project's harness argv.
   *MAX_DEPTH* (`tests/conformance/lib/check_max_depth.py`): CORELIB_PLAN §4.9/§6.2
   fixes the nesting ceiling at 255 for every implementation; deeper is `INVALID`.
   Most backends keep a second counter of the BOUND levels in generated code (a
   location stack in Kotlin, Java, C#, Zig and Rust; a current scope over a stack in
   Python and TypeScript), so a stack that drops a push, never shrinks, or disagrees
   with the corelib's own counter by one loses a field after an unwind or accepts a
   malformed message (generator#283, #646). The corelib suites and the shared
   vectors stop at three levels, so the driver asserts the boundary black-box on
   every generated harness, including the corelib-driven C, C++, Go and Dart, where
   the boundary is a property of the whole decode path.

   It prints its own message (`deep { s: struct { t: struct { x }, y }, after }`)
   and builds its own bytes; id 9 is unknown in every scope and gives arbitrary
   skipped depth. Seven rows: 255 levels mixing bound and skipped ones decode with
   `x`, `y` and `after` intact at their own scopes; 255 skipped levels decode;
   256 is `INVALID` for both mixes, closed and with the closing headers never sent;
   300 sibling unknown sequences, 20 deep each, decode (a counter that drifts per
   unwind). Accepted rows run on `decode` and `streamdecode`. A refusal must name
   `INVALID` (pattern or status verb) and not a receiver cap. `--max-depth` takes a
   lower ceiling if a profile registers one; none does today. It runs in all eleven
   suites, in every profile: `cpp` per variant, `rust` per label, `python` under
   both engines. The 40-level Rust leg stays; it runs the same visitor with a
   larger schema.

   *Enum / bitfield declared width* (`tests/conformance/lib/check_declared_width_kinds.py`):
   MESSAGE_SPEC §1 bounds both leaf types by the width their DECLARATION implies —
   an enum by the smallest signed type holding every declared constant, a bitfield
   by the smallest unsigned type holding its highest `pos` — so a wire value
   outside that width is `INVALID` (§7.1) however wide the integer the target
   stores the field in, and a value inside it decodes even where the schema names
   no constant for it (generator#516).

   The driver prints its own schema (`--emit-schema`) and forges its own bytes,
   and both definitions in it are **GAPPED**: the enum declares `{0, 1, 2, 10}`,
   implying an `i8`, and the bitfield positions `0, 1, 3`, implying a `u8`. The
   gaps are what the ACCEPTING rows are made of: `5` sits between the constants
   and `4` sets a bit no flag declares, and both MUST decode. A decoder still
   carrying the withdrawn set/mask reading fails exactly those two rows and passes
   everything else here, which is what makes the gaps worth keeping.

   Each kind is probed with several classes of value — a **declared** one
   (accepted, and its value read back), an **undeclared one inside the implied
   width** (accepted), one **past that width** (rejected), **both edges of the
   width** (accepted, which is what separates a real width check from one taken
   from the constants' hull `0..10`), and, for the enum, one **below the width**
   (rejected: an enum array is a SIGNED array on the wire, so a bound that lost
   its lower half, or a hook handed only an `elem_max`, would pass every other row
   here) — at all **six positions** a value can land in: scalar field, native
   array element, struct member, member of a struct-array element, union member,
   matrix row element. The six matter because most backends emit one store arm per
   kind serving the four scalar-family positions and a second pair for the two
   array positions, so a suite that probes only the scalar cannot see a fix that
   covered a third of the job.

   Two declension forms exist, both **by name** rather than by silence, both
   stating a corelib limit rather than relaxing the rule, and both spelled per
   `position:kind` cell so a target declines exactly what it cannot reach:
   `--skip-positions` drops a cell the target cannot express at all, and leaves it
   out of `--emit-schema` too, since a harness for a shape that does not build
   cannot be built; `--storage-masked` drops the beyond-width row alone, where the
   corelib narrows the element before generated code can see it. `cpp` is the only
   target that declines anything, it declines exactly one cell, and only on its
   pure-corelib legs: `--storage-masked matrix:bitfield`, because
   `sofab::MessageSeq` reads the row with an unbounded cast. No target skips a
   position any more. `--skip-positions matrix:enum` used to stand on all four
   `cpp` legs, for a shape that did not compile; generator#531 routed an enum row
   through a row collector of its own and `sofabgen::RawArray` (since generator#629
   the corelib's `sofab::RowSeq` with a generated reader), and the cell was
   re-measured on each leg — it builds and enforces the bound everywhere — so the
   skip is gone and all four legs now cover 12/12 cells: 108 rows on the two
   `c-cpp` legs, 106 on the two pure ones, the two missing rows being the masked
   `matrix:bitfield` pair. What that one declension leaves open is listed under
   "Decode verdict" above.

   A rejecting row is asserted by exit status AND by a category channel — either
   `--status-verb`, where the harness has a verdict verb, or `--invalid-pattern`,
   a regex the harness's own output must match — and the driver REFUSES to run
   with neither. Exit status alone scores a panic, an assertion failure or a
   safety-checked process abort as a correct rejection, which is precisely the
   failure this rule's zig half existed to remove (generator#517: an out-of-range
   `@intCast` aborting with rc=134 instead of answering a verdict), so the check
   could not have seen a regression back into it.
   The accepted rows include the zero value of both kinds, every declared bitfield
   combination and both edges of each implied width. Every payload is complete, so
   truncation explains no rejection.

   It is wired in `rust` (all four config combos), `zig`, `go`, `csharp`, `java`,
   `kotlin`, `dart`, `typescript`, `python` and `c` — all six positions, no
   declension in any of the ten — and in all four `cpp` legs, replacing the
   narrower generator#513 block that pinned the bitfield array element at its
   storage repr. The two `corelib: c-cpp` legs run it in full: the bound is a
   width and that backend stores both kinds at exactly the implied width, so the
   destination size the C entry point already carries IS the §1 bound and nothing
   has to cross the interface. `c` is that same corelib seen from its own object
   API, and the one backend that emits no inline guard for either kind: the enum
   is backed by the smallest signed C type its constants fit and the bitfield by
   the smallest unsigned one its highest `pos` fits, so the descriptor hands
   `sofab_istream_read_field` a destination whose SIZE is the §1 bound and
   `istream.c`'s `_FITS_SIGNED_CHECK` / `_FITS_UNSIGNED_CHECK` refuse the rest —
   which makes the leg a check on the descriptor the generator emits. Its enum
   MATRIX row, the one cell both C++ legs decline, compiles and answers here:
   the row is a plain `int8_t[3]` the descriptor describes like any other.
   **Every row runs again, cut into chunks.** The one-shot verb hands the whole
   message over at once, so it can only exercise a bound reached in one pass —
   and that is not where every bound lives. Once an enum or bitfield ARRAY is
   stored at the width its declaration implies (`java`, `kotlin`), the bound is
   the corelib narrowing into that destination, reached from its BULK element
   offer; a bulk fill RESUMES, with a half-arrived element sitting in the
   decoder's accumulator until its last byte turns up, and an accumulator that is
   not carried, a narrowing taken on a partial value or a bulk cursor rewound by
   a suspend is invisible while the message arrives whole. CORELIB_PLAN §5.2
   makes the outcome computable at any byte boundary and §5.2.3 fixes the verdict
   precedence, so `--stream-verb` replays the WHOLE table through the harness's
   streaming surface and requires the same verdict through the same category
   channel, and for an accepted row the same leaf value and the same decoded
   object. The rejecting rows are the half that needed it: an over-width element
   split across a feed boundary must still be `INVALID`, and a driver that
   replays only well-formed fixtures — as `check_chunk_invariance.py` does — can
   never see that.

   `--stream-sizes` sweeps several widths, passed to the harness as the argument
   after the message name (`0` = the whole buffer in one feed, the degenerate
   split, which separates "the streaming path is wrong" from "it is wrong *when
   it suspends*"). It is given only where the harness actually reads that
   argument, and a harness that ignores it would let the summary claim a sweep that
   never happened. Every harness reads it now (see
   `tests/matrix/streamdecode_test.go`); the suites of `go`, `c`, `cpp`, `rust`,
   `zig` and `typescript` still invoke this driver bare, at the one-byte default,
   and sweep the sizes through `check_chunk_invariance.py` instead. A suite with no
   streaming surface at all would decline by name with `--no-stream REASON`,
   printed in the summary line, and the driver REFUSES to run with neither flag,
   so the leg cannot go missing in silence. No suite declines today: all eleven
   carry `streamdecode`. This is also why the `cpp` and `c` legs no longer loop
   the table over two surfaces — one run now covers both.
   On `zig` it must run in the `--release=fast` harness the suite ships: before
   the guard existed the same bytes ABORTED a Debug build and were silently
   truncated by the release one (generator#517), so a Debug-only case would have
   reported a crash rather than a verdict. `python` runs it on BOTH engines: the
   element bound the accelerator applies is C code and the pure one's is not, so a
   single-engine run proves the rule for one of them.

   What the driver does NOT forge, at any target, is a truncated payload: every
   one it writes is complete, deliberately, so that a rejection can only be this
   rule. The truncated half is covered by construction instead — the corelib hooks
   `cpp`, `dart` and `python` arm carry the whole width, so an out-of-range element
   is refused where it arrives rather than after the array has landed, and there
   is nothing left for a post-hoc scan to reach.
   *Encode bounds* (`tests/conformance/lib/check_encode_bounds.py`): an
   over-bound value of a bounded element is refused at encode (generator#656;
   §9.6.1). The driver prints a probe schema (a string and a blob at `maxlen: 4`,
   native and string arrays at `count: 3`, a nested struct's array, a `u8`, an
   `i16`, an enum and a bitfield) plus an unbounded control, and sends one
   over-bound value per message through the harness `encode` verb: a string over
   `maxlen` by one byte, 60 bytes, 40 x U+00E9 and a cut inside a UTF-8 character,
   a blob, an array at `count + 1` and `count + 2`, an array of strings with a long
   element, a scalar past its declared width, and an array element past its
   width on either side (a `u8[]` and an `i16[]`, with and without a count, an
   enum array and a bitfield array, an unsigned element below 0 as well as one
   above the top, the over-width element after valid ones so the refusal lands
   mid-field; generator#721). Each must exit non-zero; the
   controls (every field exactly at its bound, an unbounded field far past any
   bound) must encode and decode back. Every suite runs it for every variant that
   generates different code (cpp x4, rust x5, typescript x3, python x2).

   Every backend now refuses each cell (§9.6.1), so every variant's `KNOWN_GAP`
   is empty; the table stays, because a listed cell that starts to pass fails the
   run, and a regression has to be listed there to land. A cell a fixed-capacity
   container clamps at assignment is in `CLAMP_CONTRACT` instead, where the
   clamped value is asserted and a cut inside a UTF-8 character fails. A cell the
   harness cannot reach (its JSON layer or storage type
   refuses or wraps the value first, or a `heapless` container refuses at
   assignment) is `STORAGE_BLOCKED` with the reason and is reported, never counted
   as a pass. `--self-test` is the negative control: a model harness that enforces
   every bound passes all cases and each removed guard turns exactly its own cases
   red. A message at exactly `MAX_SIZE` stays `maxsize_fill`'s job.
   *Native array lengths* (`tests/conformance/lib/check_array_lengths.py`): a
   native array round-trips at every length, for every element kind
   (generator#550).

   The gap it closes was a hole in the CORPUS, not in any assertion.
   `examples/messages/example.yaml` — the schema every conformance suite builds —
   declares its native arrays at `count: 2`..`count: 8`, `tests/bench`'s
   `vehicle_telemetry` at 4 and 8, and `arrays.yaml` at 1..3. Nothing in the repo
   declared a native array of capacity 16 or more, and nothing declared an
   unbounded one carrying real elements. generator#550 is what that cost: the
   TypeScript backend emitted a decode arm reachable only from `count >= 16`, it
   did not compile, and eleven green suites could not see it because not one of
   them ever generated it.

   A length is not a cosmetic parameter of an array. It decides which arm of a
   codec runs — a drain loop against a resumable tail, an inline buffer against a
   heap one, a bulk hand-off against a per-element callback — so the lengths
   straddle the boundaries codecs put thresholds on: 0, 1, 2, 15, 16, 17 and the
   declared capacity of 64 for the bounded field, and 0, 1, 3 and 257 for the
   unbounded one beside it. The driver prints its own schema, so the capacity it
   fills to and the capacity the schema declares have one definition.

   Every element kind the format has, twice (bounded and unbounded): `u8`..`u64`,
   `i8`..`i64`, `fp32`, `fp64`, `boolean`, a GAPPED `enum`, a GAPPED narrow
   `bitfield` and a `bitfield` declaring position 63. Each is a different
   destination in a codec that fills arrays in bulk, and a backend can get one
   right and the next one wrong.

   What makes it more than a longer round trip is that **one message per round
   carries every field at once**. A scratch buffer, a target object or a count
   register that one array leaves dirty for the next is invisible to a suite that
   decodes them apart, and that shared state is exactly what a bulk hand-off
   introduces. Both decode surfaces are run where the harness has a chunked one,
   since a 257-element array drip-fed one byte per call makes every element a
   suspend/resume boundary. `--skip-kinds` declines a kind by name, and prints
   itself in the final line.

   Wired in every suite, on both decode surfaces where the harness has a chunked
   one (`typescript` also under both `int64` Long modes, where a 64-bit array is a
   different destination entirely; `cpp` in every profile of its variant loop,
   `rust` in every label, `python` under both engines). `--bounded-only` drops the
   unbounded `d_*` fields from the emitted schema and from every round for the
   fixed-storage profiles named below, and the final line says so; `--int64-json
   number|string` has `check_union.py`'s meaning (`string` for `dart` and
   `typescript`). The spellings a harness may use for the same value (a quoted
   64-bit integer, a base64 `u8` array in Go) are read by
   `tests/conformance/lib/harness_dialect.py`, shared by the drivers, so a
   rendering difference is never an assertion. The COMPILE half is
   `tests/matrix/corpus/defs/array_lengths.yaml`, which declares the same shapes
   statically so every backend generates and builds them whether or not its suite
   runs the driver yet — and its count-LESS twin `array_lengths_dyn.yaml`, split
   out for the reason `seq_elements_dyn.yaml` is: an unbounded array cannot be
   expressed on the fixed-storage targets at all (`c`, `cpp` with `corelib: c-cpp`,
   `rust` with `corelib: rs-no-std`), which require a bound on every array. Those
   three legs skip the dyn file by name and compile the bounded one, so the
   family-wide claim is about the bounded half and says so.

   *The empty payload* (`tests/conformance/lib/check_empty_payload.py`,
   generator#738): a message whose payload declares NO fields round-trips, and so
   does a field whose struct declares none. MESSAGE_SPEC §2 omits every field equal
   to its default, so the all-default message IS the empty byte string and a
   field-less message is a legal schema whose every value encodes to zero bytes --
   the ping, the signal, the keep-alive -- with `MAX_SIZE == 0`.

   The gap it closes was a hole in the CORPUS again, the same shape as
   `check_array_lengths.py`'s: `payload: {}` validated all along, and no schema in
   `tests/` or `examples/` had one, so eleven backends had eleven answers. C++
   ABORTED on `corelib: c-cpp` (`std::vector::data()` is null at size 0 and the C
   install asserted non-null; corelib-c-cpp#195), Java THREW
   (`OStream.overScratch(0)` refused the size; corelib-java#128), the TypeScript
   project emit PANICKED (the bench sink folded `fields[0]`) and its module named a
   visitor and a Decoder it did not emit (a guard kept from #160, when its only job
   was to leave an unused `WireType` import out -- the rendered-text import scan
   decides that on its own now), the Zig harness did not compile (an unused
   parameter and a `var` that is never mutated are errors there), C++ and Rust
   warned where the suites treat a warning as an error, and the C header declared
   an empty struct and a zero-length array -- GCC extensions, not ISO C, and an
   empty struct's `sizeof` is 0 in C and 1 in C++, so the two views of one type did
   not even agree.

   What the driver asserts: `{}` encodes to exactly zero bytes and the encode
   SUCCEEDS (the status is the only thing separating it from a refusal, §9.6.1);
   zero bytes decode as a complete message and re-encode to zero bytes, which is
   the path any relay takes; and beside it, a `{ s: struct {}, n: u32 }` message
   whose struct is equal to its default is omitted (§2), so `{"n": 7}` is `08 07`
   whether the struct is sent explicitly or not, and reads back with `n == 7`. The
   driver prints its own schema, and `--no-struct` drops the field-less struct for
   a backend that cannot express one (no suite passes it). Wired in every suite,
   inside `cpp`'s variant loop, `rust`'s label loop and `python`'s engine loop.

   *A reused destination* (`tests/conformance/lib/check_reused_destination.py`,
   generator#754, #757): a surface that decodes into a caller-owned destination
   resets it first, so the value it leaves reads exactly as a fresh decode of the
   input. Absence is the encoding of an all-default field and fires no callback,
   so a destination that still holds an older message keeps that message's value
   for every field the new one omits unless it is reset -- one field kind at a
   time: a reset that forgets a nested struct, a union, a list or an array with a
   declared default leaves that field alone. A fresh decode cannot get this
   wrong, and nothing else in the suites decodes twice into one object. ONE
   driver serves every backend through ONE harness verb, `reusedecode <msg>
   <held-hex>`: decode the held message, decode stdin into that same destination
   through the reuse surface, and print three lines -- the verdict (`COMPLETE`,
   `INCOMPLETE` or the refusal's code, exit 0 either way), the destination as
   JSON, and its re-encode as hex. Its inputs are either its OWN schema
   (`--emit-schema`: a field of every shape a reset has to put back -- defaulted
   scalars, a 64-bit integer, an fp32 held as a signaling NaN, a defaulted string,
   a blob with and one without a default, native, fp32, string and struct arrays
   with and without a member default, a struct, a struct nested in a struct, a
   union whose default option is a scalar and one whose default option is a
   struct and which has an array option, a matrix, an array of unions, a
   deprecated field, an enum and a bitfield above bit 31) with every image forged
   by the driver itself, or `--fixture` JSON the harness encodes against the
   backend's own message. Every input first goes through a `control` row (decoded
   into a destination that held the empty message, it re-encodes to itself and
   reads as a fresh `decode`, which proves a forged image canonical for the
   backend), and every two inputs must decode to different messages, since a pair
   that decodes alike cannot tell a reset from none. Then every ordered pair of
   the inputs and the empty payload is decoded into one destination, and must
   give `COMPLETE`, the JSON of a fresh `decode` (compared as data) and a
   re-encode byte-identical to the input; each pair runs again with each of two
   malformed tails (an 11-byte field header, and an undeclared id with an 11-byte
   value -- INVALID by §4.1 in every schema), where the verdict must be a refusal
   and the destination must hold exactly what was decoded before the error, a
   fresh decode of the input WITHOUT the tail, and nothing of the older message.
   `--self-test` checks the hand-written images against known bytes and runs the
   table against a model whose reset forgets one field, or all of them.
   Wired in `typescript` on its own schema in all three `int64` modes, twice:
   through the `<Msg>__Decoder(out)` surface (`reusedecode`) and through
   `tryDecode(bytes, out)` (`--verb trydecodeinto`, generator#760); and in
   `csharp` (`TryDecode(data, msg)`) on its own schema; both also run it on
   example.yaml's message with the full round-trip fixture and two sparse ones
   (fields absent or at default, shorter arrays, another union option, the blob
   absent or empty). Wired in `rust` too (`try_decode(data, &mut out)`,
   generator#755) on the same two inputs, in the `rs` and `rs-static` variants
   and their `heapless` 0.9 twin -- corelib-rs only, since corelib-rs-no-std has
   no such surface. Wired in `go` too (`<Msg>__TryDecode(data, out)`,
   generator#756) on the same two inputs; its harness decodes the held message
   once through `<Msg>__Decode` and once more through `<Msg>__TryDecode`, so
   every pair starts from a destination whose spares already hold storage. Wired
   in `zig` too (`decoder(out, alloc)` -> `feed`/`finish`, generator#784) on the
   same two inputs. The other destination-taking surfaces (Java/Kotlin/Dart
   `tryDecode`, C++ `try_decode`) join by implementing the verb.

   A surface that also KEEPS the storage it writes into needs more than this
   driver sees, since equal values say nothing about which arrays hold them, and
   the three that do pin it each in their own suite. Rust uses a counting allocator
   (`tests/conformance/rust/reuse_alloc.rs`, on both bench schemas): the steady
   state, the empty message and a refusal allocate nothing, and every result
   equals a fresh decode. TypeScript's `tryDecode` carries
   `tests/conformance/typescript/reuse_storage_check.ts` on `reuse_storage.yaml`
   (tight receiver caps, all three `int64` modes): the same shapes decoded twice
   land in the very arrays, buffers and element objects the destination held;
   every ordered pair of five images reads as a fresh decode and re-encodes byte
   for byte; EVERY prefix of every image, decoded into a destination holding
   another, reads as the incremental Decoder's fresh destination after the same
   prefix -- which is the row that catches storage written in place still showing
   the older message inside the field the cut lands in, and with an image in
   which every id occurs twice at the same lengths (§7.4), the one that catches a
   kept buffer written by the repeat over the value the first occurrence left; a
   receiver cap hit inside an array leaves none of the held array's tail; and
   neither a `toJSON()` value already returned nor `fromJSON()`'s input is
   changed by a later decode. Its schema adds the shapes the driver's lacks: blob
   arrays, an unbounded blob and string array, boolean/enum/64-bit/fp64 arrays, a
   row of strings, a nested struct holding storage, a struct element holding a
   typed array, a union option holding an array. Go's is
   `generators/golang/reuse_corelib_test.go`, on a schema with every
   storage-holding shape and no string: chains over one destination with
   refusals among them, an empty wrapper frame at the top, in a union option and
   as a nested row (absent from every forged image), the same storage reached by
   a second decode, and the allocations of the steady state -- none without a
   wrapper array, and with them only the corelib's collector per sequence.

   *Boolean tolerant decode* (`tests/conformance/lib/check_boolean_tolerant.py`):
   CORELIB_PLAN §4.4 on every target (generator#644). A decoder reads every
   non-zero boolean as `true` — `256` and `2^64-1` included, no width bound — and
   a re-encode emits `1`. Where that mapping lives differs by target (the
   corelib's read kind, a typed destination, or generated code: Go emits
   `v != 0`), and a wrong answer is silent, since `0` and `1` are right everywhere;
   the main `vectors` list carries only canonical booleans, so no other check
   reaches it. The driver reads nothing but the `boolean_tolerant` block of the
   corelib's `assets/test_vectors.json`: each vector (on field id 0) is re-tagged
   onto every position of its kind in the schema the driver prints — a scalar, a
   bounded array, a scalar and an array inside a struct, a row, a depth-3 row, a
   scalar and an array arm of a union — by changing the tag byte only, and wrapped
   in the enclosing sequences. It asserts the decoded value, then feeds the
   decoded JSON to `encode` and asserts the block's `reencoded_hex` under the
   sparse rule (a scalar `false` re-encodes to nothing; a non-default union arm is
   written even at its default). A missing block or a position that receives no
   vector fails; `--skip-requires TAG` names what a call skipped in the final line.
   Wired in every suite on `decode` and `streamdecode`; `cpp` in every profile,
   `rust` in every label, `python` under both engines, `typescript` in one mode
   (the schema has no 64-bit field, so the three `int64` modes generate identical
   code). The in-memory checks (`c/bool_check.c`, `cpp/bool_check.cpp`,
   `python/bool_tolerant_check.py`) stay: they see the STORED value, which a JSON
   round trip cannot where the member is a `uint8_t` or a Python `int`.

   *Empty is not absent* (`tests/conformance/lib/check_empty_vs_absent.py`):
   MESSAGE_SPEC §2 on every target (generator#645). A field is written iff it
   differs from its default, so an explicit empty array, string or blob whose
   declared default is non-empty is a value: written as a count-0 (length-0)
   field and read back empty, not refilled with the default; `{}` writes nothing
   and reads back as the defaults. The driver prints its own schema — one array
   per native element kind with a non-empty default (14 kinds), a string, a blob,
   and a struct whose child is such an array, each bounded and (unless
   `--bounded-only`) unbounded — and keeps the expected bytes beside it. Per
   field it asserts the exact bytes of `{field: []}`, decodes them and asserts
   that field empty and every other field at its declared default, and
   re-encodes to the same bytes; once it asserts `{}` is zero bytes. An array of
   string, blob, struct, union or array takes no default (validator), so it
   cannot show the difference and is not covered. Wired in every suite on
   `decode` and `streamdecode`; `cpp` in every profile, `rust` in every label,
   `python` under both engines, `typescript` in all three `int64` modes, and
   `--bounded-only` for `c`, the `c-cpp` profiles and `rust` no_std.

2. **Round-trip harness** — `emit: project` builds the generated code against the
   real corelib and round-trips canonical JSON through encode→decode for every
   field kind (`tests/conformance/<lang>/run.sh`). Each harness also feeds one
   **malformed** input — an over-count scalar array (5 elements against
   `someuintarray`'s `count: 4`) — and asserts the decode **fails** (INVALID,
   §9.3), while the `count == N` control still decodes (generator#100). The
   harness `decode` therefore uses the fallible entry point everywhere (Rust
   `try_decode`, C++ `try_decode`, …).
   Where a corelib ships more than one implementation, the harness **pins which
   one it ran**: corelib-py picks between its pure-Python classes and its Cython
   accelerator at import time, silently, and the §5.1 encode-buffer legs run
   twice precisely because the two carry independent
   `over_buffer`/`_put`/`_drain` code. Every leg that reaches a corelib rule
   implemented twice is in that loop for the same reason, and the §4.4 boolean
   leg (`bool_tolerant_check.py`, #590) is the newest: the bound read kinds
   `boolean`/`boolean_array` normalize in the pure decoder's own pass and in the
   accelerator's, and `write_bool_array` exists once in each, so a single-engine
   run would leave half the library a user actually gets untested. A cloned corelib has no built extension,
   so for as long as that loop existed both passes ran the *pure* engine and
   printed whichever name they got (generator#451). The harness now builds the
   accelerator and **asserts** `sofab.IMPL` per leg — a missing one fails the run
   instead of halving its coverage, unless `SOFAB_PY_ALLOW_PURE_ONLY=1` says so
   out loud — and the legs after the loop run once per engine too: the section 7
   battery, the caps, growth, `max_message_size` and the Go-run shared encode
   vectors each go through the pure and the native engine. Only the corpus import
   check, which runs on the default (native where it exists) engine, and the
   format gate stay single-engine. This is
   the same discipline §15 already applies to the `python`/`python-native` bench
   rows, for the same reason: an engine that silently substitutes itself reports
   one implementation's result under the other's name.

   **A decoded message owns its bytes.** CORELIB_PLAN §6.7 — no value the codec
   delivers may outlive the callback it arrived in — read on the generated side:
   whatever the corelib hands over, the destination must own a copy, or the
   message's lifetime is silently the input buffer's. §6.0 fixes it for `feed` (a
   chunk is borrowed only for the duration of the call) and §6.7.1 gives the
   one-shot path no exemption. The oracle is **destructive, not comparative**:
   encode a sample covering every aliasing-capable kind (`string`, `blob`,
   `array<string>`, `array<blob>`, a string nested in a struct, in a union and in
   a dynamic wrapper row), decode it out of storage the check controls, DESTROY
   that storage, re-encode and diff. Nothing else in a suite reaches it — every
   other check decodes from a buffer that stays alive and unmodified, so an
   aliased destination reads back correctly, and comparing two decoders against
   each other compares two readers of the same live bytes.

   It is **per suite, not a `lib/` driver**, and that is the one place §12's
   one-driver-per-concern rule does not apply. Every driver in
   `tests/conformance/lib` talks to a generated harness across a process boundary
   through stdin/stdout; this check has to run *inside* the decoding process,
   holding the decoded object while the memory it came from is overwritten or
   freed. The only shape that would cross the boundary is a new harness verb in
   every backend's emitted project — test-only code in shipped generated output,
   eleven codegen changes to test codegen — so the concern stays where
   `ownership_check.dart` put it: one small hand-written program per suite
   (`tests/conformance/<lang>/ownership_check.<ext>`, or a numbered section in
   that suite's existing in-process streaming check).

   Two things make a naive port lie, both measured. **Chunk size is the axis, not
   the entry point**: a payload split across chunks is reassembled into the
   corelib's accumulator and copied out of it whether or not the destination
   wanted a view, so a small-chunk-only feed is structurally unable to fail —
   with the `go` blob destination deliberately broken, chunk 7 passes and chunk 32
   fails. Every leg therefore sweeps sizes and ends at one that delivers every
   payload whole. And the **scribble byte is `0x41`**, not `0xff`: an aliased
   string must still re-encode, or the oracle stops being a byte comparison and
   becomes a UTF-8 error that unrelated causes could produce.

   Each port states its **reach**, because a pass means something different in
   each language, and `ownership_check.dart` sets that discipline: Go can only
   regress on a `[]byte` destination (`string(b)` is a copy the language makes),
   Rust cannot regress in safe code at all (the destinations are
   `String`/`Vec<u8>` and the generated message type carries no lifetime
   parameter — the mutation the issue asks for is `error[E0308]`, verified, so
   that leg is insurance against a future `unsafe` zero-copy experiment rather
   than a live net), and a counted native array is inline storage everywhere and
   cannot alias. This is not a hypothetical class: the zig backend was borrowing
   on `decode()` when the check was written, and it is the check that showed it.
   Dart, the port that set this discipline, is now the case where the property
   holds at *two* layers at once — corelib-dart copies each payload into the
   destination `onBytesDest` supplied, and the generated destination copies again
   — so mutating either layer alone still passes and only removing both turns it
   red (measured). That is the right answer for a property test, and it is stated
   in the file rather than left to be read as coverage of the generated side.

   Where a language's destinations **cannot** alias — C, C++, Rust — the check
   changes what it is a net for, and the port has to say so rather than count
   itself as coverage of the generated side. In C every field is inline storage
   in the caller's struct and the corelib's only payload entry points take a
   destination to copy into; in C++ every profile stores an owning container and
   corelib-cpp `static_assert`s a `std::string_view` destination away, citing §6.
   In both, the mutation the issue asks for is a compile error, so what remains
   reachable is a **corelib** that starts deferring the copy — holding a pointer
   into a fed chunk and reading it back later. Two things make that reachable at
   all: every chunk is a separate heap block **freed** the instant `feed`
   returns, not merely overwritten, and the binary is built with
   `-fsanitize=address` — the corelib's own C sources included, since ASan does
   not redzone-check uninstrumented code. Without it a value comparison prints a
   pass while the message holds a dangling pointer, because freed heap usually
   still reads back the bytes that were in it. Both halves were verified against
   deliberately mutated corelib copies (a `readPayload` that defers its `memcpy`
   by one call; an `istream.c` that copies each payload from a remembered chunk
   pointer at completion), which report `heap-use-after-free` on the affected
   chunk sizes.

   **Python needs a second oracle, not a translated one.** `Decoder.feed` puts a
   chunk where the walk can reach it, and with nothing carried that is
   `buf = data if isinstance(data, bytes) else bytes(data)` — the native
   accelerator's `_rebind` does the same. So a `bytearray` or `memoryview` handed
   to a one-shot decode is **copied at the front door**, and scrubbing the
   caller's object afterwards can never reach what the codec walked: with
   corelib-py mutated to deliver `memoryview(buf)[pos:end]` — a real §6.7
   violation — both scrub legs still pass while `type(msg.someblob)` is
   `memoryview`. Only a real `bytes` input is adopted uncopied, and a `bytes`
   cannot be scrubbed. The leg with teeth on that path therefore decodes from
   `bytes` and asserts the **destination types** (a slice of a `bytes` is a
   `bytes`; a window into one is a `memoryview`), which is what caught the
   mutation. A port that translates the scrub alone reports a false pass here.

   On the JVM family — java, kotlin, csharp — the reach is narrower than it looks
   and the ports say so. There is no sub-range view of a `byte[]`/`ByteArray` and
   no mutable string, so the only destination that CAN alias is one that keeps
   the **whole** delivered array, which is only ever the right bytes when a
   payload fills a chunk exactly. That is a real regression shape — it is what a
   "fast path for the whole-payload case" looks like written wrong, and mutating
   the generated blob arm to it fails the streaming leg at chunk 1 in all three —
   but it leaves the one-shot legs near-vacuous, kept because §6.7.1 names that
   path rather than because anything can fail them. What would give the row teeth
   there is a corelib moving its payload callback to a span type
   (`ReadOnlySpan<byte>`/`ReadOnlyMemory<byte>` in C#), which is the regression
   this leg exists to catch early.

   **Every `fp32` NaN is written as the canonical one.** CORELIB_PLAN §4.6/§6.5:
   decode accepts any NaN, encode writes each one as `0x7FC00000`, and every other
   value keeps its exact bits, at a scalar `fp32` and at every element of an `fp32`
   array. The corelib does this in its float writers. What generated code can get
   wrong is to drop a NaN or to re-emit wire bytes it kept beside the value without
   going through those writers. The oracle is wire → object → wire with **no JSON
   detour**, because JSON has no one rendering for a NaN.

   One shared driver carries the concern for TypeScript, Python and Dart (#468):
   `tests/conformance/lib/check_fp32_nan.py` takes the harness argv after `--`
   the way `check_chunk_invariance.py` does, and python's harness emits the
   `recode` verb the other two already had. Every fixture byte is **derived from
   the suite's own schema** — the field's id becomes the header varint, the
   element width and fp32 subtype the fixlen word, the array field's declared
   default the §2 row's payload — by a narrow scan that reads both `example.yaml`'s
   block style and the one-line flow style the ts and dart suites write their
   `conf.yaml` in, a list default in either of *its* two spellings (inline and
   YAML block list), and hard-fails on a `default:` key whose value it cannot
   read: returning "no default declared" there would swap the §2 row for a
   weaker one and keep the suite green, so the reformat of a schema must not be
   able to delete an assertion. Nothing is hard-coded, and a wrong id fails the
   other rows because they carry the very same header. Each suite also
   contributes a different **encode arm** to the same table: ts's and dart's
   `vecf32`/`vecf32a`/`vecf32ad` are bounded, so the re-encode runs through the
   exactly-sized `MAX_SIZE` buffer, while python's `example.yaml` is unbounded
   and drains a scratch through a sink.

   A wire → wire verb does not see the value the caller reads, so that check stays
   where a target can express it: `tests/conformance/python/fp32_nan_check.py`
   requires the materialized `msg.somefp32` / `somefloatarray[i]` to be a NaN where
   the wire held one, and the exact number everywhere else. It also drives the
   **streaming** surface — `recode` is one-shot in all three harnesses — at chunk
   widths 1, 3 and 4096, where 3 splits the 4-byte fp32 word rather than landing
   beside it. (That sweep cannot move to `check_chunk_invariance.py`: that driver
   compares parsed JSON values, and two separately parsed NaNs are never equal in
   python.) It runs inside the engine loop and re-asserts `sofab.IMPL` in its own
   process, because corelib-py's pure and native halves narrow and widen fp32 with
   separate code and the shared driver — a subprocess inheriting `SOFAB_PUREPYTHON`
   — selects an engine but cannot assert one. It **imports the shared fixture
   table** rather than carrying one, so the two cannot drift apart.

   Two more things the ports state rather than imply. Carrying raw wire bytes
   must **not** be read as "the field was present": MESSAGE_SPEC §2 decides
   presence from the value, so an explicitly-encoded `+0.0` — and an
   explicitly-encoded array default — must still normalize away to the empty
   message on re-encode, which is the regression a raw-bits path introduces and
   which all three suites now assert at a scalar. At an array position the row
   is derived from a **declared** array default, so it needs a field that has
   one: `example.yaml`'s `somefloatarray` is that field in python, and ts and
   dart declare `vecf32ad` — the same `fp32[3]` as `vecf32a` but with a default
   — beside their existing subject, so all three now carry the array §2 row.
   That row matters most exactly there: ts and dart are the two ports keeping a
   per-**array** raw-bits companion (a `Uint8Array | null`, a
   `Float32List` copy), which is the code most likely to derive presence from
   "raw bytes were captured" rather than from "value ≠ default". Beside it, and
   independent of it, ts and dart keep the **inverse** row on the
   default-less `vecf32a` — an all-zero `fp32[3]` is not the empty default and
   must re-encode **verbatim**, count word included (measured green in both).
   Because those two rows can substitute for each other, each suite pins the
   number of rows of **each kind** (`--expect` *and* `--expect-normalize`), not
   just the total. The other targets do not run this table yet; their corelibs'
   own suites cover the rule.

   **Kotlin is native-`fp32` on two of its three targets and double-only on the
   third.** On Kotlin/JS a `Float` is a JS number, so the same widening quiets a
   signaling NaN there (generator#670; found by crucible's JS leg). Generated
   Kotlin is common code for all three targets, so it takes every `fp32`
   position from the corelib's raw-bits callback `Visitor.fp32Bits(id, bits)`
   rather than from the widened value. A **scalar** keeps the wire pattern in a
   public `<field>Fp32Bits: Int?` beside the value, set through
   `Seq.fp32NaNBits(bits)` only when the value is a NaN, and serialize hands both
   to `OStream.writeFp32(id, value, raw)`, which uses the pattern only while the
   value is still a NaN: the same rule as TypeScript's scalar companion, so an
   assignment always wins and presence is still decided from the value (§2). A
   field whose own name ends in `Fp32Bits` is escaped with `_` (`ktIdent`), so
   it can never meet a companion. An **array** keeps nothing beside it. On
   Kotlin/JS a `FloatArray` is a `Float32Array`, which already holds every
   32-bit pattern; only reading an element into a value loses one. So the
   corelib aliases it: `Seq.fp32BitsView(a)` is an `Int32Array` over the same
   buffer on JS (and `null` on JVM and Native), taken once at the array's
   `arrayBegin`; each element is stored with `Seq.putFp32Bits(a, view, i, bits)`,
   and `OStream.writeArrayFp32` writes through the same view. An element the
   caller assigns by value is therefore simply part of the array, with no
   companion to go stale. Measured on the bench row (JVM): encode +0.8 % Ir/op,
   decode −0.4 %. The Kotlin conformance suite builds the JVM target only, so
   the JS half is covered by corelib-kotlin-mp's `commonTest`, which runs on
   JVM, JS and Native (`Fp32BitExactTest`), and end to end by crucible.
3. **Corpus** (`tests/matrix`) — a corner-case corpus generated across **all**
   backends; invalid defs are rejected; dangling-ref + depth-cap enforced.
   Per-language `run.sh` additionally **compiles/builds every corpus def** against
   the corelib, and **runs every message of every corpus and realworld file**
   through the suite's own harness (`tests/conformance/lib/check_corpus_roundtrip.py`,
   driven by `corpus_roundtrip.sh`). Building proves the code compiles; the
   shapes that exist only in those files -- cross-file `$ref` types, nested
   wrapper rows of string/blob/struct and depth-3 rows, a declared field id at
   ID_MAX (a 5-byte header varint) -- could otherwise be wrong in every backend
   with every suite green. The driver reads the resolved IR (`sofabgen --dump-ir`,
   so a cross-file `$ref` is already spelled out) and derives one deterministic
   value-filled message per message: every field off its default (the schema's
   defaults are not in the IR, so the harness decodes an empty message and a
   candidate equal to what comes back is replaced), inside its declared bounds,
   with 64-bit values above 2^53, a default element in the interior of an array
   and a non-default last one, and unions holding their default option at a
   non-default value; a message with a union gets a second round with each union
   holding another option. It is encoded and decoded through `decode` and
   `streamdecode`, and every field the fixture sets must come back (the decoded
   message may carry more: the defaults the fixture left out). The cpp (both
   corelibs), rust (std, no_std, `allow_dynamic`), typescript (`int64` bigint, long
   and number) and python (both engines) legs run it in every configuration the
   corpus loop builds. A definition a profile cannot hold -- the three
   deliberately unbounded ones on the heapless C, `c-cpp` and no_std profiles -- is
   an explicit exclusion with its reason in the printed summary
   (`<n> definitions, <m> messages round-tripped, <k> excluded`), never a silent
   skip. The SHA-256 of each message's encoding is recorded in the run's tally so a
   later step can compare them across backends.
4. **Corelib feature-subset matrix** — C and the gated C++ wrapper (both
   `allow_dynamic` storages) build the project harness against each
   `SOFAB_DISABLE_*` config paired with a matching def, link it with the stripped
   corelib and **run** it (`lib/check_feature_subset.py`, one table for both
   suites). A stripped build is a format subset by design (CORELIB_PLAN §6.2.2:
   conformance is measured on the full build), so the shared vectors are not run
   on it; the driver checks instead that the features left on work (the stripped
   build writes the full build's bytes and reads them back) and that a wire type
   compiled out is `INVALID` at an unknown id while the full build skips it, on
   the one-shot and the streaming surface. Negative guard checks (a used feature
   disabled must not compile) stay compile-only. Rust cannot take part: the
   generator always requests all five wire features (§7.3's skip needs every wire
   type), so a narrow no-std feature set exists only in the capability-guard
   rewrites of a generated `Cargo.toml`, which are checked to fail to build.
   What Rust does build is the firmware crate itself: every `rs-no-std` lib leg
   (static and `allow_dynamic` storage, over heapless 0.8 and 0.9) is built with
   `--lib --no-default-features`, without and with `--features serde`, on the
   host **and for `thumbv6m-none-eabi`**. Only the real no_std target proves the
   crate is no_std: on the host std stays in the sysroot, so a dependency that
   links std, or a serde impl reachable only through serde's `std`, compiles
   anyway. An `allow_dynamic` crate's types hold `alloc::string::String` /
   `alloc::vec::Vec`, whose serde impls sit behind serde's `alloc` feature, so
   that crate's `serde` feature enables `serde/alloc` (a heap-free crate does not;
   generator#729). A missing target fails the suite instead of skipping the
   builds, and `lang-rust` installs it.
   The C descriptor profiles run too: BIG runs the whole shared vector file
   without `--max-id`; SMALL runs the skip matrix and the corpus round trip (the
   typed/encode vectors hold a `composite` message larger than SMALL's 255-byte
   ceiling, and the drivers refuse a run without it rather than drop it).
5. **Golden reproducibility** — regenerate fixed defs for every backend and
   byte-diff against committed goldens; plus a frozen IR golden. Two sets are
   pinned (`goldenSets` in `tests/matrix/golden_test.go`): `scalars.yaml` under
   `tests/matrix/testdata/golden/`, and `named_kinds.yaml` under
   `testdata/golden_named_kinds/` — `enum` and `bitfield` at both edges of every
   declared width, in every position a backend binds them at, which no snapshot
   reached before (generator#767: three changes to that output "left the goldens
   unchanged"). The second set also pins each config switch that changes the
   emitted enum/bitfield shape — cpp and rust on their footprint corelib
   (`c-cpp`, `rs-no-std`) and with `allow_dynamic` flipped on both corelibs —
   in its own `<lang>-<variant>` directory, and a variant whose output equals
   its backend's default run fails the gate, since it would pin nothing. A
   golden file that is no longer generated, and a directory no pinned run owns,
   fail the gate as a drifted file does; `-update` rewrites each run's
   directory whole and removes the unowned ones. `TestGoldenSetsCoverNamedKinds`
   reads the pinned schemas' IR and fails when a case drops out: both edges of
   every declared width (and one past each narrower width), each position —
   field, defaulted/deprecated/described field, array element with and without
   a default, depth-2 and depth-3 row, struct, nested-struct and
   struct-array-element member, default and other union option, split union,
   union array option, union inside an array — for both kinds, a $defs and an
   inline declaration of each, and the declaration shapes with a branch of
   their own (alias constant, no 0 constant, described constant, flag-less
   bitfield, flag defaulted on, explicit `default: false`, described flag). A
   backend change that adds a switch-dependent enum/bitfield path adds its
   variant to the set. The goldens are `Generate` output, and a plain `sofabgen`
   run reproduces them byte for byte — that is what `--format` defaulting to
   `off` buys (gate 10). They are refreshed through the test itself — `go test
   ./tests/matrix -run TestGoldenOutput -update` — because a run with
   `--format=auto` or `--format=require` applies the CLI's formatter pass on a
   box holding rustfmt, `dart format` or ruff and would write formatted files
   this gate then rejects. A second test pins the property rather than trusting
   it: with a stub for every external formatter as the only thing on `PATH`,
   every backend's `Generate` output still equals its golden and no stub ran —
   so a formatter release, or a colleague without the tool, can never move a
   snapshot.
6. **CI** — a hermetic core job + one `lang-<x>` job per target, on every
   push to `main`, every pull request, and manual dispatch. Each `lang-<x>` job
   additionally uploads the generated sources (example + realworld + corpus,
   built by `tests/gen-artifacts.sh`, including the non-default corelib
   variants for C++/Rust) as a downloadable artifact. `lang-docs` is
   artifact-only (the rendered HTML reference pages) — nothing executes, so it
   has no conformance step.
7. **Hermetic unit layer** — Go unit tests beside the code:
   `internal/{parser,analysis,config,pipeline,ir}` and per-backend
   `generators/*/backend_test.go` (plus corelib-gated tests: they skip in the
   hermetic job and run — the whole package, unfiltered, with a skip counted
   as a failure — in `lang-<x>` via `tests/conformance/lib/backend_tests.sh`;
   docs/CI.md).    The one skip that runner tolerates is the one gate 10 already
   tolerates: a test gated on a canonical formatter, on a box that does not have
   it (or has it at a version the suite does not pin, which counts the same).
   The suite has to name that tool, every skip's own reason has to name it
   too, and `SOFAB_FORMAT_STRICT=1` — set in every `lang-*` job that holds
   generated code to a formatter — turns the tolerance off, so CI still demands
   that all of them run. Every suite whose backend package holds a
   formatter-driving test runs that package this way, `rust` and `dart`
   included; `generators/dart` no longer wraps the conformance suite in a Go
   test of its own, which would have made the suite run itself. Then there are
   dedicated matrix suites for sparse omission (`omit_test.go`), shared refs
   (`refs_test.go`), the multi-file real-world example (`realworld_test.go`),
   ASCII output, and doc comments (§8).
8. **Performance & footprint** (`tests/bench/`, §15) — the committed
   `tests/bench/results.txt` records instructions/op (Callgrind) per (language ×
   corelib) row and the `.text`/`.data`/`.bss` of the generated code
   cross-compiled to the embedded targets the `footprint` profiles ship to.
   Regenerated with `tests/bench/run.sh`; the **diff** is the gate — a generator
   change that costs or saves shows up in the PR next to the code that caused it.
   Unlike gates 1–7 this is read by a human rather than being red/green, and it is
   deliberately **not** merged with gate 2: conformance builds unoptimized against a
   moving corelib, the bench builds `-O3`/`-Os` (§8 makes bounds checks debug-only
   assertions, so a debug build measures code that never ships).
9. **Warning-clean generated code** — every build of generated code in a
   `tests/conformance/<lang>/run.sh`, and in the corelib-gated backend tests that
   compile it, treats a compiler warning as an error. A warning in generated code
   is an error in a user's `-Werror` build (generator#480 was one), so the suite
   has to meet it first. The policy is set **once per harness**, in one variable
   every build leg reads, so a new leg inherits it without naming it; and a
   diagnostic it surfaces is fixed in the **emitter** — a suppression is narrow,
   sits at the emitting site and says why (a harness touching a `deprecated`
   member on purpose is the standing example). Legs that must *fail* to compile
   (a capability guard's `#error`) are exempt: `-Werror` there could fail them for
   a reason other than the guard. Warnings from the corelibs' own sources are out
   of scope.

   | target | policy | where it is set |
   |---|---|---|
   | c | `-Wall -Wextra -Werror` | `WARNFLAGS` in `tests/conformance/c/run.sh`, exported; the Go gated tests pass the same flags |
   | cpp (all four profiles) | `-Wall -Wextra -Werror` | `WARNFLAGS` in `tests/conformance/cpp/run.sh`, exported |
   | rust / rs-no-std (every storage mode and feature set the suite builds) | `-D warnings`; plus `cargo clippy --all-targets -- -D warnings` on the example, the conformance messages and every corpus and realworld crate | `RUSTFLAGS` in `tests/conformance/rust/run.sh`, exported |
   | go | `go vet` with no finding (the compiler already rejects unused imports and variables) | a sweep at the end of `tests/conformance/go/run.sh` over every module under the run's work dir; the Go gated tests vet before they build |
   | python (both engines) | `ruff check --select F,E9` (pyflakes + syntax errors), ruff pinned to one version; every process under `PYTHONWARNINGS=error` | `RUFF_VERSION` and a sweep at the end of `tests/conformance/python/run.sh`; `PYTHONWARNINGS` exported once, after the accelerator build |
   | java | `javac -Xlint:all -Werror` | the generated pom compiles with `-Xlint:all`; `MVN_STRICT` (`-Dmaven.compiler.failOnWarning=true`) on every `mvn package` of a generated project and `JAVAC_STRICT` on the corpus `javac` loop in `tests/conformance/java/run.sh` |
   | kotlin (the JVM harness builds, the corpus project and the `commonMain` metadata type-check) | `allWarningsAsErrors` | an init script (`KT_STRICT`) handed to every Gradle build of generated code in `tests/conformance/kotlin/run.sh` |
   | csharp | `dotnet build -warnaserror` (nullable analysis stays off: the generated csproj sets `<Nullable>disable</Nullable>`) | `DOTNET_STRICT`, read by the one `dbuild` helper every `dotnet build` in `tests/conformance/csharp/run.sh` goes through |
   | typescript (every `int64` mode) | `tsc` has no warning class, so the checks a strict consumer turns on are errors: `--noUnusedLocals --noUnusedParameters --noImplicitReturns --noFallthroughCasesInSwitch`, on top of the emitted tsconfig's `strict` | `TSC_STRICT`, read by `tsc_strict`, which every leg that typechecks calls in `tests/conformance/typescript/run.sh`; a sweep at the end of the run checks every other generated project under the work dir, including the ones legs only run through `tsx` |
   | dart | `dart analyze --fatal-infos` before every compile (`dart compile` fails on errors only) | `DART_STRICT`, read by `danalyze`, which `compile_project` and the corpus `check` call in `tests/conformance/dart/run.sh`; the Go gated driver tests analyze before they run (they need `SOFAB_DART_CORELIB`; unlike go/python/c, the `lang-dart` job does not run the backend package, whose `TestConformance` would re-enter the suite) |
   | zig | nothing to add: an unused local, an unused parameter and a discarded non-void value are compile **errors** by language design, and Zig has no warning class | — |

   The rule for every row is the same: a finding is fixed where the code is
   emitted, and the setting lives in the harness, not in the generated project
   files, except where the target has a place for it that does not fail a
   user's build (Java's `-Xlint:all` in the pom, the C/C++ Makefiles'
   `WARNFLAGS` default). Every `lang-<x>` CI job runs its suite unmodified, so
   CI applies the same policy; the tools it needs beyond the toolchain are
   installed by the job (`clippy` for rust, a pinned `ruff` for python), and
   no job step carries `continue-on-error`. The toolchains themselves are not
   pinned (`stable` Rust and Dart, TypeScript `^5`): a diagnostic a newer
   release adds turns the job red, which is the point, and shows up there
   first.

   Every suite's corpus loop takes every file under
   `examples/messages/realworld/`, the two `$defs`-only ones (`common.yaml`,
   `diagnostics.yaml`) included: a schema with no message is where a harness
   has least to do, so it is where an unused import, variable or bench sink
   shows up. The C, C++, Java and Kotlin targets emit only the types a message
   reaches and so emit no source for such a file; their suites build it as
   `emit: project` instead, so the harness is held to the policy too.

   **The C and C++ suites build the whole corpus that way, not only the
   realworld files** — every corpus definition, in every C++ profile. The
   harness is generated code with a schema-shaped surface of its own (JSON
   helpers per field, per element kind), and the loop above compiles only the
   generated types: the C leg hands them to gcc, the C++ leg is `-fsyntax-only`
   over the headers. Two defects lived in exactly that gap (generator#583). The
   C harness read the raw schema name where the type had the mangled one, so a
   field named after a C keyword emitted `o->return`; and the C++ harness built
   a string array element from `(const char *, std::size_t)`, a constructor
   `sofab::FixedString<N>` does not have — which is what a count-less array of
   `maxlen` strings decays to when `allow_dynamic` is false, the element type
   following the element's own bound and not the container's. Both are hard
   errors, not diagnostics, and neither could surface until the harness itself
   was compiled. The deliberately-unbounded definitions (`no_maxlen`,
   `seq_elements_dyn`, `array_lengths_dyn`) are not built where the compile loop
   already skips them -- C always, C++ on the `c-cpp` profile -- and are recorded
   as exclusions by the round-trip driver.

   The generated C and C++ project Makefiles read `WARNFLAGS` (default
   `-Wall -Wextra`) apart from `CFLAGS`/`CXXFLAGS`, which is what lets one
   exported variable reach every `make` leg without overriding a profile's
   optimisation flags. The C++ Makefiles apply it to the generated code and the
   harness only, never to the corelib's C sources; the C Makefile builds
   everything in one command, so corelib-c-cpp's sources are held to it there
   too.

   Rust: the generated module carries **no** crate- or module-wide `allow`. The
   old blanket `#![allow(dead_code, unused_variables, unused_imports,
   non_camel_case_types, clippy::all)]` made `-D warnings` vacuous and is gone.
   The imports are derived from the rendered module (only the names it uses
   unqualified), a visitor method with no arm is left to the trait default or
   drains with `_`-named parameters, and the std harness declares
   `pub mod message;` so the parts of the API it does not call are not dead
   code. What remains is narrow and says why on the line: `allow(deprecated)` on
   impls that touch a deprecated field, `allow(non_camel_case_types)` on the
   private `_Loc` enum (its variants spell the schema path), and
   `allow(clippy::approx_constant)` on the two impls that spell a float default
   (the lint is deny by default and fires on a schema default such as
   3.141592653589793). `RUSTFLAGS` also reaches the corelib, which cargo builds
   as a path dependency.

   clippy is gated with **every** lint it warns on denied, the setting a Rust CI
   usually runs. The generated code meets it in two ways. Where a shape could
   simply be written the way clippy asks, the emitter writes it so: a reject
   guard ends its statement with `;` (so `} if` / `} {` on one line do not read
   as a missing `else`), and a matrix row, already a reference out of the outer
   `.iter()`, is not borrowed again. Two style shapes are kept and allowed on
   the one item that has them. The flat visitor's `impl` carries
   `allow(clippy::single_match, match_single_binding, collapsible_match,
   needless_return, unnecessary_cast, let_unit_value, unnecessary_operation,
   manual_range_contains)`: its arms are stamped per field from one template, so
   a one-arm match, an arm-ending guard, a cast that is a no-op only for the
   widest element type, and a `push` that returns `()` under alloc but a
   `Result` under heapless are the shapes every field shares.
   `manual_range_contains` is kept on purpose: measured on thumbv6m, the
   `!(lo..=hi).contains(&a)` form costs 111 bytes of `.text` on the
   vehicle_telemetry no_std crate. Every `impl Default` carries
   `allow(clippy::derivable_impls)`: one spelled-out shape serves a struct with
   declared defaults and one without. Every lint allowed is a clippy
   style/complexity lint; nothing in `correctness` or `suspicious` is. A lint
   clippy has renamed or split across releases (the missing-`else` one is
   `possible_missing_else` in newer releases) is fixed in the emitted shape
   rather than allowed by name, since an allow naming a lint an older clippy
   does not know is itself a warning there.

   The std harness's `pub mod message;` is the integration contract as well: a
   consumer that declares the module private (`mod message;`) and calls only
   part of it gets rustc's `dead_code` warnings on the rest, as it would for any
   private module. docs/generator/rust.md says so. A schema with no message
   (a `$defs`-only file) gets a harness that imports nothing it does not use and
   dispatches on nothing, and its no_std/alloc lib root pulls `extern crate
   alloc` when a shared struct, not only a message, holds an alloc container.

   Go and Python are checked by a **sweep** rather than per leg: each suite
   ends by vetting (`go vet ./...`) or linting (`ruff`) everything under its
   work dir except a cloned corelib, so a project generated by a block added
   later is covered without naming it, and the hand-written drivers placed in a
   generated module are held to it too. Python has no compiler warnings, so the
   linter stands in for them: pyflakes (F) catches what a compiler would (an
   unused import, an undefined name, a redefinition), and E9 a module that does
   not parse. The suite refuses to run with any ruff but the pinned one
   (`RUFF_VERSION`, `SOFAB_RUFF` to point at a binary), and the `lang-python`
   job installs exactly that version, so a finding means the same thing
   locally and in CI. ruff being *absent* is the one case that is not a
   refusal: it is not part of the Python toolchain, and the suite must run on a
   box that has no external formatter or linter at all, so this half is skipped
   with the same `!!!!` banner gate 10 uses and `SOFAB_FORMAT_STRICT=1` — set
   in `lang-python` — turns the skip back into a failure. `PYTHONWARNINGS=error` is the `python3 -W error` of every
   leg on both engines: a SyntaxWarning fires when a generated module is first
   compiled, which is its first import in the run, and a DeprecationWarning
   from anything generated code calls fails the leg that hit it. A
   ResourceWarning raised from a finalizer cannot fail a process, so the
   shared drivers close what they open rather than rely on it. The generated
   module imports from `dataclasses` and `enum` only the names its rendered
   type section uses, read off the text as the `sofab` import line already is.

   Java and Kotlin: `-Xlint:all` sits in the generated pom itself, so a user's
   Maven build reports the same lint the suite gates on; the suite adds only
   `failOnWarning`, which is what keeps the pom usable without `-Werror`. The one
   finding on either target was a deprecated field touched from outside its
   class. The suppression is emitted only on the declarations that touch one: in
   Java the visitor (a separate top-level class) and the `Json` functions of that
   type; in Kotlin, where a class's own use of its deprecated member is reported
   too, also the class that declares it. Kotlin's generated files used to open
   with a file-wide `@file:Suppress("DEPRECATION", …, "UNUSED_PARAMETER", …)`.
   That would also have hidden a deprecated **corelib** API called from generated
   code, so both compiler diagnostics are gone from it; the names left in it are
   IDE inspections, which the compiler ignores (the compiler's own
   redundant-conversion warning fires through them, which is how the bench
   harness's `Long.toLong()` was found). The `emit: project` bench sink never
   reads a deprecated field. The Kotlin init script sets the property on every
   `compile*Kotlin*` task without checking that it exists, so a Kotlin Gradle
   plugin that moves it fails the build instead of silently dropping the gate. The
   multiplatform check compiles `commonMain` metadata only; no Kotlin/Native or JS
   compilation is part of the suite, so none is gated.

   C#: `-warnaserror` is an MSBuild switch, so it reaches the referenced
   corelib-cs project too, the way the C Makefile holds corelib-c-cpp's sources
   to `WARNFLAGS`. Besides the example, the conformance messages and every
   driver project, the suite builds the whole corpus, every realworld file and a
   set of **narrow** messages (empty, one scalar kind, one array kind, a union
   alone, a fully dynamic one), uncapped and with receiver caps. A visitor
   callback dispatches only when the message declares a field of its kind, so a
   narrow message is where an empty `switch ((cur, id)) { }` (CS1522) or fill
   state nothing reads (CS0414) would come back; built with the pre-fix visitor
   that set fails with 118 CS1522 and 26 CS0414. A `$defs`-only file still gets
   a `Program.cs`; it carries no bench sink or warmup count and no `return`
   after the message switch, which would be CS0414 and CS0162 there.

   TypeScript: the flags go on the `tsc` command line rather than into the
   emitted tsconfig, so a user's project keeps the configuration it was given
   and the suite still proves the code meets the stricter one. The corpus
   loops cover every realworld file and, for the 64-bit definitions, the
   `long` mode too. A visitor hook is emitted with only the parameters its
   rendered body reads: an unread trailing one is dropped (a method with fewer
   parameters still implements the corelib's `Visitor`), and an unread one ahead
   of a read one keeps its place under a `_` name, which tsc exempts. The row
   index register of a wrapper row of strings or blobs is never read back --
   the corelib collector places the elements -- so it is neither declared nor
   assigned; a row of structs keeps it. The corelib import list is read off the
   module's code with its comments blanked, so a comment that names a corelib
   function (the `Long[]` compare's) does not import it. A `$defs`-only harness
   imports no message module and declares no bench warmup. `tsx`, which most
   legs run their project through, strips types without checking them, so a
   project only run is typechecked by the sweep at the end of the suite, like
   Go's `go vet` and Python's `ruff` sweeps; a project a leg already checked is
   not checked twice.

   Dart: the generated library carries no file-wide `ignore_for_file` except
   `deprecated_member_use_from_same_package`, and that one only in a file that
   touches a deprecated field (the lint is off by default; a consumer may turn
   it on). The old blanket `unused_field, unused_element` ignore hid an
   `_isDefault` getter nothing read -- serialize had long stopped calling it --
   which is now gone. A named struct/union no message reaches (every type of a
   `$defs`-only file) gets its class and no private decode visitor, and no JSON
   codec in the harness. The file-level helpers and both files' imports are
   derived from the rendered text (comments blanked), so a helper or an import
   only a dropped visitor would use is not emitted either. The deprecated
   ignore stays file-wide rather than a per-line `// ignore:`: a deprecated
   field is touched from every member the class emits for it (constructor,
   serialize, reset, the decode visitor, the JSON codec), so per-line ignores
   would be one comment per touching line, tied to the emitter's line layout,
   and the file holds nothing but code generated for that schema.

   Zig: a `$defs`-only harness discards `benchMain`'s parameters by name and
   declares no stdout writer, since with no message neither is read. The
   unused-name errors come from AstGen, which runs over the **whole**
   of every file that is imported, not only over the declarations something
   references; the generated `message.zig` is imported by the harness root
   `main.zig`, so all of it is held to them. Zig's semantic analysis is lazy,
   though: a declaration nothing references is never type-checked. Forcing
   every declaration of `message.zig` through analysis over the corpus, the
   example and every realworld file finds nothing today, and a planted type
   error in an unreferenced method is caught by that probe but not by the
   suite -- a gap in compile coverage rather than in the warning policy, and
   not gated.

10. **Formatter-clean generated code** — a target whose language has ONE
    canonical formatter has its generated code checked against it, in check
    mode, with the formatter's default settings. Users run that check over their
    whole tree in CI, generated files included; a generated file that fails it
    forces them to exclude the file or to reformat after every regeneration.

    One shared driver does it for every suite: `check_format <lang> <dir>...` in
    `tests/conformance/lib/check_format.sh`, sourced like the other lib helpers.
    Each suite calls it over the generated **example** project and over the
    **corpus + realworld** projects — every definition, not one file — after the
    build loop that produced them. It fails with the offending files and an
    excerpt of the change the formatter wants, refuses a directory set that
    holds no source of that language (a check over nothing proves nothing), and
    refuses a language it has no canonical formatter for rather than passing it.
    Build output inside a generated project (zig's `.zig-cache`, `zig-out`,
    npm's `node_modules` and `dist`) is not generated code and is skipped. The
    formatter version is the one the `lang-<x>` job pins with its toolchain
    (`setup-go`, `mlugg/setup-zig`), so the same check runs locally and in CI.

    | target | formatter | how the output gets there |
    |---|---|---|
    | go | `gofmt -l` prints nothing | the backend formats every file through `go/format` (`generators/golang/gofile.go`) |
    | rust / rs-no-std | `rustfmt --check --edition <crate edition>` | the CLI pipes every `.rs` file through `rustfmt` when asked (`generators/rust/format.go`) |
    | zig | `zig fmt --check` | the backend emits zig fmt layout itself (`generators/zig/layout.go`) |
    | dart | `dart format --output=none --set-exit-if-changed`, at the language version the generated `pubspec.yaml` declares | the CLI pipes every `.dart` file through `dart format` when asked (`generators/dart/format.go`) |
    | python | `ruff format --check`, at the ruff version the suite pins | the CLI pipes every `.py` module through `ruff format` when asked (`generators/python/format.go`) |
    | typescript | `prettier --list-different`, at the prettier version the suite pins | the CLI pipes every `.ts` file through `prettier` when asked (`generators/typescript/format.go`); the project's `package.json`, `tsconfig.json` and `README.md` are emitted prettier-clean |

    **The `--format` switch, and why it is off by default — sofabgen runs no
    external tool unless it was asked to.** Whether the CLI applies
    `generator.Formatter` is one switch for the whole run, not one per language,
    with three values:

    | value | what happens |
    |---|---|
    | `off` | **the default.** The capability is not called at all; no process is spawned, nothing is printed. |
    | `auto` | Format when the tool is installed. When it is not, write unformatted output and print the reason once per run on stderr. |
    | `require` | Format, and FAIL the run when the tool is missing. |

    It is exposed twice: the CLI flag `--format=off\|auto\|require` and the
    config key `generic.run_formatter` (same three values, in the closed config
    schema; read from `generic` alone, never through `Effective`, so no backend
    ever receives it). Precedence is the usual one — built-in default <
    `generic.run_formatter` < `--format` — and an unrecognised value from either
    source is a startup error
    naming the three, never a silent fallback to a default. A formatter that
    RUNS and refuses the code is an error under `auto` as well: that is an
    emitter bug, and no switch turns it into a written file.

    The default is `off` because the alternative is an invisible step. With the
    pass automatic, one `sofabgen <version> --config <same> --in <same>` writes
    different bytes on two machines depending on which tools each has, and a
    tool the user never asked for runs on their box. Off makes a run a pure
    function of (IR, config) again — which is the same property the golden
    snapshots of item 5 rest on: they are `Generate` output, and a plain CLI run
    reproduces them. The cost is that the DEFAULT output of rust, dart and
    python is unformatted-but-valid code; anyone who wants otherwise says so
    once, in their config, or runs their own formatter over the output
    directory.

    **The gate checks a tree of its own, and nothing else does.** A suite
    generates everything else with `--format=off`, because that is what
    `sofabgen` writes by default and therefore the code a user actually
    receives: those are the bytes that have to build warning-free, lint clean,
    typecheck, round-trip and pass the shared vectors. The formatted tree is a
    different artifact — the convenience a user can ask for — so it is generated
    once more, separately, by `format_gen` (`tests/conformance/lib/check_format.sh`)
    into a `fmt` directory the gate then checks. Holding the guarantees of gate 9
    to the formatter's rewrite instead, as the first cut of this gate did, would
    have moved every one of them off the shipped artifact onto a variant.

    `format_gen` picks the `--format` value per language: `require` for rust,
    dart, python and typescript, whose formatter is an external program the CLI
    runs only when asked; `off` for go and zig, whose output is formatter-clean
    as it leaves `Generate` (go formats with the `go/format` LIBRARY, zig's
    layout is emitted), where the DEFAULT is the thing to check.

    That tree covers the example, the suite's own conformance schema, every
    corpus and realworld definition, and one project per config a leg of the
    suite used — a decode limit or a cap changes what is emitted. And it holds
    generated files ONLY, which is what makes the verdict exact: the suites drop
    hand-written fixtures into the generated projects they build
    (`stream_check.ts`, `ownership_check.dart`, `streaming_check*.rs`,
    `ownership_check.zig`, probe `main.go` files), and a sweep by extension over
    a work directory counts those as generated code. Cheap enough to be worth
    it: generation is the fast part, and nothing in the `fmt` tree is built —
    except one project per suite where building it is cheap (dart analyzes and
    compiles it, python lints it), so that a formatter rewrite that broke the
    code could not pass unnoticed.

    **A suite runs on a box with no external formatter at all, and says so.**
    rustfmt is a separate rustup component, and neither ruff nor prettier is
    part of its language's toolchain, so requiring them to run the tests would
    be the same imposition the default `off` removes from generation. With the
    formatter absent nothing is generated for this gate, `check_format` prints a
    `!!!!`-banner naming the tool and what was NOT checked — a skip is never
    silent and never printed as a pass — and the suite carries on.
    `SOFAB_FORMAT_STRICT=1` turns every such skip into a failure, and the
    `lang-*` CI jobs, which install the formatters, set it: optional on a
    laptop, mandatory in CI. Python's ruff LINT half (gate 9) rides on the same
    switch, for the same reason and with the same banner.

    An installed formatter of the WRONG version counts as absent too
    (`format_unavailable`). ruff's and prettier's output moves between releases,
    so a check against another version answers another question and must never
    be reported as a pass — but refusing to run at all would leave a developer
    who happens to have some ruff or some prettier worse off than one who has
    none, which is the harsher state to be in and the more common one. So the
    gate skips, loudly, naming the version it wanted, and everything else in the
    suite runs; under `SOFAB_FORMAT_STRICT=1` it is a failure again, in the first
    seconds of the job.

    Because every `lang-*` job installs its formatter and sets that variable,
    none of those skip branches would otherwise ever run in CI. `lang-python` —
    the cheapest of them — therefore runs its suite a SECOND time with ruff
    uninstalled and the variable cleared, and that run has to exit 0. All four
    formatter suites share `check_format.sh` and `backend_tests.sh`, so pinning
    the toolless path once pins it family-wide.

    rustfmt is the one formatter whose version is not pinned: it comes with the
    toolchain (`dtolnay/rust-toolchain@stable` in `lang-rust`), while ruff and
    prettier are installed by the job at an exact version the suite refuses to
    substitute. That asymmetry cannot produce a false pass — `sofabgen` and the
    gate use the same binary within a job — and pinning a whole Rust toolchain
    to pin its rustfmt would cost more than it buys; what it means is that the
    bytes a `--format=auto` Rust user receives move with each stable release,
    which is inherent to a convenience that shells out to their own tool.

    `tests/bench` does not ask: it measures the default output, which is what
    ships. Formatting is whitespace, so no row can move either way.

    Go formats with the `go/format` **library**, so `sofabgen` needs no tool
    beyond itself. Source that library cannot parse is a codegen bug: it is now
    an error from `Generate`, naming the file, instead of the unformatted text
    being written out — emitting it would hand the user a file that fails both
    their `gofmt -l` and, most likely, their build, with nothing pointing back
    at the generator. `generators/golang/gofile_test.go` proves both halves (the
    second through a swapped `formatSource`, since the real one rejects nothing
    the backend emits today).

    Zig has no formatting library to call, and shelling out to `zig fmt` would
    make the generator depend on a Zig toolchain at generation time, so the
    layout is EMITTED. The emitters compose many statements as one-line strings
    (a guard, a store and a return inside a switch prong), and zig fmt keeps
    neither a block holding statements nor a non-empty switch body on one line;
    `layoutZig` applies exactly that rule to the rendered file — each statement
    and each prong on its own line, four spaces deeper, the closing brace back
    on the opening line's indent with whatever followed it. Only whitespace
    moves: the token stream is unchanged, and `generators/zig/layout_test.go`
    asserts that, with every expectation in it re-derived from `zig fmt --check`
    wherever zig is installed. Everything else zig fmt normalises is emitted in
    its final form at the emitting site: a single-element list literal is
    `.{x}`, a call's arguments stay on one line, and an identifier is quoted
    (`@"name"`) only for a word that is still a Zig keyword — a quote zig fmt
    would strip (`async`, `await`, `usingnamespace`, and value names such as
    `true`/`null`) fails a user's `zig fmt --check`.

    Rust is the third case: rustfmt is a **program**, not a library, and the
    emitters cannot produce its output. rustfmt's line breaking is width-driven
    (`max_width`, `fn_call_width`, `struct_lit_width`, `chain_width`), and the
    widths come from SCHEMA content — measured on the corpus, a long enough
    field name or default value makes rustfmt break a condition, a field-access
    chain or a struct literal that a shorter one keeps on one line. An emitter
    rule for that is a reimplementation of rustfmt, and anything short of one is
    a guarantee that holds for the corpus and quietly fails on a user's schema.
    So the generator runs rustfmt, under the conditions the target allows: it
    ships with every rustup toolchain, so anyone who can BUILD the generated
    crate already has it, and anyone who cannot is not blocked — a missing
    rustfmt writes the files unformatted with a note on stderr, never an error.
    A rustfmt that RUNS and refuses is an error naming the file, for the reason
    the Go fallback was removed: it means the emitter produced Rust that does
    not parse.

    That pass runs in the **CLI**, not in `Generate` (`generator.Formatter`, an
    optional backend capability; `cmd/sofabgen/main.go` applies it between
    `Generate` and the writer). `Generate` stays a pure function of (IR, config)
    — the golden gate of item 1 and every backend unit test compare its bytes —
    and shelling out inside it would make a backend's output depend on which
    tools the machine happens to have. The tree a user receives is the one the
    writer produces, and that is the tree their `cargo fmt --check` runs over.
    rustfmt runs with the output directory as its working directory, so it
    resolves the project's own `rustfmt.toml` the way `cargo fmt` in that tree
    would. The edition it parses under is a constant (`rust.Edition`) that
    `generators/rust/format_test.go` pins to the `edition` the generated
    `Cargo.toml` declares, in both project shapes. The conformance check takes
    the edition from those `Cargo.toml` files rather than repeating the
    constant, and refuses a tree that holds more than one.

    The rust check is therefore not proving the emitters' layout, the way the go
    and zig ones do — it pins that the pass reached every `.rs` file, across all
    legs (`rs`, `rs-static`, `no-std-dynamic`, `no-std-static`, `no-std-std`
    and the `-hl08` heapless-0.8 twins of the heapless-holding ones) and every
    corpus and realworld crate, at the rustfmt the `lang-rust` job ships. A file
    the pass misses, or a rustfmt release whose output has moved, surfaces here
    instead of in a user's CI.

    **Dart and python** are the same case as rust, and were measured the same
    way. `dart format` rewrites all 54 generated files of the example plus the
    corpus — ~9k diff lines in the short style, ~10k in the tall one — and both
    styles break lines by width, so a long field or type name moves the splits;
    `ruff format` rewrites all 27 generated modules (~6.3k diff lines), and while
    much of that is mechanical (blank lines around definitions, one-line
    `if cond: stmt` bodies, the `from sofab import …` line), the rest is again
    width-driven: a probe schema with long field names makes ruff split a
    dataclass default, a `def` whose return annotation no longer fits, a dict
    literal and a comparison that shorter names keep on one line. So both run
    through `generator.Formatter` in the CLI, with the same behaviour under the
    switch: a missing formatter fails under `require` and writes the files
    unformatted with a note under `auto`, while a formatter that RUNS and
    refuses is an error naming the file under either.

    Dart adds one wrinkle of its own: `dart format` picks its STYLE from the
    **language version** of the package a file belongs to — short style below
    3.7, the tall style from 3.7 on — and at generation time there is no package
    config yet (`dart pub get` writes `.dart_tool/package_config.json`
    afterwards), so left alone it would format against the SDK's latest version
    whatever the package asks for. The pass therefore passes
    `--language-version` explicitly, resolved from the package the files are
    going INTO (`dart.languageVersion`): the `sdk:` lower bound of the generated
    `pubspec.yaml` when the run scaffolds a project — it is one of the files
    being written, so it is read out of them — and otherwise the one of the
    `pubspec.yaml` above the output directory, which under the DEFAULT
    `emit: sources` is the user's own package. A constant would be wrong exactly
    there: `dart.LanguageVersion` is one fixed version (3.8, the floor of the generated
    pubspec), while a package may declare another, so sources dropped into it would be
    rewritten by the user's own `dart format` — the rewrite this pass exists to
    spare them, silently, even under `--format=require`. The constant remains as
    the fallback for an output directory that is in no package at all, and
    `generators/dart/format_test.go` pins it to the generated pubspec's
    constraint and holds the resolution against the real `dart format`. The
    conformance check reads the constraint back out of the pubspec files rather
    than repeating any of it, and refuses a tree that holds more than one.

    Python's wrinkle is that ruff, unlike rustfmt inside rustup or `dart format`
    inside the Dart SDK, is **not** part of the toolchain a user of generated
    Python already has — this is the pass that most often finds no formatter.
    That is not a loss: the users it matters to are the ones running
    `ruff format --check` over their tree, generated files included, and they
    have ruff. ruff's formatting also changes between releases, so
    `tests/conformance/python/run.sh` pins the version, refuses to start under
    any other one, and puts that binary first on `PATH` — otherwise `sofabgen`
    could format with one ruff and the gate check the result with another. It
    passes no `--isolated`: `sofabgen` formats the tree with the user's own ruff
    settings, so a verdict that ignored them would be a verdict about a tree
    nobody receives (the lint half of gate 9 does the opposite, deliberately, to
    keep a machine's config out of a LINT finding).

    **What a pass-backed check is worth, plainly.** go and zig prove the
    EMITTERS: the code is formatter-clean as it leaves `Generate`, at any
    `--format` value, and the check would fail the day an emitter stopped
    producing it. rust, dart, python and typescript prove less, and are only
    worth what they prove: `sofabgen` runs the formatter and the suite then
    checks the result with the SAME binary, so such a check cannot fail from
    version drift inside one job, and it says nothing about the emitters'
    layout. What it does catch is a generated file the pass never reaches, the
    pass being disabled or broken, and the formatter being absent where CI
    expects it.

    **TypeScript** is the fourth of that kind, and the last target to join.
    Measured the same way: `prettier` rewrites all 54 generated `.ts` files of
    the example plus the corpus — 12.6k changed lines against 15.3k lines of
    source, i.e. most of the output. Part of that is mechanical (the import
    list, the quoted object keys in `toJSON`, `if (!(x.isDefault()))`, the
    emitters' one-line `case` arms), but the rest is width-driven, and the width
    comes from SCHEMA content: two probe schemas differing only in the LENGTH of
    their message, field and type names get different output, the long one
    breaking a `static fromJSON(d: Record<string, unknown>): T` signature, a
    field initialiser after its `=`, a `new Uint8Array(T.MAX_SIZE)` call and an
    `if (…) return false;` body that the short one keeps on one line each. As
    with rustfmt, an emitter rule for that is a reimplementation of prettier. So
    the `.ts` files go through `generator.Formatter` too, with the same
    behaviour under the switch. prettier is not part of the TypeScript toolchain
    either, so, like ruff, it degrades with a note rather than failing; the pass
    prefers the generated tree's own `node_modules/.bin/prettier` over anything
    on `PATH`, because that is the version a JavaScript project pins and checks
    against.

    What the emitters DO own for this target is everything prettier does not
    have to run to get right: the generated `package.json`, `tsconfig.json` and
    `README.md` are written prettier-clean, at `--format=off` as much as
    anywhere else, so a user's `prettier --check .` only ever sees the `.ts`
    files the pass handles. Those three are fixed emitter constants rather than
    schema-derived output, so a corpus-wide sweep would say the same thing 27
    times over; `generators/typescript/format_test.go` holds them instead, and
    the conformance check stays on `.ts`. That check has a wrinkle of its
    own: it passes `--ignore-path /dev/null`: prettier's default ignore
    list is `[.gitignore, .prettierignore]` resolved from the CURRENT directory,
    which during a suite run is this repository — whose `.gitignore` holds
    `.claude*` — and an IGNORED file passes prettier silently, so without that
    the gate could become a pass over nothing. The check asks prettier
    `--file-info` about one of the files first and fails unless it comes back
    not-ignored and parsed as TypeScript, which is what turns that failure mode
    into a named error instead of a green run.

    C, C++, Java, Kotlin and C# are deliberately **out**: none has a single
    standard (clang-format needs a style chosen, google-java-format vs. IDE
    defaults, ktfmt vs. ktlint, `dotnet format` reads an `.editorconfig`), and
    choosing a house style for generated code is a separate decision. Every
    target whose language HAS one canonical formatter is now in the table.

11. **Traceable and current corelib runs** — a green `lang-<x>` run has to name
    the corelib it tested, and has to be re-run when the corelib moves.
    `tests/conformance/lib/corelib.sh` logs the commit of every corelib a suite
    uses: `clone_corelib` prints `==> corelib-x @ <ref> (<sha>)`, and
    `log_corelib` prints the SHA of a caller-supplied checkout, or says it is not
    a git checkout. `log_vectors` prints the git blob SHA of the
    `assets/test_vectors.json` the suite reads. CI runs nightly (`schedule:`) so
    a corelib change that breaks generated code is seen within a day, and the
    `vector-copies` job runs `tests/conformance/lib/check_vector_copies.sh`,
    which compares every corelib's copy of that file on `main` with
    `corelib-c-cpp`'s, canonical copy and fails, naming each corelib that
    differs. It never skips: an unreachable GitHub API is a failure.

---

**Vulnerability scan.** `.github/workflows/govulncheck.yml` runs `govulncheck`
over the generator every Monday, and goes red when sofabgen calls code with a
known vulnerability. It is scheduled rather than part of `ci.yml` because
findings appear independently of commits.

## 13. Repository structure & dependency rule

```
cmd/sofabgen/            CLI entrypoint (the sofabgen binary)
internal/                GENERIC, language-independent core (imports no backend)
  pipeline/              orchestrates stages [1]–[5] (stage [6] formatting lives inside each
                         backend, or — where the formatter is an external program — in the CLI
                         via the optional generator.Formatter capability, §8)
  parser/                YAML/JSON parse + $ref resolve + hard-gate validation
  model/                 lowering: validated doc → IR nodes
  analysis/              ref resolution + nesting-depth check (freeze-by-contract)
  ir/                    the Composite IR + Visitor + layout helper (no deps)
  generator/             backend CONTRACT only (interface + registry + license helper)
  config/                config load + config-schema validation
generators/<lang>/       LANGUAGE-SPECIFIC backends (self-register; Go's dir is
                         golang/, its --lang key "go")
schema/                  message-definition schema + config schema (+ README spec)
schemas.go               embeds the schema files into the binary
docs/                    ARCHITECTURE.md (this — living source of truth), generator/ (per-lang config),
                         PLAN.md (HISTORICAL original plan; rationale lifted into this file),
                         plans/ (feature design docs)
examples/                example config + message definitions (incl. the multi-file realworld/ set)
assets/                  project logo/icon (README images)
tests/                   conformance/<lang>/run.sh harnesses + matrix/ hermetic Go tests (+ README);
                         gen-artifacts.sh builds the per-language CI artifact bundle;
                         bench/ Ir/op + footprint of the generated code (§15; committed results.txt)
.github/workflows/       ci.yml (hermetic + lang-<x> jobs), release.yml (binaries +
                         npm-publish + pypi-publish + verify-published),
                         action.yml + npm.yml + pypi.yml (distribution smoke
                         tests), verify-published.yml (post-publish: install from
                         the registries and use it), version-consistency.yml
                         (on a v* tag: every doc's "pin to the latest release"
                         example must equal the tag)
.github/actions/         setup-sofabgen/ composite action (installs the CLI in CI;
                         thin wrapper over install.sh)
install.sh               one-line installer: OS/arch detect + release download +
                         SHA-256 verify (curl|sh); the action reuses it
packaging/               per-package-manager distribution recipes, one directory
                         per channel, all fed from the same release assets
packaging/npm/           npm distribution: bin/sofabgen.js launcher + per-platform
                         optional-dependency packages built from the release
                         binaries (scripts/build-platform-packages.js); packages/
                         is git-ignored (built at publish time)
packaging/pypi/          PyPI distribution: build-wheels.py turns the nine release
                         binaries into thirteen platform wheels (stdlib only, no
                         build backend), check-wheels.py is the pre-upload gate;
                         wheels/ is git-ignored (built at publish time)
```

**Distribution.** The release workflow (`release.yml`, PLAN §1/M8) is the source of
truth: on a `v*` tag it cross-compiles the static, CGO-free binary for the nine
supported OS/arch pairs and attaches each plus a `.sha256` to the GitHub release.
Everything else is a thin consumer of those assets so there is one artifact set and
one checksum to trust.

**The `v*` tag is the single source of truth for the version**, injected into every
artifact at build/publish time — never hand-maintained in a committed file, so it
cannot drift:

- The **Go binary** carries a `main.version = "0.0.0-dev"` placeholder; the build
  step injects the tag via `-ldflags "-X main.version=<tag>"`, so a release binary
  self-reports the exact tag. Non-tag (`workflow_dispatch`) builds keep the placeholder.
- The **npm package** carries a `0.0.0-dev` placeholder in
  `packaging/npm/package.json`; the `npm-publish` job injects the tag with
  `build-platform-packages.js --version <tag>`, rewriting the version and every
  `optionalDependencies` pin in lockstep.
- Two guards back this up: `check-version` fails the release early if the tag is not
  a well-formed `vMAJOR.MINOR.PATCH[-prerelease]`, and after injection the
  `npm-publish` job asserts every package's version equals the tag before publishing.
- The one thing *not* injected is documentation: every place that tells a reader
  to pin `setup-sofabgen` to "the latest release" (`README.md`, the composite
  action's own usage comment) is a plain string `release.yml` never touches, so it
  can drift from the actual latest tag — it did, by three releases, before this was
  caught. `version-consistency.yml` closes that gap: on a `v*` tag push it greps the
  tree for two anchors (a `setup-sofabgen@vX.Y.Z` pin, and a `version: vX.Y.Z` input
  example tagged with a trailing "defaults to the latest release" comment — that
  comment is what tells it apart from `action.yml`'s deliberate old-version pin in
  its own smoke test) and fails if any found version isn't the tag. The `/release`
  skill keeps this green by syncing those examples through a PR before the tag is
  pushed, since the gate only runs after.

The consumers of the release assets:

- **`install.sh`** — `curl … | sh` picks the matching asset by `uname`, verifies its
  checksum, and installs it. Honors `SOFABGEN_VERSION` / `SOFABGEN_INSTALL_DIR`.
- **`.github/actions/setup-sofabgen`** — a composite action that runs the *same*
  `install.sh` (from the action's own checked-out ref) and adds the binary to
  `$GITHUB_PATH`, so downstream CI can `uses:` it instead of hand-rolling downloads.
- **`cmake/`** — the CMake path, for a C/C++ project that wants generated code
  at build time without asking the user to install anything first. Packaged as
  its own release asset, `sofabgen-cmake.tar.gz` (built by the `cmake-package`
  job in `release.yml`, from `cmake/CMakeLists.txt` + `FetchSofabgen.cmake` +
  `SofabGenerate.cmake`), so a consumer's `FetchContent` extracts a few KB
  instead of shallow-cloning this whole Go repository just to reach three
  files:
  ```cmake
  FetchContent_Declare(sofabuffers_cmake
      URL https://github.com/sofa-buffers/generator/releases/download/<tag>/sofabgen-cmake.tar.gz)
  FetchContent_MakeAvailable(sofabuffers_cmake)
  add_executable(app src/main.c)
  sofab_generate(app LANG c IN schema.yaml OUT generated OUTPUTS message.c message.h)
  ```
  The tarball's own `CMakeLists.txt` is the `FetchContent` entry point (this
  repo's real root has none, being Go, so a plain repo-clone `FetchContent`
  would populate without building anything — the tarball is a small, separate
  "project" built specifically to be `add_subdirectory()`-able). Inside:
  - **`FetchSofabgen.cmake`** resolves `SOFABGEN_EXECUTABLE`: `find_program(sofabgen)`
    first; only if that is empty does it fetch the matching release binary and
    verify it against the published `.sha256` (or a caller-pinned
    `SOFABGEN_FETCH_SHA256`) — retried against a flaky network, never left
    half-written (verified, then renamed from a `.part` file), re-verified by
    digest whenever the resolution runs again, not blindly trusted because a
    file already exists. Same trust model as `install.sh`, expressed as CMake.
    Its `SOFABGEN_VERSION` default is a placeholder,
    `@SOFABGEN_VERSION_DEFAULT@`, that `cmake-package` substitutes with the
    exact tag — so the packaged asset resolves its own matching binary version
    for free; an un-substituted copy (straight from the source tree) falls
    back to `"latest"` instead of failing, same as before.
  - **`SofabGenerate.cmake`** adds `sofab_generate(<target> LANG ... IN ...
    OUT ... OUTPUTS ...)`: one function call instead of a hand-written
    `add_custom_command()`, wired straight into the target's sources and
    include directories. `OUTPUTS` stays an explicit, required argument —
    what sofabgen writes for a schema depends on the target language (the
    message name for most, a fixed name for some), so this function has no
    business guessing it. Guards against a `cmake_parse_arguments` pitfall:
    an omitted keyword's `SOFAB_<KEYWORD>` variable is explicitly re-cleared
    rather than left to `cmake_parse_arguments`'s own clearing, which a
    same-named cache variable could otherwise show through unnoticed.

  See `sofa-buffers/circus`'s `examples/c-cmake` for the consumer side,
  alongside its own corelib `FetchContent` (a separate, ordinary git-tag
  fetch — the two are independent). This design mirrors a reference
  implementation the same author already shipped for an unrelated tool
  (`Andste82/sbomb`'s `cmake/`), adapted here rather than invented from
  scratch.
- **`go install github.com/sofa-buffers/generator/cmd/sofabgen@vX.Y.Z`** — builds from
  source; the CLI reports the module version via `runtime/debug.ReadBuildInfo()`
  (`cmd/sofabgen`), so an install-by-version self-reports that version. It falls back
  to `main.version` only when no module version is present — the release workflow
  overrides that fallback with `-ldflags "-X main.version=<tag>"`; a plain local
  `go build` reports the `0.0.0-dev` placeholder.
- **`npm i -D @sofa-buffers/generator`** (`packaging/npm/`) — the per-platform
  optional-dependency pattern (esbuild/swc model): a tiny launcher package pulls in
  one `@sofa-buffers/generator-<os>-<arch>` (matched by npm via `os`/`cpu`) that
  ships the corresponding release binary. No download, no `postinstall`; the binary
  is lockfile-hashed. The `npm-publish` job in `release.yml` builds these from the
  released binaries (`--version <tag>` keeps the version + optionalDependencies pins
  in lockstep) and publishes via **trusted publishing (OIDC, no token)** with
  automatic provenance; `npm.yml` smoke-tests the launcher on every runner OS against
  the latest published release (the committed version is a placeholder). The published
  package `version` always equals the release tag because it is injected from it, and
  the `npm-publish` guard asserts this before publishing. OIDC cannot *create* a
  package, so each package's first-ever version is bootstrapped once by hand
  (`packaging/npm/PUBLISHING.md`); the workflow publishes all versions after that.
- **`pip install sofabgen` / `uv tool install sofabgen`** (`packaging/pypi/`) — where
  npm needs a launcher plus nine optional dependencies, PyPI resolves the host
  natively through wheel tags: one project name, and `build-wheels.py` turns the nine
  release binaries into thirteen `py3-none-<platform>` wheels (Linux twice — the same
  static binary serves glibc and musl, but `manylinux`/`musllinux` are distinct tags).
  Each wheel holds nothing but the binary, at `sofabgen-<version>.data/scripts/`,
  which pip unpacks straight onto `PATH`: no shim, no Python code, no entry point.
  Only wheels are published — a source distribution would make pip on an unsupported
  platform attempt a build instead of reporting no matching distribution. The wheels
  are written with stdlib `zipfile` (no build backend), so their RECORD/tags/layout
  are guarded by unit tests in the `packaging` CI job rather than by a toolchain, and
  by `check-wheels.py` as the last gate before an upload (a PyPI version is
  immutable). The `pypi-publish` job in `release.yml` builds them from the released
  binaries and uploads via **trusted publishing (OIDC, no token)** with automatic
  PEP 740 attestations; `pypi.yml` smoke-tests the real install — venv, `PATH`,
  executable bit — on every runner OS against the latest published release. Two
  things differ from npm and both are load-bearing: the publisher's **environment**
  is a matched OIDC claim here (`pypi`, where npm's is blank), and the tag needs a
  **PEP 440** spelling — npm publishes `v0.21.0-rc1` verbatim, PyPI calls it
  `0.21.0rc1`, so `build-wheels.py` translates the a/b/rc forms and refuses the rest
  rather than publishing a version the tag does not name. PyPI OIDC *can* create the
  project, so there is no hand-bootstrapped first version: an org-level pending
  publisher covers it (`packaging/pypi/PUBLISHING.md`).

Both registry channels are verified twice, and the two tests answer different
questions. The smoke workflows (`npm.yml`, `pypi.yml`) build the artifact locally
from the release assets and use it — that proves the *recipe*, on every PR that
touches it. `verify-published.yml` runs after the publish jobs and starts from
`npm install` / `pip install` against the real registries on all three OSes — that
proves the *upload*. It also queries both registry APIs for the whole artifact set
(nine npm platform packages, thirteen wheels, provenance on each), because a host
only ever installs its own: a platform package or wheel that failed to publish is
invisible to an install test that just passed on a different platform.

**Dependency rule (enforced by package boundaries):** `internal/ir` imports
nothing; the core depends only on the `generator` *interface*, never on a
concrete `generators/*`. Arrows point inward — adding a language never edits the
core.

**Known open items (for interop hardening):** the canonical-JSON harness has a
few cross-language inconsistencies to reconcile for *true* JSON interop (blob is
`number[]` in C/Python/C++/Rust/C#/Java but base64 in Go; `u64` is a JSON number
everywhere except a string in TS); schema defaults are applied per-backend except
Rust (derive `Default` = zeros). These do not affect the **binary** wire interop
(which is vector-verified). (The planning-era `cpp-embedded` target was
removed from the config schema — embedded C++ shipped as the `cpp` target's
`corelib: c-cpp` profile instead.)

---

## 14. How to add a new target language

1. Create `generators/<lang>/` implementing the backend interface (`Lang`,
   `Generate`); traverse the IR read-only via the Visitor; build source with a
   Builder.
2. Register the backend at `init()` and blank-import it from `cmd/sofabgen`.
   **Name everything through the naming contract** (§8, "Naming"): type
   identifiers from `naming.TypeIdent(nt.Path)` (never from `Key` or `Name`
   strings), roles after `__`, generator-owned names behind `_`, one
   `reserved.go` for the escapes and the members the class body needs, file
   names that pass `naming.IsDeviceStem`, and no generation-time refusal of a
   name. Build `tests/conformance/lib/names.yaml` in the conformance suite and
   add a `TestNamesSchemaDeclares…` unit test; `TestGeneratedFilesAreDistinct`
   picks the backend up on its own.
3. Add the per-target config keys to `schema/sofabgen-config-schema.json` and a
   `docs/generator/<lang>.md`.
4. **Decide the storage axis explicitly.** If the language can hold a
   schema-bounded field inline (fixed-capacity container, inline array, stack
   buffer), expose it as `allow_dynamic` with a corelib-keyed default and a bench
   row per side (§8, §15); if it cannot, or if the target is statically bounded by
   construction, say which in `docs/generator/<lang>.md`. Do not leave it unstated.
5. Add a project/harness template, corpus coverage, and a `tests/conformance/<lang>/run.sh`
   (generate → build → round-trip → byte-exact vectors) plus a gated unit test.
   The harness needs **both** decode surfaces: `decode` (one-shot, whole buffer)
   and `streamdecode` (the same raw bytes on stdin, fed **one byte per feed** by
   default through the incremental decoder, printing exactly what `decode`
   prints; an optional third argument is the chunk size, `0` = the whole message).
   `tests/matrix/streamdecode_test.go` fails until it is there, and the vector
   driver is then run in both modes — without the second, no skipped field is
   ever cut by a chunk boundary (§12).
6. Add a `lang-<x>` CI job running the harness.
7. Add the `bench` verb to the project harness and a row to `tests/bench/rows.json`
   + a `tests/bench/lang/<x>.sh` recipe, then regenerate `tests/bench/results.txt`
   (§15).

A language milestone lands on `main` only when its tests + CI job are green, and
this document is updated to match.

---

## 15. Benchmark harness — instructions/op & footprint

`tests/bench/` measures what a generator change costs. The artifact is the
**committed** `tests/bench/results.txt`: change the generator, run
`tests/bench/run.sh`, and `git diff` shows the impact next to the code that caused
it. Gate #8 of §12. Full detail — including the traps — is in `tests/bench/README.md`.

**What is measured** is the *whole package*: generated code plus the corelib it
calls, as it ships. Not the corelib alone (each corelib benches itself), and not the
generator's own runtime.

**Ir, not wall-clock.** Instructions retired under Callgrind are independent of CPU
clock and OS scheduling, which is what makes a number stable enough to commit to a
file at all. Determinism is therefore a hard requirement here, not a nicety: a file
that wobbles when nothing changed is one nobody regenerates. **One cell did not meet
it for a while**: `go` encode was bimodal (18625 or 20468, the low value on ~13% of 53
readings taken on an unchanged tree), so re-running `run.sh` flipped it by −9.15%
about one run in eight, 30x past any hysteresis. That was a defect in the row, not a
band that needed widening, and it is fixed (#494): the Go bench harness now pins the
allocator's span phase before the collected op, so the size-class boundary that
produced the second mode cannot fall inside it. Every cell is idempotent.

**The corelib is deliberately not pinned.** It is cloned from its default branch, as
conformance does, because a corelib must match the generated code built against it —
pinning would break the bench on exactly the commits that adopt a new corelib API.
Provenance replaces pinning: corelib SHAs and toolchain versions live in the
`results.txt` header. Header unchanged + a number moved ⇒ the generator did it. The
cost is that absolute numbers are not comparable across days; this is a diff tool.

**A `--rows` run merges that header entry by entry rather than rewriting it.** The
*cells* of an unmeasured row always survived a partial run, read back out of
`--previous`; the header did not. Corelib SHAs and the `sofab-engine` lines are
resolved inside `run.sh`'s `corelib_for()`, which runs only for a row being measured,
and the toolchain versions and schema hashes are probed from the host and the working
tree whatever was measured — so a one-row run named that one corelib, dropped the
other eleven, and restated the rest, stripping or falsifying the attribution of
numbers that were still in the file. That made a partial run's output uncommittable,
and left a 24-row full run as the only sanctioned way to move one number; it had
already cost two hand-merges and one 56-minute re-measurement before it was fixed
(#487). `format.py --partial` now merges all four families: an entry whose rows this
run re-measured in full contributes the value this run resolved, and any other entry
keeps the value its committed cells were measured against. Nothing is invented — a
repo in neither the previous header nor this run's checkouts never appears, nor does
a carried SHA whose rows have no cell left in the file, and an unresolved `(unknown)`
is never carried forward as if it were a value.

**The merge never stamps.** `--rows` selects per row while an entry covers every row
it built, and eight of the twelve corelibs back more than one (`valgrind` backs all
24). Where a run re-measured only some of an entry's rows *and* the value moved, no
statement the line can carry is true of both halves — and the false half is the
dangerous one, since "the header moved and those numbers did not" reads as evidence
the bump cost them nothing. Such a run is refused, naming the rows to add, and
`results.txt` is left untouched; widening the selection to the rows the entry covers
is what makes it writable. That refusal is why the line still does not mark which
entries were carried: every entry asserts "this is what the numbers below were
measured against", and the merge is not allowed to produce one for which that is
false. A probe covering no measured cell at all (the `zig` version on a `--rows
kotlin` run) is not a conflict — it is a reading about nothing, so the committed
value stands and the run says so on stderr.

The flag is passed by `run.sh` only for a `--rows` run that will update
`results.txt`, so a **full** run is unchanged and its header stays entirely its own
(#464), and so is a `--rows` run written elsewhere with `--out` — bench.yml's per-row
artifacts, which are a second measuring device rather than a candidate for the
committed file. `tests/bench/lib/test_format.py` pins all three edges.

**That rule has one qualifier: an Ir cell is a baseline, not a fresh reading.**
`format.py`'s `stabilize()` writes a new measurement only when it deviates from the
committed value by more than 0.3%, and returns the committed value otherwise, so
that a JIT row flipping run-to-run cannot dirty the file. Two consequences follow,
and both matter when reading a bench diff.

*A cell may be older than the run that produced the file.* After a full run,
provenance is uniform per header and per row — every SHA comes from that run, and
every row was re-measured. After a `--rows` run it is uniform per *entry* instead:
each header entry describes the cells it covers, and a run that could not say that
truthfully was refused rather than written (see above). In neither case is it uniform
per cell: a held cell still carries the reading of whichever earlier run last crossed
the band. The band is one-sided against the committed value, so any change
smaller than 0.3% is held back silently — one of them, or several summing — and the
PR that finally tips such a cell across inherits the whole suppressed step. It must
not be blamed for all of it; check `results-raw.txt` (below) before attributing. A
cell whose *reading* reproduces off-baseline in the same direction across two
independent runs is suppressed drift rather than noise.

**So the reading is committed too.** Every run writes `tests/bench/results-raw.txt`
beside `results.txt`: the same instruction-cost table with the hysteresis left off —
what the run read, as against what the file commits. A held cell is then a diff there
while `results.txt` stays still, and `git log -p` dates it to a run, which is exactly
what #488 could not be given. It carries no header (the provenance is in
`results.txt`, written by the same run, and two headers could disagree), it carries
rows forward on a `--rows` run as `results.txt` does, and neither file is written when
a run is refused a true header. It is deliberately **not** idempotent — the rows with
real jitter move it every run — so `--check` reports its diff and fails only on
`results.txt`, which is the file a reviewer reads.

*A cell landing within a hair of 0.3% is ambiguous until it is re-measured.* Some
rows' underlying number is not bit-reproducible, so a threshold crossing near the edge
has two readings that tell opposite stories: noise that cleared the gate once, or an
earlier real change that the band held back until it tipped. The file cannot tell them
apart, so re-run the row before writing either one down.

The instance on record is `kotlin` decode 32655 → 32753 (+0.3001%, i.e. past the gate by
one part in a million) — corelib-kotlin-mp unmoved and no kotlin backend change *between
that run and the one before it*, and the row's own encode half moving −0.023% in the same
run. It read as a gate artifact and was not. Three back-to-back re-runs of the row on the
unchanged tree read decode 32752/32753/32751 and encode 17200/17200/17199, centred on the
new value rather than the old, so 32753 is what this row's decode half costs. (The 0.006%
spread those three runs showed is *not* this row's jitter — see the measured table below;
eight further runs turned up an encode reading 0.122% out. Three runs bound a spread from
below and never characterise it.)

What the crossing does *not* establish is when the row got there. 32655 is the value the
cell last **changed** to, on 2026-08-18, and six later regenerations re-printed it while
its inputs moved underneath: corelib-kotlin-mp 892af53 → a7e63ad → 7b67545 → 5f908dd →
54cbe9c, kotlin-jdk 21.0.12 → 21.0.11, and 820 inserted lines of kotlin codegen — most of
it the receiver-cap series (#358, #393, #396, #397, #426, #443), against a corelib that
took the two bounds as arguments and began checking them at the length word. Decode moved
and encode did not, which is the shape of a decode-path change and not of machine creep.
So the +98 Ir is a **step that run surfaced, not one it made**; and because `stabilize()`
re-prints the held value rather than the reading, no intermediate raw number survives to
date it from the repository. Attribution is open as #488.

The rule that follows: when a long-held cell finally crosses, do not close it as drift.
Bisect the window between the last time that cell *changed* and the crossing, and start
from whatever header input moved inside it — a corelib SHA, a toolchain version —
attributing to that until a measurement says otherwise.

The same mechanism is live on the other half of this row, caught early: those six runs read
encode 17199–17201 against a committed 17203, so the encode cell is itself a baseline no
current reading reproduces, sitting ~0.02% above the true cost and held. The first
consequence above is in force on half of the very row this one documents.

Raising a row's `reps` in `rows.json` shrinks its raw jitter, and is the right answer for a
row whose *measured* jitter approaches the band; widening the band never is. But reps
cannot touch masking — the band is a fixed 0.3% relative and does not move with them.
Measured here, doubling this row to `10000 210000` left the spread where it was
(0.003–0.012%, the resolution floor of the integer Ir/op the harness reports) and cost ~30%
wall clock, so the counts stayed.

**All 24 rows have since been characterised** — three or more back-to-back runs each on
an unchanged tree, raw readings and the two run shapes in `tests/bench/README.md` — and
the result sized the band from data rather than from a figure documented in corelib-java
(#489):

* the reproducible/jittery split is the **runtime**, not the method. Fifteen rows repeat
  exactly, both halves, at the depth each was sampled — three to eight readings for all
  but the two `go` rows, which is shallow enough that a rare outlier clears it unseen;
  including both `python` rows and (to 1–5 Ir) all three `ts` rows,
  which are `subtract`. That is reproduction *within one build context*, which is the
  only thing a back-to-back campaign measures; across contexts several of those rows
  move by ~0.1%, which is the point of the last bullet;
* the band is a **one-sided deviation from the committed value**, so it is sized against
  `max |reading − committed| / committed` and not against a max-min spread. The widest
  well-behaved one is `kotlin` encode at **0.122%** (a 17221 against the 17200 its
  readings cluster on), so the band clears the measurement by ~2.5x — not the ~10x the
  code claimed nor the ~50x three runs of that row suggested. There is no headroom:
  `0.001` sits below that excursion, `0.002` clears it by 1.6x. **`NOISE_BAND` was
  therefore kept at 0.003**, and the sidecar above, not a smaller band, is what makes a
  masked step visible;
* `go` encode **was bimodal** — 18625 or 20468, 9.1% apart, ~13% of runs — and no band
  could have held that without swallowing every regression this tool exists to catch.
  It was a defect in the row, not in the band (#494): a Go size-class span boundary
  falling inside the collected op, which the emitted harness now takes out of the
  measurement. Both `go` **encode** halves now repeat to the instruction over 300
  readings each. Their decode halves do not and were never claimed to be — the fix
  does not touch decode — and sampling them 300 deep put a 1.3% outlier rate on both,
  which is the first jitter in this file measured on a `toggle` row. Both spreads are
  wider than `NOISE_BAND`, and every other row's spread rests on three to eight
  readings, so re-sampling the table at depth is filed as #522;
* committed cells **are** being held off a value that reproduces to the instruction —
  `rust-rs` decode by 0.159%, `cpp-c-cpp-dyn` decode by 0.143%, `zig` encode by 0.121%
  — the #488 disease at file scale, and the reason the sidecar landed. How many, and
  which, is a property of the two committed files rather than of this document: it is
  counted and tabulated in `tests/bench/README.md`, "What the band is hiding right now",
  and re-derived by diffing the files.

  The qualifier that table exists to carry: a cell one re-measurement puts off the
  committed value is a masked step **only if a second, independent measurement agrees
  with the first**. The same campaign read five further cells at a *third* value at an
  identical corelib SHA (both `python` rows, both `python-native` rows, `rust-rs-no-std`
  encode) — a build context moving, not a step, and unattributed either way. "The row
  has no jitter" is a statement about one context.

Footprint sizes bypass `stabilize()` entirely and are always direct measurements.

**`results.txt` is regenerated by hand in the devcontainer**, the same way the
benchmark arena is driven — never by CI. Ir/op depends on the compiler that produced
the binary, so a runner with its own toolchain pins is a second measuring device, and
two devices disagree on unchanged code: the bench workflow on `ubuntu-24.04` with Go
1.26 read one row at 56,237 Ir/op that the devcontainer (Go 1.24) read at 24,698.
Neither is wrong; they are different scales. One environment owns the file.

`.github/workflows/bench.yml` still exists but is **`workflow_dispatch` only** — a
second opinion on demand, for a number that looks implausible locally or a toolchain
not available in the devcontainer. It is not a PR gate, because it would be loud on
every PR for reasons no PR caused. Its report (`tests/bench/lib/report.py`) leads
with the provenance comparison for that reason — toolchain versions, corelib SHAs and
schema digests, each of which moves a row on unchanged generated code — then
separates failed measurements from outliers from ordinary movement; it fails the job
only on a failed measurement. A differing corelib SHA is context and never a failure:
the corelibs are unpinned by design, so they differ on most runs.

**The `zig` and `csharp` rows carry runner-specific pins** so that the "second
measuring device" merely *drifts* rather than *fails* — for two different reasons.

The zig row builds `-Dcpu=baseline`. `b.standardTargetOptions` defaults to the host
CPU, so an unpinned `--release=fast` build on a runner with AVX-512 (the `ubuntu-24.04`
Ice Lake / EPYC images) emits 512-bit instructions, and that runner's Callgrind (3.22,
older than the devcontainer's 3.26) cannot decode them: the run SIGILLs under Valgrind
and the row measures as `!`. Baseline is generic x86-64 — the same ISA gcc/rustc/go
already default to, which is why the other native rows measure clean on the older
Valgrind. It also makes zig reproducible across machines (the runner and devcontainer
now read the row identically), which is the point of Ir/op.

The csharp row runs the dll under `*/bin/Release/*`, `--roll-forward Major`, and
`DOTNET_EnableAVX512F=0` `DOTNET_PreferredVectorBitWidth=256`. The load-bearing fix is
the path anchor: a Release build leaves four `harness.dll` under the project (`bin/…`
plus three under `obj/…`, including the `refint` reference assembly), and `find | head
-1` returns them in *directory order*, which is not stable across filesystems. The
devcontainer yielded `bin/` first; the runners yielded `obj/…/refint/` first — a
metadata-only reference assembly with no `runtimeconfig.json`, so the host aborts with
"`libhostpolicy.so` not found" (~2.5M Ir, identical at every rep count) → zero slope →
`!`. Anchoring to `bin/` picks the one runnable app regardless of order. `Major` then
lets that `net8.0` app run on a newer major runtime if that is all the runner has, and
the AVX-512 knobs are the same guard as zig's baseline (512-bit RyuJIT codegen would
SIGILL under the runner's older Callgrind). All are no-ops on the devcontainer, so
`results.txt` (generated there) is unchanged but for the one zig row baseline moved.

A failed measurement is no longer silent: the harness greps the offending Callgrind
log for the tell-tale lines and prints them next to the `!` — which is what finally
surfaced the `refint` dll in the run command after two wrong hypotheses (a Valgrind
AVX-512 decode failure, then a missing runtime) had been chased on the ~2.5M-Ir
signature alone.

The same trap exists *inside* the devcontainer: `PATH` decides whether `cargo` is
apt's or rustup's, and the two rustc versions move the Rust rows about 8%. So the
file carries a **`## toolchain` table** — every compiler that built a row, its
version, and which rows it built, derived from `rows.json` so the mapping cannot
drift from the rows actually present. `(not found)` is recorded rather than omitted:
a tool that vanished from the environment is exactly the kind of thing that moves a
number quietly. This is what makes "header unchanged ⇒ the generator did it" true for
every row rather than only the ones gcc and rustc build.

**Two isolation methods**, split by whether a native symbol exists to collect on.
Both mirror the corelibs' own `bench/run_callgrind.sh`, which every corelib ships:

* **`toggle`** (c, cpp, rust, go, zig) — `--collect-atstart=no
  --toggle-collect=run_<workload>` around a single op. The `run_<w>` wrapper is
  `noinline` with external linkage. The barrier is on the **wrapper only**, so the
  corelib still inlines into the generated code — that inlining is the cost being
  measured. **Go additionally warms up**, alone among the `toggle` rows: the op
  collected is the *first* one, and Go's runtime builds itabs and resolves
  type/name offsets lazily on first use, charging those one-time costs to it (18k
  of a 55k decode; 5.5k of a 25k encode). Worse, they scale with how many types the
  generated code converts to interfaces, so adding itabs reads as a per-op
  regression that is not there. The generated harness runs an uncollected
  `warmup_<w>` first, with the body duplicated rather than delegating to `run_<w>`
  — toggling keys on entering the symbol whoever the caller is. One op suffices for
  the lazy metadata: AOT, so no tiers to climb, and each warmed cost is a global
  first-touch cache. c/cpp/rust/zig have no lazy runtime metadata and need none.

  **Go warms up a second thing the warmup cannot reach: the allocator's phase.**
  `Encode()` allocates its output buffer from one Go size class, a span of that class
  holds a handful of objects, and the allocation that takes the last slot makes the
  next one refill the span from `mcentral` — ~1843 Ir of slow path, 9.1% of the row.
  Which slot the *collected* op gets depends on how many objects of that class the Go
  runtime's own start-up already took, which varies per process, so no number of
  warmups settles it; it only moves the unlucky phase. The generated harness therefore
  emits an uncollected `benchAlignSpan`, which allocates that same size until the
  allocator hands back an object not adjacent to its predecessor — the first of a
  fresh span — leaving the measured op the second slot of one in every process. That
  is what makes the `go` row reproduce to the instruction (§15, #494).
* **`subtract`** (java, kotlin, python, ts, csharp) — no native symbol (JIT'd/interpreted),
  so run at two rep counts and subtract: `Ir/op = (Ir(R2) − Ir(R1)) / (R2 − R1)`,
  cancelling startup, class loading and JIT compilation exactly. Needs a fixed
  warmup in the harness plus per-runtime pinning (EpsilonGC, `-XX:-TieredCompilation`,
  `-XX:hashCode=2`, …) so the two runs differ in nothing but the rep count.

**The `bench` verb is generated**, part of the `emit: project` backend contract (§8),
IR-driven like `encode`/`decode` and needing no new config key. Hand-written drivers
were rejected: one cannot compile against two generator revisions, and the
API-changing commits are precisely the ones worth measuring.

**Validity is enforced, not assumed.** A `--toggle-collect` matching no symbol is not
an error — callgrind silently reports `Ir = 0`, which reads as an infinite speedup —
so `ir_toggle` refuses zero. And two rep points cannot distinguish a real slope from a
JIT tier transition, so `ir_subtract` takes three and refuses unless the slopes agree
to 1%.

**A row is a `(config, corelib)` pair, so every axis that changes generated code
needs its own row.** Three are covered: the corelib choice (`cpp-cpp`/`cpp-c-cpp`,
`rust-rs`/`rust-rs-no-std`), the TypeScript `int64` mode (`ts-bigint`/`ts-long`), and
`allow_dynamic` (`cpp-c-cpp-dyn`, `rust-rs-no-std-dyn`, `cpp-cpp-static`,
`rust-rs-static`). The last axis now spans BOTH profiles: it chooses *where* a
bounded field's bytes live, and that is a question on a server as much as on a
microcontroller — the maxspeed rows toggle it the other way (static ON against a
heap-backed default), which is why they are named `-static` rather than `-dyn`.
Read every one of them as a pair; the flag has no absolute number, only a
difference against the row it toggles. On the footprint side turning it on trades
static bytes for an allocator, which on `c-cpp` drags in newlib's malloc (`.text`
6589 → 14287) and on bare-metal Rust needs one supplied by the footprint driver at
all. On the maxspeed side the trade runs the other way — fewer per-field
allocations on the decode path, paid for in `sizeof`, since a message then holds
its declared worst case. What no static-section
measurement can show is the heap the dynamic build then needs at runtime.
A fourth is the corelib's own engine where it has one: `python` / `python-native`
(below). Uncovered axes are named in `tests/bench/README.md`: the corelib build
switches (`SOFAB_DISABLE_*`, cargo features, `sofab_no_strict_utf8`) — which is the
footprint story itself — and corelib-ts's `setKernel` seam.

**A fifth axis is not a config at all: the SCHEMA.** Whether a field is bounded is
a property of the message definition, and one whole subsystem is live only where it
is not — the receiver caps of §9.5 govern schema-**unbounded** fields, so on
`vehicle_telemetry`, which bounds every array and every string/blob, no target
emits a single `max_dyn_*` constant, cap argument or guard. The bench measured that
subsystem's cost as zero for as long as it existed, in both directions. `rows.json`
therefore takes a per-row `schema`/`payload`/`message`, and four rows use it:
`cpp-cpp-unbounded`, `zig-unbounded`, `go-unbounded` and `rust-rs-unbounded`, one
per enforcement shape in §9.5's table (into the reads; split; via the collectors;
entirely generated), each with the same config as its bounded sibling and all four
`toggle` rows, i.e. one op apiece. **The pair is not a difference**: the two rows
measure different messages, so the sibling is a control that must stay still, not a
baseline to subtract. The footprint rows have no unbounded twin because their
profiles reject an unbounded field at schema-validation time — the same fact as
§9.5's "their caps are inert". `tests/matrix/bench_rows_test.go` asserts on the IR
that the default schema stays fully bounded and that a row-level schema is unbounded
in all three kinds *and* keeps a bounded twin of each, so the rows cannot quietly
stop measuring what they are named for.

**What ran is recorded, not assumed.** The header carries the corelib SHAs and the
`## toolchain` table the compiler versions, because each moves numbers with the
generator unchanged. `sofab-engine` is the same idea one level up: corelib-py picks
between its pure-Python classes and its Cython accelerator at *import* time, silently,
and the two turn out to be **7.2× (encode) / 4.8× (decode)** apart — far too much for
one row to stand for both, and for years only the fallback was measured (an
accelerator perf release moved the row by zero instructions). Both are measured now,
`python` and `python-native`, each pinning its own engine because they share a corelib
checkout, and each row's actual engine is written into the table. `python-native`
verifies `sofab.IMPL` before reporting: the extension is `optional=True`, so a failed
compile is not a failed build, and a row that silently degraded would report the pure
cost under the native name. See `tests/bench/README.md`.

**The c/cpp footprint rows count bytes, not names, and count what the driver
inlines** (generator#611). They sum the SofaBuffers symbols of a linked,
`--gc-sections`'d image (`tests/bench/lib/sum_syms.py`), and two things about that
sum must stay invariant under an inlining decision, since GCC's inliner is not
something a generator change controls. First, one body is counted once: symbols are
grouped by `(address, size)`, so a C++ constructor's C1/C2 aliases — which GCC emits
or replaces with a single local `.isra` clone depending on the rest of the image —
cost the same either way (summing per name had over-counted 690–800 B per cell).
Second, the C++ driver's root `reset()` is counted net of a skeleton build of the
same driver with no SofaBuffers call, not excluded: GCC inlines the message's
constructor, `encodeTo` and `try_decode` into it (~4 KB on `cpp-c-cpp-dyn`), and
code moving between `reset()` and a named symbol must not move the row. Wrapping the
calls in `noinline` functions was measured as the alternative and rejected — the
barrier changes the compiled program (−414 B on one cell) instead of measuring it.
The `c` driver keeps its root excluded because nothing can inline into it (separate
TU, no LTO, extern calls only). Checked by perturbing only the compiler's decisions
(`-fno-ipa-sra`, `-fno-inline-functions-called-once`): the corrected rows track the
whole image's `.text` delta to within 8 B, where the old ones were off by up to
474 B. Rows before and after that change are not comparable.

**Not measured / known gaps** (properties of the targets, not the harness): the C++
`footprint` profile cannot build freestanding (the generated header pulls in
`<string>`/`<vector>`), and AVR cannot host any fp64 schema. Both are recorded in
`tests/bench/README.md`.
