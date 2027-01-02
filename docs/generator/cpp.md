# C++ target — `targets.cpp`

Emits one class per message and named type. Two corelibs are available and the
choice decides the whole profile — throughput or footprint.

## Options

| key | type | default | effect |
|---|---|---|---|
| `corelib` | `cpp` \| `c-cpp` | `cpp` | Which C++ corelib the generated code targets. |
| `allow_dynamic` | boolean | depends on `corelib` | Storage for schema-bounded fields: dynamic containers or fixed-capacity inline ones. |
| `namespace` | string | `message` | The namespace wrapping the generated types. |

The generic options apply here too; see the [generic config](README.md).

## `corelib`

| value | runtime | profile |
|---|---|---|
| `cpp` | `corelib-cpp`, header-only C++20 | throughput; dynamic containers |
| `c-cpp` | the C++ wrapper over `corelib-c-cpp` | footprint; heap-free, fixed capacity |

Both need a C++20 compiler for the generated headers (`std::bit_cast`, which
compares a float field, and each element of a float array, with its default by
bit pattern, so `-0.0` is not the default `0`). The two produce **identical wire bytes**. What differs is what the generated
code costs at runtime and what the schema must declare.

The generated API is the same either way, down to how `try_decode` treats the
destination you hand it: it is put back to its declared defaults (`reset()`) and
then decoded into directly, so it can be reused across messages without carrying
anything over. On a rejected input it holds the fields decoded before the error
— never an older message's — so check the result before reading it.

`reset()` itself differs in how it gets there, and only in that: with `c-cpp` and
static storage, where every field is inline, it reconstructs the object in place
instead of assigning field by field — the same values, and references to the
object stay valid. Everywhere else it clears each container in place, so a
reused destination keeps the buffers it has already allocated — see *Reusing a
destination* for what that does and does not cover.

**`c-cpp` requires a fully bounded schema.** Every `string`, `blob` and `array`
must carry a `maxlen` or `maxcount`; an unbounded field fails generation rather
than falling back to the heap. That is the point of the profile — the storage a
message can occupy is known at compile time.

**`cpp` accepts either.** A bounded field can still be given fixed storage (see
`allow_dynamic`); an unbounded one stays in a `std::string` / `std::vector`.

## `allow_dynamic`

Decides the **storage of schema-bounded fields only**. The wire is identical
either way — this is never a format or API decision.

| value | a `maxlen: 32` string becomes |
|---|---|
| `true` | `std::string`, holding what the message actually carries |
| `false` | `sofab::FixedString<32>`, inline and heap-free |

Arrays and blobs follow the same split: `std::vector<T>` / `sofab::InlineVector<T, N>`
and `std::string` / `sofab::FixedBytes<N>`.

**A `boolean` array's element `T` is `std::uint8_t`, not `bool`**, in both storage
modes. The member itself is the decode destination, and `std::vector<bool>` — the
bit-packed specialisation, with no `data()` — cannot be one. It is still a truth
value (`0` is false, anything else true) and still appears as `true`/`false` in
JSON; only the C++ element type differs.

- **Decode.** Every element is stored as `0` or `1`: any non-zero wire value,
  however wide, decodes to `1`.
- **Encode.** Every element is written as it is stored. Keep elements at `0` or
  `1` so the message carries the canonical `true`.

**The default depends on `corelib`** — `false` for `c-cpp` (an embedded target
has no heap to spare), `true` for `cpp` (a server target would rather allocate
what a message carries than its declared worst case).

Two things worth knowing before switching it on under `corelib: cpp`:

- **Unbounded fields are unaffected.** They have no bound to size storage from,
  so they stay dynamic. The switch applies per field, wherever a bound exists —
  which means static storage can be turned on without changing the schema.
- **A declared bound is honoured whatever its size.** There is no threshold above
  which a large `maxlen` silently falls back to the heap, so `maxlen: 1048576`
  really does put a megabyte inline. Setting `allow_dynamic: false` makes every
  declared bound a decision about `sizeof`.

### A value past its bound

The two storage modes treat a value longer than its `maxlen` or `maxcount`
differently, because they see it at different times:

- **`std::string` / `std::vector`** can hold any length, so encode checks it
  and refuses the message: `encode()` and `encodeTo()` return
  `sofab::Error::InvalidArgument` and hand back no bytes, and a stream passed
  to `serialize()` reports the same code (`ok()` is false).
- **`FixedString<N>` / `FixedBytes<N>` / `InlineVector<T, N>`** cannot
  hold more than `N`, so they shorten the value when you assign it, and
  encode then writes the shortened value. A string is cut at `N` bytes and
  never inside a UTF-8 character. `push_back` past `N` drops the new element
  and keeps the ones already stored.

