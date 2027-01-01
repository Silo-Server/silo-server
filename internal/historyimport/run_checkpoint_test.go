package historyimport

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// pagedProvider delivers one record per page and can cancel its service
// partway through, which is what a deploy looks like to a running import.
type pagedProvider struct {
	records []Record
	from    *StreamPosition
	stopAt  int
	stop    context.CancelFunc
	// breakAt runs before delivering that page, to fail what the page needs.
	breakAt int
	broken  func()
	// restart reports every page at offset 0, as a stage that a resume reads
	// again from its first page does.
	restart bool
}

func (p *pagedProvider) Stream(ctx context.Context, from *StreamPosition, sink RecordSink) error {
	p.from = from
	start := stageOffset(from, "listing")
	for i := start; i < len(p.records); i++ {
		if i == p.breakAt && p.broken != nil {
			p.broken()
		}
		if i == p.stopAt && p.stop != nil {
			p.stop()
			<-ctx.Done()
			return ctx.Err()
		}
		offset := i
		if p.restart {
			offset = 0
		}
		if err := sink(RecordBatch{Records: p.records[i : i+1], Resume: StreamPosition{Stage: "listing", Offset: offset}}); err != nil {
			return err
		}
	}
	return nil
}

func checkpointService(ctx context.Context, repo *Repository) *Service {
	service := NewService(ctx, repo, pgstore.NewPostgresProvider(repo.pool))
	return service
}

// Two catalog items and a miss, with a page for each.
func checkpointRecords(at time.Time) []Record {
	stamp := at
	return []Record{
		{ExternalID: "movie", Kind: KindMovie, Title: "Movie", IMDbID: "tt1234567", Played: true, DurationSeconds: 100, UpdatedAt: at, LastPlayedAt: &stamp},
		{ExternalID: "missing", Kind: KindMovie, Title: "Missing", TMDBID: "999999", Played: true, UpdatedAt: at, LastPlayedAt: &stamp},
		{ExternalID: "episode", Kind: KindEpisode, Title: "Episode", SeriesTVDBID: "9000", SeasonNumber: 1, EpisodeNumber: 1, Played: true, DurationSeconds: 100, UpdatedAt: at, LastPlayedAt: &stamp},
	}
}

func runRow(t *testing.T, repo *Repository, id string) Run {
	t.Helper()
	run, err := repo.GetRunByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return *run
}

// A run stopped by a deploy goes back to the queue with its place kept, and
// finishing it leaves the totals and history a single uninterrupted run would,
// including in a stage that a resume reads again from its first page.
func TestInterruptedRunResumesWithoutDuplicates(t *testing.T) {
	for _, tc := range []struct {
		name     string
		restart  bool
		wantFrom int
	}{
		{"paged", false, 1},
		{"stage restarts", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) { testInterruptedRunResumes(t, tc.restart, tc.wantFrom) })
	}
}

