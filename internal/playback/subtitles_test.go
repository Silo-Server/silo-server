package playback

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestConvertToVTTCueText converts whole SRT documents. Real SRT files break
// the blank-line rule between cues in several ways; each cue must still come
// out as its own WebVTT cue.
func TestConvertToVTTCueText(t *testing.T) {
	for name, tc := range map[string]struct{ input, want string }{
		"plain cues unchanged": {
			"1\n00:00:01,000 --> 00:00:02,500\n<i>First</i> line\nSecond line\n\n2\n00:00:03,000 --> 00:00:04,000\nThird\n",
			"WEBVTT\n\n1\n00:00:01.000 --> 00:00:02.500\n<i>First</i> line\nSecond line\n\n2\n00:00:03.000 --> 00:00:04.000\nThird\n\n",
		},
		// A right-to-left cue asking for the top of the frame, with the CRLF line
		// endings and BOM that Windows-authored SRT files often carry.
		"CRLF BOM right-to-left cue": {
			"\ufeff1\r\n00:00:01,000 --> 00:00:03,000\r\n{\\an8}(مرحبا)، هذا سطر\r\nسطر ثان\r\n\r\n",
			"WEBVTT\n\n1\n00:00:01.000 --> 00:00:03.000 line:0\n(مرحبا)، هذا سطر\nسطر ثان\n\n\n",
		},
		"numbered cue without a blank line": {
			"1\n00:00:01,000 --> 00:00:02,000\nOne\n2\n00:00:03,000 --> 00:00:04,000\n{\\an8}Two\n",
			"WEBVTT\n\n1\n00:00:01.000 --> 00:00:02.000\nOne\n\n2\n00:00:03.000 --> 00:00:04.000 line:0\nTwo\n\n",
		},
		"back-to-back timing lines": {
			"00:00:01,000 --> 00:00:02,000\n00:00:03,000 --> 00:00:04,000\nTwo\n",
			"WEBVTT\n\n00:00:01.000 --> 00:00:02.000\n\n00:00:03.000 --> 00:00:04.000\nTwo\n\n",
		},
		"whitespace-only separator": {
			"1\n00:00:01,000 --> 00:00:02,000\nOne\n \n2\n00:00:03,000 --> 00:00:04,000\nTwo\n",
			"WEBVTT\n\n1\n00:00:01.000 --> 00:00:02.000\nOne\n\n2\n00:00:03.000 --> 00:00:04.000\nTwo\n\n",
		},
		// A stray CR before the settings would read as a line break.
		"stray carriage returns": {
			"1\r\r\n00:00:01,000 --> 00:00:02,000\r\r\n{\\an8}Top\r\r\n",
			"WEBVTT\n\n1\n00:00:01.000 --> 00:00:02.000 line:0\nTop\n\n",
		},
		"CR-only line endings": {
			"1\r00:00:01,000 --> 00:00:02,000\r{\\an8}Top\r\r2\r00:00:03,000 --> 00:00:04,000\rTwo\r",
			"WEBVTT\n\n1\n00:00:01.000 --> 00:00:02.000 line:0\nTop\n\n2\n00:00:03.000 --> 00:00:04.000\nTwo\n\n",
		},
		// An arrow in cue text must not start a new cue.
		"arrow in cue text": {
			"1\n00:00:01,000 --> 00:00:02,000\n{\\an8}Meet at 10:30. --> go now\nSecond line\n",
			"WEBVTT\n\n1\n00:00:01.000 --> 00:00:02.000 line:0\nMeet at 10:30. --> go now\nSecond line\n\n",
		},
		"period milliseconds": {
			"1\n00:00:01.000 --> 00:00:02.000\n{\\an8}Top\n",
			"WEBVTT\n\n1\n00:00:01.000 --> 00:00:02.000 line:0\nTop\n\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ConvertToVTT([]byte(tc.input), "srt")
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestServeSubtitleRequestWeakETagAnd304(t *testing.T) {
	body := []byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nHello world\n")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/subtitles/0.vtt", nil)
	ServeSubtitleRequest(rec, req, body, "vtt")
	if rec.Code != http.StatusOK || rec.Body.String() != string(body) {
		t.Fatalf("cold = %d %q", rec.Code, rec.Body.String())
	}
	etag := rec.Header().Get("ETag")
	if !strings.HasPrefix(etag, `W/"`) || !strings.HasSuffix(etag, `"`) {
		t.Fatalf("ETag = %q, want weak ETag W/\"...\"", etag)
	}
	// 200 GET leaves Vary: Accept-Encoding to compression middleware so it is never duplicated.
	if got := rec.Header().Values("Vary"); len(got) != 0 {
		t.Fatalf("200 GET Vary = %q, want empty (set by compression middleware)", got)
	}
	if rec.Header().Get("Content-Type") != "text/vtt; charset=utf-8" {
		t.Fatalf("Content-Type = %q", rec.Header().Get("Content-Type"))
	}

	headRec := httptest.NewRecorder()
	ServeSubtitleRequest(headRec, httptest.NewRequest(http.MethodHead, "/subtitles/0.vtt", nil), body, "vtt")
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 || headRec.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("HEAD = %d len=%d Vary=%q", headRec.Code, headRec.Body.Len(), headRec.Header().Get("Vary"))
	}

	strongForm := strings.TrimPrefix(etag, "W/")
	for _, header := range []string{etag, strongForm, `"other", ` + etag, `*`} {
		t.Run("304/"+header, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/subtitles/0.vtt", nil)
			r.Header.Set("If-None-Match", header)
			w := httptest.NewRecorder()
			ServeSubtitleRequest(w, r, body, "vtt")
			if w.Code != http.StatusNotModified || w.Body.Len() != 0 {
				t.Fatalf("If-None-Match %q = %d len=%d, want 304 empty", header, w.Code, w.Body.Len())
			}
			if w.Header().Get("ETag") != etag || w.Header().Get("Vary") != "Accept-Encoding" {
				t.Fatalf("304 headers: ETag=%q Vary=%q", w.Header().Get("ETag"), w.Header().Get("Vary"))
			}
		})
	}

	// Mismatched ETag serves full 200.
	missReq := httptest.NewRequest(http.MethodGet, "/subtitles/0.vtt", nil)
	missReq.Header.Set("If-None-Match", `W/"deadbeef"`)
	missRec := httptest.NewRecorder()
	ServeSubtitleRequest(missRec, missReq, body, "ass")
	if missRec.Code != http.StatusOK || missRec.Header().Get("Content-Type") != "text/x-ssa; charset=utf-8" || missRec.Body.String() != string(body) {
		t.Fatalf("mismatch = %d ct=%q len=%d", missRec.Code, missRec.Header().Get("Content-Type"), missRec.Body.Len())
	}
}

