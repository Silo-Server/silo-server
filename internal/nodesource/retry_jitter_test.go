package nodesource

import (
	"testing"
	"time"
)

func TestJitteredRenewIntervalBoundedBelowBase(t *testing.T) {
	base := 2 * time.Minute
	minBound := base - base/5
	seenDifferent := false
	first := jitteredRenewInterval(base)
	for range 32 {
		d := jitteredRenewInterval(base)
		if d < minBound || d > base {
			t.Fatalf("jitteredRenewInterval(%v) = %v, outside [%v, %v]", base, d, minBound, base)
		}
		if d != first {
			seenDifferent = true
		}
	}
	if !seenDifferent {
		t.Fatal("jitteredRenewInterval produced identical values across 32 samples")
	}
}
