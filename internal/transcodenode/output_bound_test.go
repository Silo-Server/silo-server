package transcodenode

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// The core keeps a stream for a subtitle change by what this answer says the
// stream holds. A progressive remux has no playlist to judge by, so it must
// not claim a range.
func TestOutputBoundSaysWhatTheStreamHolds(t *testing.T) {
	server := newLoopingFFmpegServer(t)
	startRegisteredSession(t, server, TranscodeStartRequest{
		SessionID: "growing", InputPath: "/media/movie.mkv",
		SourceVideoCodec: "h264", TargetCodecVideo: "copy", TargetCodecAudio: "copy",
		CopyFMP4RecipeVersion: playback.CopyFMP4RecipeVersion, SegmentDuration: 2,
		SeekSeconds: 18.25, StreamOriginSeconds: 16.5, CopySeekAnchorResolved: true, StartSegmentNumber: 8,
	})
	server.progressiveRemuxes["progressive"] = progressiveRemuxRequest{}
	for sessionID, want := range map[string]string{
		"growing":     `{"output_bound":true,"produced":{"start_seconds":16.5,"end_seconds":18.25}}`,
		"progressive": `{"output_bound":false}`,
	} {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, signed(t, httptest.NewRequest(http.MethodGet, "/transcode/"+sessionID+"/output-bound", nil)))
		if got := strings.TrimSpace(recorder.Body.String()); recorder.Code != http.StatusOK || got != want {
			t.Errorf("%s = %d %s, want %s", sessionID, recorder.Code, got, want)
		}
	}
}
