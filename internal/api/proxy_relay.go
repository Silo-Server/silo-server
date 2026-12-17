package api

import (
	"context"
	"errors"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderecipe"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// proxyRelayAuthority is the authority of POST self/proxy/relay-permits: the
// credential for a proxy's relay to a transcode node
// (nodecontrol.RelayPermits). It verifies the client's token with the token
// service, in both formats, re-checks a grant relay against the stores the
// authorize route decides from, follows a store-backed transport through the
// recipe store and the event bus as a database proxy does for itself, and
// reads a node's key and whether it accepts permits from the credential
// registry and the transcode pool. Without the registry or the pool this
// server can issue no permit, and the route answers 501.
func (d Dependencies) proxyRelayAuthority() nodecontrol.ProxyRelayAuthority {
	if d.NodeKeyRegistry == nil || d.TranscodePool == nil || d.Config == nil {
		return nil
	}
	secret := func() string {
		if cfg := d.CurrentConfig(); cfg != nil {
			return cfg.Auth.JWTSecret
		}
		return ""
	}
	nodes := relayNodeDirectory{
		keys:     d.NodeKeyRegistry.Keyring(nil),
		proxyKey: d.NodeKeyRegistry.ProxyKey,
		pooled:   d.TranscodePool.Nodes,
		health:   newRelayNodeHealth(nodeAnswersHealth),
	}
	if d.NodeRepo != nil {
		nodes.stored = d.NodeRepo.GetByID
	}
	opts := nodecontrol.RelayPermitsOptions{
		Tokens: streamtoken.NewHMAC(secret),
		Nodes:  nodes,
		Secret: secret,
	}
	// Never a nil pointer inside an interface.
	if d.StreamTokens != nil {
		opts.Tokens = d.StreamTokens
	}
	if deny := d.streamDeny(); deny != nil {
		opts.Deny = deny
		opts.DenyLookup = deny
	}
	if d.RedisClient != nil {
		recipes := noderecipe.NewStore(d.RedisClient, 0)
		opts.Recipes = recipes
		opts.Grants = noderecipe.NewProxyGrantStore(d.RedisClient, 0)
		if moves := noderecipe.NewMoveFollower(recipes, relayMovePublisher(d), "nodecontrol"); moves != nil {
			moves.SetTimings(nodecontrol.RelayMoveWait, 0, 0)
			opts.Moves = moves
		}
		if d.DB != nil {
			opts.Proofs = relayProofChecker{proofs: proxyauth.NewRelayProofs(secret), logins: auth.NewSessionRepository(d.DB)}
		}
	}
	return nodecontrol.NewRelayPermits(opts)
}

// relayMovePublisher is the event bus a move request is published on, or the
// nil interface without one.
func relayMovePublisher(d Dependencies) noderecipe.MovePublisher {
	if d.EventBus == nil {
		return nil
	}
	return d.EventBus
}

// relayNodeDirectory answers relay-permits about transcode nodes from what
// this server already holds in memory: the key the credential registry
// signs a node's requests with, and the capability report in the transcode
// pool.
type relayNodeDirectory struct {
	// keys is the registry's keyring: a transcode target gets only the key
	// of the transcode node registered at the URL.
	keys     nodeauth.Keyring
	proxyKey func(proxyID int) (string, error)
	// pooled lists the transcode pool's nodes with their capability reports.
	pooled func() []*nodepool.Node
	// stored reads a node's row when the pool does not list it (a disabled
	// node still runs the transports it had). Nil reads none.
	stored func(ctx context.Context, id int) (*nodepool.Node, error)
	// health checks a node the pool still calls healthy; nil checks none.
	health *relayNodeHealth
}

// Unreachable implements nodecontrol.RelayNodes: the pool's last health
// check marked the node unhealthy, or this server's own check of it now
// (relayNodeHealth) gets no healthy answer.
func (n relayNodeDirectory) Unreachable(ctx context.Context, nodeURL string) bool {
	if n.pooled != nil {
		for _, node := range n.pooled() {
			if node != nil && noderecipe.SameNode(node.URL, nodeURL) && !node.Healthy {
				return true
			}
		}
	}
	return n.health != nil && !n.health.answers(ctx, nodeURL)
}

// Bounds of the core's own check of a node a proxy reports it could not
// reach: one check at a time per node, short enough to leave a move its
// wait inside the proxy's ten-second call, and its answer reused for a few
// seconds, so a proxy repeating the report cannot make the core probe a
// node in a loop.
const (
	relayHealthTimeout = 2 * time.Second
	relayHealthReuse   = 5 * time.Second
)

// relayNodeHealth is the core's own health check of a node a proxy reports
// it could not reach, coalesced and cached per node.
type relayNodeHealth struct {
	check  func(ctx context.Context, nodeURL string) bool
	now    func() time.Time
	flight singleflight.Group

	mu      sync.Mutex
	checked map[string]relayHealthAnswer
}

type relayHealthAnswer struct {
	answers bool
	at      time.Time
}

func newRelayNodeHealth(check func(ctx context.Context, nodeURL string) bool) *relayNodeHealth {
	return &relayNodeHealth{check: check, now: time.Now, checked: map[string]relayHealthAnswer{}}
}

// nodeAnswersHealth reports whether the node at nodeURL answers its health
// route as healthy, as the health sweep asks it.
func nodeAnswersHealth(ctx context.Context, nodeURL string) bool {
	return nodepool.CheckNodeReport(ctx, &nodepool.Node{URL: nodeURL}).Healthy
}

// answers reports whether the node at nodeURL answered a health check made
// within relayHealthReuse, checking it now when none was.
func (h *relayNodeHealth) answers(ctx context.Context, nodeURL string) bool {
	key := nodepool.NormalizeNodeURL(nodeURL)
	now := h.now()
	h.mu.Lock()
	for node, answer := range h.checked {
		if now.Sub(answer.at) >= relayHealthReuse {
			delete(h.checked, node)
		}
	}
	answer, ok := h.checked[key]
	h.mu.Unlock()
	if ok {
		return answer.answers
	}
	result := h.flight.DoChan(key, func() (any, error) {
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), relayHealthTimeout)
		defer cancel()
		answers := h.check(checkCtx, nodeURL)
		h.mu.Lock()
		h.checked[key] = relayHealthAnswer{answers: answers, at: h.now()}
		h.mu.Unlock()
		return answers, nil
	})
	select {
	case done := <-result:
		answers, _ := done.Val.(bool)
		return answers
	case <-ctx.Done():
		// Undecided: the node is not taken for down on the proxy's word.
		return true
	}
}

