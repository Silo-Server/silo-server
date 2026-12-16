package metadata_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// realPathLibrary is one library's folder for the title, holding a media file,
// an NFO and a poster named after the media file (the names that need no observed root).
type realPathLibrary struct {
	id     int
	root   string
	dir    string
	poster string
}

// realPathFixture is one title held by two libraries, written through the
// service's own entry points with the real NFO provider reading real files:
// nothing stands in for the carrier of a library's artwork view, the held
// fence a scan re-apply passes down, or the stores.
type realPathFixture struct {
	t         *testing.T
	pool      *pgxpool.Pool
	items     *catalog.ItemRepository
	repo      *metadata.LocalSidecarRepository
	service   *metadata.MetadataService
	a, b      realPathLibrary
	contentID string
}

func newRealPathFixture(t *testing.T) *realPathFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	nonce := time.Now().UnixNano() % 100_000_000
	tmdb := strconv.FormatInt(600_000_000+nonce, 10)
	f := &realPathFixture{t: t, pool: pool, items: catalog.NewItemRepository(pool), contentID: "movie-tmdb-" + tmdb}
	folders := catalog.NewFolderRepository(pool)

	// B's root sorts before A's, so two posters of the same tier go to B.
	base := t.TempDir()
	var folderIDs []int
	for _, lib := range []struct {
		name, dir string
		into      *realPathLibrary
	}{{"b", "1-b", &f.b}, {"a", "2-a", &f.a}} {
		root := filepath.Join(base, lib.dir)
		dir := filepath.Join(root, "Film (2020)")
		poster := filepath.Join(dir, "Film (2020)-poster.jpg")
		writeFixtureFile(t, filepath.Join(dir, "Film (2020).mkv"), "video")
		writeFixtureFile(t, filepath.Join(dir, "Film (2020).nfo"), movieNFO("Film", "Plot", tmdbID(tmdb)))
		writeFixtureFile(t, poster, "poster-"+lib.name+"-v1")
		folder, err := folders.Create(ctx, catalog.CreateFolderInput{
			Name: "real-path-" + lib.name + "-" + strconv.FormatInt(nonce, 10), Type: "movie", Paths: []string{root},
		})
		if err != nil {
			t.Fatalf("create library %s: %v", lib.name, err)
		}
		*lib.into = realPathLibrary{id: folder.ID, root: root, dir: dir, poster: poster}
		folderIDs = append(folderIDs, folder.ID)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM metadata_image_cache_jobs WHERE target_content_id = $1`, f.contentID)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_files WHERE media_folder_id = ANY($1)`, folderIDs)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_item_libraries WHERE content_id = $1`, f.contentID)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $1`, f.contentID)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = ANY($1)`, folderIDs)
	})

	if err := f.items.Upsert(ctx, &models.MediaItem{
		ContentID: f.contentID, Type: "movie", Title: "Film", Status: "matched", TmdbID: tmdb,
		DefaultMetadataLanguage: "en",
		Studios:                 []string{}, Networks: []string{}, Countries: []string{}, Genres: []string{},
	}); err != nil {
		t.Fatalf("seed the title: %v", err)
	}
	for _, lib := range []realPathLibrary{f.a, f.b} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO media_files (content_id, media_folder_id, file_path, observed_root_path, file_size)
			VALUES ($1, $2, $3, '', 1)`, f.contentID, lib.id, filepath.Join(lib.dir, "Film (2020).mkv")); err != nil {
			t.Fatalf("seed the media file of library %d: %v", lib.id, err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, f.contentID, lib.id); err != nil {
			t.Fatalf("add the title to library %d: %v", lib.id, err)
		}
	}

	f.repo = metadata.NewLocalSidecarRepository(pool)
	metadata.SetLockWaitForTest(f.repo, 300*time.Millisecond)
	f.service = metadata.NewMetadataService(nil, nil, nil,
		f.items, catalog.NewProviderIDRepository(pool), catalog.NewEpisodeRepository(pool), catalog.NewSeasonRepository(pool),
		catalog.NewLibraryItemRepository(pool), folders, nil, scanner.NewFileRepository(pool),
		metadata.NewSkippedRootRepository(pool), nil, catalog.NewRootClaimRepository(pool))
	f.service.SetLibraryRootResolver(folders)
	f.service.SetLocalSidecarStore(f.repo)
	f.service.SetAutoCacheImages(true)
	f.service.SetImageCacheJobEnqueuer(metadata.NewImageCacheJobRepository(pool))
	for _, lib := range []realPathLibrary{f.a, f.b} {
		metadata.SetChainForTest(f.service, lib.id, nfo.NewProvider())
	}
	return f
}

func (f *realPathFixture) refresh(lib realPathLibrary) error {
	return f.service.RefreshTargetForLibrary(context.Background(), metadata.RefreshTargetItem, f.contentID, lib.id)
}

