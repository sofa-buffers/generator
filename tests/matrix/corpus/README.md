# Definition corpus (M7)

Corner-case SofaBuffers definitions, exercised hermetically by `tests/matrix`
(`go test ./tests/matrix/`):

- **`defs/`** — valid definitions. Each one is validated, lowered to an IR, and
  **generated across every registered language backend** (with a parse check on
  the Go output). Covers: scalar boundaries, `fp` `decimals`, strings/blobs
  (incl. without `maxlen`), every array kind (numeric, array-of-string,
  array-of-blob) — including a `u64` array whose element defaults run past
  2^63-1, the only element default that does not fit the **signed** 64-bit
  carrier some targets back a `u64` with, and which each backend therefore has
  to re-spell inside a per-instance array initializer, in both the quoted
  spelling and the unquoted one generator#484 made reachable — wrapper-sequence
  **elements** in fixed/dynamic pairs
  (`seq_elements.yaml`), nested wrapper **rows** at depth 2 and 3 with their
  native-row control (`nested_rows.yaml`), enums (shorthand + object form,
  negative values), bitfields (pos 0 and 63, both defaulted so a pos-63 mask
  reaches each backend's default renderer, plus arrays of bitfield — the one
  place a mask is written as a **number** — in every accepted spelling, and a
  narrow bitfield whose mask fills its one-byte backing; `named_kinds.yaml`
  carries both kinds at both edges of every declared width — i8/i16/i32 for an
  enum, u8/u16/u32/u64 for a bitfield — in every position a backend binds them
  at, plus a field named like its type, an inline type folding like a `$defs`
  name and reserved constant/flag names, and is the schema the golden gate
  pins for them), nested structs, unions
  (`unions.yaml`: `default_id` on a non-first and on a struct option, an omitted
  `default_id` meaning the lowest option id, a `$defs` union used with two
  different `default_id`s — which analysis splits into one generated type per
  `default_id` — a union of unions, an
  array of unions and a union element two array levels down, non-contiguous
  option ids, and the explicit empty `""` / `[]` option defaults that stay legal;
  `union_split_names.yaml` adds unions spelled like the variant names the
  generator used to derive, which every target must now build — the wider
  name-collision schema is `tests/conformance/lib/names.yaml`),
  large/non-contiguous field ids, metadata
  (`deprecated`/`unit`/`description`), named types (`named_types.yaml`), and
  `$ref` reuse — within one message
  (`multi_ref.yaml`) and across messages (`shared_defs.yaml`: every `$defs`
  kind used by two messages, which a target writing a file per message must
  still define once).
- **`invalid/`** — definitions that **must be rejected** by the hard gate
  (duplicate ids, out-of-range defaults, enum/union default mismatch, bitfield
  pos collision, blob/string default over `maxlen`, oversize/negative u64,
  array default-count mismatch, every misspelling of an array-of-bitfield
  element mask — negative, the quoted `-0` whose *value* is zero, fractional,
  quoted hex, past 64 bits, past the bitfield's own backing width — the same
  misspellings of a `u64`/`i64` **array element** and of the `u64` field
  `default` they share a rule with (a non-decimal or hex string, past 64 bits,
  negative, the quoted `-0`, an exact-valued float that would render `1e+06`,
  and a leading zero javac would read as octal), the same
  exact-valued float on a `u32` and on an `enum` — field `default` and array
  element alike, the sites that share the spelling refusal without sharing the
  64-bit range check, unknown
  keys, bad names, `decimals` > 15,
  `items.maxlen` on a numeric array, array-of-struct, a `default` on an array
  whose element type is lowered to a **wrapper sequence** — `string`, `blob`,
  `struct`, `union` or a nested `array`, the five kinds no backend emits an
  initializer for — an empty union `oneof`, a non-empty `default` on a
  `string`/`blob`/`array` union option (field, element and `$defs` union), a
  name breaking one of the three naming rules — `__` in a name
  (`name_double_underscore.yaml`), sibling names that differ only in case or
  underscores (`name_case_twins.yaml`), a message and a `$defs` type sharing a
  fold (`name_top_level_scope.yaml`) — recursive `$ref`, a
  cross-file `$ref` to a missing definition, …).
- **`shared/`** — definitions referenced from `defs/` via **cross-file `$ref`**
  (e.g. `common.yaml`); not validated standalone.

### Round trip

The `go test` run above only generates. Every language's conformance suite
(`tests/conformance/<lang>/run.sh`) additionally builds each definition in
`defs/` and each file under `examples/messages/realworld/` and **runs it**:
`tests/conformance/lib/check_corpus_roundtrip.py` derives a value-filled message
for every message from the resolved IR, encodes and decodes it through the
suite's harness on both decode surfaces and compares the result as data. A
definition a profile cannot hold is listed as an exclusion with its reason in the
suite's output, never skipped silently.

### `$ref` coverage

- `defs/multi_ref.yaml` — one `$defs` type referenced four times → a single
  shared generated type.
- `defs/cross_file.yaml` — `$ref` into `../shared/common.yaml`, including a
  definition (`Bounds`) whose own same-file `$ref` to `Vec3` is pulled in
  transitively; `Vec3` ends up shared across uses.
- `invalid/recursion.yaml` — a self-referential `$ref`; rejected, because a
  recursive value member has no finite size for the generated types.
