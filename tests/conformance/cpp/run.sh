#!/usr/bin/env sh
# Reproducible C++ conformance harness: generate -> build (g++ C++20) ->
# round-trip -> byte-exact shared-vector conformance, run against BOTH C++
# corelibs:
#   - corelib-cpp    (default)        : pure C++20, header-only.
#   - corelib-c-cpp  (corelib: c-cpp) : C++ wrapper over the C library.
# Both expose the same sofab:: interface; the generated code adapts its decode
# (and project Makefile) to the selected corelib.
#
# Usage: tests/conformance/cpp/run.sh [corelib-cpp] [corelib-c-cpp]   (or set the env vars)
# Requires: go, g++, gcc, make, python3, git.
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
# shellcheck source=../lib/backend_tests.sh
. "$(dirname "$0")/../lib/backend_tests.sh"
# shellcheck source=../lib/assert_unbounded_rejected.sh
. "$(dirname "$0")/../lib/assert_unbounded_rejected.sh"

ROOT=$(cd "$(dirname "$0")/../../.." && pwd)
CPP="${1:-${SOFAB_CPP_DIR:-}}"
CC="${2:-${SOFAB_C_DIR:-}}"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

if [ -z "$CPP" ]; then
    clone_corelib corelib-cpp "$WORK/cpp"
    CPP="$WORK/cpp"
fi
if [ -z "$CC" ]; then
    clone_corelib corelib-c-cpp "$WORK/c"
    CC="$WORK/c"
fi
log_corelib corelib-cpp "$CPP"
log_corelib corelib-c-cpp "$CC"
log_vectors corelib-c-cpp "$CC"

# Warning policy for every build of generated C++ here, in all four profiles
# (ARCHITECTURE §12): a warning in generated code is an error in a user's -Werror
# build, so it is one in this suite too. Every g++ leg that is expected to BUILD
# takes $WARNFLAGS, and every generated project Makefile reads WARNFLAGS, so
# exporting it covers each `make` leg -- a new one included -- without naming it.
# The Makefiles apply it to the generated code and the harness only, never to the
# corelib's own C sources, which are not generated code. The legs that must FAIL
# to compile (a capability guard's #error) deliberately do not take it: -Werror
# there could fail them for a reason other than the guard.
WARNFLAGS="-Wall -Wextra -Werror"
export WARNFLAGS

# The decode-ownership check in every profile is built with -fsanitize=address
# and needs the ASan runtime (libasan) present, which is a separate package on
# some images. Checked once, up front: without this the first instrumented build
# dies at LINK time with a message that reads like a conformance failure rather
# than a missing toolchain.
echo 'int main(void){return 0;}' | g++ -fsanitize=address -x c++ - -o /dev/null 2>/dev/null || {
    echo "FAIL: -fsanitize=address is unavailable (install libasan); the decode-ownership"
    echo "      check needs it -- see docs/CI.md. This is a toolchain gap, not a conformance"
    echo "      failure."
    exit 1
}

# Shared definition for the byte-exact shared-vector conformance check.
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
    "$CC/assets/test_vectors.json" >> "$WORK/conf.yaml"
# The NaN messages, printed by the driver that asserts against them.
python3 "$ROOT/tests/conformance/lib/check_nan.py" --emit-schema >> "$WORK/conf.yaml"

# Exercises every field-type family (ints, u64, fp, bool, string, enum, bitfield,
# fixed array, blob, string array, blob array, nested struct, union).
#
# someenumarray / someboolarray are filled deliberately. They used to be left at
# their schema default, so no message this harness produced ever carried one --
# and the c-cpp decode arm for both, which reached the member through a
# reinterpret_cast of the CONTAINER (a std::vector's begin/end/capacity words
# taken as its first N elements, overwritten by wire bytes), was never executed.
# The leg stayed green while emitting a use-after-free reachable from any
# received message. An array kind nothing fills is an array kind nothing tests.
#
# somematrix is here for exactly that reason, and it took the lesson a second
# time. example.yaml has declared the field since the matrix shape was added --
# array<array<u32>>, outer count 2, inner count 4 -- and this JSON left it at its
# default, so no message ever carried one and the pure C++ collector for it never
# ran. It could not decode at all: a native row whose OUTER array is
# schema-bounded reached sofab::MessageSeq with no bound for the row and every
# row was refused (corelib-cpp#124). The declaration was not the coverage.
IN='{"someu8":200,"someu16":4242,"someu32":3000000,"someu64":18446744073709551614,"somei8":-42,"somei16":31000,"somei32":123456789,"somei64":-9223372036854775807,"somefp32":1.5,"somefp64":-2.5,"somebool":false,"somestring":"round trip","someblob":[1,2,3,4],"someenum":33,"somebitfield":1,"someuintarray":[9,8,7,6],"someintarray":[-1,-2,-3,-4,-5],"somefloatarray":[0.5,0.25,-0.75],"somestringarray":["a","bb","ccc"],"someblobarray":[[1],[2,3]],"somestruct":{"nestedint":12,"nestedstring":"deep","nestedstruct":{"deepint":99}},"someunion":{"option1":4242},"somestructwitharray":{"label":"lbl","values":[9,9,9,9]},"somestructarray":[{"x":1,"y":2},{"x":-3,"y":-4}],"somematrix":[[1,2,3,4],[5,6,7,8]],"someunionarray":[{"asint":7},{"asint":-8}],"someenumarray":[1,0,2,1],"someboolarray":[false,false,true],"somebitfieldarray":[1,2,3],"somemap":[{"key":"k","value":5}]}'

# run_variant LABEL CORELIB DYNAMIC INCLUDE MAKEVARS...
#   CORELIB  - "" for pure corelib-cpp, "c-cpp" for the corelib-c-cpp wrapper.
#   DYNAMIC  - "true"/"false": the c-cpp storage mode. Both are real profiles and
#              both need running. false is the DEFAULT one a schema author gets
#              from a bare `corelib: c-cpp`, and it has storage types of its own
#              (FixedString<N>, FixedBytes<N>, InlineVector<T,N>) with their own
#              decode paths -- it was previously never built here at all.
#   INCLUDE  - -I flag for the corpus syntax-only compile.
#   MAKEVARS - vars passed to `make` for the generated project.
run_variant() {
    label=$1; corelib=$2; dynamic=$3; include=$4; shift 4
    # corelib-cpp is header-only; the c-cpp wrapper needs the C sources linked.
    STREAM_OBJS=""
    OWN_OBJS=""
    if [ -n "$corelib" ]; then
        for u in ostream istream object utf8; do
            gcc -c -I"$CC/src/include" -o "$WORK/$u.o" "$CC/src/$u.c"
            # A second, ASan-instrumented set for the ownership check below. It
            # needs its own: ASan does not redzone-check uninstrumented code, so
            # a corelib compiled without it would read a freed chunk in silence.
            gcc -c -g -fsanitize=address -I"$CC/src/include" \
                -o "$WORK/asan-$u.o" "$CC/src/$u.c"
        done
        STREAM_OBJS="$WORK/ostream.o $WORK/istream.o $WORK/object.o $WORK/utf8.o"
        OWN_OBJS="$WORK/asan-ostream.o $WORK/asan-istream.o $WORK/asan-object.o $WORK/asan-utf8.o"
    fi
    echo "==> [$label] generating + building example project"
    if [ -n "$corelib" ]; then
        # corelib-c-cpp is the embedded profile: every string/blob needs a maxlen
        # and every array a count, in BOTH storage modes. allow_dynamic selects
        # std::string/std::vector storage for those bounded fields (a target with
        # a heap) instead of inline containers — it does not make a bound
        # optional, so the schemas below are bounded first (see EXAMPLE).
        printf 'generic: { emit: project }\ntargets: { cpp: { namespace: sofabuffers, corelib: %s, allow_dynamic: %s } }\n' "$corelib" "$dynamic" > "$WORK/cfg-$label.yaml"
        printf 'targets: { cpp: { namespace: sofabuffers, corelib: %s, allow_dynamic: %s } }\n' "$corelib" "$dynamic" > "$WORK/cfg-corpus-$label.yaml"
    elif [ -n "$dynamic" ]; then
        # Pure corelib-cpp with an explicit storage mode. allow_dynamic works on
        # this corelib too, and here it is an optimisation rather than a
        # requirement: bounded fields go inline, unbounded ones keep their dynamic
        # container, so the SAME schemas as the default leg below are used -- no
        # bounding pass, and the wire must come out identical either way.
        printf 'generic: { emit: project }\ntargets: { cpp: { namespace: sofabuffers, allow_dynamic: %s } }\n' "$dynamic" > "$WORK/cfg-$label.yaml"
        printf 'targets: { cpp: { namespace: sofabuffers, allow_dynamic: %s } }\n' "$dynamic" > "$WORK/cfg-corpus-$label.yaml"
    else
        printf 'generic: { emit: project }\ntargets: { cpp: { namespace: sofabuffers } }\n' > "$WORK/cfg-$label.yaml"
        printf 'targets: { cpp: { namespace: sofabuffers } }\n' > "$WORK/cfg-corpus-$label.yaml"
    fi
    # example.yaml leaves `somemap` deliberately count-less to show the dynamic
    # form. The embedded profile cannot size that, so this leg gives it a capacity
    # — exactly what a schema author targeting an MCU does, and exactly what
    # tests/conformance/c/run.sh already does for the C target. `maxcount` never
    # reaches the wire, so the round-trip and the shared vectors are unchanged.
    EXAMPLE="$ROOT/examples/messages/example.yaml"
    if [ -n "$corelib" ]; then
        EXAMPLE="$WORK/example-$label.yaml"
        awk '
          /^      somemap:/ { print; print "        maxcount: 8"; next }
          { print }
        ' "$ROOT/examples/messages/example.yaml" > "$EXAMPLE"
    fi
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp --in "$EXAMPLE" --out "$WORK/ex-$label" )
    make -C "$WORK/ex-$label" "$@" >/dev/null

    # MAX_SIZE fill check (ARCHITECTURE §9.6): _maxSize sizes the encode buffer,
    # so a fully filled message must fit it AND reach it exactly.
    echo "==> [$label] MAX_SIZE fill check"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$ROOT/tests/conformance/lib/maxsize_fill.yaml" --out "$WORK/fill-$label" )
    make -C "$WORK/fill-$label" "$@" >/dev/null
    check_maxsize_constant "$label" "$WORK/fill-$label/fill.hpp" \
        "static constexpr std::size_t _maxSize = $SOFAB_MAXSIZE_FILL_BYTES;\$"
    check_maxsize_fill "$label" "$WORK/fill-$label/harness/harness" encode fill
    check_maxsize_fill_decode "$label" "$WORK/fill-$label/harness/harness" decode fill
    check_maxsize_fill_decode "$label"/stream "$WORK/fill-$label/harness/harness" streamdecode fill

    # Multi-drain encode (generator#653, ARCHITECTURE §9.2/§9.6): a message of tens
    # of KB through the one-shot encode and through the harness `streamencode` verb
    # at several window sizes. The bounded variant of the schema, so every profile
    # (including the fixed-storage one) can hold it: the drain path is what is under
    # test, not the allocator. The unbounded one-shot encode is checked with the
    # max_message_size legs.
    echo "==> [$label] stream encode: a multi-KB message through the drain path (generator#653)"
    stream_encode_schema "$WORK/stream-$label.yaml" bounded
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$WORK/stream-$label.yaml" --out "$WORK/streamenc-$label" )
    make -C "$WORK/streamenc-$label" "$@" >/dev/null
    check_stream_encode "$label" --base64-bytes -- "$WORK/streamenc-$label/harness/harness"

    # The fill schema is the one place in this suite that carries every wire
    # shape, so it is also the one header most likely to hit a literal or
    # attribute defect -- and the project Makefile above used to build it with
    # -Wall only, while the two -Werror builds further down compile the EXAMPLE
    # schema, which has no wide bitfield. That gap shipped a real defect once: a bitfield
    # flag mask for position 63 was emitted as a bare decimal, which fits no
    # signed type, so gcc and clang answered "integer constant is so large that
    # it is unsigned" -- a warning here, an error in a user's -Werror build, and
    # invisible to this suite (generator#470). Compiling the generated header
    # strictly, on its own, closes it for every future shape too. The Makefile
    # build now takes $WARNFLAGS as well; this leg stays because it compiles the
    # header alone, with no harness around it to pull in what it forgot to.
    #
    # The header is compiled through a one-line translation unit rather than
    # named on the command line: g++ treats a header given directly as a MAIN
    # file, and `#pragma once` in a main file is itself a -Werror diagnostic.
    echo "==> [$label] the generated fill header compiles under $WARNFLAGS"
    printf '#include "fill.hpp"\n' > "$WORK/fill-$label/strict_tu.cpp"
    g++ -std=c++20 -O2 $WARNFLAGS -fsyntax-only $include -I"$WORK/fill-$label" \
        "$WORK/fill-$label/strict_tu.cpp" \
        || { echo "FAIL: [$label] the generated fill header does not compile strictly"; exit 1; }

    # Streaming behaviour: both corelibs stream in both directions and always
    # have, but nothing drove either -- the capability was demonstrable and
    # unverified. Property: streaming is indistinguishable from the one-shot path.
    echo "==> [$label] streaming: serialize through a sink, feed in chunks"
    # corelib-cpp's IStreamObject takes a sofab::Limits (corelib-cpp#128: no
    # constructor leaves the byte budget out); the corelib-c-cpp one takes none,
    # its containers being statically bounded. The check is about chunk
    # boundaries, so the pure leg states the platform ceiling.
    STREAM_LIMITS=-DSOFAB_STREAM_LIMITS=1
    [ -n "$corelib" ] && STREAM_LIMITS=
    g++ -std=c++20 $WARNFLAGS $include -I"$WORK/ex-$label" $STREAM_LIMITS \
        -DMSG_TYPE=sofabuffers::Myfirstmessage -include myfirstmessage.hpp \
        -o "$WORK/stream-$label" "$ROOT/tests/conformance/cpp/streaming_check.cpp" \
        $STREAM_OBJS
    "$WORK/stream-$label"

    # The LIFETIME half of the same contract (CORELIB_PLAN S6.7 / S6.7.1,
    # generator#412): a decoded message must OWN its bytes, so the buffer it came
    # from may be reused, overwritten or FREED the moment the call returns --
    # S6.0 for a fed chunk, S6.7.1 for the one-shot path, which gets no
    # exemption.
    #
    # The streaming check above cannot reach it: every chunk it feeds points into
    # a vector that stays alive and unmodified for the whole run, so a
    # destination holding a window into one reads back perfectly. This one
    # destroys the input instead -- one heap block per chunk, scribbled and freed
    # the instant feed returns -- and runs on all four profiles, whose storage
    # types differ (std::string/std::vector vs FixedString/FixedBytes/InlineVector).
    #
    # -fsanitize=address is what gives the leg its edge. No generated C++
    # destination CAN alias -- corelib-cpp static_asserts a std::string_view one
    # away, citing S6 -- so what this nets is a CORELIB that starts deferring the
    # copy, and without ASan a dangling read usually still returns the bytes that
    # were there and the value comparison prints a pass. Verified both ways: a
    # corelib-cpp copy whose readPayload defers its memcpy by one call, and a
    # corelib-c-cpp copy that memcpys each payload from a remembered chunk
    # pointer at completion, both report heap-use-after-free here.
    echo "==> [$label] a decoded message owns its bytes (CORELIB_PLAN S6.7, generator#412)"
    g++ -std=c++20 $WARNFLAGS -g -fsanitize=address $include -I"$WORK/ex-$label" $STREAM_LIMITS \
        -DMSG_TYPE=sofabuffers::Myfirstmessage -include myfirstmessage.hpp \
        -o "$WORK/own-$label" "$ROOT/tests/conformance/cpp/ownership_check.cpp" \
        $OWN_OBJS
    "$WORK/own-$label"

    # generator#745: what a REUSED destination keeps. try_decode() resets the
    # destination and decodes into it, and reset()'s own doc states which half
    # of that survives -- a container's OWN buffer, never its elements. This
    # leg holds the generated code to the half it promises, against the real
    # corelib: every container the first message grew is found at the same
    # address with the same capacity on every later decode (a reset() written
    # as `out = Msg{}` fails here), and a message of scalar containers costs no
    # allocation at all. The element half is asserted as an UPPER bound -- at
    # most one block per heap-owning element -- so a corelib that learns to
    # pool its elements passes by more rather than failing.
    #
    # Dynamic storage on EITHER corelib: since generator#744 both try_decode
    # into the caller's object, and allow_dynamic -- not the corelib -- is what
    # makes an element a std::string. The static profiles are skipped because
    # FixedString/InlineVector have no capacity() to compare and no heap to
    # hand back, not because the property does not hold there.
    if [ "$dynamic" != false ]; then
        echo "==> [$label] a reused destination keeps its containers, not their elements (generator#745)"
        mkdir -p "$WORK/reuse-$label"
        cat > "$WORK/reuse-$label/reusechk.yaml" <<'YAML'
version: 1
messages:
  reusechk:
    payload:
      name:     { id: 0, type: string, maxlen: 64 }
      counts:   { id: 1, type: array, maxcount: 8, items: { type: u32 } }
      warnings: { id: 2, type: array, maxcount: 4, items: { type: string, maxlen: 64 } }