Integer, enum and bitfield members already have the declared width as their
C++ type, so a value past that width cannot be stored in them at all.

A refusal is reported as a status, because "no bytes" cannot carry it: an
all-default message encodes to nothing, which is a legal, round-trippable
value, so an empty result and a refused encode are the same bytes and only the
status separates them. Both one-shot entry points therefore return a
`sofab::Error` and take their destination as an out-parameter, and both are
`[[nodiscard]]` — ignoring the status is a compile error in a `-Werror` build:

```cpp
std::vector<std::uint8_t> bytes;
if (msg.encode(bytes) != sofab::Error::None) {
    // a value is past its declared bound; `bytes` is left empty
}

std::uint8_t buf[Msg::_maxSize];
std::size_t used = 0;
switch (msg.encodeTo(buf, sizeof buf, used)) {
case sofab::Error::None:            break;  // `used` bytes written into buf
case sofab::Error::InvalidArgument: break;  // a value past its declared bound
case sofab::Error::BufferFull:      break;  // buf is too small for the message
default:                            break;
}
```

A buffer of `Msg::_maxSize` always holds a message a bounded schema allows, so
`BufferFull` there means the buffer was sized from something else.

**`SOFAB_DISABLE_ENCODE_BOUNDS`** (`corelib: c-cpp` only). Define it when
you build to remove the encode checks above from the image. Use it only when
your own code guarantees that every value fits its bound. Without the checks,
an over-long value is encoded, and a receiver then rejects that message as
invalid. Decode checks bounds either way.

## Threads

Generated code keeps no state outside the message and the stream you give it, so
any number of decoders and encoders of one message type can run at the same time,
in several threads or in turns in one. A single message or stream object is not
synchronized: use it from one thread at a time.

## Reusing a destination

`try_decode(data, len, out)` puts `out` back to its declared defaults
(`out.reset()`) and then decodes into it, on either corelib, so the same object
can take message after message. `reset()` is public: drive a stream yourself and
it is yours to call between messages.

What that reuse keeps, and what it does not:

| | kept across a reuse cycle |
|---|---|
| a `string` / `blob` **field** | yes — the member is cleared in place and keeps its capacity |
| an **array** field's own buffer | yes — it keeps the capacity it grew to |
| that array's **elements** | no — clearing destroys them |

The last row is the one that costs something. Clearing a container destroys its
elements, so an element that owns storage of its own — a `std::string` element,
a `std::vector` row of a matrix, a struct element holding either — gives that
storage back, and the next decode allocates it again: up to one `malloc`/`free`
pair per such element per message.

```cpp
Msg out;
for (auto &frame : frames) {
    (void)Msg::try_decode(frame.data(), frame.size(), out);
    // out.warnings keeps its own buffer; each warning string does not
}
```

How many pairs it actually is depends on the payload as much as on the schema:
a short element that fits inside its own `std::string` (the small-string
optimization) costs nothing, and neither does an empty array row. For a
`vehicle_telemetry` message (`examples/messages/realworld/`) carrying four long
`warnings` strings, four `cell_mv` rows and three `ecu_sigs` blobs it is 11
allocations and 11 frees per message, roughly 4% of the instructions that
decode spends; the same message with those three fields empty costs none. Scalar
containers (`std::vector<std::uint32_t>`, a `blob` field, a `string` field) own
no element storage and cost nothing at all.

The generated `reset()` doc says this per message, and says it only for a
message that actually has such an element.

**`allow_dynamic` decides it, not `corelib`.** Under `allow_dynamic: false` a
bounded element is a `sofab::FixedString<N>` / `sofab::FixedBytes<N>` /
`sofab::InlineVector<T, N>`, which owns no heap at all — there the reuse cycle
allocates nothing and the note is absent. Under `allow_dynamic: true` the
element is a `std::string` / `std::vector` on **either** corelib, `c-cpp`
included, and the cycle costs the same there.

If the per-element allocation matters for your workload, `allow_dynamic: false`
removes it for every field the schema bounds.

## `namespace`

Wraps every generated type; the default is `message`. `generic.namespace` sets
it for every target that has one, and this key overrides that for C++ alone.
Nested namespaces are written with `::` (`myproj::msg`).

Each `::`-separated component must be a C++ identifier that is not a keyword,
not reserved to the implementation (containing `__`, or `_` followed by an
upper-case letter), not a macro of the included headers, and not `std`,
`sofab` or `sofabgen` — the namespaces the generated code refers to by name.
The first component must also not be a global name of the C library, such as
`printf`, `time`, `index` or `system`: C++ does not allow a namespace and a
function or type of one name side by side. The check covers Linux (glibc and
musl), Windows (MinGW), macOS and newlib together, so a namespace is accepted or
refused alike on every platform. Further down such a name is fine:
`myproj::time`.
Any other namespace is refused with a configuration error before generation
starts; every valid schema generates under every namespace that is accepted.

