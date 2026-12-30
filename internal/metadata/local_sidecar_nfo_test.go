package metadata_test

// Local sidecar change detection against the real NFO provider: an edited
// NFO or replaced artwork reaches a matched item on the next check, with no
// remote provider call, and an unchanged library costs no sidecar lookups.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// countingNFO is the real NFO provider, counting the item sidecar lookups a
// check runs.
type countingNFO struct {
	*nfo.Provider
	itemLookups atomic.Int64
}

func (c *countingNFO) ItemSidecarPaths(ctx context.Context, req metadata.MetadataRequest) metadata.LocalSidecars {
	c.itemLookups.Add(1)
	return c.Provider.ItemSidecarPaths(ctx, req)
}

// countingRemote stands in for a remote provider and counts every call.
type countingRemote struct {
	calls atomic.Int64
}

func (r *countingRemote) Slug() string { return "remote" }
func (r *countingRemote) Name() string { return "Remote" }
func (r *countingRemote) GetMetadata(context.Context, metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	r.calls.Add(1)
	return &metadata.MetadataResult{HasMetadata: true, Title: "Remote Title"}, nil
}
func (r *countingRemote) GetImages(context.Context, metadata.ImageRequest) ([]metadata.RemoteImage, error) {
	r.calls.Add(1)
	return nil, nil
}

// writeNewerFile writes contents and moves the modification time forward, so
// an edit within the filesystem's timestamp resolution still registers.
func writeNewerFile(t *testing.T, path, contents string) {
	t.Helper()
	writeFixtureFile(t, path, contents)
	next := time.Now().Add(time.Minute)
	if info, err := os.Stat(path); err == nil && !info.ModTime().Before(next) {
		next = info.ModTime().Add(time.Second)
	}
	if err := os.Chtimes(path, next, next); err != nil {
		t.Fatalf("Chtimes(%s): %v", path, err)
	}
}

func movieNFO(title, plot, ids string) string {
	return `<movie><title>` + title + `</title><plot>` + plot + `</plot><year>2020</year>` + ids + `</movie>`
}

func tmdbID(id string) string {
	return `<uniqueid type="tmdb" default="true">` + id + `</uniqueid>`
}

type movieFixture struct {
	x         *metadata.NFOSeriesHarness
	local     *countingNFO
	remote    *countingRemote
	root      string
	dir       string
	video     string
	contentID string
}

const sidecarFolderID = 10

func newMovieFixture(t *testing.T, storedTmdbID string) *movieFixture {
	t.Helper()
	return newMovieFixtureWith(t, storedTmdbID, nil)
}

// newMovieFixtureWith is newMovieFixture with the seeded item adjusted by
// seed first.
func newMovieFixtureWith(t *testing.T, storedTmdbID string, seed func(*models.MediaItem)) *movieFixture {
	t.Helper()
	root := filepath.Join(t.TempDir(), "movies")
	dir := filepath.Join(root, "Film (2020)")
	video := filepath.Join(dir, "Film (2020).mkv")
	writeFixtureFile(t, video, "video")
	writeFixtureFile(t, filepath.Join(dir, "movie.nfo"), movieNFO("Film NFO v1", "Plot v1", tmdbID("100")))
	writeFixtureFile(t, filepath.Join(dir, "poster.jpg"), "poster-v1")

	f := &movieFixture{
		x:         metadata.NewNFOSeriesHarness(),
		local:     &countingNFO{Provider: nfo.NewProvider()},
		remote:    &countingRemote{},
		root:      root,
		dir:       dir,
		video:     video,
		contentID: "movie-tmdb-" + storedTmdbID,
	}
	item := models.MediaItem{
		ContentID:               f.contentID,
		Type:                    "movie",
		Title:                   "Film NFO v1",
		Overview:                "Plot v1",
		TmdbID:                  storedTmdbID,
		DefaultMetadataLanguage: "en",
	}
	if seed != nil {
		seed(&item)
	}
	if err := f.x.SeedMatchedItem(item); err != nil {
		t.Fatalf("seed item: %v", err)
	}
	f.x.SeedSeriesFile(1, sidecarFolderID, video, dir, f.contentID)
	f.x.UseLocalSidecars(sidecarFolderID, f.local, f.remote)
	return f
}

// scan runs the check a library scan of root would, from a fresh listing.
func (f *movieFixture) scan(t *testing.T) int {
	t.Helper()
	return scanFolder(t, f.x, sidecarFolderID, f.root, f.root, f.dir)
}

