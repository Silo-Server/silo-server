package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

func newSidecarRescanLibrary(t *testing.T) (*batchedScanLibrary, noVideoTestProbe, string, string) {
	t.Helper()
	const name = "Film (2020)"
	lib := newBatchedScanLibrary(t, newScannerTestPool(t), "movies", []string{name + ".mkv"}, 1)
	probe := writeNoVideoTestProbe(t)
	lib.scanner.ffprobePath = probe.path
	lib.scan("first scan")
	return lib, probe, filepath.Join(lib.root, name+".mkv"), filepath.Join(lib.root, name+".en.srt")
}

// A subtitle download must not erase the video's probe facts if
// FFprobe becomes unavailable after the first scan.
func TestRescanKeepsProbeWhenOnlySidecarsChangeDB(t *testing.T) {
	lib, probe, movie, sub := newSidecarRescanLibrary(t)
	runs := probe.runs(t, movie)

	writeTestFile(t, probe.failFlag, "fail")
	writeTestFile(t, sub, "1\n00:00:01,000 --> 00:00:02,000\nHi\n")
	lib.scan("added subtitle")
	stored, err := lib.scanner.fileRepo.GetByPath(t.Context(), movie)
	if err != nil {
		t.Fatal(err)
	}
	if stored.CodecVideo != "h264" || stored.ProbeUpdatedAt == nil || stored.ProbeFailedAt != nil {
		t.Fatalf("probe after adding a subtitle: codec=%q, updated=%v, failed=%v",
			stored.CodecVideo, stored.ProbeUpdatedAt, stored.ProbeFailedAt)
	}
	if len(stored.ExternalSubtitles) != 1 || stored.ExternalSubtitles[0].Path != sub {
		t.Fatalf("stored subtitles = %v, want %s", stored.ExternalSubtitles, sub)
	}

	if err := os.Remove(sub); err != nil {
		t.Fatal(err)
	}
	lib.scan("removed subtitle")
	if got := storedSidecarPaths(t, lib.scanner.fileRepo, movie); len(got) != 0 {
		t.Fatalf("kept removed subtitle: %v", got)
	}
	if got := probe.runs(t, movie); got != runs {
		t.Fatalf("subtitle changes triggered %d new probe runs", got-runs)
	}

	// A video replacement arriving with a sidecar still needs a fresh probe.
	if err := os.Remove(probe.failFlag); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, sub, "1\n00:00:01,000 --> 00:00:02,000\nHi\n")
	if err := os.Truncate(movie, oshashMinFileSize); err != nil {
		t.Fatal(err)
	}
	lib.scan("changed movie and subtitle")
	if probe.runs(t, movie) == runs {
		t.Fatal("kept a stale probe after the video changed")
	}
}

// A rescan that cannot list a video's sidecars must not drop the ones it
// could not see, whichever write the rest of the scan needs. A sidecar the
// scan can confirm is gone is still dropped.
func TestRescanKeepsSidecarsItCouldNotListDB(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: permission bits do not deny access")
	}
	cases := []struct {
		name string
		// rescan changes what else the rescan must write and returns the
		// ffprobe it runs with.
		rescan func(t *testing.T, moviePath string) string
	}{
		{
			// The video changed, so the scan rewrites the whole row.
			name: "full rewrite",
			rescan: func(t *testing.T, moviePath string) string {
				later := time.Now().Add(time.Hour)
				if err := os.Chtimes(moviePath, later, later); err != nil {
					t.Fatal(err)
				}
				return ""
			},
		},
		{
			// The row needs a probe repair that fails, so the scan writes
			// only the identity and sidecar columns.
			name: "identity and sidecars only",
			rescan: func(t *testing.T, _ string) string {
				ffprobe := filepath.Join(t.TempDir(), "ffprobe")
				writeFakeTool(t, ffprobe, "#!/bin/sh\necho 'movie.mkv: Input/output error' >&2\nexit 1\n")
				return ffprobe
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			pool := newScannerTestPool(t)

			root := t.TempDir()
			movieDir := filepath.Join(root, "Heat (1995)")
			moviePath := filepath.Join(movieDir, "Heat (1995).mkv")
			beside := filepath.Join(movieDir, "Heat (1995).en.srt")
			removed := filepath.Join(movieDir, "Heat (1995).fr.srt")
			subsDir := filepath.Join(movieDir, "Subs")
			inSubs := filepath.Join(subsDir, "Heat (1995).de.srt")
			writeTestFile(t, moviePath, "movie")
			for _, path := range []string{beside, removed, inSubs} {
				writeTestFile(t, path, "1\n00:00:01,000 --> 00:00:02,000\nHi\n")
			}

			var folderID int
			if err := pool.QueryRow(ctx, `
				INSERT INTO media_folders (type, name, enabled)
				VALUES ('movies', 'Sidecar Rescan Test', true)
				RETURNING id
			`).Scan(&folderID); err != nil {
				t.Fatalf("seed folder: %v", err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, folderID, root); err != nil {
				t.Fatalf("seed folder path: %v", err)
			}
			t.Cleanup(func() {
				_ = os.Chmod(subsDir, 0o755)
				cleanupCtx := context.WithoutCancel(ctx)
				_, _ = pool.Exec(cleanupCtx, `
					DELETE FROM media_items WHERE content_id IN (
						SELECT content_id FROM media_files WHERE media_folder_id = $1
					)`, folderID)
				_, _ = pool.Exec(cleanupCtx, `DELETE FROM media_folders WHERE id = $1`, folderID)
			})
			folder := &models.MediaFolder{ID: folderID, Type: "movies", Paths: []string{root}, Enabled: true}
			repo := NewFileRepository(pool)

			if _, err := NewScanner(repo, "", nil, 1, false, 0).ScanFolder(ctx, folder); err != nil {
				t.Fatalf("first scan: %v", err)
			}
			if got := storedSidecarPaths(t, repo, moviePath); !slices.Equal(got, sortedPaths(beside, removed, inSubs)) {
				t.Fatalf("first scan stored sidecars %v", got)
			}

			// The Subs/ listing fails and a sidecar beside the video is gone.
			if err := os.Remove(removed); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(subsDir, 0o000); err != nil {
				t.Fatal(err)
			}
			ffprobe := tc.rescan(t, moviePath)
			if _, err := NewScanner(repo, ffprobe, nil, 1, false, 0).ScanFolder(ctx, folder); err != nil {
				t.Fatalf("rescan: %v", err)
			}
			if got, want := storedSidecarPaths(t, repo, moviePath), sortedPaths(beside, inSubs); !slices.Equal(got, want) {
				t.Fatalf("rescan stored sidecars %v, want %v", got, want)
			}
		})
	}
}