YAML
        (cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-corpus-$label.yaml" --lang cpp \
            --in "$WORK/reuse-$label/reusechk.yaml" --out "$WORK/reuse-$label") >/dev/null
        g++ -std=c++20 $WARNFLAGS $include -I"$WORK/reuse-$label" $STREAM_LIMITS \
            -DMSG_TYPE=sofabuffers::Reusechk -include reusechk.hpp \
            -o "$WORK/reusechk-$label" "$ROOT/tests/conformance/cpp/reuse_check.cpp" \
            $STREAM_OBJS
        "$WORK/reusechk-$label"
    fi

    # CORELIB_PLAN S4.4 (generator#581): every non-zero boolean reads as true, is
    # normalized to 1, and has no width bound. A boolean array's member element is
    # std::uint8_t, and the harness JSON prints `v ? true : false`, so a raw 2
    # stored in it looks exactly like a normalized 1 there. bool_check inspects
    # the stored bytes and the re-encoded wire instead, one-shot and drip-fed, at
    # a scalar, an array, a nested-array row, an array inside a struct, a union
    # arm and a depth-3 row.
    echo "==> [$label] booleans: non-zero is true, normalized, unbounded (CORELIB_PLAN S4.4, generator#581)"
    mkdir -p "$WORK/bool-$label"
    cat > "$WORK/bool-$label/boolchk.yaml" <<'YAML'
version: 1
messages:
  boolchk:
    payload:
      flag:   { id: 0, type: boolean }
      flags:  { id: 1, type: array, maxcount: 5, items: { type: boolean } }
      rows:   { id: 2, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: boolean } } }
      nested: { id: 3, type: struct, fields: { inner: { id: 0, type: array, maxcount: 3, items: { type: boolean } } } }
      choice: { id: 4, type: union, oneof: { bits: { id: 0, type: array, maxcount: 3, items: { type: boolean } }, other: { id: 1, type: u8 } } }
      cube:   { id: 5, type: array, maxcount: 2, items: { type: array, maxcount: 2, items: { type: array, maxcount: 2, items: { type: boolean } } } }
YAML
    (cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-corpus-$label.yaml" --lang cpp \
        --in "$WORK/bool-$label/boolchk.yaml" --out "$WORK/bool-$label") >/dev/null
    g++ -std=c++20 -Wall -Werror $include -I"$WORK/bool-$label" $STREAM_LIMITS \
        -DMSG_TYPE=sofabuffers::Boolchk -include boolchk.hpp \
        -o "$WORK/boolchk-$label" "$ROOT/tests/conformance/cpp/bool_check.cpp" \
        $STREAM_OBJS
    "$WORK/boolchk-$label"

    # generator#822: decoders of one message type share nothing. Two of them are
    # stopped and resumed in turns at every byte, and run in two threads.
    echo "==> [$label] two decoders of one type are independent (generator#822)"
    mkdir -p "$WORK/indep-$label"
    cat > "$WORK/indep-$label/independent.yaml" <<'YAML'
version: 1
messages:
  independent:
    payload:
      names: { id: 0, type: array, maxcount: 3, items: { type: string, maxlen: 8 } }
      blobs: { id: 1, type: array, maxcount: 3, items: { type: blob, maxlen: 8 } }
      items: { id: 2, type: array, maxcount: 2, items: { type: struct, fields: { n: { id: 0, type: u32 }, tags: { id: 1, type: array, maxcount: 3, items: { type: string, maxlen: 8 } } } } }
      rows:  { id: 3, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: string, maxlen: 8 } } }
      flags: { id: 4, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: boolean } } }
      nums:  { id: 5, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: u32 } } }
      cube:  { id: 6, type: array, maxcount: 2, items: { type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: string, maxlen: 8 } } } }
      pick:  { id: 7, type: union, oneof: { n: { id: 0, type: u32 }, list: { id: 1, type: array, maxcount: 3, items: { type: string, maxlen: 8 } } } }
      picks: { id: 8, type: array, maxcount: 2, items: { type: union, oneof: { n: { id: 0, type: u32 }, list: { id: 1, type: array, maxcount: 3, items: { type: string, maxlen: 8 } } } } }
