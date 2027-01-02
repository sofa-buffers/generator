#!/usr/bin/env sh
# Reproducible Go conformance harness: generate -> build -> round-trip ->
# byte-exact shared-vector conformance against corelib-go.
#
# Usage: tests/conformance/go/run.sh [path-to-corelib-go]   (or set $SOFAB_GO_CORELIB)
# Requires: go, git.
set -eu

# Corelib checkout + ref pinning (docs/CI.md).
. "$(dirname "$0")/../lib/corelib.sh"
# Shared MAX_SIZE fill check (ARCHITECTURE §9.6).
. "$(dirname "$0")/../lib/maxsize_fill.sh"
. "$(dirname "$0")/../lib/max_message_size.sh"
. "$(dirname "$0")/../lib/stream_encode.sh"
# The header_limits / invalid_utf8 side tables (generator#651).
. "$(dirname "$0")/../lib/tables.sh"
# Every backend Go test, run against the corelib with no skips allowed.
. "$(dirname "$0")/../lib/backend_tests.sh"
# Generated code against the canonical formatter (ARCHITECTURE §12).
. "$(dirname "$0")/../lib/check_format.sh"
# Every corpus + realworld message, round-tripped (generator#655).
. "$(dirname "$0")/../lib/corpus_roundtrip.sh"

ROOT=$(cd "$(dirname "$0")/../../.." && pwd)
CORELIB="${1:-${SOFAB_GO_CORELIB:-}}"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

if [ -z "$CORELIB" ]; then
    echo "==> cloning corelib-go"
    clone_corelib corelib-go "$WORK/corelib"
    CORELIB="$WORK/corelib"
fi
log_corelib corelib-go "$CORELIB"
log_vectors corelib-go "$CORELIB"

cat > "$WORK/cfg.yaml" <<YAML
generic: { emit: project }
targets: { go: { package: message, module_path: example.com/gen, go_version: "1.21" } }
YAML

echo "==> generating Go project"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in examples/messages/example.yaml --out "$WORK/proj" )

echo "==> wiring corelib + building"
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/proj/go.mod"
( cd "$WORK/proj" && GOFLAGS=-mod=mod go mod tidy >/dev/null 2>&1 && go build ./... )

echo "==> JSON encode -> decode round-trip"
IN='{"someu8":200,"someu16":4242,"someu32":3000000,"someu64":18446744073709551614,"somei8":-42,"somei16":31000,"somei32":123456789,"somei64":-9223372036854775807,"somefp32":1.5,"somefp64":-2.5,"somebool":false,"somestring":"round trip","someblob":[1,2,3,4],"someenum":33,"somebitfield":1,"someuintarray":[9,8,7,6],"someintarray":[-1,-2,-3,-4,-5],"somefloatarray":[0.5,0.25,-0.75],"somestringarray":["a","bb","ccc"],"someblobarray":[[1],[2,3]],"somestruct":{"nestedint":12,"nestedstring":"deep","nestedstruct":{"deepint":99}},"someunion":{"option1":4242},"somestructwitharray":{"label":"lbl","values":[9,9,9,9]},"somestructarray":[{"x":1,"y":2},{"x":-3,"y":-4}],"somematrix":[[1,2,3,4],[5,6,7,8]],"someunionarray":[{"asint":7},{"asint":-8}],"someenumarray":[1,0,2,1],"someboolarray":[false,false,true],"somebitfieldarray":[1,2,3],"somemap":[{"key":"k","value":5}]}'
OUT=$(cd "$WORK/proj" && printf '%s' "$IN" | GOFLAGS=-mod=mod go run ./harness encode myfirstmessage | GOFLAGS=-mod=mod go run ./harness decode myfirstmessage)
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
OUT2=$(cd "$WORK/proj" && printf '%s' "$FULL" | GOFLAGS=-mod=mod go run ./harness encode myfirstmessage | GOFLAGS=-mod=mod go run ./harness decode myfirstmessage)
python3 "$ROOT/tests/conformance/lib/json_equal.py" "$FULL" "$OUT2" \
    --label "Go: the whole message round-trips to itself" || exit 1
echo "==> full-message round-trip OK ($(python3 -c "import json,sys;print(len(json.loads(sys.argv[1])))" "$FULL") fields compared as data)"
# Every field must sit OFF its schema default, or the round trip above compares
# a default with itself and cannot tell a working decode from a broken one.
BASE=$(cd "$WORK/proj" && printf '%s' '{}' | GOFLAGS=-mod=mod go run ./harness encode myfirstmessage | GOFLAGS=-mod=mod go run ./harness decode myfirstmessage)
python3 "$ROOT/tests/conformance/lib/check_nondefault.py" "$BASE" "$FULL" \
    --label "go: round-trip fixture" || exit 1
echo "==> round-trip fixture OK (no field sits on its schema default)"

