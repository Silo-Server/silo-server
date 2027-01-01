package markerbench

import (
	"cmp"
	"encoding/csv"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Scoring distances, in seconds.
const (
	preciseSeconds      = 2.0
	loosePreciseSeconds = 5.0
	harmSeconds         = 5.0
)

// Label is the frozen truth of one file and kind.
type Label struct {
	Truth   *Range
	Bounded bool
	// VisibleStart is the earliest time from which no story is on screen
	// before the true start. Nil when nobody has established it.
	VisibleStart *float64
	// Kept marks a label somebody confirmed.
	Kept bool
}

// Labels are the frozen labels of a file, by file and kind. A nil label drops
// the file.
type Labels map[rowKey]*Label

const (
	statusKeep = "keep"
	statusFix  = "fix"
	statusDrop = "drop"
)

var labelsHeader = []string{"file", "kind", "start", "end", "bounded", "visible_start", "status", "reason"}

// ReadLabels reads a labels file. README.md describes its columns.
func ReadLabels(path string, run *Run) (Labels, error) {
	records, err := readTable(path, labelsHeader)
	if err != nil {
		return nil, err
	}
	rows := make(map[rowKey]*Row, len(run.Rows))
	for i := range run.Rows {
		rows[run.Rows[i].key()] = &run.Rows[i]
	}
	labels := Labels{}
	for i, record := range records {
		fail := func(problem string) error { return fmt.Errorf("%s line %d: %s", path, i+2, problem) }
		file, err := strconv.Atoi(record["file"])
		if err != nil {
			return nil, fail("bad file")
		}
		if !slices.Contains(kinds, record["kind"]) {
			return nil, fail(fmt.Sprintf("unknown kind %q", record["kind"]))
		}
		key := rowKey{file, record["kind"]}
		if _, twice := labels[key]; twice {
			return nil, fail("the file and kind are labeled twice")
		}
		status := record["status"]
		if status == statusDrop {
			labels[key] = nil
			continue
		}
		if status != statusKeep && status != statusFix {
			return nil, fail(fmt.Sprintf("unknown status %q", status))
		}
		times := map[string]*float64{}
		for _, column := range []string{"start", "end", "visible_start"} {
			if record[column] == "" {
				continue
			}
			value, err := strconv.ParseFloat(record[column], 64)
			if err != nil || math.IsNaN(value) || value < 0 {
				return nil, fail("bad " + column)
			}
			times[column] = &value
		}
		label := &Label{VisibleStart: times["visible_start"], Kept: true}
		start, end := times["start"], times["end"]
		switch {
		case (start == nil) != (end == nil):
			return nil, fail("start and end go together")
		case start != nil && *end <= *start:
			return nil, fail("the end is not after the start")
		case start != nil:
			label.Truth = &Range{*start, *end}
		}
		// A kept label without times keeps the exported ones. A fixed one
		// says there is no such marker.
		if row := rows[key]; row != nil {
			label.Bounded = row.Bounded
			if status == statusKeep && start == nil {
				label.Truth = row.Truth
			}
		}
		if record["bounded"] != "" {
			if label.Bounded, err = strconv.ParseBool(record["bounded"]); err != nil {
				return nil, fail("bad bounded")
			}
		}
		labels[key] = label
	}
	return labels, nil
}

// WriteLabels writes the exported truth of run as a labels file to correct.
func WriteLabels(w io.Writer, run *Run) error {
	table := csv.NewWriter(w)
	_ = table.Write(labelsHeader) // Flush reports the error.
	for i := range run.Rows {
		row := &run.Rows[i]
		record := []string{strconv.Itoa(row.File), row.Kind, "", "", "", "", statusKeep, ""}
		switch {
		case row.Truth != nil:
			for j, value := range row.Truth {
				record[2+j] = strconv.FormatFloat(value, 'f', 3, 64)
			}
			record[4] = strconv.FormatBool(row.Bounded)
		case !row.withoutIntro():
			continue
		}
		_ = table.Write(record)
	}
	table.Flush()
	return table.Error()
}

// withoutIntro reports a file the export says has no intro. A file whose
// chapter titles say nothing only belongs to such a season.
func (r *Row) withoutIntro() bool {
	return r.Kind == KindIntro && r.Set == setNoIntro && r.Truth == nil && !r.GenericTitles
}

// Case is one scored file and kind: a file with frozen truth, or one known to
// have no intro.
type Case struct {
	Row    *Row
	Marker *Marker
	Label  Label
	Verdict
}

// Verdict is how a marker compares with the truth. NoIntro cases have only
// Found and False.
type Verdict struct {
	NoIntro bool
	Found   bool
	// Precise and Loose have every scored edge within 2 and 5 seconds.
	Precise, Loose bool
	// Wrong has no overlap with the truth. Early and Over start or end more
	// than 5 seconds outside it.
	Wrong, Early, Over bool
	// Short ends more than 5 seconds before the truth does. It skips no story,
	// so it is not harmful.
	Short bool
	// EarlyAssumed is an early credits start nobody has checked against what
	// is on screen.
	EarlyAssumed bool
	// False is an intro on a file that has none.
	False bool
}

// Harmful reports a marker that skips story.
func (v Verdict) Harmful() bool { return v.Wrong || v.Early || v.Over || v.False }

// judge scores a marker, which may be nil, against the truth.
func judge(kind string, marker *Marker, label Label) Verdict {
	if label.Truth == nil {
		return Verdict{NoIntro: true, Found: marker != nil, False: marker != nil}
	}
	if marker == nil {
		return Verdict{}
	}
	// Differences of whole milliseconds keep a boundary case off the noise of
	// binary fractions.
	after := func(a, b float64) float64 { return math.Round((a-b)*1000) / 1000 }
	start, end := after(marker.Start, label.Truth[0]), after(marker.End, label.Truth[1])
	v := Verdict{Found: true}
	if after(marker.End, label.Truth[0]) <= 0 || after(label.Truth[1], marker.Start) <= 0 {
		v.Wrong = true
		return v
	}
	within := func(distance float64) bool {
		return math.Abs(start) <= distance && (kind != KindIntro || math.Abs(end) <= distance)
	}
	v.Precise, v.Loose = within(preciseSeconds), within(loosePreciseSeconds)
	v.Early, v.Over, v.Short = start < -harmSeconds, end > harmSeconds, end < -harmSeconds
	if kind != KindIntro {
		v.Over = v.Over && label.Bounded
		if v.Early && label.VisibleStart != nil {
			v.Early = after(marker.Start, *label.VisibleStart) < 0
		} else {
			v.EarlyAssumed = v.Early
		}
	}
	return v
}

// Cases joins a run with its labels; nil labels use the exported truth. It
// also returns how many scored files a labels file does not mention.
func Cases(run *Run, labels Labels) (cases []Case, unlabeled int) {
	for i := range run.Rows {
		row := &run.Rows[i]
		label := &Label{Truth: row.Truth, Bounded: row.Bounded}
		given, labeled := labels[row.key()]
		if labeled {
			label = given
		}
		if label == nil || (label.Truth == nil && (row.Kind != KindIntro || (!label.Kept && !row.withoutIntro()))) {
			continue
		}
		if labels != nil && !labeled {
			unlabeled++
		}
		c := Case{Row: row, Label: *label}
		if marker, ok := run.Markers[row.key()]; ok {
			c.Marker = &marker
		}
		c.Verdict = judge(row.Kind, c.Marker, c.Label)
		cases = append(cases, c)
	}
	return cases, unlabeled
}

// measure is one number of a score: a share of the cases it applies to.
type measure struct {
	name  string
	kinds []string
	of    func(*Case) bool
}

var (
	bothCredits = []string{KindCredits, KindMovieCredits}

	measures = []measure{
		{"found", kinds, func(c *Case) bool { return c.Found }},
		{"precise 2 s", kinds, func(c *Case) bool { return c.Precise }},
		{"precise 5 s", kinds, func(c *Case) bool { return c.Loose }},
		{"harmful", kinds, func(c *Case) bool { return c.Harmful() }},
		{"wrong", kinds, func(c *Case) bool { return c.Wrong }},
		{"early", kinds, func(c *Case) bool { return c.Early }},
		{"early unchecked", bothCredits, func(c *Case) bool { return c.EarlyAssumed }},
		{"over", kinds, func(c *Case) bool { return c.Over }},
		{"short", kinds, func(c *Case) bool { return c.Short }},
	}
	falseMeasure = []measure{{"false intro", []string{KindIntro}, func(c *Case) bool { return c.False }}}
)

// section is a group of cases scored together.
type section struct {
	name     string
	cases    []Case
	measures []measure
}

// sections splits cases into those with an intro, those without, episode
// credits and movie credits, leaving out the empty ones.
func sections(cases []Case) []section {
	var out []section
	add := func(name, kind string, noIntro bool, all []measure) {
		s := section{name: name}
		for _, c := range cases {
			if c.Row.Kind == kind && c.NoIntro == noIntro {
				s.cases = append(s.cases, c)
			}
		}
		for _, m := range all {
			if slices.Contains(m.kinds, kind) {
				s.measures = append(s.measures, m)
			}
		}
		if len(s.cases) > 0 {
			out = append(out, s)
		}
	}
	add("Intros", KindIntro, false, measures)
	add("Files without an intro", KindIntro, true, falseMeasure)
	add("Episode credits", KindCredits, false, measures)
	add("Movie credits", KindMovieCredits, false, measures)
	return out
}

func count(cases []Case, of func(*Case) bool) int {
	n := 0
	for i := range cases {
		if of(&cases[i]) {
			n++
		}
	}
	return n
}

// breakdown is a way to split a section's cases.
type breakdown struct {
	name string
	of   func(*Case) string
}

var breakdowns = []breakdown{
	{"silences", func(c *Case) string {
		if c.Row.Silences {
			return "recorded"
		}
		return "not recorded"
	}},
	{"episodes", func(c *Case) string { return episodeBucket(c.Row.Episodes) }},
	{"language", func(c *Case) string { return c.Row.Language }},
	{"source", func(c *Case) string { return cmp.Or(c.Row.Source, "unknown") }},
	{"set", func(c *Case) string { return c.Row.Set }},
	{"algorithm", func(c *Case) string {
		if c.Marker == nil {
			return "no marker"
		}
		return c.Marker.Algorithm
	}},
}

func episodeBucket(n int) string {
	switch {
	case n <= 1:
		return "1"
	case n <= 3:
		return "2-3"
	case n <= 7:
		return "4-7"
	case n <= 12:
		return "8-12"
	}
	return "13+"
}

// groupCases splits cases by a key, the largest group first.
func groupCases(cases []Case, key func(*Case) string) (names []string, groups map[string][]Case) {
	groups = map[string][]Case{}
	for i := range cases {
		name := key(&cases[i])
		groups[name] = append(groups[name], cases[i])
	}
	for name := range groups {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(cmp.Compare(len(groups[b]), len(groups[a])), strings.Compare(a, b))
	})
	return names, groups
}
