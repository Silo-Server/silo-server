package metadata_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

// setMember puts the title's file in a library, or takes the file and the
// membership out, as a scan that finds or loses the file would.
func (f *realPathFixture) setMember(lib realPathLibrary, member bool) {
	f.t.Helper()
	ctx := context.Background()
	if member {
		if _, err := f.pool.Exec(ctx, `
			INSERT INTO media_files (content_id, media_folder_id, file_path, observed_root_path, file_size)
			VALUES ($1, $2, $3, '', 1)`, f.contentID, lib.id, filepath.Join(lib.dir, "Film (2020).mkv")); err != nil {
			f.t.Fatalf("add the file to library %d: %v", lib.id, err)
		}
		if _, err := f.pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)
			ON CONFLICT DO NOTHING`, f.contentID, lib.id); err != nil {
			f.t.Fatalf("add the title to library %d: %v", lib.id, err)
		}
		return
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM media_files WHERE content_id = $1 AND media_folder_id = $2`, f.contentID, lib.id); err != nil {
		f.t.Fatalf("remove the file from library %d: %v", lib.id, err)
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM media_item_libraries WHERE content_id = $1 AND media_folder_id = $2`, f.contentID, lib.id); err != nil {
		f.t.Fatalf("remove the title from library %d: %v", lib.id, err)
	}
}

// newJoinFixture is a title B holds alone, with B's poster the one its NFO names
// (the lowest name tier, below A's suffix name; a generic name such as poster.jpg
// attaches only inside a single-title observed root, which the fixture's files
// do not have), that library A then gains a file of without any match: nothing
// wrote the title since.
func newJoinFixture(t *testing.T) *realPathFixture {
	t.Helper()
	f := newRealPathFixture(t)
	if err := os.Remove(f.b.poster); err != nil {
		t.Fatalf("remove B's poster: %v", err)
	}
	f.b.poster = filepath.Join(f.b.dir, "nfo-art.jpg")
	writeFixtureFile(t, f.b.poster, "poster-b-v1")
	tmdb := strings.TrimPrefix(f.contentID, "movie-tmdb-")
	writeFixtureFile(t, filepath.Join(f.b.dir, "Film (2020).nfo"),
		movieNFO("Film", "Plot", tmdbID(tmdb)+`<thumb aspect="poster">nfo-art.jpg</thumb>`))
	f.setMember(f.a, false)
	if err := f.refresh(f.b); err != nil {
		t.Fatalf("refresh in library B: %v", err)
	}
	f.requirePoster(f.b, "B alone offers the first poster")
	f.setMember(f.a, true)
	f.requirePoster(f.b, "A's file joined without a write")
	return f
}

func (f *realPathFixture) library(name string) realPathLibrary {
	if name == "a" {
		return f.a
	}
	return f.b
}

func (f *realPathFixture) observationCount(lib realPathLibrary) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM local_artwork_observations WHERE content_id = $1 AND target_type = 'item' AND media_folder_id = $2`,
		f.contentID, lib.id).Scan(&n); err != nil {
		f.t.Fatalf("count the observations of library %d: %v", lib.id, err)
	}
	return n
}

