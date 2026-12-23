package overlays

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestSummaryAudioCodecAndTrackTitle(t *testing.T) {
	for _, tc := range []struct{ codec, title, want string }{
		{"eac3", "DTS 5.1", "EAC3"},
		{"dts", "English DTS-HD MA", "DTS-HD"},
		{"eac3", "Dolby Atmos", "Atmos"},
		{"", "DTS 5.1", "DTS"},
	} {
		t.Run(tc.codec+"/"+tc.title, func(t *testing.T) {
			summary := BuildSummary([]*models.MediaFile{
				{Resolution: "1080p", CodecAudio: "dts"},
				{Resolution: "2160p", AudioTracks: []models.AudioTrack{{Codec: tc.codec, Title: tc.title, Default: true}}},
			})
			if summary.Audio != tc.want {
				t.Errorf("audio badge = %q, want %q", summary.Audio, tc.want)
			}
		})
	}
}
