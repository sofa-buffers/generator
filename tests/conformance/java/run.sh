#!/usr/bin/env sh
# Reproducible Java conformance harness: install corelib, generate -> mvn package
# -> round-trip -> byte-exact shared-vector conformance.
#
# Usage: tests/conformance/java/run.sh [corelib-java]   (or set $SOFAB_JAVA_CORELIB)
# Requires: go, javac/java (JDK 17+), mvn, git, python3.
set -eu

# A JVM that finds its hsperfdata file locked prints a warning on STDOUT, where
# the harness output is compared byte for byte. Every JVM below inherits this,
# including the ones the Python drivers start.
export JAVA_TOOL_OPTIONS="${JAVA_TOOL_OPTIONS:+$JAVA_TOOL_OPTIONS }-XX:-UsePerfData"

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
CORELIB="${1:-${SOFAB_JAVA_CORELIB:-}}"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

if [ -z "$CORELIB" ]; then
    clone_corelib corelib-java "$WORK/corelib"
    CORELIB="$WORK/corelib"
fi
log_corelib corelib-java "$CORELIB"
log_vectors corelib-java "$CORELIB"
VER=$(grep -m1 '<version>' "$CORELIB/pom.xml" | sed 's/.*<version>\(.*\)<\/version>.*/\1/')
echo "==> installing corelib-java $VER to local repo"
( cd "$CORELIB" && mvn -q -DskipTests install )

# Warnings are errors for every build of generated code (ARCHITECTURE §12 gate 9).
# The generated pom compiles with -Xlint:all; failOnWarning adds -Werror. It is
# not applied to the corelib install above: corelib warnings are out of scope.
# Under -q a failure names the file only -- rerun that mvn without -q to see why.
MVN_STRICT="-Dmaven.compiler.failOnWarning=true"
JAVAC_STRICT="-Xlint:all -Werror"

cat > "$WORK/cfg.yaml" <<'YAML'
generic: { emit: project }
targets: { java: { package: message } }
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
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "${3:-$WORK/cfg.yaml}" --lang java --in "$1" --out "$2" )
    ( cd "$2" && mvn -q $MVN_STRICT -Dsofab.version="$VER" package )
}

echo "==> generating + building example + conformance projects"
build "$ROOT/examples/messages/example.yaml" "$WORK/ex"
build "$WORK/conf.yaml" "$WORK/conf"

echo "==> JSON encode -> decode round-trip"
IN='{"someu8":200,"someu16":4242,"someu32":3000000,"someu64":18446744073709551614,"somei8":-42,"somei16":31000,"somei32":123456789,"somei64":-9223372036854775807,"somefp32":1.5,"somefp64":-2.5,"somebool":false,"somestring":"round trip","someblob":[1,2,3,4],"someenum":33,"somebitfield":1,"someuintarray":[9,8,7,6],"someintarray":[-1,-2,-3,-4,-5],"somefloatarray":[0.5,0.25,-0.75],"somestringarray":["a","bb","ccc"],"someblobarray":[[1],[2,3]],"somestruct":{"nestedint":12,"nestedstring":"deep","nestedstruct":{"deepint":99}},"someunion":{"option1":4242},"somestructwitharray":{"label":"lbl","values":[9,9,9,9]},"somestructarray":[{"x":1,"y":2},{"x":-3,"y":-4}],"somematrix":[[1,2,3,4],[5,6,7,8]],"someunionarray":[{"asint":7},{"asint":-8}],"someenumarray":[1,0,2,1],"someboolarray":[false,false,true],"somebitfieldarray":[1,2,3],"somemap":[{"key":"k","value":5}]}'
H="java -jar $WORK/ex/target/harness.jar"
OUT=$(printf '%s' "$IN" | $H encode myfirstmessage | $H decode myfirstmessage)
echo "$OUT" | grep -q '"someu64":18446744073709551614' || { echo "FAIL: u64 round-trip"; exit 1; }
# A bitfield is an unsigned 64-bit mask in a signed `long` carrier, so it takes
# the same unsigned JSON spelling a u64 does (#475). This mask fits below bit 63,
# which is exactly why the assertion is worth making: the unsigned spelling must
# leave a narrow mask byte-identical (Long.toUnsignedString(2L) is "2"), so a
# regression to a value-changing arm shows up here. The cpp suite asserts both.
echo "$OUT" | grep -q '"somebitfield":1' || { echo "FAIL: bitfield round-trip"; exit 1; }
echo "$OUT" | grep -q '"somebitfieldarray":\[1,2,3\]' || { echo "FAIL: bitfield array round-trip"; exit 1; }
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
    --label "Java: the whole message round-trips to itself" || exit 1
echo "==> full-message round-trip OK ($(python3 -c "import json,sys;print(len(json.loads(sys.argv[1])))" "$FULL") fields compared as data)"
# Every field must sit OFF its schema default, or the round trip above compares
# a default with itself and cannot tell a working decode from a broken one.
BASE=$(printf '%s' '{}' | $H encode myfirstmessage | $H decode myfirstmessage)
python3 "$ROOT/tests/conformance/lib/check_nondefault.py" "$BASE" "$FULL" \
    --label "java: round-trip fixture" || exit 1
echo "==> round-trip fixture OK (no field sits on its schema default)"

# The BOUNDED encode arm (CORELIB_PLAN §5.1, ARCHITECTURE §9.6, generator#415).
# Generated code owns the output buffer and the corelib never grows or
# reallocates it, so the worst-case size the backend derives from the schema --
# emitted as MAX_SIZE and handed straight to OStream.overScratch -- is the only
# thing between a legal message and a BUFFER_FULL. That number ships in every
# generated class and every encode above already runs through it -- what nothing
# here asserted is that it is EXACT.
#
# The fill message pins it from both sides: filling every field to its declared
# bound must encode to exactly MAX_SIZE bytes, so the buffer can be neither short
# (a legal message would not fit) nor slack (RAM paid for nothing). Why that
# needs both a constant leg and an encoder leg is argued once, in the driver.
echo "==> bounded encode buffer is exactly MAX_SIZE (ARCHITECTURE §9.6)"
build "$ROOT/tests/conformance/lib/maxsize_fill.yaml" "$WORK/fill"
check_maxsize_constant java "$WORK/fill/src/main/java/message/Fill.java" \
    "public static final int MAX_SIZE = $SOFAB_MAXSIZE_FILL_BYTES;\$"
check_maxsize_fill java java -jar "$WORK/fill/target/harness.jar" encode fill
check_maxsize_overfill java java -jar "$WORK/fill/target/harness.jar" encode fill
check_maxsize_fill_decode java java -jar "$WORK/fill/target/harness.jar" decode fill
check_maxsize_fill_decode java/stream java -jar "$WORK/fill/target/harness.jar" streamdecode fill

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
# decoded object; that is what OwnershipCheck.java does, on both surfaces the
# generated code offers and across a sweep of chunk sizes.
#
# It rides in $WORK/ex rather than in a project of its own: it needs example.yaml's
# aliasing-capable fields, and the extra class does not disturb the harness jar
# (the pom names Main as its Main-Class).
echo "==> a decoded message owns its bytes (CORELIB_PLAN §6.7, generator#412)"
cp "$ROOT/tests/conformance/java/OwnershipCheck.java" "$WORK/ex/src/main/java/message/"
( cd "$WORK/ex" && mvn -q $MVN_STRICT -Dsofab.version="$VER" package )
java -cp "$WORK/ex/target/harness.jar" message.OwnershipCheck \
    || { echo "FAIL: a decoded field aliased the buffer it was decoded from"; exit 1; }
