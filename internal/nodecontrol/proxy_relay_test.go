package nodecontrol

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderecipe"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

const (
	relaySecret     = "relay-permit-test-secret"
	relayProxyID    = 21
	relayOtherProxy = 22
	relayNodeA      = 31
	relayNodeB      = 32
	relayNodeOld    = 33
	relayNodeAURL   = "http://gpu-a:8080"
	relayNodeBURL   = "http://gpu-b:8080"
	relayNodeOldURL = "http://gpu-old:8080"
)

// relayNodeTable is the core's node pool for relay-permits: transcode nodes
// by URL and proxies' own keys.
type relayNodeTable struct {
	nodes   map[string]RelayNode
	proxies map[int]string
	// down is the nodes the core itself finds down, by canonical URL.
	mu   sync.Mutex
	down map[string]bool
}

func (n *relayNodeTable) Unreachable(_ context.Context, nodeURL string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.down[nodepool.CanonicalNodeURL(nodeURL)]
}

func (n *relayNodeTable) setDown(nodeURLs ...string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.down = map[string]bool{}
	for _, nodeURL := range nodeURLs {
		n.down[nodepool.CanonicalNodeURL(nodeURL)] = true
	}
}

func (n *relayNodeTable) TranscodeNodeAt(_ context.Context, nodeURL string) (RelayNode, bool) {
	node, ok := n.nodes[nodepool.CanonicalNodeURL(nodeURL)]
	return node, ok
}

func (n *relayNodeTable) ProxyKey(proxyID int) (string, error) {
	if key := n.proxies[proxyID]; key != "" {
		return key, nil
	}
	return "", nodepool.ErrNoNodeKey
}

// relayProofTable is the relay proofs the core minted, and its logins.
type relayProofTable struct {
	proofs map[string]relayProofEntry
	logins map[string]bool
	// loginErr fails every login check, as an unreadable store does.
	loginErr error
}

type relayProofEntry struct {
	proxyID int
	session string
	grant   RelayGrant
}

func (p *relayProofTable) VerifyRelayProof(proof string, proxyID int, playbackSessionID string) (RelayGrant, error) {
	entry, ok := p.proofs[proof]
	if !ok {
		return RelayGrant{}, errors.New("relay proof is invalid")
	}
	if entry.proxyID != proxyID || entry.session != playbackSessionID {
		return RelayGrant{}, ErrRelayProofScope
	}
	return entry.grant, nil
}

func (p *relayProofTable) LoginActive(_ context.Context, _ int, loginSessionID string) (bool, error) {
	if p.loginErr != nil {
		return false, p.loginErr
	}
	return p.logins[loginSessionID], nil
}

// relayRecords is a recipe store with an API server behind it: a published
// move request rewrites the record to name movedTo.
type relayRecords struct {
	mu        sync.Mutex
	cards     map[string]playback.RecipeCard
	movedTo   string
	lookupErr error
	requests  []noderecipe.MoveRequest
}

func (s *relayRecords) Lookup(_ context.Context, id string) (*playback.RecipeCard, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lookupErr != nil {
		return nil, false, s.lookupErr
	}
	card, ok := s.cards[id]
	if !ok {
		return nil, false, nil
	}
	return &card, true, nil
}

func (s *relayRecords) put(id string, card playback.RecipeCard) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cards == nil {
		s.cards = map[string]playback.RecipeCard{}
	}
	s.cards[id] = card
}

func (s *relayRecords) Publish(_ context.Context, _ string, event cache.Event) error {
	request, ok := noderecipe.DecodeMoveRequest(event.Payload)
	if !ok {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, request)
	if s.movedTo != "" {
		card := s.cards[request.TransportID]
		card.TranscodeNodeURL, card.RoutingExecutionNodeID = s.movedTo, 0
		s.cards[request.TransportID] = card
	}
	return nil
}

func (s *relayRecords) moveRequests() []noderecipe.MoveRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

type relayDeny map[string]bool

func (d relayDeny) Denied(_ context.Context, id string) bool { return d[id] }

// relayFixture is the relay-permits authority over in-memory stores: nodes A
// and B accept permits, the old node does not.
type relayFixture struct {
	t         *testing.T
	authority *RelayPermits
	nodes     *relayNodeTable
	proofs    *relayProofTable
	grants    *relayRecords
	recipes   *relayRecords
	deny      relayDeny
	proxyKey  string
}

