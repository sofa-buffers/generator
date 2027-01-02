#!/usr/bin/env sh
# Reproducible C# conformance harness: generate -> dotnet build (vs corelib-cs)
# -> round-trip -> byte-exact shared-vector conformance.
#
# Usage: tests/conformance/csharp/run.sh [corelib-cs]   (or set $SOFAB_CS_CORELIB)
# Requires: go, dotnet, git, python3.
set -eu

# Corelib checkout + ref pinning (docs/CI.md).
. "$(dirname "$0")/../lib/corelib.sh"

# Shared MAX_SIZE fill check (ARCHITECTURE §9.6).
. "$(dirname "$0")/../lib/maxsize_fill.sh"
# Backend Go tests against the real corelib (lib/backend_tests.sh).
. "$(dirname "$0")/../lib/backend_tests.sh"
. "$(dirname "$0")/../lib/max_message_size.sh"
. "$(dirname "$0")/../lib/stream_encode.sh"
# The header_limits / invalid_utf8 side tables (generator#651).
. "$(dirname "$0")/../lib/tables.sh"
# Every corpus + realworld message, round-tripped (generator#655).
. "$(dirname "$0")/../lib/corpus_roundtrip.sh"

ROOT=$(cd "$(dirname "$0")/../../.." && pwd)
CORELIB="${1:-${SOFAB_CS_CORELIB:-}}"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
export DOTNET_SYSTEM_GLOBALIZATION_INVARIANT=1 DOTNET_CLI_TELEMETRY_OPTOUT=1 DOTNET_NOLOGO=1

# Warnings are errors in EVERY build of generated code (ARCHITECTURE §12 gate 9):
# a warning in Message.cs is a hard error in a consumer's TreatWarningsAsErrors
# build, so it must fail here first. Every `dotnet build` below goes through
# dbuild, so a new step cannot skip the policy. -warnaserror is an MSBuild switch
# and reaches the referenced corelib-cs project as well. The build output goes
# to a log that is printed on failure; `-v q` alone would hide the error text.
DOTNET_STRICT="-warnaserror"
dbuild() {
    ( cd "$1" && dotnet build -v q $DOTNET_STRICT >"$WORK/dotnet-build.log" 2>&1 ) || {
        cat "$WORK/dotnet-build.log"; echo "FAIL: dotnet build $DOTNET_STRICT in $1"; exit 1; }
}

if [ -z "$CORELIB" ]; then
    clone_corelib corelib-cs "$WORK/corelib"
    CORELIB="$WORK/corelib"
fi
export SOFAB_CS_CORELIB="$CORELIB"
log_corelib corelib-cs "$CORELIB"
log_vectors corelib-cs "$CORELIB"

cat > "$WORK/cfg.yaml" <<'YAML'
generic: { emit: project }
targets: { csharp: { namespace: Sofabuffers } }
YAML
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

build() {
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang csharp --in "$1" --out "$2" )
    dbuild "$2"
}

echo "==> generating + building example + conformance projects"
build "$ROOT/examples/messages/example.yaml" "$WORK/ex"
build "$WORK/conf.yaml" "$WORK/conf"

echo "==> JSON encode -> decode round-trip"
IN='{"someu8":200,"someu16":4242,"someu32":3000000,"someu64":18446744073709551614,"somei8":-42,"somei16":31000,"somei32":123456789,"somei64":-9223372036854775807,"somefp32":1.5,"somefp64":-2.5,"somebool":false,"somestring":"round trip","someblob":[1,2,3,4],"someenum":33,"somebitfield":1,"someuintarray":[9,8,7,6],"someintarray":[-1,-2,-3,-4,-5],"somefloatarray":[0.5,0.25,-0.75],"somestringarray":["a","bb","ccc"],"someblobarray":[[1],[2,3]],"somestruct":{"nestedint":12,"nestedstring":"deep","nestedstruct":{"deepint":99}},"someunion":{"option1":4242},"somestructwitharray":{"label":"lbl","values":[9,9,9,9]},"somestructarray":[{"x":1,"y":2},{"x":-3,"y":-4}],"somematrix":[[1,2,3,4],[5,6,7,8]],"someunionarray":[{"asint":7},{"asint":-8}],"someenumarray":[1,0,2,1],"someboolarray":[false,false,true],"somebitfieldarray":[1,2,3],"somemap":[{"key":"k","value":5}]}'
H="dotnet $WORK/ex/bin/Debug/net8.0/harness.dll"
OUT=$(printf '%s' "$IN" | $H encode myfirstmessage | $H decode myfirstmessage)
echo "$OUT" | grep -q '"someu64":18446744073709551614' || { echo "FAIL: u64 round-trip"; exit 1; }
echo "$OUT" | grep -q '"deepint":99' || { echo "FAIL: nested struct round-trip"; exit 1; }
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
OUT2=$(printf '%s' "$FULL" | $H encode myfirstmessage | $H decode myfirstmessage)
python3 "$ROOT/tests/conformance/lib/json_equal.py" "$FULL" "$OUT2" \
    --label "C#: the whole message round-trips to itself" || exit 1
echo "==> full-message round-trip OK ($(python3 -c "import json,sys;print(len(json.loads(sys.argv[1])))" "$FULL") fields compared as data)"
# Every field must sit OFF its schema default, or the round trip above compares
# a default with itself and cannot tell a working decode from a broken one.
BASE=$(printf '%s' '{}' | $H encode myfirstmessage | $H decode myfirstmessage)
python3 "$ROOT/tests/conformance/lib/check_nondefault.py" "$BASE" "$FULL" \
    --label "csharp: round-trip fixture" || exit 1
echo "==> round-trip fixture OK (no field sits on its schema default)"

# Decode into a REUSED destination (TryDecode(data, msg), generator#757). The
# destination is Reset before the feed, so it must read exactly as a fresh decode:
# every fixture -- the full one above, two sparse ones and the empty payload -- is
# decoded into a destination already holding every other one, and once more with
# each malformed tail, where it must hold the fields decoded before the error and
# none of the older message's. The sparse fixtures leave fields out and at their
# default, shorten arrays, switch the union to another option, and leave the blob
# out (`short`) or empty (`other`). Compared as data and as re-encoded bytes.
echo "==> a reused destination reads as a fresh decode (generator#757)"
python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" --self-test || exit 1
python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" "csharp: example.yaml" \
    --msg myfirstmessage \
    --fixture "full=$FULL" \
    --fixture 'short={"someu8":9,"someuintarray":[5],"somestringarray":["z"],"somestructarray":[{"x":0,"y":0},{"x":5,"y":0}],"somematrix":[[],[3]],"someunion":{"option3":{"unionstructint":4,"unionstructbool":true}},"someboolarray":[true],"somestruct":{"nestedint":1}}' \
    --fixture 'other={"somestring":"s","someblob":[],"someintarray":[],"someunion":{"option2":"two"},"someunionarray":[{"asstring":"q"}],"somemap":[{"key":"k","value":0}],"somestructwitharray":{"values":[]}}' \
    -- $H || exit 1
# The driver's own schema, every image forged by the driver: a field of each shape
# a reset has to put back, among them a union whose DEFAULT option is a struct
# (a parent's Reset() swaps a new object into that option) with an array option,
# struct arrays whose List is refilled with new elements, and a blob that falls
# back to a declared default.
printf 'version: 1\nmessages:\n' > "$WORK/reuse.yaml"
python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" --emit-schema >> "$WORK/reuse.yaml"
build "$WORK/reuse.yaml" "$WORK/reuse"
python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" "csharp: own schema" \
    -- dotnet "$WORK/reuse/bin/Debug/net8.0/harness.dll" || exit 1

# The BOUNDED encode arm (CORELIB_PLAN §5.1, ARCHITECTURE §9.6, generator#415).
# Generated code owns the output buffer and the corelib never grows or
# reallocates it, so the worst-case size the backend derives from the schema --
# emitted as MaxSize and used verbatim as `new byte[MaxSize]` -- is the only
# thing between a legal message and a BufferFull. That number ships in every
# generated class and every encode above already runs through it -- what nothing
# here asserted is that it is EXACT.
#
# The fill message pins it from both sides: filling every field to its declared
# bound must encode to exactly MaxSize bytes, so the buffer can be neither short
# (a legal message would not fit) nor slack (RAM paid for nothing). Why that
# needs both a constant leg and an encoder leg is argued once, in the driver.
echo "==> bounded encode buffer is exactly MAX_SIZE (ARCHITECTURE §9.6)"
build "$ROOT/tests/conformance/lib/maxsize_fill.yaml" "$WORK/fill"
check_maxsize_constant csharp "$WORK/fill/Message.cs" \
    "public const int MaxSize = $SOFAB_MAXSIZE_FILL_BYTES;\$"
check_maxsize_fill csharp dotnet "$WORK/fill/bin/Debug/net8.0/harness.dll" encode fill
check_maxsize_fill_decode csharp dotnet "$WORK/fill/bin/Debug/net8.0/harness.dll" decode fill
check_maxsize_fill_decode csharp/stream dotnet "$WORK/fill/bin/Debug/net8.0/harness.dll" streamdecode fill

# Over-count scalar array (generator#100): someuintarray declares maxcount: 4
# (id 15 -> header 0x7b = 15<<3 | unsigned-array). 5 wire elements MUST be
# INVALID per MESSAGE_SPEC 3+7 (decode exits non-zero); exactly 4 still decode.
echo "==> over-count scalar array must reject (generator#100)"
printf '\173\005\001\002\003\004\005' > "$WORK/overcount.bin"
printf '\173\004\001\002\003\004' > "$WORK/control.bin"
if $H decode myfirstmessage < "$WORK/overcount.bin" >/dev/null 2>&1; then
    echo "FAIL: over-count scalar array (5 > count 4) must be INVALID"; exit 1
