package cpp

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

var updateMacros = flag.Bool("update-macros", false, "add every measured header macro missing from macros.go to its list")

var updateGlobals = flag.Bool("update-globals", false, "add every measured global name missing from globals.go to its list")

// macroProbeHeaders are the standard headers a generated C++ file reaches:
// the message header's own includes and the project harness's.
var macroProbeHeaders = []string{
	"cstdint", "string", "vector", "span", "cstddef", "utility", "variant", "new", "memory",
	"iostream", "sstream", "fstream", "ostream", "cstdio", "cstdlib", "cstring",
}

// headerToolchains are the compilers the macro and global-name lists are
// measured with. zig c++ is clang with libc++ and the C library headers of the
// target it is given, so one install covers musl, Windows and macOS.
var headerToolchains = []struct {
	name string
	cmd  []string
}{
	{"glibc", []string{"g++"}},
	{"newlib", []string{"arm-none-eabi-g++"}},
	{"newlib-nano", []string{"arm-none-eabi-g++", "--specs=nano.specs"}},
	{"musl", []string{"zig", "c++", "-target", "x86_64-linux-musl"}},
	{"mingw", []string{"zig", "c++", "-target", "x86_64-windows-gnu"}},
	{"macos", []string{"zig", "c++", "-target", "aarch64-macos"}},
}

// headerProbe is one TU that includes everything a generated file reaches
// against one corelib, and the include flags it needs.
type headerProbe struct {
	name string
	src  string
	incs []string
}

// headerProbes returns the probe of each corelib, and skips the test where a
// compiler or a corelib is missing.
func headerProbes(t *testing.T) []headerProbe {
	t.Helper()
	for _, tc := range headerToolchains {
		if _, err := exec.LookPath(tc.cmd[0]); err != nil {
			t.Skipf("%s not on PATH", tc.cmd[0])
		}
	}
	cppDir, cDir := os.Getenv("SOFAB_CPP_DIR"), os.Getenv("SOFAB_C_DIR")
	if cppDir == "" || cDir == "" {
		t.Skip("SOFAB_CPP_DIR and SOFAB_C_DIR must name the corelib-cpp and corelib-c-cpp checkouts")
	}
	var tu strings.Builder
	for _, h := range macroProbeHeaders {
		fmt.Fprintf(&tu, "#include <%s>\n", h)
	}
	tu.WriteString("#include \"sofab/sofab.hpp\"\n#include \"sofab_test_json.h\"\n")
	shared := "-I" + filepath.Join(cDir, "test", "shared")
	return []headerProbe{
		{"cpp", tu.String(), []string{"-I" + filepath.Join(cppDir, "include"), shared}},
		{"c-cpp", tu.String() + "#include \"sofab/object.h\"\n", []string{"-I" + filepath.Join(cDir, "src", "include"), shared}},
	}
}

// eachToolchain runs measure for every toolchain and corelib in parallel and
// returns the union of the names it reports.
func eachToolchain(t *testing.T, probes []headerProbe, measure func(t *testing.T, cmd []string, p headerProbe) []string) map[string]bool {
	t.Helper()
	got := map[string]bool{}
	var mu sync.Mutex
	t.Run("measure", func(t *testing.T) {
		for _, tc := range headerToolchains {
			for _, p := range probes {
				t.Run(tc.name+"/"+p.name, func(t *testing.T) {
					t.Parallel()
					names := measure(t, tc.cmd, p)
					mu.Lock()
					defer mu.Unlock()
					for _, n := range names {
						got[n] = true
					}
				})
			}
		}
	})
	return got
}

// runProbe compiles src with cmd and args and returns stdout, stderr and the
// compiler's verdict.
func runProbe(t *testing.T, cmd []string, p headerProbe, src string, args ...string) (string, string, error) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "probe.cpp")
	if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	all := append(append(append(append([]string{}, cmd[1:]...), args...), p.incs...), file)
	var out, stderr bytes.Buffer
	c := exec.Command(cmd[0], all...)
	c.Stdout, c.Stderr = &out, &stderr
	err := c.Run()
	return out.String(), stderr.String(), err
}

var macroIdent = regexp.MustCompile(`^#define ([A-Za-z][A-Za-z0-9]*(?:_[A-Za-z0-9]+)*)[ (]`)

// measureHeaderMacros preprocesses a probe in -std=c++20 and -std=gnu++20 and
// returns every macro whose name a schema name or a type identifier can spell
// -- SOFAB_* and SOFABGEN_* aside, which are escaped by prefix.
func measureHeaderMacros(t *testing.T, cmd []string, p headerProbe) []string {
	var got []string
	for _, std := range []string{"c++20", "gnu++20"} {
		out, stderr, err := runProbe(t, cmd, p, p.src, "-std="+std, "-dM", "-E")
		if err != nil {
			t.Fatalf("%s: %v\n%s", strings.Join(cmd, " "), err, stderr)
		}
		for _, line := range strings.Split(out, "\n") {
			if m := macroIdent.FindStringSubmatch(line); m != nil && !sofabPrefixed(m[1]) {
				got = append(got, m[1])
			}
		}
	}
	return got
}

