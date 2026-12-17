package nodecontrol

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/downloadprepare"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/logthrottle"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// RelayNode is a transcode node as relay-permits needs it.
type RelayNode struct {
	// ID is the node's stream_nodes row id, which is the id its key names:
	// the node checks a permit's nid against it.
	ID int
	// Key is the node's own key. It never leaves the core: a permit's signing
	// key is derived from it.
	Key string
	// Permits reports whether the node advertises relay_permit_v1. A node
	// that does not answers the scheme with 401.
	Permits bool
}

// RelayNodes is the core's view of the node pool for relay-permits.
type RelayNodes interface {
	// TranscodeNodeAt returns the transcode node registered at nodeURL, with
	// its key. ok is false when no transcode node is registered there or it
	// has no usable key.
	TranscodeNodeAt(ctx context.Context, nodeURL string) (node RelayNode, ok bool)
	// ProxyKey returns proxy proxyID's own node key, the key a permit's
	// signing key is wrapped under.
	ProxyKey(proxyID int) (string, error)
	// Unreachable reports whether the core itself finds the node at nodeURL
	// down: its last health check marked it unhealthy, or a check made now
	// gets no healthy answer. A proxy's report that it could not reach a node
	// moves a transport only when this agrees.
	Unreachable(ctx context.Context, nodeURL string) bool
}

// DenyLookup reads playback deny markers uncached and keeps a read failure
// as an error, never as "not denied" (*playback.StreamDeny). It answers which
// of ids are denied.
type DenyLookup interface {
	LookupMany(ctx context.Context, ids []string) ([]string, error)
}

// RelayGrant is what a relay proof states about the grant it was minted for.
type RelayGrant struct {
	TransportID    string
	UserID         int
	LoginSessionID string
}

// ErrRelayProofScope is a relay proof that verifies but was issued to
// another proxy or for another playback session.
var ErrRelayProofScope = errors.New("relay proof was issued for another proxy or playback session")

// RelayProofs checks the proof a proxy presents for a grant relay
// (ProxyAuthorizeResponse.RelayProof) and the login it was minted for.
type RelayProofs interface {
	// VerifyRelayProof checks proof and that it was issued to proxyID for
	// playbackSessionID. A proof for another proxy or session is
	// ErrRelayProofScope; any other error is a proof that does not verify.
	VerifyRelayProof(proof string, proxyID int, playbackSessionID string) (RelayGrant, error)
	// LoginActive reports whether the login session is neither revoked nor
	// expired. An error is a store that could not be read.
	LoginActive(ctx context.Context, userID int, loginSessionID string) (bool, error)
}

// RelayMoves follows a store-backed transport off a node that does not
// answer. *noderecipe.MoveFollower implements it.
type RelayMoves interface {
	Follow(ctx context.Context, transportID, tokenNode, deadNode string, failedNodes []string) (string, bool)
}

// RelayPermitsOptions are what RelayPermits issues from. Tokens and Nodes
// are required.
type RelayPermitsOptions struct {
	// Tokens verifies the stream and download tokens this core minted, in
	// both formats (*auth.StreamTokens).
	Tokens streamtoken.Verifier
	// Proofs checks relay proofs; nil refuses every grant relay.
	Proofs RelayProofs
	// Grants is the proxy grant store, keyed by playback session: the
	// authoritative recipe of a grant relay. Nil refuses every grant relay.
	Grants RecipeSource
	// Recipes is the transport recipe store, whose record names the node a
	// store-backed transport runs on now. Nil relays where the token says.
	Recipes RecipeSource
	// Deny is the playback deny marker store; nil denies nothing. It is
	// used only without DenyLookup.
	Deny DenySource
	// DenyLookup reads the deny markers uncached and fails closed: a permit
	// is never issued on a marker store that could not be read. The core
	// sets it; Deny is the fallback of a server without it.
	DenyLookup DenyLookup
	Nodes      RelayNodes
	// Moves follows a store-backed transport off a failed node; nil refuses
	// a transport whose node the proxy could not reach.
	Moves RelayMoves
	// Secret returns the stream secret forward tokens are derived from.
	Secret func() string
}