func newRelayFixture(t *testing.T) *relayFixture {
	t.Helper()
	key := func(id int) string {
		generated, err := nodepool.GenerateNodeKey(id)
		if err != nil {
			t.Fatal(err)
		}
		return generated
	}
	f := &relayFixture{
		t: t,
		nodes: &relayNodeTable{
			nodes: map[string]RelayNode{
				relayNodeAURL:   {ID: relayNodeA, Key: key(relayNodeA), Permits: true},
				relayNodeBURL:   {ID: relayNodeB, Key: key(relayNodeB), Permits: true},
				relayNodeOldURL: {ID: relayNodeOld, Key: key(relayNodeOld)},
			},
			proxies: map[int]string{relayProxyID: key(relayProxyID), relayOtherProxy: key(relayOtherProxy)},
		},
		proofs:  &relayProofTable{proofs: map[string]relayProofEntry{}, logins: map[string]bool{"login-1": true}},
		grants:  &relayRecords{},
		recipes: &relayRecords{},
		deny:    relayDeny{},
	}
	f.proxyKey = f.nodes.proxies[relayProxyID]
	moves := noderecipe.NewMoveFollower(f.recipes, f.recipes, "test")
	moves.SetTimings(300*time.Millisecond, 2*time.Millisecond, 50*time.Millisecond)
	f.authority = NewRelayPermits(RelayPermitsOptions{
		Tokens: streamtoken.NewHMAC(func() string { return relaySecret }),
		Proofs: f.proofs, Grants: f.grants, Recipes: f.recipes, Deny: f.deny,
		Nodes: f.nodes, Moves: moves,
		Secret: func() string { return relaySecret },
	})
	return f
}

func (f *relayFixture) token(claims streamtoken.Claims) string {
	f.t.Helper()
	token, err := streamtoken.Sign(claims, relaySecret, time.Minute)
	if err != nil {
		f.t.Fatal(err)
	}
	return token
}

// hlsClaims is a native HLS token: it carries its whole recipe.
func hlsClaims(transport string, proxyID int, nodeURL string, nodeID int) streamtoken.Claims {
	return streamtoken.Claims{
		SessionID: "play-" + transport, TranscodeTransportID: transport, PlayMethod: "transcode", UserID: 7,
		MediaPath: "/media/movie.mkv", TranscodeNode: nodeURL, SegmentDuration: 6, TargetCodec: "h264",
		RoutingWorkload: string(noderouting.WorkloadVideoTranscode), RoutingExecution: string(noderouting.ExecutionTranscode),
		RoutingExecutionNodeID: nodeID, RoutingEgress: string(noderouting.EgressProxy), RoutingEgressNodeID: proxyID,
	}
}

// compatClaims is a Jellyfin-compatible token: identity only, so the
// transport is rebuilt from the recipe store and can move.
func compatClaims(transport string, proxyID int, nodeURL string) streamtoken.Claims {
	return streamtoken.Claims{
		SessionID: transport, PlayMethod: "transcode", UserID: 7, TranscodeNode: nodeURL,
		RoutingEgress: string(noderouting.EgressProxy), RoutingEgressNodeID: proxyID,
	}
}

func relayRemuxClaims(transport string, proxyID int, nodeURL string, nodeID int) streamtoken.Claims {
	return streamtoken.Claims{
		SessionID: "play-" + transport, TranscodeTransportID: transport, PlayMethod: string(playback.PlayRemux), UserID: 7,
		MediaPath: "/media/movie.mkv", TranscodeNode: nodeURL,
		RoutingWorkload: string(noderouting.WorkloadRemux), RoutingExecution: string(noderouting.ExecutionTranscode),
		RoutingExecutionNodeID: nodeID, RoutingEgress: string(noderouting.EgressProxy), RoutingEgressNodeID: proxyID,
	}
}

func downloadClaims(artifact string, proxyID int, nodeURL string) streamtoken.Claims {
	return streamtoken.Claims{
		SessionID: "download-1", PlayMethod: streamtoken.PlayMethodDownload, UserID: 7, TranscodeNode: nodeURL,
		DownloadArtifactID: artifact, DownloadArtifactRowID: "row-1", ProxyNodeID: proxyID,
	}
}

// wantRelayRefusal checks err refuses with status and reason.
func wantRelayRefusal(t *testing.T, what string, answer *RelayPermitResponse, err error, status int, reason string) {
	t.Helper()
	refusal, ok := errors.AsType[*ProxyRouteError](err)
	if answer != nil || !ok || refusal.Status != status || refusal.Reason != reason {
		t.Fatalf("%s: answer %+v, error %v; want a %d %s refusal and no permit", what, answer, err, status, reason)
	}
}