YAML
    (cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-corpus-$label.yaml" --lang cpp \
        --in "$WORK/indep-$label/independent.yaml" --out "$WORK/indep-$label") >/dev/null
    g++ -std=c++20 -O1 $WARNFLAGS $include -I"$WORK/indep-$label" $STREAM_LIMITS -pthread \
        -DMSG_TYPE=sofabuffers::Independent -include independent.hpp \
        -o "$WORK/indep-$label/check" "$ROOT/tests/conformance/cpp/independence_check.cpp" \
        $STREAM_OBJS
    "$WORK/indep-$label/check"

    # generator#736: a refused encode and the all-default message must be
    # DISTINGUISHABLE. Both produce zero bytes -- the all-default message
    # legitimately (MESSAGE_SPEC §2), a refusal because the encode never
    # completed -- so the verdict cannot be read off the bytes, and
    # CORELIB_PLAN §5.1.2 makes ignoring the encoder's report non-conformant for
    # a one-shot helper. encode()/encodeTo() return a sofab::Error and take their
    # destination as an out-parameter; this leg asserts the property that buys:
    # same bytes, different status, in both directions, plus that a short buffer
    # is BufferFull and not a refusal.
    #
    # Refusing needs storage that can HOLD an over-bound value, i.e. the dynamic
    # mode; the static profiles clamp on assignment by contract, so they get
    # -DSOFAB_ENCREF_CLAMPS and assert the clamp instead.
    echo "==> [$label] a refused encode is distinguishable from the all-default message (generator#736)"
    mkdir -p "$WORK/encref-$label"
    cat > "$WORK/encref-$label/encref.yaml" <<'YAML'
version: 1
messages:
  encref:
    payload:
      s: { id: 0, type: string, maxlen: 4 }
      n: { id: 1, type: u32 }
YAML
    (cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-corpus-$label.yaml" --lang cpp \
        --in "$WORK/encref-$label/encref.yaml" --out "$WORK/encref-$label") >/dev/null
    ENCREF_CLAMPS=
    [ "$dynamic" = false ] && ENCREF_CLAMPS=-DSOFAB_ENCREF_CLAMPS=1
    g++ -std=c++20 $WARNFLAGS $include -I"$WORK/encref-$label" $ENCREF_CLAMPS \
        -DMSG_TYPE=sofabuffers::Encref -include encref.hpp \
        -o "$WORK/encref-$label/check" "$ROOT/tests/conformance/cpp/encode_refusal_check.cpp" \
        $STREAM_OBJS
    "$WORK/encref-$label/check"

    echo "==> [$label] JSON encode -> decode round-trip"
    OUT=$(printf '%s' "$IN" | "$WORK/ex-$label/harness/harness" encode myfirstmessage | "$WORK/ex-$label/harness/harness" decode myfirstmessage)
    for chk in \
        '"someu64":18446744073709551614' \
        '"somei8":-42' \
        '"someenum":33' \
        '"somebitfield":1' \
        '"someintarray":\[-1,-2,-3,-4,-5\]' \
        '"someblob":\[1,2,3,4\]' \
        '"somestringarray":\["a","bb","ccc"\]' \
        '"someblobarray":\[\[1\],\[2,3\]\]' \
        '"someenumarray":\[1,0,2,1\]' \
        '"someboolarray":\[false,false,true\]' \
        '"somebitfieldarray":\[1,2,3\]' \
        '"somematrix":\[\[1,2,3,4\],\[5,6,7,8\]\]' \
        '"deepint":99' \
        '"option1":4242'; do
        echo "$OUT" | grep -q "$chk" || { echo "FAIL: [$label] round-trip missing $chk"; echo "  got: $OUT"; exit 1; }
    done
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
    OUT2=$(printf '%s' "$FULL" | "$WORK/ex-$label/harness/harness" encode myfirstmessage | "$WORK/ex-$label/harness/harness" decode myfirstmessage)
    python3 "$ROOT/tests/conformance/lib/json_equal.py" "$FULL" "$OUT2" \
        --label "C++ [$label]: the whole message round-trips to itself" || exit 1
    echo "==> full-message round-trip OK ($(python3 -c "import json,sys;print(len(json.loads(sys.argv[1])))" "$FULL") fields compared as data)"
    # Every field must sit OFF its schema default, or the round trip above compares
    # a default with itself and cannot tell a working decode from a broken one.
    BASE=$(printf '%s' '{}' | "$WORK/ex-$label/harness/harness" encode myfirstmessage | "$WORK/ex-$label/harness/harness" decode myfirstmessage)
    python3 "$ROOT/tests/conformance/lib/check_nondefault.py" "$BASE" "$FULL" \
        --label "cpp: round-trip fixture" || exit 1
    echo "==> round-trip fixture OK (no field sits on its schema default)"

    # Conflict-free names (ARCHITECTURE §8, "Naming"): the shared collision
    # schema -- every path clash, role word, fixed, corelib and builtin name as a
    # message, a $defs type and an inline path -- must generate, and every message
    # of it build warning-free against the real corelib (the harness includes all
    # of them), and m must round-trip names.json. The generator exits 0 on broken
    # output, so only building catches a clash.
    echo "==> [$label] names.yaml: every message builds, m round-trips"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$ROOT/tests/conformance/lib/names.yaml" --out "$WORK/names-$label" ) >/dev/null
    make -C "$WORK/names-$label" "$@" >/dev/null
    NAMES_IN=$(cat "$ROOT/tests/conformance/lib/names.json")
    NAMES_OUT=$(printf '%s' "$NAMES_IN" | "$WORK/names-$label/harness/harness" encode m | "$WORK/names-$label/harness/harness" decode m)
    python3 "$ROOT/tests/conformance/lib/json_equal.py" "$NAMES_IN" "$NAMES_OUT" \
        --label "C++ [$label]: names.json round-trips through m" || exit 1

    # The C++ collision schema (generators/cpp/reserved_test.go writes it from the
    # reserved-name list): every member-level name as a field of a message and of
    # a nested struct and as a union option -- keywords, generated members, the
    # members the corelib probes for, every header macro, and the names the member
    # functions' parameters used to have (a field `id` was silently decoded into
    # the parameter) -- and every type-level name as a type. It must build, and m
    # must round-trip reserved.json.
    echo "==> [$label] reserved.yaml: every reserved name builds and round-trips"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$ROOT/tests/conformance/cpp/reserved.yaml" --out "$WORK/reserved-$label" ) >/dev/null
    make -C "$WORK/reserved-$label" "$@" >/dev/null
    RES_IN=$(cat "$ROOT/tests/conformance/cpp/reserved.json")
    RES_OUT=$(printf '%s' "$RES_IN" | "$WORK/reserved-$label/harness/harness" encode m | "$WORK/reserved-$label/harness/harness" decode m)
    python3 "$ROOT/tests/conformance/lib/json_equal.py" "$RES_IN" "$RES_OUT" \
        --label "C++ [$label]: reserved.json round-trips through m" || exit 1

    # Over-count scalar array (generator#100): someuintarray declares maxcount: 4
    # (id 15 -> header 0x7b = 15<<3 | unsigned-array). 5 wire elements MUST be
    # INVALID per MESSAGE_SPEC 3+7 (pure cpp: the generated guard calls
    # is.invalidate(); c-cpp: the C runtime rejects the count/capacity
    # mismatch); exactly 4 still decode.
    echo "==> [$label] over-count scalar array must reject (generator#100)"
    printf '\173\005\001\002\003\004\005' > "$WORK/overcount.bin"
    printf '\173\004\001\002\003\004' > "$WORK/control.bin"
    if "$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/overcount.bin" >/dev/null 2>&1; then
        echo "FAIL: [$label] over-count scalar array (5 > count 4) must be INVALID"; exit 1
    fi
    "$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/control.bin" >/dev/null || { echo "FAIL: [$label] control (count == 4) must decode"; exit 1; }
    echo "==> [$label] over-count reject OK"

    # A string/blob-array element index >= the field's fixed capacity N must not
    # hang the decoder (issue #126): the c-cpp fixed profile's _FixedStrSeq /
    # _FixedBlobSeq used to spin forever growing an InlineVector<T,N> that caps at
    # N. somestringarray (id 18) has N=5; feed SEQUENCE_START id 18 (0x96 0x01)
    # then an element token with index 7 >= 5 (SEQUENCE_START id 7 = 0x3e). The
    # decode must terminate (INCOMPLETE) rather than loop; a wall-clock cap catches
    # the regression on both profiles (the heap profile grows a std::vector, so it
    # already terminated).
    echo "==> [$label] over-capacity seq element must not hang (issue #126)"
    printf '\226\001\076' > "$WORK/dos126.bin"
    # The malformed input decodes to INCOMPLETE (harness exits non-zero); capture
    # the code with `|| rc=$?` so `set -e` doesn't abort on it. Only a timeout
    # (124) — i.e. an actual hang — is the failure this guards against.
    rc=0
    timeout 10 "$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/dos126.bin" >/dev/null 2>&1 || rc=$?
    [ "$rc" -eq 124 ] && { echo "FAIL: [$label] decode hung on over-capacity sequence element (issue #126)"; exit 1; }
    echo "==> [$label] no-hang OK"

    # Over-index wrapper array (generator#142, #149): the sequence-form analogue of
    # the over-count scalar reject above. somestringarray (id 18) declares maxcount: 5;
    # a well-formed string element at wire index 5 (>= N) is INVALID per MESSAGE_SPEC
    # S5.1/S7. BOTH profiles reject: the heap _StrSeq and the c-cpp fixed-capacity
    # _FixedStrSeq/_FixedBlobSeq both call is.invalidate() before growing (which also
    # bounds an over-index amplification DoS) -- c-cpp via the callback→decoder abort
    # channel added in corelib-c-cpp#92 (generator#149 / F-0013). Wire: 96 01
    # (sequence_begin id 18) 2a (string id 5) 0a 78 (fixlen "x") 07 (sequence_end).
    printf '\226\001\052\012\170\007' > "$WORK/overindex.bin"
    printf '\226\001\042\012\170\007' > "$WORK/overindex_control.bin"
    echo "==> [$label] over-index wrapper array must reject (generator#142, #149)"
    if "$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/overindex.bin" >/dev/null 2>&1; then
        echo "FAIL: [$label] over-index wrapper element (id 5 >= count 5) must be INVALID"; exit 1
    fi
    "$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/overindex_control.bin" >/dev/null || { echo "FAIL: [$label] control (index 4 < 5) must decode"; exit 1; }
    echo "==> [$label] over-index reject OK"

    # Over-maxlen scalar blob (Option B / MESSAGE_SPEC S7.1): someblob (id 12)
    # declares maxlen: 16; a 17-byte blob exceeds it -> INVALID, never truncated.
    # Wire: 62 (blob id12) 8b 01 (fixlen word len 17, blob subtype 3) + 17 bytes;
    # control is 16 bytes. The harness names the category, so the reject is
    # asserted as INVALID, not merely as a non-zero exit (a c-cpp FixedBytes<16>
    # that ran out of room would also exit 1, but not as INVALID).
    echo "==> [$label] over-maxlen string/blob must reject (Option B, S7.1)"
    printf '\142\213\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001' > "$WORK/overmaxlen.bin"
    printf '\142\203\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001\001' > "$WORK/overmaxlen_control.bin"
    if "$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/overmaxlen.bin" >/dev/null 2>"$WORK/overmaxlen.err"; then
        echo "FAIL: [$label] over-maxlen blob (17 > maxlen 16) must be INVALID"; exit 1
    fi
    grep -q 'decode error: INVALID$' "$WORK/overmaxlen.err" || { echo "FAIL: [$label] over-maxlen blob must be INVALID; got: $(cat "$WORK/overmaxlen.err")"; exit 1; }
    "$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/overmaxlen_control.bin" >/dev/null || { echo "FAIL: [$label] control (16 == maxlen) must decode"; exit 1; }
    echo "==> [$label] over-maxlen reject OK"

    # Schema-bound INVALID dominates truncation (generator#216 / F-0032,
    # MESSAGE_SPEC S5.2). corelib-cpp measures a whole field for completeness
    # before delivering it, so a field that is BOTH over-bound and truncated
    # would misreport INCOMPLETE. The generated measure-phase schema
    # (setSchema, corelib-cpp#50) rejects at the deciding word instead. The
    # `status` harness mode surfaces the verdict the bare non-zero exit hides.
    # Each over-bound+truncated input MUST be INVALID; each in-bound+truncated
    # control MUST stay INCOMPLETE.
    echo "==> [$label] schema-bound + truncation ordering (generator#216)"
    # over-count: someuintarray (id 15) count 4; 7b 06 (count 6>4) 01 02 <EOF>.
    ST=$(printf '\173\006\001\002' | "$WORK/ex-$label/harness/harness" status myfirstmessage | head -n1)
    [ "$ST" = "INVALID" ] || { echo "FAIL: [$label] over-count(6>4)+truncated -> $ST (want INVALID)"; exit 1; }
    ST=$(printf '\173\004\001\002' | "$WORK/ex-$label/harness/harness" status myfirstmessage | head -n1)
    [ "$ST" = "INCOMPLETE" ] || { echo "FAIL: [$label] in-bound(4==4)+truncated -> $ST (want INCOMPLETE)"; exit 1; }
    # over-maxlen: someblob (id 12) maxlen 16; 62 8b 01 (len 17>16) 01 <EOF>.
    ST=$(printf '\142\213\001\001' | "$WORK/ex-$label/harness/harness" status myfirstmessage | head -n1)
    [ "$ST" = "INVALID" ] || { echo "FAIL: [$label] over-maxlen(17>16)+truncated -> $ST (want INVALID)"; exit 1; }
    ST=$(printf '\142\203\001\001' | "$WORK/ex-$label/harness/harness" status myfirstmessage | head -n1)
    [ "$ST" = "INCOMPLETE" ] || { echo "FAIL: [$label] in-bound(16==16)+truncated -> $ST (want INCOMPLETE)"; exit 1; }
    # over-index: somestringarray (id 18) count 5. A string element rides the
    # FIXLEN wire type, and S7.3 is decided from the fixlen word's subtype -- a
    # header alone does not yet say whether this is an element of THIS array.
    # So the over-index reject fires from the fixlen word on, not on the element
    # header (corelib-cpp#59 / c-cpp#119). 96 01 (seq id 18) 2a (elem index
    # 5 >= 5, fixlen) 0a (fixlen word: len 1, subtype string) <EOF>: the payload
    # is truncated, and the bound still wins.
    ST=$(printf '\226\001\052\012' | "$WORK/ex-$label/harness/harness" status myfirstmessage | head -n1)
    [ "$ST" = "INVALID" ] || { echo "FAIL: [$label] over-index(id5>=5)+truncated -> $ST (want INVALID)"; exit 1; }
    # Cut BETWEEN the element header and its fixlen word: the subtype is not yet
    # known, so S7.3 cannot be decided and no schema bound may be applied yet.
    # INCOMPLETE, the analogue of S4.8's ruling for a fixlen array's two words.
    ST=$(printf '\226\001\052' | "$WORK/ex-$label/harness/harness" status myfirstmessage | head -n1)
    [ "$ST" = "INCOMPLETE" ] || { echo "FAIL: [$label] over-index cut before the fixlen word -> $ST (want INCOMPLETE)"; exit 1; }
    ST=$(printf '\226\001\042' | "$WORK/ex-$label/harness/harness" status myfirstmessage | head -n1)
    [ "$ST" = "INCOMPLETE" ] || { echo "FAIL: [$label] in-bound(id4<5)+truncated -> $ST (want INCOMPLETE)"; exit 1; }
    echo "==> [$label] schema-bound/truncation ordering OK"

    # The measure-phase bound is gated on the DECLARED fixlen subtype
    # (MESSAGE_SPEC S7.3, generator#229). fp32/fp64/string/blob all share the
    # Fixlen wire type, so a schema row that matched the wire type alone
    # measured a CONTRADICTING value against the field's maxlen and rejected
    # it, where S7.3 requires it be skipped like an unknown id. someblob
    # (id 12) declares blob, maxlen 16 and defaults to "Hello".
    # Wire: 62 (id 12, fixlen) 8a 01 (fixlen word: len 17, STRING subtype 2)
    #       + 17 bytes -> the STRING contradicts the declared blob, so the
    # field is skipped whole and someblob keeps its default. Pre-fix this was
    # INVALID (17 > 16 measured against the blob's maxlen).
    echo "==> [$label] a contradicting fixlen subtype carries no bound (S7.3, generator#229)"
    printf '\142\212\001\101\101\101\101\101\101\101\101\101\101\101\101\101\101\101\101\101' > "$WORK/subtypebound.bin"
    OUT=$("$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/subtypebound.bin") \
        || { echo "FAIL: [$label] an over-maxlen STRING at a blob id must skip, not reject"; exit 1; }
    echo "$OUT" | grep -q '"someblob":\[72,101,108,108,111\]' || { echo "FAIL: [$label] skipped fixlen field must keep its default \"Hello\"; got: $OUT"; exit 1; }
    # Control: the MATCHING subtype at the same length still hits the bound
    # (62 8b 01 = len 17, BLOB subtype 3) -- covered as INVALID above -- and
    # the S5.2 anti-folding order is unchanged for it. The truncated form of
    # the skipped shape is INCOMPLETE, never INVALID: a skipped field is still
    # measured for completeness.
    ST=$(printf '\142\212\001\101' | "$WORK/ex-$label/harness/harness" status myfirstmessage | head -n1)
    [ "$ST" = "INCOMPLETE" ] || { echo "FAIL: [$label] truncated contradicting subtype -> $ST (want INCOMPLETE)"; exit 1; }
    echo "==> [$label] subtype-gated bound OK"

    # Contradictory wire type (MESSAGE_SPEC S7.3, generator#174): a field whose
    # header wire type is not the one its declared type maps to -- for fixlen,
    # including the subtype -- is SKIPPED, exactly like an unknown id. someu8
    # (id 0) is declared u8 (unsigned wire type) and keeps its schema default 7.
    # Wire: 01 = id 0 with wire type SIGNED (1), then the zig-zag varint 06.
    # read<T>() does not check the wire type (it zig-zags on T's signedness
    # alone), so without the generated guard this silently decoded to 6.
    # Control: 00 09 is the same id with the correct wire type -> 9. A third
    # vector, 06 07, gives the same id a SEQUENCE_START header closed by its
    # SEQUENCE_END, so the skip has to drain a whole nested sequence.
    echo "==> [$label] contradictory wire type must skip (MESSAGE_SPEC S7.3, generator#174)"
    printf '\001\006' > "$WORK/wiremismatch.bin"
    printf '\000\011' > "$WORK/wiremismatch_control.bin"
    printf '\006\007' > "$WORK/wiremismatch_seq.bin"
    OUT=$("$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/wiremismatch.bin") \
        || { echo "FAIL: [$label] mismatched wire type must skip, not fail the decode"; exit 1; }
    echo "$OUT" | grep -q '"someu8":7' || { echo "FAIL: [$label] skipped field must keep its default 7; got: $OUT"; exit 1; }
    OUT=$("$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/wiremismatch_control.bin") \
        || { echo "FAIL: [$label] control (correct wire type) must decode"; exit 1; }
    echo "$OUT" | grep -q '"someu8":9' || { echo "FAIL: [$label] control must decode to 9; got: $OUT"; exit 1; }
    OUT=$("$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/wiremismatch_seq.bin") \
        || { echo "FAIL: [$label] sequence header on a scalar field must skip, not fail the decode"; exit 1; }
    echo "$OUT" | grep -q '"someu8":7' || { echo "FAIL: [$label] skipped sequence must keep the default 7; got: $OUT"; exit 1; }
    echo "==> [$label] wire-type skip OK"

    # Repeated field id (MESSAGE_SPEC S7.4, generator#175): last occurrence wins per
    # field id. A re-opened sequence CONTINUES its scope, so a struct merges and the
    # children an earlier opening set whose ids do not recur are retained. somestruct
    # (id 20) is opened twice: the first opening sets nestedstring (id 1) to "x", the
    # second opens only the empty nestedstruct (id 2). nestedstring MUST survive.
    # Both profiles already read nested messages into the existing member, so this is
    # a regression guard rather than a fix.
    # Wire: a6 01 (seq start id 20) 0a 0a 78 (string id 1, len 1, "x") 07 (seq end)
    #       a6 01 (seq start id 20) 16 07 (empty seq id 2) 07 (seq end)
    echo "==> [$label] re-opened struct scope must merge (MESSAGE_SPEC S7.4, generator#175)"
    printf '\246\001\012\012\170\007\246\001\026\007\007' > "$WORK/reopen_struct.bin"
    OUT=$("$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/reopen_struct.bin") \
        || { echo "FAIL: [$label] re-opened struct must decode"; exit 1; }
    echo "$OUT" | grep -q '"nestedstring":"x"' || { echo "FAIL: [$label] re-opened struct must retain nestedstring \"x\"; got: $OUT"; exit 1; }
    echo "==> [$label] struct scope merge OK"

    # Repeated field id, array wrapper (MESSAGE_SPEC S7.4 + S5): an array wrapper IS
    # the array's value, so unlike a struct it is REPLACED whole by a later
    # occurrence rather than merged. somestringarray (id 18) is opened twice: the
    # first opening sets elements 0="a" and 1="b", the second sets only element
    # 0="c". Element 1 MUST NOT survive as "b" -- the _StrSeq / _FixedStrSeq
    # collectors place by element index and never reset, so before generator#175 the
    # second opening merged into the first one's elements.
    # Wire: 96 01 (seq start id 18) 02 0a 61 (string id 0 "a") 0a 0a 62 (string id 1
    #       "b") 07 (seq end) 96 01 (seq start id 18) 02 0a 63 ("c") 07 (seq end)
    echo "==> [$label] re-opened array wrapper must replace (MESSAGE_SPEC S7.4, generator#175)"
    printf '\226\001\002\012\141\012\012\142\007\226\001\002\012\143\007' > "$WORK/reopen_array.bin"
    OUT=$("$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/reopen_array.bin") \
        || { echo "FAIL: [$label] re-opened array wrapper must decode"; exit 1; }
    echo "$OUT" | grep -q '"somestringarray":\["c"' || { echo "FAIL: [$label] re-opened array wrapper must start with the second opening's element 0 == \"c\"; got: $OUT"; exit 1; }
    if echo "$OUT" | grep -q '"somestringarray":\["c","b"'; then
        echo "FAIL: [$label] re-opened array wrapper must be replaced, not merged (element \"b\" survived); got: $OUT"; exit 1
    fi
    echo "==> [$label] array wrapper replace OK"

    # The three S7.3/S7.4 vectors below now run for BOTH profiles. corelib-c-cpp
    # exposes wire()/fixType() with the same sofab::Wire/sofab::Fix surface as
    # corelib-cpp (corelib-c-cpp#104), so the generated guard is emitted for the
    # c-cpp path too -- above the array-wrapper clear, which is also what makes the
    # S7.4 interaction rule hold there.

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
    OUT=$("$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/fixsubtype.bin") \
        || { echo "FAIL: [$label] mismatched fixlen subtype must skip, not fail the decode"; exit 1; }
    echo "$OUT" | grep -q '"somefp64":3.14159265358979' || { echo "FAIL: [$label] skipped fixlen field must keep its default 3.141592653589793; got: $OUT"; exit 1; }
    OUT=$("$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/fixsubtype_control.bin") \
        || { echo "FAIL: [$label] control (correct fp64 subtype) must decode"; exit 1; }
    echo "$OUT" | grep -q '"somefp64":2.5' || { echo "FAIL: [$label] control must decode to 2.5; got: $OUT"; exit 1; }
    echo "==> [$label] fixlen subtype skip OK"

    # The same skip, one rule over: a string a decoder STEPS OVER is never
    # UTF-8-validated (CORELIB_PLAN S6.4.5, generator#417). Validation belongs
    # where a string is MATERIALIZED, and it is taken on the complete payload
    # (S6.4.4), so the two halves have to be asserted on the same bytes: a
    # backend that validates too eagerly passes the declared half and fails the
    # skipped one, a backend that never validates passes the skipped half and
    # fails the declared one, and neither failure is visible from the other side.
    # The driver runs four accept rows, not two: an undeclared id, a BLOB
    # subtype at the id that DOES declare a string, a well-formed STRING at a
    # scalar-declared id, and that last shape again one scope down, inside a
    # sequence-framed struct.
    #
    # One shared driver for all eleven suites (ARCHITECTURE S12); it derives every
    # fixture from $EXAMPLE's own somestring/somefp64/someu8 declarations, and
    # every skip row carries a trailing someu8 = 42 so a skip that ate one byte
    # too many or too few cannot pass while the string sits at its default.
    #
    # $corelib is the gate, because the two corelibs answer S6.4.2 differently.
    # Pure corelib-cpp defaults SOFAB_STRICT_UTF8 to 1 (sofab.hpp), so both halves
    # run on the harness already built. corelib-c-cpp is the footprint profile and
    # defaults it OFF, so there the DEFAULT build runs the skip rows only -- with
    # the validator compiled out the declared rows would assert nothing, while
    # S6.4.5 holds "in any mode" and a build with no validator is exactly where a
    # decoder could start validating skipped bytes with nothing going red -- and a
    # second, strict-built harness runs the whole table. That check-ON build is
    # what S6.4.2 requires a target to be able to build and conformance-test, and
    # until generator#417 it could not be built at all: the emitted Makefile's
    # COBJS listed object/ostream/istream and omitted the corelib's src/utf8.c, so
    # -DSOFAB_STRICT_UTF8=1 failed to LINK from both ostream.c and istream.c.
    #
    # Both storage modes matter and this block sits inside run_variant to get
    # them: allow_dynamic picks std::string vs FixedString<N> for the destination,
    # which is the arm that validates.
    #
    # Category: every leg pins INVALID on BOTH surfaces, off the error text the
    # harness prints -- `decode error: INVALID` -- because both corelibs' Result
    # carry the invalid()/incomplete()/limitExceeded() predicates and both the
    # one-shot and the streaming arm name the category with them. Exit
    # status alone would also accept a wrongly INCOMPLETE verdict, which is what a
    # decoder that mis-measures the payload reports the moment it walks off its
    # end.
    #
    echo "==> [$label] a skipped string is not UTF-8-validated (CORELIB_PLAN S6.4.5, generator#417)"
    if [ -z "$corelib" ]; then
        for surface in decode streamdecode; do
            python3 "$ROOT/tests/conformance/lib/check_skipped_string_utf8.py" "$label" \
                --schema "$EXAMPLE" --verb "$surface" \
                --invalid-pattern 'decode error: INVALID' \
                -- "$WORK/ex-$label/harness/harness"
        done
    else
        cp -R "$WORK/ex-$label" "$WORK/ex-$label-strict"
        make -C "$WORK/ex-$label-strict" clean >/dev/null
        make -C "$WORK/ex-$label-strict" "$@" \
            CFLAGS="-Os -ffunction-sections -fdata-sections -DSOFAB_STRICT_UTF8=1" \
            CXXFLAGS="-Os -ffunction-sections -fdata-sections -fno-exceptions -fno-rtti -DSOFAB_STRICT_UTF8=1" \
            >/dev/null
        for surface in decode streamdecode; do
            python3 "$ROOT/tests/conformance/lib/check_skipped_string_utf8.py" "$label" \
                --schema "$EXAMPLE" --verb "$surface" --no-declared-leg \
                --invalid-pattern 'decode error: INVALID' \
                -- "$WORK/ex-$label/harness/harness"
            python3 "$ROOT/tests/conformance/lib/check_skipped_string_utf8.py" "$label-strict" \
                --schema "$EXAMPLE" --verb "$surface" \
                --invalid-pattern 'decode error: INVALID' \
                -- "$WORK/ex-$label-strict/harness/harness"
        done
    fi

    # ...at every other string position, plus the multi-byte round trip
    # (generator#652). With a footprint corelib the default build has the check
    # compiled out, so only the strict build runs the INVALID rows.
    echo "==> [$label] invalid UTF-8 at every string position + multi-byte round trip (generator#652)"
    for surface in decode streamdecode; do
        ENC=; [ "$surface" = decode ] && ENC=--encode
        if [ -z "$corelib" ]; then
            python3 "$ROOT/tests/conformance/lib/check_utf8_positions.py" "$label" \
                --schema "$EXAMPLE" --verb "$surface" $ENC \
                --invalid-pattern 'decode error: INVALID' \
                -- "$WORK/ex-$label/harness/harness"
        else
            python3 "$ROOT/tests/conformance/lib/check_utf8_positions.py" "$label" \
                --schema "$EXAMPLE" --verb "$surface" --no-declared-leg $ENC \
                --invalid-pattern 'decode error: INVALID' \
                -- "$WORK/ex-$label/harness/harness"
            python3 "$ROOT/tests/conformance/lib/check_utf8_positions.py" "$label-strict" \
                --schema "$EXAMPLE" --verb "$surface" \
                --invalid-pattern 'decode error: INVALID' \
                -- "$WORK/ex-$label-strict/harness/harness"
        fi
    done

    # ...and the same question one level up, on a fixlen ARRAY, where the answer
    # is the other one (CORELIB_PLAN S4.8.1, generator#411). S4.8.1 fixes five
    # steps and the order of the middle three is normative: read the count; read
    # the fixlen_word; a subtype that is neither fp32 nor fp64 -- a string, a
    # blob, or a reserved 0x4-0x7 -- is INVALID before any schema is consulted
    # (step 3); a fixed-width subtype that merely CONTRADICTS the declared
    # element type is the S7.3 skip just tested (step 4), and the schema count
    # MUST NOT be applied to it; only a matching subtype reaches the schema bound
    # (step 5).
    #
    # So `string` is a skip on the SCALAR field above and INVALID on an array:
    # S4.8 admits no fixlen array of string or blob, so no schema could have
    # declared one and the bytes are malformed whatever follows. Generated C++
    # cannot tell the two apart on its own -- the fixlen_word never reaches it,
    # and its array arm only asks whether the announced kind is the one it
    # declared -- so a corelib that forwarded such a header instead of rejecting
    # it at the word would be skipped in silence. This suite pinned no step of
    # that order at all before; the driver brings all three.
    #
    # One shared driver for all eleven suites (ARCHITECTURE S12). It derives
    # every fixture from $EXAMPLE's own somefloatarray declaration, so the ids it
    # writes and the values it asserts cannot drift from what this leg was built
    # with -- which is why the c-cpp legs hand it their own bounded schema.
    #
    # The category is asserted on every leg, off the harness's `status` verb. That
    # is not decoration -- a corelib that skipped instead of rejecting would
    # still fail the decode on some rows, just as the wrong category.
    #
    # Run on BOTH decode surfaces. The verdict is the corelib's, taken at the
    # fixlen_word, and several corelibs reach that word twice -- one arm for a
    # whole-buffer decode and a separate one for the chunked path -- so a table
    # that only ever ran the one-shot verb passes with the streaming copy
    # mutated. This is the sweep the shared-vector driver below already does.
    echo "==> [$label] a string/blob/reserved fixlen-array subtype is INVALID (generator#411)"
    for surface in decode streamdecode; do
        FA_CAT=""
        if [ "$surface" = decode ]; then FA_CAT="--status-verb status"; fi
        python3 "$ROOT/tests/conformance/lib/check_fixlen_array_subtype.py" "$label" \
            --schema "$EXAMPLE" --verb "$surface" $FA_CAT \
            -- "$WORK/ex-$label/harness/harness"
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
    OUT=$("$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/skipped_occ_array.bin") \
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
    OUT=$("$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/skipped_occ_struct.bin") \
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
        if "$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/$v.bin" >/dev/null 2>&1; then
            echo "FAIL: [$label] $v must be INVALID (S7.1) -- neither masked nor kept"; exit 1
        fi
    done
    OUT=$("$WORK/ex-$label/harness/harness" decode myfirstmessage < "$WORK/w_u8_255_ctl.bin") || { echo "FAIL: [$label] in-range control 255 must decode"; exit 1; }
    echo "$OUT" | tr -d ' ' | grep -q '"someu8":255' || { echo "FAIL: [$label] control must keep 255; got: $OUT"; exit 1; }
    echo "==> [$label] declared-width reject OK"

    # Declared ELEMENT width is a validity bound too (MESSAGE_SPEC S1/S7.1,
    # generator#279 / Crucible F-0052). The scalar half is asserted above; this is
    # the array half, which lives inside the corelib because readArray converts the
    # elements itself -- generated code has to ARM the bound or the unbounded decode
    # runs and masks. someuintarray (id 15) declares u32.
    # Wire: 7b (id 15, array-unsigned) 01 (count 1) then the element varint.
    echo "==> [$label] an over-width ARRAY ELEMENT must be INVALID (S7.1, generator#279)"
    if printf '\173\001\200\200\200\200\020' | "$WORK/ex-$label/harness/harness" decode myfirstmessage >/dev/null 2>&1; then
        echo "FAIL: [$label] 2^32 into a u32 array element must be INVALID, not masked and kept"; exit 1
    fi
    # Control: u32 max is in range and must still decode, keeping its exact value.
    OUT=$(printf '\173\001\377\377\377\377\017' | "$WORK/ex-$label/harness/harness" decode myfirstmessage) \
        || { echo "FAIL: [$label] u32 max must decode as an array element"; exit 1; }
    echo "$OUT" | tr -d ' ' | grep -q '4294967295' \
        || { echo "FAIL: [$label] the in-range element must survive exactly; got: $OUT"; exit 1; }
    echo "==> [$label] element-width reject OK"

    # An `enum` and a `bitfield` are bound by the WIDTH their declaration implies
    # (MESSAGE_SPEC S1, doc `382159e`, PR #95, generator#516): for an enum the
    # smallest SIGNED type holding every declared constant, for a bitfield the
    # smallest UNSIGNED type holding its highest declared `pos`. A value INSIDE
    # that width is valid even when the schema names no constant for it and even
    # when it carries an undeclared bit; only a value outside it is malformed
    # input and MUST be reported INVALID (S7.1), and it is never masked to the
    # width -- masking would turn malformed-looking input into a DECLARED
    # combination and report it Ok.
    #
    # The shared driver prints its own schema and forges its own bytes, and probes
    # both kinds at all six positions with GAPPED definitions -- the enum declares
    # {0,1,2,10} and the bitfield positions 0, 1 and 3. Under this rule the gaps
    # are what the ACCEPTING rows are made of: 5 between the constants and 4 on the
    # undeclared bit MUST decode, and a decoder still carrying the withdrawn
    # set/mask bound fails exactly those two rows and passes everything else.
    #
    # Both corelib legs run it now, which is the visible change from the withdrawn
    # rule. The bound is a WIDTH and this backend stores both kinds at exactly that
    # width, so the destination SIZE -- the only bound the C entry point
    # sofab_istream_read_field carries, its option word being wire type, fixlen
    # subtype and string termination -- IS the S1 bound on the c-cpp leg. Nothing
    # about a set or a mask has to cross that interface any more, and the legs that
    # used to be declined in full now run every cell the pure ones do, with none of
    # them masked.
    #
    # ONE DECLENSION is left, a corelib limit and not a relaxed rule. It is named
    # per (position, kind), so what is declined is one cell and not one position:
    #
    #   --storage-masked matrix:bitfield, on the PURE legs only. sofab::MessageSeq
    #   places the row and reads it with an unbounded sofab::readArray, passing no
    #   element bound and offering none to pass, so 256 into a one-byte row is 0 --
    #   an in-width value -- before any generated line could look. Only the
    #   over-width rows are dropped; the undeclared-bit row is an accepting one and
    #   still runs, with its value asserted. corelib-c-cpp needs no such declension
    #   because its row destination carries its size into the read.
    #
    # matrix:enum used to be declined here as well, on BOTH legs, because
    # array<array<enum>> reached sofab::readArray as a span of the scoped enum and
    # failed to compile ("Unsupported span element type in IStream::read()"). That
    # is over: generator#531 routes an enum matrix row through a generated row
    # collector that wraps the element vector in sofabgen::RawArray and calls
    # readArray with an explicit sofab::ElemBound, so the shape both builds and
    # carries the S1 bound. Measured on all four legs before the cell was put back:
    # every configuration compiles, and every configuration rejects the over- and
    # under-width matrix enum rows. The bitfield twin is NOT on that path -- it is
    # a plain integer row and still goes through sofab::MessageSeq -- which is why
    # exactly one of the two matrix cells is still masked on the pure legs.
    #
    # Cells covered per leg (six positions x two kinds = 12):
    #   c-cpp-dynamic, c-cpp-static : 12/12, 108 rows, nothing declined.
    #   cpp, cpp-static             : 12/12, 106 rows; the two over-width
    #                                 matrix:bitfield rows are storage-masked.
    #
    echo "==> [$label] enum/bitfield: the declared width is the bound (S1, generator#516)"
    { echo "version: 1"; echo "messages:"; } > "$WORK/closed-$label.yaml"
    python3 "$ROOT/tests/conformance/lib/check_declared_width_kinds.py" --emit-schema \
        >> "$WORK/closed-$label.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$WORK/closed-$label.yaml" --out "$WORK/closed-$label" )
    make -C "$WORK/closed-$label" "$@" >/dev/null
    CLOSED_PATTERN='decode error: INVALID'
    if [ -z "$corelib" ]; then
        CLOSED_MASKED='matrix:bitfield'
    else
        CLOSED_MASKED=''
    fi
    python3 "$ROOT/tests/conformance/lib/check_declared_width_kinds.py" "$label" \
        --invalid-pattern "$CLOSED_PATTERN" \
        --storage-masked "$CLOSED_MASKED" \
        --stream-verb streamdecode \
        -- "$WORK/closed-$label/harness/harness"

    # The verdict AND the decoded value must not depend on where the chunks were
    # cut (CORELIB_PLAN S5.2/S6.0/S5.2.3, generator#413, #648). Every fixture the
    # blocks above built, rejects and controls alike, is fed through the streaming
    # decoder at six chunk sizes (1, 2, 3, 5, 16 and the whole message) and must
    # equal the unchunked streaming answer. streaming_check.cpp keeps what a
    # JSON-printing harness cannot reach: in-memory values, the truncation sweep
    # and ownership. The pure legs build the extra fixtures their corelib's
    # per-field checks need (a measure phase, a wire-type guard).
    echo "==> [$label] a chunk boundary must not change the verdict or the value (generator#413, #648)"
    CHUNK_FIXTURES="$WORK/control.bin $WORK/overcount.bin $WORK/dos126.bin \
        $WORK/overindex.bin $WORK/overindex_control.bin \
        $WORK/fixsubtype.bin $WORK/fixsubtype_control.bin \
        $WORK/reopen_struct.bin $WORK/reopen_array.bin \
        $WORK/skipped_occ_array.bin $WORK/skipped_occ_struct.bin \
        $WORK/w_u8_16383.bin $WORK/w_u8_256.bin $WORK/w_u16_70000.bin $WORK/w_u8_255_ctl.bin"
    CHUNK_EXPECT=15
    if [ -z "$corelib" ]; then
        CHUNK_FIXTURES="$CHUNK_FIXTURES $WORK/overmaxlen.bin $WORK/overmaxlen_control.bin \
            $WORK/subtypebound.bin $WORK/wiremismatch.bin $WORK/wiremismatch_control.bin \
            $WORK/wiremismatch_seq.bin"
        CHUNK_EXPECT=21
    fi
    python3 "$ROOT/tests/conformance/lib/check_chunk_invariance.py" "C++ [$label]" \
        --message myfirstmessage --expect "$CHUNK_EXPECT" $CHUNK_FIXTURES \
        -- "$WORK/ex-$label/harness/harness"

    # A receiver cap answers LimitExceeded, a schema bound InvalidMessage (CORELIB_PLAN
    # S6.3, generator#416, #648), on both decode surfaces. The pure legs only: the
    # embedded profile has no receiver caps, every field being statically bounded.
    # The local generator#102/#420 cap legs after the variant loop stay beside it --
    # they also cover EOF precedence, a skipped field never being capped, the span
    # budget and the allocation count, which this table does not.
    if [ -z "$corelib" ]; then
        echo "==> [$label] a cap is LimitExceeded, a schema bound is InvalidMessage (S6.3, generator#416)"
        printf 'version: 1\nmessages:\n' > "$WORK/refusal.yaml"
        python3 "$ROOT/tests/conformance/lib/check_refusal_category.py" --emit-schema >> "$WORK/refusal.yaml"
        python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" --emit-schema >> "$WORK/refusal.yaml"
        printf 'generic: { emit: project, max_dyn_array_count: 4, max_dyn_string_len: 8, max_dyn_blob_len: 8 }\ntargets: { cpp: { namespace: sofabuffers%s } }\n' \
            "${dynamic:+, allow_dynamic: $dynamic}" > "$WORK/cfg-refusal-$label.yaml"
        ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-refusal-$label.yaml" --lang cpp \
            --in "$WORK/refusal.yaml" --out "$WORK/refusal-$label" )
        make -C "$WORK/refusal-$label" "$@" >/dev/null
        for surface in decode streamdecode; do
            python3 "$ROOT/tests/conformance/lib/check_refusal_category.py" "C++ [$label]" \
                --verb "$surface" --limit-pattern 'decode error: LIMIT_EXCEEDED' \
                --invalid-pattern 'decode error: INVALID\b' \
                -- "$WORK/refusal-$label/harness/harness"
        done
    fi

    # A refusal is terminal (CORELIB_PLAN S5.2, S6.3): after INVALID or LimitExceeded the
    # stream, asked again with an empty feed, repeats the refusal under the same category
    # and never reports COMPLETE. Every profile; the embedded ones have no receiver cap,
    # so they run the driver's --bounded table (INVALID only) on their own project.
    echo "==> [$label] a refusal is terminal: asking again repeats it (generator#647)"
    if [ -z "$corelib" ]; then
        python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" "C++ [$label]" \
            --marker finish --invalid-name INVALID --limit-name LIMIT_EXCEEDED \
            -- "$WORK/refusal-$label/harness/harness"
    else
        printf 'version: 1\nmessages:\n' > "$WORK/terminal.yaml"
        python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" --emit-schema --bounded >> "$WORK/terminal.yaml"
        ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
            --in "$WORK/terminal.yaml" --out "$WORK/terminal-$label" )
        make -C "$WORK/terminal-$label" "$@" >/dev/null
        python3 "$ROOT/tests/conformance/lib/check_terminal_refusal.py" "C++ [$label]" --bounded \
            --marker finish --invalid-name INVALID --limit-name LIMIT_EXCEEDED \
            -- "$WORK/terminal-$label/harness/harness"
    fi

    # The shared header-ceiling and invalid-UTF-8 tables (generator#651): a declared
    # length or count and then end of input, at the top level and inside open
    # sequences, answered at the word with the ceiling's own verdict and terminal;
    # and every invalid_utf8 row decoded as INVALID and, strings being byte
    # containers here, refused on encode.
    #
    # The embedded profile (corelib c-cpp) has no receiver caps, so there the
    # `receiver_caps` rows are skipped by name and the schema-bounded rows run. It
    # also defaults SOFAB_STRICT_UTF8 OFF and CORELIB_PLAN S6.4.2 requires the
    # check-ON configuration to be tested, so that project is built strict, as the
    # skipped-string block above does; pure corelib-cpp defaults it ON.
    echo "==> [$label] header ceilings and invalid UTF-8, from the shared vector tables (generator#651)"
    TABLES="$CC/assets/test_vectors.json"
    WITHOUT=""
    [ -n "$corelib" ] && WITHOUT="--without receiver_caps"
    tables_schema "$TABLES" "$WORK/tables-$label.yaml" $WITHOUT
    { printf 'generic: %s\n' "$TABLES_GENERIC"; cat "$WORK/cfg-corpus-$label.yaml"; } > "$WORK/cfg-tables-$label.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-tables-$label.yaml" --lang cpp \
        --in "$WORK/tables-$label.yaml" --out "$WORK/tables-$label" >/dev/null )
    if [ -z "$corelib" ]; then
        make -C "$WORK/tables-$label" "$@" >/dev/null
    else
        make -C "$WORK/tables-$label" "$@" \
            CFLAGS="-Os -ffunction-sections -fdata-sections -DSOFAB_STRICT_UTF8=1" \
            CXXFLAGS="-Os -ffunction-sections -fdata-sections -fno-exceptions -fno-rtti -DSOFAB_STRICT_UTF8=1" \
            >/dev/null
    fi
    TH="$WORK/tables-$label/harness/harness"
    for surface in decode streamdecode; do
        MARK=""
        [ "$surface" = streamdecode ] && MARK="--marker finish --invalid-name INVALID --limit-name LIMIT_EXCEEDED"
        python3 "$ROOT/tests/conformance/lib/check_header_limits.py" "$TABLES" "C++ [$label]" $WITHOUT \
            --verb "$surface" --limit-pattern 'decode error: LIMIT_EXCEEDED' \
            --invalid-pattern 'decode error: INVALID\b' $MARK -- "$TH"
        python3 "$ROOT/tests/conformance/lib/check_invalid_utf8.py" "$TABLES" "C++ [$label]" \
            --verb "$surface" --limit-pattern 'decode error: LIMIT_EXCEEDED' \
            --invalid-pattern 'decode error: INVALID\b' --encode -- "$TH"
    done

    # Every shared vector that is not decode-only by design, byte for byte against
    # its `serialized_sparse` column (generator#650).
    echo "==> [$label] shared-vector encode conformance"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp --in "$WORK/conf.yaml" --out "$WORK/conf-$label" )
    make -C "$WORK/conf-$label" "$@" >/dev/null
    python3 "$ROOT/tests/conformance/lib/check_vectors_encode.py" \
        "$CC/assets/test_vectors.json" "C++ [$label]" --inf-json overflow \
        -- "$WORK/conf-$label/harness/harness"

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
            "$CC/assets/test_vectors.json" "C++" --mode "$surface" \
            -- "$WORK/conf-$label/harness/harness"
    done

    # Every NaN goes back out as the canonical one and every other value unchanged
    # (CORELIB_PLAN §4.6), for fp32 and fp64: bytes -> object -> bytes, no JSON.
    echo "==> [$label] NaN round-trip (CORELIB_PLAN §4.6)"
    python3 "$ROOT/tests/conformance/lib/check_nan.py" "C++ [$label]" \
        -- "$WORK/conf-$label/harness/harness"

    # ...and the VALUES: the same dense bytes into the message the encode driver
    # derives from each vector, every decoded field compared with the vector's
    # `fields` (generator#651). The skip matrix above reads u64 only.
    echo "==> [$label] shared-vector typed decode conformance"
    for surface in decode streamdecode; do
        python3 "$ROOT/tests/conformance/lib/check_vectors_decode.py" --typed \
            "$CC/assets/test_vectors.json" "C++ [$label]" --mode "$surface" \
            -- "$WORK/conf-$label/harness/harness"
    done

    echo "==> [$label] corpus + realworld: every definition compiles"
    # The embedded profile refuses the three unbounded definitions the loops below
    # skip; assert that, in both storage modes, rather than only not building them.
    [ "$corelib" = c-cpp ] && assert_unbounded_rejected cpp "$WORK/cfg-corpus-$label.yaml" "$label"
    built=0; nosrc=0; refused=0
    for def in "$ROOT"/tests/matrix/corpus/defs/*.yaml "$ROOT"/examples/messages/realworld/*.yaml; do
        # no_maxlen.yaml, seq_elements_dyn.yaml and array_lengths_dyn.yaml exist to
        # exercise genuinely unbounded fields — unbounded string/blob, the
        # count-less wrapper arrays that must never be narrowed or refilled, and a
        # count-less NATIVE array of every element kind. The embedded profile
        # rejects those by design — in both storage modes — so they are not
        # definitions this leg can compile, and skipping them is the honest
        # outcome rather than a bound invented for the test. Their bounded
        # counterparts (seq_elements, nested_rows, array_lengths) do compile here,
        # so this leg keeps its wrapper-element and array-length coverage.
        case "$corelib:$(basename "$def")" in
        c-cpp:no_maxlen.yaml | c-cpp:seq_elements_dyn.yaml | c-cpp:array_lengths_dyn.yaml) refused=$((refused + 1)); continue ;;
        esac
        name=$(basename "$def" .yaml)
        ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-corpus-$label.yaml" --lang cpp --in "$def" --out "$WORK/corpus-$label/$name" >/dev/null )
        emitted=0
        for h in "$WORK"/corpus-"$label"/"$name"/*.hpp; do
            # The C++ target emits its headers per message, so a $defs-only file
            # (realworld/common.yaml, diagnostics.yaml) emits none; the project
            # block below builds what it does emit, its harness.
            [ -e "$h" ] || continue
            emitted=1
            # $WARNFLAGS (-Werror), because the defects this loop exists to catch are
            # DIAGNOSTICS, not hard errors: an unsuffixed decimal literal above
            # INT64_MAX has no type under [lex.icon], and GCC accepts it as an
            # extension with a mere "integer constant is so large that it is
            # unsigned" (generator#480).
            #
            # The header is compiled through a one-line translation unit that
            # INCLUDES it rather than being handed to g++ as the main file, which
            # is how a consumer uses it anyway. Feeding a `#pragma once` header as
            # the main file is a diagnostic of the harness's own making, and it
            # cannot be waived portably: g++ 15 attaches it to
            # -Wpragma-once-outside-header, while the g++ in CI emits it under no
            # -W option at all, so -Wno-... is simply unrecognised there.
            tu="$WORK/corpus-$label/$name/_tu.cpp"
            printf '#include "%s"\n' "$h" > "$tu"
            #
            # -O2 although nothing is code-generated: -Wstrict-aliasing needs the
            # -fstrict-aliasing it turns on, and without it an enum arm the c-cpp
            # profile casts was compiled here clean while every optimised build
            # of the same header warned.
            g++ -std=c++20 -O2 $WARNFLAGS -fsyntax-only $include "$tu" \
                || { echo "FAIL: [$label] corpus def $name did not compile"; exit 1; }
        done
        if [ "$emitted" -eq 1 ]; then built=$((built + 1)); else nosrc=$((nosrc + 1)); fi
    done
    echo "==> [$label] corpus compiles ($built of $((built + nosrc + refused)) corpus and realworld definitions; $refused refused as unbounded, asserted above; $nosrc emit no source)"

    # Every corpus and realworld file as emit:project, harness included, under the
    # exported $WARNFLAGS: the loop above is -fsyntax-only on the headers, so it
    # never compiles the harness at all. A schema with no message is where the
    # harness has least to do -- and where an unused bench variable would hide.
    # The corpus half is what the realworld files cannot reach: on this leg with
    # allow_dynamic false, a count-less array of maxlen strings is a
    # std::vector<FixedString<N>>, and the harness built its elements from
    # (const char *, size_t) -- a constructor FixedString does not have, a hard
    # error, and invisible while only the headers were compiled (generator#583).
    echo "==> [$label] corpus + realworld: every file builds as a project, harness included"
    built=0; refused=0
    for def in "$ROOT"/tests/matrix/corpus/defs/*.yaml "$ROOT"/examples/messages/realworld/*.yaml; do
        # The same deliberately-unbounded definitions the compile loop above skips
        # on the embedded profile.
        case "$corelib:$(basename "$def")" in
        c-cpp:no_maxlen.yaml | c-cpp:seq_elements_dyn.yaml | c-cpp:array_lengths_dyn.yaml)
            corpus_roundtrip "C++ [$label]" cpp "$def" "$WORK/corpus-$label.tally" \
                --exclude-all "unbounded fields: the embedded profile rejects them by design"
            refused=$((refused + 1))
            continue ;;
        esac
        name=$(basename "$def" .yaml)
        ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp --in "$def" --out "$WORK/rwproj-$label/$name" >/dev/null )
        make -C "$WORK/rwproj-$label/$name" "$@" >/dev/null \
            || { echo "FAIL: [$label] $name did not build as a project"; exit 1; }
        # ...and run: every message of the definition, encoded and decoded on both
        # surfaces (generator#655).
        corpus_roundtrip "C++ [$label]" cpp "$def" "$WORK/corpus-$label.tally" \
            -- "$WORK/rwproj-$label/$name/harness/harness"
        built=$((built + 1))
    done
    echo "==> [$label] projects build ($built of $((built + refused)) corpus and realworld files; $refused refused as unbounded, asserted above)"
    corpus_roundtrip_summary "C++ [$label]" "$WORK/corpus-$label.tally"

    # Nested rows, DECODED (corelib-cpp#124). The loop above is -fsyntax-only, so
    # for nested_rows.yaml -- the one corpus definition carrying array<array<T>> --
    # "green" only ever meant "it compiles". It did not decode: a NATIVE nested row
    # (array<array<u32>>) whose OUTER array carries a schema `maxcount:` reached the
    # corelib collector with no bound for the ROW at all, because ARCHITECTURE §9.5
    # correctly states no receiver cap on an axis the schema bounds and the row had
    # no schema slot of its own. Every row was refused InvalidArgument and the
    # message could not read back its own encoder's output.
    #
    # The status is asserted here and the VALUES by the corpus round trip: the old
    # failure produced a truncated `numrows` beside its refusal, so a status-only
    # assert would have passed on it. The wrapper rows travel in the same message
    # as the control -- they were always correct, being placed by generated code
    # rather than by the corelib collector, and a regression in either half shows
    # up as exactly one field going missing.
    echo "==> [$label] nested rows round-trip (corelib-cpp#124)"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$ROOT/tests/matrix/corpus/defs/nested_rows.yaml" --out "$WORK/rows-$label" )
    make -C "$WORK/rows-$label" "$@" >/dev/null
    ROWS_IN='{"strrows":[["a","b","c"],["d"]],"blobrows":[[[1,2],[3]],[[4]]],"structrows":[[{"x":1,"y":2},{"x":3,"y":4}],[{"x":5,"y":6}]],"strcube":[[["a","b"],["c"]],[["d"]]],"numrows":[[1,2,3],[4,5,6]],"fprows":[[1.5,2.5],[3.5]],"enumrows":[[0,1,2],[2]],"bfrows":[[1,2,3],[0]],"boolrows":[[true,false,true],[false]]}'
    ROWS_BIN="$WORK/rows-$label.bin"
    printf '%s' "$ROWS_IN" | "$WORK/rows-$label/harness/harness" encode NestedRows > "$ROWS_BIN"
    # Every variant names the outcome: all four refusals are distinct, and
    # InvalidArgument -- the verdict the defect produced -- is one of them.
    ROWS_ST=$("$WORK/rows-$label/harness/harness" status NestedRows < "$ROWS_BIN")
    [ "$ROWS_ST" = COMPLETE ] \
        || { echo "FAIL: [$label] nested rows decode is $ROWS_ST, not COMPLETE"; exit 1; }
    # The decoded VALUES of every row kind are compared by the corpus round trip
    # above (generator#655), which runs nested_rows.yaml on this leg.

    # §7.1 on the ROW axis: `numrows`' inner `maxcount: 3` bounds the row's own
    # element count, and 4 elements in a row is INVALID -- not LimitExceeded, the
    # schema being what states this bound (CORELIB_PLAN §6.2.1/§6.3). Before the
    # row carried its own number this went the other way on an unbounded outer
    # array: the row was measured against the OUTER array's receiver cap, so an
    # over-count row decoded COMPLETE. Wire: 26 (seq start id 4) 03 (row id 0,
    # unsigned array) 04 (count 4) 01020304, 07.
    echo "==> [$label] nested row over-count must reject (corelib-cpp#124)"
    printf '\046\003\004\001\002\003\004\007' > "$WORK/rows-over-$label.bin"
    printf '\046\003\003\001\002\003\007' > "$WORK/rows-ok-$label.bin"
    if "$WORK/rows-$label/harness/harness" decode NestedRows < "$WORK/rows-over-$label.bin" >/dev/null 2>&1; then
        echo "FAIL: [$label] a nested row past its schema count (4 > count 3) must be rejected"; exit 1
    fi
    "$WORK/rows-$label/harness/harness" decode NestedRows < "$WORK/rows-ok-$label.bin" >/dev/null \
        || { echo "FAIL: [$label] control (row count == 3) must decode"; exit 1; }
    # ...and it is INVALID, not the policy category: the row's `maxcount: 3` is the
    # SCHEMA's statement, and §6.2.1/§6.3 forbid answering a schema bound with
    # LimitExceeded.
    #
    # c-cpp-static used to answer INVALID_ARGUMENT here (the §6.6.3 destination
    # tier); corelib-c-cpp#187 made it INVALID like every other variant.
    ROWS_WANT=INVALID
    ROWS_OVER=$("$WORK/rows-$label/harness/harness" status NestedRows < "$WORK/rows-over-$label.bin")
    [ "$ROWS_OVER" = "$ROWS_WANT" ] \
        || { echo "FAIL: [$label] a row past its schema count is $ROWS_OVER, not $ROWS_WANT"; exit 1; }
    echo "==> [$label] nested rows OK"

    # MESSAGE_SPEC §7.4 -- a field id REPEATED inside one scope (generator#523),
    # both halves on one message: a re-opened SEQUENCE continues its scope, so
    # struct/union members MERGE and unrecurring children are retained, while an
    # ARRAY WRAPPER *is* the value of its field and a later occurrence REPLACES
    # it whole -- at every array position the shape offers, including a wrapper
    # row (array<array<string>>) and one level deeper.
    #
    # A shared DRIVER rather than a shared vector, because §7.4 opens by
    # forbidding producers to emit a repeated id: no encoder in the family will
    # ever produce these bytes, so the driver forges them itself. Until it
    # existed the only guard was rust's, and the family had drifted -- rust, go,
    # zig, dart and python all merged a wrapper row where this backend replaced.
    #
    # Inside the variant loop, so all four cpp profiles answer it. That is the
    # point for this target: replacement is SEMANTICS and not storage, so the
    # inline-container profiles (corelib: c-cpp, allow_dynamic: false) must clear
    # a fixed-capacity row exactly as the growing ones clear a vector -- and a
    # profile-dependent §7.4 answer is the cross-profile divergence §7.1 forbids.
    echo "==> [$label] §7.4 repeated id: wrappers replace, scopes merge (generator#523)"
    printf 'version: 1\nmessages:\n' > "$WORK/repeated.yaml"
    python3 "$ROOT/tests/conformance/lib/check_repeated_id.py" --emit-schema >> "$WORK/repeated.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$WORK/repeated.yaml" --out "$WORK/repeated-$label" )
    make -C "$WORK/repeated-$label" "$@" >/dev/null
    python3 "$ROOT/tests/conformance/lib/check_repeated_id.py" "C++ [$label]" \
        -- "$WORK/repeated-$label/harness/harness"

    # MESSAGE_SPEC §4.2 / §7.4.1 (generator#608): a union holds exactly ONE option.
    # A fresh one holds default_id at that option's default; a held option other
    # than default_id is written even at its own default (a struct/union/wrapper
    # option as a present frame); on decode the last correctly-typed option wins,
    # a §7.3-skipped or unknown id never switches, and several children or
    # re-opened frames are legal. The driver forges the frames no encoder emits and
    # prints its own schema. Every profile, because the storage differs --
    # std::variant on corelib-cpp, a tag and a union on corelib-c-cpp -- and so
    # does the decode: corelib-cpp re-delivers a split payload per chunk and
    # re-enters an open sequence on resume, which the streamed splits exercise.
    echo "==> [$label] §4.2/§7.4.1 tagged unions: one option held, last option wins (generator#608)"
    python3 "$ROOT/tests/conformance/lib/check_union.py" --emit-schema > "$WORK/union.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$WORK/union.yaml" --out "$WORK/union-$label" )
    make -C "$WORK/union-$label" "$@" >/dev/null
    python3 "$ROOT/tests/conformance/lib/check_union.py" "C++ [$label]" \
        -- "$WORK/union-$label/harness/harness"

    # MESSAGE_SPEC §7.3 before §7.1 (generator#627): a mistyped array element past
    # the schema `maxcount` is skipped, a correctly typed one is INVALID. The corelib
    # collectors order the two tests themselves; a row of an array of arrays goes
    # through a GENERATED collector on this target, which has to order them too.
    # Every profile -- the collector's bound is cap on the growable ones and the
    # inline capacity on the static ones. The INVALID category is pinned through the
    # harness's `status` verb.
    echo "==> [$label] §7.3 before §7.1: a mistyped element past the bound is skipped (generator#627)"
    python3 "$ROOT/tests/conformance/lib/check_skip_before_bound.py" --emit-schema > "$WORK/sbb.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$WORK/sbb.yaml" --out "$WORK/sbb-$label" )
    make -C "$WORK/sbb-$label" "$@" >/dev/null
    python3 "$ROOT/tests/conformance/lib/check_skip_before_bound.py" "C++ [$label]" --status-verb status \
        -- "$WORK/sbb-$label/harness/harness"

    # CORELIB_PLAN §4.9/§6.2 (generator#646): MAX_DEPTH is 255. Every profile: the
    # nesting is corelib-driven, and the boundary is a property of the whole decode
    # path. Bound and skipped levels together reach 255 and decode with every field
    # after the unwind intact; 256 is INVALID, closed or not; 300 shallow unwinds do
    # not accumulate depth. The driver builds its own bytes and prints its own schema.
    echo "==> [$label] MAX_DEPTH 255: bound + skipped levels decode, 256 is INVALID (generator#646)"
    python3 "$ROOT/tests/conformance/lib/check_max_depth.py" --emit-schema > "$WORK/deep.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$WORK/deep.yaml" --out "$WORK/deep-$label" )
    make -C "$WORK/deep-$label" "$@" >/dev/null
    python3 "$ROOT/tests/conformance/lib/check_max_depth.py" "C++ [$label]" \
        --invalid-pattern 'decode error: INVALID\b' \
        -- "$WORK/deep-$label/harness/harness"

    # CORELIB_PLAN §4.4 (generator#644): every non-zero boolean reads as true and
    # re-encodes as 1, with no width bound -- 2, 256 and 2^64-1 included. The driver
    # re-tags the corelib's shared `boolean_tolerant` vectors onto every boolean
    # position of its own schema (scalar, array, struct, row, depth-3 row, union arm),
    # checks the decode and the re-encode, and prints that schema. Both decode
    # surfaces; no vector is skipped.
    # Every profile.
    echo "==> [$label] booleans §4.4: non-zero is true, re-encoded as 1 (generator#644)"
    python3 "$ROOT/tests/conformance/lib/check_boolean_tolerant.py" --emit-schema > "$WORK/booltol.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$WORK/booltol.yaml" --out "$WORK/booltol-$label" )
    make -C "$WORK/booltol-$label" "$@" >/dev/null
    for surface in decode streamdecode; do
        python3 "$ROOT/tests/conformance/lib/check_boolean_tolerant.py" "C++ [$label]" \
            "$CC/assets/test_vectors.json" --verb "$surface" \
            -- "$WORK/booltol-$label/harness/harness"
    done

    # Nested defaults (generator#609): absence reads as the schema's defaults at
    # every depth and inside a struct array's element, on every profile --
    # asserted against the driver's own schema, never this harness's baseline.
    echo "==> [$label] nested defaults: absence reads as the schema's defaults (generator#609)"
    printf 'version: 1\nmessages:\n' > "$WORK/defaults.yaml"
    python3 "$ROOT/tests/conformance/lib/check_defaults.py" --emit-schema >> "$WORK/defaults.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$WORK/defaults.yaml" --out "$WORK/defaults-$label" )
    make -C "$WORK/defaults-$label" "$@" >/dev/null
    python3 "$ROOT/tests/conformance/lib/check_defaults.py" "C++ [$label]" \
        -- "$WORK/defaults-$label/harness/harness"

    # A message with NO fields round-trips (generator#738): MESSAGE_SPEC §2 makes the
    # all-default message the empty byte string, so `payload: {}` is a legal schema --
    # the ping, the keep-alive -- and nothing in tests/ or examples/ had one, which is
    # why eleven backends had eleven answers to it: an abort, a throw, a generator
    # panic, a harness that would not compile. The shared driver prints its own schema.
    echo "==> [$label] empty payload: the ping encodes to nothing and decodes from nothing (generator#738)"
    printf 'version: 1\nmessages:\n' > "$WORK/emptypl.yaml"
    python3 "$ROOT/tests/conformance/lib/check_empty_payload.py" --emit-schema >> "$WORK/emptypl.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$WORK/emptypl.yaml" --out "$WORK/emptypl-$label" )
    make -C "$WORK/emptypl-$label" "$@" >/dev/null
    python3 "$ROOT/tests/conformance/lib/check_empty_payload.py" "C++ [$label]" \
        -- "$WORK/emptypl-$label/harness/harness"

    # Float defaults (generator#636): a float is compared with its default by bit
    # pattern, so -0.0 is written next to a default of 0. The expectations are wire
    # byte literals in the driver; its KNOWN_GAP lists what still fails.
    echo "==> [$label] float default compared by bit pattern (generator#636)"
    printf 'version: 1\nmessages:\n' > "$WORK/fdef.yaml"
    python3 "$ROOT/tests/conformance/lib/check_float_default.py" --emit-schema >> "$WORK/fdef.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$WORK/fdef.yaml" --out "$WORK/fdef-$label" )
    make -C "$WORK/fdef-$label" "$@" >/dev/null
    python3 "$ROOT/tests/conformance/lib/check_float_default.py" "C++ [$label]" \
        --backend "$([ -n "$corelib" ] && echo c-cpp || echo cpp)" \
        -- "$WORK/fdef-$label/harness/harness"

    # A native array round-trips at every length, for every element kind
    # (generator#550, #643): lengths either side of 16, empty, and 257 elements for
    # the unbounded field, all 14 kinds in one message per round. The shared driver
    # prints its own schema and runs on both decode surfaces; `streamdecode` drips
    # the message, so a long array crosses chunk boundaries.
    # corelib: c-cpp (both storage modes) is the embedded profile and cannot
    # express an unbounded array, so it runs the bounded half only.
    ARRLEN_OPTS=""
    if [ -n "$corelib" ]; then ARRLEN_OPTS="--bounded-only"; fi
    echo "==> [$label] native arrays round-trip at every length, for every element kind (generator#643)"
    printf 'version: 1\nmessages:\n' > "$WORK/arrlen.yaml"
    python3 "$ROOT/tests/conformance/lib/check_array_lengths.py" --emit-schema $ARRLEN_OPTS >> "$WORK/arrlen.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$WORK/arrlen.yaml" --out "$WORK/arrlen-$label" )
    make -C "$WORK/arrlen-$label" "$@" >/dev/null
    for surface in decode streamdecode; do
        python3 "$ROOT/tests/conformance/lib/check_array_lengths.py" "C++ [$label]" $ARRLEN_OPTS --verb "$surface" \
            -- "$WORK/arrlen-$label/harness/harness"
    done

    # An over-bound value is refused at encode (ARCHITECTURE §9.6; generator#656): a
    # string or blob past `maxlen`, an array past `maxcount`, a scalar past its width.
    # The shared driver prints its own schema; its KNOWN_GAP lists what still fails.
    ENCBND_OPTS=""
    if [ -n "$corelib" ]; then ENCBND_OPTS="--bounded-only"; fi
    echo "==> [$label] an over-bound value is refused at encode (generator#656)"
    printf 'version: 1\nmessages:\n' > "$WORK/encbnd.yaml"
    python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" --emit-schema $ENCBND_OPTS >> "$WORK/encbnd.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$WORK/encbnd.yaml" --out "$WORK/encbnd-$label" )
    make -C "$WORK/encbnd-$label" "$@" >/dev/null
    python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" "C++ [$label]" $ENCBND_OPTS \
        --backend "$(case "$label" in cpp) echo cpp ;; cpp-static) echo cpp-static ;; c-cpp-dynamic) echo c-cpp ;; *) echo c-cpp-static ;; esac)" \
        -- "$WORK/encbnd-$label/harness/harness"

    # Explicit empty is not absent (MESSAGE_SPEC §2; generator#645): an empty array,
    # string or blob whose declared default is non-empty is a value, written as a
    # zero-length one and read back empty; `{}` writes nothing and reads back as
    # the defaults. The shared driver prints its own schema and asserts the exact
    # bytes of each case.
    echo "==> [$label] explicit empty is not absent (generator#645)"
    printf 'version: 1\nmessages:\n' > "$WORK/emptyabs.yaml"
    python3 "$ROOT/tests/conformance/lib/check_empty_vs_absent.py" --emit-schema $ARRLEN_OPTS >> "$WORK/emptyabs.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-$label.yaml" --lang cpp \
        --in "$WORK/emptyabs.yaml" --out "$WORK/emptyabs-$label" )
    make -C "$WORK/emptyabs-$label" "$@" >/dev/null
    for surface in decode streamdecode; do
        python3 "$ROOT/tests/conformance/lib/check_empty_vs_absent.py" "C++ [$label]" $ARRLEN_OPTS --verb "$surface" \
            -- "$WORK/emptyabs-$label/harness/harness"
    done
}

# The encode-bound driver's self-test does not depend on the backend, so it runs
# once here rather than once per variant inside run_variant.
python3 "$ROOT/tests/conformance/lib/check_encode_bounds.py" --self-test

# Pure C++20 corelib-cpp (default).
run_variant cpp "" "" "-I$CPP/include" SOFAB_CPP_DIR="$CPP" SOFAB_C_DIR="$CC"
# Same corelib, heap-free storage for every field the schema bounds. Runs the
# unmodified schemas: on this corelib an unbounded field is not an error, it just
# keeps its dynamic container.
run_variant cpp-static "" false "-I$CPP/include" SOFAB_CPP_DIR="$CPP" SOFAB_C_DIR="$CC"

# C++ wrapper over the C library, corelib-c-cpp (corelib: c-cpp). Only needs
# SOFAB_C_DIR; the generated Makefile compiles + links its C sources.
run_variant c-cpp-dynamic "c-cpp" true "-I$CC/src/include" SOFAB_C_DIR="$CC"
run_variant c-cpp-static  "c-cpp" false "-I$CC/src/include" SOFAB_C_DIR="$CC"

# The backend's own gated Go tests -- the union compile/run-time gates and the
# reserved-name collision test -- against both corelibs, every skip a failure
# (tests/conformance/lib/backend_tests.sh). They need two checkouts and
# run_backend_tests hands over one variable, so the c-cpp one is exported here.
echo "==> backend Go tests against both corelibs"
SOFAB_C_DIR="$CC"
export SOFAB_C_DIR
run_backend_tests generators/cpp SOFAB_CPP_DIR "$CPP"

# Receiver-side decode limits (generator#102), pure corelib-cpp only (the c-cpp
# profile is statically schema-bounded). An unbounded array claiming more than
# the configured max_dyn_array_count must fail the decode (LimitExceeded, raised
# inside sofab::readArrayCapped, which is handed the cap); the same bytes decode fine
# without a configured limit.
# These local cap legs are NOT made redundant by the check_refusal_category.py run
# inside run_variant: they also cover a skipped field never being capped (#420),
# the span budget, the allocation count and the same bytes under a looser cap.
echo "==> [cpp] receiver-side decode limits (generator#102)"
cat > "$WORK/dyn102.yaml" <<'YAML'
version: 1
messages:
  dyn: { payload: { a: { id: 0, type: array, items: { type: u64 } } } }
YAML
cat > "$WORK/cfg-limits.yaml" <<'YAML'
generic: { emit: project, max_dyn_array_count: 4 }
targets: { cpp: { namespace: sofabuffers } }
YAML
cat > "$WORK/cfg-nolimits.yaml" <<'YAML'
generic: { emit: project }
targets: { cpp: { namespace: sofabuffers } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-limits.yaml" --lang cpp --in "$WORK/dyn102.yaml" --out "$WORK/lim102" )
make -C "$WORK/lim102" SOFAB_CPP_DIR="$CPP" SOFAB_C_DIR="$CC" >/dev/null
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-nolimits.yaml" --lang cpp --in "$WORK/dyn102.yaml" --out "$WORK/nolim102" )
make -C "$WORK/nolim102" SOFAB_CPP_DIR="$CPP" SOFAB_C_DIR="$CC" >/dev/null
printf '\003\005\001\002\003\004\005' > "$WORK/over102.bin"   # id0 array, count 5 > cap 4
printf '\003\004\001\002\003\004' > "$WORK/in102.bin"         # count 4 == cap
if "$WORK/lim102/harness/harness" decode dyn < "$WORK/over102.bin" >/dev/null 2>&1; then
    echo "FAIL: [cpp] over-cap dynamic array (count 5 > max_dyn_array_count 4) must fail"; exit 1
fi
# The in-cap decode must not only succeed but PRESERVE the elements: a schema-
# unbounded native array is a std::vector<T> sized to the wire count, not a
# std::array<T, 0> that silently decodes empty (generator#112). Assert the values
# survive the round-trip, not just that decode returns success.
DEC=$("$WORK/lim102/harness/harness" decode dyn < "$WORK/in102.bin") || { echo "FAIL: [cpp] in-cap dynamic array must decode"; exit 1; }
echo "$DEC" | grep -q '"a":\[1,2,3,4\]' || { echo "FAIL: [cpp] unbounded native array lost its elements (regression generator#112); got: $DEC"; exit 1; }
"$WORK/nolim102/harness/harness" decode dyn < "$WORK/over102.bin" >/dev/null || { echo "FAIL: [cpp] under the target default the same bytes must decode"; exit 1; }
echo "==> [cpp] decode limits OK (over-cap rejected, in-cap preserves elements, unlimited accepted)"

# The string/blob half of the same rule, and the §7.3 ordering it turns on
# (generator#420). The cap is PASSED INTO readString/readBlob rather than tested
# in front of them, because the MESSAGE_SPEC §7.3 tag test lives inside the call:
# CORELIB_PLAN §6.2.1, "a skipped field is never capped". A guard in front runs
# BEFORE the tag test and so caps exactly the field it was required to skip --
# which is what this backend emitted until #420, and what the last case here
# pins. A unit test cannot see the difference: a removed guard with nothing
# replacing it reads the same in a diff, so the first two cases run the binary.
echo "==> [cpp] receiver caps ride into the read, behind the §7.3 tag test (generator#420)"
# The array field is load-bearing, and not as a subject: it is what makes the
# derived reassembly cap (SOFAB_MAX_DYN_BUFFERED_FIELD, #228) wide enough that
# these images reach readString at all. Sized off the string/blob caps alone it
# comes out at cap + 2 bytes, and an over-cap field always spans cap + 3 -- so
# every case below would be rejected by the byte budget before the per-field cap
# was ever consulted, and the test would pass while proving nothing.
cat > "$WORK/dyn420.yaml" <<'YAML'
version: 1
messages:
  dyn:
    payload:
      s: { id: 0, type: string }
      b: { id: 1, type: blob }
      a: { id: 2, type: array, items: { type: u64 } }
YAML
cat > "$WORK/cfg-420.yaml" <<'YAML'
generic: { emit: project, max_dyn_string_len: 8, max_dyn_blob_len: 8, max_dyn_array_count: 4 }
targets: { cpp: { namespace: sofabuffers } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-420.yaml" --lang cpp --in "$WORK/dyn420.yaml" --out "$WORK/lim420" )
make -C "$WORK/lim420" SOFAB_CPP_DIR="$CPP" SOFAB_C_DIR="$CC" >/dev/null
# No cap may be tested in generated code in front of a read; the whole point of
# #420 is that the corelib gets handed the number instead.
grep -q '_is.exceedLimit()' "$WORK/lim420/dyn.hpp" && {
    echo "FAIL: [cpp] a cap is checked in front of the read (§6.2.1, generator#420)"; exit 1; }
grep -q 'sofab::readStringCapped(_is, s, SOFAB_MAX_DYN_STRING_LEN);' "$WORK/lim420/dyn.hpp" || {
    echo "FAIL: [cpp] the string cap must be an argument to readStringCapped"; exit 1; }
# Header byte `id << 3 | wire`, wire 2 = Fixlen; then the length word
# `len << 3 | subtype`, subtype 2 = String, 3 = Blob (MESSAGE_SPEC §4).
printf '\002\112123456789' > "$WORK/over420.bin"  # s: 9 bytes > cap 8  -> reject
printf '\002\102' > "$WORK/in420.bin"             # s: 8 bytes == cap   -> accept
printf '12345678' >> "$WORK/in420.bin"
printf '\012\113AAAAAAAAA' > "$WORK/overb420.bin"  # b (id 1): 9 bytes > cap 8 -> reject
printf '\002\113AAAAAAAAA' > "$WORK/skip420.bin"  # a 9-byte BLOB at the string id
if "$WORK/lim420/harness/harness" decode dyn < "$WORK/over420.bin" >/dev/null 2>&1; then
    echo "FAIL: [cpp] over-cap unbounded string (9 > max_dyn_string_len 8) must be rejected"; exit 1
fi
if "$WORK/lim420/harness/harness" decode dyn < "$WORK/overb420.bin" >/dev/null 2>&1; then
    echo "FAIL: [cpp] over-cap unbounded blob (9 > max_dyn_blob_len 8) must be rejected"; exit 1
fi
DEC=$("$WORK/lim420/harness/harness" decode dyn < "$WORK/in420.bin") || {
    echo "FAIL: [cpp] at-cap string must decode -- a cap rejects, it never truncates"; exit 1; }
echo "$DEC" | grep -q '"s":"12345678"' || {
    echo "FAIL: [cpp] at-cap string lost its bytes; got: $DEC"; exit 1; }
# The one the pre-guard got wrong. A blob at a string-declared id contradicts the
# schema, so §7.3 skips it -- and a skipped field is never capped, however long
# it claims to be. The decode stays COMPLETE and `s` keeps its default.
DEC=$("$WORK/lim420/harness/harness" decode dyn < "$WORK/skip420.bin") || {
    echo "FAIL: [cpp] an over-cap BLOB at a string id must be SKIPPED, not capped (§6.2.1/§7.3)"; exit 1; }
echo "$DEC" | grep -q '"s":""' || {
    echo "FAIL: [cpp] the skipped field must bind nothing; got: $DEC"; exit 1; }
echo "==> [cpp] string/blob caps OK (over-cap rejected, at-cap intact, mis-typed skipped)"

# The NATIVE-ARRAY half of the same clause, on the same project (`a`, id 2,
# array<u64>, max_dyn_array_count: 4). The string/blob rows above pin one §7.3
# skip shape -- a contradicting fixlen SUBTYPE -- and neither of the two the
# array path can hit: a contradicting array KIND, and an id this message does not
# declare at all. They fail independently (CORELIB_PLAN §6.2.1, generator#410).
#
# Header `id << 3 | wire`, wire 3 = ARRAY_UNSIGNED, 4 = ARRAY_SIGNED:
#
#   14 05 …  a SIGNED array at the UNSIGNED-declared id 2
#   4b 05 …  an unsigned array at id 9, declared nowhere
#   13 05 …  the control: the matching kind at id 2, count 5 > cap 4
#   13 04 …  the control at the cap, count 4
#
# Both skip rows are over the cap, and both must stay Complete: a limit bounds an
# allocation, and a skipped field allocates nothing. What keeps them there is the
# same ordering #420 established for the payload reads -- the cap travels INTO
# readArrayCapped, behind the tag test, instead of guarding the call. A guard
# hoisted back in front reads identically in a diff and still passes the two
# controls; only these rows tell the two apart.
echo "==> [cpp] a §7.3-skipped array is never capped (§6.2.1, generator#410)"
printf '\024\005\000\000\000\000\000' > "$WORK/skipmistyped.bin"
printf '\113\005\001\001\001\001\001' > "$WORK/skipunknown.bin"
printf '\023\005\001\002\003\004\005' > "$WORK/arrover420.bin"
printf '\023\004\001\002\003\004'     > "$WORK/arrin420.bin"
for v in skipmistyped skipunknown; do
    ST=$("$WORK/lim420/harness/harness" status dyn < "$WORK/$v.bin" | head -n1)
    [ "$ST" = "COMPLETE" ] \
        || { echo "FAIL: [cpp] $v -- an over-cap SKIPPED array must stay COMPLETE, got $ST"; exit 1; }
    # ...and skipped means untouched: `a` keeps its default rather than being
    # sized from the skipped header's count (§7.3/§7.4).
    DEC=$("$WORK/lim420/harness/harness" decode dyn < "$WORK/$v.bin")
    echo "$DEC" | grep -q '"a":\[\]' \
        || { echo "FAIL: [cpp] $v -- a skipped field must bind nothing; got: $DEC"; exit 1; }
done
ST=$("$WORK/lim420/harness/harness" status dyn < "$WORK/arrover420.bin" | head -n1)
[ "$ST" = "LIMIT_EXCEEDED" ] \
    || { echo "FAIL: [cpp] the matching-kind over-cap control must stay LIMIT_EXCEEDED, got $ST"; exit 1; }
ST=$("$WORK/lim420/harness/harness" status dyn < "$WORK/arrin420.bin" | head -n1)
[ "$ST" = "COMPLETE" ] \
    || { echo "FAIL: [cpp] a count at the cap must decode, got $ST"; exit 1; }
echo "==> [cpp] array cap exclusivity OK (mis-typed kind and unknown id both skipped)"

# The OTHER §6.2.1 receiver cap in this decoder, and the one every image above is
# structurally unable to reach (generator#442).
#
# `sofab::Limits{SOFAB_MAX_DYN_BUFFERED_FIELD}` is a BYTE budget for reassembling
# one field (#228), derived from the worst-case span walk rather than configured.
# The lim420 project deliberately carries an array field to make that budget WIDE
# -- measured, 42 bytes there -- because otherwise its own images would be refused
# by the byte budget before the per-field cap they exist to test was ever
# consulted. The cost of that choice is a blind spot: skip420.bin's over-cap blob
# is skipped by the per-read cap while the span cap never fires, and no image
# above puts a SKIPPED field over the byte budget.
#
# corelib-cpp had exactly that defect -- the span cap fired on undeclared ids,
# §7.3 mismatches and skipped subtrees, returning LimitExceeded where Go returned
# COMPLETE (fixed in corelib-cpp#129). Measured against 0198cf0, the commit before
# that fix: the two images below are refused as LIMIT_EXCEEDED there, while
# skip420.bin decodes COMPLETE on that same buggy library. So this is not a second
# spelling of the case above; it is the half that case cannot see.
#
# A STRING-ONLY schema is what makes the budget tight: with max_dyn_string_len 8
# the walk yields 11 bytes, so a field spanning 19 is over the budget and under
# nothing else.
echo "==> [cpp] the field-span cap never reaches a skipped field either (generator#442)"
cat > "$WORK/span442.yaml" <<'YAML'
version: 1
messages:
  span:
    payload:
      s: { id: 0, type: string }
      n: { id: 1, type: u32 }
YAML
cat > "$WORK/cfg-442.yaml" <<'YAML'
generic: { emit: project, max_dyn_string_len: 8 }
targets: { cpp: { namespace: sofabuffers } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-442.yaml" --lang cpp --in "$WORK/span442.yaml" --out "$WORK/span442" )
# The budget is DERIVED, so the test states the number it reasoned about: a walk
# that changed would otherwise move the boundary and leave these images UNDER it,
# passing while proving nothing -- the very failure this case exists to close.
grep -q '#define SOFAB_MAX_DYN_BUFFERED_FIELD 11$' "$WORK/span442/span.hpp" || {
    echo "FAIL: [cpp] the derived span budget is no longer 11, so these images may no longer exceed it:"
    grep 'SOFAB_MAX_DYN_BUFFERED_FIELD' "$WORK/span442/span.hpp"; exit 1; }
make -C "$WORK/span442" SOFAB_CPP_DIR="$CPP" SOFAB_C_DIR="$CC" >/dev/null

# Each image is ONE message carrying both halves: the over-budget field, and a
# declared `n` behind it. Separate images could not tell a working skip from one
# that ate the next field -- only the neighbour's exact value does that.
#
#   3a 82 01 …   a 16-byte STRING at id 7, declared nowhere   (span 19 > 11)
#   02 83 01 …   a 16-byte BLOB at the string-declared id 0   (§7.3 mismatch)
#   08 2a        n = 42, the resync detector
SPAN442=AAAAAAAAAAAAAAAA
printf '\072\202\001%s\010\052' "$SPAN442" > "$WORK/span_unknown.bin"
printf '\002\203\001%s\010\052' "$SPAN442" > "$WORK/span_mistyped.bin"
for v in span_unknown span_mistyped; do
    ST=$("$WORK/span442/harness/harness" status span < "$WORK/$v.bin" | head -n1)
    [ "$ST" = "COMPLETE" ] || {
        echo "FAIL: [cpp] $v -- an over-BUDGET skipped field must stay COMPLETE (§6.2.1), got $ST"; exit 1; }
    DEC=$("$WORK/span442/harness/harness" decode span < "$WORK/$v.bin")
    echo "$DEC" | grep -q '"n":42' || {
        echo "FAIL: [cpp] $v -- the skip consumed the wrong span; the field behind it reads: $DEC"; exit 1; }
    echo "$DEC" | grep -q '"s":""' || {
        echo "FAIL: [cpp] $v -- a skipped field must bind nothing; got: $DEC"; exit 1; }
done

# The controls. A READ field over the budget is still refused -- and for a
# DECLARED field the two caps are inseparable by construction, the budget being
# derived so that nothing within its per-field cap can exceed it. That is exactly
# why the skipped rows above are the only place this cap is observable on its own,
# and why the blind spot could exist at all.
printf '\002\202\001%s' "$SPAN442" > "$WORK/span_read.bin"
ST=$("$WORK/span442/harness/harness" status span < "$WORK/span_read.bin" | head -n1)
[ "$ST" = "LIMIT_EXCEEDED" ] || {
    echo "FAIL: [cpp] a READ field over the same budget must stay LIMIT_EXCEEDED, got $ST"; exit 1; }
# ...and the budget must not refuse legitimate traffic: an at-cap string spans 10.
printf '\002\102' > "$WORK/span_ok.bin"
printf '12345678\010\052' >> "$WORK/span_ok.bin"
DEC=$("$WORK/span442/harness/harness" decode span < "$WORK/span_ok.bin") || {
    echo "FAIL: [cpp] an at-cap string is within the derived budget and must decode"; exit 1; }
echo "$DEC" | grep -q '"s":"12345678"' || {
    echo "FAIL: [cpp] at-cap string lost its bytes; got: $DEC"; exit 1; }
echo "==> [cpp] field-span cap exclusivity OK (skipped over-budget fields stay COMPLETE, reads still refused)"

# The WRAPPER-array half (generator#402 item 3, CORELIB_PLAN §6.2.1), and the
# only measurement that settles it: a nine-byte message must not be able to
# allocate.
#
# A wrapper array carries no count header -- its length is *highest present id +
# 1* (MESSAGE_SPEC §5.1) -- so the element INDEX is the array's length, and one
# element at a large id forces an arbitrarily large allocation out of nothing.
# §6.2.1 names the index for exactly that reason and puts the check "before the
# container it indexes into is extended". Before this cap was stated the images
# below decoded to **Complete** while allocating 134 MB, 100 MB and 100 MB.
#
# The verdict alone would not prove the fix, so the probe counts every global
# operator new and reads the counter around each decode: the assertion is that
# the allocation NEVER HAPPENED, not merely that an error came back afterwards.
# It also pins the two things the cap must NOT do -- reach a schema-bounded array
# (its own `maxcount:` governs, INVALID) and reject anything under the cap.
echo "==> [cpp] a wrapper array's element index is capped, and nothing is allocated (generator#402)"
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
targets: { cpp: { namespace: sofabuffers } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-402.yaml" --lang cpp --in "$WORK/dyn402.yaml" --out "$WORK/lim402" )
cat > "$WORK/probe402.cpp" <<'CPP'
#include <cstdio>
#include <cstdint>
#include <cstdlib>
#include <cstring>
#include <new>
#include <string>
#include <vector>

#include "dyn.hpp"

static std::size_t g_bytes = 0;

void *operator new(std::size_t n)
{
    g_bytes += n;
    void *p = std::malloc(n ? n : 1);
    if (!p) throw std::bad_alloc();
    return p;
}
void *operator new[](std::size_t n) { return operator new(n); }
void operator delete(void *p) noexcept { std::free(p); }
void operator delete[](void *p) noexcept { std::free(p); }
void operator delete(void *p, std::size_t) noexcept { std::free(p); }
void operator delete[](void *p, std::size_t) noexcept { std::free(p); }

static void putVarint(std::vector<std::uint8_t> &out, std::uint64_t v)
{
    while (v >= 0x80) { out.push_back(static_cast<std::uint8_t>((v & 0x7f) | 0x80)); v >>= 7; }
    out.push_back(static_cast<std::uint8_t>(v));
}

/* (id << 3) | wire; wire 2 = Fixlen, 6 = SequenceStart, 7 = SequenceEnd (§4.3, §4.9). */
static void hdr(std::vector<std::uint8_t> &out, std::uint64_t id, unsigned wire)
{
    putVarint(out, (id << 3) | wire);
}

