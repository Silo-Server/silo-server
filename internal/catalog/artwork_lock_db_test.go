package catalog

import (
	"context"
	"fmt"
	"testing"
	"time"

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
	f.details = NewDetailService(f.items, f.episodes, f.seasons, NewPersonRepository(pool), noFileVersions{})
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, f.seriesID)
		_, _ = pool.Exec(ctx, `DELETE FROM artwork_revision_gc_candidates WHERE original_path LIKE $1`, "test-lock/"+f.seriesID+"/%")
	})

	if err := f.items.Upsert(ctx, &models.MediaItem{
		ContentID: f.seriesID, Type: "series", Title: "Show", Status: "matched",
		PosterPath: f.path("old-poster"), PosterSourcePath: "https://img.example/old-poster.jpg",
	}); err != nil {
		t.Fatal(err)
	}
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

// Picking an image locks only the slot it fills, on the row that shows it:
// the series keeps no whole-artwork lock, so its other slots, seasons and
// episodes still refresh.
func TestPublishArtworkLocksOnlyItsSlotDB(t *testing.T) {
	f := newArtworkLockFixture(t, "artwork-slot-lock")
	ctx := context.Background()
	itemLocks := func() []int { item, _, _ := f.read(t); return item.LockedFields }
	seasonLocks := func() []int { _, season, _ := f.read(t); return season.LockedFields }
	episodeLocks := func() []int { _, _, episode := f.read(t); return episode.LockedFields }
	for _, tc := range []struct {
		target, image string
		locks         func() []int
		want          int
	}{
		{"", "poster", itemLocks, 14},
		{"", "backdrop", itemLocks, 15},
		{"", "logo", itemLocks, 16},
		{artworkTargetSeason, "poster", seasonLocks, 14},
		{artworkTargetSeason, "backdrop", seasonLocks, 15},
		{artworkTargetEpisode, "still", episodeLocks, 17},
	} {
		t.Run(tc.target+"/"+tc.image, func(t *testing.T) {
			for _, table := range []string{"media_items", "seasons", "episodes"} {
				if _, err := f.pool.Exec(ctx, `UPDATE `+table+` SET locked_fields = '{}' WHERE content_id LIKE $1 || '%'`, f.seriesID); err != nil {
					t.Fatal(err)
				}
			}
			target := map[string]string{"": f.seriesID, artworkTargetSeason: f.season.ContentID, artworkTargetEpisode: f.episode.ContentID}[tc.target]
			if err := f.details.PublishArtworkSelection(ctx, ArtworkSelection{
				TargetType: tc.target, TargetContentID: target,
				ImageType: tc.image, StoredPath: f.path("slot-" + tc.target + "-" + tc.image), SourcePath: "upload://slot",
			}); err != nil {
				t.Fatal(err)
			}
			if got := tc.locks(); len(got) != 1 || got[0] != tc.want {
				t.Errorf("target locks = %v, want [%d]", got, tc.want)
			}
			if tc.target != "" {
				if got := itemLocks(); len(got) != 0 {
					t.Errorf("series locks = %v, want none", got)
				}
			}
		})
	}
}

// A refresh write that starts while a publication of the same season or
// episode is still committing waits for it, and must then see the slot lock
// the publication set on that row rather than its own older snapshot.
func TestRefreshWaitingOnAPublicationKeepsItDB(t *testing.T) {
	f := newArtworkLockFixture(t, "artwork-lock-wait")
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		sel   ArtworkSelection
		write func() error
		shown func(*models.Season, *models.Episode) string
	}{
		{
			name:  "season",
			sel:   f.seasonSelection(),
			write: func() error { return f.seasons.BulkUpsert(ctx, []*models.Season{f.season}) },
			shown: func(s *models.Season, _ *models.Episode) string { return s.PosterPath },
		},
		{
			name:  "episode",
			sel:   f.episodeSelection(),
			write: func() error { return f.episodes.BulkUpsert(ctx, f.seriesID, []*models.Episode{f.episode}) },
			shown: func(_ *models.Season, e *models.Episode) string { return e.StillPath },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The publication has written the row and its lock but not yet
			// committed.
			publication, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = publication.Rollback(ctx) }()
			if err := PublishArtworkSelectionInTx(ctx, publication, tc.sel); err != nil {
				t.Fatalf("publish: %v", err)
			}
			var publisher uint32
			if err := publication.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&publisher); err != nil {
				t.Fatal(err)
			}

			written := make(chan error, 1)
			go func() { written <- tc.write() }()
			waitForLockWaiter(t, f.pool, publisher)

			if err := publication.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-written; err != nil {
				t.Fatalf("write: %v", err)
			}
			_, season, episode := f.read(t)
			if got := tc.shown(season, episode); got != tc.sel.StoredPath {
				t.Fatalf("%s artwork = %q, want the published %q", tc.name, got, tc.sel.StoredPath)
			}
		})
	}
}

