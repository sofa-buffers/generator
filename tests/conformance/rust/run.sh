#!/usr/bin/env sh
# Reproducible Rust conformance harness: generate -> cargo build -> round-trip ->
# byte-exact shared-vector conformance, run against BOTH Rust corelibs:
#   - corelib-rs-no-std (default)      : #![no_std], heap-free, Cargo feature
#     flags to shrink the binary. The generated crate requests all five wire
#     features whatever the schema uses (a S7.3 skip needs every wire type), so
#     the corpus builds with the full set; a narrower set exists only in the
#     capability-guard rewrites of its Cargo.toml.
#   - corelib-rs       (corelib: rs)   : std, high-throughput, every wire type
#     always compiled in (no feature flags, no require! guard).
# Both expose the same sofab:: interface and identical wire output.
#
# Usage: tests/conformance/rust/run.sh [corelib-rs-no-std] [corelib-rs]
#   (or set $SOFAB_RS_CORELIB / $SOFAB_RS_STD_CORELIB)
# Requires: go, cargo, git, python3.
set -eu

# Corelib checkout + ref pinning (docs/CI.md).
. "$(dirname "$0")/../lib/corelib.sh"
. "$(dirname "$0")/../lib/maxsize_fill.sh"
. "$(dirname "$0")/../lib/max_message_size.sh"
. "$(dirname "$0")/../lib/stream_encode.sh"
# The header_limits / invalid_utf8 side tables (generator#651).
. "$(dirname "$0")/../lib/tables.sh"
# Every corpus + realworld message, round-tripped (generator#655).
. "$(dirname "$0")/../lib/corpus_roundtrip.sh"
# shellcheck source=../lib/assert_unbounded_rejected.sh
. "$(dirname "$0")/../lib/assert_unbounded_rejected.sh"
# Generated code against the canonical formatter (ARCHITECTURE §12).
. "$(dirname "$0")/../lib/check_format.sh"
# Every backend Go test, run against the corelib with no unexplained skip.
. "$(dirname "$0")/../lib/backend_tests.sh"

ROOT=$(cd "$(dirname "$0")/../../.." && pwd)

# one_shot_shim <corelib checkout> prints the `one_shot!(T, wire)` macro the
# drivers below decode a whole buffer with: corelib-rs's try_decode writes into a
# destination the caller owns (generator#755), corelib-rs-no-std's returns a new
# value, and a driver shared by both legs spells the call once.
one_shot_shim() {
    if [ "$1" = "$STD" ]; then
        cat "$ROOT/tests/conformance/rust/one_shot_std.rs"
    else
        cat "$ROOT/tests/conformance/rust/one_shot_nostd.rs"
    fi
}
NOSTD="${1:-${SOFAB_RS_CORELIB:-}}"
STD="${2:-${SOFAB_RS_STD_CORELIB:-}}"

# Every generation below is --format=off: the bytes a user receives from
# `sofabgen` by default are the emitters' own, and those are the bytes this
# suite builds, clippy-checks and round-trips. The FORMATTED tree is a separate
# artifact -- what the user gets when they ask for the convenience pass -- and
# gate 10 generates and checks it on its own
# (tests/conformance/lib/check_format.sh).
#
# rustfmt is a separate rustup component, so a box with cargo need not have it.
# Without it nothing is generated for gate 10 and the gate skips, loudly; this
# marker is also what lets the rustfmt-gated backend test skip with it.
RUSTFMT_ABSENT=""
formatter_present rust || RUSTFMT_ABSENT=rustfmt
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

# One shared build directory for every crate this run generates. Each crate is
# tiny; the cost is the dependency graph behind it (the corelib, serde,
# serde_json), and with a target/ per crate that graph is rebuilt once per
# project -- roughly a hundred times over a full run. Sharing it compiles the
# dependencies once (measured: five corpus crates, 48s separate vs 9s shared).
#
# Sharing is only safe because crate_bin_name below gives every crate a distinct
# binary name. Every generated Cargo.toml declares the SAME package name
# (sofabuffers-generated) and the same [[bin]] name (harness), and rlibs carry a
# metadata hash while the binary does not -- so a shared target/ collapses all of
# them onto one target/debug/harness and serves whichever was built last.
# Measured on the lim/nolim pair (max_dyn_array_count: 4 vs none, decoding a
# 5-element array): separate target dirs reject/accept correctly, one shared
# target dir rejects BOTH, and a shared target dir with distinct binary names is
# correct again. Never share the directory without the rename.
CARGO_TARGET_DIR="$WORK/target"
export CARGO_TARGET_DIR

# Warnings are errors for every crate this run builds (ARCHITECTURE §12, gate 9):
# a warning in generated code is a failed build in a user's `-D warnings` CI, so
# it fails here first. Set once and exported, so no cargo call below can build
# without it -- the generated crates, the hand-written drivers that include
# them, and the corelib path dependency they compile against. A driver that
# declares the generated module does so with `pub mod message;`: the module is
# the generated API, and a driver that exercises part of it must not turn the
# rest into dead code.
RUSTFLAGS="-D warnings"
export RUSTFLAGS

# crate_bin_name OUT-DIR -- give a generated crate an identity unique to its
# output directory, so a shared target/ cannot serve one crate's artifacts to
# another. BOTH names have to move: the binary, because target/debug/<name>
# carries no metadata hash, and the package, because the rlib's hash is derived
# from it -- with one package name for every crate, a crate that imports the
# library gets whichever one was compiled last (seen as "cannot find type Vecu"
# in the no-std legs, where conf-* linked ex-*'s library).
#
# Only the [package] and [[bin]] names are touched. The no_std legs emit a lib.rs
# whose harness says `use sofabuffers_generated::*`, and that keeps working
# untouched because their template already pins [lib] name explicitly -- the
# import name is independent of the package name it sits in.
crate_bin_name() {
    uniq=$(printf '%s' "${1#$WORK/}" | tr -c 'A-Za-z0-9' '_')
    sed -i "s/^name = \"sofabuffers-generated\"/name = \"sofabuffers-generated-$uniq\"/" "$1/Cargo.toml"
    sed -i "s/^name = \"harness\"/name = \"harness_$uniq\"/" "$1/Cargo.toml"
}

if [ -z "$NOSTD" ]; then
    clone_corelib corelib-rs-no-std "$WORK/nostd"
    NOSTD="$WORK/nostd"
fi
if [ -z "$STD" ]; then
    clone_corelib corelib-rs "$WORK/std"
    STD="$WORK/std"
fi
log_corelib corelib-rs-no-std "$NOSTD"
log_vectors corelib-rs-no-std "$NOSTD"
log_corelib corelib-rs "$STD"
log_vectors corelib-rs "$STD"

cat > "$WORK/conf.yaml" <<'YAML'
version: 1
messages:
  vecu: { payload: { a: { id: 0, type: u64 } } }
  veci: { payload: { a: { id: 0, type: i64 } } }
  vecf32: { payload: { a: { id: 0, type: fp32 } } }
  vecf64: { payload: { a: { id: 0, type: fp64 } } }
  vecs: { payload: { a: { id: 0, type: string, maxlen: 4096 } } }
  vecsa: { payload: { a: { id: 0, type: array, maxcount: 8, items: { type: string, maxlen: 16 } } } }
YAML
# The decode-side message (generator#444). Printed by the driver that asserts
# against it, so the ids it declares and the ids that driver expects to read
# back cannot drift apart.
python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" --emit-schema \
    >> "$WORK/conf.yaml"
# The encode-side messages (generator#650), derived from the vector file itself.
python3 "$ROOT/tests/conformance/lib/check_vectors_encode.py" --emit-schema \
    "$NOSTD/assets/test_vectors.json" >> "$WORK/conf.yaml"
# The NaN messages, printed by the driver that asserts against them.
python3 "$ROOT/tests/conformance/lib/check_nan.py" --emit-schema >> "$WORK/conf.yaml"

IN='{"someu8":200,"someu16":4242,"someu32":3000000,"someu64":18446744073709551614,"somei8":-42,"somei16":31000,"somei32":123456789,"somei64":-9223372036854775807,"somefp32":1.5,"somefp64":-2.5,"somebool":false,"somestring":"round trip","someblob":[1,2,3,4],"someenum":33,"somebitfield":1,"someuintarray":[9,8,7,6],"someintarray":[-1,-2,-3,-4,-5],"somefloatarray":[0.5,0.25,-0.75],"somestringarray":["a","bb","ccc"],"someblobarray":[[1],[2,3]],"somestruct":{"nestedint":12,"nestedstring":"deep","nestedstruct":{"deepint":99}},"someunion":{"option1":4242},"somestructwitharray":{"label":"lbl","values":[9,9,9,9]},"somestructarray":[{"x":1,"y":2},{"x":-3,"y":-4}],"somematrix":[[1,2,3,4],[5,6,7,8]],"someunionarray":[{"asint":7},{"asint":-8}],"someenumarray":[1,0,2,1],"someboolarray":[false,false,true],"somebitfieldarray":[1,2,3],"somemap":[{"key":"k","value":5}]}'