// opened opens answer as the proxy that holds proxyKey would, and returns
// what its permit allows.
func opened(t *testing.T, answer *RelayPermitResponse, proxyKey string, proxyID int) nodeauth.RelayPermit {
	t.Helper()
	signer, err := nodeauth.NewPermitSigner(proxyKey, proxyID, nodeauth.RelayCredential{
		NodeURL: answer.NodeURL, Permit: answer.Permit, WrappedKey: answer.WrappedKey,
		ValidFor: time.Duration(answer.ValidMillis) * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("the proxy cannot open its relay credential: %v", err)
	}
	return signer.Permit()
}

// A permit is issued for the proxy the client's token names as its egress,
// for the transport the token describes, while the session stands. Another
// proxy's token, a token bound to no proxy, a forged or mismatched one and a
// denied session are each refused, and no refusal carries a credential.
func TestRelayPermitRequiresAssignedProxyAndLiveAuthority(t *testing.T) {
	f := newRelayFixture(t)
	ctx := t.Context()
	own := f.token(hlsClaims("transport-1", relayProxyID, relayNodeAURL, relayNodeA))

	answer, err := f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{TransportID: "transport-1", PlaybackSessionID: "play-transport-1", StreamToken: own})
	if err != nil {
		t.Fatalf("the token's own proxy was refused: %v", err)
	}
	if permit := opened(t, answer, f.proxyKey, relayProxyID); permit.ProxyID != relayProxyID || permit.NodeID != relayNodeA || permit.Transport != "transport-1" {
		t.Fatalf("permit = %+v, want proxy %d, node %d, transport-1", permit, relayProxyID, relayNodeA)
	}

	// The same token, presented by another proxy with its own valid key.
	answer, err = f.authority.RelayPermit(ctx, relayOtherProxy, RelayPermitRequest{TransportID: "transport-1", StreamToken: own})
	wantRelayRefusal(t, "another proxy's token", answer, err, http.StatusForbidden, ProxyRefusalWrongProxy)

	unbound := hlsClaims("transport-1", 0, relayNodeAURL, relayNodeA)
	answer, err = f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{TransportID: "transport-1", StreamToken: f.token(unbound)})
	wantRelayRefusal(t, "a token bound to no proxy", answer, err, http.StatusForbidden, ProxyRefusalWrongProxy)

	forged, signErr := streamtoken.Sign(hlsClaims("transport-1", relayProxyID, relayNodeAURL, relayNodeA), "another-secret", time.Minute)
	if signErr != nil {
		t.Fatal(signErr)
	}
	answer, err = f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{TransportID: "transport-1", StreamToken: forged})
	wantRelayRefusal(t, "a forged token", answer, err, http.StatusForbidden, ProxyRefusalInvalidToken)

	// A valid token is authority for its own transport only: a bare id for
	// another one is never trusted.
	answer, err = f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{TransportID: "transport-2", StreamToken: own})
	wantRelayRefusal(t, "a token for another transport", answer, err, http.StatusForbidden, ProxyRefusalInvalidToken)

	download := f.token(downloadClaims("transport-1", relayProxyID, relayNodeAURL))
	answer, err = f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{TransportID: "transport-1", StreamToken: download})
	wantRelayRefusal(t, "a download token for a transport", answer, err, http.StatusForbidden, ProxyRefusalInvalidToken)

	f.deny["play-transport-1"] = true
	answer, err = f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{TransportID: "transport-1", StreamToken: own})
	wantRelayRefusal(t, "a denied session", answer, err, http.StatusGone, ProxyRefusalDenied)
}