## Names

Every name is derived from the schema, and every schema the validator accepts
generates without a clash.

**Types.** A message or `$defs` type is its name in PascalCase: message
`vehicle_telemetry` is `VehicleTelemetry`, the `$defs` struct `point` is
`Point`. A type declared inline takes the path to it, each step in PascalCase,
joined with `_`: the struct of field `a` in message `m` is `M_A`, the element
struct of an array field `pts` is `M_Pts`, and so is an enum or bitfield
declared inline.

**Enum constants** are PascalCase members of their `enum class`
(`Color::Red`). **Bitfield flags** are enumerators at namespace level, named
`<Type>_<Flag>`: flag `ready` of bitfield `StatusFlags` is `StatusFlags_Ready`.

**Files.** Each message is one header, named after the message in lower case:
`VehicleTelemetry` is `vehicletelemetry.hpp`, `vehicle_telemetry` is
`vehicle_telemetry.hpp`. A name Windows reserves for a device (`con`, `prn`,
`aux`, `nul`, `com0`–`com9`, `lpt0`–`lpt9`, in any case) gets a trailing
underscore, so message `con` is `con_.hpp`. A message header holds the message
and the types it declares inline.

The `$defs` types the messages use — and the types declared inside them — are
defined once, in the shared header `sofab-defs.hpp`, however many messages use
them. A message header that uses one includes it, so including the message
header is still all a caller needs. A schema whose messages use no `$defs` type
gets no shared header. Its name is fixed, so generate each schema into its own
directory, or generate them together in one run with `--in <dir>`. The generator
stops with an error, and writes nothing, when the directory holds a message
header that uses `sofab-defs.hpp` but is not part of the current schema. The
same error appears for the leftover header of a message you removed or renamed:
delete it.

**Field members.** A field's member is the field's schema name. C++ has no way
to escape a reserved name, so a field whose name the generated class cannot
take as a member gets a trailing underscore — the field `class` is the member
`class_`, and `encode` is `encode_`. Those names are:

- the C++ keywords;
- the members every generated class declares itself: `serialize`,
  `deserialize`, `reset`, and on a message also `encode`, `encodeTo`, `decode`,
  `try_decode`;
- the members corelib-cpp looks for to recognise an array collector: `cap`,
  `dynCap`, `elemDestCap`, `elemWire`, `elemFix`, `prepare`, and `MAX_SIZE`;
- every macro of the headers the generated code includes (`NULL`, `EOF`,
  `INT8_MAX`, `errno`, `stdin`, ...; in GNU mode also `linux` and `unix`), and
  every name starting with `SOFAB_` or `SOFABGEN_`. The macro set covers
  glibc, musl, newlib, MinGW and macOS together, including the names only one of
  them defines (`SYS_read` on glibc, `EFTYPE` on newlib, `DOMAIN` on macOS). A
  macro that only another C library defines is not escaped, and neither are the
  macros of `<windows.h>` (see below);
- the name of any type or bitfield flag the schema generates, so that a field
  named like its own message, or like a type its class uses, is `Point_`.

Only the member changes: the wire is keyed by the field id, and the JSON key
stays the schema name. An enum constant spelled like a macro takes the same
underscore.

**Reserved type names.** A type whose name is one a generated class already
sees — `Which`, `Message`, `OStreamMessage`, `IStreamMessage`, `Context` --
or a macro, or a component of the configured `namespace`, gets a trailing
underscore: message `message` is `Message_`. An inline type can meet a macro
too: `M_E` and `M_PI` are constants of `<math.h>`, so the enum of field `e` in
message `m` is `M_E_`. The same holds for a bitfield flag
spelled like a macro.

**Parameters and locals** of the generated member functions all start with an
underscore (`_os`, `_is`, `_id`, `_data`, `_len`, `_out`), so no field can
collide with one.

**`<windows.h>`.** No generated file includes it, but your own code may, and it
defines macros with everyday names: `near`, `far`, `interface`, `IN`, `OUT`,
`ERROR`, `DELETE`. The generator does not rename fields for them. If your schema
uses such a name, `#undef` the macro after `<windows.h>` and before the generated
header. Also define `NOMINMAX` before including `<windows.h>`: its `min` and
`max` macros break the standard library calls in the corelib.

## Unions

A `union` holds exactly one of its options. It is a class of its own (a
`sofab::Message`, so it nests and encodes like a struct) whose options are
reached through accessors, never as members:

```yaml
shape:
  id: 3
  type: union
  default_id: 2
  oneof:
    num:  { id: 0, type: u16, default: 5 }
    name: { id: 1, type: string, maxlen: 16 }
    pt:   { id: 2, type: struct, fields: { x: { id: 0, type: i32, default: 7 }, y: { id: 1, type: i32 } } }
```