static int failures = 0;

static const char *name(sofab::DecodeStatus st)
{
    switch (st)
    {
        case sofab::DecodeStatus::Complete:        return "Complete";
        case sofab::DecodeStatus::Incomplete:      return "Incomplete";
        case sofab::DecodeStatus::Invalid:         return "Invalid";
        case sofab::DecodeStatus::LimitExceeded:   return "LimitExceeded";
        case sofab::DecodeStatus::InvalidArgument: return "InvalidArgument";
    }
    return "?";
}

/* budget: the decode of a REJECTED image must allocate essentially nothing. It
 * is not zero-tolerant on purpose -- what is being excluded is the wire-sized
 * allocation, which is four orders of magnitude above this. */
static void run(const char *what, const std::vector<std::uint8_t> &wire, const char *want)
{
    const std::size_t budget = 65536;
    sofabuffers::Dyn out;
    /* Warm once so the measured decode counts wire-driven growth, not first touch. */
    (void)sofabuffers::Dyn::try_decode(wire.data(), wire.size(), out);
    out = sofabuffers::Dyn{};
    const std::size_t before = g_bytes;
    auto r = sofabuffers::Dyn::try_decode(wire.data(), wire.size(), out);
    const std::size_t used = g_bytes - before;
    std::printf("    %-34s verdict=%-15s allocated=%zu bytes\n", what, name(r.status()), used);
    if (std::strcmp(name(r.status()), want) != 0)
    {
        std::printf("FAIL: [cpp] %s: expected %s, got %s\n", what, want, name(r.status()));
        ++failures;
    }
    if (used > budget)
    {
        std::printf("FAIL: [cpp] %s: allocated %zu bytes -- the allocation the cap exists to prevent HAPPENED\n",
                    what, used);
        ++failures;
    }
}

