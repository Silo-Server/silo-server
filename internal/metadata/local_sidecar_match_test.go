package metadata_test

// A match records the local sidecar files it read, so the next scan applies
// any later edit instead of taking it as the item's baseline. The tests drive
// real initial matches with the real NFO provider and the harness's in-memory
// sidecar store, and edit files at the stages the matcher's test hook names.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
	"github.com/Silo-Server/silo-server/internal/scanner"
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

func (f *matchSeries) episodeNFO(season int) string {
	return filepath.Join(f.season[season], fmt.Sprintf("P90X S0%dE01 - %s.nfo", season, map[int]string{1: "Chest and Back", 2: "Core"}[season]))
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

// dirs are the folders a full scan of the show lists.
func (f *matchSeries) dirs() []string { return []string{f.root, f.season[1], f.season[2]} }

func (f *matchSeries) fingerprint(targetType, contentID string) string {
	return f.x.LocalSidecarFingerprint(sidecarFolderID, targetType, contentID)
}

// episodeTitle is the title of the one episode of a season.
func (f *matchSeries) episodeTitle(t *testing.T, season int) string {
	t.Helper()
	for _, episode := range f.x.Episodes(matchSeriesID) {
		if episode.SeasonNumber == season && episode.EpisodeNumber == 1 {
			return episode.Title
		}
	}
	t.Fatalf("no episode S%dE1", season)
	return ""
}

func (f *matchSeries) episodeID(t *testing.T, season int) string {
	t.Helper()
	for _, episode := range f.x.Episodes(matchSeriesID) {
		if episode.SeasonNumber == season && episode.EpisodeNumber == 1 {
			return episode.ContentID
		}
	}
	t.Fatalf("no episode S%dE1", season)
	return ""
}

// episodesUnreadable is the real NFO provider whose episode files of one
// season fail to read while that season is set.
type episodesUnreadable struct {
	*nfo.Provider
	season atomic.Int64
}

func (p *episodesUnreadable) GetEpisodes(ctx context.Context, req metadata.EpisodesRequest) ([]metadata.EpisodeResult, error) {
	if int64(req.SeasonNumber) == p.season.Load() {
		return nil, fmt.Errorf("%w: reading the episode NFOs: input/output error", metadata.ErrLocalMetadataUnavailable)
	}
	return p.Provider.GetEpisodes(ctx, req)
}

func TestEnableEpisodeMetadataAfterMatch(t *testing.T) {
	for _, tc := range []struct {
		name             string
		scanBeforeEnable bool
	}{
		{"before the first scan", false},
		{"after a scan with episode metadata off", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMatchSeries(t)
			remote := &remoteEpisodeStubProvider{slug: "remote", episodes: map[int][]metadata.EpisodeResult{
				1: {{SeasonNumber: 1, EpisodeNumber: 1, Title: "Remote title"}},
			}}
			if err := f.x.SeedFallbackEpisode(matchSeriesID, "existing-episode", 2, 1, "Fallback"); err != nil {
				t.Fatal(err)
			}
			f.x.SetLevelChain(sidecarFolderID, "episode", remote)
			f.match(t)
			if got := f.episodeTitle(t, 1); got != "Remote title" {
				t.Fatalf("matched title = %q, want the provider's title", got)
			}

			if tc.scanBeforeEnable {
				f.scan(t)
				lookups := f.local.itemLookups.Load()
				f.scan(t)
				if f.local.itemLookups.Load() != lookups {
					t.Fatal("unchanged series checked again while episode metadata was off")
				}
			}
			f.x.SetLevelChain(sidecarFolderID, "episode", f.local, remote)
			if n := f.scan(t); n != 0 {
				t.Fatalf("enabling episode metadata reapplied %d items, want 0", n)
			}
			if got := f.episodeTitle(t, 1); got != "Remote title" {
				t.Fatalf("enabling episode metadata replaced the title with %q", got)
			}

			writeNewerFile(t, f.episodeNFO(1), editedEpisodeNFO)
			f.wantEditApplied(t)
		})
	}
}

