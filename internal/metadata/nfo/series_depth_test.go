package nfo

import (
	"context"

	"path/filepath"
	"reflect"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata"
)

func getEpisodes(t *testing.T, req metadata.EpisodesRequest) []metadata.EpisodeResult {
	t.Helper()
	episodes, err := NewProvider().GetEpisodes(context.Background(), req)
	if err != nil {
		t.Fatalf("GetEpisodes: %v", err)
	}
	return episodes
}

// NFO numbers are advisory: the filename-parsed SxxEyy (the request key) wins
// on conflict.
func TestGetEpisodes_NumberConflictFilenameWins(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	s1 := filepath.Join(root, "Season 01")
	e3 := filepath.Join(s1, "Show S01E03.mkv")
	writeFile(t, e3, "video")
	writeFile(t, filepath.Join(s1, "Show S01E03.nfo"),
		`<episodedetails><title>Third</title><season>4</season><episode>9</episode></episodedetails>`)

	episodes := getEpisodes(t, metadata.EpisodesRequest{
		SeasonNumber:     1,
		EpisodeFilePaths: map[int][]string{3: {e3}},
	})
	if len(episodes) != 1 || episodes[0].SeasonNumber != 1 || episodes[0].EpisodeNumber != 3 {
		t.Fatalf("episodes = %#v, want S1E3 from filename", episodes)
	}
	if episodes[0].Title != "Third" {
		t.Errorf("Title = %q, want Third", episodes[0].Title)
	}
}

// An episode NFO's ids reach only the episode it describes: not the second
// episode of a multi-episode file, not an episode whose numbers disagree with
// the NFO's, and never a placeholder zero.
func TestEpisodeProviderIDsNameOneEpisode(t *testing.T) {
	t.Parallel()

	parse := func(data string) *parsedNFO {
		t.Helper()
		p, err := parseNFOData([]byte(data))
		if err != nil {
			t.Fatalf("parseNFOData: %v", err)
		}
		return p
	}
	one := parse(`<episodedetails><season>1</season><episode>2</episode>
<uniqueid type="YouTube"> video-a </uniqueid><uniqueid type="youtube" default="true"> video-b </uniqueid>
<uniqueid type="tvdb">4001</uniqueid><uniqueid type="tmdb">0</uniqueid><uniqueid type="imdb">tt1234567</uniqueid></episodedetails>`)
	if got := episodeProviderIDs("Show S01E02.nfo", one, 1, 2); !reflect.DeepEqual(got, map[string]string{"tvdb": "4001", "imdb": "tt1234567", "youtube": "video-b"}) {
		t.Errorf("matching episode ids = %#v", got)
	}
	if got := episodeProviderIDs("Show S01E02.nfo", one, 1, 3); got != nil {
		t.Errorf("mismatched episode ids = %#v, want none", got)
	}
	undeclared := parse(`<episodedetails><uniqueid type="tvdb">4001</uniqueid></episodedetails>`)
	if got := episodeProviderIDs("Show S05E09.nfo", undeclared, 5, 9); got["tvdb"] != "4001" {
		t.Errorf("ids without declared numbers = %#v, want the tvdb id", got)
	}
	multi := parse(`<episodedetails><season>1</season><episode>1</episode><uniqueid type="tvdb">4001</uniqueid></episodedetails>
<episodedetails><season>1</season><episode>2</episode><uniqueid type="tvdb">4002</uniqueid></episodedetails>`)
	if got := episodeProviderIDs("Show S01E01.nfo", multi, 1, 1); got != nil {
		t.Errorf("multi-episode file ids = %#v, want none", got)
	}
	zero := parse(`<episodedetails><uniqueid type="tvdb">000</uniqueid><uniqueid type="youtube">0</uniqueid><uniqueid type="unknown">foo</uniqueid></episodedetails>`)
	if got := episodeProviderIDs("Show S01E01.nfo", zero, 1, 1); got != nil {
		t.Errorf("placeholder ids = %#v, want none", got)
	}
}

// One NFO beside a multi-episode video describes every episode in it, so its
// ids name none of them in particular.
func TestGetEpisodes_SharedNFODropsProviderIDs(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	s1 := filepath.Join(root, "Season 01")
	video := filepath.Join(s1, "Show S01E01-E02.mkv")
	writeFile(t, video, "video")
	writeFile(t, filepath.Join(s1, "Show S01E01-E02.nfo"),
		`<episodedetails><title>Double</title><uniqueid type="youtube">video-a</uniqueid><uniqueid type="tvdb">4001</uniqueid></episodedetails>`)

	episodes := getEpisodes(t, metadata.EpisodesRequest{
		SeasonNumber:     1,
		SeriesRootPaths:  []string{root},
		EpisodeFilePaths: map[int][]string{1: {video}, 2: {video}},
	})
	if len(episodes) != 2 {
		t.Fatalf("episodes = %#v, want 2", episodes)
	}
	for _, episode := range episodes {
		if episode.Title != "Double" || episode.ProviderIDs != nil {
			t.Errorf("episode %d = %q with ids %#v, want the title and no ids", episode.EpisodeNumber, episode.Title, episode.ProviderIDs)
		}
	}

	// A targeted refresh asks about one of the episodes; the file still
	// serves both.
	targeted := getEpisodes(t, metadata.EpisodesRequest{
		SeasonNumber:     1,
		SeriesRootPaths:  []string{root},
		EpisodeFilePaths: map[int][]string{2: {video}},
	})
	if len(targeted) != 1 || targeted[0].Title != "Double" || targeted[0].ProviderIDs != nil {
		t.Fatalf("targeted episodes = %#v, want episode 2 with no ids", targeted)
	}
}
