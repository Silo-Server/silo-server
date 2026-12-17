package nodecontrol

import (
	"context"
	"errors"
	"net/http"
	"slices"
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

// fakeReserver grants from a script of answers per account.
type fakeReserver struct {
	mu      sync.Mutex
	calls   []DownloadBudgetItem
	proxies []int
	err     error
}

func (f *fakeReserver) Reserve(_ context.Context, proxyID, userID, bytes int) (int, time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, DownloadBudgetItem{UserID: userID, Bytes: bytes})
	f.proxies = append(f.proxies, proxyID)
	if f.err != nil {
		return 0, 0, f.err
	}
	switch userID {
	case 1:
		return min(bytes, 100_000), 0, nil
	case 2:
		return min(bytes, 100_000), 1500 * time.Microsecond, nil
	}
	return 0, 250 * time.Millisecond, nil
}

// TestDownloadBudgetLeasesEachAccountOnce: one reservation per item, answered
// in order with the bytes, the wait (rounded up) and the lease's validity; a
// failed reservation is a 503 the proxy reads as the core unreachable.
func TestDownloadBudgetLeasesEachAccountOnce(t *testing.T) {
	reserver := &fakeReserver{}
	f := newProxyRouteFixture(t, ProxyOptions{Budget: NewProxyDownloadBudget(reserver, 2*time.Second)})
	answer, err := f.proxy.LeaseDownloadBudget(t.Context(), DownloadBudgetRequest{Requests: []DownloadBudgetItem{
		{UserID: 1, Bytes: 4_000_000}, {UserID: 2, Bytes: 50_000}, {UserID: 3, Bytes: 100_000},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := []DownloadBudgetGrant{{UserID: 1, Bytes: 100_000}, {UserID: 2, Bytes: 50_000, RetryAfterMillis: 2}, {UserID: 3, RetryAfterMillis: 250}}
	if answer.ValidMillis != 2000 || len(answer.Grants) != len(want) {
		t.Fatalf("answer = %+v", answer)
	}
	for i := range want {
		if answer.Grants[i] != want[i] {
			t.Fatalf("grant %d = %+v, want %+v", i, answer.Grants[i], want[i])
		}
	}
	if len(reserver.calls) != 3 {
		t.Fatalf("reservations = %+v; want one per item", reserver.calls)
	}

	reserver.err = errors.New("redis unavailable")
	if _, err := f.proxy.LeaseDownloadBudget(t.Context(), DownloadBudgetRequest{Requests: []DownloadBudgetItem{{UserID: 1, Bytes: 1}}}); Status(err) != http.StatusServiceUnavailable {
		t.Fatalf("lease with the budget down = %v; want 503", err)
	}
	if f.rejected.Load() != 0 {
		t.Fatal("a failed lease was taken as the proxy's key being rejected")
	}
}

// TestDownloadBudgetBindsLeasesToTheProxyAndBoundsItsAccounts: every
// reservation is made for the calling proxy, and one proxy naming more
// distinct accounts within a window than MaxProxyBudgetAccounts is refused
// the rest, without a reservation, until the window turns. Accounts it
// already named, and other proxies, are not affected.
func TestDownloadBudgetBindsLeasesToTheProxyAndBoundsItsAccounts(t *testing.T) {
	reserver := &fakeReserver{}
	budget := NewProxyDownloadBudget(reserver, 2*time.Second)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	budget.now = func() time.Time { return now }
	lease := func(proxyID int, accounts ...int) *DownloadBudgetResponse {
		t.Helper()
		req := DownloadBudgetRequest{}
		for _, account := range accounts {
			req.Requests = append(req.Requests, DownloadBudgetItem{UserID: account, Bytes: 1})
		}
		answer, err := budget.LeaseDownloadBudget(t.Context(), proxyID, req)
		if err != nil {
			t.Fatal(err)
		}
		return answer
	}
	accounts := make([]int, 0, MaxDownloadBudgetItems)
	for first := 1000; first < 1000+MaxProxyBudgetAccounts; first += MaxDownloadBudgetItems {
		accounts = accounts[:0]
		for id := first; id < first+MaxDownloadBudgetItems; id++ {
			accounts = append(accounts, id)
		}
		lease(4, accounts...)
	}
	if len(reserver.calls) != MaxProxyBudgetAccounts || slices.ContainsFunc(reserver.proxies, func(id int) bool { return id != 4 }) {
		t.Fatalf("%d reservations for proxies %v, want %d for proxy 4", len(reserver.calls), slices.Compact(reserver.proxies), MaxProxyBudgetAccounts)
	}
	answer := lease(4, 5000, 1000)
	if answer.Grants[0].Bytes != 0 || answer.Grants[0].RetryAfterMillis != 60_000 || len(reserver.calls) != MaxProxyBudgetAccounts+1 {
		t.Fatalf("an account past the bound = %+v after %d reservations; want a refusal for the window and only the known account reserved",
			answer.Grants, len(reserver.calls))
	}
	if answer := lease(5, 5000); len(reserver.calls) != MaxProxyBudgetAccounts+2 || reserver.proxies[len(reserver.proxies)-1] != 5 || answer.Grants[0].RetryAfterMillis == 60_000 {
		t.Fatalf("another proxy's lease = %+v", answer.Grants)
	}
	now = now.Add(proxyBudgetAccountWindow)
	if lease(4, 5000); len(reserver.calls) != MaxProxyBudgetAccounts+3 {
		t.Fatal("the account stayed refused after the window turned")
	}
}
