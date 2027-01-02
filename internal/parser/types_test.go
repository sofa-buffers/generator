package parser

import (
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

const namedTypes = `version: 1
$defs:
  type:
    Temp:   { type: i16, unit: C, description: a temperature }
    Alias:  { $ref: '#/$defs/type/Temp' }
    Volt:   { type: fp32, unit: V, decimals: 2 }
    Name:   { type: string, maxlen: 8 }
    Row:    { type: array, maxcount: 3, items: { type: { $ref: '#/$defs/type/Volt' } } }
    Matrix: { type: array, maxcount: 2, items: { type: { $ref: '#/$defs/type/Row' } } }
`

// A named type and the same type written out give the same document.
func TestNamedTypesAreInserted(t *testing.T) {
	cases := []struct{ name, named, plain string }{
		{"scalar", `{ id: 1, type: { $ref: '#/$defs/type/Temp' } }`, `{ id: 1, type: i16, unit: C, description: a temperature }`},
		{"alias", `{ id: 1, type: { $ref: '#/$defs/type/Alias' } }`, `{ id: 1, type: i16, unit: C, description: a temperature }`},
		{"what the field adds", `{ id: 1, type: { $ref: '#/$defs/type/Temp' }, default: 20, description: target, deprecated: true }`, `{ id: 1, type: i16, unit: C, default: 20, description: target, deprecated: true }`},
		{"string", `{ id: 1, type: { $ref: '#/$defs/type/Name' }, default: abc }`, `{ id: 1, type: string, maxlen: 8, default: abc }`},
		{"element", `{ id: 1, type: array, maxcount: 4, items: { type: { $ref: '#/$defs/type/Temp' } } }`, `{ id: 1, type: array, maxcount: 4, unit: C, items: { type: i16 } }`},
		{"string element", `{ id: 1, type: array, items: { type: { $ref: '#/$defs/type/Name' } } }`, `{ id: 1, type: array, items: { type: string, maxlen: 8 } }`},
		{"array", `{ id: 1, type: { $ref: '#/$defs/type/Row' }, default: [1, 2] }`, `{ id: 1, type: array, maxcount: 3, unit: V, decimals: 2, items: { type: fp32 }, default: [1, 2] }`},
		{"nested array", `{ id: 1, type: { $ref: '#/$defs/type/Matrix' } }`, `{ id: 1, type: array, maxcount: 2, unit: V, decimals: 2, items: { type: array, maxcount: 3, items: { type: fp32 } } }`},
		{"array element", `{ id: 1, type: array, maxcount: 5, items: { type: { $ref: '#/$defs/type/Row' } } }`, `{ id: 1, type: array, maxcount: 5, unit: V, decimals: 2, items: { type: array, maxcount: 3, items: { type: fp32 } } }`},
		{"in an inline struct", `{ id: 1, type: struct, fields: { items: { id: 0, type: { $ref: '#/$defs/type/Temp' } }, type: { id: 1, type: u8 } } }`, `{ id: 1, type: struct, fields: { items: { id: 0, type: i16, unit: C, description: a temperature }, type: { id: 1, type: u8 } } }`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			doc, err := Parse([]byte(namedTypes+"messages: { m: { payload: { f: "+c.named+" } } }\n"), "t.yaml")
			if err != nil {
				t.Fatal(err)
			}
			// Twice: a directory of schemas is resolved per file and once merged.
			for range 2 {
				resolved, err := doc.Resolve()
				if err != nil {
					t.Fatal(err)
				}
				if errs := Validate(resolved); errs != nil {
					t.Fatal(errs)
				}
			}
			got := doc.Root.(map[string]any)["messages"].(map[string]any)["m"].(map[string]any)["payload"].(map[string]any)["f"]
			var want any
			if err := yaml.Unmarshal([]byte(c.plain), &want); err != nil {
				t.Fatal(err)
			}
			if want = normalize(want); !reflect.DeepEqual(got, want) {
				t.Errorf("got  %v\nwant %v", got, want)
			}
		})
	}
}

func TestNamedTypeErrors(t *testing.T) {
	field := func(f string) string { return namedTypes + "messages: { m: { payload: { f: " + f + " } } }\n" }
	def := func(d string) string { return "version: 1\n$defs: { type: { " + d + " } }\n" }
	cases := []struct{ name, src, want string }{
		{"missing", field(`{ id: 0, type: { $ref: '#/$defs/type/Nope' } }`), `#/messages/m/payload/f/type: $ref "#/$defs/type/Nope": no such definition`},
		{"bound beside it", field(`{ id: 0, type: { $ref: '#/$defs/type/Name' }, maxlen: 4 }`), `#/messages/m/payload/f/maxlen: "maxlen" cannot stand beside a named type`},
		{"unit twice", field(`{ id: 0, type: array, unit: K, items: { type: { $ref: '#/$defs/type/Temp' } } }`), `#/messages/m/payload/f/unit: "unit" is already set by the named type of the elements`},
		{"default out of range", field(`{ id: 0, type: { $ref: '#/$defs/type/Temp' }, default: 40000 }`), `#/messages/m/payload/f/default`},
		{"default too long", field(`{ id: 0, type: { $ref: '#/$defs/type/Row' }, default: [1, 2, 3, 4] }`), `exceeds maxcount 3`},
		{"id in the type", def(`T: { id: 0, type: u8 }`), `#/$defs/type/T/id: a named type has no "id"`},
		{"default in the type", def(`T: { type: u8, default: 1 }`), `#/$defs/type/T/default: a named type has no "default"`},
		{"struct", def(`T: { type: struct, fields: {} }`), `define this under $defs/struct`},
		{"itself", def(`T: { $ref: '#/$defs/type/T' }`), `circular $ref`},
		{"two", def(`T: { type: array, items: { type: { $ref: '#/$defs/type/U' } } }, U: { type: array, items: { type: { $ref: '#/$defs/type/T' } } }`), `circular $ref`},
		{"count", field(`{ id: 0, type: array, items: { type: u8, count: 3 } }`), `#/messages/m/payload/f/items: "count" is now "maxcount" and stands beside "items"`},
		{"count beside a named type", field(`{ id: 0, type: array, items: { type: { $ref: '#/$defs/type/Temp' }, count: 3 } }`), `#/messages/m/payload/f/items: "count" is now "maxcount" and stands beside "items"`},
		{"maxcount in the element", field(`{ id: 0, type: array, items: { type: u8, maxcount: 3 } }`), `unexpected key "maxcount"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			doc, err := Parse([]byte(c.src), "t.yaml")
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := doc.Resolve()
			if err == nil {
				if errs := Validate(resolved); errs != nil {
					err = errs
				}
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v\nwant %s", err, c.want)
			}
		})
	}
}