func testInterruptedRunResumes(t *testing.T, restart bool, wantFrom int) {
	repo := limitsRepository(t)
	ctx := t.Context()
	records := checkpointRecords(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))
	queued, err := repo.EnqueueAdminRun(ctx, 1, AdminRunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	claimed, claim, err := repo.claimAdminRun(ctx)
	if err != nil || claimed == nil {
		t.Fatalf("claim: %v %v", claimed, err)
	}

	serverCtx, shutdown := context.WithCancel(ctx)
	defer shutdown()
	checkpointService(serverCtx, repo).executeRunWithClaim(claimed, &pagedProvider{records: records, stopAt: 2, stop: shutdown, restart: restart}, claim, true)

	if got := runRow(t, repo, queued.ID); got.Status != RunStatusQueued {
		t.Fatalf("after shutdown status = %s (%q), want queued", got.Status, got.ErrorMessage)
	}

	reclaimed, claim, err := repo.claimAdminRun(ctx)
	if err != nil || reclaimed == nil {
		t.Fatalf("reclaim: %v %v", reclaimed, err)
	}
	if !reclaimed.StartedAt.Equal(*claimed.StartedAt) {
		t.Errorf("started_at = %v after resume, want the first start %v", reclaimed.StartedAt, claimed.StartedAt)
	}
	provider := &pagedProvider{records: records, stopAt: -1, restart: restart}
	checkpointService(ctx, repo).executeRunWithClaim(reclaimed, provider, claim, true)

	if provider.from == nil || provider.from.Offset != wantFrom {
		t.Fatalf("resumed from %+v, want offset %d", provider.from, wantFrom)
	}
	got := runRow(t, repo, queued.ID)
	if got.Status != RunStatusCompleted || got.Fetched != 3 || got.Matched != 2 || got.Unmatched != 1 {
		t.Fatalf("run = %s fetched=%d matched=%d unmatched=%d (%q)", got.Status, got.Fetched, got.Matched, got.Unmatched, got.ErrorMessage)
	}
	if history := limitsHistory(t, repo); len(history) != 2 {
		t.Fatalf("history = %v, want one row per matched item", history)
	}

	// A second import of the same source adds nothing.
	if _, err := repo.pool.Exec(ctx, `UPDATE history_import_user_mappings SET revision=revision WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	again, err := repo.EnqueueAdminRun(ctx, 1, AdminRunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	claimedAgain, claim, err := repo.claimAdminRun(ctx)
	if err != nil || claimedAgain == nil {
		t.Fatalf("claim again: %v %v", claimedAgain, err)
	}
	checkpointService(ctx, repo).executeRunWithClaim(claimedAgain, &pagedProvider{records: records, stopAt: -1}, claim, true)
	second := runRow(t, repo, again.ID)
	if second.Status != RunStatusCompleted || second.HistoryCreated != 0 || second.ProgressUpdated != 0 {
		t.Fatalf("re-run = %s created=%d updated=%d (%q)", second.Status, second.HistoryCreated, second.ProgressUpdated, second.ErrorMessage)
	}
	if history := limitsHistory(t, repo); len(history) != 2 {
		t.Fatalf("history after re-run = %v", history)
	}
}

// A database failure while matching is transient: the run goes back to the
// queue from its checkpoint instead of ending.
func TestMatchFailureRequeuesTheRun(t *testing.T) {
	repo := limitsRepository(t)
	ctx := t.Context()
	queued, err := repo.EnqueueAdminRun(ctx, 1, AdminRunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	claimed, claim, err := repo.claimAdminRun(ctx)
	if err != nil || claimed == nil {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	provider := &pagedProvider{records: checkpointRecords(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC)), stopAt: -1, breakAt: 1, broken: func() {
		if _, err := repo.pool.Exec(ctx, `ALTER TABLE media_items RENAME COLUMN tmdb_id TO tmdb_id_gone`); err != nil {
			t.Error(err)
		}
	}}
	checkpointService(ctx, repo).executeRunWithClaim(claimed, provider, claim, true)
	if got := runRow(t, repo, queued.ID); got.Status != RunStatusQueued {
		t.Fatalf("status = %s (%q), want queued", got.Status, got.ErrorMessage)
	}
}

func staleRun(t *testing.T, repo *Repository, mappingID int, checkpoint bool, attempts int) string {
	t.Helper()
	ctx := t.Context()
	run, err := repo.EnqueueAdminRun(ctx, mappingID, AdminRunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.claimAdminRun(ctx); err != nil {
		t.Fatal(err)
	}
	var position any
	if checkpoint {
		position = `{"position":{"stage":"listing","offset":5},"summary":{}}`
	}
	if _, err := repo.pool.Exec(ctx, `UPDATE history_import_runs SET checkpoint=$2::jsonb, resume_attempts=$3,
		last_heartbeat_at=now()-interval '1 hour' WHERE id=$1`, run.ID, position, attempts); err != nil {
		t.Fatal(err)
	}
	return run.ID
}

// A worker that died mid-run continues from its checkpoint, unless it has no
// place to continue from or it keeps dying at the same place.
func TestStaleSweepRequeuesOnlyRunsThatCanContinue(t *testing.T) {
	cases := []struct {
		name       string
		checkpoint bool
		attempts   int
		want       string
	}{
		{"with checkpoint", true, 0, RunStatusQueued},
		{"nothing to continue from", false, 0, RunStatusFailed},
		{"crash loop", true, maxRunResumesWithoutProgress, RunStatusFailed},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := limitsRepository(t)
			id := staleRun(t, repo, 1, tc.checkpoint, tc.attempts)
			service := checkpointService(t.Context(), repo)
			if err := service.reconcileStaleRuns(t.Context(), time.Now()); err != nil {
				t.Fatal(strconv.Itoa(i), err)
			}
			if got := runRow(t, repo, id); got.Status != tc.want {
				t.Fatalf("status = %s, want %s", got.Status, tc.want)
			}
		})
	}
}

// progressWrites counts the progress writes an import makes.
type progressWrites struct {
	*pgstore.PostgresUserStore
	n int
}

func (s *progressWrites) SetProgressIfNewer(ctx context.Context, profileID, itemID string, position, duration float64, completed bool, at time.Time) (bool, error) {
	s.n++
	return s.PostgresUserStore.SetProgressIfNewer(ctx, profileID, itemID, position, duration, completed, at)
}

// Importing a source again skips the plays Silo holds. Skipping one that lost
// its history row or its progress would leave it missing on every later import.
func TestReimportWritesOnlyPlaysSiloLacks(t *testing.T) {
	repo := limitsRepository(t)
	ctx := t.Context()
	inner, err := pgstore.NewPostgresProvider(repo.pool).ForUser(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	store := &progressWrites{PostgresUserStore: inner.(*pgstore.PostgresUserStore)}
	records := checkpointRecords(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))
	run := func(name string, wantWrites, wantProgress, wantHistory, wantSkipped int) Run {
		t.Helper()
		queued, err := repo.EnqueueAdminRun(ctx, 1, AdminRunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		claimed, claim, err := repo.claimAdminRun(ctx)
		if err != nil || claimed == nil {
			t.Fatalf("claim: %v %v", claimed, err)
		}
		store.n = 0
		NewService(ctx, repo, importStoreProvider{store}).executeRunWithClaim(claimed, &pagedProvider{records: records, stopAt: -1}, claim, true)
		got := runRow(t, repo, queued.ID)
		if store.n != wantWrites || got.ProgressUpdated != wantProgress || got.HistoryCreated != wantHistory || got.Skipped != wantSkipped {
			t.Errorf("%s: writes=%d progress=%d history=%d skipped=%d, want %d %d %d %d (%q)", name, store.n,
				got.ProgressUpdated, got.HistoryCreated, got.Skipped, wantWrites, wantProgress, wantHistory, wantSkipped, got.ErrorMessage)
		}
		return got
	}
	// A title kept for another profile's history is not a new import target.
	if _, err := repo.pool.Exec(ctx, `DELETE FROM media_item_libraries`); err != nil {
		t.Fatal(err)
	}
	removed := run("removed movie and series", 0, 0, 0, 0)
	if removed.Status != RunStatusCompleted || removed.Fetched != 3 || removed.Matched != 0 || removed.Unmatched != 3 {
		t.Fatalf("removed titles: status=%s fetched=%d matched=%d unmatched=%d", removed.Status, removed.Fetched, removed.Matched, removed.Unmatched)
	}
	if _, err := repo.pool.Exec(ctx, `INSERT INTO media_item_libraries VALUES ('movie'),('series')`); err != nil {
		t.Fatal(err)
	}
	run("first import", 2, 2, 2, 0)
	run("unchanged", 0, 0, 0, 2)

	if _, err := repo.pool.Exec(ctx, `DELETE FROM user_watch_history WHERE media_item_id='movie';
 DELETE FROM user_watch_progress WHERE media_item_id='episode'`); err != nil {
		t.Fatal(err)
	}
	run("lost history and lost progress", 2, 1, 1, 1)
}
