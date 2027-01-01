package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A folder scan can store a new subtitle while a full scan is between its walk
// and that video. When the full scan then rewrites the video's row, it must not
// take the walk's older word that there is no subtitle.
func TestFullScanKeepsSubtitleStoredSinceItsWalkDB(t *testing.T) {
	pool := newScannerTestPool(t)
	for _, tc := range []struct {
		name    string
		changed bool // the video itself; otherwise only its probe data is missing
	}{{"changed video", true}, {"video without probe data", false}} {
		t.Run(tc.name, func(t *testing.T) {
			lib := newBatchedScanLibrary(t, pool, "movies", []string{"A (2020)/A (2020).mkv", "B (2021)/B (2021).mkv"}, 500)
			dir := filepath.Join(lib.root, "B (2021)")
			film := filepath.Join(dir, "B (2021).mkv")
			// The walk doesn't keep a listing over a quarter of its cache.
			for i := range walkListingsMaxBytes/4/(walkListingsEntryBytes+240) + 1 {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%0236d.txt", i)), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			lib.scan("first")
			if tc.changed {
				later := time.Now().Add(time.Hour)
				for _, path := range []string{filepath.Join(lib.root, "A (2020)/A (2020).mkv"), film} {
					if err := os.Chtimes(path, later, later); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				lib.scanner.ffprobePath = writeNoVideoTestProbe(t).path
			}
			subtitles := func() (n int) {
				if err := pool.QueryRow(t.Context(), `SELECT COALESCE(jsonb_array_length(external_subtitles::jsonb), 0) FROM media_files WHERE file_path = $1`, film).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			lib.scanner.SetWorkers(1)
			stored := 0
			lib.scanner.markerFetcher = func(ctx context.Context, _ string) *IntroCreditsMarkers {
				if stored == 0 {
					if err := os.WriteFile(strings.TrimSuffix(film, ".mkv")+".en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), 0o600); err != nil {
						t.Error(err)
					}
					if _, err := NewScanner(NewFileRepository(pool), "", nil, 1, false, time.Hour).ScanSubtree(ctx, lib.folder, dir); err != nil {
						t.Error(err)
					}
					stored = subtitles()
				}
				return nil
			}
			lib.scan("full")
			if stored != 1 || subtitles() != 1 {
				t.Fatalf("the folder scan stored %d subtitles and the full scan left %d, want 1 and 1", stored, subtitles())
			}
		})
	}
}