func scanFolder(t *testing.T, x *metadata.NFOSeriesHarness, folderID int, scope string, dirs ...string) int {
	t.Helper()
	reapplied, err := x.Service().CheckLocalSidecars(context.Background(), folderID, scope, scanner.ReadSidecarListing(dirs))
	if err != nil {
		t.Fatalf("CheckLocalSidecars: %v", err)
	}
	return len(reapplied)
}

func (f *movieFixture) item(t *testing.T) *models.MediaItem {
	t.Helper()
	item, err := f.x.Item(f.contentID)
	if err != nil {
		t.Fatalf("load item: %v", err)
	}
	return item
}

func (f *movieFixture) fingerprint() string {
	return f.x.LocalSidecarFingerprint(sidecarFolderID, metadata.RefreshTargetItem, f.contentID)
}

func TestLocalSidecarCheck_EditAppliedByAnotherNodeIsNotAppliedAgain(t *testing.T) {
	f := newMovieFixture(t, "100")
	f.scan(t)

	writeNewerFile(t, filepath.Join(f.dir, "movie.nfo"), movieNFO("Film NFO v2", "Plot v2", tmdbID("100")))
	var other int
	f.x.BeforeNextLocalSidecarLock(func() { other = f.scan(t) })
	if n := f.scan(t); n != 0 {
		t.Fatalf("check that waited for the lock re-applied %d items, want 0", n)
	}
	if other != 1 {
		t.Fatalf("check that held the lock re-applied %d items, want 1", other)
	}
	if item := f.item(t); item.Title != "Film NFO v2" {
		t.Fatalf("title = %q, want Film NFO v2", item.Title)
	}
}

func TestLocalSidecarCheck_LockedFieldsSurviveReapply(t *testing.T) {
	f := newMovieFixture(t, "100")
	item := f.item(t)
	item.Title = "Admin Title"
	item.LockedFields = []int{int(metadata.FieldName)}
	if err := f.x.SeedMatchedItem(*item); err != nil {
		t.Fatalf("lock title: %v", err)
	}
	f.scan(t)

	writeNewerFile(t, filepath.Join(f.dir, "movie.nfo"), movieNFO("Film NFO v2", "Plot v2", tmdbID("100")))
	if n := f.scan(t); n != 1 {
		t.Fatalf("re-applied %d items, want 1", n)
	}
	item = f.item(t)
	if item.Title != "Admin Title" {
		t.Fatalf("locked title = %q, want Admin Title", item.Title)
	}
	if item.Overview != "Plot v2" {
		t.Fatalf("unlocked overview = %q, want Plot v2", item.Overview)
	}
}

func TestLocalSidecarCheck_PosterReplacedUnderTheSameNameGetsANewSource(t *testing.T) {
	f := newMovieFixture(t, "100")
	f.scan(t)
	// Apply local artwork once, so the item holds the poster's source.
	writeNewerFile(t, filepath.Join(f.dir, "movie.nfo"), movieNFO("Film NFO v2", "Plot v2", tmdbID("100")))
	f.scan(t)
	before := f.item(t).PosterSourcePath
	if !strings.HasPrefix(before, "file://"+filepath.Join(f.dir, "poster.jpg")+"?v=") {
		t.Fatalf("poster source = %q, want the local poster", before)
	}

	writeNewerFile(t, filepath.Join(f.dir, "poster.jpg"), "poster-v2, a different size")
	if n := f.scan(t); n != 1 {
		t.Fatalf("check after replacing poster.jpg re-applied %d items, want 1", n)
	}
	if after := f.item(t).PosterSourcePath; after == before || !strings.HasPrefix(after, "file://"+filepath.Join(f.dir, "poster.jpg")+"?v=") {
		t.Fatalf("poster source = %q after the replacement (was %q), want a new source for the same file", after, before)
	}
}

func TestLocalSidecarCheck_ChangedNFOIDsReanchorThroughManualRefresh(t *testing.T) {
	f := newMovieFixture(t, "100")
	f.scan(t)
	processed := f.x.RecordProcess()

	writeNewerFile(t, filepath.Join(f.dir, "movie.nfo"), movieNFO("Other Film", "Other plot", tmdbID("200")))
	if n := f.scan(t); n != 1 {
		t.Fatalf("re-applied %d items, want 1", n)
	}
	requests := processed()
	if len(requests) != 1 || requests[0].Mode != metadata.ModeManualRefresh || requests[0].ContentID != f.contentID {
		t.Fatalf("full refreshes = %#v, want one manual refresh of %s", requests, f.contentID)
	}
	if item := f.item(t); item.Title != "Film NFO v1" {
		t.Fatalf("title = %q: the local merge ran instead of only the refresh", item.Title)
	}
	if n := f.scan(t); n != 0 || len(processed()) != 1 {
		t.Fatalf("a recheck re-applied %d items and ran %d more refreshes, want none", n, len(processed())-1)
	}
}

