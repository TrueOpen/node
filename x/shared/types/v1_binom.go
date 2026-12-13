package types

import "math/big"

// BinomTailExceeds is the chain's exact integer test of a binomial upper tail
// (V1 protocol, C2 §3.3). It reports whether
//
//	Pr[ Binom(n, pBps/10000) >= kMin ]  >  alphaNum / alphaDen
//
// may hold, and so whether a trigger configuration must be refused. It never
// uses floating point and gives the same answer on every architecture.
//
// The probabilities are scaled so that the mode m = floor((n+1)p) has weight
// 2^128; P(X = m) > 0.0079 for every n the chain accepts, so the scale keeps
// every term that matters far above one unit. Neighbouring weights follow
//
//	W(k+1) = W(k) * (n-k) * p / ((k+1) * (10000-p))
//	W(k-1) = W(k) * k * (10000-p) / ((n-k+1) * p).
//
// The total mass M is summed with every step rounded down (a lower bound) and
// the tail T from m upwards with every step rounded up and never below one (an
// upper bound), so T+/M- over-estimates the tail: the test errs towards
// refusing a configuration, never towards accepting an unsafe one. A tail that
// reaches down to the mode (kMin <= m) is refused outright.
//
// Work is bounded by n multiplications in each direction; n is bounded by the
// callers' parameter ranges (at most 10,000).
func BinomTailExceeds(n, pBps, kMin uint32, alphaNum, alphaDen uint64) bool {
	const scale = 10_000
	if alphaDen == 0 {
		return true
	}
	if kMin == 0 {
		return true
	}
	if kMin > n {
		return false
	}
	if pBps == 0 {
		return false
	}
	if pBps >= scale {
		return true
	}
	m := uint32((uint64(n) + 1) * uint64(pBps) / scale)
	if m > n {
		m = n
	}
	if kMin <= m {
		return true
	}
	p := big.NewInt(int64(pBps))
	q := big.NewInt(int64(scale - pBps))
	start := new(big.Int).Lsh(big.NewInt(1), 128)

	// M-: mass to the left of the mode, rounded down.
	mass := new(big.Int).Set(start)
	weight := new(big.Int).Set(start)
	num, den := new(big.Int), new(big.Int)
	for k := m; k > 0 && weight.Sign() > 0; k-- {
		// W(k-1) = W(k) * k * q / ((n-k+1) * p), rounded down.
		num.Mul(weight, big.NewInt(int64(k)))
		num.Mul(num, q)
		den.Mul(big.NewInt(int64(n-k+1)), p)
		weight.Quo(num, den)
		mass.Add(mass, weight)
	}
	// M-: mass to the right of the mode, rounded down.
	weight.Set(start)
	for k := m; k < n && weight.Sign() > 0; k++ {
		num.Mul(weight, big.NewInt(int64(n-k)))
		num.Mul(num, p)
		den.Mul(big.NewInt(int64(k+1)), q)
		weight.Quo(num, den)
		mass.Add(mass, weight)
	}
	// T+: the tail from kMin on, every step rounded up and at least one.
	tail := new(big.Int)
	weight.Set(start)
	rem := new(big.Int)
	one := big.NewInt(1)
	for k := m; k < n; k++ {
		num.Mul(weight, big.NewInt(int64(n-k)))
		num.Mul(num, p)
		den.Mul(big.NewInt(int64(k+1)), q)
		weight.QuoRem(num, den, rem)
		if rem.Sign() != 0 {
			weight.Add(weight, one)
		}
		if weight.Sign() == 0 {
			weight.Set(one)
		}
		if k+1 >= kMin {
			tail.Add(tail, weight)
		}
	}
	// Refuse when T+ * alphaDen > M- * alphaNum.
	left := new(big.Int).Mul(tail, new(big.Int).SetUint64(alphaDen))
	right := new(big.Int).Mul(mass, new(big.Int).SetUint64(alphaNum))
	return left.Cmp(right) > 0
}