// RelayMoveWait is how long relay-permits waits for a store-backed transport
// to move off a node the proxy could not reach. It is shorter than a
// database proxy's own wait (noderecipe.MoveWait) because the proxy's call
// to the core is itself capped at ten seconds.
const RelayMoveWait = 7 * time.Second

// RelayPermits is the core's authority of POST self/proxy/relay-permits. It
// never trusts an id or a node URL the proxy sends: the client's own token,
// or the core's own proof of an authorized grant, says what the proxy may
// relay, and the core's records say from which node. It hands out no node
// key, to no proxy, under any condition: a node that does not accept permits
// is refused.
type RelayPermits struct {
	opts     RelayPermitsOptions
	warnings *logthrottle.Throttle[int]
}

var _ ProxyRelayAuthority = (*RelayPermits)(nil)

// NewRelayPermits returns the authority.
func NewRelayPermits(opts RelayPermitsOptions) *RelayPermits {
	return &RelayPermits{opts: opts, warnings: logthrottle.New[int](reportWarnInterval)}
}

// relayTarget is what a verified request may relay and where the core's
// records say it is.
type relayTarget struct {
	transport, artifact string
	ops                 []string
	// nodeURL is the node the token, the grant or the stored record names,
	// and executionNodeID the stream_nodes row the route is bound to, 0 when
	// the record names none.
	nodeURL         string
	executionNodeID int
	// tokenNode is the node the token or grant names, before any move.
	tokenNode string
	// storeBacked is an HLS transport rebuilt from the recipe store, which
	// can move.
	storeBacked bool
	// forward is the reconstruction descriptor of a grant relay.
	forward *streamtoken.Claims
}

// checkDenied refuses a transport or playback session that carries a deny
// marker with errRelayDenied. With DenyLookup it reads the markers uncached
// and an unreadable store is an error (503), never a permit; without it the
// DenySource answers.
func (a *RelayPermits) checkDenied(ctx context.Context, transportID, playbackSessionID string) error {
	if a.opts.DenyLookup == nil {
		if transportDenied(ctx, a.opts.Deny, transportID, playbackSessionID) {
			return errRelayDenied
		}
		return nil
	}
	ids := []string{transportID}
	if playbackSessionID != "" && playbackSessionID != transportID {
		ids = append(ids, playbackSessionID)
	}
	denied, err := a.opts.DenyLookup.LookupMany(ctx, ids)
	if err != nil {
		return fmt.Errorf("relay-permits: read deny markers: %w", err)
	}
	if len(denied) > 0 {
		return errRelayDenied
	}
	return nil
}

func relayRefusal(status int, reason string) *ProxyRouteError {
	return &ProxyRouteError{Status: status, Reason: reason}
}

var (
	errRelayInvalidToken    = relayRefusal(http.StatusForbidden, ProxyRefusalInvalidToken)
	errRelayWrongProxy      = relayRefusal(http.StatusForbidden, ProxyRefusalWrongProxy)
	errRelayDenied          = relayRefusal(http.StatusGone, ProxyRefusalDenied)
	errRelayNotFound        = relayRefusal(http.StatusNotFound, ProxyRefusalNotFound)
	errRelayNodeUnavailable = relayRefusal(http.StatusConflict, ProxyRefusalNodeUnavailable)
)

// The operations of a permit, by what it is for. A permit never covers more
// than the routes its transport is served from.
var (
	relayOpsHLS      = []string{nodeauth.RelayOpManifest, nodeauth.RelayOpSegment, nodeauth.RelayOpSegmentAck}
	relayOpsRemux    = []string{nodeauth.RelayOpRemux}
	relayOpsArtifact = []string{nodeauth.RelayOpArtifact}
)