func TestServeNegotiatedContentVary(t *testing.T) {
	body := []byte("0123456789abcdef0123456789abcdef")
	etag := WeakContentETag(body)
	serve := func(method string, headers map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/asset", nil)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
		w.Header().Set("ETag", etag)
		ServeNegotiatedContent(w, r, "asset.vtt", time.Time{}, bytes.NewReader(body))
		return w
	}
	if w := serve(http.MethodGet, nil); w.Code != http.StatusOK || len(w.Header().Values("Vary")) != 0 {
		t.Fatalf("GET 200 = %d Vary=%q, want empty", w.Code, w.Header().Values("Vary"))
	}
	if w := serve(http.MethodGet, map[string]string{"Range": "bytes=0-3"}); w.Code != http.StatusPartialContent || len(w.Header().Values("Vary")) != 0 {
		t.Fatalf("GET 206 = %d Vary=%q, want empty", w.Code, w.Header().Values("Vary"))
	}
	if w := serve(http.MethodGet, map[string]string{"If-None-Match": etag}); w.Code != http.StatusNotModified || w.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("GET 304 = %d Vary=%q, want Accept-Encoding", w.Code, w.Header().Values("Vary"))
	}
	if w := serve(http.MethodHead, nil); w.Code != http.StatusOK || w.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("HEAD 200 = %d Vary=%q, want Accept-Encoding", w.Code, w.Header().Values("Vary"))
	}
}

func TestServeSubtitleSegmentCacheControl(t *testing.T) {
	dir := t.TempDir()
	cueFile := subtitleCueFileName(0)
	if err := os.WriteFile(filepath.Join(dir, cueFile), []byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nCue one\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &TranscodeSession{
		outputDir: dir,
		opts: TranscodeOpts{
			TargetCodecVideo:   transcodeCodecH264,
			SegmentDuration:    6,
			TotalDuration:      60,
			SubtitleRendition:  true,
			SubtitleTrackIndex: 0,
			SubtitleCodec:      "subrip",
		},
		subtitleSpans: []subtitleCueSpan{
			{file: cueFile, start: 0, end: 2, originKnown: true},
		},
	}

	// Segment 0 is covered by the closed finalized span -> cacheable for 1h.
	rec := httptest.NewRecorder()
	s.ServeSubtitleSegment(rec, httptest.NewRequest(http.MethodGet, "/segment/sub_00000.vtt", nil), "sub_00000.vtt")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Cue one") {
		t.Fatalf("finalized segment = %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, max-age=3600" {
		t.Fatalf("finalized Cache-Control = %q, want private, max-age=3600", got)
	}
	if pragma := rec.Header().Get("Pragma"); pragma != "" {
		t.Fatalf("finalized Pragma = %q, want empty", pragma)
	}

	// Segment 5 is not produced (empty fallback) -> stays no-store.
	fallback := httptest.NewRecorder()
	s.ServeSubtitleSegment(fallback, httptest.NewRequest(http.MethodGet, "/segment/sub_00005.vtt", nil), "sub_00005.vtt")
	if fallback.Code != http.StatusOK || strings.Contains(fallback.Body.String(), " --> ") {
		t.Fatalf("fallback segment = %d %q", fallback.Code, fallback.Body.String())
	}
	if got := fallback.Header().Get("Cache-Control"); got != "no-store, max-age=0" {
		t.Fatalf("fallback Cache-Control = %q, want no-store, max-age=0", got)
	}
}
