// Package playbacktest holds what tests of the media serve paths share: a
// media file with a length and no bytes, and a client that stops reading, so
// a test can revoke a response while the server is blocked in its write.
package playbacktest

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// stalledStart is how much of a response OpenStalled reads before it stops.
const stalledStart = 64 << 10

// SparseMedia creates a file of size bytes in a temporary directory and
// returns its path. The file is sparse: it has the length a media file has
// and stores none of it.
func SparseMedia(t testing.TB, name string, size int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	file, err := os.Create(path) //nolint:gosec // G304: a file in the test's own temporary directory.
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// OpenStalled sends req, which asks a real server for a file of size bytes,
// and stops after the first bytes of the response. The server is then
// blocked in its write, as it is with a paused player.
//
// The returned function reads what is left and reports whether the response
// was broken short of the length it declared. It fails the test when the
// response is still being read ten seconds later.
func OpenStalled(t testing.TB, client *http.Client, req *http.Request, size int64) (brokenShort func() bool) {
	t.Helper()
	resp, err := client.Do(req) //nolint:gosec // G704: a request to the test's own server.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK || resp.ContentLength != size {
		t.Fatalf("%s %s = %d with length %d, want 200 with the whole file", req.Method, req.URL.Path, resp.StatusCode, resp.ContentLength)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, stalledStart)); err != nil {
		t.Fatalf("read the start of %s: %v", req.URL.Path, err)
	}
	return func() bool {
		type result struct {
			rest int64
			err  error
		}
		done := make(chan result, 1)
		go func() {
			rest, err := io.Copy(io.Discard, resp.Body)
			done <- result{rest, err}
		}()
		select {
		case got := <-done:
			return got.err != nil && got.rest+stalledStart < size
		case <-time.After(10 * time.Second):
			t.Fatalf("%s was still being read 10s later", req.URL.Path)
			return false
		}
	}
}
