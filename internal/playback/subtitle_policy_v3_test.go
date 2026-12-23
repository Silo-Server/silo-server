package playback

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// The inventory marks exactly the tracks the policy refuses as unsupported,
// so a client can list them as unavailable instead of offering them.
func TestSubtitleInventoryV3MarksTracksWithoutARouteUnplayable(t *testing.T) {
	file := detailedFixtureFileV3()
	file.ExternalSubtitles = []models.ExternalSubtitle{{Format: "srt"}}
	file.SubtitleTracks = []models.SubtitleTrack{{Index: 2, Codec: ""}, {Index: 3, Codec: "webvtt", IndexOnly: true}, {Index: 4, Codec: "dvd_subtitle"}, {Index: 5, Codec: "arib_caption"}}
	want := []bool{false, true, false, false, true}
	items := BuildSubtitleInventoryV3(file, nil)
	for i, item := range items {
		if item.Unplayable != want[i] {
			t.Errorf("track %d (%s %q): unplayable = %v, want %v", i, item.Source, item.Codec, item.Unplayable, want[i])
		}
	}
	if len(items) != len(want) {
		t.Fatalf("inventory has %d tracks, want %d", len(items), len(want))
	}
}
