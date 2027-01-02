package parser

import (
	"path/filepath"
	"strings"
	"testing"
)

// validateString is a small helper: parse, resolve, validate.
func validateString(t *testing.T, src string) Errors {
	t.Helper()
	doc, err := Parse([]byte(src), "test.yaml")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	resolved, err := doc.Resolve()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	return Validate(resolved)
}

func TestExampleYAMLIsValid(t *testing.T) {
	path := filepath.Join("..", "..", "examples", "messages", "example.yaml")
	doc, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	resolved, err := doc.Resolve()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if errs := Validate(resolved); errs != nil {
		t.Fatalf("example.yaml should validate, got:\n%s", errs.Error())
	}
}

func TestNegativeCases(t *testing.T) {
	cases := []struct {
		name   string
		src    string
		expect string // substring of an expected error
	}{
		{
			name:   "duplicate ids in payload",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: u8}\n      b: {id: 0, type: u8}\n",
			expect: "duplicate id 0",
		},
		{
			name:   "u8 default out of range",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: u8, default: 300}\n",
			expect: "out of range for u8",
		},
		{
			name:   "enum default not in set",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: enum, enum: {RED: 0, BLUE: 2}, default: 5}\n",
			expect: "does not match any declared enum value",
		},
		{
			name:   "union default_id no match",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a:\n        id: 0\n        type: union\n        default_id: 9\n        oneof:\n          x: {id: 0, type: u8}\n",
			expect: "matches no option id",
		},
		{
			name:   "bitfield pos collision",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a:\n        id: 0\n        type: bitfield\n        bits:\n          x: {pos: 1}\n          y: {pos: 1}\n",
			expect: "duplicate pos 1",
		},
		{
			name:   "blob default longer than maxlen",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: blob, maxlen: 2, default: \"SGVsbG8=\"}\n",
			expect: "exceeds maxlen 2",
		},
		{
			name:   "string default longer than maxlen",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: string, maxlen: 3, default: \"hello\"}\n",
			expect: "exceeds maxlen 3",
		},
		{
			name:   "u64 oversize plain number rejected",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: u64, default: 99999999999999999999}\n",
			expect: "default",
		},
		{
			name:   "array default exceeds count",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 3, items: {type: i32}, default: [1, 2, 3, 4]}\n",
			expect: "exceeds maxcount 3",
		},
		{
			name:   "unknown top-level key",
			src:    "version: 1\nfoo: bar\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: u8}\n",
			expect: "unknown top-level key",
		},
		{
			name:   "missing version",
			src:    "messages:\n  M:\n    payload:\n      a: {id: 0, type: u8}\n",
			expect: "missing required key \"version\"",
		},
		{
			name:   "unknown field key",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: u8, bogus: 1}\n",
			expect: "unexpected key \"bogus\"",
		},
		{
			name:   "enum value out of signed 32-bit",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: enum, enum: {BIG: 3000000000}}\n",
			expect: "out of signed 32-bit range",
		},
		// Contract recursion into composite array elements (README §3–7):
		{
			name:   "array-of-struct duplicate id (uniqueIds)",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: struct, fields: {x: {id: 0, type: i32}, y: {id: 0, type: i32}}}}\n",
			expect: "duplicate id 0",
		},
		{
			name:   "array-of-enum bad default (defaultMatchesEnum)",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 3, items: {type: enum, enum: {RED: 0, GREEN: 1}}, default: [5]}\n",
			expect: "does not match any declared enum value",
		},
		{
			name:   "array-of-union bad default_id (defaultIdMatchesUnion)",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: union, default_id: 9, oneof: {x: {id: 0, type: i32}}}}\n",
			expect: "matches no option id",
		},
		{
			name:   "array-of-bitfield duplicate pos (uniquePositions)",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: bitfield, bits: {A: {pos: 0}, B: {pos: 0}}}}\n",
			expect: "duplicate pos 0",
		},
		// An array is the only place a bitfield default is written as a NUMBER,
		// so it is the only place a mask can be misspelled (generator#482).
		{
			name:   "array-of-bitfield negative element mask",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: bitfield, bits: {LOW: {pos: 0}, HIGH: {pos: 63}}}, default: [-1]}\n",
			expect: "must not be negative",
		},
		{
			// "-0" is the shape a sign check on the VALUE misses: big.Int reports
			// it as zero, so it has to be refused by spelling.
			name:   "array-of-bitfield negative-zero element mask",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: bitfield, bits: {LOW: {pos: 0}, HIGH: {pos: 63}}}, default: [\"-0\"]}\n",
			expect: "element mask \"-0\" must not be negative",
		},
		{
			name:   "array-of-bitfield fractional element mask",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: bitfield, bits: {LOW: {pos: 0}, HIGH: {pos: 63}}}, default: [3.5]}\n",
			expect: "must be an integer, not a fractional number",
		},
		{
			// An exact integer written as a number: the message has to name the
			// integer to write, because fmt's "%v" would spell it 1e+06.
			name:   "array-of-bitfield exact-valued float element mask",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: bitfield, bits: {LOW: {pos: 0}, HIGH: {pos: 63}}}, default: [1000000.0]}\n",
			expect: "write it as the integer 1000000",
		},
		{
			// An integer literal past what yaml.v3 holds as an integer: it arrives
			// as a float64, and the author must be sent to the quoted form, not
			// told to write the integer they already wrote.
			name:   "array-of-bitfield unquoted element mask past 64 bits",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: bitfield, bits: {LOW: {pos: 0}, HIGH: {pos: 63}}}, default: [18446744073709551616]}\n",
			expect: "is not an exact integer; quote it as a decimal string",
		},
		{
			// Decimal, but not a legal literal. The hex advice would be wrong here.
			name:   "array-of-bitfield element mask with leading zeros",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: bitfield, bits: {LOW: {pos: 0}, HIGH: {pos: 63}}}, default: [\"0000000005\"]}\n",
			expect: "no leading zeros, no sign, no spacing",
		},
		{
			name:   "array-of-bitfield quoted hex element mask",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: bitfield, bits: {LOW: {pos: 0}, HIGH: {pos: 63}}}, default: [\"0x10\"]}\n",
			expect: "is not a decimal integer literal",
		},
		{
			// Past 2^64. Every bit above 63 is undeclared by construction, so the
			// declared-mask comparison answers it and no separate width term is
			// needed in this authoring check.
			name:   "array-of-bitfield element mask past 64 bits",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: bitfield, bits: {LOW: {pos: 0}, HIGH: {pos: 63}}}, default: [\"18446744073709551616\"]}\n",
			expect: "element mask 18446744073709551616 sets bit 64, which no flag declares",
		},
		{
			// The GAP row: 1000 is wider than the byte this bitfield implies AND
			// sets bits no flag declares. What the message names is the undeclared
			// BIT, because the authoring bound is the declared mask (0b101 — bit 1
			// is not declared), not the width.
			name:   "array-of-bitfield element mask past the declared mask AND the implied width",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: bitfield, bits: {A: {pos: 0}, C: {pos: 2}}}, default: [1000]}\n",
			expect: "element mask 1000 sets bit 3, which no flag declares (the declared mask is 0x5)",
		},
		{
			// An undeclared bit that FITS the implied width, and so the row that
			// separates this AUTHORING bound from the wire bound: `2` sets bit 1,
			// which no flag declares, and every decoder in the family accepts and
			// keeps it (§1 bounds a decoded bitfield by the width, u8 here). An
			// author still may not WRITE it as a default, because §2 would make it
			// the value absence reconstructs and the schema offers no name for it.
			name:   "array-of-bitfield element mask inside the storage, outside the declared mask",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: bitfield, bits: {A: {pos: 0}, C: {pos: 2}}}, default: [2]}\n",
			expect: "element mask 2 sets bit 1, which no flag declares (the declared mask is 0x5)",
		},
		{
			// A bitfield that declares no flag has mask 0, so its one valid value
			// is "no flags set". The `bits` map has an error of its own here; the
			// element still gets its own diagnosis rather than a width message.
			name:   "array-of-bitfield element mask on a bitfield declaring no flags",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: bitfield, bits: {}}, default: [1]}\n",
			expect: "the bitfield declares no flags, so only 0 is a valid value",
		},
		{
			name:   "array-of-bitfield boolean element mask",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: bitfield, bits: {LOW: {pos: 0}}}, default: [true]}\n",
			expect: "element must be an integer mask or a quoted decimal integer string",
		},
		// generator#484: the u64/i64 arm of checkArrayElem used to accept ANY
		// string, and checkInt64Range accepted an exact-valued float. Both now
		// run int64Verdict, so a field default and an array element agree.
		{
			name:   "array-of-u64 non-decimal element string",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: u64}, default: [\"nonsense\"]}\n",
			expect: "element \"nonsense\" is not a decimal integer literal",
		},
		{
			name:   "array-of-u64 empty element string",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: u64}, default: [\"\"]}\n",
			expect: "no leading zeros, no sign, no spacing",
		},
		{
			name:   "array-of-u64 quoted hex element",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: u64}, default: [\"0x10\"]}\n",
			expect: "write hex unquoted, e.g. 0x10, and YAML converts it",
		},
		{
			name:   "array-of-u64 quoted element past 64 bits",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: u64}, default: [\"18446744073709551616\"]}\n",
			expect: "element 18446744073709551616 out of exact u64 range",
		},
		{
			// Refused for its SIGN, not its width: "out of exact u64 range" would
			// send the author looking for a smaller number instead of telling them
			// to drop the minus. checkMaskElem says the same for the same -1.
			name:   "array-of-u64 negative element",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: u64}, default: [-1]}\n",
			expect: "element -1 must not be negative (u64 is unsigned)",
		},
		{
			name:   "u64 default, unquoted negative",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: u64, default: -1}\n",
			expect: "default -1 must not be negative (u64 is unsigned)",
		},
		{
			// The shape a sign check on the VALUE misses, as in the bitfield twin.
			name:   "array-of-u64 negative-zero element",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: u64}, default: [\"-0\"]}\n",
			expect: "element \"-0\" must not be negative (u64 is unsigned)",
		},
		{
			// Exact as a value, wrong as a spelling: "%v" writes it 1e+06.
			name:   "array-of-u64 exact-valued float element",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: u64}, default: [1000000.0]}\n",
			expect: "write it as the integer 1000000",
		},
		{
			name:   "array-of-u64 fractional element",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: u64}, default: [3.5]}\n",
			expect: "must be an integer, not a fractional number",
		},
		{
			// The one arm that used to drop the declared type from the message.
			name:   "array-of-u64 boolean element",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: u64}, default: [true]}\n",
			expect: "element must be an integer or a quoted decimal integer string (u64)",
		},
		{
			name:   "i64 boolean default",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: i64, default: true}\n",
			expect: "default must be an integer or a quoted decimal integer string (i64)",
		},
		{
			// A leading zero is what javac would have read as octal (#479); the
			// i64 hint says "-" is allowed, where the u64 one says no sign at all.
			name:   "array-of-i64 element with leading zeros",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: i64}, default: [\"010\"]}\n",
			expect: "an optional leading \"-\", no leading zeros, no spacing",
		},
		{
			name:   "array-of-i64 element past 64 bits",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: i64}, default: [\"9223372036854775808\"]}\n",
			expect: "element 9223372036854775808 out of exact i64 range",
		},
		// The same rule, at the FIELD level, where checkInt64Range now shares it.
		{
			name:   "u64 default spelled as a float",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: u64, default: 1000000.0}\n",
			expect: "default 1e+06 is spelled as a decimal number; write it as the integer 1000000",
		},
		{
			name:   "u64 default \"-0\"",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: u64, default: \"-0\"}\n",
			expect: "default \"-0\" must not be negative (u64 is unsigned)",
		},
		{
			name:   "i64 default with a quoted radix spelling",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: i64, default: \"0xff\"}\n",
			expect: "write hex unquoted, e.g. 0x10, and YAML converts it",
		},
		// The same spelling refusal on every OTHER integer default in the schema.
		// Before this change these four validated and rendered `1e+06` into a
		// 32-bit member, which rust, java, kotlin, csharp and cpp all reject;
		// leaving them out would have made the identical literal illegal for a u64
		// and legal-but-uncompilable for the u32 declared next to it.
		{
			name:   "u32 default spelled as a float",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: u32, default: 1000000.0}\n",
			expect: "default 1e+06 is spelled as a decimal number; write it as the integer 1000000",
		},
		{
			name:   "array-of-u32 exact-valued float element",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: u32}, default: [1000000.0]}\n",
			expect: "element 1e+06 is spelled as a decimal number; write it as the integer 1000000",
		},
		{
			name:   "enum default spelled as a float",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: enum, enum: {LOW: 0, HIGH: 1000000}, default: 1000000.0}\n",
			expect: "enum default 1e+06 is spelled as a decimal number; write it as the integer 1000000",
		},
		{
			name:   "array-of-enum exact-valued float element",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: enum, enum: {LOW: 0, HIGH: 1000000}}, default: [1000000.0]}\n",
			expect: "enum element 1e+06 is spelled as a decimal number; write it as the integer 1000000",
		},
		{
			// An i32 default BELOW the 1e6 threshold renders correctly today, and
			// is refused all the same: the threshold is invisible in the schema.
			name:   "i32 default spelled as a float below the exponent threshold",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: i32, default: 5.0}\n",
			expect: "default 5 is spelled as a decimal number; write it as the integer 5",
		},
		{
			// Unchanged by this rule: a fractional or oversize float keeps the
			// verdict it always had, since neither is an integer written wrong.
			name:   "u32 fractional default",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: u32, default: 3.5}\n",
			expect: "default for u32 must be an integer",
		},
		{
			// generator#497: an array element that is lowered to a WRAPPER
			// SEQUENCE takes no default at all. Before the fix all five of these
			// validated and then reached nothing: all eleven code backends
			// emitted no initializer, and only `docs` printed the written value.
			name:   "array-of-struct default",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: struct, fields: {x: {id: 0, type: u32}}}, default: [{x: 7}]}\n",
			expect: "an array of struct takes no default",
		},
		{
			name:   "array-of-union default",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: union, oneof: {p: {id: 0, type: u32}}}, default: [{p: 7}]}\n",
			expect: "an array of union takes no default",
		},
		{
			// The shape the issue was filed for. Both halves of the element rule
			// it dodges are enforced one level up: "nonsense" is refused for an
			// array<u64> element and 1000000.0 for every integer default (#484).
			name:   "array-of-array default",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: array, maxcount: 2, items: {type: u64}}, default: [[\"nonsense\", 1000000.0]]}\n",
			expect: "an array of array takes no default",
		},
		{
			// The two leaf-looking members of the same set, and the half the
			// first draft of #497 missed. A `string`/`blob` element default LOOKS
			// like a scalar literal and was validated element-by-element, but it
			// is routed to a wrapper sequence exactly like a struct element, so
			// no code backend materializes it either: measured on all twelve
			// targets, `default: ["zzmarkerzz"]` on an array<string> appears only
			// in the docs HTML -- cpp constructs `std::vector<std::string> = {}`,
			// go `Strs []string` reset to `m.Strs[:0]`, rust `Vec::new()`.
			name:   "array-of-string default",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: string, maxlen: 8}, default: [\"a\", \"b\"]}\n",
			expect: "an array of string takes no default",
		},
		{
			name:   "array-of-blob default",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 1, items: {type: blob, maxlen: 4}, default: [\"AAE=\"]}\n",
			expect: "an array of blob takes no default",
		},
		{
			// An EMPTY default is refused for the same reason as a populated
			// one: the key has no meaning for these element types, and a rule
			// that turned on the contents could not be stated in one sentence.
			name:   "array-of-struct empty default",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: struct, fields: {x: {id: 0, type: u32}}}, default: []}\n",
			expect: "an array of struct takes no default",
		},
		{
			name:   "struct array element missing fields",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: struct}}\n",
			expect: "struct array element requires",
		},
		{
			name:   "dangling $ref",
			src:    "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: struct, fields: {$ref: '#/$defs/struct/Nope'}}\n",
			expect: "", // handled at resolve time, see below
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "dangling $ref" {
				doc, _ := Parse([]byte(tc.src), "t.yaml")
				if _, err := doc.Resolve(); err == nil {
					t.Fatalf("expected resolve to fail on dangling $ref")
				}
				return
			}
			errs := validateString(t, tc.src)
			if errs == nil {
				t.Fatalf("expected an error containing %q, got none", tc.expect)
			}
			if !strings.Contains(errs.Error(), tc.expect) {
				t.Fatalf("expected error containing %q, got:\n%s", tc.expect, errs.Error())
			}
		})
	}
}