// check runs the check a scan of the library makes, from a fresh listing, and
// returns the titles it re-applied.
func (f *realPathFixture) check(lib realPathLibrary) []string {
	f.t.Helper()
	reapplied, err := f.service.CheckLocalSidecars(context.Background(), lib.id, lib.root, scanner.ReadSidecarListing([]string{lib.root, lib.dir}))
	if err != nil {
		f.t.Fatalf("CheckLocalSidecars in library %d: %v", lib.id, err)
	}
	return reapplied
}

func (f *realPathFixture) fingerprint(lib realPathLibrary) string {
	f.t.Helper()
	records, err := f.repo.Get(context.Background(), lib.id, metadata.RefreshTargetItem, []string{f.contentID})
	if err != nil {
		f.t.Fatalf("read the fingerprint of library %d: %v", lib.id, err)
	}
	return records[f.contentID].Fingerprint
}

// editPoster replaces a library's poster under the same name.
func (f *realPathFixture) editPoster(lib realPathLibrary) {
	f.t.Helper()
	writeNewerFile(f.t, lib.poster, "the replacement poster, a longer file")
}

// fileOf is the file a local image source names, without its fingerprint.
func fileOf(source string) string {
	path, _, _ := strings.Cut(strings.TrimPrefix(source, "file://"), "?v=")
	return path
}

func (f *realPathFixture) requirePoster(want realPathLibrary, why string) {
	f.t.Helper()
	item, err := f.items.GetByID(context.Background(), f.contentID)
	if err != nil {
		f.t.Fatalf("load the title: %v", err)
	}
	if got := fileOf(item.PosterSourcePath); got != want.poster {
		f.t.Fatalf("poster source = %q, want %q (%s)", got, want.poster, why)
	}
}

// observedPosterSource is the poster source, with its fingerprint, a library's
// stored observation of the title lists, "" when the library has none.
func (f *realPathFixture) observedPosterSource(lib realPathLibrary) string {
	f.t.Helper()
	rows, err := f.repo.ArtworkObservations(context.Background(), metadata.RefreshTargetItem, f.contentID)
	if err != nil {
		f.t.Fatalf("read the observations: %v", err)
	}
	for _, row := range rows {
		if row.FolderID != lib.id {
			continue
		}
		if candidates := row.Slots[metadata.ArtworkSlotPoster].Candidates; len(candidates) > 0 {
			return candidates[0].Source
		}
	}
	return ""
}

// observedPoster is the poster file a library's stored observation of the title
// lists, "" when the library has none.
func (f *realPathFixture) observedPoster(lib realPathLibrary) string {
	f.t.Helper()
	return fileOf(f.observedPosterSource(lib))
}

// baseline gives the title its first poster from B, B's observation, and A's
// first sight, which records A's fingerprint and its observation and changes
// no art.
func (f *realPathFixture) baseline() {
	f.t.Helper()
	if err := f.refresh(f.b); err != nil {
		f.t.Fatalf("refresh in library B: %v", err)
	}
	f.requirePoster(f.b, "B is the first library to offer a poster")
	if got := f.observedPoster(f.b); got != f.b.poster {
		f.t.Fatalf("B's observation lists %q, want %q", got, f.b.poster)
	}
	if reapplied := f.check(f.a); len(reapplied) != 0 || f.fingerprint(f.a) == "" {
		f.t.Fatalf("first sight in library A re-applied %v with fingerprint %q, want a recorded baseline", reapplied, f.fingerprint(f.a))
	}
	f.requirePoster(f.b, "A's first sight changes nothing")
}

