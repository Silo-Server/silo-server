package metadata

import (
	"context"

	"os"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func localSource(path string) string {
	return "file://" + path + "?v=10-1"
}

// writeSidecars writes the named files into dir and returns dir.
func writeSidecars(t *testing.T, dir string, names ...string) string {
	t.Helper()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("img"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// A removed sidecar must leave the stored item: queue preparation keeps a
// slot's cached copy when the refresh offered nothing, so the drop has to
// survive it.
func TestMergeAndPersistDropsRemovedSidecarArtwork(t *testing.T) {
	h := newTestHarness()
	ctx := withLocalArtworkSearched(context.Background(), localArtworkItem)
	dir := writeSidecars(t, t.TempDir(), "poster.jpg", "landscape.jpg")
	stored := &models.MediaItem{
		ContentID: "movie-drop", Type: "movie", Title: "Film", Year: 2020, Status: "matched",
		DefaultMetadataLanguage: "en",
		BannerPath:              "local/movies/movie-drop/aa/banner/original.r.webp",
		BannerSourcePath:        localSource(filepath.Join(dir, "banner.jpg")), BannerThumbhash: "bt",
		ThumbPath:       "local/movies/movie-drop/bb/thumb/original.r.webp",
		ThumbSourcePath: localSource(filepath.Join(dir, "landscape.jpg")), ThumbThumbhash: "tt",
		Studios: []string{}, Networks: []string{}, Countries: []string{}, Genres: []string{},
	}
	if err := h.itemRepo.Upsert(ctx, stored); err != nil {
		t.Fatal(err)
	}
	images := []RemoteImage{
		{ProviderID: "nfo", URL: localSource(filepath.Join(dir, "poster.jpg")), Type: ImagePoster},
		{ProviderID: "nfo", URL: stored.ThumbSourcePath, Type: ImageThumb},
	}
	if _, err := h.service.mergeAndPersist(ctx, ProcessRequest{ContentID: "movie-drop", Mode: ModeScheduledRefresh, Language: "en"},
		&MetadataResult{HasMetadata: true, Title: "Film", Year: 2020, ProviderIDs: map[string]string{}}, images, nil, nil, "movie"); err != nil {
		t.Fatalf("mergeAndPersist: %v", err)
	}
	got, err := h.itemRepo.GetByID(ctx, "movie-drop")
	if err != nil {
		t.Fatal(err)
	}
	if got.BannerPath != "" || got.BannerSourcePath != "" || got.BannerThumbhash != "" {
		t.Fatalf("banner = %q/%q/%q, want dropped", got.BannerPath, got.BannerSourcePath, got.BannerThumbhash)
	}
	if got.ThumbPath != stored.ThumbPath || got.ThumbSourcePath != stored.ThumbSourcePath || got.ThumbThumbhash != "tt" {
		t.Fatalf("thumb = %q/%q/%q, want the rediscovered one kept", got.ThumbPath, got.ThumbSourcePath, got.ThumbThumbhash)
	}
}

type fakeItemBackdropUpdater struct {
	id                   int64
	source, cached, hash string
}

func (f *fakeItemBackdropUpdater) UpdateArtworkIfSourceMatches(_ context.Context, id int64, sourcePath, cachedPath, thumbhash string) (bool, error) {
	f.id, f.source, f.cached, f.hash = id, sourcePath, cachedPath, thumbhash
	return true, nil
}

// An item's backdrops share its key folder, and two sidecars can hold the same
// bytes, so each backdrop's key carries a hash of its sidecar's path. Two rows
// with identical images get different keys, and a backdrop that moves to
// another row keeps its key.
func TestProcessLocalItemBackdropKeysBySidecarPath(t *testing.T) {
	root := t.TempDir()
	first := writeLocalPoster(t, root)
	second := filepath.Join(root, "fanart-2.jpg")
	if err := os.WriteFile(second, []byte("poster-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(path, rowID string) (*fakeByteImageCacher, *fakeItemBackdropUpdater) {
		t.Helper()
		job := localArtworkJob("file://" + path)
		job.TargetType = ImageCacheTargetItemBackdrop
		job.TargetContentID = rowID
		job.ImageType = ImageCacheImageBackdrop
		jobs := &fakeImageCacheJobs{claimed: []*models.MetadataImageCacheJob{job}}
		cacher := &fakeByteImageCacher{thumbhash: "th"}
		backdrops := &fakeItemBackdropUpdater{}
		p := NewImageCacheProcessorWithTargets(jobs, cacher, nil, ImageCacheProcessorTargets{ItemBackdrops: backdrops})
		p.SetLibraryRootResolver(&fakeLibraryRootResolver{roots: []string{root}})
		stats, err := p.RunOnce(context.Background(), "w1", 10, 1)
		if err != nil {
			t.Fatal(err)
		}
		if stats.Succeeded != 1 {
			t.Fatalf("stats = %+v, failed text %q", stats, jobs.failedText)
		}
		return cacher, backdrops
	}

	cacher, backdrops := run(first, "42")
	key := cacher.bytesReq[0].KeyDiscriminator
	if len(key) != len("00000000-00000000") || key[8] != '-' {
		t.Fatalf("KeyDiscriminator = %q, want <content hash>-<path hash>", key)
	}
	want := "local/movies/movie-1/" + key + "/backdrop/original.webp"
	if backdrops.id != 42 || backdrops.cached != want || backdrops.hash != "th" {
		t.Fatalf("backdrop update = %+v, want row 42 at %q", backdrops, want)
	}

	// Same bytes in another sidecar: another key.
	other, _ := run(second, "43")
	if other.bytesReq[0].KeyDiscriminator == key || other.bytesReq[0].KeyDiscriminator[:8] != key[:8] {
		t.Fatalf("keys %q and %q, want the same content hash and different path hashes", key, other.bytesReq[0].KeyDiscriminator)
	}
	// The same sidecar on another row keeps its key.
	moved, _ := run(first, "44")
	if moved.bytesReq[0].KeyDiscriminator != key {
		t.Fatalf("moved backdrop key %q, want %q", moved.bytesReq[0].KeyDiscriminator, key)
	}
}