func TestEnableEpisodeMetadataDuringMatch(t *testing.T) {
	f := newMatchSeries(t)
	remote := &remoteEpisodeStubProvider{slug: "remote", episodes: map[int][]metadata.EpisodeResult{
		1: {{SeasonNumber: 1, EpisodeNumber: 1, Title: "Remote title"}},
		2: {{SeasonNumber: 2, EpisodeNumber: 1, Title: "Untouched"}},
	}}
	f.x.SetLevelChain(sidecarFolderID, "episode", remote)
	f.x.AtMatchSidecarStage(metadata.AfterMatchItemCommit, func() {
		f.x.SetLevelChain(sidecarFolderID, "episode", nfo.NewProvider(), remote)
		f.scan(t)
	})
	f.match(t)
	writeNewerFile(t, f.episodeNFO(1), editedEpisodeNFO)
	f.wantEditApplied(t)
	if got := f.episodeTitle(t, 2); got != "Untouched" {
		t.Fatalf("activation replaced an unedited episode title with %q", got)
	}
}

func TestActivationDuringFallbackMatch(t *testing.T) {
	f := newMatchSeries(t)
	f.x.UseEpisodeLinker()
	f.x.SetLevelChain(sidecarFolderID, "episode")
	f.x.AtMatchSidecarStage(metadata.AfterMatchItemCommit, func() {
		f.x.SetLevelChain(sidecarFolderID, "episode", nfo.NewProvider())
		f.scan(t)
	})
	f.match(t)
	if got := f.episodeTitle(t, 1); got != "Episode 1" {
		t.Fatalf("fallback title = %q", got)
	}
	writeNewerFile(t, f.episodeNFO(1), editedEpisodeNFO)
	f.wantEditApplied(t)
	if got := f.episodeTitle(t, 2); got != "Episode 1" {
		t.Fatalf("untouched NFO replaced the fallback title with %q", got)
	}
}

func TestFailedActivationAfterRepeatedScans(t *testing.T) {
	f := newMatchSeries(t)
	remote := &remoteEpisodeStubProvider{slug: "remote", episodes: map[int][]metadata.EpisodeResult{
		1: {{SeasonNumber: 1, EpisodeNumber: 1, Title: "Remote title"}},
		2: {{SeasonNumber: 2, EpisodeNumber: 1, Title: "Untouched"}},
	}}
	episodes := &failingEpisodeStamp{Provider: nfo.NewProvider()}
	f.x.SetLevelChain(sidecarFolderID, "episode", remote)
	f.x.AtMatchSidecarStage(metadata.AfterMatchItemCommit, func() {
		f.x.SetLevelChain(sidecarFolderID, "episode", episodes, remote)
		f.scan(t)
		f.scan(t)
		episodes.fail = true
	})
	f.match(t)
	episodes.fail = false
	// Retry without a folder change, then edit just one episode.
	f.scan(t)
	if got := f.episodeTitle(t, 1); got != "Remote title" {
		t.Fatalf("retry replaced the remote title with %q", got)
	}
	writeNewerFile(t, f.episodeNFO(1), editedEpisodeNFO)
	f.wantEditApplied(t)
	if got := f.episodeTitle(t, 2); got != "Untouched" {
		t.Fatalf("untouched NFO replaced the remote title with %q", got)
	}
}

type failingEpisodeStamp struct {
	*nfo.Provider
	fail bool
}

func (p *failingEpisodeStamp) EpisodeSidecarPaths(ctx context.Context, req metadata.EpisodesRequest) map[int]metadata.LocalSidecars {
	if p.fail {
		return map[int]metadata.LocalSidecars{1: {MetadataErr: metadata.ErrLocalMetadataUnavailable}}
	}
	return p.Provider.EpisodeSidecarPaths(ctx, req)
}

func TestDisabledSeriesMetadataAfterChildStampFailure(t *testing.T) {
	f := newMatchSeries(t)
	episodes := &failingEpisodeStamp{Provider: nfo.NewProvider()}
	f.x.SetLevelChain(sidecarFolderID, "series", &countingRemote{})
	f.x.SetLevelChain(sidecarFolderID, "episode", episodes)
	f.x.AtMatchSidecarStage(metadata.BeforeSecondMatchStamp, func() { episodes.fail = true })
	f.match(t)
	episodes.fail = false
	f.x.SetLevelChain(sidecarFolderID, "series", nfo.NewProvider())
	f.scan(t)
	item, err := f.x.Item(matchSeriesID)
	if err != nil {
		t.Fatal(err)
	}
	if item.Title != "Remote Title" {
		t.Fatalf("enabling series metadata replaced the remote title with %q", item.Title)
	}
}