var _ nodecontrol.RelayNodes = relayNodeDirectory{}

// TranscodeNodeAt implements nodecontrol.RelayNodes. The node's id is the
// one its key names, which is its stream_nodes row id: the core seals a key
// only onto the row it names, and the node checks a permit against the same
// id.
func (n relayNodeDirectory) TranscodeNodeAt(ctx context.Context, nodeURL string) (nodecontrol.RelayNode, bool) {
	if n.keys == nil {
		return nodecontrol.RelayNode{}, false
	}
	key, err := n.keys.KeyFor(nodeauth.TargetTranscode, nodeURL)
	if err != nil || key == "" {
		return nodecontrol.RelayNode{}, false
	}
	id, err := nodepool.ParseNodeKey(key)
	if err != nil || id <= 0 {
		return nodecontrol.RelayNode{}, false
	}
	return nodecontrol.RelayNode{ID: id, Key: key, Permits: n.acceptsPermits(ctx, id)}, true
}

// acceptsPermits reports whether node id advertises relay_permit_v1 in the
// capability report this server holds for it.
func (n relayNodeDirectory) acceptsPermits(ctx context.Context, id int) bool {
	if n.pooled != nil {
		for _, node := range n.pooled() {
			if node != nil && node.ID == id {
				return playback.NodeAdvertisesTransportFeature(node, playback.TransportFeatureRelayPermitV1)
			}
		}
	}
	if n.stored == nil {
		return false
	}
	node, err := n.stored(ctx, id)
	return err == nil && node != nil && node.Type == nodepool.NodeTypeTranscode &&
		playback.NodeAdvertisesTransportFeature(node, playback.TransportFeatureRelayPermitV1)
}

// ProxyKey implements nodecontrol.RelayNodes.
func (n relayNodeDirectory) ProxyKey(proxyID int) (string, error) {
	if n.proxyKey == nil {
		return "", nodepool.ErrNoNodeKey
	}
	return n.proxyKey(proxyID)
}

// relayProofChecker checks the relay proofs the authorize route mints and
// the logins they were minted for, from the same secret and the same login
// sessions.
type relayProofChecker struct {
	proofs *proxyauth.RelayProofs
	logins proxyauth.LoginSessions
}

var _ nodecontrol.RelayProofs = relayProofChecker{}

// VerifyRelayProof implements nodecontrol.RelayProofs.
func (c relayProofChecker) VerifyRelayProof(proof string, proxyID int, playbackSessionID string) (nodecontrol.RelayGrant, error) {
	claims, err := c.proofs.Verify(proof, proxyID, playbackSessionID)
	if errors.Is(err, proxyauth.ErrRelayProofScope) {
		return nodecontrol.RelayGrant{}, nodecontrol.ErrRelayProofScope
	}
	if err != nil {
		return nodecontrol.RelayGrant{}, err //nolint:wrapcheck // Answered as invalid_token.
	}
	return nodecontrol.RelayGrant{TransportID: claims.TransportID, UserID: claims.UserID, LoginSessionID: claims.LoginSessionID}, nil
}

// LoginActive implements nodecontrol.RelayProofs.
func (c relayProofChecker) LoginActive(ctx context.Context, userID int, loginSessionID string) (bool, error) {
	_, active, err := c.logins.ActiveSession(ctx, loginSessionID, userID)
	return active, err //nolint:wrapcheck // Answered as 503.
}
