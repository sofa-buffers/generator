package parser

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

const refDefs = `version: 1
$defs:
  struct:
    S: { a: { id: 0, type: array, maxcount: 3, items: { type: u8 }, default: [1] }, e: { id: 1, type: enum, enum: { A: 0 } }, b: { id: 2, type: bitfield, bits: { f: { pos: 0 } } } }
    T: { $ref: '#/$defs/struct/S' }
  union:
    U: { x: { id: 0, type: u8 } }
  enum:
    E: { A: 0 }
  bitfield:
    B: { f: { pos: 0 } }
  type:
    V: { type: array, maxcount: 3, items: { type: u8 } }
    W: { $ref: '#/$defs/type/V' }
`

// A $ref is accepted exactly where one may stand.
func TestRefPositions(t *testing.T) {
	field := func(f string) string { return refDefs + "messages:\n  m:\n    payload:\n      f: " + f + "\n" }
	cases := []struct{ name, src, loc string }{
		{"fields", field(`{ id: 0, type: struct, fields: { $ref: '#/$defs/struct/S' } }`), ""},
		{"oneof", field(`{ id: 0, type: union, oneof: { $ref: '#/$defs/union/U' } }`), ""},
		{"enum", field(`{ id: 0, type: enum, enum: { $ref: '#/$defs/enum/E' } }`), ""},
		{"bits", field(`{ id: 0, type: bitfield, bits: { $ref: '#/$defs/bitfield/B' } }`), ""},
		{"type of an element", field(`{ id: 0, type: array, items: { type: array, items: { type: struct, fields: { $ref: '#/$defs/struct/T' } } } }`), ""},
		{"named type", field(`{ id: 0, type: { $ref: '#/$defs/type/V' } }`), ""},
		{"named type of an element", field(`{ id: 0, type: array, items: { type: { $ref: '#/$defs/type/W' } } }`), ""},
		{"payload", refDefs + "messages: { m: { payload: { $ref: '#/$defs/struct/S' } } }\n", ""},

		{"single field", field(`{ $ref: '#/$defs/struct/S/a' }`), "#/messages/m/payload/f"},
		{"field of a $defs struct", "version: 1\n$defs: { struct: { S: { a: { id: 0, type: u8 } }, T: { b: { $ref: '#/$defs/struct/S/a' } } } }\n", "#/$defs/struct/T/b"},
		{"payload of another message", field(`{ id: 0, type: struct, fields: { $ref: '#/messages/n/payload' } }`) + "  n: { payload: { g: { id: 0, type: u8 } } }\n", "#/messages/m/payload/f/fields"},
		{"named type outside $defs/type", field(`{ id: 0, type: { $ref: '#/$defs/enum/E' } }`), "#/messages/m/payload/f/type"},
		{"fields from $defs/type", field(`{ id: 0, type: struct, fields: { $ref: '#/$defs/type/V' } }`), "#/messages/m/payload/f/fields"},
		{"items", field(`{ id: 0, type: array, items: { $ref: '#/$defs/struct/S/a/items' } }`), "#/messages/m/payload/f/items"},
		{"inner items", field(`{ id: 0, type: array, items: { type: array, items: { $ref: '#/$defs/struct/S/a/items' } } }`), "#/messages/m/payload/f/items/items"},
		{"maxcount", field(`{ id: 0, type: array, maxcount: { $ref: '#/$defs/struct/S/a/maxcount' }, items: { type: u8 } }`), "#/messages/m/payload/f/maxcount"},
		{"id", field(`{ id: { $ref: '#/$defs/struct/S/a/id' }, type: u8 }`), "#/messages/m/payload/f/id"},
		{"default", field(`{ id: 0, type: array, items: { type: u8 }, default: { $ref: '#/$defs/struct/S/a/default' } }`), "#/messages/m/payload/f/default"},
		{"default element", field(`{ id: 0, type: array, items: { type: u8 }, default: [{ $ref: '#/$defs/struct/S/a/id' }] }`), "#/messages/m/payload/f/default/0"},
		{"enum of another field", field(`{ id: 0, type: enum, enum: { $ref: '#/messages/n/payload/g/enum' } }`) + "  n: { payload: { g: { id: 0, type: enum, enum: { A: 0 } } } }\n", "#/messages/m/payload/f/enum"},
		{"bits of another field", field(`{ id: 0, type: bitfield, bits: { $ref: '#/messages/n/payload/g/bits' } }`) + "  n: { payload: { g: { id: 0, type: bitfield, bits: { f: { pos: 0 } } } } }\n", "#/messages/m/payload/f/bits"},
		{"enum constant", field(`{ id: 0, type: enum, enum: { A: { $ref: '#/$defs/enum/E/A' } } }`), "#/messages/m/payload/f/enum/A"},
		{"bitfield flag", field(`{ id: 0, type: bitfield, bits: { g: { $ref: '#/$defs/bitfield/B/f' } } }`), "#/messages/m/payload/f/bits/g"},
		{"message", refDefs + "messages: { n: { payload: {} }, m: { $ref: '#/messages/n' } }\n", "#/messages/m"},
		{"messages", "version: 1\n$defs: { struct: {} }\nmessages: { $ref: '#/$defs/struct' }\n", "#/messages"},
		{"$defs category", "version: 1\n$defs: { struct: { $ref: '#/messages/m/payload' } }\nmessages: { m: { payload: {} } }\n", "#/$defs/struct"},
		{"inside a $defs struct", "version: 1\n$defs: { struct: { S: { a: { id: 0, type: array, maxcount: 3, items: { type: u8 } }, b: { id: 1, type: array, items: { $ref: '#/$defs/struct/S/a/items' } } } } }\n", "#/$defs/struct/S/b/items"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			doc, err := Parse([]byte(c.src), "t.yaml")
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := doc.Resolve()
			if c.loc == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				if errs := Validate(resolved); errs != nil {
					t.Fatalf("invalid: %v", errs)
				}
				return
			}
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), c.loc+": $ref ") {
				t.Errorf("not reported at %s: %v", c.loc, err)
			}
		})
	}
}

