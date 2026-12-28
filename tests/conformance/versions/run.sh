#!/bin/sh
# Builds and runs generated projects with whatever toolchain is on PATH, to prove
# that the minimum versions they declare are enough and that the newest work, too.
# The full suites (tests/conformance/<lang>/run.sh) run on one version each; this
# one is small enough to run on several.
#
# Usage: tests/conformance/versions/run.sh LANG [CORELIB [CORELIB_C]]
#   C/C++ take CC and CXX, Go takes SOFAB_GO_TOOLCHAIN (e.g. go1.21.13), and
#   SOFAB_VERSIONS_MIN=1 also pins the project's own dependencies to their minimum.
# Requires: go (for sofabgen), python3, git, and the target's toolchain.
set -eu
. "$(dirname "$0")/../lib/corelib.sh"
. "$(dirname "$0")/../lib/corpus_roundtrip.sh"
ROOT=$(cd "$(dirname "$0")/../../.." && pwd)
LANG_=$1; CORELIB=${2:-}; CORELIB_C=${3:-}
MIN=${SOFAB_VERSIONS_MIN:-}
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
export JAVA_TOOL_OPTIONS="${JAVA_TOOL_OPTIONS:+$JAVA_TOOL_OPTIONS }-XX:-UsePerfData"

case "$LANG_" in
    c) repo=corelib-c-cpp ;;         cpp) repo=corelib-cpp ;;     csharp) repo=corelib-cs ;;
    kotlin) repo=corelib-kotlin-mp ;; python) repo=corelib-py ;;  typescript) repo=corelib-ts ;;
    rust) repo=corelib-rs ;;          *) repo=corelib-$LANG_ ;;
esac
[ -n "$CORELIB" ] || { CORELIB="$WORK/corelib"; clone_corelib $repo "$CORELIB"; }
CORELIB=$(cd "$CORELIB" && pwd)
case "$LANG_" in
    cpp) second=corelib-c-cpp ;; rust) second=corelib-rs-no-std ;; *) second= ;;
esac
if [ -n "$second" ]; then
    [ -n "$CORELIB_C" ] || { CORELIB_C="$WORK/corelib2"; clone_corelib $second "$CORELIB_C"; }
    CORELIB_C=$(cd "$CORELIB_C" && pwd)
fi

# The corelib whose declared minimums the generated project has to match. For the
# registries a generated manifest names a corelib release in, the minimum leg then
# runs against exactly that release.
MAIN=$CORELIB
if [ -n "$MIN" ]; then
    case "$LANG_" in
        python) floor=$(sed -n 's/^dependencies = \["sofa-buffers-corelib>=\([0-9.]*\)"\]$/\1/p' "$ROOT/generators/python/project.go") ;;
        typescript) floor=$(sed -n 's/^ *"@sofa-buffers\/corelib": ">=\([0-9.]*\)"$/\1/p' "$ROOT/generators/typescript/project.go") ;;
        *) floor=none ;;
    esac
    [ -n "$floor" ] || { echo "FAIL: the generated $LANG_ manifest declares no minimum corelib version"; exit 1; }
    if [ "$floor" != none ]; then
        CORELIB="$WORK/corelib-min"
        git clone -q --depth 1 --branch "v$floor" "https://github.com/sofa-buffers/$repo.git" "$CORELIB" 2>/dev/null \
            || { echo "FAIL: $repo has no release v$floor, the minimum the generated manifest declares"; exit 1; }
        echo "==> $repo release $floor"
    fi
fi

( cd "$ROOT" && go build -o "$WORK/sofabgen" ./cmd/sofabgen )

# What differs most between toolchains: every field kind, unions, nested rows,
# names that are keywords, and one realistic message set.
DEFS="$ROOT/examples/messages/realworld/vehicle_telemetry.yaml"
for d in unions strings_blobs seq_elements nested_rows named_kinds keywords; do
    DEFS="$DEFS $ROOT/tests/matrix/corpus/defs/$d.yaml"
done

generate() { # CONFIG DEF OUT
    printf 'generic: { emit: project }\ntargets: { %s: { %s } }\n' "$LANG_" "$1" > "$WORK/cfg.yaml"
    "$WORK/sofabgen" --config "$WORK/cfg.yaml" --lang "$LANG_" --in "$2" --out "$3" > "$WORK/gen.log" \
        || { cat "$WORK/gen.log"; exit 1; }
}