// RelayPermit implements ProxyRelayAuthority.
//
// The authority of the request is, in this order: for an artifact, the
// client's download token; for a transport, the relay proof of an authorized
// grant when one is sent, else the client's stream token. Refusals:
//
//   - 403 invalid_token: the token or proof does not verify, has expired, is
//     of the wrong kind, does not describe the transport or artifact named,
//     or its login has been revoked;
//   - 403 wrong_proxy: it is bound to another proxy, or to none;
//   - 410 denied: the playback session or transport carries a deny marker;
//   - 404 not_found: the grant is gone, or a replan gave it another
//     transport;
//   - 409 node_unavailable: no keyed transcode node that advertises
//     relay_permit_v1 runs the transport or holds the artifact, the node is
//     one the proxy could not reach and the transport cannot move, the core
//     itself still reaches that node (RelayNodes.Unreachable), or the
//     transport did not move in time.
//
// A store that cannot be read is an error, which the route answers 503.
func (a *RelayPermits) RelayPermit(ctx context.Context, proxyID int, req RelayPermitRequest) (*RelayPermitResponse, error) {
	if a == nil || a.opts.Tokens == nil || a.opts.Nodes == nil {
		return nil, errors.New("relay-permits: authority not configured")
	}
	if proxyID <= 0 {
		return nil, errRelayWrongProxy
	}
	var (
		target relayTarget
		err    error
	)
	switch {
	case req.ArtifactID != "":
		target, err = a.artifactTarget(proxyID, req)
	case req.RelayProof != "":
		target, err = a.grantTarget(ctx, proxyID, req)
	default:
		target, err = a.tokenTarget(ctx, proxyID, req)
	}
	if err != nil {
		return nil, err
	}
	node, err := a.executor(ctx, req, &target)
	if err != nil {
		return nil, err
	}
	return a.issue(proxyID, target, node)
}

// artifactTarget checks the client's download token for a prepared download
// artifact. The origin node is the one the token names; nothing moves an
// artifact.
func (a *RelayPermits) artifactTarget(proxyID int, req RelayPermitRequest) (relayTarget, error) {
	claims, err := a.opts.Tokens.Verify(req.StreamToken)
	if err != nil || claims == nil {
		return relayTarget{}, errRelayInvalidToken
	}
	switch claims.PlayMethod {
	case streamtoken.PlayMethodDownload, streamtoken.PlayMethodToneMapDownload:
	default:
		return relayTarget{}, errRelayInvalidToken
	}
	if downloadTokenProxy(claims) != proxyID {
		return relayTarget{}, errRelayWrongProxy
	}
	if claims.DownloadArtifactID != req.ArtifactID || !downloadprepare.ValidArtifactID(claims.DownloadArtifactID) || claims.TranscodeNode == "" {
		return relayTarget{}, errRelayInvalidToken
	}
	return relayTarget{
		artifact: claims.DownloadArtifactID, ops: relayOpsArtifact,
		nodeURL: claims.TranscodeNode, tokenNode: claims.TranscodeNode,
	}, nil
}