# Streaming decode: the same bytes through the io.Reader-driven entry point
# (CORELIB_PLAN S5.6, generator#312 / corelib-go#130). X__DecodeFrom drives
# corelib-go's Decoder.FeedFrom, which feeds the decoder whatever the reader
# delivered and resumes on the next chunk, instead of requiring the whole wire
# image resident the way AcceptBytes does by construction.
#
# The harness feeds it ONE BYTE PER Read. That is the point of the check: a
# reader handing the message over in a single Read would exercise the new
# signature without ever making the decoder suspend and resume, which is the
# half that can actually be wrong. Every byte position becomes a boundary --
# which since corelib-go#130 also means every string and blob payload is
# delivered one byte at a time, so the destination's piecewise assembly
# (sofab.PayloadAcc) is exercised at every offset it can suspend at.
#
# The assertion is EQUIVALENCE, not "it decodes": byte-identical JSON to the
# in-memory path. A streaming decode that quietly dropped a field would still
# exit 0.
echo "==> streaming decode must equal the in-memory decode (generator#312)"
printf '%s' "$IN" | (cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness encode myfirstmessage) > "$WORK/rt.bin"
WHOLE=$(cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/rt.bin")
DRIP=$(cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness streamdecode myfirstmessage < "$WORK/rt.bin")
[ "$WHOLE" = "$DRIP" ] || {
    echo "FAIL: streamdecode differs from decode"
    echo "  decode:       $WHOLE"
    echo "  streamdecode: $DRIP"
    exit 1
}
echo "==> streaming decode OK"

# The PUSH decoder (generator#747): the same bytes again, but HANDED to the
# decoder instead of pulled out of a reader. X__DecodeFrom owns its reader loop
# and never hands its decoder back, so a consumer whose transport calls IT --
# a callback-driven socket, or one that overwrites the buffer it passes -- had
# to restate X__New + sofab.NewDecoder to reach a Feed at all.
#
# Fed ONE BYTE per Feed, so the decoder suspends inside a varint, inside a
# payload and inside an open sequence, and the harness copies each chunk into
# one REUSED scratch slice: Feed borrows a chunk for the call only (§6.0), so a
# destination that kept a window into it decodes garbage here and nowhere else.
#
# The assertion is EQUIVALENCE with the in-memory decode, not "it decodes".
echo "==> push decode must equal the in-memory decode (generator#747)"
PUSH=$(cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness pushdecode myfirstmessage < "$WORK/rt.bin")
[ "$WHOLE" = "$PUSH" ] || {
    echo "FAIL: pushdecode differs from decode"
    echo "  decode:    $WHOLE"
    echo "  pushdecode: $PUSH"
    exit 1
}
echo "==> push decode OK"

# Decode into a REUSED destination (X__TryDecode(data, out), generator#756). out
# is Reset before the decode and its arrays and blobs are written into rather
# than allocated anew, so it must read exactly as a fresh decode: every fixture
# -- the full one above, two sparse ones and the empty payload -- is decoded into
# a destination already holding every other one, and once more with each
# malformed tail, where it must hold the fields decoded before the error and
# none of the older message's. The sparse fixtures leave fields out and at their
# default, shorten arrays, switch the union to another option, and leave the blob
# out (`short`) or empty (`other`). Compared as data -- nil and empty apart -- and
# as re-encoded bytes. Then the driver's own schema, every image forged by the
# driver: a field of each shape a Reset has to put back.
echo "==> a reused destination reads as a fresh decode (generator#756)"
( cd "$WORK/proj" && GOFLAGS=-mod=mod go build -o "$WORK/proj-harness" ./harness )
python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" --self-test || exit 1
python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" "go: example.yaml" \
    --msg myfirstmessage \
    --fixture "full=$FULL" \
    --fixture 'short={"someu8":9,"someuintarray":[5],"somestringarray":["z"],"somestructarray":[{"x":0,"y":0},{"x":5,"y":0}],"somematrix":[[],[3]],"someunion":{"option3":{"unionstructint":4,"unionstructbool":true}},"someboolarray":[true],"somestruct":{"nestedint":1}}' \
    --fixture 'other={"somestring":"s","someblob":[],"someintarray":[],"someunion":{"option2":"two"},"someunionarray":[{"asstring":"q"}],"somemap":[{"key":"k","value":0}],"somestructwitharray":{"values":[]}}' \
    -- "$WORK/proj-harness" || exit 1
printf 'version: 1\nmessages:\n' > "$WORK/reuse.yaml"
python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" --emit-schema >> "$WORK/reuse.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/reuse.yaml" --out "$WORK/reuse" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/reuse/go.mod"
( cd "$WORK/reuse" && GOFLAGS=-mod=mod go build -o "$WORK/reuse-harness" ./harness )
python3 "$ROOT/tests/conformance/lib/check_reused_destination.py" "go: own schema" \
    -- "$WORK/reuse-harness" || exit 1

# Encode into a buffer the CALLER owns (generator#747). Encode() allocates and
# EncodeTo() streams; neither lets a caller with a pooled or stack buffer hand
# the encoder its own storage, which is the shape every other backend has
# (C++ encodeTo(dst, cap, used), Python Encoder.over_buffer, the OStream(byte[n])
# of TS/Java/Kotlin/C#).
#
# Three legs, and the last is the one that matters: the bytes must be identical
# to Encode's, an EXACTLY sized destination must still fit, and a destination
# one byte short must REFUSE. A short buffer that returned the prefix it managed
# would be a silently truncated message on the wire -- the corelib owns no
# storage and grows nothing (§5.1), so there is no second chance to notice.
echo "==> encode into a caller-owned buffer, and refuse one too short (generator#747)"
printf '%s' "$IN" | (cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness encodeinto myfirstmessage) > "$WORK/into.bin"
cmp -s "$WORK/rt.bin" "$WORK/into.bin" || { echo "FAIL: EncodeInto bytes differ from Encode"; exit 1; }
N=$(wc -c < "$WORK/rt.bin" | tr -d ' ')
printf '%s' "$IN" | (cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness encodeinto myfirstmessage "$N") > "$WORK/into_exact.bin"
cmp -s "$WORK/rt.bin" "$WORK/into_exact.bin" || { echo "FAIL: an exactly sized destination must hold the message"; exit 1; }
if printf '%s' "$IN" | (cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness encodeinto myfirstmessage "$((N - 1))") > "$WORK/into_short.bin" 2>"$WORK/into_short.err"; then
    echo "FAIL: a destination one byte short must be refused, not truncated"; exit 1
fi
grep -q 'output buffer full' "$WORK/into_short.err" || {
    echo "FAIL: a short destination must report BufferFull, got: $(cat "$WORK/into_short.err")"; exit 1
}
[ ! -s "$WORK/into_short.bin" ] || { echo "FAIL: a refused EncodeInto must emit no bytes"; exit 1; }
echo "==> caller-owned-buffer encode OK ($N bytes; $((N - 1)) refused)"

# Over-count scalar array (generator#100): someuintarray declares maxcount: 4
# (id 15 -> header 0x7b = 15<<3 | unsigned-array). 5 wire elements MUST be
# INVALID per MESSAGE_SPEC 3+7 (decode exits non-zero); exactly 4 still decode.
echo "==> over-count scalar array must reject (generator#100)"
printf '\173\005\001\002\003\004\005' > "$WORK/overcount.bin"
printf '\173\004\001\002\003\004' > "$WORK/control.bin"
if (cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/overcount.bin" >/dev/null 2>&1); then
    echo "FAIL: over-count scalar array (5 > count 4) must be INVALID"; exit 1
fi
(cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/control.bin" >/dev/null) || { echo "FAIL: control (count == 4) must decode"; exit 1; }
echo "==> over-count reject OK"

# Fixlen-array element subtype decides BEFORE the schema count bound
# (CORELIB_PLAN S4.8, generator#259 / Crucible F-0042). somefloatarray declares
# fp32 with maxcount: 3 at id 17 -> array-fixlen header 0x8d 0x01 (17<<3 | 5).
# A fixlen array carries a fixlen_word after its maxcount: 0x20 = 4-byte elements
# (fp32), 0x41 = 8-byte elements (fp64).
#
#   fp64 header, count 5 at the fp32-declared id: the subtype contradicts the
#   declared element type, so the whole field is SKIPPED (MESSAGE_SPEC S7.3) and
#   its count is NOT this field's count -- it must NOT be measured against 3.
#   Payload is 5 x 8 zero bytes, so the message is complete and must DECODE.
#
#   fp32 header, count 5 at the same id: the subtype matches, so this really is
#   the field's count and the schema bound applies -- still INVALID (S3+S7).
#
# Before the subtype reached the header hook the two were indistinguishable and
# both rejected, which is the defect this pins.
echo "==> fixlen-array subtype decides before the count bound (generator#259)"
printf '\215\001\005\101\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000' > "$WORK/fp64_at_fp32.bin"
printf '\215\001\005\040\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000' > "$WORK/fp32_overcount.bin"
(cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/fp64_at_fp32.bin" >/dev/null) || { echo "FAIL: fp64 array at an fp32-declared id must be skipped, not bounded"; exit 1; }
if (cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/fp32_overcount.bin" >/dev/null 2>&1); then
    echo "FAIL: fp32 array with count 5 > 3 at its own id must stay INVALID"; exit 1
fi
echo "==> fixlen-array subtype ordering OK"

# ...and step 3 of that same order (CORELIB_PLAN S4.8.1, generator#411): a
# fixlen array whose subtype is neither fp32 nor fp64 -- a string, a blob, or a
# reserved 0x4-0x7 -- is INVALID, not a skip. The block above pins steps 4 and 5;
# step 3 sits before both, and before the schema: S4.8 admits no fixlen array of
# string or blob, so no schema could have declared one and the bytes are
# malformed whatever follows. Routing that into the S7.3 skip would accept a
# construct the format does not have -- and generated Go could not notice, since
# its array arm is `if kind != sofab.ArrayFp32 { return nil }`: it skips
# silently the moment a corelib forwards such a header instead of rejecting it
# at the fixlen_word.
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
    python3 "$ROOT/tests/conformance/lib/check_fixlen_array_subtype.py" "Go" \
        --cwd "$WORK/proj" --verb "$surface" --invalid-pattern 'invalid message' \
        -- env GOFLAGS=-mod=mod go run ./harness
done

# The same skip, one rule over: a string a decoder STEPS OVER is never
# UTF-8-validated (CORELIB_PLAN S6.4.5, generator#417 / Crucible F-0038).
# Validation belongs where a string is MATERIALIZED, and it is taken on the
# complete payload (S6.4.4), so the two halves have to be asserted on the same
# bytes: a backend that validates too eagerly passes the declared half and fails
# the skipped one, a backend that never validates passes the skipped half and
# fails the declared one, and neither failure is visible from the other side.
# The driver runs four accept rows, not two: an undeclared id, a BLOB subtype at
# the id that DOES declare a string, a well-formed STRING at a scalar-declared
# id, and that last shape again one scope down, inside a sequence-framed struct.
#
# One shared driver for all eleven suites (ARCHITECTURE S12); it derives every
# fixture from the schema's own somestring/somefp64/someu8 declarations, and every
# skip row carries a trailing someu8 = 42 so a skip that ate one byte too many or
# too few cannot pass while the string sits at its default. This suite hand-rolled
# the pair before the driver existed -- one undeclared id, one declared id, the
# decoded object piped to /dev/null and only the exit status read, on the one-shot
# surface only -- so nothing checked that the skipped decode left the declared
# field at its default, and nothing ran on the chunked decoder at all.
#
# Nothing is gated: a Go `string` is a S6.4.1 Unicode type. The corelib's visitor
# path deliberately does not validate (its cursor cannot tell a bound field from a
# skipped one), so the generated destination arms do, via sofab.UTF8Valid -- which
# puts the read-vs-skip decision this driver pins squarely in GENERATED code.
#
# The category rides the error text on both surfaces: this harness routes every
# refusal through fail(err), and corelib-go's InvalidMessage carries "invalid
# message" where its truncation error does not. A bare non-zero exit would also
# accept a wrongly INCOMPLETE verdict, which is what a decoder that mis-measures
# the skipped payload reports the moment it walks off its end.
echo "==> a skipped string is not UTF-8-validated (CORELIB_PLAN S6.4.5, generator#417)"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_skipped_string_utf8.py" "Go" \
        --cwd "$WORK/proj" --verb "$surface" --invalid-pattern 'invalid message' \
        -- env GOFLAGS=-mod=mod go run ./harness
done
# ...at every other string position the schema has, and the encode half
# (generator#652). Go validates once per scope in generated code.
echo "==> invalid UTF-8 at every string position + multi-byte round trip (generator#652)"
for surface in decode streamdecode; do
    ENC=; [ "$surface" = decode ] && ENC=--encode
    python3 "$ROOT/tests/conformance/lib/check_utf8_positions.py" "Go" \
        --cwd "$WORK/proj" --verb "$surface" --invalid-pattern 'invalid message' $ENC \
        -- env GOFLAGS=-mod=mod go run ./harness
done
# The same two shapes as .bin files, for the fixture table near the end of this
# suite: it replays every malformed fixture built here through both surfaces and
# asserts they never disagree, and a skipped-vs-declared string is one of the
# pairs worth having in that set. The driver above owns the assertions; these two
# exist so the table's own claim covers these bytes too.
#   9a 06 (id 99, undeclared, fixlen) 0a (len 1, subtype string) 8a (a lone
#   continuation byte) -- skipped, so never inspected.
#   5a (id 11, somestring) 0a 8a -- the same byte, materialized.
printf '\232\006\012\212' > "$WORK/skipped_bad_utf8.bin"
printf '\132\012\212'      > "$WORK/declared_bad_utf8.bin"

# Over-count AND truncated: INVALID dominates INCOMPLETE (generator#216 / F-0032,
# MESSAGE_SPEC S5.2). someuintarray declares count 4; a header announcing 6 elements
# (> 4) followed by only 2 elements then EOF is BOTH schema-invalid and truncated.
# The over-count is decided at the count word (sofab.HeaderVisitor.ArrayBegin, before
# the truncation check), so the message MUST be INVALID, not INCOMPLETE. The
# whole-slice len(v)>4 guard in UnsignedArray never runs on a truncated array, so
# this pins the header hook specifically.
# Wire: 7b (id 15 unsigned-array) 06 (count 6) 01 02 (2 of 6 elements) <EOF>.
echo "==> over-count + truncation must be INVALID, not INCOMPLETE (generator#216)"
printf '\173\006\001\002' > "$WORK/overcount_trunc.bin"
ERR=$( (cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/overcount_trunc.bin" 2>&1 >/dev/null) || true )
echo "$ERR" | grep -q 'invalid message' || { echo "FAIL: over-count(6>4)+truncated must be INVALID (invalid message); got: $ERR"; exit 1; }
# Precision control: an IN-BOUND count (4 == bound) that is genuinely truncated
# (2 of 4 elements then EOF) is a clean truncation and MUST stay INCOMPLETE -- the
# header hook must not turn every short array into INVALID.
printf '\173\004\001\002' > "$WORK/incount_trunc.bin"
ERR=$( (cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/incount_trunc.bin" 2>&1 >/dev/null) || true )
echo "$ERR" | grep -q 'incomplete message' || { echo "FAIL: in-bound(4==4)+truncated must be INCOMPLETE; got: $ERR"; exit 1; }
echo "==> over-count/truncation ordering OK"

# Over-index wrapper array (generator#142): somestringarray declares maxcount: 5
# (id 18). A string element carrying a wire index >= 5 is a schema-bound
# violation -- MESSAGE_SPEC S5.1/S7 make it INVALID for every target, never
# grown-into (this also bounds an over-index heap-amplification DoS). Wire:
#   96 01  sequence_begin, id 18 ((18<<3)|6, varint)
#   2a     string, id 5  ((5<<3)|2) -- over-index (>= count 5)
#   0a 78  fixlen word (len 1, subtype string) + "x"
#   07     sequence_end
# The control places the same element at id 4 (< 5), which still decodes.
echo "==> over-index wrapper array must reject (generator#142)"
printf '\226\001\052\012\170\007' > "$WORK/overindex.bin"
printf '\226\001\042\012\170\007' > "$WORK/overindex_control.bin"
if (cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/overindex.bin" >/dev/null 2>&1); then
    echo "FAIL: over-index wrapper element (id 5 >= count 5) must be INVALID"; exit 1
fi
(cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/overindex_control.bin" >/dev/null) || { echo "FAIL: control (index 4 < 5) must decode"; exit 1; }
# ... and the same violation with the message cut RIGHT AFTER the word that
# carries it (generator#267 / Crucible F-0043). S5.2 makes INVALID dominate
# INCOMPLETE: once the bytes seen so far are already malformed, running out of
# input cannot downgrade the verdict. The element id 5 is fully established by
# the element header, so this is INVALID even though nothing follows.
# Wire: 96 01 (seq start id 18) 2a (element id 5, fixlen) 0a (len 1, string) <EOF>
echo "==> over-index + truncation must be INVALID, not INCOMPLETE (generator#267)"
printf '\226\001\052\012' > "$WORK/overindex_trunc.bin"
ERR=$( (cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/overindex_trunc.bin" 2>&1 >/dev/null) || true )
echo "$ERR" | grep -q 'invalid message' \
    || { echo "FAIL: over-index(5>=5)+truncated must be INVALID, not INCOMPLETE; got: $ERR"; exit 1; }
# Precision control: an IN-RANGE element id truncated at the same offset is a
# clean truncation and MUST stay INCOMPLETE -- the bound must not turn every
# short element into INVALID.
printf '\226\001\042\012' > "$WORK/inindex_trunc.bin"
ERR=$( (cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/inindex_trunc.bin" 2>&1 >/dev/null) || true )
echo "$ERR" | grep -q 'incomplete message' \
    || { echo "FAIL: in-range(4<5)+truncated must stay INCOMPLETE; got: $ERR"; exit 1; }
echo "==> over-index reject OK"

# The same ordering one level down, at the ELEMENT (generator#267 residue,
# Crucible F-0043 width_elem_trunc). someuintarray (id 15) declares u32 elements;
# an element carrying 2^32 is outside that width, which S7.1 makes INVALID, and it
# is established by its own bytes -- so S5.2 keeps the verdict INVALID however
# little of the array follows. The `for _, _x := range v` scan cannot fire for an
# array that never assembles, so the bound is also declared to the corelib as
# sofab.ElemBoundVisitor, which applies it while the elements go past.
# Wire: 7b (id 15 unsigned-array) 04 (count 4) 80 80 80 80 10 (2^32) <EOF>.
echo "==> over-width element + truncation must be INVALID (generator#267)"
printf '\173\004\200\200\200\200\020' > "$WORK/overwidth_trunc.bin"
ERR=$( (cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/overwidth_trunc.bin" 2>&1 >/dev/null) || true )
echo "$ERR" | grep -q 'invalid message' \
    || { echo "FAIL: over-width element + truncated must be INVALID; got: $ERR"; exit 1; }
# Precision control: an IN-RANGE element cut at the same offset decides nothing,
# so the truncation IS the verdict.
printf '\173\004\001' > "$WORK/inwidth_trunc.bin"
ERR=$( (cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/inwidth_trunc.bin" 2>&1 >/dev/null) || true )
echo "$ERR" | grep -q 'incomplete message' \
    || { echo "FAIL: in-range element + truncated must stay INCOMPLETE; got: $ERR"; exit 1; }
echo "==> element-width/truncation ordering OK"

# Over-maxlen scalar blob (generator Option B / MESSAGE_SPEC S7.1): someblob (id 12)
# declares maxlen: 16. A wire byte length above the schema maxlen is malformed input,
# INVALID for every target, never truncated. Wire:
#   62      blob, field id 12 ((12<<3)|2)
#   8b 01   fixlen word (varint): byte length 17, blob subtype 3 ((17<<3)|3)
#   01 x17  the 17-byte payload
# The control is a 16-byte blob (== maxlen), which still decodes.
echo "==> over-maxlen string/blob must reject (Option B, S7.1)"
printf '\142\213\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001' > "$WORK/overmaxlen.bin"
printf '\142\203\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001' > "$WORK/overmaxlen_control.bin"
if (cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/overmaxlen.bin" >/dev/null 2>&1); then
    echo "FAIL: over-maxlen blob (17 > maxlen 16) must be INVALID"; exit 1
fi
(cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/overmaxlen_control.bin" >/dev/null) || { echo "FAIL: control (16 == maxlen) must decode"; exit 1; }
echo "==> over-maxlen reject OK"

# Over-maxlen AND truncated: INVALID dominates INCOMPLETE (generator#216 / F-0032,
# MESSAGE_SPEC S5.2), the string/blob analogue of the over-count ordering above.
# someblob (id 12) declares maxlen 16; a length word of 17 (> 16) followed by only
# 1 payload byte then EOF is BOTH schema-invalid and truncated. The over-maxlen is
# decided at the length word (sofab.HeaderVisitor.FixlenHeader, before take() can
# report the payload short), so it MUST be INVALID, not INCOMPLETE.
# Wire: 62 (blob id 12) 8b 01 (fixlen word: len 17, blob subtype) 01 (1 of 17) <EOF>.
echo "==> over-maxlen + truncation must be INVALID, not INCOMPLETE (generator#216)"
printf '\142\213\001\001' > "$WORK/overmaxlen_trunc.bin"
ERR=$( (cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/overmaxlen_trunc.bin" 2>&1 >/dev/null) || true )
echo "$ERR" | grep -q 'invalid message' || { echo "FAIL: over-maxlen(17>16)+truncated must be INVALID (invalid message); got: $ERR"; exit 1; }
# Precision control: an IN-BOUND length (16 == maxlen) that is genuinely truncated
# (1 of 16 payload bytes then EOF) is a clean truncation and MUST stay INCOMPLETE.
printf '\142\203\001\001' > "$WORK/inmaxlen_trunc.bin"
ERR=$( (cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/inmaxlen_trunc.bin" 2>&1 >/dev/null) || true )
echo "$ERR" | grep -q 'incomplete message' || { echo "FAIL: in-bound(16==16)+truncated must be INCOMPLETE; got: $ERR"; exit 1; }
echo "==> over-maxlen/truncation ordering OK"

# Contradictory wire type (MESSAGE_SPEC S7.3, generator#174): a field whose header
# wire type is not the one its declared type maps to -- for fixlen, including the
# subtype -- is SKIPPED, exactly like an unknown id. someu8 (id 0) is declared u8
# (unsigned wire type) and keeps its schema default 7. Wire: 01 = id 0 with wire
# type SIGNED (1), then the zig-zag varint 06 (= 3). Control: 00 09 is the same id
# with the correct unsigned wire type and must decode to 9.
echo "==> contradictory wire type must skip (MESSAGE_SPEC S7.3, generator#174)"
printf '\001\006' > "$WORK/wiremismatch.bin"
printf '\000\011' > "$WORK/wiremismatch_control.bin"
OUT=$(cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/wiremismatch.bin") \
    || { echo "FAIL: mismatched wire type must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"someu8":7' || { echo "FAIL: skipped field must keep its default 7; got: $OUT"; exit 1; }
OUT=$(cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/wiremismatch_control.bin") \
    || { echo "FAIL: control (correct wire type) must decode"; exit 1; }
echo "$OUT" | grep -q '"someu8":9' || { echo "FAIL: control must decode to 9; got: $OUT"; exit 1; }
echo "==> wire-type skip OK"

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
OUT=$(cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/reopen_struct.bin") \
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
OUT=$(cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/reopen_array.bin") \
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
OUT=$(cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/fixsubtype.bin") \
    || { echo "FAIL: mismatched fixlen subtype must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"somefp64":3.14159265358979' || { echo "FAIL: skipped fixlen field must keep its default 3.141592653589793; got: $OUT"; exit 1; }
OUT=$(cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/fixsubtype_control.bin") \
    || { echo "FAIL: control (correct fp64 subtype) must decode"; exit 1; }
echo "$OUT" | grep -q '"somefp64":2.5' || { echo "FAIL: control must decode to 2.5; got: $OUT"; exit 1; }
echo "==> fixlen subtype skip OK"

# Fixlen subtype mismatch AT A BOUNDED FIELD (generator#224, MESSAGE_SPEC S7.3):
# FixlenHeader fires for ANY fixlen subtype at a field id, so a maxlen guard that
# compares length alone measures a CONTRADICTING value against this field's bound
# and rejects it, where S7.3 requires it be skipped. The guard must be gated on the
# declared subtype. someblob (id 12) declares maxlen 16: a 17-byte STRING at that id
# is a subtype mismatch (skip -> someblob keeps its "Hello" default), while a
# 17-byte BLOB there is the genuine over-maxlen INVALID (asserted above).
# Wire: 62 (id 12 fixlen) 8a 01 (fixlen word: len 17, subtype STRING) + 17 bytes.
echo "==> over-bound fixlen at a MISMATCHED subtype must skip (S7.3, generator#224)"
printf '\142\212\001aaaaaaaaaaaaaaaaa' > "$WORK/fixsub_bounded.bin"
OUT=$(cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/fixsub_bounded.bin") \
    || { echo "FAIL: 17-byte string at a maxlen-16 BLOB id must skip, not be measured against maxlen"; exit 1; }
echo "$OUT" | grep -q '"someblob":"SGVsbG8="' || { echo "FAIL: skipped fixlen field must keep its default; got: $OUT"; exit 1; }

# The reported shape: a fixlen FP value whose fixed width exceeds a small maxlen.
# Needs maxlen < 8, which the example has no field for, so use a dedicated schema.
# It also pins the HeaderVisitor method set: sofab.HeaderVisitor declares BOTH
# ArrayBegin and FixlenHeader and the cursor reaches them through ONE type
# assertion, so this maxlen-only message (no counted array) must still implement
# both -- emitting only FixlenHeader leaves the assertion failing and silently
# disables every header reject, which the truncation controls below would miss.
cat > "$WORK/fixsub.yaml" <<'YAML'
version: 1
messages:
  probe: { payload: { s: { id: 2, type: string, maxlen: 32 }, b: { id: 3, type: blob, maxlen: 4 } } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/fixsub.yaml" --out "$WORK/fixsub" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/fixsub/go.mod"
( cd "$WORK/fixsub" && GOFLAGS=-mod=mod go mod tidy >/dev/null 2>&1 && go build ./... )
fixsub_decode() { (cd "$WORK/fixsub" && GOFLAGS=-mod=mod go run ./harness decode probe) }
# fp64 1.5 (8 bytes > maxlen 4) at the blob id 3 -> subtype mismatch -> skip.
# Wire: 1a (id 3 fixlen) 41 (len 8, subtype FP64) + 8 payload bytes.
OUT=$(printf '\032\101\000\000\000\000\000\000\370\077' | fixsub_decode) \
    || { echo "FAIL: fp64 at a maxlen-4 blob id must skip (generator#224)"; exit 1; }
echo "$OUT" | grep -q '"b":null' || { echo "FAIL: skipped fp64 must leave b at its default; got: $OUT"; exit 1; }
# fp32 1.5 (4 bytes, within the bound) at the same id: also a mismatch, also skipped.
OUT=$(printf '\032\040\000\000\300\077' | fixsub_decode) \
    || { echo "FAIL: fp32 at a maxlen-4 blob id must skip"; exit 1; }
echo "$OUT" | grep -q '"b":null' || { echo "FAIL: skipped fp32 must leave b at its default; got: $OUT"; exit 1; }
# Precision controls: the bound still bites on the MATCHING subtype, and still
# dominates truncation (generator#216) -- the gate must not disarm either.
printf '\032\043\001\002\003\004' | fixsub_decode >/dev/null \
    || { echo "FAIL: 4-byte blob (== maxlen 4) must decode"; exit 1; }
if printf '\032\053\001\002\003\004\005' | fixsub_decode >/dev/null 2>&1; then
    echo "FAIL: 5-byte blob (> maxlen 4) must be INVALID"; exit 1
fi
ERR=$( (printf '\032\053\001' | fixsub_decode 2>&1 >/dev/null) || true )
echo "$ERR" | grep -q 'invalid message' || { echo "FAIL: over-maxlen(5>4)+truncated must be INVALID; got: $ERR"; exit 1; }
ERR=$( (printf '\032\043\001' | fixsub_decode 2>&1 >/dev/null) || true )
echo "$ERR" | grep -q 'incomplete message' || { echo "FAIL: in-bound(4==4)+truncated must be INCOMPLETE; got: $ERR"; exit 1; }
echo "==> bounded-field subtype gate OK"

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
OUT=$(cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/skipped_occ_array.bin") \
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
OUT=$(cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./harness decode myfirstmessage < "$WORK/skipped_occ_struct.bin") \
    || { echo "FAIL: mis-typed later occurrence must decode, not error"; exit 1; }
echo "$OUT" | grep -q '"nestedstring":"x"' || { echo "FAIL: skipped occurrence must not clear the struct (nestedstring \"x\" lost); got: $OUT"; exit 1; }
echo "==> skipped occurrence keeps struct OK"

# These local cap legs are NOT made redundant by the shared check_refusal_category.py
# run further down: they also cover over-cap-then-EOF precedence, a skipped field
# never being capped, the same bytes under a looser cap, and the allocation budget.
echo "==> receiver-side decode limits (generator#102)"
cat > "$WORK/dyn102.yaml" <<'YAML'
version: 1
messages:
  dyn: { payload: { a: { id: 0, type: array, items: { type: u64 } } } }
YAML
cat > "$WORK/cfg-limits.yaml" <<YAML
generic: { emit: project, max_dyn_array_count: 4 }
targets: { go: { package: message, module_path: example.com/gen, go_version: "1.21" } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-limits.yaml" --lang go --in "$WORK/dyn102.yaml" --out "$WORK/lim102" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/lim102/go.mod"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/dyn102.yaml" --out "$WORK/nolim102" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/nolim102/go.mod"
printf '\003\005\001\002\003\004\005' > "$WORK/over102.bin"   # id0 array, count 5 > cap 4
printf '\003\004\001\002\003\004' > "$WORK/in102.bin"         # count 4 == cap
if (cd "$WORK/lim102" && GOFLAGS=-mod=mod go run ./harness decode dyn < "$WORK/over102.bin" >/dev/null 2>&1); then
    echo "FAIL: over-cap dynamic array (count 5 > max_dyn_array_count 4) must fail (ErrLimitExceeded)"; exit 1
fi
(cd "$WORK/lim102" && GOFLAGS=-mod=mod go run ./harness decode dyn < "$WORK/in102.bin" >/dev/null) || { echo "FAIL: in-cap dynamic array must decode"; exit 1; }
(cd "$WORK/nolim102" && GOFLAGS=-mod=mod go run ./harness decode dyn < "$WORK/over102.bin" >/dev/null) || { echo "FAIL: under the target default the same bytes must decode"; exit 1; }
echo "==> decode limits OK (over-cap rejected, in-cap + target-default accepted)"

# An over-cap count followed by END OF INPUT is LimitExceeded, not INCOMPLETE.
# The cap is decided at the count/length header (CORELIB_PLAN §6.2.1 "Enforcement
# point") and the rejection is terminal (§6.3): the header has arrived, the
# verdict is in, and no continuation can lift it -- so INCOMPLETE would both lose
# the category and invite the caller to feed bytes that cannot help. Go already
# answers this correctly because its visitor callback returns an error and aborts
# the feed on the spot; the case is pinned here as the family reference, since
# the ports whose callback is infallible have to CHOOSE the order and two of them
# had chosen the truncation.
echo "==> over-cap + truncation must be LimitExceeded, not INCOMPLETE (§6.2.1/§6.3)"
printf '\003\005\001\002' > "$WORK/over102trunc.bin"   # count 5 > cap 4, then EOF
printf '\003\004\001\002' > "$WORK/in102trunc.bin"     # count 4 == cap, then EOF
ERR=$( (cd "$WORK/lim102" && GOFLAGS=-mod=mod go run ./harness decode dyn < "$WORK/over102trunc.bin" >/dev/null) 2>&1 || true )
echo "$ERR" | grep -q 'decode limit exceeded' \
    || { echo "FAIL: over-cap(5>4)+truncated must be LimitExceeded, not INCOMPLETE; got: $ERR"; exit 1; }
# Precision control: an IN-cap count genuinely truncated is a clean truncation
# and MUST stay INCOMPLETE -- the cap must not turn every short message into a
# policy rejection.
ERR=$( (cd "$WORK/lim102" && GOFLAGS=-mod=mod go run ./harness decode dyn < "$WORK/in102trunc.bin" >/dev/null) 2>&1 || true )
echo "$ERR" | grep -q 'incomplete message' \
    || { echo "FAIL: in-cap(4==4)+truncated must stay INCOMPLETE; got: $ERR"; exit 1; }
echo "==> over-cap/truncation ordering OK"

# CORELIB_PLAN S6.2.1, the two rules a decoder-wide cap could not honour. Both
# are end-to-end assertions on generated code, because the generator's own unit
# tests can only see the emitted substrings and neither of these is a substring.
echo "==> a cap must not reach a schema-bounded field, nor a skipped one (S6.2.1)"
cat > "$WORK/excl.yaml" <<'YAML'
version: 1
messages:
  dyn:
    payload:
      a: { id: 0, type: array, items: { type: u64 } }
      b: { id: 1, type: array, maxcount: 100000, items: { type: i32 } }
      w: { id: 2, type: array, items: { type: string } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-limits.yaml" --lang go --in "$WORK/excl.yaml" --out "$WORK/excl" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/excl/go.mod"
# b (id 1, signed array, count 6) is bounded by its own `maxcount: 100000` and the
# cap of 4 must not touch it. Under the raise this decoded only because the cap
# had been lifted to 100000 for EVERY field, `a` included.
printf '\014\006\002\002\002\002\002\002' > "$WORK/bounded6.bin"
(cd "$WORK/excl" && GOFLAGS=-mod=mod go run ./harness decode dyn < "$WORK/bounded6.bin" >/dev/null) \
    || { echo "FAIL: a schema-bounded array must not be judged against the receiver cap"; exit 1; }
# ...while the unbounded sibling at the same cap still rejects at 6.
printf '\003\006\001\001\001\001\001\001' > "$WORK/unbounded6.bin"
if (cd "$WORK/excl" && GOFLAGS=-mod=mod go run ./harness decode dyn < "$WORK/unbounded6.bin" >/dev/null 2>&1); then
    echo "FAIL: the unbounded sibling must still be capped at 4"; exit 1
fi
# A field the visitor SKIPS is never capped (S6.2.1: it allocates nothing).
# id 9 is declared nowhere, so an over-cap array there must stay COMPLETE --
# this is generator#410, which the decoder-wide cap got wrong by construction.
printf '\113\005\001\001\001\001\001' > "$WORK/skipcap.bin"
(cd "$WORK/lim102" && GOFLAGS=-mod=mod go run ./harness decode dyn < "$WORK/skipcap.bin" >/dev/null) \
    || { echo "FAIL: an over-cap array at an UNDECLARED id must be skipped, not capped"; exit 1; }
# ...and neither is the OTHER S7.3 skip shape, which the unknown id above does
# not reach: id 0 IS declared, but as array<u64> -- UNSIGNED. A SIGNED array
# header (wire type 4) there was never this field's value, so it is skipped, and
# its count is measured against neither the schema bound nor the cap
# (MESSAGE_SPEC S7.3, CORELIB_PLAN S6.2.1, generator#410). What pins it is the
# kind gate arrayBeginBody emits AHEAD of the cap; with the cap in front, these
# five elements answer ErrLimitExceeded instead of decoding.
printf '\004\005\000\000\000\000\000' > "$WORK/mistypedcap.bin"
(cd "$WORK/lim102" && GOFLAGS=-mod=mod go run ./harness decode dyn < "$WORK/mistypedcap.bin" >/dev/null) \
    || { echo "FAIL: an over-cap array whose wire KIND contradicts the declaration must be skipped, not capped"; exit 1; }
# The same rule one level down, on the path where the cap is NOT compared by
# generated code: a wrapper array hands its elements to a corelib collector and
# the receiver cap travels as sofab.NewStringSeq's Caps argument, so corelib-go
# is what has to run the S7.3 element test ahead of the index compare. `w` (id 2)
# is a count-less string array, so its ELEMENT INDEX is its length and takes
# max_dyn_array_count (4).
# Wire: 16 seq_begin(id 2) | 2a element id 5 | 0b fixlen_word (len 1, subtype
# BLOB, contradicting the declared `string`) | 'x' | 07 end.
printf '\026\052\013\170\007' > "$WORK/wrapmistyped.bin"
(cd "$WORK/excl" && GOFLAGS=-mod=mod go run ./harness decode dyn < "$WORK/wrapmistyped.bin" >/dev/null) \
    || { echo "FAIL: a mis-subtyped wrapper element above the index cap must be skipped, not capped"; exit 1; }
# ...told apart from the very same element as a STRING, which this scope DOES
# read and which the index cap therefore does bound.
printf '\026\052\012\170\007' > "$WORK/wrapovercap.bin"
if (cd "$WORK/excl" && GOFLAGS=-mod=mod go run ./harness decode dyn < "$WORK/wrapovercap.bin" >/dev/null 2>&1); then
    echo "FAIL: a string element at index 5 must still exceed max_dyn_array_count 4"; exit 1
fi
echo "==> cap exclusivity OK (bounded sibling decodes; unknown id, mis-typed kind and mis-subtyped wrapper element all skipped)"

# The ENFORCEMENT POINT, pinned end-to-end (CORELIB_PLAN S6.2.1: a limit "MUST be
# enforced at the count/length header -- before the allocation it is meant to
# prevent -- for the same reason INVALID is decided there"), and the strict UTF-8
# table, both read from the shared vector file (generator#651).
#
# This is what keeps the scalar cap in the generated FixlenBegin arm rather than
# on the one corelib call further down the path, sofab.PayloadAcc.Take. Take is
# reached from the PAYLOAD callback: for a message that ends right after an
# over-cap length word it is never called at all, so the same bytes would answer
# INCOMPLETE instead of LimitExceeded and nothing would have been rejected until
# after the payload was buffered. A guard that moves there looks identical in
# review -- hence a byte-level probe rather than a codegen assertion.
#
# header_limits and header_limits_nested hold the bytes: a declared length or count
# and then end of input, at the top level and inside open sequences, each with an
# in-cap control that must stay INCOMPLETE, and header_string_amplification claims
# a 1 GiB string in six bytes. The invalid_utf8 rows go in the same project: Go strings are byte containers, so the
# encode half runs too, with the \xNN spelling because encoding/json cannot carry
# bytes that are not UTF-8.
echo "==> header ceilings and invalid UTF-8, from the shared vector tables (generator#651)"
TABLES="$CORELIB/assets/test_vectors.json"
tables_schema "$TABLES" "$WORK/tables.yaml"
cat > "$WORK/cfg-tables.yaml" <<YAML
generic: $TABLES_GENERIC
targets: { go: { package: message, module_path: example.com/gen, go_version: "1.21" } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-tables.yaml" --lang go --in "$WORK/tables.yaml" --out "$WORK/tables" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/tables/go.mod"
( cd "$WORK/tables" && GOFLAGS=-mod=mod go mod tidy >/dev/null 2>&1 && go build -o "$WORK/tables.bin" ./harness )
for surface in decode streamdecode; do
    MARK=""
    [ "$surface" = streamdecode ] && MARK="--marker finish --invalid-name InvalidMessage --limit-name LimitExceeded"
    python3 "$ROOT/tests/conformance/lib/check_header_limits.py" "$TABLES" "go" \
        --verb "$surface" --limit-pattern 'limit exceeded' --invalid-pattern 'invalid message' $MARK \
        -- "$WORK/tables.bin"
    python3 "$ROOT/tests/conformance/lib/check_invalid_utf8.py" "$TABLES" "go" \
        --verb "$surface" --limit-pattern 'limit exceeded' --invalid-pattern 'invalid message' \
        --encode --encode-spelling escape --refusal-pattern 'invalid' \
        -- "$WORK/tables.bin"
done
echo "==> header enforcement point OK"

# A native matrix ROW's own element count. The outer `maxcount:` bounds the row ID;
# the row's count header was bounded by nothing generated code passed on -- it
# rode on the decoder-wide cap, and with that gone the row bound has to travel to
# the collector as its own sofab.Bounds, with the array cap behind it.
echo "==> a matrix row's element count is bounded (MESSAGE_SPEC S7.1)"
cat > "$WORK/mat.yaml" <<'YAML'
version: 1
messages:
  mat:
    payload:
      m: { id: 0, type: array, maxcount: 2, items: { type: array, maxcount: 2, items: { type: u32 } } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/mat.yaml" --out "$WORK/mat" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/mat/go.mod"
printf '\006\003\002\001\002\007' > "$WORK/row_ok.bin"    # row 0: 2 elements == count 2
printf '\006\003\003\001\002\003\007' > "$WORK/row_over.bin" # row 0: 3 elements > count 2
(cd "$WORK/mat" && GOFLAGS=-mod=mod go run ./harness decode mat < "$WORK/row_ok.bin" >/dev/null) \
    || { echo "FAIL: an at-count matrix row must decode"; exit 1; }
if (cd "$WORK/mat" && GOFLAGS=-mod=mod go run ./harness decode mat < "$WORK/row_over.bin" >/dev/null 2>&1); then
    echo "FAIL: a matrix row over its schema count must be INVALID"; exit 1
fi
echo "==> matrix row count OK"

# The WRAPPER-array half of S6.2.1 (generator#402 item 3), and the only
# measurement that settles it: a nine-byte message must not be able to allocate.
#
# A wrapper array carries no count header -- its length is *highest present id +
# 1* (MESSAGE_SPEC S5.1) -- so the element INDEX is the array's length, and one
# element at a large id forces an arbitrarily large allocation out of nothing.
# S6.2.1 names the index for that reason and puts the check "before the container
# it indexes into is extended". Against the generator and corelib-go this branch
# replaces, the four images below decoded to COMPLETE while allocating 172 MB,
# 41 MB and 250 MB.
#
# The verdict alone would not prove it, so the probe reads runtime.MemStats
# around each decode and asserts the allocation NEVER HAPPENED: a cap that
# rejects after the container was grown has prevented nothing. It also pins the
# two things the cap must NOT do -- reach a schema-bounded array (its own `maxcount:`
# governs, ErrInvalidMsg) and reject anything under the cap.
echo "==> a wrapper array's element index is capped, and nothing is allocated (generator#402)"
cat > "$WORK/dyn402.yaml" <<'YAML'
version: 1
messages:
  dyn:
    payload:
      w: { id: 0, type: array, items: { type: string } }
      p: { id: 1, type: array, items: { type: struct, fields: { x: { id: 0, type: i32 } } } }
      n: { id: 2, type: array, items: { type: array, items: { type: string } } }
      b: { id: 3, type: array, maxcount: 4, items: { type: string } }
YAML
cat > "$WORK/cfg-402.yaml" <<'YAML'
generic: { emit: project, max_dyn_array_count: 64, max_dyn_string_len: 32, max_dyn_blob_len: 32 }
targets: { go: { package: message, module_path: example.com/gen, go_version: "1.21" } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-402.yaml" --lang go --in "$WORK/dyn402.yaml" --out "$WORK/lim402" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/lim402/go.mod"
mkdir -p "$WORK/lim402/probe"
cat > "$WORK/lim402/probe/main.go" <<'GO'
package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	message "example.com/gen/message"
	sofab "github.com/sofa-buffers/corelib-go"
)

func varint(out []byte, v uint64) []byte {
	for v >= 0x80 {
		out = append(out, byte(v&0x7f)|0x80)
		v >>= 7
	}
	return append(out, byte(v))
}

// hdr: (id << 3) | wire. Wire 2 = Fixlen, 6 = SequenceStart, 7 = SequenceEnd
// (MESSAGE_SPEC S4.3, S4.9).
func hdr(out []byte, id, wire uint64) []byte { return varint(out, (id<<3)|wire) }

// Four orders of magnitude below the wire-sized allocation: what is being
// excluded is the container, not every byte the decode touches.
const budget = 1 << 16

var failures int

func verdict(err error) string {
	switch {
	case err == nil:
		return "Complete"
	case errors.Is(err, sofab.ErrLimitExceeded):
		return "LimitExceeded"
	case errors.Is(err, sofab.ErrInvalidMsg):
		return "Invalid"
	case errors.Is(err, sofab.ErrIncomplete):
		return "Incomplete"
	case errors.Is(err, sofab.ErrArgument):
		return "InvalidArgument"
	}
	return err.Error()
}

func run(what string, wire []byte, want string) {
	m := message.Dyn__New()
	_ = sofab.AcceptBytes(wire, m) // warm, so the measured decode counts wire-driven growth

	var before, after runtime.MemStats
	m = message.Dyn__New()
	runtime.GC()
	runtime.ReadMemStats(&before)
	err := sofab.AcceptBytes(wire, m)
	runtime.ReadMemStats(&after)
	used := after.TotalAlloc - before.TotalAlloc
	got := verdict(err)
	fmt.Printf("    %-34s verdict=%-15s allocated=%d bytes\n", what, got, used)
	if got != want {
		fmt.Printf("FAIL: %s: expected %s, got %s\n", what, want, got)
		failures++
	}
	if used > budget {
		fmt.Printf("FAIL: %s: allocated %d bytes -- the allocation the cap exists to prevent HAPPENED\n", what, used)
		failures++
	}
}

func main() {
	const big = 2000000 // ~64 MB of string headers, asked for in nine bytes

	var w []byte // array<string>, schema-unbounded
	w = hdr(w, 0, 6)
	w = hdr(w, big, 2)
	w = varint(w, (1<<3)|2) // fixlen word: 1 byte, subtype String
	w = append(w, 'A')
	w = hdr(w, 0, 7)
	fmt.Printf("    attack message: %d bytes, one element at index %d\n", len(w), big)
	run("array<string> over-index", w, "LimitExceeded")

	var p []byte // array<struct>
	p = hdr(p, 1, 6)
	p = hdr(p, big, 6)
	p = hdr(p, 0, 7)
	p = hdr(p, 0, 7)
	run("array<struct> over-index", p, "LimitExceeded")

	var n []byte // array<array<string>>
	n = hdr(n, 2, 6)
	n = hdr(n, big, 6)
	n = hdr(n, 0, 7)
	n = hdr(n, 0, 7)
	run("array<array<string>> over-index", n, "LimitExceeded")

	// The schema bounds this one, so the cap must not touch it: `maxcount: 4`
	// governs and an over-index element is INVALID (MESSAGE_SPEC S7.1).
	var b []byte
	b = hdr(b, 3, 6)
	b = hdr(b, big, 2)
	b = varint(b, (1<<3)|2)
	b = append(b, 'A')
	b = hdr(b, 0, 7)
	run("bounded array<string> over-index", b, "Invalid")

	// The element LENGTH cap, the collector's second axis: one element longer
	// than max_dyn_string_len, at a perfectly ordinary index.
	var l []byte
	l = hdr(l, 0, 6)
	l = hdr(l, 0, 2)
	l = varint(l, (64<<3)|2)
	for i := 0; i < 64; i++ {
		l = append(l, 'A')
	}
	l = hdr(l, 0, 7)
	run("array<string> over-long element", l, "LimitExceeded")

	// The control: a sparse array under the caps decodes intact, at its wire
	// length -- highest present id + 1 -- and a cap never truncates.
	var ok []byte
	ok = hdr(ok, 0, 6)
	ok = hdr(ok, 3, 2)
	ok = varint(ok, (2<<3)|2)
	ok = append(ok, 'h', 'i')
	ok = hdr(ok, 0, 7)
	good, err := message.Dyn__Decode(ok)
	if err != nil || len(good.W) != 4 || good.W[3] != "hi" {
		fmt.Printf("FAIL: an in-cap sparse wrapper array must decode intact: %v\n", err)
		failures++
	} else {
		fmt.Printf("    %-34s verdict=Complete        len=%d, last=%q\n", "in-cap control", len(good.W), good.W[3])
	}

	if failures > 0 {
		os.Exit(1)
	}
}
GO
(cd "$WORK/lim402" && GOFLAGS=-mod=mod go run ./probe) \
    || { echo "FAIL: wrapper-array receiver caps (generator#402, S6.2.1)"; exit 1; }
echo "==> wrapper index + element caps OK (rejected before the allocation, bounded array untouched)"

# Declared integer width is a VALIDITY bound (MESSAGE_SPEC S7.1 + documentation#32,
# generator#266, Crucible F-0033 / codegen defect G-0026). A value outside the
# declared width is INVALID: it MUST NOT be masked to the width and MUST NOT be
# kept. The example schema has no narrow-int field at a known id, so probe with a
# dedicated one.
#
# Wire: id 0 unsigned -> header 0x00, then the varint.
#   ff 7f    = 16383   (the reported reproducer)
#   80 02    = 256     (one past a u8)
#   ff 01    = 255     (the in-range control: must decode AND round-trip)
#   f0 a2 04 = 70000   (one field up, at the u16)
cat > "$WORK/width.yaml" <<'YAML'
version: 1
messages:
  probe: { payload: { a: { id: 0, type: u8 }, b: { id: 1, type: u16 }, c: { id: 2, type: u64 } } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/width.yaml" --out "$WORK/width" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/width/go.mod"
( cd "$WORK/width" && GOFLAGS=-mod=mod go mod tidy >/dev/null 2>&1 && go build ./... )
width_decode() { (cd "$WORK/width" && GOFLAGS=-mod=mod go run ./harness decode probe) }

echo "==> over-width scalar must be INVALID (S7.1, generator#266)"
if printf '\000\377\177' | width_decode >/dev/null 2>&1; then
    echo "FAIL: 16383 into a u8 must be INVALID, not masked to 255 and not kept"; exit 1
fi
if printf '\000\200\002' | width_decode >/dev/null 2>&1; then
    echo "FAIL: 256 into a u8 must be INVALID"; exit 1
fi
if printf '\010\360\242\004' | width_decode >/dev/null 2>&1; then
    echo "FAIL: 70000 into a u16 must be INVALID"; exit 1
fi
# The in-range control still decodes, keeps its exact value, and round-trips: the
# guard must reject only what is genuinely out of range.
OUT=$(printf '\000\377\001' | width_decode) || { echo "FAIL: in-range control 255 must decode"; exit 1; }
echo "$OUT" | grep -q '"a":255' || { echo "FAIL: control must keep 255 exactly; got: $OUT"; exit 1; }
# A u64 destination has no narrower bound: the same large value is simply valid.
OUT=$(printf '\020\377\377\377\377\377\377\377\377\377\001' | width_decode) \
    || { echo "FAIL: a u64 field must accept the full 64-bit range"; exit 1; }
echo "$OUT" | grep -q '"c":18446744073709551615' || { echo "FAIL: u64 max must survive; got: $OUT"; exit 1; }
echo "==> declared-width reject OK"

# An `enum` and a `bitfield` are bound by the WIDTH their declaration implies
# (MESSAGE_SPEC S1, generator#516): for the enum the smallest SIGNED type holding
# every declared constant, for the bitfield the smallest UNSIGNED type holding
# its highest declared `pos`. A value INSIDE that width is valid even when the
# schema names no constant for it and even when it carries an undeclared bit;
# only a value outside it is INVALID. The shared driver prints its own schema and
# forges its own bytes, and probes ALL SIX positions with GAPPED definitions, so
# both of those accepting values are really exercised -- and both width EDGES,
# which is what separates a real width check from one taken from the constants'
# hull.
#
# Go stored every one of the twelve through a narrowing conversion with no check
# at all before #516: 1000 into an int8-backed enum came back -24 and 256 into a
# byte-backed bitfield came back 0, verdict nil either way (generator#513). The
# matrix rows are included: their elements never reach the generated visitor, so
# the width travels to sofab.*MatrixSeq as its element bound -- which it can
# carry, an interval being exactly what that hook takes.
echo "==> enum/bitfield: the declared width is the bound (S1, generator#516)"
{ echo "version: 1"; echo "messages:"; } > "$WORK/closed.yaml"
python3 "$ROOT/tests/conformance/lib/check_declared_width_kinds.py" --emit-schema >> "$WORK/closed.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/closed.yaml" --out "$WORK/closed" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/closed/go.mod"
( cd "$WORK/closed" && GOFLAGS=-mod=mod go mod tidy >/dev/null 2>&1 && go build ./... )
python3 "$ROOT/tests/conformance/lib/check_declared_width_kinds.py" "go" \
    --cwd "$WORK/closed" --invalid-pattern 'invalid message' \
    --stream-verb streamdecode -- go run ./harness

# A receiver cap answers LimitExceeded, a schema bound answers InvalidMessage
# (CORELIB_PLAN S6.3, generator#416, #648), on both decode surfaces. One driver
# table over scalar string/blob, count-headed array and wrapper-array shapes; the
# generator#102 legs further up stay because they also cover what the
# table does not (over-cap-then-EOF precedence, a skipped field is never capped,
# the same bytes under a looser cap, the allocation budget).
echo "==> a cap is LimitExceeded, a schema bound is InvalidMessage (S6.3, generator#416)"
{ echo "version: 1"; echo "messages:"; } > "$WORK/refusal.yaml"
python3 "$ROOT/tests/conformance/lib/check_refusal_category.py" --emit-schema >> "$WORK/refusal.yaml"
python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" --emit-schema >> "$WORK/refusal.yaml"
cat > "$WORK/cfg-refusal.yaml" <<YAML
generic: { emit: project, max_dyn_array_count: 4, max_dyn_string_len: 8, max_dyn_blob_len: 8 }
targets: { go: { package: message, module_path: example.com/gen, go_version: "1.21" } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-refusal.yaml" --lang go --in "$WORK/refusal.yaml" --out "$WORK/refusal" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/refusal/go.mod"
( cd "$WORK/refusal" && GOFLAGS=-mod=mod go mod tidy >/dev/null 2>&1 && go build -o "$WORK/refusal.bin" ./harness )
for surface in decode streamdecode pushdecode; do
    python3 "$ROOT/tests/conformance/lib/check_refusal_category.py" "go" \
        --verb "$surface" --blob-base64 --limit-pattern 'limit exceeded' --invalid-pattern 'invalid message' \
        -- "$WORK/refusal.bin"
done

# A refusal is terminal (CORELIB_PLAN S5.2, S6.3): asking the decoder again, here an
# empty Feed, repeats the refusal under the same category and never hands back a
# message. Same capped project as above, the driver's own message.
echo "==> a refusal is terminal: asking again repeats it (generator#647)"
# On both resumable surfaces. The push decoder is the one that can really show
# it: there the REFUSED decoder is the caller's own object, so asking again is
# the same decoder answering, where streamdecode has to replay the message into
# a second decoder the harness builds.
for surface in streamdecode pushdecode; do
    python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" "go" \
        --verb "$surface" --marker finish --invalid-name InvalidMessage --limit-name LimitExceeded \
        -- "$WORK/refusal.bin"
done

# The verdict AND the decoded value must not depend on where the chunks were cut
# (CORELIB_PLAN S5.2/S6.0/S6.4 / S7.2 item 4; generator#312, #648). Every fixture
# built above, malformed and well-formed, is fed through the reader at six chunk
# sizes (1, 2, 3, 5, 16 and the whole message), and each answer must equal the
# unchunked streaming one in verdict and in value. Written as a table rather than
# as one assertion per file because the claim is about the whole set; the driver
# refuses a one-sided table and a missing fixture.
#
# --oneshot also compares the reader-driven decode against the one-shot `decode`
# for each fixture, so a streamdecode that is self-consistently wrong still fails.
echo "==> a chunk boundary must not change the verdict or the value (generator#312, #648)"
( cd "$WORK/proj" && GOFLAGS=-mod=mod go build -o "$WORK/harness.bin" ./harness )
# Both resumable surfaces, not just the reader-driven one: they share the
# corelib's state machine, but the chunk ARRIVES differently -- DecodeFrom cuts
# it out of its own scratch buffer, the push decoder is handed the caller's --
# and only the surface actually driven can show that its own plumbing resumes.
for surface in streamdecode pushdecode; do
python3 "$ROOT/tests/conformance/lib/check_chunk_invariance.py" "Go" \
    --message myfirstmessage --oneshot --expect 15 --chunked-verb "$surface" \
    "$WORK/overcount.bin" "$WORK/control.bin" "$WORK/fp64_at_fp32.bin" \
    "$WORK/fp32_overcount.bin" "$WORK/skipped_bad_utf8.bin" "$WORK/declared_bad_utf8.bin" \
    "$WORK/overcount_trunc.bin" "$WORK/incount_trunc.bin" "$WORK/overindex.bin" \
    "$WORK/overindex_control.bin" "$WORK/overindex_trunc.bin" "$WORK/inindex_trunc.bin" \
    "$WORK/overmaxlen.bin" "$WORK/overmaxlen_control.bin" "$WORK/rt.bin" \
    -- "$WORK/harness.bin"
done

# The BOUNDED encode arm (CORELIB_PLAN §5.1). A schema whose every field carries
# a maxcount/maxlen has a worst case, so Encode allocates exactly MaxSize bytes and
# hands them to the corelib, which never grows or reallocates them. example.yaml
# is unbounded (it exercises the scratch+sink arm), so without this schema the
# bounded arm is never executed at all.
#
# The fill message pins the size from both sides: filling every field to its
# declared bound must encode to exactly MAX_SIZE bytes, so the buffer can be
# neither short (a legal message would not fit) nor slack (RAM paid for nothing).
echo "==> bounded encode buffer is exactly MAX_SIZE (ARCHITECTURE §9.6)"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$ROOT/tests/conformance/lib/maxsize_fill.yaml" --out "$WORK/fill" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/fill/go.mod"
( cd "$WORK/fill" && GOFLAGS=-mod=mod go mod tidy >/dev/null 2>&1 && go build -o harness_bin ./harness )
check_maxsize_constant go "$WORK/fill/message/fill.go" \
    "^const Fill__MaxSize = $SOFAB_MAXSIZE_FILL_BYTES\$"
check_maxsize_fill go "$WORK/fill/harness_bin" encode fill
check_maxsize_fill_decode go "$WORK/fill/harness_bin" decode fill
check_maxsize_fill_decode go/stream "$WORK/fill/harness_bin" streamdecode fill

# ...and the other side of owning the buffer: a value the caller filled PAST its
# own schema bound does not fit, and §5.1 forbids returning partial output as if
# it were complete. So the encode must FAIL and write nothing — the old
# corelib-grown buffer silently emitted an over-bound message that every receiver
# would then reject as INVALID.
echo "==> an over-filled bounded value must be refused, not truncated (§5.1)"
check_maxsize_overfill go "$WORK/fill/harness_bin" encode fill
echo "==> over-fill refusal OK"

# The DECODE side of the same ownership rule (CORELIB_PLAN §6.7 / §6.7.1,
# generator#412): a decoded message must own its bytes, so the buffer it came
# from can be reused, overwritten or freed the moment the call returns.
#
# Nothing above reaches it. Every decode here hands the harness a buffer that
# stays alive and unmodified for the whole run — including the streaming block,
# which compares `streamdecode` against `decode` and would see the same values
# out of an aliased destination. The oracle has to DESTROY the input between
# decode and re-encode, in the same process, holding the decoded object; that is
# what the probe below does, on all three surfaces the generated code offers.
#
# The hazard is not hypothetical: sofab.PayloadAcc.Take hands back the caller's
# own chunk UNCOPIED whenever a whole payload fits it, and says so in its doc.
# Go survives only because the generated blob arm copies out of it.
echo "==> a decoded message owns its bytes (CORELIB_PLAN §6.7, generator#412)"
mkdir -p "$WORK/proj/own"
cat > "$WORK/proj/own/main.go" <<'GO'
// A decoded message OWNS its bytes (CORELIB_PLAN §6.7 / §6.7.1, generator#412).
//
// The oracle is destructive, not comparative: encode a sample, decode it out of
// storage this program controls, DESTROY that storage, then re-encode and diff.
// Comparing two decoders against each other cannot see this — both would read
// the same live buffer.
//
// KNOWN REACH — do not read a pass as "every field is copied":
//
//   - The only GENERATED []byte destination is `Someblob` — one
//     `append([]byte(nil), _b...)` in the whole message package. Elements of
//     `Someblobarray` are filled by the corelib through sofab.NewBlobSeq, so
//     that leg is a corelib regression net rather than a generated-destination
//     one; worth having, and it is what the chunk sweep exercises. A `string`
//     field cannot regress at all — the `string(b)` conversion the generated
//     code performs is a copy the language makes, so a pass says nothing about
//     the string path.
//   - The hazard is real and lives in the corelib: sofab.PayloadAcc.Take returns
//     the caller's first chunk UNCOPIED whenever the whole payload fits it. Go
//     survives because the generated blob arm copies it out.
//   - Native arrays ([]uint32, []float32, ...) are built element by element from
//     decoded scalars and never pass through a payload callback at all.
//
// CHUNK SIZE IS THE AXIS, not the entry point. A payload SPLIT across chunks is
// reassembled into the accumulator and copied out of it whether or not the
// destination wanted a view, so a small-chunk-only feed is structurally unable
// to fail: measured with the generated blob destination broken on purpose,
// chunk 7 passes and chunk 32 fails. Every leg therefore sweeps sizes, ending at
// one that delivers every payload whole.
package main

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"io"
	"os"

	message "example.com/gen/message"
	sofab "github.com/sofa-buffers/corelib-go"
)

var failures int

// chunkSizes ends at a size larger than the whole message: only a chunk at
// least as long as the longest payload reaches the corelib's no-copy branch.
var chunkSizes = []int{1, 7, 16, 32, 64, 4096}

// sample fills every aliasing-capable field kind: string, blob, array<string>,
// array<blob>, a string nested in a struct, a string in a union, a string in a
// union inside a wrapper array, a struct-with-array's own label, and the string
// key of a dynamic wrapper-array row — each of which is a separate generated
// payload arm — plus the native arrays, which are here so the wire carries them,
// not because they can alias.
func sample() *message.Myfirstmessage {
	m := message.Myfirstmessage__New()
	m.Somestring = "héllo wörld payload"
	m.Someblob = []byte{1, 2, 3, 4, 5}
	m.Someuintarray = []uint32{9, 8, 7, 6}
	m.Somefloatarray = []float32{1.5, -2.5, 3.5}
	m.Somestringarray = []string{"a", "bb", "ccc"}
	m.Someblobarray = [][]byte{{9, 9}, {8}}
	m.Somestruct.Nestedstring = "nested payload"
	m.Someunion.SetOption2("union payload")
	m.Somestructwitharray.Label = "struct label"
	var row message.Myfirstmessage_Someunionarray
	row.SetAsstring("union row")
	m.Someunionarray = []message.Myfirstmessage_Someunionarray{row}
	m.Somemap = []message.Myfirstmessage_Somemap{
		{Key: "first key", Value: 1},
		{Key: "second key", Value: 2},
	}
	return m
}

// mustMatch re-encodes and diffs. A re-encode that FAILS is a failure of this
// check too: the encoder validates UTF-8, so a scribbled string destination can
// come back as an error rather than as different bytes.
func mustMatch(what string, want []byte, got *message.Myfirstmessage) {
	re, err := got.Encode()
	if err != nil {
		fmt.Printf("FAIL: %s: re-encoding the decoded message failed: %v\n", what, err)
		failures++
		return
	}
	if !bytes.Equal(want, re) {
		fmt.Printf("FAIL: %s: a decoded field aliased the buffer it was decoded from\n  want %s\n  got  %s\n",
			what, hex.EncodeToString(want), hex.EncodeToString(re))
		fmt.Printf("  Someblob = %x  Somestring = %q\n", got.Someblob, got.Somestring)
		for i, b := range got.Someblobarray {
			fmt.Printf("  Someblobarray[%d] = %x\n", i, b)
		}
		failures++
	}
}

func scribble(b []byte) {
	for i := range b {
		b[i] = 0x41 // printable ASCII: an aliased string must still re-encode,
	} // so the oracle stays a byte diff and never a UTF-8 error
}

// dripReader feeds the io.Reader path `chunk` bytes per Read and scribbles what
// it handed over on the NEXT Read. The buffer belongs to the generated decode
// function, so this is the only way to reach it — and it is structurally one
// chunk short: the final Read's bytes are never scribbled, because no later Read
// happens.
type dripReader struct {
	src   []byte
	pos   int
	prev  []byte
	chunk int
}

func (d *dripReader) Read(p []byte) (int, error) {
	if d.prev != nil {
		scribble(d.prev)
		d.prev = nil
	}
	if d.pos >= len(d.src) {
		return 0, io.EOF
	}
	n := d.chunk
	if n > len(p) {
		n = len(p)
	}
	if n > len(d.src)-d.pos {
		n = len(d.src) - d.pos
	}
	copy(p[:n], d.src[d.pos:d.pos+n])
	d.pos += n
	d.prev = p[:n]
	return n, nil
}

func main() {
	want, err := sample().Encode()
	if err != nil {
		fmt.Println("encode:", err)
		os.Exit(2)
	}

	// 1. One-shot, out of a MUTABLE copy. §6.7.1 gives this path no exemption:
	// `data` may be reused the moment the call returns.
	wire := append([]byte(nil), want...)
	got, err := message.Myfirstmessage__Decode(wire)
	if err != nil {
		fmt.Println("FAIL: one-shot decode:", err)
		os.Exit(1)
	}
	scribble(wire)
	mustMatch("one-shot Decode", want, got)

	// 2. Streaming Feed, every chunk out of ONE reusable scratch that is
	// scribbled the instant Feed returns (§6.0: the borrow ends there).
	for _, size := range chunkSizes {
		scratch := make([]byte, size)
		out := message.Myfirstmessage__New()
		dec := sofab.NewDecoder(out)
		var last sofab.Outcome
		for i := 0; i < len(want); i += size {
			n := size
			if n > len(want)-i {
				n = len(want) - i
			}
			copy(scratch[:n], want[i:i+n])
			last, err = dec.Feed(scratch[:n])
			if err != nil {
				fmt.Printf("FAIL: streaming Feed(chunk=%d): %v\n", size, err)
				os.Exit(1)
			}
			scribble(scratch)
		}
		if last != sofab.Complete {
			fmt.Printf("FAIL: streaming Feed(chunk=%d) outcome %v, expected Complete\n", size, last)
			failures++
			continue
		}
		mustMatch(fmt.Sprintf("streaming Feed(chunk=%d)", size), want, out)
	}

	// 3. The io.Reader wrapper the generated code ships, driven by a reader that
	// overwrites the buffer it just handed over.
	for _, size := range chunkSizes {
		got3, err := message.Myfirstmessage__DecodeFrom(&dripReader{src: want, chunk: size})
		if err != nil {
			fmt.Printf("FAIL: DecodeFrom(chunk=%d): %v\n", size, err)
			os.Exit(1)
		}
		mustMatch(fmt.Sprintf("DecodeFrom(io.Reader, chunk=%d)", size), want, got3)
	}

	if failures > 0 {
		os.Exit(1)
	}
	fmt.Printf("decoded message owns its bytes: one-shot + %d chunk sizes on both streaming surfaces\n", len(chunkSizes))
}
GO
( cd "$WORK/proj" && GOFLAGS=-mod=mod go run ./own ) \
    || { echo "FAIL: a decoded field aliased the buffer it was decoded from"; exit 1; }
echo "==> decode ownership OK"

echo "==> backend Go tests against the corelib (wire, round trip, ...)"
run_backend_tests generators/golang SOFAB_GO_CORELIB "$CORELIB"

# ...and the decode direction (generator#444): each vector's DENSE bytes fed into
# a message that declares u64 on the anchors and nothing else, so every other
# field on the wire is an unknown id or a MESSAGE_SPEC S7.3 wire-type mismatch
# and must be SKIPPED -- with the anchor behind it still exact.
#
# Run on BOTH decode surfaces. `streamdecode` drips the message in ONE BYTE PER
# Read, so every position inside every skipped payload becomes a suspend/resume
# boundary; that is where a resync bug the single-buffer path hides shows up.
echo "==> shared-vector decode conformance (skip matrix)"
printf 'version: 1\nmessages:\n' > "$WORK/vecskip.yaml"
python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" --emit-schema >> "$WORK/vecskip.yaml"
# The encode-side messages (generator#650), derived from the vector file itself.
python3 "$ROOT/tests/conformance/lib/check_vectors_encode.py" --emit-schema \
    "$CORELIB/assets/test_vectors.json" >> "$WORK/vecskip.yaml"
# The NaN messages, printed by the driver that asserts against them.
python3 "$ROOT/tests/conformance/lib/check_nan.py" --emit-schema >> "$WORK/vecskip.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/vecskip.yaml" --out "$WORK/vecskip-proj" >/dev/null )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/vecskip-proj/go.mod"
( cd "$WORK/vecskip-proj" && GOFLAGS=-mod=mod go mod tidy >/dev/null 2>&1 && GOFLAGS=-mod=mod go build -o "$WORK/vecskip" ./harness )
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" \
        "$CORELIB/assets/test_vectors.json" "Go" --mode "$surface" -- "$WORK/vecskip"
done

# Every NaN goes back out as the canonical one and every other value unchanged
# (CORELIB_PLAN §4.6), for fp32 and fp64: bytes -> object -> bytes, no JSON.
echo "==> NaN round-trip (CORELIB_PLAN §4.6)"
python3 "$ROOT/tests/conformance/lib/check_nan.py" "Go" \
    -- "$WORK/vecskip"

# ...and the VALUES: the same dense bytes into the message the encode driver derives
# from each vector, every decoded field compared with the vector's `fields`
# (generator#651). vecskip above reads u64 only, so this is what asserts a signed,
# float, string, blob, array or sequence value on decode.
echo "==> shared-vector typed decode conformance"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" --typed \
        "$CORELIB/assets/test_vectors.json" "Go" --mode "$surface" -- "$WORK/vecskip"
done

# ...and the encode direction (generator#650): every vector that is not decode-only
# by design, byte for byte against its `serialized_sparse` column.
echo "==> shared-vector encode conformance"
python3 "$ROOT/tests/conformance/lib/check_vectors_encode.py" \
    "$CORELIB/assets/test_vectors.json" "Go" -- "$WORK/vecskip"

echo "==> corpus + realworld: every definition builds"
for def in "$ROOT"/tests/matrix/corpus/defs/*.yaml "$ROOT"/examples/messages/realworld/*.yaml; do
    name=$(basename "$def" .yaml)
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$def" --out "$WORK/corpus/$name" >/dev/null )
    sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/corpus/$name/go.mod"
    ( cd "$WORK/corpus/$name" && GOFLAGS=-mod=mod go build ./... )
    # ...and run: every message of the definition, encoded and decoded on both
    # surfaces (generator#655).
    ( cd "$WORK/corpus/$name" && GOFLAGS=-mod=mod go build -o "$WORK/corpus-$name-harness" ./harness )
    corpus_roundtrip Go go "$def" "$WORK/corpus.tally" -- "$WORK/corpus-$name-harness"
done
echo "==> corpus builds ($(ls "$ROOT"/tests/matrix/corpus/defs/*.yaml | wc -l) definitions + $(ls "$ROOT"/examples/messages/realworld/*.yaml | wc -l) realworld)"
corpus_roundtrip_summary Go "$WORK/corpus.tally"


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
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-limits.yaml" --lang go --in "$WORK/growth.yaml" --out "$WORK/growth" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/growth/go.mod"
( cd "$WORK/growth" && GOFLAGS=-mod=mod go build -o "$WORK/growth-harness" ./harness )
# --cap must equal the max_dyn_array_count the config above generated with:
# the cases' indices are offsets onto it, so a mismatch moves the boundary.
python3 "$ROOT/tests/conformance/lib/check_growth.py" \
    "$CORELIB/assets/test_vectors.json" "Go" --cap 4 \
    -- "$WORK/growth-harness"

# max_message_size (generator#637, ARCHITECTURE §9.6): for an unbounded message the
# key is an imposed ceiling, so it must neither size the encode buffer nor refuse an
# encode. Encoded here at the default ceiling and at an explicit small one, with
# messages more than 4x above each; the budget half is the generate-time refusal.
echo "==> max_message_size: the ceiling never refuses an unbounded message (generator#637)"
mms_schema "$WORK/mms.yaml"
cat > "$WORK/cfg-mms.yaml" <<YAML
generic: { emit: project }
targets: { go: { package: message, module_path: example.com/gen, go_version: "1.21", max_message_size: 64 } }
YAML
for mms in default:cfg.yaml:4096 small:cfg-mms.yaml:64; do
    tag=${mms%%:*}; rest=${mms#*:}; cfgf=${rest%%:*}; ceil=${rest#*:}
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/$cfgf" --lang go --in "$WORK/mms.yaml" --out "$WORK/mms-$tag" )
    sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/mms-$tag/go.mod"
    ( cd "$WORK/mms-$tag" && GOFLAGS=-mod=mod go build -o "$WORK/mms-$tag-harness" ./harness )
    check_max_size_limit go "$ceil" "$WORK/mms-$tag" 'Us__MaxSizeLimit = @@$'
    check_max_message_size go "$ceil" -- "$WORK/mms-$tag-harness"
done
check_max_message_budget go go 'package: message, module_path: example.com/gen, go_version: "1.21"'

# Multi-drain encode (generator#653, ARCHITECTURE §9.2/§9.6): an unbounded
# one-shot encode() drains a fixed scratch into the result, and every other
# fixture here is smaller than that scratch, so the drain ran at most once. A
# message of tens of KB through encode() and through the harness `streamencode`
# verb (window 0 = the generated EncodeTo, others = a sink of that size).
echo "==> stream encode: a multi-KB message through the drain path (generator#653)"
stream_encode_schema "$WORK/stream.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/stream.yaml" --out "$WORK/stream" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/stream/go.mod"
( cd "$WORK/stream" && GOFLAGS=-mod=mod go build -o "$WORK/stream-harness" ./harness )
check_stream_encode go --base64-bytes -- "$WORK/stream-harness"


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
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/repeated.yaml" --out "$WORK/repeated" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/repeated/go.mod"
( cd "$WORK/repeated" && GOFLAGS=-mod=mod go build -o "$WORK/repeated-harness" ./harness )
python3 "$ROOT/tests/conformance/lib/check_repeated_id.py" "Go" \
    -- "$WORK/repeated-harness"

# MESSAGE_SPEC §4.2 / §7.4.1 (generator#608): a union holds exactly ONE option.
# A fresh one holds default_id at that option's default; a held option other
# than default_id is written even at its own default (a struct/union/wrapper
# option as a present frame); on decode the last correctly-typed option wins, a
# §7.3-skipped or unknown id never switches, and several children or re-opened
# frames are legal. The driver forges the frames no encoder emits and prints its
# own schema. `--sizes 1`: this harness's streamdecode takes a chunk size, but
# one split is enough for this table.
echo "==> §4.2/§7.4.1 tagged unions: one option held, last option wins (generator#608)"
python3 "$ROOT/tests/conformance/lib/check_union.py" --emit-schema > "$WORK/union.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/union.yaml" --out "$WORK/union" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/union/go.mod"
( cd "$WORK/union" && GOFLAGS=-mod=mod go build -o "$WORK/union-harness" ./harness )
python3 "$ROOT/tests/conformance/lib/check_union.py" "Go" --sizes 1 \
    -- "$WORK/union-harness"

# MESSAGE_SPEC §7.3 before §7.1 (generator#627): a mistyped array element past
# the schema `maxcount` is SKIPPED and a correctly typed one is INVALID, at a
# one-level array and at a row of an array of arrays (wrapper, enum, boolean,
# depth 3). The corelib collectors order the two tests themselves; the driver
# keeps every backend's row path to the same order. It prints its own schema.
# `--sizes 1`: this harness's streamdecode feeds ONE byte per call.
echo "==> §7.3 before §7.1: a mistyped element past the bound is skipped (generator#627)"
python3 "$ROOT/tests/conformance/lib/check_skip_before_bound.py" --emit-schema > "$WORK/sbb.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/sbb.yaml" --out "$WORK/sbb" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/sbb/go.mod"
( cd "$WORK/sbb" && GOFLAGS=-mod=mod go build -o "$WORK/sbb-harness" ./harness )
python3 "$ROOT/tests/conformance/lib/check_skip_before_bound.py" "Go" --sizes 1 \
    -- "$WORK/sbb-harness"

# CORELIB_PLAN §4.9/§6.2 (generator#646): MAX_DEPTH is 255.
# This backend leaves nesting to the corelib; the boundary is a property of
# the whole decode path, so it runs the same table.
# Bound and skipped levels together reach 255 and decode with every field after the
# unwind intact; 256 is INVALID, closed or not; 300 shallow unwinds do not
# accumulate depth. The driver builds its own bytes and prints its own schema.
echo "==> MAX_DEPTH 255: bound + skipped levels decode, 256 is INVALID (generator#646)"
python3 "$ROOT/tests/conformance/lib/check_max_depth.py" --emit-schema > "$WORK/deep.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/deep.yaml" --out "$WORK/deep" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/deep/go.mod"
( cd "$WORK/deep" && GOFLAGS=-mod=mod go build -o "$WORK/deep-harness" ./harness )
python3 "$ROOT/tests/conformance/lib/check_max_depth.py" "Go" \
    --sizes 1 --invalid-pattern 'invalid message' \
    -- "$WORK/deep-harness"

# CORELIB_PLAN §4.4 (generator#644): every non-zero boolean reads as true and
# re-encodes as 1, with no width bound -- 2, 256 and 2^64-1 included. This backend
# applies the mapping in generated code (`v != 0`), so only a decode of those raw
# values reaches it. The driver re-tags the corelib's shared `boolean_tolerant`
# vectors onto every boolean position of its own schema (scalar, array, struct,
# row, depth-3 row, union arm) and checks the decode and the re-encode, on both
# decode surfaces. No vector is skipped: Go's varint reads 64 bits.
echo "==> §4.4 booleans: non-zero is true, re-encoded as 1 (generator#644)"
python3 "$ROOT/tests/conformance/lib/check_boolean_tolerant.py" --emit-schema > "$WORK/booltol.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/booltol.yaml" --out "$WORK/booltol" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/booltol/go.mod"
( cd "$WORK/booltol" && GOFLAGS=-mod=mod go build -o "$WORK/booltol-harness" ./harness )
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_boolean_tolerant.py" "Go" \
        "$CORELIB/assets/test_vectors.json" --verb "$surface" -- "$WORK/booltol-harness"
done

# Nested defaults (generator#609): a default declared inside a struct, at any
# depth and inside a struct array's element, is what absence means. This backend
# left them at Go's zero value while its encoder compared against them, and the
# round-trip block above could not see it: its baseline is `{}` encoded and
# decoded by THIS harness. The shared driver takes its expectations from its own
# schema and asserts wire facts -- a fresh message is zero bytes.
echo "==> nested defaults: absence reads as the schema's defaults (generator#609)"
printf 'version: 1\nmessages:\n' > "$WORK/defaults.yaml"
python3 "$ROOT/tests/conformance/lib/check_defaults.py" --emit-schema >> "$WORK/defaults.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/defaults.yaml" --out "$WORK/defaults" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/defaults/go.mod"
( cd "$WORK/defaults" && GOFLAGS=-mod=mod go build -o "$WORK/defaults-harness" ./harness )
python3 "$ROOT/tests/conformance/lib/check_defaults.py" "Go" \
    -- "$WORK/defaults-harness"

# A message with NO fields round-trips (generator#738): MESSAGE_SPEC §2 makes the
# all-default message the empty byte string, so `payload: {}` is a legal schema --
# the ping, the keep-alive -- and nothing in tests/ or examples/ had one, which is
# why eleven backends had eleven answers to it: an abort, a throw, a generator
# panic, a harness that would not compile. The shared driver prints its own schema.
echo "==> empty payload: the ping encodes to nothing and decodes from nothing (generator#738)"
printf 'version: 1\nmessages:\n' > "$WORK/emptypl.yaml"
python3 "$ROOT/tests/conformance/lib/check_empty_payload.py" --emit-schema >> "$WORK/emptypl.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/emptypl.yaml" --out "$WORK/emptypl" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/emptypl/go.mod"
( cd "$WORK/emptypl" && GOFLAGS=-mod=mod go build -o "$WORK/emptypl-harness" ./harness )
python3 "$ROOT/tests/conformance/lib/check_empty_payload.py" "Go" \
    -- "$WORK/emptypl-harness"

# Float defaults (generator#636): a float is compared with its default by bit
# pattern, so -0.0 is written next to a default of 0. The expectations are wire
# byte literals in the driver; its KNOWN_GAP lists what still fails.
echo "==> float default compared by bit pattern (generator#636)"
printf 'version: 1\nmessages:\n' > "$WORK/fdef.yaml"
python3 "$ROOT/tests/conformance/lib/check_float_default.py" --emit-schema >> "$WORK/fdef.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/fdef.yaml" --out "$WORK/fdef" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/fdef/go.mod"
( cd "$WORK/fdef" && GOFLAGS=-mod=mod go build -o "$WORK/fdef-harness" ./harness )
python3 "$ROOT/tests/conformance/lib/check_float_default.py" "Go" --backend go \
    -- "$WORK/fdef-harness"

# A native array round-trips at every length, for every element kind
# (generator#550, #643): lengths either side of 16, empty and 257 elements, all
# 14 kinds in one message per round. The shared driver prints its own schema and
# is run on both decode surfaces; `streamdecode` drips the message, so a long
# array crosses chunk boundaries.
echo "==> native arrays round-trip at every length, for every element kind (generator#643)"
printf 'version: 1\nmessages:\n' > "$WORK/arrlen.yaml"
python3 "$ROOT/tests/conformance/lib/check_array_lengths.py" --emit-schema >> "$WORK/arrlen.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/arrlen.yaml" --out "$WORK/arrlen" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/arrlen/go.mod"
( cd "$WORK/arrlen" && GOFLAGS=-mod=mod go build -o "$WORK/arrlen-harness" ./harness )
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_array_lengths.py" "Go" --verb "$surface" \
        -- "$WORK/arrlen-harness"
done

# An over-bound value is refused at encode (ARCHITECTURE §9.6; generator#656):
# a string or blob past `maxlen`, an array past `maxcount`, a scalar past its width.
# The shared driver prints its own schema; its KNOWN_GAP lists what still fails.
# Go's JSON layer rejects a value past a `uint8`/`int16` field before the encoder
# runs, so those cells are declared storage-blocked in the driver.
echo "==> an over-bound value is refused at encode (generator#656)"
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" --self-test
printf 'version: 1\nmessages:\n' > "$WORK/encbnd.yaml"
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" --emit-schema >> "$WORK/encbnd.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/encbnd.yaml" --out "$WORK/encbnd" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/encbnd/go.mod"
( cd "$WORK/encbnd" && GOFLAGS=-mod=mod go build -o "$WORK/encbnd-harness" ./harness )
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" "Go" --backend go --blob-json base64 \
    -- "$WORK/encbnd-harness"

# Explicit empty is not absent (MESSAGE_SPEC §2; generator#645): an empty array,
# string or blob whose declared default is non-empty is a value, written as a
# zero-length one and read back empty -- and `{}` writes nothing and reads back
# as the defaults. The shared driver prints its own schema and asserts the exact
# bytes of each case.
echo "==> explicit empty is not absent (generator#645)"
printf 'version: 1\nmessages:\n' > "$WORK/emptyabs.yaml"
python3 "$ROOT/tests/conformance/lib/check_empty_vs_absent.py" --emit-schema >> "$WORK/emptyabs.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$WORK/emptyabs.yaml" --out "$WORK/emptyabs" )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/emptyabs/go.mod"
( cd "$WORK/emptyabs" && GOFLAGS=-mod=mod go build -o "$WORK/emptyabs-harness" ./harness )
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_empty_vs_absent.py" "Go" --verb "$surface" \
        -- "$WORK/emptyabs-harness"
done

# Conflict-free names (ARCHITECTURE §8, "Naming"; generator#624). The shared
# collision schema spells, as messages, $defs types and inline paths, every
# identifier that used to clash: paths that joined to one name (`m_a` beside
# `m.a`), types spelled like the roles derived from another (`new_m`, `m_decoder`),
# like a fixed file (`types`, `sofab_visitor`) or a build-constrained one
# (`foo_test`, `x_windows`), like an import or a package-level name. The
# generator exits 0 on broken output, so only building catches a clash: every
# message must compile, and `m` -- which holds the path clashes, the split union
# variants and the enum/bitfield children -- must round-trip names.json as data,
# through both decode surfaces.
echo "==> names: the shared collision schema builds and round-trips (generator#624)"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg.yaml" --lang go --in "$ROOT/tests/conformance/lib/names.yaml" --out "$WORK/names" >/dev/null )
sed -i "s#\${SOFAB_GO_CORELIB}#$CORELIB#" "$WORK/names/go.mod"
( cd "$WORK/names" && GOFLAGS=-mod=mod go mod tidy >/dev/null 2>&1 && GOFLAGS=-mod=mod go build -o "$WORK/names-harness" ./harness )
_nfiles=$(ls "$WORK/names/message" | wc -l)
NAMES_IN=$(cat "$ROOT/tests/conformance/lib/names.json")
"$WORK/names-harness" encode m < "$ROOT/tests/conformance/lib/names.json" > "$WORK/names.bin"
for surface in decode streamdecode; do
    NAMES_OUT=$("$WORK/names-harness" "$surface" m < "$WORK/names.bin")
    python3 "$ROOT/tests/conformance/lib/json_equal.py" "$NAMES_IN" "$NAMES_OUT" \
        --label "Go names.yaml: m round-trips ($surface)" || exit 1
done
echo "==> names OK ($_nfiles generated files, m round-trips on both decode surfaces)"

# go vet over every module this run generated (ARCHITECTURE §12 gate 9). The
# compiler already rejects an unused import or variable; vet is Go's warning
# class, and a finding in generated code is one a user's CI would trip over.
# It sweeps $WORK rather than listing the projects, so a block added above is
# covered the day it is written; the hand-written drivers placed inside a
# generated module are vetted with it. Only a cloned corelib is left out.
echo "==> go vet: every generated module"
_vetted=0
for mod in $(find "$WORK" -name go.mod -not -path "$WORK/corelib/*" | sort); do
    dir=$(dirname "$mod")
    ( cd "$dir" && GOFLAGS=-mod=mod go vet ./... ) \
        || { echo "FAIL: go vet in ${dir#"$WORK"/}"; exit 1; }
    _vetted=$((_vetted + 1))
done
[ "$_vetted" -gt 0 ] || { echo "FAIL: go vet found no generated module to vet"; exit 1; }
echo "==> go vet: $_vetted modules clean"

# Gate 10 (ARCHITECTURE §12): generated Go must be `gofmt -l`-clean, so a user's
# own gofmt gate over a tree holding generated code passes. The backend formats
# with the go/format LIBRARY inside Generate and fails generation outright on
# source it cannot parse, so what is checked here is the EMITTERS' own output at
# the DEFAULT --format value -- this target has no external pass to ask for.
#
# The check gets a tree of its own rather than sweeping the trees built above,
# for two reasons: those hold hand-written probe files of this suite
# ($WORK/proj/own/main.go, $WORK/lim402/probe/main.go), which are not generated
# code, and a tree of its own can cover every schema and config this run used
# instead of the two that happened to be listed.
echo "==> gate 10: regenerating every schema for the formatter check"
format_gen go "$WORK/fmt/proj" --config "$WORK/cfg.yaml" --in "$ROOT/examples/messages/example.yaml"
format_gen go "$WORK/fmt/fill" --config "$WORK/cfg.yaml" --in "$ROOT/tests/conformance/lib/maxsize_fill.yaml"
format_gen go "$WORK/fmt/fixsub" --config "$WORK/cfg.yaml" --in "$WORK/fixsub.yaml"
format_gen go "$WORK/fmt/lim102" --config "$WORK/cfg-limits.yaml" --in "$WORK/dyn102.yaml"
format_gen go "$WORK/fmt/excl" --config "$WORK/cfg-limits.yaml" --in "$WORK/excl.yaml"
format_gen go "$WORK/fmt/tables" --config "$WORK/cfg-tables.yaml" --in "$WORK/tables.yaml"
format_gen go "$WORK/fmt/mat" --config "$WORK/cfg.yaml" --in "$WORK/mat.yaml"
format_gen go "$WORK/fmt/lim402" --config "$WORK/cfg-402.yaml" --in "$WORK/dyn402.yaml"
format_gen go "$WORK/fmt/width" --config "$WORK/cfg.yaml" --in "$WORK/width.yaml"
format_gen go "$WORK/fmt/closed" --config "$WORK/cfg.yaml" --in "$WORK/closed.yaml"
format_gen go "$WORK/fmt/vecskip" --config "$WORK/cfg.yaml" --in "$WORK/vecskip.yaml"
format_gen go "$WORK/fmt/growth" --config "$WORK/cfg-limits.yaml" --in "$WORK/growth.yaml"
format_gen go "$WORK/fmt/repeated" --config "$WORK/cfg.yaml" --in "$WORK/repeated.yaml"
format_gen go "$WORK/fmt/union" --config "$WORK/cfg.yaml" --in "$WORK/union.yaml"
format_gen go "$WORK/fmt/names" --config "$WORK/cfg.yaml" --in "$ROOT/tests/conformance/lib/names.yaml"
format_gen_corpus go "$WORK/fmt" --config "$WORK/cfg.yaml"
check_format go "$WORK/fmt"

echo "PASS"
