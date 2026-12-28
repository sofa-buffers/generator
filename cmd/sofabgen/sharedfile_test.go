package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSharedFileOfAnotherSchema: the shared $defs file has a fixed name, so a
// second schema in the same folder would replace the first one's. The run must
// stop before it writes anything, while every ordinary regeneration goes on.
func TestSharedFileOfAnotherSchema(t *testing.T) {
	schema := func(msg, def string) string {
		return "version: 1\n$defs:\n  struct:\n    " + def + ": { v: { id: 0, type: u16 } }\n" +
			"messages:\n  " + msg + ":\n    payload:\n      f: { id: 0, type: struct, fields: { $ref: '#/$defs/struct/" + def + "' } }\n"
	}
	const plain = "version: 1\nmessages:\n  other:\n    payload:\n      a: { id: 0, type: u8 }\n"

	for _, tc := range []struct{ lang, shared, first string }{
		{"c", "sofab-defs.h", "one_sofab.h"},
		{"cpp", "sofab-defs.hpp", "one.hpp"},
	} {
		for _, emit := range []string{"sources", "project"} {
			t.Run(tc.lang+"/"+emit, func(t *testing.T) {
				dir, out := t.TempDir(), t.TempDir()
				cfg := filepath.Join(dir, "cfg.yaml")
				write(t, cfg, "generic: { emit: "+emit+", tool_banner: mytool }\n")
				gen := func(src string) (int, string) {
					in := filepath.Join(dir, "in.yaml")
					write(t, in, src)
					errf, err := os.Create(filepath.Join(dir, "stderr"))
					if err != nil {
						t.Fatal(err)
					}
					defer errf.Close()
					devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
					if err != nil {
						t.Fatal(err)
					}
					defer devnull.Close()
					code := run([]string{"--config", cfg, "--lang", tc.lang, "--in", in, "--out", out}, devnull, errf)
					msg, _ := os.ReadFile(errf.Name())
					return code, string(msg)
				}
				mustPass := func(what, src string) {
					t.Helper()
					if code, msg := gen(src); code != 0 {
						t.Fatalf("%s: exit %d: %s", what, code, msg)
					}
				}
				mustPass("first run", schema("one", "speed"))
				mustPass("same schema again", schema("one", "speed"))
				mustPass("same message, changed types", schema("one", "pace"))
				mustPass("a schema without $defs", plain)
				// The user's own file may include the shared header.
				write(t, filepath.Join(out, "mine.h"), "#include \""+tc.shared+"\"\n")
				mustPass("a hand-written include", schema("one", "speed"))

				before := tree(t, out)
				code, msg := gen(schema("two", "volume"))
				if code != 1 || !strings.Contains(msg, tc.first+" uses "+tc.shared+" but is not part of this schema") {
					t.Errorf("second schema: exit %d, error %q", code, msg)
				}
				if after := tree(t, out); after != before {
					t.Error("the refused run changed the output folder")
				}

				for p := range strings.SplitSeq(before, "\x00") {
					if name, _, _ := strings.Cut(p, "\n"); strings.HasPrefix(filepath.Base(name), "one") {
						if err := os.Remove(filepath.Join(out, name)); err != nil {
							t.Fatal(err)
						}
					}
				}
				mustPass("after deleting the old message", schema("two", "volume"))
			})
		}
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// tree is every file under dir, as "name\ncontent" entries joined by NUL.
func tree(t *testing.T, dir string) string {
	t.Helper()
	var all []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		all = append(all, rel+"\n"+string(b))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(all, "\x00")
}
