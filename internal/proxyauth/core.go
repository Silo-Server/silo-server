package proxyauth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// Core is the core's authority of POST self/proxy/authorize
// (nodecontrol.ProxyGrantAuthority). It decides with Decide, then holds the
// grant to the proxy that asked, and answers what the proxy needs to serve
// and cache it.
type Core struct {
	Authority Authority
	// RelayProofs mints the proof a proxy presents for a grant relay to a
	// transcode node. Nil sends none.
	RelayProofs *RelayProofs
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
	answer := &nodecontrol.ProxyAuthorizeResponse{
		Allow:          true,
		Grant:          decision.Card,
		UserID:         decision.UserID,
		LoginSessionID: decision.LoginSessionID,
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
	return answer, nil
}

func (c *Core) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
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
