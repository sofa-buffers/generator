#!/usr/bin/env python3
"""The two NaN checks a `recode` verb cannot make (CORELIB_PLAN §4.6, §6.5).

`tests/conformance/lib/check_nan.py` runs its table through every target's
harness, bytes in and bytes out, on the one-shot path. This runs the same table,
imported from there, in process, and adds:

- the value the caller reads: a NaN where the wire held one (which NaN has no
  meaning, §4.6), and the exact number everywhere else;
- the streaming decode, at three chunk sizes. 3 lands inside a float, so a
  reassembly path that drops or re-orders payload bytes shows up there.

It asserts its own engine: corelib-py falls back to pure Python whenever
`sofab._speedups` cannot be imported, and the two engines carry separate float
code, so an accelerator missing here would make the native pass a silent
duplicate of the pure one (generator#451).

Usage: nan_check.py <generated-project-dir> <native|python>
"""

import os
import struct
import sys

import sofab
from sofab import Status

from engine import require_engine

sys.path.insert(1, os.path.join(os.path.dirname(os.path.abspath(__file__)),
                                "..", "lib"))
from check_nan import WIDTHS, build_table, is_nan  # noqa: E402

CHUNK_SIZES = (1, 3, 4096)

failures = 0


def fail(what, detail):
    global failures
    print("FAIL: %s: %s" % (what, detail))
    failures += 1


def flat(value):
    """Every float of a member, in order: a scalar, an array or rows of arrays."""
    if isinstance(value, float):
        return [value]
    return [x for v in value for x in flat(v)]


def flat_words(words):
    return [x for w in words for x in (w if isinstance(w, tuple) else (w,))]


def check(what, msg, row):
    got, words = flat(getattr(msg, row.field)), flat_words(row.words)
    if len(got) != len(words):
        fail(what, "%d value(s), want %d" % (len(got), len(words)))
        return
    for i, (value, word) in enumerate(zip(got, words)):
        want = struct.unpack(row.width.fcode, struct.pack(row.width.icode, word))[0]
        # Numbers are compared as bit patterns, because 0.0 == -0.0.
        if (value == value if is_nan(row.width, word)
                else struct.pack("<d", value) != struct.pack("<d", want)):
            fail(what, "value %d is %r for wire word 0x%X" % (i, value, word))
    out = msg.encode()
    if out != row.want:
        fail(what, "wrote %s, want %s" % (out.hex(), row.want.hex()))


def main(argv):
    if len(argv) != 3:
        print(__doc__.strip().splitlines()[-1])
        return 2
    if not require_engine(argv[2]):
        return 2
    print("   engine: sofab.IMPL = %s" % sofab.IMPL)
    sys.path.insert(0, argv[1])
    import harness  # noqa: E402 -- the generated project is only on the path now

    rows = [r for w in WIDTHS for r in build_table(w)]
    for row in rows:
        cls = harness.MESSAGES[row.width.message]
        check("one-shot %s" % row.label, cls.decode(row.wire), row)
        for size in CHUNK_SIZES:
            what = "chunk=%d %s" % (size, row.label)
            dec, st = cls.decoder(), None
            for i in range(0, len(row.wire), size):
                st = dec.feed(row.wire[i:i + size])
            if st is not Status.COMPLETE:
                fail(what, "reported %s, want COMPLETE" % (st,))
                continue
            check(what, dec.message, row)
    if failures:
        return 1
    print("   NaN values and streaming: %d fixtures x (one-shot + %d chunk sizes)"
          % (len(rows), len(CHUNK_SIZES)))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
