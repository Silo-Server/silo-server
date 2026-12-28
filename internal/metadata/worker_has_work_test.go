package metadata

import (
	"context"
	"errors"
	"testing"
)

type dueSeries struct {
	SeriesRootClaimer
	due bool
	err error
}

func (d dueSeries) HasDue(context.Context) (bool, error) { return d.due, d.err }

type dueMovies struct {
	MovieFileClaimer
	due bool
	err error
}

func (d dueMovies) HasDue(context.Context) (bool, error) { return d.due, d.err }

type mixedFiles struct {
	UnmatchedFileLister
	due bool
	err error
}

func (m mixedFiles) HasUnmatchedMixed(context.Context) (bool, error) { return m.due, m.err }

// The match task doesn't start while HasWork says no, so a source it forgets
// is never matched.
func TestMatchWorkerHasWorkAsksEverySource(t *testing.T) {
	broken := errors.New("broken")
	for name, tc := range map[string]struct {
		series SeriesRootClaimer
		movies MovieFileClaimer
		files  UnmatchedFileLister
		want   bool
		err    error
	}{
		"nothing due":            {series: dueSeries{}, movies: dueMovies{}, files: mixedFiles{}},
		"series due":             {series: dueSeries{due: true}, movies: dueMovies{}, files: mixedFiles{}, want: true},
		"movies due":             {series: dueSeries{}, movies: dueMovies{due: true}, files: mixedFiles{}, want: true},
		"mixed files due":        {series: dueSeries{}, movies: dueMovies{}, files: mixedFiles{due: true}, want: true},
		"series can't be read":   {series: dueSeries{err: broken}, movies: dueMovies{}, files: mixedFiles{}, err: broken},
		"movies can't be read":   {series: dueSeries{}, movies: dueMovies{err: broken}, files: mixedFiles{}, err: broken},
		"files can't be read":    {series: dueSeries{}, movies: dueMovies{}, files: mixedFiles{err: broken}, err: broken},
		"series queue can't say": {series: struct{ SeriesRootClaimer }{}, movies: dueMovies{}, files: mixedFiles{}, want: true},
		"movie queue can't say":  {series: dueSeries{}, movies: struct{ MovieFileClaimer }{}, files: mixedFiles{}, want: true},
		"file lister can't say":  {series: dueSeries{}, movies: dueMovies{}, files: struct{ UnmatchedFileLister }{}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := &MatchWorker{enableTVSeriesRootQueue: true, seriesClaimer: tc.series, movieClaimer: tc.movies, fileLister: tc.files}
			got, err := w.HasWork(t.Context())
			if got != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("HasWork = %v, %v; want %v, %v", got, err, tc.want, tc.err)
			}
		})
	}
}
