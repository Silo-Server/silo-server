package metadata

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestSelectAirDateEpisodeCandidateReadsTheTitleBeforeASonarrQuality: Sonarr's
// default daily format, {Series Title} - {Air-Date} - {Episode Title}
// {Quality Full}, ends a by-date name in its quality name, unbracketed. The
// title before it picks between episodes that aired the same day.
func TestSelectAirDateEpisodeCandidateReadsTheTitleBeforeASonarrQuality(t *testing.T) {
	series := &models.MediaItem{ContentID: "series-daily", TvdbID: "81189"}
	morning := &models.Episode{ContentID: "ep-morning", SeasonNumber: 3, EpisodeNumber: 14, Title: "Morning Case", TvdbID: "11733860"}
	evening := &models.Episode{ContentID: "ep-evening", SeasonNumber: 3, EpisodeNumber: 15, Title: "Evening Case", TvdbID: "11733861"}
	for _, tc := range []struct{ path, want string }{
		{"/media/tv/Show/Season 03/Show - 2020-01-15 - Evening Case SDTV.mp4", "ep-evening"},
		{"/media/tv/Show/Season 03/Show - 2020-01-15 - Morning Case HDTV-720p.mp4", "ep-morning"},
	} {
		hint := episodeLinkHint{seasonNum: 3, seasonKnown: true, airDate: "2020-01-15", title: extractAirDateMatchTitle(tc.path), ok: true}
		got, ok := selectAirDateEpisodeCandidate([]*models.Episode{morning, evening}, series, hint)
		if !ok || got.ContentID != tc.want {
			id := ""
			if got != nil {
				id = got.ContentID
			}
			t.Errorf("%s (title %q) linked to %q (%v), want %s", tc.path, hint.title, id, ok, tc.want)
		}
	}
}

// Another provider's numbering of a same-day episode, stored unlisted, loses
// to the listed row when nothing else tells them apart, but a file whose title
// names it still links to it.
func TestSelectAirDateEpisodeCandidatePrefersTheListedRow(t *testing.T) {
	series := &models.MediaItem{ContentID: "series-anime"}
	listed := &models.Episode{ContentID: "tvdb-s2e10", SeasonNumber: 2, EpisodeNumber: 10, Title: "Finale"}
	unlisted := &models.Episode{ContentID: "tmdb-s1e35", SeasonNumber: 1, EpisodeNumber: 35, Title: "Blue Hour", Unlisted: true}
	for _, tc := range []struct {
		title, want string
	}{
		{"", "tvdb-s2e10"},
		{"Blue Hour", "tmdb-s1e35"},
	} {
		hint := episodeLinkHint{airDate: "2099-12-07", title: tc.title, ok: true}
		got, ok := selectAirDateEpisodeCandidate([]*models.Episode{listed, unlisted}, series, hint)
		if !ok || got.ContentID != tc.want {
			t.Errorf("title %q linked to %+v (%v), want %s", tc.title, got, ok, tc.want)
		}
	}
}

// The series' preferred provider ID doesn't pick an unlisted row over a listed
// one: with TMDB numbering the series, TVDB's unlisted row carries the TVDB
// ID, and the listed TMDB row is still the one an untitled file links to.
func TestSelectAirDateEpisodeCandidateKeepsTheListedRowOverAProviderID(t *testing.T) {
	series := &models.MediaItem{ContentID: "series-anime", TvdbID: "81189"}
	unlisted := &models.Episode{ContentID: "tvdb-s2e10", SeasonNumber: 2, EpisodeNumber: 10, Title: "Finale", TvdbID: "t2e10", Unlisted: true}
	listed := &models.Episode{ContentID: "tmdb-s1e35", SeasonNumber: 1, EpisodeNumber: 35, Title: "Blue Hour", TmdbID: "m1e35"}
	got, ok := selectAirDateEpisodeCandidate([]*models.Episode{unlisted, listed}, series, episodeLinkHint{airDate: "2099-12-07", ok: true})
	if !ok || got.ContentID != "tmdb-s1e35" {
		t.Errorf("linked to %+v (%v), want tmdb-s1e35", got, ok)
	}
	// With a TMDB ID too, the next provider doesn't narrow either, so a file
	// the unlisted row's title names still links to it.
	series.TmdbID = "1"
	got, ok = selectAirDateEpisodeCandidate([]*models.Episode{unlisted, listed}, series, episodeLinkHint{airDate: "2099-12-07", title: "Finale", ok: true})
	if !ok || got.ContentID != "tvdb-s2e10" {
		t.Errorf("titled file linked to %+v (%v), want tvdb-s2e10", got, ok)
	}
}
