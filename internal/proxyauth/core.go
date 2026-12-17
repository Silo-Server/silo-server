package proxyauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// DefaultGrantCacheMillis is how long a proxy may reuse an allowed decision
// when nothing configures it: two seconds. 0 means strict (ask per request).
// It is the proxy's own default (nodecontrol.ProxyConfig.GrantCacheMS), so
// the core's answer and the proxy's cap never disagree by accident.
const DefaultGrantCacheMillis = nodecontrol.DefaultGrantCacheMillis

// Core is the core's authority of POST self/proxy/authorize
// (nodecontrol.ProxyGrantAuthority). It decides with Decide over the same
// stores a database-mode proxy reads, then holds the grant to the proxy that
// asked, and answers what the proxy needs to serve and cache it.
type Core struct {
	Authority Authority
	// CacheMillis is grant_cache_ms: how long a proxy may reuse an allowed
	// decision. Nil is DefaultGrantCacheMillis; 0 or less is strict.
	CacheMillis func() int
	// RelayProofs mints the proof a proxy presents for a grant relay to a
	// transcode node (WP11). Nil sends none.
	RelayProofs *RelayProofs
	// DeliveryProof mints the core's proof that the playback session was
	// assigned to proxyID, valid until expires, for the proxy's delivery
	// reports. Nil sends none.
	DeliveryProof func(proxyID int, playbackSessionID string, expires time.Time) (string, error)
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

var _ nodecontrol.ProxyGrantAuthority = (*Core)(nil)

// AuthorizeProxyGrant implements nodecontrol.ProxyGrantAuthority. A viewer
// refusal is an answer with Allow false; an error is the core failing to
// decide, which the route answers 503.
func (c *Core) AuthorizeProxyGrant(ctx context.Context, proxyID int, req nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
	decision, refusal := Decide(ctx, c.Authority, Request{PlaybackSessionID: req.PlaybackSessionID, AccessToken: req.AccessToken})
	if refusal == nil {
		refusal = BoundToProxy(decision.Card, proxyID)
	}
	if refusal != nil {
		return &nodecontrol.ProxyAuthorizeResponse{Refusal: &nodecontrol.ProxyGrantRefusal{
			Status: refusal.Status, Code: refusal.Code, Message: refusal.Message, RetryAfter: refusal.RetryAfter,
		}}, nil
	}
	now := c.now()
	digest, err := GrantDigest(decision.Card)
	if err != nil {
		return nil, err
	}
	answer := &nodecontrol.ProxyAuthorizeResponse{
		Allow:          true,
		Grant:          decision.Card,
		UserID:         decision.UserID,
		LoginSessionID: decision.LoginSessionID,
		CacheMillis:    c.cacheMillis(now, decision.TokenExpiresAt),
		Digest:         digest,
	}
	if !decision.TokenExpiresAt.IsZero() {
		answer.ExpiresAt = decision.TokenExpiresAt.Unix()
	}
	proofExpires := decision.TokenExpiresAt
	if proofExpires.IsZero() {
		proofExpires = now.Add(DefaultRelayProofTTL)
	}
	if c.RelayProofs != nil {
		proof, err := c.RelayProofs.Mint(RelayProofClaims{
			ProxyID: proxyID, PlaybackSessionID: req.PlaybackSessionID, TransportID: TransportID(decision.Card),
			UserID: decision.UserID, LoginSessionID: decision.LoginSessionID, ExpiresAt: proofExpires.Unix(),
		})
		if err != nil {
			return nil, fmt.Errorf("mint relay proof: %w", err)
		}
		answer.RelayProof = proof
	}
	if c.DeliveryProof != nil {
		proof, err := c.DeliveryProof(proxyID, req.PlaybackSessionID, now.Add(DeliveryProofTTL))
		if err != nil {
			return nil, fmt.Errorf("mint delivery proof: %w", err)
		}
		answer.DeliveryProof = proof
	}
	return answer, nil
}

// DeliveryProofTTL is the lifetime of the delivery proof an authorize answer
// carries: the playback session's (playback.MaxTokenTTL), the lifetime a
// token-route proof has through its stream token, and never the access
// token's. A direct play is one request that runs on past the access token's
// expiry, and the proxy keeps reporting its deliveries with the proof it had
// when the request started. The cost is the bound on a proxy the session has
// left: its delivery records still keep that session from the idle sweep for
// up to this long after its last authorization of it
// (docs/architecture/proxy-nodes.md, Delivery proofs).
const DeliveryProofTTL = playback.MaxTokenTTL

func (c *Core) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// cacheMillis is grant_cache_ms, cut to the access token's remaining
// lifetime as the core's clock judges it, so a proxy whose clock is behind
// never reuses a decision past the token's expiry.
func (c *Core) cacheMillis(now, tokenExpires time.Time) int {
	ms := DefaultGrantCacheMillis
	if c.CacheMillis != nil {
		ms = c.CacheMillis()
	}
	if ms <= 0 {
		return 0
	}
	if !tokenExpires.IsZero() {
		remaining := tokenExpires.Sub(now).Milliseconds()
		if remaining <= 0 {
			return 0
		}
		if remaining < int64(ms) {
			ms = int(remaining)
		}
	}
	return ms
}

// BoundToProxy refuses a grant whose committed route does not egress
// through proxy proxyID. The proxy checks its own egress again, but the core
// does not hand one proxy the recipe (and its source path) of a session
// planned through another. Unlike the proxy's own check, a grant that names
// no route at all is refused too: every grant a proxy may serve was written
// for a route through it.
//
// The statuses are the proxy's: 409 playback_route_unbound asks the client
// for a new playback plan, 503 routing_policy_unsatisfied is a request that
// reached the wrong origin.
func BoundToProxy(card *playback.RecipeCard, proxyID int) *Refusal {
	if card == nil {
		return refuse(http.StatusNotFound, CodeNotFound, "Playback session not found")
	}
	workload := strings.TrimSpace(card.RoutingWorkload)
	execution := strings.TrimSpace(card.RoutingExecution)
	egress := strings.TrimSpace(card.RoutingEgress)
	if workload == "" || execution == "" || egress == "" || card.RoutingEgressNodeID < 0 {
		return refuse(http.StatusConflict, CodeRouteUnbound, "Request a new playback plan before serving media")
	}
	if egress != string(noderouting.EgressProxy) {
		return refuse(http.StatusServiceUnavailable, CodeRoutingUnsatisfied, "The media request does not match the route bound by the playback plan")
	}
	if card.RoutingEgressNodeID == 0 {
		return refuse(http.StatusConflict, CodeRouteUnbound, "Request a new playback plan before serving media")
	}
	if proxyID <= 0 || card.RoutingEgressNodeID != proxyID {
		return refuse(http.StatusServiceUnavailable, CodeRoutingUnsatisfied, "The media request does not match the route bound by the playback plan")
	}
	return nil
}

// GrantDigest identifies one version of a grant: base64url of the first 128
// bits of SHA-256 over the card's JSON. A replan that rewrites the grant
// changes it, so a proxy's revocation sync (WP8) can tell a cached grant the
// core has since replaced from the current one. Both sides compute it from
// a decoded card, never from the stored bytes.
func GrantDigest(card *playback.RecipeCard) (string, error) {
	if card == nil {
		return "", errors.New("grant digest: no card")
	}
	data, err := json.Marshal(card)
	if err != nil {
		return "", fmt.Errorf("grant digest: %w", err)
	}
	sum := sha256.Sum256(data)
	return base64.RawURLEncoding.EncodeToString(sum[:16]), nil
}
