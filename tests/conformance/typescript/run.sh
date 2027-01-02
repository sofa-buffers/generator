#!/usr/bin/env sh
# Reproducible TypeScript conformance harness: build corelib-ts, generate ->
# typecheck -> round-trip -> byte-exact shared-vector conformance.
#
# Usage: tests/conformance/typescript/run.sh [path-to-corelib-ts]   (or set $SOFAB_TS_CORELIB)
# Requires: go, node, npm, git.
set -eu

# Corelib checkout + ref pinning (docs/CI.md).
. "$(dirname "$0")/../lib/corelib.sh"
# Shared MAX_SIZE fill check (ARCHITECTURE §9.6).
. "$(dirname "$0")/../lib/maxsize_fill.sh"
. "$(dirname "$0")/../lib/max_message_size.sh"
. "$(dirname "$0")/../lib/stream_encode.sh"
# The header_limits / invalid_utf8 side tables (generator#651).
. "$(dirname "$0")/../lib/tables.sh"
# Every corpus + realworld message, round-tripped (generator#655).
. "$(dirname "$0")/../lib/corpus_roundtrip.sh"
# Shared canonical-formatter check (ARCHITECTURE §12 gate 10). Also what keeps
# this suite honest on a box without prettier.
. "$(dirname "$0")/../lib/check_format.sh"
# Runs the backend's Go test package unfiltered against the real toolchain.
. "$(dirname "$0")/../lib/backend_tests.sh"

ROOT=$(cd "$(dirname "$0")/../../.." && pwd)
CORELIB="${1:-${SOFAB_TS_CORELIB:-}}"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

if [ -z "$CORELIB" ]; then
    echo "==> cloning + building corelib-ts"
    clone_corelib corelib-ts "$WORK/corelib"
    ( cd "$WORK/corelib" && npm install >/dev/null 2>&1 && npm run build >/dev/null 2>&1 )
    CORELIB="$WORK/corelib"
fi
log_corelib corelib-ts "$CORELIB"
log_vectors corelib-ts "$CORELIB"
[ -f "$CORELIB/dist/index.js" ] || { echo "FAIL: corelib-ts not built (no dist/)"; exit 1; }

# The formatter generated TypeScript is held to (ARCHITECTURE §12 gate 10).
# prettier's output changes between releases, so the version is pinned here and
# the lang-typescript job installs that one.
PRETTIER_VERSION=3.9.8
PRETTIER="${SOFAB_PRETTIER:-prettier}"
# Non-empty only on a box without prettier: it is what the format gate and the
# backend-test runner below key their skip off.
PRETTIER_ABSENT=""
_prettier_have=$("$PRETTIER" --version 2>/dev/null || true)
if [ -z "$_prettier_have" ]; then
    # prettier is NOT part of the TypeScript toolchain -- having node, npm and
    # tsc says nothing about having it -- and this suite must be runnable on a
    # box with none of the external formatters. Nothing is refused here: the
    # generations below switch to --format=off, check_format and the
    # prettier-gated backend tests print the loud skip banner, and everything
    # else still runs. SOFAB_FORMAT_STRICT=1 turns those skips into failures;
    # the lang-typescript job installs prettier and sets it, so nothing is
    # optional there.
    PRETTIER_ABSENT=prettier
elif [ "$_prettier_have" != "$PRETTIER_VERSION" ]; then
    # Installed, but not the pinned one. prettier's layout moves between
    # releases, so another version answers another question -- but refusing to
    # run at all would make a developer who happens to have SOME prettier (a
    # common thing in a JavaScript toolbox) worse off than one who has none,
    # who still gets the whole suite minus the format gate. So this is treated
    # exactly like an absent tool: the gate skips, loudly and naming the version
    # wanted, and everything else runs. SOFAB_FORMAT_STRICT=1 makes it a failure
    # again, and the lang-typescript job, which installs the pin, sets it.
    skip_without_tool "prettier $PRETTIER_VERSION (this box has $_prettier_have)" \
        "generated TypeScript against prettier $PRETTIER_VERSION (gate 10) -- npm install -g prettier@$PRETTIER_VERSION, or point SOFAB_PRETTIER at that binary"
    format_unavailable typescript "prettier $PRETTIER_VERSION (this box has $_prettier_have)"
    PRETTIER_ABSENT=prettier
    PRETTIER=""
else
    # sofabgen resolves `prettier` off PATH and the gate at the end checks the
    # result with $PRETTIER. Since prettier's formatting changes between
    # releases, the two have to be the SAME binary: put $PRETTIER's directory
    # first rather than trust that whatever `prettier` resolves to elsewhere
    # happens to be the pinned one.
    PRETTIER=$(command -v "$PRETTIER")
    PATH="$(dirname "$PRETTIER"):$PATH"
    export PATH PRETTIER
fi

# Every generation below is --format=off: the bytes a user receives from
# `sofabgen` by default are the emitters' own, and those are the bytes this
# suite typechecks, builds and round-trips. The FORMATTED tree is a separate
# artifact -- what the user gets when they ask for the convenience pass -- and
# gate 10 at the end generates and checks it on its own
# (tests/conformance/lib/check_format.sh).

# Every typecheck of generated code runs under the checks a strict consumer
# turns on (ARCHITECTURE §12 gate 9). tsc has no warning class: these make the
# unused-name and control-flow findings errors, on top of the emitted tsconfig's
# `strict`. They go on the command line, not into the emitted tsconfig, so a
# user's project keeps the tsconfig it was given. Every `tsc` below uses it.
TSC_STRICT="--noUnusedLocals --noUnusedParameters --noImplicitReturns --noFallthroughCasesInSwitch"
# tsc_strict DIR -- typecheck one generated project under $TSC_STRICT and record
# it, so the sweep at the end of the run checks only what no leg checked.
tsc_strict() {
    ( cd "$1" && npx tsc --noEmit $TSC_STRICT ) \
        || { echo "FAIL: tsc $TSC_STRICT in ${1#"$WORK"/}"; exit 1; }
    printf '%s\n' "$1" >> "$WORK/tsc-checked"
}

# Conformance def: one single-field message per scalar op.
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
    "$CORELIB/assets/test_vectors.json" >> "$WORK/conf.yaml"
# The NaN messages, printed by the driver that asserts against them.
python3 "$ROOT/tests/conformance/lib/check_nan.py" --emit-schema >> "$WORK/conf.yaml"
cat > "$WORK/cfg.yaml" <<'YAML'
generic: { emit: project }
targets: { typescript: {} }
YAML

# gen <def> <outdir> [config]  — config defaults to the shared $WORK/cfg.yaml.
# The int64-mode loop MUST pass its own config: without it every mode project is
# generated with the default (bigint) and the mode comparison is vacuous.
gen() { ( cd "$ROOT" && go run ./cmd/sofabgen --config "${3:-$WORK/cfg.yaml}" --format=off --lang typescript --in "$1" --out "$2" ); }

# $TH runs the generated harness.ts of the project it is started in. The suite
# starts a harness several hundred times (a shared driver spawns one process per
# case and verb), and `npx tsx` pays ~0.35 s of npx resolution and on-the-fly
# transpiling on every start; plain `node` on a bundle pays ~0.08 s. So the
# project is bundled once with the esbuild tsx already installs, and bundled
# again whenever any .ts in it is newer than the bundle -- a project a leg
# regenerates or patches never runs stale code. Nothing is lost: tsx never
# typechecked either, that is tsc_strict's job.
#
# The bundle is written to a private file and renamed into place. Drivers start
# the harness from a thread pool (check_declared_width_kinds.py runs 8 at once),
# so on a fresh project several starts bundle concurrently; esbuild truncates its
# outfile before writing it, and a start that found harness.mjs already there ran
# `node` on that EMPTY file -- an empty module, exit 0, nothing printed
# (generator#733). A rename is atomic: every `node` opens a complete bundle.
TH="$WORK/th"
cat > "$TH" <<'SH'
#!/bin/sh
if [ ! -f harness.mjs ] || [ -n "$(find . -maxdepth 1 -name '*.ts' -newer harness.mjs)" ]; then
    tmp=".harness.$$.mjs"
    npx --no esbuild harness.ts --bundle --platform=node --format=esm \
        --outfile="$tmp" --log-level=warning || { rm -f "$tmp"; exit 1; }
    mv -f "$tmp" harness.mjs || exit 1
fi
exec node harness.mjs "$@"
SH
chmod +x "$TH"

# Instantiate the differential decode harness into a generated project. Defined
# here rather than beside its first heavy use: the int64 legs above the streaming
# section reach for it too.
mk_stream_check() { # mk_stream_check <projdir> <import-line> <body>
    sed -e "s|//SOFAB_IMPORT|$2|" -e "s|//SOFAB_BODY|$3|" \
        "$ROOT/tests/conformance/typescript/stream_check.ts" > "$1/stream_check.ts"
}

setup() {
    node -e "const p=require('$1/package.json');p.dependencies['@sofa-buffers/corelib']='file:$CORELIB';require('fs').writeFileSync('$1/package.json',JSON.stringify(p))"
    # Retry once; surface the output on a second failure (npm can be flaky).
    ( cd "$1" && npm install --no-audit --no-fund --silent ) \
        || ( cd "$1" && npm install --no-audit --no-fund )
}

# Everything that is MODE-SENSITIVE runs once per `int64` mode (ARCHITECTURE §12:
# a config variant that generates different code runs the same checks). The mode
# changes the generated API and the decode destination of every u64/i64 position
# -- bigint, Long, number -- so a leg on the default build speaks for neither of
# the others. Mode-sensitive means: the schema the leg generates contains a
# 64-bit field (example.yaml, the conformance schema, maxsize_fill, dyn.yaml) or
# the leg reads that generated code's output.
#
# Not run per mode, because their schema holds no 64-bit field and the generated
# projects are byte-identical in every mode (checked by diffing the three trees):
# check_repeated_id, check_defaults, check_growth, check_declared_width_kinds,
# check_skip_before_bound, names.yaml, reserved.yaml, wrap.yaml (strings only) and
# the nested_rows streaming legs. A 64-bit field added to one of those schemas
# makes its leg mode-sensitive: move it in here.
#
# `number` holds a 64-bit scalar in a double, documented lossy above 2^53
# (docs/generator/typescript.md). Where a leg's fixture carries such a value the
# `number` run uses a safe one and says so at that leg ("2^53").
#
# The project directories of the default run keep the names every later leg uses
# ($WORK/ex, $WORK/conf, ...); the other modes generate under $WORK/v-<mode>/.
for mode in bigint long number; do
    cat > "$WORK/cfg_$mode.yaml" <<YAML
generic: { emit: project }
targets: { typescript: { int64: $mode } }
YAML
done