func convergeJoinWithoutMatch(t *testing.T) {
	for _, order := range [][]string{{"a", "b"}, {"b", "a"}} {
		t.Run(strings.Join(order, " then "), func(t *testing.T) {
			f := newJoinFixture(t)
			// The NFO still says "Film": a reconcile writes the art and leaves
			// the stored text as it is.
			if _, err := f.pool.Exec(context.Background(),
				`UPDATE media_items SET title = 'Edited Title', overview = 'Edited overview', last_refreshed = '2020-01-02T03:04:05Z' WHERE content_id = $1`,
				f.contentID); err != nil {
				t.Fatalf("edit the stored text: %v", err)
			}
			for _, name := range order {
				f.check(f.library(name))
			}
			f.requirePoster(f.a, "A's name ranks first, whichever library is checked first")
			item, err := f.items.GetByID(context.Background(), f.contentID)
			if err != nil {
				t.Fatalf("load the title: %v", err)
			}
			if item.Title != "Edited Title" || item.Overview != "Edited overview" {
				t.Errorf("title, overview = %q, %q; want the stored values: a reconcile writes artwork only", item.Title, item.Overview)
			}
			if item.LastRefreshed == nil || item.LastRefreshed.UTC().Format("2006-01-02T15:04:05Z") != "2020-01-02T03:04:05Z" {
				t.Errorf("last_refreshed = %v, want the stored 2020-01-02T03:04:05Z: a reconcile is not a refresh", item.LastRefreshed)
			}
			for _, lib := range []realPathLibrary{f.a, f.b} {
				if got := f.observedPoster(lib); got != lib.poster {
					t.Errorf("library %d's observation lists %q, want %q", lib.id, got, lib.poster)
				}
			}
		})
	}
}

func convergeItemLeavesLibrary(t *testing.T) {
	f := newRealPathFixture(t)
	f.baseline()
	f.setMember(f.b, false)
	f.check(f.a)
	f.requirePoster(f.a, "B left, so its poster has no owner")
	if f.observationCount(f.b) != 0 || f.observationCount(f.a) != 0 {
		t.Errorf("observations remain for a title one library holds: A %d, B %d", f.observationCount(f.a), f.observationCount(f.b))
	}
}

func convergeLibraryDeleted(t *testing.T) {
	f := newJoinFixture(t)
	f.check(f.a)
	f.check(f.b)
	f.requirePoster(f.a, "both libraries were checked")
	if err := catalog.NewFolderRepository(f.pool).Delete(context.Background(), f.a.id); err != nil {
		t.Fatalf("delete library A: %v", err)
	}
	if f.observationCount(f.a) != 1 {
		t.Fatalf("A's observation count after its library was deleted = %d, want 1 (no foreign key)", f.observationCount(f.a))
	}
	f.check(f.b)
	f.requirePoster(f.b, "A is gone: B's poster stands")
	if f.observationCount(f.a) != 0 {
		t.Error("A's observation remains after B's check")
	}
}

func convergeCrashBeforeCommit(t *testing.T) {
	f := newJoinFixture(t)
	restore := metadata.SetArtworkCommitHookForTest(func(string) error { return errors.New("the node stopped before the commit") })
	f.check(f.a)
	restore()
	if got := f.observationCount(f.a); got != 0 {
		t.Fatalf("A's observation count after a failed commit = %d, want 0 (the predicate stays true)", got)
	}
	f.check(f.a)
	if got := f.observedPoster(f.a); got != f.a.poster {
		t.Errorf("A's observation after the next check lists %q, want %q", got, f.a.poster)
	}
}

// giveAArt makes library A the owner of the first season's stored poster and of
// its episode's still; B, which holds the episode too, has no observation of
// either.
func (f *seriesFixture) giveAArt(ctx context.Context) {
	f.t.Helper()
	// A owns the stored art; B, which holds the season's episode too, has no
	// observation of it.
	if err := f.seasons.Upsert(ctx, &models.Season{
		ContentID: f.seasonID(1), SeriesID: f.series, SeasonNumber: 1, Title: "Season 1", DefaultMetadataLanguage: "en",
		MetadataSource: "provider", PosterPath: cachedChildPath(f.seasonID(1), "poster"), PosterSourcePath: "file://" + f.a.poster(1),
	}); err != nil {
		f.t.Fatalf("give A the season's poster: %v", err)
	}
	if err := f.episodes.Upsert(ctx, &models.Episode{
		ContentID: f.episodeID(1), SeriesID: f.series, SeasonID: f.seasonID(1), SeasonNumber: 1, EpisodeNumber: 1,
		Title: "Edited Pilot", DefaultMetadataLanguage: "en", MetadataSource: "provider",
		StillPath: cachedChildPath(f.episodeID(1), "still"), StillSourcePath: "file://" + f.a.still(1),
	}); err != nil {
		f.t.Fatalf("give A the episode's still: %v", err)
	}
}

