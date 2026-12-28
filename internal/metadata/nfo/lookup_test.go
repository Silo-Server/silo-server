package nfo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/metadata"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", path, err)
	}
}

// skipIfPermissionsIgnored skips tests that rely on a mode-000 file being
// unreadable, which root (some CI containers) bypasses.
func skipIfPermissionsIgnored(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("running as root: file permissions do not block reads")
	}
}

// setMode changes path's mode and restores it when the test ends, so the
// temporary directory can be removed.
func setMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
}

func movieRequest(dir, file string, sidecarDirs ...string) metadata.MetadataRequest {
	return metadata.MetadataRequest{
		ContentType:               typeMovie,
		FilePath:                  filepath.Join(dir, file),
		AllGroupFilePaths:         []string{filepath.Join(dir, file)},
		PrimarySidecarSearchPaths: sidecarDirs,
	}
}

func TestProvider_SkipsOversizedAndSymlinkedNFO(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "elsewhere.nfo")
	writeFile(t, target, `<movie><title>Outside</title><uniqueid type="tmdb">1</uniqueid></movie>`)
	if err := os.Symlink(target, filepath.Join(dir, "Film.nfo")); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}
	big := `<movie><title>Huge</title><plot>` + strings.Repeat("x", maxNFOBytes) + `</plot></movie>`
	writeFile(t, filepath.Join(dir, "movie.nfo"), big)
	writeFile(t, filepath.Join(dir, "Film.mkv"), "video")

	result, err := NewProvider().GetMetadata(context.Background(), movieRequest(dir, "Film.mkv", dir))
	if err != nil {
		t.Fatalf("GetMetadata() error = %v", err)
	}
	if result.HasMetadata {
		t.Fatalf("GetMetadata() = %q, want the symlinked and the oversized NFO both skipped", result.Title)
	}
}

// An NFO that exists but cannot be read is not "no NFO": the provider
// reports metadata.ErrLocalMetadataUnavailable so a manual refresh keeps the
// stored values instead of replacing them with remote ones.
func TestProvider_UnreadableNFOReportsUnavailable(t *testing.T) {
	t.Parallel()
	skipIfPermissionsIgnored(t)

	t.Run("file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		nfoPath := filepath.Join(dir, "movie.nfo")
		writeFile(t, nfoPath, `<movie><title>Locked</title><uniqueid type="tmdb">7</uniqueid></movie>`)
		writeFile(t, filepath.Join(dir, "Film.mkv"), "video")
		setMode(t, nfoPath, 0)
		assertUnavailable(t, NewProvider(), movieRequest(dir, "Film.mkv", dir))
	})

	t.Run("directory", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "Film (2001)")
		writeFile(t, filepath.Join(dir, "movie.nfo"), `<movie><title>Locked</title></movie>`)
		writeFile(t, filepath.Join(dir, "Film.mkv"), "video")
		setMode(t, dir, 0)
		assertUnavailable(t, NewProvider(), movieRequest(dir, "Film.mkv", dir))
	})

}

func assertUnavailable(t *testing.T, p *Provider, req metadata.MetadataRequest) {
	t.Helper()
	if _, err := p.GetMetadata(context.Background(), req); !errors.Is(err, metadata.ErrLocalMetadataUnavailable) {
		t.Errorf("GetMetadata() error = %v, want ErrLocalMetadataUnavailable", err)
	}
	query := metadata.SearchQuery{
		ContentType: req.ContentType, FilePath: req.FilePath,
		AllGroupFilePaths: req.AllGroupFilePaths, PrimarySidecarSearchPaths: req.PrimarySidecarSearchPaths,
	}
	if _, err := p.Search(context.Background(), query); !errors.Is(err, metadata.ErrLocalMetadataUnavailable) {
		t.Errorf("Search() error = %v, want ErrLocalMetadataUnavailable", err)
	}
	if hints := p.IdentityHints(context.Background(), query); hints != nil {
		t.Errorf("IdentityHints() = %v, want none", hints)
	}
}

