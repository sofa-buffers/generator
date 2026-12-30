#!/usr/bin/env sh
# Reproducible C conformance harness (M2/M4): generate -> compile -> round-trip
# the generated code against the real corelib-c-cpp.
#
# Usage:
#   tests/conformance/c/run.sh [path-to-corelib-c-cpp]
# If no path is given (or $SOFAB_C_CORELIB is unset), the corelib is cloned into
# a temp dir. Requires: go, gcc, git.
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
# Every backend Go test, run against the corelib with no skips allowed.
. "$(dirname "$0")/../lib/backend_tests.sh"
# shellcheck source=../lib/assert_unbounded_rejected.sh
. "$(dirname "$0")/../lib/assert_unbounded_rejected.sh"

ROOT=$(cd "$(dirname "$0")/../../.." && pwd)
CORELIB="${1:-${SOFAB_C_CORELIB:-}}"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

if [ -z "$CORELIB" ]; then
    echo "==> cloning corelib-c-cpp"
    clone_corelib corelib-c-cpp "$WORK/corelib"
    CORELIB="$WORK/corelib"
fi
INC="$CORELIB/src/include"
SRC="$CORELIB/src"

# Warning policy for every build of generated C here (ARCHITECTURE §12): a
# warning in generated code is an error in a user's -Werror build, so it is one
# in this suite too. Every gcc leg that is expected to BUILD takes $WARNFLAGS, and
# every generated project Makefile reads WARNFLAGS, so exporting it covers each
# `make` leg -- a new one included -- without naming it. The legs that must FAIL
# to compile (a capability guard's #error) deliberately do not take it: -Werror
# there could fail them for a reason other than the guard.
WARNFLAGS="-Wall -Wextra -Werror"
export WARNFLAGS
log_corelib corelib-c-cpp "$CORELIB"
log_vectors corelib-c-cpp "$CORELIB"

# The shared example intentionally leaves `somemap` unbounded (a dynamic map for
# heap targets). The heapless C target requires a bound on every array, so derive
# a C-appropriate example that gives it an explicit capacity — exactly what a
# C-target schema author does. `count` never reaches the wire, so the round-trip
# and shared vectors are unchanged.
EXAMPLE="$WORK/example_c.yaml"
awk '
  /^      somemap:/ { inmap=1 }
  inmap && /^          type: struct$/ { print; print "          count: 8"; inmap=0; next }
  { print }
' "$ROOT/examples/messages/example.yaml" > "$EXAMPLE"

echo "==> generating C for the (bounded) example"
( cd "$ROOT" && go run ./cmd/sofabgen --lang c --in "$EXAMPLE" --out "$WORK/gen" )

