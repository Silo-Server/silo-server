package httpstream

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// A handler behind the response-time exclusion writer must still be able to
// hijack the connection: WebSocket upgraders assert http.Hijacker on the
// writer they are handed, and the wrapper sits in front of every response on
// the API listener.
func TestCompressWithExclusionsWriterSupportsHijack(t *testing.T) {
	const reply = "HTTP/1.1 200 OK\r\nContent-Length: 8\r\nConnection: close\r\n\r\nhijacked"
	h := CompressWithExclusions(nil, func(*http.Request, http.Header) bool { return false })(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("writer %T does not implement http.Hijacker", w)
				http.Error(w, "no hijacker", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				t.Errorf("Hijack: %v", err)
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = rw.WriteString(reply)
			_ = rw.Flush()
		}))
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)

	conn, err := net.Dial("tcp", strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\nAccept-Encoding: gzip\r\n\r\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "hijacked" {
		t.Fatalf("hijacked reply: %d %q", resp.StatusCode, body)
	}
}

// Flush still reaches the connection through the wrapper, before and after
// the exclusion decision, and what the handler wrote before a flush decodes
// before the body ends, which progressive subtitle extracts rely on. A
// response held for its declared length streams from its first flush.
func TestCompressWithExclusionsWriterSupportsFlush(t *testing.T) {
	for _, tc := range []struct {
		accept         string
		skip, declared bool
	}{{"gzip", false, false}, {"br", false, false}, {"zstd", false, false}, {"gzip", true, false}, {"gzip, identity;q=0", false, true}, {"br, identity;q=0", false, true}, {"zstd, identity;q=0", false, true}} {
		rec := httptest.NewRecorder()
		h := CompressWithExclusions(nil, func(*http.Request, http.Header) bool { return tc.skip }, "text/plain")(
			http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				if _, ok := w.(http.Flusher); !ok {
					t.Errorf("%s skip=%v: writer %T does not implement http.Flusher", tc.accept, tc.skip, w)
				}
				if tc.declared {
					w.Header().Set("Content-Length", strconv.Itoa(len("chunk and the rest")))
				} else if err := http.NewResponseController(w).Flush(); err != nil {
					t.Errorf("%s skip=%v: Flush before write: %v", tc.accept, tc.skip, err)
				}
				_, _ = io.WriteString(w, "chunk")
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Errorf("%s skip=%v: Flush after write: %v", tc.accept, tc.skip, err)
				}
				if got, _ := decodeBody(rec.Header().Get("Content-Encoding"), rec.Body.Bytes()); got != "chunk" {
					t.Errorf("%s skip=%v: flushed bytes decode to %q before the body ends", tc.accept, tc.skip, got)
				}
				_, _ = io.WriteString(w, " and the rest")
			}))
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Accept-Encoding", tc.accept)
		h.ServeHTTP(rec, r)
		if !rec.Flushed {
			t.Errorf("%s skip=%v: recorder was not flushed", tc.accept, tc.skip)
		}
		if got, err := decodeBody(rec.Header().Get("Content-Encoding"), rec.Body.Bytes()); err != nil || got != "chunk and the rest" {
			t.Errorf("%s skip=%v: body decodes to %q, %v", tc.accept, tc.skip, got, err)
		}
		if length := rec.Header().Get("Content-Length"); tc.declared && length != "" {
			t.Errorf("%s declared: streamed response states Content-Length %s", tc.accept, length)
		}
	}
}

