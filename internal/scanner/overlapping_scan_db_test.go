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
)

// overlap runs other once in the middle of the first new file that s imports.
func overlap(s *Scanner, other func(ctx context.Context)) {
	s.SetWorkers(1)
	ran := false
	s.markerFetcher = func(ctx context.Context, _ string) *IntroCreditsMarkers {
		if !ran {
			ran = true
			other(ctx)
		}
		return nil
	}
}

// Two scans can reach the same new files together. The one that comes second,
// before or after it probed a file, has nothing left to do, which is no error.
// A file the other scan identified differently is one. Either way it leaves the
// other scan's rows alone, and the summaries of a film it never saw.
func TestOverlappingScansOfNewFilesDB(t *testing.T) {
	pool := newScannerTestPool(t)
	const films = 2
	type outcome struct {
		unchanged, errors int
		err               error
	}
	result := func(r *ScanResult, err error) outcome {
		if err != nil {
			return outcome{err: err}
		}
		return outcome{unchanged: r.Unchanged, errors: r.Errors}
	}
	for _, scan := range []struct {
		name  string
		files int
		run   func(lib *batchedScanLibrary, set, film string) outcome
	}{
		{"library", films, func(lib *batchedScanLibrary, _, _ string) outcome {
			return result(lib.scanner.ScanFolder(t.Context(), lib.folder))
		}},
		{"folder during a full scan", films, func(lib *batchedScanLibrary, set, _ string) outcome {
			inventory, err := lib.scanner.fileRepo.holdFullScanInventory(t.Context(), lib.folder.ID)
			if err != nil {
				return outcome{err: err}
			}
			defer func() { _ = inventory.Release(t.Context()) }()
			return result(lib.scanner.ScanSubtree(t.Context(), lib.folder, set))
		}},
		{"file", 1, func(lib *batchedScanLibrary, _, film string) outcome {
			err := lib.scanner.ScanFile(t.Context(), film, lib.folder)
			if errors.Is(err, errScanIdentityChanged) {
				return outcome{errors: 1}
			}
			return outcome{unchanged: 1, err: err}
		}},
	} {
		for _, conflict := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, conflict %v", scan.name, conflict), func(t *testing.T) {
				lib := newBatchedScanLibrary(t, pool, "movies", []string{"Set/Film (2020)/Film (2020).mkv", "Set/Other (2021)/Other (2021).mkv"}, 500)
				set := filepath.Join(lib.root, "Set")
				film := filepath.Join(set, "Film (2020)/Film (2020).mkv")
				stateOf := func(step string) []string {
					state := lib.lines(step, `SELECT concat_ws(' ', id, file_path, content_group_key, updated_at, missing_since) FROM media_files WHERE media_folder_id = $1 ORDER BY id`)
					if !conflict {
						// A scan repairs summaries that don't fit the edited rows.
						state = append(state, lib.snapshot(step)...)
					}
					return state
				}
				var before []string
				overlap(lib.scanner, func(ctx context.Context) {
					writeRelinkTestMedia(t, filepath.Join(set, "Late (2022)/Late (2022).mkv"), 9)
					other := NewScanner(NewFileRepository(pool), "", nil, 2, false, time.Hour)
					stored, err := other.ScanSubtree(ctx, lib.folder, set)
					if err == nil && conflict {
						_, err = pool.Exec(ctx, `UPDATE media_files SET content_group_key = 'another film ' || id WHERE media_folder_id = $1`, lib.folder.ID)
					}
					if err != nil || stored.New != films+1 {
						t.Errorf("the other scan = %+v, %v; want %d new files", stored, err, films+1)
					}
					before = stateOf("before")
				})
				want := outcome{unchanged: scan.files}
				if conflict {
					want = outcome{errors: scan.files}
				}
				if got := scan.run(lib, set, film); got != want {
					t.Errorf("the scan = %+v, want %+v", got, want)
				}
				if after := stateOf("after"); !slices.Equal(after, before) {
					t.Errorf("catalog = %q, want it as the other scan left it: %q", after, before)
				}
			})
		}
	}
}

// A file that another scan stored first is no error, but it still makes a scan
// check that the library is there before it marks other files missing.
func TestOverlappingScanChecksLibraryAgainDB(t *testing.T) {
	pool := newScannerTestPool(t)
	lib := newBatchedScanLibrary(t, pool, "movies", []string{"Old (2020)/Old (2020).mkv"}, 500)
	lib.scan("first")
	if err := os.RemoveAll(filepath.Join(lib.root, "Old (2020)")); err != nil {
		t.Fatal(err)
	}
	film := filepath.Join(lib.root, "New (2021)/New (2021).mkv")
	writeRelinkTestMedia(t, film, 2)
	overlap(lib.scanner, func(ctx context.Context) {
		other := NewScanner(NewFileRepository(pool), "", nil, 1, false, time.Hour)
		if err := other.ScanFile(ctx, film, lib.folder); err != nil {
			t.Error(err)
		}
	})
	offline := false
	result, err := lib.scanner.ScanFolder(WithProgressReporter(t.Context(), func(u ProgressUpdate) {
		if u.Phase == "reconciling" && !offline {
			offline = true
			if err := os.Rename(lib.root, filepath.Join(t.TempDir(), "offline")); err != nil {
				t.Error(err)
			}
		}
	}), lib.folder)
	if err != nil || !offline || result.Unchanged != 1 || result.Missing != 0 || result.MissingSkippedProtected != 1 {
		t.Fatalf("scan = %+v, %v; want the new film unchanged and the old one kept while the library is offline", result, err)
	}
}

// The other scan can store a file just before its subtitle arrives. A scan that
// found the subtitle must not report that there was nothing left to do.
func TestOverlappingScanReportsMissedSubtitleDB(t *testing.T) {
	pool := newScannerTestPool(t)
	lib := newBatchedScanLibrary(t, pool, "movies", []string{"Film (2020)/Film (2020).mkv"}, 500)
	film := filepath.Join(lib.root, "Film (2020)/Film (2020).mkv")
	subtitle := filepath.Join(lib.root, "Film (2020)/Film (2020).en.srt")
	if err := os.WriteFile(subtitle, []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	overlap(lib.scanner, func(ctx context.Context) {
		if err := os.Remove(subtitle); err != nil {
			t.Error(err)
		}
		if err := NewScanner(NewFileRepository(pool), "", nil, 1, false, time.Hour).ScanFile(ctx, film, lib.folder); err != nil {
			t.Error(err)
		}
	})
	if err := lib.scanner.ScanFile(t.Context(), film, lib.folder); !errors.Is(err, errScanIdentityChanged) {
		t.Fatalf("scan = %v, want an error while the subtitle it found isn't stored", err)
	}
}
