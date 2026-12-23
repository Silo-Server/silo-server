package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/themesongs"
)

func TestThemeAncestorRulesRejectsPathsOutsideLibrary(t *testing.T) {
	root := t.TempDir()
	d := themeDiscovery{
		roots:     []string{root},
		ancestors: make(map[themeIgnoreKey]themeIgnoreState),
		readDir: func(path string) ([]os.DirEntry, error) {
			t.Fatalf("read outside library root: %s", path)
			return nil, nil
		},
	}
	for _, directory := range []string{"/", filepath.Dir(root), root + "-other"} {
		if state := d.ancestorRules(directory, root); !errors.Is(state.err, themesongs.ErrUnavailable) {
			t.Errorf("directory=%q: err=%v, want unavailable", directory, state.err)
		}
	}
}

func TestThemeDiscoveryUnreadableAndCancelledAreNotEmptySnapshots(t *testing.T) {
	root := t.TempDir()
	if _, err := discoverThemeSongs(context.Background(), filepath.Join(root, "missing"), []string{root}, "ffprobe", nil); err == nil {
		t.Fatal("missing directory treated as an empty snapshot")
	}
	if err := os.WriteFile(filepath.Join(root, "theme.mp3"), []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := discoverThemeSongs(ctx, root, []string{root}, "ffprobe", nil); err == nil {
		t.Fatal("canceled scan treated as authoritative")
	}
}

// A network file system can renumber a file between two calls while nothing
// changed, so theme discovery compares the leaf's kind, size and time, never
// its inode. The probe fake plays the window between the directory listing and
// the check that follows the probe.
func TestThemeDiscoverySurvivesInodeOnlyChange(t *testing.T) {
	modified := time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)
	content := []byte("theme song bytes")
	audio := &ProbeData{Duration: 30, CodecAudio: "mp3", AudioChannels: 2, AudioTracks: []AudioTrackInfo{{Codec: "mp3", SampleRate: 44100}}}
	writeCopy := func(t *testing.T, path string) {
		t.Helper()
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name string
		// swap runs inside the probe, with the original file's stat taken before the scan.
		swap func(t *testing.T, path string, original os.FileInfo)
		want error
	}{
		{
			name: "same bytes under a new inode",
			swap: func(t *testing.T, path string, original os.FileInfo) {
				fresh := path + ".new"
				writeCopy(t, fresh)
				if err := os.Rename(fresh, path); err != nil {
					t.Fatal(err)
				}
				current, err := os.Lstat(path)
				if err != nil {
					t.Fatal(err)
				}
				if os.SameFile(original, current) {
					t.Fatal("the swap kept the inode, so the case proves nothing")
				}
			},
		},
		{
			name: "link to a copy of the same size and time",
			swap: func(t *testing.T, path string, _ os.FileInfo) {
				target := path + ".target"
				writeCopy(t, target)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			},
			want: themesongs.ErrUnavailable,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "theme.mp3")
			writeCopy(t, path)
			original, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			d := themeDiscovery{
				roots:     []string{root},
				ancestors: make(map[themeIgnoreKey]themeIgnoreState),
				readDir:   fspath.ReadDir,
				probe: func(_ context.Context, _, probed string) (*ProbeData, error) {
					if probed != path {
						t.Errorf("probed %q, want %q", probed, path)
					}
					tt.swap(t, path, original)
					return audio, nil
				},
			}
			files, err := d.discover(context.Background(), root, nil)
			if tt.want != nil {
				if !errors.Is(err, tt.want) {
					t.Fatalf("err = %v, want %v", err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want the theme listed", err)
			}
			if len(files) != 1 || files[0].Path != path || files[0].Size != int64(len(content)) || !files[0].Modified.Equal(modified) {
				t.Fatalf("files = %+v, want the one theme at %q", files, path)
			}
		})
	}
}

