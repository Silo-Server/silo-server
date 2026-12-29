package metadata

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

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

// Picking a season or episode after its series' merge has read the selections
// waits for the merge and then answers that it isn't there, rather than
// reporting success for a pick the merge deletes, or an internal error.
func TestPickOfAMemberBeingMergedAwayIsNotFoundDB(t *testing.T) {
	t.Run("season", func(t *testing.T) {
		f := newSeasonPickFixture(t, 2)
		f.expectPickDuringMergeNotFound(t, f.season(1))
	})
	t.Run("episode", func(t *testing.T) {
		f := newSeasonPickFixture(t, 2)
		f.expectPickDuringMergeNotFound(t, f.episode())
	})
}

// expectPickDuringMergeNotFound adds id just before the merge deletes its
// series.
func (f seasonPickFixture) expectPickDuringMergeNotFound(t *testing.T, id string) {
	t.Helper()
	target, _, _ := f.rebindTarget(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	added := make(chan error, 1)
	var rebindPID uint32
	started := false
	rebindPool := smallPool(t, 1, queryHook(func(sql string, _ []any) {
		if started || !strings.Contains(sql, "DELETE FROM media_items") {
			return
		}
		started = true
		go func() {
			added <- catalog.NewLibraryCollectionRepository(f.pool).AddItemIfAbsent(ctx, f.manual, id, 0)
		}()
		if err := waitForBlockedBy(ctx, f.pool, rebindPID, added); err != nil {
			t.Errorf("adding the member: %v", err)
			cancel()
		}
	}))
	// The pool's one connection runs the rebind.
	if err := rebindPool.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&rebindPID); err != nil {
		t.Fatal(err)
	}
	if err := (&MetadataService{dbPool: rebindPool}).rebindItemOnto(ctx, f.series, target, false); err != nil {
		t.Fatal(err)
	}
	if err := <-added; !errors.Is(err, catalog.ErrLibraryCollectionItemNotFound) {
		t.Fatalf("adding the member = %v, want ErrLibraryCollectionItemNotFound", err)
	}
}
