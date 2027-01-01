package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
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
		return lib.lines(column, `SELECT e.`+column+`::text FROM media_extras e JOIN media_files f ON f.extra_id = e.content_id WHERE f.media_folder_id = $1 ORDER BY f.file_path`)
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

	// A rematch, or a replaced file, while the scan is still busy with an extra
	// that changed.
	trailer, featurette := filepath.Join(lib.root, film+"-trailer.mkv"), filepath.Join(lib.root, "Film (2020)/Extras/making-of.mkv")
	touch := func(path string, after time.Duration) {
		t.Helper()
		later := time.Now().Add(after)
		if err := os.Chtimes(path, later, later); err != nil {
			t.Fatal(err)
		}
	}
	for i, tc := range []struct {
		name, changed, other string
		change, meanwhile    func()
	}{
		{"file", trailer, featurette, func() { touch(trailer, time.Hour) }, nil},
		{"title", featurette, trailer, func() {
			exec(`UPDATE media_extras SET title = 'Old' WHERE content_id = (SELECT extra_id FROM media_files WHERE file_path = $1)`, featurette)
		}, nil},
		// The other one's file is replaced too, after the scan first looked at it.
		{"file and then the other", featurette, trailer, func() { touch(featurette, 2*time.Hour) }, func() { touch(trailer, 3*time.Hour) }},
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
		if tc.meanwhile != nil {
			tc.meanwhile()
		} else {
			match(item)
		}
		if err := errors.Join(lock.Rollback(t.Context()), <-scanned); err != nil {
			t.Fatal(err)
		}
		if got := lib.lines(tc.name, `SELECT e.parent_id FROM media_extras e JOIN media_files f ON f.extra_id = e.content_id
			WHERE f.media_folder_id = $1 AND f.file_path = '`+tc.other+`'`); tc.meanwhile == nil && !slices.Equal(got, []string{item}) {
			t.Errorf("changed %s: owner of the other extra = %v, want %s", tc.name, got, item)
		}
		lib.requireScannedFile("changed "+tc.name, tc.other)
	}
}

// extraImageCache stands in for the image cache: the stored picture is the
// file's contents.
type extraImageCache struct {
	scannerImageCacher
	reads  []string
	during func() // runs while a picture is being stored
}

func (c *extraImageCache) CacheExtraStill(_ context.Context, data []byte, _ string) (string, string, error) {
	c.reads = append(c.reads, string(data))
	if c.during != nil {
		c.during()
	}
	return string(data), "", nil
}

// linkFilms makes item the owner of every film file in the library.
func (l *batchedScanLibrary) linkFilms(item string) {
	l.t.Cleanup(func() {
		_, _ = l.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, item)
	})
	for _, statement := range []string{
		`INSERT INTO media_items (content_id, type, title, status) SELECT $2, 'movie', 'Film', 'matched' WHERE $1 > 0`,
		`UPDATE media_files SET content_id = $2 WHERE media_folder_id = $1 AND extra_id IS NULL`,
	} {
		if _, err := l.pool.Exec(context.Background(), statement, l.folder.ID, item); err != nil {
			l.t.Error(err)
		}
	}
}