fi
$H decode myfirstmessage < "$WORK/control.bin" >/dev/null || { echo "FAIL: control (count == 4) must decode"; exit 1; }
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
$H decode myfirstmessage < "$WORK/fp64_at_fp32.bin" >/dev/null || { echo "FAIL: fp64 array at an fp32-declared id must be skipped, not bounded"; exit 1; }
if $H decode myfirstmessage < "$WORK/fp32_overcount.bin" >/dev/null 2>&1; then
    echo "FAIL: fp32 array with count 5 > 3 at its own id must stay INVALID"; exit 1
fi
echo "==> fixlen-array subtype ordering OK"

# ...and step 3 of that same order (CORELIB_PLAN S4.8.1, generator#411): a fixlen
# array whose subtype is neither fp32 nor fp64 -- a string, a blob, or a reserved
# 0x4-0x7 -- is INVALID, not a skip. The block above pins steps 4 and 5; step 3
# sits before both, and before the schema: S4.8 admits no fixlen array of string
# or blob, so no schema could have declared one and the bytes are malformed
# whatever follows. Routing that into the S7.3 skip would accept a construct the
# format does not have -- and generated C# could not notice, since its array
# arm only asks whether the announced kind is the one it declared and returns
# quietly when it is not. The fixlen_word never reaches it; the corelib decides
# at the word.
#
# One shared driver for all eleven suites (ARCHITECTURE S12). It derives every
# fixture from the schema's own somefloatarray declaration, so the ids it writes
# and the values it asserts cannot drift from what the harness was built with,
# and it compares the skipped field's default as JSON numbers rather than by
# grep, which is what lets one table serve backends that render it three ways.
#
# Run on BOTH decode surfaces. The verdict is the corelib's, taken at the
# fixlen_word, and several corelibs reach that word twice -- one arm for a
# whole-buffer decode and a separate one for the chunked path -- so a table that
# only ever ran the one-shot verb passes with the streaming copy mutated. This is
# the sweep the shared-vector and growth drivers beside it already do.
echo "==> a string/blob/reserved fixlen-array subtype is INVALID (generator#411)"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_fixlen_array_subtype.py" "csharp" \
        --verb "$surface" --invalid-pattern 'InvalidMessage' \
        -- $H
done

# Over-index wrapper array (generator#142): somestringarray declares maxcount: 5
# (id 18). A string element with a wire index >= 5 is INVALID for every target
# (MESSAGE_SPEC S5.1/S7), never grown-into -- which also bounds an over-index
# heap-amplification DoS. Wire: 96 01 (sequence_begin id 18) 2a (string id 5,
# over-index) 0a 78 (fixlen "x") 07 (sequence_end); control puts it at id 4.
echo "==> over-index wrapper array must reject (generator#142)"
printf '\226\001\052\012\170\007' > "$WORK/overindex.bin"
printf '\226\001\042\012\170\007' > "$WORK/overindex_control.bin"
if $H decode myfirstmessage < "$WORK/overindex.bin" >/dev/null 2>&1; then
    echo "FAIL: over-index wrapper element (id 5 >= count 5) must be INVALID"; exit 1
fi
$H decode myfirstmessage < "$WORK/overindex_control.bin" >/dev/null || { echo "FAIL: control (index 4 < 5) must decode"; exit 1; }
echo "==> over-index reject OK"

# Over-maxlen scalar blob (Option B / MESSAGE_SPEC S7.1): someblob (id 12) declares
# maxlen: 16. A 17-byte blob exceeds it -> INVALID, never truncated. Wire: 62 (blob
# id12) 8b 01 (fixlen word len 17, blob subtype 3) + 17 bytes; control is 16 bytes.
echo "==> over-maxlen string/blob must reject (Option B, S7.1)"
printf '\142\213\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001' > "$WORK/overmaxlen.bin"
printf '\142\203\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001' > "$WORK/overmaxlen_control.bin"
if $H decode myfirstmessage < "$WORK/overmaxlen.bin" >/dev/null 2>&1; then
    echo "FAIL: over-maxlen blob (17 > maxlen 16) must be INVALID"; exit 1
fi
$H decode myfirstmessage < "$WORK/overmaxlen_control.bin" >/dev/null || { echo "FAIL: control (16 == maxlen) must decode"; exit 1; }
echo "==> over-maxlen reject OK"

# ...and the same violation with the message cut RIGHT AFTER the word that
# carries it (MESSAGE_SPEC S5.2, generator#267). The over-maxlen is fully
# established by the fixlen length word -- 17 > maxlen 16 is decided by bytes
# already on the wire -- so running out of input cannot downgrade the verdict.
#
# The guard used to live in the PAYLOAD callback, which never fires for a message
# that ends here, so this reported INCOMPLETE. The corelib hook announcing a
# fixlen field at its length word is what makes the verdict available in time.
#
#   62      blob, field id 12 ((12<<3)|2)
#   8b 01   fixlen word: byte length 17, blob subtype -> ((17<<3)|3)
#   <EOF>   not one payload byte
echo "==> over-maxlen + truncation must be INVALID, not INCOMPLETE (generator#267)"
printf '\142\213\001' > "$WORK/overmaxlen_trunc.bin"
printf '\142\203\001' > "$WORK/inmaxlen_trunc.bin"
# The two verdicts arrive on DIFFERENT channels here, which is this backend's
# documented contract rather than an accident: tryDecode returns
# COMPLETE/INCOMPLETE and malformed input THROWS. So the assertion is that the
# over-bound message throws (INVALID) while the in-bound one returns INCOMPLETE
# -- and the second half is what makes this an ordering check rather than a
# blanket reject.
if $H trydecode myfirstmessage < "$WORK/overmaxlen_trunc.bin" >/dev/null 2>"$WORK/omt.err"; then
    echo "FAIL: over-maxlen(17>16)+truncated must be INVALID, not a returned status"; exit 1
fi
grep -q "INVALID_MSG\|InvalidMessage" "$WORK/omt.err" || {
    echo "FAIL: over-maxlen(17>16)+truncated must report INVALID; got:"; cat "$WORK/omt.err"; exit 1; }
ST=$($H trydecode myfirstmessage < "$WORK/inmaxlen_trunc.bin" | sed -n 1p)
[ "$ST" = "INCOMPLETE" ] || { echo "FAIL: in-bound(16==16)+truncated -> $ST (want INCOMPLETE)"; exit 1; }
echo "==> maxlen/truncation ordering OK"

