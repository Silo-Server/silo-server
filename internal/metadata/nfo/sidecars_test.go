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

func TestSeasonAndEpisodeSidecarPathsReturnTheAppliedFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Show")
	season := filepath.Join(root, "Season 01")
	e1 := filepath.Join(season, "Show S01E01.mkv")
	e2 := filepath.Join(season, "Show S01E02.mkv")
	writeFile(t, e1, "video")
	writeFile(t, e2, "video")
	writeFile(t, filepath.Join(season, "season.nfo"), `<season><title>One</title></season>`)
	writeFile(t, filepath.Join(root, "season01-poster.jpg"), "poster")
	writeFile(t, filepath.Join(season, "Show S01E01.nfo"), `<episodedetails><title>Pilot</title></episodedetails>`)
	writeFile(t, filepath.Join(season, "Show S01E01-thumb.jpg"), "thumb")
	provider := NewProvider()
	ctx := context.Background()

	seasonReq := metadata.SeasonsRequest{
		ContentType:          typeSeries,
		SeriesRootPaths:      []string{root},
		SeasonDirectoryPaths: map[int][]string{1: {season}, 2: {filepath.Join(root, "Season 02")}},
	}
	seasons := provider.SeasonSidecarPaths(ctx, seasonReq)
	if got, want := seasons[1], (metadata.LocalSidecars{Metadata: []string{filepath.Join(season, "season.nfo")}, Artwork: []string{filepath.Join(root, "season01-poster.jpg")}}); !slices.Equal(got.Metadata, want.Metadata) || !slices.Equal(got.Artwork, want.Artwork) || got.MetadataErr != nil {
		t.Fatalf("season 1 sidecars = %+v, want %+v", got, want)
	}
	if got, ok := seasons[2]; !ok || len(got.Metadata)+len(got.Artwork) != 0 {
		t.Fatalf("season 2 sidecars = %+v (present %v), want an empty entry", got, ok)
	}

	episodeReq := metadata.EpisodesRequest{
		SeasonNumber:     1,
		SeriesRootPaths:  []string{root},
		EpisodeFilePaths: map[int][]string{1: {e1}, 2: {e2}},
	}
	episodes := provider.EpisodeSidecarPaths(ctx, episodeReq)
	if got := episodes[1]; !slices.Equal(got.Metadata, []string{filepath.Join(season, "Show S01E01.nfo")}) || !slices.Equal(got.Artwork, []string{filepath.Join(season, "Show S01E01-thumb.jpg")}) || got.MetadataErr != nil {
		t.Fatalf("episode 1 sidecars = %+v", got)
	}
	if got, ok := episodes[2]; !ok || len(got.Metadata)+len(got.Artwork) != 0 {
		t.Fatalf("episode 2 sidecars = %+v (present %v), want an empty entry", got, ok)
	}

	denyReads(t, filepath.Join(season, "season.nfo"))
	if got := provider.SeasonSidecarPaths(ctx, seasonReq)[1]; !errors.Is(got.MetadataErr, metadata.ErrLocalMetadataUnavailable) {
		t.Fatalf("SeasonSidecarPaths with an unreadable season.nfo = %+v, want ErrLocalMetadataUnavailable", got)
	}
	denyReads(t, filepath.Join(season, "Show S01E01.nfo"))
	if got := provider.EpisodeSidecarPaths(ctx, episodeReq)[1]; !errors.Is(got.MetadataErr, metadata.ErrLocalMetadataUnavailable) {
		t.Fatalf("EpisodeSidecarPaths with an unreadable episode NFO = %+v, want ErrLocalMetadataUnavailable", got)
	}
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

