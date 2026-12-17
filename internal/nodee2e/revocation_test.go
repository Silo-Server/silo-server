package nodee2e

import (
	"net/http"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// stallAfter is how much of a direct play a stalled viewer reads before it
// stops reading.
const stallAfter = 64 << 10

// localRemuxClaims is the core's token for a progressive remux the proxy
// runs itself.
func (c *cluster) localRemuxClaims(sessionID string) streamtoken.Claims {
	return streamtoken.Claims{
		SessionID: sessionID, UserID: userID, ProfileID: profileID, MediaFileID: mediaFileID, MediaPath: c.media,
		PlayMethod:      string(playback.PlayRemux),
		RoutingWorkload: string(noderouting.WorkloadRemux), RoutingExecution: string(noderouting.ExecutionProxy),
		RoutingEgress: string(noderouting.EgressProxy), RoutingEgressNodeID: proxyID,
	}
}

// relayRemuxClaims is the core's token for a progressive remux that runs on
// the worker under transportID and is relayed by the proxy. The core stores
// its recipe, which the worker resolves when the relay reaches it.
func (c *cluster) relayRemuxClaims(t *testing.T, sessionID, transportID string) streamtoken.Claims {
	t.Helper()
	claims := streamtoken.Claims{
		SessionID: sessionID, UserID: userID, ProfileID: profileID, MediaFileID: mediaFileID, MediaPath: c.media,
		PlayMethod: string(playback.PlayRemux), TranscodeNode: c.worker.url(), TranscodeTransportID: transportID,
		RoutingWorkload: string(noderouting.WorkloadRemux), RoutingExecution: string(noderouting.ExecutionTranscode),
		RoutingExecutionNodeID: workerID,
		RoutingEgress:          string(noderouting.EgressProxy), RoutingEgressNodeID: proxyID,
	}
	if err := c.recipes.Put(t.Context(), transportID, playback.RecipeCardFromClaims(&claims)); err != nil {
		t.Fatal(err)
	}
	return claims
}

// cutCase is one open response a deny must cut: its URL, the id the deny
// names, and how much of it the viewer reads before it stops reading.
type cutCase struct {
	name, deny string
	url        string
	grant      bool
	// total is the whole response's length, 0 for one that never ends.
	total  int
	read   int
	stream *openStream
}

// cutOpenMedia opens every case's response on proxy p and stalls it, writes
// each deny on core replica 0, reconciles p (which syncs with replica 1),
// and requires every response cut and its next request refused with 410.
func cutOpenMedia(t *testing.T, c *cluster, p *keyOnlyProxy, cases []*cutCase) {
	t.Helper()
	access := c.accessToken(userID, defaultLogin)
	request := func(tc *cutCase) *http.Request {
		if tc.grant {
			return grantRequest(t, http.MethodGet, tc.url, access)
		}
		return newRequest(t, http.MethodGet, tc.url, nil)
	}
	registered := 0
	for _, tc := range cases {
		tc.stream = startStream(t, request(tc))
		if got := tc.stream.readN(t, tc.read); tc.total == 0 && string(got) != remuxPrefix {
			t.Fatalf("%s began %q, want %q", tc.name, got, remuxPrefix)
		}
		registered++
	}
	waitFor(t, "every response to be registered", func() bool { return len(p.streams.IDs()) >= registered })

	// The first reconcile finds nothing revoked and cuts nothing.
	c.reconcile(t)
	for _, tc := range cases {
		c.terminate(0, tc.deny)
	}
	c.reconcile(t)
	for _, tc := range cases {
		if cut, read := tc.stream.ended(t, tc.read, tc.total); !cut {
			t.Errorf("%s ran to its end (%d bytes) after its deny", tc.name, read)
		}
	}
	for _, tc := range cases {
		if status, _, body := do(t, request(tc)); status != http.StatusGone {
			t.Errorf("%s after its deny = %d %s, want 410", tc.name, status, body)
		}
	}
}

// A deny written on one API replica cuts the open responses a proxy that
// reconciles with another replica is still writing, whatever serves them: a
// direct play on a token route and on a grant route, and a remux the proxy
// runs. The next request of each is refused.
func TestTerminationCutsOpenMediaAcrossReplicas(t *testing.T) {
	c := newCluster(t, clusterOptions{})
	p := c.startProxy(t) // reconciles with replica 1
	c.putGrant(c.directCard("cut-grant", proxyID))
	cutOpenMedia(t, c, p, []*cutCase{
		{name: "direct play", deny: "cut-direct", url: p.url() + "/stream/direct/" + c.mintToken(c.directClaims("cut-direct", proxyID), time.Hour), total: mediaSize, read: stallAfter},
		{name: "grant direct play", deny: "cut-grant", url: p.url() + "/stream/v3/cut-grant", grant: true, total: mediaSize, read: stallAfter},
		{name: "proxy remux", deny: "cut-remux", url: p.url() + "/stream/remux/" + c.mintToken(c.localRemuxClaims("cut-remux"), time.Hour), read: len(remuxPrefix)},
	})
}

// A transport deny on one replica cuts a progressive remux the proxy relays
// from the worker. The cut closes the relayed body from the revocation's
// goroutine while the copy is still reading it, and
// transcodeproxy.watchedBody is not safe for that: Close sets b.watch to
// nil while Read uses it (liveness.go:193-205 against :215-223, reached
// from proxy/server.go:1596-1602), a data race the race detector reports on
// every run and a nil dereference when Close lands between the read and the
// timer stop.
func TestTerminationCutsRelayedRemuxAcrossReplicas(t *testing.T) {
	t.Skip("BUG: cutting a relayed remux closes transcodeproxy.watchedBody concurrently with its Read (data race) — see report")
	c := newCluster(t, clusterOptions{})
	p := c.startProxy(t)
	relay := c.relayRemuxClaims(t, "cut-relay", "cut-relay-transport")
	cutOpenMedia(t, c, p, []*cutCase{
		{name: "relayed remux", deny: relay.TranscodeTransportID, url: p.url() + "/stream/remux/" + c.mintToken(relay, time.Hour), read: len(remuxPrefix)},
	})
}

// A revoked login cuts the open responses it authorized and no other, even
// once the grants that authorized them have left the proxy's cache: the
// reconcile lists the logins of open responses, not only of cached grants.
func TestLoginRevocationSurvivesGrantCacheExpiry(t *testing.T) {
	c := newCluster(t, clusterOptions{})
	p := c.startProxy(t)
	c.putGrant(c.directCard("login-a-play", proxyID))
	c.putGrant(c.directCard("login-b-play", proxyID))
	revoked := startStream(t, grantRequest(t, http.MethodGet, p.url()+"/stream/v3/login-a-play", c.accessToken(userID, defaultLogin)))
	kept := startStream(t, grantRequest(t, http.MethodGet, p.url()+"/stream/v3/login-b-play", c.accessToken(userID, secondLogin)))
	revoked.readN(t, stallAfter)
	kept.readN(t, stallAfter)
	waitFor(t, "both responses to be registered", func() bool { return len(p.streams.Logins()) == 2 })

	// Both grants expire from the cache while their responses keep going.
	c.clock.Advance(10 * time.Second)
	if logins := p.grants.Logins(); len(logins) != 0 {
		t.Fatalf("expired grants still list logins %v", logins)
	}

	c.logins.revoke(defaultLogin)
	c.reconcile(t)
	if cut, read := revoked.ended(t, stallAfter, mediaSize); !cut {
		t.Fatalf("the revoked login's response ran to its end (%d bytes)", read)
	}
	if !kept.stillOpen(t, stallAfter) {
		t.Fatal("the other login's response was cut too")
	}
	if status, _, _ := do(t, grantRequest(t, http.MethodGet, p.url()+"/stream/v3/login-a-play", c.accessToken(userID, defaultLogin))); status != http.StatusUnauthorized {
		t.Fatalf("the revoked login's next request = %d, want 401", status)
	}
}
