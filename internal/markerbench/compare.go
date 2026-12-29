package markerbench

import (
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
)

const (
	bootstrapResamples = 5000
	bootstrapSeed      = 20261229
)

// Difference is how a measure changed between two runs over the same cases.
type Difference struct {
	Name   string
	Cases  int
	A, B   int
	Gained int
	Lost   int
	// Change is the difference of the shares, B minus A, and Low to High its
	// 95% range over resamples of whole series.
	Change, Low, High float64
}

// seriesChange is what one series adds to a measure.
type seriesChange struct{ cases, change int }

// comparableRuns returns why the scores of two runs cannot be compared, or nil. A
// difference between them must come from the detector alone. A file that is not
// scored still takes part in its season's comparison, so the whole input has to
// be the same and not only the scored files.
func comparableRuns(runA, runB *Run, a, b []Case) error {
	switch {
	case runA.Info.Input == "" || runB.Info.Input == "":
		return errors.New("a run directory was written before runs recorded their input: run it again")
	case runA.Info.Mode != runB.Info.Mode:
		return fmt.Errorf("the runs have different modes: %s and %s", runA.Info.Mode, runB.Info.Mode)
	case runA.Info.Input != runB.Info.Input:
		return errors.New("the runs read different input")
	case len(a) != len(b):
		return fmt.Errorf("the labels score different files: %d and %d", len(a), len(b))
	}
	for i := range a {
		if a[i].Row.key() != b[i].Row.key() || !a[i].Label.equal(b[i].Label) {
			return fmt.Errorf("the labels differ, first at file %d (%s)", a[i].Row.File, a[i].Row.Kind)
		}
	}
	return nil
}

func (l Label) equal(other Label) bool {
	return l.Bounded == other.Bounded && l.Kept == other.Kept &&
		equalValue(l.Truth, other.Truth) && equalValue(l.VisibleStart, other.VisibleStart)
}

func equalValue[T comparable](a, b *T) bool { return a == b || (a != nil && b != nil && *a == *b) }

// Compare scores run B against run A, from their cases. It refuses runs that
// differ in more than the detector.
func Compare(runA, runB *Run, a, b []Case) (names []string, differences [][]Difference, err error) {
	if err := comparableRuns(runA, runB, a, b); err != nil {
		return nil, nil, err
	}
	left, right := sections(a), sections(b)
	for i, s := range left {
		var section []Difference
		for _, m := range s.measures {
			section = append(section, compareMeasure(m, s.cases, right[i].cases))
		}
		names = append(names, fmt.Sprintf("%s: %d files, %d series", s.name, len(s.cases), len(bySeries(s.cases))))
		differences = append(differences, section)
	}
	return names, differences, nil
}

// bySeries returns the case indexes of each series, the series in name order
// so that a fixed seed always draws the same ones.
func bySeries(cases []Case) [][]int {
	groups := map[string][]int{}
	var names []string
	for i := range cases {
		name := cases[i].Row.Series
		if groups[name] == nil {
			names = append(names, name)
		}
		groups[name] = append(groups[name], i)
	}
	slices.Sort(names)
	out := make([][]int, len(names))
	for i, name := range names {
		out[i] = groups[name]
	}
	return out
}

func compareMeasure(m measure, a, b []Case) Difference {
	d := Difference{Name: m.name, Cases: len(a)}
	groups := bySeries(a)
	series := make([]seriesChange, len(groups))
	for s, indexes := range groups {
		series[s].cases = len(indexes)
		for _, i := range indexes {
			before, after := m.of(&a[i]), m.of(&b[i])
			if before {
				d.A++
			}
			if after {
				d.B++
			}
			switch {
			case after && !before:
				d.Gained++
				series[s].change++
			case before && !after:
				d.Lost++
				series[s].change--
			}
		}
	}
	d.Change = float64(d.B-d.A) / float64(d.Cases)
	d.Low, d.High = bootstrap(series)
	return d
}

// bootstrap returns the 2.5th and 97.5th percentile of the change in share
// when whole series are drawn with replacement. Episodes of one series succeed
// and fail together, so drawing files would make the range far too narrow.
func bootstrap(series []seriesChange) (low, high float64) {
	// The generator is seeded for each measure, so every measure of a section
	// sees the same draws. It decides nothing that needs to be unpredictable.
	rng := rand.New(rand.NewPCG(bootstrapSeed, uint64(len(series)))) //nolint:gosec // G404: a repeatable resample.
	changes := make([]float64, bootstrapResamples)
	for i := range changes {
		var sum seriesChange
		for range series {
			drawn := series[rng.IntN(len(series))]
			sum.cases += drawn.cases
			sum.change += drawn.change
		}
		changes[i] = float64(sum.change) / float64(sum.cases)
	}
	slices.Sort(changes)
	at := func(share float64) float64 { return changes[int(math.Round(share*(bootstrapResamples-1)))] }
	return at(0.025), at(0.975)
}

// WriteComparison prints the differences between two runs.
func WriteComparison(w io.Writer, names []string, differences [][]Difference) error {
	r := &report{w: w}
	r.printf("B minus A in percentage points, with the 95%% range over %d resamples of whole series.\n", bootstrapResamples)
	r.printf("gained and lost count the files a measure began or ceased to hold for. * marks a range that excludes zero.\n")
	points := func(v float64) string {
		text := strconv.FormatFloat(100*v, 'f', 2, 64)
		if text == "-0.00" {
			return "0.00"
		}
		return text
	}
	for i, section := range differences {
		r.printf("\n== %s\n\n", names[i])
		t := &table{}
		t.add("", "A", "B", "B-A", "low", "high", "", "gained", "lost")
		for _, d := range section {
			mark := ""
			if d.Low > 0 || d.High < 0 {
				mark = "*"
			}
			t.add(d.Name, percent(d.A, d.Cases), percent(d.B, d.Cases), points(d.Change), points(d.Low), points(d.High), mark,
				strconv.Itoa(d.Gained), strconv.Itoa(d.Lost))
		}
		r.table(t)
	}
	return r.err
}
