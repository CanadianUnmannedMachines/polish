package stats

import (
	"math"
	"testing"
)

func near(a, b, eps float64) bool { return math.Abs(a-b) < eps }

func TestWilson(t *testing.T) {
	// Reference values (Wilson score, z=1.96).
	lo, hi := Wilson(990, 1000, Z95)
	if !near(lo, 0.98168, 1e-4) || !near(hi, 0.99457, 1e-4) {
		t.Errorf("Wilson(990,1000) = %.5f..%.5f", lo, hi)
	}
	lo, hi = Wilson(0, 10, Z95)
	if lo != 0 || !near(hi, 0.27753, 1e-4) {
		t.Errorf("Wilson(0,10) = %.5f..%.5f", lo, hi)
	}
	lo, hi = Wilson(1000, 1000, Z95)
	if hi != 1 || !near(lo, 0.99617, 1e-4) {
		t.Errorf("Wilson(1000,1000) = %.5f..%.5f", lo, hi)
	}
}

func TestRuleOfThree(t *testing.T) {
	if n := RunsToBound(0.003); n < 990 || n > 1000 {
		t.Errorf("RunsToBound(0.3%%) = %d, want ≈1000", n)
	}
	if b := UpperBoundZeroFailures(1000); !near(b, 0.002991, 1e-5) {
		t.Errorf("UpperBoundZeroFailures(1000) = %v", b)
	}
}

func TestRegression(t *testing.T) {
	// 99% -> 97% over 1000 runs each: clearly worse.
	if worse, p := Regression(970, 1000, 990, 1000, 0.01); !worse || p > 0.01 {
		t.Errorf("970 vs 990 /1000: worse=%v p=%g", worse, p)
	}
	// 99.0% -> 98.8% over 1000 runs: noise.
	if worse, p := Regression(988, 1000, 990, 1000, 0.01); worse {
		t.Errorf("988 vs 990 /1000 flagged as worse (p=%g)", p)
	}
	// Better is never "worse".
	if worse, _ := Regression(999, 1000, 950, 1000, 0.01); worse {
		t.Error("improvement flagged as regression")
	}
}
