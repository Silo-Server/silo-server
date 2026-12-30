package plugins

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/netguard"
)

// fetchDeadline is how long a test waits for a fetch that should give up on
// its own. It only guards against a hang; the fetch fails long before it.
const fetchDeadline = 10 * time.Second

var shortPackageFetchTimeouts = packageFetchTimeouts{
	dial:           time.Second,
	tlsHandshake:   time.Second,
	responseHeader: 100 * time.Millisecond,
}

// stallingServer runs handler, which may block on release until the test ends.
func stallingServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, release <-chan struct{})) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler(w, r, release)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	return server
}

func fetchWithDeadline(t *testing.T, fetch func() ([]byte, error)) ([]byte, error) {
	t.Helper()
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := fetch()
		done <- result{data, err}
	}()
	select {
	case r := <-done:
		return r.data, r.err
	case <-time.After(fetchDeadline):
		t.Fatalf("fetch did not finish within %s", fetchDeadline)
		return nil, nil
	}
}

// Catalog JSON from a third party chooses package addresses. A blocked
// address is refused before connecting and reported as a permanent package
// error, since a retry can't change it. The netguard tests cover redirects.
func TestFetchPackageResourceRefusesBlockedAddress(t *testing.T) {
	_, err := fetchWithDeadline(t, func() ([]byte, error) {
		return fetchPackageResource(context.Background(), newPackageFetchClient(shortPackageFetchTimeouts), "http://169.254.169.254/plugin.tar.gz", "the plugin")
	})
	requirePackageError(t, err, "range this server never connects to")
	requireTransient(t, err, false)
	if !errors.Is(err, netguard.ErrBlockedDestination) {
		t.Fatalf("blocked address error = %v, want ErrBlockedDestination", err)
	}
}

// A host that sends headers and then stops sending the body is treated as an
// interrupted download.
func TestFetchPackageResourceTimesOutStalledBody(t *testing.T) {
	server := stallingServer(t, func(w http.ResponseWriter, r *http.Request, release <-chan struct{}) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	client := newPackageFetchClient(shortPackageFetchTimeouts)
	_, err := fetchWithDeadline(t, func() ([]byte, error) {
		return fetchPackageResourceWithIdle(context.Background(), client, server.URL, "the plugin", 100*time.Millisecond, 0)
	})
	requirePackageError(t, err, "download of the plugin was interrupted")
	requireTransient(t, err, true)
	if !errors.Is(err, errPackageReadStalled) {
		t.Fatalf("stalled body error = %v, want errPackageReadStalled", err)
	}
}
