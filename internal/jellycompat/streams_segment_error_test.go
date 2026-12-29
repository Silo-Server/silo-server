package jellycompat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// TestHLSSegmentErrorResponse pins the never-500 contract for the HLS segment
// handler: a segment that will never materialize (absent, or whose transcode
// process started then died) maps to 404 like Jellyfin, and only genuinely
// unexpected errors keep the 500.
func TestHLSSegmentErrorResponse(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"segment not found", playback.ErrSegmentNotFound, http.StatusNotFound, "NotFound"},
		{"tone-map source changed", tonemap.ErrSourceRevisionChanged, http.StatusUnsupportedMediaType, "TranscodeUnsupported"},
		{"tone-map validation unavailable", playback.ErrToneMapSourceValidationUnavailable, http.StatusServiceUnavailable, "TranscodeUnavailable"},
		{"tone-map executor unavailable", playback.ErrToneMapExecutorUnavailable, http.StatusServiceUnavailable, "TranscodeUnavailable"},
		{"tone-map preflight rejected", tonemap.ErrSourcePreflightRejected, http.StatusUnsupportedMediaType, "TranscodeUnsupported"},
		{
			name:       "wrapped manifest not ready from recovery",
			err:        fmt.Errorf("restart segment: %w", playback.ErrManifestNotReady),
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "NotReady",
		},
		{
			// WaitForSegment wraps the ffmpeg exit error as
			// fmt.Errorf("%w: %v", ErrTranscodeFailed, waitErr) — this is exactly the
			// error that hit the catch-all 500 in production (Fire TV, seg_00000.ts).
			name:       "wrapped transcode failed",
			err:        fmt.Errorf("%w: exit status 1", playback.ErrTranscodeFailed),
			wantStatus: http.StatusNotFound,
			wantCode:   "NotFound",
		},
		{
			name:       "unexpected error stays 500",
			err:        errors.New("stat segment: permission denied"),
			wantStatus: http.StatusInternalServerError,
			wantCode:   "ServerError",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, code, _ := hlsSegmentErrorResponse(tt.err)
			if status != tt.wantStatus || code != tt.wantCode {
				t.Fatalf("hlsSegmentErrorResponse(%v) = (%d, %q), want (%d, %q)",
					tt.err, status, code, tt.wantStatus, tt.wantCode)
			}
		})
	}
}

// A Jellyfin segment is playback progress once its bytes reach the client. A
// playlist, an init segment and a segment the node fails are not, however often
// the client asks.
func TestHLSSegmentDeliveryIsPlaybackProgress(t *testing.T) {
	var status atomic.Int64
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte("media"))
	}))
	t.Cleanup(node.Close)
	f := newCompatMoveFixtureOn(t, node.URL, false, noderouting.EgressAPI)
	for _, tc := range []struct {
		name, segment, container string
		status                   int
		want                     []int
	}{
		{"init segment", "init", "mp4", http.StatusOK, nil},
		{"failed segment", "seg_00019", "ts", http.StatusNotFound, nil},
		{"segment", "seg_00019", "ts", http.StatusOK, []int{19}},
	} {
		status.Store(int64(tc.status))
		f.sessions.delivered = nil
		routeCtx := chi.NewRouteContext()
		routeCtx.URLParams.Add("id", "item-1")
		routeCtx.URLParams.Add("playlistId", "play-1")
		routeCtx.URLParams.Add("segmentId", tc.segment)
		routeCtx.URLParams.Add("segmentContainer", tc.container)
		ctx := context.WithValue(t.Context(), chi.RouteCtxKey, routeCtx)
		ctx = context.WithValue(ctx, compatSessionKey, &Session{Token: "compat-token", StreamAppUserID: 7})
		recorder := httptest.NewRecorder()
		f.handler.HandleHLSSegment(recorder, httptest.NewRequest(http.MethodGet, "/Videos/item-1/hls/play-1/"+tc.segment+"."+tc.container, nil).WithContext(ctx))
		if recorder.Code != tc.status {
			t.Fatalf("%s: status = %d %s, want %d", tc.name, recorder.Code, recorder.Body.String(), tc.status)
		}
		if !slices.Equal(f.sessions.delivered, tc.want) {
			t.Errorf("%s: delivered %v, want %v", tc.name, f.sessions.delivered, tc.want)
		}
	}
}
