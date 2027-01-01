package message;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import java.util.function.Supplier;

/**
 * A null element of an array is the element default (MESSAGE_SPEC §5.1): the message
 * must encode to the bytes of the same array with default elements in their place, and
 * keep its length. run.sh generates Holes from null_elements.yaml.
 */
public final class NullElements {
    private static <T> List<T> fill(List<Integer> at, boolean nulls, Supplier<T> value, Supplier<T> dflt) {
        List<T> out = new ArrayList<>();
        for (int i = 0; i < 3; i++) out.add(!at.contains(i) ? value.get() : nulls ? null : dflt.get());
        return out;
    }

    private static Holes make(List<Integer> at, boolean nulls) {
        Holes m = new Holes();
        m.s = fill(at, nulls, () -> { Holes_S s = new Holes_S(); s.x = 7; return s; }, Holes_S::new);
        m.u = fill(at, nulls, () -> { Holes_U u = new Holes_U(); u.setA(7); return u; }, Holes_U::new);
        m.n = fill(at, nulls, () -> new long[] {7}, () -> new long[0]);
        m.t = fill(at, nulls, () -> new ArrayList<>(List.of("z")), ArrayList::new);
        m.d = fill(at, nulls, () -> new ArrayList<>(List.of(new long[] {7})), ArrayList::new);
        m.str = fill(at, nulls, () -> "z", () -> "");
        m.bin = fill(at, nulls, () -> new byte[] {7}, () -> new byte[0]);
        return m;
    }

    public static void main(String[] args) throws Exception {
        for (List<Integer> at : List.of(List.of(1), List.of(2), List.of(0), List.of(1, 2), List.of(0, 1, 2))) {
            byte[] got = make(at, true).encode();
            byte[] want = make(at, false).encode();
            if (!Arrays.equals(got, want)) {
                throw new AssertionError("null at " + at + ": " + Arrays.toString(got) + ", want " + Arrays.toString(want));
            }
            Holes back = Holes.decode(got);
            for (List<?> l : List.<List<?>>of(back.s, back.u, back.n, back.t, back.d, back.str, back.bin)) {
                if (l.size() != 3) throw new AssertionError("null at " + at + ": length " + l.size());
            }
        }
    }
}