// The node comes from the client's verified token, never from the proxy: a
// proxy that names another node in token_node still gets a permit for the
// token's node, and the other node's key signs nothing.
func TestRelayPermitIgnoresUntrustedTargetURL(t *testing.T) {
	f := newRelayFixture(t)
	answer, err := f.authority.RelayPermit(t.Context(), relayProxyID, RelayPermitRequest{
		TransportID: "transport-1", TokenNode: relayNodeBURL,
		StreamToken: f.token(hlsClaims("transport-1", relayProxyID, relayNodeAURL, relayNodeA)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if answer.NodeURL != relayNodeAURL || answer.NodeID != relayNodeA {
		t.Fatalf("answer names %s (%d), want the token's node %s (%d)", answer.NodeURL, answer.NodeID, relayNodeAURL, relayNodeA)
	}
	if permit := opened(t, answer, f.proxyKey, relayProxyID); permit.NodeID != relayNodeA {
		t.Fatalf("permit is for node %d, want %d", permit.NodeID, relayNodeA)
	}

	// A route bound to one row whose URL is now registered to another node
	// is refused: the key at the URL is not the planner's node.
	mismatched := hlsClaims("transport-3", relayProxyID, relayNodeAURL, relayNodeB)
	refused, err := f.authority.RelayPermit(t.Context(), relayProxyID, RelayPermitRequest{TransportID: "transport-3", StreamToken: f.token(mismatched)})
	wantRelayRefusal(t, "a route bound to another node than its URL", refused, err, http.StatusConflict, ProxyRefusalNodeUnavailable)
}

// A permit covers one transport or artifact on one node, the routes that
// transport is served from and no others, for at most 30 seconds, and its
// signing key opens only under the calling proxy's key.
func TestRelayPermitIsTheNarrowestForItsTarget(t *testing.T) {
	f := newRelayFixture(t)
	ctx := t.Context()
	for _, tc := range []struct {
		name     string
		req      RelayPermitRequest
		wantOps  []string
		artifact bool
	}{
		{
			name:    "an HLS transport",
			req:     RelayPermitRequest{TransportID: "transport-1", StreamToken: f.token(hlsClaims("transport-1", relayProxyID, relayNodeAURL, relayNodeA))},
			wantOps: []string{nodeauth.RelayOpManifest, nodeauth.RelayOpSegment, nodeauth.RelayOpSegmentAck},
		},
		{
			name:    "a progressive remux",
			req:     RelayPermitRequest{TransportID: "remux-1", StreamToken: f.token(relayRemuxClaims("remux-1", relayProxyID, relayNodeAURL, relayNodeA))},
			wantOps: []string{nodeauth.RelayOpRemux},
		},
		{
			name:     "a download artifact",
			req:      RelayPermitRequest{ArtifactID: "artifact-1", StreamToken: f.token(downloadClaims("artifact-1", relayProxyID, relayNodeAURL))},
			wantOps:  []string{nodeauth.RelayOpArtifact},
			artifact: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := time.Now()
			answer, err := f.authority.RelayPermit(ctx, relayProxyID, tc.req)
			if err != nil {
				t.Fatal(err)
			}
			permit := opened(t, answer, f.proxyKey, relayProxyID)
			wantTransport, wantArtifact := tc.req.TransportID, ""
			if tc.artifact {
				wantTransport, wantArtifact = "", tc.req.ArtifactID
			}
			if !slices.Equal(permit.Ops, tc.wantOps) || permit.Transport != wantTransport || permit.Artifact != wantArtifact ||
				permit.ProxyID != relayProxyID || permit.NodeID != relayNodeA {
				t.Fatalf("permit = %+v, want ops %v on transport %q artifact %q", permit, tc.wantOps, wantTransport, wantArtifact)
			}
			lifetime := time.Unix(permit.Exp, 0).Sub(before)
			if lifetime <= 0 || lifetime > nodeauth.RelayPermitLifetime || answer.ExpiresAt != permit.Exp ||
				answer.ValidMillis <= 0 || answer.ValidMillis > int(nodeauth.RelayPermitLifetime/time.Millisecond) {
				t.Fatalf("permit lives %s (valid_ms %d, expires_at %d, exp %d), want at most %s", lifetime, answer.ValidMillis, answer.ExpiresAt, permit.Exp, nodeauth.RelayPermitLifetime)
			}
			if answer.ForwardToken != "" {
				t.Fatal("a token relay was handed a forward token: the proxy forwards the client's own")
			}
			// The answer carries no node key and nothing another proxy can use.
			nodeKey := f.nodes.nodes[relayNodeAURL].Key
			if strings.Contains(answer.Permit, nodeKey) || strings.Contains(answer.WrappedKey, nodeKey) {
				t.Fatal("the answer carries the node's key")
			}
			_, err = nodeauth.NewPermitSigner(f.nodes.proxies[relayOtherProxy], relayOtherProxy, nodeauth.RelayCredential{
				NodeURL: answer.NodeURL, Permit: answer.Permit, WrappedKey: answer.WrappedKey,
			})
			if err == nil {
				t.Fatal("another proxy opened the credential")
			}
		})
	}

	// A download token is authority for its own artifact on its own proxy.
	answer, err := f.authority.RelayPermit(ctx, relayOtherProxy, RelayPermitRequest{ArtifactID: "artifact-1", StreamToken: f.token(downloadClaims("artifact-1", relayProxyID, relayNodeAURL))})
	wantRelayRefusal(t, "another proxy's download token", answer, err, http.StatusForbidden, ProxyRefusalWrongProxy)
	answer, err = f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{ArtifactID: "artifact-2", StreamToken: f.token(downloadClaims("artifact-1", relayProxyID, relayNodeAURL))})
	wantRelayRefusal(t, "a download token for another artifact", answer, err, http.StatusForbidden, ProxyRefusalInvalidToken)
	answer, err = f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{ArtifactID: "transport-1", StreamToken: f.token(hlsClaims("transport-1", relayProxyID, relayNodeAURL, relayNodeA))})
	wantRelayRefusal(t, "a stream token for an artifact", answer, err, http.StatusForbidden, ProxyRefusalInvalidToken)
}

// A node that does not advertise relay_permit_v1 answers the scheme with
// 401, so the core refuses the permit, and never hands out the node's key
// instead. A URL with no keyed transcode node is refused the same way.
func TestRelayPermitRefusesNodeWithoutRelayPermitFeature(t *testing.T) {
	f := newRelayFixture(t)
	ctx := t.Context()

	answer, err := f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{
		TransportID: "transport-1", StreamToken: f.token(hlsClaims("transport-1", relayProxyID, relayNodeOldURL, relayNodeOld)),
	})
	wantRelayRefusal(t, "a node without relay_permit_v1", answer, err, http.StatusConflict, ProxyRefusalNodeUnavailable)

	answer, err = f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{
		ArtifactID: "artifact-1", StreamToken: f.token(downloadClaims("artifact-1", relayProxyID, relayNodeOldURL)),
	})
	wantRelayRefusal(t, "an artifact on a node without relay_permit_v1", answer, err, http.StatusConflict, ProxyRefusalNodeUnavailable)

	answer, err = f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{
		TransportID: "transport-1", StreamToken: f.token(hlsClaims("transport-1", relayProxyID, "http://unregistered:8080", 0)),
	})
	wantRelayRefusal(t, "an unregistered node", answer, err, http.StatusConflict, ProxyRefusalNodeUnavailable)
}

// grantCard is the grant of a header-authenticated HLS session through
// relayProxyID on node A.
func grantCard(transport string) playback.RecipeCard {
	return playback.RecipeCard{
		SessionID: "play-1", TranscodeTransportID: transport, UserID: 7, PlayMethod: playback.PlayTranscode,
		InputPath: "/media/movie.mkv", TranscodeNodeURL: relayNodeAURL, SegmentDuration: 6, TargetCodecVideo: "h264",
		RoutingWorkload: string(noderouting.WorkloadVideoTranscode), RoutingExecution: string(noderouting.ExecutionTranscode),
		RoutingExecutionNodeID: relayNodeA, RoutingEgress: string(noderouting.EgressProxy), RoutingEgressNodeID: relayProxyID,
	}
}