int main()
{
    const std::uint64_t big = 2000000; /* ~64 MB of std::string, asked for in 8 bytes */

    std::vector<std::uint8_t> w;                  /* array<string>, schema-unbounded */
    hdr(w, 0, 6);
    hdr(w, big, 2);
    putVarint(w, (1 << 3) | 2);                   /* fixlen word: 1 byte, subtype String */
    w.push_back('A');
    hdr(w, 0, 7);
    std::printf("    attack message: %zu bytes, one element at index %llu\n",
                w.size(), static_cast<unsigned long long>(big));
    run("array<string> over-index", w, "LimitExceeded");

    std::vector<std::uint8_t> p;                  /* array<struct>: the object collector */
    hdr(p, 1, 6); hdr(p, big, 6); hdr(p, 0, 7); hdr(p, 0, 7);
    run("array<struct> over-index", p, "LimitExceeded");

    std::vector<std::uint8_t> n;                  /* array<array<string>>: the generated placer */
    hdr(n, 2, 6); hdr(n, big, 6); hdr(n, 0, 7); hdr(n, 0, 7);
    run("array<array<string>> over-index", n, "LimitExceeded");

    /* The schema bounds this one, so the cap must not touch it: its own `maxcount: 4`
     * governs and an over-index element is INVALID (MESSAGE_SPEC §7.1). */
    std::vector<std::uint8_t> b;
    hdr(b, 3, 6); hdr(b, big, 2); putVarint(b, (1 << 3) | 2); b.push_back('A'); hdr(b, 0, 7);
    run("bounded array<string> over-index", b, "Invalid");

    /* The element LENGTH cap, the collector's second axis: one element longer
     * than max_dyn_string_len, at a perfectly ordinary index. */
    std::vector<std::uint8_t> l;
    hdr(l, 0, 6); hdr(l, 0, 2); putVarint(l, (64 << 3) | 2);
    for (int i = 0; i < 64; ++i) l.push_back('A');
    hdr(l, 0, 7);
    run("array<string> over-long element", l, "LimitExceeded");

    /* The control: a sparse array under the caps decodes intact, at its wire
     * length -- highest present id + 1 -- and a cap never truncates. */
    std::vector<std::uint8_t> ok;
    hdr(ok, 0, 6); hdr(ok, 3, 2); putVarint(ok, (2 << 3) | 2);
    ok.push_back('h'); ok.push_back('i'); hdr(ok, 0, 7);
    sofabuffers::Dyn good;
    auto r = sofabuffers::Dyn::try_decode(ok.data(), ok.size(), good);
    if (!r.ok() || good.w.size() != 4 || good.w[3] != "hi")
    {
        std::printf("FAIL: [cpp] an in-cap sparse wrapper array must decode intact (len=%zu)\n", good.w.size());
        ++failures;
    }
    else
        std::printf("    %-34s verdict=Complete        len=%zu, last=\"%s\"\n",
                    "in-cap control", good.w.size(), good.w[3].c_str());

    return failures ? 1 : 0;
}
CPP
g++ -std=c++20 -O2 $WARNFLAGS -I"$WORK/lim402" -I"$CPP/include" "$WORK/probe402.cpp" -o "$WORK/probe402"
"$WORK/probe402" || { echo "FAIL: [cpp] wrapper-array receiver caps (generator#402, §6.2.1)"; exit 1; }
echo "==> [cpp] wrapper index + element caps OK (rejected before the allocation, bounded array untouched)"