// The compressor applies the coding the client weights highest, ties going to
// br for held bodies at or below 64 KiB and to zstd for larger or streaming
// bodies (then br, then gzip), marks every negotiated response Vary, and leaves
// excluded responses identity-encoded without it. An encoded body the handler
// declared a length for goes out with its encoded length.
func TestCompressWithExclusionsNegotiatesCoding(t *testing.T) {
	var large strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&large, `{"content_id":"movie:%d","title":"Title %d","year":%d},`, i*7919, i, 1950+i%70)
	}
	small := `{"type":"not_found","status":404}`
	problem := `{"type":"https://example.test/problems/not_found","title":"Not found","status":404,"detail":"No catalog item has this id, or the profile cannot see it.","instance":"urn:silo:request:0123456789abcdef01234567","errors":[{"location":"path.id","code":"not_found","detail":"no such item"}]}`
	for _, tc := range []struct {
		name, accept, path, contentType string
		status                          int
		etag, noVary                    bool
		body                            string
		want                            string
	}{
		{name: "browser over HTTPS large body", accept: "gzip, deflate, br, zstd", want: "zstd"},
		{name: "browser over HTTPS small held body", accept: "gzip, deflate, br, zstd", body: problem, want: "br"},
		{name: "client weight beats small-body br tie-break", accept: "zstd;q=1, br;q=0.5, gzip", body: problem, want: "zstd"},
		{name: "URLSession", accept: "gzip, deflate, br", want: "br"},
		{name: "brotli body under one block", accept: "br", body: problem, want: "br"},
		{name: "body under the minimum length", accept: "gzip, br, zstd", body: small},
		{name: "short body when identity is refused", accept: "gzip, identity;q=0", body: small, want: "gzip"},
		{name: "short body when the wildcard refuses identity", accept: "br, *;q=0", body: small, want: "br"},
		{name: "OkHttp", accept: "gzip", want: "gzip"},
		{name: "x-gzip alias in any case", accept: "X-GZIP", want: "gzip"},
		{name: "weights beat server preference", accept: "zstd;q=0.5, br;q=0.8, gzip", want: "gzip"},
		{name: "q=0 refuses a coding", accept: "zstd;q=0, br, gzip", want: "br"},
		{name: "wildcard large body", accept: "*", want: "zstd"},
		{name: "wildcard small held body", accept: "*", body: problem, want: "br"},
		{name: "wildcard covers only unnamed codings", accept: "zstd;q=0, *;q=0.5", want: "br"},
		{name: "wildcard below a named coding", accept: "*;q=0.2, gzip;q=0.5", want: "gzip"},
		{name: "malformed weights are ignored", accept: "br;q=2, gzip;q=x, zstd;q=0.1", want: "zstd"},
		{name: "everything refused", accept: "*;q=0"},
		{name: "identity only", accept: "identity"},
		{name: "identity weighted above every coding", accept: "identity;q=1, gzip;q=0.1"},
		{name: "identity tied with a coding", accept: "gzip, identity", want: "gzip"},
		{name: "no Accept-Encoding"},
		{name: "unsupported codings", accept: "deflate, compress"},
		{name: "problem documents", accept: "zstd", contentType: "application/problem+json", status: http.StatusNotFound, body: problem, want: "zstd"},
		{name: "incompressible type", accept: "gzip", contentType: "image/webp", noVary: true},
		{name: "partial content", accept: "gzip", contentType: "text/vtt", status: http.StatusPartialContent, noVary: true},
		{name: "request exclusion", accept: "gzip", path: "/media", noVary: true},
		{name: "validator-bearing response", accept: "zstd, br, gzip", etag: true, noVary: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := cmp.Or(tc.body, large.String())
			h := CompressWithExclusions(
				func(r *http.Request) bool { return r.URL.Path == "/media" },
				func(_ *http.Request, h http.Header) bool { return h.Get("ETag") != "" },
			)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", cmp.Or(tc.contentType, "application/json; charset=utf-8"))
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				if tc.etag {
					w.Header().Set("ETag", `"v1"`)
				}
				if tc.status == http.StatusPartialContent {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(body)-1, len(body)+10))
				}
				w.WriteHeader(cmp.Or(tc.status, http.StatusOK))
				_, _ = io.WriteString(w, body)
			}))
			r := httptest.NewRequest(http.MethodGet, cmp.Or(tc.path, "/api"), nil)
			if tc.accept != "" {
				r.Header.Set("Accept-Encoding", tc.accept)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)

			got := rec.Header().Get("Content-Encoding")
			if got != tc.want {
				t.Fatalf("Content-Encoding = %q, want %q", got, tc.want)
			}
			wantVary, wantLength := "Accept-Encoding", strconv.Itoa(len(body))
			if tc.noVary {
				wantVary = ""
			}
			if tc.want != "" {
				wantLength = strconv.Itoa(rec.Body.Len())
			}
			if vary, length := rec.Header().Get("Vary"), rec.Header().Get("Content-Length"); vary != wantVary || length != wantLength {
				t.Fatalf("Vary = %q, Content-Length = %q; want %q, %q", vary, length, wantVary, wantLength)
			}
			decoded, err := decodeBody(got, rec.Body.Bytes())
			if err != nil || decoded != body {
				t.Fatalf("body does not decode to the handler's (%d of %d bytes): %v", len(decoded), len(body), err)
			}
		})
	}
}