func (f *relayFixture) grantRequest() RelayPermitRequest {
	f.grants.put("play-1", grantCard("transport-1"))
	f.proofs.proofs["proof-1"] = relayProofEntry{
		proxyID: relayProxyID, session: "play-1",
		grant: RelayGrant{TransportID: "transport-1", UserID: 7, LoginSessionID: "login-1"},
	}
	return RelayPermitRequest{TransportID: "transport-1", PlaybackSessionID: "play-1", RelayProof: "proof-1"}
}

// A relay proof is not enough on its own: the deny markers, the login and
// the grant are read again each time, and the grant must still route this
// transport through this proxy.
func TestGrantRelayRechecksDenyLoginAndGrant(t *testing.T) {
	ctx := t.Context()

	t.Run("allowed", func(t *testing.T) {
		f := newRelayFixture(t)
		answer, err := f.authority.RelayPermit(ctx, relayProxyID, f.grantRequest())
		if err != nil {
			t.Fatal(err)
		}
		permit := opened(t, answer, f.proxyKey, relayProxyID)
		if permit.Transport != "transport-1" || permit.NodeID != relayNodeA || answer.NodeURL != relayNodeAURL {
			t.Fatalf("permit = %+v on %s, want transport-1 on node A", permit, answer.NodeURL)
		}
		if answer.ForwardToken == "" {
			t.Fatal("a grant relay got no forward token: a key-only proxy can mint none")
		}
	})
	for _, tc := range []struct {
		name   string
		break_ func(f *relayFixture, req *RelayPermitRequest)
		status int
		reason string
	}{
		{"a proof the core did not mint", func(_ *relayFixture, req *RelayPermitRequest) { req.RelayProof = "forged" }, http.StatusForbidden, ProxyRefusalInvalidToken},
		{"a proof for another session", func(_ *relayFixture, req *RelayPermitRequest) { req.PlaybackSessionID = "play-2" }, http.StatusForbidden, ProxyRefusalWrongProxy},
		{"a proof for another transport", func(_ *relayFixture, req *RelayPermitRequest) { req.TransportID = "transport-9" }, http.StatusForbidden, ProxyRefusalInvalidToken},
		{"a denied session", func(f *relayFixture, _ *RelayPermitRequest) { f.deny["play-1"] = true }, http.StatusGone, ProxyRefusalDenied},
		{"a denied transport", func(f *relayFixture, _ *RelayPermitRequest) { f.deny["transport-1"] = true }, http.StatusGone, ProxyRefusalDenied},
		{"a revoked login", func(f *relayFixture, _ *RelayPermitRequest) { f.proofs.logins["login-1"] = false }, http.StatusForbidden, ProxyRefusalInvalidToken},
		{"a grant that is gone", func(f *relayFixture, _ *RelayPermitRequest) {
			f.grants.mu.Lock()
			delete(f.grants.cards, "play-1")
			f.grants.mu.Unlock()
		}, http.StatusNotFound, ProxyRefusalNotFound},
		{"a replan onto another transport", func(f *relayFixture, _ *RelayPermitRequest) { f.grants.put("play-1", grantCard("transport-2")) }, http.StatusNotFound, ProxyRefusalNotFound},
		{"a grant routed through another proxy", func(f *relayFixture, _ *RelayPermitRequest) {
			card := grantCard("transport-1")
			card.RoutingEgressNodeID = relayOtherProxy
			f.grants.put("play-1", card)
		}, http.StatusForbidden, ProxyRefusalWrongProxy},
		{"another user's grant", func(f *relayFixture, _ *RelayPermitRequest) {
			card := grantCard("transport-1")
			card.UserID = 8
			f.grants.put("play-1", card)
		}, http.StatusForbidden, ProxyRefusalInvalidToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRelayFixture(t)
			req := f.grantRequest()
			tc.break_(f, &req)
			answer, err := f.authority.RelayPermit(ctx, relayProxyID, req)
			wantRelayRefusal(t, tc.name, answer, err, tc.status, tc.reason)
		})
	}

	t.Run("another proxy with the same proof", func(t *testing.T) {
		f := newRelayFixture(t)
		answer, err := f.authority.RelayPermit(ctx, relayOtherProxy, f.grantRequest())
		wantRelayRefusal(t, "another proxy", answer, err, http.StatusForbidden, ProxyRefusalWrongProxy)
	})
	t.Run("an unreadable login store is not a refusal", func(t *testing.T) {
		f := newRelayFixture(t)
		req := f.grantRequest()
		f.proofs.loginErr = errors.New("dial tcp: connection refused")
		answer, err := f.authority.RelayPermit(ctx, relayProxyID, req)
		if _, refused := errors.AsType[*ProxyRouteError](err); answer != nil || err == nil || refused {
			t.Fatalf("answer %+v, error %v; want a plain error, which the route answers 503", answer, err)
		}
	})
}

