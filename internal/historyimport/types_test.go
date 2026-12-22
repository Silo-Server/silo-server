package historyimport

import (
	"math"
	"testing"
)

func TestSourceRatingScore(t *testing.T) {
	for _, tc := range []struct {
		value float64
		want  int
	}{
		{0, 0},
		{0.4, 0},
		{0.5, 1},
		{6.5, 7},
		{7.4, 7},
		{10, 10},
		{10.1, 0},
		{-1, 0},
		{math.NaN(), 0},
	} {
		if got := sourceRatingScore(tc.value); got != tc.want {
			t.Errorf("sourceRatingScore(%v) = %d, want %d", tc.value, got, tc.want)
		}
	}
}
