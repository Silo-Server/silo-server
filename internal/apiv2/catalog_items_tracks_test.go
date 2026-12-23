package apiv2

import (
	"encoding/json"
	"strings"
	"testing"

	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// The declared picture buffer and whether the bitrate was read are stored on
// the track for playback. They are not in the published schema, so a file
// version must not carry them, and dropping them must not change the catalog
// value the planner may share.
func TestFileVersionOmitsStoredProbeState(t *testing.T) {
	pictures := 5
	version := catalogpkg.FileVersion{AddedAt: fixedTime(), VideoTracks: []models.VideoTrack{{Codec: "hevc", Level: 186, MaxDecPicBuffering: &pictures, BitrateRead: true}}}
	body, err := json.Marshal(fileVersionOf(version))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"level":186`) || strings.Contains(string(body), "max_dec_pic_buffering") || strings.Contains(string(body), "bitrate_read") {
		t.Fatalf("file version = %s, want the track without its stored probe state", body)
	}
	if version.VideoTracks[0].MaxDecPicBuffering == nil {
		t.Fatal("the shared catalog value lost its picture buffer")
	}
}
