#!/usr/bin/env python3
"""Every float NaN is re-encoded as the canonical one, and nothing else changes.

Usage:
  check_nan.py --emit-schema
  check_nan.py <label> [--cwd DIR] [--verb recode] -- <harness argv...>

CORELIB_PLAN §4.6 states one rule for both widths: decode accepts every NaN, and
encode writes every NaN as `0x7FC00000` (fp32) or `0x7FF8000000000000` (fp64),
whatever its sign, kind or payload. Every other value goes out with its exact
bits. The corelib does this; what a generated layer can still get wrong is to drop
a NaN, to treat one as the field's default, or to pass wire bytes around the
corelib's float writers.

The verb is wire -> object -> wire. JSON has no one rendering for a NaN (python
writes the bare token `NaN`, TypeScript writes `null`), so a check over
`encode`/`decode` would test the harness's JSON dialect instead.

## The table

The driver prints the messages it asserts against (`--emit-schema`), so the ids
and defaults it expects cannot drift from the ones the suite builds. Each width
has one message with the four positions generated code writes separately: a
scalar, a scalar and an array with a declared default, an array, and an array of
arrays. The NaNs differ in the quiet bit, the payload and the sign, because those
are three things an encoder can let through separately.

Beside them are the rows that must NOT change: ordinary values, and both
infinities, which differ from a NaN only in the empty mantissa. And the §2 rows:
an encoded value that equals the field's default re-encodes as the empty message,
while an all-zero array of a field with no declared default is a value and stays.
Without the unchanged rows a harness that wrote nothing would pass, and without
the changed ones a harness that echoed its input would.

`recode` is one-shot. Python's `nan_check.py` imports this table and runs it on the
streaming surface and against the decoded values too.
"""

import collections
import concurrent.futures
import os
import struct
import subprocess
import sys

# §4.3 wire types.
WT_FIXLEN = 2
WT_ARRAY_FIXLEN = 5
WT_SEQ_START = 6
SEQ_END = b"\x07"

SCALAR, SCALAR_D, ARRAY, ARRAY_D, MATRIX = range(5)
SCALAR_DEFAULT = 1.5
ARRAY_DEFAULT = (0.0, -1.5, 3.25)

# One float width: its message, its §4.6 subtype, its struct codes, the canonical
# NaN, the position of the sign bit and the mantissa width.
Width = collections.namedtuple(
    "Width", "message type subtype size fcode icode canonical sign mantissa")
WIDTHS = (
    Width("nanfp32", "fp32", 0, 4, "<f", "<I", 0x7FC00000, 31, 23),
    Width("nanfp64", "fp64", 1, 8, "<d", "<Q", 0x7FF8000000000000, 63, 52),
)

# `wire` is what the harness reads and `want` what it must write back. `field` and
# `words` (a flat tuple, or one tuple per matrix row) are for nan_check.py.
Row = collections.namedtuple("Row", "label width field words wire want")

SCHEMA = """\
  %(m)s:
    payload:
      s:  { id: 0, type: %(t)s }
      d:  { id: 1, type: %(t)s, default: 1.5 }
      a:  { id: 2, type: array, maxcount: 4, items: { type: %(t)s } }
      ad: { id: 3, type: array, maxcount: 4, items: { type: %(t)s }, default: [0.0, -1.5, 3.25] }
      m:  { id: 4, type: array, maxcount: 2, items: { type: array, maxcount: 4, items: { type: %(t)s } } }
"""
FIELDS = ("s", "d", "a", "ad", "m")


def varint(n):
    out = bytearray()
    while True:
        b = n & 0x7F
        n >>= 7
        if not n:
            out.append(b)
            return bytes(out)
        out.append(b | 0x80)


def is_nan(w, word):
    inf = ((1 << (w.sign - w.mantissa)) - 1) << w.mantissa
    return (word & ((1 << w.sign) - 1)) > inf


def bits(w, value):
    return struct.unpack(w.icode, struct.pack(w.fcode, value))[0]


def payload(w, words, canonical):
    return b"".join(
        struct.pack(w.icode, w.canonical if canonical and is_nan(w, x) else x)
        for x in words)


def scalar(w, fid, words, canonical=False):
    return (varint(fid << 3 | WT_FIXLEN) + varint(w.size << 3 | w.subtype)
            + payload(w, words, canonical))


