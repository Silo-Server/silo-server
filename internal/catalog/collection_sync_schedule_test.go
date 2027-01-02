package catalog

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCronScheduleNextRun(t *testing.T) {
	now := time.Date(2026, time.December, 28, 12, 0, 0, 0, time.UTC)
	const never, leapDay = "TZ=UTC 0 0 31 2 *", "TZ=UTC 0 0 29 2 *"
	if err, next := ParseCronExpression(never), ComputeNextSyncAtFrom(never, now); !errors.Is(err, ErrScheduleNeverRuns) || next != nil {
		t.Fatalf("February 31: validation = %v, next run = %v, want it refused with no next run", err, next)
	}
	want := time.Date(2028, time.February, 29, 0, 0, 0, 0, time.UTC)
	err, next := ParseCronExpression(leapDay), ComputeNextSyncAtFrom(leapDay, now)
	if err != nil || next == nil || next.Before(want) || !next.Before(want.Add(15*time.Minute)) {
		t.Fatalf("leap day: validation = %v, next run = %v, want within 15 minutes after %v", err, next, want)
	}
}

// hookTMDBLists counts the lists read, runs during on each, and fails.
type hookTMDBLists struct {
	calls  int
	during func()
}

func (f *hookTMDBLists) GetList(context.Context, int, int) ([]TMDBCollectionEntry, error) {
	f.calls++
	if f.during != nil {
		f.during()
	}
	return nil, errors.New("list unavailable")
}

func TestCollectionSyncPausesScheduleThatNeverRunsDB(t *testing.T) {
	pool := newTestPool(t)
	ctx := t.Context()
	name := uuid.NewString()
	repo := NewLibraryCollectionRepository(pool)
	const never, leapDay = "0 0 31 2 *", "0 0 29 2 *"
	schedule := never
	collection, err := repo.Create(ctx, CreateLibraryCollectionInput{
		LibraryID: seedCollagePosterLibrary(t, pool, name), Slug: name, Title: name,
		CollectionType: "tmdb", Visibility: "visible", SyncSchedule: &schedule,
		SourceConfig: []byte(`{"mode":"tmdb_list","url":"https://www.themoviedb.org/list/310"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM library_collections WHERE id = $1`, collection.ID)
	})
	lists := &hookTMDBLists{}
	service := NewLibraryCollectionService(repo, nil, nil, nil)
	service.TMDBLists = lists
	scheduler := NewCollectionSyncScheduler(repo, service, slog.New(slog.DiscardHandler))

	stored := func() (string, *time.Time) {
		t.Helper()
		c, err := repo.GetByID(ctx, collection.ID)
		if err != nil {
			t.Fatal(err)
		}
		if c.SyncSchedule == nil {
			t.Fatal("the schedule was removed")
		}
		return *c.SyncSchedule, c.NextSyncAt
	}
	makeDue := func(at time.Time) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE library_collections SET next_sync_at = $2 WHERE id = $1`, collection.ID, at); err != nil {
			t.Fatal(err)
		}
	}
	save := func(expr string) {
		t.Helper()
		if err := repo.Update(ctx, UpdateLibraryCollectionInput{ID: collection.ID, SyncSchedule: &expr}); err != nil {
			t.Fatal(err)
		}
	}
	poll := func() {
		t.Helper()
		if _, err := scheduler.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// The time an older build stored for a schedule that never runs.
	makeDue(time.Date(1, 1, 1, 0, 5, 0, 0, time.UTC))
	poll()
	poll()
	if expr, next := stored(); lists.calls != 0 || expr != never || next != nil {
		t.Fatalf("after two polls: %d list reads, schedule %q, next sync %v; want none, the same schedule and no next sync", lists.calls, expr, next)
	}

	// A repaired schedule syncs again, and an edit saved while it syncs keeps
	// its own next run.
	save("0 * * * *")
	makeDue(time.Now().Add(-time.Minute))
	var edited *time.Time
	lists.during = func() {
		save(leapDay)
		_, edited = stored()
	}
	poll()
	if _, next := stored(); lists.calls != 1 || edited == nil || next == nil || !next.Equal(*edited) {
		t.Fatalf("after the repair: %d list reads, next sync %v; want one and the edit's %v", lists.calls, next, edited)
	}
}
