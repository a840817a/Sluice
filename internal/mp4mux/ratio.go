package mp4mux

import (
	"math"
	"math/big"
	"math/bits"
)

// mulDiv returns round(a*b/c), rounding halves away from zero. The 128-bit
// product keeps epoch-based times (tfdt of 1.7e9 s at 90000 ticks/s) from
// overflowing; ok is false only when the result does not fit an int64.
func mulDiv(a int64, b, c uint64) (int64, bool) {
	if c == 0 {
		return 0, false
	}
	neg := a < 0
	ua := uint64(a)
	if neg {
		ua = -ua
	}
	hi, lo := bits.Mul64(ua, b)
	lo, carry := bits.Add64(lo, c/2, 0)
	hi += carry
	if hi >= c {
		return 0, false
	}
	q, _ := bits.Div64(hi, lo, c)
	if q > math.MaxInt64 {
		return 0, false
	}
	if neg {
		return -int64(q), true
	}
	return int64(q), true
}

// cmpFrac compares a/ta with b/tb for non-negative a and b.
func cmpFrac(a int64, ta uint32, b int64, tb uint32) int {
	h1, l1 := bits.Mul64(uint64(a), uint64(tb))
	h2, l2 := bits.Mul64(uint64(b), uint64(ta))
	switch {
	case h1 != h2:
		if h1 < h2 {
			return -1
		}
		return 1
	case l1 != l2:
		if l1 < l2 {
			return -1
		}
		return 1
	}
	return 0
}

// frac returns n/d exactly.
func frac(n int64, d uint32) *big.Rat {
	return new(big.Rat).SetFrac(big.NewInt(n), big.NewInt(int64(d)))
}

// roundScaled returns round(r*scale), halves up.
func roundScaled(r *big.Rat, scale int64) (int64, bool) {
	num := new(big.Int).Mul(r.Num(), big.NewInt(scale))
	den := r.Denom()
	num.Mul(num, big.NewInt(2))
	num.Add(num, den)
	num.Div(num, new(big.Int).Mul(den, big.NewInt(2)))
	if !num.IsInt64() {
		return 0, false
	}
	return num.Int64(), true
}