func convergeSeasonNewInB(t *testing.T) {
	f := newSharedShowFixture(t, 1)
	ctx := context.Background()
	f.giveAArt(ctx)
	f.mustCheck(f.b)
	if got := f.posterSource(1); got != f.a.poster(1) {
		t.Fatalf("season poster = %q after B's check, want A's %q kept: A is unknown", got, f.a.poster(1))
	}
	f.mustCheck(f.a)
	if got := f.posterSource(1); got != f.b.poster(1) {
		t.Errorf("season poster = %q after both checks, want B's %q, which ranks first", got, f.b.poster(1))
	}
	if got := f.stillSource(1); got != f.b.still(1) {
		t.Errorf("episode still = %q after both checks, want B's %q, which ranks first", got, f.b.still(1))
	}
	// The episode's NFO says "Pilot": a reconcile writes the still and
	// leaves the stored title as it is.
	episode, err := f.episodes.GetByID(ctx, f.episodeID(1))
	if err != nil {
		t.Fatalf("load the episode: %v", err)
	}
	if episode.Title != "Edited Pilot" {
		t.Errorf("episode title = %q, want the stored %q: a reconcile writes artwork only", episode.Title, "Edited Pilot")
	}
}

// A title with a file under a root the node cannot reach is not reconciled: the
// files on that root would read as gone, and the art they supply would be
// dropped. The root is recorded as the files' observed root and does not exist
// until it is back.
func convergeUnreachableItemSkipped(t *testing.T) {
	f := newJoinFixture(t)
	setObservedRoot := func(root string) {
		if _, err := f.pool.Exec(context.Background(),
			`UPDATE media_files SET observed_root_path = $1 WHERE content_id = $2 AND media_folder_id = $3`, root, f.contentID, f.a.id); err != nil {
			t.Fatalf("set A's observed root: %v", err)
		}
	}
	setObservedRoot(filepath.Join(f.a.root, "offline-root"))
	f.check(f.a)
	f.requirePoster(f.b, "A's root cannot be reached, so its view is not read")
	if got := f.observationCount(f.a); got != 0 {
		t.Errorf("A's observations = %d while its root is offline, want 0", got)
	}
	setObservedRoot("")
	f.check(f.a)
	f.check(f.b)
	f.requirePoster(f.a, "A's root is back: the target converges")
}

// The same for the seasons and episodes of a series.
func convergeUnreachableChildrenSkipped(t *testing.T) {
	f := newSharedShowFixture(t, 1)
	f.giveAArt(context.Background())
	f.mustCheck(f.b) // B records its view; A, unknown, keeps the art it owns
	setObservedRoot := func(root string) {
		if _, err := f.pool.Exec(context.Background(),
			`UPDATE media_files SET observed_root_path = $1 WHERE content_id = $2 AND media_folder_id = $3`, root, f.series, f.a.id); err != nil {
			t.Fatalf("set A's observed root: %v", err)
		}
	}
	setObservedRoot(filepath.Join(f.a.root, "offline-root"))
	f.mustCheck(f.a)
	if got := f.posterSource(1); got != f.a.poster(1) {
		t.Errorf("season poster = %q while its root is offline, want A's %q kept", got, f.a.poster(1))
	}
	if got := f.observedOrigin(metadata.RefreshTargetSeason, f.seasonID(1), f.a, "poster"); got != "" {
		t.Errorf("A's observation of the season = %q while its root is offline, want none", got)
	}
	setObservedRoot(f.a.dir)
	f.mustCheck(f.a)
	if got := f.posterSource(1); got != f.b.poster(1) {
		t.Errorf("season poster = %q once A's root is back, want B's %q, which ranks first", got, f.b.poster(1))
	}
}