func TestLocalSidecarCheck_IdentifyChoiceOutranksAChangedNFOID(t *testing.T) {
	f := newMovieFixture(t, "100")
	f.scan(t)
	f.x.MarkIdentityChosen(f.contentID)
	processed := f.x.RecordProcess()

	writeNewerFile(t, filepath.Join(f.dir, "movie.nfo"), movieNFO("Other Film", "Other plot", tmdbID("200")))
	if n := f.scan(t); n != 0 {
		t.Fatalf("re-applied %d items, want 0", n)
	}
	if requests := processed(); len(requests) != 0 {
		t.Fatalf("ran %d full refreshes over an Identify choice, want none", len(requests))
	}
	if item := f.item(t); item.Title != "Film NFO v1" || item.TmdbID != "100" {
		t.Fatalf("item = %q tmdb %s, want the identified one untouched", item.Title, item.TmdbID)
	}
	if n := f.scan(t); n != 0 || len(processed()) != 0 {
		t.Fatal("a recheck acted on the same conflict again")
	}
}

func TestLocalSidecarCheck_ConflictingUnchangedIDsAreNotApplied(t *testing.T) {
	// The item was identified as TMDB 300 while its NFO names 100: a plot
	// edit must not apply the other title's text, nor change the identity.
	f := newMovieFixture(t, "300")
	f.scan(t)
	processed := f.x.RecordProcess()

	writeNewerFile(t, filepath.Join(f.dir, "movie.nfo"), movieNFO("Film NFO v1", "Edited plot", tmdbID("100")))
	if n := f.scan(t); n != 0 {
		t.Fatalf("re-applied %d items, want 0", n)
	}
	if item := f.item(t); item.Overview != "Plot v1" {
		t.Fatalf("overview = %q, want the stored one", item.Overview)
	}
	if requests := processed(); len(requests) != 0 {
		t.Fatalf("ran %d full refreshes, want none", len(requests))
	}
}

func TestLocalSidecarCheck_UnreadableNFORecordsNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file permissions do not stop root from reading")
	}
	f := newMovieFixture(t, "100")
	f.scan(t)
	baseline := f.fingerprint()

	nfoPath := filepath.Join(f.dir, "movie.nfo")
	writeNewerFile(t, nfoPath, movieNFO("Film NFO v2", "Plot v2", tmdbID("100")))
	if err := os.Chmod(nfoPath, 0); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(nfoPath, 0o644) })
	if n := f.scan(t); n != 0 || f.fingerprint() != baseline {
		t.Fatalf("a check with an unreadable NFO re-applied %d items or moved its fingerprint", n)
	}

	if err := os.Chmod(nfoPath, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if n := f.scan(t); n != 1 {
		t.Fatalf("check after the NFO is readable again re-applied %d items, want 1", n)
	}
	if item := f.item(t); item.Title != "Film NFO v2" {
		t.Fatalf("title = %q, want the edited NFO's", item.Title)
	}
}

func TestLocalSidecarCheck_OfflineSecondRootRecordsNothing(t *testing.T) {
	f := newMovieFixture(t, "100")
	// A second version on another root, whose mount is offline.
	offlineDir := filepath.Join(t.TempDir(), "offline", "Film (2020)")
	f.x.SeedSeriesFile(2, sidecarFolderID, filepath.Join(offlineDir, "Film (2020) - 4K.mkv"), offlineDir, f.contentID)
	f.scan(t)
	if f.fingerprint() != "" {
		t.Fatal("an item with an offline root was recorded")
	}

	writeFixtureFile(t, filepath.Join(offlineDir, "Film (2020) - 4K.mkv"), "video")
	f.scan(t)
	baseline := f.fingerprint()
	if baseline == "" {
		t.Fatal("an item with every root back was not recorded")
	}
	if err := os.RemoveAll(filepath.Dir(offlineDir)); err != nil {
		t.Fatalf("take the root offline: %v", err)
	}
	writeNewerFile(t, filepath.Join(f.dir, "movie.nfo"), movieNFO("Film NFO v2", "Plot v2", tmdbID("100")))
	if n := f.scan(t); n != 0 || f.fingerprint() != baseline {
		t.Fatalf("an item with an offline root re-applied %d targets or moved its fingerprint", n)
	}
}

// scanSeries runs the check a full scan of the fixture's show root would.
func scanSeries(t *testing.T, x *metadata.NFOSeriesHarness, root string) int {
	t.Helper()
	return scanFolder(t, x, sidecarFolderID, root, root, filepath.Join(root, "Season 01"), filepath.Join(root, "Season 02"))
}
