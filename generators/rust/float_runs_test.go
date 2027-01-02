package rust

import (
	"strings"
	"testing"
)

const floatRunsSrc = `
version: 1
messages:
  m:
    payload:
      f: { id: 0, type: fp32 }
      a: { id: 1, type: array, maxcount: 4, items: { type: fp32 } }
      d: { id: 2, type: array, items: { type: fp64 } }
      rows: { id: 3, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: fp32 } } }
      u:
        id: 4
        type: union
        oneof:
          n: { id: 0, type: u32 }
          v: { id: 1, type: array, maxcount: 2, items: { type: fp64 } }
`

// corelib-rs hands float array elements over in runs of wire bytes. The run
// callback names the destination and nothing else: the corelib does the copy.
// The scalar callback has no array arm and no discard guard left.
func TestRustFloatArraysTakeRuns(t *testing.T) {
	m := moduleFromYAML(t, floatRunsSrc, map[string]any{"max_dyn_array_count": 100})
	for _, want := range []string{
		"    fn fp32(&mut self, id: sofab::Id, value: f32) {\n" +
			"        match (self.cur, id) {\n" +
			"            (_Loc::Root, 0) => self.m.f = value,\n" +
			"            _ => {}\n" +
			"        }\n" +
			"    }\n",
		"    fn fp32_run(&mut self, id: sofab::Id, run: &[[u8; 4]]) {\n" +
			"        if self.afill == 0 { return; }\n" +
			"        self.afill -= run.len();\n" +
			"        match (self.cur, id) {\n" +
			"            (_Loc::Root, 1) => { sofab::arrays::append(&mut self.m.a, run); },\n",
		"if let Some(_r) = self.m.rows.get_mut(self._ix0) { sofab::arrays::append(_r, run); }",
		"    fn fp64_run(&mut self, id: sofab::Id, run: &[[u8; 8]]) {\n",
		// An unbounded array still drops its elements after a refused cap.
		"(_Loc::Root, 2) => { { if !self.lim { sofab::arrays::append(&mut self.m.d, run); } }; },",
		// A union option is reached through its accessor.
		"sofab::arrays::append(self.m.u.v_mut(), run);",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("missing %q:\n%s", want, m)
		}
	}
	// No fp64 scalar in the message, so no scalar callback for it.
	if strings.Contains(m, "fn fp64(") {
		t.Errorf("fp64() has nothing to store:\n%s", m)
	}
}

// corelib-rs-no-std has no run callback and keeps the per-element delivery.
func TestRustNoStdFloatArraysStayPerElement(t *testing.T) {
	src := strings.Replace(floatRunsSrc, "items: { type: fp64 }", "maxcount: 4, items: { type: fp64 }", 1)
	m := moduleFromYAML(t, src, map[string]any{"corelib": "rs-no-std"})
	for _, bad := range []string{"_run(", "sofab::arrays"} {
		if strings.Contains(m, bad) {
			t.Errorf("rs-no-std must not use %q:\n%s", bad, m)
		}
	}
	if !strings.Contains(m, "(_Loc::Root, 1) => { if self.afill == 0 { return; } self.afill -= 1; ") {
		t.Errorf("rs-no-std stores float elements one by one:\n%s", m)
	}
}
