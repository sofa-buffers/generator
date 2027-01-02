#!/usr/bin/env sh
# Reproducible Zig conformance harness: generate -> zig build -> round-trip ->
# byte-exact shared-vector conformance, against corelib-zig (the max-speed
# port: allocation-free streaming encoder, contiguous decode into a message that
# owns its bytes).
#
# Usage: tests/conformance/zig/run.sh [corelib-zig]
#   (or set $SOFAB_ZIG_CORELIB)
# Requires: go, zig (0.16+), git, python3.
set -eu

# Corelib checkout + ref pinning (docs/CI.md).
. "$(dirname "$0")/../lib/corelib.sh"
. "$(dirname "$0")/../lib/maxsize_fill.sh"
# Backend Go tests against the real corelib (lib/backend_tests.sh).
. "$(dirname "$0")/../lib/backend_tests.sh"
. "$(dirname "$0")/../lib/max_message_size.sh"
. "$(dirname "$0")/../lib/stream_encode.sh"
# The header_limits / invalid_utf8 side tables (generator#651).
. "$(dirname "$0")/../lib/tables.sh"
# Every corpus + realworld message, round-tripped (generator#655).
. "$(dirname "$0")/../lib/corpus_roundtrip.sh"
# Generated code against the canonical formatter (ARCHITECTURE §12).
. "$(dirname "$0")/../lib/check_format.sh"

ROOT=$(cd "$(dirname "$0")/../../.." && pwd)
CORELIB="${1:-${SOFAB_ZIG_CORELIB:-}}"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

if [ -z "$CORELIB" ]; then
    clone_corelib corelib-zig "$WORK/corelib"
    CORELIB="$WORK/corelib"
fi
# build.zig.zon path dependencies must be relative to the build root, so every
# generated project points at a sibling symlink to the corelib checkout.
CORELIB=$(cd "$CORELIB" && pwd)
ln -sfn "$CORELIB" "$WORK/corelib-link"
log_corelib corelib-zig "$CORELIB"
log_vectors corelib-zig "$CORELIB"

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

printf 'generic: { emit: project }\n' > "$WORK/cfg.yaml"

# zig_gen DEF OUT-DIR [CFG] -- generate a project and point it at the corelib.
# The relative depth of the corelib symlink depends on the output nesting, so
# the placeholder is resolved with a computed relative path.
zig_gen() {
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "${3:-$WORK/cfg.yaml}" --lang zig --in "$1" --out "$2" )
    rel=$(python3 -c "import os,sys; print(os.path.relpath(sys.argv[1], sys.argv[2]))" "$WORK/corelib-link" "$2")
    sed -i "s#\${SOFAB_ZIG_CORELIB}#$rel#" "$2/build.zig.zon"
}

# Hermetic caches (both builders): CI zig setups (mlugg/setup-zig) restore a
# shared zig cache across runs, and every generated package carries the same
# build.zig.zon name + fingerprint (one package identity) - a restored or shared
# cache can then serve a stale harness for an A/B pair that differs only in
# generator config (seen on the #102 lim/nolim projects: the no-limits harness
# rejected with LimitExceeded). A per-project local cache and a per-WORK global
# cache key every build to this run only.

# zig_build DEF OUT-DIR [CFG] -- generate and build a harness that is EXECUTED
# below. zig is the maxspeed port, so the binaries that actually run are built
# the way they ship: --release=fast, safety checks off.
zig_build() {
    zig_gen "$1" "$2" "${3:-}"
    ( cd "$2" && zig build --release=fast --cache-dir .zig-cache --global-cache-dir "$WORK/zig-global-cache" )
}

# zig_build_all DEF OUT-DIR -- zig_build, with every public declaration of
# message.zig referenced first. Zig analyses only what something reaches, and a
# name clash that is not a duplicate declaration -- an "ambiguous reference" in
# a size constant or an accessor nothing calls -- would otherwise build clean.
# The collision schemas use it; the reference block goes into the harness only,
# never into generated code a user keeps.
zig_build_all() {
    zig_gen "$1" "$2"
    cat >> "$2/src/main.zig" <<'ZIG'

// run.sh (zig_build_all): force semantic analysis of every public declaration.
comptime {
    _refAll(message);
}
fn _refAll(comptime T: type) void {
    @setEvalBranchQuota(1_000_000);
    inline for (comptime std.meta.declarations(T)) |d| {
        const v = @field(T, d.name);
        _ = &v;
        if (@TypeOf(v) == type) switch (@typeInfo(v)) {
            .@"struct", .@"union", .@"enum" => _refAll(v),
            else => {},
        };
    }
}
ZIG
    ( cd "$2" && zig build --release=fast --cache-dir .zig-cache --global-cache-dir "$WORK/zig-global-cache" )
}

# zig_typecheck DEF OUT-DIR [CFG] -- generate and build in Debug, skipping the
# LLVM optimisation pipeline (measured ~7x faster per project, and the corpus is
# 21 of the harness's 28 builds). The corpus asserts that every definition
# produces code that builds, and runs its harness for the round trip of every
# message (generator#655); the Debug build keeps the safety checks on. The peer
# harnesses draw the same line: rust builds its projects with `cargo build -q`
# (no --release), cpp checks its compile-only headers with `g++ -fsyntax-only`.
zig_typecheck() {
    zig_gen "$1" "$2" "${3:-}"
    ( cd "$2" && zig build --cache-dir .zig-cache --global-cache-dir "$WORK/zig-global-cache" )
}

echo "==> generating + building example + conformance projects"
zig_build "$ROOT/examples/messages/example.yaml" "$WORK/ex"
zig_build "$WORK/conf.yaml" "$WORK/conf"

# MAX_SIZE fill check (ARCHITECTURE §9.6): MAX_SIZE sizes the encode buffer, so a
# fully filled message must fit it AND reach it exactly.
echo "==> MAX_SIZE fill check"
zig_build "$ROOT/tests/conformance/lib/maxsize_fill.yaml" "$WORK/fill"
check_maxsize_constant zig "$WORK/fill/src/message.zig" \
    "pub const MAX_SIZE: usize = $SOFAB_MAXSIZE_FILL_BYTES;\$"
check_maxsize_fill zig "$WORK/fill/zig-out/bin/harness" encode fill
check_maxsize_overfill zig "$WORK/fill/zig-out/bin/harness" encode fill
check_maxsize_fill_decode zig "$WORK/fill/zig-out/bin/harness" decode fill
check_maxsize_fill_decode zig/stream "$WORK/fill/zig-out/bin/harness" streamdecode fill

echo "==> JSON encode -> decode round-trip"
IN='{"someu8":200,"someu16":4242,"someu32":3000000,"someu64":18446744073709551614,"somei8":-42,"somei16":31000,"somei32":123456789,"somei64":-9223372036854775807,"somefp32":1.5,"somefp64":-2.5,"somebool":false,"somestring":"round trip","someblob":[1,2,3,4],"someenum":33,"somebitfield":1,"someuintarray":[9,8,7,6],"someintarray":[-1,-2,-3,-4,-5],"somefloatarray":[0.5,0.25,-0.75],"somestringarray":["a","bb","ccc"],"someblobarray":[[1],[2,3]],"somestruct":{"nestedint":12,"nestedstring":"deep","nestedstruct":{"deepint":99}},"someunion":{"option1":4242},"somestructwitharray":{"label":"lbl","values":[9,9,9,9]},"somestructarray":[{"x":1,"y":2},{"x":-3,"y":-4}],"somematrix":[[1,2,3,4],[5,6,7,8]],"someunionarray":[{"asint":7},{"asint":-8}],"someenumarray":[1,0,2,1],"someboolarray":[false,false,true],"somebitfieldarray":[1,2,3],"somemap":[{"key":"k","value":5}]}'
OUT=$(printf '%s' "$IN" | "$WORK/ex/zig-out/bin/harness" encode myfirstmessage | "$WORK/ex/zig-out/bin/harness" decode myfirstmessage)
echo "$OUT" | grep -q '"someu64":18446744073709551614' || { echo "FAIL: u64 round-trip"; exit 1; }
echo "$OUT" | grep -q '"deepint":99' || { echo "FAIL: nested struct round-trip"; exit 1; }
echo "$OUT" | grep -q '"someblob":\[1,2,3,4\]' || { echo "FAIL: blob round-trip"; exit 1; }
# somestringarray declares maxcount: 5, but `maxcount` is a CAPACITY, never a length
# (MESSAGE_SPEC S3, documentation af536c4): the wire carries 0..5 elements and
# the wire count IS the length. Three strings in, three strings back -- nothing
# is filled in at [M, N). The five-element form asserted here before pinned the
# superseded fixed-length reading of `maxcount`.
echo "$OUT" | grep -q '"somestringarray":\["a","bb","ccc"\]' || { echo "FAIL: string array round-trip (maxcount:5 is a capacity, not a length)"; exit 1; }
echo "$OUT" | grep -q '"somefp32":1.5' || { echo "FAIL: fp32 round-trip"; exit 1; }
echo "==> round-trip OK"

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
OUT2=$(printf '%s' "$FULL" | "$WORK/ex/zig-out/bin/harness" encode myfirstmessage | "$WORK/ex/zig-out/bin/harness" decode myfirstmessage)
python3 "$ROOT/tests/conformance/lib/json_equal.py" "$FULL" "$OUT2" \
    --label "Zig: the whole message round-trips to itself" || exit 1
echo "==> full-message round-trip OK ($(python3 -c "import json,sys;print(len(json.loads(sys.argv[1])))" "$FULL") fields compared as data)"
# Every field must sit OFF its schema default, or the round trip above compares
# a default with itself and cannot tell a working decode from a broken one.
BASE=$(printf '%s' '{}' | "$WORK/ex/zig-out/bin/harness" encode myfirstmessage | "$WORK/ex/zig-out/bin/harness" decode myfirstmessage)
python3 "$ROOT/tests/conformance/lib/check_nondefault.py" "$BASE" "$FULL" \
    --label "zig: round-trip fixture" || exit 1
echo "==> round-trip fixture OK (no field sits on its schema default)"