# The derived reassembly cap is a BYTE budget (generator#228). It used to be
# derived from element COUNTS -- a different dimension -- so the corelib's
# exceedsBuffer rejected messages the per-field guards accept, through the
# generated try_decode, where a bare feed accepted them. Both shapes below are
# valid input that MUST decode; the amplification control pins that the cap still
# bites on input that is genuinely oversized.
echo "==> [cpp] reassembly cap is a byte budget, not a count (generator#228)"
cat > "$WORK/cfg-lim228.yaml" <<'YAML'
generic: { emit: project, max_dyn_array_count: 8 }
targets: { cpp: { namespace: sofabuffers } }
YAML
cat > "$WORK/dyn228.yaml" <<'YAML'
version: 1
messages:
  m: { payload: { a: { id: 0, type: array, items: { type: u32 } } } }
YAML
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-lim228.yaml" --lang cpp --in "$WORK/dyn228.yaml" --out "$WORK/lim228" )
make -C "$WORK/lim228" SOFAB_CPP_DIR="$CPP" SOFAB_C_DIR="$CC" >/dev/null
# The issue's vector: an array of exactly 8 elements, at max_dyn_array_count 8.
# 10 bytes on the wire -- above the count 8, which is why a count-derived cap
# rejected it. 03 (id 0, unsigned array) 08 (count 8) + 8 one-byte elements.
printf '\003\010\000\001\002\003\004\005\006\007' > "$WORK/atcap228.bin"
ST=$("$WORK/lim228/harness/harness" status m < "$WORK/atcap228.bin" | head -n1)
[ "$ST" = "COMPLETE" ] || { echo "FAIL: [cpp] an at-cap array (8 == max_dyn_array_count) -> $ST (want COMPLETE)"; exit 1; }
DEC=$("$WORK/lim228/harness/harness" decode m < "$WORK/atcap228.bin") || { echo "FAIL: [cpp] at-cap array must decode"; exit 1; }
echo "$DEC" | grep -q '"a":\[0,1,2,3,4,5,6,7\]' || { echo "FAIL: [cpp] at-cap array lost its elements; got: $DEC"; exit 1; }
# Control: one element past the cap is still LimitExceeded (the count guard).
printf '\003\011\000\001\002\003\004\005\006\007\010' > "$WORK/overcap228.bin"
ST=$("$WORK/lim228/harness/harness" status m < "$WORK/overcap228.bin" | head -n1)
[ "$ST" = "LIMIT_EXCEEDED" ] || { echo "FAIL: [cpp] over-cap array (9 > 8) -> $ST (want LIMIT_EXCEEDED)"; exit 1; }
# The sharper shape: a FULLY schema-bounded wrapper array (5 string elements of
# maxlen 16, 97 bytes on the wire) under a config that only caps the unbounded
# string. Nothing here is dynamic, yet a count-derived cap (5 * 10 = 50) rejected
# it -- the exact opposite of the "legitimately schema-bounded fields always still
# fit" property the cap exists to preserve.
# This leg and the #229 one below generate DIFFERENT storage code on cpp-static
# (InlineVector<FixedString<16>, 5> / FixedBytes<4> instead of std::vector), so
# they run on both storages. Every other cap leg above was checked to generate
# identical code with and without allow_dynamic: false and runs once.
for st in cpp cpp-static; do
    DYN=""; [ "$st" = cpp-static ] && DYN=", allow_dynamic: false"
    cat > "$WORK/cfg-lim228b-$st.yaml" <<YAML
    generic: { emit: project, max_dyn_string_len: 16 }
    targets: { cpp: { namespace: sofabuffers$DYN } }
