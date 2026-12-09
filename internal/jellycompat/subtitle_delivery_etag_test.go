package jellycompat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestDeliverSubtitleWeakETag304AndVary(t *testing.T) {
	cases := []struct {
		name      string
		srcFormat string
		reqFormat string
		data      string
		wantCT    string
	}{
		{
			name:      "vtt",
			srcFormat: "vtt",
			reqFormat: "vtt",
			data:      "WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nHello\n",
			wantCT:    "text/vtt; charset=utf-8",
		},
		{
			name:      "srt",
			srcFormat: "srt",
			reqFormat: "srt",
			data:      "1\n00:00:01,000 --> 00:00:03,000\nHello\n",
			wantCT:    "application/x-subrip; charset=utf-8",
		},
		{
			name:      "ass",
			srcFormat: "ass",
			reqFormat: "ass",
			//nolint:misspell // ASS uses the literal Dialogue record type.
			data:   "[Script Info]\nScriptType: v4.00+\n[Events]\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,Hello\n",
			wantCT: "text/x-ssa; charset=utf-8",
		},
		{
			name:      "js",
			srcFormat: "vtt",
			reqFormat: "js",
			data:      "WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nHello\n",
			wantCT:    "application/json; charset=utf-8",
		},
	}

	h := &PlaybackHandler{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			makeReq := func(ifNoneMatch string) *http.Request {
				r := httptest.NewRequest(http.MethodGet, "/Videos/i1/s1/Subtitles/0/stream."+tc.reqFormat, nil)
				if ifNoneMatch != "" {
					r.Header.Set("If-None-Match", ifNoneMatch)
				}
				rc := chi.NewRouteContext()
				rc.URLParams.Add("routeFormat", tc.reqFormat)
				return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rc))
			}

			cold := httptest.NewRecorder()
			h.deliverSubtitle(cold, makeReq(""), tc.srcFormat, []byte(tc.data), 0)
			if cold.Code != http.StatusOK || cold.Body.Len() == 0 {
				t.Fatalf("cold = %d len=%d", cold.Code, cold.Body.Len())
			}
			if ct := cold.Header().Get("Content-Type"); ct != tc.wantCT {
				t.Fatalf("Content-Type = %q, want %q", ct, tc.wantCT)
			}
			etag := cold.Header().Get("ETag")
			if !strings.HasPrefix(etag, `W/"`) {
				t.Fatalf("ETag = %q, want weak ETag", etag)
			}
			if got := cold.Header().Values("Vary"); len(got) != 0 {
				t.Fatalf("200 GET Vary = %q, want empty (set by compression middleware)", got)
			}
			if cold.Header().Get("Cache-Control") != "private, no-cache" {
				t.Fatalf("Cache-Control = %q, want private, no-cache", cold.Header().Get("Cache-Control"))
			}

			warm := httptest.NewRecorder()
			h.deliverSubtitle(warm, makeReq(etag), tc.srcFormat, []byte(tc.data), 0)
			if warm.Code != http.StatusNotModified || warm.Body.Len() != 0 {
				t.Fatalf("warm If-None-Match = %d len=%d, want 304 empty", warm.Code, warm.Body.Len())
			}
			if warm.Header().Get("ETag") != etag || warm.Header().Get("Vary") != "Accept-Encoding" {
				t.Fatalf("warm headers: ETag=%q Vary=%q", warm.Header().Get("ETag"), warm.Header().Get("Vary"))
			}
		})
	}
}