# The build functions end every step in `|| return 1`: they are called on the left
# of a `||`, where the shell ignores `set -e`.
#
# each LABEL CONFIG: generate, build (a function per language, which sets RUN) and
# round-trip every definition.
each() {
    label=$1; config=$2
    for def in $DEFS; do
        name=$(basename "$def" .yaml); out="$WORK/$label/$name"
        generate "$config" "$def" "$out"
        [ "$name" != unions ] || python3 "$ROOT/tests/conformance/versions/check_floors.py" "$LANG_" "$out" "$MAIN" || exit 1
        extra=; cwd=
        build "$out" > "$WORK/build.log" 2>&1 || { tail -40 "$WORK/build.log"; echo "FAIL: [$label] $name does not build"; exit 1; }
        # shellcheck disable=SC2086
        corpus_roundtrip "$label" "$LANG_" "$def" "$WORK/$label.tally" $cwd $extra -- $RUN
    done
    corpus_roundtrip_summary "$label" "$WORK/$label.tally"
}

case "$LANG_" in
c)
    "${CC:-cc}" --version | head -1; ${CMAKE:-cmake} --version | head -1
    build() {
        mkdir -p "$1/build"
        ( cd "$1/build" && ${CMAKE:-cmake} -DSOFAB_C_CORELIB="$CORELIB" -DCMAKE_C_FLAGS="-Wall -Wextra -Werror" .. && ${CMAKE:-cmake} --build . ) || return 1
        RUN="$1/build/harness"
    }
    each c "" ;;
cpp)
    "${CXX:-g++}" --version | head -1
    # corelib-c-cpp's message base has no virtual destructor, to save flash, and
    # nothing deletes through it. Clang warns wherever a std::vector holds one.
    quiet=; case "${CXX:-g++}" in clang*) quiet=-Wno-delete-non-abstract-non-virtual-dtor ;; esac
    build() {
        make -C "$1" SOFAB_CPP_DIR="$CORELIB" SOFAB_C_DIR="$CORELIB_C" CC="${CC:-gcc}" CXX="${CXX:-g++}" \
            CXXFLAGS="-O2 -Werror $quiet" || return 1
        RUN="$1/harness/harness"
    }
    each cpp "corelib: cpp"
    each cpp-c-cpp "corelib: c-cpp"
    each cpp-c-cpp-dyn "corelib: c-cpp, allow_dynamic: true" ;;
csharp)
    dotnet --list-runtimes | grep NETCore.App
    export SOFAB_CS_CORELIB="$CORELIB"
    build() { ( cd "$1" && dotnet build -v q -warnaserror ) || return 1; RUN="dotnet $(ls "$1"/bin/Debug/*/harness.dll)"; }
    each csharp "" ;;
dart)
    dart --version
    build() {
        sed -i "s#\${SOFAB_DART_CORELIB}#$CORELIB#" "$1/pubspec.yaml"
        ( cd "$1" && dart pub get && dart analyze --fatal-infos && dart compile exe bin/harness.dart -o harness ) || return 1
        RUN="$1/harness"; extra="--int64-json string"
    }
    each dart "" ;;
go)
    tc=${SOFAB_GO_TOOLCHAIN:-$(go env GOVERSION)}
    GOTOOLCHAIN=$tc go version
    build() {
        sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$1/go.mod"
        ( cd "$1" && GOFLAGS=-mod=mod GOTOOLCHAIN=$tc go vet ./... && GOFLAGS=-mod=mod GOTOOLCHAIN=$tc go build -o harness.bin ./harness ) || return 1
        RUN="$1/harness.bin"
    }
    each go "" ;;
java)
    java -version 2>&1 | grep -v Picked | head -1
    ( cd "$CORELIB" && mvn -q -DskipTests install )
    VER=$(sed -n 's#^  <version>\(.*\)</version>#\1#p' "$CORELIB/pom.xml" | head -1)
    build() { ( cd "$1" && mvn -q -Dsofab.version="$VER" package ) || return 1; RUN="java -jar $1/target/harness.jar"; }
    each java "" ;;
