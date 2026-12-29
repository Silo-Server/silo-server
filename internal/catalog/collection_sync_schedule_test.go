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
	day := func(year int, month time.Month, day int) time.Time {
		return time.Date(year, month, day, 12, 0, 0, 0, time.UTC)
	}
	// Each wanted run is a day at 00:00 in UTC; the zero time means the
	// schedule never runs and is refused.
	cases := []struct {
		name, expr string
		now, want  time.Time
	}{
		{"no such date", "TZ=UTC 0 0 31 2 *", day(2026, 12, 28), time.Time{}},
		{"no such date in another zone", "CRON_TZ=Asia/Tokyo 0 9 30 2 *", day(2026, 12, 28), time.Time{}},
		{"a weekday runs anyway", "TZ=UTC 0 0 31 2 1", day(2026, 12, 28), day(2027, 2, 1)},
		{"leap day", "TZ=UTC 0 0 29 2 *", day(2026, 12, 28), day(2028, 2, 29)},
		{"leap day in another zone", "TZ=Asia/Tokyo 0 9 29 2 *", day(2026, 12, 28), day(2028, 2, 29)},
		{"leap day across a century without one", "TZ=UTC 0 0 29 2 *", day(2096, 3, 1), day(2104, 2, 29)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := parseCronExpressionAt(tc.expr, tc.now)
			next := ComputeNextSyncAtFrom(tc.expr, tc.now)
			if tc.want.IsZero() {
				if err == nil || next != nil {
					t.Fatalf("validation = %v, next run = %v, want it refused with no next run", err, next)
				}
				return
			}
			if err != nil || next == nil {
				t.Fatalf("validation = %v, next run = %v, want a run on %v", err, next, tc.want)
			}
			midnight := tc.want.Truncate(24 * time.Hour)
			if jitter := next.Sub(midnight); jitter < 0 || jitter >= 15*time.Minute {
				t.Fatalf("next run = %v, want within 15 minutes after %v", next, midnight)
			}
		})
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

	// A pause decided before the repair must not undo it.
	save("0 * * * *")
	_, repaired := stored()
	if paused, err := repo.PauseSync(ctx, collection.ID, never); err != nil || paused {
		t.Fatalf("PauseSync after a repair = %v, %v; want false", paused, err)
	}
	if _, next := stored(); repaired == nil || next == nil || !next.Equal(*repaired) {
		t.Fatalf("next sync = %v after a late pause, want the repair's %v", next, repaired)
	}

	// The repaired schedule syncs again, and an edit saved while it syncs
	// keeps its own next run.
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
