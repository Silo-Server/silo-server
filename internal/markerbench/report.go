package markerbench

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// table prints aligned columns, the first to the left and the rest to the
// right.
type table struct{ rows [][]string }

func (t *table) add(cells ...string) { t.rows = append(t.rows, cells) }

func (t *table) print(w io.Writer) error {
	widths := map[int]int{}
	for _, row := range t.rows {
		for i, cell := range row {
			widths[i] = max(widths[i], len(cell))
		}
	}
	for _, row := range t.rows {
		var line strings.Builder
		for i, cell := range row {
			if i == 0 {
				fmt.Fprintf(&line, "  %-*s", widths[i], cell)
			} else {
				fmt.Fprintf(&line, "  %*s", widths[i], cell)
			}
		}
		if _, err := fmt.Fprintln(w, strings.TrimRight(line.String(), " ")); err != nil {
			return err
		}
	}
	return nil
}

func percent(n, of int) string {
	if of == 0 {
		return "-"
	}
	return strconv.FormatFloat(100*float64(n)/float64(of), 'f', 1, 64) + "%"
}

// report writes text and remembers the first error.
type report struct {
	w   io.Writer
	err error
}

func (r *report) printf(format string, args ...any) {
	if r.err == nil {
		_, r.err = fmt.Fprintf(r.w, format, args...)
	}
}

func (r *report) table(t *table) {
	if r.err == nil {
		r.err = t.print(r.w)
	}
}

// WriteScore prints the score of one run.
func WriteScore(w io.Writer, run *Run, cases []Case, unlabeled int) error {
	r := &report{w: w}
	r.printf("mode %s\n", run.Info.Mode)
	if unlabeled > 0 {
		r.printf("%d scored files are not in the labels file and use the exported truth\n", unlabeled)
	}
	for _, s := range sections(cases) {
		r.printf("\n== %s: %d files, %d series\n\n", s.name, len(s.cases), len(bySeries(s.cases)))
		t := &table{}
		header := []string{"", "files"}
		for _, m := range s.measures {
			header = append(header, m.name)
		}
		t.add(header...)
		line := func(name string, cases []Case) {
			cells := []string{name, strconv.Itoa(len(cases))}
			for _, m := range s.measures {
				cells = append(cells, percent(count(cases, m.of), len(cases)))
			}
			t.add(cells...)
		}
		line("all", s.cases)
		for _, b := range breakdowns {
			names, groups := groupCases(s.cases, b.of)
			t.add(b.name)
			var rest []Case
			for _, name := range names {
				// Languages have a long tail that says nothing one by one.
				if b.name == "language" && len(groups[name])*100 < len(s.cases) {
					rest = append(rest, groups[name]...)
					continue
				}
				line("  "+name, groups[name])
			}
			if len(rest) > 0 {
				line("  others", rest)
			}
		}
		r.table(t)
		r.failures("Failures: harmful markers", s.cases, func(c *Case) bool { return c.Harmful() }, harmCause)
		r.failures("Failures: missed", s.cases, func(c *Case) bool { return !c.Found && !c.NoIntro }, missCause)
	}
	return r.err
}

// failures prints the causes of the cases pick selects, the most common first.
func (r *report) failures(title string, cases []Case, pick func(*Case) bool, cause func(*Case) string) {
	var failed []Case
	for i := range cases {
		if pick(&cases[i]) {
			failed = append(failed, cases[i])
		}
	}
	if len(failed) == 0 {
		return
	}
	r.printf("\n%s (%d)\n\n", title, len(failed))
	t := &table{}
	t.add("cause", "files", "share", "of all files")
	names, groups := groupCases(failed, cause)
	for _, name := range names {
		n := len(groups[name])
		t.add(name, strconv.Itoa(n), percent(n, len(failed)), percent(n, len(cases)))
	}
	r.table(t)
}

// WriteCases writes one line per scored file and kind, for looking into single
// results.
func WriteCases(w io.Writer, cases []Case) error {
	out := csv.NewWriter(w)
	_ = out.Write([]string{ // Flush reports the error.
		"file", "kind", "series", "truth_start", "truth_end", "start", "end", "algorithm", "precise", "harm", "cause",
	})
	seconds := func(v float64) string { return strconv.FormatFloat(v, 'f', 3, 64) }
	for i := range cases {
		c := &cases[i]
		record := []string{strconv.Itoa(c.Row.File), c.Row.Kind, c.Row.Series, "", "", "", "", "", strconv.FormatBool(c.Precise), "", ""}
		if t := c.Label.Truth; t != nil {
			record[3], record[4] = seconds(t[0]), seconds(t[1])
		}
		if m := c.Marker; m != nil {
			record[5], record[6], record[7] = seconds(m.Start), seconds(m.End), m.Algorithm
		}
		switch {
		case c.Harmful():
			var harm []string
			for _, h := range []struct {
				name string
				is   bool
			}{{"false", c.False}, {"wrong", c.Wrong}, {"early", c.Early}, {"over", c.Over}} {
				if h.is {
					harm = append(harm, h.name)
				}
			}
			record[9], record[10] = strings.Join(harm, "+"), harmCause(c)
		case !c.Found && !c.NoIntro:
			record[10] = missCause(c)
		}
		_ = out.Write(record)
	}
	out.Flush()
	return out.Error()
}