// The forward token of a grant relay rebuilds the session through resolve,
// and is a credential nowhere else: it does not verify as a stream token
// under the shared secret, with or without its prefix, and relay-permits
// does not take it as a client's token.
func TestGrantRelayCredentialCannotAuthorizeClientPlayback(t *testing.T) {
	f := newRelayFixture(t)
	answer, err := f.authority.RelayPermit(t.Context(), relayProxyID, f.grantRequest())
	if err != nil {
		t.Fatal(err)
	}
	forward := answer.ForwardToken

	resolver := NewServer(Options{StreamSecret: func() string { return relaySecret }})
	claims, refusal := resolver.verifyToken(forward)
	if refusal != nil || claims.TranscodeTransportID != "transport-1" || claims.MediaPath != "/media/movie.mkv" || claims.RoutingEgressNodeID != relayProxyID {
		t.Fatalf("resolve reads the forward token as %+v (refusal %+v), want the grant's recipe", claims, refusal)
	}
	if left := time.Until(claims.ExpiresAt.Time); left <= 0 || left > ForwardTokenTTL {
		t.Fatalf("forward token lives %s, want at most %s", left, ForwardTokenTTL)
	}

	for name, token := range map[string]string{"as minted": forward, "without its prefix": strings.TrimPrefix(forward, forwardTokenPrefix)} {
		if _, err := streamtoken.Verify(token, relaySecret); err == nil {
			t.Fatalf("the forward token %s verifies as a client stream token", name)
		}
		refused, err := f.authority.RelayPermit(t.Context(), relayProxyID, RelayPermitRequest{TransportID: "transport-1", StreamToken: token})
		wantRelayRefusal(t, "the forward token "+name+" as a client's token", refused, err, http.StatusForbidden, ProxyRefusalInvalidToken)
	}
	// A client token is no forward token either, even when marked as one.
	client := f.token(hlsClaims("transport-1", relayProxyID, relayNodeAURL, relayNodeA))
	if _, refusal := resolver.verifyToken(forwardTokenPrefix + client); refusal == nil {
		t.Fatal("resolve accepted a client token marked as a forward token")
	}
	if _, refusal := resolver.verifyToken(client); refusal != nil {
		t.Fatal("resolve no longer accepts a client's stream token")
	}
}

// A store-backed transport runs where its record says. When the proxy could
// not reach that node, the core asks for the move, waits for the record to
// name another node, and issues the permit for that one, with that node's
// key. Nodes the request already failed on are left out of the move.
func TestStoreBackedTransportFollowsMoveWithFreshPermit(t *testing.T) {
	f := newRelayFixture(t)
	ctx := t.Context()
	// The token still names the old node; the record names node A since an
	// earlier move.
	token := f.token(compatClaims("compat-1", relayProxyID, relayNodeOldURL))
	f.recipes.put("compat-1", playback.RecipeCard{SessionID: "compat-1", TranscodeNodeURL: relayNodeAURL, RoutingExecutionNodeID: relayNodeA})

	answer, err := f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{TransportID: "compat-1", StreamToken: token})
	if err != nil {
		t.Fatal(err)
	}
	if permit := opened(t, answer, f.proxyKey, relayProxyID); answer.NodeURL != relayNodeAURL || permit.NodeID != relayNodeA {
		t.Fatalf("permit for node %d at %s, want the node the record names", permit.NodeID, answer.NodeURL)
	}
	if got := f.recipes.moveRequests(); len(got) != 0 {
		t.Fatalf("asked for a move while no node had failed: %+v", got)
	}

	f.recipes.mu.Lock()
	f.recipes.movedTo = relayNodeBURL
	f.recipes.mu.Unlock()
	f.nodes.setDown(relayNodeAURL, relayNodeOldURL)
	moved, err := f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{
		TransportID: "compat-1", StreamToken: token, FailedNodes: []string{relayNodeOldURL, relayNodeAURL + "/"},
	})
	if err != nil {
		t.Fatal(err)
	}
	permit := opened(t, moved, f.proxyKey, relayProxyID)
	if moved.NodeURL != relayNodeBURL || permit.NodeID != relayNodeB || moved.Permit == answer.Permit {
		t.Fatalf("after the move: permit for node %d at %s, want a fresh one for node B", permit.NodeID, moved.NodeURL)
	}
	requests := f.recipes.moveRequests()
	if len(requests) != 1 || requests[0].TransportID != "compat-1" || requests[0].NodeURL != relayNodeAURL ||
		!slices.Equal(requests[0].FailedNodes, []string{relayNodeOldURL}) {
		t.Fatalf("move requests = %+v, want one off node A that leaves the old node out", requests)
	}

	// Every node the transport could run on has failed and nothing moves it:
	// refused inside the wait, not hung.
	f.recipes.mu.Lock()
	f.recipes.movedTo = ""
	f.recipes.mu.Unlock()
	f.nodes.setDown(relayNodeAURL, relayNodeOldURL, relayNodeBURL)
	started := time.Now()
	refused, err := f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{
		TransportID: "compat-1", StreamToken: token, FailedNodes: []string{relayNodeBURL},
	})
	wantRelayRefusal(t, "a transport that does not move", refused, err, http.StatusConflict, ProxyRefusalNodeUnavailable)
	if waited := time.Since(started); waited > 5*time.Second {
		t.Fatalf("the refusal took %s", waited)
	}
}

