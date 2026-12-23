package mihon

import (
	"math"
	"strconv"
)

// Decimal widens v to the float64 its shortest decimal form names. Backups
// hold chapter numbers and scores in single precision, and a plain
// conversion exposes the rounding: 63.2 would become 63.20000076293945,
// which no longer equals the 63.2 a source or tracker reports. Converting
// the result back to float32 yields v again.
func Decimal(v float32) float64 {
	f := float64(v)
	if f == math.Trunc(f) || math.IsNaN(f) {
		return f
	}
	d, err := strconv.ParseFloat(strconv.FormatFloat(f, 'g', -1, 32), 64)
	if err != nil {
		return f
	}
	return d
}