# run_variant LABEL CFGBODY CORELIB_PATH
#   CFGBODY - the targets.rust config block contents (e.g. "" or "corelib: rs").
#   A LABEL ending in -hl08 is the same leg with `heapless: "0.8"` (generator#727):
#   every per-profile decision below keys on $kind, the label without the suffix,
#   while $label keeps each leg's crates in directories of their own.
run_variant() {
    label=$1; cfgbody=$2; corelib=$3
    kind=${label%-hl08}
    printf 'generic: { emit: project }\ntargets: { rust: { %s } }\n' "$cfgbody" > "$WORK/cfg-$label.yaml"

    rust_build() {  # def-or-yaml out-dir
        ( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-$label.yaml" --lang rust --in "$1" --out "$2" )
        sed -i "s#\${SOFAB_RS_CORELIB}#$corelib#" "$2/Cargo.toml"
        crate_bin_name "$2"
        ( cd "$2" && cargo build -q )
    }
    rust_clippy() {  # crate-dir
        if ! ( cd "$1" && cargo clippy -q --all-targets -- -D warnings ) >"$1.clippy.log" 2>&1; then
            cat "$1.clippy.log"
            echo "FAIL: [$label] cargo clippy -- -D warnings reports a finding in $(basename "$1")"
            exit 1
        fi
    }

    # example.yaml leaves `somemap` deliberately count-less to show the dynamic
    # form. The no_std profile requires a bound in both storage modes, so this leg
    # gives it a capacity — the same thing tests/conformance/{c,cpp}/run.sh do.
    # `maxcount` never reaches the wire, so the round-trip and the shared vectors are
    # unchanged.
    EXAMPLE="$ROOT/examples/messages/example.yaml"
    case "$kind" in no-std-*)
        EXAMPLE="$WORK/example-$label.yaml"
        awk '
          /^      somemap:/ { print; print "        maxcount: 8"; next }
          { print }
        ' "$ROOT/examples/messages/example.yaml" > "$EXAMPLE" ;;
    esac

    echo "==> [$label] generating + building example + conformance crates"
    rust_build "$EXAMPLE" "$WORK/ex-$label"
    rust_build "$WORK/conf.yaml" "$WORK/conf-$label"

    # A -hl08 leg has to have built against heapless 0.8, or it proved nothing the
    # default leg did not: the crate's own dependency and, where the profile holds
    # heapless wrapper arrays, the corelib feature with the 0.8 SeqVec impl.
    case "$label" in *-hl08)
        grep -q '^heapless = { version = "0.8"' "$WORK/ex-$label/Cargo.toml" || {
            echo "FAIL: [$label] the generated crate does not depend on heapless 0.8"; exit 1; }
        if grep '^sofab = ' "$WORK/ex-$label/Cargo.toml" | grep -q '"heapless09"'; then
            echo "FAIL: [$label] the generated crate enables the corelib's heapless 0.9 impl"; exit 1
        fi
        case "$kind" in no-std-dynamic) ;; *)
            grep '^sofab = ' "$WORK/ex-$label/Cargo.toml" | grep -q '"heapless"' || {
                echo "FAIL: [$label] the generated crate does not enable the corelib's heapless feature"; exit 1; } ;;
        esac
        ( cd "$WORK/ex-$label" && cargo tree -q -i heapless@0.8 >/dev/null ) || {
            echo "FAIL: [$label] heapless 0.8 is not in the built dependency graph"; exit 1; }
        if ( cd "$WORK/ex-$label" && cargo tree -q -i heapless@0.9 >/dev/null 2>&1 ); then
            echo "FAIL: [$label] heapless 0.9 is still in the dependency graph"; exit 1
        fi
        echo "==> [$label] built against heapless 0.8 only" ;;
    esac

    # clippy with every lint it warns on denied, on the example and conformance
    # crates here and on every corpus/realworld crate below: a user's
    # `cargo clippy -- -D warnings` must pass on generated code. The few style
    # lints a stamped arm or a spelled-out Default trips are allowed at their
    # emitting site (generators/rust), never here. --all-targets takes the
    # harness bin along with the lib; a missing clippy component fails here, it
    # is not skipped.
    rust_clippy "$WORK/ex-$label"
    rust_clippy "$WORK/conf-$label"

    # MAX_SIZE fill check (ARCHITECTURE §9.6): MAX_SIZE sizes the encode buffer
    # (a heapless::Vec in the no_std profile), so a fully filled message must fit
    # it AND reach it exactly.
    echo "==> [$label] MAX_SIZE fill check"
    rust_build "$ROOT/tests/conformance/lib/maxsize_fill.yaml" "$WORK/fill-$label"
    check_maxsize_constant "$label" "$WORK/fill-$label/src/message.rs" \
        "pub const MAX_SIZE: usize = $SOFAB_MAXSIZE_FILL_BYTES;\$"
    ( cd "$WORK/fill-$label" && check_maxsize_fill "$label" cargo run -q -- encode fill )
    # A value filled past its own bound must be refused, not truncated. Only a
    # dynamic container can hold one; a heapless container refuses it at insert,
    # before any encode runs, so there the leg cannot be built and the thing to
    # assert is that the generated serialize propagates every write status.
    case "$kind" in
        rs|no-std-dynamic)
            ( cd "$WORK/fill-$label" && check_maxsize_overfill "$label" cargo run -q -- encode fill ) ;;
        *)
            if grep -n 'let _ = os\.write' "$WORK/fill-$label/src/message.rs" > /dev/null; then
                echo "FAIL: [$label] generated serialize discards a write status (let _ = os.write*)"
                exit 1
            fi
            echo "   [$label] serialize propagates every write status (no let _ = os.write*)" ;;
    esac
    ( cd "$WORK/fill-$label" && check_maxsize_fill_decode "$label" cargo run -q -- decode fill )
    ( cd "$WORK/fill-$label" && check_maxsize_fill_decode "$label/stream" cargo run -q -- streamdecode fill )

    # Multi-drain encode (generator#653, ARCHITECTURE §9.2/§9.6): a message of tens
    # of KB through the one-shot encode and through the harness `streamencode` verb
    # at several window sizes. Every field of this profile is bounded (or sits behind
    # a heapless capacity), so the schema is the bounded variant with large bounds:
    # the drain path is what is under test, not the allocator. The unbounded
    # one-shot encode of the std profile is checked with the max_message_size legs.
    echo "==> [$label] stream encode: a multi-KB message through the drain path (generator#653)"
    stream_encode_schema "$WORK/stream-$label.yaml" bounded
    rust_build "$WORK/stream-$label.yaml" "$WORK/streamenc-$label"
    check_stream_encode "$label" --base64-bytes --cwd "$WORK/streamenc-$label" -- cargo run -q --

    # Streaming behaviour (PR #242): the generator tests only assert that the
    # streaming API appears in the output. This runs it, and pins the property
    # that matters -- streaming must be indistinguishable from the one-shot path.
    #
    # TWO INDEPENDENT AXES, and conflating them is what left a hole (generator#306):
    #
    #   which CHECK  follows the field STORAGE. streaming_check.rs assigns
    #                String/Vec directly, which heapless cannot take, so
    #                fixed-capacity storage runs streaming_check_nostd.rs instead.
    #   which SHAPE  follows the CORELIB. A no_std project is a lib crate
    #                (`use sofabuffers_generated::*`), a std one is a bin crate
    #                that includes message.rs as a module.
    #
    # `allow_dynamic: false` sets the first and says nothing about the second, so
    # `rs-static` -- std corelib, heapless fields -- is a real fourth combination.
    # It used to fall into a blanket `*-static` skip whose stated reason was that
    # streaming is "orthogonal to which container a field lives in". Probably true,
    # but that is the same reasoning that hid corelib-ts#91, where a representation
    # switch routed encode through a different corelib method whose fixed-buffer
    # path was missing. Cheap to just run it.
    #
    # no-std-static is the one label still skipped here: it has a dedicated leg
    # further down, against the crate built for the no_std lib checks.
    # Each check file is written against ONE definition -- streaming_check.rs
    # against the example (Myfirstmessage), streaming_check_nostd.rs against
    # conf.yaml (Vecs/Vecsa, whose maxlen/maxcount give the heapless types their
    # capacities). So the schema travels with the check, not with the leg.
    case "$kind" in
        no-std-static) STREAM_CHECK="" ;;
        # An std crate over the no-std corelib still holds heapless fields
        # (allow_dynamic defaults off there), so it takes the heapless check.
        no-std-std)    STREAM_CHECK=streaming_check_nostd.rs; STREAM_DEF="$WORK/conf.yaml" ;;
        *-static)      STREAM_CHECK=streaming_check_nostd.rs; STREAM_DEF="$WORK/conf.yaml" ;;
        *)             STREAM_CHECK=streaming_check.rs;       STREAM_DEF="$EXAMPLE" ;;
    esac
    if [ -n "$STREAM_CHECK" ]; then
    echo "==> [$label] streaming: serialize through a sink, feed the decoder in chunks ($STREAM_CHECK)"
    rm -rf "$WORK/stream-$label"
    rust_build "$STREAM_DEF" "$WORK/stream-$label"
    case "$kind" in
        no-std-dynamic|no-std-static) printf 'use sofabuffers_generated::*;\n' > "$WORK/stream-$label/src/main.rs" ;;
        *)        printf 'pub mod message;\nuse message::*;\n' > "$WORK/stream-$label/src/main.rs" ;;
    esac
    one_shot_shim "$corelib" >> "$WORK/stream-$label/src/main.rs"
    sed '/^\/\/SOFAB_IMPORT$/d' "$ROOT/tests/conformance/rust/$STREAM_CHECK" \
        >> "$WORK/stream-$label/src/main.rs"
    case "$kind" in
        # The lib is #![no_std] without this; the binary above needs it linked
        # for println!/Vec in the check itself.
        no-std-dynamic|no-std-static) ( cd "$WORK/stream-$label" && cargo run -q --features std ) ;;
        *)        ( cd "$WORK/stream-$label" && cargo run -q ) ;;
    esac
    fi

    echo "==> [$label] JSON encode -> decode round-trip"
    OUT=$(cd "$WORK/ex-$label" && printf '%s' "$IN" | cargo run -q -- encode myfirstmessage | cargo run -q -- decode myfirstmessage)
    echo "$OUT" | grep -q '"someu64":18446744073709551614' || { echo "FAIL: [$label] u64 round-trip"; exit 1; }
    echo "$OUT" | grep -q '"deepint":99' || { echo "FAIL: [$label] nested struct round-trip"; exit 1; }
    echo "$OUT" | grep -q '"someblob":\[1,2,3,4\]' || { echo "FAIL: [$label] blob round-trip"; exit 1; }
    echo "==> [$label] round-trip OK"

    # The whole message must round-trip to ITSELF, compared as DATA rather than as
    # text (tests/conformance/lib/json_equal.py). The greps above pin a handful of
    # fields; this covers every one the message has, and it needs no fixture to
    # maintain -- OUT already carries the defaults the input left out, so feeding it
    # back is a full-coverage pass that grows with the schema by itself.
    #
    # A string comparison cannot do this job: member order is the backend's choice
    # (cpp orders by schema id, go alphabetically), and a blob is base64 here and a
    # byte array there -- all rendering, no wire fact.
    FULL="$OUT"
    OUT2=$(cd "$WORK/ex-$label" && printf '%s' "$FULL" | cargo run -q -- encode myfirstmessage | cargo run -q -- decode myfirstmessage)
    python3 "$ROOT/tests/conformance/lib/json_equal.py" "$FULL" "$OUT2" \
        --label "Rust [$label]: the whole message round-trips to itself" || exit 1
    echo "==> full-message round-trip OK ($(python3 -c "import json,sys;print(len(json.loads(sys.argv[1])))" "$FULL") fields compared as data)"
    # Every field must sit OFF its schema default, or the round trip above compares
    # a default with itself and cannot tell a working decode from a broken one.
    BASE=$(cd "$WORK/ex-$label" && printf '%s' '{}' | cargo run -q -- encode myfirstmessage | cargo run -q -- decode myfirstmessage)
    python3 "$ROOT/tests/conformance/lib/check_nondefault.py" "$BASE" "$FULL" \
        --label "rust: round-trip fixture" || exit 1
    echo "==> round-trip fixture OK (no field sits on its schema default)"

    # Decode into a REUSED destination (try_decode(data, &mut out), generator#755),
    # corelib-rs only: corelib-rs-no-std keeps try_decode(data) -> Result<Self, _>
    # (footprint, corelib-rs-no-std#133). The destination keeps its storage --
    # strings, blobs, arrays, and through sofab::seq::reuse_* the elements of the
    # wrapper arrays -- so it must still read exactly as a fresh decode: every
    # input decoded into a destination already holding every other one, and once
    # more with each malformed tail, where it holds the fields decoded before the
    # error and none of the older message's. Compared as data and as re-encoded
    # bytes. Both storages: rs-static holds heapless containers, whose reset and
    # truncate are the corelib's other SeqVec impl.
    case "$kind" in rs|rs-static)
        echo "==> [$label] a reused destination reads as a fresh decode (generator#755)"
        python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" --self-test || exit 1
        python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" "Rust [$label]: example.yaml" \
            --msg myfirstmessage \
            --fixture "full=$FULL" \
            --fixture 'short={"someu8":9,"someuintarray":[5],"somestringarray":["z"],"somestructarray":[{"x":0,"y":0},{"x":5,"y":0}],"somematrix":[[],[3]],"someunion":{"option3":{"unionstructint":4,"unionstructbool":true}},"someboolarray":[true],"somestruct":{"nestedint":1}}' \
            --fixture 'other={"somestring":"s","someblob":[],"someintarray":[],"someunion":{"option2":"two"},"someunionarray":[{"asstring":"q"}],"somemap":[{"key":"k","value":0}],"somestructwitharray":{"values":[]}}' \
            -- "$CARGO_TARGET_DIR/debug/harness_ex_$(printf '%s' "$label" | tr -c 'A-Za-z0-9' '_')" || exit 1
        # The driver's own schema, every image forged from the wire format: a
        # field of each shape a reset has to put back -- a union whose default
        # option is a struct, struct and union arrays, a matrix, a string array.
        printf 'version: 1\nmessages:\n' > "$WORK/reuse-$label.yaml"
        python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" --emit-schema >> "$WORK/reuse-$label.yaml"
        rust_build "$WORK/reuse-$label.yaml" "$WORK/reuse-$label"
        rust_clippy "$WORK/reuse-$label"
        python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" "Rust [$label]: own schema" \
            -- "$CARGO_TARGET_DIR/debug/harness_reuse_$(printf '%s' "$label" | tr -c 'A-Za-z0-9' '_')" || exit 1
        ;;
    esac

    # Over-count scalar array (generator#100): someuintarray declares maxcount: 4
    # (id 15 -> header 0x7b = 15<<3 | unsigned-array). 5 wire elements MUST be
    # INVALID per MESSAGE_SPEC 3+7 (try_decode rejects, harness exits non-zero);
    # exactly 4 still decode.
    echo "==> [$label] over-count scalar array must reject (generator#100)"
    printf '\173\005\001\002\003\004\005' > "$WORK/overcount.bin"
    printf '\173\004\001\002\003\004' > "$WORK/control.bin"
    if (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/overcount.bin" >/dev/null 2>&1); then
        echo "FAIL: [$label] over-count scalar array (5 > count 4) must be INVALID"; exit 1
    fi
    (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/control.bin" >/dev/null) || { echo "FAIL: [$label] control (count == 4) must decode"; exit 1; }
    echo "==> [$label] over-count reject OK"

    # Deep unknown nesting must not displace the live scope (generator#283 /
    # Crucible F-0055). The visitor tracks the current scope on a stack whose
    # no_std capacity is sized from the SCHEMA (one entry per reachable frame),
    # while nesting depth is a property of the WIRE: MAX_DEPTH is 255 (§4.9/§6.2),
    # and an unknown sequence -- which a decoder must accept and skip -- may nest
    # arbitrarily inside it. Stacking those skipped levels overran the capacity,
    # the surplus pushes were dropped, and the matching pops then restored the
    # WRONG scope: a field written after the unwind bound nowhere and the message
    # decoded fine, minus that field.
    #
    # Wire: open somestruct (id 20 -> a6 01), open 40 unknown sequences (id 60 ->
    # e6 03) and close them all (07), then -- back at somestruct scope -- a nested
    # struct (id 2 -> 16) carrying deepint = -7 (id 0 signed -> 01, zigzag 0d) and
    # nestedint = 42 (id 0 unsigned -> 00 2a), then close. Both fields must arrive:
    # what the skipped subtree did to the stack has to leave no trace.
    echo "==> [$label] deep unknown nesting must not lose the field after it (generator#283)"
    { printf '\246\001'
      i=0; while [ $i -lt 40 ]; do printf '\346\003'; i=$((i+1)); done
      i=0; while [ $i -lt 40 ]; do printf '\007'; i=$((i+1)); done
      printf '\026\001\015\007\000\052\007'
    } > "$WORK/deepnest.bin"
    OUT=$(cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/deepnest.bin") \
        || { echo "FAIL: [$label] 40 nested unknown sequences are legal (< MAX_DEPTH) and must decode"; exit 1; }
    echo "$OUT" | grep -q '"nestedint":42' || { echo "FAIL: [$label] field after a deep unknown-sequence unwind was lost (#283); got: $OUT"; exit 1; }
    echo "$OUT" | grep -q '"deepint":-7' || { echo "FAIL: [$label] nested struct after a deep unknown-sequence unwind was lost (#283); got: $OUT"; exit 1; }
    echo "==> [$label] deep unknown nesting OK"

    # Fixlen-array element subtype decides BEFORE the schema count bound
    # (CORELIB_PLAN S4.8, generator#259 / Crucible F-0042). somefloatarray declares
    # fp32 with maxcount: 3 at id 17 -> array-fixlen header 8d 01 (17<<3 | 5). A fixlen
    # array carries a fixlen_word after its maxcount: 20 = 4-byte elements (fp32),
    # 41 = 8-byte elements (fp64).
    #
    #   fp64 header, count 5 at the fp32-declared id: the subtype contradicts the
    #   declared element type, so the field is SKIPPED (MESSAGE_SPEC S7.3) and its
    #   count is not this field's count -- it must NOT be measured against 3. The
    #   payload is 5 x 8 zero bytes, so the message is complete and must DECODE.
    #
    #   fp32 header, count 5 at the same id: the subtype matches, so this really is
    #   the field's count and the schema bound applies -- still INVALID (S3+S7).
    #
    # Before the subtype reached the array header hook the two were indistinguishable
    # and both rejected, which is the defect this pins.
    echo "==> [$label] fixlen-array subtype decides before the count bound (generator#259)"
    printf '\215\001\005\101\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000' > "$WORK/fp64_at_fp32.bin"
    printf '\215\001\005\040\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000' > "$WORK/fp32_overcount.bin"
    (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/fp64_at_fp32.bin" >/dev/null) || { echo "FAIL: [$label] fp64 array at an fp32-declared id must be skipped, not bounded"; exit 1; }
    if (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/fp32_overcount.bin" >/dev/null 2>&1); then
        echo "FAIL: [$label] fp32 array with count 5 > 3 at its own id must stay INVALID"; exit 1
    fi
    echo "==> [$label] fixlen-array subtype ordering OK"

    # ...and step 3 of that same order (CORELIB_PLAN S4.8.1, generator#411): a
    # fixlen array whose subtype is neither fp32 nor fp64 -- a string, a blob, or
    # a reserved 0x4-0x7 -- is INVALID, not a skip. The block above pins steps 4
    # and 5; step 3 sits before both, and before the schema: S4.8 admits no
    # fixlen array of string or blob, so no schema could have declared one and
    # the bytes are malformed whatever follows. Routing that into the S7.3 skip
    # would accept a construct the format does not have -- and generated code
    # could not notice, since its array arm only asks whether the announced kind
    # is the one it declared and returns quietly when it is not.
    #
    # One shared driver for all eleven suites (ARCHITECTURE S12). It derives
    # every fixture from the schema's own somefloatarray declaration, so the ids
    # it writes and the values it asserts cannot drift from what this leg was
    # built with -- which is why the no_std legs hand it their own $EXAMPLE.
    #
    # Run on BOTH decode surfaces: the verdict is the corelib's, taken at the
    # fixlen_word, and a corelib that reaches that word from two arms -- one for
    # a whole-buffer decode, one for the chunked path -- is pinned by neither if
    # only the one-shot verb runs.
    echo "==> [$label] a string/blob/reserved fixlen-array subtype is INVALID (generator#411)"
    for surface in decode streamdecode; do
        python3 "$ROOT/tests/conformance/lib/check_fixlen_array_subtype.py" "$label" \
            --schema "$EXAMPLE" --cwd "$WORK/ex-$label" --verb "$surface" \
            --invalid-pattern 'InvalidMsg' \
            -- cargo run -q --
    done

    # Over-count AND truncated: INVALID dominates INCOMPLETE (generator#216 / F-0032,
    # MESSAGE_SPEC S5.2). someuintarray declares count 4; a header announcing 6
    # elements (> 4) followed by only 2 elements then EOF is BOTH schema-invalid and
    # truncated. The over-count is decided at the count header (before the cut-off
    # elements), so the message MUST report INVALID (InvalidMsg), not INCOMPLETE.
    # Wire: 7b (id 15 unsigned-array) 06 (count 6) 01 02 (2 of 6 elements) <EOF>.
    printf '\173\006\001\002' > "$WORK/overcount_trunc.bin"
    echo "==> [$label] over-count + truncation must be INVALID, not INCOMPLETE (generator#216)"
    ERR=$( (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/overcount_trunc.bin" 2>&1 >/dev/null) || true )
    echo "$ERR" | grep -q 'InvalidMsg' || { echo "FAIL: [$label] over-count(6>4)+truncated must be INVALID (InvalidMsg); got: $ERR"; exit 1; }
    # Precision control: an IN-BOUND count (4 == bound) that is genuinely truncated
    # (2 of 4 elements then EOF) is a clean truncation and MUST stay INCOMPLETE — the
    # over-count guard must not turn every short array into INVALID.
    printf '\173\004\001\002' > "$WORK/incount_trunc.bin"
    ERR=$( (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/incount_trunc.bin" 2>&1 >/dev/null) || true )
    echo "$ERR" | grep -q 'Incomplete' || { echo "FAIL: [$label] in-bound(4==4)+truncated must be INCOMPLETE; got: $ERR"; exit 1; }
    echo "==> [$label] over-count/truncation ordering OK"

    # Over-index wrapper array (generator#142, #149): the sequence-form analogue of
    # the over-count scalar reject above. somestringarray (id 18) declares maxcount: 5;
    # a well-formed string element at wire index 5 (>= N) is INVALID per MESSAGE_SPEC
    # S5.1/S7 -- the generated visitor sets self.inv (surfaced as Error::InvalidMsg)
    # before the Vec grows (which also bounds an over-index amplification DoS). Both
    # profiles reject: on no_std the over-index guard fires ahead of the heapless
    # capacity drop (issue #126), so the outcome is INVALID, not a silent drop --
    # the fixed-capacity convergence MESSAGE_SPEC S7.1 requires (issue #149 /
    # F-0013). Wire: 96 01 (sequence_begin id 18) 2a (string id 5) 0a 78 (fixlen
    # "x") 07 (sequence_end).
    printf '\226\001\052\012\170\007' > "$WORK/overindex.bin"
    printf '\226\001\042\012\170\007' > "$WORK/overindex_control.bin"
    echo "==> [$label] over-index wrapper array must reject (generator#142, #149)"
    if (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/overindex.bin" >/dev/null 2>&1); then
        echo "FAIL: [$label] over-index wrapper element (id 5 >= count 5) must be INVALID"; exit 1
    fi
    (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/overindex_control.bin" >/dev/null) || { echo "FAIL: [$label] control (index 4 < 5) must decode"; exit 1; }
    echo "==> [$label] over-index reject OK"

    # A NESTED ROW carries BOTH bounds, and array_begin decides both.
    # somematrix (id 24) is `array of array of u32` with an OUTER count of 2 and an
    # INNER count of 4. The row id is bounded by the outer count (the wrapper case
    # above, one level down); the row's own ELEMENT COUNT is bounded by the inner
    # count, exactly like the top-level over-count reject at the start of this
    # function. Checking only the id left the inner `maxcount: 4` as no decode bound at
    # all: corelib-rs filled the row to whatever count the wire announced, and the
    # no_std profile silently dropped the elements past its heapless capacity and
    # accepted the message anyway -- the cross-profile divergence S7.1 forbids.
    # Wire: c6 01 (sequence_begin id 24) 03 (row id 0, unsigned-array) <count>
    # <elements> 07 (sequence_end).
    echo "==> [$label] over-count nested row must reject (MESSAGE_SPEC S3+S7)"
    printf '\306\001\003\005\001\002\003\004\005\007' > "$WORK/rowovercount.bin"
    printf '\306\001\003\004\001\002\003\004\007' > "$WORK/rowovercount_control.bin"
    if (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/rowovercount.bin" >/dev/null 2>&1); then
        echo "FAIL: [$label] over-count matrix row (5 > inner count 4) must be INVALID"; exit 1
    fi
    (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/rowovercount_control.bin" >/dev/null) || { echo "FAIL: [$label] control (row of 4 == inner count) must decode"; exit 1; }
    # Row id >= the OUTER count is the other half of the same arm.
    printf '\306\001\023\001\001\007' > "$WORK/rowoverindex.bin"
    printf '\306\001\013\001\001\007' > "$WORK/rowoverindex_control.bin"
    if (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/rowoverindex.bin" >/dev/null 2>&1); then
        echo "FAIL: [$label] over-index matrix row (id 2 >= outer count 2) must be INVALID"; exit 1
    fi
    (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/rowoverindex_control.bin" >/dev/null) || { echo "FAIL: [$label] control (row id 1 < 2) must decode"; exit 1; }
    # Decided at the COUNT HEADER, so INVALID dominates a truncated tail (S5.2):
    # a row announcing 6 elements (> 4) with only 2 present then EOF is INVALID.
    printf '\306\001\003\006\001\002' > "$WORK/rowovercount_trunc.bin"
    ERR=$( (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/rowovercount_trunc.bin" 2>&1 >/dev/null) || true )
    echo "$ERR" | grep -q 'InvalidMsg' || { echo "FAIL: [$label] over-count(6>4)+truncated row must be INVALID (InvalidMsg); got: $ERR"; exit 1; }
    echo "==> [$label] nested-row bounds OK"

    # A repeated field id (MESSAGE_SPEC S7.4), at every array position example.yaml
    # offers. No shared vector reaches this and none can -- S7.4 opens by saying a
    # repeated id is not well formed and producers MUST NOT emit it, so the case
    # exists only for a DECODER and the message has to be built here. That is why
    # eleven green suites never saw generator#509, where a repeated nested-NATIVE-ROW
    # id merged into the previous occurrence instead of replacing it (measured
    # pre-fix: somematrix = [[1, 2, 3, 4, 5]] for two occurrences of row 0, against
    # [[4, 5]] from go, csharp, java and zig).
    #
    # It gets its own crate rather than riding $WORK/ex-$label, for the reason the
    # streaming check does: main.rs is the check, and ex-$label's main.rs is the
    # JSON harness the encode/decode steps above need.
    echo "==> [$label] repeated id: wrappers replace, scopes merge (MESSAGE_SPEC S7.4)"
    rm -rf "$WORK/rep-$label"
    rust_build "$EXAMPLE" "$WORK/rep-$label"
    case "$kind" in
        no-std-dynamic|no-std-static) printf 'use sofabuffers_generated::*;\n' > "$WORK/rep-$label/src/main.rs" ;;
        *)        printf 'pub mod message;\nuse message::*;\n' > "$WORK/rep-$label/src/main.rs" ;;
    esac
    one_shot_shim "$corelib" >> "$WORK/rep-$label/src/main.rs"
    sed '/^\/\/SOFAB_IMPORT$/d' "$ROOT/tests/conformance/rust/repeated_id.rs" \
        >> "$WORK/rep-$label/src/main.rs"
    case "$kind" in
        # The lib is #![no_std] without this; the check itself uses Vec/format!.
        no-std-dynamic|no-std-static) ( cd "$WORK/rep-$label" && cargo run -q --features std ) ;;
        *)        ( cd "$WORK/rep-$label" && cargo run -q ) ;;
    esac

    # ...and the FAMILY-WIDE half of the same rule, through the shared driver
    # (generator#523). The two are not redundant, and the split is deliberate:
    # the check above asserts rust's TYPED api against example.yaml's own field
    # shapes, which is where sofab::OStream and the chunked feed/finish pair are
    # reachable; this one asserts the JSON-visible decoded VALUE on a message
    # every backend builds, which is what makes a rust answer comparable to the
    # other ten. example.yaml carries no array<array<string>> at all, so the
    # WRAPPER ROW -- the half generator#523 fixed here -- is only reachable
    # through the driver's own schema.
    #
    # On every profile, because the fix is a clear() on the row and a
    # fixed-capacity heapless::Vec must clear exactly as a Vec does: a
    # profile-dependent §7.4 answer is the cross-profile divergence §7.1 forbids.
    echo "==> [$label] §7.4 repeated id, shared driver (generator#523)"
    printf 'version: 1\nmessages:\n' > "$WORK/repeated.yaml"
    python3 "$ROOT/tests/conformance/lib/check_repeated_id.py" --emit-schema >> "$WORK/repeated.yaml"
    rust_build "$WORK/repeated.yaml" "$WORK/repeated-$label"
    python3 "$ROOT/tests/conformance/lib/check_repeated_id.py" "Rust [$label]" \
        --cwd "$WORK/repeated-$label" -- cargo run -q --

    # MESSAGE_SPEC §4.2 / §7.4.1 (generator#608): a union holds exactly ONE option.
    # A fresh one holds default_id at that option's default; a held option other
    # than default_id is written even at its own default (a struct/union/wrapper
    # option as a present frame); on decode the last correctly-typed option wins,
    # a §7.3-skipped or unknown id never switches, and several children or
    # re-opened frames are legal. The driver forges the frames no encoder emits and
    # prints its own schema. On every profile: the union is one enum everywhere,
    # but its options live in String/Vec on one and heapless storage on the other,
    # and a string option is selected only at the completion store, which the
    # streamed run reaches one chunk at a time. `--sizes 1`: this harness's
    # streamdecode takes a chunk size, but one split is enough for this table.
    echo "==> [$label] §4.2/§7.4.1 tagged unions: one option held, last option wins (generator#608)"
    python3 "$ROOT/tests/conformance/lib/check_union.py" --emit-schema > "$WORK/union.yaml"
    rust_build "$WORK/union.yaml" "$WORK/union-$label"
    rust_clippy "$WORK/union-$label"
    python3 "$ROOT/tests/conformance/lib/check_union.py" "Rust [$label]" --sizes 1 \
        --cwd "$WORK/union-$label" -- cargo run -q --

    # MESSAGE_SPEC §7.3 before §7.1 (generator#627): a mistyped array element past
    # the schema `maxcount` is SKIPPED and a correctly typed one is INVALID, at a
    # one-level array and at a row of an array of arrays (wrapper, enum, boolean,
    # depth 3). The corelib collectors order the two tests themselves; the driver
    # keeps every backend's row path to the same order. It prints its own schema.
    # On every profile: the rows live in Vec on one and heapless storage on the
    # other. `--sizes 1`: this harness's streamdecode feeds ONE byte per call.
    echo "==> [$label] §7.3 before §7.1: a mistyped element past the bound is skipped (generator#627)"
    python3 "$ROOT/tests/conformance/lib/check_skip_before_bound.py" --emit-schema > "$WORK/sbb.yaml"
    rust_build "$WORK/sbb.yaml" "$WORK/sbb-$label"
    python3 "$ROOT/tests/conformance/lib/check_skip_before_bound.py" "Rust [$label]" --sizes 1 \
        --cwd "$WORK/sbb-$label" -- cargo run -q --

    # CORELIB_PLAN §4.9/§6.2 (generator#646): MAX_DEPTH is 255. The generated visitor
    # tracks the decode scope on a schema-sized stack beside the corelib's depth
    # counter, on every profile, so the two have to agree on the boundary. Bound and
    # skipped levels together reach 255 and decode with every field after the unwind
    # intact; 256 is INVALID, closed or not; 300 shallow unwinds do not accumulate
    # depth. The driver builds its own bytes and prints its own schema. The 40-level
    # leg above stays: it runs through the same visitor with a larger schema.
    echo "==> [$label] MAX_DEPTH 255: bound + skipped levels decode, 256 is INVALID (generator#646)"
    python3 "$ROOT/tests/conformance/lib/check_max_depth.py" --emit-schema > "$WORK/deep.yaml"
    rust_build "$WORK/deep.yaml" "$WORK/deep-$label"
    python3 "$ROOT/tests/conformance/lib/check_max_depth.py" "Rust [$label]" --sizes 1 \
        --invalid-pattern 'InvalidMsg' \
        --cwd "$WORK/deep-$label" -- cargo run -q --

    # CORELIB_PLAN §4.4 (generator#644): every non-zero boolean reads as true and
    # re-encodes as 1, with no width bound -- 2, 256 and 2^64-1 included. The driver
    # re-tags the corelib's shared `boolean_tolerant` vectors onto every boolean
    # position of its own schema (scalar, array, struct, row, depth-3 row, union arm),
    # checks the decode and the re-encode, and prints that schema. Both decode
    # surfaces; no vector is skipped.
    # Every profile.
    echo "==> [$label] booleans §4.4: non-zero is true, re-encoded as 1 (generator#644)"
    python3 "$ROOT/tests/conformance/lib/check_boolean_tolerant.py" --emit-schema > "$WORK/booltol.yaml"
    rust_build "$WORK/booltol.yaml" "$WORK/booltol-$label"
    for surface in decode streamdecode; do
        python3 "$ROOT/tests/conformance/lib/check_boolean_tolerant.py" "Rust [$label]" \
            "$corelib/assets/test_vectors.json" --verb "$surface" \
            --cwd "$WORK/booltol-$label" -- cargo run -q --
    done

    # Nested defaults (generator#609): absence reads as the schema's defaults at
    # every depth and inside a struct array's element, on every profile --
    # asserted against the driver's own schema, never this harness's baseline.
    echo "==> [$label] nested defaults: absence reads as the schema's defaults (generator#609)"
    printf 'version: 1\nmessages:\n' > "$WORK/defaults.yaml"
    python3 "$ROOT/tests/conformance/lib/check_defaults.py" --emit-schema >> "$WORK/defaults.yaml"
    rust_build "$WORK/defaults.yaml" "$WORK/defaults-$label"
    python3 "$ROOT/tests/conformance/lib/check_defaults.py" "Rust [$label]" \
        --cwd "$WORK/defaults-$label" -- cargo run -q --

    # A message with NO fields round-trips (generator#738): MESSAGE_SPEC §2 makes the
    # all-default message the empty byte string, so `payload: {}` is a legal schema --
    # the ping, the keep-alive -- and nothing in tests/ or examples/ had one, which is
    # why eleven backends had eleven answers to it: an abort, a throw, a generator
    # panic, a harness that would not compile. The shared driver prints its own schema.
    echo "==> [$label] empty payload: the ping encodes to nothing and decodes from nothing (generator#738)"
    printf 'version: 1\nmessages:\n' > "$WORK/emptypl.yaml"
    python3 "$ROOT/tests/conformance/lib/check_empty_payload.py" --emit-schema >> "$WORK/emptypl.yaml"
    rust_build "$WORK/emptypl.yaml" "$WORK/emptypl-$label"
    python3 "$ROOT/tests/conformance/lib/check_empty_payload.py" "Rust [$label]" \
        --cwd "$WORK/emptypl-$label" -- cargo run -q --

    # Float defaults (generator#636): a float is compared with its default by bit
    # pattern, so -0.0 is written next to a default of 0. The expectations are wire
    # byte literals in the driver; its KNOWN_GAP lists what still fails.
    echo "==> [$label] float default compared by bit pattern (generator#636)"
    printf 'version: 1\nmessages:\n' > "$WORK/fdef.yaml"
    python3 "$ROOT/tests/conformance/lib/check_float_default.py" --emit-schema >> "$WORK/fdef.yaml"
    rust_build "$WORK/fdef.yaml" "$WORK/fdef-$label"
    python3 "$ROOT/tests/conformance/lib/check_float_default.py" "Rust [$label]" \
        --backend "$(case "$kind" in no-std-*) echo rs-no-std ;; *) echo rust ;; esac)" \
        --cwd "$WORK/fdef-$label" -- cargo run -q --

    # A native array round-trips at every length, for every element kind
    # (generator#550, #643): lengths either side of 16, empty, and 257 elements for
    # the unbounded field, all 14 kinds in one message per round. The shared driver
    # prints its own schema and runs on both decode surfaces; `streamdecode` drips
    # the message, so a long array crosses chunk boundaries.
    # Every rs-no-std profile (heapless, allow_dynamic, std crate) rejects an
    # unbounded array at generate time, so those labels run the bounded half only.
    ARRLEN_OPTS=""
    case "$kind" in no-std-*) ARRLEN_OPTS="--bounded-only" ;; esac
    echo "==> [$label] native arrays round-trip at every length, for every element kind (generator#643)"
    printf 'version: 1\nmessages:\n' > "$WORK/arrlen.yaml"
    python3 "$ROOT/tests/conformance/lib/check_array_lengths.py" --emit-schema $ARRLEN_OPTS >> "$WORK/arrlen.yaml"
    rust_build "$WORK/arrlen.yaml" "$WORK/arrlen-$label"
    for surface in decode streamdecode; do
        python3 "$ROOT/tests/conformance/lib/check_array_lengths.py" "Rust [$label]" $ARRLEN_OPTS --verb "$surface" \
            --cwd "$WORK/arrlen-$label" -- cargo run -q --
    done

    # A refusal is terminal (CORELIB_PLAN S5.2, generator#647): after INVALID the
    # decoder, asked for the message anyway, refuses again under the same category.
    # The rs-no-std labels take no receiver cap (every field is statically bounded),
    # so they run the driver's --bounded table; the std corelib labels run the full
    # one, over the capped project of the refusal leg below.
    case "$kind" in no-std-*)
        echo "==> [$label] a refusal is terminal: asking again repeats it (generator#647)"
        printf 'version: 1\nmessages:\n' > "$WORK/terminal.yaml"
        python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" --emit-schema --bounded >> "$WORK/terminal.yaml"
        rust_build "$WORK/terminal.yaml" "$WORK/terminal-$label"
        python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" "Rust [$label]" --bounded \
            --marker finish --invalid-name 'Sofab(InvalidMsg)' --limit-name 'Sofab(LimitExceeded)' \
            --cwd "$WORK/terminal-$label" -- cargo run -q -- ;;
    esac

    # An over-bound value is refused at encode (ARCHITECTURE §9.6; generator#656): a
    # string or blob past `maxlen`, an array past `maxcount`, a scalar past its width.
    # The shared driver prints its own schema; its KNOWN_GAP lists what still fails.
    ENCBND_OPTS=""
    case "$kind" in no-std-*) ENCBND_OPTS="--bounded-only" ;; esac
    echo "==> [$label] an over-bound value is refused at encode (generator#656)"
    printf 'version: 1\nmessages:\n' > "$WORK/encbnd.yaml"
    python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" --emit-schema $ENCBND_OPTS >> "$WORK/encbnd.yaml"
    rust_build "$WORK/encbnd.yaml" "$WORK/encbnd-$label"
    python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" "Rust [$label]" $ENCBND_OPTS \
        --backend "$(case "$kind" in rs) echo rust ;; rs-static) echo rust-static ;; no-std-dynamic) echo rs-no-std-dynamic ;; no-std-static) echo rs-no-std ;; *) echo rs-no-std-std ;; esac)" \
        --cwd "$WORK/encbnd-$label" -- cargo run -q --
    # The footprint opt-out: with the crate's `disable_encode_bounds` feature the
    # guards are compiled out, so the same driver must now find the over-bound
    # values written. Asserted on the cells a MAX_SIZE buffer still holds -- the
    # 60-byte ones overflow it and stay refused as BufferFull either way.
    if [ "$kind" = "no-std-dynamic" ]; then
        echo "==> [$label] disable_encode_bounds compiles the encode guards out"
        OPTOUT=$(python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" "Rust [$label opt-out]" $ENCBND_OPTS \
            --discover --cwd "$WORK/encbnd-$label" -- cargo run -q --features disable_encode_bounds -- | sed -n 's/^DISCOVER //p')
        for cell in s_over_1 s_over_midchar b_over_1 au_count_plus_1 as_elem_over_maxlen as_count_plus_1 n_arr_count_plus_1; do
            case "$OPTOUT" in *"\"$cell\""*) ;; *)
                echo "FAIL: [$label] with disable_encode_bounds, $cell is still refused (got $OPTOUT)"; exit 1 ;;
            esac
        done
        (cd "$WORK/encbnd-$label" && cargo build -q)
    fi

    # Explicit empty is not absent (MESSAGE_SPEC §2; generator#645): an empty array,
    # string or blob whose declared default is non-empty is a value, written as a
    # zero-length one and read back empty; `{}` writes nothing and reads back as
    # the defaults. The shared driver prints its own schema and asserts the exact
    # bytes of each case.
    echo "==> [$label] explicit empty is not absent (generator#645)"
    printf 'version: 1\nmessages:\n' > "$WORK/emptyabs.yaml"
    python3 "$ROOT/tests/conformance/lib/check_empty_vs_absent.py" --emit-schema $ARRLEN_OPTS >> "$WORK/emptyabs.yaml"
    rust_build "$WORK/emptyabs.yaml" "$WORK/emptyabs-$label"
    for surface in decode streamdecode; do
        python3 "$ROOT/tests/conformance/lib/check_empty_vs_absent.py" "Rust [$label]" $ARRLEN_OPTS --verb "$surface" \
            --cwd "$WORK/emptyabs-$label" -- cargo run -q --
    done

    # Over-maxlen scalar blob (Option B / MESSAGE_SPEC S7.1): someblob (id 12)
    # declares maxlen: 16; a 17-byte blob exceeds it -> INVALID, never truncated.
    # Wire: 62 (blob id12) 8b 01 (fixlen word len 17, blob subtype 3) + 17 bytes;
    # control is 16 bytes. Both profiles reject: the generated maxlen guard sets
    # self.inv on std AND no_std (the no_std guard supersedes the heapless
    # BufferFull path, so the outcome is INVALID, not a capacity error).
    echo "==> [$label] over-maxlen string/blob must reject (Option B, S7.1)"
    printf '\142\213\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001' > "$WORK/overmaxlen.bin"
    printf '\142\203\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001' > "$WORK/overmaxlen_control.bin"
    if (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/overmaxlen.bin" >/dev/null 2>&1); then
        echo "FAIL: [$label] over-maxlen blob (17 > maxlen 16) must be INVALID"; exit 1
    fi
    (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/overmaxlen_control.bin" >/dev/null) || { echo "FAIL: [$label] control (16 == maxlen) must decode"; exit 1; }
    echo "==> [$label] over-maxlen reject OK"

    # ...and the same violation with the message cut RIGHT AFTER the word that
    # carries it (S5.2, generator#267). The over-maxlen is fully established by the
    # fixlen length word: 17 > maxlen 16 is decided by bytes already on the wire,
    # so running out of input cannot downgrade the verdict to INCOMPLETE.
    #
    # Before the fixlen_begin hook existed in corelib-rs the guard lived in the
    # PAYLOAD callback, which never fires for a message that ends here -- so this
    # reported Incomplete. The precision control below is what makes this an
    # ORDERING assertion rather than a blanket reject.
    #
    #   62      blob, field id 12 ((12<<3)|2)
    #   8b 01   fixlen word: byte length 17, blob subtype -> ((17<<3)|3)
    #   <EOF>   not one payload byte
    echo "==> [$label] over-maxlen + truncation must be INVALID, not INCOMPLETE"
    printf '\142\213\001' > "$WORK/overmaxlen_trunc.bin"
    printf '\142\203\001' > "$WORK/inmaxlen_trunc.bin"
    ERR=$( (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/overmaxlen_trunc.bin" 2>&1 >/dev/null) || true )
    case "$ERR" in
        *InvalidMsg*) ;;
        *) echo "FAIL: [$label] over-maxlen(17>16)+truncated -> $ERR (want InvalidMsg)"; exit 1 ;;
    esac
    # Precision control: an IN-BOUND length (16 == maxlen) cut at the same offset is
    # a clean truncation and MUST stay Incomplete.
    ERR=$( (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/inmaxlen_trunc.bin" 2>&1 >/dev/null) || true )
    case "$ERR" in
        *Incomplete*) ;;
        *) echo "FAIL: [$label] in-bound(16==16)+truncated -> $ERR (want Incomplete)"; exit 1 ;;
    esac
    echo "==> [$label] maxlen/truncation ordering OK"

    # Contradictory wire type (MESSAGE_SPEC S7.3, generator#174): a field whose
    # header wire type is not the one its declared type maps to -- for fixlen,
    # including the subtype -- is SKIPPED, exactly like an unknown id. someu8
    # (id 0) is declared u8 (unsigned wire type) and keeps its schema default 7.
    # Wire: 01 = id 0 with wire type SIGNED (1), then the zig-zag varint 06 (= 3).
    # Control: 00 09 is the same id with the correct unsigned wire type and must
    # decode to 9.
    echo "==> [$label] contradictory wire type must skip (MESSAGE_SPEC S7.3, generator#174)"
    printf '\001\006' > "$WORK/wiremismatch.bin"
    printf '\000\011' > "$WORK/wiremismatch_control.bin"
    OUT=$(cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/wiremismatch.bin") \
        || { echo "FAIL: [$label] mismatched wire type must skip, not fail the decode"; exit 1; }
    echo "$OUT" | grep -q '"someu8":7' || { echo "FAIL: [$label] skipped field must keep its default 7; got: $OUT"; exit 1; }
    OUT=$(cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/wiremismatch_control.bin") \
        || { echo "FAIL: [$label] control (correct wire type) must decode"; exit 1; }
    echo "$OUT" | grep -q '"someu8":9' || { echo "FAIL: [$label] control must decode to 9; got: $OUT"; exit 1; }
    echo "==> [$label] wire-type skip OK"

    # Integer ARRAY delivered to a SCALAR-declared id (MESSAGE_SPEC S7.3,
    # generator#183). This is the one wire-type contradiction the generated id
    # dispatch cannot see on its own: corelib-rs streams array elements through the
    # very unsigned()/signed() callbacks a lone scalar uses, so without the
    # array_begin-armed skip counter the element would land in the scalar's arm.
    # someu8 (id 0, declared u8, default 7) receives an UNSIGNED ARRAY, and somei8
    # (id 4, declared i8, default 10) a SIGNED ARRAY -- both must be skipped whole.
    # Wire: 03 = id 0 wire type ARRAY_UNSIGNED (3), 01 = count 1, 05 = element 5.
    #       24 = id 4 wire type ARRAY_SIGNED (4), 01 = count 1, 06 = zig-zag 3.
    # Control: 21 06 is id 4 with the correct SIGNED wire type and must decode to 3,
    # which pins that the counter self-terminates instead of eating later scalars.
    echo "==> [$label] integer array at a scalar id must skip (MESSAGE_SPEC S7.3, generator#183)"
    printf '\003\001\005' > "$WORK/arr_at_scalar_u.bin"
    printf '\044\001\006' > "$WORK/arr_at_scalar_i.bin"
    printf '\041\006' > "$WORK/arr_at_scalar_control.bin"
    OUT=$(cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/arr_at_scalar_u.bin") \
        || { echo "FAIL: [$label] unsigned array at a scalar id must skip, not fail the decode"; exit 1; }
    echo "$OUT" | grep -q '"someu8":7' || { echo "FAIL: [$label] scalar receiving an unsigned array must keep its default 7; got: $OUT"; exit 1; }
    OUT=$(cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/arr_at_scalar_i.bin") \
        || { echo "FAIL: [$label] signed array at a scalar id must skip, not fail the decode"; exit 1; }
    echo "$OUT" | grep -q '"somei8":10' || { echo "FAIL: [$label] scalar receiving a signed array must keep its default 10; got: $OUT"; exit 1; }
    OUT=$(cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/arr_at_scalar_control.bin") \
        || { echo "FAIL: [$label] control (correct signed wire type) must decode"; exit 1; }
    echo "$OUT" | grep -q '"somei8":3' || { echo "FAIL: [$label] control must decode to 3; got: $OUT"; exit 1; }
    # A legitimate array field is untouched by the skip counter: someuintarray
    # (id 15) still fills from its own ARRAY_UNSIGNED header.
    OUT=$(cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/control.bin") \
        || { echo "FAIL: [$label] legitimate array must still decode"; exit 1; }
    echo "$OUT" | grep -q '"someuintarray":\[1,2,3,4\]' || { echo "FAIL: [$label] legitimate array must still fill; got: $OUT"; exit 1; }
    echo "==> [$label] array-at-scalar skip OK"

    # fp ARRAY delivered to a SCALAR-declared fp id (MESSAGE_SPEC S7.3,
    # generator#193): the fp analogue of the integer case above. corelib-rs streams
    # a fixlen (fp) array element-by-element through the very fp32()/fp64() callbacks
    # a lone scalar uses, so without the array_begin-armed skip counter the element
    # would land in the scalar's arm. somefp64 (id 9, declared fp64, default
    # 3.141592653589793) receives an fp64 ARRAY and must be skipped whole.
    # Wire: 4d = id 9 wire type ARRAY_FIXLEN (5), 01 = count 1, 41 = fixlen word
    #       (len 8, FP64 subtype), then 2.5 little-endian.
    # Control: 4a 41 + 2.5 is id 9 with the correct scalar FIXLEN wire type and must
    # decode to 2.5, pinning that the counter self-terminates.
    echo "==> [$label] fp array at a scalar id must skip (MESSAGE_SPEC S7.3, generator#193)"
    printf '\115\001\101\000\000\000\000\000\000\004\100' > "$WORK/fp_arr_at_scalar.bin"
    printf '\112\101\000\000\000\000\000\000\004\100' > "$WORK/fp_arr_at_scalar_control.bin"
    OUT=$(cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/fp_arr_at_scalar.bin") \
        || { echo "FAIL: [$label] fp array at a scalar id must skip, not fail the decode"; exit 1; }
    echo "$OUT" | grep -q '"somefp64":3.14159265358979' || { echo "FAIL: [$label] scalar receiving an fp array must keep its default 3.141592653589793; got: $OUT"; exit 1; }
    OUT=$(cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/fp_arr_at_scalar_control.bin") \
        || { echo "FAIL: [$label] control (correct scalar fixlen wire type) must decode"; exit 1; }
    echo "$OUT" | grep -q '"somefp64":2.5' || { echo "FAIL: [$label] control must decode to 2.5; got: $OUT"; exit 1; }
    echo "==> [$label] fp array-at-scalar skip OK"

    # generator#440: a S7.3-skipped fp array must not swallow the field AFTER it.
    # The case above uses example.yaml, which declares BOTH fp kinds, so both
    # fp32() and fp64() are overridden and both drain the skip counter. Visitor
    # gives them DEFAULT NO-OP bodies and the impl emits one only for an fp kind
    # the schema uses, so a schema that uses only ONE of them armed a counter for
    # the other that nothing could spend -- and the next unsigned()/signed() field
    # drained it and was lost, COMPLETE, with the wrong value. Its own tiny crate:
    # the defect is invisible in any schema that mentions both fp kinds.
    cat > "$WORK/fpskip.yaml" <<'YAML'
version: 1
messages:
  fpskip:
    payload:
      f:    { id: 2, type: fp32 }
      keep: { id: 4, type: u32 }
YAML
    echo "==> [$label] a skipped fp array must not eat the NEXT field (S7.3, generator#440)"
    rust_build "$WORK/fpskip.yaml" "$WORK/fpskip-$label"
    # 15 = id 2 ARRAY_FIXLEN, 01 = count 1, 41 = fixlen word (len 8, FP64 subtype),
    # 2.5 little-endian -- an fp64 array at an fp32-declared id, so a S7.3 skip and
    # a kind this schema has NO fp64() for. Then 20 07 = keep (id 4, unsigned) = 7.
    printf '\025\001\101\000\000\000\000\000\000\004\100\040\007' > "$WORK/fp64_arr_eats.bin"
    # the same shape for the fp kind that IS overridden: it must still skip whole.
    # 20 = fixlen word (len 4, FP32 subtype) + 2.5 little-endian.
    printf '\025\001\040\000\000\040\100\040\007' > "$WORK/fp32_arr_eats.bin"
    # control: keep alone, proving the trailing two bytes really say keep = 7.
    printf '\040\007' > "$WORK/fpskip_control.bin"
    for img in fp64_arr_eats fp32_arr_eats; do
        OUT=$(cd "$WORK/fpskip-$label" && cargo run -q -- decode fpskip < "$WORK/$img.bin") \
            || { echo "FAIL: [$label] $img: a skipped fp array followed by a scalar must decode"; exit 1; }
        echo "$OUT" | grep -q '"keep":7' \
            || { echo "FAIL: [$label] $img: THE SKIPPED FP ARRAY ATE THE NEXT FIELD -- keep should be 7; got: $OUT"; exit 1; }
        echo "$OUT" | grep -q '"f":0' \
            || { echo "FAIL: [$label] $img: the skipped fp array must not be stored either; got: $OUT"; exit 1; }
    done
    OUT=$(cd "$WORK/fpskip-$label" && cargo run -q -- decode fpskip < "$WORK/fpskip_control.bin")
    echo "$OUT" | grep -q '"keep":7' || { echo "FAIL: [$label] control keep=7 must decode; got: $OUT"; exit 1; }
    # ...and a legitimate fp32 scalar at that same id still decodes, which pins that
    # the counter self-terminated rather than being left armed across the message.
    # 12 = id 2 scalar FIXLEN, 20 = fixlen word (len 4, FP32), 2.5 little-endian.
    printf '\022\040\000\000\040\100\040\007' > "$WORK/fpskip_scalar.bin"
    OUT=$(cd "$WORK/fpskip-$label" && cargo run -q -- decode fpskip < "$WORK/fpskip_scalar.bin")
    echo "$OUT" | grep -q '"f":2.5' || { echo "FAIL: [$label] legitimate fp32 scalar must decode to 2.5; got: $OUT"; exit 1; }
    echo "$OUT" | grep -q '"keep":7' || { echo "FAIL: [$label] legitimate fp32 scalar must not eat keep; got: $OUT"; exit 1; }
    echo "==> [$label] skipped fp array does not eat the next field OK"

    # Repeated field id (MESSAGE_SPEC S7.4, generator#175): last occurrence wins
    # per field id. A re-opened sequence CONTINUES its scope, so a struct merges
    # and the children an earlier opening set whose ids do not recur are retained.
    # somestruct (id 20) is opened twice: the first opening sets nestedstring
    # (id 1) to "x", the second opens only the empty nestedstruct (id 2).
    # nestedstring MUST survive -- decoding the re-opening into a fresh object
    # would reset it to "Nested".
    # Wire: a6 01 (seq start id 20) 0a 0a 78 (string id 1, len 1, "x") 07 (seq end)
    #       a6 01 (seq start id 20) 16 07 (empty seq id 2) 07 (seq end)
    echo "==> [$label] re-opened struct scope must merge (MESSAGE_SPEC S7.4, generator#175)"
    printf '\246\001\012\012\170\007\246\001\026\007\007' > "$WORK/reopen_struct.bin"
    OUT=$(cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/reopen_struct.bin") \
        || { echo "FAIL: [$label] re-opened struct must decode"; exit 1; }
    echo "$OUT" | grep -q '"nestedstring":"x"' || { echo "FAIL: [$label] re-opened struct must retain nestedstring \"x\"; got: $OUT"; exit 1; }
    echo "==> [$label] struct scope merge OK"

    # Repeated field id, array wrapper (MESSAGE_SPEC S7.4 + S5): an array wrapper
    # IS the array's value, so unlike a struct it is REPLACED whole by a later
    # occurrence rather than merged. somestringarray (id 18) is opened twice: the
    # first opening sets elements 0="a" and 1="b", the second sets only element
    # 0="c". Element 1 MUST NOT survive as "b" -- merging by index is the bug
    # this pins.
    # Wire: 96 01 (seq start id 18) 02 0a 61 (string id 0 "a") 0a 0a 62 (string id 1 "b")
    #       07 (seq end) 96 01 (seq start id 18) 02 0a 63 (string id 0 "c") 07 (seq end)
    echo "==> [$label] re-opened array wrapper must replace (MESSAGE_SPEC S7.4, generator#175)"
    printf '\226\001\002\012\141\012\012\142\007\226\001\002\012\143\007' > "$WORK/reopen_array.bin"
    OUT=$(cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/reopen_array.bin") \
        || { echo "FAIL: [$label] re-opened array wrapper must decode"; exit 1; }
    echo "$OUT" | grep -q '"somestringarray":\["c"' || { echo "FAIL: [$label] re-opened array wrapper must start with the second opening's element 0 == \"c\"; got: $OUT"; exit 1; }
    if echo "$OUT" | grep -q '"somestringarray":\["c","b"'; then
        echo "FAIL: [$label] re-opened array wrapper must be replaced, not merged (element \"b\" survived); got: $OUT"; exit 1
    fi
    echo "==> [$label] array wrapper replace OK"

    # Fixlen SUBTYPE mismatch (MESSAGE_SPEC S7.3, generator#174): for a fixlen field
    # the declared type maps to a wire type PLUS a subtype, so a header that carries
    # the right Fixlen wire type but the WRONG subtype is just as contradictory as a
    # wrong wire type and MUST be SKIPPED like an unknown id. somefp64 (id 9) is
    # declared fp64 and keeps its schema default 3.141592653589793.
    # Wire: 4a (id 9, fixlen) 0a (fixlen word: len 1, STRING subtype) 78 ("x")
    # Control: 4a 41 (fixlen word: len 8, FP64 subtype) + 2.5 little-endian.
    echo "==> [$label] fixlen subtype mismatch must skip (MESSAGE_SPEC S7.3, generator#174)"
    printf '\112\012\170' > "$WORK/fixsubtype.bin"
    printf '\112\101\000\000\000\000\000\000\004\100' > "$WORK/fixsubtype_control.bin"
    OUT=$(cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/fixsubtype.bin") \
        || { echo "FAIL: [$label] mismatched fixlen subtype must skip, not fail the decode"; exit 1; }
    echo "$OUT" | grep -q '"somefp64":3.14159265358979' || { echo "FAIL: [$label] skipped fixlen field must keep its default 3.141592653589793; got: $OUT"; exit 1; }
    OUT=$(cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/fixsubtype_control.bin") \
        || { echo "FAIL: [$label] control (correct fp64 subtype) must decode"; exit 1; }
    echo "$OUT" | grep -q '"somefp64":2.5' || { echo "FAIL: [$label] control must decode to 2.5; got: $OUT"; exit 1; }
    echo "==> [$label] fixlen subtype skip OK"

    # The same skip, one rule over: a string a decoder STEPS OVER is never
    # UTF-8-validated (CORELIB_PLAN S6.4.5, generator#417). Validation belongs
    # where a string is MATERIALIZED, and it is taken on the complete payload
    # (S6.4.4), so the two halves have to be asserted on the same bytes: a backend
    # that validates too eagerly passes the declared half and fails the skipped
    # one, a backend that never validates passes the skipped half and fails the
    # declared one, and neither failure is visible from the other side. The
    # driver runs four accept rows, not two: an undeclared id, a BLOB subtype at
    # the id that DOES declare a string, a well-formed STRING at a
    # scalar-declared id, and that last shape again one scope down, inside a
    # sequence-framed struct.
    #
    # One shared driver for all eleven suites (ARCHITECTURE S12); it derives every
    # fixture from $EXAMPLE's own somestring/somefp64/someu8 declarations -- which
    # is why the no_std legs hand it their own -- and every skip row carries a
    # trailing someu8 = 42 so a skip that ate one byte too many or too few cannot
    # pass while the string sits at its default.
    #
    # Nothing is gated here, on ANY of the four labels. Rust `String`/`&str` are a
    # S6.4.1 Unicode type -- their only non-mutating constructor is the strict one
    # -- so the check is always on and the option MAY be omitted entirely; the
    # backend emits an unconditional core::str::from_utf8 in both the owned and
    # the borrowed arm, and docs/generator/rust.md documents no switch. That holds
    # for rs-no-std too: it is a footprint profile, but not one of the S6.4.2
    # profiles that may compile the check out, because there is no separate check
    # to compile out. Gating the declared half would silently disable it on half
    # the labels.
    #
    # This block sits INSIDE run_variant so it runs on both storage modes:
    # allow_dynamic picks the destination type, and therefore which of those two
    # from_utf8 arms is reached. What the skip rows pin is the #257/#258
    # destination guard in front of them -- the `(_Loc::Root, 11) => {}, _ =>
    # return,` match that opens the generated `fn string(...)`, before self.acc is
    # fed and before from_utf8 is called on anything. Delete it and the skip rows
    # go red on every label.
    #
    # The category comes from the error text: cargo run exits 1 for
    # Sofab(Incomplete) too, so a bare non-zero exit would accept a wrongly
    # INCOMPLETE verdict -- which is what a decoder that mis-measures a skipped
    # payload reports the moment it walks off its end. InvalidMsg is the same
    # channel the generator#411 call above uses.
    echo "==> [$label] a skipped string is not UTF-8-validated (CORELIB_PLAN S6.4.5, generator#417)"
    for surface in decode streamdecode; do
        python3 "$ROOT/tests/conformance/lib/check_skipped_string_utf8.py" "$label" \
            --schema "$EXAMPLE" --cwd "$WORK/ex-$label" --verb "$surface" \
            --invalid-pattern 'InvalidMsg' \
            -- cargo run -q --
    done

    # ...at every other string position, plus the multi-byte round trip
    # (generator#652). A Rust String cannot hold an unpaired surrogate or
    # non-UTF-8 bytes, so there is no encode-side refusal to test here.
    echo "==> [$label] invalid UTF-8 at every string position + multi-byte round trip (generator#652)"
    for surface in decode streamdecode; do
        ENC=; [ "$surface" = decode ] && ENC=--encode
        python3 "$ROOT/tests/conformance/lib/check_utf8_positions.py" "$label" \
            --schema "$EXAMPLE" --cwd "$WORK/ex-$label" --verb "$surface" \
            --invalid-pattern 'InvalidMsg' $ENC \
            -- cargo run -q --
    done

    # S7.3 x S7.4, array wrapper (generator#174 + generator#175): "An occurrence
    # skipped under S7.3 is not an occurrence for this clause: a correctly typed
    # earlier occurrence survives a mis-typed later one." somestringarray (id 18) is
    # opened correctly with element 0 = "a", then id 18 recurs carrying the UNSIGNED
    # wire type. The mis-typed occurrence is skipped, so the array MUST still hold
    # "a" -- the failure this guards is an EMPTY array, i.e. generated code clearing
    # the wrapper before it checks the wire type.
    # Wire: 96 01 (seq start id 18) 02 0a 61 (string id 0 "a") 07 (seq end)
    #       90 01 (id 18, UNSIGNED) 05
    # Asserted as a prefix: heap profiles render ["a"], fixed-capacity ones pad.
    echo "==> [$label] mis-typed later occurrence must not clear the array (MESSAGE_SPEC S7.4, generator#175)"
    printf '\226\001\002\012\141\007\220\001\005' > "$WORK/skipped_occ_array.bin"
    OUT=$(cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/skipped_occ_array.bin") \
        || { echo "FAIL: [$label] mis-typed later occurrence must decode, not error"; exit 1; }
    echo "$OUT" | grep -q '"somestringarray":\["a"' || { echo "FAIL: [$label] skipped occurrence must not clear the array (element 0 == \"a\" lost); got: $OUT"; exit 1; }
    echo "==> [$label] skipped occurrence keeps array OK"

    # S7.3 x S7.4, struct: same rule for a struct scope. somestruct (id 20) is opened
    # correctly with nestedstring (id 1) = "x", then id 20 recurs carrying the
    # UNSIGNED wire type. That occurrence is skipped, so nestedstring MUST still
    # be "x" rather than falling back to its default "Nested".
    # Wire: a6 01 (seq start id 20) 0a 0a 78 (string id 1, len 1, "x") 07 (seq end)
    #       a0 01 (id 20, UNSIGNED) 05
    echo "==> [$label] mis-typed later occurrence must not clear the struct (MESSAGE_SPEC S7.4, generator#175)"
    printf '\246\001\012\012\170\007\240\001\005' > "$WORK/skipped_occ_struct.bin"
    OUT=$(cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/skipped_occ_struct.bin") \
        || { echo "FAIL: [$label] mis-typed later occurrence must decode, not error"; exit 1; }
    echo "$OUT" | grep -q '"nestedstring":"x"' || { echo "FAIL: [$label] skipped occurrence must not clear the struct (nestedstring \"x\" lost); got: $OUT"; exit 1; }
    echo "==> [$label] skipped occurrence keeps struct OK"


    # Declared integer width is a VALIDITY bound (MESSAGE_SPEC S7.1 + documentation#32,
    # generator#266, Crucible F-0033 / codegen defect G-0026). A value outside the
    # declared width is INVALID: it MUST NOT be masked to the width, and MUST NOT be
    # kept. someu8 is id 0 (header 0x00 = 0<<3 | unsigned), someu16 is id 1 (0x08).
    #   00 ff 7f = 16383 into a u8 -- the reported reproducer
    #   00 80 02 = 256   into a u8 -- one past the width
    #   08 f0 a2 04 = 70000 into a u16
    #   00 ff 01 = 255   into a u8 -- the in-range control: must decode and keep 255
    echo "==> [$label] over-width scalar must be INVALID (S7.1, generator#266)"
    printf '\000\377\177'     > "$WORK/w_u8_16383.bin"
    printf '\000\200\002'     > "$WORK/w_u8_256.bin"
    printf '\010\360\242\004' > "$WORK/w_u16_70000.bin"
    printf '\000\377\001'     > "$WORK/w_u8_255_ctl.bin"
    for v in w_u8_16383 w_u8_256 w_u16_70000; do
        if (cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/$v.bin" >/dev/null 2>&1); then
            echo "FAIL: [$label] $v must be INVALID (S7.1) -- neither masked nor kept"; exit 1
        fi
    done
    OUT=$(cd "$WORK/ex-$label" && cargo run -q -- decode myfirstmessage < "$WORK/w_u8_255_ctl.bin") || { echo "FAIL: [$label] in-range control 255 must decode"; exit 1; }
    echo "$OUT" | tr -d ' ' | grep -q '"someu8":255' || { echo "FAIL: [$label] control must keep 255; got: $OUT"; exit 1; }
    echo "==> [$label] declared-width reject OK"

    # The verdict AND the decoded value must not depend on where the chunks were cut
    # (CORELIB_PLAN S5.2/S6.0/S5.2.3, generator#413, #648). Every fixture the blocks
    # above built, rejects and controls alike, is fed through the streaming decoder
    # at six chunk sizes (1, 2, 3, 5, 16 and the whole message) and must equal the
    # unchunked streaming answer. streaming_check*.rs keep what a JSON-printing
    # harness cannot reach: in-memory values, the 40-deep skip and the truncation
    # sweeps.
    echo "==> [$label] a chunk boundary must not change the verdict or the value (generator#413, #648)"
    python3 "$ROOT/tests/conformance/lib/check_chunk_invariance.py" "Rust [$label]" \
        --message myfirstmessage --expect 34 --cwd "$WORK/ex-$label" \
        "$WORK/control.bin" "$WORK/overcount.bin" "$WORK/fp64_at_fp32.bin" "$WORK/fp32_overcount.bin" \
        "$WORK/overcount_trunc.bin" "$WORK/incount_trunc.bin" \
        "$WORK/overindex.bin" "$WORK/overindex_control.bin" \
        "$WORK/rowovercount.bin" "$WORK/rowovercount_control.bin" \
        "$WORK/rowoverindex.bin" "$WORK/rowoverindex_control.bin" "$WORK/rowovercount_trunc.bin" \
        "$WORK/overmaxlen.bin" "$WORK/overmaxlen_control.bin" \
        "$WORK/overmaxlen_trunc.bin" "$WORK/inmaxlen_trunc.bin" \
        "$WORK/wiremismatch.bin" "$WORK/wiremismatch_control.bin" \
        "$WORK/arr_at_scalar_u.bin" "$WORK/arr_at_scalar_i.bin" "$WORK/arr_at_scalar_control.bin" \
        "$WORK/fp_arr_at_scalar.bin" "$WORK/fp_arr_at_scalar_control.bin" \
        "$WORK/reopen_struct.bin" "$WORK/reopen_array.bin" \
        "$WORK/fixsubtype.bin" "$WORK/fixsubtype_control.bin" \
        "$WORK/skipped_occ_array.bin" "$WORK/skipped_occ_struct.bin" \
        "$WORK/w_u8_16383.bin" "$WORK/w_u8_256.bin" "$WORK/w_u16_70000.bin" "$WORK/w_u8_255_ctl.bin" \
        -- cargo run -q --

    # An `enum` and a `bitfield` are bound by the WIDTH their declaration implies
    # (MESSAGE_SPEC S1, generator#516): for an enum the smallest SIGNED type
    # holding every declared constant, for a bitfield the smallest UNSIGNED type
    # holding its highest declared `pos`. A value inside that width is valid even
    # when no constant names it and even when it carries an undeclared bit; only a
    # value outside it is INVALID. The shared driver prints its own schema and
    # forges its own bytes, so the declared widths and the values on either side of
    # them have one definition for the whole family; it probes ALL SIX positions a
    # value can land in, with GAPPED definitions so a bound taken from the
    # constants' hull cannot pass either.
    #
    # The generator#513 block this replaced pinned the bitfield ARRAY element at
    # its storage REPR. The bound is now reached from the declaration instead --
    # the same number in rust, but never read off the member.
    echo "==> [$label] enum/bitfield bound by the declared width (S1, generator#516)"
    { echo "version: 1"; echo "messages:"; } > "$WORK/closed.yaml"
    python3 "$ROOT/tests/conformance/lib/check_declared_width_kinds.py" --emit-schema >> "$WORK/closed.yaml"
    rust_build "$WORK/closed.yaml" "$WORK/closed-$label"
    python3 "$ROOT/tests/conformance/lib/check_declared_width_kinds.py" "$label" \
        --cwd "$WORK/closed-$label" --invalid-pattern 'InvalidMsg' \
        --stream-verb streamdecode -- cargo run -q --

    # The declared WIDTH of a plain integer element is a separate bound and still
    # its own: a u8 array element rejects 1000 (generator#266/#513). Kept beside
    # the closed rows so a change that folded the two together shows up here.
    echo "==> [$label] over-width integer ARRAY element must be INVALID (S7.1, generator#513)"
    cat > "$WORK/elemwidth.yaml" <<'YAML'
version: 1
messages:
  ew:
    payload:
      u1: { id: 2, type: array, maxcount: 4, items: { type: u8 } }
YAML
    rust_build "$WORK/elemwidth.yaml" "$WORK/elemwidth-$label"
    printf '\023\001\350\007' > "$WORK/ew_u8_1000.bin"
    printf '\023\001\377\001' > "$WORK/ew_u8_255_ctl.bin"
    if (cd "$WORK/elemwidth-$label" && cargo run -q -- decode ew < "$WORK/ew_u8_1000.bin" >/dev/null 2>&1); then
        echo "FAIL: [$label] ew_u8_1000 must be INVALID (S7.1) -- neither masked nor kept"; exit 1
    fi
    OUT=$(cd "$WORK/elemwidth-$label" && cargo run -q -- decode ew < "$WORK/ew_u8_255_ctl.bin") \
        || { echo "FAIL: [$label] the last value inside the declared width must decode"; exit 1; }
    echo "$OUT" | tr -d ' ' | grep -q '"u1":\[255\]' || { echo "FAIL: [$label] control must keep the u8 element 255; got: $OUT"; exit 1; }
    echo "==> [$label] integer element-width reject OK"


    # §7.3 / §5.2 skip family (generator#268 #270 #271 #272 #273 -- Crucible F-0044
    # F-0045 F-0046 F-0047 F-0048). Each of these is a construct the decoder must
    # DISCARD reaching machinery that belongs to a field it is not. The example
    # schema has none of the required id/type positions, so probe with Crucible's
    # shape.
    cat > "$WORK/skip.yaml" <<'YAML'
version: 1
messages:
  probe:
    payload:
      a: { id: 3, type: i16 }
      arrays:
        id: 100
        type: struct
        fields:
          u8s: { id: 0, type: array, maxcount: 5, items: { type: u8 } }
          i8s: { id: 1, type: array, maxcount: 5, items: { type: i8 } }
      string_array: { id: 200, type: array, maxcount: 5, items: { type: string, maxlen: 64 } }
YAML
    rust_build "$WORK/skip.yaml" "$WORK/skip-$label"
    skip_decode() { (cd "$WORK/skip-$label" && cargo run -q -- decode probe) }

    echo "==> [$label] a skipped subtree must not leak into the enclosing scope"
    # #268: id 24 is absent from the schema, so the whole sequence is skipped --
    # INCLUDING its child id 3, which at ROOT is the declared i16. Binding it would
    # re-encode to the child header itself.
    OUT=$(printf '\306\001\031\326\014\007' | skip_decode) \
        || { echo "FAIL: [$label] an unknown sequence must be skipped, not fail"; exit 1; }
    echo "$OUT" | tr -d ' ' | grep -q '"a":0' \
        || { echo "FAIL: [$label] a child of an UNKNOWN sequence must not bind into root (#268); got: $OUT"; exit 1; }
    # #272: the §7.3 twin -- a string_array ELEMENT position opened as a sequence
    # must be skipped whole, so the string inside it is not that element.
    OUT=$(printf '\306\014\306\014\002\022\113\101\007\007' | skip_decode) \
        || { echo "FAIL: [$label] a mistyped sequence element must be skipped, not fail"; exit 1; }
    echo "$OUT" | tr -d ' ' | grep -q '"string_array":\[\]' \
        || { echo "FAIL: [$label] a child of a MISTYPED sequence element must not bind as that element (#272); got: $OUT"; exit 1; }
    # Control: the same element correctly typed still decodes.
    OUT=$(printf '\306\014\002\022\113\101\007' | skip_decode) \
        || { echo "FAIL: [$label] a correctly typed string element must decode"; exit 1; }
    echo "$OUT" | tr -d ' ' | grep -q '"string_array":\["KA"\]' \
        || { echo "FAIL: [$label] control: a well-typed element must still bind; got: $OUT"; exit 1; }
    echo "==> [$label] skipped-subtree containment OK"

    echo "==> [$label] a §7.3-skipped array must leave no residue"
    # #270: ARRAY_UNSIGNED at the declared i8[] (ARRAY_SIGNED) is skipped -- and must
    # leave the fill counter DISARMED, or the bare scalar that follows at id 0 is
    # absorbed into arrays.u8s.
    OUT=$(printf '\246\006\013\001\004\000\000\007' | skip_decode) \
        || { echo "FAIL: [$label] a kind-mismatched array must be skipped, not fail"; exit 1; }
    echo "$OUT" | tr -d ' ' | grep -q '"u8s":\[\]' \
        || { echo "FAIL: [$label] a skipped array must not absorb the NEXT scalar (#270); got: $OUT"; exit 1; }
    # #271: ARRAY_FIXLEN at the same declared i8[] carries count 127, above that
    # field's `maxcount: 5`. The bound belongs to a field this header is not, so the
    # array is skipped and the message is merely truncated -- INCOMPLETE, not INVALID.
    ERR=$( (printf '\246\006\015\177\040' | skip_decode 2>&1 >/dev/null) || true )
    echo "$ERR" | grep -q 'InvalidMsg' \
        && { echo "FAIL: [$label] a bound must not be applied to a kind-mismatched array (#271); got: $ERR"; exit 1; }
    # Control: over-count detection still works where the bound DOES apply.
    ERR=$( (printf '\246\006\014\177\007' | skip_decode 2>&1 >/dev/null) || true )
    echo "$ERR" | grep -q 'InvalidMsg' \
        || { echo "FAIL: [$label] control: a well-typed over-count array must still be INVALID; got: $ERR"; exit 1; }
    echo "==> [$label] skipped-array residue OK"

    # #273: a repeated wrapper-array element id is REPLACED, not appended to
    # (MESSAGE_SPEC §7.4 last-wins). Appending also tripped the capacity check into
    # a bogus BufferFull on no_std.
    echo "==> [$label] a repeated wrapper element must be replaced (§7.4)"
    OUT=$(printf '\306\014\002\022\101\102\002\022\103\104\007' | skip_decode) \
        || { echo "FAIL: [$label] a repeated element id must decode, not report BufferFull (#273)"; exit 1; }
    echo "$OUT" | tr -d ' ' | grep -q '"string_array":\["CD"\]' \
        || { echo "FAIL: [$label] last occurrence must win (#273); got: $OUT"; exit 1; }
    echo "==> [$label] repeated-element replace OK"

    # Every shared vector that is not decode-only by design, byte for byte against
    # its `serialized_sparse` column (generator#650).
    echo "==> [$label] shared-vector encode conformance"
    python3 "$ROOT/tests/conformance/lib/check_vectors_encode.py" \
        "$corelib/assets/test_vectors.json" "Rust [$label]" \
        --cwd "$WORK/conf-$label" -- cargo run -q --

    # ...and the other direction (generator#444): feed each vector's DENSE bytes
    # into a message that declares u64 on the anchors and nothing else, so every
    # other field on the wire is an unknown id or a MESSAGE_SPEC S7.3 wire-type
    # mismatch and must be SKIPPED -- with the anchor behind it still exact.
    #
    # Run on BOTH decode surfaces. `streamdecode` drips the message in ONE BYTE
    # PER feed, so every position inside every skipped payload becomes a
    # suspend/resume boundary; that is where a resync bug the single-buffer path
    # hides shows up (generator#456).
    echo "==> [$label] shared-vector decode conformance (skip matrix)"
    for surface in decode streamdecode; do
        python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" \
            "$corelib/assets/test_vectors.json" "Rust" --mode "$surface" \
            --cwd "$WORK/conf-$label" -- cargo run -q --
    done

    # Every NaN goes back out as the canonical one and every other value unchanged
    # (CORELIB_PLAN §4.6), for fp32 and fp64: bytes -> object -> bytes, no JSON.
    echo "==> [$label] NaN round-trip (CORELIB_PLAN §4.6)"
    python3 "$ROOT/tests/conformance/lib/check_nan.py" "Rust [$label]" \
        --cwd "$WORK/conf-$label" -- cargo run -q --

    # ...and the VALUES: the same dense bytes into the message the encode driver
    # derives from each vector, every decoded field compared with the vector's
    # `fields` (generator#651). The skip matrix above reads u64 only. serde_json
    # prints an infinity as null, so those two floats are met by null.
    echo "==> [$label] shared-vector typed decode conformance"
    for surface in decode streamdecode; do
        python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" --typed \
            "$corelib/assets/test_vectors.json" "Rust [$label]" --nonfinite-null --mode "$surface" \
            --cwd "$WORK/conf-$label" -- cargo run -q --
    done

    # The shared header-ceiling and invalid-UTF-8 tables (generator#651): a declared
    # length or count and then end of input, at the top level and inside open
    # sequences, answered at the word with the ceiling's own verdict and terminal;
    # and every invalid_utf8 row decoded as INVALID. Rust strings are Unicode types,
    # so there is no byte container to hand an invalid string to and only the decode
    # half runs; the validation is unconditional on every label, rs-no-std
    # included. The no_std profile has no receiver caps, so there the
    # `receiver_caps` rows are skipped by name and the schema-bounded rows run.
    echo "==> [$label] header ceilings and invalid UTF-8, from the shared vector tables (generator#651)"
    TABLES="$corelib/assets/test_vectors.json"
    WITHOUT=""
    case "$kind" in no-std-*) WITHOUT="--without receiver_caps" ;; esac
    tables_schema "$TABLES" "$WORK/tables-$label.yaml" $WITHOUT
    printf 'generic: %s\ntargets: { rust: { %s } }\n' "$TABLES_GENERIC" "$cfgbody" > "$WORK/cfg-tables-$label.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-tables-$label.yaml" --lang rust \
        --in "$WORK/tables-$label.yaml" --out "$WORK/tables-$label" >/dev/null )
    sed -i "s#\${SOFAB_RS_CORELIB}#$corelib#" "$WORK/tables-$label/Cargo.toml"
    crate_bin_name "$WORK/tables-$label"
    ( cd "$WORK/tables-$label" && cargo build -q )
    for surface in decode streamdecode; do
        MARK=""
        [ "$surface" = streamdecode ] && MARK="--marker finish --invalid-name Sofab(InvalidMsg) --limit-name Sofab(LimitExceeded)"
        python3 "$ROOT/tests/conformance/lib/check_header_limits.py" "$TABLES" "Rust [$label]" $WITHOUT \
            --cwd "$WORK/tables-$label" --verb "$surface" \
            --limit-pattern 'LimitExceeded' --invalid-pattern 'InvalidMsg' $MARK \
            -- cargo run -q --
        python3 "$ROOT/tests/conformance/lib/check_invalid_utf8.py" "$TABLES" "Rust [$label]" \
            --cwd "$WORK/tables-$label" --verb "$surface" \
            --limit-pattern 'LimitExceeded' --invalid-pattern 'InvalidMsg' \
            -- cargo run -q --
    done

    echo "==> [$label] corpus + realworld: every definition builds, clippy-clean"
    # The no_std profile refuses the three unbounded definitions the loop below
    # skips; assert that, in both storage modes, rather than only not building them.
    case "$kind" in no-std-*) assert_unbounded_rejected rust "$WORK/cfg-$label.yaml" "$label" ;; esac
    built=0; refused=0
    for def in "$ROOT"/tests/matrix/corpus/defs/*.yaml "$ROOT"/examples/messages/realworld/*.yaml; do
        # no_maxlen.yaml exists to exercise genuinely unbounded string/blob fields.
        # The no_std profile rejects those by design — in both storage modes — so
        # it is not a definition this leg can compile, and skipping it is the
        # honest outcome rather than a bound invented for the test.
        # seq_elements_dyn.yaml and array_lengths_dyn.yaml are the same category:
        # count-less arrays — wrapper and native — which the no_std profile rejects
        # for the same reason. Their bounded counterparts (seq_elements,
        # nested_rows, array_lengths) do compile here.
        case "$kind:$(basename "$def")" in
        no-std-*:no_maxlen.yaml | no-std-*:seq_elements_dyn.yaml | no-std-*:array_lengths_dyn.yaml)
            corpus_roundtrip "Rust [$label]" rust "$def" "$WORK/corpus-$label.tally" \
                --exclude-all "unbounded fields: the no_std profile rejects them by design"
            refused=$((refused + 1))
            continue ;;
        esac
        name=$(basename "$def" .yaml)
        rust_build "$def" "$WORK/corpus-$label/$name"
        rust_clippy "$WORK/corpus-$label/$name"
        # ...and run: every message of the definition, encoded and decoded on both
        # surfaces (generator#655).
        corpus_roundtrip "Rust [$label]" rust "$def" "$WORK/corpus-$label.tally" \
            --cwd "$WORK/corpus-$label/$name" -- cargo run -q --
        built=$((built + 1))
    done
    echo "==> [$label] corpus builds clippy-clean ($built of $((built + refused)) corpus and realworld definitions; $refused refused as unbounded, asserted above)"
    corpus_roundtrip_summary "Rust [$label]" "$WORK/corpus-$label.tally"

    # The reserved-name collision test (ARCHITECTURE §8): reserved.yaml uses every
    # name on generators/rust/reserved.go's list as a message field, a nested
    # struct field and a union option, plus the one path clash a _Loc variant can
    # hit (TestReservedSchemaFile keeps it in step with the list). The generator
    # exits 0 on a crate that does not build, so it must build clippy-clean on
    # this profile, and every value of reserved.json must come back under its
    # schema name -- a raw identifier or a mangled keyword must not reach the JSON.
    echo "==> [$label] reserved names: every listed name as a field builds and round-trips"
    rust_build "$ROOT/tests/conformance/rust/reserved.yaml" "$WORK/reserved-$label"
    rust_clippy "$WORK/reserved-$label"
    ( cd "$WORK/reserved-$label" && cargo run -q -- encode m ) < "$ROOT/tests/conformance/rust/reserved.json" > "$WORK/reserved-$label.bin" \
        || { echo "FAIL: [$label] reserved.json did not encode"; exit 1; }
    ( cd "$WORK/reserved-$label" && cargo run -q -- decode m ) < "$WORK/reserved-$label.bin" > "$WORK/reserved-$label.out" \
        || { echo "FAIL: [$label] reserved.bin did not decode"; exit 1; }
    python3 - "$ROOT/tests/conformance/rust/reserved.json" "$WORK/reserved-$label.out" <<'PY' \
        || { echo "FAIL: [$label] a reserved-name field did not round-trip under its schema name"; exit 1; }
import json, sys
want, got = (json.load(open(p)) for p in sys.argv[1:3])
bad = [k for k in want if got.get(k) != want[k]]
if bad:
    sys.exit(f"mismatch on {bad}: got {[got.get(k) for k in bad]}")
PY
    echo "==> [$label] reserved names OK"

    # The shared name-collision schema (ARCHITECTURE §8, "Naming"): every
    # message of tests/conformance/lib/names.yaml -- path clashes, role words,
    # corelib/serde/prelude/harness names as types -- must build clippy-clean on
    # this profile, and message m must round-trip names.json, through the
    # whole-buffer and the byte-at-a-time decoder alike.
    echo "==> [$label] names: the shared name-collision schema builds and round-trips"
    rust_build "$ROOT/tests/conformance/lib/names.yaml" "$WORK/names-$label"
    rust_clippy "$WORK/names-$label"
    NAMES_IN=$(cat "$ROOT/tests/conformance/lib/names.json")
    ( cd "$WORK/names-$label" && cargo run -q -- encode m ) < "$ROOT/tests/conformance/lib/names.json" > "$WORK/names-$label.bin" \
        || { echo "FAIL: [$label] names.json did not encode"; exit 1; }
    for mode in decode streamdecode; do
        NAMES_OUT=$(cd "$WORK/names-$label" && cargo run -q -- $mode m < "$WORK/names-$label.bin") \
            || { echo "FAIL: [$label] names m did not $mode"; exit 1; }
        python3 "$ROOT/tests/conformance/lib/json_equal.py" "$NAMES_IN" "$NAMES_OUT" --label "[$label] names m ($mode)" \
            || { echo "FAIL: [$label] names m did not round-trip ($mode)"; exit 1; }
    done
    echo "==> [$label] names OK"

    # Gate 10 (ARCHITECTURE §12), for this leg: what a user receives when they
    # ASK for the format pass -- `--format=require` -- must satisfy
    # `rustfmt --check`, so their own `cargo fmt --check` over a tree holding
    # generated code leaves it alone.
    #
    # Its own tree. Everything above is generated with --format=off, the
    # default, because that is the code a user gets without asking and therefore
    # the code that has to build clippy-clean and round-trip. Here the same
    # schemas are generated once more, formatted: the example crate, the
    # conformance crate and every corpus/realworld crate of this leg. What the
    # gate pins is that the pass actually reached every .rs file, at the rustfmt
    # the lang-rust job ships -- a file the pass misses, or a formatter version
    # whose output has moved, shows up here rather than in a user's
    # `cargo fmt --check`. A tree of its own also keeps this suite's
    # hand-written fixtures (streaming_check*.rs, dropped into generated crates
    # as src/main.rs) out of a gate they never went through.
    echo "==> [$label] gate 10: regenerating every schema with the format pass"
    format_gen rust "$WORK/fmt-$label/ex" --config "$WORK/cfg-$label.yaml" --in "$EXAMPLE"
    format_gen rust "$WORK/fmt-$label/conf" --config "$WORK/cfg-$label.yaml" --in "$WORK/conf.yaml"
    format_gen rust "$WORK/fmt-$label/fill" --config "$WORK/cfg-$label.yaml" \
        --in "$ROOT/tests/conformance/lib/maxsize_fill.yaml"
    FMT_SKIP_DEFS=""
    case "$kind" in no-std-*)
        FMT_SKIP_DEFS="no_maxlen.yaml seq_elements_dyn.yaml array_lengths_dyn.yaml" ;;
    esac
    format_gen_corpus rust "$WORK/fmt-$label" --config "$WORK/cfg-$label.yaml"
    FMT_SKIP_DEFS=""
    check_format rust "$WORK/fmt-$label"
}

# The encode-bound driver's self-test does not depend on the backend, so it runs
# once here rather than once per variant inside run_variant.
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" --self-test

# corelib-rs (std, the default): always-on, no feature flags.
run_variant rs "corelib: rs" "$STD"

# Receiver-side decode limits (generator#102) and their §6.2.1 precision rules,
# std corelib only (the no_std profile is statically bounded, so the keys are
# inert there -- an unbounded field is a generate-time error, never a capped one).
#
# Rust std is the one target that enforces every cap in GENERATED CODE and keeps
# it there (ARCHITECTURE §9.5.2): its visitor owns the whole message mutably, so
# there is no corelib call to hang the number on. That makes the placement of
# each guard this repo's business alone, and these rows are what pins it:
#
#   * the cap fires at the count/length header of a field actually READ, and
#     answers LimitExceeded -- a policy verdict on well-formed bytes (§6.3);
#   * a field MESSAGE_SPEC §7.3 skips -- an unknown id, or a wire type that
#     contradicts the declared one -- is NEVER capped, so the decode stays
#     COMPLETE and the field keeps its default (generator#410). In Rust this
#     falls out of the dispatch itself: every guard sits in a match arm keyed by
#     (wire callback, location, id), so a skipped field reaches no arm. That is a
#     property to prove, not to assume -- the arms are generated, and an arm
#     widened to `_` would cap the skip silently;
#   * a SCHEMA-bounded field is never governed by a cap: its own bound governs
#     and its violation is InvalidMsg (MESSAGE_SPEC §7.1). Both halves are
#     pinned below with the schema bound deliberately ABOVE the cap (maxlen 32
#     and count 6 against caps of 8 and 4), so a field that answered the cap
#     would be visible as a rejection where the schema still permits the value.
#     That is the precision a decoder-level cap cannot have (§6.2.1).
# Every leg below runs on BOTH std storages, `rs` (allow_dynamic default) and
# `rs-static` (allow_dynamic: false). The switch decides the storage of
# schema-bounded fields only; an unbounded field keeps a growable Vec/String on
# either and is governed by the receiver caps, but the two storages generate
# different code for it (and for the bounded fields beside it), so a cap or an
# allocation guard proven on one says nothing about the other. Each schema was
# checked to generate different code under the two. The body is deliberately not
# indented: it holds heredocs. Each leg works in its own $WORK/legs/<leg> tree.
WORK_TOP=$WORK
for LEGSPEC in "rs:" "rs-static:, allow_dynamic: false"; do
LEG=${LEGSPEC%%:*}
LEGCFG=${LEGSPEC#*:}
WORK=$WORK_TOP/legs/$LEG
mkdir -p "$WORK"
# These local cap legs are NOT made redundant by the check_refusal_category.py run in
# the growth loop below: they also cover over-cap-then-EOF precedence, a skipped
# field never being capped, the same bytes under a looser cap and the post-limit
# allocation budget.
echo "==> [$LEG] receiver-side decode limits (generator#102, CORELIB_PLAN §6.2.1)"
cat > "$WORK/dyn.yaml" <<'YAML'
version: 1
messages:
  dyn:
    payload:
      a:  { id: 0, type: array, items: { type: u64 } }
      s:  { id: 1, type: string }
      b:  { id: 2, type: blob }
      bs: { id: 3, type: string, maxlen: 32 }
      ba: { id: 4, type: array, maxcount: 6, items: { type: u64 } }
YAML
cat > "$WORK/wrap.yaml" <<'YAML'
version: 1
$defs:
  struct:
    Kv:
      k: { id: 0, type: u32 }
messages:
  wrap:
    payload:
      strs: { id: 0, type: array, items: { type: string } }
      objs: { id: 1, type: array, items: { type: struct, fields: { $ref: '#/$defs/struct/Kv' } } }
YAML
printf 'generic: { emit: project, max_dyn_array_count: 4, max_dyn_string_len: 8, max_dyn_blob_len: 8 }\ntargets: { rust: { corelib: rs%s } }\n' "$LEGCFG" > "$WORK/cfg-lim.yaml"
lim_project() { # DEF OUT -- generate, point at the std corelib, build
    ( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-lim.yaml" --lang rust --in "$1" --out "$2" )
    sed -i "s#\${SOFAB_RS_CORELIB}#$STD#" "$2/Cargo.toml"
    crate_bin_name "$2"
    ( cd "$2" && cargo build -q )
}
lim_project "$WORK/dyn.yaml" "$WORK/lim"
lim_project "$WORK/wrap.yaml" "$WORK/wlim"

# lim_run DIR MSG OCTAL -- decode one hand-built message; JSON in LIM_OUT, the
# harness's `decode error: <category>` line in LIM_ERR, exit status in LIM_RC.
# Only that line is kept: `cargo run` may add its own progress lines on
# stderr, and a diagnostic drowned in them is a test nobody can read.
lim_run() {
    LIM_RC=0
    (printf "$3" | (cd "$1" && cargo run -q -- decode "$2") >"$WORK/lim.out") 2>"$WORK/lim.err" || LIM_RC=$?
    LIM_OUT=$(tr -d ' ' < "$WORK/lim.out")
    LIM_ERR=$(grep 'decode error' "$WORK/lim.err" || tail -2 "$WORK/lim.err")
}
lim_complete() { # DIR MSG OCTAL EXPECT-JSON-SUBSTRING DESC
    lim_run "$1" "$2" "$3"
    [ "$LIM_RC" = 0 ] || { echo "FAIL: $5 must decode COMPLETE; got: $LIM_ERR"; exit 1; }
    echo "$LIM_OUT" | grep -q "$4" || { echo "FAIL: $5 -- expected $4 in: $LIM_OUT"; exit 1; }
}
lim_reject() { # DIR MSG OCTAL CATEGORY DESC
    lim_run "$1" "$2" "$3"
    [ "$LIM_RC" != 0 ] || { echo "FAIL: $5 must be refused as $4; decoded: $LIM_OUT"; exit 1; }
    echo "$LIM_ERR" | grep -q "$4" || { echo "FAIL: $5 must be $4 (§6.3 keeps the categories apart); got: $LIM_ERR"; exit 1; }
}

# (1) The cap itself, on each of the three unbounded kinds. Headers are
# (id << 3) | wire type; a fixlen word is (length << 3) | subtype (2 = string,
# 3 = blob). Caps: array count 4, string len 8, blob len 8.
lim_reject "$WORK/lim" dyn '\003\005\001\002\003\004\005'  LimitExceeded "5 elements > max_dyn_array_count 4"
lim_reject "$WORK/lim" dyn '\012\112ABCDEFGHI'             LimitExceeded "a 9-byte string > max_dyn_string_len 8"
lim_reject "$WORK/lim" dyn '\022\113ABCDEFGHI'             LimitExceeded "a 9-byte blob > max_dyn_blob_len 8"
lim_complete "$WORK/lim" dyn '\003\004\001\002\003\004'    '"a":\[1,2,3,4\]' "4 elements == the cap"

# (1b) An over-cap count/length followed by END OF INPUT is LimitExceeded, not
# INCOMPLETE. The cap is decided at the count/length header (CORELIB_PLAN §6.2.1
# "Enforcement point") and the rejection is terminal (§6.3): the header has
# arrived, the verdict is in, and no continuation can lift it -- so INCOMPLETE
# would both lose the category and invite the caller to feed bytes that cannot
# help. That is the hostile-sender shape this pins: a 4-byte message that holds a
# connection open. The rest of the family already answered LimitExceeded here;
# Rust was reporting feed's Incomplete because try_decode surfaced it ahead of
# the sticky lim flag.
lim_reject "$WORK/lim" dyn '\003\005\001\002' LimitExceeded "an over-cap count (5 > 4) then EOF"
lim_reject "$WORK/lim" dyn '\012\112ABC'      LimitExceeded "an over-cap string length (9 > 8) then a partial payload"
lim_reject "$WORK/lim" dyn '\022\113ABC'      LimitExceeded "an over-cap blob length (9 > 8) then a partial payload"

# (1c) ...and the same headers with NO PAYLOAD BYTE AT ALL. This is the row the
# three above cannot stand in for, and the reason they could not is the whole
# defect: `ABC` is three payload bytes, so the string()/blob() callback fires and
# a cap applied THERE still answers LimitExceeded. Truncate one byte earlier and
# that callback never happens. The array count above needs no twin -- its cap
# always fired at the count header -- which is exactly why the split went
# unnoticed: one kind of receiver cap was enforced at its header and two were
# enforced at their payload, and only an image with an empty payload tells them
# apart.
#
#   02 a2 06  id 0 (fixlen), fixlen word (100 << 3) | 2 -- a 100-byte string
#   12 a3 06  id 2 (fixlen), fixlen word (100 << 3) | 3 -- a 100-byte blob
#   02 82 80 80 04  the same shape claiming 1 MiB: 5 bytes of input against a
#                   cap of 8, the amplification the caps exist to close
lim_reject "$WORK/lim" dyn '\012\242\006'         LimitExceeded "a 100-byte string length (> 8) then EOF, no payload byte"
lim_reject "$WORK/lim" dyn '\022\243\006'         LimitExceeded "a 100-byte blob length (> 8) then EOF, no payload byte"
lim_reject "$WORK/lim" dyn '\012\202\200\200\004' LimitExceeded "a 1 MiB string length then EOF, no payload byte"

# The precision controls. An IN-cap header that is genuinely truncated is a clean
# truncation and MUST stay Incomplete -- the cap must not turn every short
# message into a policy rejection. Both the partial-payload and the no-payload
# form, since the fix moved where the comparison happens.
lim_reject "$WORK/lim" dyn '\003\004\001\002' Incomplete "an in-cap count (4 == 4) then EOF"
lim_reject "$WORK/lim" dyn '\012\102ABC'      Incomplete "an in-cap string length (8 == 8) then a partial payload"
lim_reject "$WORK/lim" dyn '\012\102'         Incomplete "an in-cap string length (8 == 8) then EOF, no payload byte"
lim_reject "$WORK/lim" dyn '\022\103'         Incomplete "an in-cap blob length (8 == 8) then EOF, no payload byte"
# A SCHEMA-bounded field keeps its own category at the length word, truncated or
# not: `bs` (id 3) declares maxlen 32, so 100 bytes is InvalidMsg and never the
# cap's verdict -- the proof that the enforcement point was always reachable.
lim_reject "$WORK/lim" dyn '\032\242\006'    InvalidMsg "a 100-byte length on the maxlen-32 field, then EOF"
lim_reject "$WORK/lim" dyn '\032\242\001'    Incomplete "a 20-byte length inside maxlen 32 (cap 8 must not apply), then EOF"
# ...and a §7.3-skipped field is never capped (#410), truncated or not: an
# over-cap array at an unknown id leaves only the truncation to report.
lim_reject "$WORK/lim" dyn '\073\005\001\002' Incomplete "an over-cap array at the UNKNOWN id 7, then EOF"
lim_reject "$WORK/lim" dyn '\072\242\006'    Incomplete "an over-cap string at the UNKNOWN id 7, then EOF"
lim_reject "$WORK/lim" dyn '\072\243\006'    Incomplete "an over-cap blob at the UNKNOWN id 7, then EOF"

# (2) generator#410: a §7.3-skipped field is never capped. Every row is over its
# kind's cap, and every row must decode COMPLETE with the declared field left at
# its default -- a receiver refusing a message whose only offence is a field it
# was never going to read is the defect this pins.
lim_complete "$WORK/lim" dyn '\004\005\000\000\000\000\000' '"a":\[\]'  "a SIGNED array at the unsigned-declared id 0 (§7.3 skip)"
lim_complete "$WORK/lim" dyn '\073\005\001\002\003\004\005' '"a":\[\]'  "an over-cap array at the UNKNOWN id 7"
lim_complete "$WORK/lim" dyn '\012\113ABCDEFGHI'            '"s":""'    "a BLOB at the string-declared id 1 (§7.3 skip)"
lim_complete "$WORK/lim" dyn '\022\112ABCDEFGHI'            '"b":\[\]'  "a STRING at the blob-declared id 2 (§7.3 skip)"
lim_complete "$WORK/lim" dyn '\072\112ABCDEFGHI'            '"s":""'    "an over-cap string at the UNKNOWN id 7"
lim_complete "$WORK/lim" dyn '\072\113ABCDEFGHI'            '"b":\[\]'  "an over-cap blob at the UNKNOWN id 7"

# (3) The shared property: a schema-bounded field is governed by its OWN bound,
# never by a cap. `bs` declares maxlen 32 against a string cap of 8, `ba` a count
# of 6 against an array cap of 4 -- so a value between the two proves the cap is
# not consulted, and a value above the schema bound proves the verdict is
# InvalidMsg and not the cap's category.
lim_complete "$WORK/lim" dyn '\032\242\001ABCDEFGHIJKLMNOPQRST' '"bs":"ABCDEFGHIJKLMNOPQRST"' "a 20-byte string on a maxlen-32 field (cap 8 must not apply)"
lim_complete "$WORK/lim" dyn '\043\005\001\002\003\004\005'     '"ba":\[1,2,3,4,5\]'          "5 elements on a count-6 field (cap 4 must not apply)"
lim_reject "$WORK/lim" dyn '\032\302\002ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijkl' InvalidMsg "a 40-byte string over maxlen 32"
lim_reject "$WORK/lim" dyn '\043\007\001\002\003\004\005\006\007'                InvalidMsg "7 elements over count 6"

# (4) The same three rules on WRAPPER arrays, whose element index is itself
# capped (generator#387/#397) and whose element payloads are capped per element.
# `strs` and `objs` are sequence-framed: the sequence header is (id << 3) | 6,
# each element's id IS its array index, and 0x07 closes the sequence.
lim_complete "$WORK/wlim" wrap '\006\002\022AB\007'      '"strs":\["AB"\]' "a well-typed string element at index 0"
lim_reject   "$WORK/wlim" wrap '\006\112\022AB\007'      LimitExceeded     "an element index 9 >= max_dyn_array_count 4"
lim_reject   "$WORK/wlim" wrap '\006\002\112ABCDEFGHI\007' LimitExceeded   "a 9-byte string element > max_dyn_string_len 8"
lim_complete "$WORK/wlim" wrap '\016\006\000\052\007\007' '"k":42'         "a well-typed object element at index 0"
lim_reject   "$WORK/wlim" wrap '\016\116\000\052\007\007' LimitExceeded     "an object element index 9 >= max_dyn_array_count 4"
# #410 on the wrapper leg: a mistyped element is skipped, so neither the index
# cap nor the element cap may fire -- including at an index far above the cap.
lim_complete "$WORK/wlim" wrap '\006\112\023AB\007'        '"strs":\[\]' "a BLOB element at a string-array index 9 (§7.3 skip)"
lim_complete "$WORK/wlim" wrap '\006\002\113ABCDEFGHI\007' '"strs":\[\]' "an over-cap BLOB element at a string-array index 0 (§7.3 skip)"
lim_complete "$WORK/wlim" wrap '\016\112\022AB\007'        '"objs":\[\]' "a STRING at an object-array index 9 (§7.3 skip)"

# The keys are what set the number, but an unset key is the TARGET DEFAULT and
# never "unlimited" (generator#385): the same oversized bytes decode against a
# project with no key set, because 5 elements is far under that default.
printf 'generic: { emit: project }\ntargets: { rust: { corelib: rs%s } }\n' "$LEGCFG" > "$WORK/cfg-nolim.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-nolim.yaml" --lang rust --in "$WORK/dyn.yaml" --out "$WORK/nolim" )
sed -i "s#\${SOFAB_RS_CORELIB}#$STD#" "$WORK/nolim/Cargo.toml"
crate_bin_name "$WORK/nolim"
( cd "$WORK/nolim" && cargo build -q )
printf '\003\005\001\002\003\004\005' > "$WORK/lim-over.bin"
(cd "$WORK/nolim" && cargo run -q -- decode dyn < "$WORK/lim-over.bin" >/dev/null) || { echo "FAIL: default-cap project must decode oversized input"; exit 1; }
echo "==> [$LEG] decode limits OK"

# A skipped payload is WALKED, not materialised -- and that is a MEASUREMENT,
# because every row above passes with a decoder that materialises the payload and
# then drops it. The generated blob callback used to do exactly that: it fed every
# delivered payload into `self.acc`, which sizes its buffer from the wire `total`
# and copies the bytes in, and only then dispatched on (loc, id) and found no arm.
# A 1 MiB blob at an unknown id cost 1 MiB for a field nobody reads (CORELIB_PLAN
# §6.2.1, §6.6, §6.7.2 / MESSAGE_SPEC §7.3).
#
# Built against the CAPPED config on purpose (max_dyn_blob_len: 8), so the row
# carries both halves at once: over the cap by five orders of magnitude and still
# COMPLETE, because a skipped field is never capped -- and still free.
#
# The check replaces the crate's main with a counting global allocator, the same
# way the streaming legs replace it with streaming_check.rs.
echo "==> [$LEG] a §7.3-skipped 1 MiB blob allocates nothing (CORELIB_PLAN §6.2.1/§6.6)"
rm -rf "$WORK/skipalloc"
( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-lim.yaml" --lang rust --in "$WORK/dyn.yaml" --out "$WORK/skipalloc" )
sed -i "s#\${SOFAB_RS_CORELIB}#$STD#" "$WORK/skipalloc/Cargo.toml"
crate_bin_name "$WORK/skipalloc"
printf 'pub mod message;\nuse message::*;\n' > "$WORK/skipalloc/src/main.rs"
one_shot_shim "$STD" >> "$WORK/skipalloc/src/main.rs"
sed '/^\/\/SOFAB_IMPORT$/d' "$ROOT/tests/conformance/rust/skipped_blob_alloc.rs" \
    >> "$WORK/skipalloc/src/main.rs"
( cd "$WORK/skipalloc" && cargo run -q ) || { echo "FAIL: a skipped blob must not be materialised"; exit 1; }
echo "==> [$LEG] skipped-blob allocation OK"

# A TRUNCATED schema-bounded array must not cost its declared count -- also a
# MEASUREMENT, and the counterweight to generator#505.
#
# The pre-size that #505 added is taken on a count the arm's own `count > N` has
# just approved, but N is the SCHEMA's bound and the schema language caps it at
# 2147483647. Without a ceiling, a four-byte header announcing 2,000,000 u64
# elements allocates 16 MB and then returns Incomplete -- an over-allocation a
# green "truncated input is Incomplete" row cannot see, because the over-allocating
# build returns Incomplete too. The generated arm clamps at the resolved
# max_dyn_array_count; this counts the bytes and also proves the clamp is a HINT,
# by decoding a well-formed message that carries more than the ceiling.
#
# Deliberately built with the DEFAULT config (no max_dyn_array_count key), so the
# ceiling under test is the shipped default and not a test-only value.
# rs only: on rs-static the declared count is INLINE storage, so `maxcount: 2000000`
# is a 16 MB [u64; 2000000] in the message struct and the harness overflows the
# stack before it decodes anything. There is no heap reservation to measure, and
# the clamp under test exists only on the growable-Vec arm.
if [ "$LEG" = rs ]; then
echo "==> [$LEG] a truncated bounded array does not allocate its declared count (generator#505)"
cat > "$WORK/bigarr.yaml" <<'YAML'
version: 1
messages:
  big:
    payload:
      arr: { id: 0, type: array, maxcount: 2000000, items: { type: u64 } }
YAML
rm -rf "$WORK/bigalloc"
( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-nolim.yaml" --lang rust --in "$WORK/bigarr.yaml" --out "$WORK/bigalloc" )
sed -i "s#\${SOFAB_RS_CORELIB}#$STD#" "$WORK/bigalloc/Cargo.toml"
crate_bin_name "$WORK/bigalloc"
printf 'pub mod message;\nuse message::*;\n' > "$WORK/bigalloc/src/main.rs"
one_shot_shim "$STD" >> "$WORK/bigalloc/src/main.rs"
sed '/^\/\/SOFAB_IMPORT$/d' "$ROOT/tests/conformance/rust/truncated_array_alloc.rs" \
    >> "$WORK/bigalloc/src/main.rs"
( cd "$WORK/bigalloc" && cargo run -q ) || { echo "FAIL: a truncated bounded array must not allocate its declared count"; exit 1; }
echo "==> [rs] truncated-array allocation OK"
fi

# A REJECTED bounded array must stop collecting -- the third measurement, and the
# one nothing in this suite reached before (generator#508).
#
# The two rows above ask what an ACCEPTED or a TRUNCATED count costs. This one
# asks what a REFUSED count costs, and the answer used to be the whole of it:
# array_begin arms the fill counter from the untrusted wire count before the
# schema bound is compared, and the sticky `self.inv` it sets on the reject is
# read at the END of the decode -- the corelib cannot see it and goes on
# delivering. A forged count of a million on a field whose declared storage is 32
# bytes peaked at 8 MB of heap, returning the correct InvalidMsg all the while,
# which is exactly why a verdict-only row cannot see it.
#
# Three emitted arms, only one of which the issue measured: the integer count
# header, the fixlen (fp) count header, and a mid-array element that trips its
# declared width while the array's own count was legitimate.
#
# Run on BOTH profiles whose destination is a growable Vec<T>: `corelib: rs`, and
# corelib-rs-no-std asked for alloc storage. The second is the correction to the
# issue's own scope note -- it called rs-no-std safe, which is true of the
# heapless default and false of allow_dynamic, where the container is
# alloc::vec::Vec and the measurement was identical.
cat > "$WORK/bndarr.yaml" <<'YAML'
version: 1
messages:
  bnd:
    payload:
      arr:  { id: 0, type: array, maxcount: 4, items: { type: u64 } }
      fx:   { id: 1, type: array, maxcount: 4, items: { type: fp64 } }
      wide: { id: 2, type: array, maxcount: 100000, items: { type: u32 } }
YAML
# rs and rs-no-std/allow_dynamic only: the harness compares the decoded array with
# a std Vec and measures heap bytes, and on rs-static a bounded array is a
# heapless::Vec in the message struct -- there is no growable container to stop
# filling (the schema is still generated for it, in the format gate below).
if [ "$LEG" = rs ]; then
echo "==> [rs] a rejected bounded array stops collecting (generator#508)"
rm -rf "$WORK/overalloc"
( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-nolim.yaml" --lang rust --in "$WORK/bndarr.yaml" --out "$WORK/overalloc" )
sed -i "s#\${SOFAB_RS_CORELIB}#$STD#" "$WORK/overalloc/Cargo.toml"
crate_bin_name "$WORK/overalloc"
printf 'pub mod message;\nuse message::*;\n' > "$WORK/overalloc/src/main.rs"
one_shot_shim "$STD" >> "$WORK/overalloc/src/main.rs"
sed '/^\/\/SOFAB_IMPORT$/d' "$ROOT/tests/conformance/rust/overcount_array_alloc.rs" \
    >> "$WORK/overalloc/src/main.rs"
( cd "$WORK/overalloc" && cargo run -q ) || { echo "FAIL: a rejected bounded array must stop collecting"; exit 1; }

# The same file against corelib-rs-no-std with allow_dynamic: the crate is
# #![no_std] but its bin target is not, so the counting allocator and the harness
# compile there unchanged -- the same trick skipped_blob_nostd.rs uses.
printf 'generic: { emit: project }\ntargets: { rust: { corelib: rs-no-std, allow_dynamic: true } }\n' > "$WORK/cfg-nsdyn-alloc.yaml"
rm -rf "$WORK/overalloc-nsdyn"
( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-nsdyn-alloc.yaml" --lang rust --in "$WORK/bndarr.yaml" --out "$WORK/overalloc-nsdyn" )
sed -i "s#\${SOFAB_RS_CORELIB}#$NOSTD#" "$WORK/overalloc-nsdyn/Cargo.toml"
crate_bin_name "$WORK/overalloc-nsdyn"
printf 'use sofabuffers_generated::*;\n' > "$WORK/overalloc-nsdyn/src/main.rs"
one_shot_shim "$NOSTD" >> "$WORK/overalloc-nsdyn/src/main.rs"
sed '/^\/\/SOFAB_IMPORT$/d' "$ROOT/tests/conformance/rust/overcount_array_alloc.rs" \
    >> "$WORK/overalloc-nsdyn/src/main.rs"
( cd "$WORK/overalloc-nsdyn" && cargo run -q --features std ) \
    || { echo "FAIL: a rejected bounded array must stop collecting (no_std, allow_dynamic)"; exit 1; }
echo "==> [rs] rejected-array allocation OK (rs and rs-no-std/allow_dynamic)"
fi

# Once a cap has been crossed, the REST of the message must stop being
# materialised -- neither half of which a verdict can see, since try_decode and
# Decoder answer LimitExceeded whatever the destinations do.
#
# #508 covers the field that tripped the cap: its own reject disarms the fill, so
# its elements never reach the store. Three arms set the sticky flag without
# disarming anything, because no fill is armed at them (a wrapper element's
# index, a nested wrapper element's index, an over-cap string/blob length), and
# after those a well-formed count-less array later in the same message still
# arrives with its own fill armed. `if !self.lim` at the element store is what
# stops it (generator#511), and it stops the ELEMENTS of a native array only.
#
# generator#518 is the rest of the same message: the gap fill in
# array_begin/sequence_begin, a wrapper element's own store and the container
# growth those two drive were ungated, so a refused decode allocated to the byte
# what an accepted one does -- 1,572,875 bytes for one array<string> element at
# index 65535 under a 65536 cap, breach or no breach. Both halves are measured
# here under a counting GlobalAlloc, because a byte count is the only surface
# either one is visible on.
#
# Both std storages: the caps exist only on the std corelib (resolveLimits runs
# under std() alone), and on rs-no-std checkBounded refuses a count-less array
# outright, with or without allow_dynamic -- so there is no guard there to test.
echo "==> [$LEG] a crossed cap stops a later count-less array and every container behind it (generator#511, #518)"
cat > "$WORK/postlim.yaml" <<'YAML'
version: 1
$defs:
  struct:
    Kv:
      k: { id: 0, type: u32 }
messages:
  pl:
    payload:
      s:    { id: 0, type: string }
      nums: { id: 1, type: array, items: { type: u32 } }
      mat:  { id: 2, type: array, items: { type: array, items: { type: u32 } } }
      strs: { id: 3, type: array, items: { type: string } }
      blbs: { id: 4, type: array, items: { type: blob } }
      objs: { id: 5, type: array, items: { type: struct, fields: { $ref: '#/$defs/struct/Kv' } } }
      rows: { id: 6, type: array, items: { type: array, items: { type: string } } }
YAML
# A WIDE array cap for this project alone. The generator#518 half of the harness
# measures what a refused message spends on a container at the highest index the
# cap still admits, so the cap has to be large enough for that gap to be worth
# counting -- 65536 slots, against the 4 the rest of the limits section uses. The
# string and blob caps stay at 8: the breach every row sits behind is a 9-byte
# string, and it must go on being a breach.
printf 'generic: { emit: project, max_dyn_array_count: 65536, max_dyn_string_len: 8, max_dyn_blob_len: 8 }\ntargets: { rust: { corelib: rs%s } }\n' "$LEGCFG" > "$WORK/cfg-lim-wide.yaml"
rm -rf "$WORK/postlim"
( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-lim-wide.yaml" --lang rust --in "$WORK/postlim.yaml" --out "$WORK/postlim" )
sed -i "s#\${SOFAB_RS_CORELIB}#$STD#" "$WORK/postlim/Cargo.toml"
crate_bin_name "$WORK/postlim"
printf 'pub mod message;\nuse message::*;\n' > "$WORK/postlim/src/main.rs"
one_shot_shim "$STD" >> "$WORK/postlim/src/main.rs"
sed '/^\/\/SOFAB_IMPORT$/d' "$ROOT/tests/conformance/rust/post_limit_fill.rs" \
    >> "$WORK/postlim/src/main.rs"
( cd "$WORK/postlim" && cargo run -q ) || { echo "FAIL: a crossed cap must stop collecting, and stop materialising containers"; exit 1; }
echo "==> [$LEG] post-limit fill and container refusal OK"
WORK=$WORK_TOP
done

# The std decoder's scope stack is a fixed [_Loc; D+1], D the schema's deepest
# frame, and a string/blob wrapper array grows to what the message carries rather
# than reserving its schema count (decode_stack_depth.rs says what each check
# pins). Both std storages: the stack is the same on each, the growth check runs
# on the dynamic one, and on the static one the whole decode must stay off the heap. The no_std legs keep their
# heapless::Vec stack and are covered by the matrix above.
echo "==> [rs, rs-static] fixed decode stack at the schema depth, wrapper array growth"
cat > "$WORK/depth.yaml" <<'YAML'
version: 1
messages:
  deep:
    payload:
      s1:    { id: 0, type: struct, fields: { s2: { id: 0, type: struct, fields: { s3: { id: 0, type: struct, fields: { v: { id: 0, type: u32 } } } } } } }
      tail:  { id: 1, type: u32 }
      objs:  { id: 2, type: array, maxcount: 3, items: { type: struct, fields: { inner: { id: 0, type: struct, fields: { w: { id: 0, type: u32 } } } } } }
      rows:  { id: 3, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: string, maxlen: 8 } } }
      names: { id: 4, type: array, maxcount: 5, items: { type: string, maxlen: 8 } }
      tags:  { id: 5, type: array, maxcount: 1000, items: { type: string, maxlen: 8 } }
YAML
for dleg in dyn:true static:false; do
    dname=${dleg%%:*}
    ddyn=${dleg#*:}
    dstatic=false
    [ "$ddyn" = false ] && dstatic=true
    printf 'generic: { emit: project }\ntargets: { rust: { corelib: rs, allow_dynamic: %s } }\n' "$ddyn" > "$WORK/cfg-depth-$dname.yaml"
    rm -rf "$WORK/depth-$dname"
    ( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-depth-$dname.yaml" --lang rust --in "$WORK/depth.yaml" --out "$WORK/depth-$dname" )
    sed -i "s#\${SOFAB_RS_CORELIB}#$STD#" "$WORK/depth-$dname/Cargo.toml"
    crate_bin_name "$WORK/depth-$dname"
    grep -q 'stack: \[_Loc; 4\],' "$WORK/depth-$dname/src/message.rs" \
        || { echo "FAIL: [$dname] the decode stack must be [_Loc; 4] for a depth-3 schema"; exit 1; }
    printf 'pub mod message;\nuse message::*;\nconst STATIC: bool = %s;\n' "$dstatic" > "$WORK/depth-$dname/src/main.rs"
    one_shot_shim "$STD" >> "$WORK/depth-$dname/src/main.rs"
    sed '/^\/\/SOFAB_IMPORT$/d' "$ROOT/tests/conformance/rust/decode_stack_depth.rs" \
        >> "$WORK/depth-$dname/src/main.rs"
    ( cd "$WORK/depth-$dname" && cargo run -q ) || { echo "FAIL: [$dname] decode stack depth / wrapper growth"; exit 1; }
done
echo "==> [rs, rs-static] decode stack depth and wrapper growth OK"

# The storage half of try_decode(data, &mut out) (generator#755), measured with a
# counting allocator on the two bench schemas and their payloads: the steady state
# of a destination handed back on every decode allocates nothing (the issue
# measured 32/38 allocations per decode before), an empty message and a refusal
# allocate nothing, and every result equals a fresh decode (reuse_alloc.rs says
# what each step pins). check_reused_destination.py above proves the VALUES on
# every shape; this proves the storage is actually kept. rs-static holds heapless
# containers and must read 0 throughout.
echo "==> [rs, rs-static] a reused destination keeps its storage (generator#755)"
for rleg in "vt|corelib: rs|examples/messages/realworld/vehicle_telemetry.yaml|VehicleTelemetry|tests/bench/payload/vehicle_telemetry.json" \
            "vts|corelib: rs, allow_dynamic: false|examples/messages/realworld/vehicle_telemetry.yaml|VehicleTelemetry|tests/bench/payload/vehicle_telemetry.json" \
            "ui|corelib: rs|tests/bench/schema/unbounded_ingest.yaml|IngestBatch|tests/bench/payload/unbounded_ingest.json"; do
    IFS="|" read -r rname rcfg rschema rtype rpayload <<EOF
$rleg
EOF
    printf 'generic: { emit: project }\ntargets: { rust: { %s } }\n' "$rcfg" > "$WORK/cfg-reuse-$rname.yaml"
    rm -rf "$WORK/reusealloc-$rname"
    ( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-reuse-$rname.yaml" --lang rust --in "$ROOT/$rschema" --out "$WORK/reusealloc-$rname" )
    sed -i "s#\${SOFAB_RS_CORELIB}#$STD#" "$WORK/reusealloc-$rname/Cargo.toml"
    crate_bin_name "$WORK/reusealloc-$rname"
    printf 'pub mod message;\nuse message::*;\ntype M = %s;\n' "$rtype" > "$WORK/reusealloc-$rname/src/main.rs"
    sed '/^\/\/SOFAB_IMPORT$/d' "$ROOT/tests/conformance/rust/reuse_alloc.rs" \
        >> "$WORK/reusealloc-$rname/src/main.rs"
    ( cd "$WORK/reusealloc-$rname" && cargo run -q < "$ROOT/$rpayload" ) \
        || { echo "FAIL: [$rname] a reused destination must keep its storage"; exit 1; }
done

# CORELIB_PLAN §7.2 item 8 -- the shared file's `sequence_growth` block
# (generator#449). Not run in corelib-rs, and not out of oversight: under the
# ARCHITECTURE §8 rule only PayloadAcc moved into that library (corelib-rs#87);
# the wrapper array's placement and its growth stayed GENERATED, because there
# was no uniform shape to hoist. corelib-rs owns no wrapper-array container at
# all, so a test placed there would have to bring its own destination and would
# then be asserting its own logic. The behaviour lives in the code this repo
# emits, so the obligation does too.
#
# The cases are a delivery sequence of element ids, not a byte string: a wrapper
# array carries no count, its length is highest present id + 1, and two ports
# that grow differently emit IDENTICAL bytes -- so no vector can reach this.
#
# `rs` and `rs-static` both run it: the wrapper array in this schema is
# unbounded, so it keeps a growable Vec on either storage and is governed by the
# receiver caps, but the two storages emit different arms for it. Both no_std
# legs are capacity-bound by construction and never grow, which is exactly what
# `requires: ["dynamic_arrays"]` excludes; an unsatisfied tag means SKIP, never
# reject.
printf 'version: 1\nmessages:\n' > "$WORK/growth.yaml"
python3 "$ROOT/tests/conformance/lib/check_growth.py" --emit-schema >> "$WORK/growth.yaml"
for LEGSPEC in "rs:" "rs-static:, allow_dynamic: false"; do
    LEG=${LEGSPEC%%:*}
    echo "==> [$LEG] sequence_growth: a wrapper array grows to its highest id, and the index is the bound"
    # --cap must be the max_dyn_array_count of this config (4): the cases'
    # indices are offsets onto it, so a mismatch silently moves the boundary.
    printf 'generic: { emit: project, max_dyn_array_count: 4, max_dyn_string_len: 8, max_dyn_blob_len: 8 }\ntargets: { rust: { corelib: rs%s } }\n' "${LEGSPEC#*:}" > "$WORK/cfg-growth-$LEG.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-growth-$LEG.yaml" --lang rust \
        --in "$WORK/growth.yaml" --out "$WORK/growth-$LEG" )
    sed -i "s#\${SOFAB_RS_CORELIB}#$STD#" "$WORK/growth-$LEG/Cargo.toml"
    crate_bin_name "$WORK/growth-$LEG"
    ( cd "$WORK/growth-$LEG" && cargo build -q )
    python3 "$ROOT/tests/conformance/lib/check_growth.py" \
        "$STD/assets/test_vectors.json" "Rust" --cap 4 \
        --cwd "$WORK/growth-$LEG" -- cargo run -q --

    # A receiver cap answers LimitExceeded, a schema bound InvalidMessage (CORELIB_PLAN
    # S6.3, generator#416, #648), on both decode surfaces, on both std storages. The
    # generator#102 legs above stay beside it: they also cover over-cap-then-EOF
    # precedence, a skipped field never being capped, and the post-limit allocation
    # budget, which this table does not.
    echo "==> [$LEG] a cap is LimitExceeded, a schema bound is InvalidMessage (S6.3, generator#416)"
    printf 'version: 1\nmessages:\n' > "$WORK/refusal.yaml"
    python3 "$ROOT/tests/conformance/lib/check_refusal_category.py" --emit-schema >> "$WORK/refusal.yaml"
    python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" --emit-schema >> "$WORK/refusal.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-growth-$LEG.yaml" --lang rust \
        --in "$WORK/refusal.yaml" --out "$WORK/refusal-$LEG" )
    sed -i "s#\${SOFAB_RS_CORELIB}#$STD#" "$WORK/refusal-$LEG/Cargo.toml"
    crate_bin_name "$WORK/refusal-$LEG"
    ( cd "$WORK/refusal-$LEG" && cargo build -q )
    for surface in decode streamdecode; do
        python3 "$ROOT/tests/conformance/lib/check_refusal_category.py" "Rust [$LEG]" \
            --cwd "$WORK/refusal-$LEG" --verb "$surface" \
            --limit-pattern 'LimitExceeded' --invalid-pattern 'InvalidMsg' \
            -- cargo run -q --
    done

    echo "==> [$LEG] a refusal is terminal: asking again repeats it (generator#647)"
    python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" "Rust [$LEG]" \
        --cwd "$WORK/refusal-$LEG" --marker finish --invalid-name 'Sofab(InvalidMsg)' --limit-name 'Sofab(LimitExceeded)' \
        -- cargo run -q --
done

# max_message_size (generator#637, ARCHITECTURE §9.6): for an unbounded message the
# key is an imposed ceiling, so it must neither size the encode buffer nor refuse an
# encode. Encoded here at the default ceiling and at an explicit small one, with
# messages more than 4x above each; the budget half is the generate-time refusal.
echo "==> max_message_size: the ceiling never refuses an unbounded message (generator#637)"
mms_schema "$WORK/mms.yaml"
printf 'generic: { emit: project }\ntargets: { rust: { corelib: rs } }\n' > "$WORK/cfg-mms-default.yaml"
printf 'generic: { emit: project }\ntargets: { rust: { corelib: rs, max_message_size: 64 } }\n' > "$WORK/cfg-mms-small.yaml"
for mms in default:4096 small:64; do
    tag=${mms%%:*}; ceil=${mms#*:}
    ( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-mms-$tag.yaml" --lang rust \
        --in "$WORK/mms.yaml" --out "$WORK/mms-$tag" )
    sed -i "s#\${SOFAB_RS_CORELIB}#$STD#" "$WORK/mms-$tag/Cargo.toml"
    crate_bin_name "$WORK/mms-$tag"
    ( cd "$WORK/mms-$tag" && cargo build -q )
    check_max_size_limit rust "$ceil" "$WORK/mms-$tag/src/message.rs" 'MAX_SIZE_LIMIT: usize = @@;$'
    check_max_message_size rust "$ceil" --cwd "$WORK/mms-$tag" -- cargo run -q --
done
check_max_message_budget rust rust 'corelib: rs'

# The unbounded one-shot encode() drains a fixed scratch into a Vec (generator#653):
# the std profile on an UNBOUNDED schema, through the same driver as the bounded legs.
echo "==> [rs] stream encode, unbounded: a multi-KB message through the drain path (generator#653)"
stream_encode_schema "$WORK/stream-unbounded.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-mms-default.yaml" --lang rust \
    --in "$WORK/stream-unbounded.yaml" --out "$WORK/stream-unbounded" )
sed -i "s#\${SOFAB_RS_CORELIB}#$STD#" "$WORK/stream-unbounded/Cargo.toml"
crate_bin_name "$WORK/stream-unbounded"
( cd "$WORK/stream-unbounded" && cargo build -q )
check_stream_encode rust-unbounded --base64-bytes --cwd "$WORK/stream-unbounded" -- cargo run -q --
# The no_std profile bounds every field, so it has no unbounded encode to check:
# only the budget half, and the rejection of an unbounded field.
check_max_message_budget rust-no-std rust 'corelib: rs-no-std' --static


# corelib-rs-no-std is the genuinely #![no_std] profile. Every field is
# schema-bounded there whatever storage it uses, and allow_dynamic selects that
# storage: alloc::String/alloc::Vec instead of heapless containers, for a target
# that has an allocator. This leg exercises the alloc mode; the heapless default
# is proven below.
# Static storage on the STD corelib (allow_dynamic: false against corelib-rs):
# schema-bounded fields become heapless containers in an otherwise ordinary std
# crate. The whole matrix runs again under it, because the property that matters
# is that storage is invisible on the wire -- same schema, same bytes, same
# shared vectors, only where the bytes live differs.
#
# Deliberately fed the UNMODIFIED example, whose `somemap` carries no count: on
# this profile an unbounded field simply keeps its Vec instead of being a
# generate-time error, which is the difference from the no_std legs below and the
# reason the switch can be turned on without touching a schema.
run_variant rs-static "corelib: rs, allow_dynamic: false" "$STD"

run_variant no-std-dynamic "corelib: rs-no-std, allow_dynamic: true" "$NOSTD"

# The pure heapless profile through the same matrix. It is the DEFAULT for
# corelib: rs-no-std, and until now only its builds were checked.
run_variant no-std-static "corelib: rs-no-std" "$NOSTD"

# The fourth configuration: the no-std corelib under an ordinary std crate. It
# generates different code from every leg above (a bin crate with the std
# spellings over corelib-rs-no-std's visitor and PayloadAcc), so it runs the same
# checks. Its crate is a bin, not a #![no_std] lib, so the lib checks below do not
# apply to it; the bounded-schema skips (label prefix no-std-) do.
run_variant no-std-std "corelib: rs-no-std, no_std: false" "$NOSTD"

# The same four heapless-holding legs over heapless 0.8 (generator#727), the
# opt-in for compilers older than heapless 0.9 supports. The
# option changes the generated Cargo.toml only -- the crate's heapless
# dependency and the corelib feature carrying the matching SeqVec impl -- but a
# heapless::Vec of 0.9 is a different type with a different API underneath, so
# every leg that stores one runs the whole matrix again rather than a build.
# `rs` is not here: with dynamic storage it holds no heapless at all.
HL08='heapless: "0.8"'
run_variant rs-static-hl08 "corelib: rs, allow_dynamic: false, $HL08" "$STD"
run_variant no-std-dynamic-hl08 "corelib: rs-no-std, allow_dynamic: true, $HL08" "$NOSTD"
run_variant no-std-static-hl08 "corelib: rs-no-std, $HL08" "$NOSTD"
run_variant no-std-std-hl08 "corelib: rs-no-std, no_std: false, $HL08" "$NOSTD"

# The point of the no_std profile is a crate that builds as #![no_std] and
# heap-free. A bin cannot be no_std on a hosted target, so prove it on the lib
# target: `cargo build --lib --no-default-features` drops serde/std and compiles
# the pure heapless (+ optional alloc) crate. Exercise BOTH allow_dynamic configs,
# mirroring the c-cpp bounded-vs-allow_dynamic split.
# The crate shapes are checked first; the builds follow, all in one loop.

# (a) allow_dynamic: true — every variable-length field is an alloc container, so
# the crate pulls `extern crate alloc` yet must still compile as #![no_std].
# Deliberately inspects the crate run_variant built for the dynamic leg -- the
# assertion is about THAT leg's output, so borrowing it is the point here.
grep -q 'extern crate alloc' "$WORK/ex-no-std-dynamic/src/lib.rs" || { echo "FAIL: allow_dynamic crate should pull extern crate alloc"; exit 1; }

# (b) allow_dynamic: false (default) — a fully bounded schema must lower to pure
# heapless with NO allocator at all (no `extern crate alloc`), and an unbounded
# field must instead be a hard generation error.
printf 'generic: { emit: project }\ntargets: { rust: { corelib: rs-no-std } }\n' > "$WORK/cfg-no-std-static.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-no-std-static.yaml" --lang rust --in "$WORK/conf.yaml" --out "$WORK/no-std-static" )
if grep -q 'extern crate alloc' "$WORK/no-std-static/src/lib.rs"; then echo "FAIL: no-std-static crate must not pull alloc"; exit 1; fi
sed -i "s#\${SOFAB_RS_CORELIB}#$NOSTD#" "$WORK/no-std-static/Cargo.toml"
crate_bin_name "$WORK/no-std-static"

# The heapless 0.9 firmware shapes have to be heap-free in the same way.
if grep -q 'extern crate alloc' "$WORK/ex-no-std-static-hl08/src/lib.rs"; then echo "FAIL: no-std-static-hl08 crate must not pull alloc"; exit 1; fi
grep -q 'extern crate alloc' "$WORK/ex-no-std-dynamic-hl08/src/lib.rs" || { echo "FAIL: no-std-dynamic-hl08 crate should pull extern crate alloc"; exit 1; }

# Building the no-std-static crate is not the same as running it. The heapless profile
# has its own `acc` -- the buffer that reassembles a string/blob split across
# feed chunks is a fixed-capacity heapless::Vec here, a distinct path from the
# alloc leg's growable Vec. That run follows further down.
#
# A hosted `--no-default-features` build proves less than it looks: std is still
# in the sysroot, so a dependency that quietly links std (or a serde impl that
# only exists under serde's `std`) compiles there anyway. Every firmware lib leg
# -- static and dynamic storage, over both heapless majors -- is therefore built
# on the host AND for a real no_std target (thumbv6m-none-eabi: no std, no
# atomics CAS), each without and with `--features serde`. `serde` without `std`
# is a declared combination a bare-metal consumer asks for (the derives, no
# std); one that is never built breaks silently -- which is how an allow_dynamic
# crate shipped without serde's alloc impls (generator#729). The target is
# required, not optional: a missing one fails the run rather than skipping the
# only builds that can tell.
NOSTD_TARGET=thumbv6m-none-eabi
rustup target list --installed 2>/dev/null | grep -qx "$NOSTD_TARGET" || {
    echo "FAIL: rust target $NOSTD_TARGET is not installed (rustup target add $NOSTD_TARGET); the no_std lib builds need it"; exit 1; }
echo "==> no_std libs build as real no_std ($NOSTD_TARGET) and on the host, with and without serde"
for LIBDIR in ex-no-std-dynamic ex-no-std-static ex-no-std-dynamic-hl08 ex-no-std-static-hl08 no-std-static; do
    for FEATS in "" "--features serde"; do
        # shellcheck disable=SC2086 # FEATS is deliberately word-split
        ( cd "$WORK/$LIBDIR" && cargo build -q --lib --no-default-features $FEATS ) \
            || { echo "FAIL: [$LIBDIR] host lib build --no-default-features $FEATS"; exit 1; }
        # shellcheck disable=SC2086
        ( cd "$WORK/$LIBDIR" && cargo build -q --lib --no-default-features $FEATS --target "$NOSTD_TARGET" ) \
            || { echo "FAIL: [$LIBDIR] $NOSTD_TARGET lib build --no-default-features $FEATS"; exit 1; }
    done
    echo "==> [$LIBDIR] lib builds: host + $NOSTD_TARGET, with and without serde"
done

# The generated crate emits sofab::require!(...) to fail the build when the
# corelib was compiled without a wire feature the schema needs. A guard that
# never fires in a test is a guard nobody has verified, so every one of the five
# features corelib-rs-no-std gates gets stripped in turn and the build has to
# fail with that feature named. This mirrors what tests/conformance/c/run.sh
# already does for corelib-c-cpp's SOFAB_DISABLE_*_SUPPORT macros, where all five
# are exercised; before this, rust checked exactly one of them.
#
# Each case names the features that REMAIN, rather than the one to delete: the
# list is order-sensitive to a sed, and `fixlen` cannot be removed on its own
# because `fp64 = ["fixlen"]` pulls it straight back in (which is how this check
# was wrong on its first attempt) -- so the fixlen case drops fp64 with it.
#
# cargo check, not build: require!() is a compile-time assertion, so type-checking
# is enough to trip it and there is no reason to pay for codegen five times.
echo "==> the capability guard fires for every gated corelib wire feature"
cp "$WORK/no-std-static/Cargo.toml" "$WORK/no-std-static/Cargo.toml.bak"
guard_case() {  # missing-feature  "remaining features, comma-separated and quoted"
    missing=$1; remain=$2
    cp "$WORK/no-std-static/Cargo.toml.bak" "$WORK/no-std-static/Cargo.toml"
    # Only the five wire features are rewritten; the container feature that
    # follows them (`heapless09`, the sofab::seq SeqVec impl) stays as generated.
    sed -i "s/features = \[\"array\", \"fixlen\", \"fp64\", \"sequence\", \"value64\", \"heapless09\"\]/features = [$remain, \"heapless09\"]/" \
        "$WORK/no-std-static/Cargo.toml"
    grep -q "features = \[$remain, \"heapless09\"\]" "$WORK/no-std-static/Cargo.toml" || {
        echo "FAIL: [$missing] could not rewrite the feature list -- the generated form changed"
        mv "$WORK/no-std-static/Cargo.toml.bak" "$WORK/no-std-static/Cargo.toml"; exit 1
    }
    if ( cd "$WORK/no-std-static" && cargo check -q --lib --no-default-features 2>"$WORK/guard.err" ); then
        echo "FAIL: building without the corelib's \`$missing\` feature must not succeed"
        mv "$WORK/no-std-static/Cargo.toml.bak" "$WORK/no-std-static/Cargo.toml"; exit 1
    fi
    # The corelib does not word every one of these the same way -- `value64` says
    # "requires the 64-bit value width (the default `value64` feature is disabled)"
    # where the others say "requires the `array` feature". Both name the feature in
    # backticks and both carry the sofab: prefix, so match on that pair rather than
    # on one phrasing.
    grep -q "sofab:.*\`$missing\`" "$WORK/guard.err" || {
        echo "FAIL: [$missing] build failed, but not with the require!() capability message:"
        head -20 "$WORK/guard.err"
        mv "$WORK/no-std-static/Cargo.toml.bak" "$WORK/no-std-static/Cargo.toml"; exit 1
    }
    echo "   [$missing] guard fired"
}
guard_case array    '"fixlen", "fp64", "sequence", "value64"'
guard_case fp64     '"array", "fixlen", "sequence", "value64"'
guard_case sequence '"array", "fixlen", "fp64", "value64"'
guard_case value64  '"array", "fixlen", "fp64", "sequence"'
guard_case fixlen   '"array", "sequence", "value64"'
mv "$WORK/no-std-static/Cargo.toml.bak" "$WORK/no-std-static/Cargo.toml"
echo "==> all five capability guards fired as expected"

echo "==> [no-std-static] streaming behaviour"
# Same check file rs-static runs above, with the lib-crate import: the file is
# shared across storage-equal/shape-different legs, so it carries //SOFAB_IMPORT
# rather than a hardcoded `use`.
printf 'use sofabuffers_generated::*;\n' > "$WORK/no-std-static/src/main.rs"
one_shot_shim "$NOSTD" >> "$WORK/no-std-static/src/main.rs"
sed '/^\/\/SOFAB_IMPORT$/d' "$ROOT/tests/conformance/rust/streaming_check_nostd.rs" \
    >> "$WORK/no-std-static/src/main.rs"
( cd "$WORK/no-std-static" && cargo run -q --features std )

# The footprint half of the skipped-blob rule, and the half that is a hard
# failure rather than a measurement. corelib-rs-no-std's PayloadAcc is a FIXED
# arena sized from the schema's largest bounded payload, and `feed` answers
# Err(Argument) the moment `total` exceeds it. So while the blob callback fed
# every delivered payload into that arena before resolving a destination, a blob
# at an id the schema does not declare was not merely copied for nothing --
# anything larger than the arena failed the WHOLE DECODE with BufferFull. A sender
# adding a field this receiver has not been rebuilt for is the ordinary
# forward-compatibility case MESSAGE_SPEC §7.3 exists to make safe, and on this
# profile it was a denial of service in one field (CORELIB_PLAN §6.7.2).
#
# Its own tiny crate: the arena has to be SMALL for the row to mean anything, and
# it is sized from the schema -- conf.yaml's maxlen 4096 would swallow the test.
echo "==> [no-std-static] a §7.3-skipped blob larger than the fixed accumulator still decodes"
printf 'version: 1\nmessages:\n  sb: { payload: { b: { id: 0, type: blob, maxlen: 8 }, s: { id: 1, type: string, maxlen: 8 } } }\n' > "$WORK/sb.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-no-std-static.yaml" --lang rust --in "$WORK/sb.yaml" --out "$WORK/skipnostd" )
sed -i "s#\${SOFAB_RS_CORELIB}#$NOSTD#" "$WORK/skipnostd/Cargo.toml"
crate_bin_name "$WORK/skipnostd"
printf 'use sofabuffers_generated::*;\n' > "$WORK/skipnostd/src/main.rs"
sed '/^\/\/SOFAB_IMPORT$/d' "$ROOT/tests/conformance/rust/skipped_blob_nostd.rs" \
    >> "$WORK/skipnostd/src/main.rs"
( cd "$WORK/skipnostd" && cargo run -q --features std ) \
    || { echo "FAIL: a skipped blob must not be fed to the fixed accumulator"; exit 1; }

# An unbounded field is rejected under no_std in BOTH storage modes: allow_dynamic
# chooses the container, never whether a bound is needed, so one schema stays
# valid for every no_std target.
printf 'version: 1\nmessages:\n  m: { payload: { s: { id: 0, type: string } } }\n' > "$WORK/unbounded.yaml"
# Own configs, under names no other step writes. run_variant creates
# cfg-<label>.yaml as a side effect of building its leg; reusing one of those
# here would make this step depend on which legs ran, and in what order.
printf 'targets: { rust: { corelib: rs-no-std } }\n' > "$WORK/reject-static.yaml"
printf 'targets: { rust: { corelib: rs-no-std, allow_dynamic: true } }\n' > "$WORK/reject-dynamic.yaml"
for c in reject-static reject-dynamic; do
    if ( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/$c.yaml" --lang rust --in "$WORK/unbounded.yaml" --out "$WORK/unbounded-$c" 2>/dev/null ); then
        echo "FAIL: unbounded field under no_std ($c) should error"; exit 1
    fi
done
echo "==> unbounded field is rejected in both storage modes"

# The point of this one is the SMALLEST build the generator can produce, so it
# uses the static profile: no allocator. It previously borrowed the dynamic leg's
# config, which pulls alloc in -- the opposite of what a minimal-footprint check
# wants.
#
# It is NOT a feature-subset check, and it used to claim to be one (generator#659):
# the generator always provisions all five wire features (`capabilities`, because a
# S7.3 skip of an unknown field needs every wire type the corelib can read), so even
# a varint-only schema requests the full set. A narrow feature set therefore exists
# only in the guard_case rewrites above, and nothing with one is ever built or run;
# the C and C++ suites, where SOFAB_DISABLE_* is a user switch, run theirs. What
# this proves is that a varint-only crate builds heap-free, and the feature list is
# asserted as generated so the day the generator narrows it, this leg says so.
echo "==> no-std minimal build: a varint-only schema builds heap-free with the full feature set"
printf 'version: 1\nmessages:\n  tiny: { payload: { a: { id: 0, type: i32 }, b: { id: 1, type: u16 }, c: { id: 2, type: boolean } } }\n' > "$WORK/tiny.yaml"
printf 'generic: { emit: project }\ntargets: { rust: { corelib: rs-no-std } }\n' > "$WORK/cfg-tiny.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/cfg-tiny.yaml" --lang rust --in "$WORK/tiny.yaml" --out "$WORK/tiny" )
FEATS=$(sed -n 's/^sofab = .*features = \[\(.*\)\].*/\1/p' "$WORK/tiny/Cargo.toml")
[ "$FEATS" = '"array", "fixlen", "fp64", "sequence", "value64", "heapless09"' ] || {
    echo "FAIL: the varint-only crate's feature list is no longer the full set + heapless09: [$FEATS]"
    echo "      If the generator now narrows it, run that subset like the C suite does (generator#659)."
    exit 1
}
grep -q 'default-features = false' "$WORK/tiny/Cargo.toml" || { echo "FAIL: the no_std crate must not take the corelib's default features"; exit 1; }
if grep '^sofab = ' "$WORK/tiny/Cargo.toml" | grep -q '"alloc"\|"std"'; then echo "FAIL: the static varint-only crate must not enable the corelib's alloc or std"; exit 1; fi
sed -i "s#\${SOFAB_RS_CORELIB}#$NOSTD#" "$WORK/tiny/Cargo.toml"
crate_bin_name "$WORK/tiny"
( cd "$WORK/tiny" && cargo build -q )
echo "==> minimal no-std footprint build OK"

# The configs the legs above used OUTSIDE run_variant -- decode limits, the
# depth bound, the minimal no-std crate -- change what is emitted, so the format
# pass has to reach those shapes too. Same rule as in run_variant: a tree of its
# own, generated with the pass, checked once.
echo "==> gate 10: the remaining configs"
for LEG in rs rs-static; do
    L=$WORK/legs/$LEG
    format_gen rust "$WORK/fmt-cfg/lim-$LEG" --config "$L/cfg-lim.yaml" --in "$L/dyn.yaml"
    format_gen rust "$WORK/fmt-cfg/nolim-$LEG" --config "$L/cfg-nolim.yaml" --in "$L/dyn.yaml"
    format_gen rust "$WORK/fmt-cfg/overalloc-$LEG" --config "$L/cfg-nolim.yaml" --in "$L/bndarr.yaml"
    format_gen rust "$WORK/fmt-cfg/postlim-$LEG" --config "$L/cfg-lim-wide.yaml" --in "$L/postlim.yaml"
done
# bigarr.yaml exists on the rs leg only (the 16 MB inline array cannot run on rs-static).
format_gen rust "$WORK/fmt-cfg/bigalloc" --config "$WORK/legs/rs/cfg-nolim.yaml" --in "$WORK/legs/rs/bigarr.yaml"
format_gen rust "$WORK/fmt-cfg/overalloc-nsdyn" --config "$WORK/legs/rs/cfg-nsdyn-alloc.yaml" --in "$WORK/legs/rs/bndarr.yaml"
format_gen rust "$WORK/fmt-cfg/no-std-static" --config "$WORK/cfg-no-std-static.yaml" --in "$WORK/conf.yaml"
format_gen rust "$WORK/fmt-cfg/skipnostd" --config "$WORK/cfg-no-std-static.yaml" --in "$WORK/sb.yaml"
format_gen rust "$WORK/fmt-cfg/tiny" --config "$WORK/cfg-tiny.yaml" --in "$WORK/tiny.yaml"
for dname in dyn static; do
    format_gen rust "$WORK/fmt-cfg/depth-$dname" --config "$WORK/cfg-depth-$dname.yaml" --in "$WORK/depth.yaml"
done
check_format rust "$WORK/fmt-cfg"

# Every backend test, against the real corelib, with no unexplained skip: the
# test that drives rustfmt for real lives there, and the hermetic job installs
# no rustfmt, so this is where it runs (tests/conformance/lib/backend_tests.sh).
# On a box without rustfmt it may skip, naming it, and nothing else may.
run_backend_tests generators/rust SOFAB_RS_CORELIB "$NOSTD" "$RUSTFMT_ABSENT"

# Every generated crate must have gone through crate_bin_name. One that did not
# still carries the default identity, and out of the shared target/ it links
# another crate's artifacts -- which only surfaces as a compile error when the
# two schemas happen to differ in shape (it showed up as "cannot find type Vecu"
# while this was being written). Between similar schemas it would be a GREEN run
# on the wrong binary, so a forgotten call has to fail loudly instead.
# `fmt-*` is excluded: those are gate 10's own trees, which are formatted and
# checked but never built, so they share no target/ with anything and need no
# identity of their own.
stale=$(grep -rl '^name = "sofabuffers-generated"$' "$WORK" --include=Cargo.toml \
    --exclude-dir='fmt-*' 2>/dev/null || true)
if [ -n "$stale" ]; then
    echo "FAIL: generated crates never got a unique identity (missing crate_bin_name):"
    echo "$stale"
    exit 1
fi
echo "==> every generated crate has a unique identity"

echo "PASS"
