package apiv2

import (
	"encoding/json"
	"strings"
	"testing"

	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// The declared picture buffer is stored on the track for the playback planner.
// It is not in the published schema, so a file version must not carry it, and
// dropping it must not change the catalog value the planner may share.
func TestFileVersionOmitsStoredPictureBuffer(t *testing.T) {
	pictures := 5
	version := catalogpkg.FileVersion{AddedAt: fixedTime(), VideoTracks: []models.VideoTrack{{Codec: "hevc", Level: 186, MaxDecPicBuffering: &pictures}}}
	body, err := json.Marshal(fileVersionOf(version))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"level":186`) || strings.Contains(string(body), "max_dec_pic_buffering") {
		t.Fatalf("file version = %s, want the track without its picture buffer", body)
	}
	if version.VideoTracks[0].MaxDecPicBuffering == nil {
		t.Fatal("the shared catalog value lost its picture buffer")
	}
}