# Decode into a REUSED destination (decoder(out, alloc), generator#784). out is
# reset to the schema defaults before the first chunk, so it must read exactly as
# a fresh decode: every fixture -- the full one above, two sparse ones and the
# empty payload -- is decoded into a destination already holding every other one,
# and once more with each malformed tail, where it must hold the fields decoded
# before the error and none of the older message's. The sparse fixtures are go's:
# fields out and at their default, shorter arrays, another union option, the blob
# out (`short`) or empty (`other`). Then the driver's own schema, every image
# forged by the driver: a field of each shape a reset has to put back.
echo "==> a reused destination reads as a fresh decode (generator#784)"
python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" --self-test || exit 1
python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" "zig: example.yaml" \
    --msg myfirstmessage \
    --fixture "full=$FULL" \
    --fixture 'short={"someu8":9,"someuintarray":[5],"somestringarray":["z"],"somestructarray":[{"x":0,"y":0},{"x":5,"y":0}],"somematrix":[[],[3]],"someunion":{"option3":{"unionstructint":4,"unionstructbool":true}},"someboolarray":[true],"somestruct":{"nestedint":1}}' \
    --fixture 'other={"somestring":"s","someblob":[],"someintarray":[],"someunion":{"option2":"two"},"someunionarray":[{"asstring":"q"}],"somemap":[{"key":"k","value":0}],"somestructwitharray":{"values":[]}}' \
    -- "$WORK/ex/zig-out/bin/harness" || exit 1
printf 'version: 1\nmessages:\n' > "$WORK/reuse.yaml"
python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" --emit-schema >> "$WORK/reuse.yaml"
zig_build "$WORK/reuse.yaml" "$WORK/reuse" >/dev/null
python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" "zig: own schema" \
    -- "$WORK/reuse/zig-out/bin/harness" || exit 1

# `maxcount` is a CAPACITY, never a length (MESSAGE_SPEC S3, documentation af536c4).
# someuintarray declares maxcount: 4 (id 15 -> header 0x7b). Two things follow, and
# both are asserted here because each was the opposite before:
#   - the wire count M IS the length: a 2-element wire decodes to 2 elements, not
#     to 4 with the tail refilled from the schema count;
#   - nothing that carries the length may be elided: [1,2,0,0] keeps its trailing
#     default run on the wire and round-trips unchanged, instead of collapsing to
#     the 2-element [1,2] that the decoder then padded back out.
echo "==> count:N native array carries its length (MESSAGE_SPEC S3)"
printf '\173\002\001\002' > "$WORK/shortcount.bin"
OUT=$("$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/shortcount.bin") \
    || { echo "FAIL: a wire count below the schema count must decode"; exit 1; }
echo "$OUT" | grep -q '"someuintarray":\[1,2\]' || { echo "FAIL: M < N must decode as M elements, not be filled to N; got: $OUT"; exit 1; }
OUT=$(printf '%s' '{"someuintarray":[1,2,0,0]}' | "$WORK/ex/zig-out/bin/harness" encode myfirstmessage \
    | "$WORK/ex/zig-out/bin/harness" decode myfirstmessage) \
    || { echo "FAIL: trailing-default array must round-trip"; exit 1; }
echo "$OUT" | grep -q '"someuintarray":\[1,2,0,0\]' || { echo "FAIL: a trailing default run must stay on the wire; got: $OUT"; exit 1; }
echo "==> count-is-capacity OK"

# Over-count scalar array (generator#100): someuintarray declares maxcount: 4
# (id 15 -> header 0x7b = 15<<3 | unsigned-array). 5 wire elements MUST be
# INVALID per MESSAGE_SPEC 3+7 (decode exits non-zero); exactly 4 still decode.
echo "==> over-count scalar array must reject (generator#100)"
printf '\173\005\001\002\003\004\005' > "$WORK/overcount.bin"
printf '\173\004\001\002\003\004' > "$WORK/control.bin"
if "$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/overcount.bin" >/dev/null 2>&1; then
    echo "FAIL: over-count scalar array (5 > count 4) must be INVALID"; exit 1
fi
"$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/control.bin" >/dev/null || { echo "FAIL: control (count == 4) must decode"; exit 1; }
echo "==> over-count reject OK"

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
echo "==> fixlen-array subtype decides before the count bound (generator#259)"
printf '\215\001\005\101\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000' > "$WORK/fp64_at_fp32.bin"
printf '\215\001\005\040\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000' > "$WORK/fp32_overcount.bin"
"$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/fp64_at_fp32.bin" >/dev/null || { echo "FAIL: fp64 array at an fp32-declared id must be skipped, not bounded"; exit 1; }
if "$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/fp32_overcount.bin" >/dev/null 2>&1; then
    echo "FAIL: fp32 array with count 5 > 3 at its own id must stay INVALID"; exit 1
fi
echo "==> fixlen-array subtype ordering OK"

# ...and step 3 of that same order (CORELIB_PLAN S4.8.1, generator#411): a
# fixlen array whose subtype is neither fp32 nor fp64 -- a string, a blob, or a
# reserved 0x4-0x7 -- is INVALID, not a skip. The block above pins steps 4 and 5;
# step 3 sits before both, and before the schema: S4.8 admits no fixlen array of
# string or blob, so no schema could have declared one and the bytes are
# malformed whatever follows. Routing that into the S7.3 skip would accept a
# construct the format does not have -- and generated code could not notice,
# since its array arm only asks whether the announced kind is the one it
# declared and returns quietly when it is not.
#
# One shared driver for all eleven suites (ARCHITECTURE S12). It derives every
# fixture from the schema's own somefloatarray declaration, so the ids it writes
# and the values it asserts cannot drift from what the harness was built with.
#
# Run on BOTH decode surfaces. The verdict is the corelib's, taken at the
# fixlen_word, and several corelibs reach that word twice -- one arm for a
# whole-buffer decode and a separate one for the chunked path -- so a table that
# only ever ran the one-shot verb passes with the streaming copy mutated. This is
# the sweep the shared-vector and growth drivers beside it already do.
echo "==> a string/blob/reserved fixlen-array subtype is INVALID (generator#411)"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_fixlen_array_subtype.py" "zig" \
        --verb "$surface" --invalid-pattern 'InvalidMessage' \
        -- "$WORK/ex/zig-out/bin/harness"
done

# Over-count AND truncated: INVALID dominates INCOMPLETE (generator#216 / F-0032,
# MESSAGE_SPEC S5.2). someuintarray count 4; a header of 6 (> 4) then only 2
# elements + EOF is BOTH over-count and truncated. arrayBegin sets the sticky inv
# at the count header (before the elements), and decode() reads inv before
# .incomplete, so the outcome is InvalidMessage, not IncompleteMessage. Wire:
# 7b (id 15 unsigned-array) 06 (count 6) 01 02 (2 of 6 elements) <EOF>.
echo "==> over-count + truncation must be INVALID, not INCOMPLETE (generator#216)"
printf '\173\006\001\002' > "$WORK/overcount_trunc.bin"
if "$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/overcount_trunc.bin" >/dev/null 2>"$WORK/oct.err"; then
    echo "FAIL: over-count(6>4)+truncated must reject"; exit 1
fi
grep -q "InvalidMessage" "$WORK/oct.err" || { echo "FAIL: over-count(6>4)+truncated must be InvalidMessage; got:"; cat "$WORK/oct.err"; exit 1; }
# Precision control: an in-bound count (4 == bound) that is genuinely truncated
# (2 of 4 elements then EOF) is a clean truncation and MUST stay IncompleteMessage.
printf '\173\004\001\002' > "$WORK/incount_trunc.bin"
if "$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/incount_trunc.bin" >/dev/null 2>"$WORK/ict.err"; then
    echo "FAIL: in-bound(4==4)+truncated must reject"; exit 1
fi
grep -q "IncompleteMessage" "$WORK/ict.err" || { echo "FAIL: in-bound(4==4)+truncated must be IncompleteMessage; got:"; cat "$WORK/ict.err"; exit 1; }
echo "==> over-count/truncation ordering OK"

# ...and the same violation with the message cut RIGHT AFTER the word that
# carries it (MESSAGE_SPEC S5.2, generator#267). The over-maxlen is fully
# established by the fixlen length word -- 17 > maxlen 16 is decided by bytes
# already on the wire -- so running out of input cannot downgrade the verdict.
#
# The guard used to live in the PAYLOAD callback, which never fires for a message
# that ends here, so this reported INCOMPLETE. The corelib hook that announces a
# fixlen field at its length word is what makes the verdict available in time.
#
#   62      blob, field id 12 ((12<<3)|2)
#   8b 01   fixlen word: byte length 17, blob subtype -> ((17<<3)|3)
#   <EOF>   not one payload byte
echo "==> over-maxlen + truncation must be INVALID, not INCOMPLETE (generator#267)"
printf '\142\213\001' > "$WORK/overmaxlen_trunc.bin"
printf '\142\203\001' > "$WORK/inmaxlen_trunc.bin"
if "$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/overmaxlen_trunc.bin" >/dev/null 2>"$WORK/omt.err"; then
    echo "FAIL: over-maxlen(17>16)+truncated must reject"; exit 1
fi
grep -q "InvalidMessage" "$WORK/omt.err" || { echo "FAIL: over-maxlen(17>16)+truncated must be InvalidMessage; got:"; cat "$WORK/omt.err"; exit 1; }
# Precision control: an IN-BOUND length (16 == maxlen) cut at the same offset is a
# clean truncation and MUST stay IncompleteMessage. Without it this is a blanket
# reject rather than an ordering assertion.
if "$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/inmaxlen_trunc.bin" >/dev/null 2>"$WORK/imt.err"; then
    echo "FAIL: in-bound(16==16)+truncated must reject"; exit 1
fi
grep -q "IncompleteMessage" "$WORK/imt.err" || { echo "FAIL: in-bound(16==16)+truncated must be IncompleteMessage; got:"; cat "$WORK/imt.err"; exit 1; }
echo "==> maxlen/truncation ordering OK"

# Over-index wrapper array (generator#142): somestringarray declares maxcount: 5
# (id 18). A string element with a wire index >= 5 is INVALID for every target
# (MESSAGE_SPEC S5.1/S7), never grown-into -- which also bounds an over-index
# heap-amplification DoS. Wire: 96 01 (sequence_begin id 18) 2a (string id 5,
# over-index) 0a 78 (fixlen "x") 07 (sequence_end); control puts it at id 4.
echo "==> over-index wrapper array must reject (generator#142)"
printf '\226\001\052\012\170\007' > "$WORK/overindex.bin"
printf '\226\001\042\012\170\007' > "$WORK/overindex_control.bin"
if "$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/overindex.bin" >/dev/null 2>&1; then
    echo "FAIL: over-index wrapper element (id 5 >= count 5) must be INVALID"; exit 1
fi
"$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/overindex_control.bin" >/dev/null || { echo "FAIL: control (index 4 < 5) must decode"; exit 1; }
echo "==> over-index reject OK"

