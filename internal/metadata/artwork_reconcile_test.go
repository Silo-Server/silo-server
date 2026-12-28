package metadata

import (
	"context"
	"strings"
	"testing"
)

func TestShouldBulkReset(t *testing.T) {
	if shouldBulkReset(0, 0) {
		t.Fatal("empty probe must not trigger bulk reset")
	}
	if shouldBulkReset(100, 94) {
		t.Fatal("94% missing is below the bulk threshold")
	}
	if !shouldBulkReset(100, 95) {
		t.Fatal("95% missing must trigger bulk reset")
	}
	// A probe thinned below the minimum successful-sample bar (transport
	// errors, tiny catalog) must take the safe per-row path even at a 100%
	// miss rate — a handful of surviving 404s is not a mandate to bulk-reset.
	if shouldBulkReset(artworkReconcileBulkMinSample-1, artworkReconcileBulkMinSample-1) {
		t.Fatal("below-minimum sample must not trigger bulk reset")
	}
	if !shouldBulkReset(artworkReconcileBulkMinSample, artworkReconcileBulkMinSample) {
		t.Fatal("all-missing probe at the minimum sample size must trigger bulk reset")
	}
}

type scriptedArtworkBatch struct {
	cursor      []string
	done        int
	verified    int
	sweepErrors int
}

type scriptedArtworkChapterBatch struct {
	cursor      int64
	rows        int
	verified    int
	sweepErrors int
}

type scriptedArtworkSweepCall struct {
	name   string
	cursor []string
	done   int
}

type scriptedArtworkChapterSweepCall struct {
	cursor int64
	done   int
}

type scriptedArtworkVerifySweeper struct {
	batches           map[string][]scriptedArtworkBatch
	chapterBatches    []scriptedArtworkChapterBatch
	calls             []scriptedArtworkSweepCall
	chapterCalls      []scriptedArtworkChapterSweepCall
	processed         map[string]int
	chaptersProcessed int
}

func (s *scriptedArtworkVerifySweeper) sweepSurfaceFrom(
	_ context.Context,
	surface artworkSweepSurface,
	stats *ArtworkReconcileStats,
	cursor []string,
	done int,
	onBatch func([]string, int, bool) error,
) error {
	s.calls = append(s.calls, scriptedArtworkSweepCall{
		name:   surface.name,
		cursor: append([]string(nil), cursor...),
		done:   done,
	})
	if s.processed == nil {
		s.processed = make(map[string]int)
	}
	for _, batch := range s.batches[surface.name] {
		s.processed[surface.name]++
		stats.Checked += batch.verified + batch.sweepErrors
		stats.Verified += batch.verified
		stats.Errors += batch.sweepErrors
		stats.SweepErrors += batch.sweepErrors
		if err := onBatch(batch.cursor, batch.done, batch.sweepErrors == 0); err != nil {
			return err
		}
	}
	return nil
}

func (s *scriptedArtworkVerifySweeper) sweepChapterThumbnailsFrom(
	_ context.Context,
	stats *ArtworkReconcileStats,
	cursor int64,
	done int,
	onBatch func(int64, int, bool) error,
) error {
	s.chapterCalls = append(s.chapterCalls, scriptedArtworkChapterSweepCall{cursor: cursor, done: done})
	for _, batch := range s.chapterBatches {
		if batch.cursor <= cursor {
			continue
		}
		s.chaptersProcessed++
		stats.Checked += batch.verified + batch.sweepErrors
		stats.Verified += batch.verified
		stats.Errors += batch.sweepErrors
		stats.SweepErrors += batch.sweepErrors
		done += batch.rows
		if err := onBatch(batch.cursor, done, batch.sweepErrors == 0); err != nil {
			return err
		}
	}
	return nil
}

func TestArtworkReconcileStopsAtUnsafeBatchAndResumesFromLastCheckpoint(t *testing.T) {
	surfaces := []artworkSweepSurface{{name: "posters"}, {name: "later surface"}}
	checkpoint := ArtworkReconcileCheckpoint{
		Version: artworkReconcileCheckpointVersion,
		Totals:  []int{1001, 1},
		Stats:   ArtworkReconcileStats{Mode: ArtworkReconcileModeVerify},
	}
	firstRun := &scriptedArtworkVerifySweeper{batches: map[string][]scriptedArtworkBatch{
		"posters": {
			{cursor: []string{"0499"}, done: 500, verified: 500},
			{cursor: []string{"0999"}, done: 1000, verified: 499, sweepErrors: 1},
			{cursor: []string{"1000"}, done: 1001, verified: 1},
		},
		"later surface": {{cursor: []string{"later"}, done: 1, verified: 1}},
	}}
	var saved ArtworkReconcileCheckpoint
	saveCount := 0
	stats, err := runArtworkVerifySweep(context.Background(), firstRun, surfaces, checkpoint,
		func(next ArtworkReconcileCheckpoint) error {
			saveCount++
			saved = cloneArtworkReconcileCheckpoint(next)
			return nil
		}, func(float64, string) {})
	if err == nil || !strings.Contains(err.Error(), "last saved checkpoint") {
		t.Fatalf("first sweep error = %v, want checkpoint stop", err)
	}
	if stats.SweepErrors != 1 {
		t.Fatalf("first sweep errors = %d, want 1", stats.SweepErrors)
	}
	if firstRun.processed["posters"] != 2 || firstRun.processed["later surface"] != 0 || firstRun.chaptersProcessed != 0 {
		t.Fatalf("work after unsafe batch: processed=%v chapter_batches=%d", firstRun.processed, firstRun.chaptersProcessed)
	}
	if saveCount != 1 || saved.SurfaceDone != 500 || len(saved.SurfaceCursor) != 1 || saved.SurfaceCursor[0] != "0499" {
		t.Fatalf("saved checkpoint = %#v (save count %d), want safe first batch", saved, saveCount)
	}

	resumedRun := &scriptedArtworkVerifySweeper{batches: map[string][]scriptedArtworkBatch{
		"posters": {
			{cursor: []string{"0999"}, done: 1000, verified: 500},
			{cursor: []string{"1000"}, done: 1001, verified: 1},
		},
		"later surface": {{cursor: []string{"later"}, done: 1, verified: 1}},
	}}
	var completed ArtworkReconcileCheckpoint
	stats, err = runArtworkVerifySweep(context.Background(), resumedRun, surfaces, saved,
		func(next ArtworkReconcileCheckpoint) error {
			completed = cloneArtworkReconcileCheckpoint(next)
			return nil
		}, func(float64, string) {})
	if err != nil {
		t.Fatalf("resumed sweep: %v", err)
	}
	if len(resumedRun.calls) == 0 || resumedRun.calls[0].done != 500 ||
		len(resumedRun.calls[0].cursor) != 1 || resumedRun.calls[0].cursor[0] != "0499" {
		t.Fatalf("resume call = %#v, want cursor 0499 at 500 rows", resumedRun.calls)
	}
	if stats.Verified != 1002 || !completed.Complete() {
		t.Fatalf("resumed stats/checkpoint = %#v / %#v, want 1002 verified and complete", stats, completed)
	}
}
