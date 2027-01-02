# Per-language config options

Each file here documents the options for one `sofabgen` target — the keys you
may set under `targets.<lang>` in your config. The config schema
(`schema/sofabgen-config-schema.json`) is **closed** and lists **only honored
options**: every key it accepts changes generator behaviour, and unknown keys
are rejected at load time rather than silently ignored.

## Generic options — `generic:`

Shared options live in the top-level `generic:` block and apply to every
target; a per-target value overrides the `generic` value for that target
(precedence: built-in default < `generic` < `targets.<lang>`).

| Option | Type | Default | Effect |
|--------|------|---------|--------|
| `emit` | `sources` \| `project` | `sources` | `sources`: just the message-type source files. `project`: additionally scaffold a buildable project — build files plus a canonical-JSON conformance harness. Also settable per target. |
| `namespace` | string | per-language | Namespace wrapping the generated types, for targets that have one (C++, C#). Deliberately not defaulted generically — each backend applies its idiomatic default (C++ `message`, C# `Message`). |
| `input_dir` | string | — | Directory of message definitions to generate from; all its definition files (`.yaml`, `.yml`, `.json`) form one schema, generated together. The CLI `--in` flag overrides it (with a directory or a single file). |
| `output_dir` | string | — | Directory the generated files are written to. The CLI `--out` flag overrides it. |
| `run_formatter` | `off` \| `auto` \| `require` | `off` | Whether `sofabgen` may run the target's canonical formatter over the files it just generated — `rustfmt` for `rust`, `dart format` for `dart`, `ruff format` for `python`, `prettier` for `typescript`. `off`: no external program is ever spawned, so the output depends on your definitions and this config alone. `auto`: format when the tool is installed, otherwise write unformatted output and note it on stderr. `require`: format, and fail the run when the tool is missing or refuses. The CLI `--format` flag overrides it. Targets whose formatter is a library (`go`) or whose emitter already produces canonical layout (`zig`) are formatted either way, whatever this says. A target with no canonical formatter at all (`c`, `cpp`, `java`, `kotlin`, `csharp`, `docs`) has nothing to run, so the key is inert there, `require` included. It is called `run_formatter` rather than `format` because `format` is the `docs` target's own option (`format: html`), and a generic key may not reuse a per-target name — the two would read as each other. |
| `tool_banner` | string | `sofabgen` | Tool name stamped into every generated file header. |
| `license` | string | none | SPDX identifier for the `SPDX-License-Identifier` header stamped into every generated file (e.g. `MIT`, `Apache-2.0`, `LicenseRef-Acme`). Unset or `none` emits no SPDX line. |
| `max_dyn_array_count` | integer | 65536 server / 16384 client | Receiver-side decode limit: maximum element count accepted for an **unbounded** array (no schema `maxcount`). Exceeding it fails the decode with the corelib's `LimitExceeded` error — never a clamp. Schema-bounded fields are governed by their own bound (#100); a field that legitimately needs more gets an explicit schema bound. Inert on statically bounded targets (`c`, `cpp` `corelib: c-cpp`, rust `no_std`). |
| `max_dyn_string_len` | integer | 1 MiB server / 256 KiB client | Receiver-side decode limit: maximum byte length for an **unbounded** string (no schema `maxlen`); checked at the length header, before the payload is buffered or allocated. Same semantics as above. |
| `max_dyn_blob_len` | integer | 4 MiB server / 1 MiB client | Receiver-side decode limit: maximum byte length for an **unbounded** blob (no schema `maxlen`); checked at the length header. Same semantics as above. |
| `max_message_size` | integer | `4096` | Ceiling on a message's encoded size, in bytes. Two roles. **Fallback:** a message with an unbounded field has no computable worst case — the generated code then emits this value as `MAX_SIZE_LIMIT` and aliases `MAX_SIZE` to it, so the number is visibly *imposed* rather than *derived*. **Budget:** when set explicitly it is also checked — a schema whose computed worst case exceeds it **fails generation**, which is where a message too large for the target transport belongs. A message the schema *does* bound keeps its exact computed size; this key never replaces a number the schema can supply. Documented here because its meaning is one thing everywhere, but it is a **per-target key**: the closed schema accepts it under `targets.<lang>` only, and `generic.max_message_size` is rejected at load. |

### The `max_dyn_*` defaults

**There is no unset state and no unlimited mode.** Every target carries a finite
default for all three keys; setting one overrides that target's default, and the
`generic:` / per-target override mechanism is unchanged.

| Tier | Targets | `max_dyn_array_count` | `max_dyn_string_len` | `max_dyn_blob_len` |
|---|---|---|---|---|
| Server / native | `go`, `java`, `csharp`, `python`, `rust` (std), `cpp` (`corelib: cpp`), `zig` | 65536 | 1 MiB | 4 MiB |
| Client | `typescript`, `dart`, `kotlin` | 16384 | 256 KiB | 1 MiB |
| Statically bounded | `c`, `cpp` (`corelib: c-cpp`), `rust` (`rs-no-std`) | inert — see below | | |

The numbers are an **amplification barrier, not application policy**: a ~10-byte
message claiming `count = 2^31` would otherwise ask for a 2 GB allocation, and
65536 takes five orders of magnitude off that. Tightening them further buys
little against that attack while rejecting ordinary traffic, so an
application-tight bound belongs in the **schema** (`maxcount`/`maxlen`), where it is
visible to both peers and enforced as `INVALID` everywhere. The client tier sits
one order of magnitude down because a browser tab or a phone process has a
smaller memory budget than a server — and TypeScript pays 2× on strings, a byte
cap on the wire becoming UTF-16 in memory.

**A skipped field is never capped.** These limits bound what a decode
*allocates*, and a field the decoder walks past allocates nothing — an unknown
id, or a declared id whose wire type contradicts the schema. A message carrying
an over-cap field the receiver never reads still decodes, so adding an unbounded
field to a schema does not break older receivers whose cap is smaller than it.

Note the unit on `max_dyn_array_count`: it is an **element** count, never a byte
budget. 65536 `u64` elements is 512 KiB; 65536 elements of a nested object type
is 65536 × the element's size.

On the statically bounded targets every string, blob and array must declare a
`maxlen` or `maxcount` — generation fails otherwise — so no field a cap could govern
can exist and the keys change nothing.

## Per-target options — `targets.<lang>:`

| Target | Doc | Options of its own |
|--------|-----|---------------------------|
| `c` | [c.md](c.md) | `symbol_prefix` |
| `cpp` | [cpp.md](cpp.md) | `corelib`, `allow_dynamic`, `namespace` |
| `rust` | [rust.md](rust.md) | `corelib`, `no_std`, `allow_dynamic`, `heapless` |
| `go` | [go.md](go.md) | `package`, `module_path`, `go_version` |
| `python` | [python.md](python.md) | — |
| `java` | [java.md](java.md) | `package` |
| `kotlin` | [kotlin.md](kotlin.md) | `package` |
| `csharp` | [csharp.md](csharp.md) | `namespace` |
| `typescript` | [typescript.md](typescript.md) | `int64` |
| `zig` | [zig.md](zig.md) | — |
| `dart` | [dart.md](dart.md) | — |
| `docs` | [docs.md](docs.md) | `format` |

Each per-target file documents **only** the keys in the right-hand column. The
generic options above apply to every target and are documented here alone.

Two exceptions to that, both enforced by the closed schema:

- **`c` does not accept the `max_dyn_*` limits.** They cap fields the schema
  leaves unbounded, and this target has none — every string, blob and array must
  declare a `maxlen` or `maxcount`, or generation fails. The schema bound already
  *is* the limit.
- **`docs` accepts only `format`.** There is no code and no project to scaffold,
  so `emit` and the rest do not apply.
