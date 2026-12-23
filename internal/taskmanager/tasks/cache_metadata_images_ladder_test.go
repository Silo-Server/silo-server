package tasks

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/metadata"
)

// ladderRunner adds the optional one-shot ladder pass to the drain fake.
type ladderRunner struct {
	fakeMetadataImageCacheRunner
	ladderCalls   int
	ladderStats   metadata.ImageCacheRunStats
	ladderUpdates []metadata.ImageCacheRunStats
	complete      bool
	ladderErr     error
}

func (f *ladderRunner) RunLadderBackfill(_ context.Context, workerID string, _ int, _ int, _ time.Duration, report metadata.ImageCacheRunProgressReporter) (metadata.ImageCacheRunStats, bool, error) {
	f.ladderCalls++
	f.workerIDs = append(f.workerIDs, workerID)
	for _, update := range f.ladderUpdates {
		report(update)
	}
	return f.ladderStats, f.complete, f.ladderErr
}

type fakeLadderState struct {
	version       int
	lastAttempt   time.Time
	attempts      int
	recorded      []int
	getErr        error
	setErr        error
	rejectConfirm bool
}

func (s *fakeLadderState) Get(context.Context) (metadata.ImageLadderBackfillState, error) {
	return metadata.ImageLadderBackfillState{
		BackfilledVersion: s.version,
		LastAttemptAt:     s.lastAttempt,
	}, s.getErr
}

func (s *fakeLadderState) MarkAttempt(context.Context) error {
	s.attempts++
	s.lastAttempt = time.Now()
	return nil
}

func (s *fakeLadderState) ConfirmBackfilled(_ context.Context, version int) (bool, error) {
	if s.setErr != nil {
		return false, s.setErr
	}
	if s.rejectConfirm {
		s.lastAttempt = time.Time{}
		return false, nil
	}
	s.recorded = append(s.recorded, version)
	s.version = version
	return true, nil
}

func runLadderTask(t *testing.T, runner *ladderRunner, state *fakeLadderState, target int) *recordingProgress {
	t.Helper()
	task := NewCacheMetadataImagesTask(runner)
	task.SetLadderBackfill(state, target)
	progress := &recordingProgress{}
	if err := task.Execute(context.Background(), progress); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	return progress
}