// waitForLockWaiter waits until a session waits on a lock pid holds and
// returns that session's pid.
func waitForLockWaiter(t *testing.T, pool *pgxpool.Pool, pid uint32) uint32 {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var waiter uint32
		err := pool.QueryRow(context.Background(),
			`SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)) LIMIT 1`, int32(pid)).Scan(&waiter)
		if err == nil {
			return waiter
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // polls pg_stat_activity until the lock wait is observable
	}
	t.Fatalf("no session waited on %d", pid)
	return 0
}

// A season or episode the refresh's write would insert can be created and
// published by another writer before the write reaches it. The write then
// updates a row it never locked, and must still see the images lock that
// writer committed.
func TestRefreshKeepsArtworkOnARowCreatedAndPublishedMeanwhileDB(t *testing.T) {
	f := newArtworkLockFixture(t, "artwork-lock-created")
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		create string
		write  func() error
		shown  func() (string, error)
	}{
		{
			name: "season",
			create: `INSERT INTO seasons (content_id, series_id, season_number, poster_path, poster_source_path, poster_thumbhash)
				VALUES ($1 || '-s2', $1, 2, $2, '', '')`,
			write: func() error {
				return f.seasons.BulkUpsert(ctx, []*models.Season{{SeriesID: f.seriesID, SeasonNumber: 2, PosterPath: f.path("refresh-season")}})
			},
			shown: func() (string, error) {
				s, err := f.seasons.GetBySeriesAndNumber(ctx, f.seriesID, 2)
				if err != nil {
					return "", err
				}
				return s.PosterPath, nil
			},
		},
		{
			name: "episode",
			create: `INSERT INTO episodes (content_id, series_id, season_number, episode_number, still_path, still_source_path, still_thumbhash)
				VALUES ($1 || '-s1e2', $1, 1, 2, $2, '', '')`,
			write: func() error {
				return f.episodes.BulkUpsert(ctx, f.seriesID, []*models.Episode{{SeriesID: f.seriesID, SeasonNumber: 1, EpisodeNumber: 2, StillPath: f.path("refresh-still")}})
			},
			shown: func() (string, error) {
				e, err := f.episodes.GetBySeriesAndNumber(ctx, f.seriesID, 1, 2)
				if err != nil {
					return "", err
				}
				return e.StillPath, nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.pool.Exec(ctx, `UPDATE media_items SET locked_fields = '{}' WHERE content_id = $1`, f.seriesID); err != nil {
				t.Fatal(err)
			}
			// The other writer creates the row and publishes its artwork in
			// one transaction, so the refresh's lock query cannot see the row
			// and its insert waits on it.
			other, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = other.Rollback(ctx) }()
			picked := f.path("picked-" + tc.name)
			if _, err := other.Exec(ctx, tc.create, f.seriesID, picked); err != nil {
				t.Fatal(err)
			}
			if _, err := other.Exec(ctx, `UPDATE media_items SET locked_fields = ARRAY[$2::int] WHERE content_id = $1`, f.seriesID, fieldImagesLocked); err != nil {
				t.Fatal(err)
			}
			var otherPID uint32
			if err := other.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&otherPID); err != nil {
				t.Fatal(err)
			}

			written := make(chan error, 1)
			go func() { written <- tc.write() }()
			waitForLockWaiter(t, f.pool, otherPID)
			if err := other.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-written; err != nil {
				t.Fatalf("write: %v", err)
			}
			got, err := tc.shown()
			if err != nil {
				t.Fatal(err)
			}
			if got != picked {
				t.Fatalf("%s artwork = %q, want the published %q", tc.name, got, picked)
			}
		})
	}
}