// An `enum` that declares NO constant at all. It is refused at the definition,
// and not because of the wire: §1 bounds a decoded enum by the WIDTH its
// declaration implies, and an empty declaration implies i8 like any other. What
// it cannot do is NAME a value — so no field of it can satisfy the §1 rule that
// an enum field declare a `default` naming one of the constants or belong to an
// enum declaring a 0 constant. checkEnumInitialisable suppresses itself on the
// same emptiness, so without this refusal nothing would report it.
//
// The bitfield twin is NOT an error: an empty `bits` map still denotes the "no
// flags set" combination, which is a value the type names, so it stays legal.
func TestEnumDeclaringNoConstantIsRejected(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
		bad  bool
	}{
		{"scalar field", "version: 1\nmessages:\n  M:\n    payload:\n" +
			"      e: {id: 0, type: enum, enum: {}}\n", true},
		{"array element", "version: 1\nmessages:\n  M:\n    payload:\n" +
			"      a: {id: 0, type: array, maxcount: 2, items: {type: enum, enum: {}}}\n", true},
		{"$defs enum", "version: 1\n$defs:\n  enum:\n    E: {}\n", true},
		{"one constant is enough", "version: 1\nmessages:\n  M:\n    payload:\n" +
			"      e: {id: 0, type: enum, enum: {A: 0}}\n", false},
		// mask 0: only "no flags set" is valid, and that is a statable bound.
		{"a bitfield declaring no flag stays legal", "version: 1\nmessages:\n  M:\n    payload:\n" +
			"      f: {id: 0, type: bitfield, bits: {}}\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs := validateString(t, tc.src)
			got := errs != nil && strings.Contains(errs.Error(), "enum declares no constants")
			if got != tc.bad {
				t.Fatalf("empty-enum refusal = %v, want %v; errors:\n%v", got, tc.bad, errs)
			}
		})
	}
}

