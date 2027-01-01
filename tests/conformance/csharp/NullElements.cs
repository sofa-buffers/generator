// A null element of an array is the element default (MESSAGE_SPEC §5.1): the message
// must encode to the bytes of the same array with default elements in their place, and
// keep its length. run.sh generates Holes from null_elements.yaml.
using System;
using System.Collections.Generic;
using System.Linq;
using Sofabuffers;

static class NullElements {
    static List<T> Fill<T>(int[] at, Func<T> value, Func<T> missing) =>
        Enumerable.Range(0, 3).Select(i => at.Contains(i) ? missing() : value()).ToList();

    static Holes Make(int[] at, bool nulls) {
        T D<T>(T d) where T : class => nulls ? null : d;
        return new Holes {
            s = Fill(at, () => new Holes_S { x = 7 }, () => D(new Holes_S())),
            u = Fill(at, () => new Holes_U { A = 7 }, () => D(new Holes_U())),
            n = Fill(at, () => new List<ulong> { 7 }, () => D(new List<ulong>())),
            t = Fill(at, () => new List<string> { "z" }, () => D(new List<string>())),
            d = Fill(at, () => new List<List<ulong>> { new() { 7 } }, () => D(new List<List<ulong>>())),
            str = Fill(at, () => "z", () => D("")),
            bin = Fill(at, () => new byte[] { 7 }, () => D(Array.Empty<byte>())),
        };
    }

    static int Main() {
        foreach (var at in new[] { new[] { 1 }, new[] { 2 }, new[] { 0 }, new[] { 1, 2 }, new[] { 0, 1, 2 } }) {
            string where = "null at " + string.Join(",", at);
            byte[] got = Make(at, true).Encode(), want = Make(at, false).Encode();
            if (!got.SequenceEqual(want)) {
                Console.Error.WriteLine($"{where}: {Convert.ToHexString(got)}, want {Convert.ToHexString(want)}");
                return 1;
            }
            var back = Holes.Decode(got);
            int[] lengths = { back.s.Count, back.u.Count, back.n.Count, back.t.Count, back.d.Count, back.str.Count, back.bin.Count };
            if (lengths.Any(l => l != 3)) {
                Console.Error.WriteLine($"{where}: lengths {string.Join(",", lengths)}");
                return 1;
            }
        }
        return 0;
    }
}