// A season upsert writes the backdrop only when marked WriteBackdrop, from
// the row as it stands: an unmarked writer keeps a backdrop that changed after
// its read, a marked one replaces or clears it, and the series' images lock
// keeps a stored backdrop while still filling an empty one.
func TestSeasonUpsertWritesTheBackdropOnlyWhenMarkedDB(t *testing.T) {
	f := newArtworkLockFixture(t, "season-backdrop-write")
	ctx := context.Background()
	stored := f.path("stored-backdrop")
	for _, upsert := range []struct {
		name string
		run  func(*models.Season) error
	}{
		{"upsert", func(s *models.Season) error { return f.seasons.Upsert(ctx, s) }},
		{"bulk upsert", func(s *models.Season) error { return f.seasons.BulkUpsert(ctx, []*models.Season{s}) }},
	} {
		for _, tc := range []struct {
			name                     string
			locked, marked, fillOnly bool
			storedBackdrop           string
			write, want              string
		}{
			{name: "unmarked keeps a backdrop set after its read", storedBackdrop: stored, write: "tvdb://read.jpg", want: stored},
			{name: "marked replaces", marked: true, storedBackdrop: stored, write: "tvdb://new.jpg", want: "tvdb://new.jpg"},
			{name: "marked clears", marked: true, storedBackdrop: stored, want: ""},
			{name: "locked keeps a stored backdrop", locked: true, marked: true, storedBackdrop: stored, want: stored},
			{name: "locked fills an empty backdrop", locked: true, marked: true, write: "tvdb://new.jpg", want: "tvdb://new.jpg"},
			{name: "fill-only keeps a backdrop set after its read", marked: true, fillOnly: true, storedBackdrop: stored, write: "tvdb://new.jpg", want: stored},
			{name: "fill-only fills an empty backdrop", marked: true, fillOnly: true, write: "tvdb://new.jpg", want: "tvdb://new.jpg"},
		} {
			t.Run(upsert.name+"/"+tc.name, func(t *testing.T) {
				locked := "{}"
				if tc.locked {
					locked = fmt.Sprintf("{%d}", fieldImagesLocked)
				}
				if _, err := f.pool.Exec(ctx, `UPDATE media_items SET locked_fields = $2::int[] WHERE content_id = $1`, f.seriesID, locked); err != nil {
					t.Fatal(err)
				}
				if _, err := f.pool.Exec(ctx, `UPDATE seasons SET backdrop_path = $2, backdrop_source_path = $2 WHERE content_id = $1`,
					f.season.ContentID, tc.storedBackdrop); err != nil {
					t.Fatal(err)
				}
				write := *f.season
				write.WriteBackdrop, write.BackdropFillOnly = tc.marked, tc.fillOnly
				write.BackdropPath, write.BackdropSourcePath = tc.write, tc.write
				if err := upsert.run(&write); err != nil {
					t.Fatal(err)
				}
				_, season, _ := f.read(t)
				if season.BackdropPath != tc.want || season.BackdropSourcePath != tc.want {
					t.Fatalf("backdrop = %q from %q, want %q", season.BackdropPath, season.BackdropSourcePath, tc.want)
				}
			})
		}
	}

	// A marked write that inserts the season sets its backdrop too.
	inserted := &models.Season{
		ContentID: f.seriesID + "-s2", SeriesID: f.seriesID, SeasonNumber: 2, WriteBackdrop: true,
		BackdropPath: "tvdb://s2.jpg", BackdropSourcePath: "tvdb://s2.jpg",
	}
	if err := f.seasons.BulkUpsert(ctx, []*models.Season{inserted}); err != nil {
		t.Fatal(err)
	}
	season, err := f.seasons.GetBySeriesAndNumber(ctx, f.seriesID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if season.BackdropPath != "tvdb://s2.jpg" {
		t.Fatalf("inserted season backdrop = %q, want the marked one", season.BackdropPath)
	}
}

// After Identify, the seasons the corrected match no longer names lose their
// backdrop unless the series has its images locked or the season its backdrop.
func TestClearSeasonBackdropsExceptDB(t *testing.T) {
	f := newArtworkLockFixture(t, "season-backdrop-clear")
	ctx := context.Background()
	if err := f.seasons.Upsert(ctx, &models.Season{ContentID: f.seriesID + "-s2", SeriesID: f.seriesID, SeasonNumber: 2}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		locked       bool
		season2Locks string
		wantClear2   bool
	}{
		{name: "unlocked clears the omitted season", season2Locks: "{}", wantClear2: true},
		{name: "locked keeps every season", locked: true, season2Locks: "{}"},
		{name: "a season's own backdrop lock keeps it", season2Locks: fmt.Sprintf("{%d}", fieldBackdropLocked)},
		{name: "a season's poster lock does not keep its backdrop", season2Locks: fmt.Sprintf("{%d}", fieldPosterLocked), wantClear2: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			locked := "{}"
			if tc.locked {
				locked = fmt.Sprintf("{%d}", fieldImagesLocked)
			}
			if _, err := f.pool.Exec(ctx, `UPDATE media_items SET locked_fields = $2::int[] WHERE content_id = $1`, f.seriesID, locked); err != nil {
				t.Fatal(err)
			}
			if _, err := f.pool.Exec(ctx, `UPDATE seasons SET locked_fields = $2::int[] WHERE series_id = $1 AND season_number = 2`, f.seriesID, tc.season2Locks); err != nil {
				t.Fatal(err)
			}
			if _, err := f.pool.Exec(ctx, `UPDATE seasons SET backdrop_path = 'tvdb://old.jpg', backdrop_source_path = 'tvdb://old.jpg' WHERE series_id = $1`, f.seriesID); err != nil {
				t.Fatal(err)
			}
			if err := f.seasons.ClearBackdropsExcept(ctx, f.seriesID, []int32{1}); err != nil {
				t.Fatal(err)
			}
			for number, wantClear := range map[int]bool{1: false, 2: tc.wantClear2} {
				season, err := f.seasons.GetBySeriesAndNumber(ctx, f.seriesID, number)
				if err != nil {
					t.Fatal(err)
				}
				if cleared := season.BackdropPath == "" && season.BackdropSourcePath == ""; cleared != wantClear {
					t.Errorf("season %d backdrop = %q, cleared %v, want cleared %v", number, season.BackdropPath, cleared, wantClear)
				}
			}
		})
	}
}