echo "==> compiling generated code + harness against corelib"
gcc -std=c99 $WARNFLAGS \
    -I"$INC" -I"$WORK/gen" \
    "$ROOT/tests/conformance/c/example_roundtrip.c" \
    "$WORK"/gen/*.c \
    "$SRC/object.c" "$SRC/ostream.c" "$SRC/istream.c" \
    -o "$WORK/rt"

echo "==> running round-trip"
"$WORK/rt"

echo "==> MAX_SIZE fill check: a fully filled message must encode to exactly MAX_SIZE"
( cd "$ROOT" && go run ./cmd/sofabgen --lang c \
    --in "$ROOT/tests/conformance/lib/maxsize_fill.yaml" --out "$WORK/fill" )
gcc -std=c99 $WARNFLAGS \
    -I"$INC" -I"$WORK/fill" \
    "$ROOT/tests/conformance/c/maxsize_fill.c" \
    "$WORK"/fill/*.c \
    "$SRC/object.c" "$SRC/ostream.c" "$SRC/istream.c" \
    -o "$WORK/fill_check"
"$WORK/fill_check"

# The same check through the project harness, which is the form every other
# target uses (tests/conformance/lib/maxsize_fill.sh).
cat > "$WORK/fill-proj.yaml" <<YAML
generic: { emit: project }
targets: { c: { symbol_prefix: sofab_ } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/fill-proj.yaml" --lang c \
    --in "$ROOT/tests/conformance/lib/maxsize_fill.yaml" --out "$WORK/fillproj" )
make -C "$WORK/fillproj" SOFAB_C_CORELIB="$CORELIB" >/dev/null
# The macro carries the project's symbol_prefix (sofab_ above), upper-cased.
check_maxsize_constant c "$WORK/fillproj/generated/fill_sofab.h" \
    "^#define SOFAB_FILL__MAX_SIZE $SOFAB_MAXSIZE_FILL_BYTES\$"
check_maxsize_fill c "$WORK/fillproj/harness/harness" encode fill
check_maxsize_fill_decode c "$WORK/fillproj/harness/harness" decode fill
check_maxsize_fill_decode c/stream "$WORK/fillproj/harness/harness" streamdecode fill

# Multi-drain encode (generator#653, ARCHITECTURE §9.2): a message of tens of KB
# through the one-shot encode and through the harness `streamencode` verb at several
# window sizes. C holds every field in a bounded object, so the schema is the bounded
# variant with large bounds: the drain path is what is under test.
echo "==> stream encode: a multi-KB message through the drain path (generator#653)"
stream_encode_schema "$WORK/stream-enc.yaml" bounded
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/fill-proj.yaml" --lang c \
    --in "$WORK/stream-enc.yaml" --out "$WORK/streamenc" )
make -C "$WORK/streamenc" SOFAB_C_CORELIB="$CORELIB" >/dev/null
check_stream_encode c --base64-bytes -- "$WORK/streamenc/harness/harness"

echo "==> streaming: encode through a sink, feed the decoder byte by byte"
( cd "$ROOT" && go run ./cmd/sofabgen --lang c \
    --in "$ROOT/tests/conformance/lib/maxsize_fill.yaml" --out "$WORK/stream" )
gcc -std=c99 $WARNFLAGS -I"$INC" -I"$WORK/stream" \
    "$ROOT/tests/conformance/c/streaming_check.c" "$WORK"/stream/*.c \
    "$SRC/object.c" "$SRC/ostream.c" "$SRC/istream.c" -o "$WORK/stream_check"
"$WORK/stream_check"

# CORELIB_PLAN S4.4 (generator#581): every non-zero boolean reads as true, is
# normalized to 1, and has no width bound. The C member is a uint8_t and the
# harness JSON prints `v ? true : false`, so a raw 2 looks exactly like a
# normalized 1 there; bool_check inspects the stored bytes and the re-encoded
# wire instead, one-shot and drip-fed, at a scalar, an array, a nested-array row,
# an array inside a struct, a union arm and a depth-3 row.
echo "==> booleans: non-zero is true, normalized, unbounded (CORELIB_PLAN S4.4, generator#581)"
mkdir -p "$WORK/bool"
cat > "$WORK/bool/boolchk.yaml" <<'YAML'
version: 1
messages:
  boolchk:
    payload:
      flag:   { id: 0, type: boolean }
      flags:  { id: 1, type: array, items: { type: boolean, count: 5 } }
      rows:   { id: 2, type: array, items: { type: array, count: 2, items: { type: boolean, count: 3 } } }
      nested: { id: 3, type: struct, fields: { inner: { id: 0, type: array, items: { type: boolean, count: 3 } } } }
      choice: { id: 4, type: union, oneof: { bits: { id: 0, type: array, items: { type: boolean, count: 3 } }, other: { id: 1, type: u8 } } }
      cube:   { id: 5, type: array, items: { type: array, count: 2, items: { type: array, count: 2, items: { type: boolean, count: 2 } } } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --lang c --in "$WORK/bool/boolchk.yaml" --out "$WORK/bool" )
gcc -std=c99 -Wall -Wextra -Werror -I"$INC" -I"$WORK/bool" \
    "$ROOT/tests/conformance/c/bool_check.c" "$WORK"/bool/*.c \
    "$SRC/object.c" "$SRC/ostream.c" "$SRC/istream.c" -o "$WORK/bool_check"
"$WORK/bool_check"

# generator#680: a sized blob's non-empty default carries its length in the
# default image, so a blob at its default is omitted and an explicit empty blob
# over it is written. blob_default_check.c covers the message, a struct and a
# struct-array element, with an ordinary and an all-zero default each.
echo "==> blob defaults: the default image carries the length (generator#680)"
mkdir -p "$WORK/blobdef"
cat > "$WORK/blobdef/blobdef.yaml" <<'YAML'
version: 1
messages:
  blobdef:
    payload:
      bl: { id: 0, type: blob, maxlen: 8, default: "SGVsbG8=" }
      bz: { id: 1, type: blob, maxlen: 8, default: "AAAA" }
      s:
        id: 2
        type: struct
        fields:
          sb: { id: 0, type: blob, maxlen: 8, default: "SGk=" }
          sz: { id: 1, type: blob, maxlen: 8, default: "AAAA" }
      sa:
        id: 3
        type: array
        items:
          type: struct
          count: 2
          fields:
            ab: { id: 0, type: blob, maxlen: 8, default: "SGk=" }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --lang c --in "$WORK/blobdef/blobdef.yaml" --out "$WORK/blobdef" )
gcc -std=c99 $WARNFLAGS -I"$INC" -I"$WORK/blobdef" \
    "$ROOT/tests/conformance/c/blob_default_check.c" "$WORK"/blobdef/*.c \
    "$SRC/object.c" "$SRC/ostream.c" "$SRC/istream.c" -o "$WORK/blobdef_check"
"$WORK/blobdef_check"

# <msg>__init is the bulk clear ALONE where the tree carries no default image
# (generator#737): the descriptor walk would write nothing but zeros over memory
# the memset just zeroed, field by field, at runtime. That rests on an assumption
# about the corelib -- the NULL-image branch of sofab_object_init writes only
# zeros -- so it is pinned here against the corelib this suite builds with, in
# both directions, with a defaults-carrying message as the control.
echo "==> init: the bulk clear alone equals memset + the descriptor walk (generator#737)"
mkdir -p "$WORK/initeq"
cat > "$WORK/initeq/noinit.yaml" <<'YAML'
version: 1
messages:
  noinit:
    payload:
      n: { id: 0, type: u32 }
      s: { id: 1, type: string, maxlen: 8 }
      b: { id: 2, type: blob, maxlen: 4 }
      a: { id: 3, type: array, items: { type: u16, count: 3 } }
      sa: { id: 4, type: array, items: { type: string, count: 2, maxlen: 4 } }
      nested: { id: 5, type: struct, fields: { x: { id: 0, type: u8 }, y: { id: 1, type: blob, maxlen: 4 } } }
YAML
cat > "$WORK/initeq/withdef.yaml" <<'YAML'
version: 1
messages:
  withdef:
    payload:
      n: { id: 0, type: u32, default: 4242 }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --lang c --in "$WORK/initeq/noinit.yaml" --out "$WORK/initeq" )
( cd "$ROOT" && go run ./cmd/sofabgen --lang c --in "$WORK/initeq/withdef.yaml" --out "$WORK/initeq" )
gcc -std=c99 $WARNFLAGS -I"$INC" -I"$WORK/initeq" \
    "$ROOT/tests/conformance/c/init_equivalence_check.c" "$WORK"/initeq/*_sofab.c \
    "$SRC/object.c" "$SRC/ostream.c" "$SRC/istream.c" -o "$WORK/initeq_check"
"$WORK/initeq_check"

# The LIFETIME half of the same contract (CORELIB_PLAN S6.7 / S6.7.1,
# generator#412): a decoded message must OWN its bytes, so the buffer it came
# from may be reused, overwritten or FREED the moment the call returns -- S6.0
# for a fed chunk, S6.7.1 for the one-shot path, which gets no exemption.
#
# Nothing above reaches it. streaming_check.c feeds out of a file-scope array
# that stays alive and unmodified for the whole run, and example_roundtrip.c and
# maxsize_fill.c decode from live buffers too, so a destination holding a window
# into one of them reads back perfectly and every check passes. The oracle has
# to DESTROY the input between decode and re-encode instead: one heap block per
# chunk, scribbled and freed the instant feed returns.
#
# Built with -fsanitize=address, the corelib sources included, and that is what
# gives the leg its edge here. Every C destination is inline storage in the
# caller's struct, so no GENERATED code can alias -- what can regress is a
# corelib that starts deferring the copy, and without ASan a dangling read
# usually still returns the bytes that were there and the value comparison
# prints a pass. The corelib .c files must be instrumented too: ASan does not
# redzone-check uninstrumented code. Verified against a corelib copy mutated to
# memcpy each payload from a remembered chunk pointer at completion -- ASan
# reports heap-use-after-free, and the value diff fires without it.
# The ownership check below is built with -fsanitize=address and needs the ASan
# runtime (libasan) present, which is a separate package on some images. Without
# this preflight the leg dies at LINK time with a message that reads like a
# conformance failure rather than a missing toolchain.
echo 'int main(void){return 0;}' | gcc -fsanitize=address -x c - -o /dev/null 2>/dev/null || {
    echo "FAIL: -fsanitize=address is unavailable (install libasan); the decode-ownership"
    echo "      check needs it -- see docs/CI.md. This is a toolchain gap, not a conformance"
    echo "      failure."
    exit 1
}
echo "==> a decoded message owns its bytes (CORELIB_PLAN S6.7, generator#412)"
gcc -std=c99 $WARNFLAGS -fsanitize=address -I"$INC" -I"$WORK/stream" \
    "$ROOT/tests/conformance/c/ownership_check.c" "$WORK"/stream/*.c \
    "$SRC/object.c" "$SRC/ostream.c" "$SRC/istream.c" -o "$WORK/own_check"
"$WORK/own_check"

echo "==> verifying capability guards fire when a feature is stripped"
if gcc -std=c99 -DSOFAB_DISABLE_SEQUENCE_SUPPORT -I"$INC" -I"$WORK/gen" \
        -c "$WORK"/gen/myfirstmessage_sofab.c -o /dev/null 2>/dev/null; then
    echo "FAIL: expected a capability-guard #error with SEQUENCE disabled"
    exit 1
fi
echo "==> guard fired as expected"

# generator#539: a bitfield whose highest declared bit is >= 32 is backed by
# uint64_t, so its descriptor entry carries element_size 8 -- the arm object.c
# compiles out under SOFAB_DISABLE_INT64_SUPPORT. Without the capability guard
# the header built cleanly and every encode of that field then returned
# SOFAB_RET_E_ARGUMENT at run time. The control one bit lower fits uint32_t,
# which the narrow corelib reads fine, so what fires is the storage width and not
# "the schema has a bitfield".
echo "==> verifying a 64-bit-backed bitfield demands INT64"
cat > "$WORK/widebf.yaml" <<'YAML'
version: 1
messages:
  widebf:
    payload:
      flags:
        id: 1
        type: bitfield
        bits:
          low: { pos: 0 }
          high: { pos: 40 }
YAML
sed -e 's/widebf/narrowbf/' -e 's/pos: 40/pos: 31/' "$WORK/widebf.yaml" > "$WORK/narrowbf.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --lang c --in "$WORK/widebf.yaml" --out "$WORK/widebf" >/dev/null )
( cd "$ROOT" && go run ./cmd/sofabgen --lang c --in "$WORK/narrowbf.yaml" --out "$WORK/narrowbf" >/dev/null )
if gcc -std=c99 -DSOFAB_DISABLE_INT64_SUPPORT -I"$INC" -I"$WORK/widebf" \
        -c "$WORK"/widebf/widebf_sofab.c -o /dev/null 2>/dev/null; then
    echo "FAIL: a uint64_t-backed bitfield must not compile against a corelib built with"
    echo "      SOFAB_DISABLE_INT64_SUPPORT -- encode would return E_ARGUMENT (generator#539)"
    exit 1
fi
gcc -std=c99 $WARNFLAGS -DSOFAB_DISABLE_INT64_SUPPORT -I"$INC" -I"$WORK/narrowbf" \
    -c "$WORK"/narrowbf/narrowbf_sofab.c -o /dev/null || {
    echo "FAIL: a uint32_t-backed bitfield must still build on a 32-bit value corelib"
    exit 1
}
echo "==> bitfield INT64 guard fired as expected (control built)"

# CORELIB_PLAN S6.2 / generator#529: a SOFAB_DISABLE_INT64_SUPPORT build
# accumulates the (id<<3)|type field header in a 32-bit value, so SOFAB_ID_MAX
# drops to UINT32_MAX>>3 = 536,870,911 and a larger id is refused at RUN time,
# per field, with InvalidArgument. All three builds below use the BIG descriptor
# profile, where SOFAB_OBJECT_DESCR_ID_MAX is UINT32_MAX -- four times the
# narrowed ceiling -- so the corelib's descriptor-profile check stays silent and only
# the value-width guard can reject anything.
echo "==> verifying the value-width id guard fires on a 32-bit value build"
cat > "$WORK/wideid.yaml" <<'YAML'
version: 1
messages:
  wideid:
    payload:
      small: { id: 1, type: u32 }
      wide: { id: 536870912, type: u32 }
YAML
sed -e 's/wideid/narrowid/' -e 's/536870912/536870911/' "$WORK/wideid.yaml" > "$WORK/narrowid.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --lang c --in "$WORK/wideid.yaml" --out "$WORK/wideid" >/dev/null )
( cd "$ROOT" && go run ./cmd/sofabgen --lang c --in "$WORK/narrowid.yaml" --out "$WORK/narrowid" >/dev/null )
BIG="-DSOFAB_OBJECT_DESCR_PROFILE=SOFAB_OBJECT_DESCR_BIG"
if gcc -std=c99 -DSOFAB_DISABLE_INT64_SUPPORT $BIG -I"$INC" -I"$WORK/wideid" \
        -c "$WORK"/wideid/wideid_sofab.c -o /dev/null 2>/dev/null; then
    echo "FAIL: an id above SOFAB_ID_MAX must not compile on a SOFAB_DISABLE_INT64_SUPPORT"
    echo "      build -- every encode of that field would return InvalidArgument (generator#529)"
    exit 1
fi
# Control 1: one id lower and the same build succeeds, so the guard is a ceiling
# and not a blanket refusal of large ids.
gcc -std=c99 $WARNFLAGS -DSOFAB_DISABLE_INT64_SUPPORT $BIG -I"$INC" -I"$WORK/narrowid" \
    -c "$WORK"/narrowid/narrowid_sofab.c -o /dev/null || {
    echo "FAIL: an id AT SOFAB_ID_MAX must still compile on a 32-bit value build"
    exit 1
}
# Control 2: the rejected schema builds on the full 64-bit value build, so what
# rejected it above is the value width and not the descriptor profile.
gcc -std=c99 $WARNFLAGS $BIG -I"$INC" -I"$WORK/wideid" \
    -c "$WORK"/wideid/wideid_sofab.c -o /dev/null || {
    echo "FAIL: the 64-bit value build has no narrowed id ceiling and must accept the schema"
    exit 1
}
echo "==> value-width id guard fired as expected (both controls built)"

echo "==> M3: emit:project -> build harness -> JSON encode/decode round-trip"
cat > "$WORK/proj.yaml" <<YAML
generic: { emit: project }
targets: { c: { symbol_prefix: sofab_ } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c --in "$EXAMPLE" --out "$WORK/proj" )
make -C "$WORK/proj" SOFAB_C_CORELIB="$CORELIB" >/dev/null
IN='{"someu8":200,"someu16":4242,"someu32":3000000,"someu64":18446744073709551614,"somei8":-42,"somei16":31000,"somei32":123456789,"somei64":-9223372036854775807,"somefp32":1.5,"somefp64":-2.5,"somebool":false,"somestring":"round trip","someblob":[1,2,3,4],"someenum":33,"somebitfield":1,"someuintarray":[9,8,7,6],"someintarray":[-1,-2,-3,-4,-5],"somefloatarray":[0.5,0.25,-0.75],"somestringarray":["a","bb","ccc"],"someblobarray":[[1],[2,3]],"somestruct":{"nestedint":12,"nestedstring":"deep","nestedstruct":{"deepint":99}},"someunion":{"option1":4242},"somestructwitharray":{"label":"lbl","values":[9,9,9,9]},"somestructarray":[{"x":1,"y":2},{"x":-3,"y":-4}],"somematrix":[[1,2,3,4],[5,6,7,8]],"someunionarray":[{"asint":7},{"asint":-8}],"someenumarray":[1,0,2,1],"someboolarray":[false,false,true],"somebitfieldarray":[1,2,3],"somemap":[{"key":"k","value":5}]}'
OUT=$(printf '%s' "$IN" | "$WORK/proj/harness/harness" encode | "$WORK/proj/harness/harness" decode)
echo "$OUT" | grep -q '"someu64":18446744073709551614' || { echo "FAIL: u64 round-trip"; exit 1; }
echo "$OUT" | grep -q '"deepint":99' || { echo "FAIL: nested struct round-trip"; exit 1; }
# Exact match (closing bracket): a scalar blob is a sized blob, so a sub-maxlen
# value must round-trip with no trailing zero padding (issue #128). A prefix match
# would have silently passed the old padded "[10,20,30,0,0,...]" output.
echo "$OUT" | grep -q '"someblob":\[1,2,3,4\]' || { echo "FAIL: blob round-trip (sub-maxlen padded? issue #128)"; exit 1; }
# Blob-array elements are sized blobs too (issue #130): sub-maxlen elements must
# not be zero-padded to their maxlen (8) on round-trip.
echo "$OUT" | grep -q '"someblobarray":\[\[1\],\[2,3\]\]' || { echo "FAIL: blob-array element padded/dropped (issue #130)"; exit 1; }
echo "==> project harness round-trip OK"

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
OUT2=$(printf '%s' "$FULL" | "$WORK/proj/harness/harness" encode | "$WORK/proj/harness/harness" decode)
python3 "$ROOT/tests/conformance/lib/json_equal.py" "$FULL" "$OUT2" \
    --label "C: the whole message round-trips to itself" || exit 1
echo "==> full-message round-trip OK ($(python3 -c "import json,sys;print(len(json.loads(sys.argv[1])))" "$FULL") fields compared as data)"
# Every field must sit OFF its schema default, or the round trip above compares
# a default with itself and cannot tell a working decode from a broken one.
BASE=$(printf '%s' '{}' | "$WORK/proj/harness/harness" encode | "$WORK/proj/harness/harness" decode)
python3 "$ROOT/tests/conformance/lib/check_nondefault.py" "$BASE" "$FULL" \
    --label "c: round-trip fixture" || exit 1
echo "==> round-trip fixture OK (no field sits on its schema default)"

# Over-index wrapper array (generator#149 / F-0013): somestringarray (id 18)
# declares count: 5, lowering to a fixed-count sequence holder (element slots
# 0..4). A well-formed string element at wire index 5 (>= N) is INVALID per
# MESSAGE_SPEC S5.1/S7 -- the descriptor is emitted as SOFAB_OBJECT_DESCR_SEQ, so
# object.c rejects the unmatched element id via sofab_istream_invalidate
# (corelib-c-cpp#94) rather than skipping it. Wire: 96 01 (sequence_begin id 18)
# 2a (string id 5) 0a 78 (fixlen "x") 07 (sequence_end); control uses index 4.
echo "==> over-index wrapper array must reject (generator#149)"
printf '\226\001\052\012\170\007' > "$WORK/overindex.bin"
printf '\226\001\042\012\170\007' > "$WORK/overindex_control.bin"
if "$WORK/proj/harness/harness" decode < "$WORK/overindex.bin" >/dev/null 2>&1; then
    echo "FAIL: over-index wrapper element (id 5 >= count 5) must be INVALID"; exit 1
fi
"$WORK/proj/harness/harness" decode < "$WORK/overindex_control.bin" >/dev/null || { echo "FAIL: control (index 4 < 5) must decode"; exit 1; }
echo "==> over-index reject OK"

# Contradictory wire type (MESSAGE_SPEC S7.3, generator#174): a field whose header
# wire type is not the one its declared type maps to -- for fixlen, including the
# subtype -- is SKIPPED, exactly like an unknown id. someu8 (id 0) is declared u8
# (unsigned wire type) and keeps its schema default 7. Wire: 01 = id 0 with wire
# type SIGNED (1), then the zig-zag varint 06 (= 3); control 00 09 -> 9.
# The C target needs no generated guard: object.c compares the descriptor's
# expected wire opt against the delivered one and leaves target_ptr NULL on a
# mismatch, so the istream skips the field (corelib-c-cpp#101). This pins that the
# generator keeps emitting descriptors the corelib can make that decision from.
echo "==> contradictory wire type must skip (MESSAGE_SPEC S7.3, generator#174)"
printf '\001\006' > "$WORK/wiremismatch.bin"
printf '\000\011' > "$WORK/wiremismatch_control.bin"
OUT=$("$WORK/proj/harness/harness" decode < "$WORK/wiremismatch.bin") \
    || { echo "FAIL: mismatched wire type must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"someu8":7' || { echo "FAIL: skipped field must keep its default 7; got: $OUT"; exit 1; }
OUT=$("$WORK/proj/harness/harness" decode < "$WORK/wiremismatch_control.bin") \
    || { echo "FAIL: control (correct wire type) must decode"; exit 1; }
echo "$OUT" | grep -q '"someu8":9' || { echo "FAIL: control must decode to 9; got: $OUT"; exit 1; }
echo "==> wire-type skip OK"

# Repeated field id (MESSAGE_SPEC S7.4, generator#175): last occurrence wins per
# field id. A re-opened sequence CONTINUES its scope, so a struct merges and the
# children an earlier opening set whose ids do not recur are retained. somestruct
# (id 20) is opened twice: the first opening sets nestedstring (id 1) to "x", the
# second opens only the empty nestedstruct (id 2). nestedstring MUST survive.
# Wire: a6 01 (seq start id 20) 0a 0a 78 (string id 1, len 1, "x") 07 (seq end)
#       a6 01 (seq start id 20) 16 07 (empty seq id 2) 07 (seq end)
echo "==> re-opened struct scope must merge (MESSAGE_SPEC S7.4, generator#175)"
printf '\246\001\012\012\170\007\246\001\026\007\007' > "$WORK/reopen_struct.bin"
OUT=$("$WORK/proj/harness/harness" decode < "$WORK/reopen_struct.bin") \
    || { echo "FAIL: re-opened struct must decode"; exit 1; }
echo "$OUT" | grep -q '"nestedstring":"x"' || { echo "FAIL: re-opened struct must retain nestedstring \"x\"; got: $OUT"; exit 1; }
echo "==> struct scope merge OK"

# Repeated field id, array wrapper (MESSAGE_SPEC S7.4 + S5): an array wrapper IS
# the array's value, so unlike a struct it is REPLACED whole by a later occurrence
# rather than merged. somestringarray (id 18) is opened twice: elements 0="a" and
# 1="b" first, then only element 0="c". Element 1 MUST NOT survive as "b".
# In the C object API a wrapper is distinguished from a struct by the fixed_seq
# flag the generator already emits (SOFAB_OBJECT_DESCR_SEQ), which is what lets
# object.c reset the wrapper's slots on open while structs keep merging
# (corelib-c-cpp#101) -- so this target needs no generated clear, only the
# descriptor kind it already emits. Slots the second opening does not set fall
# back to their element defaults, so only element 1 != "b" is asserted.
# Wire: 96 01 (seq start id 18) 02 0a 61 ("a") 0a 0a 62 ("b") 07 (seq end)
#       96 01 (seq start id 18) 02 0a 63 ("c") 07 (seq end)
echo "==> re-opened array wrapper must replace (MESSAGE_SPEC S7.4, generator#175)"
printf '\226\001\002\012\141\012\012\142\007\226\001\002\012\143\007' > "$WORK/reopen_array.bin"
OUT=$("$WORK/proj/harness/harness" decode < "$WORK/reopen_array.bin") \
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
OUT=$("$WORK/proj/harness/harness" decode < "$WORK/fixsubtype.bin") \
    || { echo "FAIL: mismatched fixlen subtype must skip, not fail the decode"; exit 1; }
echo "$OUT" | grep -q '"somefp64":3.14159265358979' || { echo "FAIL: skipped fixlen field must keep its default 3.141592653589793; got: $OUT"; exit 1; }
OUT=$("$WORK/proj/harness/harness" decode < "$WORK/fixsubtype_control.bin") \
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
# fixture from $EXAMPLE's own somestring/somefp64/someu8 declarations, and every
# skip row carries a trailing someu8 = 42 so a skip that ate one byte too many or
# too few cannot pass while the string sits at its default.
#
# The C target is a footprint profile and corelib-c-cpp defaults SOFAB_STRICT_UTF8
# OFF (CORELIB_PLAN S6.4.2 allows a constrained profile to; saying so in the
# README is the corelib's duty, not this repo's). So the legs are split. Against
# the DEFAULT build only the skip rows run -- with the validator compiled out the
# declared rows would assert nothing, while S6.4.5 holds "in any mode", and a
# build with no validator is exactly where a decoder could start validating
# skipped bytes with nothing going red. A second, strict-built harness then runs
# the whole table: that is the check-ON configuration S6.4.2 requires a target to
# be able to build and conformance-test, and until generator#417 it could not be
# built at all -- the emitted Makefile and CMakeLists listed object/ostream/istream
# and omitted the corelib's src/utf8.c, so -DSOFAB_STRICT_UTF8=1 failed to LINK.
#
# Both surfaces name the category, because exit status alone would also accept a
# wrongly INCOMPLETE verdict -- which is what a decoder that mis-measures the
# payload reports the moment it walks off its end. On `decode` the channel is the
# `status` verb, which runs the same one-shot _decode and prints its
# sofab_ret_t by name. `status` cannot serve the streaming row: it would assert
# the one-shot decoder's verdict twice and the chunked decoder's never. So the
# streaming arm of the emitted harness names the category on its own error path
# (generator#417) -- `decode error: INVALID` -- from the same mapping the
# `status` verb prints.
echo "==> a skipped string is not UTF-8-validated (CORELIB_PLAN S6.4.5, generator#417)"
cp -R "$WORK/proj" "$WORK/proj-strict"
make -C "$WORK/proj-strict" clean >/dev/null
make -C "$WORK/proj-strict" SOFAB_C_CORELIB="$CORELIB" \
    CFLAGS="-DSOFAB_STRICT_UTF8=1" >/dev/null
for surface in decode streamdecode; do
    if [ "$surface" = decode ]; then
        U8_OPT=--status-verb; U8_VAL=status
    else
        U8_OPT=--invalid-pattern; U8_VAL='decode error: INVALID'
    fi
    python3 "$ROOT/tests/conformance/lib/check_skipped_string_utf8.py" "c" \
        --schema "$EXAMPLE" --message '' --verb "$surface" --no-declared-leg \
        -- "$WORK/proj/harness/harness"
    python3 "$ROOT/tests/conformance/lib/check_skipped_string_utf8.py" "c-strict" \
        --schema "$EXAMPLE" --message '' --verb "$surface" "$U8_OPT" "$U8_VAL" \
        -- "$WORK/proj-strict/harness/harness"
done

# ...at every other string position, plus the multi-byte round trip
# (generator#652). The default build compiles the check out, so it runs the
# valid-bytes half only; the strict build runs the INVALID rows.
echo "==> invalid UTF-8 at every string position + multi-byte round trip (generator#652)"
for surface in decode streamdecode; do
    if [ "$surface" = decode ]; then
        U8_OPT=--status-verb; U8_VAL=status; ENC=--encode
    else
        U8_OPT=--invalid-pattern; U8_VAL='decode error: INVALID'; ENC=
    fi
    python3 "$ROOT/tests/conformance/lib/check_utf8_positions.py" "c" \
        --schema "$EXAMPLE" --message '' --verb "$surface" --no-declared-leg $ENC \
        -- "$WORK/proj/harness/harness"
    python3 "$ROOT/tests/conformance/lib/check_utf8_positions.py" "c-strict" \
        --schema "$EXAMPLE" --message '' --verb "$surface" "$U8_OPT" "$U8_VAL" \
        -- "$WORK/proj-strict/harness/harness"
done

# ...and the same question one level up, on a fixlen ARRAY, where the answer is
# the other one (CORELIB_PLAN S4.8.1, generator#411). S4.8.1 fixes five steps and
# the order of the middle three is normative: read the count; read the
# fixlen_word; a subtype that is neither fp32 nor fp64 -- a string, a blob, or a
# reserved 0x4-0x7 -- is INVALID before any schema is consulted (step 3); a
# fixed-width subtype that merely CONTRADICTS the declared element type is the
# S7.3 skip above (step 4), and the schema count MUST NOT be applied to it; only
# a matching subtype reaches the schema bound (step 5).
#
# So a `string` subtype is a skip on the SCALAR field just tested and INVALID on
# an array: S4.8 admits no fixlen array of string or blob, so no schema could
# have declared one. Generated C could not tell the difference on its own -- the
# corelib decides at the fixlen_word, before any hand-off -- which is exactly why
# this is worth pinning.
#
# One shared driver for all eleven suites (ARCHITECTURE S12); it derives every
# fixture from $EXAMPLE's own somefloatarray declaration.
#
# The category rides the `status` verb, which this harness grew for exactly this
# check: `decode` returns 1 for every non-OK sofab_ret_t, so exit status alone
# also accepts a wrongly INCOMPLETE verdict -- and INCOMPLETE is what a corelib
# that mis-routes step 3 into the skip reports the moment it walks off the end of
# the shorter payload. corelib-c does distinguish the two codes; `status` prints
# which one on line 1.
#
# Run on BOTH decode surfaces. The verdict is the corelib's, taken at the
# fixlen_word, and several corelibs reach that word twice -- one arm for a
# whole-buffer decode and a separate one for the chunked path -- so a table that
# only ever ran the one-shot verb passes with the streaming copy mutated. This is
# the sweep the shared-vector and growth drivers beside it already do.
echo "==> a string/blob/reserved fixlen-array subtype is INVALID (generator#411)"
for surface in decode streamdecode; do
    if [ "$surface" = decode ]; then FA_CAT="--status-verb status"; else FA_CAT=""; fi
    python3 "$ROOT/tests/conformance/lib/check_fixlen_array_subtype.py" "c" \
        --schema "$EXAMPLE" --message '' --verb "$surface" $FA_CAT \
        -- "$WORK/proj/harness/harness"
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
OUT=$("$WORK/proj/harness/harness" decode < "$WORK/skipped_occ_array.bin") \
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
OUT=$("$WORK/proj/harness/harness" decode < "$WORK/skipped_occ_struct.bin") \
    || { echo "FAIL: mis-typed later occurrence must decode, not error"; exit 1; }
echo "$OUT" | grep -q '"nestedstring":"x"' || { echo "FAIL: skipped occurrence must not clear the struct (nestedstring \"x\" lost); got: $OUT"; exit 1; }
echo "==> skipped occurrence keeps struct OK"

# issue #128: a scalar/struct-field blob carries a used-length, so every length
# 0..maxlen round-trips byte-exactly — including an all-zero blob (previously
# dropped to empty) and a single 0x00 (previously collapsed). Blobs are skipped by
# the shared-vector harness (scalarJSON), so this is the dedicated blob gate.
echo "==> M3b: sized-blob round-trips every length 0..maxlen (issue #128)"
cat > "$WORK/blob.yaml" <<'YAML'
version: 1
messages:
  Blob: { payload: { b: { id: 0, type: blob, maxlen: 4 } } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c --in "$WORK/blob.yaml" --out "$WORK/blobproj" >/dev/null )
make -C "$WORK/blobproj" SOFAB_C_CORELIB="$CORELIB" >/dev/null
BH="$WORK/blobproj/harness/harness"
# An empty blob (used_len 0) is omitted -> 0-byte wire (can't be re-fed: the
# corelib asserts datalen>0), so assert the omission rather than round-trip it.
n=$(printf '{"b":[]}' | "$BH" encode | wc -c)
[ "$n" -eq 0 ] || { echo "FAIL: empty blob must encode to 0 bytes, got $n"; exit 1; }
# Every non-empty length round-trips byte-exactly, incl. a single 0x00 and an
# all-zero full-capacity blob (both previously dropped/collapsed).
for want in '[0]' '[0,0,0,0]' '[255]' '[1,2,3]' '[1,2,3,4]'; do
    got=$(printf '{"b":%s}' "$want" | "$BH" encode | "$BH" decode)
    echo "$got" | grep -q "\"b\":$(printf '%s' "$want" | sed 's/[][]/\\&/g')" \
        || { echo "FAIL: blob $want round-tripped as $got (issue #128)"; exit 1; }
done
echo "==> sized-blob length round-trips OK"

# issue #130: a blob *array* element is a sized blob too — each element keeps its
# exact length, incl. an all-zero element and an empty element in the middle (a
# used_len-0 element is omitted by index, so gaps round-trip in place).
echo "==> M3c: sized blob-array elements round-trip every length (issue #130)"
cat > "$WORK/barr.yaml" <<'YAML'
version: 1
messages:
  Barr: { payload: { a: { id: 0, type: array, items: { type: blob, count: 3, maxlen: 4 } } } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c --in "$WORK/barr.yaml" --out "$WORK/barrproj" >/dev/null )
make -C "$WORK/barrproj" SOFAB_C_CORELIB="$CORELIB" >/dev/null
AH="$WORK/barrproj/harness/harness"
for want in '[[1],[2,3],[4,5,6,7]]' '[[0],[0,0,0,0],[255]]' '[[9],[],[7,7]]'; do
    got=$(printf '{"a":%s}' "$want" | "$AH" encode | "$AH" decode)
    echo "$got" | grep -q "\"a\":$(printf '%s' "$want" | sed 's/[][]/\\&/g')" \
        || { echo "FAIL: blob array $want round-tripped as $got (issue #130)"; exit 1; }
done
echo "==> sized blob-array round-trips OK"

# Over-count scalar array (generator#100): someuintarray declares count: 4
# (id 15 -> header 0x7b = 15<<3 | unsigned-array). 5 wire elements MUST be
# INVALID per MESSAGE_SPEC 3+7 (the C reference already rejects: the object
# descriptor binds capacity N and the istream returns SOFAB_RET_E_INVALID_MSG);
# exactly 4 still decode.
echo "==> over-count scalar array must reject (generator#100)"
printf '\173\005\001\002\003\004\005' > "$WORK/overcount.bin"
printf '\173\004\001\002\003\004' > "$WORK/control.bin"
if "$WORK/proj/harness/harness" decode < "$WORK/overcount.bin" >/dev/null 2>&1; then
    echo "FAIL: over-count scalar array (5 > count 4) must be INVALID"; exit 1
fi
"$WORK/proj/harness/harness" decode < "$WORK/control.bin" >/dev/null || { echo "FAIL: control (count == 4) must decode"; exit 1; }
echo "==> over-count reject OK"

echo "==> M5: default omission is byte-exact sparse (non-zero scalar + string defaults)"
# The C backend emits a const default image + SOFAB_OBJECT_DESCR_WITH_DEFAULTS, so
# a field equal to its (possibly non-zero) schema default is dropped from the wire
# and reconstructed from the default on decode. This gates that end-to-end against
# the real corelib — with a zero-baseline encoder every field below would serialize.
cat > "$WORK/defmsg.yaml" <<'YAML'
version: 1
messages:
  DefMsg:
    payload:
      a:     { id: 0, type: u32, default: 7 }
      b:     { id: 1, type: i32, default: 10 }
      flag:  { id: 2, type: boolean, default: true }
      label: { id: 3, type: string, maxlen: 16, default: "hi" }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c --in "$WORK/defmsg.yaml" --out "$WORK/defproj" )
make -C "$WORK/defproj" SOFAB_C_CORELIB="$CORELIB" >/dev/null
DH="$WORK/defproj/harness/harness"

# Every field at its default -> empty payload (nothing serialized).
n=$(printf '%s' '{"a":7,"b":10,"flag":true,"label":"hi"}' | "$DH" encode | wc -c)
[ "$n" -eq 0 ] || { echo "FAIL: all-default message must encode to 0 bytes, got $n"; exit 1; }

# A field overriding its default is on the wire; the omitted defaults are
# reconstructed on decode (proves "absent == default", not "absent == zero").
RT=$(printf '%s' '{"a":99,"b":10,"flag":true,"label":"hi"}' | "$DH" encode | "$DH" decode)
echo "$RT" | grep -q '"a":99'        || { echo "FAIL: overridden field lost"; exit 1; }
echo "$RT" | grep -q '"b":10'        || { echo "FAIL: omitted default b not reconstructed"; exit 1; }
echo "$RT" | grep -q '"flag":true'   || { echo "FAIL: omitted default flag not reconstructed"; exit 1; }
echo "$RT" | grep -q '"label":"hi"'  || { echo "FAIL: omitted default string not reconstructed"; exit 1; }

# A value differing from a non-zero default is serialized (bool default true -> false).
n=$(printf '%s' '{"a":7,"b":10,"flag":false,"label":"hi"}' | "$DH" encode | wc -c)
[ "$n" -gt 0 ] || { echo "FAIL: value != non-zero default must be on the wire"; exit 1; }

# A non-default string is serialized and round-trips (exercises the string compare).
RT=$(printf '%s' '{"a":7,"b":10,"flag":true,"label":"hey"}' | "$DH" encode | "$DH" decode)
echo "$RT" | grep -q '"label":"hey"' || { echo "FAIL: non-default string not round-tripped"; exit 1; }
echo "==> default omission byte-exact OK"

echo "==> M4: backend tests against the corelib (build tests, ...)"
run_backend_tests generators/c SOFAB_C_CORELIB "$CORELIB"

echo "==> corpus + realworld: every definition compiles"
# BIG descriptor profile so wide field ids (up to 2^31-1) fit the descriptor.
built=0; nosrc=0; refused=0
for def in "$ROOT"/tests/matrix/corpus/defs/*.yaml "$ROOT"/examples/messages/realworld/*.yaml; do
    name=$(basename "$def" .yaml)
    # no_maxlen, seq_elements_dyn and array_lengths_dyn are deliberately-unbounded
    # schemas (dynamic-path coverage for heap targets); the heapless C target
    # requires bounds on every field, so none is a valid C input — the refusal is
    # asserted by assert_unbounded_rejected below. Their bounded counterparts
    # (seq_elements, nested_rows, array_lengths) are compiled here, so the C
    # target keeps its wrapper-element and array-length coverage.
    case "$name" in no_maxlen | seq_elements_dyn | array_lengths_dyn) refused=$((refused + 1)); continue ;; esac
    ( cd "$ROOT" && go run ./cmd/sofabgen --lang c --in "$def" --out "$WORK/corpus/$name" >/dev/null )
    emitted=0
    for c in "$WORK"/corpus/"$name"/*.c; do
        # The C target emits its types per message, so a $defs-only file
        # (realworld/common.yaml, diagnostics.yaml) emits no source at all; the
        # project block below builds what it does emit, its harness.
        [ -e "$c" ] || continue
        emitted=1
        # $WARNFLAGS (-Werror), because the defects this loop exists to catch are DIAGNOSTICS,
        # not hard errors: an unsuffixed decimal constant above INT64_MAX has no
        # type under C11 6.4.4.1, and GCC accepts it as an extension with a mere
        # "integer constant is so large that it is unsigned" (generator#480). Every
        # corpus definition plus the realworld example was swept under these flags
        # before they were tightened: all clean.
        # -O2 for the diagnostics that only run with the optimiser's flags on
        # (-Wstrict-aliasing, -Wmaybe-uninitialized); an unoptimised build skips them.
        gcc -std=c99 -O2 $WARNFLAGS -DSOFAB_OBJECT_DESCR_PROFILE=3 -I"$INC" -I"$WORK/corpus/$name" -c "$c" -o /dev/null \
            || { echo "FAIL: corpus def $name did not compile"; exit 1; }
    done
    if [ "$emitted" -eq 1 ]; then built=$((built + 1)); else nosrc=$((nosrc + 1)); fi
done
echo "==> corpus compiles ($built of $((built + nosrc + refused)) corpus and realworld definitions; $refused refused as unbounded, asserted below; $nosrc emit no source)"

# The loop above builds as C99, where the words C23 added (`nullptr`, `typeof`,
# `constexpr`, ...) are plain identifiers, so a missing entry in cKeywords would
# pass it. A user may build the generated code as C23: the keyword corpus is
# built once more under that standard (-std=c2x, which GCC 13 already knows).
gcc -std=c2x -O2 $WARNFLAGS -DSOFAB_OBJECT_DESCR_PROFILE=3 -I"$INC" -I"$WORK/corpus/keywords" \
    -c "$WORK/corpus/keywords/keywords_sofab.c" -o /dev/null \
    || { echo "FAIL: corpus def keywords did not compile as C23"; exit 1; }
echo "==> keyword corpus compiles as C23"

# Every corpus and realworld file as emit:project, harness included, under the
# exported $WARNFLAGS: the harness is generated code too, and the loop above
# compiles only the generated types. A schema with no message is where the
# harness has least to do -- and where an unused bench variable, or a dispatch on
# a first message that does not exist, would hide. The corpus half is what the
# realworld files cannot reach: a field named after a C keyword got the escaped
# member in the types and the raw schema name in the harness's JSON helpers
# (`o->return`), which is a hard error and was invisible while only the types
# were built (generator#583).
echo "==> corpus + realworld: every file builds as a project, harness included"
rm -f "$WORK/corpus.tally"
built=0; refused=0
for def in "$ROOT"/tests/matrix/corpus/defs/*.yaml "$ROOT"/examples/messages/realworld/*.yaml; do
    name=$(basename "$def" .yaml)
    # The same deliberately-unbounded definitions the compile loop above skips:
    # the heapless C target requires a bound on every field, so none of them is a
    # valid C input.
    case "$name" in
    no_maxlen | seq_elements_dyn | array_lengths_dyn)
        corpus_roundtrip C c "$def" "$WORK/corpus.tally" \
            --exclude-all "unbounded fields: the heapless C target requires a bound on every field"
        refused=$((refused + 1))
        continue ;;
    esac
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c --in "$def" --out "$WORK/rwproj/$name" >/dev/null )
    # BIG descriptor profile, like the compile loop: ids_and_meta.yaml carries
    # field ids past the default profile's id width and its generated header
    # #errors out without it.
    make -C "$WORK/rwproj/$name" SOFAB_C_CORELIB="$CORELIB" \
        CFLAGS="-DSOFAB_OBJECT_DESCR_PROFILE=3" >/dev/null \
        || { echo "FAIL: $name did not build as a project"; exit 1; }
    # ...and run: every message of the definition, encoded and decoded on both
    # surfaces (generator#655).
    corpus_roundtrip C c "$def" "$WORK/corpus.tally" -- "$WORK/rwproj/$name/harness/harness"
    built=$((built + 1))
done
echo "==> projects build ($built of $((built + refused)) corpus and realworld files; $refused refused as unbounded, asserted below)"
corpus_roundtrip_summary C "$WORK/corpus.tally"

# corelib feature-subset configs. corelib-c-cpp can be built with SOFAB_DISABLE_*
# macros to drop wire types for a smaller footprint. The generated code guards
# every feature it uses with an #error, so a definition that avoids the disabled
# feature must still build against that stripped corelib. Each row pairs a set of
# disable macros with a definition that uses only the features left enabled.
#
# The rows are BUILT, LINKED AND RUN (generator#659): the project harness is built
# once with the flags (the corelib sources too -- the Makefile hands CFLAGS to
# every translation unit) and once without, then check_feature_subset.py shows
# that the features left on work (stripped and full builds write the same bytes
# and read each other's) and that a wire type that was compiled out is INVALID at
# an unknown id, where the full build skips it (CORELIB_PLAN S5.2.2, S6.2.2: a
# type loss is refused, not skipped). The shared vectors are deliberately not run
# on a stripped build: S6.2.2 measures conformance on the full build.
echo "==> corelib feature-subset configs: generated C builds and runs against each"
FS="$ROOT/tests/conformance/lib/check_feature_subset.py"
printf 'generic: { emit: project }\ntargets: { c: { symbol_prefix: sofab_ } }\n' > "$WORK/fs-proj.yaml"
# A failing --list inside a for-word-list would leave the loop empty and the leg
# green, so capture it first and demand the whole set.
rows=$(python3 "$FS" --list c) || { echo "FAIL: check_feature_subset.py --list c failed"; exit 1; }
[ "$(echo $rows | wc -w)" -eq 6 ] || { echo "FAIL: expected 6 c feature-subset rows, got: $rows"; exit 1; }
for row in $rows; do
    flags=$(python3 "$FS" --flags "$row")
    python3 "$FS" --schema "$row" > "$WORK/sub_$row.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/fs-proj.yaml" --lang c --in "$WORK/sub_$row.yaml" --out "$WORK/sub_$row" >/dev/null )
    cp -r "$WORK/sub_$row" "$WORK/subfull_$row"
    make -C "$WORK/subfull_$row" SOFAB_C_CORELIB="$CORELIB" >/dev/null \
        || { echo "FAIL: [$row] the full build of the subset schema did not build"; exit 1; }
    make -C "$WORK/sub_$row" SOFAB_C_CORELIB="$CORELIB" CFLAGS="$flags" >/dev/null \
        || { echo "FAIL: [$row] generated C did not build against the corelib subset ($flags)"; exit 1; }
    python3 "$FS" c "$row" --full "$WORK/subfull_$row/harness/harness" \
        -- "$WORK/sub_$row/harness/harness" || exit 1
done

echo "==> negative: a guard fires when a used feature is disabled in the corelib"
# (the full example uses every feature; each disable macro must trip its #error)
for flag in FIXLEN_SUPPORT ARRAY_SUPPORT SEQUENCE_SUPPORT FP64_SUPPORT INT64_SUPPORT; do
    if gcc -std=c99 -DSOFAB_OBJECT_DESCR_PROFILE=3 -DSOFAB_DISABLE_$flag -I"$INC" -I"$WORK/gen" \
            -c "$WORK"/gen/myfirstmessage_sofab.c -o /dev/null 2>/dev/null; then
        echo "FAIL: expected a capability-guard #error with $flag disabled"
        exit 1
    fi
done
echo "==> all guards fired as expected"

# The C object model has no dynamic containers, so an unbounded string/blob/array
# (no maxlen/count) is a hard generation error naming the field — not a silently
# invented char[1]/T[0] that then rejects every real message at runtime (#104).
# There is no allow_dynamic escape for C.
echo "==> negative: unbounded fields are rejected at generate time (generator#104)"
neg_reject() {  # label  yaml
    name=$1; yaml=$2
    printf '%s' "$yaml" > "$WORK/neg_$name.yaml"
    if ( cd "$ROOT" && go run ./cmd/sofabgen --lang c --in "$WORK/neg_$name.yaml" --out "$WORK/neg_$name" >"$WORK/neg_$name.out" 2>&1 ); then
        echo "FAIL: [$name] unbounded field should be rejected"; exit 1
    fi
    grep -q 'has no' "$WORK/neg_$name.out" || { echo "FAIL: [$name] error should name the missing bound:"; cat "$WORK/neg_$name.out"; exit 1; }
    if grep -q 'allow_dynamic' "$WORK/neg_$name.out"; then
        echo "FAIL: [$name] C has no allow_dynamic escape:"; cat "$WORK/neg_$name.out"; exit 1
    fi
    echo "   [$name] rejected: $(grep -o 'field .* has no [a-z ]*' "$WORK/neg_$name.out" | head -1)"
}
neg_reject string       'version: 1
messages: { m: { payload: { s: { id: 0, type: string } } } }'
neg_reject nativearray  'version: 1
messages: { m: { payload: { a: { id: 0, type: array, items: { type: u32 } } } } }'
assert_unbounded_rejected c "" C
echo "==> unbounded fields correctly rejected"

# Declared integer width is a VALIDITY bound (MESSAGE_SPEC S7.1 + documentation#32,
# generator#266, Crucible F-0033 / codegen defect G-0026). A value outside the
# declared width is INVALID: it MUST NOT be masked to the width, and MUST NOT be
# kept. someu8 is id 0 (header 0x00 = 0<<3 | unsigned), someu16 is id 1 (0x08).
#   00 ff 7f = 16383 into a u8 -- the reported reproducer
#   00 80 02 = 256   into a u8 -- one past the width
#   08 f0 a2 04 = 70000 into a u16
#   00 ff 01 = 255   into a u8 -- the in-range control: must decode and keep 255
# c is EXEMPT from the generator-side fix -- its descriptor-driven store already
# carries the declared width to the corelib, which rejects there, and that is why
# generator#266 lists every backend BUT c and cpp-c-cpp. These vectors pin that
# already-correct behaviour so it cannot regress unnoticed.
echo "==> over-width scalar must be INVALID (S7.1, generator#266 -- c was already conformant)"
printf '\000\377\177'     > "$WORK/w_u8_16383.bin"
printf '\000\200\002'     > "$WORK/w_u8_256.bin"
printf '\010\360\242\004' > "$WORK/w_u16_70000.bin"
printf '\000\377\001'     > "$WORK/w_u8_255_ctl.bin"
for v in w_u8_16383 w_u8_256 w_u16_70000; do
    if "$WORK/proj/harness/harness" decode < "$WORK/$v.bin" >/dev/null 2>&1; then
        echo "FAIL: $v must be INVALID (S7.1) -- neither masked to the width nor kept"; exit 1
    fi
done
OUT=$("$WORK/proj/harness/harness" decode < "$WORK/w_u8_255_ctl.bin") || { echo "FAIL: in-range control 255 must decode"; exit 1; }
echo "$OUT" | tr -d ' ' | grep -q '"someu8":255' || { echo "FAIL: control must keep 255 exactly; got: $OUT"; exit 1; }
echo "==> declared-width reject OK"

# The verdict AND the decoded value must not depend on where the chunks were cut
# (CORELIB_PLAN S5.2/S6.0/S5.2.3, generator#413, #648). Every fixture the blocks
# above built, rejects and controls alike, plus the two truncations below, is fed
# through the streaming decoder at six chunk sizes (1, 2, 3, 5, 16 and the whole
# message) and must equal the unchunked streaming answer. streaming_check.c keeps
# what a JSON-printing harness cannot reach: the encode-through-a-sink half and
# in-memory values.
echo "==> a chunk boundary must not change the verdict or the value (generator#413, #648)"
printf '\173\006\001\002' > "$WORK/overcount_trunc.bin"   # count 6 > 4, then EOF
printf '\173\004\001\002' > "$WORK/incount_trunc.bin"     # count 4, two elements, then EOF
python3 "$ROOT/tests/conformance/lib/check_chunk_invariance.py" "c" \
    --message myfirstmessage --expect 18 \
    "$WORK/control.bin" "$WORK/overcount.bin" \
    "$WORK/overcount_trunc.bin" "$WORK/incount_trunc.bin" \
    "$WORK/overindex.bin" "$WORK/overindex_control.bin" \
    "$WORK/wiremismatch.bin" "$WORK/wiremismatch_control.bin" \
    "$WORK/fixsubtype.bin" "$WORK/fixsubtype_control.bin" \
    "$WORK/reopen_struct.bin" "$WORK/reopen_array.bin" \
    "$WORK/skipped_occ_array.bin" "$WORK/skipped_occ_struct.bin" \
    "$WORK/w_u8_16383.bin" "$WORK/w_u8_256.bin" "$WORK/w_u16_70000.bin" "$WORK/w_u8_255_ctl.bin" \
    -- "$WORK/proj/harness/harness"

# An `enum` and a `bitfield` are bound by the WIDTH their declaration implies
# (MESSAGE_SPEC §1, doc `382159e`, PR #95, generator#516): for an enum the
# smallest SIGNED type holding every declared constant, for a bitfield the
# smallest UNSIGNED type holding its highest declared `pos`. A value INSIDE that
# width is valid even when the schema names no constant for it and even when it
# carries an undeclared bit; only a value outside it is malformed input and MUST
# be reported INVALID (§7.1), and it is never masked to the width -- masking
# would turn malformed-looking input into a DECLARED combination and report it
# Ok.
#
# One shared driver for all eleven suites (ARCHITECTURE §12): it prints its own
# schema and forges its own bytes, probing both kinds at all six positions --
# scalar, native array element, struct member, struct-array member, union member
# and matrix row. The declarations are GAPPED on purpose (the enum declares
# {0,1,2,10}, the bitfield positions 0, 1 and 3), which under the width rule is
# what the ACCEPTING rows are made of: 5 between the constants and 4 on the
# undeclared bit MUST decode and keep their exact value, so a decoder still
# carrying the withdrawn set/mask bound fails exactly those two rows and passes
# everything else here.
#
# This backend emits no inline guard for either kind and needs none, for the same
# reason the scalar width above needs none: the enum is backed by the smallest
# signed C type its constants fit (int8_t here) and the bitfield by the smallest
# unsigned one its highest `pos` fits (uint8_t), so the descriptor hands
# sofab_istream_read_field a destination whose SIZE *is* the §1 bound, and
# istream.c's _FITS_SIGNED_CHECK / _FITS_UNSIGNED_CHECK refuse everything outside
# it. What this leg pins is therefore the descriptor the generator hands over --
# the behaviour is the corelib's, and it can only stay correct while the emitted
# storage width keeps matching the declared one.
#
# NO cell is declined. Every position the driver offers compiles and answers
# here, the enum MATRIX row included -- the one cell both C++ legs decline,
# because there a row of scoped enums has no sofab::readArray overload. The C
# object model has no such gap: the row is a plain int8_t[3] the descriptor
# describes like any other.
#
# Both surfaces name the CATEGORY rather than resting on exit status, so a crash
# or a safety-checked abort cannot score as a correct rejection. On `decode` the
# channel is the `status` verb, which runs the same one-shot decode and prints
# its sofab_ret_t by name; `status` cannot serve the streaming row -- it would
# assert the one-shot decoder's verdict twice and the chunked decoder's never --
# so that arm matches the streaming harness's own error line instead. Every
# payload the driver forges is COMPLETE, so an INCOMPLETE could never explain a
# rejection either.
echo "==> enum/bitfield: the declared width is the bound (MESSAGE_SPEC §1, generator#516)"
printf 'version: 1\nmessages:\n' > "$WORK/closed.yaml"
python3 "$ROOT/tests/conformance/lib/check_declared_width_kinds.py" --emit-schema >> "$WORK/closed.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c \
    --in "$WORK/closed.yaml" --out "$WORK/closed" )
make -C "$WORK/closed" SOFAB_C_CORELIB="$CORELIB" >/dev/null
python3 "$ROOT/tests/conformance/lib/check_declared_width_kinds.py" "c" \
    --status-verb status \
    --stream-verb streamdecode --stream-invalid-pattern 'decode error: INVALID' \
    -- "$WORK/closed/harness/harness"

echo "==> shared-vector decode conformance (skip matrix)"
# generator#444: each vector's DENSE bytes fed into a message that declares u64
# on the anchors and nothing else, so every other field on the wire is an unknown
# id or a MESSAGE_SPEC S7.3 wire-type mismatch and must be SKIPPED -- with the
# anchor behind it still exact.
#
# --max-id: corelib-c-cpp's default SOFAB_OBJECT_DESCR_PROFILE holds a 16-bit
# field id, so the one anchor at 100001 cannot be declared here. It is not lost
# coverage of the vector -- the id simply joins the ids being skipped, and
# skip_large_id still has to decode cleanly past its three-byte header varint.
printf 'version: 1\nmessages:\n' > "$WORK/vecskip.yaml"
python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" --emit-schema --max-id 65535 \
    >> "$WORK/vecskip.yaml"
# The encode-side messages (generator#650), same ceiling: `id_max` and
# `id_max_32bit` cannot be declared here and are excluded, by name, in the run.
python3 "$ROOT/tests/conformance/lib/check_vectors_encode.py" --emit-schema --max-id 65535 \
    "$CORELIB/assets/test_vectors.json" >> "$WORK/vecskip.yaml"
# The NaN messages, printed by the driver that asserts against them.
python3 "$ROOT/tests/conformance/lib/check_nan.py" --emit-schema >> "$WORK/vecskip.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c \
    --in "$WORK/vecskip.yaml" --out "$WORK/vecskip" )
make -C "$WORK/vecskip" SOFAB_C_CORELIB="$CORELIB" >/dev/null
#
# Run on BOTH decode surfaces. `streamdecode` drips the message in ONE BYTE PER
# feed, so every position inside every skipped payload becomes a suspend/resume
# boundary; that is where a resync bug the single-buffer path hides shows up
# (generator#456).
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" \
        "$CORELIB/assets/test_vectors.json" "C" --max-id 65535 --mode "$surface" \
        -- "$WORK/vecskip/harness/harness"
done

# Every NaN goes back out as the canonical one and every other value unchanged
# (CORELIB_PLAN §4.6), for fp32 and fp64: bytes -> object -> bytes, no JSON.
echo "==> NaN round-trip (CORELIB_PLAN §4.6)"
python3 "$ROOT/tests/conformance/lib/check_nan.py" "C" \
    -- "$WORK/vecskip/harness/harness"

# ...and the VALUES: the same dense bytes into the message the encode driver derives
# from each vector, every decoded field compared with the vector's `fields`
# (generator#651). The skip matrix above reads u64 only. Same ceiling as above.
echo "==> shared-vector typed decode conformance"
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" --typed \
        "$CORELIB/assets/test_vectors.json" "C" --max-id 65535 --mode "$surface" \
        -- "$WORK/vecskip/harness/harness"
done

# The shared header-ceiling and invalid-UTF-8 tables (generator#651). C is a
# footprint profile: it has no receiver caps, so the rows that need `receiver_caps`
# are skipped by name and the schema-bounded rows (INVALID at the length word, with
# their in-bound controls) run, top level and nested. The project is built STRICT:
# corelib-c-cpp defaults SOFAB_STRICT_UTF8 OFF and CORELIB_PLAN S6.4.2 requires the
# check-ON configuration to be tested, which is the one invalid_utf8 needs. C
# strings are byte containers, so the encode half runs as well. The category
# channel is `status` on the one-shot surface and the `decode error:` text on the
# chunked one.
echo "==> header ceilings and invalid UTF-8, from the shared vector tables (generator#651)"
TABLES="$CORELIB/assets/test_vectors.json"
tables_schema "$TABLES" "$WORK/tables.yaml" --without receiver_caps
cat > "$WORK/tables-proj.yaml" <<YAML
generic: $TABLES_GENERIC
targets: { c: { symbol_prefix: sofab_ } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/tables-proj.yaml" --lang c \
    --in "$WORK/tables.yaml" --out "$WORK/tablesproj" >/dev/null )
make -C "$WORK/tablesproj" SOFAB_C_CORELIB="$CORELIB" CFLAGS="-DSOFAB_STRICT_UTF8=1" >/dev/null
TH="$WORK/tablesproj/harness/harness"
python3 "$ROOT/tests/conformance/lib/check_header_limits.py" "$TABLES" "c" --without receiver_caps \
    --status-verb status -- "$TH"
python3 "$ROOT/tests/conformance/lib/check_header_limits.py" "$TABLES" "c" --without receiver_caps \
    --verb streamdecode --marker finish --invalid-name INVALID --limit-name LIMIT_EXCEEDED \
    --invalid-pattern 'decode error: INVALID\b' \
    --limit-pattern 'decode error: LIMIT_EXCEEDED' -- "$TH"
python3 "$ROOT/tests/conformance/lib/check_invalid_utf8.py" "$TABLES" "c" \
    --status-verb status --encode -- "$TH"
python3 "$ROOT/tests/conformance/lib/check_invalid_utf8.py" "$TABLES" "c" \
    --verb streamdecode --invalid-pattern 'decode error: INVALID\b' \
    --limit-pattern 'decode error: LIMIT_EXCEEDED' --encode -- "$TH"

# ...and the encode direction (generator#650): every vector that is not decode-only
# by design, byte for byte against its `serialized_sparse` column.
echo "==> shared-vector encode conformance"
python3 "$ROOT/tests/conformance/lib/check_vectors_encode.py" \
    "$CORELIB/assets/test_vectors.json" "C" --max-id 65535 --inf-json overflow \
    -- "$WORK/vecskip/harness/harness"

# The descriptor profiles, RUN (generator#659). Every leg above builds with the
# default MEDIUM profile, which holds a 16-bit field id (hence --max-id 65535);
# SOFAB_OBJECT_DESCR_PROFILE changes the width of the id, offset and size in every
# descriptor entry, so the other two are different generated tables read by
# different corelib code and each gets its own runtime leg.
#
# BIG (3) holds the largest id, so the vector drivers run WITHOUT --max-id: the
# anchor at 100001 and the `id_max` vectors are declared and read, and the whole
# vector file is checked on all three drivers and both decode surfaces.
echo "==> descriptor profile BIG: shared vectors without --max-id (generator#659)"
printf 'version: 1\nmessages:\n' > "$WORK/vecbig.yaml"
python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" --emit-schema >> "$WORK/vecbig.yaml"
python3 "$ROOT/tests/conformance/lib/check_vectors_encode.py" --emit-schema \
    "$CORELIB/assets/test_vectors.json" >> "$WORK/vecbig.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c \
    --in "$WORK/vecbig.yaml" --out "$WORK/vecbig" >/dev/null )
make -C "$WORK/vecbig" SOFAB_C_CORELIB="$CORELIB" CFLAGS="-DSOFAB_OBJECT_DESCR_PROFILE=3" >/dev/null \
    || { echo "FAIL: the vector schema did not build under the BIG descriptor profile"; exit 1; }
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" \
        "$CORELIB/assets/test_vectors.json" "C [BIG]" --mode "$surface" \
        -- "$WORK/vecbig/harness/harness"
    python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" --typed \
        "$CORELIB/assets/test_vectors.json" "C [BIG]" --mode "$surface" \
        -- "$WORK/vecbig/harness/harness"
done
python3 "$ROOT/tests/conformance/lib/check_vectors_encode.py" \
    "$CORELIB/assets/test_vectors.json" "C [BIG]" --inf-json overflow \
    -- "$WORK/vecbig/harness/harness"

# SMALL (1) holds an 8-bit id, offset and size, so a schema must keep every field
# id and every struct's byte size within 255. Two legs. The shared skip matrix runs
# with --max-id 255 on both decode surfaces. The typed-decode and encode vectors do
# not: the file's `composite` vector alone is a 336-byte struct, which SMALL refuses
# at compile time by design, and both drivers fail a run that has no composite
# vector rather than drop it quietly. So the corpus and realworld definitions are
# the SMALL value round trip: each builds as a project under SMALL and every
# message is encoded and decoded on both surfaces. A definition the profile cannot
# hold is excluded by name, and only after its build log shows the profile's own
# ceiling check as the reason -- any other build failure is a failure.
echo "==> descriptor profile SMALL: skip matrix and corpus round trip (generator#659)"
printf 'version: 1\nmessages:\n' > "$WORK/vecsmall.yaml"
python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" --emit-schema --max-id 255 >> "$WORK/vecsmall.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c \
    --in "$WORK/vecsmall.yaml" --out "$WORK/vecsmall" >/dev/null )
make -C "$WORK/vecsmall" SOFAB_C_CORELIB="$CORELIB" CFLAGS="-DSOFAB_OBJECT_DESCR_PROFILE=1" >/dev/null \
    || { echo "FAIL: the skip-matrix schema did not build under the SMALL descriptor profile"; exit 1; }
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" \
        "$CORELIB/assets/test_vectors.json" "C [SMALL]" --max-id 255 --mode "$surface" \
        -- "$WORK/vecsmall/harness/harness"
done
rm -f "$WORK/small.tally"
for def in "$ROOT"/tests/matrix/corpus/defs/*.yaml "$ROOT"/examples/messages/realworld/*.yaml; do
    name=$(basename "$def" .yaml)
    case "$name" in
    no_maxlen | seq_elements_dyn | array_lengths_dyn)
        corpus_roundtrip "C [SMALL]" c "$def" "$WORK/small.tally" \
            --exclude-all "unbounded fields: the heapless C target requires a bound on every field"
        continue ;;
    esac
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c --in "$def" --out "$WORK/smallproj/$name" >/dev/null )
    if make -C "$WORK/smallproj/$name" SOFAB_C_CORELIB="$CORELIB" \
            CFLAGS="-DSOFAB_OBJECT_DESCR_PROFILE=1" >"$WORK/smallproj/$name.log" 2>&1; then
        corpus_roundtrip "C [SMALL]" c "$def" "$WORK/small.tally" -- "$WORK/smallproj/$name/harness/harness"
    elif grep -q 'field_exceeds_the_SOFAB_OBJECT_DESCR_PROFILE_id_offset_or_size_ceiling' "$WORK/smallproj/$name.log"; then
        corpus_roundtrip "C [SMALL]" c "$def" "$WORK/small.tally" \
            --exclude-all "a field id, offset or size exceeds the SMALL descriptor ceiling (255)"
    else
        cat "$WORK/smallproj/$name.log"
        echo "FAIL: $name did not build under the SMALL descriptor profile, and not for its ceiling"; exit 1
    fi
done
corpus_roundtrip_summary "C [SMALL]" "$WORK/small.tally"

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
# merged a wrapper row where this target replaced it.
#
# This target needed no generator change for §7.4 and still needs none: the
# `fixed_seq` flag the generator already emits for every wrapper array is what
# lets object.c reset a wrapper's slots on open while structs and unions keep
# merging (corelib-c-cpp#101). What was missing was the CHECK -- the behaviour was
# asserted in ARCHITECTURE and measured nowhere, on the one target whose §7.4
# answer lives entirely in a descriptor kind and a library switch.
echo "==> §7.4 repeated id: wrappers replace, scopes merge (generator#523)"
printf 'version: 1\nmessages:\n' > "$WORK/repeated.yaml"
python3 "$ROOT/tests/conformance/lib/check_repeated_id.py" --emit-schema >> "$WORK/repeated.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c \
    --in "$WORK/repeated.yaml" --out "$WORK/repeated" )
make -C "$WORK/repeated" SOFAB_C_CORELIB="$CORELIB" >/dev/null
python3 "$ROOT/tests/conformance/lib/check_repeated_id.py" "C" \
    -- "$WORK/repeated/harness/harness"

# MESSAGE_SPEC §4.2 / §7.4.1 (generator#608): a union holds exactly ONE option.
# A fresh one holds default_id at that option's default; a held option other
# than default_id is written even at its own default (a struct option as an
# empty frame); on decode the last correctly-typed option wins, a §7.3-skipped
# or unknown id never switches, and several children or re-opened frames are
# legal. On this target all of it is corelib-c-cpp's object walk over the
# SOFAB_OBJECT_DESCR_UNION descriptor the generator emits, so this drives the
# generated type, its default image and the corelib together. The driver forges
# the multi-child / mistyped frames no encoder emits, and prints its own schema.
echo "==> §4.2/§7.4.1 tagged unions: one option held, last option wins (generator#608)"
python3 "$ROOT/tests/conformance/lib/check_union.py" --emit-schema > "$WORK/union.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c \
    --in "$WORK/union.yaml" --out "$WORK/union" )
make -C "$WORK/union" SOFAB_C_CORELIB="$CORELIB" >/dev/null
python3 "$ROOT/tests/conformance/lib/check_union.py" "C" \
    -- "$WORK/union/harness/harness"

# MESSAGE_SPEC §7.3 before §7.1 (generator#627): a mistyped array element past
# the schema `count` is SKIPPED and a correctly typed one is INVALID, at a
# one-level array and at a row of an array of arrays (wrapper, enum, boolean,
# depth 3). The corelib collectors order the two tests themselves; the driver
# keeps every backend's row path to the same order. It prints its own schema.
echo "==> §7.3 before §7.1: a mistyped element past the bound is skipped (generator#627)"
python3 "$ROOT/tests/conformance/lib/check_skip_before_bound.py" --emit-schema > "$WORK/sbb.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c \
    --in "$WORK/sbb.yaml" --out "$WORK/sbb" )
make -C "$WORK/sbb" SOFAB_C_CORELIB="$CORELIB" >/dev/null
python3 "$ROOT/tests/conformance/lib/check_skip_before_bound.py" "C" \
    -- "$WORK/sbb/harness/harness"

# CORELIB_PLAN §4.9/§6.2 (generator#646): MAX_DEPTH is 255.
# This backend leaves nesting to the corelib; the boundary is a property of
# the whole decode path, so it runs the same table.
# Bound and skipped levels together reach 255 and decode with every field after the
# unwind intact; 256 is INVALID, closed or not; 300 shallow unwinds do not
# accumulate depth. The driver builds its own bytes and prints its own schema.
echo "==> MAX_DEPTH 255: bound + skipped levels decode, 256 is INVALID (generator#646)"
python3 "$ROOT/tests/conformance/lib/check_max_depth.py" --emit-schema > "$WORK/deep.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c --in "$WORK/deep.yaml" --out "$WORK/deep" )
make -C "$WORK/deep" SOFAB_C_CORELIB="$CORELIB" >/dev/null
python3 "$ROOT/tests/conformance/lib/check_max_depth.py" "C" \
    --status-verb status --stream-invalid-pattern 'INVALID' \
    -- "$WORK/deep/harness/harness"

# CORELIB_PLAN §4.4 (generator#644): every non-zero boolean reads as true and
# re-encodes as 1, with no width bound -- 2, 256 and 2^64-1 included. The driver
# re-tags the corelib's shared `boolean_tolerant` vectors onto every boolean
# position of its own schema (scalar, array, struct, row, depth-3 row, union arm),
# checks the decode and the re-encode, and prints that schema. Both decode
# surfaces; no vector is skipped.
echo "==> booleans §4.4: non-zero is true, re-encoded as 1 (generator#644)"
python3 "$ROOT/tests/conformance/lib/check_boolean_tolerant.py" --emit-schema > "$WORK/booltol.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c \
    --in "$WORK/booltol.yaml" --out "$WORK/booltol" )
make -C "$WORK/booltol" SOFAB_C_CORELIB="$CORELIB" >/dev/null
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_boolean_tolerant.py" "C" \
        "$CORELIB/assets/test_vectors.json" --verb "$surface" \
        -- "$WORK/booltol/harness/harness"
done

# Nested defaults (generator#609): a default declared inside a struct, at any
# depth and inside a struct array's element, is what absence means -- asserted
# against the driver's own schema, never against this harness's own baseline.
echo "==> nested defaults: absence reads as the schema's defaults (generator#609)"
printf 'version: 1\nmessages:\n' > "$WORK/defaults.yaml"
python3 "$ROOT/tests/conformance/lib/check_defaults.py" --emit-schema >> "$WORK/defaults.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c \
    --in "$WORK/defaults.yaml" --out "$WORK/defaults" )
make -C "$WORK/defaults" SOFAB_C_CORELIB="$CORELIB" >/dev/null
python3 "$ROOT/tests/conformance/lib/check_defaults.py" "C" \
    -- "$WORK/defaults/harness/harness"

# A message with NO fields round-trips (generator#738): MESSAGE_SPEC §2 makes the
# all-default message the empty byte string, so `payload: {}` is a legal schema --
# the ping, the keep-alive -- and nothing in tests/ or examples/ had one, which is
# why eleven backends had eleven answers to it: an abort, a throw, a generator
# panic, a harness that would not compile. The shared driver prints its own schema.
echo "==> empty payload: the ping encodes to nothing and decodes from nothing (generator#738)"
printf 'version: 1\nmessages:\n' > "$WORK/emptypl.yaml"
python3 "$ROOT/tests/conformance/lib/check_empty_payload.py" --emit-schema >> "$WORK/emptypl.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c \
    --in "$WORK/emptypl.yaml" --out "$WORK/emptypl" )
make -C "$WORK/emptypl" SOFAB_C_CORELIB="$CORELIB" >/dev/null
python3 "$ROOT/tests/conformance/lib/check_empty_payload.py" "C" \
    -- "$WORK/emptypl/harness/harness"

# Float defaults (generator#636): a float is compared with its default by bit
# pattern, so -0.0 is written next to a default of 0. The expectations are wire
# byte literals in the driver; its KNOWN_GAP lists what still fails.
echo "==> float default compared by bit pattern (generator#636)"
printf 'version: 1\nmessages:\n' > "$WORK/fdef.yaml"
python3 "$ROOT/tests/conformance/lib/check_float_default.py" --emit-schema >> "$WORK/fdef.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c \
    --in "$WORK/fdef.yaml" --out "$WORK/fdef" )
make -C "$WORK/fdef" SOFAB_C_CORELIB="$CORELIB" >/dev/null
python3 "$ROOT/tests/conformance/lib/check_float_default.py" "C" --backend c \
    -- "$WORK/fdef/harness/harness"

# A native array round-trips at every length, for every element kind
# (generator#550, #643): lengths either side of 16, empty, and 257 elements for
# the unbounded field, all 14 kinds in one message per round. The shared driver
# prints its own schema and runs on both decode surfaces; `streamdecode` drips
# the message, so a long array crosses chunk boundaries.
# Bounded half only: the C target has no heap, so it cannot express the
# unbounded `d_*` fields (tests/matrix/corpus/defs/array_lengths_dyn.yaml).
echo "==> native arrays round-trip at every length, for every element kind (generator#643)"
printf 'version: 1\nmessages:\n' > "$WORK/arrlen.yaml"
python3 "$ROOT/tests/conformance/lib/check_array_lengths.py" --emit-schema --bounded-only >> "$WORK/arrlen.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c \
    --in "$WORK/arrlen.yaml" --out "$WORK/arrlen" )
make -C "$WORK/arrlen" SOFAB_C_CORELIB="$CORELIB" >/dev/null
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_array_lengths.py" "C" --bounded-only --verb "$surface" \
        -- "$WORK/arrlen/harness/harness"
done

# A refusal is terminal (CORELIB_PLAN S5.2): after INVALID the stream, probed again at
# end of input, repeats the refusal and never reports COMPLETE (generator#647). The
# C target has no receiver cap (every field is statically bounded), so this runs the
# driver's --bounded table: a corelib refusal and two schema-bound ones.
echo "==> a refusal is terminal: asking again repeats it (generator#647)"
printf 'version: 1\nmessages:\n' > "$WORK/terminal.yaml"
python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" --emit-schema --bounded >> "$WORK/terminal.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --format=off --config "$WORK/proj.yaml" --lang c \
    --in "$WORK/terminal.yaml" --out "$WORK/terminal" )
make -C "$WORK/terminal" SOFAB_C_CORELIB="$CORELIB" >/dev/null
python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" "c" --bounded \
    --marker finish --invalid-name INVALID --limit-name LIMIT_EXCEEDED \
    -- "$WORK/terminal/harness/harness"

# An over-bound value is refused at encode (ARCHITECTURE §9.6; generator#656): a
# string or blob past `maxlen`, an array past `count`, a scalar past its width.
# The shared driver prints its own schema; its KNOWN_GAP lists what still fails.
echo "==> an over-bound value is refused at encode (generator#656)"
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" --self-test
printf 'version: 1\nmessages:\n' > "$WORK/encbnd.yaml"
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" --emit-schema --bounded-only >> "$WORK/encbnd.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c \
    --in "$WORK/encbnd.yaml" --out "$WORK/encbnd" )
make -C "$WORK/encbnd" SOFAB_C_CORELIB="$CORELIB" >/dev/null
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" "C" --backend c --bounded-only \
    -- "$WORK/encbnd/harness/harness"

# Explicit empty is not absent (MESSAGE_SPEC §2; generator#645): an empty array,
# string or blob whose declared default is non-empty is a value, written as a
# zero-length one and read back empty; `{}` writes nothing and reads back as
# the defaults. The shared driver prints its own schema and asserts the exact
# bytes of each case.
echo "==> explicit empty is not absent (generator#645)"
printf 'version: 1\nmessages:\n' > "$WORK/emptyabs.yaml"
python3 "$ROOT/tests/conformance/lib/check_empty_vs_absent.py" --emit-schema --bounded-only >> "$WORK/emptyabs.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c \
    --in "$WORK/emptyabs.yaml" --out "$WORK/emptyabs" )
make -C "$WORK/emptyabs" SOFAB_C_CORELIB="$CORELIB" >/dev/null
for surface in decode streamdecode; do
    python3 "$ROOT/tests/conformance/lib/check_empty_vs_absent.py" "C" --bounded-only --verb "$surface" \
        -- "$WORK/emptyabs/harness/harness"
done

# Conflict-free names (ARCHITECTURE §8 "Naming", generator#624): the shared
# name-collision schema -- path clashes (m_a beside m.a, a.b_c beside a_b.c, a
# $defs type beside struct_<name>), every role word, fixed, imported and builtin
# name as a message, and a message `stdint` whose header must not shadow
# <stdint.h> through -Igenerated -- must build against the real corelib under the
# strict warning set, harness included, and round-trip message `m`. Generating
# is not enough: the generator exits 0 on broken output. Built twice: with the
# default symbol_prefix, and with `sofab_`, the corelib's own prefix, which puts
# every generated name beside the corelib's in one namespace.
echo "==> conflict-free names: tests/conformance/lib/names.yaml builds and round-trips (generator#624)"
cat > "$WORK/names-default.yaml" <<YAML
generic: { emit: project }
YAML
for cfg in names-default proj; do
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/$cfg.yaml" --lang c \
        --in "$ROOT/tests/conformance/lib/names.yaml" --out "$WORK/names-$cfg" >/dev/null )
    make -C "$WORK/names-$cfg" SOFAB_C_CORELIB="$CORELIB" >/dev/null \
        || { echo "FAIL: names.yaml ($cfg) did not build"; exit 1; }
    NAMES_IN=$(cat "$ROOT/tests/conformance/lib/names.json")
    NAMES_OUT=$(printf '%s' "$NAMES_IN" | "$WORK/names-$cfg/harness/harness" encode m \
        | "$WORK/names-$cfg/harness/harness" decode m) \
        || { echo "FAIL: names.yaml ($cfg): message m did not round-trip"; exit 1; }
    python3 "$ROOT/tests/conformance/lib/json_equal.py" "$NAMES_IN" "$NAMES_OUT" \
        --label "C ($cfg): names.yaml message m round-trips" || exit 1
done
echo "==> names.yaml builds and round-trips (default prefix and sofab_)"

# Default-image forms (generator#741; corelib-c-cpp README "Descriptor limits").
# An object whose defaulted members fit the descriptor's extent byte gets a
# PREFIX image -- only those members in .rodata instead of a copy of the whole
# struct. One whose do not keeps the WHOLE-object image, which carries no extent
# (0 reads as "all of it"); that fallback is what keeps a defaulted
# `string<maxlen: 300>` or `array<u32, count: 64>` compiling at all, since no
# extent value says how far a prefix that long reaches. Both forms have to build
# under the strict warning set AND seed what the schema declares, so each is
# round-tripped from the empty message: every field at its default encodes to
# zero bytes (MESSAGE_SPEC §2), and decoding those zero bytes must hand back the
# defaults the image holds.
echo "==> default image: a prefix, and the whole-object fallback (generator#741)"
cat > "$WORK/defimg.yaml" <<'YAML'
version: 1
messages:
  shortdefaults:
    payload:
      n:    { id: 0, type: u32, default: 4242 }
      flag: { id: 1, type: boolean, default: true }
      note: { id: 2, type: string, maxlen: 8 }
  longdefaults:
    payload:
      text: { id: 0, type: string, maxlen: 300, default: hello }
      n:    { id: 1, type: u32, default: 7 }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/proj.yaml" --lang c \
    --in "$WORK/defimg.yaml" --out "$WORK/defimg" >/dev/null )
grep -q 'SOFAB_OBJECT_DESCR_WITH_PREFIX_DEFAULTS' "$WORK/defimg/generated/shortdefaults_sofab.c" \
    || { echo "FAIL: short defaults did not take the prefix image"; exit 1; }
grep -q 'SOFAB_OBJECT_DESCR_WITH_DEFAULTS' "$WORK/defimg/generated/longdefaults_sofab.c" \
    || { echo "FAIL: a 301-byte prefix must fall back to the whole-object image"; exit 1; }
make -C "$WORK/defimg" SOFAB_C_CORELIB="$CORELIB" >/dev/null \
    || { echo "FAIL: the default-image forms did not build"; exit 1; }
for case in 'shortdefaults {"n":4242,"flag":true,"note":""}' 'longdefaults {"text":"hello","n":7}'; do
    msg=${case%% *}; want=${case#* }
    bytes=$(printf '%s' "$want" | "$WORK/defimg/harness/harness" encode "$msg" | wc -c)
    [ "$bytes" -eq 0 ] || { echo "FAIL: $msg at its defaults encoded $bytes bytes, not 0"; exit 1; }
    got=$(printf '' | "$WORK/defimg/harness/harness" decode "$msg") \
        || { echo "FAIL: $msg did not decode the empty message"; exit 1; }
    python3 "$ROOT/tests/conformance/lib/json_equal.py" "$want" "$got" \
        --label "C: $msg seeds its declared defaults from the image" || exit 1
done

# max_message_size (generator#637, ARCHITECTURE §9.6): C stores every field in a
# fixed, schema-bounded object, so there is no unbounded encode to check; only the
# generate-time budget and the rejection of an unbounded field apply.
echo "==> max_message_size: budget refusal and unbounded rejection (generator#637)"
check_max_message_budget c c 'symbol_prefix: sofab_' --static

echo "PASS"