// tokenTarget checks the client's stream token for a transport: it verifies,
// names this proxy as its egress, describes the transport, and its session
// is not denied.
func (a *RelayPermits) tokenTarget(ctx context.Context, proxyID int, req RelayPermitRequest) (relayTarget, error) {
	claims, err := a.opts.Tokens.Verify(req.StreamToken)
	if err != nil || claims == nil {
		return relayTarget{}, errRelayInvalidToken
	}
	switch claims.PlayMethod {
	case streamtoken.PlayMethodDownload, streamtoken.PlayMethodToneMapDownload,
		streamtoken.PlayMethodBandwidthProbe, streamtoken.PlayMethodConnectionReceipt:
		return relayTarget{}, errRelayInvalidToken
	}
	if downloadTokenProxy(claims) != proxyID {
		return relayTarget{}, errRelayWrongProxy
	}
	transport := claims.TranscodeTransportID
	if transport == "" {
		transport = claims.SessionID
	}
	if transport == "" || transport != req.TransportID || claims.TranscodeNode == "" ||
		(req.PlaybackSessionID != "" && req.PlaybackSessionID != claims.SessionID) {
		return relayTarget{}, errRelayInvalidToken
	}
	if err := a.checkDenied(ctx, transport, claims.SessionID); err != nil {
		return relayTarget{}, err
	}
	target := relayTarget{
		transport: transport, nodeURL: claims.TranscodeNode, tokenNode: claims.TranscodeNode,
		executionNodeID: claims.RoutingExecutionNodeID,
	}
	if !target.classify(playback.RecipeCardFromClaims(claims), claims.PlayMethod) {
		return relayTarget{}, errRelayInvalidToken
	}
	return target, nil
}

// grantTarget checks a grant relay. The proof says only that the core
// authorized this proxy for the session when it minted it, so the deny
// markers, the login and the grant itself are read again: a proof outlives
// none of them.
func (a *RelayPermits) grantTarget(ctx context.Context, proxyID int, req RelayPermitRequest) (relayTarget, error) {
	if a.opts.Proofs == nil || a.opts.Grants == nil || req.PlaybackSessionID == "" {
		return relayTarget{}, errRelayInvalidToken
	}
	grant, err := a.opts.Proofs.VerifyRelayProof(req.RelayProof, proxyID, req.PlaybackSessionID)
	switch {
	case errors.Is(err, ErrRelayProofScope):
		return relayTarget{}, errRelayWrongProxy
	case err != nil, grant.TransportID != req.TransportID:
		return relayTarget{}, errRelayInvalidToken
	}
	if err := a.checkDenied(ctx, req.TransportID, req.PlaybackSessionID); err != nil {
		return relayTarget{}, err
	}
	active, err := a.opts.Proofs.LoginActive(ctx, grant.UserID, grant.LoginSessionID)
	if err != nil {
		return relayTarget{}, fmt.Errorf("relay-permits: check the login session: %w", err)
	}
	if !active {
		return relayTarget{}, errRelayInvalidToken
	}
	card, ok, err := a.opts.Grants.Lookup(ctx, req.PlaybackSessionID)
	if err != nil {
		return relayTarget{}, fmt.Errorf("relay-permits: read the grant: %w", err)
	}
	if !ok || card == nil {
		return relayTarget{}, errRelayNotFound
	}
	if card.UserID != grant.UserID {
		return relayTarget{}, errRelayInvalidToken
	}
	if card.RoutingEgress != string(noderouting.EgressProxy) || card.RoutingEgressNodeID != proxyID {
		return relayTarget{}, errRelayWrongProxy
	}
	transport := card.TranscodeTransportID
	if transport == "" {
		transport = card.SessionID
	}
	if transport != req.TransportID {
		// A replan gave the session another transport since the proof.
		return relayTarget{}, errRelayNotFound
	}
	if err := a.checkDenied(ctx, transport, card.SessionID); err != nil {
		return relayTarget{}, err
	}
	if card.TranscodeNodeURL == "" {
		return relayTarget{}, errRelayNodeUnavailable
	}
	claims := card.ToClaims()
	target := relayTarget{
		transport: transport, nodeURL: card.TranscodeNodeURL, tokenNode: card.TranscodeNodeURL,
		executionNodeID: card.RoutingExecutionNodeID, forward: &claims,
	}
	if !target.classify(*card, claims.PlayMethod) {
		return relayTarget{}, errRelayInvalidToken
	}
	return target, nil
}

