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
		{"/media/tv/Show/Season 03/Show - 2020-01-15 - Evening Case Raw-HD.mp4", "ep-evening"},
		{"/media/tv/Show/Season 03/Show - 2020-01-15 - Evening Case Unknown.mp4", "ep-evening"},
		{"/media/tv/Show/Season 03/Show - 2020-01-15 - Evening Case DVD REPACK.mp4", "ep-evening"},
		{"/media/tv/Show/Season 03/Show - 2020-01-15 - Evening Case Raw-HD v2.mp4", "ep-evening"},
	} {
		hint := parseEpisodeLinkHint(&models.MediaFile{FilePath: tc.path})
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

func TestSelectAirDateEpisodeCandidatePreservesReleaseMatching(t *testing.T) {
	regular := &models.Episode{SeasonNumber: 1, EpisodeNumber: 1, Title: "Into the"}
	special := &models.Episode{SeasonNumber: 0, EpisodeNumber: 1, Title: "Into the Unknown"}
	moon := &models.Episode{SeasonNumber: 1, EpisodeNumber: 4, Title: "Man on the Moon"}
	extra := &models.Episode{SeasonNumber: 1, EpisodeNumber: 3, Title: "Extra Ordinary"}
	sameTitle := &models.Episode{SeasonNumber: 1, EpisodeNumber: 5, Title: moon.Title}
	sameTitleSpecial := &models.Episode{SeasonNumber: 0, EpisodeNumber: 3, Title: moon.Title}
	dvdUnknown := &models.Episode{SeasonNumber: 0, EpisodeNumber: 2, Title: "DVD Unknown"}
	for _, tc := range []struct {
		suffix     string
		candidates []*models.Episode
		want       *models.Episode
	}{
		{"Man on the Moon DVD", []*models.Episode{extra, moon}, moon},
		{"Man on the Moon DVD", []*models.Episode{moon, sameTitle}, nil},
		{"Man on the Moon DVD", []*models.Episode{moon, sameTitleSpecial}, nil},
		{"Into the Unknown", []*models.Episode{regular, special}, special},
		{"Into the Unknown Unknown", []*models.Episode{regular, special}, special},
		{"DVD Unknown", []*models.Episode{regular, dvdUnknown}, dvdUnknown},
		{"Spider-Web", []*models.Episode{regular, special}, nil},
		{"Spider-SDTV", []*models.Episode{regular, special}, nil},
		{"HDTV-Guide", []*models.Episode{regular, special}, regular},
		{"SDTV.x264.Guide-GROUP", []*models.Episode{regular, special}, regular},
		{"SDTV(PROPER)", []*models.Episode{regular, special}, nil},
		{"DVD", []*models.Episode{regular, special}, nil},
		{"HDTV-2HD", []*models.Episode{regular, special}, regular},
		{"HDTV.1080p.DDP5.1.Atmos.H.265-FLUX", []*models.Episode{regular, special}, regular},
		{"HDTV.720p.French.x264-GROUP", []*models.Episode{regular, special}, regular},
		{"hdtv.720p.ws.x264-lol", []*models.Episode{regular, special}, regular},
		{"HDTV.AAC2.0-LOL", []*models.Episode{regular, special}, regular},
		{"WEB.Proper.1080p.H.264-NTb", []*models.Episode{regular, special}, regular},
		{"WEB-Rip.x264-GROUP", []*models.Episode{regular, special}, regular},
		{"AAC.2.0.PROPER-GROUP", []*models.Episode{regular, special}, regular},
		{"AAC.2.0.HDTV-LOL", []*models.Episode{regular, special}, regular},
		{"HDTV.720p.French.x264-GROUP", []*models.Episode{extra, moon}, nil},
		{"Into the Unknown-HDTV.720p.French.x264-GROUP", []*models.Episode{regular, special}, special},
	} {
		t.Run(tc.suffix, func(t *testing.T) {
			path := "/media/tv/The Umbrella Academy/The Umbrella Academy - 2019-02-15 - " + tc.suffix + ".mkv"
			hint := parseEpisodeLinkHint(&models.MediaFile{FilePath: path})
			got, ok := selectAirDateEpisodeCandidate(tc.candidates, nil, hint)
			if got != tc.want || ok != (tc.want != nil) {
				t.Errorf("parsed title %q: got %+v, want %+v", hint.title, got, tc.want)
			}
		})
	}
}
