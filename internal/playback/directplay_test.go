package playback

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func TestMediaMIMETypesListsEveryKnownTypeOnce(t *testing.T) {
	got := MediaMIMETypes()
	if !slices.IsSorted(got) || len(slices.Compact(slices.Clone(got))) != len(got) {
		t.Fatalf("MediaMIMETypes() = %v, want sorted and unique", got)
	}
	for ext, mime := range mediaMIMETypes {
		if !slices.Contains(got, mime) {
			t.Errorf("MediaMIMETypes() is missing %q (for %s)", mime, ext)
		}
	}
	if slices.Contains(got, "application/octet-stream") {
		t.Error("MediaMIMETypes() must list only types of known extensions")
	}
}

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

func TestServeDirectPlayConditionalDiagnostics(t *testing.T) {
	filePath := writeDirectPlayFixture(t, "private-fixture.mp4", "0123456789")

	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	initial := httptest.NewRecorder()
	if err := ServeDirectPlay(initial, httptest.NewRequest(http.MethodGet, "/stream", nil), filePath); err != nil {
		t.Fatal(err)
	}
	currentETag := initial.Header().Get("ETag")
	if currentETag == "" {
		t.Fatal("initial response omitted ETag")
	}

	tests := []struct {
		name            string
		rangeHeader     string
		headerName      string
		validator       string
		wantStatus      int
		wantResult      string
		fingerprintName string
	}{
		{
			name:            "If-Match mismatch",
			rangeHeader:     "bytes=2-4",
			headerName:      "If-Match",
			validator:       "\"stale-private-if-match\"",
			wantStatus:      http.StatusPreconditionFailed,
			wantResult:      directStreamConditionalIfMatchFailed,
			fingerprintName: "if_match_fingerprint",
		},
		{
			name:            "If-Range mismatch",
			rangeHeader:     "bytes=2-4",
			headerName:      "If-Range",
			validator:       "\"stale-private-if-range\"",
			wantStatus:      http.StatusOK,
			wantResult:      directStreamConditionalIfRangeMismatched,
			fingerprintName: "if_range_fingerprint",
		},
		{
			name:            "If-Range match with unsatisfiable range",
			rangeHeader:     "bytes=999-1000",
			headerName:      "If-Range",
			validator:       currentETag,
			wantStatus:      http.StatusRequestedRangeNotSatisfiable,
			wantResult:      directStreamConditionalIfRangeMatched,
			fingerprintName: "if_range_fingerprint",
		},
		{
			name:            "If-Range match with ignored aggregate ranges",
			rangeHeader:     "bytes=0-9,0-9",
			headerName:      "If-Range",
			validator:       currentETag,
			wantStatus:      http.StatusOK,
			wantResult:      directStreamConditionalIfRangeMatched,
			fingerprintName: "if_range_fingerprint",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs.Reset()
			req := httptest.NewRequest(http.MethodGet, "/stream", nil)
			req.Header.Set("Range", tt.rangeHeader)
			req.Header.Set(tt.headerName, tt.validator)
			rr := httptest.NewRecorder()
			if err := ServeDirectPlay(rr, req, filePath); err != nil {
				t.Fatal(err)
			}
			if rr.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", rr.Code, tt.wantStatus)
			}

			var record map[string]any
			if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
				t.Fatalf("decode structured log %q: %v", logs.String(), err)
			}
			if got := record["conditional_result"]; got != tt.wantResult {
				t.Fatalf("conditional_result = %v, want %q", got, tt.wantResult)
			}
			if got := record["had_if_match"]; got != (tt.headerName == "If-Match") {
				t.Fatalf("had_if_match = %v, want %v", got, tt.headerName == "If-Match")
			}
			if got := record[tt.fingerprintName]; got != directStreamValidatorFingerprint(tt.validator) {
				t.Fatalf("%s = %v, want request fingerprint", tt.fingerprintName, got)
			}
			responseETag := rr.Header().Get("ETag")
			if tt.wantStatus == http.StatusRequestedRangeNotSatisfiable {
				// ServeContent strips ETag from its 416 response, but the end log
				// still fingerprints the validator used for If-Range evaluation.
				responseETag = currentETag
			}
			if got := record["etag_fingerprint"]; got != directStreamValidatorFingerprint(responseETag) {
				t.Fatalf("etag_fingerprint = %v, want response ETag fingerprint", got)
			}
			if strings.Contains(logs.String(), strings.Trim(tt.validator, "\"")) {
				t.Fatalf("structured log leaked raw request validator: %s", logs.String())
			}
			if strings.Contains(logs.String(), strings.Trim(responseETag, "\"")) {
				t.Fatalf("structured log leaked raw response validator: %s", logs.String())
			}
			if strings.Contains(logs.String(), filePath) {
				t.Fatalf("structured log leaked media path: %s", logs.String())
			}
		})
	}
}