// The series commit can survive a crash before the match stores any
// child fingerprints. Only the level disabled at match needs a baseline.
func TestEnableEpisodeMetadataWithoutMatchChildRecords(t *testing.T) {
	f := newMatchSeries(t)
	remote := &remoteEpisodeStubProvider{slug: "remote", episodes: map[int][]metadata.EpisodeResult{
		1: {{SeasonNumber: 1, EpisodeNumber: 1, Title: "Remote title"}},
	}}
	f.x.SetLevelChain(sidecarFolderID, "episode", remote)
	f.match(t)
	for _, season := range f.x.Seasons(matchSeriesID) {
		f.x.ForgetLocalSidecar(sidecarFolderID, metadata.RefreshTargetSeason, season.ContentID)
	}
	for _, episode := range f.x.Episodes(matchSeriesID) {
		f.x.ForgetLocalSidecar(sidecarFolderID, metadata.RefreshTargetEpisode, episode.ContentID)
	}

	writeNewerFile(t, filepath.Join(f.season[1], "season.nfo"), `<season><title>Revised</title><seasonnumber>1</seasonnumber></season>`)
	f.x.SetLevelChain(sidecarFolderID, "episode", nfo.NewProvider(), remote)
	f.scan(t)
	if got := f.episodeTitle(t, 1); got != "Remote title" {
		t.Fatalf("activation overwrote the remote title with %q", got)
	}
	if got := f.x.Seasons(matchSeriesID)[0].Title; got != "Revised" {
		t.Fatalf("season title = %q, want the edit to the enabled level", got)
	}
	writeNewerFile(t, f.episodeNFO(1), editedEpisodeNFO)
	f.wantEditApplied(t)
}

func TestMatchRecordsSeriesChildren(t *testing.T) {
	t.Run("a scan during the match and a restored file are both applied", func(t *testing.T) {
		f := newMatchSeries(t)
		path := f.episodeNFO(1)
		original, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}

		var during int
		f.x.AtMatchSidecarStage(metadata.BeforeMatchChildWrite, func() {
			writeNewerFile(t, path, `<episodedetails><title>Chest and Back v2</title><season>1</season><episode>1</episode></episodedetails>`)
			during = f.scan(t)
		})
		f.match(t)
		if during != 1 {
			t.Fatalf("scan before the children were recorded re-applied %d items, want 1", during)
		}
		if got := f.episodeTitle(t, 1); got != "Chest and Back v2" {
			t.Fatalf("episode title = %q, want the edit's", got)
		}

		// The first stamp's bytes and time come back after the match.
		if err := os.WriteFile(path, original, 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}
		if n := f.scan(t); n != 1 {
			t.Fatalf("scan after the restore re-applied %d items, want 1", n)
		}
		if got := f.episodeTitle(t, 1); got != "Chest and Back" {
			t.Fatalf("episode title = %q, want the restored file's", got)
		}
	})

	t.Run("a child the match did not create is applied by the first scan", func(t *testing.T) {
		f := newMatchSeries(t)
		const fallbackID = "episode-fallback-1"
		if err := f.x.SeedFallbackEpisode(matchSeriesID, fallbackID, 1, 1, "Episode 1"); err != nil {
			t.Fatalf("seed fallback episode: %v", err)
		}
		f.match(t)

		if got := f.fingerprint(metadata.RefreshTargetEpisode, fallbackID); got != "" {
			t.Fatalf("the row the match found is recorded as %q, want no record", got)
		}
		if got := f.fingerprint(metadata.RefreshTargetEpisode, f.episodeID(t, 2)); got == "" {
			t.Fatal("the episode the match created has no record")
		}
		if n := f.scan(t); n != 1 {
			t.Fatalf("first scan re-applied %d items, want 1", n)
		}
		if got := f.episodeTitle(t, 1); got != "Chest and Back" {
			t.Fatalf("episode title = %q, want the NFO's", got)
		}
		if got := f.fingerprint(metadata.RefreshTargetEpisode, fallbackID); got == "" {
			t.Fatal("the scan recorded nothing for the episode it applied")
		}
	})

	t.Run("a level the match could not read records no children", func(t *testing.T) {
		f := newMatchSeries(t)
		unreadable := &episodesUnreadable{Provider: nfo.NewProvider()}
		unreadable.season.Store(1)
		f.x.SetLevelChain(sidecarFolderID, "episode", unreadable)
		f.match(t)

		// Season 1's episode files could not be read, so no episode has a
		// record, season 2's included: the level is unread, not one season.
		episodes := f.x.Episodes(matchSeriesID)
		if len(episodes) == 0 {
			t.Fatal("the match created no episode, so the check below proves nothing")
		}
		for _, episode := range episodes {
			if got := f.fingerprint(metadata.RefreshTargetEpisode, episode.ContentID); got != "" {
				t.Fatalf("episode S%dE%d is recorded as %q, want no record", episode.SeasonNumber, episode.EpisodeNumber, got)
			}
		}
		for _, season := range f.x.Seasons(matchSeriesID) {
			if got := f.fingerprint(metadata.RefreshTargetSeason, season.ContentID); got == "" {
				t.Fatalf("season %d has no record", season.SeasonNumber)
			}
		}
		if n := f.scan(t); n != 1 {
			t.Fatalf("first scan re-applied %d items, want 1", n)
		}
		for _, episode := range episodes {
			if got := f.fingerprint(metadata.RefreshTargetEpisode, episode.ContentID); got == "" {
				t.Fatalf("the scan recorded nothing for episode S%dE%d", episode.SeasonNumber, episode.EpisodeNumber)
			}
		}
	})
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