YAML
    cat > "$WORK/bnd228.yaml" <<'YAML'
    version: 1
    messages:
      m:
        payload:
          sa: { id: 0, type: array, maxcount: 5, items: { type: string, maxlen: 16 } }
          s:  { id: 1, type: string }
YAML
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-lim228b-$st.yaml" --lang cpp --in "$WORK/bnd228.yaml" --out "$WORK/lim228b-$st" )
    make -C "$WORK/lim228b-$st" SOFAB_CPP_DIR="$CPP" SOFAB_C_DIR="$CC" >/dev/null
    python3 -c "
import sys
def varint(x):
    out = bytearray()
    while True:
        b = x & 0x7f; x >>= 7
        out.append(b | 0x80 if x else b)
        if not x: return bytes(out)
out = bytearray([0x06])                                  # sequence start, id 0
for i in range(5):                                       # element id IS its index
    out += varint((i << 3) | 2) + varint((16 << 3) | 2) + b'A' * 16
out += bytes([0x07])                                     # sequence end
sys.stdout.buffer.write(bytes(out))" > "$WORK/bnd228.bin"
    ST=$("$WORK/lim228b-$st/harness/harness" status m < "$WORK/bnd228.bin" | head -n1)
    [ "$ST" = "COMPLETE" ] || { echo "FAIL: [$st] a fully schema-bounded string array -> $ST (want COMPLETE)"; exit 1; }
    # Amplification control: a fixlen field claiming far more than any legitimate
    # field span is still stopped at the length word, before the bytes are buffered.
    python3 -c "
import sys
def varint(x):
    out = bytearray()
    while True:
        b = x & 0x7f; x >>= 7
        out.append(b | 0x80 if x else b)
        if not x: return bytes(out)
sys.stdout.buffer.write(bytes([0x0a]) + varint((1000000 << 3) | 2) + b'A' * 4)" > "$WORK/amp228.bin"
    ST=$("$WORK/lim228b-$st/harness/harness" status m < "$WORK/amp228.bin" | head -n1)
    [ "$ST" = "LIMIT_EXCEEDED" ] || { echo "FAIL: [$st] a 1 MB fixlen claim -> $ST (want LIMIT_EXCEEDED)"; exit 1; }
done
echo "==> [cpp, cpp-static] byte-dimensioned reassembly cap OK"

# generator#229 verbatim reproducer: a NESTED maxlen-4 blob (so the bound lives in
# a child SeqNode, the descend-into-child measure path) carrying an fp64 value. The
# subtype contradicts the declared blob, so S7.3 skips the field -- but the
# measure-phase schema used to maxlen-check any Fixlen at the id and reject the
# 8-byte payload as INVALID. Runs on both storages of corelib-cpp.
echo "==> [cpp] nested maxlen-4 blob vs a contradicting fp64 (generator#229)"
for st in cpp cpp-static; do
    DYN=""; [ "$st" = cpp-static ] && DYN=", allow_dynamic: false"
    printf 'generic: { emit: project }\ntargets: { cpp: { namespace: sofabuffers%s } }\n' "$DYN" > "$WORK/cfg-nolimits-$st.yaml"
    cat > "$WORK/probe229.yaml" <<'YAML'
    version: 1
    messages:
      probe:
        payload:
          nested:
            id: 10
            type: struct
            fields:
              bytes_field: { id: 3, type: blob, maxlen: 4 }