// decodeBody decodes b in the given content coding, returning what it decoded
// before any error so a stream that has not ended yet can be checked.
func decodeBody(coding string, b []byte) (string, error) {
	var r io.Reader
	switch coding {
	case "":
		return string(b), nil
	case codingGzip:
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return "", err
		}
		r = zr
	case codingBrotli:
		r = brotli.NewReader(bytes.NewReader(b))
	case codingZstd:
		zr, err := zstd.NewReader(bytes.NewReader(b))
		if err != nil {
			return "", err
		}
		defer zr.Close()
		r = zr
	default:
		return "", fmt.Errorf("unexpected coding %q", coding)
	}
	out, err := io.ReadAll(r)
	return string(out), err
}

func TestAcceptsGzipNegotiatesLikeTheCompressor(t *testing.T) {
	cases := []struct {
		values []string
		want   bool
	}{
		{nil, false},
		{[]string{"gzip, deflate, br"}, true},
		{[]string{"x-gzip"}, true},
		{[]string{"*"}, true},
		{[]string{"gzip;q=0, identity"}, false},
		{[]string{"gzip;q=0.5, identity;q=1"}, false},
		{[]string{"gzip;q=abc"}, false},
		{[]string{"deflate", "gzip"}, true},
		{[]string{"identity"}, false},
	}
	for _, tc := range cases {
		if got := AcceptsGzip(tc.values); got != tc.want {
			t.Errorf("AcceptsGzip(%q) = %v, want %v", tc.values, got, tc.want)
		}
	}
}

func TestCompressUndeclaredLengthBuffersBelowMinLength(t *testing.T) {
	cases := []struct {
		name     string
		accept   string
		chunks   []string
		wantEnc  string
		wantCLen string
	}{
		{
			name:     "tiny single write stays identity with Content-Length",
			accept:   "gzip, br, zstd",
			chunks:   []string{`{"ok":true}`},
			wantEnc:  "",
			wantCLen: strconv.Itoa(len(`{"ok":true}`)),
		},
		{
			name:     "multiple writes totaling minEncodedLength-1 stay identity",
			accept:   "gzip, br, zstd",
			chunks:   []string{strings.Repeat("a", 100), strings.Repeat("b", minEncodedLength-101)},
			wantEnc:  "",
			wantCLen: strconv.Itoa(minEncodedLength - 1),
		},
		{
			name:     "empty 200 without Content-Length stays identity",
			accept:   "gzip, br, zstd",
			chunks:   nil,
			wantEnc:  "",
			wantCLen: "0",
		},
		{
			name:     "multiple writes reaching minEncodedLength commit to streaming",
			accept:   "gzip, br, zstd",
			chunks:   []string{strings.Repeat("a", 100), strings.Repeat("b", minEncodedLength-100)},
			wantEnc:  "zstd",
			wantCLen: "",
		},
		{
			name:     "tiny undeclared body compresses when identity is refused",
			accept:   "br, identity;q=0",
			chunks:   []string{`{"ok":true}`},
			wantEnc:  "br",
			wantCLen: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := CompressWithExclusions(nil, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				for _, chunk := range tc.chunks {
					_, _ = io.WriteString(w, chunk)
				}
			}))
			req := httptest.NewRequest(http.MethodGet, "/api", nil)
			req.Header.Set("Accept-Encoding", tc.accept)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if got := rec.Header().Get("Content-Encoding"); got != tc.wantEnc {
				t.Fatalf("Content-Encoding = %q, want %q", got, tc.wantEnc)
			}
			if got := rec.Header().Get("Vary"); got != "Accept-Encoding" {
				t.Fatalf("Vary = %q, want Accept-Encoding", got)
			}
			if got := rec.Header().Get("Content-Length"); got != tc.wantCLen {
				t.Fatalf("Content-Length = %q, want %q", got, tc.wantCLen)
			}
			wantBody := strings.Join(tc.chunks, "")
			decoded, err := decodeBody(tc.wantEnc, rec.Body.Bytes())
			if err != nil || decoded != wantBody {
				t.Fatalf("decoded body = %q (err=%v), want %q", decoded, err, wantBody)
			}
		})
	}
}

