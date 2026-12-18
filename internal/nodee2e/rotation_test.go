package nodee2e

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// playDirect requests a direct play with a token in the URL and returns the
// status.
func playDirect(t *testing.T, baseURL, token string) int {
	t.Helper()
	status, _, _ := do(t, newRequest(t, http.MethodHead, baseURL+"/stream/direct/"+token, nil))
	return status
}

// reloadDocument has a proxy read its configuration document now, as its
// poll does within 30 seconds.
func reloadDocument(t *testing.T, p *keyOnlyProxy) {
	t.Helper()
	if err := p.remote.ForceReload(t.Context()); err != nil {
		t.Fatalf("proxy %d configuration read: %v", p.id, err)
	}
}

// mustSign mints claims as a shared-secret HS256 token.
func mustSign(t *testing.T, claims streamtoken.Claims) string {
	t.Helper()
	token, err := streamtoken.Sign(claims, coreJWTSecret, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// signingKeyID is the id of the key the core signs with now.
func (c *cluster) signingKeyID(t *testing.T) string {
	t.Helper()
	keys, err := auth.LoadStreamSigningKeys(t.Context(), c.keyStore)
	if err != nil {
		t.Fatal(err)
	}
	id, _, _ := keys.Signing()
	return id
}

// The two credential changes an operator makes, which are independent.
//
// Signing-key rotation: the core publishes the next Ed25519 key before it
// signs with it, and the proxy learns it from its configuration document
// without a restart and without a config change. Tokens of the replaced key
// keep verifying through the overlap, and are refused once the document says
// the key's not_after has passed. The rotation steps take the time they
// happen at, so the test places them in the past instead of waiting 25 hours.
//
// Proxy key replacement: the core issues the proxy's row a new node key.
// Every call the proxy signs with the old one is answered 401, its health
// says key_rejected, a /stream/v3 request it can no longer have decided is
// answered 503, the revocation sync fails without inventing a revocation
// (the open response keeps going, a first use is answered 503), and a
// restart with the new key serves again. A token whose media path was sealed
// under the replaced key no longer opens: replacing a proxy's key ends the
// tokens minted for it, whatever the signing keys' overlap.
func TestSigningRotationAndProxyKeyReplacement(t *testing.T) {
	c := newCluster(t, clusterOptions{})
	p := c.startProxy(t)
	rotateSigningKeys(t, c, p)
	replaceProxyKey(t, c, p)
}

func rotateSigningKeys(t *testing.T, c *cluster, p *keyOnlyProxy) {
	t.Helper()
	now := time.Now()
	firstKey := c.signingKeyID(t)
	fromFirst := c.mintToken(c.directClaims("rotation-first", proxyID), time.Hour)
	if got := playDirect(t, p.url(), fromFirst); got != http.StatusOK {
		t.Fatalf("a token of the first signing key = %d", got)
	}
	config := p.remote.Config()

	// Published, not yet signing: the proxy holds both keys, the core still
	// mints with the first.
	_, secondKey, err := auth.BeginStreamSigningRotation(t.Context(), c.keyStore, now.Add(-auth.StreamSigningPublishLead-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	c.readSigningKeys(t)
	reloadDocument(t, p)
	if got := len(p.remote.StreamTokenKeys()); got != 2 || c.signingKeyID(t) != firstKey || secondKey == firstKey {
		t.Fatalf("after publishing the next key: proxy holds %d keys, the core signs with %s (first %s, next %s)", got, c.signingKeyID(t), firstKey, secondKey)
	}

	// Activated a minute ago: the first key stays accepted for the overlap.
	if _, changed, err := auth.AdvanceStreamSigningKeys(t.Context(), c.keyStore, now.Add(-time.Minute)); err != nil || !changed || c.signingKeyID(t) != secondKey {
		t.Fatalf("activating the next key: changed %v, error %v, signing %s", changed, err, c.signingKeyID(t))
	}
	c.readSigningKeys(t)
	fromSecond := c.mintToken(c.directClaims("rotation-second", proxyID), time.Hour)
	if got := playDirect(t, p.url(), fromSecond); got != http.StatusOK {
		t.Fatalf("a token of the new signing key = %d before the proxy read the document again; it was published ahead", got)
	}
	reloadDocument(t, p)
	if got := playDirect(t, p.url(), fromFirst); got != http.StatusOK {
		t.Fatalf("a token of the replaced key = %d inside the overlap", got)
	}

	// A second rotation that happened more than the overlap ago: the second
	// key's not_after is in the past, the first key's is not.
	longAgo := now.Add(-auth.StreamSigningOverlap - time.Hour)
	if _, _, err := auth.BeginStreamSigningRotation(t.Context(), c.keyStore, longAgo); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := auth.AdvanceStreamSigningKeys(t.Context(), c.keyStore, longAgo.Add(auth.StreamSigningPublishLead)); err != nil || !changed {
		t.Fatalf("the second rotation: changed %v, error %v", changed, err)
	}
	c.readSigningKeys(t)
	fromThird := c.mintToken(c.directClaims("rotation-third", proxyID), time.Hour)
	if got := playDirect(t, p.url(), fromSecond); got != http.StatusOK {
		t.Fatalf("the proxy refused a key (%d) before its document said the key had retired", got)
	}
	reloadDocument(t, p)
	for name, tc := range map[string]struct {
		token string
		want  int
	}{
		"the signing key":                   {fromThird, http.StatusOK},
		"a replaced key inside its overlap": {fromFirst, http.StatusOK},
		"a replaced key past its not_after": {fromSecond, http.StatusUnauthorized},
		"the deployment's shared secret":    {mustSign(t, c.directClaims("rotation-legacy", proxyID)), http.StatusUnauthorized},
	} {
		if got := playDirect(t, p.url(), tc.token); got != tc.want {
			t.Errorf("a token of %s = %d, want %d", name, got, tc.want)
		}
	}
	if p.remote.Config() != config {
		t.Fatal("a signing-key rotation replaced the proxy's Config, which refuses work in flight")
	}
}

func replaceProxyKey(t *testing.T, c *cluster, p *keyOnlyProxy) {
	t.Helper()
	// A grant is cached and a response is open.
	const grantSession = "replaced-grant"
	c.putGrant(c.directCard(grantSession, proxyID))
	access := c.accessToken(userID, defaultLogin)
	grant := func() int {
		status, _, _ := do(t, grantRequest(t, http.MethodHead, p.url()+"/stream/v3/"+grantSession, access))
		return status
	}
	if status := grant(); status != http.StatusOK || p.grants.Len() != 1 {
		t.Fatalf("grant before the replacement = %d, %d cached", status, p.grants.Len())
	}
	open := startStream(t, newRequest(t, http.MethodGet, p.url()+"/stream/direct/"+c.mintToken(c.directClaims("replaced-open", proxyID), time.Hour), nil))
	open.readN(t, stallAfter)
	// Minted while the old key seals the proxy's media paths, and not used
	// yet: one for a first use after the replacement, one for the restart.
	firstUse := c.mintToken(c.directClaims("replaced-first-use", proxyID), time.Hour)
	sealedUnderOldKey := c.mintToken(c.directClaims("replaced-sealed", proxyID), time.Hour)
	c.reconcile(t)

	newKey := c.nodes.replaceKey(t, proxyID)
	for name, call := range map[string]func() error{
		"config": func() error { _, _, err := p.client.FetchConfig(t.Context(), ""); return err },
		"report": func() error {
			return p.client.PostReport(t.Context(), mustJSON(t, nodecontrol.Report{BootID: "1", Seq: 1}))
		},
		"authorize": func() error {
			_, err := p.client.AuthorizeProxyGrant(t.Context(), nodecontrol.ProxyAuthorizeRequest{PlaybackSessionID: grantSession, AccessToken: access})
			return err
		},
		"sync": func() error { _, err := p.client.SyncProxy(t.Context(), nodecontrol.ProxySyncRequest{}); return err },
		"relay-permits": func() error {
			_, err := p.client.RelayPermit(t.Context(), nodecontrol.RelayPermitRequest{TransportID: "t", StreamToken: sealedUnderOldKey})
			return err
		},
		"download-budget": func() error {
			_, err := p.client.LeaseDownloadBudget(t.Context(), nodecontrol.DownloadBudgetRequest{})
			return err
		},
	} {
		if err := call(); nodecontrol.Status(err) != http.StatusUnauthorized {
			t.Errorf("%s with the replaced key: %v, want 401", name, err)
		}
	}
	if err := p.remote.ForceReload(t.Context()); nodecontrol.Status(err) != http.StatusUnauthorized || !p.remote.KeyRejected() {
		t.Fatalf("configuration read with the replaced key: %v, key rejected %v", err, p.remote.KeyRejected())
	}
	if health := readHealth(t, p.url()); !health.KeyRejected {
		t.Fatalf("health = %+v, want key_rejected", health)
	}
	// The cached grant lapses and cannot be had again.
	c.clock.Advance(10 * time.Second)
	if status := grant(); status != http.StatusServiceUnavailable {
		t.Fatalf("a grant the core can no longer decide = %d, want 503", status)
	}
	// The sync fails closed for new sessions and invents no revocation.
	if err := p.revocations.Reconcile(t.Context()); err == nil {
		t.Fatal("the revocation sync succeeded with a key the core refuses")
	}
	if !open.stillOpen(t, stallAfter) {
		t.Fatal("a failed sync cut an open response")
	}
	if got := playDirect(t, p.url(), firstUse); got != http.StatusServiceUnavailable {
		t.Fatalf("a first use the proxy cannot check = %d, want 503", got)
	}

	// Restarted with the key the core issued, it serves again.
	c.restartProxy(t, p, newKey)
	if health := readHealth(t, p.url()); health.KeyRejected || !health.NodeKeyAuth {
		t.Fatalf("health after the restart = %+v", health)
	}
	if got := playDirect(t, p.url(), c.mintToken(c.directClaims("replaced-after", proxyID), time.Hour)); got != http.StatusOK {
		t.Fatalf("a token minted after the restart = %d", got)
	}
	if status := grant(); status != http.StatusOK {
		t.Fatalf("grant after the restart = %d", status)
	}
	if got := playDirect(t, p.url(), sealedUnderOldKey); got == http.StatusOK {
		t.Fatal("a media path sealed under the replaced proxy key still opens")
	}
}

// proxyHealth is what a proxy's unsigned health says about its key.
type proxyHealth struct {
	Status      string `json:"status"`
	NodeKeyAuth bool   `json:"node_key_auth"`
	KeyRejected bool   `json:"key_rejected"`
}

func readHealth(t *testing.T, baseURL string) proxyHealth {
	t.Helper()
	status, _, body := do(t, newRequest(t, http.MethodGet, baseURL+"/api/v1/health", nil))
	var health proxyHealth
	if err := json.Unmarshal(body, &health); status != http.StatusOK || err != nil {
		t.Fatalf("health = %d %s", status, body)
	}
	return health
}
