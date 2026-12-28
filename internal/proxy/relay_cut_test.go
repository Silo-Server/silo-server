package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// A revocation cuts a progressive remux this proxy relays from a transcode
// node while the relay is blocked reading the node's answer. The cut ends the
// relay and the client's response without touching the node's body from
// another goroutine than the one reading it (run with -race: closing the
// body under the reader raced on its liveness watch, and could panic).
func TestRevocationCutsARelayedRemuxWithoutRacingItsReader(t *testing.T) {
	const remuxHead = 256 << 10
	nodeGone := make(chan struct{})
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/remux/") {
			// The relay's liveness probe: the node is alive.
			w.WriteHeader(http.StatusOK)
			return
		}
		defer close(nodeGone)
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		// More than the relay buffers, so the client sees it.
		_, _ = w.Write(make([]byte, remuxHead))
		http.NewResponseController(w).Flush() //nolint:errcheck // The test reads what arrives.
		// The remux goes on for the rest of the title: nothing more until the
		// relay goes away.
		<-r.Context().Done()
	}))
	t.Cleanup(node.Close)

	remux := proxyRouted(streamtoken.Claims{
		SessionID: "relayed-remux-1", PlayMethod: string(playback.PlayRemux),
		TranscodeNode: node.URL, TranscodeTransportID: "remux-transport-1",
	}, noderouting.WorkloadRemux, noderouting.ExecutionTranscode)
	srv, _ := newMemoryProxy(memoryTokens{"remux-token": remux})
	srv.SetRelayAuthority(&memoryRelays{prepared: PreparedRelay{NodeURL: node.URL, Keys: newPermitKeys("remux-node")}})
	streams := playback.NewOpenStreams()
	srv.SetOpenStreams(streams)
	proxyServer := httptest.NewServer(srv.Handler())
	t.Cleanup(proxyServer.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, proxyServer.URL+"/stream/remux/remux-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := proxyServer.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("relayed remux = %d, want 200", resp.StatusCode)
	}
	body := resp.Body
	if n, err := io.ReadFull(body, make([]byte, remuxHead)); err != nil {
		t.Fatalf("first relayed bytes = %d, %v", n, err)
	}
	// Give the relay time to block in its next read of the node's answer,
	// where the cut used to race it. Without the wait the cut is still
	// checked, but may land before that read.
	//nolint:forbidigo // Nothing observable says the relay is inside Read; the race needs it there.
	time.Sleep(50 * time.Millisecond)
	if cut := streams.Cut("relayed-remux-1"); cut != 1 {
		t.Fatalf("the revocation cut %d responses, want the relayed remux", cut)
	}
	if _, err := io.Copy(io.Discard, body); err == nil {
		t.Fatal("the client's relayed remux ended cleanly after a revocation, want it broken off")
	}
	select {
	case <-nodeGone:
	case <-time.After(5 * time.Second):
		t.Fatal("the relay to the transcode node was not ended by the revocation")
	}
}

// A relay that is still waiting for the transcode node's response headers
// is an open response like any other: it is registered before the node is
// asked, so the revocation of its session or of the login that authorized
// it finds it, cancels the call to the node and refuses the client with no
// media. Registered only once the node had answered, such a relay was not
// among the responses a login cut looked for, and a segment was relayed
// whole after its login had been revoked.
func TestRevocationReachesARelayWaitingForTheNodesHeaders(t *testing.T) {
	for _, tc := range []struct {
		name string
		cut  func(*playback.OpenStreams) int
	}{
		{"login", func(streams *playback.OpenStreams) int { return streams.CutLogin(7, "login-1") }},
		{"transport", func(streams *playback.OpenStreams) int { return streams.Cut("slow-transport") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked, nodeGone := make(chan struct{}), make(chan struct{})
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.Path, "/transcode/") {
					// The relay's liveness probe: the node is alive.
					w.WriteHeader(http.StatusOK)
					return
				}
				// The segment is not encoded yet: no headers until the relay
				// goes away.
				close(asked)
				<-r.Context().Done()
				close(nodeGone)
			}))
			t.Cleanup(node.Close)

			srv, _ := newMemoryProxy(nil)
			srv.SetRelayAuthority(&memoryRelays{prepared: PreparedRelay{NodeURL: node.URL, Keys: newPermitKeys("slow-node")}})
			srv.SetGrantAuthorizer(&memoryGrants{grant: &AuthorizedGrant{
				UserID: 7, LoginSessionID: "login-1", RelayProof: "relay-proof-1",
				Card: playback.RecipeCard{
					SessionID: "slow-play", UserID: 7, PlayMethod: playback.PlayTranscode, InputPath: "/media/movie.mkv",
					TranscodeNodeURL: node.URL, TranscodeTransportID: "slow-transport",
					RoutingWorkload: string(noderouting.WorkloadVideoTranscode), RoutingExecution: string(noderouting.ExecutionTranscode),
					RoutingEgress: string(noderouting.EgressProxy), RoutingEgressNodeID: 11,
				},
			}})
			streams := playback.NewOpenStreams()
			srv.SetOpenStreams(streams)
			proxyServer := httptest.NewServer(srv.Handler())
			t.Cleanup(proxyServer.Close)

			type answer struct {
				status int
				body   string
				err    error
			}
			answered := make(chan answer, 1)
			go func() {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, proxyServer.URL+"/stream/v3/slow-play/segment/seg_00001.ts", nil)
				if err != nil {
					answered <- answer{err: err}
					return
				}
				req.Header.Set("Authorization", "Bearer viewer-access-token")
				resp, err := proxyServer.Client().Do(req)
				if err != nil {
					answered <- answer{err: err}
					return
				}
				defer func() { _ = resp.Body.Close() }()
				body, _ := io.ReadAll(resp.Body)
				answered <- answer{status: resp.StatusCode, body: string(body)}
			}()
			select {
			case <-asked:
			case <-time.After(5 * time.Second):
				t.Fatal("the node was not asked")
			}
			// The relay is waiting on the node, and the revocation finds it:
			// by its ids and by its login.
			if logins := streams.Logins(); len(logins) != 1 || logins[0].LoginSessionID != "login-1" {
				t.Fatalf("logins behind open responses while the relay waits = %v, want the relay's", logins)
			}
			if cut := tc.cut(streams); cut != 1 {
				t.Fatalf("the revocation cut %d responses, want the waiting relay", cut)
			}
			var got answer
			select {
			case got = <-answered:
			case <-time.After(5 * time.Second):
				t.Fatal("the waiting relay was not ended by the revocation")
			}
			if got.err != nil || got.status != http.StatusGone {
				t.Fatalf("the waiting relay was answered %d %q (%v), want 410 and no media", got.status, got.body, got.err)
			}
			select {
			case <-nodeGone:
			case <-time.After(5 * time.Second):
				t.Fatal("the call to the transcode node was not ended by the revocation")
			}
			if open := len(streams.IDs()); open != 0 {
				t.Fatalf("%d ids still registered after the relay ended", open)
			}
		})
	}
}