```cpp
struct M_Shape : sofab::Message {
    enum class Which : sofab::id { num = 0, name = 1, pt = 2 };
    Which which() const noexcept;

    bool has_num() const noexcept;
    std::uint16_t num() const noexcept;
    void set_num(std::uint16_t _v) noexcept;
    std::uint16_t &mutable_num() noexcept;

    bool has_pt() const noexcept;
    const M_Shape_Pt &pt() const noexcept;
    void set_pt(const M_Shape_Pt &_v);
    M_Shape_Pt &mutable_pt() noexcept;
    // ... likewise for name

    void reset() noexcept;
};
```

| operation | C++ |
|---|---|
| which option is held | `x.which()` → `M_Shape::Which` |
| option ids | `M_Shape::Which::pt`; the enumerator's value is the option id |
| test | `x.has_pt()` |
| read | `x.num()` returns the value; `x.pt()` / `x.name()` return a `const` reference |
| select with a value | `x.set_num(7)`, `x.set_pt(p)` |
| select at the default and edit in place | `x.mutable_pt().y = 2` |
| back to the default | `x.reset()` |

```cpp
M_Shape s;                      // holds pt at its default: {x = 7, y = 0}
s.set_num(7);                  // now num = 7; pt is gone
s.mutable_pt().y = 2;          // pt again, from its default: {x = 7, y = 2}
if (s.has_pt()) { use(s.pt().x); }
switch (s.which()) {
case M_Shape::Which::num:  use(s.num()); break;
case M_Shape::Which::name: use(s.name()); break;
case M_Shape::Which::pt:   use(s.pt()); break;
}
s.reset();                     // pt at its default again
```

**Reading an option that is not held** returns that option's default — its
declared `default` for a scalar, an empty string / blob / array, a
default-constructed struct or union — and changes nothing. Only `set_` and
`mutable_` select.

**`mutable_<option>()`** selects the option at its default if it is not held,
and returns a reference to it. If it is already held it is returned as it is,
untouched.

**Ownership.** `set_<option>(v)` copies `v` into the union. The references that
`<option>()` and `mutable_<option>()` return point into the union's own storage:
selecting another option ends the previous option's lifetime, so a reference
taken to it earlier must not be used afterwards.

**Storage.** With `corelib: cpp` the options live in a `std::variant`, one
alternative per option in id order. With `corelib: c-cpp` — freestanding, no
`<variant>` — they share a C++ `union` beside a `Which` tag; a switch places the
new option with placement `new`. The options' own types follow `allow_dynamic`
as any member does. The API is the same on both.

**Accessor names** are the option names. `has_`, `set_` and `mutable_` are
prefixed to the option's schema name as it is: option `reset` is `has_reset()`,
`set_reset()`, `mutable_reset()`. The getter and the `Which` enumerator follow
the member rules of [Names](#names), and take a trailing underscore on top when
the option is named like one of the union's own members (`which`, `Which`) or
starts with `set_`, `has_` or `mutable_`: option `reset` is read with
`reset_()`, and options `foo` and `set_foo` side by side have the getters
`foo()` and `set_foo_()` and the setters `set_foo()` and `set_set_foo()`.

**`$defs` unions** used with different `default_id`s are one class per
`default_id`, named `<Name>_default_<Option>`: `Shape_default_Pt` and
`Shape_default_Num`.

**Defaults.** A new union holds its `default_id` option at that option's own
default; an omitted `default_id` means the option with the lowest id. Each
element of an array of unions starts the same way — including an element a
decoded array skips.

**Encode.** Only the held option is written. If it is the `default_id` option
at its default, the union is at its default and is left out. Any other held
option is written **even at its own default** — `0`, an empty string, an empty
blob or array, or an empty frame for a struct, union or array-of-string option
— because the receiver's fresh union holds `default_id`, and leaving it out
would read back as that.

**Decode.** The option received last wins. A different option replaces the
held one and starts from its own default; the held option received again
continues where it was (a struct or union option merges, anything else is
replaced). A field whose wire type does not match its option, and an unknown
id, change nothing.

**JSON (project harness).** A union is an object with exactly one member, the
held option: `{"pt": {"x": 7, "y": 2}}`, also when that is the `default_id`
option at its default.

**`corelib: c-cpp` corelib cost.** The C++ unions do not use the C object
API. `corelib-c-cpp`'s object API carries its own union walk in every build
that keeps sequence support, so a firmware that links `object.c` pays for it
whether or not the schema has a union; there is no switch to leave it out.

With `corelib: c-cpp`, a header whose message uses a union refuses to compile
against a corelib that predates unions (one without `SOFAB_OBJECT_DESCR_UNION`),
with an `#error` naming the cause.