# Over-maxlen scalar blob (Option B / MESSAGE_SPEC S7.1): someblob (id 12) declares
# maxlen: 16. A 17-byte blob exceeds it -> INVALID, never truncated. Wire: 62 (blob
# id12) 8b 01 (fixlen word len 17, blob subtype 3) + 17 bytes; control is 16 bytes.
echo "==> over-maxlen string/blob must reject (Option B, S7.1)"
printf '\142\213\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001' > "$WORK/overmaxlen.bin"
printf '\142\203\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001' > "$WORK/overmaxlen_control.bin"
if "$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/overmaxlen.bin" >/dev/null 2>&1; then
    echo "FAIL: over-maxlen blob (17 > maxlen 16) must be INVALID"; exit 1
fi
"$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/overmaxlen_control.bin" >/dev/null || { echo "FAIL: control (16 == maxlen) must decode"; exit 1; }
echo "==> over-maxlen reject OK"

# Contradictory wire type (MESSAGE_SPEC S7.3, generator#174): a field whose header
# wire type is not the one its declared type maps to -- for fixlen, including the
# subtype -- is SKIPPED, exactly like an unknown id. someu8 (id 0) is declared u8
# (unsigned wire type) and keeps its schema default 7. Wire: 01 = id 0 with wire
# type SIGNED (1), then the zig-zag varint 06 (= 3). Control: 00 09 is the same id
# with the correct unsigned wire type and must decode to 9.
echo "==> contradictory wire type must skip (MESSAGE_SPEC S7.3, generator#174)"
printf '\001\006' > "$WORK/wiremismatch.bin"
printf '\000\011' > "$WORK/wiremismatch_control.bin"
OUT=$("$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/wiremismatch.bin") \
    || { echo "FAIL: mismatched wire type must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"someu8":7' || { echo "FAIL: skipped field must keep its default 7; got: $OUT"; exit 1; }
OUT=$("$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/wiremismatch_control.bin") \
    || { echo "FAIL: control (correct wire type) must decode"; exit 1; }
echo "$OUT" | grep -q '"someu8":9' || { echo "FAIL: control must decode to 9; got: $OUT"; exit 1; }
echo "==> wire-type skip OK"

# Integer ARRAY delivered to a SCALAR-declared id (MESSAGE_SPEC S7.3,
# generator#183). This is the one wire-type contradiction the generated id
# dispatch cannot see on its own: corelib-zig streams array elements through the
# very unsigned()/signed() callbacks a lone scalar uses, so without the
# arrayBegin-armed skip counter the element would land in the scalar's arm.
# someu8 (id 0, declared u8, default 7) receives an UNSIGNED ARRAY, and somei8
# (id 4, declared i8, default 10) a SIGNED ARRAY -- both must be skipped whole.
# Wire: 03 = id 0 wire type ARRAY_UNSIGNED (3), 01 = count 1, 05 = element 5.
#       24 = id 4 wire type ARRAY_SIGNED (4), 01 = count 1, 06 = zig-zag 3.
# Control: 21 06 is id 4 with the correct SIGNED wire type and must decode to 3,
# which pins that the counter self-terminates instead of eating later scalars.
echo "==> integer array at a scalar id must skip (MESSAGE_SPEC S7.3, generator#183)"
printf '\003\001\005' > "$WORK/arr_at_scalar_u.bin"
printf '\044\001\006' > "$WORK/arr_at_scalar_i.bin"
printf '\041\006' > "$WORK/arr_at_scalar_control.bin"
OUT=$("$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/arr_at_scalar_u.bin") \
    || { echo "FAIL: unsigned array at a scalar id must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"someu8":7' || { echo "FAIL: scalar receiving an unsigned array must keep its default 7; got: $OUT"; exit 1; }
OUT=$("$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/arr_at_scalar_i.bin") \
    || { echo "FAIL: signed array at a scalar id must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"somei8":10' || { echo "FAIL: scalar receiving a signed array must keep its default 10; got: $OUT"; exit 1; }
OUT=$("$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/arr_at_scalar_control.bin") \
    || { echo "FAIL: control (correct signed wire type) must decode"; exit 1; }
echo "$OUT" | grep -q '"somei8":3' || { echo "FAIL: control must decode to 3; got: $OUT"; exit 1; }
# A legitimate array field is untouched by the skip counter: someuintarray (id 15)
# still fills from its own ARRAY_UNSIGNED header.
OUT=$("$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/control.bin") \
    || { echo "FAIL: legitimate array must still decode"; exit 1; }
echo "$OUT" | grep -q '"someuintarray":\[1,2,3,4\]' || { echo "FAIL: legitimate array must still fill; got: $OUT"; exit 1; }
echo "==> array-at-scalar skip OK"

# generator#440:  a S7.3-skipped ARRAY delivered to an ARRAY-declared id
# must not swallow the field that FOLLOWS it. The cases above cover an array at a
# SCALAR id; this is array-kind-vs-array-kind, which nothing exercises today.
cat > "$WORK/skiprepro.yaml" <<'YAML'
version: 1
messages:
  skiprepro:
    payload:
      a:    { id: 2, type: array, maxcount: 4, items: { type: u32 } }
      keep: { id: 4, type: u32 }
YAML
zig_build "$WORK/skiprepro.yaml" "$WORK/sk"
echo "==> a skipped array must not eat the NEXT field (S7.3)"
# 14 = id 2, ARRAY_SIGNED (declared unsigned -> S7.3 skip); 05 = count 5; five zig-zag 0s;
# 20 = id 4 unsigned scalar; 07 = 7. The array must be skipped and keep must be 7.
printf '\024\005\000\000\000\000\000\040\007' > "$WORK/skip_eats_next.bin"
OUT=$("$WORK/sk/zig-out/bin/harness" decode skiprepro < "$WORK/skip_eats_next.bin") \
    || { echo "FAIL: a skipped array followed by a scalar must decode"; exit 1; }
echo "  decoded: $OUT"
echo "$OUT" | grep -q '"keep":7' || { echo "FAIL: THE SKIPPED ARRAY ATE THE NEXT FIELD -- keep should be 7; got: $OUT"; exit 1; }
# control: the same trailing scalar on its own must decode (proves the bytes are right)
printf '\040\007' > "$WORK/skip_control.bin"
OUT=$("$WORK/sk/zig-out/bin/harness" decode skiprepro < "$WORK/skip_control.bin")
echo "$OUT" | grep -q '"keep":7' || { echo "FAIL: control keep=7 must decode; got: $OUT"; exit 1; }
echo "==> skipped array does not eat the next field OK"

# fp ARRAY delivered to a SCALAR-declared fp id (MESSAGE_SPEC S7.3, generator#193):
# the fp analogue of the integer case above. corelib-zig streams a fixlen (fp) array
# element-by-element through the very fp32()/fp64() callbacks a lone scalar uses, so
# without the arrayBegin-armed skip counter the element would land in the scalar's
# arm. somefp64 (id 9, declared fp64, default 3.141592653589793) receives an fp64
# ARRAY and must be skipped whole.
# Wire: 4d = id 9 wire type ARRAY_FIXLEN (5), 01 = count 1, 41 = fixlen word (len 8,
#       FP64 subtype), then 2.5 little-endian.
# Control: 4a 41 + 2.5 is id 9 with the correct scalar FIXLEN wire type -> 2.5.
echo "==> fp array at a scalar id must skip (MESSAGE_SPEC S7.3, generator#193)"
printf '\115\001\101\000\000\000\000\000\000\004\100' > "$WORK/fp_arr_at_scalar.bin"
printf '\112\101\000\000\000\000\000\000\004\100' > "$WORK/fp_arr_at_scalar_control.bin"
OUT=$("$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/fp_arr_at_scalar.bin") \
    || { echo "FAIL: fp array at a scalar id must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"somefp64":3.14159265358979' || { echo "FAIL: scalar receiving an fp array must keep its default 3.141592653589793; got: $OUT"; exit 1; }
OUT=$("$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/fp_arr_at_scalar_control.bin") \
    || { echo "FAIL: control (correct scalar fixlen wire type) must decode"; exit 1; }
echo "$OUT" | grep -q '"somefp64":2.5' || { echo "FAIL: control must decode to 2.5; got: $OUT"; exit 1; }
echo "==> fp array-at-scalar skip OK"

# Repeated field id (MESSAGE_SPEC S7.4, generator#175): last occurrence wins per
# field id. A re-opened sequence CONTINUES its scope, so a struct merges and the
# children an earlier opening set whose ids do not recur are retained. somestruct
# (id 20) is opened twice: the first opening sets nestedstring (id 1) to "x", the
# second opens only the empty nestedstruct (id 2). nestedstring MUST survive --
# decoding the re-opening into a fresh object would reset it to "Nested".
# Wire: a6 01 (seq start id 20) 0a 0a 78 (string id 1, len 1, "x") 07 (seq end)
#       a6 01 (seq start id 20) 16 07 (empty seq id 2) 07 (seq end)
echo "==> re-opened struct scope must merge (MESSAGE_SPEC S7.4, generator#175)"
printf '\246\001\012\012\170\007\246\001\026\007\007' > "$WORK/reopen_struct.bin"
OUT=$("$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/reopen_struct.bin") \
    || { echo "FAIL: re-opened struct must decode"; exit 1; }
echo "$OUT" | grep -q '"nestedstring":"x"' || { echo "FAIL: re-opened struct must retain nestedstring \"x\"; got: $OUT"; exit 1; }
echo "==> struct scope merge OK"

# Repeated field id, array wrapper (MESSAGE_SPEC S7.4 + S5): an array wrapper IS
# the array's value, so unlike a struct it is REPLACED whole by a later occurrence
# rather than merged. somestringarray (id 18) is opened twice: the first opening
# sets elements 0="a" and 1="b", the second sets only element 0="c". Element 1 MUST
# NOT survive as "b" -- merging by index is the bug this pins.
# Wire: 96 01 (seq start id 18) 02 0a 61 (string id 0 "a") 0a 0a 62 (string id 1 "b")
#       07 (seq end) 96 01 (seq start id 18) 02 0a 63 (string id 0 "c") 07 (seq end)
echo "==> re-opened array wrapper must replace (MESSAGE_SPEC S7.4, generator#175)"
printf '\226\001\002\012\141\012\012\142\007\226\001\002\012\143\007' > "$WORK/reopen_array.bin"
OUT=$("$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/reopen_array.bin") \
    || { echo "FAIL: re-opened array wrapper must decode"; exit 1; }
echo "$OUT" | grep -q '"somestringarray":\["c"' || { echo "FAIL: re-opened array wrapper must start with the second opening's element 0 == \"c\"; got: $OUT"; exit 1; }
if echo "$OUT" | grep -q '"somestringarray":\["c","b"'; then
    echo "FAIL: re-opened array wrapper must be replaced, not merged (element \"b\" survived); got: $OUT"; exit 1
fi
echo "==> array wrapper replace OK"

# Fixlen SUBTYPE mismatch (MESSAGE_SPEC S7.3, generator#174): for a fixlen field
# the declared type maps to a wire type PLUS a subtype, so a header that carries
# the right Fixlen wire type but the WRONG subtype is just as contradictory as a
# wrong wire type and MUST be SKIPPED like an unknown id. somefp64 (id 9) is
# declared fp64 and keeps its schema default 3.141592653589793.
# Wire: 4a (id 9, fixlen) 0a (fixlen word: len 1, STRING subtype) 78 ("x")
# Control: 4a 41 (fixlen word: len 8, FP64 subtype) + 2.5 little-endian.
echo "==> fixlen subtype mismatch must skip (MESSAGE_SPEC S7.3, generator#174)"
printf '\112\012\170' > "$WORK/fixsubtype.bin"
printf '\112\101\000\000\000\000\000\000\004\100' > "$WORK/fixsubtype_control.bin"
OUT=$("$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/fixsubtype.bin") \
    || { echo "FAIL: mismatched fixlen subtype must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"somefp64":3.14159265358979' || { echo "FAIL: skipped fixlen field must keep its default 3.141592653589793; got: $OUT"; exit 1; }
OUT=$("$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/fixsubtype_control.bin") \
    || { echo "FAIL: control (correct fp64 subtype) must decode"; exit 1; }
echo "$OUT" | grep -q '"somefp64":2.5' || { echo "FAIL: control must decode to 2.5; got: $OUT"; exit 1; }
echo "==> fixlen subtype skip OK"

# The same skip, one rule over: a string a decoder STEPS OVER is never
# UTF-8-validated (CORELIB_PLAN S6.4.5, generator#417). Validation belongs where
# a string is MATERIALIZED, and it is taken on the complete payload (S6.4.4), so
# the two halves have to be asserted on the same bytes: a backend that validates
# too eagerly passes the declared half and fails the skipped one, a backend that
# never validates passes the skipped half and fails the declared one, and neither
# failure is visible from the other side. The driver runs four accept rows, not
# two: an undeclared id, a BLOB subtype at the id that DOES declare a string, a
# well-formed STRING at a scalar-declared id, and that last shape again one
# scope down, inside a sequence-framed struct.
#
# One shared driver for all eleven suites (ARCHITECTURE S12); it derives every
# fixture from the schema's own somestring/somefp64/someu8 declarations, and every
# skip row carries a trailing someu8 = 42 so a skip that ate one byte too many or
# too few cannot pass while the string sits at its default.
#
# Nothing is gated here, and one build is enough. Zig's `[]const u8` is a S6.4.1
# BYTE CONTAINER, so corelib-zig must expose the switch and does -- `-Dstrict_utf8`
# -- but unlike the c-cpp footprint profile it defaults it ON (src/utf8.zig), and
# this suite builds the default. So the declared half runs on the harness already
# built, where the c suite needs a second, strict-built one to reach it at all.
# The OFF build is not worth a second harness for the skip rows either: the gate
# is a comptime `if (comptime !STRICT_UTF8) return true;` INSIDE sofab.utf8Valid
# and generated code calls it unconditionally, so the emitted .zig is identical in
# both configurations and an OFF harness would re-run the same generated decision
# against a corelib arm the corelib's own suite owns.
#
# That decision is what the skip rows pin: the id switch in `fn string(...)`
# reaches utf8Valid only on the arm that STORES, and its `else` arms walk the
# payload without looking at it (generators/zig/visitor.go). Delete that split and
# the skip rows go red in either build.
#
# The category comes from the error text: this harness has no `status` verb, and
# a bare non-zero exit would also accept a wrongly INCOMPLETE verdict -- which is
# what a decoder that mis-measures a skipped payload reports the moment it walks
# off its end. InvalidMessage is the same channel the generator#411 call above
# uses.
echo "==> a skipped string is not UTF-8-validated (CORELIB_PLAN S6.4.5, generator#417)"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_skipped_string_utf8.py" "zig" \
        --verb "$surface" --invalid-pattern 'InvalidMessage' \
        -- "$WORK/ex/zig-out/bin/harness"
done

# ...at every other string position, plus the encode half (generator#652).
# Zig emits one _takeStr call per scope, so each position is its own arm. Its
# refusal of non-UTF-8 bytes on encode is the invalid_utf8 table.
echo "==> invalid UTF-8 at every string position + multi-byte round trip (generator#652)"
for surface in decode streamdecode; do
    ENC=; [ "$surface" = decode ] && ENC="--encode"
    python3 "$ROOT/tests/conformance/lib/check_utf8_positions.py" "zig" \
        --verb "$surface" --invalid-pattern 'InvalidMessage' $ENC \
        -- "$WORK/ex/zig-out/bin/harness"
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
# Asserted as a prefix: every profile renders ["a"] now that `maxcount` adds no
# elements, but a fixed-capacity target that still padded would print ["a","",...].
echo "==> mis-typed later occurrence must not clear the array (MESSAGE_SPEC S7.4, generator#175)"
printf '\226\001\002\012\141\007\220\001\005' > "$WORK/skipped_occ_array.bin"
OUT=$("$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/skipped_occ_array.bin") \
    || { echo "FAIL: mis-typed later occurrence must decode, not error"; exit 1; }
echo "$OUT" | grep -q '"somestringarray":\["a"' || { echo "FAIL: skipped occurrence must not clear the array (element 0 == \"a\" lost); got: $OUT"; exit 1; }
echo "==> skipped occurrence keeps array OK"

# S7.3 x S7.4, struct: same rule for a struct scope. somestruct (id 20) is opened
# correctly with nestedstring (id 1) = "x", then id 20 recurs carrying the
# UNSIGNED wire type. That occurrence is skipped, so nestedstring MUST still
# be "x" rather than falling back to its default "Nested".
# Wire: a6 01 (seq start id 20) 0a 0a 78 (string id 1, len 1, "x") 07 (seq end)
#       a0 01 (id 20, UNSIGNED) 05
echo "==> mis-typed later occurrence must not clear the struct (MESSAGE_SPEC S7.4, generator#175)"
printf '\246\001\012\012\170\007\240\001\005' > "$WORK/skipped_occ_struct.bin"
OUT=$("$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/skipped_occ_struct.bin") \
    || { echo "FAIL: mis-typed later occurrence must decode, not error"; exit 1; }
echo "$OUT" | grep -q '"nestedstring":"x"' || { echo "FAIL: skipped occurrence must not clear the struct (nestedstring \"x\" lost); got: $OUT"; exit 1; }
echo "==> skipped occurrence keeps struct OK"

# Decode outcome tri-state (MESSAGE_SPEC §7, generator#120): corelib-zig
# reports INCOMPLETE as a non-error `Status` from feed(); the generated
# one-shot decode() owns end-of-input, so a trailing .incomplete must fail
# with error.IncompleteMessage — distinct from InvalidMessage, never silently
# accepted. A lone 0x80 is a dangling varint header (INCOMPLETE); empty input
# is a valid all-defaults message (COMPLETE).
echo "==> §7 tri-state: truncated input is IncompleteMessage (generator#120)"
printf '\200' > "$WORK/dangling.bin"
if "$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/dangling.bin" >/dev/null 2>"$WORK/trunc.err"; then
    echo "FAIL: lone 0x80 (dangling varint) must not decode"; exit 1
fi
grep -q "IncompleteMessage" "$WORK/trunc.err" || { echo "FAIL: truncation must surface IncompleteMessage, not InvalidMessage"; cat "$WORK/trunc.err"; exit 1; }
printf '' | "$WORK/ex/zig-out/bin/harness" decode myfirstmessage >/dev/null || { echo "FAIL: empty input (COMPLETE) must decode to defaults"; exit 1; }
echo "==> tri-state OK"

# Chunk invariance of the incremental decoder (generator#293, Crucible F-0058 /
# codegen defect G-0036). Decoding must not depend on how the input is split:
# the same bytes must give the same values fed whole or one byte at a time.
#
# Nothing else in this file reaches that property — every check above hands the
# harness a complete message on stdin, and a payload that arrives whole is never
# reassembled. The defect this pins lived entirely in the reassembly path: one
# shared accumulator on the visitor, handed to the store as a view, so a second
# split payload overwrote the element assembled before it and growth rebased it
# onto the freed block.
#
# stream_check.zig replaces the generated JSON harness as src/main.zig, so it
# builds against the same generated code and the same corelib as everything else
# here, and asserts the values directly rather than through JSON.
echo "==> chunked decode is chunk-invariant (generator#293)"
cat > "$WORK/probe.yaml" <<'YAML'
version: 1
messages:
  probe:
    payload:
      string_array: { id: 200, type: array, maxcount: 8, items: { type: string, maxlen: 64 } }
      blob_array: { id: 201, type: array, maxcount: 8, items: { type: blob, maxlen: 64 } }
      a: { id: 0, type: string, maxlen: 64 }
      b: { id: 1, type: string, maxlen: 64 }
      c: { id: 2, type: string, maxlen: 64 }
      d: { id: 3, type: string, maxlen: 64 }
YAML
zig_build "$WORK/probe.yaml" "$WORK/probe"
cp "$ROOT/tests/conformance/zig/stream_check.zig" "$WORK/probe/src/main.zig"
( cd "$WORK/probe" && zig build --release=fast --cache-dir .zig-cache --global-cache-dir "$WORK/zig-global-cache" )
"$WORK/probe/zig-out/bin/harness" || { echo "FAIL: chunked decode is not chunk-invariant"; exit 1; }
echo "==> chunk invariance OK"

# The same property over the generated JSON harness, on the fixtures this suite
# built for its negative cases (generator#413, #648): the verdict AND the decoded
# value must not depend on where the chunks were cut. Every fixture above, rejects
# and controls alike, is fed through the streaming decoder at six chunk sizes (1,
# 2, 3, 5, 16 and the whole message) and must equal the unchunked streaming
# answer. stream_check.zig keeps what JSON cannot reach: values compared in memory
# on a probe schema of split string/blob payloads.
echo "==> a chunk boundary must not change the verdict or the value (generator#413, #648)"
python3 "$ROOT/tests/conformance/lib/check_chunk_invariance.py" "Zig" \
    --message myfirstmessage --expect 27 \
    "$WORK/shortcount.bin" "$WORK/overcount.bin" "$WORK/control.bin" \
    "$WORK/fp64_at_fp32.bin" "$WORK/fp32_overcount.bin" \
    "$WORK/overcount_trunc.bin" "$WORK/incount_trunc.bin" \
    "$WORK/overmaxlen_trunc.bin" "$WORK/inmaxlen_trunc.bin" \
    "$WORK/overindex.bin" "$WORK/overindex_control.bin" \
    "$WORK/overmaxlen.bin" "$WORK/overmaxlen_control.bin" \
    "$WORK/wiremismatch.bin" "$WORK/wiremismatch_control.bin" \
    "$WORK/arr_at_scalar_u.bin" "$WORK/arr_at_scalar_i.bin" "$WORK/arr_at_scalar_control.bin" \
    "$WORK/fp_arr_at_scalar.bin" "$WORK/fp_arr_at_scalar_control.bin" \
    "$WORK/reopen_struct.bin" "$WORK/reopen_array.bin" \
    "$WORK/fixsubtype.bin" "$WORK/fixsubtype_control.bin" \
    "$WORK/skipped_occ_array.bin" "$WORK/skipped_occ_struct.bin" \
    "$WORK/dangling.bin" \
    -- "$WORK/ex/zig-out/bin/harness"

# A decoded message OWNS its bytes (CORELIB_PLAN §6.7 / §6.7.1, generator#412).
# The lifetime half of the property the block above pins by value: no
# destination may keep a window into the buffer the bytes came from, on the
# one-shot path (§6.7.1 gives it no exemption) any more than on the streaming
# one (§6.0: a chunk is borrowed only for the duration of the feed call).
#
# Nothing else here reaches it. Every check above hands the harness a buffer
# that stays alive and unmodified for the whole decode, so an aliased
# destination still reads back correctly; the oracle has to DESTROY the input
# between decode and re-encode, which is what ownership_check.zig does.
#
# This is a REGRESSION gate, not a hypothetical: decode() borrowed its payloads
# out of the caller's buffer until generator#412. The check needs its own
# project because it replaces src/main.zig, and $WORK/ex's harness is still used
# by the checks below.
echo "==> a decoded message owns its bytes (CORELIB_PLAN §6.7, generator#412)"
zig_build "$ROOT/examples/messages/example.yaml" "$WORK/own"
cp "$ROOT/tests/conformance/zig/ownership_check.zig" "$WORK/own/src/main.zig"
( cd "$WORK/own" && zig build --release=fast --cache-dir .zig-cache --global-cache-dir "$WORK/zig-global-cache" )
"$WORK/own/zig-out/bin/harness" || { echo "FAIL: a decoded field aliased the buffer it was decoded from"; exit 1; }
echo "==> decode ownership OK"

# Receiver-side decode limits (generator#102): a count-less u64 array with
# max_dyn_array_count: 4 baked into the generated module (id 0 -> header 0x03 =
# 0<<3 | unsigned-array). A wire count of 5 MUST fail decode with the corelib's
# error.LimitExceeded (exits non-zero); a count of 4 still decodes; and the
# same 5-element bytes MUST decode in a project generated WITHOUT limits.
echo "==> receiver-side decode limits (generator#102)"
cat > "$WORK/dyn.yaml" <<'YAML'
version: 1
messages:
  dyn: { payload: { a: { id: 0, type: array, items: { type: u64 } } } }
YAML
printf 'generic: { emit: project, max_dyn_array_count: 4 }\n' > "$WORK/cfg_lim.yaml"
zig_build "$WORK/dyn.yaml" "$WORK/lim" "$WORK/cfg_lim.yaml"
zig_build "$WORK/dyn.yaml" "$WORK/nolim"
printf '\003\005\001\002\003\004\005' > "$WORK/overlimit.bin"
printf '\003\004\001\002\003\004' > "$WORK/atlimit.bin"
if "$WORK/lim/zig-out/bin/harness" decode dyn < "$WORK/overlimit.bin" >/dev/null 2>&1; then
    echo "FAIL: dynamic array count 5 must exceed max_dyn_array_count 4"; exit 1
fi
"$WORK/lim/zig-out/bin/harness" decode dyn < "$WORK/atlimit.bin" >/dev/null || { echo "FAIL: count == limit (4) must decode"; exit 1; }
"$WORK/nolim/zig-out/bin/harness" decode dyn < "$WORK/overlimit.bin" >/dev/null || { echo "FAIL: default-cap project must accept count 5"; exit 1; }
echo "==> decode limits OK"

# CORELIB_PLAN 6.2.1, "a skipped field is never capped": a limit bounds an
# ALLOCATION, and a field MESSAGE_SPEC 7.3 skips is walked, not materialised, so
# no cap may reach it. A decode that steps over an over-cap field it was never
# going to read stays COMPLETE (generator#410).
#
# 7.3 skips two shapes and they fail INDEPENDENTLY. The wrapper-array section
# below pins one of them (an array header at a wrapper-declared id); neither is
# pinned on the NATIVE array path, which is where the count cap lives:
#
#   04 05 ...  id 0 IS declared, but as array<u64> -- UNSIGNED. A SIGNED array
#              header (wire type 4) there was never this field's value.
#   4b 05 ...  id 9, an id this message does not declare at all.
#
# Both carry a count of 5, one over max_dyn_array_count: 4, and both must decode.
# What keeps them decoding is ordering: the emitted arrayBegin resolves the
# destination -- scope, id, then kind -- before the cap is consulted, so a header
# that resolves to nothing is skipped uncapped. Hoist the cap in front and both
# rows answer LimitExceeded while every assertion above still passes, because the
# cap is still there and still fires on the control.
echo "==> a 7.3-skipped array is never capped (CORELIB_PLAN 6.2.1, generator#410)"
printf '\004\005\000\000\000\000\000' > "$WORK/skipmistyped.bin"
printf '\113\005\001\001\001\001\001' > "$WORK/skipunknown.bin"
for v in skipmistyped skipunknown; do
    OUT=$("$WORK/lim/zig-out/bin/harness" decode dyn < "$WORK/$v.bin" 2>"$WORK/$v.err") || {
        echo "FAIL: $v -- an over-cap SKIPPED array must decode; got: $(cat "$WORK/$v.err")"; exit 1; }
    # ...and skipped means untouched: `a` keeps its default rather than being
    # sized from the skipped header's count (7.3/7.4).
    echo "$OUT" | grep -q '"a":\[\]' || { echo "FAIL: $v -- a skipped field must bind nothing; got: $OUT"; exit 1; }
done
# The control that keeps the pair honest: the SAME count at the SAME id with the
# MATCHING kind is this field's own count, and is still refused with the POLICY
# category (6.3). A build that had simply lost the cap would pass both rows above.
if "$WORK/lim/zig-out/bin/harness" decode dyn < "$WORK/overlimit.bin" >/dev/null 2>"$WORK/ctlcap.err"; then
    echo "FAIL: the matching-kind over-cap control must still be refused"; exit 1
fi
grep -q "LimitExceeded" "$WORK/ctlcap.err" \
    || { echo "FAIL: the control must stay LimitExceeded, not malformed input; got: $(cat "$WORK/ctlcap.err")"; exit 1; }
echo "==> skipped-field cap exclusivity OK"

# A string/blob receiver cap is decided at the fixlen LENGTH WORD, not at payload
# completion (CORELIB_PLAN §6.2.1 "Enforcement point"). The cap used to sit only
# in the payload callback, behind the reassembly helper that returns nothing
# until the whole payload is in hand, so:
#   * bytes the cap forbids were BUFFERED before it was consulted -- a chunked
#     sender could stream an arbitrarily long over-cap payload into the
#     accumulator and the rejection came after the last byte;
#   * an over-cap length followed by EOF reported IncompleteMessage, because the
#     callback never fired. The verdict was available at the length word and the
#     rejection is terminal (§6.3), so INCOMPLETE both lost the category and
#     invited the sender to hold the connection open.
# Headers below: (id << 3) | wire type; a fixlen word is (length << 3) | subtype
# (2 = string, 3 = blob). Caps: string 8, blob 8.
echo "==> a string/blob cap fires at the length word, not at payload completion (§6.2.1)"
cat > "$WORK/dynsb.yaml" <<'YAML'
version: 1
messages:
  dyn:
    payload:
      s:  { id: 0, type: string }
      b:  { id: 1, type: blob }
      bs: { id: 2, type: string, maxlen: 32 }
YAML
printf 'generic: { emit: project, max_dyn_string_len: 8, max_dyn_blob_len: 8 }\n' > "$WORK/cfg_sb.yaml"
zig_build "$WORK/dynsb.yaml" "$WORK/sblim" "$WORK/cfg_sb.yaml"
# sb_expect OCTAL EXPECTED-STDERR-SUBSTRING DESC ("" == must decode)
sb_expect() {
    SB_RC=0
    (printf "$1" | "$WORK/sblim/zig-out/bin/harness" decode dyn >/dev/null) 2>"$WORK/sb.err" || SB_RC=$?
    if [ -z "$2" ]; then
        [ "$SB_RC" = 0 ] || { echo "FAIL: $3 must decode; got: $(cat "$WORK/sb.err")"; exit 1; }
        return
    fi
    [ "$SB_RC" != 0 ] || { echo "FAIL: $3 must be refused as $2; it decoded"; exit 1; }
    grep -q "$2" "$WORK/sb.err" || { echo "FAIL: $3 must be $2; got: $(cat "$WORK/sb.err")"; exit 1; }
}
sb_expect '\002\112ABC'  LimitExceeded     "an over-cap string length (9 > 8) then EOF"
sb_expect '\012\113ABC'  LimitExceeded     "an over-cap blob length (9 > 8) then EOF"
# Precision: an IN-cap length genuinely truncated is a clean truncation and MUST
# stay INCOMPLETE -- the cap must not turn every short message into a rejection.
sb_expect '\002\102ABC'  IncompleteMessage "an in-cap string length (8 == 8) then EOF"
# A schema-bounded field is governed by its OWN bound and its own category: the
# cap of 8 must not reach `bs`, and its maxlen of 32 is INVALID, not the cap
# (§6.2.1 forbids folding the two).
sb_expect '\022\242\001ABCDEFGHIJKLMNOPQRST' ""             "a 20-byte string on a maxlen-32 field (the cap of 8 must not apply)"
sb_expect '\022\302\002ABC'                  InvalidMessage "a 40-byte string over maxlen 32, then EOF"
# A §7.3-skipped field is never capped (#410), truncated or not: an over-cap blob
# at the string-declared id 0 leaves only the truncation to report.
sb_expect '\002\113ABC'  IncompleteMessage "an over-cap BLOB at the string-declared id 0 (§7.3 skip), then EOF"
sb_expect '\072\112ABC'  IncompleteMessage "an over-cap string at the UNKNOWN id 7, then EOF"
echo "==> string/blob cap enforcement point OK"

# A receiver cap answers LimitExceeded, a schema bound InvalidMessage (CORELIB_PLAN
# S6.3, generator#416, #648), on both decode surfaces. The generator#102 legs above
# stay beside it: they also cover over-cap-then-EOF precedence, row-count caps, a
# skipped field never being capped, which this table does not.
echo "==> a cap is LimitExceeded, a schema bound is InvalidMessage (S6.3, generator#416)"
printf 'version: 1\nmessages:\n' > "$WORK/refusal.yaml"
python3 "$ROOT/tests/conformance/lib/check_refusal_category.py" --emit-schema >> "$WORK/refusal.yaml"
python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" --emit-schema >> "$WORK/refusal.yaml"
printf 'generic: { emit: project, max_dyn_array_count: 4, max_dyn_string_len: 8, max_dyn_blob_len: 8 }\n' > "$WORK/cfg_refusal.yaml"
zig_build "$WORK/refusal.yaml" "$WORK/refusal" "$WORK/cfg_refusal.yaml"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_refusal_category.py" "zig" \
        --verb "$surface" --limit-pattern 'LimitExceeded' --invalid-pattern 'InvalidMessage' \
        -- "$WORK/refusal/zig-out/bin/harness"
done

# A refusal is TERMINAL, and it is latched on whichever side raised it. Anything
# raised INSIDE the corelib -- a malformed varint, a receiver cap -- is latched by
# IStream (CORELIB_PLAN 5.2, 6.3), which re-throws the very code it was refused
# with from every later call. The two GENERATED guards are the other side: `v.inv`
# and `v.lim` are read after is.feed has already returned, so the stream never
# sees those errors; the sticky flags themselves are the latch, and finish
# re-tests them in the same order feed does. Either way a finish() after a caught
# refusal must fail under that refusal's own code.
#
# generator#541 deleted the generated status latch that used to restate the
# corelib half one layer up. #528 records why the old assertion could not see a
# deleted arm: it read a remembered field an EARLIER feed had already written.
# finish's answer cannot be a leftover, so this block is discriminating at every
# chunk width. Catching in the harness is also what makes Zig compile the error
# path at all: it analyses only what something reaches.
echo "==> a refusal is terminal: finish refuses under the same code (generator#541, #647)"
python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" "zig" \
    --marker finish --invalid-name InvalidMessage --limit-name LimitExceeded \
    -- "$WORK/refusal/zig-out/bin/harness"

# The shared header-ceiling and invalid-UTF-8 tables (generator#651): a declared
# length or count and then end of input, at the top level and inside open sequences,
# answered at the word with the ceiling's own verdict and terminal; and every
# invalid_utf8 row decoded as INVALID and, `[]const u8` being a byte container,
# refused on encode. corelib-zig defaults SOFAB_STRICT_UTF8 ON, so the default
# build is the check-ON one.
echo "==> header ceilings and invalid UTF-8, from the shared vector tables (generator#651)"
TABLES="$CORELIB/assets/test_vectors.json"
tables_schema "$TABLES" "$WORK/tables.yaml"
printf 'generic: %s\n' "$TABLES_GENERIC" > "$WORK/cfg_tables.yaml"
zig_build "$WORK/tables.yaml" "$WORK/tables" "$WORK/cfg_tables.yaml"
for surface in decode streamdecode; do
    MARK=""
    [ "$surface" = streamdecode ] && MARK="--marker finish --invalid-name InvalidMessage --limit-name LimitExceeded"
    python3 "$ROOT/tests/conformance/lib/check_header_limits.py" "$TABLES" "zig" \
        --verb "$surface" --limit-pattern 'LimitExceeded' --invalid-pattern 'InvalidMessage' $MARK \
        -- "$WORK/tables/zig-out/bin/harness"
    python3 "$ROOT/tests/conformance/lib/check_invalid_utf8.py" "$TABLES" "zig" \
        --verb "$surface" --limit-pattern 'LimitExceeded' --invalid-pattern 'InvalidMessage' --encode \
        -- "$WORK/tables/zig-out/bin/harness"
done
# The receiver cap on a WRAPPER array's element INDEX, and on a matrix row's own
# element count (CORELIB_PLAN 6.2.1). These are the caps corelib-zig compares --
# generated code passes max_dyn_array_count as the `.{ .receiver = ... }` bound of
# arrays.placeElem (string and blob elements), arrays.reserveElem (struct
# elements) and arrays.reserveRow (a matrix row's index AND its own count), and
# emits no guard of its own -- so a codegen change that stopped passing the number,
# or passed it under the .schema tag, would look identical in review and would be
# caught only here. Every case is driven as raw wire bytes, because
# an over-cap message is one the encoder will not produce.
#
#   s (id 0)  wrapper array of string: 06 = sequence start id 0; element header
#             (id << 3) | 2 = fixlen; fixlen word (1 << 3) | 2 = 0x0a (1 byte,
#             string); payload 'x'; 07 = sequence end.
#   o (id 1)  wrapper array of struct: 0e = sequence start id 1; element
#             (id << 3) | 6 = nested sequence; child x (id 1) = 1; 07 07.
#   m (id 2)  matrix: 16 = sequence start id 2; row = unsigned-array header
#             (id << 3) | 3, then its own count and elements; 07.
#
# max_dyn_array_count is 4, so index 3 is the last admissible one and index 4 is
# over -- a wrapper array's length being its highest present id + 1 (MESSAGE_SPEC
# 5.1), which is why it is the INDEX that is capped and not a count.
echo "==> receiver cap on wrapper element index and row count (CORELIB_PLAN 6.2.1)"
cat > "$WORK/wrap.yaml" <<'YAML'
version: 1
messages:
  wrap:
    payload:
      s: { id: 0, type: array, items: { type: string } }
      o: { id: 1, type: array, items: { type: struct, fields: { x: { id: 1, type: u32 } } } }
      m: { id: 2, type: array, items: { type: array, items: { type: u32 } } }
YAML
zig_build "$WORK/wrap.yaml" "$WORK/wrap" "$WORK/cfg_lim.yaml"
WRAPH="$WORK/wrap/zig-out/bin/harness"

# accepts: at the cap, every shape still decodes.
for row in \
    'string element at index 3:\006\032\012\170\007' \
    'struct element at index 3:\016\036\010\001\007\007' \
    'matrix row at index 3:\026\033\001\001\007' \
    'matrix row of 4 elements:\026\003\004\001\002\003\004\007'
do
    what=${row%%:*}; bytes=${row#*:}
    printf "$bytes" | "$WRAPH" decode wrap >/dev/null 2>&1 || {
        echo "FAIL: $what is at the cap and must decode"; exit 1; }
done

# rejects: one past the cap, and as LimitExceeded -- the policy category. The
# bytes are well formed and the same message decodes under a looser cap, so
# reporting InvalidMessage here would be the fold CORELIB_PLAN 6.2.1 forbids.
for row in \
    'string element at index 4:\006\042\012\170\007' \
    'struct element at index 4:\016\046\010\001\007\007' \
    'matrix row at index 4:\026\043\001\001\007' \
    'matrix row of 5 elements:\026\003\005\001\002\003\004\005\007'
do
    what=${row%%:*}; bytes=${row#*:}
    if printf "$bytes" | "$WRAPH" decode wrap >/dev/null 2>&1; then
        echo "FAIL: $what is over the cap and must be rejected"; exit 1
    fi
    printf "$bytes" | "$WRAPH" decode wrap 2>&1 | grep -q LimitExceeded || {
        echo "FAIL: $what must be refused as LimitExceeded, not as another category"; exit 1; }
done

# A skipped field is never capped (6.2.1). An unsigned ARRAY arrives at id 0,
# which the schema declares a string wrapper array: the wire type contradicts the
# declared one, so MESSAGE_SPEC 7.3 skips the field -- and its 9-element count,
# over the cap of 4, is not this field's count and must not be measured against
# it. The decode stays COMPLETE.
printf '\003\011\001\002\003\004\005\006\007\010\011' | "$WRAPH" decode wrap >/dev/null 2>&1 || {
    echo "FAIL: a 7.3-skipped over-cap array must not be capped"; exit 1; }
echo "==> wrapper index / row count caps OK"

echo "==> shared-vector encode conformance"
# Every shared vector that is not decode-only by design, byte for byte against its
# `serialized_sparse` column (generator#650).
python3 "$ROOT/tests/conformance/lib/check_vectors_encode.py" \
    "$CORELIB/assets/test_vectors.json" "Zig" --inf-json overflow \
    -- "$WORK/conf/zig-out/bin/harness"

# ...and the other direction (generator#444): feed each vector's DENSE bytes
# into a message that declares u64 on the anchors and nothing else, so every
# other field on the wire is an unknown id or a MESSAGE_SPEC S7.3 wire-type
# mismatch and must be SKIPPED -- with the anchor behind it still exact.
#
# Run on BOTH decode surfaces. `streamdecode` drips the message in ONE BYTE PER
# feed, so every position inside every skipped payload becomes a suspend/resume
# boundary; that is where a resync bug the single-buffer path hides shows up
# (generator#456).
echo "==> shared-vector decode conformance (skip matrix)"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" \
        "$CORELIB/assets/test_vectors.json" "Zig" --mode "$surface" \
        -- "$WORK/conf/zig-out/bin/harness"
done

# Every NaN goes back out as the canonical one and every other value unchanged
# (CORELIB_PLAN §4.6), for fp32 and fp64: bytes -> object -> bytes, no JSON.
echo "==> NaN round-trip (CORELIB_PLAN §4.6)"
python3 "$ROOT/tests/conformance/lib/check_nan.py" "Zig" \
    -- "$WORK/conf/zig-out/bin/harness"

# ...and the VALUES: the same dense bytes into the message the encode driver derives
# from each vector, every decoded field compared with the vector's `fields`
# (generator#651). The skip matrix above reads u64 only.
echo "==> shared-vector typed decode conformance"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" --typed \
        "$CORELIB/assets/test_vectors.json" "Zig" --mode "$surface" \
        -- "$WORK/conf/zig-out/bin/harness"
done

echo "==> corpus + realworld: every definition builds"
for def in "$ROOT"/tests/matrix/corpus/defs/*.yaml "$ROOT"/examples/messages/realworld/*.yaml; do
    name=$(basename "$def" .yaml)
    zig_typecheck "$def" "$WORK/corpus/$name"
    # ...and run: the Debug harness the build above installed, every message of
    # the definition, encoded and decoded on both surfaces (generator#655).
    corpus_roundtrip Zig zig "$def" "$WORK/corpus.tally" -- "$WORK/corpus/$name/zig-out/bin/harness"
done
echo "==> corpus builds ($(ls "$ROOT"/tests/matrix/corpus/defs/*.yaml | wc -l) definitions + $(ls "$ROOT"/examples/messages/realworld/*.yaml | wc -l) realworld)"
corpus_roundtrip_summary Zig "$WORK/corpus.tally"

# The reserved-name collision test (ARCHITECTURE §8): reserved.yaml uses every
# name on generators/zig/reserved.go's list as a message field, a nested struct
# field and a union option, plus the one path clash a _Loc tag can hit
# (TestReservedSchemaFile keeps it in step with the list). The generator exits 0
# on a package that does not build, so it must build, and every value of
# reserved.json must come back under its schema name.
echo "==> reserved names: every listed name as a field builds and round-trips"
zig_build_all "$ROOT/tests/conformance/zig/reserved.yaml" "$WORK/reserved"
"$WORK/reserved/zig-out/bin/harness" encode m < "$ROOT/tests/conformance/zig/reserved.json" > "$WORK/reserved.bin" \
    || { echo "FAIL: reserved.json did not encode"; exit 1; }
"$WORK/reserved/zig-out/bin/harness" decode m < "$WORK/reserved.bin" > "$WORK/reserved.out" \
    || { echo "FAIL: reserved.bin did not decode"; exit 1; }
python3 - "$ROOT/tests/conformance/zig/reserved.json" "$WORK/reserved.out" <<'PY' \
    || { echo "FAIL: a reserved-name field did not round-trip under its schema name"; exit 1; }
import json, sys
want, got = (json.load(open(p)) for p in sys.argv[1:3])
bad = [k for k in want if got.get(k) != want[k]]
if bad:
    sys.exit(f"mismatch on {bad}: got {[got.get(k) for k in bad]}")
PY
echo "==> reserved names OK"

# The shared name-collision schema (ARCHITECTURE §8, "Naming"): two schema paths
# that joined or folded to one identifier, a type spelled like a role, a fixed,
# imported or builtin name. Every message must compile -- zig_build_all
# references every public declaration, so none escapes semantic analysis -- and
# message `m`, which reaches every type of the schema, must round-trip
# names.json as data.
echo "==> names: the shared collision schema builds and round-trips"
zig_build_all "$ROOT/tests/conformance/lib/names.yaml" "$WORK/names"
"$WORK/names/zig-out/bin/harness" encode m < "$ROOT/tests/conformance/lib/names.json" > "$WORK/names.bin" \
    || { echo "FAIL: names.json did not encode"; exit 1; }
"$WORK/names/zig-out/bin/harness" decode m < "$WORK/names.bin" > "$WORK/names.out" \
    || { echo "FAIL: names.bin did not decode"; exit 1; }
python3 "$ROOT/tests/conformance/lib/json_equal.py" "$(cat "$ROOT/tests/conformance/lib/names.json")" "$(cat "$WORK/names.out")" \
    --label "zig names round-trip" \
    || { echo "FAIL: names.json did not round-trip through message m"; exit 1; }
echo "==> names OK"


# Declared integer width is a VALIDITY bound (MESSAGE_SPEC S7.1 + documentation#32,
# generator#266, Crucible F-0033 / codegen defect G-0026). A value outside the
# declared width is INVALID: it MUST NOT be masked to the width, and MUST NOT be
# kept. someu8 is id 0 (header 0x00 = 0<<3 | unsigned), someu16 is id 1 (0x08).
#   00 ff 7f = 16383 into a u8 -- the reported reproducer
#   00 80 02 = 256   into a u8 -- one past the width
#   08 f0 a2 04 = 70000 into a u16
#   00 ff 01 = 255   into a u8 -- the in-range control: must decode and keep 255
echo "==> over-width scalar must be INVALID (S7.1, generator#266)"
printf '\000\377\177'     > "$WORK/w_u8_16383.bin"
printf '\000\200\002'     > "$WORK/w_u8_256.bin"
printf '\010\360\242\004' > "$WORK/w_u16_70000.bin"
printf '\000\377\001'     > "$WORK/w_u8_255_ctl.bin"
for v in w_u8_16383 w_u8_256 w_u16_70000; do
    if "$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/$v.bin" >/dev/null 2>&1; then
        echo "FAIL: $v must be INVALID (S7.1) -- neither masked to the width nor kept"; exit 1
    fi
done
OUT=$("$WORK/ex/zig-out/bin/harness" decode myfirstmessage < "$WORK/w_u8_255_ctl.bin") || { echo "FAIL: in-range control 255 must decode"; exit 1; }
echo "$OUT" | tr -d ' ' | grep -q '"someu8":255' || { echo "FAIL: control must keep 255 exactly; got: $OUT"; exit 1; }
echo "==> declared-width reject OK"

# An `enum` and a `bitfield` are bound by the WIDTH their declaration implies
# (MESSAGE_SPEC S1, generator#516): for an enum the smallest SIGNED type holding
# every declared constant, for a bitfield the smallest UNSIGNED type holding its
# highest declared `pos`. A value inside that width is valid even where the
# schema names no constant for it and even where it carries an undeclared bit;
# only a value outside it is INVALID. The shared driver prints its own schema and
# forges its own bytes, and probes ALL SIX positions with GAPPED definitions, so
# a decoder still carrying the withdrawn set/mask bound fails on exactly the rows
# those gaps make ACCEPTING.
#
# The bound is not the integer this backend stores the field in -- an i8/u8
# member here -- so the driver also probes both EDGES of the implied width, which
# is what separates a real width check from one taken from the constants' hull.
#
# On this backend the same missing guard was also generator#517, and the two
# build modes disagreed about it: every one of the twelve stores reached a bare
# @intCast, so a Debug harness ABORTED ("integer does not fit in destination
# type") where the --release=fast build this suite ships truncated the value and
# reported Ok. Neither is a verdict. zig_build uses --release=fast on purpose --
# a Debug-only case would report a crash rather than a decode outcome.
echo "==> enum/bitfield bound by the width their declaration implies (S1, generator#516)"
{ echo "version: 1"; echo "messages:"; } > "$WORK/closed.yaml"
python3 "$ROOT/tests/conformance/lib/check_declared_width_kinds.py" --emit-schema >> "$WORK/closed.yaml"
zig_build "$WORK/closed.yaml" "$WORK/closed"
python3 "$ROOT/tests/conformance/lib/check_declared_width_kinds.py" "zig" \
    --invalid-pattern 'InvalidMessage' \
    --stream-verb streamdecode -- "$WORK/closed/zig-out/bin/harness"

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
zig_build "$WORK/growth.yaml" "$WORK/growth" "$WORK/cfg_lim.yaml"
# --cap must equal the max_dyn_array_count the config above generated with:
# the cases' indices are offsets onto it, so a mismatch moves the boundary.
python3 "$ROOT/tests/conformance/lib/check_growth.py" \
    "$CORELIB/assets/test_vectors.json" "Zig" --cap 4 \
    -- "$WORK/growth/zig-out/bin/harness"

# max_message_size (generator#637, ARCHITECTURE §9.6): for an unbounded message the
# key is an imposed ceiling, so it must neither size the encode buffer nor refuse an
# encode. Encoded here at the default ceiling and at an explicit small one, with
# messages more than 4x above each; the budget half is the generate-time refusal.
echo "==> max_message_size: the ceiling never refuses an unbounded message (generator#637)"
mms_schema "$WORK/mms.yaml"
cat > "$WORK/cfg_mms.yaml" <<'YAML'
generic: { emit: project }
targets: { zig: { max_message_size: 64 } }
YAML
zig_build "$WORK/mms.yaml" "$WORK/mms-default"
zig_build "$WORK/mms.yaml" "$WORK/mms-small" "$WORK/cfg_mms.yaml"
check_max_size_limit zig 4096 "$WORK/mms-default/src/message.zig" 'MAX_SIZE_LIMIT: usize = @@;$'
check_max_size_limit zig 64 "$WORK/mms-small/src/message.zig" 'MAX_SIZE_LIMIT: usize = @@;$'
check_max_message_size zig 4096 -- "$WORK/mms-default/zig-out/bin/harness"
check_max_message_size zig 64 -- "$WORK/mms-small/zig-out/bin/harness"
check_max_message_budget zig zig ''

# Multi-drain encode (generator#653, ARCHITECTURE §9.2/§9.6): an unbounded
# one-shot encode drains a fixed scratch into the result, and every other
# fixture here is smaller than that scratch, so the drain ran at most once. A
# message of tens of KB through the one-shot encode and through the harness
# `streamencode` verb at several window sizes.
echo "==> stream encode: a multi-KB message through the drain path (generator#653)"
stream_encode_schema "$WORK/stream.yaml"
zig_build "$WORK/stream.yaml" "$WORK/stream"
check_stream_encode zig --base64-bytes -- "$WORK/stream/zig-out/bin/harness"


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
zig_build "$WORK/repeated.yaml" "$WORK/repeated"
python3 "$ROOT/tests/conformance/lib/check_repeated_id.py" "Zig" \
    -- "$WORK/repeated/zig-out/bin/harness"

# MESSAGE_SPEC §4.2 / §7.4.1 (generator#608): a union holds exactly ONE option.
# A fresh one holds default_id at that option's default; a held option other
# than default_id is written even at its own default (a struct/union/wrapper
# option as a present frame); on decode the last correctly-typed option wins, a
# §7.3-skipped or unknown id never switches, and several children or re-opened
# frames are legal. The driver forges the frames no encoder emits and prints its
# own schema. `--sizes 1`: one split is enough for this table; the sweep over
# chunk sizes is check_chunk_invariance.py's.
echo "==> §4.2/§7.4.1 tagged unions: one option held, last option wins (generator#608)"
python3 "$ROOT/tests/conformance/lib/check_union.py" --emit-schema > "$WORK/union.yaml"
zig_build "$WORK/union.yaml" "$WORK/union"
python3 "$ROOT/tests/conformance/lib/check_union.py" "Zig" --sizes 1 \
    -- "$WORK/union/zig-out/bin/harness"

# MESSAGE_SPEC §7.3 before §7.1 (generator#627): a mistyped array element past
# the schema `maxcount` is SKIPPED and a correctly typed one is INVALID, at a
# one-level array and at a row of an array of arrays (wrapper, enum, boolean,
# depth 3). The corelib collectors order the two tests themselves; the driver
# keeps every backend's row path to the same order. It prints its own schema.
# `--sizes 1`: one split is enough for this table; the sweep is check_chunk_invariance.py's.
echo "==> §7.3 before §7.1: a mistyped element past the bound is skipped (generator#627)"
python3 "$ROOT/tests/conformance/lib/check_skip_before_bound.py" --emit-schema > "$WORK/sbb.yaml"
zig_build "$WORK/sbb.yaml" "$WORK/sbb"
python3 "$ROOT/tests/conformance/lib/check_skip_before_bound.py" "Zig" --sizes 1 \
    -- "$WORK/sbb/zig-out/bin/harness"

# CORELIB_PLAN §4.9/§6.2 (generator#646): MAX_DEPTH is 255.
# This backend tracks the decode scope in generated code beside the
# corelib's depth counter, so the two have to agree on the boundary.
# Bound and skipped levels together reach 255 and decode with every field after the
# unwind intact; 256 is INVALID, closed or not; 300 shallow unwinds do not
# accumulate depth. The driver builds its own bytes and prints its own schema.
echo "==> MAX_DEPTH 255: bound + skipped levels decode, 256 is INVALID (generator#646)"
python3 "$ROOT/tests/conformance/lib/check_max_depth.py" --emit-schema > "$WORK/deep.yaml"
zig_build "$WORK/deep.yaml" "$WORK/deep"
python3 "$ROOT/tests/conformance/lib/check_max_depth.py" "Zig" \
    --sizes 1 --invalid-pattern 'InvalidMessage' \
    -- "$WORK/deep/zig-out/bin/harness"

# CORELIB_PLAN §4.4 (generator#644): every non-zero boolean reads as true and
# re-encodes as 1, with no width bound -- 2, 256 and 2^64-1 included. The driver
# re-tags the corelib's shared `boolean_tolerant` vectors onto every boolean
# position of its own schema (scalar, array, struct, row, depth-3 row, union arm),
# checks the decode and the re-encode, and prints that schema. Both decode
# surfaces; no vector is skipped.
echo "==> booleans §4.4: non-zero is true, re-encoded as 1 (generator#644)"
python3 "$ROOT/tests/conformance/lib/check_boolean_tolerant.py" --emit-schema > "$WORK/booltol.yaml"
zig_build "$WORK/booltol.yaml" "$WORK/booltol"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_boolean_tolerant.py" "Zig" \
        "$CORELIB/assets/test_vectors.json" --verb "$surface" \
        -- "$WORK/booltol/zig-out/bin/harness"
done

# Nested defaults (generator#609): absence reads as the schema's defaults at every
# depth and inside a struct array's element -- asserted against the driver's own
# schema, never this harness's baseline.
echo "==> nested defaults: absence reads as the schema's defaults (generator#609)"
printf 'version: 1\nmessages:\n' > "$WORK/defaults.yaml"
python3 "$ROOT/tests/conformance/lib/check_defaults.py" --emit-schema >> "$WORK/defaults.yaml"
zig_build "$WORK/defaults.yaml" "$WORK/defaults"
python3 "$ROOT/tests/conformance/lib/check_defaults.py" "Zig" \
    -- "$WORK/defaults/zig-out/bin/harness"

# A message with NO fields round-trips (generator#738): MESSAGE_SPEC §2 makes the
# all-default message the empty byte string, so `payload: {}` is a legal schema --
# the ping, the keep-alive -- and nothing in tests/ or examples/ had one, which is
# why eleven backends had eleven answers to it: an abort, a throw, a generator
# panic, a harness that would not compile. The shared driver prints its own schema.
echo "==> empty payload: the ping encodes to nothing and decodes from nothing (generator#738)"
printf 'version: 1\nmessages:\n' > "$WORK/emptypl.yaml"
python3 "$ROOT/tests/conformance/lib/check_empty_payload.py" --emit-schema >> "$WORK/emptypl.yaml"
zig_build "$WORK/emptypl.yaml" "$WORK/emptypl"
python3 "$ROOT/tests/conformance/lib/check_empty_payload.py" "Zig" \
    -- "$WORK/emptypl/zig-out/bin/harness"

# Float defaults (generator#636): a float is compared with its default by bit
# pattern, so -0.0 is written next to a default of 0. The expectations are wire
# byte literals in the driver; its KNOWN_GAP lists what still fails.
echo "==> float default compared by bit pattern (generator#636)"
printf 'version: 1\nmessages:\n' > "$WORK/fdef.yaml"
python3 "$ROOT/tests/conformance/lib/check_float_default.py" --emit-schema >> "$WORK/fdef.yaml"
zig_build "$WORK/fdef.yaml" "$WORK/fdef"
python3 "$ROOT/tests/conformance/lib/check_float_default.py" "Zig" --backend zig \
    -- "$WORK/fdef/zig-out/bin/harness"

# A native array round-trips at every length, for every element kind
# (generator#550, #643): lengths either side of 16, empty, and 257 elements for
# the unbounded field, all 14 kinds in one message per round. The shared driver
# prints its own schema and runs on both decode surfaces; `streamdecode` drips
# the message, so a long array crosses chunk boundaries.
echo "==> native arrays round-trip at every length, for every element kind (generator#643)"
printf 'version: 1\nmessages:\n' > "$WORK/arrlen.yaml"
python3 "$ROOT/tests/conformance/lib/check_array_lengths.py" --emit-schema >> "$WORK/arrlen.yaml"
zig_build "$WORK/arrlen.yaml" "$WORK/arrlen"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_array_lengths.py" "Zig" --verb "$surface" \
        -- "$WORK/arrlen/zig-out/bin/harness"
done

# An over-bound value is refused at encode (ARCHITECTURE §9.6; generator#656): a
# string or blob past `maxlen`, an array past `maxcount`, a scalar past its width.
# The shared driver prints its own schema; its KNOWN_GAP lists what still fails.
echo "==> an over-bound value is refused at encode (generator#656)"
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" --self-test
printf 'version: 1\nmessages:\n' > "$WORK/encbnd.yaml"
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" --emit-schema >> "$WORK/encbnd.yaml"
zig_build "$WORK/encbnd.yaml" "$WORK/encbnd"
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" "Zig" --backend zig \
    -- "$WORK/encbnd/zig-out/bin/harness"

# Explicit empty is not absent (MESSAGE_SPEC §2; generator#645): an empty array,
# string or blob whose declared default is non-empty is a value, written as a
# zero-length one and read back empty; `{}` writes nothing and reads back as
# the defaults. The shared driver prints its own schema and asserts the exact
# bytes of each case.
echo "==> explicit empty is not absent (generator#645)"
printf 'version: 1\nmessages:\n' > "$WORK/emptyabs.yaml"
python3 "$ROOT/tests/conformance/lib/check_empty_vs_absent.py" --emit-schema >> "$WORK/emptyabs.yaml"
zig_build "$WORK/emptyabs.yaml" "$WORK/emptyabs"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_empty_vs_absent.py" "Zig" --verb "$surface" \
        -- "$WORK/emptyabs/zig-out/bin/harness"
done

# Gate 10 (ARCHITECTURE §12): every generated file -- message.zig, the harness,
# build.zig and build.zig.zon -- must pass `zig fmt --check`, so a user's own
# zig fmt gate over a tree holding generated code passes. The backend emits zig
# fmt layout itself (generators/zig/layout.go) and sofabgen never runs zig, so
# this checks the EMITTERS at the DEFAULT --format value; there is no external
# pass to ask for.
#
# The check gets a tree of its own rather than sweeping the trees built above:
# those hold this suite's hand-written fixtures (stream_check.zig and
# ownership_check.zig, copied in as src/main.zig), which are not generated code,
# and a tree of its own covers every schema and config this run used instead of
# the two that happened to be listed. Zig is the target where that matters most:
# its layout comes from a hand-written pass, not from the real formatter.
echo "==> gate 10: regenerating every schema for the formatter check"
format_gen zig "$WORK/fmt/ex" --config "$WORK/cfg.yaml" --in "$ROOT/examples/messages/example.yaml"
format_gen zig "$WORK/fmt/conf" --config "$WORK/cfg.yaml" --in "$WORK/conf.yaml"
format_gen zig "$WORK/fmt/tables" --config "$WORK/cfg_tables.yaml" --in "$WORK/tables.yaml"
format_gen zig "$WORK/fmt/fill" --config "$WORK/cfg.yaml" --in "$ROOT/tests/conformance/lib/maxsize_fill.yaml"
format_gen zig "$WORK/fmt/skiprepro" --config "$WORK/cfg.yaml" --in "$WORK/skiprepro.yaml"
format_gen zig "$WORK/fmt/probe" --config "$WORK/cfg.yaml" --in "$WORK/probe.yaml"
format_gen zig "$WORK/fmt/lim" --config "$WORK/cfg_lim.yaml" --in "$WORK/dyn.yaml"
format_gen zig "$WORK/fmt/nolim" --config "$WORK/cfg.yaml" --in "$WORK/dyn.yaml"
format_gen zig "$WORK/fmt/sblim" --config "$WORK/cfg_sb.yaml" --in "$WORK/dynsb.yaml"
format_gen zig "$WORK/fmt/wrap" --config "$WORK/cfg_lim.yaml" --in "$WORK/wrap.yaml"
format_gen zig "$WORK/fmt/closed" --config "$WORK/cfg.yaml" --in "$WORK/closed.yaml"
format_gen zig "$WORK/fmt/growth" --config "$WORK/cfg_lim.yaml" --in "$WORK/growth.yaml"
format_gen zig "$WORK/fmt/repeated" --config "$WORK/cfg.yaml" --in "$WORK/repeated.yaml"
format_gen zig "$WORK/fmt/union" --config "$WORK/cfg.yaml" --in "$WORK/union.yaml"
format_gen_corpus zig "$WORK/fmt" --config "$WORK/cfg.yaml"
check_format zig "$WORK/fmt"

# The backend's own Go tests, unfiltered, against this corelib: any skip fails
# (tests/conformance/lib/backend_tests.sh).
run_backend_tests generators/zig SOFAB_ZIG_CORELIB "$CORELIB"

echo "PASS"
