package httpstream

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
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
// zstd, then br, then gzip, marks every negotiated response Vary, and leaves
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
		{name: "browser over HTTPS", accept: "gzip, deflate, br, zstd", want: "zstd"},
		{name: "URLSession", accept: "gzip, deflate, br", want: "br"},
		{name: "brotli body under one block", accept: "br", body: problem, want: "br"},
		{name: "body under the minimum length", accept: "gzip, br, zstd", body: small},
		{name: "short body when identity is refused", accept: "gzip, identity;q=0", body: small, want: "gzip"},
		{name: "short body when the wildcard refuses identity", accept: "br, *;q=0", body: small, want: "br"},
		{name: "OkHttp", accept: "gzip", want: "gzip"},
		{name: "x-gzip alias in any case", accept: "X-GZIP", want: "gzip"},
		{name: "weights beat server preference", accept: "zstd;q=0.5, br;q=0.8, gzip", want: "gzip"},
		{name: "q=0 refuses a coding", accept: "zstd;q=0, br, gzip", want: "br"},
		{name: "wildcard", accept: "*", want: "zstd"},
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

// A body over brotli's 16 MiB meta-block limit, written in one call the way
// the subtitle fonts handler writes its JSON, must not panic when the client
// goes away early, and must decode intact when it stays.
func TestBrotliWriterLargeSingleWrite(t *testing.T) {
	body := make([]byte, 17<<20)
	_, _ = rand.NewChaCha8([32]byte{}).Read(body)
	for _, tc := range []struct {
		name   string
		failAt int
	}{
		{name: "client stays"},
		{name: "client gone from the first block", failAt: 1 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			dst := &failingWriter{w: &out, failAt: tc.failAt}
			e := newBrotliEncoder()
			e.Reset(dst)
			_, writeErr := e.Write(body)
			closeErr := e.Close()
			if tc.failAt > 0 {
				if writeErr == nil || closeErr == nil {
					t.Fatalf("Write err = %v, Close err = %v; want both to report the failed client", writeErr, closeErr)
				}
				return
			}
			if writeErr != nil || closeErr != nil {
				t.Fatalf("Write err = %v, Close err = %v", writeErr, closeErr)
			}
			decoded, err := io.ReadAll(brotli.NewReader(&out))
			if err != nil || !bytes.Equal(decoded, body) {
				t.Fatalf("stream does not decode to the body (%d of %d bytes): %v", len(decoded), len(body), err)
			}
		})
	}
}

// failingWriter, when failAt is positive, fails every write that would take
// it past failAt bytes.
type failingWriter struct {
	w       io.Writer
	failAt  int
	written int
}

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.failAt > 0 && f.written+len(p) > f.failAt {
		return 0, io.ErrClosedPipe
	}
	f.written += len(p)
	return f.w.Write(p)
}

// Releasing a held response bypasses the encoder. A failed release must still
// stop later writes and trailers, even if the destination accepts another write.
func TestCompressHeldResponseWriteFailure(t *testing.T) {
	body := make([]byte, 3*brotliBlock)
	_, _ = rand.NewChaCha8([32]byte{2}).Read(body)
	for _, c := range codings {
		for _, flush := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/flush=%v", c.name, flush), func(t *testing.T) {
				dst := &failOnceResponseWriter{ResponseRecorder: httptest.NewRecorder()}
				compress := CompressWithExclusions(nil, nil)
				h := compress(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Content-Length", strconv.Itoa(len(body)))
					if _, err := w.Write(body); err != nil {
						t.Fatal(err)
					}
					if dst.writes != 0 {
						t.Fatal("response was not held")
					}
					if flush {
						w.(http.Flusher).Flush()
					} else if n, err := w.Write([]byte("overflow")); n != 0 || !errors.Is(err, io.ErrClosedPipe) {
						t.Fatalf("overflow Write = %d, %v; want 0, ErrClosedPipe", n, err)
					}
					if n, err := w.Write([]byte("more")); n != 0 || !errors.Is(err, io.ErrClosedPipe) {
						t.Errorf("Write after failure = %d, %v; want 0, ErrClosedPipe", n, err)
					}
					w.(http.Flusher).Flush()
				}))
				req := httptest.NewRequest(http.MethodGet, "/", nil)
				req.Header.Set("Accept-Encoding", c.name)
				h.ServeHTTP(dst, req)
				if dst.writes != 1 {
					t.Errorf("output attempts including Close = %d, want 1", dst.writes)
				}
				if hdr := dst.Result().Header; hdr.Get("Content-Encoding") != c.name || hdr.Get("Content-Length") != "" {
					t.Errorf("streamed response headers = %v", hdr)
				}

				// The failed response's pooled encoder and hold must remain reusable.
				rec := httptest.NewRecorder()
				compress(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Content-Length", strconv.Itoa(len(body)))
					if _, err := w.Write(body); err != nil {
						t.Fatal(err)
					}
				})).ServeHTTP(rec, req)
				got, err := decodeBody(rec.Header().Get("Content-Encoding"), rec.Body.Bytes())
				if err != nil || got != string(body) {
					t.Fatalf("next response does not decode to its body (%d of %d bytes): %v", len(got), len(body), err)
				}
				if length := rec.Header().Get("Content-Length"); length != strconv.Itoa(rec.Body.Len()) {
					t.Errorf("next response Content-Length = %q, want %d", length, rec.Body.Len())
				}
			})
		}
	}
}

type failOnceResponseWriter struct {
	*httptest.ResponseRecorder
	writes int
}

func (w *failOnceResponseWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == 1 {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(p)
}
