package handlers

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// The catalog lists embedded subtitles first at their FFmpeg stream index; a
// player resolves set_subtitle_track against the V3 combined ordinal, which
// puts sidecars first and downloaded subtitles last.
func TestAdminPlaybackTracksUseCommandIndexes(t *testing.T) {
	file := &models.MediaFile{
		ID: 42,
		AudioTracks: []models.AudioTrack{
			{Language: "en", Codec: "eac3"},
			{Language: "ja", Codec: "aac", Default: true},
		},
		SubtitleTracks: []models.SubtitleTrack{
			{Index: 5, Language: "fr", Codec: "subrip"},
		},
		ExternalSubtitles: []models.ExternalSubtitle{
			{Path: "/media/movie.en.srt", Language: "en", Format: "srt"},
		},
	}
	additional := []playback.SubtitleInventoryEntryV3{{Codec: "srt", Language: "de", DownloadedSubtitleID: 9}}

	view := adminPlaybackTracks(file, additional)

	if len(view.Audio) != 2 || view.Audio[1].Index != 1 || view.Audio[1].Language != "ja" || view.Audio[1].TrackID != playback.TrackIDV3(42, "audio", 1) {
		t.Fatalf("audio = %+v, want ordinals 0 and 1 in file order", view.Audio)
	}
	want := []struct {
		index    int
		source   string
		language string
	}{{0, "external", "en"}, {1, "embedded", "fr"}, {2, "downloaded", "de"}}
	if len(view.Subtitles) != len(want) {
		t.Fatalf("subtitles = %+v, want %d entries", view.Subtitles, len(want))
	}
	for i, w := range want {
		got := view.Subtitles[i]
		if got.Index != w.index || got.Source != w.source || got.Language != w.language {
			t.Fatalf("subtitles[%d] = %+v, want index %d source %s language %s", i, got, w.index, w.source, w.language)
		}
	}
}
