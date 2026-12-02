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