// A title two libraries hold keeps the poster the better of their files owns
// when the other library's files change, whichever entry point carries the
// change: a scan's check re-applies it under the lock the check holds, a
// refresh writes it under its own.
func TestLocalArtworkRealPathDB(t *testing.T) {
	t.Run("scan check", func(t *testing.T) {
		f := newRealPathFixture(t)
		f.baseline()
		before := f.fingerprint(f.a)
		f.editPoster(f.a)

		if reapplied := f.check(f.a); len(reapplied) != 1 || reapplied[0] != f.contentID {
			t.Fatalf("check re-applied %v, want [%s]", reapplied, f.contentID)
		}
		if f.fingerprint(f.a) == before {
			t.Error("A's fingerprint did not advance past its edit")
		}
		f.requirePoster(f.b, "A's edit does not replace the poster B's files own")
		if got := f.observedPoster(f.a); got != f.a.poster {
			t.Errorf("A's observation lists %q, want its edited %q", got, f.a.poster)
		}
	})

	t.Run("refresh", func(t *testing.T) {
		f := newRealPathFixture(t)
		f.baseline()
		f.editPoster(f.a)

		if err := f.refresh(f.a); err != nil {
			t.Fatalf("refresh in library A: %v", err)
		}
		f.requirePoster(f.b, "a refresh in A does not replace the poster B's files own")
		if got := f.observedPoster(f.a); got != f.a.poster {
			t.Errorf("A's observation lists %q, want its edited %q", got, f.a.poster)
		}
	})

	t.Run("refresh with one root unmounted", realPathRefreshWithOneRootUnmounted)

	t.Run("busy title advances nothing", func(t *testing.T) {
		f := newRealPathFixture(t)
		f.baseline()
		before := f.fingerprint(f.a)
		// A's first check already stored its observation (the title joined A's
		// library without a write); the busy write must leave it as it is.
		observed := f.observedPosterSource(f.a)
		f.editPoster(f.a)

		holder := metadata.NewLocalSidecarRepository(f.pool)
		release, locked, err := holder.LockItem(context.Background(), f.contentID)
		if err != nil || !locked {
			t.Fatalf("hold the title's lock: locked=%v err=%v", locked, err)
		}
		held := true
		defer func() {
			if held {
				release()
			}
		}()

		if reapplied := f.check(f.a); len(reapplied) != 0 || f.fingerprint(f.a) != before {
			t.Errorf("check on a busy title re-applied %v, fingerprint %q -> %q, want nothing stored", reapplied, before, f.fingerprint(f.a))
		}
		if err := f.refresh(f.a); !errors.Is(err, metadata.ErrLocalSidecarBusyForTest) {
			t.Fatalf("refresh on a busy title = %v, want the busy error", err)
		}
		f.requirePoster(f.b, "a busy write stores nothing")
		if got := f.observedPosterSource(f.a); got != observed {
			t.Errorf("A's observation lists %q after a busy write, want it unchanged (%q)", got, observed)
		}

		release()
		held = false
		if reapplied := f.check(f.a); len(reapplied) != 1 || f.fingerprint(f.a) == before {
			t.Errorf("check after the release re-applied %v, fingerprint %q -> %q, want the edit applied", reapplied, before, f.fingerprint(f.a))
		}
		f.requirePoster(f.b, "the retried edit still leaves B's poster")
		if got := f.observedPosterSource(f.a); fileOf(got) != f.a.poster || got == observed {
			t.Errorf("A's observation lists %q after the retry, want its edited %q (not %q)", got, f.a.poster, observed)
		}
	})
}

// A refresh in A while one of the two roots that hold the title's files in
// A is unmounted (its mountpoint is there, empty) reads the title's NFO from
// the other root, but cannot tell that the banner beside the unmounted
// root's file is gone, so the banner stays, and so does A's observation of
// it. (With every root unmounted the NFO read fails and nothing is written.)
func realPathRefreshWithOneRootUnmounted(t *testing.T) {
	f := newRealPathFixture(t)
	ctx := context.Background()
	second := f.a.root + "-second"
	dir := filepath.Join(second, "Film (2020)")
	version := filepath.Join(dir, "Film (2020) - 4K.mkv")
	banner := filepath.Join(dir, "Film (2020) - 4K-banner.jpg")
	writeFixtureFile(t, version, "video")
	writeFixtureFile(t, banner, "banner-a")
	if _, err := catalog.NewFolderRepository(f.pool).Update(ctx, f.a.id, catalog.UpdateFolderInput{Paths: &[]string{f.a.root, second}}); err != nil {
		t.Fatalf("add a second root to library A: %v", err)
	}
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO media_files (content_id, media_folder_id, file_path, observed_root_path, file_size)
		VALUES ($1, $2, $3, '', 1)`, f.contentID, f.a.id, version); err != nil {
		t.Fatalf("seed the second version: %v", err)
	}
	f.baseline()
	if err := f.refresh(f.a); err != nil {
		t.Fatalf("refresh in library A: %v", err)
	}
	bannerSource := func() string {
		t.Helper()
		item, err := f.items.GetByID(ctx, f.contentID)
		if err != nil {
			t.Fatalf("load the title: %v", err)
		}
		return fileOf(item.BannerSourcePath)
	}
	if got := bannerSource(); got != banner {
		t.Fatalf("banner source = %q, want A's %q", got, banner)
	}

	if err := os.Rename(second, second+"-unmounted"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(second, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.refresh(f.a); err != nil {
		t.Fatalf("refresh in library A with one root unmounted: %v", err)
	}
	if got := bannerSource(); got != banner {
		t.Errorf("banner source = %q after a refresh with one of A's roots unmounted, want A's %q kept", got, banner)
	}
	rows, err := f.repo.ArtworkObservations(ctx, metadata.RefreshTargetItem, f.contentID)
	if err != nil {
		t.Fatalf("read the observations: %v", err)
	}
	found := false
	for _, row := range rows {
		if row.FolderID != f.a.id {
			continue
		}
		found = true
		if candidates := row.Slots[metadata.ArtworkSlotBanner].Candidates; len(candidates) == 0 || fileOf(candidates[0].Source) != banner {
			t.Errorf("A's observation of the banner = %+v, want A's banner still listed", row.Slots[metadata.ArtworkSlotBanner])
		}
	}
	if !found {
		t.Error("A's observation is gone, want it kept with A's banner")
	}
}