run_variant() { # run_variant <bigint|long|number>
    mode=$1
    VL="int64: $mode"
    if [ "$mode" = bigint ]; then
        VW="$WORK"; VCFG="$WORK/cfg.yaml"; VT='{}'; SAFE=""
    else
        VW="$WORK/v-$mode"; VCFG="$WORK/cfg_$mode.yaml"; VT="{ int64: $mode }"; SAFE=""
        mkdir -p "$VW"
        # 2^53: see the legs that test $SAFE below; only `number` is lossy.
        if [ "$mode" = number ]; then SAFE=--int64-safe; fi
    fi
    echo "==> [$VL] generating example + conformance projects"
    gen "$ROOT/examples/messages/example.yaml" "$VW/ex" "$VCFG"
    gen "$WORK/conf.yaml" "$VW/conf" "$VCFG"
    if [ "$mode" = bigint ]; then
        setup "$VW/ex"
        setup "$VW/conf"
    else
        # One npm install serves every mode: package.json does not depend on it.
        ln -s "$WORK/ex/node_modules" "$VW/ex/node_modules"
        ln -s "$WORK/ex/node_modules" "$VW/conf/node_modules"
    fi


echo "==> [$VL] typecheck generated code"
tsc_strict "$VW/ex"

# JSON.parse is the harness's front door and a JS number is a double, so an
# integer above 2^53 in the shared fill input would arrive ROUNDED — u64 max
# reads back as 2^64, which the encoder rightly refuses as out of range. Quote
# those so the generated fromJSON takes its bigint path, the same spelling the
# example round-trip above already uses for u64. Nothing else about the input
# changes, so every field is still filled to its declared bound.
quote_big_ints() {
    python3 -c 'import re,sys; sys.stdout.write(re.sub(r"-?\d+(?![\d.eE\"])", lambda m: "\"%s\"" % m.group(0) if abs(int(m.group(0))) > 2**53 else m.group(0), sys.stdin.read()))'
}
echo "==> [$VL] JSON encode -> decode round-trip"
# someblobarray is here for the OWNERSHIP legs of stream_check.ts, which run on
# this subject: a Uint8Array is the only TypeScript destination that can alias
# the buffer it was decoded from, and a blob ARRAY reaches that destination
# through the wrapper-sequence collector rather than the scalar arm. Left at its
# default the example subject carried no blob array at all, so only nested_rows
# exercised the kind.
IN='{"someu8":200,"someu16":4242,"someu32":3000000,"someu64":18446744073709551614,"somei8":-42,"somei16":31000,"somei32":123456789,"somei64":-9223372036854775807,"somefp32":1.5,"somefp64":-2.5,"somebool":false,"somestring":"round trip","someblob":[1,2,3,4],"someenum":33,"somebitfield":1,"someuintarray":[9,8,7,6],"someintarray":[-1,-2,-3,-4,-5],"somefloatarray":[0.5,0.25,-0.75],"somestringarray":["a","bb","ccc"],"someblobarray":[[1],[2,3]],"somestruct":{"nestedint":12,"nestedstring":"deep","nestedstruct":{"deepint":99}},"someunion":{"option1":4242},"somestructwitharray":{"label":"lbl","values":[9,9,9,9]},"somestructarray":[{"x":1,"y":2},{"x":-3,"y":-4}],"somematrix":[[1,2,3,4],[5,6,7,8]],"someunionarray":[{"asint":7},{"asint":-8}],"someenumarray":[1,0,2,1],"someboolarray":[false,false,true],"somebitfieldarray":[1,2,3],"somemap":[{"key":"k","value":5}]}'
# Above 2^53 the 64-bit scalars go in quoted. Under `number` they are lossy by
# design, so that variant keeps values it can hold.
U64=18446744073709551614
if [ "$mode" = number ]; then
    U64=1234567890123456
    IN=$(printf '%s' "$IN" | sed -e 's/18446744073709551614/1234567890123456/' -e 's/-9223372036854775807/-1234567890123456/')
fi
IN=$(printf '%s' "$IN" | quote_big_ints)
OUT=$(cd "$VW/ex" && printf '%s' "$IN" | "$TH" encode myfirstmessage | "$TH" decode myfirstmessage)
echo "$OUT" | grep -q "\"someu64\":\"$U64\"" || { echo "FAIL: u64 round-trip"; exit 1; }
echo "$OUT" | grep -q '"deepint":99' || { echo "FAIL: nested struct round-trip"; exit 1; }
echo "==> [$VL] round-trip OK"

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
OUT2=$(cd "$VW/ex" && printf '%s' "$FULL" | "$TH" encode myfirstmessage | "$TH" decode myfirstmessage)
python3 "$ROOT/tests/conformance/lib/json_equal.py" "$FULL" "$OUT2" \
    --label "TypeScript: the whole message round-trips to itself" || exit 1
echo "==> [$VL] full-message round-trip OK ($(python3 -c "import json,sys;print(len(json.loads(sys.argv[1])))" "$FULL") fields compared as data)"
# Every field must sit OFF its schema default, or the round trip above compares
# a default with itself and cannot tell a working decode from a broken one.
BASE=$(cd "$VW/ex" && printf '%s' '{}' | "$TH" encode myfirstmessage | "$TH" decode myfirstmessage)
python3 "$ROOT/tests/conformance/lib/check_nondefault.py" "$BASE" "$FULL" \
    --label "typescript: round-trip fixture" || exit 1
echo "==> [$VL] round-trip fixture OK (no field sits on its schema default)"

# Decode into a REUSED destination on example.yaml, through both surfaces that
# take one: the Decoder's `out` (generator#754) and tryDecode(bytes, out), which
# also writes over the storage the destination holds (generator#760). Every
# fixture -- the full one above, two sparse ones and the empty payload -- is
# decoded into a destination already holding every other one, and once more with
# each malformed tail. The driver's own schema is the leg further down; this one
# holds the reset to the corpus message.
for verb in reusedecode trydecodeinto; do
    python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" "typescript $VL: example.yaml ($verb)" \
        --verb "$verb" --msg myfirstmessage --cwd "$VW/ex" \
        --fixture "full=$FULL" \
        --fixture 'short={"someu8":9,"someuintarray":[5],"somestringarray":["z"],"somestructarray":[{"x":0,"y":0},{"x":5,"y":0}],"somematrix":[[],[3]],"someunion":{"option3":{"unionstructint":4,"unionstructbool":true}},"someboolarray":[true],"somestruct":{"nestedint":1}}' \
        --fixture 'other={"somestring":"s","someblob":[],"someintarray":[],"someunion":{"option2":"two"},"someunionarray":[{"asstring":"q"}],"somemap":[{"key":"k","value":0}],"somestructwitharray":{"values":[]}}' \
        -- "$TH" || exit 1
done

# The two encode-buffer arms (CORELIB_PLAN §5.1). The caller owns the output
# buffer: generated code allocates it and the corelib neither grows nor
# reallocates it. Which shape applies is a property of the SCHEMA, and
# example.yaml is unbounded — every leg above already drives the scratch+sink arm
# — so without this schema the BOUNDED arm is never executed at all.
#
# The fill message pins the size from both sides: filling every field to its
# declared bound must encode to exactly MAX_SIZE bytes, so the buffer can be
# neither short (a legal message would not fit) nor slack (RAM paid for nothing).
echo "==> [$VL] bounded encode buffer is exactly MAX_SIZE (ARCHITECTURE §9.6)"
gen "$ROOT/tests/conformance/lib/maxsize_fill.yaml" "$VW/fill" "$VCFG"
ln -s "$WORK/ex/node_modules" "$VW/fill/node_modules"
tsc_strict "$VW/fill"
check_maxsize_constant typescript "$VW/fill/message.ts" \
    "static readonly MAX_SIZE = $SOFAB_MAXSIZE_FILL_BYTES;\$"
fill_encode() { quote_big_ints | ( cd "$VW/fill" && "$TH" encode fill ); }
FILLJSON="$ROOT/tests/conformance/lib/maxsize_fill.json"
if [ "$mode" = number ]; then
    # 2^53: a `number` SCALAR cannot hold the widest u64/i64/bitfield values this
    # fixture is built from (documented lossy above 2^53; the arrays stay Long[]
    # and keep theirs). Under `number` the byte-exact MAX_SIZE count and the frozen
    # hex are therefore NOT asserted -- both depend on those ten-byte varints.
    # Instead the four 64-bit scalars drop to +-(2^53-1) and the encode must (a) fit
    # the exactly-sized buffer and (b) emit the very bytes the bigint build emits
    # for the same input. Every other field is still filled to its declared bound.
    FILLJSON="$WORK/maxsize_fill_number.json"
    python3 - "$ROOT/tests/conformance/lib/maxsize_fill.json" > "$FILLJSON" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
safe = 2**53 - 1
d["f_u64"], d["f_i64"], d["f_bitfield"] = safe, -safe, safe
d["f_union"]["u_pt"]["p_i64"] = -safe
print(json.dumps(d))
PY
    fill_encode < "$FILLJSON" > "$WORK/fill_number.bin" \
        || { echo "FAIL: [$VL] the safe-integer fill must fit MAX_SIZE"; exit 1; }
    ( cd "$WORK/fill" && quote_big_ints < "$FILLJSON" | "$TH" encode fill ) > "$WORK/fill_bigint_safe.bin"
    cmp -s "$WORK/fill_number.bin" "$WORK/fill_bigint_safe.bin" \
        || { echo "FAIL: [$VL] the filled message differs from the bigint build's bytes"; exit 1; }
    echo "   [$VL] max-fill (64-bit scalars at 2^53-1) encodes to $(wc -c < "$WORK/fill_number.bin") bytes, identical to bigint"
else
    check_maxsize_fill typescript fill_encode
    # The frozen bytes decoded back. Not under `number`: its 64-bit scalars are
    # lossy above 2^53 by design, so only the bigint/Long builds can return them.
    fill_decode() { ( cd "$VW/fill" && "$TH" "$@" fill ); }
    check_maxsize_fill_decode typescript fill_decode decode
    check_maxsize_fill_decode typescript/stream fill_decode streamdecode
fi

# ...and the other side of owning the buffer: a value the caller filled PAST its
# own schema bound does not fit, and §5.1 forbids returning partial output as if
# it were complete. So the encode must FAIL and write nothing — the corelib-grown
# stream used to silently emit an over-bound message every receiver then rejects
# as INVALID. This is also the only encode-side bound the TS backend has: it
# emits no maxlen/maxcount validation of its own.
echo "==> [$VL] an over-filled bounded value must be refused, not truncated (§5.1)"
SOFAB_MAXSIZE_OVERFILL_BASE="$FILLJSON"
check_maxsize_overfill typescript fill_encode
echo "==> [$VL] encode-buffer ownership OK"

# Over-count scalar array (generator#100): someuintarray declares maxcount: 4
# (id 15 -> header 0x7b = 15<<3 | unsigned-array). 5 wire elements MUST be
# INVALID per MESSAGE_SPEC 3+7 (decode exits non-zero); exactly 4 still decode.
echo "==> [$VL] over-count scalar array must reject (generator#100)"
printf '\173\005\001\002\003\004\005' > "$WORK/overcount.bin"
printf '\173\004\001\002\003\004' > "$WORK/control.bin"
if (cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/overcount.bin" >/dev/null 2>&1; then
    echo "FAIL: over-count scalar array (5 > count 4) must be INVALID"; exit 1
fi
(cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/control.bin" >/dev/null || { echo "FAIL: control (count == 4) must decode"; exit 1; }
echo "==> [$VL] over-count reject OK"

# Over-count AND truncated: INVALID dominates INCOMPLETE (generator#216 / F-0032,
# MESSAGE_SPEC S5.2). someuintarray declares count 4; a header announcing 6 elements
# (> 4) followed by only 2 elements then EOF is BOTH schema-invalid and truncated.
# The schema count is passed to readUnsignedArray, so the over-count is decided at
# the count word (before the reader's own truncated-array INCOMPLETE) -- the message
# MUST report INVALID. The `status` harness mode surfaces the SofabError.code so the
# distinction (which a bare non-zero exit hides) is asserted directly.
# Wire: 7b (id 15 unsigned-array) 06 (count 6) 01 02 (2 of 6 elements) <EOF>.
echo "==> [$VL] over-count + truncation must be INVALID, not INCOMPLETE (generator#216)"
printf '\173\006\001\002' > "$WORK/overcount_trunc.bin"
ST=$( (cd "$VW/ex" && "$TH" status myfirstmessage) < "$WORK/overcount_trunc.bin" | head -n1 )
[ "$ST" = "INVALID" ] || { echo "FAIL: over-count(6>4)+truncated -> $ST (want INVALID)"; exit 1; }
# Precision control: an IN-BOUND count (4 == bound) genuinely truncated (2 of 4
# then EOF) is a clean truncation and MUST stay INCOMPLETE.
printf '\173\004\001\002' > "$WORK/incount_trunc.bin"
ST=$( (cd "$VW/ex" && "$TH" status myfirstmessage) < "$WORK/incount_trunc.bin" | head -n1 )
[ "$ST" = "INCOMPLETE" ] || { echo "FAIL: in-bound(4==4)+truncated -> $ST (want INCOMPLETE)"; exit 1; }
echo "==> [$VL] over-count/truncation ordering OK"

# The same ordering one level down, at the ELEMENT (generator#267 residue,
# Crucible F-0043 width_elem_trunc). someuintarray declares u32 elements; an
# element carrying 2^32 is outside that width, which S7.1 makes INVALID, and it
# is established by its own bytes -- so S5.2 keeps the verdict INVALID however
# little of the array follows. The bound is passed INTO readUnsignedArray so it
# is applied at that element; a scan over the returned array cannot fire for one
# that never assembles.
# Wire: 7b (id 15 unsigned-array) 04 (count 4) 80 80 80 80 10 (2^32) <EOF>.
echo "==> [$VL] over-width element + truncation must be INVALID (generator#267)"
printf '\173\004\200\200\200\200\020' > "$WORK/overwidth_trunc.bin"
ST=$( (cd "$VW/ex" && "$TH" status myfirstmessage) < "$WORK/overwidth_trunc.bin" | head -n1 )
[ "$ST" = "INVALID" ] || { echo "FAIL: over-width element + truncated -> $ST (want INVALID)"; exit 1; }
# Precision control: an IN-RANGE element cut at the same offset decides nothing,
# so the truncation IS the verdict.
printf '\173\004\001' > "$WORK/inwidth_trunc.bin"
ST=$( (cd "$VW/ex" && "$TH" status myfirstmessage) < "$WORK/inwidth_trunc.bin" | head -n1 )
[ "$ST" = "INCOMPLETE" ] || { echo "FAIL: in-range element + truncated -> $ST (want INCOMPLETE)"; exit 1; }
echo "==> [$VL] element-width/truncation ordering OK"

# Over-index wrapper array (generator#142): somestringarray declares maxcount: 5
# (id 18). A string element with a wire index >= 5 is INVALID for every target
# (MESSAGE_SPEC S5.1/S7), never grown-into -- which also bounds an over-index
# heap-amplification DoS. Wire: 96 01 (sequence_begin id 18) 2a (string id 5,
# over-index) 0a 78 (fixlen "x") 07 (sequence_end); control puts it at id 4.
echo "==> [$VL] over-index wrapper array must reject (generator#142)"
printf '\226\001\052\012\170\007' > "$WORK/overindex.bin"
printf '\226\001\042\012\170\007' > "$WORK/overindex_control.bin"
if (cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/overindex.bin" >/dev/null 2>&1; then
    echo "FAIL: over-index wrapper element (id 5 >= count 5) must be INVALID"; exit 1
fi
(cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/overindex_control.bin" >/dev/null || { echo "FAIL: control (index 4 < 5) must decode"; exit 1; }
echo "==> [$VL] over-index reject OK"

# Over-maxlen scalar blob (Option B / MESSAGE_SPEC S7.1): someblob (id 12) declares
# maxlen: 16. A 17-byte blob exceeds it -> INVALID, never truncated. Wire: 62 (blob
# id12) 8b 01 (fixlen word len 17, blob subtype 3) + 17 bytes; control is 16 bytes.
echo "==> [$VL] over-maxlen string/blob must reject (Option B, S7.1)"
printf '\142\213\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001' > "$WORK/overmaxlen.bin"
printf '\142\203\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001' > "$WORK/overmaxlen_control.bin"
if (cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/overmaxlen.bin" >/dev/null 2>&1; then
    echo "FAIL: over-maxlen blob (17 > maxlen 16) must be INVALID"; exit 1
fi
(cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/overmaxlen_control.bin" >/dev/null || { echo "FAIL: control (16 == maxlen) must decode"; exit 1; }
echo "==> [$VL] over-maxlen reject OK"

# Over-maxlen AND truncated: INVALID dominates INCOMPLETE (generator#216 / F-0032,
# MESSAGE_SPEC S5.2), the string/blob analogue of the over-count ordering above.
# someblob (id 12) declares maxlen 16; a length word of 17 (> 16) followed by only 1
# payload byte then EOF is decided at the length word (readBlob's schemaMaxlen,
# before the payload take), so it MUST be INVALID.
# Wire: 62 (blob id 12) 8b 01 (fixlen word: len 17, blob subtype) 01 (1 of 17) <EOF>.
echo "==> [$VL] over-maxlen + truncation must be INVALID, not INCOMPLETE (generator#216)"
printf '\142\213\001\001' > "$WORK/overmaxlen_trunc.bin"
ST=$( (cd "$VW/ex" && "$TH" status myfirstmessage) < "$WORK/overmaxlen_trunc.bin" | head -n1 )
[ "$ST" = "INVALID" ] || { echo "FAIL: over-maxlen(17>16)+truncated -> $ST (want INVALID)"; exit 1; }
# Precision control: an IN-BOUND length (16 == maxlen) genuinely truncated (1 of 16
# payload bytes then EOF) is a clean truncation and MUST stay INCOMPLETE.
printf '\142\203\001\001' > "$WORK/inmaxlen_trunc.bin"
ST=$( (cd "$VW/ex" && "$TH" status myfirstmessage) < "$WORK/inmaxlen_trunc.bin" | head -n1 )
[ "$ST" = "INCOMPLETE" ] || { echo "FAIL: in-bound(16==16)+truncated -> $ST (want INCOMPLETE)"; exit 1; }
echo "==> [$VL] over-maxlen/truncation ordering OK"

# Contradictory wire type (MESSAGE_SPEC S7.3, generator#174): a field whose header
# wire type is not the one its declared type maps to -- for fixlen, including the
# subtype -- is SKIPPED, exactly like an unknown id. someu8 (id 0) is declared u8
# (unsigned wire type) and keeps its schema default 7. Wire: 01 = id 0 with wire
# type SIGNED (1), then the zig-zag varint 06 (= 3). Control: 00 09 is the same id
# with the correct unsigned wire type and must decode to 9. A third vector, 06 07,
# gives the same id a SEQUENCE_START header closed by its SEQUENCE_END: skipping
# that one has to drain the whole nested sequence, not just a scalar payload.
echo "==> [$VL] contradictory wire type must skip (MESSAGE_SPEC S7.3, generator#174)"
printf '\001\006' > "$WORK/wiremismatch.bin"
printf '\000\011' > "$WORK/wiremismatch_control.bin"
printf '\006\007' > "$WORK/wiremismatch_seq.bin"
OUT=$( (cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/wiremismatch.bin" ) \
    || { echo "FAIL: mismatched wire type must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"someu8":7' || { echo "FAIL: skipped field must keep its default 7; got: $OUT"; exit 1; }
OUT=$( (cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/wiremismatch_control.bin" ) \
    || { echo "FAIL: control (correct wire type) must decode"; exit 1; }
echo "$OUT" | grep -q '"someu8":9' || { echo "FAIL: control must decode to 9; got: $OUT"; exit 1; }
OUT=$( (cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/wiremismatch_seq.bin" ) \
    || { echo "FAIL: sequence header on a scalar field must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"someu8":7' || { echo "FAIL: skipped sequence must keep the default 7; got: $OUT"; exit 1; }
echo "==> [$VL] wire-type skip OK"

# Repeated field id (MESSAGE_SPEC S7.4, generator#175): last occurrence wins per
# field id. A re-opened sequence CONTINUES its scope, so a struct merges and the
# children an earlier opening set whose ids do not recur are retained. somestruct
# (id 20) is opened twice: the first opening sets nestedstring (id 1) to "x", the
# second opens only the empty nestedstruct (id 2). nestedstring MUST survive --
# decoding the re-opening into a fresh object would reset it to "Nested".
# Wire: a6 01 (seq start id 20) 0a 0a 78 (string id 1, len 1, "x") 07 (seq end)
#       a6 01 (seq start id 20) 16 07 (empty seq id 2) 07 (seq end)
echo "==> [$VL] re-opened struct scope must merge (MESSAGE_SPEC S7.4, generator#175)"
printf '\246\001\012\012\170\007\246\001\026\007\007' > "$WORK/reopen_struct.bin"
OUT=$( (cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/reopen_struct.bin" ) \
    || { echo "FAIL: re-opened struct must decode"; exit 1; }
echo "$OUT" | grep -q '"nestedstring":"x"' || { echo "FAIL: re-opened struct must retain nestedstring \"x\"; got: $OUT"; exit 1; }
echo "==> [$VL] struct scope merge OK"

# Repeated field id, array wrapper (MESSAGE_SPEC S7.4 + S5): an array wrapper IS
# the array's value, so unlike a struct it is REPLACED whole by a later occurrence
# rather than merged. somestringarray (id 18) is opened twice: the first opening
# sets elements 0="a" and 1="b", the second sets only element 0="c". Element 1 MUST
# NOT survive as "b" -- merging by index is the bug this pins.
# Wire: 96 01 (seq start id 18) 02 0a 61 (string id 0 "a") 0a 0a 62 (string id 1 "b")
#       07 (seq end) 96 01 (seq start id 18) 02 0a 63 (string id 0 "c") 07 (seq end)
echo "==> [$VL] re-opened array wrapper must replace (MESSAGE_SPEC S7.4, generator#175)"
printf '\226\001\002\012\141\012\012\142\007\226\001\002\012\143\007' > "$WORK/reopen_array.bin"
OUT=$( (cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/reopen_array.bin" ) \
    || { echo "FAIL: re-opened array wrapper must decode"; exit 1; }
echo "$OUT" | grep -q '"somestringarray":\["c"' || { echo "FAIL: re-opened array wrapper must start with the second opening's element 0 == \"c\"; got: $OUT"; exit 1; }
if echo "$OUT" | grep -q '"somestringarray":\["c","b"'; then
    echo "FAIL: re-opened array wrapper must be replaced, not merged (element \"b\" survived); got: $OUT"; exit 1
fi
echo "==> [$VL] array wrapper replace OK"

# Fixlen SUBTYPE mismatch (MESSAGE_SPEC S7.3, generator#174). Under S7.3 a fixlen
# field's type is its wire type PLUS its subtype, so 4a 0a 78 (id 9 somefp64,
# Fixlen wire type but STRING subtype) must be SKIPPED and leave the default
# 3.141592653589793. corelib-ts now records the delivered subtype as Cursor.fixSub
# (corelib-ts#58), so the generated guard checks `c.fixSub !== FixlenSubtype.Fp64`
# and skips on a mismatch instead of throwing from the wrong-typed reader.
# Control 4a 41 <8 bytes 2.5> carries the correct fp64 subtype and must decode to 2.5.
echo "==> [$VL] fixlen subtype mismatch must skip (MESSAGE_SPEC S7.3, generator#174)"
printf '\112\012\170' > "$WORK/subtype_mismatch.bin"
printf '\112\101\000\000\000\000\000\000\004\100' > "$WORK/subtype_control.bin"
OUT=$( (cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/subtype_mismatch.bin" ) \
    || { echo "FAIL: fixlen subtype mismatch must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"somefp64":3.14159265358979' || { echo "FAIL: skipped fixlen field must keep its default; got: $OUT"; exit 1; }
OUT=$( (cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/subtype_control.bin" ) \
    || { echo "FAIL: control (correct fp64 subtype) must decode"; exit 1; }
echo "$OUT" | grep -q '"somefp64":2.5' || { echo "FAIL: control must decode to 2.5; got: $OUT"; exit 1; }
echo "==> [$VL] fixlen subtype skip OK"

# The same skip, one rule over: a string a decoder STEPS OVER is never
# UTF-8-validated (CORELIB_PLAN S6.4.5, generator#417). Validation belongs where
# a string is MATERIALIZED, and it is taken on the complete payload (S6.4.4), so
# the two halves have to be asserted on the same bytes: a backend that validates
# too eagerly passes the declared half and fails the skipped one, a backend that
# never validates passes the skipped half and fails the declared one, and neither
# failure is visible from the other side. This suite had the declared half alone
# -- checkReject("invalid utf-8") in the streaming section below, on these very
# bytes -- which is the half a corelib owns; the skip half is the one that pins
# GENERATED code's read-vs-skip decision, and it was missing.
#
# One shared driver for all eleven suites (ARCHITECTURE S12); it derives every
# fixture from the schema's own somestring/somefp64/someu8 declarations, and every
# skip row carries a trailing someu8 = 42 so a skip that ate one byte too many or
# too few cannot pass while the string sits at its default.
#
# Nothing is gated: a JS string is a S6.4.1 Unicode type -- there is no lenient
# constructor to choose, TextDecoder's fatal mode is the only one that does not
# mutate -- so the check is always on and the option MAY be omitted entirely.
# docs/generator/typescript.md documents no switch because there is none.
#
# The category channel differs per SURFACE here, and both are real. The `decode`
# row goes through the `status` verb, the channel the blocks above use. The
# `streamdecode` row cannot: `status` always runs cls.decode, the one-shot
# whole-buffer surface, so pointing it at the streaming row would assert that
# decoder's verdict twice and the chunked decoder's never. Its channel is what
# the harness prints on its error path instead, `[finish=INVALID_MSG]`
# (generator#541) -- the code the stream latched the refusal under and re-throws
# from the finish that follows, and the only way to tell an INVALID_MSG from the
# INCOMPLETE a mis-measured skip produces the moment it walks off the payload.
echo "==> [$VL] a skipped string is not UTF-8-validated (CORELIB_PLAN S6.4.5, generator#417)"
for surface in decode streamdecode; do
    if [ "$surface" = decode ]; then
        SU_CAT="--status-verb status"
    else
        SU_CAT='--invalid-pattern finish=INVALID_MSG'
    fi
    python3 "$ROOT/tests/conformance/lib/check_skipped_string_utf8.py" "typescript $VL" \
        --cwd "$VW/ex" --verb "$surface" $SU_CAT \
        -- "$TH"
done

# ...at every other string position, plus the encode half (generator#652).
echo "==> invalid UTF-8 at every string position + multi-byte round trip (generator#652)"
for surface in decode streamdecode; do
    if [ "$surface" = decode ]; then
        SU_CAT="--status-verb status --encode --surrogates --refusal-pattern unpaired.surrogate"
    else
        SU_CAT='--invalid-pattern finish=INVALID_MSG'
    fi
    python3 "$ROOT/tests/conformance/lib/check_utf8_positions.py" "typescript $VL" \
        --cwd "$VW/ex" --verb "$surface" $SU_CAT \
        -- "$TH"
done

# ...and the same question one level up, on a fixlen ARRAY, where the answer is
# the other one (CORELIB_PLAN S4.8.1, generator#411). S4.8.1 fixes five steps and
# the order of the middle three is normative: read the count; read the
# fixlen_word; a subtype that is neither fp32 nor fp64 -- a string, a blob, or a
# reserved 0x4-0x7 -- is INVALID before any schema is consulted (step 3); a
# fixed-width subtype that merely CONTRADICTS the declared element type is the
# S7.3 skip just tested (step 4), and the schema count MUST NOT be applied to it;
# only a matching subtype reaches the schema bound (step 5).
#
# So the STRING subtype that is a skip on the scalar somefp64 above is INVALID on
# an array: S4.8 admits no fixlen array of string or blob, so no schema could
# have declared one. Generated TypeScript could not tell the two apart -- its
# array arm only asks whether the announced element kind is the one it declared
# and skips quietly when it is not, and the fixlen_word never reaches it at all.
# The corelib decides at the word.
#
# One shared driver for all eleven suites (ARCHITECTURE S12). It derives every
# fixture from the schema's own somefloatarray declaration, so the ids it writes
# and the values it asserts cannot drift from what the harness was built with,
# and it compares the skipped field's default as JSON numbers rather than by
# grep, which is what lets one table serve backends that render it three ways.
#
# The category is asserted through the `status` verb, the channel the blocks
# above already use: a bare non-zero exit would also accept a wrongly INCOMPLETE
# verdict, and INCOMPLETE is exactly what a corelib that mis-routes step 3 into
# the skip reports once it walks off the end of the shorter payload.
#
# Run on BOTH decode surfaces. The verdict is the corelib's, taken at the
# fixlen_word, and several corelibs reach that word twice -- one arm for a
# whole-buffer decode and a separate one for the chunked path -- so a table that
# only ever ran the one-shot verb passes with the streaming copy mutated. This is
# the sweep the shared-vector and growth drivers beside it already do.
echo "==> [$VL] a string/blob/reserved fixlen-array subtype is INVALID (generator#411)"
for surface in decode streamdecode; do
    if [ "$surface" = decode ]; then FA_CAT="--status-verb status"; else FA_CAT=""; fi
    python3 "$ROOT/tests/conformance/lib/check_fixlen_array_subtype.py" "typescript $VL" \
        --cwd "$VW/ex" --verb "$surface" $FA_CAT \
        -- "$TH"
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
echo "==> [$VL] mis-typed later occurrence must not clear the array (MESSAGE_SPEC S7.4, generator#175)"
printf '\226\001\002\012\141\007\220\001\005' > "$WORK/skipped_occ_array.bin"
OUT=$( (cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/skipped_occ_array.bin" ) \
    || { echo "FAIL: mis-typed later occurrence must decode, not error"; exit 1; }
echo "$OUT" | grep -q '"somestringarray":\["a"' || { echo "FAIL: skipped occurrence must not clear the array (element 0 == \"a\" lost); got: $OUT"; exit 1; }
echo "==> [$VL] skipped occurrence keeps array OK"

# S7.3 x S7.4, struct: same rule for a struct scope. somestruct (id 20) is opened
# correctly with nestedstring (id 1) = "x", then id 20 recurs carrying the
# UNSIGNED wire type. That occurrence is skipped, so nestedstring MUST still
# be "x" rather than falling back to its default "Nested".
# Wire: a6 01 (seq start id 20) 0a 0a 78 (string id 1, len 1, "x") 07 (seq end)
#       a0 01 (id 20, UNSIGNED) 05
echo "==> [$VL] mis-typed later occurrence must not clear the struct (MESSAGE_SPEC S7.4, generator#175)"
printf '\246\001\012\012\170\007\240\001\005' > "$WORK/skipped_occ_struct.bin"
OUT=$( (cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/skipped_occ_struct.bin" ) \
    || { echo "FAIL: mis-typed later occurrence must decode, not error"; exit 1; }
echo "$OUT" | grep -q '"nestedstring":"x"' || { echo "FAIL: skipped occurrence must not clear the struct (nestedstring \"x\" lost); got: $OUT"; exit 1; }
echo "==> [$VL] skipped occurrence keeps struct OK"

# Receiver-side decode limits (generator#102): a count-less u64 array with
# max_dyn_array_count: 4 baked into the generated module (id 0 -> header 0x03 =
# 0<<3 | unsigned-array). A wire count of 5 MUST throw LIMIT_EXCEEDED (decode
# exits non-zero); a count of 4 still decodes; and the same 5-element bytes MUST
# decode in a project generated WITHOUT limits.
#
# The throw comes from the GENERATED visitor since generator#388, not from the
# corelib: the cap is applied per field, at that field's own count header. The
# message names the field, which the corelib's could not -- it has no schema.
# These local cap legs are NOT made redundant by the check_refusal_category.py run
# below: they also cover over-cap-then-EOF precedence, a skipped field never
# being capped and the bounded wrapper-element INVALID pair, which this table does not.
echo "==> [$VL] receiver-side decode limits (generator#102)"
cat > "$WORK/dyn.yaml" <<'YAML'
version: 1
messages:
  dyn: { payload: { a: { id: 0, type: array, items: { type: u64 } } } }
YAML
cat > "$VW/cfg_lim.yaml" <<YAML
generic: { emit: project, max_dyn_array_count: 4 }
targets: { typescript: $VT }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$VW/cfg_lim.yaml" --format=off --lang typescript --in "$WORK/dyn.yaml" --out "$VW/lim" )
gen "$WORK/dyn.yaml" "$VW/nolim" "$VCFG"
ln -s "$WORK/ex/node_modules" "$VW/lim/node_modules"
ln -s "$WORK/ex/node_modules" "$VW/nolim/node_modules"
tsc_strict "$VW/lim"
printf '\003\005\001\002\003\004\005' > "$WORK/overlimit.bin"
printf '\003\004\001\002\003\004' > "$WORK/atlimit.bin"
if (cd "$VW/lim" && "$TH" decode dyn) < "$WORK/overlimit.bin" >/dev/null 2>"$WORK/limerr.txt"; then
    echo "FAIL: dynamic array count 5 must exceed max_dyn_array_count 4"; exit 1
fi
grep -q "a: array count above configured limit 4" "$WORK/limerr.txt" \
    || { echo "FAIL: the over-limit error must name the field and the limit"; cat "$WORK/limerr.txt"; exit 1; }
# ...and the CATEGORY is LIMIT_EXCEEDED, not INVALID: the bytes are well formed
# and the nolim project below decodes them (CORELIB_PLAN S6.2.1). Read through the
# `status` mode, not by grepping stderr -- a thrown stack trace echoes the source
# line, so grepping it would match the generated code rather than the outcome.
ST=$( (cd "$VW/lim" && "$TH" status dyn) < "$WORK/overlimit.bin" | head -n1 )
[ "$ST" = "LIMIT_EXCEEDED" ] \
    || { echo "FAIL: an over-cap count is a policy rejection, got $ST"; exit 1; }
# The corelib is handed no cap at all, by any module: every receiver bound is a
# per-field guard in generated code (generator#388) or an argument to the wrapper
# collector that owns the field's headers (generator#405).
grep -q "_LIMITS" "$VW/lim/message.ts" \
    && { echo "FAIL: a generated module must pass the corelib no DecodeLimits"; exit 1; }
grep -q "_decode(bytes, new _Dyn__Visitor(o, new PayloadAcc()));" "$VW/lim/message.ts" \
    || { echo "FAIL: decode() must take the bytes and the visitor, nothing else"; exit 1; }
(cd "$VW/lim" && "$TH" decode dyn) < "$WORK/atlimit.bin" >/dev/null || { echo "FAIL: count == limit (4) must decode"; exit 1; }
(cd "$VW/nolim" && "$TH" decode dyn) < "$WORK/overlimit.bin" >/dev/null || { echo "FAIL: default-cap project must accept count 5"; exit 1; }
echo "==> [$VL] decode limits OK"

# CORELIB_PLAN S6.2.1, "a skipped field is never capped": a limit bounds an
# ALLOCATION, and a field MESSAGE_SPEC S7.3 skips is walked, not materialised, so
# no cap may reach it. A decode that steps over an over-cap field it was never
# going to read stays COMPLETE (generator#410).
#
# S7.3 skips two shapes and they fail independently, so both are run:
#
#   04 05 ...  id 0 IS declared, but as array<u64> -- UNSIGNED. A SIGNED array
#              header (wire type 4) at that id was never this field's value.
#   4b 05 ...  id 9, an id this message does not declare at all.
#
# Both carry a count of 5, one over max_dyn_array_count: 4. What keeps them
# COMPLETE is ordering, and only ordering: emitArrayCbs writes the `case <id>:`
# dispatch and the `kind !== ArrayKind.Unsigned` test AHEAD of arrayCountBound.
# Widen either -- hoist the cap out of the switch, or drop the kind test -- and
# both rows answer LIMIT_EXCEEDED while every existing assertion here still
# passes, because the cap is still present and still fires on the control.
echo "==> [$VL] a S7.3-skipped field is never capped (CORELIB_PLAN S6.2.1, generator#410)"
printf '\004\005\000\000\000\000\000' > "$WORK/skipmistyped.bin"
printf '\113\005\001\001\001\001\001' > "$WORK/skipunknown.bin"
for v in skipmistyped skipunknown; do
    ST=$( (cd "$VW/lim" && "$TH" status dyn) < "$WORK/$v.bin" | head -n1 )
    [ "$ST" = "COMPLETE" ] \
        || { echo "FAIL: $v -- an over-cap SKIPPED array must leave the decode COMPLETE, got $ST"; exit 1; }
    # ...and skipped means the field is not touched at all: `a` keeps its default.
    OUT=$( (cd "$VW/lim" && "$TH" decode dyn) < "$WORK/$v.bin" )
    echo "$OUT" | grep -q '"a":\[\]' \
        || { echo "FAIL: $v -- a skipped field must bind nothing; got: $OUT"; exit 1; }
done
# The control that keeps the pair honest: the SAME count at the SAME id with the
# matching kind is the field's own count, and is still LIMIT_EXCEEDED -- pinned
# above via $WORK/overlimit.bin, re-read here as the category (S6.3), since a
# backend that simply stopped capping would pass both rows above.
ST=$( (cd "$VW/lim" && "$TH" status dyn) < "$WORK/overlimit.bin" | head -n1 )
[ "$ST" = "LIMIT_EXCEEDED" ] \
    || { echo "FAIL: the matching-kind over-cap control must stay LIMIT_EXCEEDED, got $ST"; exit 1; }
echo "==> [$VL] skipped-field cap exclusivity OK"

# A wrapper array's string/blob elements never reach the generated visitor: their
# index and their length word both go to the corelib's StringSeq/BlobSeq. So both
# of their receiver caps ride ON the collector (`receiverCap`, `receiverElemMax`),
# which is what retired the residual DecodeLimits the module used to hand over.
#
# Two halves, and the second is the one that matters: a cap must NOT touch a field
# the schema already bounds (CORELIB_PLAN S6.2.1). Both messages live in the SAME
# project, under the same tight max_dyn_string_len, so the exemption is the only
# thing that can tell them apart.
echo "==> [$VL] wrapper-element receiver caps (generator#405)"
cat > "$WORK/wrap.yaml" <<'YAML'
version: 1
messages:
  wdyn: { payload: { w: { id: 0, type: array, items: { type: string } } } }
  wbnd: { payload: { w: { id: 0, type: array, items: { type: string, maxlen: 16 } } } }
YAML
cat > "$VW/cfg_wlim.yaml" <<YAML
generic: { emit: project, max_dyn_string_len: 4 }
targets: { typescript: $VT }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$VW/cfg_wlim.yaml" --format=off --lang typescript --in "$WORK/wrap.yaml" --out "$VW/wlim" )
gen "$WORK/wrap.yaml" "$VW/wnolim" "$VCFG"
ln -s "$WORK/ex/node_modules" "$VW/wlim/node_modules"
ln -s "$WORK/ex/node_modules" "$VW/wnolim/node_modules"
tsc_strict "$VW/wlim"
# The bytes are produced by the UNCAPPED project, so they are well formed by
# construction and the capped project's refusal can only be a policy one.
printf '%s' '{"w":["abcdefgh"]}' | (cd "$VW/wnolim" && "$TH" encode wdyn) > "$WORK/wrap8.bin"
if (cd "$VW/wlim" && "$TH" decode wdyn) < "$WORK/wrap8.bin" >/dev/null 2>"$WORK/wraperr.txt"; then
    echo "FAIL: an 8-byte unbounded wrapper element must exceed max_dyn_string_len 4"; exit 1
fi
grep -q "exceeds the receiver cap 4" "$WORK/wraperr.txt" \
    || { echo "FAIL: the over-cap element must name the receiver cap"; cat "$WORK/wraperr.txt"; exit 1; }
ST=$( (cd "$VW/wlim" && "$TH" status wdyn) < "$WORK/wrap8.bin" | head -n1 )
[ "$ST" = "LIMIT_EXCEEDED" ] \
    || { echo "FAIL: an over-cap element is a policy rejection, got $ST"; exit 1; }
(cd "$VW/wnolim" && "$TH" decode wdyn) < "$WORK/wrap8.bin" >/dev/null \
    || { echo "FAIL: default-cap project must accept an 8-byte element"; exit 1; }
# The exemption: the SAME 8 bytes at an element the schema bounds at 16 decode
# under the same cap of 4. The schema bound governs and the cap never applies --
# this is what the raised residual DecodeLimits used to buy, one module at a time.
printf '%s' '{"w":["abcdefgh"]}' | (cd "$VW/wnolim" && "$TH" encode wbnd) > "$WORK/wrapb8.bin"
(cd "$VW/wlim" && "$TH" decode wbnd) < "$WORK/wrapb8.bin" >/dev/null \
    || { echo "FAIL: a schema-bounded element must not be capped (S6.2.1)"; exit 1; }
# ...and over its own bound it is INVALID, not a policy rejection. The bytes come
# from the unbounded twin (same id, same wire): wbnd's encoder refuses the value.
printf '%s' '{"w":["0123456789abcdefg"]}' | (cd "$VW/wnolim" && "$TH" encode wdyn) > "$WORK/wrapb17.bin"
ST=$( (cd "$VW/wlim" && "$TH" status wbnd) < "$WORK/wrapb17.bin" | head -n1 )
[ "$ST" = "INVALID" ] \
    || { echo "FAIL: over the schema maxlen is INVALID, got $ST"; exit 1; }
echo "==> [$VL] wrapper-element caps OK"

# A hole in a JS array is a missing element, and a missing element IS the element
# default (MESSAGE_SPEC S5.1): in the interior it stays an id gap, at the last index
# it is written, because that id fixes the array's length. So an array with holes
# must encode to the bytes of the same array with default elements in their place.
echo "==> [$VL] a hole in a sequence array is a default element (generator#833)"
cat > "$WORK/holes.yaml" <<'YAML'
version: 1
messages:
  holes:
    payload:
      s: { id: 0, type: array, items: { type: struct, fields: { x: { id: 0, type: u32 } } } }
      u: { id: 1, type: array, items: { type: union, default_id: 0, oneof: { a: { id: 0, type: u32 }, b: { id: 1, type: string } } } }
      n: { id: 2, type: array, items: { type: array, items: { type: u64 } } }
      t: { id: 3, type: array, items: { type: array, items: { type: string } } }
      str: { id: 4, type: array, items: { type: string } }
      bin: { id: 5, type: array, items: { type: blob, maxlen: 4 } }
YAML
gen "$WORK/holes.yaml" "$VW/holes" "$VCFG"
ln -s "$WORK/ex/node_modules" "$VW/holes/node_modules"
cat > "$VW/holes/holes.ts" <<'TS'
import { Holes } from "./message.js";
const json = (at: (i: number) => boolean) => {
  const pick = <T,>(v: T, d: T): T[] => [0, 1, 2].map((i) => (at(i) ? d : v));
  return { s: pick({ x: 7 }, { x: 0 }), u: pick({ a: 7 }, { a: 0 }), n: pick(["7"], []), t: pick(["z"], []), str: pick("z", ""), bin: pick([7], []) };
};
for (const holes of [[1], [2], [0], [1, 2], [0, 1, 2]]) {
  const want = Holes.fromJSON(json((i) => holes.includes(i)) as never).encode();
  const m = Holes.fromJSON(json(() => false) as never);
  for (const list of [m.s, m.u, m.n, m.t, m.str, m.bin] as unknown[][]) for (const i of holes) delete list[i];
  const got = m.encode();
  if (Buffer.compare(got, want) !== 0) {
    throw new Error(`holes at ${holes}: ${Buffer.from(got).toString("hex")}, want ${Buffer.from(want).toString("hex")}`);
  }
  const back = Holes.decode(got);
  for (const list of [back.s, back.u, back.n, back.t, back.str, back.bin]) if (list.length !== 3) throw new Error(`holes at ${holes}: length ${list.length}`);
}
TS
tsc_strict "$VW/holes"
( cd "$VW/holes" && npx tsx holes.ts ) || { echo "FAIL: a hole must encode as a default element"; exit 1; }
echo "==> [$VL] holes OK"

# The same cap on every kind it governs, through the shared driver
# (CORELIB_PLAN S6.3, generator#416): an unbounded blob over max_dyn_blob_len is
# LIMIT_EXCEEDED (the generated header guard), one the schema bounds is not capped,
# and an in-cap blob decodes. Before this, max_dyn_blob_len was only ever set where
# the schema had no unbounded blob, so its enforcing arm ran nowhere (generator#637).
echo "==> [$VL] a cap is LIMIT_EXCEEDED, a schema bound is INVALID, blob included (S6.3)"
printf 'version: 1\nmessages:\n' > "$WORK/refusal.yaml"
python3 "$ROOT/tests/conformance/lib/check_refusal_category.py" --emit-schema >> "$WORK/refusal.yaml"
python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" --emit-schema >> "$WORK/refusal.yaml"
cat > "$VW/cfg_refusal.yaml" <<YAML
generic: { emit: project, max_dyn_array_count: 4, max_dyn_string_len: 8, max_dyn_blob_len: 8 }
targets: { typescript: $VT }
YAML
gen "$WORK/refusal.yaml" "$VW/refusal" "$VW/cfg_refusal.yaml"
ln -s "$WORK/ex/node_modules" "$VW/refusal/node_modules"
python3 "$ROOT/tests/conformance/lib/check_refusal_category.py" "typescript $VL" \
    --cwd "$VW/refusal" \
    --max-dyn-array-count 4 --max-dyn-string-len 8 --max-dyn-blob-len 8 \
    --status-verb status --status-limit LIMIT_EXCEEDED \
    -- "$TH"
# ...and through the chunked decoder, which prints the category as `[finish=<code>]`
# (a thrown stack trace echoes the generated source, so `decode` is read through
# `status` above instead).
python3 "$ROOT/tests/conformance/lib/check_refusal_category.py" "typescript $VL" \
    --cwd "$VW/refusal" --verb streamdecode \
    --max-dyn-array-count 4 --max-dyn-string-len 8 --max-dyn-blob-len 8 \
    --limit-pattern 'finish=LIMIT_EXCEEDED' --invalid-pattern 'finish=INVALID_MSG' \
    -- "$TH"

# A refusal is TERMINAL, and the corelib is what holds that (CORELIB_PLAN S5.2 for
# malformed bytes, S6.3 for a receiver limit): IStream latches the verdict and
# re-throws the very code it was refused with from every later call, before
# looking at a byte. So a finish() after a caught refusal must refuse too, under
# that same code: a decoder that rejected a message cannot hand one back.
#
# generator#541 deleted the generated status latch that used to restate this one
# layer up. #528 records why the old assertion could not see a deleted arm: it
# read a remembered field an EARLIER feed had already written. finish's answer
# cannot be a leftover, so this block is discriminating at every chunk width.
#
# The code is the real one now, not a status it was flattened into: a receiver
# cap reports LIMIT_EXCEEDED rather than the INCOMPLETE the old mapping produced.
echo "==> [$VL] a refusal is terminal: finish refuses under the same code (generator#541, #647)"
python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" "typescript $VL" \
    --cwd "$VW/refusal" --marker finish --invalid-name INVALID_MSG --limit-name LIMIT_EXCEEDED \
    -- "$TH"

# The shared header-ceiling and invalid-UTF-8 tables (generator#651): a declared
# length or count and then end of input, at the top level and inside open sequences,
# each answered at the word with the ceiling's own verdict and never INCOMPLETE; and
# every invalid_utf8 row decoded as INVALID. JS strings are text, so only the decode
# half of invalid_utf8 can run. `status` is the category channel on the one-shot
# surface, `[finish=<code>]` on the chunked one, which also asks again after the
# refusal.
echo "==> [$VL] header ceilings and invalid UTF-8, from the shared vector tables (generator#651)"
TABLES="$CORELIB/assets/test_vectors.json"
tables_schema "$TABLES" "$WORK/tables.yaml"
cat > "$VW/cfg_tables.yaml" <<YAML
generic: $TABLES_GENERIC
targets: { typescript: $VT }
YAML
gen "$WORK/tables.yaml" "$VW/tables" "$VW/cfg_tables.yaml"
ln -s "$WORK/ex/node_modules" "$VW/tables/node_modules"
python3 "$ROOT/tests/conformance/lib/check_header_limits.py" "$TABLES" "typescript $VL" \
    --cwd "$VW/tables" --status-verb status --status-limit LIMIT_EXCEEDED \
    -- "$TH"
python3 "$ROOT/tests/conformance/lib/check_header_limits.py" "$TABLES" "typescript $VL" \
    --cwd "$VW/tables" --verb streamdecode \
    --limit-pattern 'finish=LIMIT_EXCEEDED' --invalid-pattern 'finish=INVALID_MSG' \
    --marker finish --invalid-name INVALID_MSG --limit-name LIMIT_EXCEEDED \
    -- "$TH"
python3 "$ROOT/tests/conformance/lib/check_invalid_utf8.py" "$TABLES" "typescript $VL" \
    --cwd "$VW/tables" --status-verb status --status-limit LIMIT_EXCEEDED \
    -- "$TH"
python3 "$ROOT/tests/conformance/lib/check_invalid_utf8.py" "$TABLES" "typescript $VL" \
    --cwd "$VW/tables" --verb streamdecode \
    --limit-pattern 'finish=LIMIT_EXCEEDED' --invalid-pattern 'finish=INVALID_MSG' \
    -- "$TH"

echo "==> [$VL] shared-vector encode conformance"
# Every shared vector that is not decode-only by design, byte for byte against its
# `serialized_sparse` column (generator#650).
python3 "$ROOT/tests/conformance/lib/check_vectors_encode.py" \
    "$CORELIB/assets/test_vectors.json" "TypeScript $VL" --int64-json string --inf-json overflow $SAFE --cwd "$VW/conf" \
    -- "$TH"

# ...and the other direction (generator#444): feed each vector's DENSE bytes
# into a message that declares u64 on the anchors and nothing else, so every
# other field on the wire is an unknown id or a MESSAGE_SPEC S7.3 wire-type
# mismatch and must be SKIPPED -- with the anchor behind it still exact.
#
# Run on BOTH decode surfaces. `streamdecode` drips the message in ONE BYTE PER
# feed, so every position inside every skipped payload becomes a suspend/resume
# boundary; that is where a resync bug the single-buffer path hides shows up
# (generator#456).
echo "==> [$VL] shared-vector decode conformance (skip matrix)"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" \
        "$CORELIB/assets/test_vectors.json" "TypeScript $VL" --mode "$surface" $SAFE \
        --cwd "$VW/conf" -- "$TH"
done

# ...and the VALUES: the same dense bytes into the message the encode driver derives
# from each vector, every decoded field compared with the vector's `fields`
# (generator#651). The skip matrix above reads u64 only. Under `int64: number` the
# vectors that carry a 64-bit value above 2^53-1 are excluded by name.
echo "==> [$VL] shared-vector typed decode conformance"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" --typed \
        "$CORELIB/assets/test_vectors.json" "TypeScript $VL" --mode "$surface" $SAFE \
        --cwd "$VW/conf" -- "$TH"
done

# Every NaN goes back out as the canonical one and every other value unchanged
# (CORELIB_PLAN §4.6), for fp32 and fp64: bytes -> object -> bytes, no JSON.
echo "==> [$VL] NaN round-trip (CORELIB_PLAN §4.6)"
python3 "$ROOT/tests/conformance/lib/check_nan.py" "TypeScript $VL" \
    --cwd "$VW/conf" -- "$TH"

# ONE decoder, fed two ways, must not drift. decode() and decoder()/feed() build
# the same visitor over the same corelib IStream (CORELIB_PLAN S5.3.1), so what
# is still free to vary is where the chunk boundaries fall -- and every S7
# verdict has to be reached identically whether or not a field arrives in
# pieces. This feeds the SAME bytes both ways, at six chunk sizes with one byte
# at a time included, and requires deeply equal values.
#
# It also carries the LIFETIME half of the rule (CORELIB_PLAN S6.7 / S6.7.1,
# generator#412): a decoded message must OWN its bytes, so the buffer it came
# from may be overwritten the moment the call returns. Nothing else in this
# suite reaches that -- every other decode here reads a buffer that stays alive
# and unmodified, and an aliased destination reads back correctly out of one.
# stream_check.ts destroys the input instead, on BOTH paths, and states in its
# header which field kinds a pass can actually speak for.
#
# Run over the shared example (every field shape) and over nested_rows (the
# wrapper-row collectors, depth 3).
echo "==> [$VL] streaming: decode() and feed() must agree, and a decoded message owns its bytes"
mk_stream_check "$VW/ex" \
    'import { Myfirstmessage, Myfirstmessage__Decoder } from "./message.js";' \
    'const _m = Myfirstmessage.fromJSON(JSON.parse(process.argv[2])); check("example", _m, Myfirstmessage.decode, () => new Myfirstmessage__Decoder());'
( cd "$VW/ex" && npx tsx stream_check.ts "$IN" )

# The two paths must also REJECT alike. Values only cover messages that decode;
# a rejection additionally has an exception TYPE, and the paths reach it through
# different code -- the cursor decodes strings inside the corelib, the visitor
# transcodes in generated code. Only the cursor converted the fatal TextDecoder's
# TypeError, so feed() threw a raw TypeError past any `instanceof SofabError`
# guard (generator#297, Crucible F-0060 / codegen defect G-0037).
#   5a  somestring (id 11) << 3 | 2 (FIXLEN)
#   12  fixlen word: string subtype, length 2
#   ff ff  two bytes that are not valid UTF-8
mk_stream_check "$VW/ex" \
    'import { Myfirstmessage, Myfirstmessage__Decoder } from "./message.js";' \
    'checkReject("invalid utf-8", new Uint8Array([0x5a, 0x12, 0xff, 0xff]), Myfirstmessage.decode, () => new Myfirstmessage__Decoder());'
( cd "$VW/ex" && npx tsx stream_check.ts )

# ...and the OTHER half of that same rule, on the same bytes (CORELIB_PLAN S6.4.5,
# generator#417). The rejection above is the corelib's: decodeUtf8 raises wherever
# it is called from, so it says nothing about which fields generated code decides
# to read. S6.4.5 -- validation runs only where a string is MATERIALIZED, never on
# a skip, in any mode -- is about exactly that decision, and the same ff ff is a
# non-event once it sits at a position the decoder steps over. The shared driver
# beside the S7.3 markers runs the full nine-row table on both harness verbs; this
# re-runs the two skip shapes through checkAccept for what the verbs cannot give,
# the six-chunk-size sweep across BOTH decoders -- generator#300 was a skip that
# was only wrong once a header and its payload landed in different feeds.
#   9a 06  an id the schema does not declare (99), FIXLEN
#   5a     somestring (id 11) << 3 | 2, with...
#   13     ...a fixlen word announcing the BLOB subtype: a S7.3 skip at an id whose
#          string destination is live, so only the subtype disqualifies the field
#   12     fixlen word: string subtype, length 2
#   ff ff  the same two bytes checkReject just required a rejection for
#   00 2a  someu8 = 42, not its default 7: a skip that ate one byte too many or
#          too few leaves somestring at "" either way, and cannot leave this at 42
mk_stream_check "$VW/ex" \
    'import { Myfirstmessage, Myfirstmessage__Decoder } from "./message.js";' \
    'checkAccept("skipped invalid utf-8, undeclared id", new Uint8Array([0x9a, 0x06, 0x12, 0xff, 0xff, 0x00, 0x2a]), Myfirstmessage.decode, () => new Myfirstmessage__Decoder(), { somestring: "", someu8: 42 }); checkAccept("skipped invalid utf-8, blob subtype at the string id", new Uint8Array([0x5a, 0x13, 0xff, 0xff, 0x00, 0x2a]), Myfirstmessage.decode, () => new Myfirstmessage__Decoder(), { somestring: "", someu8: 42 });'
( cd "$VW/ex" && npx tsx stream_check.ts )

# ...and on the same VERDICT, not just the same exception type. An array header
# whose element kind contradicts the declared field is skipped whole (S7.3), so
# its count is NOT this field's count and must never be measured against this
# field's capacity. The visitor bounded it by id alone, which turned a skippable
# contradiction into INVALID -- visible only when the header arrives without the
# elements behind it, i.e. only when chunked (generator#300, Crucible F-0061 /
# codegen defect G-0038).
#   7c  someuintarray (id 15, count 4) carrying the SIGNED-array wire type
#   7f  count 127, then EOF -> a truncated skip -> INCOMPLETE on both paths
mk_stream_check "$VW/ex" \
    'import { Myfirstmessage, Myfirstmessage__Decoder } from "./message.js";' \
    'checkReject("contradictory array kind", new Uint8Array([0x7c, 0x7f]), Myfirstmessage.decode, () => new Myfirstmessage__Decoder());'
( cd "$VW/ex" && npx tsx stream_check.ts )

# Declared integer width is a VALIDITY bound (MESSAGE_SPEC S7.1 + documentation#32,
# generator#266, Crucible F-0033 / codegen defect G-0026). A value outside the
# declared width is INVALID: it MUST NOT be masked to the width, and MUST NOT be
# kept. someu8 is id 0 (header 0x00 = 0<<3 | unsigned), someu16 is id 1 (0x08).
#   00 ff 7f = 16383 into a u8 -- the reported reproducer
#   00 80 02 = 256   into a u8 -- one past the width
#   08 f0 a2 04 = 70000 into a u16
#   00 ff 01 = 255   into a u8 -- the in-range control: must decode and keep 255
echo "==> [$VL] over-width scalar must be INVALID (S7.1, generator#266)"
printf '\000\377\177'     > "$WORK/w_u8_16383.bin"
printf '\000\200\002'     > "$WORK/w_u8_256.bin"
printf '\010\360\242\004' > "$WORK/w_u16_70000.bin"
printf '\000\377\001'     > "$WORK/w_u8_255_ctl.bin"
for v in w_u8_16383 w_u8_256 w_u16_70000; do
    if (cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/$v.bin" >/dev/null 2>&1; then
        echo "FAIL: $v must be INVALID (S7.1) -- neither masked to the width nor kept"; exit 1
    fi
done
OUT=$( (cd "$VW/ex" && "$TH" decode myfirstmessage) < "$WORK/w_u8_255_ctl.bin" ) || { echo "FAIL: in-range control 255 must decode"; exit 1; }
echo "$OUT" | tr -d ' ' | grep -q '"someu8":255' || { echo "FAIL: control must keep 255 exactly; got: $OUT"; exit 1; }
echo "==> [$VL] declared-width reject OK"

# The verdict AND the decoded value must not depend on where the chunks were cut
# (CORELIB_PLAN S5.2/S6.0/S5.2.3, generator#413, #648). Every fixture the blocks
# above built, rejects and controls alike, is fed through the streaming decoder at
# six chunk sizes (1, 2, 3, 5, 16 and the whole message) and must equal the
# unchunked streaming answer, in every int64 mode. stream_check.ts keeps what a
# JSON-printing harness cannot reach: in-memory values and the nested-row legs.
echo "==> [$VL] a chunk boundary must not change the verdict or the value (generator#413, #648)"
python3 "$ROOT/tests/conformance/lib/check_chunk_invariance.py" "typescript $VL" \
    --message myfirstmessage --expect 25 --cwd "$VW/ex" \
    "$WORK/control.bin" "$WORK/overcount.bin" \
    "$WORK/overcount_trunc.bin" "$WORK/incount_trunc.bin" \
    "$WORK/overwidth_trunc.bin" "$WORK/inwidth_trunc.bin" \
    "$WORK/overindex.bin" "$WORK/overindex_control.bin" \
    "$WORK/overmaxlen.bin" "$WORK/overmaxlen_control.bin" \
    "$WORK/overmaxlen_trunc.bin" "$WORK/inmaxlen_trunc.bin" \
    "$WORK/wiremismatch.bin" "$WORK/wiremismatch_control.bin" "$WORK/wiremismatch_seq.bin" \
    "$WORK/reopen_struct.bin" "$WORK/reopen_array.bin" \
    "$WORK/subtype_mismatch.bin" "$WORK/subtype_control.bin" \
    "$WORK/skipped_occ_array.bin" "$WORK/skipped_occ_struct.bin" \
    "$WORK/w_u8_16383.bin" "$WORK/w_u8_256.bin" "$WORK/w_u16_70000.bin" "$WORK/w_u8_255_ctl.bin" \
    -- "$TH"

}

run_variant bigint
run_variant long
run_variant number


# int64: long / number — the Long-backed 64-bit hot path must be wire-identical
# to the default bigint representation (issue #51; corelib-ts #19/#20).
echo "==> int64 modes: Long-backed 64-bit path is wire-identical"
cat > "$WORK/i64.yaml" <<'YAML'
version: 1
messages:
  m64:
    payload:
      us: { id: 0, type: array, maxcount: 8, items: { type: u64 } }
      is: { id: 1, type: array, maxcount: 8, items: { type: i64 } }
      ud: { id: 2, type: array, maxcount: 2, items: { type: u64 }, default: [1, "18446744073709551615"] }
      u:  { id: 3, type: u64 }
      i:  { id: 4, type: i64 }
      # A 64-bit pair one level down. Every other 64-bit field in the corpus sits
      # at message level, so without this nothing exercises the representation in
      # a NESTED position — where the field is emitted by the same code but reached
      # through the nested class's own serialize and its own module-level pull
      # decoder, and (under the Long modes) through that class's private backing field.
      n:  { id: 5, type: struct, fields: { nu: { id: 0, type: u64 }, ni: { id: 1, type: i64, default: -7 } } }
      # Two NARROW destinations in an otherwise 64-bit message. Under `int64: long`
      # this schema is over the line for corelib-ts's opt-in Long channel
      # (generator#344), where every integer — these two included — arrives as a
      # Long and has to be narrowed back. Their declared-width verdict is the thing
      # that can break there, so the leg below feeds them values that only the
      # HIGH half carries.
      w:  { id: 6, type: u8 }
      sw: { id: 7, type: i8 }
      # A native matrix of 64-bit rows — the _MatSeq collector, whose element
      # converter is shared with the fp32/fp64 hooks and therefore narrows
      # differently from every other arm on the Long channel (generator#344).
      rows: { id: 8, type: array, maxcount: 3, items: { type: array, maxcount: 3, items: { type: u64 } } }
YAML
for mode in bigint long number; do
    gen "$WORK/i64.yaml" "$WORK/i64-$mode" "$WORK/cfg_$mode.yaml"
    ln -s "$WORK/ex/node_modules" "$WORK/i64-$mode/node_modules"
done
tsc_strict "$WORK/i64-long"
tsc_strict "$WORK/i64-number"
enc64() { ( cd "$WORK/i64-$1" && printf '%s' "$2" | "$TH" encode m64 ); }
# Full 64-bit range (scalars beyond 2^53): bigint vs long. ud == its schema
# default exercises the longArrEq omission guard.
I64FULL='{"us":["1","18446744073709551615","4294967296"],"is":["-1","-9223372036854775808","9223372036854775807"],"ud":["1","18446744073709551615"],"u":"18446744073709551615","i":"-9223372036854775808","n":{"nu":"18446744073709551615","ni":"-9223372036854775808"},"rows":[["1","18446744073709551615"],["0","4294967296"]]}'
enc64 bigint "$I64FULL" > "$WORK/i64_full_bigint.bin"
enc64 long   "$I64FULL" > "$WORK/i64_full_long.bin"
cmp -s "$WORK/i64_full_bigint.bin" "$WORK/i64_full_long.bin" || { echo "FAIL: int64: long wire drift"; exit 1; }
# Safe-integer scalars (fit 2^53): bigint vs number.
I64SAFE='{"us":["1","18446744073709551615"],"is":["-9223372036854775808"],"ud":["5","6"],"u":"9007199254740991","i":"-9007199254740991","n":{"nu":"42","ni":"-42"},"rows":[["7","8"],["9"]]}'
enc64 bigint "$I64SAFE" > "$WORK/i64_safe_bigint.bin"
enc64 number "$I64SAFE" > "$WORK/i64_safe_number.bin"
cmp -s "$WORK/i64_safe_bigint.bin" "$WORK/i64_safe_number.bin" || { echo "FAIL: int64: number wire drift"; exit 1; }
# ...and long mode on the same safe payload: its scalars are Long-backed too
# (generator#339), so they encode through writeUnsignedLong/writeSignedLong —
# a separate corelib codec from the bigint writers, and it must emit the same
# bytes for a small value as it does for a full-range one.
enc64 long "$I64SAFE" > "$WORK/i64_safe_long.bin"
cmp -s "$WORK/i64_safe_bigint.bin" "$WORK/i64_safe_long.bin" || { echo "FAIL: int64: long wire drift (safe-integer scalars)"; exit 1; }
# Decode parity: long mode reproduces the bigint mode's JSON from the same bytes.
for bin in "$WORK/i64_full_bigint.bin" "$WORK/i64_safe_bigint.bin"; do
    DEC_A=$( cd "$WORK/i64-bigint" && "$TH" decode m64 < "$bin" )
    DEC_B=$( cd "$WORK/i64-long"   && "$TH" decode m64 < "$bin" )
    [ "$DEC_A" = "$DEC_B" ] || { echo "FAIL: int64: long decode drift ($bin)"; exit 1; }
done
# ...and the DECLARED type must be the type the field actually holds. The cursor
# readers are number-first (a `number` up to 2^53-1, a `bigint` only past it), so
# a bare `as bigint` cast on the pull path produced a `bigint`-typed field holding
# a `number`, and a `bigint[]`-typed array holding a MIX of both — while the
# streaming visitor and fromJSON, reaching the same fields, converted properly.
# Nothing above catches that: every check here goes through the wire or through
# toJSON, and `String(1n) === String(1)`. So assert the runtime type directly, on
# BOTH decode surfaces, or the two paths can disagree again (generator#340).
echo "==> int64: bigint — decoded 64-bit fields must really be bigint"
cat > "$WORK/i64-bigint/typecheck64.ts" <<'TS'
import { M64, M64__Decoder } from "./message.js";
import { readFileSync } from "node:fs";
const wire = new Uint8Array(readFileSync(process.argv[2]!));
const bad: string[] = [];
const want = (label: string, v: unknown) => {
  if (typeof v !== "bigint") bad.push(`${label}: ${typeof v}`);
};
// Surface 1: the one-shot pull decoder.
const m = M64.decode(wire);
want("u", m.u);
want("i", m.i);
want("n.nu", m.n.nu);
want("n.ni", m.n.ni);
m.us.forEach((v, k) => want(`us[${k}]`, v));
m.is.forEach((v, k) => want(`is[${k}]`, v));
m.rows.forEach((r, j) => r.forEach((v, k) => want(`rows[${j}][${k}]`, v)));
// Surface 2: the streaming decoder, fed as one chunk. Same bytes, same fields —
// it must land on the same runtime type, not merely the same JSON.
const d = new M64__Decoder();
d.feed(wire);
const t = d.finish();
want("stream u", t.u);
want("stream i", t.i);
want("stream n.nu", t.n.nu);
want("stream n.ni", t.n.ni);
t.us.forEach((v, k) => want(`stream us[${k}]`, v));
t.is.forEach((v, k) => want(`stream is[${k}]`, v));
t.rows.forEach((r, j) => r.forEach((v, k) => want(`stream rows[${j}][${k}]`, v)));
if (bad.length) {
  process.stderr.write(`declared bigint, decoded as: ${bad.join(", ")}\n`);
  process.exit(1);
}
TS
# BOTH payloads: the full-range one catches the array elements (its scalars are
# past 2^53 and come back bigint even from a broken build), the safe-integer one
# catches the SCALAR position, which only misbehaves for a value the reader can
# return as a number. Either alone leaves half the defect uncovered.
for bin in "$WORK/i64_full_bigint.bin" "$WORK/i64_safe_bigint.bin"; do
    ( cd "$WORK/i64-bigint" && npx tsx typecheck64.ts "$bin" ) \
        || { echo "FAIL: int64: bigint decoded a non-bigint into a bigint field ($bin)"; exit 1; }
done
# The same assertion for long mode, where the answer is `Long` in EVERY 64-bit
# position — scalars included since generator#339. This is the mode's whole
# point: the cursor's scalar readers are number-first, so without the dedicated
# readUnsignedLong/readSignedLong (corelib-ts#143) a `Long`-declared scalar would
# hold a `number` for any value below 2^53 and a `bigint` above it. toJSON hides
# that completely — `Long.toString()`, `String(1n)` and `String(1)` all print
# "1" — so the type is asserted directly, on both decode surfaces.
echo "==> int64: long — decoded 64-bit fields must really be Long"
cat > "$WORK/i64-long/typecheck64.ts" <<'TS'
import { Long } from "@sofa-buffers/corelib";
import { M64, M64__Decoder } from "./message.js";
import { readFileSync } from "node:fs";
const wire = new Uint8Array(readFileSync(process.argv[2]!));
const bad: string[] = [];
const want = (label: string, v: unknown) => {
  if (!(v instanceof Long)) bad.push(`${label}: ${typeof v}`);
};
// Surface 1: the one-shot pull decoder (c.readUnsignedLong / readSignedLong).
const m = M64.decode(wire);
want("u", m.u);
want("i", m.i);
// One level down: same emission, reached through the nested class's own
// serialize, its own module-level pull decoder and its own private backing field.
want("n.nu", m.n.nu);
want("n.ni", m.n.ni);
m.us.forEach((v, k) => want(`us[${k}]`, v));
m.is.forEach((v, k) => want(`is[${k}]`, v));
// A native matrix row goes through the _MatSeq collector, the one converter the
// fp hooks share — so it narrows differently on the Long channel (#344).
m.rows.forEach((r, j) => r.forEach((v, k) => want(`rows[${j}][${k}]`, v)));
// Surface 2: the streaming decoder. Its visitor hooks are number-first, so the
// generated arm converts through the field's setter — same field, same runtime
// type, whichever decode API produced it (the invariant of generator#335).
const d = new M64__Decoder();
d.feed(wire);
const t = d.finish();
want("stream u", t.u);
want("stream i", t.i);
want("stream n.nu", t.n.nu);
want("stream n.ni", t.n.ni);
t.us.forEach((v, k) => want(`stream us[${k}]`, v));
t.is.forEach((v, k) => want(`stream is[${k}]`, v));
t.rows.forEach((r, j) => r.forEach((v, k) => want(`stream rows[${j}][${k}]`, v)));
// A default-valued field is a Long as well: the declared default is materialised
// at construction, and an absent field decodes back to it.
want("fresh u", new M64().u);
// And the accessor pair takes what its type says it takes, converting once.
const w = new M64();
w.u = 7;
want("set number", w.u);
w.u = 7n;
want("set bigint", w.u);
w.u = Long.fromValue(7n);
want("set Long", w.u);
if (String(w.u.toBigInt()) !== "7") bad.push(`setter value: ${w.u.toBigInt()}`);
if (bad.length) {
  process.stderr.write(`declared Long, decoded as: ${bad.join(", ")}\n`);
  process.exit(1);
}
TS
# BOTH payloads, for the reason spelled out above: the safe-integer one is the
# one a number-first reader answers with a `number`, so it is what actually
# proves the scalar position — the full-range one would come back a `bigint`
# from a broken build and still not be a Long.
for bin in "$WORK/i64_full_bigint.bin" "$WORK/i64_safe_bigint.bin"; do
    ( cd "$WORK/i64-long" && npx tsx typecheck64.ts "$bin" ) \
        || { echo "FAIL: int64: long decoded a non-Long into a Long field ($bin)"; exit 1; }
done
# The Long channel's one real risk (generator#344, corelib-ts#146). With
# `Visitor.longs` the corelib delivers EVERY integer as a Long — the flag is read
# once from the root and is not per field — so a narrow destination narrows back
# in generated code. Take the low half alone and a value of 2^32 lands in a u8 as
# ZERO: not merely a wrong number, but an INVALID message (§7.1) silently
# accepted. The emitted _u/_i helpers therefore fall back to the full value
# whenever the high half is not the low one's sign extension, and this is what
# proves it — on BOTH decode surfaces, at six chunk sizes, through the same
# differential harness the other reject legs use.
echo "==> int64: long — the Long channel must not mask an over-width value"
mk_stream_check "$WORK/i64-long" \
    'import { M64, M64__Decoder } from "./message.js";' \
    'checkReject("u8 <- 2^32 (high half only)", new Uint8Array([0x30, 0x80, 0x80, 0x80, 0x80, 0x10]), M64.decode, () => new M64__Decoder());'
( cd "$WORK/i64-long" && npx tsx stream_check.ts )
mk_stream_check "$WORK/i64-long" \
    'import { M64, M64__Decoder } from "./message.js";' \
    'checkReject("u8 <- 256", new Uint8Array([0x30, 0x80, 0x02]), M64.decode, () => new M64__Decoder());'
( cd "$WORK/i64-long" && npx tsx stream_check.ts )
mk_stream_check "$WORK/i64-long" \
    'import { M64, M64__Decoder } from "./message.js";' \
    'checkReject("i8 <- -2^32 (sign extension only)", new Uint8Array([0x39, 0xff, 0xff, 0xff, 0xff, 0x1f]), M64.decode, () => new M64__Decoder());'
( cd "$WORK/i64-long" && npx tsx stream_check.ts )
# ...and the in-range control still decodes to the exact value, so the reject is
# a bound and not a blanket.
printf '\060\377\001' > "$WORK/w_long_u8_255.bin"
OUT=$( (cd "$WORK/i64-long" && "$TH" decode m64) < "$WORK/w_long_u8_255.bin" ) \
    || { echo "FAIL: in-range control 255 must decode on the Long channel"; exit 1; }
echo "$OUT" | tr -d " " | grep -q '"w":255' || { echo "FAIL: control must keep 255 exactly; got: $OUT"; exit 1; }
echo "==> Long-channel narrowing OK (over-width rejected, in-range exact)"

echo "==> int64 modes OK (bigint == long == number on the wire)"

echo "==> corpus + realworld: every definition typechecks"
for def in "$ROOT"/tests/matrix/corpus/defs/*.yaml "$ROOT"/examples/messages/realworld/*.yaml; do
    name=$(basename "$def" .yaml)
    # nested_rows.yaml (array<array<string|blob|struct>>, and the same one level
    # deeper) was skipped here while the backend handed the row CONTAINER to the
    # leaf collector, so a string[][] reached a string[] parameter. That is fixed
    # (the row collector is typed with the ROW's type), so the definition is back
    # in the loop and this leg is green without omissions.
    gen "$def" "$WORK/corpus/$name"
    ln -s "$WORK/ex/node_modules" "$WORK/corpus/$name/node_modules"
    tsc_strict "$WORK/corpus/$name"
    # ...and run: every message of the definition, encoded and decoded on both
    # surfaces (generator#655). 64-bit values go in quoted: the harness reads its
    # JSON through a double.
    corpus_roundtrip typescript typescript "$def" "$WORK/corpus.tally" \
        --cwd "$WORK/corpus/$name" --int64-json string -- "$TH"
done
echo "==> corpus typechecks ($(ls "$ROOT"/tests/matrix/corpus/defs/*.yaml | wc -l) definitions + $(ls "$ROOT"/examples/messages/realworld/*.yaml | wc -l) realworld)"
corpus_roundtrip_summary typescript "$WORK/corpus.tally"
# ...and under the two Long modes, where a 64-bit field is a Long (or a number)
# rather than a bigint and takes a different destination entirely. `number` holds
# no integer above 2^53, so its fixtures stay below it (--int64-safe).
for mode in long number; do
    safe=""
    [ "$mode" = number ] && safe="--int64-safe"
    for def in "$ROOT"/tests/matrix/corpus/defs/*.yaml "$ROOT"/examples/messages/realworld/*.yaml; do
        name=$(basename "$def" .yaml)
        gen "$def" "$WORK/corpus-rt-$mode/$name" "$WORK/cfg_$mode.yaml"
        ln -s "$WORK/ex/node_modules" "$WORK/corpus-rt-$mode/$name/node_modules"
        corpus_roundtrip "typescript int64: $mode" typescript "$def" "$WORK/corpus-rt-$mode.tally" \
            --cwd "$WORK/corpus-rt-$mode/$name" --int64-json string $safe -- "$TH"
    done
    corpus_roundtrip_summary "typescript int64: $mode" "$WORK/corpus-rt-$mode.tally"
done

# The reserved-name collision test (ARCHITECTURE §8): reserved.yaml uses every
# name on generators/typescript/reserved.go's list as a message field, a nested
# struct field and a union option, every type-level name on it (a corelib
# import, a global the module uses, a MAX_DYN_* constant) as a message or a
# path, and option names spelled like a member derived from another option
# (TestReservedSchemaFile keeps it in step with the list). The generator exits 0 on a class that does not compile, so the
# project must typecheck, and every value of reserved.json must come back under
# its schema name -- a field that replaced a method (encode, toJSON) would not.
echo "==> reserved names: every listed name as a field typechecks and round-trips"
gen "$ROOT/tests/conformance/typescript/reserved.yaml" "$WORK/reserved"
ln -s "$WORK/ex/node_modules" "$WORK/reserved/node_modules"
tsc_strict "$WORK/reserved"
( cd "$WORK/reserved" && "$TH" encode m ) < "$ROOT/tests/conformance/typescript/reserved.json" > "$WORK/reserved.bin" \
    || { echo "FAIL: reserved.json did not encode"; exit 1; }
( cd "$WORK/reserved" && "$TH" decode m ) < "$WORK/reserved.bin" > "$WORK/reserved.out" \
    || { echo "FAIL: reserved.bin did not decode"; exit 1; }
python3 - "$ROOT/tests/conformance/typescript/reserved.json" "$WORK/reserved.out" <<'PY' \
    || { echo "FAIL: a reserved-name field did not round-trip under its schema name"; exit 1; }
import json, sys
want, got = (json.load(open(p)) for p in sys.argv[1:3])
bad = [k for k in want if got.get(k) != want[k]]
if bad:
    sys.exit(f"mismatch on {bad}: got {[got.get(k) for k in bad]}")
PY
# reserved.json supplies every key, which would hide a presence test that also
# sees Object.prototype: `"constructor" in {}` is true. reserved_absent.json
# leaves every reserved key out, so each must come back at its default and the
# union at the one option the input selects.
( cd "$WORK/reserved" && "$TH" encode m ) < "$ROOT/tests/conformance/typescript/reserved_absent.json" > "$WORK/reserved_absent.bin" \
    || { echo "FAIL: reserved_absent.json did not encode"; exit 1; }
( cd "$WORK/reserved" && "$TH" decode m ) < "$WORK/reserved_absent.bin" > "$WORK/reserved_absent.out" \
    || { echo "FAIL: reserved_absent.bin did not decode"; exit 1; }
python3 - "$ROOT/tests/conformance/typescript/reserved.json" "$ROOT/tests/conformance/typescript/reserved_absent.json" "$WORK/reserved_absent.out" <<'PY' \
    || { echo "FAIL: an absent key that Object.prototype has read as present"; exit 1; }
import json, sys
full, given, got = (json.load(open(p)) for p in sys.argv[1:4])
bad = [k for k in full if k not in ("u", "inner", "inner_inner2") and got.get(k) != 0]
bad += ["inner." + k for k in full["inner"] if k != "inner2" and got["inner"].get(k) != 0]
if got["u"] != given["u"]:
    bad.append(f"u = {got['u']}")
if got["inner"]["inner2"] != given["inner"]["inner2"]:
    bad.append("inner.inner2")
if bad:
    sys.exit(f"absent keys came back set: {bad}")
PY
echo "==> reserved names OK"

# The shared name-collision schema (ARCHITECTURE §8, "Naming: conflict-free
# identifiers"): path clashes (m_a beside m.a), role words and fixed, imported
# and builtin names as messages, $defs types and inline paths. message.ts is one
# flat module, so every one of them must still declare a distinct name -- and
# only tsc says whether it does. Message m then round-trips names.json, compared
# as data.
echo "==> conflict-free names: names.yaml typechecks and round-trips"
gen "$ROOT/tests/conformance/lib/names.yaml" "$WORK/names"
ln -s "$WORK/ex/node_modules" "$WORK/names/node_modules"
tsc_strict "$WORK/names"
NAMES_OUT=$( (cd "$WORK/names" && "$TH" encode m) < "$ROOT/tests/conformance/lib/names.json" \
    | (cd "$WORK/names" && "$TH" decode m) ) \
    || { echo "FAIL: names.json did not round-trip through message m"; exit 1; }
python3 "$ROOT/tests/conformance/lib/json_equal.py" "$(cat "$ROOT/tests/conformance/lib/names.json")" "$NAMES_OUT" \
    --label "TypeScript: names.json round-trips through message m" || exit 1
echo "==> conflict-free names OK"

# ...and the same definitions again under `int64: long` and `int64: number`, for
# every one that has a 64-bit field. The loop above generates in the DEFAULT mode,
# so nothing here used to typecheck the Long-backed or number-backed shapes in a
# nested position -- a struct or union member, a wrapper row -- even though the
# mode changes every 64-bit position in the tree (#339 made that the scalars too).
# The mode touches nothing else, so definitions without a u64/i64 are skipped
# rather than compiled three times.
for mode in long number; do
    echo "==> corpus: 64-bit definitions typecheck under int64: $mode"
    n64=0
    for def in "$ROOT"/tests/matrix/corpus/defs/*.yaml "$ROOT"/examples/messages/realworld/*.yaml; do
        grep -Eq '\b(u64|i64)\b' "$def" || continue
        name=$(basename "$def" .yaml)
        gen "$def" "$WORK/corpus-$mode/$name" "$WORK/cfg_$mode.yaml"
        ln -s "$WORK/ex/node_modules" "$WORK/corpus-$mode/$name/node_modules"
        tsc_strict "$WORK/corpus-$mode/$name"
        n64=$((n64 + 1))
    done
    echo "==> int64: $mode corpus typechecks ($n64 definitions with a 64-bit field)"
done

# Nested WRAPPER rows. Typechecking alone would accept a collector that compiles
# but drops rows, so the shape that used to fail tsc is exercised end to end: a
# string row, a blob row, a struct row and a depth-3 row of rows, each carrying
# an INTERIOR element equal to the element default ("" / empty blob / zero-valued
# Point) that §2 omits on the wire and the id-keyed placement has to restore. The
# corpus round trip above compares the decoded values (generator#655); what is
# left here is the streaming differential on the same fixture.
NR='{"strrows":[["a","bb","ccc"],["","","zz"]],"blobrows":[[[1,2],[3]],[[],[9,9,9,9]]],"structrows":[[{"x":1,"y":2},{"x":0,"y":0}],[{"x":-7,"y":8},{"x":3,"y":4}]],"strcube":[[["p","q"],["","r"]],[["s",""],["t","u"]]],"numrows":[[1,2,3],[4,5,6]],"fprows":[[1.5,2.5],[0,3.25]],"enumrows":[[0,1,2],[2]],"bfrows":[[1,2,3],[0]],"boolrows":[[true,false,true],[false]]}'

mk_stream_check "$WORK/corpus/nested_rows" \
    'import { NestedRows, NestedRows__Decoder } from "./message.js";' \
    'const _m = NestedRows.fromJSON(JSON.parse(process.argv[2])); check("nested_rows", _m, NestedRows.decode, () => new NestedRows__Decoder());'
( cd "$WORK/corpus/nested_rows" && npx tsx stream_check.ts "$NR" )

# ...and a NESTED row's element width is a validity bound too (S7.1), on both
# paths. The differential above only carries in-range values, which is how
# generator#352 stayed invisible: the pull path passed the bound into
# readUnsignedArray while the push collector stored whatever arrived, so these
# bytes were INVALID through decode() and COMPLETE through feed(), leaving a
# number[][] holding a value one past its declared u32.
#   26              numrows (id 4), sequence start
#   03 01           row 0: id 0, wire ArrayUnsigned, count 1
#   80 80 80 80 10  element 0 = 2^32 -- one past u32
#   07              sequence end
mk_stream_check "$WORK/corpus/nested_rows" \
    'import { NestedRows, NestedRows__Decoder } from "./message.js";' \
    'checkReject("nested row element over u32", new Uint8Array([0x26, 0x03, 0x01, 0x80, 0x80, 0x80, 0x80, 0x10, 0x07]), NestedRows.decode, () => new NestedRows__Decoder());'
( cd "$WORK/corpus/nested_rows" && npx tsx stream_check.ts )


# CORELIB_PLAN S7.2 item 8 -- the shared file's `sequence_growth` block
# (generator#449). A wrapper array carries no element count: its length is
# highest present id + 1, so it GROWS as elements arrive, and the element INDEX
# is what the receiver cap bounds. Two ports that grow differently emit
# IDENTICAL bytes, so no vector can reach this -- the cases are a delivery
# sequence of ids, and the driver builds the message from them.
#
# The index check lives in GENERATED code in every backend, which is why this
# runs here and not only in the corelibs.
echo "==> sequence_growth: a wrapper array grows to its highest id, and the index is the bound"
printf 'version: 1\nmessages:\n' > "$WORK/growth.yaml"
python3 "$ROOT/tests/conformance/lib/check_growth.py" --emit-schema >> "$WORK/growth.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg_lim.yaml" --format=off --lang typescript --in "$WORK/growth.yaml" --out "$WORK/growth" )
ln -s "$WORK/ex/node_modules" "$WORK/growth/node_modules"
# --cap must equal the max_dyn_array_count the config above generated with:
# the cases' indices are offsets onto it, so a mismatch moves the boundary.
python3 "$ROOT/tests/conformance/lib/check_growth.py" \
    "$CORELIB/assets/test_vectors.json" "TypeScript" --cap 4 \
    --cwd "$WORK/growth" -- "$TH"

# max_message_size (generator#637, ARCHITECTURE §9.6): for an unbounded message the
# key is an imposed ceiling, so it must neither size the encode buffer nor refuse an
# encode. Encoded here at the default ceiling and at an explicit small one, with
# messages more than 4x above each; the budget half is the generate-time refusal.
echo "==> max_message_size: the ceiling never refuses an unbounded message (generator#637)"
mms_schema "$WORK/mms.yaml"
cat > "$WORK/cfg_mms.yaml" <<'YAML'
generic: { emit: project }
targets: { typescript: { max_message_size: 64 } }
YAML
gen "$WORK/mms.yaml" "$WORK/mms-default"
gen "$WORK/mms.yaml" "$WORK/mms-small" "$WORK/cfg_mms.yaml"
for d in mms-default mms-small; do ln -s "$WORK/ex/node_modules" "$WORK/$d/node_modules"; done
check_max_size_limit typescript 4096 "$WORK/mms-default/message.ts" 'MAX_SIZE_LIMIT = @@;$'
check_max_size_limit typescript 64 "$WORK/mms-small/message.ts" 'MAX_SIZE_LIMIT = @@;$'
check_max_message_size typescript 4096 --cwd "$WORK/mms-default" -- "$TH"
check_max_message_size typescript 64 --cwd "$WORK/mms-small" -- "$TH"
check_max_message_budget typescript typescript ''

# Multi-drain encode (generator#653, ARCHITECTURE §9.2/§9.6): an unbounded
# one-shot encode drains a fixed scratch into the result, and every other
# fixture here is smaller than that scratch, so the drain ran at most once. A
# message of tens of KB through the one-shot encode and through the harness
# `streamencode` verb at several window sizes.
echo "==> stream encode: a multi-KB message through the drain path (generator#653)"
stream_encode_schema "$WORK/stream.yaml"
gen "$WORK/stream.yaml" "$WORK/stream"
ln -s "$WORK/ex/node_modules" "$WORK/stream/node_modules"
check_stream_encode typescript --int-strings --base64-bytes --cwd "$WORK/stream" -- "$TH"


# An `enum` and a `bitfield` are bound by the WIDTH their declaration IMPLIES
# (MESSAGE_SPEC S1, generator#516): for an enum the smallest SIGNED type holding
# every declared constant, for a bitfield the smallest UNSIGNED type holding its
# highest declared `pos`. A value inside that width is valid even when the schema
# names no constant for it and even when it carries an undeclared bit; only a
# value outside it is malformed input and MUST be reported INVALID (S7.1), never
# masked to the width and never kept.
#
# The shared driver prints its own schema and forges its own bytes, and probes
# ALL SIX positions with GAPPED definitions -- enum {0,1,2,10}, bitfield pos
# {0,1,3} -- because the gap rows are what tell this rule from the closed-set one
# it replaces: 5 and 4 were refused under that reading and MUST decode under this
# one. Both edges of each implied width are probed on each side, so a bound taken
# from the constants' hull (0..10, far narrower than the i8) fails here.
#
# Nothing is corelib-blocked: every element arrives through a per-element
# callback, so the bound runs on the raw accumulator ahead of any store.
echo "==> enum/bitfield: the declared width binds (S1, generator#516)"
{ echo "version: 1"; echo "messages:"; } > "$WORK/closed.yaml"
python3 "$ROOT/tests/conformance/lib/check_declared_width_kinds.py" --emit-schema >> "$WORK/closed.yaml"
gen "$WORK/closed.yaml" "$WORK/closed"
ln -s "$WORK/ex/node_modules" "$WORK/closed/node_modules"
python3 "$ROOT/tests/conformance/lib/check_declared_width_kinds.py" "typescript" \
    --cwd "$WORK/closed" --status-verb status \
    --stream-verb streamdecode --stream-invalid-pattern 'INVALID_MSG' \
    -- "$TH"

# Native arrays at every length, for every element kind (generator#550). The
# array hand-off (corelib-ts#177) is the ONLY way an array's elements reach a
# visitor here -- the per-element callbacks are gone -- so an array kind the
# generated visitor fails to offer a destination for decodes as EMPTY rather
# than failing to compile, at every position, silently.
#
# Nothing in this suite reached that before. example.yaml declares its native
# arrays at count 2..8, and the shared vectors carry no long array at all, so
# every array the suite decoded was short, bounded and of one of five kinds.
#
# The shared driver prints its own schema and fills EVERY field of one message
# per round, which is what makes the shared destinations assertable: a scratch
# buffer, a target object or a count register that one array leaves dirty for
# the next is invisible to a suite that decodes them apart.
#
# Both decode surfaces, because `streamdecode` drips the message in ONE BYTE per
# feed -- so every element of a 257-element array becomes a suspend/resume
# boundary, which is the half of the fill that can actually be wrong.
echo "==> native arrays round-trip at every length, for every element kind (generator#550)"
printf 'version: 1\nmessages:\n' > "$WORK/arrlen.yaml"
python3 "$ROOT/tests/conformance/lib/check_array_lengths.py" --emit-schema >> "$WORK/arrlen.yaml"
gen "$WORK/arrlen.yaml" "$WORK/arrlen"
ln -s "$WORK/ex/node_modules" "$WORK/arrlen/node_modules"
tsc_strict "$WORK/arrlen"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_array_lengths.py" "typescript" \
        --cwd "$WORK/arrlen" --int64-json string --verb "$surface" -- "$TH"
done
# ...and the same shapes under the two Long modes, where a 64-bit array is a
# `Long[]` rather than a `bigint[]` and therefore takes a different destination
# entirely (`longs`, no bigint materialised at all). The mode changes every
# 64-bit position, so a round trip in the default mode speaks for neither.
for mode in long number; do
    gen "$WORK/arrlen.yaml" "$WORK/arrlen-$mode" "$WORK/cfg_$mode.yaml"
    ln -s "$WORK/ex/node_modules" "$WORK/arrlen-$mode/node_modules"
    tsc_strict "$WORK/arrlen-$mode"
    # Both verbs, as the default-mode run above: `streamdecode` is the half that
    # drips one byte per feed, and its Long/number destinations are separate arms.
    for surface in decode streamdecode; do
        python3 "$ROOT/tests/conformance/lib/check_array_lengths.py" "typescript int64: $mode" \
            --cwd "$WORK/arrlen-$mode" --int64-json string --verb "$surface" -- "$TH"
    done
done

# An over-bound value is refused at encode (ARCHITECTURE §9.6; generator#656): a
# string or blob past `maxlen`, an array past `maxcount`, a scalar past its width.
# The shared driver prints its own schema; its KNOWN_GAP lists what still fails.
echo "==> an over-bound value is refused at encode (generator#656)"
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" --self-test
printf 'version: 1\nmessages:\n' > "$WORK/encbnd.yaml"
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" --emit-schema >> "$WORK/encbnd.yaml"
gen "$WORK/encbnd.yaml" "$WORK/encbnd"
ln -s "$WORK/ex/node_modules" "$WORK/encbnd/node_modules"
tsc_strict "$WORK/encbnd"
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" "typescript" --backend typescript \
    --cwd "$WORK/encbnd" -- "$TH"
# ...and under the two Long modes, which change every 64-bit position.
for mode in long number; do
    gen "$WORK/encbnd.yaml" "$WORK/encbnd-$mode" "$WORK/cfg_$mode.yaml"
    ln -s "$WORK/ex/node_modules" "$WORK/encbnd-$mode/node_modules"
    tsc_strict "$WORK/encbnd-$mode"
    python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" "typescript int64: $mode" --backend "typescript-$mode" \
        --cwd "$WORK/encbnd-$mode" -- "$TH"
done

# Explicit empty is not absent (MESSAGE_SPEC §2; generator#645): an empty array,
# string or blob whose declared default is non-empty is a value, written as a
# zero-length one and read back empty; `{}` writes nothing and reads back as
# the defaults. The shared driver prints its own schema and asserts the exact
# bytes of each case.
echo "==> explicit empty is not absent (generator#645)"
printf 'version: 1\nmessages:\n' > "$WORK/emptyabs.yaml"
python3 "$ROOT/tests/conformance/lib/check_empty_vs_absent.py" --emit-schema >> "$WORK/emptyabs.yaml"
gen "$WORK/emptyabs.yaml" "$WORK/emptyabs"
ln -s "$WORK/ex/node_modules" "$WORK/emptyabs/node_modules"
tsc_strict "$WORK/emptyabs"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_empty_vs_absent.py" "typescript" \
        --cwd "$WORK/emptyabs" --verb "$surface" -- "$TH"
done
# ...and under the two Long modes: a 64-bit array is a different destination
# there, and so is its default, so the default mode speaks for neither.
for mode in long number; do
    gen "$WORK/emptyabs.yaml" "$WORK/emptyabs-$mode" "$WORK/cfg_$mode.yaml"
    ln -s "$WORK/ex/node_modules" "$WORK/emptyabs-$mode/node_modules"
    tsc_strict "$WORK/emptyabs-$mode"
    for surface in decode streamdecode; do
        python3 "$ROOT/tests/conformance/lib/check_empty_vs_absent.py" "typescript int64: $mode" \
            --cwd "$WORK/emptyabs-$mode" --verb "$surface" -- "$TH"
    done
done

# A destination handed to the Decoder is reset before the first byte (generator#754):
# absence fires no callback, so without that every field the new message omits
# would keep the older message's value. The shared driver prints its own schema,
# forges every image itself, and decodes each into a destination already holding
# every other one -- the empty message and a refused input included -- holding
# the result to a fresh decode as data and byte for byte. The schema has a 64-bit
# field, so the leg runs in every int64 mode.
echo "==> decode into a reused destination equals a fresh decode (generator#754, #760)"
printf 'version: 1\nmessages:\n' > "$WORK/reuse.yaml"
python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" --self-test || exit 1
python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" --emit-schema >> "$WORK/reuse.yaml"
for mode in bigint long number; do
    gen "$WORK/reuse.yaml" "$WORK/reuse-$mode" "$WORK/cfg_$mode.yaml"
    ln -s "$WORK/ex/node_modules" "$WORK/reuse-$mode/node_modules"
    tsc_strict "$WORK/reuse-$mode"
    for verb in reusedecode trydecodeinto; do
        python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" "typescript int64: $mode ($verb)" \
            --verb "$verb" --cwd "$WORK/reuse-$mode" -- "$TH" || exit 1
    done
done

# tryDecode(bytes, out) writes over the storage the destination already holds
# (generator#760). The value is the driver's business above; what it cannot see
# is the STORAGE: reuse_storage_check.ts proves the arrays, buffers and element
# objects are the ones the previous decode left, that every prefix of every image
# reads as a fresh decode of it -- the field the cut lands in included, which is
# where storage written in place would show the older message -- and that a
# receiver cap hit inside an array leaves none of the held array's tail. Its
# schema has the shapes the driver's has not (blob arrays, an unbounded blob and
# string array, boolean / enum / 64-bit / fp64 arrays, a row of strings, a nested
# struct holding storage), generated with tight caps so the receiver-cap path is
# the one exercised; the 64-bit array makes it mode-sensitive.
echo "==> tryDecode writes over the destination's storage, never its values (generator#760)"
cat > "$WORK/cfg_store.yaml.in" <<'YAML'
generic: { emit: project, max_dyn_array_count: 4, max_dyn_string_len: 8, max_dyn_blob_len: 8 }
YAML
for mode in bigint long number; do
    { cat "$WORK/cfg_store.yaml.in"; printf 'targets: { typescript: { int64: %s } }\n' "$mode"; } > "$WORK/cfg_store_$mode.yaml"
    gen "$ROOT/tests/conformance/typescript/reuse_storage.yaml" "$WORK/store-$mode" "$WORK/cfg_store_$mode.yaml"
    ln -s "$WORK/ex/node_modules" "$WORK/store-$mode/node_modules"
    # Dropped in before the typecheck, so tsc checks it against this mode's API.
    cp "$ROOT/tests/conformance/typescript/reuse_storage_check.ts" "$WORK/store-$mode/"
    tsc_strict "$WORK/store-$mode"
    ( cd "$WORK/store-$mode" && npx tsx reuse_storage_check.ts ) \
        || { echo "FAIL: tryDecode storage reuse (int64: $mode)"; exit 1; }
done

# MESSAGE_SPEC §7.4 -- a field id REPEATED inside one scope (generator#523). The
# rule has two halves and this checks BOTH on one message: a re-opened SEQUENCE
# continues its scope, so struct/union members MERGE and unrecurring children are
# retained, while an ARRAY WRAPPER *is* the value of its field and a later
# occurrence REPLACES it whole -- at every array position the shape offers,
# including a wrapper row (array<array<string>>) and one level deeper.
#
# A shared DRIVER rather than a shared vector, because §7.4 opens by forbidding
# producers to emit a repeated id: no encoder in the family will ever produce
# these bytes, so the driver forges them itself. Until it existed the only guard
# was rust's, and the family had drifted -- rust, go, zig, dart and python all
# merged a wrapper row where c, cpp, cs, java, kotlin and ts replaced it.
echo "==> §7.4 repeated id: wrappers replace, scopes merge (generator#523)"
printf 'version: 1\nmessages:\n' > "$WORK/repeated.yaml"
python3 "$ROOT/tests/conformance/lib/check_repeated_id.py" --emit-schema >> "$WORK/repeated.yaml"
gen "$WORK/repeated.yaml" "$WORK/repeated"
ln -s "$WORK/ex/node_modules" "$WORK/repeated/node_modules"
python3 "$ROOT/tests/conformance/lib/check_repeated_id.py" "TypeScript" \
    --cwd "$WORK/repeated" -- "$TH"

# MESSAGE_SPEC §4.2 / §7.4.1 (generator#608): a union holds exactly ONE option.
# A fresh one holds default_id at that option's default; a held option other
# than default_id is written even at its own default (a struct/union/wrapper
# option as a present frame); on decode the last correctly-typed option wins, a
# §7.3-skipped or unknown id never switches, and several children or re-opened
# frames are legal. The driver forges the frames no encoder emits and prints its
# own schema.
#
# Per int64 mode, each generated on its own: the `q` union holds a u64 and an
# i64 option, so the three runs execute different code (a bigint, a Long with
# its (low, high) omission test, a number). The 64-bit values go in as decimal
# STRINGS (--int64-json string): JSON.parse rounds a bare integer above 2^53
# before fromJSON sees it, and fromJSON reads a string through BigInt() in every
# mode. `number` holds a 64-bit scalar in a double, documented as lossy above
# 2^53, so it runs with --int64-safe.
#
# --sizes 1: one split is enough for this table; the sweep over chunk sizes is
# check_chunk_invariance.py's.
#
# union_api_check.ts then drives the generated union API itself (accessors,
# select-if-not-held, what a real switch builds and releases, clear()), which
# no wire comparison reaches.
echo "==> §4.2/§7.4.1 tagged unions: one option held, last option wins (generator#608)"
python3 "$ROOT/tests/conformance/lib/check_union.py" --emit-schema > "$WORK/union.yaml"
for mode in bigint long number; do
    gen "$WORK/union.yaml" "$WORK/union-$mode" "$WORK/cfg_$mode.yaml"
    ln -s "$WORK/ex/node_modules" "$WORK/union-$mode/node_modules"
    # Dropped in before the typecheck, so tsc checks it against this mode's API.
    cp "$ROOT/tests/conformance/typescript/union_api_check.ts" "$WORK/union-$mode/"
    tsc_strict "$WORK/union-$mode"
    safe=""
    [ "$mode" = number ] && safe="--int64-safe"
    python3 "$ROOT/tests/conformance/lib/check_union.py" "TypeScript int64: $mode" \
        --int64-json string $safe --sizes 1 \
        --cwd "$WORK/union-$mode" -- "$TH"
    ( cd "$WORK/union-$mode" && npx tsx union_api_check.ts ) \
        || { echo "FAIL: union API (int64: $mode)"; exit 1; }
done

# MESSAGE_SPEC §7.3 before §7.1 (generator#627): a mistyped array element past
# the schema `maxcount` is SKIPPED and a correctly typed one is INVALID, at a
# one-level array and at a row of an array of arrays (wrapper, enum, boolean,
# depth 3). The corelib collectors order the two tests themselves; the driver
# keeps every backend's row path to the same order. It prints its own schema.
# One run, default mode: the schema has no 64-bit field, so the projects of the
# three `int64` modes are byte-identical and a loop over them would execute one
# code path three times. If a 64-bit field is ever added to that schema, run it
# per mode like the union driver above. `--sizes 1`: one split is enough for this
# table; the sweep over chunk sizes is check_chunk_invariance.py's.
echo "==> §7.3 before §7.1: a mistyped element past the bound is skipped (generator#627)"
python3 "$ROOT/tests/conformance/lib/check_skip_before_bound.py" --emit-schema > "$WORK/sbb.yaml"
gen "$WORK/sbb.yaml" "$WORK/sbb"
ln -s "$WORK/ex/node_modules" "$WORK/sbb/node_modules"
tsc_strict "$WORK/sbb"
python3 "$ROOT/tests/conformance/lib/check_skip_before_bound.py" "TypeScript" --sizes 1 \
    --cwd "$WORK/sbb" -- "$TH"

# CORELIB_PLAN §4.9/§6.2 (generator#646): MAX_DEPTH is 255.
# This backend tracks the decode scope in generated code beside the
# corelib's depth counter, so the two have to agree on the boundary.
# Bound and skipped levels together reach 255 and decode with every field after the
# unwind intact; 256 is INVALID, closed or not; 300 shallow unwinds do not
# accumulate depth. The driver builds its own bytes and prints its own schema.
echo "==> MAX_DEPTH 255: bound + skipped levels decode, 256 is INVALID (generator#646)"
python3 "$ROOT/tests/conformance/lib/check_max_depth.py" --emit-schema > "$WORK/deep.yaml"
gen "$WORK/deep.yaml" "$WORK/deep"
ln -s "$WORK/ex/node_modules" "$WORK/deep/node_modules"
tsc_strict "$WORK/deep"
python3 "$ROOT/tests/conformance/lib/check_max_depth.py" "TypeScript" \
    --sizes 1 --cwd "$WORK/deep" --status-verb status --stream-invalid-pattern 'finish=INVALID_MSG' \
    -- "$TH"

# CORELIB_PLAN §4.4 (generator#644): every non-zero boolean reads as true and
# re-encodes as 1, with no width bound -- 2, 256 and 2^64-1 included. The driver
# re-tags the corelib's shared `boolean_tolerant` vectors onto every boolean
# position of its own schema (scalar, array, struct, row, depth-3 row, union arm),
# checks the decode and the re-encode, and prints that schema. Both decode
# surfaces; no vector is skipped.
# One run, default mode: the schema has no 64-bit field, so the projects of the
# three `int64` modes are byte-identical and a loop over them would run one code path
# three times.
echo "==> booleans §4.4: non-zero is true, re-encoded as 1 (generator#644)"
python3 "$ROOT/tests/conformance/lib/check_boolean_tolerant.py" --emit-schema > "$WORK/booltol.yaml"
gen "$WORK/booltol.yaml" "$WORK/booltol"
ln -s "$WORK/ex/node_modules" "$WORK/booltol/node_modules"
tsc_strict "$WORK/booltol"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_boolean_tolerant.py" "TypeScript" \
        "$CORELIB/assets/test_vectors.json" --verb "$surface" \
        --cwd "$WORK/booltol" -- "$TH"
done

# Nested defaults (generator#609): absence reads as the schema's defaults at every
# depth and inside a struct array's element -- asserted against the driver's own
# schema, never this harness's baseline.
echo "==> nested defaults: absence reads as the schema's defaults (generator#609)"
printf 'version: 1\nmessages:\n' > "$WORK/defaults.yaml"
python3 "$ROOT/tests/conformance/lib/check_defaults.py" --emit-schema >> "$WORK/defaults.yaml"
# Per int64 mode, each generated on its own: the 64-bit defaults (u64 max, i64 min)
# are compared by different code in a bigint, a Long and a number. They go in as
# decimal STRINGS (--int64-json string, as for check_union.py); `number` is lossy
# above 2^53, so it runs with --int64-safe, which leaves the 64-bit fields out.
for mode in bigint long number; do
    gen "$WORK/defaults.yaml" "$WORK/defaults-$mode" "$WORK/cfg_$mode.yaml"
    ln -s "$WORK/ex/node_modules" "$WORK/defaults-$mode/node_modules"
    safe=""
    [ "$mode" = number ] && safe="--int64-safe"
    python3 "$ROOT/tests/conformance/lib/check_defaults.py" "TypeScript int64: $mode" \
        --int64-json string $safe \
        --cwd "$WORK/defaults-$mode" -- "$TH"
done

# A message with NO fields round-trips (generator#738): MESSAGE_SPEC §2 makes the
# all-default message the empty byte string, so `payload: {}` is a legal schema --
# the ping, the keep-alive -- and nothing in tests/ or examples/ had one, which is
# why eleven backends had eleven answers to it: an abort, a throw, a generator
# panic, a harness that would not compile. The shared driver prints its own schema.
echo "==> empty payload: the ping encodes to nothing and decodes from nothing (generator#738)"
printf 'version: 1\nmessages:\n' > "$WORK/emptypl.yaml"
python3 "$ROOT/tests/conformance/lib/check_empty_payload.py" --emit-schema >> "$WORK/emptypl.yaml"
gen "$WORK/emptypl.yaml" "$WORK/emptypl"
ln -s "$WORK/ex/node_modules" "$WORK/emptypl/node_modules"
tsc_strict "$WORK/emptypl"
python3 "$ROOT/tests/conformance/lib/check_empty_payload.py" "typescript" \
    --cwd "$WORK/emptypl" -- "$TH"

# Float defaults (generator#636): a float is compared with its default by bit
# pattern, so -0.0 is written next to a default of 0. The expectations are wire
# byte literals in the driver; its KNOWN_GAP lists what still fails.
echo "==> float default compared by bit pattern (generator#636)"
printf 'version: 1\nmessages:\n' > "$WORK/fdef.yaml"
python3 "$ROOT/tests/conformance/lib/check_float_default.py" --emit-schema >> "$WORK/fdef.yaml"
for mode in bigint long number; do
    gen "$WORK/fdef.yaml" "$WORK/fdef-$mode" "$WORK/cfg_$mode.yaml"
    ln -s "$WORK/ex/node_modules" "$WORK/fdef-$mode/node_modules"
    python3 "$ROOT/tests/conformance/lib/check_float_default.py" "TypeScript int64: $mode" --backend typescript \
        --cwd "$WORK/fdef-$mode" -- "$TH"
done

# Every generated project in the run, typechecked under $TSC_STRICT (ARCHITECTURE
# §12 gate 9). Several legs only RUN their project through tsx, which does not
# typecheck, so they are swept here rather than trusted to a per-leg call: the
# sweep covers $WORK, so a block added above is covered the day it is written.
# Projects a leg already checked are not checked twice; only a cloned corelib is
# left out. A project with no node_modules cannot resolve the corelib, and is a
# failure rather than something to skip.
echo "==> tsc $TSC_STRICT: every generated project"
_swept=0
_total=0
for cfg in $(find "$WORK" -name tsconfig.json -not -path '*/node_modules/*' -not -path "$WORK/corelib/*" | sort); do
    dir=$(dirname "$cfg")
    _total=$((_total + 1))
    grep -qxF "$dir" "$WORK/tsc-checked" 2>/dev/null && continue
    [ -e "$dir/node_modules" ] \
        || { echo "FAIL: ${dir#"$WORK"/} has no node_modules to typecheck against"; exit 1; }
    tsc_strict "$dir"
    _swept=$((_swept + 1))
done
[ "$_total" -gt 0 ] || { echo "FAIL: the tsc sweep found no generated project"; exit 1; }
echo "==> tsc: $_total projects clean ($_swept checked only by the sweep)"

# The backend's own Go tests, unfiltered, with the toolchain present: the ones
# gated on a real prettier have nothing to drive without it, and $PRETTIER_ABSENT
# is what lets those -- and only those -- skip (tests/conformance/lib/
# backend_tests.sh). This package needs no corelib; the variable is passed for
# the helper's signature.
run_backend_tests generators/typescript SOFAB_TS_CORELIB "$CORELIB" "$PRETTIER_ABSENT"

# Gate 10 (ARCHITECTURE §12): what a user receives when they ASK for the format
# pass -- `--format=require` -- must satisfy prettier at the pinned version, so
# their own `prettier --check .` over a tree holding generated code leaves it
# alone.
#
# This is its own tree. Everything above is generated with --format=off, the
# default, because that is the code a user gets without asking and therefore the
# code that has to typecheck, build and round-trip. Here the same schemas are
# generated once more, formatted, over every shape this suite has: the example,
# the conformance schema, every corpus and realworld definition, and one project
# per config a leg above used -- the int64 modes above all, which change every
# 64-bit position in the output. A tree of its own also means the gate sees
# generated files ONLY: this suite drops hand-written .ts fixtures
# (stream_check.ts, typecheck64.ts) into the generated projects it builds, and
# holding the harness to prettier would be checking the wrong thing.
echo "==> gate 10: regenerating every schema with the format pass"
format_gen typescript "$WORK/fmt/ex" --config "$WORK/cfg.yaml" --in "$ROOT/examples/messages/example.yaml"
format_gen typescript "$WORK/fmt/conf" --config "$WORK/cfg.yaml" --in "$WORK/conf.yaml"
format_gen typescript "$WORK/fmt/fill" --config "$WORK/cfg.yaml" --in "$ROOT/tests/conformance/lib/maxsize_fill.yaml"
format_gen typescript "$WORK/fmt/lim" --config "$WORK/cfg_lim.yaml" --in "$WORK/dyn.yaml"
format_gen typescript "$WORK/fmt/wlim" --config "$WORK/cfg_wlim.yaml" --in "$WORK/wrap.yaml"
format_gen typescript "$WORK/fmt/growth" --config "$WORK/cfg_lim.yaml" --in "$WORK/growth.yaml"
format_gen typescript "$WORK/fmt/closed" --config "$WORK/cfg.yaml" --in "$WORK/closed.yaml"
format_gen typescript "$WORK/fmt/arrlen" --config "$WORK/cfg.yaml" --in "$WORK/arrlen.yaml"
format_gen typescript "$WORK/fmt/repeated" --config "$WORK/cfg.yaml" --in "$WORK/repeated.yaml"
format_gen typescript "$WORK/fmt/tables" --config "$WORK/cfg_tables.yaml" --in "$WORK/tables.yaml"
# The per-mode projects of run_variant: same schemas, the two non-default modes.
for mode in long number; do
    format_gen typescript "$WORK/fmt/ex-$mode" --config "$WORK/cfg_$mode.yaml" --in "$ROOT/examples/messages/example.yaml"
    format_gen typescript "$WORK/fmt/conf-$mode" --config "$WORK/cfg_$mode.yaml" --in "$WORK/conf.yaml"
    format_gen typescript "$WORK/fmt/fill-$mode" --config "$WORK/cfg_$mode.yaml" --in "$ROOT/tests/conformance/lib/maxsize_fill.yaml"
    format_gen typescript "$WORK/fmt/lim-$mode" --config "$WORK/v-$mode/cfg_lim.yaml" --in "$WORK/dyn.yaml"
    format_gen typescript "$WORK/fmt/wlim-$mode" --config "$WORK/v-$mode/cfg_wlim.yaml" --in "$WORK/wrap.yaml"
    format_gen typescript "$WORK/fmt/refusal-$mode" --config "$WORK/v-$mode/cfg_refusal.yaml" --in "$WORK/refusal.yaml"
    format_gen typescript "$WORK/fmt/tables-$mode" --config "$WORK/v-$mode/cfg_tables.yaml" --in "$WORK/tables.yaml"
done
for mode in bigint long number; do
    format_gen typescript "$WORK/fmt/union-$mode" --config "$WORK/cfg_$mode.yaml" --in "$WORK/union.yaml"
    format_gen typescript "$WORK/fmt/i64-$mode" --config "$WORK/cfg_$mode.yaml" --in "$WORK/i64.yaml"
    format_gen typescript "$WORK/fmt/arrlen-$mode" --config "$WORK/cfg_$mode.yaml" --in "$WORK/arrlen.yaml"
done
format_gen_corpus typescript "$WORK/fmt" --config "$WORK/cfg.yaml"
format_gen_corpus typescript "$WORK/fmt-long" --config "$WORK/cfg_long.yaml"
format_gen_corpus typescript "$WORK/fmt-number" --config "$WORK/cfg_number.yaml"
check_format typescript "$WORK/fmt" "$WORK/fmt-long" "$WORK/fmt-number"

echo "PASS"
