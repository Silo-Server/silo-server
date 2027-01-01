package catalog

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// artworkLockFixture is a series with one season and one episode, each
// showing artwork, read the way a refresh reads them before it writes.
type artworkLockFixture struct {
	pool     *pgxpool.Pool
	items    *ItemRepository
	seasons  *SeasonRepository
	episodes *EpisodeRepository
	details  *DetailService
	seriesID string
	item     *models.MediaItem
	season   *models.Season
	episode  *models.Episode
}

func newArtworkLockFixture(t *testing.T, name string) *artworkLockFixture {
	t.Helper()
	ctx := context.Background()
	pool := newTestPool(t)
	f := &artworkLockFixture{
		pool:     pool,
		items:    NewItemRepository(pool),
		seasons:  NewSeasonRepository(pool),
		episodes: NewEpisodeRepository(pool),
		seriesID: fmt.Sprintf("%s-%d", name, time.Now().UnixNano()),
	}
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('series',$1) RETURNING id`, f.seriesID).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	f.details = NewDetailService(f.items, f.episodes, f.seasons, NewPersonRepository(pool), noFileVersions{})
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, f.seriesID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folder)
		_, _ = pool.Exec(ctx, `DELETE FROM artwork_revision_gc_candidates WHERE original_path LIKE $1`, "test-lock/"+f.seriesID+"/%")
	})

	if err := f.items.Upsert(ctx, &models.MediaItem{
		ContentID: f.seriesID, Type: "series", Title: "Show", Status: "matched",
		PosterPath: f.path("old-poster"), PosterSourcePath: "https://img.example/old-poster.jpg",
	}); err != nil {
		t.Fatal(err)
	}
	batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, f.seriesID, folder)
	if err := f.seasons.Upsert(ctx, &models.Season{
		ContentID: f.seriesID + "-s1", SeriesID: f.seriesID, SeasonNumber: 1, PosterPath: f.path("old-season"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.episodes.Upsert(ctx, &models.Episode{
		ContentID: f.seriesID + "-s1e1", SeriesID: f.seriesID, SeasonNumber: 1, EpisodeNumber: 1, StillPath: f.path("old-still"),
	}); err != nil {
		t.Fatal(err)
	}
	f.item, f.season, f.episode = f.read(t)
	return f
}

func (f *artworkLockFixture) path(name string) string {
	return "test-lock/" + f.seriesID + "/" + name + "/original.r.webp"
}

func (f *artworkLockFixture) read(t *testing.T) (*models.MediaItem, *models.Season, *models.Episode) {
	t.Helper()
	ctx := context.Background()
	item, err := f.items.GetByID(ctx, f.seriesID)
	if err != nil {
		t.Fatal(err)
	}
	season, err := f.seasons.GetBySeriesAndNumber(ctx, f.seriesID, 1)
	if err != nil {
		t.Fatal(err)
	}
	episode, err := f.episodes.GetBySeriesAndNumber(ctx, f.seriesID, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	return item, season, episode
}

func (f *artworkLockFixture) seasonSelection() ArtworkSelection {
	return ArtworkSelection{
		TargetType: artworkTargetSeason, TargetContentID: f.season.ContentID,
		ImageType: "poster", StoredPath: f.path("picked-season"), SourcePath: "upload://season",
	}
}

func (f *artworkLockFixture) episodeSelection() ArtworkSelection {
	return ArtworkSelection{
		TargetType: artworkTargetEpisode, TargetContentID: f.episode.ContentID,
		ImageType: "still", StoredPath: f.path("picked-still"), SourcePath: "upload://still",
	}
}

// A refresh decides what to keep from the item it read. An admin image
// published after that read and before the refresh's write locks the images,
// so the write must keep the published image instead of restoring the one it
// read, and must not queue the published image for cleanup. A locked slot
// that is still empty fills, as the refresh merge does.
func TestRefreshKeepsArtworkPublishedAfterItsReadDB(t *testing.T) {
	f := newArtworkLockFixture(t, "artwork-lock")
	ctx := context.Background()
	for _, sel := range []ArtworkSelection{
		{TargetContentID: f.seriesID, ImageType: "poster", StoredPath: f.path("picked-poster"), SourcePath: "upload://poster"},
		f.seasonSelection(),
		{
			TargetType: artworkTargetSeason, TargetContentID: f.season.ContentID,
			ImageType: "backdrop", StoredPath: f.path("picked-season-backdrop"), SourcePath: "upload://season-backdrop",
		},
		f.episodeSelection(),
	} {
		if err := f.details.PublishArtworkSelection(ctx, sel); err != nil {
			t.Fatalf("publish %s %s: %v", sel.TargetType, sel.ImageType, err)
		}
	}

	// The refresh writes what it read, plus a logo for the empty slot and a
	// provider season backdrop.
	f.item.LogoPath = f.path("new-logo")
	f.season.WriteBackdrop = true
	f.season.BackdropPath, f.season.BackdropSourcePath = "tvdb://season-backdrop.jpg", "tvdb://season-backdrop.jpg"
	for _, write := range []struct {
		name string
		run  func() error
	}{
		{"item upsert", func() error { return f.items.Upsert(ctx, f.item) }},
		{"season upsert", func() error { return f.seasons.Upsert(ctx, f.season) }},
		{"season bulk upsert", func() error { return f.seasons.BulkUpsert(ctx, []*models.Season{f.season}) }},
		{"episode upsert", func() error { return f.episodes.Upsert(ctx, f.episode) }},
		{"episode bulk upsert", func() error { return f.episodes.BulkUpsert(ctx, f.seriesID, []*models.Episode{f.episode}) }},
	} {
		if err := write.run(); err != nil {
			t.Fatalf("%s: %v", write.name, err)
		}
	}

	item, season, episode := f.read(t)
	if item.PosterPath != f.path("picked-poster") || item.PosterSourcePath != "upload://poster" {
		t.Errorf("item poster = %q from %q, want the published one", item.PosterPath, item.PosterSourcePath)
	}
	if item.LogoPath != f.path("new-logo") {
		t.Errorf("item logo = %q, want the empty locked slot filled", item.LogoPath)
	}
	if season.PosterPath != f.path("picked-season") || season.PosterSourcePath != "upload://season" {
		t.Errorf("season poster = %q from %q, want the published one", season.PosterPath, season.PosterSourcePath)
	}
	if season.BackdropPath != f.path("picked-season-backdrop") || season.BackdropSourcePath != "upload://season-backdrop" {
		t.Errorf("season backdrop = %q from %q, want the published one", season.BackdropPath, season.BackdropSourcePath)
	}
	if episode.StillPath != f.path("picked-still") || episode.StillSourcePath != "upload://still" {
		t.Errorf("episode still = %q from %q, want the published one", episode.StillPath, episode.StillSourcePath)
	}
	for _, name := range []string{"picked-poster", "picked-season", "picked-season-backdrop", "picked-still"} {
		var due bool
		if err := f.pool.QueryRow(ctx, `SELECT next_attempt_at IS NOT NULL FROM artwork_revision_gc_candidates WHERE original_path = $1`, f.path(name)).Scan(&due); err != nil {
			t.Fatalf("%s revision: %v", name, err)
		}
		if due {
			t.Errorf("%s is queued for cleanup while the catalog shows it", name)
		}
	}
}

type lockObserver interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// waitForLockWaiter returns the PID of a session blocked by pid. Read live
// locks because a transaction can cache pg_stat_activity across polls.
func waitForLockWaiter(t *testing.T, observer lockObserver, pid uint32) uint32 {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for tick := time.Tick(10 * time.Millisecond); ; {
		var waiter uint32
		err := observer.QueryRow(ctx, `SELECT pid FROM pg_locks
			WHERE NOT granted AND $1 = ANY(pg_blocking_pids(pid)) LIMIT 1`, int32(pid)).Scan(&waiter)
		if err == nil {
			return waiter
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("observing lock wait on %d: %v", pid, err)
		}
		select {
		case <-tick:
		case <-ctx.Done():
			t.Fatalf("no session waited on %d", pid)
		}
	}
}
