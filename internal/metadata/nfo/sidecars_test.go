package nfo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

func TestItemSidecarPathsReturnsTheAppliedFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Film (2020)")
	video := filepath.Join(dir, "Film (2020).mkv")
	writeFile(t, video, "video")
	// An explicit reference cannot make a hidden image a sidecar.
	writeFile(t, filepath.Join(dir, "movie.nfo"), `<movie><title>Film</title><thumb aspect="clearlogo">.logo.png</thumb></movie>`)
	writeFile(t, filepath.Join(dir, ".logo.png"), "hidden")
	// A tvshow.nfo beside a movie is not applied, so it is not reported.
	writeFile(t, filepath.Join(dir, "tvshow.nfo"), `<tvshow><title>Show</title></tvshow>`)
	writeFile(t, filepath.Join(dir, "poster.jpg"), "poster")
	writeFile(t, filepath.Join(dir, "Film (2020)-fanart.jpg"), "fanart")
	writeFile(t, filepath.Join(dir, "notes.txt"), "not a sidecar")

	req := metadata.MetadataRequest{
		ContentType:               typeMovie,
		FilePath:                  video,
		RepresentativeFilePath:    video,
		AllGroupFilePaths:         []string{video},
		PrimarySidecarSearchPaths: []string{dir},
	}
	got := NewProvider().ItemSidecarPaths(context.Background(), req)
	if got.MetadataErr != nil {
		t.Fatalf("ItemSidecarPaths: %v", got.MetadataErr)
	}
	slices.Sort(got.Artwork)
	if want := []string{filepath.Join(dir, "movie.nfo")}; !slices.Equal(got.Metadata, want) {
		t.Fatalf("metadata sidecars = %v, want %v", got.Metadata, want)
	}
	if want := []string{filepath.Join(dir, "Film (2020)-fanart.jpg"), filepath.Join(dir, "poster.jpg")}; !slices.Equal(got.Artwork, want) {
		t.Fatalf("artwork sidecars = %v, want %v", got.Artwork, want)
	}

	// <basename>.nfo comes first; while it cannot be read, movie.nfo applies,
	// as it does for GetMetadata.
	writeFile(t, filepath.Join(dir, "Film (2020).nfo"), `<movie><title>Other</title></movie>`)
	denyReads(t, filepath.Join(dir, "Film (2020).nfo"))
	if got := NewProvider().ItemSidecarPaths(context.Background(), req); got.MetadataErr != nil || !slices.Equal(got.Metadata, []string{filepath.Join(dir, "movie.nfo")}) {
		t.Fatalf("ItemSidecarPaths beside an unreadable <basename>.nfo = %+v; want movie.nfo", got)
	}
	if err := os.Chmod(filepath.Join(dir, "Film (2020).nfo"), 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if got := NewProvider().ItemSidecarPaths(context.Background(), req); got.MetadataErr != nil || !slices.Equal(got.Metadata, []string{filepath.Join(dir, "Film (2020).nfo")}) {
		t.Fatalf("ItemSidecarPaths with a readable <basename>.nfo = %+v; want it", got)
	}

	// With no NFO left that can be read, the read error is reported rather
	// than a removed file, and the artwork is still listed.
	if err := os.Remove(filepath.Join(dir, "Film (2020).nfo")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	denyReads(t, filepath.Join(dir, "movie.nfo"))
	got = NewProvider().ItemSidecarPaths(context.Background(), req)
	if !errors.Is(got.MetadataErr, metadata.ErrLocalMetadataUnavailable) {
		t.Fatalf("ItemSidecarPaths with an unreadable NFO = %+v, want ErrLocalMetadataUnavailable", got)
	}
	if len(got.Artwork) != 2 {
		t.Fatalf("artwork beside an unreadable NFO = %v, want both images", got.Artwork)
	}
}

// denyReads makes path unreadable for the rest of the test.
func denyReads(t *testing.T, path string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("file permissions do not stop root from reading")
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
}

// A scan lists the sidecars this package reads; an extension it reads but a
// scan does not list would never trigger change detection.
func TestSidecarExtensionsCoverNFOReads(t *testing.T) {
	for _, ext := range append([]string{".nfo"}, localArtworkExtensions...) {
		if !scanner.IsLocalMetadataSidecar("file" + ext) {
			t.Errorf("scanner does not list %s sidecars", ext)
		}
	}
}

// artworkImageRequest is the image request of a movie whose files sit in dir
// (one file per name) with dir as the only folder searched, or searchDirs.
func artworkImageRequest(dir string, files []string, searchDirs ...string) metadata.ImageRequest {
	paths := make([]string, 0, len(files))
	for _, file := range files {
		paths = append(paths, filepath.Join(dir, file))
	}
	if len(searchDirs) == 0 {
		searchDirs = []string{dir}
	}
	return metadata.ImageRequest{
		ContentType:               typeMovie,
		RepresentativeFilePath:    paths[0],
		AllGroupFilePaths:         paths,
		PrimarySidecarSearchPaths: searchDirs,
	}
}

// artworkViewCandidate returns the one candidate a view holds for the slot.
func artworkViewCandidate(t *testing.T, view metadata.LocalArtworkView, slot metadata.ArtworkSlot) metadata.LocalArtworkCandidate {
	t.Helper()
	got := view[slot]
	if len(got.Candidates) != 1 {
		t.Fatalf("%s candidates = %+v, want one", slot, got.Candidates)
	}
	return got.Candidates[0]
}

// assertFirstCandidateIsGetImages checks that the view's first candidate per
// slot is the image GetImages returns for the same request.
func assertFirstCandidateIsGetImages(t *testing.T, provider *Provider, req metadata.ImageRequest) {
	t.Helper()
	ctx := context.Background()
	images, err := provider.GetImages(ctx, req)
	if err != nil {
		t.Fatalf("GetImages: %v", err)
	}
	view := provider.ItemArtworkView(ctx, req)
	first := make(map[metadata.ArtworkSlot]string)
	for _, image := range images {
		if slot := artworkSlotOfType(image.Type); first[slot] == "" {
			first[slot] = image.URL
		}
	}
	for slot, want := range first {
		got := view[slot].Candidates
		if len(got) == 0 || got[0].Source != want {
			t.Errorf("%s: view candidates = %+v, GetImages = %q", slot, got, want)
		}
	}
	for slot, got := range view {
		if first[slot] == "" && len(got.Candidates) != 0 {
			t.Errorf("%s: view has candidates %+v but GetImages returned none", slot, got.Candidates)
		}
	}
}

// writeVersionedFilms writes one film with one version and a basename poster,
// and one with three versions and poster.jpg, and returns their requests.
func writeVersionedFilms(t *testing.T, root string) (oneDir string, oneReq, threeReq metadata.ImageRequest) {
	t.Helper()
	oneDir = filepath.Join(root, "a", "M (2020)")
	writeFile(t, filepath.Join(oneDir, "M (2020).mkv"), "video")
	writeFile(t, filepath.Join(oneDir, "M (2020)-poster.jpg"), "poster")
	threeDir := filepath.Join(root, "b", "M")
	versions := []string{"M - 1080p.mkv", "M - 720p.mkv", "M - 4K.mkv"}
	for _, version := range versions {
		writeFile(t, filepath.Join(threeDir, version), "video")
	}
	writeFile(t, filepath.Join(threeDir, "poster.jpg"), "poster")
	return oneDir, artworkImageRequest(oneDir, []string{"M (2020).mkv"}), artworkImageRequest(threeDir, versions)
}

func artworkViewTierIgnoresFileCount(t *testing.T, provider *Provider, root string) {
	ctx := context.Background()
	oneDir, oneReq, threeReq := writeVersionedFilms(t, root)
	one := artworkViewCandidate(t, provider.ItemArtworkView(ctx, oneReq), metadata.ArtworkSlotPoster)
	three := artworkViewCandidate(t, provider.ItemArtworkView(ctx, threeReq), metadata.ArtworkSlotPoster)
	if one.Tier != 0 || three.Tier != 1 {
		t.Fatalf("tiers = %d (basename poster, one version) and %d (poster.jpg, three versions), want 0 and 1", one.Tier, three.Tier)
	}
	if want := filepath.Join(oneDir, "M (2020)-poster.jpg"); one.Origin != want {
		t.Errorf("origin = %q, want %q", one.Origin, want)
	}
	assertFirstCandidateIsGetImages(t, provider, oneReq)
	assertFirstCandidateIsGetImages(t, provider, threeReq)
}

func artworkViewUnreadableFolder(t *testing.T, provider *Provider, root string) {
	skipIfPermissionsIgnored(t)
	dir := filepath.Join(root, "d", "Film")
	writeFile(t, filepath.Join(dir, "Film.mkv"), "video")
	// Every slot but the poster has a basename sidecar beside the video, so
	// its walk ends there; the poster and backdrop walks go on to the
	// unreadable folder, where an Lstat fails with EACCES.
	for _, name := range []string{"Film-logo.png", "Film-banner.jpg", "Film-landscape.jpg", "Film-clearart.png", "Film-disc.png"} {
		writeFile(t, filepath.Join(dir, name), "art")
	}
	locked := filepath.Join(root, "d", "locked")
	writeFile(t, filepath.Join(locked, "poster.jpg"), "poster")
	setMode(t, locked, 0)
	view := provider.ItemArtworkView(context.Background(), artworkImageRequest(dir, []string{"Film.mkv"}, locked))
	for _, slot := range []metadata.ArtworkSlot{metadata.ArtworkSlotPoster, metadata.ArtworkSlotBackdrop} {
		if got := view[slot]; got.Known || len(got.Candidates) != 0 {
			t.Errorf("%s = %+v, want unknown with no candidate", slot, got)
		}
	}
	for _, slot := range []metadata.ArtworkSlot{
		metadata.ArtworkSlotLogo, metadata.ArtworkSlotBanner, metadata.ArtworkSlotThumb,
		metadata.ArtworkSlotClearArt, metadata.ArtworkSlotDisc,
	} {
		if got := view[slot]; !got.Known || len(got.Candidates) != 1 {
			t.Errorf("%s = %+v, want known with one candidate", slot, got)
		}
	}
}

func artworkViewUnreadableNFO(t *testing.T, provider *Provider, root string) {
	skipIfPermissionsIgnored(t)
	dir := filepath.Join(root, "f", "Film (2020)")
	writeFile(t, filepath.Join(dir, "Film (2020).mkv"), "video")
	writeFile(t, filepath.Join(dir, "Film (2020).nfo"),
		`<movie><title>Film</title><thumb aspect="poster">https://image.example/poster.jpg</thumb></movie>`)
	writeFile(t, filepath.Join(dir, "Film (2020)-logo.png"), "logo")
	setMode(t, filepath.Join(dir, "Film (2020).nfo"), 0)
	view := provider.ItemArtworkView(context.Background(), artworkImageRequest(dir, []string{"Film (2020).mkv"}))
	for _, slot := range []metadata.ArtworkSlot{metadata.ArtworkSlotPoster, metadata.ArtworkSlotBackdrop} {
		if got := view[slot]; got.Known {
			t.Errorf("%s = %+v, want unknown", slot, got)
		}
	}
	if got := view[metadata.ArtworkSlotLogo]; !got.Known || len(got.Candidates) != 1 {
		t.Errorf("logo = %+v, want known with the sidecar", got)
	}
	if got := view[metadata.ArtworkSlotBanner]; !got.Known {
		t.Errorf("banner = %+v, want known: the NFO names no banner slot", got)
	}
}

// An unmounted share leaves the item's folder missing under the mountpoint, or
// the mountpoint empty when the item sits in it. Neither says the item lost
// its art, so no slot is known, for a movie or a series.
func artworkViewUnmountedShare(t *testing.T, provider *Provider, root string) {
	mountpoint := filepath.Join(root, "l", "mnt")
	if err := os.MkdirAll(mountpoint, 0o755); err != nil {
		t.Fatal(err)
	}
	series := metadata.ImageRequest{
		ContentType:               typeSeries,
		RepresentativeFilePath:    filepath.Join(mountpoint, "Show", "Season 1", "Show S01E01.mkv"),
		PrimarySidecarSearchPaths: []string{filepath.Join(mountpoint, "Show")},
	}
	for name, req := range map[string]metadata.ImageRequest{
		"movie folder missing":  artworkImageRequest(filepath.Join(mountpoint, "Film"), []string{"Film.mkv"}),
		"mountpoint empty":      artworkImageRequest(mountpoint, []string{"Film.mkv"}),
		"series folder missing": series,
	} {
		if view := provider.ItemArtworkView(context.Background(), req); len(view) != 0 {
			t.Errorf("%s: view = %+v, want no slot", name, view)
		}
	}
}

func artworkViewEmptyFolder(t *testing.T, provider *Provider, root string) {
	dir := filepath.Join(root, "g", "Film")
	writeFile(t, filepath.Join(dir, "Film.mkv"), "video")
	view := provider.ItemArtworkView(context.Background(), artworkImageRequest(dir, []string{"Film.mkv"}))
	for _, slot := range []metadata.ArtworkSlot{
		metadata.ArtworkSlotPoster, metadata.ArtworkSlotBackdrop, metadata.ArtworkSlotLogo, metadata.ArtworkSlotBanner,
		metadata.ArtworkSlotThumb, metadata.ArtworkSlotClearArt, metadata.ArtworkSlotDisc,
	} {
		if got, ok := view[slot]; !ok || !got.Known || len(got.Candidates) != 0 {
			t.Errorf("%s = %+v (present %v), want known and empty", slot, got, ok)
		}
	}
}

// A view reports the name tier and origin of each slot's art, and whether the
// walk could tell that a slot is empty.
func TestArtworkViewTierAndAuthority(t *testing.T) {
	provider := NewProvider()
	root := t.TempDir()
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *Provider, string)
	}{
		{"tier ignores the file count", artworkViewTierIgnoresFileCount},
		{"an unreadable folder leaves the slots that reach it unknown", artworkViewUnreadableFolder},
		{"an unreadable NFO leaves the slots it could name unknown", artworkViewUnreadableNFO},
		{"an unmounted share leaves every slot unknown", artworkViewUnmountedShare},
		{"an empty folder is known to hold nothing", artworkViewEmptyFolder},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, provider, root) })
	}
}
