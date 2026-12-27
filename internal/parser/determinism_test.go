package parser

import "testing"

// The checks range over Go maps. The same definition must still produce the
// same message on every run.
func TestErrorsAreDeterministic(t *testing.T) {
	for name, src := range map[string]string{
		"duplicate id":      `{version: 1, messages: {M: {payload: {a: {id: 0, type: u8}, b: {id: 0, type: u8}}}}}`,
		"duplicate pos":     `{version: 1, messages: {M: {payload: {a: {id: 0, type: bitfield, bits: {x: {pos: 1}, y: {pos: 1}}}}}}}`,
		"one location":      `{version: 1, p: 0, q: 0, r: 0, messages: {}}`,
		"two dangling refs": `{version: 1, messages: {M: {payload: {a: {$ref: "#/no/a"}, b: {$ref: "#/no/b"}}}}}`,
		"two external refs": `{version: 1, messages: {M: {payload: {a: {$ref: "a.yaml#/x"}, b: {$ref: "b.yaml#/x"}}}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			first := errorOf(t, src)
			for i := 0; i < 100; i++ {
				if got := errorOf(t, src); got != first {
					t.Fatalf("run %d differs:\n%s\n--- first run:\n%s", i, got, first)
				}
			}
		})
	}
}

func errorOf(t *testing.T, src string) string {
	t.Helper()
	doc, err := Parse([]byte(src), "")
	if err != nil {
		return err.Error()
	}
	resolved, err := doc.Resolve()
	if err != nil {
		return err.Error()
	}
	if errs := Validate(resolved); errs != nil {
		return errs.Error()
	}
	t.Fatal("definition was accepted")
	return ""
}
