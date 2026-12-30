#!/usr/bin/env python3
"""The two fp32 oracles a `recode` verb cannot reach (CORELIB_PLAN §6.5).

The concern itself -- every fp32 NaN is accepted and written back as `0x7FC00000`,
every other value with its exact bits -- lives in one shared driver,
`tests/conformance/lib/check_fp32_nan.py`, which TypeScript, Python and Dart run
over their harness `recode` verb (generator#468).
This file is what is LEFT of python's copy: the two surfaces a wire -> wire
subprocess cannot express. It imports the shared FIXTURE TABLE rather than
carrying one, so the rows here and the rows there cannot drift apart again.

## Leg 1: the materialized value

The value the caller reads (`msg.somefp32`, `msg.somefloatarray[i]`) must be a NaN
where the wire held one, and the exact fp64 image of the wire word everywhere else.
Which NaN is not checked: §4.6 gives its bits no meaning.

## Leg 2: the streaming decode surface

§6.5 asks for the outcome on every decode surface, and `recode` is one-shot in
all three harnesses. Here the same fixtures are fed through `cls.decoder()` at
three chunk widths, and both oracles run on the result of each. Chunk 3 is the
point of the sweep: it lands INSIDE the 4-byte fp32 word rather than beside it,
so a reassembly path that drops or re-orders payload bytes shows up there and
not at 1. (This cannot be folded into `check_chunk_invariance.py` either: that
driver compares parsed JSON VALUES, and two separately parsed NaNs are never
equal in python, so every NaN fixture would fail there spuriously.)

The one-shot leg is kept beside them as the reference the chunked ones must
match; it is not a second decoder (generated `decode(data)` is literally one
`Decoder(...).feed(data)`), but it is the public entry point and the
`MAX_FIELD_SPAN` reassembly sizing the backend derives for it.

## Why it asserts its own engine

run.sh runs it once per engine, but its own `require_engine` checked a DIFFERENT
process; corelib-py falls back to pure Python whenever `sofab._speedups` cannot
be imported, so an accelerator missing here would make the native pass a silent
duplicate of the pure one, both printing success (generator#451). The two
engines narrow and widen fp32 with separate code, which is exactly why this
runs twice. The shared driver spawns a subprocess and inherits `SOFAB_PUREPYTHON`,
so it selects an engine but cannot assert one; that is this file's job.

Usage: fp32_nan_check.py <generated-project-dir> <native|python> <schema.yaml>
       (asserts the engine it actually loaded; exits non-zero on failure)
"""

import os
import struct
import sys

import sofab
from sofab import Status

# The engine oracle is shared with the other per-engine drivers in this
# directory (see engine.py); sys.path[0] is this directory.
from engine import require_engine

# ...and the fixtures are shared with the driver the other two suites run, so
# "the rows python checks" and "the rows the family checks" are one list.
sys.path.insert(1, os.path.join(os.path.dirname(os.path.abspath(__file__)),
                                "..", "lib"))
from check_fp32_nan import build_table, is_nan, parse_fp32_field  # noqa: E402

# Chunk widths for the streaming surface. 1 puts a boundary between every pair
# of bytes; 3 lands inside the 4-byte fp32 word rather than beside it (a
# reassembly path that drops or re-orders payload bytes shows up here and not at
# 1); 4096 is the whole message in one feed, the reference the other two must
# match.
CHUNK_SIZES = (1, 3, 4096)

# The message the shared table is built from -- example.yaml's two fp32
# positions, `somefp32` (id 8, default 0) and `somefloatarray` (id 17, an
# fp32[3] with a DECLARED default, which is what makes the §2 array row
# expressible here at all).
MESSAGE = "myfirstmessage"
SCALAR = "somefp32"
ARRAY = "somefloatarray"

failures = 0


def fail(what, detail):
    global failures
    print("FAIL: %s: %s" % (what, detail))
    failures += 1


def fp64_bits(value):
    return struct.unpack("<Q", struct.pack("<d", value))[0]


