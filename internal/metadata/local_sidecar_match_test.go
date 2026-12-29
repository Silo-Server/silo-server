package metadata_test

// A match records the local sidecar files it read, so the next scan applies
// any later edit instead of taking it as the item's baseline. The tests drive
// real initial matches with the real NFO provider and the harness's in-memory
// sidecar store, and edit files at the stages the matcher's test hook names.

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
)

const matchMovieID = "local-film"

type matchMovie struct {
	x     *metadata.NFOSeriesHarness
	root  string
	dir   string
	video string
}

func newMatchMovie(t *testing.T) *matchMovie {
	t.Helper()
	root := filepath.Join(t.TempDir(), "movies")
	dir := filepath.Join(root, "Film (2020)")
	f := &matchMovie{
		x:     metadata.NewNFOSeriesHarness(),
		root:  root,
		dir:   dir,
		video: filepath.Join(dir, "Film (2020).mkv"),
	}
	writeFixtureFile(t, f.video, "video")
	writeFixtureFile(t, f.nfoPath(), movieNFO("Film NFO v1", "Plot v1", ""))
	if err := f.x.SeedPendingItem(matchMovieID, "Film", "movie"); err != nil {
		t.Fatalf("seed pending item: %v", err)
	}
	f.x.SeedSeriesFile(1, sidecarFolderID, f.video, dir, matchMovieID)
	f.x.UseLocalSidecars(sidecarFolderID, nfo.NewProvider())
	return f
}

func (f *matchMovie) nfoPath() string { return filepath.Join(f.dir, "movie.nfo") }

// edit replaces the movie's NFO with a second version.
func (f *matchMovie) edit(t *testing.T) {
	t.Helper()
	writeNewerFile(t, f.nfoPath(), movieNFO("Film NFO v2", "Plot v2", ""))
}

// match runs the initial match of the pending item, as a background match
// outside a scan does.
func (f *matchMovie) match(t *testing.T) {
	t.Helper()
	result, err := f.x.Service().ProcessWithProviders(context.Background(), metadata.ProcessRequest{
		ContentID: matchMovieID,
		FolderID:  strconv.Itoa(sidecarFolderID),
		Hints: &metadata.MatchHints{
			Title:                     "Film",
			Year:                      2020,
			Type:                      "movie",
			FilePath:                  f.video,
			RepresentativeFilePath:    f.video,
			ObservedRootPath:          f.dir,
			AllGroupFilePaths:         []string{f.video},
			PrimarySidecarSearchPaths: []string{f.dir},
		},
		Language: "en",
		Mode:     metadata.ModeInitialMatch,
	}, []metadata.Provider{nfo.NewProvider()})
	if err != nil || result == nil || !result.Updated || result.ContentID != matchMovieID {
		t.Fatalf("initial match = %#v, %v; want %s matched in place", result, err, matchMovieID)
	}
}

func (f *matchMovie) wantTitle(t *testing.T, want string) {
	t.Helper()
	if got := f.title(t); got != want {
		t.Fatalf("title = %q, want %q", got, want)
	}
}

func (f *matchMovie) scan(t *testing.T) int {
	t.Helper()
	return scanFolder(t, f.x, sidecarFolderID, f.root, f.root, f.dir)
}

func (f *matchMovie) title(t *testing.T) string {
	t.Helper()
	item, err := f.x.Item(matchMovieID)
	if err != nil {
		t.Fatalf("load item: %v", err)
	}
	return item.Title
}

func (f *matchMovie) fingerprint() string {
	return f.x.LocalSidecarFingerprint(sidecarFolderID, metadata.RefreshTargetItem, matchMovieID)
}