// A full scan leaves a root it found unreachable alone, and theme discovery
// runs after it: listing a directory on a hung mount blocks the scan until the
// mount answers. Owners under an offline root, and owners holding one (a
// theme-music folder configured as its own root), keep their cached themes
// unread; other owners are still read.
func TestThemeDiscoveryLeavesOfflineRootsUnreadDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := t.Context()
	folderID := seedDeadRootTestFolder(t, pool, "movies", "theme offline roots")
	online, offline := t.TempDir(), t.TempDir()
	kept, away, held := filepath.Join(online, "Kept"), filepath.Join(offline, "Away"), filepath.Join(online, "Held")
	heldMusic := filepath.Join(held, "theme-music")
	for _, dir := range []string{kept, heldMusic} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, owner := range []string{kept, away, held} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_files(media_folder_id,file_path,file_size,canonical_root_path) VALUES($1,$2,1024,$3)`,
			folderID, filepath.Join(owner, filepath.Base(owner)+".mkv"), owner); err != nil {
			t.Fatal(err)
		}
	}
	repo := themesongs.NewRepository(pool)
	cachedTheme := func(owner, path string) themesongs.File {
		return themesongs.File{Song: themesongs.Song{Title: "Theme", DurationSeconds: 30, Container: "mp3"}, OwnerPath: owner, Path: path, Size: 64, Modified: time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)}
	}
	for _, theme := range []themesongs.File{cachedTheme(away, filepath.Join(away, "theme.mp3")), cachedTheme(held, filepath.Join(heldMusic, "song.mp3"))} {
		if err := repo.Replace(ctx, folderID, theme.OwnerPath, []themesongs.File{theme}); err != nil {
			t.Fatal(err)
		}
	}

	var listed []string
	d := themeDiscovery{
		roots:     compactScanRoots([]string{online, offline, heldMusic}),
		offline:   []string{offline, heldMusic},
		ancestors: make(map[themeIgnoreKey]themeIgnoreState),
		readDir: func(path string) ([]os.DirEntry, error) {
			listed = append(listed, path)
			return fspath.ReadDir(path)
		},
		probe: ProbeFile,
	}
	if err := d.scan(ctx, repo, folderID, "", false); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if !slices.Contains(listed, kept) {
		t.Fatalf("listed %v, want the online owner %s read", listed, kept)
	}
	for _, path := range listed {
		if pathWithinAnyRoot(path, []string{offline, held}) {
			t.Errorf("listed %s, under or holding an offline root", path)
		}
	}
	cached, err := repo.ScanFiles(ctx, folderID, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(cached[away]) != 1 || len(cached[held]) != 1 {
		t.Fatalf("cached themes = %v, want the offline owners' themes kept", cached)
	}
}

// discoverThemeSongs follows the local conventions theme.<audio-extension> and
// theme-music/<audio-file>. It never imports these files into media_files.
func discoverThemeSongs(ctx context.Context, directory string, roots []string, ffprobe string, cached map[string]themesongs.File) ([]themesongs.File, error) {
	d := themeDiscovery{roots: compactScanRoots(roots), ffprobe: ffprobe, ancestors: make(map[themeIgnoreKey]themeIgnoreState), readDir: fspath.ReadDir, probe: ProbeFile}
	return d.discover(ctx, directory, cached)
}

// A library larger than the listing cache has most of its directories evicted
// by the time the theme pass runs. The pass must list only those that held a
// theme when the scan walked them, or that have one stored to remove.
func TestThemeDiscoveryListsOnlyThemedDirectoriesDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := t.Context()
	folderID := seedDeadRootTestFolder(t, pool, "movies", "theme large library")
	root := t.TempDir()
	repo := themesongs.NewRepository(pool)
	listings := newBoundedWalkListings(8, 1<<20)
	themed, removed := filepath.Join(root, "Movie 03"), filepath.Join(root, "Movie 05")
	for i := range 30 {
		dir := filepath.Join(root, fmt.Sprintf("Movie %02d", i))
		writeTestFile(t, filepath.Join(dir, "movie.mkv"), "video")
		if dir == themed {
			writeTestFile(t, filepath.Join(dir, "Theme.mp3"), "audio")
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_files(media_folder_id,file_path,file_size,canonical_root_path) VALUES($1,$2,1024,$3)`,
			folderID, filepath.Join(dir, "movie.mkv"), dir); err != nil {
			t.Fatal(err)
		}
		if _, err := listings.readAndRemember(dir); err != nil {
			t.Fatal(err)
		}
	}
	stale := themesongs.File{Song: themesongs.Song{Title: "Theme", DurationSeconds: 30, Container: "mp3"}, OwnerPath: removed, Path: filepath.Join(removed, "theme.mp3"), Size: 64, Modified: time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)}
	if err := repo.Replace(ctx, folderID, removed, []themesongs.File{stale}); err != nil {
		t.Fatal(err)
	}
	var listed []string
	d := themeDiscovery{
		roots:     compactScanRoots([]string{root}),
		ancestors: make(map[themeIgnoreKey]themeIgnoreState),
		readDir: func(path string) ([]os.DirEntry, error) {
			listed = append(listed, path)
			return fspath.ReadDir(path)
		},
		themeless: listings.listedWithoutTheme,
		probe: func(context.Context, string, string) (*ProbeData, error) {
			return &ProbeData{Duration: 30, CodecAudio: "mp3", AudioTracks: []AudioTrackInfo{{SampleRate: 44100}}}, nil
		},
	}
	if err := d.scan(ctx, repo, folderID, "", false); err != nil {
		t.Fatal(err)
	}
	for _, path := range listed {
		if path != root && path != themed && path != removed {
			t.Errorf("listed %s, which held no theme when it was walked", path)
		}
	}
	stored, err := repo.ScanFiles(ctx, folderID, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored[themed]) != 1 || len(stored[removed]) != 0 {
		t.Fatalf("stored themes = %v, want the new one kept and the deleted one gone", stored)
	}
}