// Each extra shows the picture beside its own file. A scan reads a picture
// only when it is new, and clears only the ones whose files are gone, also when
// one goes while another is being stored.
func TestExtrasKeepTheirOwnPicturesDB(t *testing.T) {
	pool := newScannerTestPool(t)
	const film = "Film (2020)/Film (2020)"
	names := []string{film + ".mkv"}
	for i := range 6 {
		names = append(names, fmt.Sprintf("Film (2020)/Clip %d-trailer.mkv", i))
	}
	lib := newBatchedScanLibrary(t, pool, "movies", names, 500)
	lib.scanner.ffprobePath = writeNoVideoTestProbe(t).path
	images := &extraImageCache{}
	lib.scanner.imageCacher = images
	picture := func(i int) string { return filepath.Join(lib.root, fmt.Sprintf("Film (2020)/Clip %d-trailer.jpg", i)) }
	write := func(i int, contents string) {
		t.Helper()
		if err := os.WriteFile(picture(i), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(i int) {
		t.Helper()
		if err := os.Remove(picture(i)); err != nil {
			t.Error(err)
		}
	}
	for _, i := range []int{0, 1, 3, 4, 5} {
		write(i, fmt.Sprintf("picture %d", i))
	}
	lib.scan("first scan")
	lib.linkFilms(fmt.Sprintf("extra-pictures-%d", lib.folder.ID))
	for _, step := range []struct {
		name   string
		before func()
		reads  int
		want   [6]string
	}{
		{"attach", nil, 5, [6]string{"picture 0", "picture 1", "", "picture 3", "picture 4", "picture 5"}},
		{"unchanged", nil, 0, [6]string{"picture 0", "picture 1", "", "picture 3", "picture 4", "picture 5"}},
		{"one removed", func() { remove(3) }, 0, [6]string{"picture 0", "picture 1", "", "", "picture 4", "picture 5"}},
		{"one replaced, and another removed meanwhile", func() {
			write(0, "another picture 0")
			images.during = func() { remove(5) }
		}, 1, [6]string{"another picture 0", "picture 1", "", "", "picture 4", ""}},
	} {
		if step.before != nil {
			step.before()
		}
		images.reads = nil
		lib.scan(step.name)
		var want []string
		for i, stored := range step.want {
			want = append(want, fmt.Sprintf("Clip %d-trailer.mkv %s", i, stored))
		}
		got := lib.lines("pictures", `SELECT regexp_replace(f.file_path, '.*/', '') || ' ' || e.still_path AS picture
			FROM media_extras e JOIN media_files f ON f.extra_id = e.content_id WHERE f.media_folder_id = $1 ORDER BY 1`)
		if !slices.Equal(got, want) || len(images.reads) != step.reads {
			t.Errorf("%s: pictures = %q, read %d; want %q, read %d", step.name, got, len(images.reads), want, step.reads)
		}
	}
}

// storedExtrasQuery reads the stored extras in a batch, after the scan looked at
// their files and before it looks at their pictures and owners.

// requireScannedFile fails unless the row of the file at path describes it as it
// is on disk now.
func (l *batchedScanLibrary) requireScannedFile(step, path string) {
	l.t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		l.t.Fatal(err)
	}
	var scannedAs time.Time
	if err := l.pool.QueryRow(l.t.Context(), `SELECT file_modified_at FROM media_files WHERE file_path = $1`, path).Scan(&scannedAs); err != nil {
		l.t.Fatal(err)
	}
	if !sameFileModifiedAt(&scannedAs, info.ModTime()) {
		l.t.Errorf("%s: the row of %s has its file from %v, want %v", step, filepath.Base(path), scannedAs, info.ModTime())
	}
}

// storedExtrasQuery reads the stored extras in a batch: first before the scan
// looks at their pictures, if it stores any, then before it looks up their owners.
const storedExtrasQuery = "FROM media_extras WHERE content_id = ANY"

// A scan that checks extras whose files did not change must notice what happens
// to them meanwhile. After a rematch, the clean-up at the end of the scan
// deletes what still belongs to the old item.
func TestChangesWhileCheckingUnchangedExtrasDB(t *testing.T) {
	for _, tc := range []struct {
		name    string
		query   string // the change happens before this query, or else while the first picture is stored
		replace bool   // the change is a new file for the second extra, or else a rematch
	}{
		{name: "rematch while a new picture is stored"},
		// This one holds the batch to its order, stored extras before owners. A
		// scan that looks the owners up first misses the rematch.
		{name: "rematch before the stored extras are read", query: storedExtrasQuery},
		{name: "video replaced while a new picture is stored", replace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := newScannerTestPool(t)
			lib := newBatchedScanLibrary(t, pool, "movies", []string{"Film (2020)/Film (2020).mkv", "Film (2020)/One-trailer.mkv", "Film (2020)/Two-trailer.mkv"}, 500)
			probe := writeNoVideoTestProbe(t).path
			lib.scanner.ffprobePath = probe
			lib.scan("first scan")
			owner, second := fmt.Sprintf("extras-%d-old", lib.folder.ID), filepath.Join(lib.root, "Film (2020)", "Two-trailer.mkv")
			lib.linkFilms(owner)
			lib.scan("attach extras")

			happened := false
			change := sync.OnceFunc(func() {
				happened = true
				if !tc.replace {
					owner = fmt.Sprintf("extras-%d-new", lib.folder.ID)
					lib.linkFilms(owner)
					return
				}
				later := time.Now().Add(time.Hour)
				if err := os.Chtimes(second, later, later); err != nil {
					t.Error(err)
				}
			})
			scan := lib.scanner
			if tc.query != "" {
				scan = newHookedScanner(t, probe, tc.query, change)
			} else {
				scan.imageCacher = &extraImageCache{during: change}
				for _, name := range []string{"One", "Two"} {
					writeTestFile(t, filepath.Join(lib.root, "Film (2020)", name+"-trailer.jpg"), name)
				}
			}
			if _, err := scan.ScanFolder(t.Context(), lib.folder); err != nil {
				t.Fatal(err)
			}
			if !happened {
				t.Fatal("the scan never reached the moment of the change")
			}
			got := lib.lines("owners", `SELECT e.parent_id FROM media_extras e JOIN media_files f ON f.extra_id = e.content_id WHERE f.media_folder_id = $1`)
			if !slices.Equal(got, []string{owner, owner}) {
				t.Errorf("owners = %v, want %s for both extras", got, owner)
			}
			lib.requireScannedFile(tc.name, second)
		})
	}
}