echo "==> decode ownership OK"

# An enum/bitfield field is a long with its schema's names as constants beside
# it, one holder class per type (MESSAGE_SPEC §1). Nothing in the generated code
# uses a holder, so only a user-side program shows the names exist, compile as
# constants, and leave an unnamed in-width value and an undeclared bit intact.
# Same project, same strict build as OwnershipCheck above.
echo "==> enum/bitfield named constants (MESSAGE_SPEC §1)"
cp "$ROOT/tests/conformance/java/NamedConstants.java" "$WORK/ex/src/main/java/message/"
( cd "$WORK/ex" && mvn -q $MVN_STRICT -Dsofab.version="$VER" package )
java -cp "$WORK/ex/target/harness.jar" message.NamedConstants \
    || { echo "FAIL: enum/bitfield named constants"; exit 1; }

# The harness cannot build a null element from JSON, so a program of its own does: a
# null element must encode like a default one and keep the length of the array.
echo "==> a null array element is the element default (MESSAGE_SPEC §5.1, generator#834)"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang java \
    --in "$ROOT/tests/conformance/lib/null_elements.yaml" --out "$WORK/nulls" )
cp "$ROOT/tests/conformance/java/NullElements.java" "$WORK/nulls/src/main/java/message/"
( cd "$WORK/nulls" && mvn -q $MVN_STRICT -Dsofab.version="$VER" package )
java -cp "$WORK/nulls/target/harness.jar" message.NullElements \
    || { echo "FAIL: a null array element did not encode as the element default"; exit 1; }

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
# format does not have -- and generated Java could not notice, since its array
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
    python3 "$ROOT/tests/conformance/lib/check_fixlen_array_subtype.py" "java" \
        --verb "$surface" --invalid-pattern 'INVALID_MSG' \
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