func TestCompressHeldFallbackWhenCompressedNotSmaller(t *testing.T) {
	// Deterministic high-entropy bytes that every supported coding expands.
	raw := make([]byte, 512)
	state := uint64(0x9e3779b97f4a7c15)
	for i := range raw {
		state = state*6364136223846793005 + 1442695040888963407
		raw[i] = byte(state >> 56)
	}

	for _, coding := range []string{"br", "zstd", "gzip"} {
		t.Run(coding+" falls back to raw", func(t *testing.T) {
			h := CompressWithExclusions(nil, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(raw)
			}))
			req := httptest.NewRequest(http.MethodGet, "/blob", nil)
			req.Header.Set("Accept-Encoding", coding)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if got := rec.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("Content-Encoding = %q, want empty (raw fallback)", got)
			}
			if got := rec.Header().Get("Vary"); got != "Accept-Encoding" {
				t.Fatalf("Vary = %q, want Accept-Encoding", got)
			}
			if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(raw)) {
				t.Fatalf("Content-Length = %q, want %d", got, len(raw))
			}
			if !bytes.Equal(rec.Body.Bytes(), raw) {
				t.Fatalf("body mismatch: got %d bytes, want %d raw bytes", rec.Body.Len(), len(raw))
			}
		})

		t.Run(coding+" still encodes when identity is refused", func(t *testing.T) {
			h := CompressWithExclusions(nil, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(raw)
			}))
			req := httptest.NewRequest(http.MethodGet, "/blob", nil)
			req.Header.Set("Accept-Encoding", coding+", identity;q=0")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if got := rec.Header().Get("Content-Encoding"); got != coding {
				t.Fatalf("Content-Encoding = %q, want %q", got, coding)
			}
			if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(rec.Body.Len()) {
				t.Fatalf("Content-Length = %q, want %d", got, rec.Body.Len())
			}
			decoded, err := decodeBody(coding, rec.Body.Bytes())
			if err != nil || !bytes.Equal([]byte(decoded), raw) {
				t.Fatalf("decoded mismatch (err=%v): got %d bytes, want %d", err, len(decoded), len(raw))
			}
		})
	}
}

func TestCompressHeldHeadWithoutBodyPreservesDeclaredLength(t *testing.T) {
	h := CompressWithExclusions(nil, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "1024")
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodHead, "/api", nil)
	req.Header.Set("Accept-Encoding", "br, zstd, gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want empty", got)
	}
	if got := rec.Header().Get("Content-Length"); got != "1024" {
		t.Fatalf("Content-Length = %q, want 1024", got)
	}
	if got := rec.Header().Get("Vary"); got != "Accept-Encoding" {
		t.Fatalf("Vary = %q, want Accept-Encoding", got)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("HEAD body len = %d, want 0", rec.Body.Len())
	}
}