kotlin)
    java -version 2>&1 | grep -v Picked | head -1
    ( cd "$CORELIB" && ./gradlew --console=plain -q publishJvmPublicationToMavenLocal publishKotlinMultiplatformPublicationToMavenLocal )
    VER=$(sed -n 's/^version = "\(.*\)"$/\1/p' "$CORELIB/build.gradle.kts" | head -1)
    build() {
        [ -z "${SOFAB_KOTLIN:-}" ] || sed -i "s/version \"[^\"]*\"/version \"$SOFAB_KOTLIN\"/" "$1/build.gradle.kts"
        ( cd "$1" && "$CORELIB/gradlew" --console=plain -q -Psofab.version="$VER" installDist ) || return 1
        RUN="$1/build/install/$(ls "$1/build/install")/bin/$(ls "$1/build/install")"
    }
    each kotlin "" ;;
python)
    python3 --version
    build() { python3 -m py_compile "$1/message.py" "$1/harness.py" || return 1; RUN="python3 harness.py"; cwd="--cwd $1"; }
    export PYTHONPATH="$CORELIB/src"
    each python "" ;;
rust)
    rustc --version
    build() {
        sed -i "s#\${SOFAB_RS_CORELIB}#$dep#" "$1/Cargo.toml"
        if [ -n "$MIN" ]; then
            # The JSON harness needs serde, whose newest releases ask for a newer
            # compiler; let a current cargo pick the versions this one can build.
            grep -q '^rust-version' "$1/Cargo.toml" || sed -i "s/^edition = .*/&\nrust-version = \"$(rustc --version | cut -d' ' -f2)\"/" "$1/Cargo.toml"
            ( cd "$1" && CARGO_RESOLVER_INCOMPATIBLE_RUST_VERSIONS=fallback cargo +stable generate-lockfile && sed -i 's/^version = 4$/version = 3/' Cargo.lock ) || return 1
        fi
        ( cd "$1" && cargo build ) || return 1
        [ -z "${lib_only:-}" ] || ( cd "$1" && cargo build --lib --no-default-features ) || return 1
        RUN="cargo run -q --"; cwd="--cwd $1"
    }
    if [ -z "$MIN" ] || [ "$MIN" = heapless08 ]; then
        dep=$CORELIB; each rust-rs "corelib: rs"
        each rust-rs-static08 "corelib: rs, allow_dynamic: false, heapless: \"0.8\""
        dep=$CORELIB_C; lib_only=1; each rust-no-std08 "corelib: rs-no-std, heapless: \"0.8\""; lib_only=
    fi
    if [ "$MIN" != heapless08 ]; then
        dep=$CORELIB; each rust-rs-static "corelib: rs, allow_dynamic: false"
        dep=$CORELIB_C; lib_only=1; MAIN=$CORELIB_C; each rust-no-std "corelib: rs-no-std"
    fi ;;
typescript)
    node --version
    ( cd "$CORELIB" && { [ -f dist/index.js ] || { npm ci --silent && npm run build --silent; }; } ) >/dev/null
    build() {
        python3 - "$1/package.json" "$CORELIB" "$MIN" <<'PY'
import json, sys
path, corelib, minimum = sys.argv[1:]
data = json.load(open(path))
data["dependencies"]["@sofa-buffers/corelib"] = "file:" + corelib
if minimum:
    # The lowest published version each range allows.
    for name, spec in data["devDependencies"].items():
        major = spec.lstrip(">=").split(".")[0]
        data["devDependencies"][name] = {"typescript": "5.0.2"}.get(name, f"{major}.0.0")
json.dump(data, open(path, "w"))
PY
        # One install serves every project: package.json does not depend on the schema.
        if [ -n "${modules:-}" ]; then ln -s "$modules" "$1/node_modules"
        else ( cd "$1" && npm install --no-audit --no-fund --silent ) || return 1; modules="$1/node_modules"; fi
        ( cd "$1" && npx tsc --version && npx tsc --noEmit ) || return 1
        RUN="npx tsx harness.ts"; cwd="--cwd $1"; extra="--int64-json string"
    }
    each typescript "" ;;
zig)
    zig version
    build() {
        # Zig takes relative paths only.
        rel=$(python3 -c "import os,sys; print(os.path.relpath(*sys.argv[1:]))" "$CORELIB" "$1")
        sed -i "s#\${SOFAB_ZIG_CORELIB}#$rel#" "$1/build.zig.zon"
        ( cd "$1" && ZIG_GLOBAL_CACHE_DIR="$WORK/zig" zig build --release=fast ) || return 1
        RUN="$1/zig-out/bin/harness"
    }
    each zig "" ;;
*) echo "unknown language: $LANG_"; exit 2 ;;
esac
echo "PASS"