// TestHeaderMacrosAreListed re-measures the macro list: every macro the
// headers define, on every toolchain in headerToolchains, must be on it, or a
// schema name spelled like one compiles into whatever the macro expands to.
// Needs g++, arm-none-eabi-g++, zig and both corelibs (SOFAB_CPP_DIR,
// SOFAB_C_DIR -- the variables run.sh and the generated Makefile read);
// skipped otherwise. -update-macros adds the missing names to macros.go; then
// regenerate the collision schema with -update.
func TestHeaderMacrosAreListed(t *testing.T) {
	missing := missingNames(eachToolchain(t, headerProbes(t), measureHeaderMacros), cppHeaderMacros)
	if len(missing) == 0 {
		return
	}
	if *updateMacros {
		if err := rewriteNameList("macros.go", "cppHeaderMacroList", cppHeaderMacros, missing); err != nil {
			t.Fatal(err)
		}
		t.Logf("added %d names to macros.go; regenerate reserved.yaml with -update", len(missing))
		return
	}
	t.Errorf("%d header macros are not on the list (run with -update-macros): %s", len(missing), strings.Join(missing, " "))
}

var (
	anyIdent = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
	// probeError is an error on a line of the candidate list, in both g++'s and
	// clang's format.
	probeError = regexp.MustCompile(`(?m)^PROBE:(\d+):\d+: error: `)
)

// measureGlobalNames returns every name the headers of a probe declare at
// global scope: each identifier of the preprocessed TU that checkNamespace does
// not refuse for another reason is tried as an empty top-level namespace, one
// per line, and the lines the compiler rejects name the clashes.
func measureGlobalNames(t *testing.T, cmd []string, p headerProbe) []string {
	const std = "-std=gnu++20"
	pre, stderr, err := runProbe(t, cmd, p, p.src, std, "-E", "-P")
	if err != nil {
		t.Fatalf("%s: %v\n%s", strings.Join(cmd, " "), err, stderr)
	}
	seen := map[string]bool{}
	var names []string
	var tu strings.Builder
	tu.WriteString(p.src + "#line 1 \"PROBE\"\n")
	for _, n := range anyIdent.FindAllString(pre, -1) {
		if seen[n] || namespaceNameFault(n) != "" {
			continue
		}
		seen[n] = true
		names = append(names, n)
		fmt.Fprintf(&tu, "namespace %s {}\n", n)
	}
	// -c -o keeps zig from building its libc++ for a link, and its object file
	// out of the source tree.
	args := []string{std, "-w", "-fsyntax-only", "-c", "-o", filepath.Join(t.TempDir(), "probe.o")}
	if cmd[0] == "zig" {
		args = append(args, "-ferror-limit=0")
	} else {
		args = append(args, "-fmax-errors=0")
	}
	_, stderr, _ = runProbe(t, cmd, p, tu.String(), args...)
	clash := map[string]bool{}
	var got []string
	for _, m := range probeError.FindAllStringSubmatch(stderr, -1) {
		i, err := strconv.Atoi(m[1])
		if err != nil || i < 1 || i > len(names) {
			t.Fatalf("error on line %s of a list of %d names", m[1], len(names))
		}
		if n := names[i-1]; !clash[n] {
			clash[n] = true
			got = append(got, n)
		}
	}
	// Names every C library declares: without them the probe itself is broken.
	for _, n := range []string{"printf", "size_t", "malloc", "strlen"} {
		if !clash[n] {
			t.Fatalf("the probe did not find %s:\n%.2000s", n, stderr)
		}
	}
	return got
}

// TestGlobalNamesAreListed re-measures cppGlobalNames: every name the headers
// declare at global scope, on every toolchain in headerToolchains, must be on
// it, or a namespace spelled like one is accepted and does not compile. Same
// requirements as TestHeaderMacrosAreListed; -update-globals adds the missing
// names to globals.go.
func TestGlobalNamesAreListed(t *testing.T) {
	missing := missingNames(eachToolchain(t, headerProbes(t), measureGlobalNames), cppGlobalNames)
	if len(missing) == 0 {
		return
	}
	if *updateGlobals {
		if err := rewriteNameList("globals.go", "cppGlobalNameList", cppGlobalNames, missing); err != nil {
			t.Fatal(err)
		}
		t.Logf("added %d names to globals.go", len(missing))
		return
	}
	t.Errorf("%d global names are not on the list (run with -update-globals): %s", len(missing), strings.Join(missing, " "))
}

// missingNames is measured minus list, sorted.
func missingNames(measured, list map[string]bool) []string {
	var missing []string
	for n := range measured {
		if !list[n] {
			missing = append(missing, n)
		}
	}
	sort.Strings(missing)
	return missing
}

// rewriteNameList writes the list constant name in path as the sorted union of
// what it holds and add, eight names to a line.
func rewriteNameList(path, name string, list map[string]bool, add []string) error {
	src, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	names := append([]string{}, add...)
	for n := range list {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	decl := "const " + name + " = `"
	b.WriteString(decl + "\n")
	for i := 0; i < len(names); i += 8 {
		end := min(i+8, len(names))
		b.WriteString(strings.Join(names[i:end], " ") + "\n")
	}
	b.WriteString("`\n")
	s := string(src)
	start := strings.Index(s, decl)
	if start < 0 {
		return fmt.Errorf("%s: no %s", path, name)
	}
	end := strings.Index(s[start+len(decl):], "`")
	if end < 0 {
		return fmt.Errorf("%s: unterminated %s", path, name)
	}
	end += start + len(decl) + 1
	for end < len(s) && s[end] == '\n' {
		end++
	}
	return os.WriteFile(path, []byte(s[:start]+b.String()+s[end:]), 0o644)
}
