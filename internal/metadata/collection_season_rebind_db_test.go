package metadata

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// rebindTarget adds a second series with its own season 2 and first episode.
func (f seasonPickFixture) rebindTarget(t *testing.T) (series, season, episode string) {
	t.Helper()
	series = f.series + "-target"
	season, episode = series+"-s2", series+"-e1"
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, series)
	})
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'series', 'Target', 'matched')`, series); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $2, 2)`, season, series); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, 1, 'One')`, episode, series); err != nil {
		t.Fatal(err)
	}
	return series, season, episode
}

// A season or episode picked while its series is merged into another follows
// to the other series' counterpart. The merge waits for the pick instead of
// missing it and deleting it with the source.
func TestRebindMovesMemberPickedMeanwhileDB(t *testing.T) {
	for _, column := range []string{"season_id", "episode_id"} {
		t.Run(column, func(t *testing.T) {
			f := newSeasonPickFixture(t, 2)
			target, targetSeason, targetEpisode := f.rebindTarget(t)
			pick, want := f.season(2), targetSeason
			if column == "episode_id" {
				pick, want = f.episode(), targetEpisode
			}
			f.pickDuring(t, column, pick, func(ctx context.Context) error {
				return (&MetadataService{dbPool: f.pool}).rebindItemOnto(ctx, f.series, target, false)
			})
			f.expectPicks(t, want)
		})
	}
}

// mergeDuplicateEpisode adds a second row for the first episode and returns it
// with the change that merges the first row into it.
func (f seasonPickFixture) mergeDuplicateEpisode(t *testing.T) (into string, merge func(context.Context, *pgxpool.Pool) error) {
	t.Helper()
	into = f.series + "-e2"
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title)
		VALUES ($1, $2, $3, 1, 2, 'One')`, into, f.series, f.season(1)); err != nil {
		t.Fatal(err)
	}
	return into, func(ctx context.Context, pool *pgxpool.Pool) error {
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			return applyEpisodeMerges(ctx, tx, f.series, []episodeMerge{{From: f.episode(), Into: into}})
		})
	}
}

// An episode picked while a duplicate of it is merged within its series
// follows to the surviving row.
func TestDuplicateMergeMovesEpisodePickedMeanwhileDB(t *testing.T) {
	f := newSeasonPickFixture(t, 1)
	into, merge := f.mergeDuplicateEpisode(t)
	f.pickDuring(t, "episode_id", f.episode(), func(ctx context.Context) error { return merge(ctx, f.pool) })
	f.expectPicks(t, into)
}

// Picking a season or episode after a merge has read the selections waits for
// the merge and then answers that it isn't there, rather than reporting
// success for a pick the merge deletes, or an internal error.
func TestPickOfAMemberBeingMergedAwayIsNotFoundDB(t *testing.T) {
	t.Run("season", func(t *testing.T) {
		f := newSeasonPickFixture(t, 2)
		f.expectPickDuringMergeNotFound(t, f.season(1), "DELETE FROM media_items", f.mergeSeries(t))
	})
	t.Run("episode", func(t *testing.T) {
		f := newSeasonPickFixture(t, 2)
		f.expectPickDuringMergeNotFound(t, f.episode(), "DELETE FROM media_items", f.mergeSeries(t))
	})
	t.Run("duplicate episode", func(t *testing.T) {
		f := newSeasonPickFixture(t, 1)
		_, merge := f.mergeDuplicateEpisode(t)
		f.expectPickDuringMergeNotFound(t, f.episode(), "DELETE FROM episodes", merge)
	})
}

// mergeSeries returns the change that merges the series into another.
func (f seasonPickFixture) mergeSeries(t *testing.T) func(context.Context, *pgxpool.Pool) error {
	t.Helper()
	target, _, _ := f.rebindTarget(t)
	return func(ctx context.Context, pool *pgxpool.Pool) error {
		return (&MetadataService{dbPool: pool}).rebindItemOnto(ctx, f.series, target, false)
	}
}

// expectPickDuringMergeNotFound adds id just before merge runs deleteSQL,
// which takes id away.
func (f seasonPickFixture) expectPickDuringMergeNotFound(t *testing.T, id, deleteSQL string, merge func(context.Context, *pgxpool.Pool) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	added := make(chan error, 1)
	var mergePID uint32
	started := false
	mergePool := smallPool(t, 1, queryHook(func(sql string, _ []any) {
		if started || !strings.Contains(sql, deleteSQL) {
			return
		}
		started = true
		go func() {
			added <- catalog.NewLibraryCollectionRepository(f.pool).AddItemIfAbsent(ctx, f.manual, id, 0)
		}()
		if err := waitForBlockedBy(ctx, f.pool, mergePID, added); err != nil {
			t.Errorf("adding the member: %v", err)
			cancel()
		}
	}))
	// The pool's one connection runs the merge.
	if err := mergePool.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&mergePID); err != nil {
		t.Fatal(err)
	}
	if err := merge(ctx, mergePool); err != nil {
		t.Fatal(err)
	}
	if err := <-added; !errors.Is(err, catalog.ErrLibraryCollectionItemNotFound) {
		t.Fatalf("adding the member = %v, want ErrLibraryCollectionItemNotFound", err)
	}
}