// Only a store-backed transport moves. A token that carries its whole recipe
// stays on its node (the client replans), a progressive remux and an
// artifact are where they are, and an unreadable record store is an outage,
// not a guess.
func TestNoMoveForTokenCarriedRecipeRemuxOrArtifact(t *testing.T) {
	f := newRelayFixture(t)
	ctx := t.Context()
	f.recipes.mu.Lock()
	f.recipes.movedTo = relayNodeBURL
	f.recipes.mu.Unlock()
	f.recipes.put("transport-1", playback.RecipeCard{SessionID: "play-transport-1", TranscodeTransportID: "transport-1", TranscodeNodeURL: relayNodeAURL})
	f.nodes.setDown(relayNodeAURL)

	for name, req := range map[string]RelayPermitRequest{
		"a token-carried recipe": {TransportID: "transport-1", StreamToken: f.token(hlsClaims("transport-1", relayProxyID, relayNodeAURL, relayNodeA))},
		"a progressive remux":    {TransportID: "remux-1", StreamToken: f.token(relayRemuxClaims("remux-1", relayProxyID, relayNodeAURL, relayNodeA))},
		"a download artifact":    {ArtifactID: "artifact-1", StreamToken: f.token(downloadClaims("artifact-1", relayProxyID, relayNodeAURL))},
	} {
		req.FailedNodes = []string{relayNodeAURL}
		answer, err := f.authority.RelayPermit(ctx, relayProxyID, req)
		wantRelayRefusal(t, name+" on a failed node", answer, err, http.StatusConflict, ProxyRefusalNodeUnavailable)
	}
	if got := f.recipes.moveRequests(); len(got) != 0 {
		t.Fatalf("asked to move what cannot move: %+v", got)
	}

	f.recipes.mu.Lock()
	f.recipes.lookupErr = errors.New("dial tcp: connection refused")
	f.recipes.mu.Unlock()
	answer, err := f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{
		TransportID: "compat-1", StreamToken: f.token(compatClaims("compat-1", relayProxyID, relayNodeAURL)),
	})
	if _, refused := errors.AsType[*ProxyRouteError](err); answer != nil || err == nil || refused {
		t.Fatalf("unreadable record store: answer %+v, error %v; want a plain error (503)", answer, err)
	}
}