YAML
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-nolimits-$st.yaml" --lang cpp --in "$WORK/probe229.yaml" --out "$WORK/probe229-$st" )
    make -C "$WORK/probe229-$st" SOFAB_CPP_DIR="$CPP" SOFAB_C_DIR="$CC" >/dev/null
    # 56 (seq start id 10) 1a (fixlen id 3) 41 (fixlen word: len 8, FP64 subtype 1)
    # + the 8 bytes of 1.5 + 07 (seq end).
    printf '\126\032\101\000\000\000\000\000\000\370\077\007' > "$WORK/f229_fp64.bin"
    DEC=$("$WORK/probe229-$st/harness/harness" decode probe < "$WORK/f229_fp64.bin") \
        || { echo "FAIL: [$st] an fp64 at a maxlen-4 blob id must skip, not reject (generator#229)"; exit 1; }
    echo "$DEC" | grep -q '"bytes_field":\[\]' || { echo "FAIL: [$st] the skipped fp64 must leave bytes_field at its default; got: $DEC"; exit 1; }
    # Control: the same 8-byte payload with the MATCHING blob subtype (43 = len 8,
    # BLOB subtype 3) is genuinely over maxlen 4 -> INVALID; the bound still bites.
    printf '\126\032\103\000\000\000\000\000\000\370\077\007' > "$WORK/f229_blob8.bin"
    ST=$("$WORK/probe229-$st/harness/harness" status probe < "$WORK/f229_blob8.bin" | head -n1)
    [ "$ST" = "INVALID" ] || { echo "FAIL: [$st] an 8-byte BLOB at maxlen 4 -> $ST (want INVALID)"; exit 1; }
    # Control: over-bound AND truncated with the matching subtype still resolves to
    # INVALID, i.e. the gate did not weaken the S5.2 anti-folding order.
    ST=$(printf '\126\032\103\000\000' | "$WORK/probe229-$st/harness/harness" status probe | head -n1)
    [ "$ST" = "INVALID" ] || { echo "FAIL: [$st] over-maxlen(8>4)+truncated -> $ST (want INVALID)"; exit 1; }
    # Control: an in-bound blob (23 = len 4, BLOB subtype 3) decodes to its bytes.
    printf '\126\032\043\001\002\003\004\007' > "$WORK/f229_blob4.bin"
    DEC=$("$WORK/probe229-$st/harness/harness" decode probe < "$WORK/f229_blob4.bin") \
        || { echo "FAIL: [$st] an in-bound blob must decode"; exit 1; }
    echo "$DEC" | grep -q '"bytes_field":\[1,2,3,4\]' || { echo "FAIL: [$st] in-bound blob lost its bytes; got: $DEC"; exit 1; }
done
echo "==> [cpp, cpp-static] nested subtype-gated bound OK"

# corelib-c-cpp feature-subset configs. The C++ wrapper (sofab/sofab.hpp) gates
# its methods on ARRAY / FP64 / INT64 (SOFAB_CPP_HAVE_*), so generated C++ that
# avoids a disabled feature must still compile against the stripped wrapper. The
# wrapper hard-requires FIXLEN and SEQUENCE (it #errors if either is disabled —
# use the C API for those), so those two are only checked as expected rejections.
# (corelib-cpp is always all-features, so this applies to corelib-c-cpp only.)
# allow_dynamic: these subset schemas include string arrays without an element
# maxlen; the fixed profile keeps a std::vector<std::string> fallback for those
# (bounded strings still become FixedString<N>, exercised via the scalar fields).
cat > "$WORK/cfg-clib.yaml" <<'YAML'
targets: { cpp: { namespace: sofabuffers, corelib: c-cpp, allow_dynamic: true } }
YAML
echo "==> corelib-c-cpp feature-subset configs (generated C++ vs the gated wrapper)"
subset_cpp() {  # label  expect(ok|fail)  "DISABLE flags"  "yaml"
    name=$1; expect=$2; flags=$3; yaml=$4
    printf '%s' "$yaml" > "$WORK/subc_$name.yaml"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-clib.yaml" --lang cpp --in "$WORK/subc_$name.yaml" --out "$WORK/subc_$name" >/dev/null )
    # Through a translation unit that includes every header, as a consumer does:
    # a `#pragma once` header handed to g++ as the main file is a diagnostic of
    # its own. Only an ok leg takes $WARNFLAGS (see its definition).
    tu="$WORK/subc_$name/_tu.cpp"
    for h in "$WORK"/subc_$name/*.hpp; do printf '#include "%s"\n' "$h"; done > "$tu"
    strict=
    [ "$expect" = ok ] && strict=$WARNFLAGS
    if g++ -std=c++20 $strict -fsyntax-only $flags -I"$CC/src/include" "$tu" 2>/dev/null; then got=ok; else got=fail; fi
    [ "$got" = "$expect" ] || { echo "FAIL: [$name] expected $expect, got $got ($flags)"; exit 1; }
    echo "   [$name] $got"
}
# Definitions that AVOID the disabled feature must still build -- and RUN
# (generator#659): the project harness is built against the stripped wrapper and
# the stripped C library behind it (CFLAGS and CXXFLAGS both carry the flags), once
# more without them, and check_feature_subset.py shows that the features left on
# work (stripped and full builds write the same bytes and read each other's) and
# that a wire type that was compiled out is INVALID at an unknown id where the full
# build skips it (CORELIB_PLAN S5.2.2, S6.2.2). The shared vectors are deliberately
# not run on a stripped build: S6.2.2 measures conformance on the full build.
# Both c-cpp storages are generated and run: the heapless one (allow_dynamic: false,
# the default) is the profile this library ships for; the dynamic one is what the
# cfg-clib config above, which the rows that must fail use, generates.
FS="$ROOT/tests/conformance/lib/check_feature_subset.py"
# A failing --list inside a for-word-list would leave the loop empty and the leg
# green, so capture it first and demand the whole set.
rows=$(python3 "$FS" --list cpp) || { echo "FAIL: check_feature_subset.py --list cpp failed"; exit 1; }
[ "$(echo $rows | wc -w)" -eq 4 ] || { echo "FAIL: expected 4 cpp feature-subset rows, got: $rows"; exit 1; }
for st in dynamic static; do
    dyn=true; [ "$st" = static ] && dyn=false
    printf 'generic: { emit: project }\ntargets: { cpp: { namespace: sofabuffers, corelib: c-cpp, allow_dynamic: %s } }\n' \
        "$dyn" > "$WORK/cfg-fs-$st.yaml"
    for row in $rows; do
        flags=$(python3 "$FS" --flags "$row")
        python3 "$FS" --schema "$row" > "$WORK/subc_$row.yaml"
        ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-fs-$st.yaml" --lang cpp --in "$WORK/subc_$row.yaml" --out "$WORK/subrun-$st-$row" >/dev/null )
        cp -r "$WORK/subrun-$st-$row" "$WORK/subrunfull-$st-$row"
        make -C "$WORK/subrunfull-$st-$row" SOFAB_C_DIR="$CC" >/dev/null \
            || { echo "FAIL: [c-cpp-$st:$row] the full build of the subset schema did not build"; exit 1; }
        make -C "$WORK/subrun-$st-$row" SOFAB_C_DIR="$CC" CFLAGS="$flags" CXXFLAGS="$flags" >/dev/null \
            || { echo "FAIL: [c-cpp-$st:$row] generated C++ did not build against the stripped corelib ($flags)"; exit 1; }
        python3 "$FS" "c-cpp-$st" "$row" --full "$WORK/subrunfull-$st-$row/harness/harness" \
            -- "$WORK/subrun-$st-$row/harness/harness" || exit 1
    done
done
# Definitions that USE the disabled feature must fail to compile.
subset_cpp use_array fail "-DSOFAB_DISABLE_ARRAY_SUPPORT" \
    'version: 1
messages: { m: { payload: { arr: {id: 0, type: array, maxcount: 4, items: {type: u8}} } } }'
subset_cpp use_fp64 fail "-DSOFAB_DISABLE_FP64_SUPPORT" \
    'version: 1
messages: { m: { payload: { g: {id: 0, type: fp64} } } }'
subset_cpp use_int64 fail "-DSOFAB_DISABLE_INT64_SUPPORT" \
    'version: 1
messages: { m: { payload: { a: {id: 0, type: u64} } } }'
# The wrapper itself requires FIXLEN and SEQUENCE: disabling either is rejected.
subset_cpp req_fixlen fail "-DSOFAB_DISABLE_FIXLEN_SUPPORT" \
    'version: 1
messages: { m: { payload: { a: {id: 0, type: i32} } } }'
subset_cpp req_sequence fail "-DSOFAB_DISABLE_SEQUENCE_SUPPORT" \
    'version: 1
messages: { m: { payload: { a: {id: 0, type: i32} } } }'
echo "==> C++ feature-subset configs OK"

# CORELIB_PLAN S7.2 item 8 -- the shared file's `sequence_growth` block
# (generator#449). A wrapper array carries no element count: its length is
# highest present id + 1, so it GROWS as elements arrive, and the element INDEX
# is what the receiver cap bounds. Two ports that grow differently emit
# IDENTICAL bytes, so no vector can reach this -- the cases are a delivery
# sequence of ids, and the driver builds the message from them.
#
# The index check lives in GENERATED code in every backend, which is why this
# runs here and not only in the corelibs.
# Storage-independent: this schema generates identical code with and without
# allow_dynamic: false (checked), so it runs once.
echo "==> sequence_growth: a wrapper array grows to its highest id, and the index is the bound"
printf 'version: 1\nmessages:\n' > "$WORK/growth.yaml"
python3 "$ROOT/tests/conformance/lib/check_growth.py" --emit-schema >> "$WORK/growth.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-limits.yaml" --lang cpp --in "$WORK/growth.yaml" --out "$WORK/growth" )
make -C "$WORK/growth" SOFAB_CPP_DIR="$CPP" SOFAB_C_DIR="$CC" >/dev/null
# --cap must equal the max_dyn_array_count the config above generated with:
# the cases' indices are offsets onto it, so a mismatch moves the boundary.
python3 "$ROOT/tests/conformance/lib/check_growth.py" \
    "$CC/assets/test_vectors.json" "C++" --cap 4 \
    -- "$WORK/growth/harness/harness"

# max_message_size (generator#637, ARCHITECTURE §9.6): for an unbounded message the
# key is an imposed ceiling, so it must neither size the encode buffer nor refuse an
# encode. Encoded here at the default ceiling and at an explicit small one, with
# messages more than 4x above each; the budget half is the generate-time refusal.
echo "==> max_message_size: the ceiling never refuses an unbounded message (generator#637)"
mms_schema "$WORK/mms.yaml"
printf 'generic: { emit: project }\ntargets: { cpp: { namespace: sofabuffers } }\n' > "$WORK/cfg-mms-default.yaml"
printf 'generic: { emit: project }\ntargets: { cpp: { namespace: sofabuffers, max_message_size: 64 } }\n' > "$WORK/cfg-mms-small.yaml"
for mms in default:4096 small:64; do
    tag=${mms%%:*}; ceil=${mms#*:}
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-mms-$tag.yaml" --lang cpp --in "$WORK/mms.yaml" --out "$WORK/mms-$tag" )
    make -C "$WORK/mms-$tag" SOFAB_CPP_DIR="$CPP" SOFAB_C_DIR="$CC" >/dev/null
    check_max_size_limit cpp "$ceil" "$WORK/mms-$tag/us.hpp" '_maxSizeLimit = @@;$'
    check_max_message_size cpp "$ceil" -- "$WORK/mms-$tag/harness/harness"
done
check_max_message_budget cpp cpp 'namespace: sofabuffers'

# The unbounded one-shot encode() drains a fixed scratch into a vector (generator#653).
echo "==> stream encode, unbounded: a multi-KB message through the drain path (generator#653)"
stream_encode_schema "$WORK/stream-unbounded.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-mms-default.yaml" --lang cpp \
    --in "$WORK/stream-unbounded.yaml" --out "$WORK/stream-unbounded" )
make -C "$WORK/stream-unbounded" SOFAB_CPP_DIR="$CPP" SOFAB_C_DIR="$CC" >/dev/null
check_stream_encode cpp-unbounded --base64-bytes -- "$WORK/stream-unbounded/harness/harness"
# corelib: c-cpp is fixed storage: no unbounded encode, so the budget half and
# the rejection of an unbounded field only.
check_max_message_budget cpp-c-cpp cpp 'namespace: sofabuffers, corelib: c-cpp' --static


# CORELIB_PLAN S6.2 / generator#529: corelib-c-cpp may be built with a 32-bit
# value type (SOFAB_DISABLE_INT64_SUPPORT), and the (id<<3)|type field header is
# accumulated in it -- so SOFAB_ID_MAX drops to UINT32_MAX>>3 = 536,870,911 and a
# larger id is refused at RUN time with InvalidArgument. A C++ header includes no
# generated C header, so the wrapper carries its own compile-time guard; this is
# the c-cpp leg of the same check tests/conformance/c/run.sh runs. All three
# builds use the BIG descriptor profile, four times the narrowed ceiling, so
# nothing but the value-width guard can reject anything.
echo "==> [c-cpp] the value-width id guard fires on a 32-bit value build"
cat > "$WORK/wideid.yaml" <<'YAML'
version: 1
messages:
  wideid:
    payload:
      small: { id: 1, type: u32 }
      wide: { id: 536870912, type: u32 }
YAML
sed -e 's/wideid/narrowid/' -e 's/536870912/536870911/' "$WORK/wideid.yaml" > "$WORK/narrowid.yaml"
printf 'targets: { cpp: { namespace: sofabuffers, corelib: c-cpp } }\n' > "$WORK/cfg-idmax.yaml"
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-idmax.yaml" --lang cpp --in "$WORK/wideid.yaml" --out "$WORK/wideid" >/dev/null )
( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-idmax.yaml" --lang cpp --in "$WORK/narrowid.yaml" --out "$WORK/narrowid" >/dev/null )
BIG="-DSOFAB_OBJECT_DESCR_PROFILE=SOFAB_OBJECT_DESCR_BIG"
printf '#include "wideid.hpp"\n' > "$WORK/idmax_wide.cpp"
printf '#include "narrowid.hpp"\n' > "$WORK/idmax_narrow.cpp"
if g++ -std=c++20 -DSOFAB_DISABLE_INT64_SUPPORT $BIG -I"$CC/src/include" -I"$WORK/wideid" \
        -fsyntax-only "$WORK/idmax_wide.cpp" 2>/dev/null; then
    echo "FAIL: an id above SOFAB_ID_MAX must not compile on a SOFAB_DISABLE_INT64_SUPPORT"
    echo "      build -- every write of that field would return InvalidArgument (generator#529)"
    exit 1
fi
# Control 1: one id lower and the same build succeeds -- a ceiling, not a blanket refusal.
g++ -std=c++20 $WARNFLAGS -DSOFAB_DISABLE_INT64_SUPPORT $BIG -I"$CC/src/include" -I"$WORK/narrowid" \
    -fsyntax-only "$WORK/idmax_narrow.cpp" || {
    echo "FAIL: an id AT SOFAB_ID_MAX must still compile on a 32-bit value build"
    exit 1
}
# Control 2: the rejected schema builds on the full 64-bit value build, so the
# value width is what rejected it and not the descriptor profile.
g++ -std=c++20 $WARNFLAGS $BIG -I"$CC/src/include" -I"$WORK/wideid" \
    -fsyntax-only "$WORK/idmax_wide.cpp" || {
    echo "FAIL: the 64-bit value build has no narrowed id ceiling and must accept the schema"
    exit 1
}
echo "==> [c-cpp] value-width id guard fired as expected (both controls built)"

# Header macros on every platform. The macros a schema name cannot take as an
# identifier are measured on glibc, newlib, musl, MinGW and macOS
# (generators/cpp/macros.go; the Go tests above re-measured the list): each C
# library defines names the others do not (newlib EFTYPE, macOS DOMAIN), so a
# list taken on the host alone builds here and breaks elsewhere. Compile the
# collision schema's headers for each of them, on all four profiles.
for tool in arm-none-eabi-g++ zig; do
    command -v "$tool" >/dev/null 2>&1 || { echo "FAIL: $tool not on PATH (needed to build reserved.yaml for the other platforms)"; exit 1; }
done
# check_reserved_on <label> <include dir> <compiler...>: syntax only, but as a
# real object, because zig reports a missing output for -fsyntax-only.
check_reserved_on() {
    _label=$1; _inc=$2; shift 2
    for std in c++20 gnu++20; do
        "$@" -std=$std $WARNFLAGS -I"$_inc" -c "$WORK/platform-$_label.cpp" -o "$WORK/platform-$_label.$$.o" || {
            echo "FAIL: [$_label] reserved.yaml does not build with: $* -std=$std"; return 1; }
    done
}
for prof in "cpp:" "cpp-static:allow_dynamic: false" \
            "c-cpp-dynamic:corelib: c-cpp, allow_dynamic: true" "c-cpp-static:corelib: c-cpp"; do
    label=${prof%%:*}; opts=${prof#*:}
    printf 'targets: { cpp: { namespace: sofabuffers%s } }\n' "${opts:+, $opts}" > "$WORK/cfg-platform-$label.yaml"
    rm -rf "$WORK/platform-$label"
    ( cd "$ROOT" && go run ./cmd/sofabgen --config "$WORK/cfg-platform-$label.yaml" --lang cpp \
        --in "$ROOT/tests/conformance/cpp/reserved.yaml" --out "$WORK/platform-$label" ) >/dev/null
    for h in "$WORK/platform-$label"/*.hpp; do printf '#include "%s"\n' "$h"; done > "$WORK/platform-$label.cpp"
    case "$label" in c-cpp*) inc="$CC/src/include" ;; *) inc="$CPP/include" ;; esac
    # One platform per process, each with its own object file.
    pids=""
    for cxx in "arm-none-eabi-g++" "zig c++ -target x86_64-linux-musl" \
               "zig c++ -target x86_64-windows-gnu" "zig c++ -target aarch64-macos"; do
        tag=$(printf '%s' "$cxx" | tr -c 'a-z0-9' '_')
        cp "$WORK/platform-$label.cpp" "$WORK/platform-$label$tag.cpp"
        check_reserved_on "$label$tag" "$inc" $cxx &
        pids="$pids $!"
    done
    for pid in $pids; do wait "$pid" || exit 1; done
done
echo "==> reserved.yaml builds on newlib, musl, MinGW and macOS on all four profiles"

echo "PASS"
