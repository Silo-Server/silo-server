package jellycompat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// limitsCompatSessionManager reports fixed playback limits for every account.
type limitsCompatSessionManager struct {
	*testCompatSessionManager
	limits playback.SessionLimits
	err    error
}

func (m *limitsCompatSessionManager) LimitsForUser(context.Context, int) (playback.SessionLimits, error) {
	return m.limits, m.err
}

// The client's profile takes the source's codecs in MP4 and HLS but not the
// source's MKV, so a remux is the route: HLS when the client accepts it,
// progressive otherwise.
const transcodePolicyPlaybackInfoBody = `{"DeviceProfile":{` +
	`"DirectPlayProfiles":[{"Type":"Video","Container":"mp4","VideoCodec":"h264","AudioCodec":"aac"}],` +
	`"TranscodingProfiles":[{"Type":"Video","Protocol":"hls","Container":"ts","VideoCodec":"h264","AudioCodec":"aac"}]}}`

// newTranscodePolicyHandler serves an H.264/AAC MKV, which the profile above
// takes as it is in MP4 or HLS.
func newTranscodePolicyHandler(t *testing.T) (*PlaybackHandler, string) {
	t.Helper()
	handler, routeID := newSubtitleSelectionHandler(t)
	version := subtitleSelectionVersion()
	version.CodecVideo, version.CodecAudio = "h264", "aac"
	handler.content = &stubContentService{detail: &upstreamItemDetail{ContentID: "movie-1", Versions: []catalog.FileVersion{version}}}
	return handler, routeID
}

// servePlaybackInfoAs posts body to PlaybackInfo as account 7.
func servePlaybackInfoAs(handler *PlaybackHandler, routeID, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/Items/"+routeID+"/PlaybackInfo", strings.NewReader(body))
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("id", routeID)
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx)
	ctx = context.WithValue(ctx, compatSessionKey, &Session{Token: "token-1", StreamAppUserID: 7, ProfileID: "profile-1"})
	rr := httptest.NewRecorder()
	handler.HandlePlaybackInfo(rr, req.WithContext(ctx))
	return rr
}

func postTranscodePolicyPlaybackInfo(t *testing.T, handler *PlaybackHandler, routeID, body string) mediaSourceDTO {
	t.Helper()
	rr := servePlaybackInfoAs(handler, routeID, body)
	if rr.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var response playbackInfoResponseDTO
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(response.MediaSources) != 1 {
		t.Fatalf("media sources = %+v", response.MediaSources)
	}
	return response.MediaSources[0]
}

func TestPlaybackInfoHLSWhenVideoTranscodingIsOff(t *testing.T) {
	for _, tc := range []struct {
		name                string
		option              string
		allowAudio, wantHLS bool
	}{
		{"copy both", "", false, true},
		{"audio conversion allowed", `"AllowAudioStreamCopy":false,`, true, true},
		{"audio conversion forbidden", `"AllowAudioStreamCopy":false,`, false, false},
		{"video conversion forbidden", `"AllowVideoStreamCopy":false,`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, route := newTranscodePolicyHandler(t)
			h.JWTSecret = "secret"
			h.sessionMgr = &limitsCompatSessionManager{
				testCompatSessionManager: &testCompatSessionManager{},
				limits:                   playback.SessionLimits{TranscodingDisabled: true, AudioTranscodingDisabled: !tc.allowAudio},
			}
			body := "{" + tc.option + transcodePolicyPlaybackInfoBody[1:]
			if !tc.wantHLS {
				rr := servePlaybackInfoAs(h, route, body)
				var response playbackInfoResponseDTO
				if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil || rr.Code != http.StatusOK || response.ErrorCode != playbackErrorNoCompatibleStream {
					t.Fatalf("PlaybackInfo = %d %s (%v), want NoCompatibleStream", rr.Code, rr.Body.String(), err)
				}
				return
			}
			source := postTranscodePolicyPlaybackInfo(t, h, route, body)
			if !source.SupportsTranscoding || !strings.Contains(source.TranscodingURL, "/remux-ts-v1/") || source.SupportsDirectStream {
				t.Fatalf("expected HLS remux, got %q, direct stream %t", source.TranscodingURL, source.SupportsDirectStream)
			}
		})
	}
}
