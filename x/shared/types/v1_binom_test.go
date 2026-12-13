package types

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
)

// exactTail is Pr[Binom(n, p/10000) >= k] as an exact rational.
func exactTail(n, pBps, k uint32) *big.Rat {
	p := big.NewRat(int64(pBps), 10_000)
	q := new(big.Rat).Sub(big.NewRat(1, 1), p)
	tail := new(big.Rat)
	for i := k; i <= n; i++ {
		term := new(big.Rat).SetInt(new(big.Int).Binomial(int64(n), int64(i)))
		term.Mul(term, ratPow(p, i))
		term.Mul(term, ratPow(q, n-i))
		tail.Add(tail, term)
	}
	return tail
}

func ratPow(x *big.Rat, e uint32) *big.Rat {
	out := big.NewRat(1, 1)
	for i := uint32(0); i < e; i++ {
		out.Mul(out, x)
	}
	return out
}

// The integer test never accepts a configuration the exact tail refuses, and
// it refuses an acceptable one only at a relative margin of 1e-20.
func TestBinomTailExceedsAgreesWithTheExactTail(t *testing.T) {
	for _, n := range []uint32{20, 100} {
		for _, p := range []uint32{100, 200, 300, 500, 3_000} {
			for k := uint32(1); k <= n; k++ {
				for _, alpha := range [][2]uint64{{100, 1_000_000}, {1_000, 1_000_000}, {100, 1_000_000 * 7_500}} {
					exact := exactTail(n, p, k)
					bound := big.NewRat(int64(alpha[0]), int64(alpha[1]))
					refused := BinomTailExceeds(n, p, k, alpha[0], alpha[1])
					if exact.Cmp(bound) > 0 {
						require.Truef(t, refused, "n=%d p=%d k=%d alpha=%v: an unsafe tail is accepted", n, p, k, alpha)
						continue
					}
					if refused {
						margin := new(big.Rat).Mul(bound, big.NewRat(1, 100_000_000_000_000_000))
						near := new(big.Rat).Sub(bound, exact)
						mode := uint32((uint64(n) + 1) * uint64(p) / 10_000)
						require.Truef(t, k <= mode || near.Cmp(margin) <= 0, "n=%d p=%d k=%d: a safe tail is refused far from the bound", n, p, k)
					}
				}
			}
		}
	}
}

// The design's numbers (§3.3, recomputed by the audit): at 2% the window
// trigger is 9, the review trigger 3 and the watch trigger 7, each the
// smallest that fits its budget.
func TestBinomTailExceedsDesignNumbers(t *testing.T) {
	require.False(t, BinomTailExceeds(100, 200, 10, 100, 1_000_000))
	require.True(t, BinomTailExceeds(100, 200, 9, 100, 1_000_000))
	require.False(t, BinomTailExceeds(20, 200, 4, 1_000, 1_000_000))
	require.True(t, BinomTailExceeds(20, 200, 3, 1_000, 1_000_000))
	require.False(t, BinomTailExceeds(20, 200, 8, 100, 1_000_000*7_500))
	require.True(t, BinomTailExceeds(20, 200, 7, 100, 1_000_000*7_500))
	// A 3% registered rate forces a higher watch trigger.
	require.True(t, BinomTailExceeds(20, 300, 8, 100, 1_000_000*7_500))
	// A tail that reaches the mode is refused outright.
	require.True(t, BinomTailExceeds(100, 200, 2, 1, 1))
	// N = 10,000 at 30%: no underflow, no float.
	require.True(t, BinomTailExceeds(10_000, 3_000, 3_050, 100, 1_000_000))
	require.False(t, BinomTailExceeds(10_000, 3_000, 3_300, 100, 1_000_000))
	// Degenerate inputs.
	require.True(t, BinomTailExceeds(20, 200, 0, 1, 1))
	require.False(t, BinomTailExceeds(20, 200, 21, 1, 1))
	require.False(t, BinomTailExceeds(20, 0, 1, 1, 1_000))
	require.True(t, BinomTailExceeds(20, 10_000, 20, 1, 1_000))
	require.True(t, BinomTailExceeds(20, 200, 8, 1, 0))
}

func TestValidateV1GrayTriggers(t *testing.T) {
	require.NoError(t, ValidateV1GrayTriggers(100, 20, 7_500, 100, 200, 9, 3, 7))
	require.Error(t, ValidateV1GrayTriggers(100, 20, 7_500, 100, 200, 8, 3, 7))
	require.Error(t, ValidateV1GrayTriggers(100, 20, 7_500, 100, 200, 9, 2, 7))
	require.Error(t, ValidateV1GrayTriggers(100, 20, 7_500, 100, 200, 9, 3, 6))
	require.Error(t, ValidateV1GrayTriggers(100, 20, 7_500, 100, 300, 9, 3, 7), "3% needs higher triggers")
	require.Error(t, ValidateV1GrayTriggers(100, 20, 7_500, 100, 0, 9, 3, 7))
	require.Error(t, ValidateV1GrayTriggers(100, 20, 7_500, 100, 3_001, 9, 3, 7))
	require.Error(t, ValidateV1GrayTriggers(100, 20, 7_500, 100, 200, 100, 3, 7))
	require.Error(t, ValidateV1GrayTriggers(100, 20, 7_500, 100, 200, 9, 20, 7))
}
