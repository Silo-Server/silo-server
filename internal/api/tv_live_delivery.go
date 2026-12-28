package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/delivery"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
)

// The delivery part of the live core: the grant in a delivery path, the
// check of every fetch, and the handler of the three delivery paths
// (docs/architecture/tv-live-contract.md). The routes are registered
// whatever is in the build, read Parts.Delivery on each request, and write
// the problem document of each refusal the handler names; this part sets
// Grants, FetchGuard and Delivery. The guard reads Parts.Credentials, which
// the server sets, for a session started with an API key.
func init() {
	registerLiveTVPart(liveTVPart{Name: "delivery", Build: buildLiveTVDelivery})
}

func buildLiveTVDelivery(deps Dependencies, core *liveTV) error {
	if cfg := deps.CurrentConfig(); cfg == nil || cfg.Auth.JWTSecret == "" {
		return errors.New("the server's signing secret is not set")
	}
	grants := delivery.NewGrants(func() string {
		if cfg := deps.CurrentConfig(); cfg != nil {
			return cfg.Auth.JWTSecret
		}
		return ""
	})
	guard := &delivery.Guard{Parts: &core.Parts}
	if deps.DB != nil {
		logins := auth.NewSessionRepository(deps.DB)
		guard.LoginSessions = func(ctx context.Context, id string, userID int) (bool, error) {
			_, active, err := logins.ActiveSession(ctx, id, userID)
			return active, err
		}
	}
	core.Grants, core.FetchGuard = grants, guard
	core.Delivery = &delivery.Handler{Grants: grants, Guard: guard, Parts: &core.Parts}
	core.fetchLimiter = deps.RateLimitMW.SharedLimiter()
	return nil
}

// liveFetchRate is how many requests one live session may make on its delivery
// paths. Counted with hls.js on two-second segments: 60 requests a minute
// while a channel plays, 120 where its sound is apart (H.265), some 120 in the
// 15 seconds after a jump back, and 2400 in 15 seconds of jumping ten times a
// second on a server without any delay. All of that passes. The budget is each
// session's own, so viewers behind one address do not share it.
var liveFetchRate = ratelimit.Rate{RequestsPerSecond: 100, RequestsPerMinute: 6000, Burst: 1200}

// admitFetch is apiv2.Dependencies.TVLiveFetch. A made-up grant goes no further
// than the server it reached. Only the viewer-facing server charges the
// session's budget and records its egress.
func (c *liveTV) admitFetch(r *http.Request) (viewerSessionID string, wait time.Duration, err error) {
	grant, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, livetv.DeliveryPrefix), "/")
	sessionID, err := c.Grants.Verify(grant)
	if err != nil || (c.coordinator != nil && c.coordinator.verifiedHop(r)) {
		return "", 0, err
	}
	if c.fetchLimiter != nil {
		result := c.fetchLimiter.Allow(r.Context(), "livetv:"+sessionID, liveFetchRate)
		if !result.Allowed {
			return "", max(result.RetryAfter, time.Second), nil
		}
	}
	return sessionID, 0, nil
}
