package nodee2e

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

const (
	// downloadMbps is download.user_bandwidth_mbps, downloadRate the same
	// in bytes a second: the shared per-account budget the core leases
	// from, and each proxy's own cap.
	downloadMbps = 64
	downloadRate = downloadMbps * 125_000
	// downloadSize is one download; two at once from two proxies spend two
	// of them from one budget.
	downloadSize = 4 << 20
)

// downloadClaims is the core's download token for path, bound to proxy.
func downloadClaims(path string, proxy int) streamtoken.Claims {
	return streamtoken.Claims{
		SessionID: "download-" + filepath.Base(path), UserID: userID, ProfileID: profileID, MediaFileID: mediaFileID,
		MediaPath: path, PlayMethod: streamtoken.PlayMethodDownload, ProxyNodeID: proxy, DownloadFilename: "movie.mp4",
	}
}

// remoteArtifactClaims is the core's download token for a prepared artifact
// the worker holds, bound to proxy.
func (c *cluster) remoteArtifactClaims(rowID, artifactID string, proxy int) streamtoken.Claims {
	return streamtoken.Claims{
		SessionID: "download-" + rowID, UserID: userID, ProfileID: profileID, MediaFileID: mediaFileID,
		PlayMethod: streamtoken.PlayMethodDownload, ProxyNodeID: proxy, DownloadFilename: "movie.mkv",
		TranscodeNode: c.worker.url(), DownloadArtifactID: artifactID, DownloadArtifactRowID: rowID,
	}
}

// Downloads through key-only proxies pay from the budget the core shares:
// two proxies downloading for one account at once take as long as one
// budget allows, not each its own. While the core cannot lease, a proxy
// still serves at its own caps. An artifact the worker no longer has is
// reported with the client's token and requeued, and only the proxy the
// token is bound to can report it.
func TestDownloadBudgetAndArtifactRecovery(t *testing.T) {
	c := newCluster(t, clusterOptions{downloadUserMbps: downloadMbps})
	a := c.startProxy(t)                    // leases through replica 1
	b := c.startProxyAs(t, otherProxyID, 0) // and through replica 0
	payload := bytes.Repeat([]byte("download"), downloadSize/8)
	file := filepath.Join(c.dir, "download.bin")
	if err := os.WriteFile(file, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("one budget across proxies", func(t *testing.T) {
		reserved := c.budget.reserved.Load()
		start := time.Now()
		var wg sync.WaitGroup
		for _, p := range []*keyOnlyProxy{a, b} {
			url := p.url() + "/downloads/file/" + c.mintToken(downloadClaims(file, p.id), time.Hour)
			wg.Go(func() {
				if status, _, body := do(t, newRequest(t, http.MethodGet, url, nil)); status != http.StatusOK || !bytes.Equal(body, payload) {
					t.Errorf("download through proxy %d = %d, %d bytes", p.id, status, len(body))
				}
			})
		}
		wg.Wait()
		elapsed := time.Since(start)
		if got := c.budget.reserved.Load() - reserved; got < 2*downloadSize {
			t.Fatalf("the core leased %d bytes for %d downloaded", got, 2*downloadSize)
		}
		// One budget of downloadRate with a quarter-second burst cannot send
		// both in under (2*downloadSize - burst) / rate; two budgets could
		// in half that.
		if floor := time.Duration(float64(2*downloadSize-downloadRate/4) / downloadRate * float64(time.Second)); elapsed < floor*9/10 {
			t.Fatalf("both downloads took %v, under the %v one shared budget allows", elapsed, floor)
		}
	})

	t.Run("outage falls back to the proxy's own caps", func(t *testing.T) {
		c.budget.down.Store(true)
		defer c.budget.down.Store(false)
		calls := c.budget.calls.Load()
		large := bytes.Repeat(payload, 3)
		largeFile := filepath.Join(c.dir, "download-large.bin")
		if err := os.WriteFile(largeFile, large, 0o600); err != nil {
			t.Fatal(err)
		}
		url := a.url() + "/downloads/file/" + c.mintToken(downloadClaims(largeFile, proxyID), time.Hour)
		start := time.Now()
		if status, _, body := do(t, newRequest(t, http.MethodGet, url, nil)); status != http.StatusOK || !bytes.Equal(body, large) {
			t.Fatalf("download while the core cannot lease = %d, %d bytes", status, len(body))
		}
		elapsed := time.Since(start)
		if got := c.budget.calls.Load(); got != calls {
			t.Fatalf("the core reserved %d times while down", got-calls)
		}
		// Paced at the proxy's own cap once the bytes it still held are
		// spent: at most one lease and one burst go unpaced.
		if floor := time.Duration(float64(len(large)-2*(downloadRate/4)) / downloadRate * float64(time.Second)); elapsed < floor*9/10 {
			t.Fatalf("the download took %v while the core was down, under the %v the proxy's own cap allows", elapsed, floor)
		}
	})

	t.Run("a missing artifact is requeued with the bound token", func(t *testing.T) {
		token := c.mintToken(c.remoteArtifactClaims("row-1", "artifact-1", proxyID), time.Hour)
		if status, _, body := do(t, newRequest(t, http.MethodGet, a.url()+"/downloads/file/"+token, nil)); status != http.StatusNotFound {
			t.Fatalf("download of an artifact the worker lacks = %d %s, want 404", status, body)
		}
		want := "row-1 " + c.worker.url() + " artifact-1"
		waitFor(t, "the artifact to be requeued", func() bool { return len(c.artifacts.list()) == 1 })
		if got := c.artifacts.list(); got[0] != want {
			t.Fatalf("requeued %q, want %q", got, want)
		}
		if c.calls.count(nodecontrol.PathProxyRelayPermits) == 0 {
			t.Fatal("the artifact relay asked the core for no permit")
		}

		// The sibling cannot report the artifact of a token bound to another
		// proxy, nor one the core did not mint.
		if err := b.client.ReportArtifactMissing(t.Context(), token); nodecontrol.Status(err) != http.StatusForbidden {
			t.Fatalf("sibling's report = %v, want 403", err)
		}
		forged, err := streamtoken.Sign(c.remoteArtifactClaims("row-2", "artifact-2", otherProxyID), "not-the-core", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if err := b.client.ReportArtifactMissing(t.Context(), forged); nodecontrol.Status(err) != http.StatusForbidden {
			t.Fatalf("forged token's report = %v, want 403", err)
		}
		if got := c.artifacts.list(); len(got) != 1 {
			t.Fatalf("requeued %v after refused reports", got)
		}
	})
}