# Contradictory ARRAY wire type at a SCALAR id (MESSAGE_SPEC S7.3, generator#183):
# the integer-array wire types are the residual case of the rule above -- the
# corelib delivers array elements one-by-one through the very unsigned()/signed()
# callbacks a lone scalar uses, so a generated visitor that dispatches on the id
# alone would store the elements instead of skipping them. someu8 (id 0) is
# declared u8 and MUST keep its schema default 7; somei8 (id 4) is declared i8 and
# MUST keep its default 10.
# Wire: 03 = id 0 with wire type ARRAY_UNSIGNED (3), count 01, element 05.
#       24 = id 4 with wire type ARRAY_SIGNED (4), count 01, element 06 (zig-zag 3).
# Control: 21 06 is id 4 with the correct SIGNED wire type and must decode to 3.
echo "==> array wire type at a scalar id must skip (MESSAGE_SPEC S7.3, generator#183)"
printf '\003\001\005' > "$WORK/arr_at_uscalar.bin"
printf '\044\001\006' > "$WORK/arr_at_iscalar.bin"
printf '\041\006' > "$WORK/arr_at_scalar_control.bin"
OUT=$($H decode myfirstmessage < "$WORK/arr_at_uscalar.bin") \
    || { echo "FAIL: unsigned array at a u8 scalar id must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"someu8":7' || { echo "FAIL: skipped array element must not land in someu8 (default 7); got: $OUT"; exit 1; }
OUT=$($H decode myfirstmessage < "$WORK/arr_at_iscalar.bin") \
    || { echo "FAIL: signed array at an i8 scalar id must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"somei8":10' || { echo "FAIL: skipped array element must not land in somei8 (default 10); got: $OUT"; exit 1; }
OUT=$($H decode myfirstmessage < "$WORK/arr_at_scalar_control.bin") \
    || { echo "FAIL: control (correct signed wire type) must decode"; exit 1; }
echo "$OUT" | grep -q '"somei8":3' || { echo "FAIL: control must decode to 3; got: $OUT"; exit 1; }
# A genuinely declared array must be unaffected: someuintarray (id 15, count 4).
OUT=$($H decode myfirstmessage < "$WORK/control.bin") \
    || { echo "FAIL: declared array control must decode"; exit 1; }
echo "$OUT" | grep -q '"someuintarray":\[1,2,3,4\]' || { echo "FAIL: declared array must still decode to [1,2,3,4]; got: $OUT"; exit 1; }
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
# the fp analogue of the integer case above. corelib-java streams a fixlen (fp)
# array element-by-element through the very fp32()/fp64() callbacks a lone scalar
# uses, so without the arrayBegin-armed skip counter the element would land in the
# scalar's arm. somefp64 (id 9, declared fp64, default 3.141592653589793) receives
# an fp64 ARRAY and must be skipped whole.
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
# Nothing is gated here: Java `String` is a S6.4.1 Unicode type, always strict,
# and the option MAY be omitted entirely -- there is no switch to turn the check
# off, and gating the declared half would only hide a regression.
#
# What the skip rows pin on the generated side is the #257/#258 destination
# guard: Myfirstmessage.string(int id, ...) opens with a (location, id) switch
# whose `default: return;` fires BEFORE the payload accumulator is touched, and
# corelib-java validates inside PayloadAcc -> Utf8.decode. Delete that guard and
# the skip rows go red; nothing else in this suite would notice.
#
# The category comes from the error text: `decode` exits 1 for INCOMPLETE too, so
# a bare non-zero exit would accept a wrongly-INCOMPLETE verdict -- which is what
# a decoder that mis-measures a skipped payload reports the moment it walks off
# its end. INVALID_MSG is the same channel the generator#411 call above uses.
echo "==> a skipped string is not UTF-8-validated (CORELIB_PLAN S6.4.5, generator#417)"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_skipped_string_utf8.py" "java" \
        --verb "$surface" --invalid-pattern 'INVALID_MSG' \
        -- $H
done

# ...at every other string position, plus the encode half (generator#652).
# A 4-byte character must come out as one 4-byte sequence, and an unpaired
# surrogate must be refused as an invalid argument, never replaced.
echo "==> invalid UTF-8 at every string position + multi-byte round trip (generator#652)"
for surface in decode streamdecode; do
    ENC=; [ "$surface" = decode ] && ENC="--encode --surrogates --refusal-pattern ARGUMENT"
    python3 "$ROOT/tests/conformance/lib/check_utf8_positions.py" "java" \
        --verb "$surface" --invalid-pattern 'INVALID_MSG' $ENC \
        -- $H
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
echo "==> a cap is LIMIT_EXCEEDED, a schema bound is INVALID_MSG (S6.3, generator#416)"
printf 'version: 1\nmessages:\n' > "$WORK/refusal.yaml"
python3 "$ROOT/tests/conformance/lib/check_refusal_category.py" --emit-schema >> "$WORK/refusal.yaml"
python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" --emit-schema >> "$WORK/refusal.yaml"
cat > "$WORK/refusalcfg.yaml" <<'YAML'
generic: { emit: project, max_dyn_array_count: 4, max_dyn_string_len: 8, max_dyn_blob_len: 8 }
targets: { java: { package: message } }
YAML
build "$WORK/refusal.yaml" "$WORK/refusal" "$WORK/refusalcfg.yaml"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_refusal_category.py" "java" \
        --verb "$surface" --limit-pattern 'LIMIT_EXCEEDED' --invalid-pattern 'INVALID_MSG' \
        -- java -jar "$WORK/refusal/target/harness.jar"
done

# A refusal is TERMINAL, and the corelib is what holds that (CORELIB_PLAN S5.2 for
# malformed bytes, S6.3 for a receiver limit): IStream latches the verdict and
# re-throws the very code it was refused with from every later call, before
# looking at a byte. It does so for BOTH carriers -- a Visitor cannot declare a
# checked exception, so a generated guard arrives wrapped in an
# UncheckedIOException while the corelib's own raise does not, and IStream.feed
# catches each. So a finish() after a caught refusal must refuse too, under that
# same code: a decoder that rejected a message cannot hand one back.
#
# generator#541 deleted the generated status latch that used to restate this one
# layer up -- including the second catch arm that existed only for the wrapper.
# #528 records why the old assertion could not see a deleted arm: it read a
# remembered field an EARLIER feed had already written. finish's answer cannot be
# a leftover, so this block is discriminating at every chunk width.
#
# The code is the real one now, not a status it was flattened into: a receiver
# cap reports LIMIT_EXCEEDED rather than the INCOMPLETE the old mapping produced.
echo "==> a refusal is terminal: finish refuses under the same code (generator#541, #647)"
python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" "java" \
    --marker finish --invalid-name INVALID_MSG --limit-name LIMIT_EXCEEDED \
    -- java -jar "$WORK/refusal/target/harness.jar"

# The shared header-ceiling and invalid-UTF-8 tables (generator#651): a declared
# length or count and then end of input, at the top level and inside open sequences,
# answered at the word with the ceiling's own verdict and terminal; and every
# invalid_utf8 row decoded as INVALID. Java strings are Unicode, so no invalid
# string can be handed to the encoder and only the decode half runs. `tryDecode`
# throws on malformed input, so the category comes from the error text.
echo "==> header ceilings and invalid UTF-8, from the shared vector tables (generator#651)"
TABLES="$CORELIB/assets/test_vectors.json"
tables_schema "$TABLES" "$WORK/tables.yaml"
cat > "$WORK/tablescfg.yaml" <<YAML
generic: $TABLES_GENERIC
targets: { java: { package: message } }
YAML
build "$WORK/tables.yaml" "$WORK/tables" "$WORK/tablescfg.yaml"
for surface in decode streamdecode; do
    MARK=""
    [ "$surface" = streamdecode ] && MARK="--marker finish --invalid-name INVALID_MSG --limit-name LIMIT_EXCEEDED"
    python3 "$ROOT/tests/conformance/lib/check_header_limits.py" "$TABLES" "java" \
        --verb "$surface" --limit-pattern 'LIMIT_EXCEEDED' --invalid-pattern 'INVALID_MSG' $MARK \
        -- java -jar "$WORK/tables/target/harness.jar"
    python3 "$ROOT/tests/conformance/lib/check_invalid_utf8.py" "$TABLES" "java" \
        --verb "$surface" --limit-pattern 'LIMIT_EXCEEDED' --invalid-pattern 'INVALID_MSG' \
        -- java -jar "$WORK/tables/target/harness.jar"
done

# Receiver-side decode limits (generator#102): `a` is an UNBOUNDED u64 array
# (id 0 -> header 0x03 = 0<<3 | unsigned-array). With max_dyn_array_count: 4
# a wire count of 5 MUST fail with LIMIT_EXCEEDED (decode exits non-zero,
# checked at the count header before allocation); exactly 4 still decodes; and
# the same 5-element bytes MUST decode against a project with no key set, which
# carries the TARGET DEFAULT rather than no cap (generator#385).
echo "==> receiver-side decode limits (generator#102)"
cat > "$WORK/lim.yaml" <<'YAML'
version: 1
messages:
  dyn: { payload: { a: { id: 0, type: array, items: { type: u64 } } } }
YAML
cat > "$WORK/limcfg.yaml" <<'YAML'
generic: { emit: project, max_dyn_array_count: 4 }
targets: { java: { package: message } }
YAML
build "$WORK/lim.yaml" "$WORK/lim" "$WORK/limcfg.yaml"
build "$WORK/lim.yaml" "$WORK/nolim"
HL="java -jar $WORK/lim/target/harness.jar"
HN="java -jar $WORK/nolim/target/harness.jar"
printf '\003\005\001\002\003\004\005' > "$WORK/overlimit.bin"
printf '\003\004\001\002\003\004' > "$WORK/atlimit.bin"
if $HL decode dyn < "$WORK/overlimit.bin" >/dev/null 2>"$WORK/limerr.txt"; then
    echo "FAIL: dyn array count 5 above max_dyn_array_count 4 must be rejected"; exit 1
fi
grep -q "LIMIT_EXCEEDED" "$WORK/limerr.txt" || { echo "FAIL: rejection must carry LIMIT_EXCEEDED"; exit 1; }
$HL decode dyn < "$WORK/atlimit.bin" >/dev/null || { echo "FAIL: count 4 at the limit must decode"; exit 1; }
$HN decode dyn < "$WORK/overlimit.bin" >/dev/null || { echo "FAIL: default-cap project must decode 5 elements"; exit 1; }

# ...and the cap must NOT reach a field that is SKIPPED (CORELIB_PLAN S6.2.1, the
# clause generator#410 is filed against): a limit bounds an allocation, and a
# field the handler walks past allocates nothing. Both skip shapes carry an
# over-cap count of 5 and both MUST leave the decode COMPLETE:
#   04 05 ...  a SIGNED array at the unsigned-declared id 0 (wire type
#              contradiction, MESSAGE_SPEC S7.3)
#   3b 05 ...  an UNKNOWN id 7 carrying an unsigned array
# The unknown-id row is the serious one -- a receiver that refuses a message
# whose only offence is a field it does not know has broken the forward
# compatibility unknown-id skipping exists to provide.
printf '\004\005\000\000\000\000\000' > "$WORK/skiplimit_mistyped.bin"
printf '\073\005\001\002\003\004\005' > "$WORK/skiplimit_unknown.bin"
for v in skiplimit_mistyped skiplimit_unknown; do
    OUT=$($HL decode dyn < "$WORK/$v.bin" 2>"$WORK/limerr.txt") || {
        echo "FAIL: $v -- an over-cap SKIPPED array must leave the decode COMPLETE; got:"; cat "$WORK/limerr.txt"; exit 1; }
    echo "$OUT" | grep -q '"a":\[\]' || { echo "FAIL: $v must leave the declared array untouched; got: $OUT"; exit 1; }
done
echo "==> decode limits OK (rejects at the count header, never on a skipped field)"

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
# by five orders of magnitude and must still decode COMPLETE -- a skipped field is
# never capped -- while still costing nothing.
echo "==> a S7.3-skipped 1 MiB blob allocates nothing (CORELIB_PLAN S6.2.1/S6.6)"
cat > "$WORK/skipblob.yaml" <<'YAML'
version: 1
messages:
  skipblob:
    payload:
      b: { id: 0, type: blob }
      s: { id: 1, type: string, maxlen: 32 }
YAML
cat > "$WORK/skipblobcfg.yaml" <<'YAML'
generic: { emit: project, max_dyn_blob_len: 8 }
targets: { java: { package: message } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/skipblobcfg.yaml" --lang java \
    --in "$WORK/skipblob.yaml" --out "$WORK/skipblob" )
cp "$ROOT/tests/conformance/java/SkippedBlobAlloc.java" "$WORK/skipblob/src/main/java/message/"
( cd "$WORK/skipblob" && mvn -q $MVN_STRICT -Dsofab.version="$VER" package )
java -cp "$WORK/skipblob/target/harness.jar" message.SkippedBlobAlloc \
    || { echo "FAIL: a skipped blob must not be materialised"; exit 1; }
echo "==> skipped-blob allocation OK"

# encode() and decode() report a refusal through the CHECKED SofabException
# (generator#748): a caller gets the SofabError off the exception it catches,
# and a genuine bug in the same call still arrives as its own unchecked type.
#
# RefusalType.java carries half the check in its SIGNATURES -- `catch
# (SofabException)` around encode()/decode() does not compile unless they declare
# it -- so the `mvn package` below is as much of the row as the run is. It needs a
# maxlen-bounded field reachable from both entry points, which is all this project
# is.
echo "==> encode()/decode() refuse through the checked exception (generator#748)"
cat > "$WORK/refuse.yaml" <<'YAML'
version: 1
messages:
  refuse:
    payload:
      s: { id: 0, type: string, maxlen: 8 }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang java \
    --in "$WORK/refuse.yaml" --out "$WORK/refuse" )
cp "$ROOT/tests/conformance/java/RefusalType.java" "$WORK/refuse/src/main/java/message/"
( cd "$WORK/refuse" && mvn -q $MVN_STRICT -Dsofab.version="$VER" package )
java -cp "$WORK/refuse/target/harness.jar" message.RefusalType \
    || { echo "FAIL: encode()/decode() must refuse through SofabException"; exit 1; }
echo "==> checked-refusal surface OK"

# A WRAPPER array carries no count header, so the cap has to bind its element
# INDEX instead (generator#387). Gap filling (S5.1) is exactly why: an interior
# element equal to the default is omitted, so the array's length is highest
# present id + 1 and two delivered elements can be a huge container. Capping how
# many elements ARRIVED would bound nothing.
#
# `w` is a string array with no count. Both messages below are produced by the
# UNCAPPED harness and fed to the capped one, and the encoder's own interior
# elision (S2) is what makes them sparse: an element equal to the default is
# omitted, so ["x","","","x"] goes out as ids 0 and 3 and nothing between.
#
#   sparse:  ids 0 and 3 -> length 4, ACCEPTED at cap 4 (highest id is 3).
#   overidx: ids 0 and 4 -> length 5 > cap 4 -> LIMIT_EXCEEDED.
#
# TWO elements are delivered either way. That is the whole point: a cap on how
# many elements ARRIVED would accept both, so the bound has to be the index.
echo "==> wrapper-array element index must be capped (generator#387)"
cat > "$WORK/widx.yaml" <<'YAML'
version: 1
messages:
  wr: { payload: { w: { id: 0, type: array, items: { type: string } } } }
YAML
cat > "$WORK/widxcfg.yaml" <<'YAML'
generic: { emit: project, max_dyn_array_count: 4 }
targets: { java: { package: message } }
YAML
build "$WORK/widx.yaml" "$WORK/widx" "$WORK/widxcfg.yaml"
build "$WORK/widx.yaml" "$WORK/widxnolim"
HW="java -jar $WORK/widx/target/harness.jar"
HWN="java -jar $WORK/widxnolim/target/harness.jar"
printf '{"w":["x","","","x"]}'     | $HWN encode wr > "$WORK/widx_sparse.bin"
printf '{"w":["x","","","","x"]}'  | $HWN encode wr > "$WORK/widx_over.bin"
# The premise: both carry exactly two elements, and the second is one byte longer
# only because its element id is one higher.
$HWN decode wr < "$WORK/widx_sparse.bin" >/dev/null || { echo "FAIL: uncapped harness must round-trip the sparse array"; exit 1; }
$HW  decode wr < "$WORK/widx_sparse.bin" >/dev/null || { echo "FAIL: sparse ids 0,3 (length 4 = cap) must decode"; exit 1; }
if $HW decode wr < "$WORK/widx_over.bin" >/dev/null 2>"$WORK/widxerr.txt"; then
    echo "FAIL: element id 4 >= max_dyn_array_count 4 must be rejected"; exit 1
fi
grep -q "LIMIT_EXCEEDED" "$WORK/widxerr.txt" || { echo "FAIL: an over-index element is LIMIT_EXCEEDED, not INVALID (CORELIB_PLAN S6.2.1)"; exit 1; }
$HWN decode wr < "$WORK/widx_over.bin" >/dev/null || { echo "FAIL: the same bytes must decode under the default cap"; exit 1; }
echo "==> wrapper index cap OK (sparse accepted, over-index LIMIT_EXCEEDED)"

# A string/blob LENGTH cap is no longer a guard in generated code: it is an
# argument to PayloadAcc.string / PayloadAcc.blob, which compares it against the
# announced `total` before it materializes or buffers a byte (CORELIB_PLAN
# S6.2.1 -- "A corelib MAY take a limit as an argument and perform the check
# itself, and a port that does is conformant"). A deleted guard with nothing in
# its place looks identical in review, so the three rules are pinned END TO END:
#
#   * the cap still REJECTS, with LIMIT_EXCEEDED and not INVALID -- the same
#     bytes decode against a project carrying the target default;
#   * it does NOT reach a field the schema bounds, even when that field's maxlen
#     is far above the cap (S6.2.1 forbids it there; the schema bound governs and
#     ITS breach is INVALID);
#   * it does NOT reach a SKIPPED field -- an over-cap payload at an id this
#     message does not declare, and one whose wire type contradicts the declared
#     one (MESSAGE_SPEC S7.3), both leave the decode COMPLETE.
#
# The last is the one a unit test cannot show and the one that has bitten this
# family before (generator#410, corelib-cpp's pre-guard in front of readString).
echo "==> string/blob length caps travel as an argument (S6.2.1)"
cat > "$WORK/plen.yaml" <<'YAML'
version: 1
messages:
  pl:
    payload:
      ds: { id: 0, type: string }
      bs: { id: 1, type: string, maxlen: 32 }
      db: { id: 2, type: blob }
      n:  { id: 3, type: u32 }
YAML
cat > "$WORK/plencfg.yaml" <<'YAML'
generic: { emit: project, max_dyn_string_len: 8, max_dyn_blob_len: 8 }
targets: { java: { package: message } }
YAML
build "$WORK/plen.yaml" "$WORK/plen" "$WORK/plencfg.yaml"
build "$WORK/plen.yaml" "$WORK/plennolim"
HPC="java -jar $WORK/plen/target/harness.jar"
HPD="java -jar $WORK/plennolim/target/harness.jar"

# Bytes produced by the DEFAULT-cap harness, fed to the capped one.
printf '{"ds":"abcdefghijklmnop"}'                    | $HPD encode pl > "$WORK/pl_ds16.bin"
printf '{"ds":"abcdefgh"}'                            | $HPD encode pl > "$WORK/pl_ds8.bin"
printf '{"bs":"abcdefghijklmnop"}'                    | $HPD encode pl > "$WORK/pl_bs16.bin"
# 34 bytes above maxlen 32 cannot come from the generated encoder, which refuses
# an over-bound value (ARCHITECTURE S9.6), so the bytes are written out:
# 0a = id 1 fixlen, 92 02 = fixlen word (34 << 3) | 2 (string), then the payload.
printf '\012\222\002%s' "0123456789012345678901234567890123"   > "$WORK/pl_bs34.bin"
printf '{"db":[1,2,3,4,5,6,7,8,9,10,11,12]}'          | $HPD encode pl > "$WORK/pl_db12.bin"

if $HPC decode pl < "$WORK/pl_ds16.bin" >/dev/null 2>"$WORK/plerr.txt"; then
    echo "FAIL: a 16-byte unbounded string above max_dyn_string_len 8 must be rejected"; exit 1
fi
grep -q "LIMIT_EXCEEDED" "$WORK/plerr.txt" || {
    echo "FAIL: an over-cap string is LIMIT_EXCEEDED, not INVALID (S6.2.1); got:"; cat "$WORK/plerr.txt"; exit 1; }
$HPC decode pl < "$WORK/pl_ds8.bin" >/dev/null || { echo "FAIL: 8 bytes AT the cap must decode"; exit 1; }
$HPD decode pl < "$WORK/pl_ds16.bin" >/dev/null || { echo "FAIL: the same bytes must decode under the default cap"; exit 1; }
if $HPC decode pl < "$WORK/pl_db12.bin" >/dev/null 2>"$WORK/plerr.txt"; then
    echo "FAIL: a 12-byte unbounded blob above max_dyn_blob_len 8 must be rejected"; exit 1
fi
grep -q "LIMIT_EXCEEDED" "$WORK/plerr.txt" || { echo "FAIL: an over-cap blob must carry LIMIT_EXCEEDED"; exit 1; }

# maxlen 32 is FOUR TIMES the cap and still governs: the receiver cap must not be
# applied to a field the schema bounds, and the schema's own breach is INVALID.
OUT=$($HPC decode pl < "$WORK/pl_bs16.bin") || { echo "FAIL: a 16-byte maxlen:32 string must decode under a cap of 8"; exit 1; }
echo "$OUT" | grep -q '"bs":"abcdefghijklmnop"' || { echo "FAIL: the schema-bounded string must survive intact; got: $OUT"; exit 1; }
if $HPC decode pl < "$WORK/pl_bs34.bin" >/dev/null 2>"$WORK/plerr.txt"; then
    echo "FAIL: 34 bytes above maxlen 32 must be INVALID"; exit 1
fi
grep -q "INVALID_MSG\|InvalidMessage" "$WORK/plerr.txt" || {
    echo "FAIL: an over-MAXLEN string is INVALID, never LIMIT_EXCEEDED; got:"; cat "$WORK/plerr.txt"; exit 1; }

# ...and the cap is decided AT THE LENGTH WORD, so a message that ends there is
# a policy rejection and not a truncation (CORELIB_PLAN S6.2.1 "Enforcement
# point": "before the allocation it is meant to prevent"; ARCHITECTURE S9.5: "a
# claimed oversize fails fast even if the payload never arrives"). Every row
# above carries its payload, so all of them reach the string()/blob() callback
# and a cap applied THERE still answers LIMIT_EXCEEDED -- which is why this port
# read as correct while it was not. Take the payload away and that callback never
# fires:
#
#   02 a2 06        id 0 (fixlen), fixlen word (100 << 3) | 2 -- a 100-byte string
#   12 a3 06        id 2 (fixlen), fixlen word (100 << 3) | 3 -- a 100-byte blob
#   02 82 80 80 04  the same shape claiming 1 MiB
#
# Answering INCOMPLETE here loses the category (S6.3 makes the refusal terminal)
# and tells a streaming caller to feed more of a stream this receiver has already
# refused -- five bytes holding a connection open, which is the amplification the
# caps exist to close.
echo "==> an over-cap length word with NO payload is LIMIT_EXCEEDED, not INCOMPLETE"
# The 100-byte string and blob cases that sat here are the shared table's
# header_string_over_cap / header_blob_over_cap, run above on every suite; what stays
# is the 1 MiB claim, which the table does not carry (its amplification row is 1 GiB).
printf '\002\202\200\200\004' > "$WORK/pl_eof_1m.bin"
for v in pl_eof_1m; do
    if $HPC decode pl < "$WORK/$v.bin" >/dev/null 2>"$WORK/plerr.txt"; then
        echo "FAIL: $v -- an over-cap length word then EOF must be refused, not accepted"; exit 1
    fi
    grep -q "LIMIT_EXCEEDED" "$WORK/plerr.txt" || {
        echo "FAIL: $v -- a truncated over-cap header is LIMIT_EXCEEDED, not INCOMPLETE (S6.2.1/S6.3); got:"
        cat "$WORK/plerr.txt"; exit 1; }
done

# The precision controls, and they are the point: the cap must not turn every
# short message into a policy rejection, and it must not reach a field it does
# not govern. tryDecode reports the status instead of throwing, so each of these
# asserts the WORD "INCOMPLETE" rather than merely a clean exit.
#
#   02 42     an IN-cap 8-byte string (= the cap) then EOF -- a clean truncation
#   12 43     the blob twin
#   a2 01 a2 06   a 100-byte string at id 20, an id this message does not declare:
#                 S7.3 skips it and "a skipped field is never capped"
#   0a a2 01  a 20-byte length on bs, whose maxlen is 32: over the receiver cap of
#             8 but inside the schema bound, which S6.2.1 says governs alone
printf '\002\102'             > "$WORK/pl_eof_incap.bin"
printf '\022\103'             > "$WORK/pl_eof_incapb.bin"
printf '\242\001\242\006'   > "$WORK/pl_eof_skip.bin"
printf '\012\242\001'        > "$WORK/pl_eof_bounded.bin"
for v in pl_eof_incap pl_eof_incapb pl_eof_skip pl_eof_bounded; do
    ST=$($HPC trydecode pl < "$WORK/$v.bin" 2>"$WORK/plerr.txt" | head -n1) || {
        echo "FAIL: $v must be a clean truncation, not a rejection; got:"; cat "$WORK/plerr.txt"; exit 1; }
    [ "$ST" = "INCOMPLETE" ] || { echo "FAIL: $v -> $ST (want INCOMPLETE)"; exit 1; }
done
# ...and the schema bound keeps ITS category at that same word: 100 bytes on the
# maxlen-32 field is INVALID_MSG, never the cap's verdict. This is the row that
# proves the enforcement point was always reachable -- it is where the schema
# bound has always fired.
printf '\012\242\006' > "$WORK/pl_bs_eof.bin"
if $HPC decode pl < "$WORK/pl_bs_eof.bin" >/dev/null 2>"$WORK/plerr.txt"; then
    echo "FAIL: 100 bytes above maxlen 32 must be refused at the length word"; exit 1
fi
grep -q "INVALID_MSG" "$WORK/plerr.txt" || {
    echo "FAIL: an over-MAXLEN length word is INVALID_MSG, never LIMIT_EXCEEDED; got:"
    cat "$WORK/plerr.txt"; exit 1; }

# A skipped field is never capped. Both payloads are 16 bytes, twice the cap.
#   a2 01  id 20, wire type fixlen -- an id this message does not declare
#   1a     id 3, wire type fixlen -- declared u32, so S7.3 says skip
#   82 01  fixlen word: 16 bytes, STRING subtype ((16<<3)|2)
#   83 01  fixlen word: 16 bytes, BLOB subtype   ((16<<3)|3)
printf '\242\001\202\001abcdefghijklmnop' > "$WORK/pl_skip_s.bin"
printf '\032\202\001abcdefghijklmnop'     > "$WORK/pl_mis_s.bin"
printf '\242\001\203\001abcdefghijklmnop' > "$WORK/pl_skip_b.bin"
printf '\032\203\001abcdefghijklmnop'     > "$WORK/pl_mis_b.bin"
for v in pl_skip_s pl_mis_s pl_skip_b pl_mis_b; do
    OUT=$($HPC decode pl < "$WORK/$v.bin" 2>"$WORK/plerr.txt") || {
        echo "FAIL: $v -- an over-cap SKIPPED payload must leave the decode COMPLETE; got:"; cat "$WORK/plerr.txt"; exit 1; }
done
# ...and the mis-typed pair must not have touched the field whose id they reused.
OUT=$($HPC decode pl < "$WORK/pl_mis_s.bin")
echo "$OUT" | grep -q '"n":0' || { echo "FAIL: a skipped payload must leave n at its default; got: $OUT"; exit 1; }
echo "==> payload length caps OK (rejects, off schema-bounded fields, off skipped ones)"

echo "==> shared-vector encode conformance"
# Every shared vector that is not decode-only by design, byte for byte against its
# `serialized_sparse` column (generator#650).
python3 "$ROOT/tests/conformance/lib/check_vectors_encode.py" \
    "$CORELIB/assets/test_vectors.json" "Java" --inf-json infinity \
    -- java -jar "$WORK/conf/target/harness.jar"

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
        "$CORELIB/assets/test_vectors.json" "Java" --mode "$surface" \
        -- java -jar "$WORK/conf/target/harness.jar"
done

# Every NaN goes back out as the canonical one and every other value unchanged
# (CORELIB_PLAN §4.6), for fp32 and fp64: bytes -> object -> bytes, no JSON.
echo "==> NaN round-trip (CORELIB_PLAN §4.6)"
python3 "$ROOT/tests/conformance/lib/check_nan.py" "Java" \
    -- java -jar "$WORK/conf/target/harness.jar"

# ...and the VALUES: the same dense bytes into the message the encode driver derives
# from each vector, every decoded field compared with the vector's `fields`
# (generator#651). The skip matrix above reads u64 only.
echo "==> shared-vector typed decode conformance"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" --typed \
        "$CORELIB/assets/test_vectors.json" "Java" --mode "$surface" \
        -- java -jar "$WORK/conf/target/harness.jar"
done

echo "==> §7 decode status through the generated API (generator#105)"
HC="java -jar $WORK/conf/target/harness.jar"
ST=$(printf '\200' | $HC trydecode vecu | head -n1)   # lone 0x80: dangling varint
[ "$ST" = "INCOMPLETE" ] || { echo "FAIL: lone 0x80 -> $ST (want INCOMPLETE)"; exit 1; }
ST=$(printf '' | $HC trydecode vecu | head -n1)       # empty message: valid
[ "$ST" = "COMPLETE" ] || { echo "FAIL: empty message -> $ST (want COMPLETE)"; exit 1; }
echo "==> tryDecode status OK (0x80 INCOMPLETE, empty COMPLETE)"

echo "==> corpus + realworld: every definition compiles warning-free (javac $JAVAC_STRICT vs corelib jar)"
JAR="$HOME/.m2/repository/org/sofabuffers/corelib/$VER/corelib-$VER.jar"
for def in "$ROOT"/tests/matrix/corpus/defs/*.yaml "$ROOT"/examples/messages/realworld/*.yaml; do
    name=$(basename "$def" .yaml)
    ( cd "$ROOT" && go run ./cmd/sofabgen --lang java --in "$def" --out "$WORK/corpus/$name" >/dev/null )
    mkdir -p "$WORK/corpus/$name/out"
    # The Java target emits its classes per message, so a $defs-only file
    # (realworld/common.yaml, diagnostics.yaml) emits none; the project block
    # below builds what it does emit, its harness.
    ls "$WORK"/corpus/"$name"/src/main/java/message/*.java >/dev/null 2>&1 \
        || { corpus_roundtrip Java java "$def" "$WORK/corpus.tally"; continue; }
    javac $JAVAC_STRICT -cp "$JAR" -d "$WORK/corpus/$name/out" "$WORK"/corpus/"$name"/src/main/java/message/*.java \
        || { echo "FAIL: corpus def $name did not compile"; exit 1; }
    # ...and run: the same definition generated as a project, harness included,
    # compiled straight against the corelib jar (a Maven build per definition is
    # the cost this avoids), every message encoded and decoded on both surfaces
    # (generator#655).
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang java --in "$def" --out "$WORK/corpusrt/$name" >/dev/null )
    mkdir -p "$WORK/corpusrt/$name/out"
    # The harness reads its JSON through the gson the generated pom declares.
    GSON_V=$(sed -n 's#.*<artifactId>gson</artifactId><version>\(.*\)</version>.*#\1#p' "$WORK/corpusrt/$name/pom.xml")
    GSON="$HOME/.m2/repository/com/google/code/gson/gson/$GSON_V/gson-$GSON_V.jar"
    javac -cp "$JAR:$GSON" -d "$WORK/corpusrt/$name/out" $(find "$WORK/corpusrt/$name/src/main/java" -name '*.java') \
        || { echo "FAIL: corpus def $name did not compile as a project"; exit 1; }
    corpus_roundtrip Java java "$def" "$WORK/corpus.tally" \
        -- java -cp "$WORK/corpusrt/$name/out:$JAR:$GSON" message.harness.Main
done
echo "==> corpus compiles ($(ls "$ROOT"/tests/matrix/corpus/defs/*.yaml | wc -l) definitions + $(ls "$ROOT"/examples/messages/realworld/*.yaml | wc -l) realworld)"
corpus_roundtrip_summary Java "$WORK/corpus.tally"

# The reserved-name collision test (ARCHITECTURE §8): reserved.yaml uses every
# name on generators/java/reserved.go's list as a message field, a nested struct
# field and a union option, and every type-level name (javaTypeNames) as a
# message of its own (TestReservedSchemaFile keeps it in step with the list;
# TestJavaNamesInScope keeps the list in step with the generated classes).
# It also carries the names the package deliberately does NOT reserve
# (javaUnescapedTypeNames: Exception, RuntimeException), whose class keeps the
# schema spelling -- this build is what proves such a class still compiles.
# The generator exits 0 on a class that does not compile, so the project must
# build warning-free, and every value of reserved.json -- the union holding
# option `v`, the setters' parameter name -- must come back under its schema name.
echo "==> reserved names: every listed name as a field compiles and round-trips"
build "$ROOT/tests/conformance/java/reserved.yaml" "$WORK/reserved"
java -jar "$WORK/reserved/target/harness.jar" encode m < "$ROOT/tests/conformance/java/reserved.json" > "$WORK/reserved.bin" \
    || { echo "FAIL: reserved.json did not encode"; exit 1; }
java -jar "$WORK/reserved/target/harness.jar" decode m < "$WORK/reserved.bin" > "$WORK/reserved.out" \
    || { echo "FAIL: reserved.bin did not decode"; exit 1; }
python3 - "$ROOT/tests/conformance/java/reserved.json" "$WORK/reserved.out" <<'PY' \
    || { echo "FAIL: a reserved-name field did not round-trip under its schema name"; exit 1; }
import json, sys
want, got = (json.load(open(p)) for p in sys.argv[1:3])
bad = [k for k in want if got.get(k) != want[k]]
if bad:
    sys.exit(f"mismatch on {bad}: got {[got.get(k) for k in bad]}")
PY
echo "==> reserved names OK"

# The shared name-collision schema (ARCHITECTURE §8, "Naming"): every path
# clash, role word, fixed, corelib and builtin name as a message, a $defs type
# and an inline path. Every class must build warning-free -- the generator exits
# 0 on a clash, so only building catches one -- and message m round-trips
# names.json.
echo "==> names: the shared name-collision schema builds and round-trips"
build "$ROOT/tests/conformance/lib/names.yaml" "$WORK/names"
java -jar "$WORK/names/target/harness.jar" encode m < "$ROOT/tests/conformance/lib/names.json" > "$WORK/names.bin" \
    || { echo "FAIL: names.json did not encode"; exit 1; }
java -jar "$WORK/names/target/harness.jar" decode m < "$WORK/names.bin" > "$WORK/names.out" \
    || { echo "FAIL: names.bin did not decode"; exit 1; }
python3 "$ROOT/tests/conformance/lib/json_equal.py" "$(cat "$ROOT/tests/conformance/lib/names.json")" "$(cat "$WORK/names.out")" \
    --label "Java: names.yaml message m round-trips" || exit 1
echo "==> names OK"

# The message-less realworld files as emit:project, harness included, under
# $MVN_STRICT: the harness is generated code too, and a schema with no message
# is where it has least to do. (vehicle_telemetry's classes are compiled above;
# its harness shape is the example's, built at the top of this suite.)
echo "==> realworld: every \$defs-only file builds as a project, harness included"
for def in "$ROOT"/examples/messages/realworld/*.yaml; do
    grep -q '^messages:' "$def" && continue
    name=$(basename "$def" .yaml)
    build "$def" "$WORK/rwproj/$name" \
        || { echo "FAIL: realworld $name did not build as a project"; exit 1; }
done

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

# The same bound on an ARRAY ELEMENT. Worth its own vector because the element
# check does not have to live where the scalar one does: this backend hands a
# schema-bounded array's destination to the corelib whole and checks the declared
# width as one pass afterwards, so an element bound could be dropped without the
# scalar vectors above noticing. someuintarray is id 15, u32[4]; the header is
# (15 << 3) | ARRAY_UNSIGNED(3) = 0x7B, then the element count, then the elements.
#   7b 02 01 80 80 80 80 10 = [1, 4294967296] -- one past the width
#   7b 02 01 ff ff ff ff 0f = [1, 4294967295] -- the in-range control
printf '\173\002\001\200\200\200\200\020' > "$WORK/w_arr_u32_over.bin"
printf '\173\002\001\377\377\377\377\017' > "$WORK/w_arr_u32_ctl.bin"
if $H decode myfirstmessage < "$WORK/w_arr_u32_over.bin" >/dev/null 2>&1; then
    echo "FAIL: an over-width ARRAY ELEMENT must be INVALID (S7.1) -- neither masked nor kept"; exit 1
fi
OUT=$($H decode myfirstmessage < "$WORK/w_arr_u32_ctl.bin") \
    || { echo "FAIL: in-range array control must decode"; exit 1; }
echo "$OUT" | tr -d ' ' | grep -q '"someuintarray":\[1,4294967295\]' \
    || { echo "FAIL: control must keep the array exactly; got: $OUT"; exit 1; }
echo "==> declared-width reject OK (scalar and array element)"

# An `enum` and a `bitfield` are bounded by the WIDTH their declaration implies
# (MESSAGE_SPEC S1, generator#516): for an enum the smallest SIGNED type holding
# every declared constant, for a bitfield the smallest UNSIGNED type holding its
# highest declared `pos`. A value inside that width is valid even where the schema
# names no constant for it and even where it carries an undeclared bit; only a
# value outside it is malformed input. The shared driver prints its own schema and
# forges its own bytes, and probes ALL SIX positions with GAPPED definitions, so a
# decoder still carrying the withdrawn set/mask bound fails exactly the two rows
# that tell the rules apart.
#
# Java keeps every SCALAR-family position in a `long`, i.e. at the accumulator's
# own width, and had no bound at all: 2^40 into a bitfield declaring bits 0, 1
# and 3 -- a u8 -- decoded and was kept verbatim at all twelve stores. The two
# ARRAY positions are backed by the implied width itself (a `byte[]` for both
# declarations here) and ride the corelib bulk offer, which states the
# DESTINATION's width: the corelib refuses an element that does not fit it, so
# these two cells exercise the corelib's half of the rule rather than a generated
# guard. The generated guard is still emitted behind them, for a corelib that
# declines the offer.
echo "==> enum/bitfield: bounded by the width the declaration implies (S1, generator#516)"
{ echo "version: 1"; echo "messages:"; } > "$WORK/closed.yaml"
python3 "$ROOT/tests/conformance/lib/check_declared_width_kinds.py" --emit-schema >> "$WORK/closed.yaml"
build "$WORK/closed.yaml" "$WORK/closed"
python3 "$ROOT/tests/conformance/lib/check_declared_width_kinds.py" "java" \
    --invalid-pattern 'INVALID_MSG' \
    --stream-verb streamdecode --stream-sizes 1,2,3,0 \
    -- java -jar "$WORK/closed/target/harness.jar"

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
build "$WORK/growth.yaml" "$WORK/growth" "$WORK/limcfg.yaml"
# --cap must equal the max_dyn_array_count the config above generated with:
# the cases' indices are offsets onto it, so a mismatch moves the boundary.
python3 "$ROOT/tests/conformance/lib/check_growth.py" \
    "$CORELIB/assets/test_vectors.json" "Java" --cap 4 \
    -- java -jar "$WORK/growth/target/harness.jar"

# max_message_size (generator#637, ARCHITECTURE §9.6): for an unbounded message the
# key is an imposed ceiling, so it must neither size the encode buffer nor refuse an
# encode. Encoded here at the default ceiling and at an explicit small one, with
# messages more than 4x above each; the budget half is the generate-time refusal.
echo "==> max_message_size: the ceiling never refuses an unbounded message (generator#637)"
mms_schema "$WORK/mms.yaml"
cat > "$WORK/mmscfg.yaml" <<'YAML'
generic: { emit: project }
targets: { java: { package: message, max_message_size: 64 } }
YAML
build "$WORK/mms.yaml" "$WORK/mms-default"
build "$WORK/mms.yaml" "$WORK/mms-small" "$WORK/mmscfg.yaml"
check_max_size_limit java 4096 "$WORK/mms-default/src" 'MAX_SIZE_LIMIT = @@;$'
check_max_size_limit java 64 "$WORK/mms-small/src" 'MAX_SIZE_LIMIT = @@;$'
check_max_message_size java 4096 -- java -jar "$WORK/mms-default/target/harness.jar"
check_max_message_size java 64 -- java -jar "$WORK/mms-small/target/harness.jar"
check_max_message_budget java java 'package: message'

# Multi-drain encode (generator#653, ARCHITECTURE §9.2/§9.6): an unbounded
# one-shot encode drains a fixed scratch into the result, and every other
# fixture here is smaller than that scratch, so the drain ran at most once. A
# message of tens of KB through the one-shot encode and through the harness
# `streamencode` verb at several window sizes.
echo "==> stream encode: a multi-KB message through the drain path (generator#653)"
stream_encode_schema "$WORK/stream.yaml"
build "$WORK/stream.yaml" "$WORK/stream"
check_stream_encode java --base64-bytes -- java -jar "$WORK/stream/target/harness.jar"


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
# `decode` is the documented back-compat BEST-EFFORT surface (ARCHITECTURE §7) --
# it hands back a half-filled object for a truncated message, where
# Decoder.finish() rejects it. Both are correct, and comparing them would report
# that contract difference on every truncation fixture as if it were a chunking
# bug. `trydecode` beside this block is where the one-shot verdict is asserted.
echo "==> a chunk boundary must not change the verdict or the value (generator#413)"
python3 "$ROOT/tests/conformance/lib/check_chunk_invariance.py" "Java" \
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
python3 "$ROOT/tests/conformance/lib/check_repeated_id.py" "Java" \
    -- java -jar "$WORK/repeated/target/harness.jar"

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
python3 "$ROOT/tests/conformance/lib/check_union.py" "Java" \
    -- java -jar "$WORK/union/target/harness.jar"

# MESSAGE_SPEC §7.3 before §7.1 (generator#627): a mistyped array element past
# the schema `maxcount` is SKIPPED and a correctly typed one is INVALID, at a
# one-level array and at a row of an array of arrays (wrapper, enum, boolean,
# depth 3). The corelib collectors order the two tests themselves; the driver
# keeps every backend's row path to the same order. It prints its own schema.
echo "==> §7.3 before §7.1: a mistyped element past the bound is skipped (generator#627)"
python3 "$ROOT/tests/conformance/lib/check_skip_before_bound.py" --emit-schema > "$WORK/sbb.yaml"
build "$WORK/sbb.yaml" "$WORK/sbb"
python3 "$ROOT/tests/conformance/lib/check_skip_before_bound.py" "Java" \
    -- java -jar "$WORK/sbb/target/harness.jar"

# CORELIB_PLAN §4.9/§6.2 (generator#646): MAX_DEPTH is 255.
# This backend tracks the decode scope in generated code beside the
# corelib's depth counter, so the two have to agree on the boundary.
# Bound and skipped levels together reach 255 and decode with every field after the
# unwind intact; 256 is INVALID, closed or not; 300 shallow unwinds do not
# accumulate depth. The driver builds its own bytes and prints its own schema.
echo "==> MAX_DEPTH 255: bound + skipped levels decode, 256 is INVALID (generator#646)"
python3 "$ROOT/tests/conformance/lib/check_max_depth.py" --emit-schema > "$WORK/deep.yaml"
build "$WORK/deep.yaml" "$WORK/deep"
python3 "$ROOT/tests/conformance/lib/check_max_depth.py" "Java" \
    --invalid-pattern 'INVALID_MSG' \
    -- java -jar "$WORK/deep/target/harness.jar"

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
    python3 "$ROOT/tests/conformance/lib/check_boolean_tolerant.py" "Java" \
        "$CORELIB/assets/test_vectors.json" --verb "$surface" \
        -- java -jar "$WORK/booltol/target/harness.jar"
done

# Nested defaults (generator#609): absence reads as the schema's defaults at every
# depth and inside a struct array's element -- asserted against the driver's own
# schema, never this harness's baseline.
echo "==> nested defaults: absence reads as the schema's defaults (generator#609)"
printf 'version: 1\nmessages:\n' > "$WORK/defaults.yaml"
python3 "$ROOT/tests/conformance/lib/check_defaults.py" --emit-schema >> "$WORK/defaults.yaml"
build "$WORK/defaults.yaml" "$WORK/defaults"
python3 "$ROOT/tests/conformance/lib/check_defaults.py" "Java" \
    -- java -jar "$WORK/defaults/target/harness.jar"

# A message with NO fields round-trips (generator#738): MESSAGE_SPEC §2 makes the
# all-default message the empty byte string, so `payload: {}` is a legal schema --
# the ping, the keep-alive -- and nothing in tests/ or examples/ had one, which is
# why eleven backends had eleven answers to it: an abort, a throw, a generator
# panic, a harness that would not compile. The shared driver prints its own schema.
echo "==> empty payload: the ping encodes to nothing and decodes from nothing (generator#738)"
printf 'version: 1\nmessages:\n' > "$WORK/emptypl.yaml"
python3 "$ROOT/tests/conformance/lib/check_empty_payload.py" --emit-schema >> "$WORK/emptypl.yaml"
build "$WORK/emptypl.yaml" "$WORK/emptypl"
python3 "$ROOT/tests/conformance/lib/check_empty_payload.py" "Java" \
    -- java -jar "$WORK/emptypl/target/harness.jar"

# Float defaults (generator#636): a float is compared with its default by bit
# pattern, so -0.0 is written next to a default of 0. The expectations are wire
# byte literals in the driver; its KNOWN_GAP lists what still fails.
echo "==> float default compared by bit pattern (generator#636)"
printf 'version: 1\nmessages:\n' > "$WORK/fdef.yaml"
python3 "$ROOT/tests/conformance/lib/check_float_default.py" --emit-schema >> "$WORK/fdef.yaml"
build "$WORK/fdef.yaml" "$WORK/fdef"
python3 "$ROOT/tests/conformance/lib/check_float_default.py" "Java" --backend java \
    -- java -jar "$WORK/fdef/target/harness.jar"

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
    python3 "$ROOT/tests/conformance/lib/check_array_lengths.py" "Java" --verb "$surface" \
        -- java -jar "$WORK/arrlen/target/harness.jar"
done

# An over-bound value is refused at encode (ARCHITECTURE §9.6; generator#656): a
# string or blob past `maxlen`, an array past `maxcount`, a scalar past its width.
# The shared driver prints its own schema; its KNOWN_GAP lists what still fails.
echo "==> an over-bound value is refused at encode (generator#656)"
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" --self-test
printf 'version: 1\nmessages:\n' > "$WORK/encbnd.yaml"
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" --emit-schema >> "$WORK/encbnd.yaml"
build "$WORK/encbnd.yaml" "$WORK/encbnd"
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" "Java" --backend java \
    -- java -jar "$WORK/encbnd/target/harness.jar"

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
    python3 "$ROOT/tests/conformance/lib/check_empty_vs_absent.py" "Java" --verb "$surface" \
        -- java -jar "$WORK/emptyabs/target/harness.jar"
done

# The backend's own Go tests, unfiltered, against this corelib: any skip fails
# (tests/conformance/lib/backend_tests.sh).
run_backend_tests generators/java SOFAB_JAVA_CORELIB "$CORELIB"

echo "PASS"