func TestBrotliSmallUsesStaticDictionaryAndLargeUsesBlockEncoder(t *testing.T) {
	smallJSON := []byte(`{"items":[{"id":"1","type":"movies","name":"Movies","enabled":true,"metadata_language":"en","auto_translate_metadata":false,"chapter_thumbnails_enabled":false,"description":"A collection of movies and documentaries indexed by Silo Server for streaming playback across clients."}]}`)

	// Encode with brotliWriter (<= 64 KiB uses Quality 5, LGWin 18).
	var smallOut bytes.Buffer
	bw := newBrotliEncoder()
	bw.Reset(&smallOut)
	if _, err := bw.Write(smallJSON); err != nil {
		t.Fatalf("small write: %v", err)
	}
	if err := bw.Close(); err != nil {
		t.Fatalf("small close: %v", err)
	}
	if bw.block != nil {
		t.Fatalf("<=64 KiB body unexpectedly allocated V2 block encoder")
	}
	decoded, err := decodeBody(codingBrotli, smallOut.Bytes())
	if err != nil || decoded != string(smallJSON) {
		t.Fatalf("small brotli decode failed: err=%v len=%d", err, len(decoded))
	}

	// Compare against V2(3): Q5 static dictionary should be strictly smaller.
	var v2Out bytes.Buffer
	v2 := brotli.NewWriterV2(&v2Out, brotliLevel)
	_, _ = v2.Write(smallJSON)
	_ = v2.Close()
	if smallOut.Len() >= v2Out.Len() {
		t.Fatalf("small brotli output = %d B, want < V2(3) %d B", smallOut.Len(), v2Out.Len())
	}

	// Now reuse the same encoder for a >64 KiB payload: must switch to V2(3).
	largeJSON := bytes.Repeat(smallJSON, (brotliBlock/len(smallJSON))+2)
	var largeOut bytes.Buffer
	bw.Reset(&largeOut)
	if _, err := bw.Write(largeJSON); err != nil {
		t.Fatalf("large write: %v", err)
	}
	if err := bw.Close(); err != nil {
		t.Fatalf("large close: %v", err)
	}
	if bw.block == nil {
		t.Fatalf(">64 KiB body did not switch to V2 block encoder")
	}
	decodedLarge, err := decodeBody(codingBrotli, largeOut.Bytes())
	if err != nil || decodedLarge != string(largeJSON) {
		t.Fatalf("large brotli decode failed: err=%v len=%d", err, len(decodedLarge))
	}
}

func BenchmarkCompressHTTP(b *testing.B) {
	makePayload := func(target int) []byte {
		if target <= 128 {
			return []byte(`{"status":"ok","position_seconds":1420,"duration_seconds":5400,"completed":false}`)
		}
		var sb strings.Builder
		sb.WriteString(`{"items":[`)
		for i := 0; sb.Len() < target; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `{"content_id":"movie:%06d","kind":"movie","title":"Example Title %d","year":%d,"rating":%.1f,"poster_url":"/api/v2/images/artwork/abcdef0123456789/w500","watched":%t}`,
				i*7919%999999, i, 1960+i%66, 6.0+float64(i%35)/10.0, i%3 == 0)
		}
		sb.WriteString(`],"total":2400}`)
		return []byte(sb.String())
	}

	sizes := []struct {
		name string
		body []byte
	}{
		{"small_81B", makePayload(81)},
		{"medium_2KB", makePayload(2 << 10)},
		{"medium_10KB", makePayload(10 << 10)},
		{"held_64KB", makePayload(63 << 10)},
		{"large_512KB", makePayload(512 << 10)},
	}
	accepts := []struct {
		name   string
		header string
	}{
		{"browser_tie", "gzip, deflate, br, zstd"},
		{"zstd_only", "zstd"},
		{"gzip_only", "gzip"},
	}

	mw := CompressWithExclusions(nil, nil)
	for _, s := range sizes {
		cl := strconv.Itoa(len(s.body))
		h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", cl)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(s.body)
		}))
		for _, a := range accepts {
			b.Run(s.name+"/"+a.name, func(b *testing.B) {
				req := httptest.NewRequest(http.MethodGet, "/api/v2/catalog", nil)
				req.Header.Set("Accept-Encoding", a.header)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				wireBytes := rec.Body.Len()
				b.ResetTimer()
				for range b.N {
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, req)
				}
				b.ReportMetric(float64(wireBytes), "wire_B")
			})
		}
	}
}