// When a share goes away during a scan, every picture on it looks deleted. The
// stored ones must survive that, while one deleted from beside its file goes.
func TestExtraPicturesSurviveALostShareDB(t *testing.T) {
	pool := newScannerTestPool(t)
	lib := newBatchedScanLibrary(t, pool, "movies", []string{"Film (2020)/Film (2020).mkv", "Film (2020)/One-trailer.mkv", "Film (2020)/Two-trailer.mkv"}, 500)
	probe := writeNoVideoTestProbe(t).path
	lib.scanner.ffprobePath = probe
	lib.scanner.imageCacher = &extraImageCache{}
	picture := func(name string) string { return filepath.Join(lib.root, "Film (2020)", name+"-trailer.jpg") }
	for _, name := range []string{"One", "Two"} {
		writeTestFile(t, picture(name), name)
	}
	pictures := func() []string {
		return lib.lines("pictures", `SELECT e.still_path FROM media_extras e JOIN media_files f ON f.extra_id = e.content_id WHERE f.media_folder_id = $1 ORDER BY f.file_path`)
	}
	lib.scan("first scan")
	lib.linkFilms(fmt.Sprintf("extras-%d-pictures", lib.folder.ID))
	lib.scan("attach extras")
	if got := pictures(); !slices.Equal(got, []string{"One", "Two"}) {
		t.Fatalf("pictures = %q before the share goes away", got)
	}

	away, gone := lib.root+"-away", false
	scan := newHookedScanner(t, probe, storedExtrasQuery, func() {
		gone = true
		// An unmounted share leaves an empty folder.
		if err := errors.Join(os.Rename(lib.root, away), os.Mkdir(lib.root, 0o700)); err != nil {
			t.Error(err)
		}
	})
	scan.imageCacher = lib.scanner.imageCacher
	if _, err := scan.ScanFolder(t.Context(), lib.folder); err != nil {
		t.Fatal(err)
	}
	if !gone {
		t.Fatal("the scan never reached the moment the share goes away")
	}
	if got := pictures(); !slices.Equal(got, []string{"One", "Two"}) {
		t.Errorf("pictures = %q after the share went away, want both", got)
	}

	if err := errors.Join(os.Remove(lib.root), os.Rename(away, lib.root), os.Remove(picture("One"))); err != nil {
		t.Fatal(err)
	}
	lib.scan("one picture deleted")
	if got := pictures(); !slices.Equal(got, []string{"", "Two"}) {
		t.Errorf("pictures = %q after one was deleted, want only the other", got)
	}
}

// hangingPictures answers for the pictures under root as a share that stopped
// responding: a look at one ends only with its context or once release is closed.
type hangingPictures struct {
	fspath.RelayedSources
	root    string
	looks   chan struct{}
	release chan struct{}
}

func (h hangingPictures) Owns(name string) bool {
	return h.root != "" && strings.HasPrefix(name, h.root) && strings.HasSuffix(name, ".jpg")
}

func (h hangingPictures) Stat(ctx context.Context, _ string) (os.FileInfo, error) {
	h.looks <- struct{}{}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-h.release:
		return nil, os.ErrNotExist
	}
}

func (hangingPictures) GuardArgs(_ bool, args []string) []string { return args }
func (hangingPictures) Redact(s string) string                   { return s }

// A scan looks at as many pictures at once as it has workers, here two.
// Canceling it must not wait for them on a share that hangs.
func TestCanceledScanLeavesHangingPicturesDB(t *testing.T) {
	pool := newScannerTestPool(t)
	lib := newBatchedScanLibrary(t, pool, "movies", []string{"Film (2020)/Film (2020).mkv", "Film (2020)/One-trailer.mkv", "Film (2020)/Two-trailer.mkv", "Film (2020)/Three-trailer.mkv"}, 500)
	lib.scanner.ffprobePath = writeNoVideoTestProbe(t).path
	lib.scanner.imageCacher = &extraImageCache{}
	for _, name := range []string{"One", "Two", "Three"} {
		writeTestFile(t, filepath.Join(lib.root, "Film (2020)", name+"-trailer.jpg"), name)
	}
	lib.scan("first scan")
	lib.linkFilms(fmt.Sprintf("extras-%d-hanging", lib.folder.ID))
	lib.scan("attach extras")

	share := hangingPictures{root: lib.root, looks: make(chan struct{}, 10), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(share.release) })
	fspath.RegisterRelayedSources(share)
	t.Cleanup(func() {
		release()
		fspath.RegisterRelayedSources(hangingPictures{})
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	scanned := make(chan error, 1)
	go func() {
		_, err := lib.scanner.ScanFolder(ctx, lib.folder)
		scanned <- err
	}()
	for range 2 {
		select {
		case <-share.looks:
		case <-time.After(30 * time.Second):
			t.Fatal("the scan did not look at both pictures at once")
		}
	}
	cancel()
	select {
	case err := <-scanned:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("canceled scan returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the canceled scan waits for the pictures")
		release()
		<-scanned
	}
	if more := len(share.looks); more != 0 {
		t.Errorf("the scan looked at %d pictures at once, want 2", 2+more)
	}
}
