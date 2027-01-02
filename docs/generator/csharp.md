# C# target — `targets.csharp`

Emits one class per message and named type, against `corelib-cs`.

## Options

| key | type | default | effect |
|---|---|---|---|
| `namespace` | string | `Message` | The `namespace <name>` wrapping the generated classes. |

The generic options apply here too; see the [generic config](README.md).

## `namespace`

Wraps every generated type. Unlike Java's and Kotlin's `package`, it has no
effect on file layout — C# does not tie namespaces to directories, so the output
stays a single `Message.cs` in the output directory whichever namespace you
choose.

`generic.namespace` sets it for every target that has one; this key overrides
that for C# alone. Left unset, this target's own default (`Message`) applies
rather than a generic one — each language keeps its own idiomatic capitalisation.

## Reusing a destination

`TryDecode` has two overloads with the same verdict — `Complete` or
`Incomplete`, and a `SofabException` for malformed input:

```csharp
var st = Msg.TryDecode(data, out var msg);   // decodes into a new Msg
var st = Msg.TryDecode(data, msg);           // decodes into the Msg you pass
```

The second one first calls `msg.Reset()` and then decodes into `msg`, so the
same object can take message after message. A field the bytes leave out reads
as its schema default, exactly as in a new object, and nothing of the message
`msg` held before is left. That holds on a refusal too: `msg` then holds the
fields decoded before the error, and none of the older message's. `msg` must
not be null: a null `msg` throws `ArgumentNullException`.

```csharp
var msg = new Msg();
foreach (var frame in frames) {
    if (Msg.TryDecode(frame, msg) == global::sofab.DecodeStatus.Complete) {
        Use(msg);
    }
}
```

`Reset()` is public on every message and struct class. It puts each field back
to its schema default in place:

| field | `Reset()` |
|---|---|
| scalar, enum, bitfield, string | assigned its default |
| blob, numeric array (`byte[]`, `ushort[]`, …) | assigned its initializer: its default, or an empty array (decode replaces these whole too) |
| nested struct | reset in place (`Reset()`) |
| union | back to its default option in place (`Clear()`, the union's name for the same operation) |
| `List` (arrays of strings, blobs, booleans, structs, unions, arrays) | cleared, keeping its capacity, and refilled with the declared default if the schema has one |

**Objects you took from `msg` belong to it.** A nested struct or a `List` you
read from `msg` is the same object the next decode resets and fills: after the
next `TryDecode(data, msg)` it holds the new message's values. Copy what must
outlive the next decode. A numeric array or a blob is not overwritten in place —
decode puts a new array in the field — so an array you took from `msg` keeps
its values. So does an element you took from a `List`, since the list is
cleared and refilled with new elements, and a struct, union or `List` you took
from a union's option: `Clear()` and every decode start an option from a new
object (see [Unions](#unions)).

`Decode(data)` and `TryDecode(data, out msg)` always build a new message, so
nothing they return is reused.

## Field names

A field's C# field is the field's schema name. A field named like a C# keyword
is a verbatim identifier — the field `class` is `@class` — so it keeps its
name. In C# a class's fields, methods, properties and nested types share one
namespace, so a field whose name the generated class already uses gets a
trailing underscore instead — the field `Encode` is `Encode_`. Those names are:

- the members a generated class declares: `Serialize` and `IsDefault` on
  every class, `Reset` on a struct and a message class, and on a message also
  `Encode`, `EncodeTo`, `Decode`, `TryDecode`, the nested `Decoder` class,
  `MaxSize` and `MaxSizeLimit`;
- the members every class inherits from `object`: `Equals`, `GetHashCode`,
  `GetType`, `ToString`, `MemberwiseClone`, `Finalize`, `ReferenceEquals`.

Only the field changes: the wire is keyed by the field id, and a renamed field
carries `[JsonPropertyName]` with the schema name, so its JSON key does not
change either. Every other name is a field as it is — `System`, `Array` or
`List` too: the generated code writes everything it uses from outside its
namespace fully qualified (`global::System.Array.Empty<byte>()`), which a field
cannot hide. Enum constants and bitfield flags are PascalCase members of their
enum.

## Type names

Every message and every named type is a class (or an enum) in the namespace,
named after its schema path in PascalCase, with `_` between the path's parts:

| schema | C# type |
|---|---|
| message `vehicle_telemetry` | `VehicleTelemetry` |
| `$defs` struct `point` | `Point` |
| inline struct of field `a` in message `m` | `M_A` |
| inline element struct of an array field `arr` in message `m` | `M_Arr` |
| `$defs` union `shape` used with `default_id` of option `pt` | `Shape__DefaultPt` |

Two different schema paths never give the same type name, so every schema that
validates generates without a clash.

A type whose name is also a member of its own class — C# does not allow that —
or `Decoder`, the name of the incremental decoder nested in every message
class, gets a trailing underscore: the message `max_size` is `MaxSize_`, the
message `decoder` is `Decoder_`, and a message `m` with a field `M` is the class
`M_`.

`Message.cs` imports no namespace, so a type named like a .NET or `corelib-cs`
type — a message `system`, `array`, `o_stream` or `list` — keeps its name. The
project harness (`Program.cs`) imports no generated namespace either: it names
every generated type as `global::<namespace>.<Type>`, so a message may be
called `program`, `console` or `message`.

## Missing array elements

A `null` in a list of strings, blobs, structs, unions or lists is encoded like an
element at its default, so the array keeps its length.

## Code analysis

Several generated names contain underscores on purpose: every union has the
members `Has_<Option>`, `Mutable_<Option>()` and the constants `Id_<Option>`
(see [Unions](#unions)), inline types are `M_A`, and a field keeps its schema
name, so a field `vehicle_id` is `vehicle_id`. The .NET analyzer rule
**CA1707** (identifiers should not contain underscores) reports all of them,
and with `<AnalysisMode>All</AnalysisMode>` other code-quality rules report the
generated public fields and parameters too.

Every generated `.cs` file therefore starts with the `// <auto-generated/>`
comment, which .NET recognises as generated code: the code-quality analyzers
(`CA*`) do not report anything in it, and it is outside your project's
nullable context, so `<Nullable>enable</Nullable>` raises no warnings in it.
A project that builds with all analyzers enabled, nullable reference types and
`TreatWarningsAsErrors` builds `Message.cs` without a warning. Compiler
warnings still apply — the generated code is kept free of them.

If your build analyzes generated code anyway — for example with
`generated_code = false` for the file in `.editorconfig` — turn the rule off
for the generated file alone:

```ini
[Message.cs]
dotnet_diagnostic.CA1707.severity = none
```

## Unions

A `union` holds exactly one of its options. It is a class of its own whose
option slots are private, so an option is only reached through the members
below and two options cannot be set side by side:

```yaml
shape:
  id: 3
  type: union
  default_id: 2
  oneof:
    num:  { id: 0, type: u16, default: 5 }
    name: { id: 1, type: string, maxlen: 16 }
    pt:   { id: 2, type: struct, fields: { x: { id: 0, type: i32, default: 7 }, y: { id: 1, type: i32 } } }
    tags: { id: 3, type: array, maxcount: 4, items: { type: string, maxlen: 8 } }
```

```csharp
public sealed class M_Shape {
    public const int Id_Num = 0;
    public const int Id_Name = 1;
    public const int Id_Pt = 2;
    public const int Id_Tags = 3;

    public int Which { get; }

    public ushort Num { get; set; }
    public bool Has_Num { get; }

    public string Name { get; set; }
    public bool Has_Name { get; }

    public M_Shape_Pt Pt { get; set; }
    public bool Has_Pt { get; }
    public M_Shape_Pt Mutable_Pt();

    public List<string> Tags { get; set; }
    public bool Has_Tags { get; }
    public List<string> Mutable_Tags();

    public void Clear();
}
```

| operation | C# |
|---|---|
| which option is held | `x.Which` → the option's id |
| option ids | `M_Shape.Id_Pt` (`Id_<Option>` constants) |
| test | `x.Has_Pt` |
| read | `x.Pt` |
| select with a value | `x.Num = 7` |
| select at the default and edit in place | `x.Mutable_Pt().y = 2` |
| back to the default | `x.Clear()` |

```csharp
var m = new M();             // m.shape holds pt at its default: {x: 7, y: 0}
m.shape.Num = 7;             // now num = 7; pt is no longer held
m.shape.Mutable_Pt().y = 2;  // pt again, from its default: {x: 7, y: 2}
if (m.shape.Has_Pt) {
    Use(m.shape.Pt.x);
}
switch (m.shape.Which) {
case M_Shape.Id_Num: Use(m.shape.Num); break;
case M_Shape.Id_Pt:  Use(m.shape.Pt.y); break;
}
m.shape.Clear();             // pt at its default again
```

Each option is held in a field of its own type — `num` is a `ushort`, never
boxed — so reading or selecting a numeric option allocates nothing.

**Reading** an option that is not held returns that option's default — a new
struct or union at its default, an empty `List`, a zero-length array for a blob
or a numeric array — and changes nothing; it does not select the option.

**Assigning** an option's property selects that option with the value assigned;
the option held before is no longer held. **`Mutable_<Option>()`** (struct and
union options, and arrays held in a `List`: strings, blobs, booleans, structs,
unions, nested arrays) selects the option at its own default if another one is
held, and returns it. If the option is already held it is returned as it is,
untouched. A numeric array option (`ushort[]`, `float[]`, …) has no
`Mutable_<Option>()`: select it by assigning an array, and change its elements
through the array the property returns while it is held.

**Ownership.** Assigning an option keeps the object it is given, as assigning a
field does: after `x.Pt = p`, `x.Pt` returns that same `p` while `pt` is held.
Selecting a struct, union or list option that is not held — through
`Mutable_<Option>()`, by decoding into the union, or by `Clear()` for the
`default_id` option — always starts from a new object at the option's default;
an object obtained earlier is never reset behind your back, it is merely no
longer held.

**Names.** The property is the option name in PascalCase, `<Option>`; the
other members put a fixed word and `_` in front of it: `Has_<Option>`,
`Mutable_<Option>()` and the constant `Id_<Option>`. The `_` keeps them apart
from every property, so an option `a` (`Id_A`, `Has_A`) and options `a_id` or
`has_a` (the properties `AId`, `HasA`) live side by side. An option whose
property would land on a name reserved for a field (see [Field
names](#field-names)) or on one of the union's own members (`Which`, `Clear`)
gets a trailing underscore on the property only: an option `which` is
`Which_`, with `Has_Which` and `Id_Which`. The underscores trip the analyzer
rule CA1707 if you enable it; see [Code analysis](#code-analysis).

**`$defs` unions** used with different `default_id`s are one class per
`default_id`, named after the union and the default option: `Shape__DefaultPt`
and `Shape__DefaultNum`.

**Defaults.** A new union holds the `default_id` option at that option's own
default; an omitted `default_id` means the option with the lowest id. Each
element of an array of unions starts the same way — including an element a
decoded array skips.

**Encode.** Only the held option is written. If it is the `default_id` option
at its default, the union is at its default and is left out. Any other held
option is written **even at its own default** — `0`, an empty string, an empty
blob or array, or an empty frame for a struct option, a union option, or an
array whose elements are strings, blobs, structs, unions or arrays — because
the receiver's new union holds `default_id`, and leaving it out would read
back as that.

**Decode.** The option received last wins. A different option replaces the
held one and starts from its own default; the held option received again
continues where it was (a struct or union option merges, anything else is
replaced). A field whose wire type does not match its option, and an unknown
id, change nothing.

**JSON** (the project harness). A union is an object with exactly one member,
the held option — `{"pt":{"x":7,"y":2}}`, also when that is the `default_id`
option at its default. The harness registers a `System.Text.Json` converter per
union type for this; the generated `Message.cs` itself has no JSON code. A union
member left out of a message's JSON reads as the union's default.