// WriteFidelity compares a replay run with the markers the server holds on
// files whose evidence has not changed since.
func WriteFidelity(w io.Writer, run *Run) error {
	if run.Info.Mode != ModeReplay {
		return fmt.Errorf("fidelity needs a %s run, this one is %s", ModeReplay, run.Info.Mode)
	}
	r := &report{w: w}
	r.printf("Replayed markers against the stored ones, for unchanged files whose marker came from local analysis.\n")
	r.printf("Class titles did not give the exported intro, credits or recap on %d of %d files.\n", run.Info.ChaptersMisread, run.Info.Files)
	compared := false
	for _, kind := range kinds {
		byAlgorithm := map[string]*fidelity{}
		var detector fidelity
		kept := 0
		for i := range run.Rows {
			row := &run.Rows[i]
			if row.Kind != kind || !row.comparable() {
				continue
			}
			if row.Kept {
				kept++
				continue
			}
			marker, found := run.Markers[row.key()]
			algorithm := row.Stored.Algorithm
			if byAlgorithm[algorithm] == nil {
				byAlgorithm[algorithm] = &fidelity{}
			}
			byAlgorithm[algorithm].add(row.Stored, marker, found)
			if !strings.Contains(algorithm, "chapter:") && !strings.Contains(algorithm, "version-copy:") {
				detector.add(row.Stored, marker, found)
			}
		}
		compared = compared || len(byAlgorithm) > 0
		if len(byAlgorithm) == 0 && kept == 0 {
			continue
		}
		r.printf("\n== %s\n\n", kind)
		if kept > 0 {
			r.printf("%d files left out: the server keeps a stored marker that this run neither replaces nor withdraws.\n\n", kept)
		}
		t := &table{}
		t.add("stored algorithm", "files", "within 0.05 s", "to 0.5 s, kept by the writer", "to 0.5 s, not kept", "farther", "no marker", "other algorithm")
		line := func(name string, f *fidelity) {
			t.add(name, strconv.Itoa(f.files), percent(f.same, f.files), percent(f.kept, f.files), percent(f.notKept, f.files),
				percent(f.farther, f.files), percent(f.missing, f.files), percent(f.otherAlgorithm, f.files))
		}
		line("detector (chapters and copies left out)", &detector)
		names := make([]string, 0, len(byAlgorithm))
		for name := range byAlgorithm {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			line("  "+name, byAlgorithm[name])
		}
		r.table(t)
	}
	if r.err == nil && !compared {
		return errors.New("nothing was compared: no unchanged file has a stored marker from local analysis that this run places again")
	}
	return r.err
}

// comparable reports a row whose stored marker the replay should reproduce.
func (r *Row) comparable() bool {
	return r.Unchanged && !r.HeldOut && r.Stored != nil && r.Stored.Source == "scanner" && r.Stored.Start != nil && r.Stored.End != nil
}

// fidelity counts how replayed markers compare with the stored ones. The
// marker writer keeps a stored marker when the new one has the same algorithm
// and confidence and both edges within half a second, so those differences are
// expected.
type fidelity struct{ files, same, kept, notKept, farther, missing, otherAlgorithm int }

const writerToleranceSeconds = 0.5

func (f *fidelity) add(stored *Stored, marker Marker, found bool) {
	f.files++
	if !found {
		f.missing++
		return
	}
	apart := max(marker.Start-*stored.Start, *stored.Start-marker.Start, marker.End-*stored.End, *stored.End-marker.End)
	switch {
	case apart <= timeTolerance:
		f.same++
	case apart > writerToleranceSeconds:
		f.farther++
	case marker.Algorithm == stored.Algorithm && stored.Confidence != nil && marker.Confidence == *stored.Confidence:
		f.kept++
	default:
		f.notKept++
	}
	if marker.Algorithm != stored.Algorithm {
		f.otherAlgorithm++
	}
}