// Over the signed route: the calling proxy is the one RequireNode verified,
// a refusal reaches the proxy with its status and reason, and a permit
// arrives whole.
func TestRelayPermitRouteServesTheCallingProxy(t *testing.T) {
	relays := newRelayFixture(t)
	f := newProxyRouteFixture(t, ProxyOptions{Relays: relays.authority})
	// The route fixture's proxy is node 2; give the authority its key.
	relays.nodes.proxies[2] = f.proxyKey
	ctx := t.Context()

	answer, err := f.proxy.RelayPermit(ctx, RelayPermitRequest{
		TransportID: "transport-1", StreamToken: relays.token(hlsClaims("transport-1", 2, relayNodeAURL, relayNodeA)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if permit := opened(t, answer, f.proxyKey, 2); permit.ProxyID != 2 || permit.NodeID != relayNodeA {
		t.Fatalf("permit = %+v, want one for the calling proxy", permit)
	}

	_, err = f.proxy.RelayPermit(ctx, RelayPermitRequest{
		TransportID: "transport-1", StreamToken: relays.token(hlsClaims("transport-1", relayProxyID, relayNodeAURL, relayNodeA)),
	})
	if Status(err) != http.StatusForbidden || Reason(err) != ProxyRefusalWrongProxy {
		t.Fatalf("another proxy's token over the route: %v, want 403 wrong_proxy", err)
	}
	if got := f.rejected.Load(); got != 0 {
		t.Fatalf("a refused relay permit fired the proxy's own key rejection %d times", got)
	}
}

// A transcode node passes the forward token of a grant relay to resolve
// unread, and resolve reads the recipe from it as from the token a proxy
// with the shared secret mints: a progressive remux starts, and a lost HLS
// session rebuilds, on the node the grant names and on no other.
func TestResolveReadsAForwardTokenFromANode(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	store := noderecipe.NewStore(rdb, time.Hour)
	core := newResolveCore(t, twoNodes, store)

	remux := remuxClaims(nodeA, "/media/movie.mkv")
	if err := store.Put(t.Context(), remux.TranscodeTransportID, playback.RecipeCardFromClaims(&remux)); err != nil {
		t.Fatal(err)
	}
	hls := nativeCard("viewer", "viewer-plan")
	forward := func(claims streamtoken.Claims, secret string) string {
		t.Helper()
		token, err := MintForwardToken(secret, claims, ForwardTokenTTL)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}

	resolution, status, reason := core.resolve(nodeA, ResolvePurposeRemux, remux.TranscodeTransportID, forward(remux, resolveSecret))
	if status != http.StatusOK || resolution.Recipe.InputPath != "/media/movie.mkv" || resolution.PlaybackSessionID != remux.SessionID {
		t.Fatalf("remux resolve with a forward token = %d %s %+v", status, reason, resolution)
	}
	resolution, status, reason = core.resolve(nodeA, ResolvePurposeHLS, hls.TranscodeTransportID, forward(hls.ToClaims(), resolveSecret))
	if status != http.StatusOK || resolution.Recipe.TargetCodecVideo != hls.TargetCodecVideo {
		t.Fatalf("HLS resolve with a forward token = %d %s %+v", status, reason, resolution)
	}

	// Another node, and a forward token of another secret, resolve nothing.
	_, status, reason = core.resolve(nodeB, ResolvePurposeRemux, remux.TranscodeTransportID, forward(remux, resolveSecret))
	wantRefusal(t, status, reason, http.StatusForbidden, ResolveWrongRoute)
	_, status, reason = core.resolve(nodeA, ResolvePurposeRemux, remux.TranscodeTransportID, forward(remux, "another-secret"))
	wantRefusal(t, status, reason, http.StatusForbidden, ResolveInvalidToken)
}

// failed_nodes is the proxy's word alone. A store-backed transport moves off
// its node only when the core also finds that node down, and of the other
// nodes the proxy lists only those the core finds down are kept off the
// move's destination: a proxy cannot make the core restart a healthy
// transcode elsewhere, nor steer it away from healthy nodes.
func TestRelayPermitMovesOnlyOffANodeTheCoreFindsDown(t *testing.T) {
	f := newRelayFixture(t)
	ctx := t.Context()
	token := f.token(compatClaims("compat-1", relayProxyID, relayNodeAURL))
	f.recipes.put("compat-1", playback.RecipeCard{SessionID: "compat-1", TranscodeNodeURL: relayNodeAURL, RoutingExecutionNodeID: relayNodeA})
	f.recipes.mu.Lock()
	f.recipes.movedTo = relayNodeBURL
	f.recipes.mu.Unlock()

	answer, err := f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{
		TransportID: "compat-1", StreamToken: token, FailedNodes: []string{relayNodeAURL},
	})
	wantRelayRefusal(t, "a healthy node the proxy calls failed", answer, err, http.StatusConflict, ProxyRefusalNodeUnavailable)
	if got := f.recipes.moveRequests(); len(got) != 0 {
		t.Fatalf("moved a transport off a node the core reaches: %+v", got)
	}

	// Node A is down for the core too; the old node, which the proxy also
	// lists, is not, so the move is not told to avoid it.
	f.nodes.setDown(relayNodeAURL)
	moved, err := f.authority.RelayPermit(ctx, relayProxyID, RelayPermitRequest{
		TransportID: "compat-1", StreamToken: token, FailedNodes: []string{relayNodeOldURL, relayNodeAURL},
	})
	if err != nil {
		t.Fatal(err)
	}
	requests := f.recipes.moveRequests()
	if len(requests) != 1 || len(requests[0].FailedNodes) != 0 || moved.NodeURL != relayNodeBURL {
		t.Fatalf("move requests %+v, permit for %s; want one move off A that excludes no node the core reaches", requests, moved.NodeURL)
	}
}

// relayDenyLookup is an uncached deny marker store.
type relayDenyLookup struct {
	denied map[string]bool
	err    error
}

func (d relayDenyLookup) LookupMany(_ context.Context, ids []string) ([]string, error) {
	if d.err != nil {
		return nil, d.err
	}
	var out []string
	for _, id := range ids {
		if d.denied[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

// With an uncached deny lookup, a marker the cached store has not seen yet
// refuses the permit, and a marker store that cannot be read issues none: an
// error (503), never a permit on a guess.
func TestRelayPermitReadsDenyMarkersUncachedAndFailsClosed(t *testing.T) {
	f := newRelayFixture(t)
	ctx := t.Context()
	req := RelayPermitRequest{TransportID: "transport-1", StreamToken: f.token(hlsClaims("transport-1", relayProxyID, relayNodeAURL, relayNodeA))}
	authority := func(lookup DenyLookup) *RelayPermits {
		opts := f.authority.opts
		opts.DenyLookup = lookup
		return NewRelayPermits(opts)
	}
	answer, err := authority(relayDenyLookup{denied: map[string]bool{"play-transport-1": true}}).RelayPermit(ctx, relayProxyID, req)
	wantRelayRefusal(t, "a session the uncached lookup finds denied", answer, err, http.StatusGone, ProxyRefusalDenied)

	answer, err = authority(relayDenyLookup{err: errors.New("redis: connection refused")}).RelayPermit(ctx, relayProxyID, req)
	if _, refused := errors.AsType[*ProxyRouteError](err); answer != nil || err == nil || refused {
		t.Fatalf("unreadable deny markers: answer %+v, error %v; want a plain error (503)", answer, err)
	}
	if answer, err := authority(relayDenyLookup{}).RelayPermit(ctx, relayProxyID, req); err != nil || answer == nil {
		t.Fatalf("no marker: %v", err)
	}
}
