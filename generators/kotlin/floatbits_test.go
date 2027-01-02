package kotlin

import (
	"strings"
	"testing"

	"github.com/sofa-buffers/generator/internal/ir"
)

// A float scalar is compared with its default by bit pattern, against an integer
// literal the generator computes (-0.0 is not the default 0).
func TestKotlinFloatScalarComparesBits(t *testing.T) {
	for _, c := range []struct {
		f    *ir.Field
		want string
	}{
		{&ir.Field{Kind: ir.KindFP32}, "x.toRawBits() != 0"},
		{&ir.Field{Kind: ir.KindFP32, Default: 1.5}, "x.toRawBits() != 1069547520"},
		{&ir.Field{Kind: ir.KindFP64, Default: 1.5}, "x.toRawBits() != 4609434218613702656L"},
	} {
		if got := floatBitsNe(c.f, "x"); got != c.want {
			t.Errorf("%v default %v: got %q, want %q", c.f.Kind, c.f.Default, got, c.want)
		}
	}
}

// An fp32 is stored and written as the Float it is. NaN has one encoding, which
// the corelib writes (CORELIB_PLAN §4.6), so no wire bits are kept beside a value
// and none are taken from the stream (generator#812).
func TestKotlinFp32IsAPlainFloat(t *testing.T) {
	out := genFromYAML(t, `version: 1
messages:
  M:
    payload:
      f: { id: 0, type: fp32 }
      fFp32Bits: { id: 1, type: u8 }
      a: { id: 2, type: array, maxcount: 4, items: { type: fp32 } }
      rows: { id: 3, type: array, maxcount: 2, items: { type: array, maxcount: 3, items: { type: fp32 } } }
`, map[string]any{})
	src := out["src/main/kotlin/message/M.kt"]
	if src == "" {
		for p := range out {
			t.Logf("emitted %s", p)
		}
		t.Fatal("no M.kt")
	}
	for _, want := range []string{
		"    public var f: Float = 0.0f\n",
		"    public var fFp32Bits: UByte = ", // a name like any other
		"os.writeFp32(0, this.f)\n",
		"    override fun fp32(id: Int, value: Float) {",
		"0 -> { m.f = value }",
		"m.a[ai] = value; ai++",
		"_arowFloat[ai] = value; ai++",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, bad := range []string{"fp32Bits(", "fp32BitsView", "putFp32Bits", "fp32NaNBits", "afv"} {
		if strings.Contains(src, bad) {
			t.Errorf("still emits %q", bad)
		}
	}
}
