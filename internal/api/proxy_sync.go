package api

import (
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/noderecipe"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
)

// proxySyncAuthority is the authority of POST self/proxy/sync: the
// revocations a key-only proxy reconciles its open responses and cached
// grants with. It reads the stores the authorize route decides from (the
// proxy grant store, the login sessions, the deny markers), each uncached
// and failing closed. Without Postgres or Redis there is nothing to
// reconcile against, and the route answers 501.
func (d Dependencies) proxySyncAuthority() nodecontrol.ProxySyncAuthority {
	if d.DB == nil || d.RedisClient == nil {
		return nil
	}
	deny := d.streamDeny()
	if deny == nil {
		return nil
	}
	return &proxyauth.Sync{
		Grants: noderecipe.NewProxyGrantStore(d.RedisClient, 0),
		Logins: auth.NewSessionRepository(d.DB),
		Deny:   deny,
	}
}

// proxyDeliveryProofs checks the delivery proofs in a proxy's report before
// its delivery records are written (nodecontrol.ProxyOptions.Deliveries).
// Nil until this server mints delivery proofs: a report's records are then
// scoped to the sessions it lists, as before.
func (d Dependencies) proxyDeliveryProofs() nodecontrol.DeliveryProofVerifier {
	return nil
}