func TestMatchRecordsLocalSidecars(t *testing.T) {
	t.Run("an edit after the match is applied by the next scan", func(t *testing.T) {
		f := newMatchMovie(t)
		f.match(t)
		f.wantTitle(t, "Film NFO v1")
		if f.fingerprint() == "" {
			t.Fatal("the match recorded no fingerprint")
		}

		f.edit(t)
		if n := f.scan(t); n != 1 {
			t.Fatalf("scan after the edit re-applied %d items, want 1", n)
		}
		if got := f.title(t); got != "Film NFO v2" {
			t.Fatalf("title = %q, want Film NFO v2", got)
		}
		if n := f.scan(t); n != 0 {
			t.Fatalf("next scan re-applied %d items, want 0", n)
		}
	})

	t.Run("the check of one item applies it too", func(t *testing.T) {
		f := newMatchMovie(t)
		f.match(t)
		f.wantTitle(t, "Film NFO v1")

		f.edit(t)
		if _, err := f.x.Service().CheckLocalSidecarTarget(context.Background(), metadata.RefreshTargetItem, matchMovieID); err != nil {
			t.Fatalf("CheckLocalSidecarTarget: %v", err)
		}
		if got := f.title(t); got != "Film NFO v2" {
			t.Fatalf("title = %q, want Film NFO v2", got)
		}
	})

	t.Run("a scan right after the item commits applies an edit made after the match read", func(t *testing.T) {
		f := newMatchMovie(t)
		var scanned int
		f.x.AtMatchSidecarStage(metadata.AfterMatchItemCommit, func() {
			f.edit(t)
			scanned = f.scan(t)
		})
		f.match(t)
		if scanned != 1 {
			t.Fatalf("scan between the commit and the end of the match re-applied %d items, want 1", scanned)
		}
		f.wantTitle(t, "Film NFO v2")
	})

	t.Run("an edit between the last read and the second stamp is applied and not recorded", func(t *testing.T) {
		f := newMatchMovie(t)
		f.x.AtMatchSidecarStage(metadata.BeforeSecondMatchStamp, func() { f.edit(t) })
		f.match(t)
		f.wantTitle(t, "Film NFO v1")

		if n := f.scan(t); n != 1 {
			t.Fatalf("scan after the edit re-applied %d items, want 1", n)
		}
		if got := f.title(t); got != "Film NFO v2" {
			t.Fatalf("title = %q, want Film NFO v2", got)
		}
	})

	t.Run("a higher-priority NFO moved aside during the match and put back is applied", func(t *testing.T) {
		f := newMatchMovie(t)
		preferred := filepath.Join(f.dir, "Film (2020).nfo")
		aside := filepath.Join(f.root, "aside.nfo")
		writeFixtureFile(t, preferred, movieNFO("Film NFO Preferred", "Plot preferred", ""))
		f.x.AtMatchSidecarStage(metadata.AfterFirstMatchStamp, func() {
			if err := os.Rename(preferred, aside); err != nil {
				t.Fatalf("move the NFO aside: %v", err)
			}
		})
		f.match(t)
		f.wantTitle(t, "Film NFO v1")
		// A rename keeps the file's size and time, so it matches the first stamp
		// again.
		if err := os.Rename(aside, preferred); err != nil {
			t.Fatalf("put the NFO back: %v", err)
		}

		if n := f.scan(t); n != 1 {
			t.Fatalf("scan after the NFO came back re-applied %d items, want 1", n)
		}
		if got := f.title(t); got != "Film NFO Preferred" {
			t.Fatalf("title = %q, want the preferred NFO's", got)
		}
	})
}

type matchSeries struct {
	x      *metadata.NFOSeriesHarness
	local  *countingNFO
	root   string
	season [3]string
	files  []string
}

const matchSeriesID = "local-p90x"

func newMatchSeries(t *testing.T) *matchSeries {
	t.Helper()
	root, files := buildFitnessFixture(t)
	f := &matchSeries{x: metadata.NewNFOSeriesHarness(), local: &countingNFO{Provider: nfo.NewProvider()}, root: root, files: files}
	f.season[1], f.season[2] = filepath.Join(root, "Season 01"), filepath.Join(root, "Season 02")
	if err := f.x.SeedPendingItem(matchSeriesID, "P90X", "series"); err != nil {
		t.Fatalf("seed pending item: %v", err)
	}
	for i, path := range files {
		f.x.SeedSeriesFile(100+i, sidecarFolderID, path, root, matchSeriesID)
	}
	f.x.UseLocalSidecars(sidecarFolderID, f.local)
	return f
}

func (f *matchSeries) match(t *testing.T) {
	t.Helper()
	result, err := f.x.Service().Process(t.Context(), metadata.ProcessRequest{
		ContentID: matchSeriesID,
		FolderID:  strconv.Itoa(sidecarFolderID),
		Hints: &metadata.MatchHints{
			Title:                     "P90X",
			Type:                      "series",
			FilePath:                  f.files[0],
			RepresentativeFilePath:    f.files[0],
			AllGroupFilePaths:         f.files,
			PrimarySidecarSearchPaths: []string{f.root},
		},
		Language: "en",
		Mode:     metadata.ModeInitialMatch,
	})
	if err != nil || result == nil || !result.Updated {
		t.Fatalf("initial match = %#v, %v; want the series matched", result, err)
	}
}

func (f *matchSeries) scan(t *testing.T) int { return scanSeries(t, f.x, f.root) }

func (f *matchSeries) fingerprint(targetType, contentID string) string {
	return f.x.LocalSidecarFingerprint(sidecarFolderID, targetType, contentID)
}

// A check right after a match finds nothing to apply when no file changed, so
// the match and the check fingerprint the same files, and every season and
// episode the match created is recorded.
func TestMatchThenCheckAgree(t *testing.T) {
	t.Run("movie", func(t *testing.T) {
		f := newMatchMovie(t)
		f.match(t)
		if n := f.scan(t); n != 0 {
			t.Fatalf("scan re-applied %d items, want 0", n)
		}
	})

	t.Run("series", func(t *testing.T) {
		f := newMatchSeries(t)
		f.match(t)
		if got := f.fingerprint(metadata.RefreshTargetItem, matchSeriesID); got == "" {
			t.Fatal("the series has no record")
		}
		if n := f.scan(t); n != 0 {
			t.Fatalf("scan re-applied %d items, want 0", n)
		}
		seasons, episodes := f.x.Seasons(matchSeriesID), f.x.Episodes(matchSeriesID)
		if len(seasons) == 0 || len(episodes) == 0 {
			t.Fatalf("seasons = %d, episodes = %d, want both matched", len(seasons), len(episodes))
		}
		for _, season := range seasons {
			if got := f.fingerprint(metadata.RefreshTargetSeason, season.ContentID); got == "" {
				t.Errorf("season %d has no record", season.SeasonNumber)
			}
		}
		for _, episode := range episodes {
			if got := f.fingerprint(metadata.RefreshTargetEpisode, episode.ContentID); got == "" {
				t.Errorf("episode S%dE%d has no record", episode.SeasonNumber, episode.EpisodeNumber)
			}
		}
	})
}
