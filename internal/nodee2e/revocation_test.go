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
	c := newCluster(t)
	p := c.startProxy(t) // reconciles with replica 1
	c.putGrant(c.directCard("cut-grant", proxyID))
	cutOpenMedia(t, c, p, []*cutCase{
		{name: "direct play", deny: "cut-direct", url: p.url() + "/stream/direct/" + c.mintToken(c.directClaims("cut-direct", proxyID), time.Hour), total: mediaSize, read: stallAfter},
		{name: "grant direct play", deny: "cut-grant", url: p.url() + "/stream/v3/cut-grant", grant: true, total: mediaSize, read: stallAfter},
		{name: "proxy remux", deny: "cut-remux", url: p.url() + "/stream/remux/" + c.mintToken(c.localRemuxClaims("cut-remux"), time.Hour), read: len(remuxPrefix)},
	})
}
