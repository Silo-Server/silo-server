package playback

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func TestServeDirectPlayHTTPContract(t *testing.T) {
	const content = "0123456789abcdefghijklmnopqrstuvwxyz"
	filePath := writeDirectPlayFixture(t, "fixture.mp4", content)

	serve := func(method, rangeHeader, ifMatch, ifRange, ifNoneMatch string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/stream", nil)
		if rangeHeader != "" {
			req.Header.Set("Range", rangeHeader)
		}
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		if ifRange != "" {
			req.Header.Set("If-Range", ifRange)
		}
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		rr := httptest.NewRecorder()
		if err := ServeDirectPlay(rr, req, filePath); err != nil {
			t.Fatalf("ServeDirectPlay: %v", err)
		}
		return rr
	}

	full := serve(http.MethodGet, "", "", "", "")
	if full.Code != http.StatusOK {
		t.Fatalf("full status = %d, want 200", full.Code)
	}
	if body := full.Body.String(); body != content {
		t.Fatalf("full body = %q, want %q", body, content)
	}
	if got := full.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("Accept-Ranges = %q, want bytes", got)
	}
	etag := full.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("ETag omitted on %s", runtime.GOOS)
	}
	if strings.HasPrefix(etag, "W/") || !strings.HasPrefix(etag, "\"") || !strings.HasSuffix(etag, "\"") {
		t.Fatalf("ETag = %q, want a strong quoted validator", etag)
	}

	t.Run("HEAD", func(t *testing.T) {
		rr := serve(http.MethodHead, "", "", "", "")
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rr.Code)
		}
		if rr.Body.Len() != 0 {
			t.Fatalf("body length = %d, want 0", rr.Body.Len())
		}
		if rr.Header().Get("ETag") != etag {
			t.Fatalf("ETag = %q, want %q", rr.Header().Get("ETag"), etag)
		}
		if rr.Header().Get("Accept-Ranges") != "bytes" {
			t.Fatalf("Accept-Ranges = %q, want bytes", rr.Header().Get("Accept-Ranges"))
		}
		if rr.Header().Get("Content-Length") != fmt.Sprint(len(content)) {
			t.Fatalf("Content-Length = %q, want %d", rr.Header().Get("Content-Length"), len(content))
		}
	})

	tests := []struct {
		name        string
		rangeHeader string
		wantStatus  int
		wantRange   string
		wantBody    string
		wantStart   int64
	}{
		{
			name:        "bounded range",
			rangeHeader: "bytes=5-9",
			wantStatus:  http.StatusPartialContent,
			wantRange:   fmt.Sprintf("bytes 5-9/%d", len(content)),
			wantBody:    content[5:10],
			wantStart:   5,
		},
		{
			name:        "syntactically invalid range",
			rangeHeader: "bytes=invalid",
			wantStatus:  http.StatusRequestedRangeNotSatisfiable,
			wantRange:   fmt.Sprintf("bytes */%d", len(content)),
		},
		{
			name:        "unsatisfiable range",
			rangeHeader: "bytes=999-1000",
			wantStatus:  http.StatusRequestedRangeNotSatisfiable,
			wantRange:   fmt.Sprintf("bytes */%d", len(content)),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resumesBefore := counterValue(t, directStreamRangeResumes)
			rr := serve(http.MethodGet, tt.rangeHeader, "", "", "")
			if rr.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body = %q", rr.Code, tt.wantStatus, rr.Body.String())
			}
			if got := rr.Header().Get("Content-Range"); got != tt.wantRange {
				t.Fatalf("Content-Range = %q, want %q", got, tt.wantRange)
			}
			if tt.wantStatus == http.StatusPartialContent && rr.Body.String() != tt.wantBody {
				t.Fatalf("body = %q, want %q", rr.Body.String(), tt.wantBody)
			}
			if tt.wantStatus == http.StatusPartialContent {
				if got := directStreamRangeStart(rr.Code, rr.Header().Get("Content-Range")); got != tt.wantStart {
					t.Fatalf("range start = %d, want %d", got, tt.wantStart)
				}
				if got := counterValue(t, directStreamRangeResumes); got != resumesBefore+1 {
					t.Fatalf("resume counter = %v, want %v", got, resumesBefore+1)
				}
			}
		})
	}

	conditional := []struct {
		name                          string
		rangeHeader                   string
		ifMatch, ifRange, ifNoneMatch string
		wantStatus                    int
		wantBody                      string
	}{
		{name: "matching If-Range", rangeHeader: "bytes=7-", ifRange: etag, wantStatus: http.StatusPartialContent, wantBody: content[7:]},
		{name: "stale If-Range", rangeHeader: "bytes=7-", ifRange: "\"stale\"", wantStatus: http.StatusOK, wantBody: content},
		{name: "bounded range with matching If-Match", rangeHeader: "bytes=7-11", ifMatch: etag, wantStatus: http.StatusPartialContent, wantBody: content[7:12]},
		{name: "bounded range with stale If-Match", rangeHeader: "bytes=7-11", ifMatch: "\"stale\"", wantStatus: http.StatusPreconditionFailed},
		{name: "If-None-Match", ifNoneMatch: etag, wantStatus: http.StatusNotModified},
	}
	for _, tt := range conditional {
		t.Run(tt.name, func(t *testing.T) {
			rr := serve(http.MethodGet, tt.rangeHeader, tt.ifMatch, tt.ifRange, tt.ifNoneMatch)
			if rr.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", rr.Code, tt.wantStatus)
			}
			if body := rr.Body.String(); body != tt.wantBody {
				t.Fatalf("body = %q, want %q", body, tt.wantBody)
			}
		})
	}
}