func TestEmptyBlobDefault(t *testing.T) {
	for _, src := range []string{
		`{ id: 0, type: blob, maxlen: 4, default: "" }`,
		`{ id: 0, type: union, oneof: { b: { id: 1, type: blob, maxlen: 4, default: "" } } }`,
	} {
		if errs := validateString(t, "version: 1\nmessages: { m: { payload: { b: "+src+" } } }\n"); errs != nil {
			t.Errorf("%s: %v", src, errs)
		}
	}
	if errs := validateString(t, "version: 1\nmessages: { m: { payload: { b: { id: 0, type: blob, default: \"=\" } } } }\n"); errs == nil {
		t.Error(`"=" is no base64`)
	}
}

// An editor checks a definition against the JSON Schema as it is written, so the schema
// has to take a $ref wherever a definition or a payload may be one.
func TestSchemaTakesRefs(t *testing.T) {
	raw, err := os.ReadFile("../../schema/sofabuffers-schema-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	const name = "^[A-Za-z][A-Za-z0-9]*(_[A-Za-z0-9]+)*$"
	sites := [][]string{{"properties", "messages", "patternProperties", name, "properties", "payload"}}
	for _, cat := range []string{"struct", "union", "enum", "bitfield", "type"} {
		sites = append(sites, []string{"properties", "$defs", "properties", cat, "patternProperties", name})
	}
	for _, key := range []string{"fields", "oneof", "enum", "bits", "type"} {
		sites = append(sites, []string{"$defs", "arrayItems", "properties", key})
	}
	sites = append(sites, []string{"$defs", "field", "properties", "type"}, []string{"$defs", "namedType", "properties", "type"})
	at := func(path ...string) map[string]any {
		cur := schema
		for _, k := range path {
			m, _ := cur.(map[string]any)
			cur = m[k]
		}
		m, _ := cur.(map[string]any)
		return m
	}
	takesRef := func(s map[string]any) bool {
		if s["$ref"] == "#/$defs/reference" {
			s = at("$defs", "reference")
		}
		props, _ := s["properties"].(map[string]any)
		return props["$ref"] != nil
	}
	for _, site := range sites {
		branches, _ := at(site...)["oneOf"].([]any)
		found := false
		for _, b := range branches {
			m, _ := b.(map[string]any)
			found = found || takesRef(m)
		}
		if !found {
			t.Errorf("%v takes no $ref", site)
		}
	}
}