def check_values(what, msg, row):
    """The value the caller reads: a NaN for a NaN, otherwise the exact number.

    Numbers are compared as fp64 bit patterns, because `0.0 == -0.0`.
    """
    got = getattr(msg, row.field)
    values = [got] if row.kind == "scalar" else list(got)
    if len(values) != len(row.words):
        fail(what, "%s materialized %d element(s), expected %d"
                   % (row.field, len(values), len(row.words)))
        return
    for i, (value, word) in enumerate(zip(values, row.words)):
        if not isinstance(value, float):
            fail(what, "%s[%d] is not a float: %r" % (row.field, i, value))
            continue
        if is_nan(word):
            ok = value != value
        else:
            ok = fp64_bits(value) == fp64_bits(
                struct.unpack("<f", struct.pack("<I", word))[0])
        if not ok:
            fail(what, "%s[%d] is %r for wire word 0x%08X"
                       % (row.field, i, value, word))


def check_wire(what, msg, row):
    """Re-encode a decoded message and diff the bytes.

    The shared driver makes this assertion on the one-shot `recode` verb; it is
    repeated here because the STREAMING surface has no such verb, and running
    the same oracle on both surfaces is what makes them comparable.

    A row whose `want` is empty carried a value equal to the field's default, so
    §2 normalization must drop the field and the re-encode is the EMPTY message.
    Anything else -- including a re-encode that raises -- is a failure.
    """
    try:
        out = msg.encode()
    except Exception as exc:  # noqa: BLE001 -- any failure here is this check's
        fail(what, "re-encoding the decoded message raised %r" % (exc,))
        return
    if row.want:
        if out != row.want:
            fail(what, "wrong bytes on re-encode")
            print("  want %s" % row.want.hex())
            print("  got  %s" % out.hex())
    elif out:
        fail(what, "a value equal to the field's default must re-encode as the "
                   "empty message (MESSAGE_SPEC §2), got %s" % out.hex())


def check(what, msg, row):
    check_values(what, msg, row)
    check_wire(what, msg, row)


def main(argv):
    if len(argv) != 4:
        print("\n".join(__doc__.strip().splitlines()[-2:]))
        return 2
    if not require_engine(argv[2]):
        return 2
    print("   engine: sofab.IMPL = %s" % sofab.IMPL)
    rows = build_table(
        parse_fp32_field(argv[3], MESSAGE, SCALAR, want_array=False),
        parse_fp32_field(argv[3], MESSAGE, ARRAY, want_array=True),
    )
    sys.path.insert(0, argv[1])
    # The harness's own message map, so this driver and the generated project
    # agree on which class a message name means without a second copy of the
    # backend's name-exporting rule.
    import harness  # noqa: E402 -- the generated project is only on the path now

    for row in rows:
        cls = harness.MESSAGES[row.message]

        # ---- surface 1: the one-shot path ---------------------------------
        try:
            msg = cls.decode(row.wire)
        except Exception as exc:  # noqa: BLE001
            fail("one-shot %s" % row.label, "must decode, raised %r" % (exc,))
            continue
        check("one-shot %s" % row.label, msg, row)

        # ---- surface 2: the streaming path, at several splits --------------
        # A narrowing that only runs on the whole-payload delivery path would
        # pass leg 1 while a split fp32 word came back wrong.
        for size in CHUNK_SIZES:
            dec = cls.decoder()
            st = None
            for i in range(0, len(row.wire), size):
                st = dec.feed(row.wire[i:i + size])
            if st is not Status.COMPLETE:
                fail("streaming(chunk=%d) %s" % (size, row.label),
                     "reported %s, expected COMPLETE" % (st,))
                continue
            check("streaming(chunk=%d) %s" % (size, row.label), dec.message, row)

    if failures:
        return 1
    print("   fp32 value + streaming oracles: %d shared fixtures x (1 one-shot "
          "+ %d chunk sizes) x (value + re-encode)"
          % (len(rows), len(CHUNK_SIZES)))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