// TestServeDirectPlayReplacementAtSamePath renames a file over the served one
// with the same size and modification time. The replacement has a new inode and
// change time, and the second row also changes the last byte. The 192 KiB
// fixture is above the whole-file threshold, so the tag samples the head and
// the tail.
func TestServeDirectPlayReplacementAtSamePath(t *testing.T) {
	const size = 192 * 1024
	fixture := make([]byte, size)
	for i := range fixture {
		fixture[i] = byte(i % 251)
	}
	lastByteChanged := bytes.Clone(fixture)
	lastByteChanged[size-1] ^= 0xff
	mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	tests := []struct {
		name        string
		replacement []byte
		wantStatus  int
		wantBody    []byte
		wantSameTag bool
	}{
		{name: "same bytes renamed over", replacement: fixture, wantStatus: http.StatusPartialContent, wantBody: fixture[100000:], wantSameTag: true},
		{name: "last byte changed renamed over", replacement: lastByteChanged, wantStatus: http.StatusOK, wantBody: lastByteChanged, wantSameTag: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "movie.mkv")
			write := func(p string, body []byte) {
				t.Helper()
				if err := os.WriteFile(p, body, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(p, mtime, mtime); err != nil {
					t.Fatal(err)
				}
			}
			write(path, fixture)

			first := httptest.NewRecorder()
			if err := ServeDirectPlay(first, httptest.NewRequest(http.MethodGet, "/stream", nil), path); err != nil {
				t.Fatal(err)
			}
			firstTag := first.Header().Get("ETag")
			if firstTag == "" {
				t.Fatal("first response omitted ETag")
			}

			partial := path + ".partial"
			write(partial, tt.replacement)
			if err := os.Rename(partial, path); err != nil {
				t.Fatal(err)
			}

			req := httptest.NewRequest(http.MethodGet, "/stream", nil)
			req.Header.Set("Range", "bytes=100000-")
			req.Header.Set("If-Range", firstTag)
			rr := httptest.NewRecorder()
			if err := ServeDirectPlay(rr, req, path); err != nil {
				t.Fatal(err)
			}
			if rr.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", rr.Code, tt.wantStatus)
			}
			if body := rr.Body.Bytes(); !bytes.Equal(body, tt.wantBody) {
				t.Fatalf("body length = %d, want %d bytes equal to the expected content", len(body), len(tt.wantBody))
			}
			if sameTag := rr.Header().Get("ETag") == firstTag; sameTag != tt.wantSameTag {
				t.Fatalf("ETag = %q, first = %q; same = %v, want %v", rr.Header().Get("ETag"), firstTag, sameTag, tt.wantSameTag)
			}
		})
	}
}

// writeDirectPlayFixture writes content to a temp file and returns its path.
func writeDirectPlayFixture(t *testing.T, name, content string) string {
	t.Helper()
	filePath := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(filePath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return filePath
}

func counterValue(t testing.TB, counter prometheus.Counter) float64 {
	t.Helper()
	metric := &dto.Metric{}
	if err := counter.Write(metric); err != nil {
		t.Fatalf("read counter: %v", err)
	}
	return metric.GetCounter().GetValue()
}