# Contradictory wire type (MESSAGE_SPEC S7.3, generator#174): a field whose header
# wire type is not the one its declared type maps to -- for fixlen, including the
# subtype -- is SKIPPED, exactly like an unknown id. someu8 (id 0) is declared u8
# (unsigned wire type) and keeps its schema default 7. Wire: 01 = id 0 with wire
# type SIGNED (1), then the zig-zag varint 06 (= 3). Control: 00 09 is the same id
# with the correct unsigned wire type and must decode to 9.
echo "==> contradictory wire type must skip (MESSAGE_SPEC S7.3, generator#174)"
printf '\001\006' > "$WORK/wiremismatch.bin"
printf '\000\011' > "$WORK/wiremismatch_control.bin"
OUT=$($H decode myfirstmessage < "$WORK/wiremismatch.bin") \
    || { echo "FAIL: mismatched wire type must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"someu8":7' || { echo "FAIL: skipped field must keep its default 7; got: $OUT"; exit 1; }
OUT=$($H decode myfirstmessage < "$WORK/wiremismatch_control.bin") \
    || { echo "FAIL: control (correct wire type) must decode"; exit 1; }
echo "$OUT" | grep -q '"someu8":9' || { echo "FAIL: control must decode to 9; got: $OUT"; exit 1; }
echo "==> wire-type skip OK"

# Contradictory ARRAY wire type at a scalar id (MESSAGE_SPEC S7.3, generator#183):
# the array wire types are wire types like any other, so an integer ARRAY header
# at an id declared as a scalar integer is just as contradictory as a signed
# header at an unsigned field and MUST be SKIPPED. corelib-cs delivers array
# elements one-by-one through the same Unsigned/Signed callbacks a lone scalar
# uses, so this is the one contradiction the (scope, id) dispatch cannot see on
# its own -- the generated visitor arms a skip counter from the ArrayBegin count.
# someu8 (id 0, default 7): 03 = id 0 with wire type 3 (unsigned ARRAY), 01 count,
# 05 element -> must stay 7, NOT become 5.
# somei8 (id 4, default 10): 24 = id 4 with wire type 4 (signed ARRAY), 01 count,
# 06 element (zig-zag 3) -> must stay 10, NOT become 3.
# Controls: 21 06 is id 4 with the correct SIGNED scalar wire type (-> 3), and
# 7b 04 01 02 03 04 is someuintarray (id 15, count 4) legitimately declaring an
# unsigned array -> [1,2,3,4], which must never be disarmed by the skip counter.
echo "==> array wire type at a scalar id must skip (MESSAGE_SPEC S7.3, generator#183)"
printf '\003\001\005' > "$WORK/arr_at_u8.bin"
printf '\044\001\006' > "$WORK/arr_at_i8.bin"
printf '\041\006' > "$WORK/arr_at_i8_control.bin"
printf '\173\004\001\002\003\004' > "$WORK/arr_legit.bin"
OUT=$($H decode myfirstmessage < "$WORK/arr_at_u8.bin") \
    || { echo "FAIL: unsigned array at a scalar u8 id must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"someu8":7' || { echo "FAIL: skipped array must leave someu8 at its default 7; got: $OUT"; exit 1; }
OUT=$($H decode myfirstmessage < "$WORK/arr_at_i8.bin") \
    || { echo "FAIL: signed array at a scalar i8 id must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"somei8":10' || { echo "FAIL: skipped array must leave somei8 at its default 10; got: $OUT"; exit 1; }
OUT=$($H decode myfirstmessage < "$WORK/arr_at_i8_control.bin") \
    || { echo "FAIL: control (correct signed scalar wire type) must decode"; exit 1; }
echo "$OUT" | grep -q '"somei8":3' || { echo "FAIL: control must decode somei8 to 3; got: $OUT"; exit 1; }
OUT=$($H decode myfirstmessage < "$WORK/arr_legit.bin") \
    || { echo "FAIL: control (declared unsigned array) must decode"; exit 1; }
echo "$OUT" | grep -q '"someuintarray":\[1,2,3,4\]' || { echo "FAIL: a declared integer array must still decode to [1,2,3,4]; got: $OUT"; exit 1; }
echo "==> array-at-scalar skip OK"

# MIS-TYPED ARRAY KIND at an ARRAY-declared id (MESSAGE_SPEC S7.3, generator#254):
# the residual case of the rule above. someuintarray (id 15) declares u32[4], which
# maps to the ARRAY_UNSIGNED wire type; a header carrying ARRAY_SIGNED at that id is
# just as contradictory as an array at a scalar id and MUST be skipped whole --
# which includes NOT RESIZING the declared field from the skipped header's count
# ("MUST NOT decode its payload into the declared field"). What used to leak here is
# the LENGTH, not the element: the message re-encoded as a ONE-element array holding
# 0, so the assertion is that someuintarray is still its full 4-element default.
# Wire: 7c = id 15 with wire type ARRAY_SIGNED (4), 01 = count 1, 06 = zig-zag 3.
# Mirror: 83 01 = id 16 (declared i32[5]) with ARRAY_UNSIGNED (3), count 1, 05.
# Over-count mis-typed: 7c 05 ... = 5 elements at a maxcount:4 field. The schema bound
# applies only to a field that SURVIVES S7.3, so this is skipped, NOT a false
# INVALID -- contrast overcount.bin above, which is correctly typed and IS INVALID.
# Control: 7b 01 05 is id 15 with the correct ARRAY_UNSIGNED wire type -> [5].
echo "==> mis-typed array kind at an array id must skip, not resize (S7.3, generator#254)"
printf '\174\001\006' > "$WORK/mistyped_array.bin"
printf '\203\001\001\005' > "$WORK/mistyped_array_mirror.bin"
printf '\174\005\002\004\006\010\012' > "$WORK/mistyped_array_overcount.bin"
printf '\173\001\005' > "$WORK/mistyped_array_control.bin"
OUT=$($H decode myfirstmessage < "$WORK/mistyped_array.bin") \
    || { echo "FAIL: mis-typed array kind must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"someuintarray":\[0,1,1000,4294967295\]' \
    || { echo "FAIL: a skipped array must not resize someuintarray (default [0,1,1000,4294967295]); got: $OUT"; exit 1; }
OUT=$($H decode myfirstmessage < "$WORK/mistyped_array_mirror.bin") \
    || { echo "FAIL: mis-typed array kind (unsigned header at a signed array) must skip"; exit 1; }
echo "$OUT" | grep -q '"someintarray":\[10,20,300,4000,50000\]' \
    || { echo "FAIL: a skipped array must not resize someintarray (default [10,20,300,4000,50000]); got: $OUT"; exit 1; }
OUT=$($H decode myfirstmessage < "$WORK/mistyped_array_overcount.bin") \
    || { echo "FAIL: an over-count MIS-TYPED array must be skipped, not INVALID"; exit 1; }
echo "$OUT" | grep -q '"someuintarray":\[0,1,1000,4294967295\]' \
    || { echo "FAIL: over-count mis-typed array must leave someuintarray at its default; got: $OUT"; exit 1; }
OUT=$($H decode myfirstmessage < "$WORK/mistyped_array_control.bin") \
    || { echo "FAIL: control (correct ARRAY_UNSIGNED wire type) must decode"; exit 1; }
echo "$OUT" | grep -q '"someuintarray":\[5\]' \
    || { echo "FAIL: control must decode someuintarray to [5]; got: $OUT"; exit 1; }
echo "==> mis-typed array kind skip OK"

# fp ARRAY delivered to a SCALAR-declared fp id (MESSAGE_SPEC S7.3, generator#193):
# the fp analogue of the integer case above. corelib-cs streams a fixlen (fp) array
# element-by-element through the very Fp32()/Fp64() callbacks a lone scalar uses, so
# without the ArrayBegin-armed skip counter the element would land in the scalar's
# arm. somefp64 (id 9, declared fp64, default 3.141592653589793) receives an fp64
# ARRAY and must be skipped whole.
# Wire: 4d = id 9 wire type ARRAY_FIXLEN (5), 01 = count 1, 41 = fixlen word (len 8,
#       FP64 subtype), then 2.5 little-endian.
# Control: 4a 41 + 2.5 is id 9 with the correct scalar FIXLEN wire type -> 2.5.
printf '\115\001\101\000\000\000\000\000\000\004\100' > "$WORK/fp_arr_at_scalar.bin"
printf '\112\101\000\000\000\000\000\000\004\100' > "$WORK/fp_arr_at_scalar_control.bin"
OUT=$($H decode myfirstmessage < "$WORK/fp_arr_at_scalar.bin") \
    || { echo "FAIL: fp array at a scalar id must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"somefp64":3.14159265358979' || { echo "FAIL: skipped fp array must leave somefp64 at its default 3.141592653589793; got: $OUT"; exit 1; }
OUT=$($H decode myfirstmessage < "$WORK/fp_arr_at_scalar_control.bin") \
    || { echo "FAIL: control (correct scalar fixlen wire type) must decode"; exit 1; }
echo "$OUT" | grep -q '"somefp64":2.5' || { echo "FAIL: control must decode somefp64 to 2.5; got: $OUT"; exit 1; }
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
OUT=$($H decode myfirstmessage < "$WORK/reopen_struct.bin") \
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
OUT=$($H decode myfirstmessage < "$WORK/reopen_array.bin") \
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
OUT=$($H decode myfirstmessage < "$WORK/fixsubtype.bin") \
    || { echo "FAIL: mismatched fixlen subtype must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"somefp64":3.14159265358979' || { echo "FAIL: skipped fixlen field must keep its default 3.141592653589793; got: $OUT"; exit 1; }
OUT=$($H decode myfirstmessage < "$WORK/fixsubtype_control.bin") \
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
# Nothing is gated here: C# `string` is a S6.4.1 Unicode target, always strict,
# and the option MAY be omitted entirely -- there is no switch to turn the check
# off and gating the declared half would only hide a regression. What this pins on
# the generated side is the #257/#258 destination guard: Message.String(...) opens
# with a `switch ((cur, id))` whose `default: return;` fires BEFORE the payload
# accumulator is touched, and corelib-cs validates inside PayloadAcc.String ->
# Utf8.Decode. Delete that guard and the skip rows go red.
#
# The category comes from the error text, not from `trydecode`: TryDecode lets a
# SofabException escape for every InvalidMessage instead of returning
# DecodeStatus.Invalid (measured on invalid UTF-8 and on an over-count array; it
# does return INCOMPLETE correctly), so it cannot serve as the category channel.
# `--invalid-pattern` is the same channel the generator#411 driver call above uses.
echo "==> a skipped string is not UTF-8-validated (CORELIB_PLAN S6.4.5, generator#417)"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_skipped_string_utf8.py" "csharp" \
        --verb "$surface" --invalid-pattern 'InvalidMessage' \
        -- $H
done

# ...at every other string position, plus the encode half (generator#652).
echo "==> invalid UTF-8 at every string position + multi-byte round trip (generator#652)"
for surface in decode streamdecode; do
    ENC=; [ "$surface" = decode ] && ENC="--encode"
    python3 "$ROOT/tests/conformance/lib/check_utf8_positions.py" "csharp" \
        --verb "$surface" --invalid-pattern 'InvalidMessage' $ENC \
        -- $H
done

# The surrogate half of the encode check cannot go through the JSON harness:
# System.Text.Json refuses a lone-surrogate escape itself, before the corelib is
# reached. SurrogateCheck.cs builds the strings in C# and calls Encode() directly.
echo "==> unpaired surrogate is refused by the encoder (CORELIB_PLAN §6.4.1, generator#652)"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang csharp \
    --in "$ROOT/examples/messages/example.yaml" --out "$WORK/sur" )
rm "$WORK/sur/Program.cs"
cp "$ROOT/tests/conformance/csharp/SurrogateCheck.cs" "$WORK/sur/"
dbuild "$WORK/sur"
dotnet "$WORK/sur/bin/Debug/net8.0/harness.dll" \
    || { echo "FAIL: the encoder accepted or mis-categorised an unpaired surrogate"; exit 1; }

# The harness cannot build a null element from JSON, so a program of its own does: a
# null element must encode like a default one and keep the length of the array.
echo "==> a null array element is the element default (MESSAGE_SPEC §5.1, generator#834)"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang csharp \
    --in "$ROOT/tests/conformance/lib/null_elements.yaml" --out "$WORK/nulls" )
rm "$WORK/nulls/Program.cs"
cp "$ROOT/tests/conformance/csharp/NullElements.cs" "$WORK/nulls/"
dbuild "$WORK/nulls"
dotnet "$WORK/nulls/bin/Debug/net8.0/harness.dll" \
    || { echo "FAIL: a null array element did not encode as the element default"; exit 1; }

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
echo "==> mis-typed later occurrence must not clear the array (MESSAGE_SPEC S7.4, generator#175)"
printf '\226\001\002\012\141\007\220\001\005' > "$WORK/skipped_occ_array.bin"
OUT=$($H decode myfirstmessage < "$WORK/skipped_occ_array.bin") \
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
OUT=$($H decode myfirstmessage < "$WORK/skipped_occ_struct.bin") \
    || { echo "FAIL: mis-typed later occurrence must decode, not error"; exit 1; }
echo "$OUT" | grep -q '"nestedstring":"x"' || { echo "FAIL: skipped occurrence must not clear the struct (nestedstring \"x\" lost); got: $OUT"; exit 1; }
echo "==> skipped occurrence keeps struct OK"

# A receiver cap answers LimitExceeded, a schema bound InvalidMessage (CORELIB_PLAN
# S6.3, generator#416, #648), on both decode surfaces. The generator#102 legs below
# stay beside it: they also cover over-cap-then-EOF precedence, a skipped field
# never being capped, which this table does not.
echo "==> a cap is LimitExceeded, a schema bound is InvalidMessage (S6.3, generator#416)"
printf 'version: 1\nmessages:\n' > "$WORK/refusal.yaml"
python3 "$ROOT/tests/conformance/lib/check_refusal_category.py" --emit-schema >> "$WORK/refusal.yaml"
python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" --emit-schema >> "$WORK/refusal.yaml"
cat > "$WORK/cfg-refusal.yaml" <<'YAML'
generic: { emit: project, max_dyn_array_count: 4, max_dyn_string_len: 8, max_dyn_blob_len: 8 }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-refusal.yaml" --lang csharp --in "$WORK/refusal.yaml" --out "$WORK/refusal" )
dbuild "$WORK/refusal"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_refusal_category.py" "csharp" \
        --verb "$surface" --limit-pattern 'LimitExceeded' --invalid-pattern 'InvalidMessage' \
        -- dotnet "$WORK/refusal/bin/Debug/net8.0/harness.dll"
done

# A refusal is TERMINAL, and the corelib is what holds that (CORELIB_PLAN 5.2 for
# malformed bytes, 6.3 for a receiver limit): IStream latches the verdict and
# re-throws the very code it was refused with from every later call, before
# looking at a byte. So a Finish() after a caught refusal must refuse too, under
# that same code -- it cannot hand back a message from a decoder that rejected
# one.
#
# generator#541 deleted the generated status latch that used to restate this one
# layer up. #528 records why: the old assertion read a remembered field that an
# EARLIER feed had already written, so it passed whether or not the mapping arm
# existed. Finish's answer cannot be a leftover -- nothing but this Finish
# produces it -- so this block is discriminating at every chunk width.
#
# The code is the real one now, not a status it was flattened into: a receiver
# cap reports LimitExceeded rather than the Incomplete the old mapping produced,
# which is what 6.3 asks for ("raise my limit" is not "these bytes are broken").
#
# All three arrival routes are covered: overcount.bin trips a GENERATED
# schema-bound guard mid-array, cap_eof_maxlen.bin trips one at a fixlen length
# word, and cap_str_over.bin is refused by the CORELIB's own cap check.
echo "==> a refusal is terminal: Finish refuses under the same code (generator#541, #647)"
python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" "csharp" \
    --marker finish --invalid-name InvalidMessage --limit-name LimitExceeded \
    -- dotnet "$WORK/refusal/bin/Debug/net8.0/harness.dll"

# The shared header-ceiling and invalid-UTF-8 tables (generator#651): a declared
# length or count and then end of input, at the top level and inside open sequences,
# answered at the word with the ceiling's own verdict and terminal; and every
# invalid_utf8 row decoded as INVALID. .NET strings are UTF-16 text, so no invalid
# string can be handed to the encoder and only the decode half runs. `TryDecode`
# throws on malformed input, so the category comes from the error text.
echo "==> header ceilings and invalid UTF-8, from the shared vector tables (generator#651)"
TABLES="$CORELIB/assets/test_vectors.json"
tables_schema "$TABLES" "$WORK/tables.yaml"
cat > "$WORK/cfg-tables.yaml" <<YAML
generic: $TABLES_GENERIC
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-tables.yaml" --lang csharp --in "$WORK/tables.yaml" --out "$WORK/tables" )
dbuild "$WORK/tables"
for surface in decode streamdecode; do
    MARK=""
    [ "$surface" = streamdecode ] && MARK="--marker finish --invalid-name InvalidMessage --limit-name LimitExceeded"
    python3 "$ROOT/tests/conformance/lib/check_header_limits.py" "$TABLES" "csharp" \
        --verb "$surface" --limit-pattern 'LimitExceeded' --invalid-pattern 'InvalidMessage' $MARK \
        -- dotnet "$WORK/tables/bin/Debug/net8.0/harness.dll"
    python3 "$ROOT/tests/conformance/lib/check_invalid_utf8.py" "$TABLES" "csharp" \
        --verb "$surface" --limit-pattern 'LimitExceeded' --invalid-pattern 'InvalidMessage' \
        -- dotnet "$WORK/tables/bin/Debug/net8.0/harness.dll"
done

# Receiver-side decode limits (generator#102): `a` is a count-less array
# (id 0 -> header 0x03 = 0<<3 | unsigned-array), so a configured
# max_dyn_array_count: 4 makes a wire count of 5 fail decode with
# LimitExceeded (non-zero exit) at the count header; exactly 4 still decode,
# and the same oversized bytes decode fine against a project generated with no
# key set -- which is the TARGET DEFAULT, not unlimited (generator#385): 5
# elements is far under it, which is the point of a default sized as an
# amplification barrier rather than as application policy.
echo "==> receiver-side decode limits (generator#102)"
cat > "$WORK/dyn.yaml" <<'YAML'
version: 1
messages:
  dyn: { payload: { a: { id: 0, type: array, items: { type: u64 } } } }
YAML
cat > "$WORK/cfg-limit.yaml" <<'YAML'
generic: { emit: project, max_dyn_array_count: 4 }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-limit.yaml" --lang csharp --in "$WORK/dyn.yaml" --out "$WORK/dynlim" )
dbuild "$WORK/dynlim"
build "$WORK/dyn.yaml" "$WORK/dynfree"
HL="dotnet $WORK/dynlim/bin/Debug/net8.0/harness.dll"
HF="dotnet $WORK/dynfree/bin/Debug/net8.0/harness.dll"
printf '\003\005\001\002\003\004\005' > "$WORK/overlimit.bin"
printf '\003\004\001\002\003\004' > "$WORK/atlimit.bin"
if $HL decode dyn < "$WORK/overlimit.bin" >/dev/null 2>&1; then
    echo "FAIL: 5 elements above max_dyn_array_count 4 must fail decode"; exit 1
fi
$HL decode dyn < "$WORK/atlimit.bin" >/dev/null || { echo "FAIL: 4 elements at the limit must decode"; exit 1; }
$HF decode dyn < "$WORK/overlimit.bin" >/dev/null || { echo "FAIL: default-cap project must decode the oversized message"; exit 1; }
echo "==> decode limits OK"

# CORELIB_PLAN 6.2.1, "a skipped field is never capped": a limit bounds an
# ALLOCATION, and a field MESSAGE_SPEC 7.3 skips is walked, not materialised, so
# no cap may reach it. A decode that steps over an over-cap field it was never
# going to read stays Complete (generator#410).
#
# 7.3 skips two shapes and they fail independently, so both run:
#
#   04 05 ...  id 0 IS declared, but as array<u64> -- UNSIGNED. A SIGNED array
#              header (wire type 4) there was never this field's value.
#   4b 05 ...  id 9, an id this message does not declare at all.
#
# Both carry a count of 5, one over max_dyn_array_count: 4. What keeps them
# Complete is ordering: the emitted ArrayBegin arms the skip counter first, and
# the cap sits inside the `case <id>:` arm behind the ArrayKind test. Hoist it to
# the top of the callback, or drop the kind test, and both rows answer
# LimitExceeded while every assertion above still passes -- the cap is still
# present and still fires on the control. TryDecode reads the CATEGORY (6.3)
# rather than an exit status.
echo "==> a 7.3-skipped field is never capped (CORELIB_PLAN 6.2.1, generator#410)"
printf '\004\005\000\000\000\000\000' > "$WORK/skipmistyped.bin"
printf '\113\005\001\001\001\001\001' > "$WORK/skipunknown.bin"
for v in skipmistyped skipunknown; do
    ST=$($HL trydecode dyn < "$WORK/$v.bin" 2>"$WORK/$v.err" | head -n1) || {
        echo "FAIL: $v -- an over-cap SKIPPED array must not be rejected; got:"; cat "$WORK/$v.err"; exit 1; }
    [ "$ST" = "COMPLETE" ] || { echo "FAIL: $v -> $ST (want COMPLETE)"; exit 1; }
    # ...and skipped means untouched: `a` keeps its default rather than being
    # resized from the skipped header's count (7.3, 7.4).
    OUT=$($HL decode dyn < "$WORK/$v.bin")
    echo "$OUT" | grep -q '"a":\[\]' || { echo "FAIL: $v -- a skipped field must bind nothing; got: $OUT"; exit 1; }
done
# The control that keeps the pair honest: the SAME count at the SAME id with the
# MATCHING kind is this field's own count and stays the policy category. A
# backend that simply stopped capping would pass both rows above. The cap is
# raised by the generated visitor, which TryDecode does not catch, so the
# CATEGORY is read off the exception rather than off a status word.
if $HL trydecode dyn < "$WORK/overlimit.bin" >/dev/null 2>"$WORK/ctlcap.err"; then
    echo "FAIL: the matching-kind over-cap control must still be refused"; exit 1
fi
grep -q "LimitExceeded" "$WORK/ctlcap.err" \
    || { echo "FAIL: the control must stay LimitExceeded, not malformed input; got:"; cat "$WORK/ctlcap.err"; exit 1; }
echo "==> skipped-field cap exclusivity OK"

# The string/blob half of the same rule, and the half no "does it decode" row can
# check. A blob at an id the schema does not declare is SKIPPED: its bytes are
# walked over, never materialised (MESSAGE_SPEC S7.3; CORELIB_PLAN S6.2.1 "a
# skipped field is never capped", S6.6 "the codec allocates no payload storage").
# A decoder that copies the payload out and then drops it satisfies every status
# assertion in this file, so this one MEASURES: the probe decodes a message whose
# only field is a 1 MiB blob at an undeclared id and requires the decode to
# allocate a small fraction of it.
#
# max_dyn_blob_len: 8 is set on purpose. The same message is over the receiver cap
# by five orders of magnitude and must still decode Complete -- a skipped field is
# never capped -- while still costing nothing.
#
# The probe REPLACES the generated Program.cs: the project's own Main is the JSON
# harness, and this needs its own entry point in the same assembly.
echo "==> a S7.3-skipped 1 MiB blob allocates nothing (CORELIB_PLAN S6.2.1/S6.6)"
cat > "$WORK/skipblob.yaml" <<'YAML'
version: 1
messages:
  skipblob:
    payload:
      b: { id: 0, type: blob }
      s: { id: 1, type: string, maxlen: 32 }
YAML
cat > "$WORK/cfg-skipblob.yaml" <<'YAML'
generic: { emit: project, max_dyn_blob_len: 8 }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-skipblob.yaml" --lang csharp \
    --in "$WORK/skipblob.yaml" --out "$WORK/skipblob" )
rm "$WORK/skipblob/Program.cs"
cp "$ROOT/tests/conformance/csharp/SkippedBlobAlloc.cs" "$WORK/skipblob/"
dbuild "$WORK/skipblob"
dotnet "$WORK/skipblob/bin/Debug/net8.0/harness.dll" \
    || { echo "FAIL: a skipped blob must not be materialised"; exit 1; }
echo "==> skipped-blob allocation OK"

# A decoded message OWNS its bytes (CORELIB_PLAN §6.7 / §6.7.1, generator#412):
# no value the codec delivers may outlive the callback it arrived in, so the
# buffer a message was decoded from may be reused or overwritten the moment the
# call returns.
#
# Nothing else here reaches it. Every decode above and below hands the harness a
# buffer that stays alive and unmodified for the whole run -- the chunk-invariance
# row (generator#413) included, which compares two readers of the SAME live bytes
# and would see identical values out of an aliased destination. The oracle has to
# DESTROY the input between decode and re-encode, in the same process, holding the
# decoded object; that is what OwnershipCheck.cs does, on both surfaces the
# generated code offers and across a sweep of chunk sizes.
#
# Like the skipped-blob probe above it REPLACES the generated Program.cs -- the
# project's own Main is the JSON harness -- so it needs a project of its own, and
# it is generated from $WORK/cfg.yaml because it needs example.yaml's
# aliasing-capable fields AND that config's namespace, which the file names.
echo "==> a decoded message owns its bytes (CORELIB_PLAN §6.7, generator#412)"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang csharp \
    --in "$ROOT/examples/messages/example.yaml" --out "$WORK/own" )
rm "$WORK/own/Program.cs"
cp "$ROOT/tests/conformance/csharp/OwnershipCheck.cs" "$WORK/own/"
dbuild "$WORK/own"
dotnet "$WORK/own/bin/Debug/net8.0/harness.dll" \
    || { echo "FAIL: a decoded field aliased the buffer it was decoded from"; exit 1; }
echo "==> decode ownership OK"

# The string/blob half of the same rule, and the half a diff cannot check
# (CORELIB_PLAN 6.2.1, corelib-cs#101). The generated guard in front of the
# payload callback is gone: the cap now travels INTO PayloadAcc.String/.Blob,
# which compares `total` against it at the length header before it takes a byte.
# A removed guard with nothing behind it reads identically in review, so this
# runs the four cases that tell the two apart.
#
#   ds (id 0, no maxlen)   -> capped at max_dyn_string_len: 8
#   bs (id 1, maxlen: 32)  -> SCHEMA-bounded, and bounded ABOVE the cap
#   db (id 2, no maxlen)   -> capped at max_dyn_blob_len: 8
#
# Wire: header = (id<<3)|2 (fixlen), then a fixlen word = (len<<3)|subtype with
# subtype 2 = string, 3 = blob, then the payload bytes (0x61 = 'a').
echo "==> receiver caps on string/blob length (CORELIB_PLAN 6.2.1)"
cat > "$WORK/caps.yaml" <<'YAML'
version: 1
messages:
  caps:
    payload:
      ds: { id: 0, type: string }
      bs: { id: 1, type: string, maxlen: 32 }
      db: { id: 2, type: blob }
YAML
cat > "$WORK/cfg-caps.yaml" <<'YAML'
generic: { emit: project, max_dyn_string_len: 8, max_dyn_blob_len: 8 }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-caps.yaml" --lang csharp --in "$WORK/caps.yaml" --out "$WORK/caps" )
dbuild "$WORK/caps"
HP="dotnet $WORK/caps/bin/Debug/net8.0/harness.dll"

# 1. 9 bytes into the uncapped-by-schema string: one over max_dyn_string_len 8.
printf '\002\112aaaaaaaaa' > "$WORK/cap_str_over.bin"
# 2. exactly 8: at the cap, still decodes -- rejected, never clamped.
printf '\002\102aaaaaaaa' > "$WORK/cap_str_at.bin"
# 3. 16 bytes into bs, whose schema maxlen is 32: OVER the receiver cap but
#    inside the schema bound. 6.2.1 forbids a cap on a field the schema bounds,
#    so this must decode -- it is the case a single global cap gets wrong.
printf '\012\202\001aaaaaaaaaaaaaaaa' > "$WORK/cap_str_bounded.bin"
# 4. 9 bytes at id 7, which this message does not declare: the field is SKIPPED,
#    and "a skipped field is never capped" (6.2.1). Must decode COMPLETE.
printf '\072\112aaaaaaaaa' > "$WORK/cap_str_skipped.bin"
# 5-6. the blob twin: over the cap at the declared id, and over it at a skipped one.
printf '\022\113aaaaaaaaa' > "$WORK/cap_blob_over.bin"
printf '\072\113aaaaaaaaa' > "$WORK/cap_blob_skipped.bin"

# The CATEGORY is asserted, not just the failure: the bytes are well-formed and
# the same message decodes under a looser cap, so this is LimitExceeded and never
# InvalidMessage (CORELIB_PLAN 6.3). Asserting only a non-zero exit would pass on
# any exception at all -- including the one a cap-free build cannot throw.
for v in cap_str_over cap_blob_over; do
    if $HP decode caps < "$WORK/$v.bin" >/dev/null 2>"$WORK/$v.err"; then
        echo "FAIL: $v (9 bytes over a cap of 8) must fail decode"; exit 1
    fi
    grep -q "LimitExceeded" "$WORK/$v.err" || {
        echo "FAIL: $v must be refused as LimitExceeded, not as malformed input; got:"
        cat "$WORK/$v.err"; exit 1; }
done
OUT=$($HP decode caps < "$WORK/cap_str_at.bin") || { echo "FAIL: 8 bytes at the cap must decode"; exit 1; }
echo "$OUT" | grep -q '"ds":"aaaaaaaa"' || { echo "FAIL: at-cap value must arrive whole, never clamped; got: $OUT"; exit 1; }
OUT=$($HP decode caps < "$WORK/cap_str_bounded.bin") \
    || { echo "FAIL: a schema-bounded field must not meet the receiver cap (6.2.1)"; exit 1; }
echo "$OUT" | grep -q '"bs":"aaaaaaaaaaaaaaaa"' || { echo "FAIL: bounded 16-byte value lost; got: $OUT"; exit 1; }
$HP decode caps < "$WORK/cap_str_skipped.bin" >/dev/null \
    || { echo "FAIL: an over-cap string at an undeclared id is SKIPPED, never capped (6.2.1)"; exit 1; }
$HP decode caps < "$WORK/cap_blob_skipped.bin" >/dev/null \
    || { echo "FAIL: an over-cap blob at an undeclared id is SKIPPED, never capped (6.2.1)"; exit 1; }
# ...and the cap is decided AT THE LENGTH WORD, so a message that ends there is a
# policy rejection and not a truncation (CORELIB_PLAN 6.2.1 "Enforcement point":
# "before the allocation it is meant to prevent"; ARCHITECTURE 9.5: "a claimed
# oversize fails fast even if the payload never arrives"). Every row above
# carries its payload, so all of them reach String()/Blob() and a cap applied
# THERE still answers LimitExceeded -- which is why this port read as correct
# while it was not. Take the payload away and that callback never fires:
#
#   02 a2 06        id 0 (fixlen), fixlen word (100 << 3) | 2 -- a 100-byte string
#   12 a3 06        id 2 (fixlen), fixlen word (100 << 3) | 3 -- a 100-byte blob
#   02 82 80 80 04  the same shape claiming 1 MiB
#
# Answering Incomplete here loses the category (6.3 makes the refusal terminal)
# and tells a streaming caller to feed more of a stream this receiver has already
# refused -- five bytes holding a connection open, the amplification the caps
# exist to close.
echo "==> an over-cap length word with NO payload is LimitExceeded, not Incomplete"
# The 100-byte string and blob cases that sat here are the shared table's
# header_string_over_cap / header_blob_over_cap, run above on every suite. What stays
# is the 1 MiB claim, which the table does not carry (its amplification row is 1 GiB).
printf '\002\202\200\200\004' > "$WORK/cap_eof_1m.bin"
for v in cap_eof_1m; do
    if $HP decode caps < "$WORK/$v.bin" >/dev/null 2>"$WORK/$v.err"; then
        echo "FAIL: $v -- an over-cap length word then EOF must be refused, not accepted"; exit 1
    fi
    grep -q "LimitExceeded" "$WORK/$v.err" || {
        echo "FAIL: $v -- a truncated over-cap header is LimitExceeded, not Incomplete (6.2.1/6.3); got:"
        cat "$WORK/$v.err"; exit 1; }
done

# The precision controls, and they are the point: the cap must not turn every
# short message into a policy rejection, and it must not reach a field it does
# not govern. TryDecode reports the status instead of throwing, so each asserts
# the WORD rather than merely a clean exit.
#
#   02 42          an IN-cap 8-byte string (= the cap) then EOF -- a clean truncation
#   12 43          the blob twin
#   a2 01 a2 06    a 100-byte string at id 20, an id this message does not declare:
#                  7.3 skips it and "a skipped field is never capped"
#   0a a2 01       a 20-byte length on bs, whose maxlen is 32: over the receiver cap
#                  of 8 but inside the schema bound, which 6.2.1 says governs alone
printf '\002\102'         > "$WORK/cap_eof_incap.bin"
printf '\022\103'         > "$WORK/cap_eof_incapb.bin"
printf '\242\001\242\006' > "$WORK/cap_eof_skip.bin"
printf '\012\242\001'    > "$WORK/cap_eof_bounded.bin"
for v in cap_eof_incap cap_eof_incapb cap_eof_skip cap_eof_bounded; do
    ST=$($HP trydecode caps < "$WORK/$v.bin" 2>"$WORK/$v.err" | head -n1) || {
        echo "FAIL: $v must be a clean truncation, not a rejection; got:"; cat "$WORK/$v.err"; exit 1; }
    [ "$ST" = "INCOMPLETE" ] || { echo "FAIL: $v -> $ST (want INCOMPLETE)"; exit 1; }
done
# ...and the schema bound keeps ITS category at that same word: 100 bytes on the
# maxlen-32 field is InvalidMessage, never the cap's verdict. This is the row that
# proves the enforcement point was always reachable -- it is where the schema
# bound has always fired.
printf '\012\242\006' > "$WORK/cap_eof_maxlen.bin"
if $HP decode caps < "$WORK/cap_eof_maxlen.bin" >/dev/null 2>"$WORK/cap_eof_maxlen.err"; then
    echo "FAIL: 100 bytes above maxlen 32 must be refused at the length word"; exit 1
fi
grep -q "InvalidMessage" "$WORK/cap_eof_maxlen.err" || {
    echo "FAIL: an over-MAXLEN length word is InvalidMessage, never LimitExceeded; got:"
    cat "$WORK/cap_eof_maxlen.err"; exit 1; }

echo "==> string/blob caps OK"

echo "==> shared-vector encode conformance"
# Every shared vector that is not decode-only by design, byte for byte against its
# `serialized_sparse` column (generator#650).
python3 "$ROOT/tests/conformance/lib/check_vectors_encode.py" \
    "$CORELIB/assets/test_vectors.json" "C#" --inf-json infinity \
    -- dotnet "$WORK/conf/bin/Debug/net8.0/harness.dll"

# ...and the other direction (generator#444): feed each vector's DENSE bytes
# into a message that declares u64 on the anchors and nothing else, so every
# other field on the wire is an unknown id or a MESSAGE_SPEC S7.3 wire-type
# mismatch and must be SKIPPED -- with the anchor behind it still exact.
#
# Run on BOTH decode surfaces. `streamdecode` drips the message in ONE BYTE PER
# Feed, so every position inside every skipped payload becomes a suspend/resume
# boundary; that is where a resync bug the single-buffer path hides shows up
# (generator#456).
echo "==> shared-vector decode conformance (skip matrix)"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" \
        "$CORELIB/assets/test_vectors.json" "C#" --mode "$surface" \
        -- dotnet "$WORK/conf/bin/Debug/net8.0/harness.dll"
done

# Every NaN goes back out as the canonical one and every other value unchanged
# (CORELIB_PLAN §4.6), for fp32 and fp64: bytes -> object -> bytes, no JSON.
echo "==> NaN round-trip (CORELIB_PLAN §4.6)"
python3 "$ROOT/tests/conformance/lib/check_nan.py" "C#" \
    -- dotnet "$WORK/conf/bin/Debug/net8.0/harness.dll"

# ...and the VALUES: the same dense bytes into the message the encode driver derives
# from each vector, every decoded field compared with the vector's `fields`
# (generator#651). The skip matrix above reads u64 only.
echo "==> shared-vector typed decode conformance"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" --typed \
        "$CORELIB/assets/test_vectors.json" "C#" --mode "$surface" \
        -- dotnet "$WORK/conf/bin/Debug/net8.0/harness.dll"
done

echo "==> §7 decode status through the generated API (generator#105)"
HC="dotnet $WORK/conf/bin/Debug/net8.0/harness.dll"
ST=$(printf '\200' | $HC trydecode vecu | head -n1)   # lone 0x80: dangling varint
[ "$ST" = "INCOMPLETE" ] || { echo "FAIL: lone 0x80 -> $ST (want INCOMPLETE)"; exit 1; }
ST=$(printf '' | $HC trydecode vecu | head -n1)       # empty message: valid
[ "$ST" = "COMPLETE" ] || { echo "FAIL: empty message -> $ST (want COMPLETE)"; exit 1; }
echo "==> TryDecode status OK (0x80 INCOMPLETE, empty COMPLETE)"

# Every realworld file, the two $defs-only libraries (common, diagnostics) among
# them: a project with no message still has a Program.cs, and what it would
# leave unread is exactly the kind of warning -warnaserror is here to catch.
echo "==> corpus + realworld: every definition builds warning-free"
for def in "$ROOT"/tests/matrix/corpus/defs/*.yaml "$ROOT"/examples/messages/realworld/*.yaml; do
    name=$(basename "$def" .yaml)
    build "$def" "$WORK/corpus/$name"
    # ...and run: every message of the definition, encoded and decoded on both
    # surfaces (generator#655).
    corpus_roundtrip C# csharp "$def" "$WORK/corpus.tally" -- dotnet "$WORK/corpus/$name/bin/Debug/net8.0/harness.dll"
done
echo "==> corpus builds ($(ls "$ROOT"/tests/matrix/corpus/defs/*.yaml | wc -l) definitions + $(ls "$ROOT"/examples/messages/realworld/*.yaml | wc -l) realworld files)"
corpus_roundtrip_summary C# "$WORK/corpus.tally"

# A consumer that turns on every .NET code-quality analyzer and nullable
# reference types, with warnings as errors, must still build Message.cs: the
# generated spellings (`Has_<Opt>`, snake_case fields) break CA1707 and
# friends, so the file has to carry the generated-code marker the analyzers
# skip. The project sets the switches itself, so they reach Message.cs and not
# the referenced corelib.
echo "==> consumer analyzers: Message.cs builds under AnalysisMode=All + Nullable + warnings as errors"
mkdir -p "$WORK/analyzers"
cat > "$WORK/analyzers/analyzers.csproj" <<EOF
<Project Sdk="Microsoft.NET.Sdk">
  <PropertyGroup>
    <TargetFramework>net8.0</TargetFramework>
    <ImplicitUsings>disable</ImplicitUsings>
    <Nullable>enable</Nullable>
    <AnalysisMode>All</AnalysisMode>
    <TreatWarningsAsErrors>true</TreatWarningsAsErrors>
  </PropertyGroup>
  <ItemGroup>
    <Compile Include="$WORK/ex/Message.cs" />
    <ProjectReference Include="\$(SOFAB_CS_CORELIB)/src/SofaBuffers/SofaBuffers.csproj" />
  </ItemGroup>
</Project>
EOF
dbuild "$WORK/analyzers"
echo "==> consumer analyzers OK"

# The reserved-name collision test (ARCHITECTURE §8): reserved.yaml uses every
# name on generators/csharp/reserved.go's list as a message field, a nested
# struct field and a union option, plus the one path clash a visitor location
# constant can hit (TestReservedSchemaFile keeps it in step with the list;
# TestCSharpNamesInScope keeps the list in step with the generated classes). The
# generator exits 0 on code that does not build, so the project must build
# warning-free, and every value of reserved.json must come back under its
# schema name.
echo "==> reserved names: every listed name as a field builds and round-trips"
build "$ROOT/tests/conformance/csharp/reserved.yaml" "$WORK/reserved"
RH="dotnet $WORK/reserved/bin/Debug/net8.0/harness.dll"
$RH encode m < "$ROOT/tests/conformance/csharp/reserved.json" > "$WORK/reserved.bin" \
    || { echo "FAIL: reserved.json did not encode"; exit 1; }
$RH decode m < "$WORK/reserved.bin" > "$WORK/reserved.out" \
    || { echo "FAIL: reserved.bin did not decode"; exit 1; }
python3 - "$ROOT/tests/conformance/csharp/reserved.json" "$WORK/reserved.out" <<'PY' \
    || { echo "FAIL: a reserved-name field did not round-trip under its schema name"; exit 1; }
import json, sys
want, got = (json.load(open(p)) for p in sys.argv[1:3])
bad = [k for k in want if got.get(k) != want[k]]
if bad:
    sys.exit(f"mismatch on {bad}: got {[got.get(k) for k in bad]}")
PY
echo "==> reserved names OK"

# The shared name-collision schema (ARCHITECTURE §8, "Naming"): path clashes,
# role words, fixed and corelib names and BCL names as messages, $defs types and
# inline paths. The generator exits 0 on code that does not build, so every
# message must compile warning-free against the real corelib, under the default
# namespace `Message` (a message `message` beside it), and message m must
# round-trip names.json as data.
echo "==> names: the shared name-collision schema builds and round-trips"
printf 'generic: { emit: project }\n' > "$WORK/names-cfg.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/names-cfg.yaml" --lang csharp \
    --in "$ROOT/tests/conformance/lib/names.yaml" --out "$WORK/names" )
dbuild "$WORK/names"
NH="dotnet $WORK/names/bin/Debug/net8.0/harness.dll"
$NH encode m < "$ROOT/tests/conformance/lib/names.json" > "$WORK/names.bin" \
    || { echo "FAIL: names.json did not encode"; exit 1; }
$NH decode m < "$WORK/names.bin" > "$WORK/names.out" \
    || { echo "FAIL: names.bin did not decode"; exit 1; }
python3 "$ROOT/tests/conformance/lib/json_equal.py" \
    "$(cat "$ROOT/tests/conformance/lib/names.json")" "$(cat "$WORK/names.out")" --label names \
    || { echo "FAIL: message m of names.yaml did not round-trip"; exit 1; }
echo "==> names OK ($(grep -c '^  [a-z0-9_]*:' "$ROOT/tests/conformance/lib/names.yaml") top-level names)"

# Narrow shapes. A visitor is emitted per message, and each callback's dispatch
# exists only when the message declares a field of that callback's kind -- so a
# message that LACKS kinds is where an empty `switch ((cur, id)) { }` (CS1522) or
# fill state that nothing reads (CS0414) would come back. The corpus messages are
# broad; these are the narrow ones, one message each, built under -warnaserror.
echo "==> narrow message shapes build warning-free"
cat > "$WORK/shapes.yaml" <<'YAML'
version: 1
messages:
  empty: { payload: {} }
  only_u32: { payload: { a: { id: 0, type: u32 } } }
  only_i8: { payload: { a: { id: 0, type: i8 } } }
  only_fp64: { payload: { a: { id: 0, type: fp64 } } }
  only_bool: { payload: { a: { id: 0, type: boolean } } }
  only_str: { payload: { s: { id: 0, type: string } } }
  only_blob: { payload: { b: { id: 0, type: blob, maxlen: 8 } } }
  only_boolarr: { payload: { b: { id: 0, type: array, maxcount: 4, items: { type: boolean } } } }
  only_u8arr: { payload: { b: { id: 0, type: array, items: { type: u8 } } } }
  only_fprows: { payload: { mx: { id: 0, type: array, maxcount: 3, items: { type: array, maxcount: 2, items: { type: fp32 } } } } }
  only_structarr: { payload: { ps: { id: 0, type: array, maxcount: 4, items: { type: struct, fields: { x: { id: 0, type: i16 } } } } } }
  only_strarr: { payload: { ss: { id: 0, type: array, items: { type: string } } } }
  only_union:
    payload:
      u:
        id: 0
        type: union
        oneof:
          as_u16: { id: 0, type: u16 }
          as_text: { id: 1, type: string, maxlen: 16 }
  union_mixed:
    payload:
      tag: { id: 0, type: u32 }
      choice:
        id: 1
        type: union
        default_id: 0
        oneof:
          as_u16: { id: 0, type: u16 }
          as_i32: { id: 1, type: i32 }
          as_text: { id: 2, type: string, maxlen: 16 }
          as_blob: { id: 3, type: blob, maxlen: 8 }
      trailer: { id: 2, type: u8 }
  fully_dynamic:
    payload:
      dyn_arr: { id: 0, type: array, items: { type: u32 } }
      dyn_str: { id: 1, type: string }
      dyn_blb: { id: 2, type: blob }
      def_arr: { id: 3, type: array, items: { type: u32 }, default: [7, 9] }
YAML
build "$WORK/shapes.yaml" "$WORK/shapes"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-limit.yaml" --lang csharp \
    --in "$WORK/shapes.yaml" --out "$WORK/shapes-capped" )
dbuild "$WORK/shapes-capped"
echo "==> narrow shapes OK ($(awk '/^messages:/ { m = 1; next } m && /^  [a-z0-9_]+:/ { n++ } END { print n }' "$WORK/shapes.yaml") messages, uncapped and capped)"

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
    if $H decode myfirstmessage < "$WORK/$v.bin" >/dev/null 2>&1; then
        echo "FAIL: $v must be INVALID (S7.1) -- neither masked to the width nor kept"; exit 1
    fi
done
OUT=$($H decode myfirstmessage < "$WORK/w_u8_255_ctl.bin") || { echo "FAIL: in-range control 255 must decode"; exit 1; }
echo "$OUT" | tr -d ' ' | grep -q '"someu8":255' || { echo "FAIL: control must keep 255 exactly; got: $OUT"; exit 1; }
echo "==> declared-width reject OK"

# An `enum` and a `bitfield` are bound by the WIDTH their declaration implies
# (MESSAGE_SPEC S1, generator#516): for an enum the smallest SIGNED type holding
# every declared constant, for a bitfield the smallest UNSIGNED type holding its
# highest declared `pos`. A value INSIDE that width is valid even when the schema
# names no constant for it and even when it carries an undeclared bit; only a
# value outside it is malformed input. The shared driver prints its own schema
# and forges its own bytes, and probes ALL SIX positions with GAPPED definitions,
# so a bound taken from the constants themselves refuses rows this one accepts.
#
# C# held both kinds through a narrowing cast with no comparison at all, at
# every one of the twelve stores: 256 into a bitfield declaring bits 0, 1 and 3
# came back 0 and 1000 into an enum declaring {0,1,2,10} came back -24, the
# decode reporting success in both cases. The cast is still there -- the member
# IS the declared width here, `byte` and `sbyte` -- which is why the guard has to
# run on the raw accumulator ahead of it.
#
# That holds at the two ARRAY cells as well, now that both are stored in a
# primitive array of the same width (`sbyte[]`/`byte[]`, generator#516). Unlike
# java and kotlin, narrowing the destination moves nothing here: corelib-cs's
# IVisitor offers no bulk element hand-off, so every element still arrives
# through Signed/Unsigned in the 64-bit accumulator and all twelve cells below
# are testing GENERATED code.
echo "==> enum/bitfield: bounded by the width the declaration implies (S1, generator#516)"
{ echo "version: 1"; echo "messages:"; } > "$WORK/closed.yaml"
python3 "$ROOT/tests/conformance/lib/check_declared_width_kinds.py" --emit-schema >> "$WORK/closed.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang csharp --in "$WORK/closed.yaml" --out "$WORK/closed" )
dbuild "$WORK/closed"
python3 "$ROOT/tests/conformance/lib/check_declared_width_kinds.py" "csharp" \
    --invalid-pattern 'InvalidMessage' \
    --stream-verb streamdecode --stream-sizes 1,2,3,0 \
    -- dotnet "$WORK/closed/bin/Debug/net8.0/harness.dll"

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
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-limit.yaml" --lang csharp --in "$WORK/growth.yaml" --out "$WORK/growth" )
dbuild "$WORK/growth"
# --cap must equal the max_dyn_array_count the config above generated with:
# the cases' indices are offsets onto it, so a mismatch moves the boundary.
python3 "$ROOT/tests/conformance/lib/check_growth.py" \
    "$CORELIB/assets/test_vectors.json" "C#" --cap 4 \
    -- dotnet "$WORK/growth/bin/Debug/net8.0/harness.dll"

# max_message_size (generator#637, ARCHITECTURE §9.6): for an unbounded message the
# key is an imposed ceiling, so it must neither size the encode buffer nor refuse an
# encode. Encoded here at the default ceiling and at an explicit small one, with
# messages more than 4x above each; the budget half is the generate-time refusal.
echo "==> max_message_size: the ceiling never refuses an unbounded message (generator#637)"
mms_schema "$WORK/mms.yaml"
cat > "$WORK/mmscfg.yaml" <<'YAML'
generic: { emit: project }
targets: { csharp: { namespace: Sofabuffers, max_message_size: 64 } }
YAML
build "$WORK/mms.yaml" "$WORK/mms-default"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/mmscfg.yaml" --lang csharp --in "$WORK/mms.yaml" --out "$WORK/mms-small" )
dbuild "$WORK/mms-small"
check_max_size_limit csharp 4096 "$WORK/mms-default/Message.cs" 'MaxSizeLimit = @@;$'
check_max_size_limit csharp 64 "$WORK/mms-small/Message.cs" 'MaxSizeLimit = @@;$'
check_max_message_size csharp 4096 -- dotnet "$WORK/mms-default/bin/Debug/net8.0/harness.dll"
check_max_message_size csharp 64 -- dotnet "$WORK/mms-small/bin/Debug/net8.0/harness.dll"
check_max_message_budget csharp csharp 'namespace: Sofabuffers'

# Multi-drain encode (generator#653, ARCHITECTURE §9.2/§9.6): an unbounded
# one-shot encode drains a fixed scratch into the result, and every other
# fixture here is smaller than that scratch, so the drain ran at most once. A
# message of tens of KB through the one-shot encode and through the harness
# `streamencode` verb at several window sizes.
echo "==> stream encode: a multi-KB message through the drain path (generator#653)"
stream_encode_schema "$WORK/stream.yaml"
build "$WORK/stream.yaml" "$WORK/stream"
check_stream_encode csharp --base64-bytes -- dotnet "$WORK/stream/bin/Debug/net8.0/harness.dll"


# CORELIB_PLAN S5.2/S6.0/S5.2.3, one property: the verdict AND the decoded value
# must not depend on where the chunks were cut (generator#413). A resume bug -- a
# half-read varint, a payload accumulator that is not carried, a scope stack that
# unwinds one level too far -- is invisible until the split lands in the wrong
# place, and the one-shot `decode` path never suspends at all.
#
# The fixtures are the ones this suite ALREADY built for its negative cases, so
# the table costs nothing but the feeding: every §7.1 reject, every §7.3 skip,
# every truncation, and the controls beside them.
#
# No --oneshot here, unlike the python and dart suites: this backend's one-shot
# `Decode` is the documented back-compat BEST-EFFORT surface (ARCHITECTURE §7) --
# it hands back a half-filled object for a truncated message, where
# Decoder.Finish() rejects it. Both are correct, and comparing them would report
# that contract difference on every truncation fixture as if it were a chunking
# bug. `trydecode` beside this block is where the one-shot verdict is asserted.
echo "==> a chunk boundary must not change the verdict or the value (generator#413)"
python3 "$ROOT/tests/conformance/lib/check_chunk_invariance.py" "C#" \
    --message myfirstmessage --expect 22 \
    "$WORK/control.bin" "$WORK/overcount.bin" \
    "$WORK/overindex.bin" "$WORK/overindex_control.bin" \
    "$WORK/overmaxlen.bin" "$WORK/overmaxlen_control.bin" \
    "$WORK/overmaxlen_trunc.bin" "$WORK/inmaxlen_trunc.bin" \
    "$WORK/fp64_at_fp32.bin" "$WORK/fp32_overcount.bin" \
    "$WORK/fp_arr_at_scalar.bin" "$WORK/fp_arr_at_scalar_control.bin" \
    "$WORK/wiremismatch.bin" "$WORK/wiremismatch_control.bin" \
    "$WORK/fixsubtype.bin" "$WORK/fixsubtype_control.bin" \
    "$WORK/reopen_struct.bin" "$WORK/reopen_array.bin" \
    "$WORK/skipped_occ_struct.bin" "$WORK/skipped_occ_array.bin" \
    "$WORK/mistyped_array.bin" "$WORK/mistyped_array_overcount.bin" \
    -- $H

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
build "$WORK/repeated.yaml" "$WORK/repeated"
python3 "$ROOT/tests/conformance/lib/check_repeated_id.py" "C#" \
    -- dotnet "$WORK/repeated/bin/Debug/net8.0/harness.dll"

# MESSAGE_SPEC §4.2 / §7.4.1 (generator#608): a union holds exactly ONE option.
# A fresh one holds default_id at that option's default; a held option other
# than default_id is written even at its own default (a struct/union/wrapper
# option as a present frame); on decode the last correctly-typed option wins, a
# §7.3-skipped or unknown id never switches, and several children or re-opened
# frames are legal. The driver forges the frames no encoder emits and prints its
# own schema; the harness's streamdecode takes the chunk size, so every split
# the driver sweeps is a real one.
echo "==> §4.2/§7.4.1 tagged unions: one option held, last option wins (generator#608)"
python3 "$ROOT/tests/conformance/lib/check_union.py" --emit-schema > "$WORK/union.yaml"
build "$WORK/union.yaml" "$WORK/union"
python3 "$ROOT/tests/conformance/lib/check_union.py" "C#" \
    -- dotnet "$WORK/union/bin/Debug/net8.0/harness.dll"

# MESSAGE_SPEC §7.3 before §7.1 (generator#627): a mistyped array element past
# the schema `maxcount` is SKIPPED and a correctly typed one is INVALID, at a
# one-level array and at a row of an array of arrays (wrapper, enum, boolean,
# depth 3). The corelib collectors order the two tests themselves; the driver
# keeps every backend's row path to the same order. It prints its own schema.
echo "==> §7.3 before §7.1: a mistyped element past the bound is skipped (generator#627)"
python3 "$ROOT/tests/conformance/lib/check_skip_before_bound.py" --emit-schema > "$WORK/sbb.yaml"
build "$WORK/sbb.yaml" "$WORK/sbb"
python3 "$ROOT/tests/conformance/lib/check_skip_before_bound.py" "C#" \
    -- dotnet "$WORK/sbb/bin/Debug/net8.0/harness.dll"

# CORELIB_PLAN §4.9/§6.2 (generator#646): MAX_DEPTH is 255.
# This backend tracks the decode scope in generated code beside the
# corelib's depth counter, so the two have to agree on the boundary.
# Bound and skipped levels together reach 255 and decode with every field after the
# unwind intact; 256 is INVALID, closed or not; 300 shallow unwinds do not
# accumulate depth. The driver builds its own bytes and prints its own schema.
echo "==> MAX_DEPTH 255: bound + skipped levels decode, 256 is INVALID (generator#646)"
python3 "$ROOT/tests/conformance/lib/check_max_depth.py" --emit-schema > "$WORK/deep.yaml"
build "$WORK/deep.yaml" "$WORK/deep"
python3 "$ROOT/tests/conformance/lib/check_max_depth.py" "C#" \
    --invalid-pattern 'InvalidMessage' \
    -- dotnet "$WORK/deep/bin/Debug/net8.0/harness.dll"

# CORELIB_PLAN §4.4 (generator#644): every non-zero boolean reads as true and
# re-encodes as 1, with no width bound -- 2, 256 and 2^64-1 included. The driver
# re-tags the corelib's shared `boolean_tolerant` vectors onto every boolean
# position of its own schema (scalar, array, struct, row, depth-3 row, union arm),
# checks the decode and the re-encode, and prints that schema. Both decode
# surfaces; no vector is skipped.
echo "==> booleans §4.4: non-zero is true, re-encoded as 1 (generator#644)"
python3 "$ROOT/tests/conformance/lib/check_boolean_tolerant.py" --emit-schema > "$WORK/booltol.yaml"
build "$WORK/booltol.yaml" "$WORK/booltol"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_boolean_tolerant.py" "C#" \
        "$CORELIB/assets/test_vectors.json" --verb "$surface" \
        -- dotnet "$WORK/booltol/bin/Debug/net8.0/harness.dll"
done

# Nested defaults (generator#609): absence reads as the schema's defaults at every
# depth and inside a struct array's element -- asserted against the driver's own
# schema, never this harness's baseline.
echo "==> nested defaults: absence reads as the schema's defaults (generator#609)"
printf 'version: 1\nmessages:\n' > "$WORK/defaults.yaml"
python3 "$ROOT/tests/conformance/lib/check_defaults.py" --emit-schema >> "$WORK/defaults.yaml"
build "$WORK/defaults.yaml" "$WORK/defaults"
python3 "$ROOT/tests/conformance/lib/check_defaults.py" "C#" \
    -- dotnet "$WORK/defaults/bin/Debug/net8.0/harness.dll"

# A message with NO fields round-trips (generator#738): MESSAGE_SPEC §2 makes the
# all-default message the empty byte string, so `payload: {}` is a legal schema --
# the ping, the keep-alive -- and nothing in tests/ or examples/ had one, which is
# why eleven backends had eleven answers to it: an abort, a throw, a generator
# panic, a harness that would not compile. The shared driver prints its own schema.
echo "==> empty payload: the ping encodes to nothing and decodes from nothing (generator#738)"
printf 'version: 1\nmessages:\n' > "$WORK/emptypl.yaml"
python3 "$ROOT/tests/conformance/lib/check_empty_payload.py" --emit-schema >> "$WORK/emptypl.yaml"
build "$WORK/emptypl.yaml" "$WORK/emptypl"
python3 "$ROOT/tests/conformance/lib/check_empty_payload.py" "C#" \
    -- dotnet "$WORK/emptypl/bin/Debug/net8.0/harness.dll"

# Float defaults (generator#636): a float is compared with its default by bit
# pattern, so -0.0 is written next to a default of 0. The expectations are wire
# byte literals in the driver; its KNOWN_GAP lists what still fails.
echo "==> float default compared by bit pattern (generator#636)"
printf 'version: 1\nmessages:\n' > "$WORK/fdef.yaml"
python3 "$ROOT/tests/conformance/lib/check_float_default.py" --emit-schema >> "$WORK/fdef.yaml"
build "$WORK/fdef.yaml" "$WORK/fdef"
python3 "$ROOT/tests/conformance/lib/check_float_default.py" "C#" --backend csharp \
    -- dotnet "$WORK/fdef/bin/Debug/net8.0/harness.dll"

# A native array round-trips at every length, for every element kind
# (generator#550, #643): lengths either side of 16, empty, and 257 elements for
# the unbounded field, all 14 kinds in one message per round. The shared driver
# prints its own schema and runs on both decode surfaces; `streamdecode` drips
# the message, so a long array crosses chunk boundaries.
echo "==> native arrays round-trip at every length, for every element kind (generator#643)"
printf 'version: 1\nmessages:\n' > "$WORK/arrlen.yaml"
python3 "$ROOT/tests/conformance/lib/check_array_lengths.py" --emit-schema >> "$WORK/arrlen.yaml"
build "$WORK/arrlen.yaml" "$WORK/arrlen"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_array_lengths.py" "C#" --verb "$surface" \
        -- dotnet "$WORK/arrlen/bin/Debug/net8.0/harness.dll"
done

# An over-bound value is refused at encode (ARCHITECTURE §9.6; generator#656): a
# string or blob past `maxlen`, an array past `maxcount`, a scalar past its width.
# The shared driver prints its own schema; its KNOWN_GAP lists what still fails.
echo "==> an over-bound value is refused at encode (generator#656)"
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" --self-test
printf 'version: 1\nmessages:\n' > "$WORK/encbnd.yaml"
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" --emit-schema >> "$WORK/encbnd.yaml"
build "$WORK/encbnd.yaml" "$WORK/encbnd"
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" "C#" --backend csharp \
    -- dotnet "$WORK/encbnd/bin/Debug/net8.0/harness.dll"

# Explicit empty is not absent (MESSAGE_SPEC §2; generator#645): an empty array,
# string or blob whose declared default is non-empty is a value, written as a
# zero-length one and read back empty; `{}` writes nothing and reads back as
# the defaults. The shared driver prints its own schema and asserts the exact
# bytes of each case.
echo "==> explicit empty is not absent (generator#645)"
printf 'version: 1\nmessages:\n' > "$WORK/emptyabs.yaml"
python3 "$ROOT/tests/conformance/lib/check_empty_vs_absent.py" --emit-schema >> "$WORK/emptyabs.yaml"
build "$WORK/emptyabs.yaml" "$WORK/emptyabs"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_empty_vs_absent.py" "C#" --verb "$surface" \
        -- dotnet "$WORK/emptyabs/bin/Debug/net8.0/harness.dll"
done

# The backend's own Go tests, unfiltered, against this corelib: any skip fails
# (tests/conformance/lib/backend_tests.sh).
run_backend_tests generators/csharp SOFAB_CS_CORELIB "$CORELIB"

echo "PASS"
