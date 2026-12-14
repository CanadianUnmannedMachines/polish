// Package stats has the small amount of statistics polish needs to judge
// repeated runs: confidence intervals for rates and a test for whether one
// version is worse than another.
package stats

import "math"

// Z95 is the two-sided 95% normal quantile.
const Z95 = 1.959963984540054

// Wilson returns the Wilson score interval for k successes in n trials at
// confidence z (use Z95). It behaves well for rates near 0 or 1, unlike the
// normal approximation.
func Wilson(k, n int, z float64) (lo, hi float64) {
	if n == 0 {
		return 0, 1
	}
	p := float64(k) / float64(n)
	nn := float64(n)
	z2 := z * z
	den := 1 + z2/nn
	center := (p + z2/(2*nn)) / den
	half := z * math.Sqrt(p*(1-p)/nn+z2/(4*nn*nn)) / den
	return math.Max(0, center-half), math.Min(1, center+half)
}

// TwoProportionP returns the two-sided p-value of a pooled two-proportion
// z-test of k1/n1 against k2/n2.
func TwoProportionP(k1, n1, k2, n2 int) float64 {
	if n1 == 0 || n2 == 0 {
		return 1
	}
	p1, p2 := float64(k1)/float64(n1), float64(k2)/float64(n2)
	p := float64(k1+k2) / float64(n1+n2)
	se := math.Sqrt(p * (1 - p) * (1/float64(n1) + 1/float64(n2)))
	if se == 0 {
		return 1
	}
	z := math.Abs(p1-p2) / se
	return math.Erfc(z / math.Sqrt2)
}

// RunsToBound returns how many consecutive clean runs are needed to claim,
// with 95% confidence, that the failure rate is below rate (the "rule of
// three": n ≈ 3/rate).
func RunsToBound(rate float64) int {
	if rate <= 0 {
		return 0
	}
	return int(math.Ceil(-math.Log(0.05) / rate))
}

// UpperBoundZeroFailures is the 95% upper bound on the failure rate after n
// runs with no failures (exact: 1 - 0.05^(1/n), about 3/n).
func UpperBoundZeroFailures(n int) float64 {
	if n == 0 {
		return 1
	}
	return 1 - math.Pow(0.05, 1/float64(n))
}

// Regression reports whether the new pass rate (kNew/nNew) is worse than the
// old (kOld/nOld) at significance alpha.
func Regression(kNew, nNew, kOld, nOld int, alpha float64) (worse bool, p float64) {
	if nNew == 0 || nOld == 0 {
		return false, 1
	}
	p = TwoProportionP(kNew, nNew, kOld, nOld)
	worse = float64(kNew)/float64(nNew) < float64(kOld)/float64(nOld) && p < alpha
	return worse, p
}
