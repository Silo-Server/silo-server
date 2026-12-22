package scanner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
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

func TestScanFileRechecksSidecarWriteAfterConcurrentScanDB(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change string
	}{
		{"older inventory marked the file missing", "missing_since = NOW()"},
		{"another scan saw different bytes", "file_size = file_size + 1"},
		{"another scan saw a different modification time", "file_modified_at = file_modified_at - interval '1 minute'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			lib, probe, movie, sub := newSidecarRescanLibrary(t)
			runs := probe.runs(t, movie)
			writeTestFile(t, sub, "1\n00:00:01,000 --> 00:00:02,000\nHi\n")
			// The scoped scan read the present row and found a new subtitle.
			// Change the catalog after its stat, just before it writes.
			ran := false
			scan := newHookedScanner(t, probe.path, "UPDATE media_files SET media_folder_id", func() {
				ran = true
				if _, err := lib.pool.Exec(ctx, "UPDATE media_files SET "+tc.change+" WHERE file_path = $1", movie); err != nil {
					t.Fatal(err)
				}
			})
			if err := scan.ScanFile(ctx, movie, lib.folder); err != nil {
				t.Fatal(err)
			}
			stored, err := scan.fileRepo.GetByPath(ctx, movie)
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(movie)
			if err != nil {
				t.Fatal(err)
			}
			if !ran || stored.MissingSince != nil || stored.FileSize != info.Size() ||
				!sameFileModifiedAt(stored.FileModifiedAt, info.ModTime()) || probe.runs(t, movie) == runs {
				t.Fatalf("concurrent change ran=%v, missing=%v, size=%d, mtime=%v, new probes=%d",
					ran, stored.MissingSince, stored.FileSize, stored.FileModifiedAt, probe.runs(t, movie)-runs)
			}
			if len(stored.ExternalSubtitles) != 1 || stored.ExternalSubtitles[0].Path != sub {
				t.Fatalf("stored subtitles = %v, want %s", stored.ExternalSubtitles, sub)
			}
		})
	}
}

func TestSidecarRescanRepairsLegacyVideoTracksDB(t *testing.T) {
	const missingColorRange = `[{"codec":"hevc"}]`
	for _, tc := range []struct {
		name       string
		tracks     string
		singleFile bool
	}{
		{"Dolby Vision provenance", `[{"codec":"hevc","dv_profile":5,"color_range":"tv"}]`, true},
		{"color range in file scan", missingColorRange, true},
		{"color range in folder scan", missingColorRange, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			lib, probe, movie, sub := newSidecarRescanLibrary(t)
			runs := probe.runs(t, movie)
			if _, err := lib.pool.Exec(ctx, `UPDATE media_files SET codec_video = 'hevc',
				video_tracks = $2::jsonb WHERE file_path = $1`, movie, tc.tracks); err != nil {
				t.Fatal(err)
			}
			rescan := func() {
				t.Helper()
				if !tc.singleFile {
					lib.scan("folder rescan")
				} else if err := lib.scanner.ScanFile(ctx, movie, lib.folder); err != nil {
					t.Fatal(err)
				}
			}
			if tc.tracks == missingColorRange {
				rescan()
				if probe.runs(t, movie) != runs {
					t.Fatal("an absent color range alone triggered a probe")
				}
			}
			writeTestFile(t, sub, "1\n00:00:01,000 --> 00:00:02,000\nHi\n")
			rescan()
			stored, err := lib.scanner.fileRepo.GetByPath(ctx, movie)
			if err != nil {
				t.Fatal(err)
			}
			if probe.runs(t, movie) == runs || stored.CodecVideo != "h264" || len(stored.ExternalSubtitles) != 1 {
				t.Fatalf("rescan left codec=%q, subtitles=%v, new probes=%d",
					stored.CodecVideo, stored.ExternalSubtitles, probe.runs(t, movie)-runs)
			}
		})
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