// One unreadable season.nfo or episode NFO skips only that entry: the call
// returns what it could read together with ErrLocalMetadataUnavailable, so a
// fill-empty pass keeps the rest and a replacing pass can stop.
func TestProvider_UnreadableSeasonOrEpisodeNFOSkipsOnlyThatEntry(t *testing.T) {
	t.Parallel()
	skipIfPermissionsIgnored(t)

	root := t.TempDir()
	s1, s2 := filepath.Join(root, "Season 01"), filepath.Join(root, "Season 02")
	writeFile(t, filepath.Join(s1, "season.nfo"), `<season><title>One</title></season>`)
	writeFile(t, filepath.Join(s2, "season.nfo"), `<season><title>Two</title></season>`)
	writeFile(t, filepath.Join(s1, "Show S01E01.nfo"), `<episodedetails><title>Pilot</title></episodedetails>`)
	writeFile(t, filepath.Join(s1, "Show S01E02.nfo"), `<episodedetails><title>Locked</title></episodedetails>`)
	writeFile(t, filepath.Join(s1, "Show S01E01.mkv"), "video")
	writeFile(t, filepath.Join(s1, "Show S01E02.mkv"), "video")
	for _, path := range []string{filepath.Join(s2, "season.nfo"), filepath.Join(s1, "Show S01E02.nfo")} {
		setMode(t, path, 0)
	}
	p := NewProvider()

	seasons, err := p.GetSeasons(context.Background(), metadata.SeasonsRequest{
		ContentType:          typeSeries,
		SeasonDirectoryPaths: map[int][]string{1: {s1}, 2: {s2}},
	})
	if !errors.Is(err, metadata.ErrLocalMetadataUnavailable) || len(seasons) != 1 || seasons[0].Title != "One" {
		t.Errorf("GetSeasons() = %+v, %v; want season 1 and ErrLocalMetadataUnavailable", seasons, err)
	}
	episodes, err := p.GetEpisodes(context.Background(), metadata.EpisodesRequest{
		SeasonNumber: 1,
		EpisodeFilePaths: map[int][]string{
			1: {filepath.Join(s1, "Show S01E01.mkv")},
			2: {filepath.Join(s1, "Show S01E02.mkv")},
		},
	})
	if !errors.Is(err, metadata.ErrLocalMetadataUnavailable) || len(episodes) != 1 || episodes[0].Title != "Pilot" {
		t.Errorf("GetEpisodes() = %+v, %v; want episode 1 and ErrLocalMetadataUnavailable", episodes, err)
	}
}

// A root that no longer holds its cataloged media says nothing about its
// sidecars, so a stale movie.nfo or tvshow.nfo left on the mountpoint
// underneath an unmounted share is not applied; the lookup reports the root
// unavailable instead.
func TestFindItemNFO_StaleDirectoryNFOOnMountpointIsNotRead(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ contentType, nfoName, nfo, media string }{
		{typeMovie, "movie.nfo", `<movie><title>Stale</title></movie>`, "Film (2001).mkv"},
		{typeSeries, "tvshow.nfo", `<tvshow><title>Stale</title></tvshow>`, filepath.Join("Season 01", "Show S01E01.mkv")},
	} {
		mountpoint := t.TempDir()
		writeFile(t, filepath.Join(mountpoint, tc.nfoName), tc.nfo)
		_, parsed, err := NewProvider().newLookup(context.Background()).
			findItemNFO([]string{filepath.Join(mountpoint, tc.media)}, []string{mountpoint}, tc.contentType)
		if parsed != nil || !errors.Is(err, metadata.ErrLocalMetadataUnavailable) {
			t.Errorf("%s: findItemNFO() = %+v, %v; want ErrLocalMetadataUnavailable and no stale NFO", tc.contentType, parsed, err)
		}
	}
}

// An NFO replaced by an editor's atomic save is read: it is still a regular
// file. A symlink or a FIFO swapped in is reported, not read as a missing
// NFO, whatever inode number it gets (a deleted file's number can be reused
// at once), and the open does not block on a FIFO.
func TestReadNFOFile_ReplacedFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "movie.nfo")
	writeFile(t, path, `<movie><title>Old</title></movie>`)

	writeFile(t, filepath.Join(dir, "new.nfo"), `<movie><title>New</title></movie>`)
	if err := os.Rename(filepath.Join(dir, "new.nfo"), path); err != nil {
		t.Fatalf("Rename() error = %v", err)
	}
	if data, err := readNFOFile(path); err != nil || !strings.Contains(string(data), "New") {
		t.Fatalf("readNFOFile(atomically replaced) = %q, %v; want the new file", data, err)
	}

	target := filepath.Join(t.TempDir(), "elsewhere.nfo")
	writeFile(t, target, `<movie><title>Elsewhere</title></movie>`)
	if err := os.Remove(path); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}
	if _, err := readNFOFile(path); !errors.Is(err, errNFOReplaced) {
		t.Fatalf("readNFOFile(swapped for a symlink) error = %v, want errNFOReplaced", err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Skipf("Mkfifo() unsupported: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := readNFOFile(path)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errNFOReplaced) {
			t.Fatalf("readNFOFile(FIFO) error = %v, want errNFOReplaced", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("readNFOFile(FIFO) blocked")
	}
}
