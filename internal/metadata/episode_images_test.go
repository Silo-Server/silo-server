package metadata

import (
	"context"
	"testing"
	"time"
)

// stillProvider answers GetEpisodes with fixed episodes, as a plugin numbering
// the show its own way would.
type stillProvider struct {
	slug     string
	episodes []EpisodeResult
}

func (p *stillProvider) Slug() string       { return p.slug }
func (p *stillProvider) Name() string       { return p.slug }
func (p *stillProvider) ForTypes() []string { return []string{"series"} }
func (p *stillProvider) Search(context.Context, SearchQuery) ([]SearchResult, error) {
	return nil, nil
}
func (p *stillProvider) GetMetadata(context.Context, MetadataRequest) (*MetadataResult, error) {
	return nil, nil
}
func (p *stillProvider) GetSeasons(context.Context, SeasonsRequest) ([]SeasonResult, error) {
	return nil, nil
}
func (p *stillProvider) GetEpisodes(context.Context, EpisodesRequest) ([]EpisodeResult, error) {
	return p.episodes, nil
}

func TestFetchEpisodeImagesFollowsEachProvidersEpisode(t *testing.T) {
	// TVDB numbers the episode S1E2. TMDB numbers the same episode S1E3 and has
	// another episode at S1E2, so numbers alone would offer the wrong still.
	tvdb := &stillProvider{slug: "tvdb", episodes: []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 2, ProviderIDs: map[string]string{"tvdb": "900"}, StillPath: "tvdb://right.jpg"},
	}}
	tmdb := &stillProvider{slug: "tmdb", episodes: []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 2, ProviderIDs: map[string]string{"tmdb": "41"}, StillPath: "tmdb://other-episode.jpg"},
		{SeasonNumber: 1, EpisodeNumber: 3, ProviderIDs: map[string]string{"tmdb": "42"}, StillPath: "tmdb://right.jpg"},
	}}
	// A provider with no stored ID for the episode falls back to its numbers.
	plugin := &stillProvider{slug: "plugin", episodes: []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 2, StillPath: "plugin://by-number.jpg"},
	}}
	h := newTestHarness()
	h.service.chainCache = map[string]chainCacheEntry{
		chainCacheKeyForTest(7, "episode"): {providers: []Provider{tvdb, tmdb, plugin}, expiresAt: time.Now().Add(time.Hour)},
	}

	stills, _, err := h.service.FetchEpisodeImages(context.Background(), map[string]string{"tvdb": "1", "tmdb": "2"},
		"en", 7, 1, 2, map[string]string{"tvdb": "900", "tmdb": "42"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range stills {
		got = append(got, s.ProviderID+" "+s.URL)
	}
	want := []string{"tvdb tvdb://right.jpg", "tmdb tmdb://right.jpg", "plugin plugin://by-number.jpg"}
	if len(got) != len(want) {
		t.Fatalf("stills = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("stills = %q, want %q", got, want)
		}
	}
}