const editedEpisodeNFO = `<episodedetails><title>Edited after read</title><season>1</season><episode>1</episode></episodedetails>`

// wantEditApplied is how each order below ends: an episode NFO edited after
// the match read it is applied by the next full scan.
func (f *matchSeries) wantEditApplied(t *testing.T) {
	t.Helper()
	if n := f.scan(t); n != 1 {
		t.Fatalf("next full scan re-applied %d items, want 1", n)
	}
	if got := f.episodeTitle(t, 1); got != "Edited after read" {
		t.Fatalf("episode title after the next full scan = %q, want the edit's", got)
	}
}

// A full scan that lists a series while its match is still writing the
// children must not save the folders' digest: every later full scan would skip
// the series, and an episode NFO edited after the match read it would never
// apply.
func TestFullScanDuringASeriesMatchLeavesItsChildrenToTheNextScan(t *testing.T) {
	t.Run("after the series commits and before any child", func(t *testing.T) {
		f := newMatchSeries(t)
		f.x.AtMatchSidecarStage(metadata.AfterMatchItemCommit, func() {
			if n := len(f.x.Episodes(matchSeriesID)); n != 0 {
				t.Errorf("episodes at the item commit = %d, want 0", n)
			}
			writeNewerFile(t, f.episodeNFO(1), editedEpisodeNFO)
			f.scan(t)
		})
		f.match(t)
		f.wantEditApplied(t)
	})

	t.Run("after the seasons and before the episodes", func(t *testing.T) {
		f := newMatchSeries(t)
		f.x.BeforeNextEpisodeWrite(func() {
			if n := len(f.x.Seasons(matchSeriesID)); n == 0 {
				t.Errorf("seasons before the first episode write = %d, want them written", n)
			}
			writeNewerFile(t, f.episodeNFO(1), editedEpisodeNFO)
			f.scan(t)
		})
		f.match(t)
		f.wantEditApplied(t)
	})

	t.Run("with some episodes written", func(t *testing.T) {
		f := newMatchSeries(t)
		f.match(t)
		missing := f.episodeID(t, 2)
		f.x.RemoveEpisode(matchSeriesID, 2, 1)
		writeNewerFile(t, f.episodeNFO(2), `<episodedetails><title>Core, edited</title></episodedetails>`)
		f.scan(t)
		if err := f.x.SeedFallbackEpisode(matchSeriesID, missing, 2, 1, "Episode 1"); err != nil {
			t.Fatalf("write the missing episode: %v", err)
		}

		if n := f.scan(t); n != 1 {
			t.Fatalf("next full scan re-applied %d items, want 1", n)
		}
		if got := f.episodeTitle(t, 2); got != "Core, edited" {
			t.Fatalf("S2E1 title after the next full scan = %q, want the edit's", got)
		}
	})

	// Two scans in the gap, with the seasons written between them, count
	// different numbers of missing rows: the second stores a marker again, not
	// the digest. A scan that counted no seasons would store the same marker
	// twice, and one that settled on any marker would store the digest early.
	t.Run("with the seasons written between two scans", func(t *testing.T) {
		const marker = "children-pending:"
		f := newMatchSeries(t)
		var first, second string
		f.x.AtMatchSidecarStage(metadata.AfterMatchItemCommit, func() {
			writeNewerFile(t, f.episodeNFO(1), editedEpisodeNFO)
			f.scan(t)
			first = f.x.ItemFolderDigest(sidecarFolderID, matchSeriesID)
			f.x.BeforeNextEpisodeWrite(func() {
				f.scan(t)
				second = f.x.ItemFolderDigest(sidecarFolderID, matchSeriesID)
			})
		})
		f.match(t)
		if !strings.HasPrefix(first, marker) || !strings.HasPrefix(second, marker) {
			t.Fatalf("folder digests stored by the two scans = %q, %q, want a %q marker each", first, second, marker)
		}
		if first == second {
			t.Fatalf("both scans stored %q, want the count of missing rows to have moved", first)
		}
		f.wantEditApplied(t)
		if got := f.x.ItemFolderDigest(sidecarFolderID, matchSeriesID); strings.HasPrefix(got, marker) || got == "" {
			t.Fatalf("folder digest after the next scan = %q, want the folders' digest", got)
		}
	})

	// The scan reads the series before its children exist, and stores its
	// record only after the match has finished.
	t.Run("whose record is stored after the match", func(t *testing.T) {
		f := newMatchSeries(t)
		reached, release := make(chan struct{}), make(chan struct{})
		scanned := make(chan error, 1)
		f.x.AtMatchSidecarStage(metadata.AfterMatchItemCommit, func() {
			writeNewerFile(t, f.episodeNFO(1), editedEpisodeNFO)
			f.x.BeforeNextLocalSidecarUpsert(func() {
				close(reached)
				<-release
			})
			go func() {
				_, err := f.x.Service().CheckLocalSidecars(context.Background(), sidecarFolderID, f.root, scanner.ReadSidecarListing(f.dirs()))
				scanned <- err
			}()
			select {
			case <-reached:
			case err := <-scanned:
				t.Fatalf("the scan finished without storing a record: %v", err)
			}
		})
		f.match(t)
		close(release)
		if err := <-scanned; err != nil {
			t.Fatalf("scan: %v", err)
		}
		f.wantEditApplied(t)
	})
}