// classify sets the operations and whether the transport is store-backed
// from its recipe: an HLS transcode is served from the manifest and segment
// routes, a progressive remux or theme conversion from the remux route. It
// reports false for a recipe a transcode node serves from neither, by the
// rules resolve applies (recipeServesTransport, transcodeNodeRemuxPlayMethod).
func (t *relayTarget) classify(card playback.RecipeCard, tokenMethod string) bool {
	switch {
	case card.IsTranscodeRecipe() || card.PlayMethod == playback.PlayAudiobookHLSV1:
		t.ops = relayOpsHLS
		// The rule a proxy that reads the store applies
		// (transcodeRecipeInStore in internal/proxy).
		t.storeBacked = card.SegmentDuration <= 0 || card.TargetCodecVideo == ""
	case transcodeNodeRemuxPlayMethod(tokenMethod):
		t.ops = relayOpsRemux
	default:
		return false
	}
	return true
}

// moveOffFailedNode moves a store-backed transport off its current node,
// which the proxy reported it could not reach, when the core also finds that
// node down; see executor. On success target names the new node.
func (a *RelayPermits) moveOffFailedNode(ctx context.Context, failed []string, target *relayTarget) error {
	if !target.storeBacked || a.opts.Moves == nil {
		return errRelayNodeUnavailable
	}
	dead := target.nodeURL
	if !a.opts.Nodes.Unreachable(ctx, dead) {
		if a.warnings.Allow(-1) {
			slog.InfoContext(ctx, "relay permit: not moving a transport off a node the core still reaches; a proxy reported it could not",
				"component", "nodecontrol", "node", logredact.SanitizeURL(dead))
		}
		return errRelayNodeUnavailable
	}
	others := a.confirmedDown(ctx, slices.DeleteFunc(slices.Clone(failed), func(node string) bool {
		return nodepool.NormalizeNodeURL(node) == nodepool.NormalizeNodeURL(dead)
	}))
	next, ok := a.opts.Moves.Follow(ctx, target.transport, target.tokenNode, dead, others)
	if !ok || nodeFailed(failed, next) {
		return errRelayNodeUnavailable
	}
	// The record was rewritten for the new node; its row id is the one the
	// node's key names, checked by executor's lookup alone.
	target.nodeURL, target.executionNodeID = next, 0
	return nil
}

// executor finds the node target runs on and checks the core can issue a
// permit for it. A store-backed transport runs where its record says; when
// that is a node the proxy could not reach, it is moved first.
//
// failed_nodes is the proxy's word only, and a move restarts the transcode
// elsewhere, so it moves nothing by itself: only the transport's current
// node counts, and only when the core also finds it down
// (RelayNodes.Unreachable). Of the other nodes listed, only those the core
// also finds down are kept off the move's destination, so a proxy cannot
// steer a move away from healthy nodes either. A node only the proxy cannot
// reach (a partition between the two) is not moved off; the relay fails and
// the client plans again.
func (a *RelayPermits) executor(ctx context.Context, req RelayPermitRequest, target *relayTarget) (RelayNode, error) {
	if err := a.followRecord(ctx, target); err != nil {
		return RelayNode{}, err
	}
	if nodeFailed(req.FailedNodes, target.nodeURL) {
		if err := a.moveOffFailedNode(ctx, req.FailedNodes, target); err != nil {
			return RelayNode{}, err
		}
	}
	node, ok := a.opts.Nodes.TranscodeNodeAt(ctx, target.nodeURL)
	if !ok || node.ID <= 0 || node.Key == "" {
		return RelayNode{}, errRelayNodeUnavailable
	}
	if target.executionNodeID > 0 && target.executionNodeID != node.ID {
		// The route is bound to another row than the one registered at the
		// URL: never sign for a node the planner did not choose.
		return RelayNode{}, errRelayNodeUnavailable
	}
	if !node.Permits {
		if a.warnings.Allow(node.ID) {
			slog.WarnContext(ctx, "relay permit refused: the transcode node does not advertise relay_permit_v1; upgrade it before a key-only proxy relays from it",
				"component", "nodecontrol", "node_id", node.ID, "node", logredact.SanitizeURL(target.nodeURL))
		}
		return RelayNode{}, errRelayNodeUnavailable
	}
	return node, nil
}