def array(w, fid, words, canonical=False):
    return (varint(fid << 3 | WT_ARRAY_FIXLEN) + varint(len(words))
            + varint(w.size << 3 | w.subtype) + payload(w, words, canonical))


def matrix(w, fid, rows, canonical=False):
    return (varint(fid << 3 | WT_SEQ_START)
            + b"".join(array(w, i, r, canonical) for i, r in enumerate(rows))
            + SEQ_END)


def build_table(w):
    neg = 1 << w.sign
    quiet = 1 << (w.mantissa - 1)
    inf = w.canonical ^ quiet
    snan, qnan = inf | 1, w.canonical | 1
    one, two5 = bits(w, 1.0), bits(w, 2.5)

    rows = []

    def add(what, fid, write, words, absent=False):
        rows.append(Row("%s %s" % (w.type, what), w, FIELDS[fid], tuple(words),
                        write(w, fid, words),
                        b"" if absent else write(w, fid, words, True)))

    for what, word in (("sNaN", snan), ("qNaN", qnan), ("-sNaN", neg | snan),
                       ("-qNaN", neg | qnan), ("-canonical", neg | w.canonical),
                       ("canonical", w.canonical), ("+inf", inf),
                       ("-inf", neg | inf), ("2.5", two5)):
        add("scalar %s" % what, SCALAR, scalar, (word,))
    add("scalar with a default: -sNaN", SCALAR_D, scalar, (neg | snan,))
    add("array sNaN|1.0|-sNaN", ARRAY, array, (snan, one, neg | snan))
    add("array qNaN|-qNaN|inf|-inf", ARRAY, array,
        (qnan, neg | qnan, inf, neg | inf))
    add("array with a default: 0|-sNaN|3.25", ARRAY_D, array,
        (0, neg | snan, bits(w, 3.25)))
    add("matrix sNaN|1.0 / 2.5|-qNaN|qNaN", MATRIX, matrix,
        ((snan, one), (two5, neg | qnan, qnan)))
    # §2: no default is declared, so the default is the EMPTY array.
    add("array 0|0|0, not the default", ARRAY, array, (0, 0, 0))
    # §2: an encoded default is an absent field.
    add("scalar at its default", SCALAR, scalar, (0,), absent=True)
    add("scalar at its declared default", SCALAR_D, scalar,
        (bits(w, SCALAR_DEFAULT),), absent=True)
    add("array at its declared default", ARRAY_D, array,
        tuple(bits(w, v) for v in ARRAY_DEFAULT), absent=True)
    return rows


def opt(args, name, default=None):
    return args[args.index(name) + 1] if name in args else default


def main():
    argv = sys.argv[1:]
    if argv == ["--emit-schema"]:
        for w in WIDTHS:
            sys.stdout.write(SCHEMA % {"m": w.message, "t": w.type})
        return 0
    if "--" not in argv or argv.index("--") in (0, len(argv) - 1):
        print("FAIL: usage: check_nan.py --emit-schema | "
              "<label> [--cwd DIR] [--verb V] -- <harness argv...>")
        return 1
    sep = argv.index("--")
    head, cmd = argv[:sep], argv[sep + 1:]
    label, cwd, verb = head[0], opt(head, "--cwd"), opt(head, "--verb", "recode")
    rows = [r for w in WIDTHS for r in build_table(w)]

    def run(row):
        p = subprocess.run(cmd + [verb, row.width.message], input=row.wire, cwd=cwd,
                           stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        return p.returncode, p.stdout, p.stderr.decode("utf-8", "replace").strip()

    # One process per row; the rows are independent and judged in table order.
    with concurrent.futures.ThreadPoolExecutor(
            max_workers=min(8, os.cpu_count() or 2)) as pool:
        results = list(pool.map(run, rows))

    failures = 0
    for row, (rc, out, err) in zip(rows, results):
        if rc != 0:
            print("FAIL [%s] %s: must decode, exit %d: %s" % (label, row.label, rc, err))
        elif out != row.want:
            print("FAIL [%s] %s: wrong bytes" % (label, row.label))
            print("  in   %s\n  want %s\n  got  %s"
                  % (row.wire.hex(), row.want.hex() or "(nothing)",
                     out.hex() or "(nothing)"))
        else:
            continue
        failures += 1
    if failures:
        return 1
    print("%s NaN: %d fixtures through `%s`, fp32 and fp64" % (label, len(rows), verb))
    return 0


if __name__ == "__main__":
    sys.exit(main())