func storedSidecarPaths(t *testing.T, repo *FileRepository, filePath string) []string {
	t.Helper()
	file, err := repo.GetByPath(t.Context(), filePath)
	if err != nil {
		t.Fatalf("reading %s: %v", filePath, err)
	}
	paths := make([]string, 0, len(file.ExternalSubtitles))
	for _, sub := range file.ExternalSubtitles {
		paths = append(paths, sub.Path)
	}
	slices.Sort(paths)
	return paths
}

func sortedPaths(paths ...string) []string {
	slices.Sort(paths)
	return paths
}

// A rescan leaves the rows of unchanged extras alone, but still notices that a
// rematch gave their film to another item, whether an extra is found by its
// film's name or by its folder.
func TestRescanOfUnchangedExtrasDB(t *testing.T) {
	pool := newScannerTestPool(t)
	const film = "Film (2020)/Film (2020)"
	lib := newBatchedScanLibrary(t, pool, "movies", []string{film + ".mkv", film + "-trailer.mkv", "Film (2020)/Extras/making-of.mkv"}, 1)
	lib.scanner.ffprobePath = writeNoVideoTestProbe(t).path
	first, second := fmt.Sprintf("extras-%d-first", lib.folder.ID), fmt.Sprintf("extras-%d-second", lib.folder.ID)
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	match := func(item string) {
		t.Helper()
		exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'movie', 'Film', 'matched')`, item)
		exec(`UPDATE media_files SET content_id = $2 WHERE media_folder_id = $1 AND extra_id IS NULL`, lib.folder.ID, item)
		exec(`DELETE FROM movie_match_queue WHERE media_folder_id = $1`, lib.folder.ID)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{first, second})
	})
	extras := func(column string) []string {
		return lib.lines(column, `SELECT e.`+column+`::text FROM media_extras e JOIN media_files f ON f.extra_id = e.content_id WHERE f.media_folder_id = $1`)
	}

	lib.scan("first scan")
	match(first)
	lib.scan("attach extras")
	if got := extras("parent_id"); !slices.Equal(got, []string{first, first}) {
		t.Fatalf("owners = %v, want %s for both extras", got, first)
	}
	written := extras("xmin")
	if result := lib.scan("nothing changed"); result.Unchanged != 3 {
		t.Errorf("unchanged files = %d, want 3", result.Unchanged)
	}
	if got := extras("xmin"); !slices.Equal(got, written) {
		t.Errorf("unchanged extras were written again: %v, want %v", got, written)
	}
	match(second)
	lib.scan("film rematched")
	if got := extras("parent_id"); !slices.Equal(got, []string{second, second}) {
		t.Errorf("owners after the rematch = %v, want %s for both extras", got, second)
	}

	// A rematch while the scan is still busy with an extra that changed.
	trailer, featurette := filepath.Join(lib.root, film+"-trailer.mkv"), filepath.Join(lib.root, "Film (2020)/Extras/making-of.mkv")
	for i, tc := range []struct {
		name, changed, other string
		change               func()
	}{
		{"file", trailer, featurette, func() {
			later := time.Now().Add(time.Hour)
			if err := os.Chtimes(trailer, later, later); err != nil {
				t.Fatal(err)
			}
		}},
		{"title", featurette, trailer, func() {
			exec(`UPDATE media_extras SET title = 'Old' WHERE content_id = (SELECT extra_id FROM media_files WHERE file_path = $1)`, featurette)
		}},
	} {
		lib.scan("before a changed " + tc.name)
		tc.change()
		item := fmt.Sprintf("extras-%d-during-%d", lib.folder.ID, i)
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, item) })
		lock, err := pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lock.Rollback(context.Background()) })
		if _, err := lock.Exec(t.Context(), `SELECT 1 FROM media_extras WHERE content_id = (SELECT extra_id FROM media_files WHERE file_path = $1) FOR UPDATE`, tc.changed); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		t.Cleanup(cancel)
		scanned := make(chan error, 1)
		go func() {
			_, err := lib.scanner.ScanFolder(ctx, lib.folder)
			scanned <- err
		}()
		waitForBlockedBy(t, pool, int(lock.Conn().PgConn().PID()))
		match(item)
		if err := errors.Join(lock.Rollback(t.Context()), <-scanned); err != nil {
			t.Fatal(err)
		}
		if got := lib.lines(tc.name, `SELECT e.parent_id FROM media_extras e JOIN media_files f ON f.extra_id = e.content_id
			WHERE f.media_folder_id = $1 AND f.file_path = '`+tc.other+`'`); !slices.Equal(got, []string{item}) {
			t.Errorf("changed %s: owner of the other extra = %v, want %s", tc.name, got, item)
		}
	}
}

// extraImageCache stands in for the image cache: the stored picture is the
// file's contents.
type extraImageCache struct {
	scannerImageCacher
	during func() // runs while a picture is being stored
}

func (c *extraImageCache) CacheExtraStill(_ context.Context, data []byte, _ string) (string, string, error) {
	if c.during != nil {
		c.during()
	}
	return string(data), "", nil
}

// A rematch while a scan checks extras whose files did not change must take
// them along: the clean-up at the end of the scan deletes what still belongs
// to the old item.
func TestRematchWhileCheckingUnchangedExtrasDB(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string // the rematch happens before this query, or else while the first picture is stored
	}{
		{"while a new picture is stored", ""},
		{"before the stored extras are read", "FROM media_extras WHERE content_id = ANY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := newScannerTestPool(t)
			lib := newBatchedScanLibrary(t, pool, "movies", []string{"Film (2020)/Film (2020).mkv", "Film (2020)/One-trailer.mkv", "Film (2020)/Two-trailer.mkv"}, 500)
			probe := writeNoVideoTestProbe(t).path
			lib.scanner.ffprobePath = probe
			match := func(item string) {
				t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, item) })
				for _, statement := range []string{
					`INSERT INTO media_items (content_id, type, title, status) SELECT $2, 'movie', 'Film', 'matched' WHERE $1 > 0`,
					`UPDATE media_files SET content_id = $2 WHERE media_folder_id = $1 AND extra_id IS NULL`,
				} {
					if _, err := pool.Exec(context.Background(), statement, lib.folder.ID, item); err != nil {
						t.Error(err)
					}
				}
			}
			lib.scan("first scan")
			match(fmt.Sprintf("extras-%d-old", lib.folder.ID))
			lib.scan("attach extras")

			rematched := fmt.Sprintf("extras-%d-new", lib.folder.ID)
			rematch := sync.OnceFunc(func() { match(rematched) })
			images := &extraImageCache{}
			if tc.query == "" {
				images.during = rematch
				for _, name := range []string{"One", "Two"} {
					writeTestFile(t, filepath.Join(lib.root, "Film (2020)", name+"-trailer.jpg"), name)
				}
			}
			scan := lib.scanner
			if tc.query != "" {
				scan = newHookedScanner(t, probe, tc.query, rematch)
			}
			scan.imageCacher = images
			if _, err := scan.ScanFolder(t.Context(), lib.folder); err != nil {
				t.Fatal(err)
			}
			got := lib.lines("owners", `SELECT e.parent_id FROM media_extras e JOIN media_files f ON f.extra_id = e.content_id WHERE f.media_folder_id = $1`)
			if !slices.Equal(got, []string{rematched, rematched}) {
				t.Errorf("owners = %v, want %s for both extras", got, rematched)
			}
		})
	}
}
