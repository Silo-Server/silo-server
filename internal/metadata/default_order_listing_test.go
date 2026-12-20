package metadata

import "testing"

// defaultOrderMarking marks a series by its numbering provider only as far as
// that provider answered: a failed call marks nothing, so a localization pass
// doesn't hide the rows it created on the strength of a partial answer.
func TestDefaultOrderMarking(t *testing.T) {
	episodes := []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 1}}
	for _, tc := range []struct {
		name                  string
		tvdb                  providerStructure
		wantMarks, wantListed bool
		wantUnlists           bool
	}{
		{"seasons and episodes answered", providerStructure{seasonsAuthoritative: true, episodes: episodes}, true, true, true},
		{"episodes without seasons", providerStructure{episodes: episodes}, true, true, false},
		{"seasons without episodes", providerStructure{seasonsAuthoritative: true}, true, false, false},
		{"an episodes call failed", providerStructure{seasonsAuthoritative: true, failed: true}, false, false, false},
		{"nothing answered", providerStructure{}, false, false, false},
		{"not asked for episodes", providerStructure{seasonsAuthoritative: true}, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tvdb := tc.tvdb
			tvdb.slug = "tvdb"
			tmdb := providerStructure{slug: "tmdb", episodes: []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 35}}}
			structures := newProviderStructures()
			structures.episodeChain = []string{"tvdb", "tmdb"}
			if tc.name == "not asked for episodes" {
				structures.episodeChain = []string{"tmdb"}
			}
			for _, p := range []providerStructure{tvdb, tmdb} {
				*structures.of(p.slug, false) = p
			}
			marks, listing := defaultOrderMarking(structures, "tvdb")
			if marks != tc.wantMarks || (listing != nil) != tc.wantListed {
				t.Fatalf("marks = %v, listing = %+v; want marks %v, listing %v", marks, listing, tc.wantMarks, tc.wantListed)
			}
			if listing != nil && (len(listing.loadedSeasons) > 0) != tc.wantUnlists {
				t.Errorf("loaded seasons = %v, want unlisting %v", listing.loadedSeasons, tc.wantUnlists)
			}
		})
	}
}

func TestDefaultOrderPluginPriority(t *testing.T) {
	chain := []Provider{&languageTextProvider{slug: "plugin"}, &languageTextProvider{slug: "tvdb"}}
	for _, tc := range []struct {
		name   string
		result providerStructure
		want   string
	}{
		{"empty artwork plugin", providerStructure{episodeResponses: 2, seasonsAuthoritative: true}, "tvdb"},
		{"one season returned 404", providerStructure{seasonsAuthoritative: true, episodeResponses: 1}, "plugin"},
		{"failed episode fetch", providerStructure{episodeResponses: 2, seasonsAuthoritative: true, failed: true}, "plugin"},
		{"unknown seasons", providerStructure{episodeResponses: 2}, "plugin"},
		{"season without episodes", providerStructure{episodeResponses: 2, seasonsAuthoritative: true, seasons: []SeasonResult{{SeasonNumber: 1}}}, "plugin"},
		{"plugin numbers the series", providerStructure{episodeResponses: 2, seasonsAuthoritative: true, episodes: []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 1}}}, "plugin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full := newProviderStructures()
			full.episodeSeasonCount = 2
			full.episodeChain = []string{"plugin", "tvdb"}
			tc.result.slug = "plugin"
			*full.of("plugin", false) = tc.result
			if got := full.fallbackProvider(chain, chain, chain); got != tc.want {
				t.Fatalf("preferred provider = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDefaultOrderDuplicatePluginSlug(t *testing.T) {
	first := &PluginProvider{installationID: 1, capabilityID: "art"}
	second := &PluginProvider{installationID: 2, capabilityID: "art"}
	tvdb := &PluginProvider{installationID: 3, capabilityID: "tvdb"}
	full := newProviderStructures()
	full.episodeChain = []string{"art", "tvdb"}
	full.episodeSeasonCount = 1
	art := full.of("art", false)
	art.seasonsAuthoritative = true
	art.episodeResponses = 1
	// Only the second library answered. Its response cannot speak for the first.
	fetched := []Provider{second, tvdb}
	if got := full.fallbackProvider([]Provider{first, second, tvdb}, fetched, fetched); got != "" {
		t.Fatal("skipped two installations on the strength of one empty answer")
	}
}