// An `enum` NAMES the constants it declares (MESSAGE_SPEC §1). That has a
// consequence the wire never sees, because §2 initializes a field with no
// `default` to its type's zero value and a sparse encoder omits the field at
// exactly that value — absence has to reconstruct a value the schema names. So
// an `enum` field MUST either declare a `default` naming one of the constants,
// or belong to an enum that declares a constant with the value 0; otherwise the
// field initializes to 0, a number the enum gives no name to, on every receiver
// in the family.
//
// It is a schema-validity rule, not a decode check. Nothing catches it at decode
// time precisely because no such value ever reaches the wire.
func TestEnumFieldMustBeInitialisable(t *testing.T) {
	const want = "declares no constant with the value 0"
	for _, tc := range []struct {
		name string
		src  string
		bad  bool
	}{
		{"no default, no zero constant", "version: 1\nmessages:\n  M:\n    payload:\n" +
			"      e: {id: 0, type: enum, enum: {A: 1, B: 2, Z: 10}}\n", true},
		{"a default naming a constant", "version: 1\nmessages:\n  M:\n    payload:\n" +
			"      e: {id: 0, type: enum, default: 2, enum: {A: 1, B: 2, Z: 10}}\n", false},
		{"a zero constant, no default", "version: 1\nmessages:\n  M:\n    payload:\n" +
			"      e: {id: 0, type: enum, enum: {A: 0, B: 2, Z: 10}}\n", false},
		// A negative default is still a presence test, not a truthiness one, and a
		// negative constant set is legal — the enum is signed.
		{"a negative default naming a constant", "version: 1\nmessages:\n  M:\n    payload:\n" +
			"      e: {id: 0, type: enum, default: -100, enum: {R: -100, G: 2, Y: 33}}\n", false},
		// The rule binds a field wherever a field lives: a struct member and a
		// union option are fields with their own initial value.
		{"struct member", "version: 1\nmessages:\n  M:\n    payload:\n" +
			"      s: {id: 0, type: struct, fields: {e: {id: 0, type: enum, enum: {A: 1, B: 2}}}}\n", true},
		{"union option", "version: 1\nmessages:\n  M:\n    payload:\n" +
			"      u: {id: 0, type: union, default_id: 0, oneof: {e: {id: 0, type: enum, enum: {A: 1, B: 2}}}}\n", true},
		// An ARRAY of enum needs no counterpart: `count` is a capacity and nothing
		// is padded to it (§3), so an array with no `default` initializes EMPTY
		// rather than to a run of zeros, and no element is ever conjured at a value
		// the enum does not declare.
		{"array of enum without a default", "version: 1\nmessages:\n  M:\n    payload:\n" +
			"      a: {id: 0, type: array, maxcount: 4, items: {type: enum, enum: {A: 1, B: 2, Z: 10}}}\n", false},
		// A bitfield needs none either: its zero is the "no flags set" combination
		// and is always valid.
		{"bitfield without a zero flag", "version: 1\nmessages:\n  M:\n    payload:\n" +
			"      f: {id: 0, type: bitfield, bits: {A: {pos: 3}, B: {pos: 5}}}\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs := validateString(t, tc.src)
			got := errs != nil && strings.Contains(errs.Error(), want)
			if tc.bad && !got {
				t.Fatalf("expected an error containing %q, got: %v", want, errs)
			}
			// The REASON is pinned too. MESSAGE_SPEC §1 bounds an enum by its
			// declared width, and 0 is inside it: the value is admitted, it just
			// names nothing. A message that calls it a value the enum rejects
			// teaches the withdrawn closed-enum rule.
			if tc.bad {
				for _, reason := range []string{"a value the width admits but no constant names", "reconstruct from an omitted field"} {
					if !strings.Contains(errs.Error(), reason) {
						t.Fatalf("the error must give the §1 reason %q, got: %v", reason, errs)
					}
				}
				if strings.Contains(errs.Error(), "rejects") {
					t.Fatalf("the error calls an unnamed value rejected, which §1 no longer says: %v", errs)
				}
			}
			if !tc.bad && got {
				t.Fatalf("this schema is initialisable and must validate, got:\n%s", errs.Error())
			}
			if !tc.bad && errs != nil {
				t.Fatalf("unexpected error:\n%s", errs.Error())
			}
		})
	}
}

