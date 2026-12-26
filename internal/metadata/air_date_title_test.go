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
		{"/media/tv/Show/Season 03/Show - 2020-01-15 - Evening Case DVD.mp4", "ep-evening"},
		{"/media/tv/Show/Season 03/Show - 2020-01-15 - Morning Case Raw-HD Proper REAL.mp4", "ep-morning"},
		{"/media/tv/Show/Season 03/Show - 2020-01-15 - Evening Case Unknown v2.mp4", "ep-evening"},
		{"/media/tv/Show/Season 03/Show - 2020-01-15 - Morning Case SDTV(PROPER).mp4", "ep-morning"},
		{"/media/tv/Show/Season 03/Show - 2020-01-15 - Evening Case DVD(Proper REAL).mp4", "ep-evening"},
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

// A file named only by its date and quality has no title to compare, so it
// takes the regular episode over a special from the same day.
func TestSelectAirDateEpisodeCandidateReadsAParenthesizedRevisionAsNoTitle(t *testing.T) {
	special := &models.Episode{ContentID: "ep-special", SeasonNumber: 0, EpisodeNumber: 1, Title: "Studio Tour"}
	regular := &models.Episode{ContentID: "ep-regular", SeasonNumber: 1, EpisodeNumber: 1, Title: "Opening Night"}
	hint := parseEpisodeLinkHint(&models.MediaFile{FilePath: "/media/tv/Show/Show - 2020-01-15 - SDTV(PROPER).mp4"})
	if got, ok := selectAirDateEpisodeCandidate([]*models.Episode{special, regular}, nil, hint); !ok || got != regular {
		t.Errorf("title %q linked to %+v (%v), want ep-regular", hint.title, got, ok)
	}
}

// A quality word can be part of a title instead of Sonarr's quality. Cutting it
// must not take a file from the episode its full title or season folder names.
func TestSelectAirDateEpisodeCandidateKeepsAQualityWordInTheTitle(t *testing.T) {
	for _, tc := range []struct {
		path, title, shorter string
	}{
		{"/media/tv/Show/Show - 2019-02-15 - Into the Unknown.mkv", "Into the Unknown", "Into the"},
		{"/media/tv/Show/Season 01/Show - 2019-02-15 - Into the Unknown.mkv", "Into the Unknown (1)", "Into the"},
		{"/media/tv/Show/Show - 2019-02-15 - Made for HDTV(s).mkv", "Made for HDTV(s)", "Made for"},
	} {
		shorter := &models.Episode{ContentID: "ep-shorter", SeasonNumber: 0, EpisodeNumber: 1, Title: tc.shorter}
		full := &models.Episode{ContentID: "ep-full", SeasonNumber: 1, EpisodeNumber: 1, Title: tc.title}
		hint := parseEpisodeLinkHint(&models.MediaFile{FilePath: tc.path})
		if got, ok := selectAirDateEpisodeCandidate([]*models.Episode{shorter, full}, nil, hint); !ok || got != full {
			t.Errorf("%s: linked to %+v (%v), want ep-full", tc.path, got, ok)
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