func TestLadderBackfillRunsOnceAndRecordsTheVersion(t *testing.T) {
	runner := &ladderRunner{complete: true}
	runner.ladderStats = metadata.ImageCacheRunStats{Succeeded: 12}
	state := &fakeLadderState{version: 1}
	// Scheduled runs skip an empty queue, but not a pass that is due.
	due := func() bool {
		t.Helper()
		task := NewCacheMetadataImagesTask(runner)
		task.SetLadderBackfill(state, 2)
		run, err := task.ShouldRun(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	if !due() {
		t.Fatal("ShouldRun = false with an empty queue and a ladder pass due")
	}

	progress := runLadderTask(t, runner, state, 2)

	if due() {
		t.Fatal("ShouldRun = true with an empty queue and the pass recorded")
	}
	if runner.ladderCalls != 1 {
		t.Fatalf("ladder runs = %d, want 1", runner.ladderCalls)
	}
	if len(state.recorded) != 1 || state.recorded[0] != 2 {
		t.Fatalf("recorded versions = %v, want [2]", state.recorded)
	}
	if !strings.Contains(strings.Join(progress.messages, "\n"), "12 images regenerated") {
		t.Fatalf("progress messages = %v, want the regenerated count reported", progress.messages)
	}

	// A second execution now finds the version recorded and does nothing.
	runLadderTask(t, runner, state, 2)
	if runner.ladderCalls != 1 {
		t.Fatalf("ladder runs = %d, want the pass to be one-shot", runner.ladderCalls)
	}
}

// A queue that can't be checked skips the scheduled run, but not a pass that is
// due and doesn't need the queue.
func TestDueLadderPassRunsWhenTheQueueCannotBeChecked(t *testing.T) {
	failed := errors.New("queue check failed")
	runner := &ladderRunner{fakeMetadataImageCacheRunner: fakeMetadataImageCacheRunner{drainWorkErr: failed}}
	state := &fakeLadderState{version: 1}
	task := NewCacheMetadataImagesTask(runner)
	task.SetLadderBackfill(state, 2)
	if run, err := task.ShouldRun(t.Context()); err != nil || !run {
		t.Errorf("ShouldRun with a pass due = %v, %v; want true", run, err)
	}
	state.version = 2
	if run, err := task.ShouldRun(t.Context()); run || !errors.Is(err, failed) {
		t.Errorf("ShouldRun with no pass due = %v, %v; want the failed check", run, err)
	}
}

func TestLadderBackfillFinalConfirmationCanReopenThePass(t *testing.T) {
	runner := &ladderRunner{complete: true}
	state := &fakeLadderState{rejectConfirm: true}

	progress := runLadderTask(t, runner, state, 2)

	if len(state.recorded) != 0 {
		t.Fatalf("recorded versions = %v, want none after rejected confirmation", state.recorded)
	}
	if !state.lastAttempt.IsZero() {
		t.Fatalf("last attempt = %v, want final confirmation to make the next run eligible", state.lastAttempt)
	}
	if !strings.Contains(strings.Join(progress.messages, "\n"), "resume on the next run") {
		t.Fatalf("progress messages = %v, want reopened pass reported", progress.messages)
	}
}

// A sweep reads the whole catalog, so images that keep failing must not cost
// one every quarter of an hour. A finished ladder that is reopened is still
// swept on the next run.
func TestLadderBackfillBacksOffWhileNothingCanBeQueued(t *testing.T) {
	runner := &ladderRunner{ladderStats: metadata.ImageCacheRunStats{LadderBlocked: true}}
	state := &fakeLadderState{}
	task := NewCacheMetadataImagesTask(runner)
	task.SetLadderBackfill(state, 2)
	sweeps := func(sinceLast time.Duration) int {
		t.Helper()
		if sinceLast > 0 {
			state.lastAttempt = time.Now().Add(-sinceLast)
		}
		before := runner.ladderCalls
		// The queue is empty, so only a sweep that is due starts a scheduled run.
		due, err := task.ShouldRun(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := task.Execute(t.Context(), &recordingProgress{}); err != nil {
			t.Fatal(err)
		}
		if ran := runner.ladderCalls > before; due != ran {
			t.Fatalf("%v after the last sweep: ShouldRun = %v, but a run swept: %v", sinceLast, due, ran)
		}
		return runner.ladderCalls - before
	}
	for i, step := range []struct {
		sinceLast time.Duration
		want      int
	}{
		{0, 1},
		{20 * time.Minute, 0},
		{31 * time.Minute, 1},
		{45 * time.Minute, 0},
		{61 * time.Minute, 1},
		{25 * time.Hour, 1}, {25 * time.Hour, 1}, {25 * time.Hour, 1},
		{7 * time.Hour, 0},
		{9 * time.Hour, 1},
	} {
		if got := sweeps(step.sinceLast); got != step.want {
			t.Fatalf("step %d, %v after the last sweep: %d sweeps, want %d", i, step.sinceLast, got, step.want)
		}
	}
	// A reopened ladder starts over with a short wait. Only a run may say so:
	// the scheduler's check can overlap one an administrator started.
	state.lastAttempt = time.Time{}
	wait := task.ladderScanInterval.Load()
	if run, err := task.ShouldRun(t.Context()); err != nil || !run {
		t.Fatalf("ShouldRun on a reopened ladder = %v, %v; want true", run, err)
	}
	if got := task.ladderScanInterval.Load(); got != wait {
		t.Fatalf("ShouldRun changed the wait from %v to %v", time.Duration(wait), time.Duration(got))
	}
	if got := sweeps(0) + sweeps(31*time.Minute); got != 2 {
		t.Fatalf("a reopened ladder that is still blocked ran %d sweeps in 31 minutes, want 2", got)
	}
	state.lastAttempt = time.Time{}
	runner.ladderStats.LadderBlocked = false
	if got := sweeps(0); got != 1 {
		t.Fatalf("a reopened ladder ran %d sweeps, want 1", got)
	}
	if got := sweeps(16 * time.Minute); got != 1 {
		t.Fatalf("a sweep that queued work backed off: %d sweeps, want 1", got)
	}
}