func TestServeDirectPlayChangedEntityRejectsOldValidators(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "fixture.mp4")
	const original = "original bytes"
	if err := os.WriteFile(filePath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	originalTime := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(filePath, originalTime, originalTime); err != nil {
		t.Fatal(err)
	}

	first := httptest.NewRecorder()
	if err := ServeDirectPlay(first, httptest.NewRequest(http.MethodGet, "/stream", nil), filePath); err != nil {
		t.Fatal(err)
	}
	oldETag := first.Header().Get("ETag")
	if oldETag == "" {
		t.Fatalf("ETag omitted on supported platform %s", runtime.GOOS)
	}

	const replacement = "replaced bytes"
	if len(replacement) != len(original) {
		t.Fatal("test fixture must preserve file size")
	}

	// Size and mtime are pinned identical on purpose, so only the bytes
	// distinguish the two entities. The tag cache notices the rewrite only
	// through the filesystem revision, and Linux stamps ctime from a coarse
	// clock: a rewrite inside one tick keeps the revision, the cached tag is
	// returned, and the test would fail for a reason that has nothing to do
	// with the tag's inputs. Rewrite until the revision actually moves.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := os.WriteFile(filePath, []byte(replacement), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filePath, originalTime, originalTime); err != nil {
			t.Fatal(err)
		}
		probe := httptest.NewRecorder()
		if err := ServeDirectPlay(probe, httptest.NewRequest(http.MethodGet, "/stream", nil), filePath); err != nil {
			t.Fatal(err)
		}
		if probe.Header().Get("ETag") != oldETag {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ETag never changed across a same-size replacement with different bytes")
		}
		time.Sleep(time.Millisecond)
	}

	req := httptest.NewRequest(http.MethodGet, "/stream", nil)
	req.Header.Set("Range", "bytes=5-")
	req.Header.Set("If-Range", oldETag)
	rr := httptest.NewRecorder()
	if err := ServeDirectPlay(rr, req, filePath); err != nil {
		t.Fatal(err)
	}
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	if body, err := io.ReadAll(rr.Result().Body); err != nil || string(body) != replacement {
		t.Fatalf("body = %q, err = %v; want full replacement entity", body, err)
	}
	if newETag := rr.Header().Get("ETag"); newETag == oldETag {
		t.Fatalf("ETag did not change after replacement: %q", newETag)
	}

	ifMatchRequest := httptest.NewRequest(http.MethodGet, "/stream", nil)
	ifMatchRequest.Header.Set("Range", "bytes=5-8")
	ifMatchRequest.Header.Set("If-Match", oldETag)
	ifMatchResponse := httptest.NewRecorder()
	if err := ServeDirectPlay(ifMatchResponse, ifMatchRequest, filePath); err != nil {
		t.Fatal(err)
	}
	if ifMatchResponse.Code != http.StatusPreconditionFailed {
		t.Fatalf("If-Match status = %d, want 412", ifMatchResponse.Code)
	}
	if ifMatchResponse.Body.Len() != 0 {
		t.Fatalf("If-Match body length = %d, want 0", ifMatchResponse.Body.Len())
	}
	if newETag := ifMatchResponse.Header().Get("ETag"); newETag == oldETag {
		t.Fatalf("If-Match response did not expose the replacement ETag: %q", newETag)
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

// TestDirectPlayEntityTagFailsOnShortSampleRead stats a 192 KiB file, shrinks
// it, and asks for the tag: the sample read comes up short, and a tag for
// bytes that were never read must not be returned or cached.
func TestDirectPlayEntityTagFailsOnShortSampleRead(t *testing.T) {
	path := writeDirectPlayFixture(t, "movie.mkv", strings.Repeat("x", 192*1024))
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Errorf("close fixture: %v", err)
		}
	})
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 1024); err != nil {
		t.Fatal(err)
	}

	tag, err := DirectPlayEntityTag(file, info)
	if err == nil {
		t.Fatalf("DirectPlayEntityTag after truncation = (%q, nil), want an error", tag)
	}
	if tag != "" {
		t.Fatalf("DirectPlayEntityTag after truncation returned tag %q with error %v, want an empty tag", tag, err)
	}
}

