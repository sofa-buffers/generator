package cpp

import (
	"regexp"
	"strings"
	"testing"
)

const floatArrayYAML = `
version: 1
messages:
  m:
    payload:
      a: { id: 0, type: array, maxcount: 3, items: { type: fp32 }, default: [0.0, 1.5] }
      d: { id: 1, type: array, maxcount: 3, items: { type: fp64 }, default: [0.0, 2.5] }
      e: { id: 2, type: array, maxcount: 3, items: { type: fp32 } }
      i: { id: 3, type: array, maxcount: 3, items: { type: u8 }, default: [0, 7] }
      n: { id: 4, type: struct, fields: { b: { id: 0, type: array, maxcount: 2, items: { type: fp32 }, default: [1.5, 0.0] } } }
`

// A float array with a declared default is compared with it by bit pattern
// through sofab::bitsEqual, in the write guard and in _isDefault alike, on every
// storage profile; no IEEE container compare is left (generator#636).
func TestCppFloatArrayDefaultComparesBits(t *testing.T) {
	for _, p := range unionProfiles {
		h := unionFiles(t, floatArrayYAML, p.cfg)["m.hpp"]
		for _, want := range []string{
			"if (!sofab::bitsEqual(a, std::initializer_list<float>{0.0f, 1.5f})) {",
			"if (!sofab::bitsEqual(d, std::initializer_list<double>{0.0, 2.5})) {",
			"if (!sofab::bitsEqual(b, std::initializer_list<float>{1.5f, 0.0f})) {",
			"if (!(sofab::bitsEqual(a, std::initializer_list<float>{0.0f, 1.5f}))) { return false; }",
		} {
			if !strings.Contains(h, want) {
				t.Errorf("%s: missing %q in:\n%s", p.name, want, h)
			}
		}
		for _, bad := range []string{
			"a != std::vector<float>", "a == std::vector<float>",
			"a != sofab::InlineVector<float", "a == sofab::InlineVector<float",
			"d != std::vector<double>", "d != sofab::InlineVector<double",
			"b != std::vector<float>", "b != sofab::InlineVector<float",
		} {
			if strings.Contains(h, bad) {
				t.Errorf("%s: IEEE array compare %q left in:\n%s", p.name, bad, h)
			}
		}
		// An empty default stays empty(); an integer array is no bit compare.
		if !strings.Contains(h, "!e.empty()") {
			t.Errorf("%s: empty-default fp array lost its empty() guard", p.name)
		}
		if !strings.Contains(h, "if (!std::ranges::equal(i, std::initializer_list<") {
			t.Errorf("%s: integer array is not compared with a list:\n%s", p.name, h)
		}
	}
}

// A default is never compared as a temporary container: a std::vector would allocate on
// every encode.
func TestCppDefaultCompareBuildsNoContainer(t *testing.T) {
	const src = `
version: 1
messages:
  m:
    payload:
      n: { id: 0, type: array, maxcount: 4, items: { type: u16 }, default: [1, 2] }
      b: { id: 1, type: array, maxcount: 4, items: { type: boolean }, default: [true, false] }
      e: { id: 2, type: array, maxcount: 4, items: { type: enum, enum: { A: 0, B: 1 } }, default: [1, 0] }
      r: { id: 3, type: blob, maxlen: 8, default: "SGVsbG8=" }
`
	temporary := regexp.MustCompile(`[!=]= (std::vector|sofab::\w+)<.*>\{`)
	for _, p := range unionProfiles {
		h := unionFiles(t, src, p.cfg)["m.hpp"]
		if got := strings.Count(h, "std::ranges::equal("); got != 8 {
			t.Errorf("%s: %d list compares, want 8 (4 fields, guard and _isDefault):\n%s", p.name, got, h)
		}
		if bad := temporary.FindString(h); bad != "" {
			t.Errorf("%s: compares with a temporary container: %s", p.name, bad)
		}
		if !strings.Contains(h, "#include <algorithm>") {
			t.Errorf("%s: std::ranges::equal without <algorithm>", p.name)
		}
	}
}
