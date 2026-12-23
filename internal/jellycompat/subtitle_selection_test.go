package jellycompat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

// subtitleSelectionVersion is a fixture with one video, one audio, one embedded
// default text subtitle (stream index 2), one external text subtitle (stream
// index 3), and one bitmap subtitle that requires burn-in (not streamable).
func subtitleSelectionVersion() catalog.FileVersion {
	return catalog.FileVersion{
		FileID:    42,
		Duration:  3600,
		Container: "mkv",
		Bitrate:   8000,
		VideoTracks: []models.VideoTrack{
			{Codec: "h264", Width: 1920, Height: 1080},
		},
		AudioTracks: []models.AudioTrack{
			{Codec: "aac", Default: true, Title: "Main"},
		},
		SubtitleTracks: []catalog.VersionSubtitleTrack{
			{Index: 2, Codec: "subrip", Language: "eng", Title: "English", Default: true},
			{Codec: "srt", Language: "spa", Title: "Spanish", External: true},
			{Codec: "dvd_subtitle", Language: "fre", Title: "French (bitmap)"},
		},
	}
}

func newSubtitleSelectionHandler(t *testing.T) (*PlaybackHandler, string) {
	t.Helper()
	codec := NewResourceIDCodec()
	contentID := "movie-1"
	routeID := codec.EncodeStringID(EncodedIDItem, contentID)
	version := subtitleSelectionVersion()

	handler := &PlaybackHandler{
		content: &stubContentService{detail: &upstreamItemDetail{
			ContentID: contentID,
			Versions:  []catalog.FileVersion{version},
		}},
		codec:          codec,
		deviceProfiles: NewDeviceProfileStore(time.Hour, nil),
		playbackStore:  NewPlaybackSessionStore(time.Hour, nil),
		SubtitleRepo: fakeSubtitleRepository{downloaded: map[int][]subtitles.DownloadedSubtitle{
			42: {
				{MediaFileID: 42, Language: "deu", Format: subtitles.FormatSRT, Provider: "opensubtitles"},
			},
		}},
	}
	return handler, routeID
}

// servePlaybackInfo posts body to /Items/{routeID}/PlaybackInfo as the
// token-1 session and returns the recorded response.
func servePlaybackInfo(handler *PlaybackHandler, routeID, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/Items/"+routeID+"/PlaybackInfo", strings.NewReader(body))
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("id", routeID)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx))
	req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, &Session{Token: "token-1"}))

	rr := httptest.NewRecorder()
	handler.HandlePlaybackInfo(rr, req)
	return rr
}

func postPlaybackInfo(t *testing.T, handler *PlaybackHandler, routeID, body string) playbackInfoResponseDTO {
	t.Helper()
	rr := servePlaybackInfo(handler, routeID, body)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var resp playbackInfoResponseDTO
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(resp.MediaSources) != 1 {
		t.Fatalf("media sources = %d, want 1", len(resp.MediaSources))
	}
	return resp
}

// A source that direct plays with an embedded image subtitle selected also
// direct streams, as in Jellyfin 10.11: the original file carries the track.
// Clients such as Jellyfin MPV Shim open only a DirectStream or TranscodingUrl
// route and found neither (#5871). A request that refuses direct stream keeps
// that refusal.
func TestPlaybackInfoImageSubtitleKeepsDirectStreamWithDirectPlay(t *testing.T) {
	const embedImage = `"SubtitleProfiles":[{"Format":"dvdsub","Method":"Embed"},{"Format":"pgssub","Method":"Embed"}]`
	for _, tc := range []struct {
		name                     string
		body                     string
		directPlay, directStream bool
	}{
		{"embedded image subtitle", `{"SubtitleStreamIndex":4,"DeviceProfile":{` + embedImage + `}}`, true, true},
		{"direct stream refused", `{"SubtitleStreamIndex":4,"EnableDirectStream":false,"DeviceProfile":{` + embedImage + `}}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, item := newSubtitleSelectionHandler(t)
			source := postPlaybackInfo(t, h, item, tc.body).MediaSources[0]
			if source.SupportsDirectPlay != tc.directPlay || source.SupportsDirectStream != tc.directStream {
				t.Fatalf("DirectPlay=%v DirectStream=%v, want %v %v", source.SupportsDirectPlay, source.SupportsDirectStream, tc.directPlay, tc.directStream)
			}
			if tc.directPlay && (!strings.Contains(source.DirectStreamURL, "static=true") || source.TranscodingURL != "") {
				t.Fatalf("DirectStreamUrl=%q TranscodingUrl=%q", source.DirectStreamURL, source.TranscodingURL)
			}
		})
	}
}