func TestArtworkFile(t *testing.T) {
	for _, tc := range []struct {
		source, want string
		ok           bool
	}{
		{"/media/Film/poster.jpg", "/media/Film/poster.jpg", true},
		{"file:///media/Film/poster.jpg", "/media/Film/poster.jpg", true},
		{"file:///media/Film/poster.jpg?v=48213-1712345678", "/media/Film/poster.jpg", true},
		{"file:///media/Film/poster.jpg?v=48213--1", "/media/Film/poster.jpg", true},
		{"file:///media/Why?v=1/poster.jpg", "/media/Why?v=1/poster.jpg", true},
		{"https://image.example/poster.jpg", "", false},
		{"", "", false},
	} {
		got, ok := artworkFile(tc.source)
		if got != tc.want || ok != tc.ok {
			t.Errorf("artworkFile(%q) = %q, %v; want %q, %v", tc.source, got, ok, tc.want, tc.ok)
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

func artworkViewSameTierDiffersByOrigin(t *testing.T, provider *Provider, root string) {
	ctx := context.Background()
	_, _, threeReq := writeVersionedFilms(t, root)
	otherDir := filepath.Join(root, "c", "M")
	writeFile(t, filepath.Join(otherDir, "M.mkv"), "video")
	writeFile(t, filepath.Join(otherDir, "poster.jpg"), "poster")
	otherReq := artworkImageRequest(otherDir, []string{"M.mkv"})
	first := artworkViewCandidate(t, provider.ItemArtworkView(ctx, threeReq), metadata.ArtworkSlotPoster)
	second := artworkViewCandidate(t, provider.ItemArtworkView(ctx, otherReq), metadata.ArtworkSlotPoster)
	if first.Tier != 1 || second.Tier != 1 {
		t.Fatalf("tiers = %d and %d, want 1 and 1", first.Tier, second.Tier)
	}
	if first.Origin == second.Origin {
		t.Fatalf("origins are both %q, want the two paths", first.Origin)
	}
	assertFirstCandidateIsGetImages(t, provider, otherReq)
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

func TestItemArtworkViewSkipsHiddenExtrafanart(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "Film.mkv"), "video")
	fanartDir := filepath.Join(dir, "extrafanart")
	writeFile(t, filepath.Join(fanartDir, "._fanart1.jpg"), "AppleDouble metadata")
	want := filepath.Join(fanartDir, "fanart1.jpg")
	writeFile(t, want, "fanart")

	view := NewProvider().ItemArtworkView(context.Background(), artworkImageRequest(dir, []string{"Film.mkv"}))
	slot := view[metadata.ArtworkSlotBackdrop]
	var names []string
	for _, candidate := range slot.Candidates {
		path, _ := artworkFile(candidate.Source)
		names = append(names, filepath.Base(path))
	}
	if !slot.Known || !slices.Equal(names, []string{filepath.Base(want)}) {
		t.Fatalf("backdrop candidates = %q (known: %t), want only fanart1.jpg", names, slot.Known)
	}
	t.Logf("backdrop candidates = %q", names)
}

func artworkViewUnlistableExtrafanart(t *testing.T, provider *Provider, root string) {
	skipIfPermissionsIgnored(t)
	dir := filepath.Join(root, "e", "Film")
	writeFile(t, filepath.Join(dir, "Film.mkv"), "video")
	writeFile(t, filepath.Join(dir, "poster.jpg"), "poster")
	writeFile(t, filepath.Join(dir, "extrafanart", "fanart1.jpg"), "fanart")
	setMode(t, filepath.Join(dir, "extrafanart"), 0)
	view := provider.ItemArtworkView(context.Background(), artworkImageRequest(dir, []string{"Film.mkv"}))
	if got := view[metadata.ArtworkSlotBackdrop]; got.Known {
		t.Errorf("backdrop = %+v, want unknown", got)
	}
	if got := view[metadata.ArtworkSlotPoster]; !got.Known || len(got.Candidates) != 1 {
		t.Errorf("poster = %+v, want known with one candidate", got)
	}
}

// A folder that can be searched but not listed (execute-only) still shows the
// art an exact-name lookup finds there, so that slot is known. A slot whose
// lookup found nothing stays unknown (a spelling in another case went
// unchecked), and so does the backdrop, whose list needs the listing.
func artworkViewExecuteOnlyFolder(t *testing.T, provider *Provider, root string) {
	skipIfPermissionsIgnored(t)
	dir := filepath.Join(root, "o", "Film")
	writeFile(t, filepath.Join(dir, "Film.mkv"), "video")
	writeFile(t, filepath.Join(dir, "poster.jpg"), "poster")
	setMode(t, dir, 0o311)
	view := provider.ItemArtworkView(context.Background(), artworkImageRequest(dir, []string{"Film.mkv"}))
	if got := view[metadata.ArtworkSlotPoster]; !got.Known || len(got.Candidates) != 1 {
		t.Errorf("poster = %+v, want known with the poster an exact lookup found", got)
	}
	for _, slot := range []metadata.ArtworkSlot{metadata.ArtworkSlotBanner, metadata.ArtworkSlotBackdrop} {
		if got := view[slot]; got.Known {
			t.Errorf("%s = %+v, want unknown", slot, got)
		}
	}
}

// A link whose target is missing reads as a missing folder, but the target may
// only be unavailable, so the backdrop slot is not known to be empty.
func artworkViewDanglingExtrafanart(t *testing.T, provider *Provider, root string) {
	dir := filepath.Join(root, "h", "Film")
	writeFile(t, filepath.Join(dir, "Film.mkv"), "video")
	writeFile(t, filepath.Join(dir, "poster.jpg"), "poster")
	if err := os.Symlink(filepath.Join(root, "h", "missing"), filepath.Join(dir, "extrafanart")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	view := provider.ItemArtworkView(context.Background(), artworkImageRequest(dir, []string{"Film.mkv"}))
	if got := view[metadata.ArtworkSlotBackdrop]; got.Known {
		t.Errorf("backdrop = %+v, want unknown", got)
	}
	if got := view[metadata.ArtworkSlotPoster]; !got.Known || len(got.Candidates) != 1 {
		t.Errorf("poster = %+v, want known with one candidate", got)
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

// An NFO that names an image the walk cannot examine (a path under a regular
// file fails with ENOTDIR, as a failing mount fails with EIO) leaves that slot
// unknown; an image that is not there leaves its slot known and empty.
func artworkViewUnexaminableNFOImage(t *testing.T, provider *Provider, root string) {
	dir := filepath.Join(root, "i", "Film (2020)")
	writeFile(t, filepath.Join(dir, "Film (2020).mkv"), "video")
	writeFile(t, filepath.Join(dir, "blocked"), "a file where a folder would be")
	writeFile(t, filepath.Join(dir, "Film (2020).nfo"), `<movie><title>Film</title>
		<thumb aspect="poster">blocked/poster.jpg</thumb>
		<fanart><thumb>missing/fanart.jpg</thumb></fanart></movie>`)
	view := provider.ItemArtworkView(context.Background(), artworkImageRequest(dir, []string{"Film (2020).mkv"}))
	if got := view[metadata.ArtworkSlotPoster]; got.Known || len(got.Candidates) != 0 {
		t.Errorf("poster = %+v, want unknown with no candidate: the NFO's image could not be examined", got)
	}
	if got := view[metadata.ArtworkSlotBackdrop]; !got.Known || len(got.Candidates) != 0 {
		t.Errorf("backdrop = %+v, want known and empty: the NFO's image is not there", got)
	}
}

// A link on the path to an NFO's image whose target is missing reads as a
// missing file, but the target may only be unavailable (an unmounted share), so
// the slot is not known to be empty. A plain missing file still is.
func artworkViewDanglingNFOImageLink(t *testing.T, provider *Provider, root string) {
	dir := filepath.Join(root, "k", "Film (2020)")
	writeFile(t, filepath.Join(dir, "Film (2020).mkv"), "video")
	writeFile(t, filepath.Join(dir, "Film (2020).nfo"), `<movie><title>Film</title>
		<thumb aspect="poster">art/poster.jpg</thumb>
		<thumb aspect="clearlogo">custom.png</thumb>
		<fanart><thumb>missing/fanart.jpg</thumb></fanart></movie>`)
	if err := os.Symlink(filepath.Join(root, "k", "unmounted"), filepath.Join(dir, "art")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(root, "k", "unmounted.png"), filepath.Join(dir, "custom.png")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	view := provider.ItemArtworkView(context.Background(), artworkImageRequest(dir, []string{"Film (2020).mkv"}))
	if got := view[metadata.ArtworkSlotPoster]; got.Known || len(got.Candidates) != 0 {
		t.Errorf("poster = %+v, want unknown with no candidate: the NFO's image is behind a link whose target is missing", got)
	}
	if got := view[metadata.ArtworkSlotLogo]; got.Known || len(got.Candidates) != 0 {
		t.Errorf("logo = %+v, want unknown with no candidate: the NFO's image is a link whose target is missing", got)
	}
	if got := view[metadata.ArtworkSlotBackdrop]; !got.Known || len(got.Candidates) != 0 {
		t.Errorf("backdrop = %+v, want known and empty: the NFO's image is not there", got)
	}
}

// The same fault found the other way: the folder the NFO names its logo in cannot
// be searched (EACCES), so the walk cannot tell whether the logo is there.
func artworkViewUnsearchableNFOImageFolder(t *testing.T, provider *Provider, root string) {
	skipIfPermissionsIgnored(t)
	dir := filepath.Join(root, "j", "Film (2020)")
	writeFile(t, filepath.Join(dir, "Film (2020).mkv"), "video")
	writeFile(t, filepath.Join(dir, "Film (2020).nfo"),
		`<movie><title>Film</title><thumb aspect="clearlogo">art/logo.png</thumb></movie>`)
	writeFile(t, filepath.Join(dir, "art", "logo.png"), "logo")
	setMode(t, filepath.Join(dir, "art"), 0)
	view := provider.ItemArtworkView(context.Background(), artworkImageRequest(dir, []string{"Film (2020).mkv"}))
	if got := view[metadata.ArtworkSlotLogo]; got.Known || len(got.Candidates) != 0 {
		t.Errorf("logo = %+v, want unknown with no candidate: the NFO's image folder could not be searched", got)
	}
	if got := view[metadata.ArtworkSlotPoster]; !got.Known || len(got.Candidates) != 0 {
		t.Errorf("poster = %+v, want known and empty: the NFO names no poster", got)
	}
}

// A backdrop an NFO names ranks below a numbered sidecar backdrop, so across
// libraries a sidecar file wins the slot whatever the folders' paths.
func artworkViewNFOBackdropRanksLast(t *testing.T, provider *Provider, root string) {
	ctx := context.Background()
	numbered := filepath.Join(root, "m", "Film")
	writeFile(t, filepath.Join(numbered, "Film.mkv"), "video")
	writeFile(t, filepath.Join(numbered, "fanart-1.jpg"), "fanart")
	named := filepath.Join(root, "n", "Film")
	writeFile(t, filepath.Join(named, "Film.mkv"), "video")
	writeFile(t, filepath.Join(named, "Film.nfo"), `<movie><title>Film</title><fanart><thumb>custom.jpg</thumb></fanart></movie>`)
	writeFile(t, filepath.Join(named, "custom.jpg"), "fanart")
	sidecar := artworkViewCandidate(t, provider.ItemArtworkView(ctx, artworkImageRequest(numbered, []string{"Film.mkv"})), metadata.ArtworkSlotBackdrop)
	nfoArt := artworkViewCandidate(t, provider.ItemArtworkView(ctx, artworkImageRequest(named, []string{"Film.mkv"})), metadata.ArtworkSlotBackdrop)
	if nfoArt.Tier <= sidecar.Tier {
		t.Fatalf("NFO backdrop tier = %d, numbered sidecar tier = %d; want the NFO's after", nfoArt.Tier, sidecar.Tier)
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
		{"same tier differs by origin", artworkViewSameTierDiffersByOrigin},
		{"an unreadable folder leaves the slots that reach it unknown", artworkViewUnreadableFolder},
		{"an unlistable extrafanart folder leaves the backdrop unknown", artworkViewUnlistableExtrafanart},
		{"a dangling extrafanart link leaves the backdrop unknown", artworkViewDanglingExtrafanart},
		{"an execute-only folder shows the art an exact lookup finds", artworkViewExecuteOnlyFolder},
		{"an unreadable NFO leaves the slots it could name unknown", artworkViewUnreadableNFO},
		{"an NFO image that cannot be examined leaves its slot unknown", artworkViewUnexaminableNFOImage},
		{"an NFO image folder that cannot be searched leaves its slot unknown", artworkViewUnsearchableNFOImageFolder},
		{"an NFO image behind a dangling link leaves its slot unknown", artworkViewDanglingNFOImageLink},
		{"an NFO backdrop ranks below a numbered sidecar backdrop", artworkViewNFOBackdropRanksLast},
		{"an unmounted share leaves every slot unknown", artworkViewUnmountedShare},
		{"an empty folder is known to hold nothing", artworkViewEmptyFolder},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, provider, root) })
	}
}

// A season whose folders sit in two roots, one of them unmounted (nothing exists
// under it, though the catalog still lists its episode), cannot say its poster
// is gone: the unmounted folder may hold it, or one that outranks the mounted
// folder's. The slot reads unknown whether the mounted folder's NFOs parse or
// it holds a poster. A season whose folders are all there reads known and empty.
func TestSeasonArtworkViewUnmountedFolder(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mountOther bool
		poster     bool
		wantKnown  bool
	}{
		{"all_mounted_no_poster", true, false, true},
		{"one_unmounted_nfos_parse_in_the_other", false, false, false},
		{"one_unmounted_poster_in_the_other", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			mounted := filepath.Join(base, "a", "Show")
			other := filepath.Join(base, "b", "Show")
			e1 := filepath.Join(mounted, "Season 01", "Show S01E01.mkv")
			e2 := filepath.Join(other, "Season 01", "Show S01E02.mkv")
			writeFile(t, e1, "video")
			writeFile(t, filepath.Join(mounted, "tvshow.nfo"), `<tvshow><title>Show</title></tvshow>`)
			writeFile(t, filepath.Join(mounted, "Season 01", "season.nfo"), `<season><title>One</title></season>`)
			if tc.mountOther {
				writeFile(t, e2, "video")
			}
			if tc.poster {
				writeFile(t, filepath.Join(mounted, "Season 01", "poster.jpg"), "poster")
			}
			seasonDirs := []string{filepath.Join(mounted, "Season 01"), filepath.Join(other, "Season 01")}
			views := NewProvider().SeasonArtworkViews(context.Background(), metadata.SeasonsRequest{
				ContentType:          typeSeries,
				SeriesRootPaths:      []string{mounted, other},
				ShowFilePaths:        []string{e1, e2},
				SeasonDirectoryPaths: map[int][]string{1: seasonDirs},
			})
			if slot := views[1][metadata.ArtworkSlotPoster]; slot.Known != tc.wantKnown {
				t.Errorf("poster slot = %+v, want Known %t", slot, tc.wantKnown)
			}
		})
	}
}

// A season poster or episode still whose NFO names a first image that cannot be
// examined (a path under a regular file fails with ENOTDIR) and then one that
// resolves takes the second, as an item does: the slot is known and the second
// is its candidate. When nothing resolves, the slot is unknown.
func TestChildArtworkViewsTakeALaterNFOReferenceAfterAFault(t *testing.T) {
	provider := NewProvider()
	ctx := context.Background()
	assertCandidate := func(t *testing.T, slot metadata.LocalArtworkSlot, want string) {
		t.Helper()
		if !slot.Known || len(slot.Candidates) != 1 {
			t.Fatalf("slot = %+v, want known with the later reference as its one candidate", slot)
		}
		if got, _ := artworkFile(slot.Candidates[0].Source); got != want {
			t.Errorf("candidate = %q, want %q", got, want)
		}
	}
	assertUnknown := func(t *testing.T, slot metadata.LocalArtworkSlot) {
		t.Helper()
		if slot.Known || len(slot.Candidates) != 0 {
			t.Errorf("slot = %+v, want unknown with no candidate: no reference resolved and one could not be examined", slot)
		}
	}

	t.Run("season", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "Show")
		season := filepath.Join(root, "Season 01")
		episode := filepath.Join(season, "Show S01E01.mkv")
		writeFile(t, episode, "video")
		writeFile(t, filepath.Join(root, "Season 02", "Show S02E01.mkv"), "video")
		writeFile(t, filepath.Join(root, "blocked"), "a file where a folder would be")
		writeFile(t, filepath.Join(root, "custom.jpg"), "poster")
		writeFile(t, filepath.Join(root, "tvshow.nfo"), `<tvshow><title>Show</title>
			<thumb aspect="poster" type="season" season="1">blocked/poster.jpg</thumb>
			<thumb aspect="poster" type="season" season="1">custom.jpg</thumb>
			<thumb aspect="poster" type="season" season="2">blocked/poster.jpg</thumb></tvshow>`)
		views := provider.SeasonArtworkViews(ctx, metadata.SeasonsRequest{
			ContentType:          typeSeries,
			SeriesRootPaths:      []string{root},
			ShowFilePaths:        []string{episode},
			SeasonDirectoryPaths: map[int][]string{1: {season}, 2: {filepath.Join(root, "Season 02")}},
		})
		assertCandidate(t, views[1][metadata.ArtworkSlotPoster], filepath.Join(root, "custom.jpg"))
		assertUnknown(t, views[2][metadata.ArtworkSlotPoster])
	})

	t.Run("episode", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "Show")
		season := filepath.Join(root, "Season 01")
		e1 := filepath.Join(season, "Show S01E01.mkv")
		e2 := filepath.Join(season, "Show S01E02.mkv")
		writeFile(t, e1, "video")
		writeFile(t, e2, "video")
		writeFile(t, filepath.Join(season, "blocked"), "a file where a folder would be")
		writeFile(t, filepath.Join(season, "custom.jpg"), "still")
		writeFile(t, filepath.Join(season, "Show S01E01.nfo"), `<episodedetails><title>One</title>
			<thumb>blocked/still.jpg</thumb><thumb>custom.jpg</thumb></episodedetails>`)
		writeFile(t, filepath.Join(season, "Show S01E02.nfo"), `<episodedetails><title>Two</title>
			<thumb>blocked/still.jpg</thumb></episodedetails>`)
		views := provider.EpisodeArtworkViews(ctx, metadata.EpisodesRequest{
			SeasonNumber:     1,
			SeriesRootPaths:  []string{root},
			EpisodeFilePaths: map[int][]string{1: {e1}, 2: {e2}},
		})
		assertCandidate(t, views[1][metadata.ArtworkSlotStill], filepath.Join(season, "custom.jpg"))
		assertUnknown(t, views[2][metadata.ArtworkSlotStill])
	})
}