// An enum whose own definition is broken must report THAT, once. The
// initialisability rule is suppressed when the constant set failed to validate,
// so a single mistake does not produce two errors pointing at different things.
func TestBrokenEnumDefinitionDoesNotAlsoReportInitialisability(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      e: {id: 0, type: enum, enum: {A: \"not an integer\"}}\n"
	errs := validateString(t, src)
	if errs == nil {
		t.Fatalf("a non-integer enum constant must be rejected")
	}
	if strings.Contains(errs.Error(), "declares no constant with the value 0") {
		t.Fatalf("a broken enum definition must not also report initialisability:\n%s", errs.Error())
	}
}

// TestBitfieldArrayElementSpellingsAccepted pins the other half of the rule the
// negative cases above cover: an array-of-bitfield default written the way an
// author reasonably would still validates. A plain integer, an unquoted YAML hex
// integer (YAML has already turned it into an integer by the time the validator
// sees it, which is why no hex STRING is needed), a mask with bit 63 set, and a
// quoted decimal string for a value the double-safe range cannot carry exactly.
// Every element is a combination of the DECLARED flags (mask 0x8000000000000001):
// spelling is what this test is about, and a spelling can only be exercised on a
// value the declared-mask authoring bound admits.
func TestBitfieldArrayElementSpellingsAccepted(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      a: {id: 0, type: array, maxcount: 5, items: {type: bitfield, bits: {LOW: {pos: 0}, HIGH: {pos: 63}}}, " +
		"default: [0, 1, 0x1, 9223372036854775808, \"9223372036854775809\"]}\n"
	if errs := validateString(t, src); errs != nil {
		t.Fatalf("every legal mask spelling should validate, got:\n%s", errs.Error())
	}
}

// EVERY combination of the declared flags is a valid mask, the zero value
// included — MESSAGE_SPEC §1 says so in terms, and a check written as "one flag
// or none" would pass a single-flag probe. A two-flag bitfield at positions 0 and
// 2 has exactly four: 0, 1, 4, 5.
func TestBitfieldArrayElementTakesEveryDeclaredCombination(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      a: {id: 0, type: array, maxcount: 4, items: {type: bitfield, bits: {A: {pos: 0}, C: {pos: 2}}}, default: [0, 1, 4, 5]}\n"
	if errs := validateString(t, src); errs != nil {
		t.Fatalf("every declared combination should validate, got:\n%s", errs.Error())
	}
}

// TestU64ArrayElementSpellingsAccepted is the other half of the #484 rule: every
// way an author reasonably writes a u64 array default still validates. A plain
// integer, an unquoted YAML hex integer (YAML has converted it to an integer
// before the validator sees it, which is why no hex STRING is needed), a value at
// 2^63 that a signed 64-bit type could not hold, and a quoted decimal string for
// the exact top of the unsigned range — the only spelling any reader of the same
// definition can carry past 2^63-1, since JSON has no unsigned 64-bit number.
//
// The unquoted 9223372036854775808 is the one shape #484 WIDENED rather than
// narrowed. yaml.v3 hands a literal past 2^63-1 over as a uint64, which
// int64Verdict reads; the element arm before it went through asInt — signed — and
// reported "element must be an integer". The FIELD default already accepted it,
// so this is the element arm catching up rather than a new spelling; the corpus
// carries it as arrays.yaml's `wide_unquoted` so a backend has to compile it.
func TestU64ArrayElementSpellingsAccepted(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      a: {id: 0, type: array, maxcount: 5, items: {type: u64}, " +
		"default: [0, 1, 0x10, 9223372036854775808, \"18446744073709551615\"]}\n"
	if errs := validateString(t, src); errs != nil {
		t.Fatalf("every legal u64 element spelling should validate, got:\n%s", errs.Error())
	}
}

// The signed twin. An i64 element may be negative in either spelling, and "-0" is
// a legal signed decimal (decIntRe accepts it, and so does the shipped schema's
// i64 pattern) — the sign is only refused where the type is unsigned.
func TestI64ArrayElementSpellingsAccepted(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      a: {id: 0, type: array, maxcount: 5, items: {type: i64}, " +
		"default: [-1, 0, \"-0\", \"-9223372036854775808\", \"9223372036854775807\"]}\n"
	if errs := validateString(t, src); errs != nil {
		t.Fatalf("every legal i64 element spelling should validate, got:\n%s", errs.Error())
	}
}

// TestWrapperArrayElementsWithoutDefaultStillValidate is the other half of the
// generator#497 rule, and the thing a too-broad version of it would break: an
// array whose element type is a string, a blob, a struct, a union or a nested
// array is a normal, supported shape — the corpus generates all five for every
// backend. Only the `default` KEY is refused, and only on those element types; a
// native-element array keeps its default.
func TestWrapperArrayElementsWithoutDefaultStillValidate(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      st: {id: 0, type: array, maxcount: 2, items: {type: string, maxlen: 8}}\n" +
		"      bl: {id: 1, type: array, maxcount: 2, items: {type: blob, maxlen: 8}}\n" +
		"      s: {id: 2, type: array, maxcount: 2, items: {type: struct, fields: {x: {id: 0, type: u32}}}}\n" +
		"      u: {id: 3, type: array, maxcount: 2, items: {type: union, oneof: {p: {id: 0, type: u32}}}}\n" +
		"      n: {id: 4, type: array, maxcount: 2, items: {type: array, maxcount: 2, items: {type: u64}}}\n" +
		"      leaf: {id: 5, type: array, maxcount: 2, items: {type: u64}, default: [1, 2]}\n"
	if errs := validateString(t, src); errs != nil {
		t.Fatalf("wrapper array elements without a default should validate, got:\n%s", errs.Error())
	}
}

// TestEveryArrayElemKindRejectsABogusDefault pins the partition that IS this bug.
//
// Three lists have to stay in sync: `arrayElem` (every legal element kind),
// `wrapperArrayElem` (the kinds whose `default` is refused outright), and the
// `switch etyp` arms of checkArrayElem (the kinds whose default is checked
// element by element). They partition arrayElem today — but a kind added to
// arrayElem with NEITHER an arm nor a wrapperArrayElem entry falls through both,
// which is exactly how an `array<array<T>>` default came to be accepted by
// nothing and emitted by nothing (#497), and how `array<string>` and
// `array<blob>` were then missed by the first draft of the fix.
//
// So: for every kind in arrayElem, hand it a default that is wrong for a native
// element (a mapping is not an integer, a number, a boolean or a mask) and
// forbidden outright for a wrapper one, and require an error. A future kind with
// no arm and no entry accepts the mapping silently and fails here, naming itself.
// This is the third fix in this family (#477, #484, #497) whose first draft
// missed a type; nothing but a test over the list itself catches the fourth.
func TestEveryArrayElemKindRejectsABogusDefault(t *testing.T) {
	// An otherwise VALID `items` mapping per kind, so the only thing that can be
	// wrong about each schema below is the default.
	items := map[string]string{
		"u8": "{type: u8}", "u16": "{type: u16}",
		"u32": "{type: u32}", "u64": "{type: u64}",
		"i8": "{type: i8}", "i16": "{type: i16}",
		"i32": "{type: i32}", "i64": "{type: i64}",
		"fp32": "{type: fp32}", "fp64": "{type: fp64}",
		"boolean":  "{type: boolean}",
		"string":   "{type: string, maxlen: 8}",
		"blob":     "{type: blob, maxlen: 8}",
		"enum":     "{type: enum, enum: {A: 0, B: 1}}",
		"bitfield": "{type: bitfield, bits: {a: {pos: 0}}}",
		"struct":   "{type: struct, fields: {x: {id: 0, type: u32}}}",
		"union":    "{type: union, oneof: {p: {id: 0, type: u32}}}",
		"array":    "{type: array, maxcount: 2, items: {type: u64}}",
	}
	for _, kind := range arrayElem {
		spec, ok := items[kind]
		if !ok {
			t.Fatalf("arrayElem gained %q with no items spelling in this test; add one, "+
				"and give the kind either a checkArrayElem arm or a wrapperArrayElem entry", kind)
		}
		src := "version: 1\nmessages:\n  M:\n    payload:\n" +
			"      a: {id: 0, type: array, maxcount: 2, items: " + spec + ", default: [{__bogus__: 1}]}\n"
		if errs := validateString(t, src); errs == nil {
			t.Errorf("array<%s> accepted a mapping as its default element: %q is in arrayElem "+
				"but has neither a checkArrayElem arm nor a wrapperArrayElem entry, so its "+
				"default is validated by nothing and (per #497) emitted by nothing", kind, kind)
		}
	}
}

// TestArrayUnitAndDecimalsFollowTheLeafElement pins the array half of the
// field-level metadata rule: `unit` describes each element, so it is accepted
// exactly when the LEAF element type (the innermost one under nested arrays) is
// one of the ten numeric types, and `decimals` exactly when that leaf is
// fp32/fp64. Every element kind is tried both flat and one level nested, so a
// kind added to arrayElem cannot slip past the rule unnoticed.
func TestArrayUnitAndDecimalsFollowTheLeafElement(t *testing.T) {
	items := map[string]string{
		"u8": "{type: u8}", "u16": "{type: u16}", "u32": "{type: u32}", "u64": "{type: u64}",
		"i8": "{type: i8}", "i16": "{type: i16}", "i32": "{type: i32}", "i64": "{type: i64}",
		"fp32": "{type: fp32}", "fp64": "{type: fp64}",
		"boolean":  "{type: boolean}",
		"string":   "{type: string, maxlen: 8}",
		"blob":     "{type: blob, maxlen: 8}",
		"enum":     "{type: enum, enum: {A: 0}}",
		"bitfield": "{type: bitfield, bits: {a: {pos: 0}}}",
		"struct":   "{type: struct, fields: {x: {id: 0, type: u32}}}",
		"union":    "{type: union, oneof: {p: {id: 0, type: u32}}}",
	}
	for _, kind := range arrayElem {
		if kind == "array" {
			continue // the nested shapes below cover it
		}
		leaf, ok := items[kind]
		if !ok {
			t.Fatalf("arrayElem gained %q with no items spelling in this test; add one", kind)
		}
		numeric := numericLeafTypes[kind]
		float := kind == "fp32" || kind == "fp64"
		for _, shape := range []struct{ name, items string }{
			{"array<" + kind + ">", leaf},
			{"array<array<" + kind + ">>", "{type: array, items: " + leaf + "}"},
		} {
			for _, meta := range []struct {
				key, value string
				allowed    bool
			}{
				{"unit", "kPa", numeric},
				{"decimals", "2", float},
			} {
				src := "version: 1\nmessages:\n  M:\n    payload:\n" +
					"      a: {id: 0, type: array, " + meta.key + ": " + meta.value + ", items: " + shape.items + "}\n"
				errs := validateString(t, src)
				switch {
				case meta.allowed && errs != nil:
					t.Errorf("%s with %s should validate, got:\n%s", shape.name, meta.key, errs.Error())
				case !meta.allowed && errs == nil:
					t.Errorf("%s with %s should be rejected", shape.name, meta.key)
				case !meta.allowed && !strings.Contains(errs.Error(), meta.key+" is allowed only on an array whose leaf element type is"):
					t.Errorf("%s with %s rejected for the wrong reason:\n%s", shape.name, meta.key, errs.Error())
				}
			}
		}
	}
}

// Both keys together, and the 0..15 range still applies to an array's decimals.
func TestArrayDecimalsRangeAndCombinedMetadata(t *testing.T) {
	ok := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      a: {id: 0, type: array, unit: V, decimals: 3, maxcount: 4, items: {type: fp64}}\n"
	if errs := validateString(t, ok); errs != nil {
		t.Fatalf("unit + decimals on an fp64 array should validate, got:\n%s", errs.Error())
	}
	bad := "version: 1\nmessages:\n  M:\n    payload:\n" +
		"      a: {id: 0, type: array, decimals: 16, items: {type: fp32}}\n"
	errs := validateString(t, bad)
	if errs == nil || !strings.Contains(errs.Error(), "decimals must be an integer in 0..15") {
		t.Fatalf("decimals 16 on an fp32 array should be rejected by the range check, got: %v", errs)
	}
}

func TestUInt64MaxStringAccepted(t *testing.T) {
	src := "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: u64, default: \"18446744073709551615\"}\n"
	if errs := validateString(t, src); errs != nil {
		t.Fatalf("u64 max as string should validate, got:\n%s", errs.Error())
	}
}

func TestRefResolutionSharesType(t *testing.T) {
	src := `version: 1
$defs:
  struct:
    Point:
      x: {id: 0, type: i32}
      y: {id: 1, type: i32}
messages:
  M:
    payload:
      p: {id: 0, type: struct, fields: {$ref: '#/$defs/struct/Point'}}
`
	if errs := validateString(t, src); errs != nil {
		t.Fatalf("ref-using doc should validate, got:\n%s", errs.Error())
	}
}

// unionSites wraps one union definition (`oneof` body) at each of the three
// places a union can be declared: a field, an array element, and a $defs union
// referenced by a field.
func unionSites(oneof string) map[string]string {
	return map[string]string{
		"field":   "version: 1\nmessages:\n  M:\n    payload:\n      u: {id: 0, type: union, oneof: " + oneof + "}\n",
		"element": "version: 1\nmessages:\n  M:\n    payload:\n      v: {id: 0, type: array, maxcount: 2, items: {type: union, oneof: " + oneof + "}}\n",
		"defs":    "version: 1\n$defs:\n  union:\n    U: " + oneof + "\nmessages:\n  M:\n    payload:\n      u: {id: 0, type: union, oneof: {$ref: '#/$defs/union/U'}}\n",
	}
}

func TestUnionOptionNonEmptyDefaultRejected(t *testing.T) {
	const msg = "must not declare a non-empty default"
	for _, opt := range []struct{ name, def string }{
		{"string", "{id: 1, type: string, maxlen: 4, default: \"ab\"}"},
		{"blob", "{id: 1, type: blob, maxlen: 4, default: \"AQI=\"}"},
		{"array", "{id: 1, type: array, maxcount: 2, items: {type: u8}, default: [0, 0]}"},
	} {
		for site, src := range unionSites("{a: {id: 0, type: u8}, b: " + opt.def + "}") {
			errs := validateString(t, src)
			if errs == nil || !strings.Contains(errs.Error(), msg) || !strings.Contains(errs.Error(), "of type "+opt.name) {
				t.Errorf("%s option at a %s union: want %q, got: %v", opt.name, site, msg, errs)
			}
		}
	}
}

func TestUnionOptionEmptyDefaultStaysValid(t *testing.T) {
	for _, def := range []string{
		"{id: 1, type: string, maxlen: 4, default: \"\"}",
		"{id: 1, type: array, maxcount: 2, items: {type: u8}, default: []}",
		"{id: 1, type: string, maxlen: 4}",
		"{id: 1, type: u8, default: 7}", // a scalar option keeps its default
	} {
		for site, src := range unionSites("{a: {id: 0, type: u8}, b: " + def + "}") {
			if errs := validateString(t, src); errs != nil {
				t.Errorf("%s at a %s union should validate, got:\n%s", def, site, errs.Error())
			}
		}
	}
}

func TestUnionEmptyOneofRejected(t *testing.T) {
	for site, src := range unionSites("{}") {
		errs := validateString(t, src)
		if errs == nil || !strings.Contains(errs.Error(), "must declare at least one") {
			t.Errorf("empty oneof at a %s union: got %v", site, errs)
		}
	}
}

// TestUnionOptionErrorOncePerLocation pins the reporting shape: an element
// union's violation is reported once, a $defs union's once at #/$defs/... and
// once per referencing site, never twice at the same location.
func TestUnionOptionErrorOncePerLocation(t *testing.T) {
	const bad = "{a: {id: 0, type: u8}, s: {id: 1, type: string, default: \"x\"}}"
	count := func(errs Errors) map[string]int {
		n := map[string]int{}
		for _, e := range errs {
			if strings.Contains(e.Msg, "non-empty default") {
				n[e.Loc]++
			}
		}
		return n
	}
	elem := count(validateString(t, unionSites(bad)["element"]))
	if len(elem) != 1 || elem["#/messages/M/payload/v/items/oneof/s/default"] != 1 {
		t.Errorf("element union: want exactly one report at the element option, got %v", elem)
	}
	src := "version: 1\n$defs:\n  union:\n    U: " + bad + "\nmessages:\n  M:\n    payload:\n" +
		"      u: {id: 0, type: union, oneof: {$ref: '#/$defs/union/U'}}\n" +
		"      v: {id: 1, type: array, maxcount: 2, items: {type: union, oneof: {$ref: '#/$defs/union/U'}}}\n"
	defs := count(validateString(t, src))
	want := map[string]int{
		"#/$defs/union/U/s/default":                    1,
		"#/messages/M/payload/u/oneof/s/default":       1,
		"#/messages/M/payload/v/items/oneof/s/default": 1,
	}
	if len(defs) != len(want) {
		t.Fatalf("$defs union: want %v, got %v", want, defs)
	}
	for loc, n := range want {
		if defs[loc] != n {
			t.Errorf("$defs union: %s reported %d times, want %d (all: %v)", loc, defs[loc], n, defs)
		}
	}
}

func TestFloatDefaultMustBeFinite(t *testing.T) {
	schema := func(typ, def string) string {
		return "version: 1\nmessages:\n  M:\n    payload:\n      f: {id: 0, type: " + typ + ", default: " + def + "}\n"
	}
	for _, typ := range []string{"fp32", "fp64"} {
		for _, def := range []string{".nan", ".inf", "-.inf"} {
			errs := validateString(t, schema(typ, def))
			if errs == nil || !strings.Contains(errs.Error(), "#/messages/M/payload/f/default") ||
				!strings.Contains(errs.Error(), "must be finite") {
				t.Errorf("%s default %s: want a finiteness error at .../f/default, got: %v", typ, def, errs)
			}
		}
	}
	for _, c := range []struct{ typ, def string }{
		{"fp32", "-0.0"}, {"fp64", "-0.0"},
		{"fp32", "3.4028235e+38"}, {"fp32", "-3.4028235e+38"},
		{"fp32", "1.4e-45"}, {"fp64", "5e-324"}, {"fp64", "1.7976931348623157e+308"},
	} {
		if errs := validateString(t, schema(c.typ, c.def)); errs != nil {
			t.Errorf("%s default %s should validate, got:\n%s", c.typ, c.def, errs.Error())
		}
	}
}

func TestFloatArrayDefaultElementMustBeFinite(t *testing.T) {
	schema := func(typ, def string) string {
		return "version: 1\nmessages:\n  M:\n    payload:\n      a: {id: 0, type: array, maxcount: 2, items: {type: " + typ + "}, default: " + def + "}\n"
	}
	for _, typ := range []string{"fp32", "fp64"} {
		for _, def := range []string{"[.nan, 1.0]", "[1.0, .inf]", "[-.inf, 1.0]"} {
			errs := validateString(t, schema(typ, def))
			if errs == nil || !strings.Contains(errs.Error(), "must be finite") {
				t.Errorf("%s array default %s: want a finiteness error, got: %v", typ, def, errs)
			}
		}
		if errs := validateString(t, schema(typ, "[1.5, -0.0]")); errs != nil {
			t.Errorf("%s finite array default should validate, got:\n%s", typ, errs.Error())
		}
	}
}
