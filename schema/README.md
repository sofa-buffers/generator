# SofaBuffers Message Definition Schema

This folder holds the JSON Schema that validates SofaBuffers **message definition
files** (the YAML/JSON a user writes to describe their messages).

| File | Purpose |
|---|---|
| [`sofabuffers-schema-v1.json`](sofabuffers-schema-v1.json) | Schema **v1** — JSON Schema **draft-07**. Authoritative description of the definition format. |

> **Read this whole file before reimplementing the validator.** The schema does
> **not** stand alone: correct validation depends on three things the bare JSON
> Schema cannot express — `$data` cross-field rules, six **custom keywords**
> (`uniqueIds`, `uniquePositions`, `defaultMatchesEnum`, `defaultIdMatchesUnion`,
> `blobDefaultLength`, `int64Range`), and a **dereference-then-validate** step.
> A stock draft-07 validator will silently accept definitions the reference
> implementation rejects. These extra checks are specified in
> [§ Validation contract](#validation-contract) and **must be ported**.

---

## Definition file structure

A definition document has this top level (it must contain `$defs`, `messages`, or both):

```yaml
version: 1            # const 1
$defs:                # optional: reusable, $ref-able definitions
  type:     { <Name>: { type: <type>, ... } }   # numbers, boolean, string, blob, array
  struct:   { <Name>: { <field>: {...} } }
  union:    { <Name>: { <option>: {...} } }
  enum:     { <Name>: { <KEY>: <int> | { value: <int>, description: "" } } }
  bitfield: { <Name>: { <FLAG>: { pos: 0..63, default?: bool } } }
messages:             # each key = a message name
  <MessageName>:
    summary: "..."    # optional
    payload:          # required; field-id uniqueness enforced here (see below)
      <fieldName>:
        id: 0         # REQUIRED, unique within the parent, 0 .. 2^31-1
        type: <type>
        # ...type-specific constraints + metadata...
```

All names match `^[A-Za-z][A-Za-z0-9]*(_[A-Za-z0-9]+)*$`: letters and digits,
starting with a letter, with single underscores between them (no `__`, no
trailing `_`). Two more rules keep every generated identifier distinct; they
cannot be written as JSON Schema, so only `sofabgen` checks them:

- Names in one scope (a payload, a struct, a union's options, an enum's
  constants, a bitfield's flags) must differ in more than case and
  underscores: `foo_bar` and `fooBar`, or `x` and `X`, cannot be siblings.
- Messages and all `$defs` categories share one scope, so a message `Point`
  and a struct `point`, or a struct `P` and an enum `P`, cannot coexist.

The same name in different scopes is fine: a field `a` in two messages, or a
message `m_a` next to a message `m` with a field `a`.

Objects are **closed**
(`additionalProperties: false`) almost everywhere, so typos and stray keys are
rejected rather than ignored.

### Field types

| `type` | Notes / constraints |
|---|---|
| `u8 u16 u32 u64` | unsigned ints; optional `default` (range-checked per width). For `u64`, a `default` beyond 2^53 must be a **JSON string** (exact) — see §8 |
| `i8 i16 i32 i64` | signed ints; optional `default` (range-checked per width). For `i64`, a `default` beyond ±2^53 must be a **JSON string** — see §8 |
| `fp32` `fp64` | floats; optional `default` (finite real number); optional `decimals` (0–15) |
| `boolean` | optional `default` |
| `string` | optional `maxlen`, optional `default` |
| `blob` | optional `maxlen`; `default` is base64, and `""` is the empty blob |
| `array` | `items` describes one element, optional `maxcount` says how many the array holds at most (required only by no-heap targets, like `maxlen`), optional `default`, optional `unit` / `decimals` (see below). See [Arrays](#arrays) |
| `enum` | inline map or `{ $ref }`; values are **signed 32-bit** and may be negative (signed zig-zag varint on the wire — see below); `default` must match a value |
| `bitfield` | inline `bits` map or `{ $ref }`; each flag has `pos` 0–63 + optional `default` |
| `struct` | nested; `fields:` inline or `{ $ref }`; recursive |
| `union` | `oneof:` inline or `{ $ref }`, at least one option; optional `default_id` — the option a fresh union holds; **omitted, it is the option with the lowest id**. A `string`/`blob`/`array` option takes no non-empty `default` (see [§7.1](#71-union-options)) |

### Arrays

`items` describes **one element**; `maxcount` stands beside it and belongs to the
**array**. The array holds `0 .. maxcount` elements, and its length is what a
message carries; without a `maxcount` it is unbounded.

```yaml
samples:              # up to 8 numbers
  id: 0
  type: array
  maxcount: 8
  items: { type: u16 }

names:                # up to 4 strings of up to 16 bytes each
  id: 1
  type: array
  maxcount: 4
  items: { type: string, maxlen: 16 }

matrix:               # up to 2 rows of up to 3 numbers each
  id: 2
  type: array
  maxcount: 2         # rows
  items:              # one row, which is an array itself
    type: array
    maxcount: 3       # numbers in a row
    items: { type: fp32 }
```

The element `type` is a number, `boolean`, `string`, `blob`, `enum`, `bitfield`,
`struct`, `union` or `array`. An element carries what its type needs, as a field
does: `maxlen`, `enum`, `bits`, `fields`, `oneof` with `default_id`, or `maxcount`
with `items`.

### Shared definitions

`$defs` holds what several fields or messages use. A `$ref` names one definition
in it, in this file or in another one (`common.yaml#/$defs/struct/Point`).

**Named types.** `$defs/type` names a number, a `boolean`, a `string`, a `blob` or
an `array`, and a field or an array element uses it as its `type`:

```yaml
$defs:
  type:
    Temperature: { type: i16, unit: "°C" }
    DeviceName:  { type: string, maxlen: 16 }
messages:
  HeaterStatus:
    payload:
      name:    { id: 0, type: { $ref: "#/$defs/type/DeviceName" } }
      target:  { id: 1, type: { $ref: "#/$defs/type/Temperature" }, default: 20 }
      current: { id: 2, type: { $ref: "#/$defs/type/Temperature" } }
  HeaterSetTarget:
    payload:
      target:  { id: 0, type: { $ref: "#/$defs/type/Temperature" }, default: 20 }
```

- The **field** sets `id`, `default` and `deprecated`; a named type has none of
  them. A `description` may stand in both, and the field's is used.
- Everything else (`unit`, `decimals`, `maxlen`, `maxcount`, `items`) stands in the
  type only.
- The result is the same as with the type written out. The name does not appear in
  the generated code.

**The other types** are shared where their members stand: `fields: { $ref:
"#/$defs/struct/Point" }`, `oneof: { $ref: ... }`, `enum: { $ref: ... }` and
`bits: { $ref: ... }`. Each is one generated type, used wherever it is named.

**A whole payload** may be a struct: with `payload: { $ref: "#/$defs/struct/Motor" }`
the message carries that struct's fields.

A `$defs` entry may itself be written as a `$ref` — an alias — and then carries
the members of the definition it names: a struct's or union's fields, an enum's
constants, a bitfield's flags. It is generated as its own type with a copy of
them (so an enum alias has the same constants, and therefore the same width, as
what it aliases), and an alias of an alias is followed.

A `$ref` that stands for a **type** must point into the `$defs` group of the
category its site declares: a field's `type`, and `struct` for a whole `payload`
or for a `$defs` struct/union entry written as a `$ref`, since both are id
scopes of members. `type: union` with `oneof: { $ref: '#/$defs/struct/Vec2' }` is
refused — a struct writes every non-default member where a union holds and
writes exactly one option, so the two are different wire contracts and the
declared one wins.

A `$ref` is allowed only in the places this section names, and it must name a
whole definition in `$defs`. Anywhere else, such as for a single field, in `items`
or in `maxcount`, `sofabgen` refuses it. This check runs on the document before
dereferencing.

Common optional metadata on every field: `description`, `deprecated`. **`unit`
is allowed only on the numeric types** (`u8…u64`, `i8…i64`, `fp32`, `fp64`);
floats also allow `decimals`. An `array` field follows the same rule through its
**leaf element type** — the innermost `items.type` under any nested arrays: it
accepts `unit` when that leaf is numeric and `decimals` when it is `fp32`/`fp64`,
and the value then describes each element (`array<array<u16>>` with `unit: mV`
is a matrix of millivolts). An array of any other element type rejects both.
Numeric value-range validation is left to the application, as in protobuf /
FlatBuffers / Cap'n Proto.

`string`/`blob` carry an optional **`maxlen`**. It is optional at the schema level,
but **targets that cannot allocate dynamically (e.g. C `char s[N]`, `no_std` Rust)
require it** to size static storage — so such a backend rejects a `maxlen`-less
`string`/`blob` as a generator-side, per-language check (see PLAN §5.7). The same
applies element-wise to a `string`/`blob` **array** via `items.maxlen`: when it is
present a fixed-storage target can size the elements inline, as a **2-D buffer**
plus the length the wire carries (e.g. C `struct { uint8_t len; char
data[maxcount][maxlen+1]; }`): the leading `len` is what lets the field hold
`0 .. maxcount` elements.

Every field **requires `id`** (a uint in `0 .. 2147483647`) and `type`.

---

## How definition types map to the wire format

`sequence` is a **wire type**, not an authoring type — there is intentionally no
`sequence` keyword in the definition format.

The complete mapping from every definition type to its wire structure — scalars,
the two array forms, arrays of `struct`/`union`/`array` and of
`enum`/`boolean`/`bitfield`, structs, unions, maps, recursive types, and the
empty/default rules — is specified **once** in the
[Message & Marshalling Specification](https://github.com/sofa-buffers/documentation/blob/main/MESSAGE_SPEC.md),
with the byte/bit layout in
[CORELIB_PLAN](https://github.com/sofa-buffers/documentation/blob/main/CORELIB_PLAN.md)
(both in the documentation repo). This README does **not** duplicate them.

Two specifics worth stating here:

- **enum / bitfield declared width:** the generated enum's backing integer is the
  smallest **signed** width (`i8`/`i16`/`i32` — the constants are themselves
  signed 32-bit) covering its value range, and a `bitfield`'s the smallest
  **unsigned** width covering its highest declared `pos`. Those widths are not a
  storage preference: MESSAGE_SPEC §1 makes each the **validity bound** for its
  field, so a wire value outside is INVALID while one inside is valid even where
  no constant names it or it sets an undeclared bit (which is never masked away).
  Every backend derives them identically, so the two types interoperate across
  languages; a target that holds the field *wider* must then enforce the width
  itself.
- **sequence routing / capability:** `struct`, `union`, and arrays of dynamic or
  composite elements (`string`/`blob`/`struct`/`union`/`array`) are emitted as
  sequences, so the generator must route them through the corelib's
  `sequence_begin/end` API and require the `sequence` capability for them (see the
  generator plan). Those same five element kinds are the ones whose array
  `default` is refused (§8.4) — a wrapper sequence has no default form in any
  target. The two rules must name the same set; if you change one, change both.

---

## Validation contract

The reference implementation (the TypeScript POC) validates with **Ajv**,
configured `{ allErrors: true, strict: true, $data: true }`, after **resolving all
`$ref`s**. Plain JSON Schema validation is **not sufficient**. A conforming
validator (e.g. a Go reimplementation) must reproduce **all** of the following.

### 1. Dereference, then validate — but emit with `$ref` intact

The POC dereferences every `$ref` (via `@apidevtools/json-schema-ref-parser`)
**before** validation, so the schema validates the fully-resolved tree. It then
**returns the original, non-dereferenced document** to the code generator, so a
shared `$defs/...` type stays a single shared generated type instead of being
duplicated. Reproduce both halves:

Before that, insert the named types: `type: { $ref: "#/$defs/type/X" }` is replaced
by what `X` says, in the document itself. `unit` and `decimals` of a named element
type go to the field, because an element has none of its own. No later step sees a
named type.

- validate the **resolved** document (a dangling `$ref` thus fails fast), and
- generate from the **unresolved** document (preserve the shared-type graph).

### 2. `$data` cross-field rules (Ajv `$data` extension)

The schema uses Ajv's `$data` to compare one field against another at validation
time. **`$data` is not part of standard draft-07** — a stock validator ignores
these (or fails to compile them), silently dropping the checks. They are:

| Where | Rule |
|---|---|
| `string` `default` | `length(default)` ≤ `maxlen` (when `maxlen` is present) |
| `array` `default` | `length(default)` ≤ `maxcount` (maxItems via `$data`, when `maxcount` is present) |

A Go/other reimplementation that can't run `$data` **must enforce these as
explicit semantic checks** after structural validation.

> `blob` `default` length is **not** a `$data` rule: its default is base64, so the
> base64 *string* length ≠ the decoded *byte* length the bounds apply to. It is
> enforced by the `blobDefaultLength` custom keyword (§5) instead.

### 3. Custom keyword: `uniqueIds`

Applied to a `payload` object; asserts that the `id` of every direct child field
is unique. Reference implementation:

```js
ajv.addKeyword({
  keyword: "uniqueIds", type: "object", schemaType: "boolean", errors: false,
  validate(schema, data) {
    if (!schema) return true;
    const ids = Object.values(data).map(f => f.id);
    return new Set(ids).size === ids.length;
  },
});
```

> **Scope (every id scope):** `uniqueIds` is applied to `messages.*.payload`
> **and** to `#/$defs/struct` and `#/$defs/union`, because ids must be unique
> within **every** parent scope (each sequence is its own id scope). A
> reimplementation must run the uniqueness check over all three, not just the
> top-level payload.

### 4. Custom keyword: `defaultMatchesEnum`

Applied to an `enum`-typed field; asserts the field's `default` is one of the
enum's declared values — **and, when the field declares no `default` at all, that
the enum declares a constant with the value `0`.** Reference implementation:

```js
ajv.addKeyword({
  keyword: "defaultMatchesEnum", type: "object", schemaType: "boolean", errors: true,
  validate(schema, data) {
    if (!schema) return true;                                    // the keyword's own on/off switch
    const values = Object.values(data.enum).map(e => (typeof e === "object" ? e.value : e));
    if (data.default === undefined) return values.includes(0);   // presence test, not truthiness
    return values.includes(data.default);
  },
});
```

> **Use a presence test** (`data.default === undefined` / `!("default" in data)`),
> so a **falsy** default — notably `default: 0`, a common valid enum value — is
> still checked rather than skipped. This keyword reads `data.enum`, so it must run
> **after** `$ref` resolution (a `{ $ref }` enum is only a map of values once
> dereferenced).

> **Why the absent-`default` half.** This keyword is a **schema-authoring** rule
> and not a wire one. On the wire MESSAGE_SPEC §1 bounds an `enum` by the
> **width** its declaration implies — the smallest signed type holding every
> declared constant — so a value inside that width decodes even where the schema
> names no constant for it. What §1 still requires of a *definition* is that a
> field's `default` **name a constant**, and §2 is why the absent case needs the
> same care: a field with no `default` initializes to its type's zero value and a
> sparse encoder omits the field at exactly that value, so an enum
> `{RED: 1, GREEN: 2}` whose field declares no `default` would initialize to `0`
> — a number its own declaration gives no name to — and absence would reconstruct
> that unnamed value on every receiver. That `0` *would* decode, being inside the
> implied width, is beside the point: it never reaches the wire at all, precisely
> because the field is omitted at its default, which is why this is caught at
> generate time and not by a decoder. Give the field a `default` naming one of
> the constants, or give the enum a `0` constant. The rule binds a **field**: an
> `array` of enum needs no counterpart, because nothing is padded to
> `maxcount` — an array with no `default` initializes empty, never to a run
> of zeros. A `bitfield` needs none either: its zero is the "no flags set"
> combination and is always valid.

### 5. Custom keyword: `blobDefaultLength`

Applied to a `blob`-typed field; asserts that the **decoded byte length** of the
base64 `default` does not exceed `maxlen`. (Plain string-length checks would
measure the base64 text, which is ~4/3 longer than the bytes it encodes, so this
cannot be expressed with `$data`/`maxLength`.) Reference implementation:

```js
ajv.addKeyword({
  keyword: "blobDefaultLength", type: "object", schemaType: "boolean", errors: true,
  validate(schema, data) {
    if (!schema || data.default === undefined || data.maxlen === undefined) return true;
    const bytes = Buffer.from(String(data.default), "base64").length;
    return bytes <= data.maxlen;
  },
});
```

> `Buffer.from(.., "base64")` tolerates the whitespace the `default` `pattern`
> allows. A non-JS reimplementation must base64-decode the default (ignoring
> whitespace) and compare the **byte** count to `maxlen`. Skips when `maxlen` is
> absent (it is optional), and uses a presence test (`=== undefined`) on `default`.

### 6. Custom keyword: `uniquePositions`

Applied to a `bitfield` definition (`#/$defs/bitfield`); asserts that every flag's
`pos` is unique, so two flags cannot occupy the same bit. Same shape as
`uniqueIds`, but over `pos`:

```js
ajv.addKeyword({
  keyword: "uniquePositions", type: "object", schemaType: "boolean", errors: false,
  validate(schema, data) {
    if (!schema) return true;
    const pos = Object.values(data).map(f => f.pos);
    return new Set(pos).size === pos.length;
  },
});
```

> Attached to `#/$defs/bitfield`, so it covers **both** an inline `bits` map and a
> `$defs` bitfield reached via `{ $ref }` (after dereferencing).

### 7. Custom keyword: `defaultIdMatchesUnion`

Applied to a `union`-typed field; asserts that `default_id` (if present) matches
the `id` of one of the union's declared options. The union analog of
`defaultMatchesEnum`:

```js
ajv.addKeyword({
  keyword: "defaultIdMatchesUnion", type: "object", schemaType: "boolean", errors: true,
  validate(schema, data) {
    if (!schema || data.default_id === undefined) return true;   // presence test
    const ids = Object.values(data.oneof).map(o => o.id);
    return ids.includes(data.default_id);
  },
});
```

> Reads `data.oneof`, so — like `defaultMatchesEnum` — it must run **after** `$ref`
> resolution (a `{ $ref }` union is only a map of options once dereferenced). Uses
> a presence test so `default_id: 0` (a valid option id) is not skipped.

#### 7.1 Union options

A union holds **exactly one** option (MESSAGE_SPEC §4.2): a fresh union holds
`default_id` at that option's own default, and an omitted `default_id` means the
option with the **lowest id**. Two rules follow, applied to every union — a union
field, a union array element and a `$defs` union alike:

1. **`oneof` declares at least one option.** An empty `oneof` has nothing to hold.
2. **A `string`, `blob` or `array` option declares no non-empty `default`.** An
   encoder writes a held option other than `default_id` **even at its own
   default** — that write is how the receiver learns which option is held — so a
   non-empty default there would be sent in full every time (MESSAGE_SPEC §4.2,
   §6). The empty forms stay legal: `default: ""` and `default: []`.

| definition | error |
|---|---|
| `oneof: {}` | `a union holds exactly one option; "oneof" must declare at least one` |
| `oneof: { s: { id: 1, type: string, default: "ab" } }` | `a union option of type string must not declare a non-empty default` |
| `oneof: { a: { id: 1, type: array, maxcount: 2, items: { type: u8 }, default: [0, 0] } }` | the same for `array` — all-zero is still not empty |

Rule 2 is expressible in stock JSON Schema and the shipped schema carries it
(`$defs/unionOption`); rule 1 is `minProperties: 1` on `$defs/union`. Both are
also enforced by the generator. Like every other check here they run on the
dereferenced document, so a violation inside a `$defs` union is reported at
`#/$defs/union/…` and once at each site that references it.

### 8. Custom keyword: `int64Range`

Applied to an `i64` / `u64` field; enforces the **exact** 64-bit range of its
`default`. JSON/JS numbers are IEEE-754 doubles, so integers past 2^53 lose
precision — therefore the schema accepts the `default` as **`integer | string`**:
a plain number for everyday values (≤ 2^53), or a **JSON string** for exact values
up to the full 64-bit bound. The keyword carries the kind (`"i64"` / `"u64"`) and
checks the value with BigInt:

```js
ajv.addKeyword({
  keyword: "int64Range", type: "object", schemaType: "string", errors: true,
  validate(kind, data) {
    const x = data.default;
    if (x === undefined) return true;
    let big;
    if (typeof x === "string") {
      // A u64 takes the UNSIGNED pattern, the one the schema's own `default`
      // carries: "-0" parses to zero, so the sign test below would wave it
      // through and the literal "-0" would reach the emitted source.
      const re = kind === "u64" ? /^(0|[1-9][0-9]*)$/ : /^-?(0|[1-9][0-9]*)$/;
      if (!re.test(x)) return false;
      big = BigInt(x);
    } else if (typeof x === "number") {
      if (!Number.isSafeInteger(x)) return false;   // imprecise -> require a string
      big = BigInt(x);
    } else return false;
    return kind === "u64"
      ? big >= 0n && big <= 18446744073709551615n
      : big >= -9223372036854775808n && big <= 9223372036854775807n;
  },
});
```

> **Numbers stay simple; strings make it exact.** A small `u64`/`i64` `default`
> can still be written as a plain integer (`default: 42`). A value beyond the
> double-safe range **must** be a string (`default: "18446744073709551615"`) — a
> plain number there is rejected, because it would already have lost precision
> before validation. (The `pattern` on `default` constrains only the string form;
> the keyword does the range check for both.) **YAML note:** an unquoted big
> integer is parsed as a lossy number, so always **quote** 64-bit values past 2^53.
> A reimplementation must parse the string with a big-integer type and range-check
> against the exact 64-bit bounds.

Two rules the keyword above cannot state, because JSON has no way to express them,
and a reimplementation reading a **YAML** document must add both:

- **A number spelled with a decimal point or an exponent is rejected**, even when
  its value is an exact integer. In JSON `1000000.0` and `1000000` are the same
  number and `Number.isSafeInteger` cannot tell them apart, but YAML hands the
  generator a float, which it renders through the shortest decimal form — and that
  flips to exponent notation at 1e6, so `default: 100000.0` emits `100000` while
  `default: 1000000.0` emits `1e+06`. Measured one build per target, `1e+06` does
  not compile in c, cpp, rust, kotlin, csharp or typescript, throws
  `NumberFormatException` at class-init in java, and binds a float to an
  `int`-declared field in python; only go, zig and dart render it correctly. The
  spelling is therefore refused outright, and the error names the integer to write.
- **A negative u64 is refused by SPELLING, not by value.** `"-0"` parses to zero,
  so a sign test on the parsed value passes it, and the literal `-0` then reaches
  the emitted source (`-0` into a Rust `u64` is E0600). The `pattern` on the u64
  `default` above is already the unsigned one, `^(0|[1-9][0-9]*)$`, so a
  reimplementation that applies the documented pattern gets this for free; it is
  the keyword's own string branch that must not fall back to the signed pattern.

#### 8.1 Array-of-`bitfield` element masks

An **array** is the only place a `bitfield` default is written as a **number**: the
field-level form is a set of per-flag booleans (`bits: { LOW: { default: true } }`)
that the generator folds into a mask itself. So `items.type: bitfield` +
`default: [...]` is the one spot where an author spells a mask out, and it is
checked like a `u64`: each element is a **non-negative integer**, or a **quoted
decimal string** for a value the double-safe range cannot carry. A quoted
non-decimal spelling is rejected — write `0x10` unquoted and YAML converts it
before the validator ever sees it — and so is a number with a decimal point or an
exponent, because a bit pattern has no fractional spelling and the generator would
render `1000000.0` into the emitted source as `1e+06`.

The value bound is the **declared mask**: one bit per declared `pos`, and an
element setting any other bit is rejected — `v & ~mask == 0`. That is an
**authoring** bound and nothing else. On the wire MESSAGE_SPEC §1 bounds a
`bitfield` by the **width** its highest declared `pos` implies — positions
`{0, 1, 3}` imply a `u8`, so every value `0..255` is valid whichever bits it
carries, undeclared ones included, and they are never masked away. What an author
may *write* is narrower for a reason of its own: a `default` is what absence
reconstructs (§2), so a default carrying an undeclared bit would pin the field at
a combination the schema gives the author no name to spell and no flag to read it
back with — a mistake worth reporting where it is made. Every combination of the
declared flags is accepted, the zero value included; the mask is **not** every bit
up to the highest declared one, so `bits: {A: {pos: 0}, C: {pos: 2}}` admits `0`,
`1`, `4` and `5` as an element default and nothing else.

**Storage is never the bound.** The same bitfield is held in one byte by six of
the eleven targets, and `default: [255]` is still rejected — not for being too
wide (§1 makes `255` a perfectly valid *wire* value for a bitfield whose highest
`pos` is 3) but for setting bits no flag declares. Which integer a receiver picks
is a footprint decision (§1, a `MAY`) and says nothing about either bound. The
mask is strictly narrower than the width §1 implies — the declared positions all
fit that width by construction — so it also subsumes the 64-bit ceiling:
`18446744073709551616` sets bit 64, which no flag declares.

What a stock JSON Schema validator can check here is the **spelling and the sign**:
the shipped branch carries `"type": ["integer", "string"]`, `"minimum": 0` (the
integer form) and `"pattern": "^(0|[1-9][0-9]*)$"` (the string form). Two bounds
are **generator-side only**:

- the **exact 64-bit top**, for the same reason as §8 — `18446744073709551615` is
  not representable as an IEEE-754 double, so a `maximum` written at that magnitude
  rounds up to 2^64 and admits a value the generator rejects; and the `pattern`
  constrains only the string form anyway;
- the **declared mask** itself, which depends on the sibling `bits` map — not
  something a keyword-free branch can reach, and not expressible as a `maximum`
  either, because the admitted values are a set with gaps rather than an interval.

#### 8.2 Array-of-`u64` / `i64` element defaults

An `items.type` of `u64` or `i64` puts the **same** value in an array that §8 puts
in a field, so it is spelled the same way and checked by the same rule: each
element is an **integer**, or a **quoted decimal string** where the value needs
more than the double-safe range — above 2^63-1 the quoted form is the only
spelling a `u64` element has that every reader of the definition can carry, since
JSON has no unsigned 64-bit number. (A YAML reader that hands the validator an
unsigned integer of its own — as `go.yaml.in/yaml/v3` does — may accept the unquoted
literal too, and the generator does; a reimplementation is not obliged to.)
Everything §8 says applies per element, the two additions above included: no
fractional or exponent spelling, and for a `u64` no sign, so `"-0"` is refused
like any other negative — as is an unquoted `-1`, which is reported for its sign
rather than for its range.

What a stock JSON Schema validator can check here is again the **spelling and the
sign**. The shipped branches carry `"type": ["integer", "string"]` plus, for
`u64`, `"minimum": 0` and `"pattern": "^(0|[1-9][0-9]*)$"`, and for `i64`,
`"minimum": -9223372036854775808` and `"pattern": "^-?(0|[1-9][0-9]*)$"`. Two
bounds stay **generator-side only**:

- the **exact 64-bit top**, for the reason §8 and §8.1 both give — neither
  `18446744073709551615` nor `9223372036854775807` is representable as an IEEE-754
  double, so a `maximum` written at either magnitude rounds *up* (to 2^64 and 2^63)
  and admits a value the generator rejects, while reading as if the range were
  covered. The `i64` floor `-9223372036854775808` **is** exact, so it stays;
- the **decimal-point / exponent refusal**, which JSON cannot express at all.

> Before this rule existed the two halves disagreed in both directions: the Go
> validator accepted **any** string for a `u64` element (`"nonsense"` reached all
> eleven backends verbatim), while the shipped branch accepted **no** string at
> all — so it rejected `tests/matrix/corpus/defs/arrays.yaml`, a definition in the
> generator's own corpus, for spelling `18446744073709551615` the only way it can
> be spelled.

#### 8.3 The decimal-point / exponent refusal covers **every** integer default

The first of §8's two YAML-only rules is not specific to a 64-bit type. It applies
wherever the definition declares an **integer** and the author writes a number with
a decimal point or an exponent:

| where | example |
|---|---|
| a `u8`…`i32` field `default` | `{ type: u32, default: 1000000.0 }` |
| a `u8`…`i32` array element | `items: { type: u32 }, default: [1000000.0]` |
| an `enum` field `default` | `{ type: enum, enum: {...}, default: 1000000.0 }` |
| an `enum` array element | `items: { type: enum, ... }, default: [1000000.0]` |
| a `u64`/`i64` field `default` or array element | §8, §8.2 |
| an array-of-`bitfield` element mask | §8.1 |

The reason is the same in all six rows and has nothing to do with width: the
generator carries the decoded value into the emitted source, and a float renders
through the shortest decimal form, which flips to exponent notation at 1e6. So
`default: 100000.0` emits `100000` and compiles everywhere, while
`default: 1000000.0` emits `1e+06` — measured on this tree into a 32-bit member as
`.a = 1e+06` (c), `a: 1e+06` (rust, `E0308`), `new int[]{1e+06}` (java, *incompatible
types*), and the same shape in the other eight. A rule that accepted a float only
below a threshold nothing in the schema names would be worse than one that refuses
the spelling, so the spelling is refused and the error names the integer to write.

This is invisible to a JSON reader — `1000000.0` and `1000000` are the same JSON
number, and the shipped `"type": "integer"` branches accept both — which is exactly
why it is written down here. A **YAML** reimplementation has to add it by hand, at
every site above; there is no keyword that can carry it.

Not covered, deliberately: `fp32`/`fp64` defaults (a float is the point), and
schema *knobs* rather than defaults — `maxcount`, `maxlen`, `decimals`, `pos`,
`default_id`, enum member values — which are coerced to an integer and never echoed
into the emitted source, so their spelling cannot reach a compiler.

#### 8.4 An array element that is lowered to a **wrapper sequence** takes no `default` at all

The three sub-sections above all answer *how* an array element default is
spelled. This one says where there is no such thing to spell.

The set is **not** "composite" in the narrow sense. It is exactly the five
element kinds the sequence-routing rule near the top of this document already
names — *"arrays of dynamic or composite elements (`string`/`blob`/`struct`/
`union`/`array`) are emitted as sequences"* — and exactly the complement of the
native element kinds (`u8`…`i64`, `fp32`, `fp64`, `boolean`, `enum`, `bitfield`),
which are the kinds a backend materializes into a real initializer. When
`items.type` is one of those five, the array field takes **no `default` key**.
Writing one is an error, whatever it contains, an empty sequence included.

| written | verdict |
|---|---|
| `items: { type: string, maxlen: 8 }, default: ["a", "b"]` | `an array of string takes no default` |
| `items: { type: blob, maxlen: 4 }, default: ["AAE="]` | `an array of blob takes no default` |
| `items: { type: struct, fields: {...} }, default: [{ x: 7 }]` | `an array of struct takes no default` |
| `items: { type: union, oneof: {...} }, default: [{ p: 7 }]` | `an array of union takes no default` |
| `items: { type: array, items: {...} }, default: [[1, 2]]` | `an array of array takes no default` |

This is a **refusal, not a feature removal**. No target has ever emitted such a
default. Measured on this tree, one generation per target, for all twelve:

- `items: { type: array, items: { type: u64 } }, default: [["nonsense", 1000000.0]]`
  — all eleven code backends (c, cpp, rust, go, java, kotlin, csharp, typescript,
  python, zig, dart) generate the member with **no initializer at all**; grepping
  each output tree for `nonsense` and for `1e+06` finds nothing, while `docs`
  prints `[["nonsense", 1e+06]]` into `message.html`. `array<struct>` and
  `array<union>` behave identically.
- `maxcount: 2, items: { type: string, maxlen: 16 }, default: ["zzmarkerzz"]` and the
  `blob` twin — same result, and this is the half that looks like it should work,
  because a string element default *is* a plain scalar literal. It is not
  emitted either: cpp constructs `std::vector<std::string> strs = {}` (and the
  same in `reset()`), go declares `Strs []string` and resets it to `m.Strs[:0]`,
  rust `strs: Vec::new()`, java `new ArrayList<>()`, ts `strs: string[] = []`,
  zig `&.{}`, dart `<String>[]`, and the C backend emits no defaults struct for
  the field at all. The marker string appears in exactly one output tree: `docs`.
  The control in the same message, `items: { type: u32 }, default: [7654321, 1]`,
  reaches **all twelve**.

The omission test tells the same story: a backend compares a native array against
its declared default (`!slices.Equal(m.Ctrl, []uint32{7654321, 1})` in go) but
compares a wrapper-element array against **empty** (`len(m.Strs) == 0`). So the
declared value is not merely un-materialized at construction — nothing in the
generated code ever refers to it.

So the value was already being discarded; the only thing the rule changes is that
the author is told, instead of the generated *documentation* claiming a default
the generated *code* never produces.

Implementing the shape instead would mean a wrapper-sequence initializer form in
eleven renderers, plus — for the struct and union members of the set — a spelling
rule for an element value that the definition language does not have. A
field-level `struct` or `union` takes no `default` either (the closed key set for
those two field types does not list one, which is why the defect exists only
inside `items`).

Unlike §8.1–§8.3, this rule **is** expressible in stock JSON Schema, so it is
enforced in both halves rather than in the generator alone: the `array` branch of
the shipped schema carries an
`if items.type ∈ {string, blob, struct, union, array}` → `then not required
default`. The `string` and `blob` array-`default` branches that stood beside it
before generator#497 are gone: they blessed a shape no code backend emits, so the
two halves of the contract disagreed with each other.

An array *of* such an element is otherwise entirely normal — the corpus generates
`array<string>`, `array<blob>`, `array<struct>`, `array<union>` and nested rows at
depth 2 and 3 for every backend. Only the `default` key is refused.

### 9. Hard-gate semantics

Validation is an all-or-nothing gate: on any violation, the tool emits a clear,
located error, exits non-zero, and produces **no output**. Invalid definitions are
never code-generated. Run with `allErrors: true` so the report lists every problem
at once.

---

## Notes for a reimplementation (summary checklist)

A validator is only conformant if it does **all** of:

- [ ] enforce the structural schema (types, ranges per width, closedness, required `type` + `id`);
- [ ] enforce the `$data` rules of §2 (string default ≤ maxlen, array default-count);
- [ ] enforce `id` **uniqueness in every id scope** — payload **and** nested struct/union (the schema attaches `uniqueIds` to all three);
- [ ] enforce enum-default membership with a **presence** (not truthiness) check (§4);
- [ ] enforce `blob` **default byte-length** by base64-decoding and comparing to `maxlen` (§5);
- [ ] enforce `bitfield` **`pos` uniqueness** across a bitfield's flags (§6);
- [ ] enforce `union` **`default_id` membership** against the declared option ids (§7);
- [ ] refuse an **empty `oneof`**, and a **non-empty `default`** on a union option of type `string`, `blob` or `array` — in a union field, a union array element and a `$defs` union alike (§7.1);
- [ ] treat an omitted `default_id` as the option with the **lowest id** (§7.1);
- [ ] enforce **exact 64-bit range** for `i64`/`u64` `default`s, accepting an integer or string and range-checking with a big-integer type (§8);
- [ ] enforce **array-of-`bitfield` element defaults** as non-negative decimal masks — an integer or a quoted decimal string, within the bitfield's **declared mask** (one bit per declared `pos`, which subsumes the exact 64-bit top), an authoring bound narrower than the wire one §1 states (§8.1);
- [ ] enforce **array-of-`u64`/`i64`** element defaults by the same rule as the field default of that type — an integer or a quoted decimal string, exact-64-bit-range-checked, no fractional or exponent spelling, and no sign for a `u64` (§8, §8.2);
- [ ] enforce **enum values are signed 32-bit** (`-2147483648 … 2147483647`), values and `default` alike;
- [ ] refuse a **decimal-point or exponent spelling** for *every* integer default — narrow scalars, enums, their array elements, `u64`/`i64` and bitfield masks alike — and name the integer to write (§8.3);
- [ ] refuse a **`default` on an array whose `items.type` is `string`, `blob`, `struct`, `union` or `array`** — all five are lowered to a wrapper sequence, and no target has a default form for one; these are the same five kinds the sequence-routing rule names, and the complement of the native element kinds (§8.4);
- [ ] refuse a `$ref` at any place the field types section does not name, before dereferencing;
- [ ] resolve `$ref` before validating, but keep `$ref` for generation;
- [ ] fail closed: located error, non-zero exit, no output.