// The title is written, then its children fail: the next check writes them.
func convergeFailureAfterItemBeforeChildren(t *testing.T) {
	f := newSharedShowFixture(t, 1)
	fired := 0
	restore := metadata.SetArtworkCommitHookForTest(func(targetType string) error {
		if targetType == metadata.RefreshTargetItem {
			return nil
		}
		fired++
		return errors.New("the children's commit failed")
	})
	err := f.refresh(metadata.RefreshTargetItem, f.series, f.a)
	restore()
	if err == nil {
		t.Error("the refresh returned nil after the children's commit failed, want the failure")
	}
	if fired == 0 {
		t.Fatal("the refresh never reached the children's commit")
	}
	var itemRows int
	if err := f.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM local_artwork_observations WHERE content_id = $1 AND target_type = 'item' AND media_folder_id = $2`,
		f.series, f.a.id).Scan(&itemRows); err != nil || itemRows != 1 {
		t.Fatalf("A's observation of the show = %d (%v), want 1: the show was written", itemRows, err)
	}
	if got := f.observedOrigin(metadata.RefreshTargetSeason, f.seasonID(1), f.a, "poster"); got != "" {
		t.Fatalf("A's observation of the season = %q after a failed commit, want none", got)
	}
	f.mustCheck(f.a)
	if got := f.observedOrigin(metadata.RefreshTargetSeason, f.seasonID(1), f.a, "poster"); got != f.a.poster(1) {
		t.Errorf("A's observation of the season after the next check lists %q, want %q", got, f.a.poster(1))
	}
}

// When every library reports a slot gone, the poster keeps its art and an
// item-only slot that holds a local file clears.
func primaryKeepsItemOnlyClears(t *testing.T) {
	f := newRealPathFixture(t)
	banner := filepath.Join(f.a.dir, "Film (2020)-banner.jpg")
	writeFixtureFile(t, banner, "banner-a")
	f.baseline()
	// A's first sight recorded a baseline and wrote nothing; A's own write
	// brings its banner in, since only A offers one.
	if err := f.refresh(f.a); err != nil {
		t.Fatalf("refresh in library A: %v", err)
	}
	item, err := f.items.GetByID(context.Background(), f.contentID)
	if err != nil || fileOf(item.BannerSourcePath) != banner {
		t.Fatalf("banner source = %q (%v), want A's %q: only A offers one", fileOf(item.BannerSourcePath), err, banner)
	}
	for _, path := range []string{banner, f.a.poster, f.b.poster} {
		if err := os.Remove(path); err != nil {
			t.Fatalf("remove %s: %v", path, err)
		}
	}
	f.check(f.a)
	f.check(f.b)
	item, err = f.items.GetByID(context.Background(), f.contentID)
	if err != nil {
		t.Fatalf("load the title: %v", err)
	}
	if item.BannerSourcePath != "" {
		t.Errorf("banner source = %q, want it cleared: no library offers one", item.BannerSourcePath)
	}
	if got := fileOf(item.PosterSourcePath); got != f.b.poster {
		t.Errorf("poster source = %q, want the art kept (%q): the poster is a primary slot", got, f.b.poster)
	}
}

// A title whose libraries' observations are out of date converges on the scan
// checks of the libraries that mount their files, with no match and no edit.
func TestLocalArtworkConvergeDB(t *testing.T) {
	t.Run("converge_join_without_match", convergeJoinWithoutMatch)
	t.Run("converge_item_leaves_library", convergeItemLeavesLibrary)
	t.Run("converge_library_deleted", convergeLibraryDeleted)
	t.Run("converge_crash_before_commit", convergeCrashBeforeCommit)
	t.Run("converge_season_new_in_b", convergeSeasonNewInB)
	t.Run("converge_failure_after_item_before_children", convergeFailureAfterItemBeforeChildren)
	t.Run("converge_unreachable_item_skipped", convergeUnreachableItemSkipped)
	t.Run("converge_unreachable_children_skipped", convergeUnreachableChildrenSkipped)
	t.Run("primary_keeps_item_only_clears", primaryKeepsItemOnlyClears)
}
