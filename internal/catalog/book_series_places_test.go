package catalog

import (
	"math"
	"slices"
	"testing"
)

func TestMissingSeriesPositions(t *testing.T) {
	for name, tc := range map[string]struct {
		positions []float64
		want      []int
	}{
		"none":                      {[]float64{1, 2, 3}, []int{}},
		"between whole numbers":     {[]float64{1, 3, 3, 6}, []int{2, 4, 5}},
		"around a half":             {[]float64{0.5, 2.5, 4}, []int{1, 2, 3}},
		"ten in a row":              {[]float64{1, 12}, []int{2, 3, 4, 5, 6, 7, 8, 9, 10, 11}},
		"eleven after a half":       {[]float64{0.5, 11.5}, []int{}},
		"numbered by year":          {[]float64{1, 2019, 2021}, []int{2020}},
		"numbers from broken files": {[]float64{1, 1e17, 1e17 + 64, math.Inf(1), math.Inf(1), math.NaN(), math.NaN()}, []int{}},
	} {
		var place SeriesPlace
		for _, position := range tc.positions {
			place.Books = append(place.Books, SeriesPlaceBook{Position: position})
		}
		if got := place.MissingPositions(); !slices.Equal(got, tc.want) {
			t.Errorf("%s: missing %v, want %v", name, got, tc.want)
		}
	}
}
