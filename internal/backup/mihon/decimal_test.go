package mihon

import (
	"math"
	"testing"
)

func TestDecimal(t *testing.T) {
	for v, want := range map[float32]float64{
		0: 0, -1: -1, 1: 1, 2.5: 2.5, 63.1: 63.1, 63.2: 63.2, 63.3: 63.3, 10.05: 10.05, 1234.7: 1234.7,
		16777216: 16777216, 20261218: 20261218, float32(math.Inf(1)): math.Inf(1), float32(math.Inf(-1)): math.Inf(-1),
	} {
		got := Decimal(v)
		if got != want {
			t.Errorf("Decimal(%v) = %v, want %v", v, got, want)
		}
		if float32(got) != v {
			t.Errorf("Decimal(%v) does not convert back: %v", v, float32(got))
		}
	}
	if got := Decimal(float32(math.NaN())); !math.IsNaN(got) {
		t.Errorf("Decimal(NaN) = %v", got)
	}
}
