package nodecontrol

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

const auxTokenSecret = "aux-download-secret"

type recordedMiss struct{ row, origin, artifact string }

type fakeArtifactReporter struct {
	mu     sync.Mutex
	misses []recordedMiss
}

func (f *fakeArtifactReporter) ReportRemoteArtifactMissing(_ context.Context, row, origin, artifact string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.misses = append(f.misses, recordedMiss{row, origin, artifact})
	return nil
}

// take returns the misses reported so far and forgets them.
func (f *fakeArtifactReporter) take() []recordedMiss {
	f.mu.Lock()
	defer f.mu.Unlock()
	misses := f.misses
	f.misses = nil
	return misses
}

func auxDownloadToken(t *testing.T, secret string, edit func(*streamtoken.Claims)) string {
	t.Helper()
	claims := streamtoken.Claims{
		SessionID: "download-1", PlayMethod: streamtoken.PlayMethodDownload, UserID: 7,
		TranscodeNode: "http://gpu-1", DownloadArtifactID: "a0123456789abcdef0123456789abcdef", DownloadArtifactRowID: "row-1",
		ProxyNodeID: 2,
	}
	if edit != nil {
		edit(&claims)
	}
	token, err := streamtoken.Sign(claims, secret, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// TestArtifactMissRequiresMatchingDownloadAuthority: the core requeues an
// artifact only for a download token it minted for the calling proxy, and
// takes the artifact's coordinates from the token alone.
func TestArtifactMissRequiresMatchingDownloadAuthority(t *testing.T) {
	reporter := &fakeArtifactReporter{}
	f := newProxyRouteFixture(t, ProxyOptions{Artifacts: NewProxyArtifactMisses(streamtoken.NewHMAC(func() string { return auxTokenSecret }), reporter)})
	ctx := t.Context()

	own := auxDownloadToken(t, auxTokenSecret, nil)
	if err := f.proxy.ReportArtifactMissing(ctx, own); err != nil {
		t.Fatalf("own proxy's token = %v", err)
	}
	if misses := reporter.take(); len(misses) != 1 || misses[0] != (recordedMiss{"row-1", "http://gpu-1", "a0123456789abcdef0123456789abcdef"}) {
		t.Fatalf("misses = %+v; want the token's row, origin and artifact", misses)
	}

	for name, tc := range map[string]struct {
		token  string
		status int
		reason string
	}{
		"another proxy's token": {auxDownloadToken(t, auxTokenSecret, func(c *streamtoken.Claims) { c.ProxyNodeID = 3 }), http.StatusForbidden, ProxyRefusalWrongProxy},
		"unbound token":         {auxDownloadToken(t, auxTokenSecret, func(c *streamtoken.Claims) { c.ProxyNodeID = 0 }), http.StatusForbidden, ProxyRefusalWrongProxy},
		"two proxies named": {auxDownloadToken(t, auxTokenSecret, func(c *streamtoken.Claims) { c.RoutingEgressNodeID = 3 }),
			http.StatusForbidden, ProxyRefusalWrongProxy},
		"forged token":   {auxDownloadToken(t, "another-secret", nil), http.StatusForbidden, ProxyRefusalInvalidToken},
		"playback token": {auxDownloadToken(t, auxTokenSecret, func(c *streamtoken.Claims) { c.PlayMethod = "transcode" }), http.StatusForbidden, ProxyRefusalInvalidToken},
		"expired token": {func() string {
			token, err := streamtoken.Sign(streamtoken.Claims{SessionID: "d", PlayMethod: streamtoken.PlayMethodDownload, ProxyNodeID: 2, DownloadArtifactRowID: "row-1"}, auxTokenSecret, -time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			return token
		}(), http.StatusForbidden, ProxyRefusalInvalidToken},
		"no artifact row":  {auxDownloadToken(t, auxTokenSecret, func(c *streamtoken.Claims) { c.DownloadArtifactRowID = "" }), http.StatusNotFound, ProxyRefusalNotFound},
		"a local download": {auxDownloadToken(t, auxTokenSecret, func(c *streamtoken.Claims) { c.DownloadArtifactID = "" }), http.StatusNotFound, ProxyRefusalNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			err := f.proxy.ReportArtifactMissing(ctx, tc.token)
			if Status(err) != tc.status || Reason(err) != tc.reason {
				t.Fatalf("report = %v; want %d %s", err, tc.status, tc.reason)
			}
		})
	}
	if misses := reporter.take(); len(misses) != 0 {
		t.Fatalf("refused tokens reached the requeue: %+v", misses)
	}
	// A token naming its egress proxy by renid (an Ed25519 token's binding)
	// is bound to that proxy.
	err := f.proxy.ReportArtifactMissing(ctx, auxDownloadToken(t, auxTokenSecret, func(c *streamtoken.Claims) { c.ProxyNodeID, c.RoutingEgressNodeID = 0, 2 }))
	if misses := reporter.take(); err != nil || len(misses) != 1 {
		t.Fatalf("renid-bound token = %v, misses %+v", err, misses)
	}
}