// A series is checked again only while its folders change or a child is
// missing, not on every scan.
func TestFullScanSkipsASeriesItAlreadyChecked(t *testing.T) {
	t.Run("with every child written", func(t *testing.T) {
		f := newMatchSeries(t)
		f.match(t)
		f.scan(t)
		looked := f.local.itemLookups.Load()
		if n := f.scan(t); n != 0 {
			t.Fatalf("second scan re-applied %d items, want 0", n)
		}
		if got := f.local.itemLookups.Load(); got != looked {
			t.Fatalf("second scan looked the series up again: %d lookups, was %d", got, looked)
		}
	})

	// A file that no episode row will take (here a season no provider listed,
	// as with episodes numbered in another order) is counted by one scan and
	// counted again by the next; the scan after that skips the series.
	t.Run("with a file no row takes", func(t *testing.T) {
		f := newMatchSeries(t)
		f.match(t)
		season3 := filepath.Join(f.root, "Season 03")
		video := filepath.Join(season3, "P90X S03E01 - Extra.mkv")
		writeFixtureFile(t, video, "video")
		writeFixtureFile(t, filepath.Join(season3, "P90X S03E01 - Extra.nfo"),
			`<episodedetails><title>Extra</title><season>3</season><episode>1</episode></episodedetails>`)
		f.x.SeedSeriesFile(200, sidecarFolderID, video, f.root, matchSeriesID)
		dirs := append(f.dirs(), season3)
		scan := func() int64 {
			scanFolder(t, f.x, sidecarFolderID, f.root, dirs...)
			return f.local.itemLookups.Load()
		}

		before := f.local.itemLookups.Load()
		first := scan()
		second := scan()
		third := scan()
		fourth := scan()
		if first <= before || second <= first {
			t.Fatalf("lookups after scans 1 and 2 = %d, %d (before: %d), want each scan to look the series up", first, second, before)
		}
		if third != second || fourth != third {
			t.Fatalf("lookups after scans 3 and 4 = %d, %d, want none beyond %d", third, fourth, second)
		}
	})
}

// A library whose local metadata is off has no local provider in any chain: its
// initial match takes no stamp and records nothing, and its scan finds no
// record to apply.
func TestMatchInALibraryWithLocalMetadataOffRecordsNothing(t *testing.T) {
	f := newMatchMovie(t)
	f.x.UseLocalSidecars(sidecarFolderID)
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("match or scan panicked: %v\n%s", r, debug.Stack())
		}
	}()
	f.match(t)
	if got := f.fingerprint(); got != "" {
		t.Fatalf("item fingerprint after the match = %q, want no record", got)
	}
	if n := f.scan(t); n != 0 {
		t.Fatalf("scan re-applied %d items, want 0", n)
	}
	if got := f.fingerprint(); got != "" {
		t.Fatalf("item fingerprint after the scan = %q, want no record", got)
	}
}