// followRecord points a store-backed target at the node its record in the
// recipe store names, which a move rewrites while the client keeps the token
// minted for the node the transport left. A transport without a record stays
// on its token's node.
func (a *RelayPermits) followRecord(ctx context.Context, target *relayTarget) error {
	if !target.storeBacked {
		return nil
	}
	stored, err := storedTransportRecipe(ctx, a.opts.Recipes, target.transport)
	if err != nil {
		return fmt.Errorf("relay-permits: read the recipe store: %w", err)
	}
	if stored == nil || stored.TranscodeNodeURL == "" {
		return nil
	}
	if err := a.checkDenied(ctx, target.transport, stored.SessionID); err != nil {
		return err
	}
	target.nodeURL, target.executionNodeID = stored.TranscodeNodeURL, stored.RoutingExecutionNodeID
	return nil
}

// confirmedDown is the nodes of failed the core also finds down, checked at
// once.
func (a *RelayPermits) confirmedDown(ctx context.Context, failed []string) []string {
	down := make([]bool, len(failed))
	var wg sync.WaitGroup
	for i, node := range failed {
		wg.Go(func() { down[i] = a.opts.Nodes.Unreachable(ctx, node) })
	}
	wg.Wait()
	confirmed := failed[:0]
	for i, node := range failed {
		if down[i] {
			confirmed = append(confirmed, node)
		}
	}
	return confirmed
}

func nodeFailed(failed []string, nodeURL string) bool {
	normalized := nodepool.NormalizeNodeURL(nodeURL)
	return slices.ContainsFunc(failed, func(node string) bool {
		return nodepool.NormalizeNodeURL(node) == normalized
	})
}

// issue mints the permit for target on node, wraps its signing key for the
// proxy and, for a grant relay, mints the forward token.
func (a *RelayPermits) issue(proxyID int, target relayTarget, node RelayNode) (*RelayPermitResponse, error) {
	now := time.Now()
	permit := nodeauth.RelayPermit{
		ProxyID: proxyID, NodeID: node.ID,
		Transport: target.transport, Artifact: target.artifact,
		Ops: target.ops, Exp: nodeauth.RelayPermitExpiry(now),
	}
	encoded, signingKey, err := nodeauth.MintRelayPermit(node.Key, permit)
	if errors.Is(err, nodeauth.ErrRelayPermit) {
		// An id a permit cannot name: the node's relay routes do not serve it.
		return nil, errRelayNodeUnavailable
	}
	if err != nil {
		return nil, fmt.Errorf("relay-permits: mint: %w", err)
	}
	proxyKey, err := a.opts.Nodes.ProxyKey(proxyID)
	if err != nil {
		return nil, fmt.Errorf("relay-permits: the calling proxy's key: %w", err)
	}
	wrapped, err := nodeauth.WrapRelayKey(proxyKey, encoded, signingKey)
	if err != nil {
		return nil, fmt.Errorf("relay-permits: wrap: %w", err)
	}
	answer := &RelayPermitResponse{
		NodeID: node.ID, NodeURL: target.nodeURL,
		Permit: encoded, WrappedKey: wrapped,
		ExpiresAt:   permit.Exp,
		ValidMillis: int(time.Unix(permit.Exp, 0).Sub(now) / time.Millisecond),
	}
	if target.forward != nil {
		secret := ""
		if a.opts.Secret != nil {
			secret = a.opts.Secret()
		}
		token, err := MintForwardToken(secret, *target.forward, ForwardTokenTTL)
		if err != nil {
			return nil, fmt.Errorf("relay-permits: forward token: %w", err)
		}
		answer.ForwardToken = token
	}
	return answer, nil
}
