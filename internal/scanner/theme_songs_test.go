package scanner

import (
	"context"
	"errors"

	"os"

	"path/filepath"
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
