package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/pglock"
	"github.com/Silo-Server/silo-server/internal/intromarkers"
)

type fakeMarkerAnalysisRunner struct {
	// runs counts full runs; episodeRuns and movieRuns count episode-only
	// and movie-only runs.
	runs        int
	episodeRuns int
	movieRuns   int
	// kinds is what the last full or episode-only run analyzed; movieKinds
	// is what the last movie-only run was given.
	kinds      intromarkers.EpisodeMarkerKinds
	movieKinds intromarkers.EpisodeMarkerKinds
	// calls records the runs in order, sharing its log with a recordingLock.
	calls   *[]string
	summary intromarkers.RunSummary
	// movieSummary is what a movie-only run returns.
	movieSummary intromarkers.RunSummary
	err          error
	// block waits for ctx cancellation and returns its error.
	block bool
	// preflightErr is what this server's ffmpeg lacks for fingerprinting.
	preflightErr error
}

func (f *fakeMarkerAnalysisRunner) Preflight(context.Context) error { return f.preflightErr }

func (f *fakeMarkerAnalysisRunner) Run(ctx context.Context, kinds intromarkers.EpisodeMarkerKinds, _ intromarkers.ProgressFunc) (intromarkers.RunSummary, error) {
	f.runs++
	f.kinds = kinds
	return f.result(ctx)
}

func (f *fakeMarkerAnalysisRunner) RunEpisodes(ctx context.Context, kinds intromarkers.EpisodeMarkerKinds, _ intromarkers.ProgressFunc) (intromarkers.RunSummary, error) {
	f.episodeRuns++
	f.kinds = kinds
	f.record("episodes")
	return f.result(ctx)
}

func (f *fakeMarkerAnalysisRunner) RunMovies(ctx context.Context, kinds intromarkers.EpisodeMarkerKinds, _ intromarkers.ProgressFunc) (intromarkers.RunSummary, error) {
	f.movieRuns++
	f.movieKinds = kinds
	f.record("movies")
	summary, err := f.result(ctx)
	if err == nil {
		summary = f.movieSummary
	}
	return summary, err
}

func (f *fakeMarkerAnalysisRunner) record(call string) {
	if f.calls != nil {
		*f.calls = append(*f.calls, call)
	}
}

func (f *fakeMarkerAnalysisRunner) result(ctx context.Context) (intromarkers.RunSummary, error) {
	if f.block {
		<-ctx.Done()
		return f.summary, ctx.Err()
	}
	return f.summary, f.err
}

func assertDetectMarkersSkipped(t *testing.T, progress *fakeProgress) {
	t.Helper()
	var got detectMarkersSkipped
	if err := json.Unmarshal(progress.resultData, &got); err != nil {
		t.Fatalf("result data %q: %v", progress.resultData, err)
	}
	if !got.Skipped || got.Reason != detectMarkersRunningElsewhere {
		t.Fatalf("result data = %+v, want skipped with reason", got)
	}
}

func TestDetectIntroMarkersAdvisoryLockPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	newTask := func(runner markerAnalysisRunner) *DetectIntroMarkersTask {
		task := NewDetectIntroMarkersTask(pool, nil, nil)
		task.analyzer = runner
		return task
	}

	t.Run("held elsewhere skips", func(t *testing.T) {
		held, acquired, err := pglock.TryAcquire(t.Context(), pool, detectMarkersAdvisoryLock)
		if err != nil || !acquired {
			t.Fatalf("hold marker detection lock: acquired=%t err=%v", acquired, err)
		}
		defer func() { _ = held.Release(context.Background()) }()
		runner := &fakeMarkerAnalysisRunner{}
		progress := &fakeProgress{}
		if err := newTask(runner).Execute(t.Context(), progress); err != nil {
			t.Fatalf("Execute = %v, want nil", err)
		}
		if runner.runs != 0 {
			t.Fatalf("analyzer runs = %d, want 0", runner.runs)
		}
		assertDetectMarkersSkipped(t, progress)
	})

	t.Run("released after error", func(t *testing.T) {
		runner := &fakeMarkerAnalysisRunner{err: errors.New("ffmpeg failed")}
		if err := newTask(runner).Execute(t.Context(), &fakeProgress{}); err == nil || runner.runs != 1 {
			t.Fatalf("Execute error=%v runs=%d, want analyzer error after one run", err, runner.runs)
		}
		lock, acquired, err := pglock.TryAcquire(t.Context(), pool, detectMarkersAdvisoryLock)
		if err != nil || !acquired {
			t.Fatalf("lock after failed run: acquired=%t err=%v, want free", acquired, err)
		}
		if err := lock.Release(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}
