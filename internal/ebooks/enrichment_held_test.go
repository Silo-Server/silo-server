package ebooks

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A claimed ebook in no library (held by the file removal grace) is handed
// back with Release, whether the worker finds it folderless or a claim check
// finds it left its library mid-run: nothing completes or fails it, so its
// retry state stays as it was.
func TestEnricherRunReleasesEbookInNoLibrary(t *testing.T) {
	t.Run("folderless when loaded", func(t *testing.T) {
		queue := &fakeEnrichmentQueue{jobs: []EnrichmentJob{{ContentID: "held", Token: "held-token", Attempts: 1}}}
		e := newRunEnricher(queue, 1, []enrichmentItemRow{{ContentID: "held", FolderID: 0}}, nil)
		e.enrichClaimedItemFn = e.enrichClaimedItem
		result, err := e.Run(context.Background(), EnrichmentScopeIncremental)
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		if !slices.Equal(queue.released, []string{"held"}) || len(queue.completed) != 0 || len(queue.failed) != 0 {
			t.Fatalf("released %v, completed %v, failed %v; want only released", queue.released, queue.completed, queue.failed)
		}
		if result.Deferred != 1 {
			t.Fatalf("Deferred = %d, want 1", result.Deferred)
		}
	})
	t.Run("left its library before a write", func(t *testing.T) {
		queue := &fakeEnrichmentQueue{
			jobs:          []EnrichmentJob{{ContentID: "held", Token: "held-token", Attempts: 1}},
			claimCheckErr: errEnrichmentItemNotInLibrary,
		}
		e := newRunEnricher(queue, 1, []enrichmentItemRow{{ContentID: "held", FolderID: 7}}, func(ctx context.Context, _ enrichmentItemRow) (EnrichmentOutcome, error) {
			return "", requireEnrichmentClaim(ctx)
		})
		if _, err := e.Run(context.Background(), EnrichmentScopeIncremental); err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		if !slices.Equal(queue.released, []string{"held"}) || len(queue.completed) != 0 || len(queue.failed) != 0 {
			t.Fatalf("released %v, completed %v, failed %v; want only released", queue.released, queue.completed, queue.failed)
		}
	})
}

// The queue does not count, report or claim the due job of an ebook in no
// library, so its lane and retry state stay as they were while the file
// removal grace holds it. A claim taken before the ebook left its library
// fails its next claim check, and releasing it leaves that state unchanged.
// Back in a library, the job is ready and claimed again.
func TestEnrichmentQueueSkipsEbookInNoLibraryDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	queue := NewEnrichmentQueue(pool)
	contentID := "ebook-held-" + uuid.NewString()
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('ebooks', $1, true) RETURNING id`, contentID).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id = $1`, contentID)
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'ebook', 'Held Book', '', '{}'::text[])`, contentID)
	// Due, failed once before, and first in the incremental lane.
	exec(`INSERT INTO ebook_enrichment_state (content_id, status, priority, next_attempt_at, attempts, failures, updated_at)
		VALUES ($1, 'pending', 1000000, now() - interval '30 days', 0, 1, now() - interval '30 days')`, contentID)
	held := readEnrichmentRetryState(t, pool, contentID)
	claim := func() *EnrichmentJob { return claimEnrichmentJob(t, queue, contentID) }
	readyCount := func() int {
		t.Helper()
		n, err := queue.ReadyCount(ctx, EnrichmentScopeIncremental)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	heldCount := readyCount()
	if job := claim(); job != nil {
		t.Fatal("claimed the due job of an ebook in no library")
	}
	if got := readEnrichmentRetryState(t, pool, contentID); got != held {
		t.Fatalf("held job state = %+v, want unchanged %+v", got, held)
	}

	exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, contentID, library)
	if got := readyCount(); got != heldCount+1 {
		t.Fatalf("ready count back in a library = %d, want %d", got, heldCount+1)
	}
	if ready, err := queue.HasReady(ctx, EnrichmentScopeIncremental); err != nil || !ready {
		t.Fatalf("HasReady back in a library = %v, %v; want true", ready, err)
	}
	job := claim()
	if job == nil {
		t.Fatal("did not claim the job once the ebook is in a library")
	}
	if err := queue.CheckClaim(ctx, *job); err != nil {
		t.Fatalf("claim check in a library: %v", err)
	}

	exec(`DELETE FROM media_item_libraries WHERE content_id = $1`, contentID)
	if err := queue.CheckClaim(ctx, *job); !errors.Is(err, errEnrichmentItemNotInLibrary) {
		t.Fatalf("claim check after the ebook left its library = %v, want errEnrichmentItemNotInLibrary", err)
	}
	if err := queue.Release(ctx, *job); err != nil {
		t.Fatal(err)
	}
	if got := readEnrichmentRetryState(t, pool, contentID); got != held {
		t.Fatalf("released job state = %+v, want unchanged %+v", got, held)
	}
}

type enrichmentRetryState struct {
	Status   string
	Priority int
	Next     time.Time
	Attempts int
	Failures int
}

func readEnrichmentRetryState(t *testing.T, pool *pgxpool.Pool, contentID string) enrichmentRetryState {
	t.Helper()
	var s enrichmentRetryState
	if err := pool.QueryRow(t.Context(), `SELECT status, priority, next_attempt_at, attempts, failures FROM ebook_enrichment_state WHERE content_id = $1`, contentID).
		Scan(&s.Status, &s.Priority, &s.Next, &s.Attempts, &s.Failures); err != nil {
		t.Fatal(err)
	}
	return s
}

// claimEnrichmentJob takes the incremental lane's first job and answers it
// when it is contentID's, releasing any other test's job it claims instead so
// that job keeps its state.
func claimEnrichmentJob(t *testing.T, queue *EnrichmentQueue, contentID string) *EnrichmentJob {
	t.Helper()
	jobs, err := queue.ClaimBatch(t.Context(), EnrichmentScopeIncremental, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range jobs {
		if job.ContentID == contentID {
			return &job
		}
		if err := queue.Release(t.Context(), job); err != nil {
			t.Fatal(err)
		}
	}
	return nil
}