// TestDirectPlayEntityTagWithoutRevisionMatchesCachedTag checks the branch
// that skips the cache: a FileInfo with no platform stat data must still get
// the tag the cached branch gives. On Windows the revision ignores FileInfo,
// so there it covers the cached branch only.
func TestDirectPlayEntityTagWithoutRevisionMatchesCachedTag(t *testing.T) {
	filePath := writeDirectPlayFixture(t, "fixture.mp4", "abcdef")
	file, err := os.Open(filePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Errorf("close fixture: %v", err)
		}
	})

	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	withoutRevision, err := DirectPlayEntityTag(file, fileInfoWithoutSystem{FileInfo: info})
	if err != nil {
		t.Fatalf("DirectPlayEntityTag without revision: %v", err)
	}
	withRevision, err := DirectPlayEntityTag(file, info)
	if err != nil {
		t.Fatalf("DirectPlayEntityTag with revision: %v", err)
	}
	if withoutRevision == "" || withRevision == "" {
		t.Fatalf("tags = (%q without revision, %q with revision), want both non-empty", withoutRevision, withRevision)
	}
	if withoutRevision != withRevision {
		t.Fatalf("tag without revision = %q, with revision = %q, want equal", withoutRevision, withRevision)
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

type fileInfoWithoutSystem struct {
	os.FileInfo
}

func (fileInfoWithoutSystem) Sys() any {
	return nil
}

func counterValue(t testing.TB, counter prometheus.Counter) float64 {
	t.Helper()
	metric := &dto.Metric{}
	if err := counter.Write(metric); err != nil {
		t.Fatalf("read counter: %v", err)
	}
	return metric.GetCounter().GetValue()
}

type deadlineResponseWriter struct {
	header http.Header
	status int
}

func (w *deadlineResponseWriter) Header() http.Header {
	return w.header
}

func (w *deadlineResponseWriter) WriteHeader(status int) {
	w.status = status
}

func (w *deadlineResponseWriter) Write([]byte) (int, error) {
	return 0, os.ErrDeadlineExceeded
}

// truncateOnHeader runs truncate on the first Header call, then behaves as a
// plain ResponseRecorder.
type truncateOnHeader struct {
	*httptest.ResponseRecorder
	truncate func()
}

func (w *truncateOnHeader) Header() http.Header {
	if truncate := w.truncate; truncate != nil {
		w.truncate = nil
		truncate()
	}
	return w.ResponseRecorder.Header()
}

// TestServeDirectPlaySampleReadFailureServesWithoutETag truncates the fixture
// to zero bytes after ServeDirectPlay has stat'd it and before the tag samples
// it, so the sample read comes up short. A failed tag costs the response its
// ETag, not the request: the serve returns no error and answers 200 with what
// the file holds now, which is nothing, and no ETag. A resume that sends
// Range with If-Range finds no tag to match, so it also gets the full 200
// rather than a 206 or 416. The truncation hangs on the first Header call,
// which is the first use of the writer after f.Stat; a reordering of that code
// must move the interception to the new stat-to-read boundary.
func TestServeDirectPlaySampleReadFailureServesWithoutETag(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
	}{
		{name: "plain get"},
		{name: "range with if-range", headers: map[string]string{"Range": "bytes=0-3", "If-Range": `"dsr2-0123"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeDirectPlayFixture(t, "movie.mp4", "synthetic media")
			w := &truncateOnHeader{
				ResponseRecorder: httptest.NewRecorder(),
				truncate: func() {
					if err := os.Truncate(path, 0); err != nil {
						t.Fatal(err)
					}
				},
			}
			req := httptest.NewRequest(http.MethodGet, "/stream", nil)
			for name, value := range tc.headers {
				req.Header.Set(name, value)
			}

			if err := ServeDirectPlay(w, req, path); err != nil {
				t.Fatalf("ServeDirectPlay error = %v, want nil", err)
			}

			header := w.Result().Header
			if w.Code != http.StatusOK || w.Body.Len() != 0 || header.Get("ETag") != "" {
				t.Fatalf("status = %d, body = %q, ETag = %q, want 200, an empty body and no ETag", w.Code, w.Body.String(), header.Get("ETag"))
			}
			if got := header.Get("Content-Type"); got != "video/mp4" {
				t.Errorf("Content-Type = %q, want video/mp4", got)
			}
		})
	}
}
