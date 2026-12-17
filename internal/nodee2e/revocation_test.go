package nodee2e

import (
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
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
// from the worker. The cut cancels the relay request instead of closing the
// relayed body from the revocation's goroutine, so the copy still reading it
// sees no data race.
func TestTerminationCutsRelayedRemuxAcrossReplicas(t *testing.T) {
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

// A flood of /stream/v3 requests with junk bearers, which need no
// credential, spends the proxy's authorize budget on the core and nothing
// else: while it runs, a login revoked at the core still cuts the response
// it authorized with the next sync, and a token route's first use of a new
// session is still checked and served. No junk request is ever served.
func TestJunkBearerFloodDoesNotHoldUpRevocation(t *testing.T) {
	c := newCluster(t, clusterOptions{})
	p := c.startProxy(t)
	c.putGrant(c.directCard("flood-play", proxyID))
	viewer := startStream(t, grantRequest(t, http.MethodGet, p.url()+"/stream/v3/flood-play", c.accessToken(userID, defaultLogin)))
	viewer.readN(t, stallAfter)
	waitFor(t, "the viewer's response to be registered", func() bool { return len(p.streams.Logins()) == 1 })

	// The flood: every request another junk bearer, so no refusal answers
	// two of them, until the core refuses the proxy's authorize calls.
	stop := make(chan struct{})
	var (
		flood                 sync.WaitGroup
		sent, served, starved atomic.Int64
	)
	for worker := range 16 {
		flood.Go(func() {
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, p.url()+"/stream/v3/flood-play", nil)
				if err != nil {
					return
				}
				req.Header.Set("Authorization", "Bearer junk-"+strconv.Itoa(worker)+"-"+strconv.Itoa(n))
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				sent.Add(1)
				switch resp.StatusCode {
				case http.StatusOK, http.StatusPartialContent:
					served.Add(1)
				case http.StatusServiceUnavailable:
					starved.Add(1)
				}
			}
		})
	}
	stopFlood := sync.OnceFunc(func() {
		close(stop)
		flood.Wait()
	})
	defer stopFlood()
	// Spending the budget takes outrunning its refill of 200 calls a
	// second. A machine too loaded for that still floods; the rest of the
	// test then holds for a flood that stays inside the budget.
	outran := time.NewTimer(8 * time.Second)
	defer outran.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for starved.Load() == 0 {
		select {
		case <-outran.C:
			t.Logf("%d junk requests did not outrun the authorize budget on this machine", sent.Load())
			starved.Add(1)
		case <-tick.C:
		}
	}

	// The login is revoked while the flood runs. The sync has its own
	// budget, so the reconcile is answered and the response is cut.
	c.logins.revoke(defaultLogin)
	c.reconcile(t)
	if cut, read := viewer.ended(t, stallAfter, mediaSize); !cut {
		t.Fatalf("the revoked login's response ran to its end (%d bytes) during the flood", read)
	}
	// A token route's first use waits for a sync of its own, and gets it.
	token := c.mintToken(c.directClaims("flood-token-play", proxyID), time.Hour)
	if status, _, body := do(t, newRequest(t, http.MethodGet, p.url()+"/stream/direct/"+token, nil)); status != http.StatusOK {
		t.Fatalf("a token route's first use during the flood = %d %s, want 200", status, body)
	}
	before := sent.Load()
	waitFor(t, "the flood to still be running", func() bool { return sent.Load() > before })
	stopFlood()
	if served.Load() != 0 {
		t.Fatalf("%d of %d junk requests were served", served.Load(), sent.Load())
	}
}
