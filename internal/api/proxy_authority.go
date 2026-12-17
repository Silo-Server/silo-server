package api

import (
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/noderecipe"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
)

// proxyGrantAuthority is the authority of POST self/proxy/authorize: the
// decision on a header-authenticated media request a proxy received. It is
// proxyauth.Decide over the stores a database-mode proxy reads itself (the
// proxy grant store, the login sessions, the deny markers), so a proxy that
// asks the core is answered as one that reads the database would answer
// itself. Without Postgres or Redis this server cannot decide, and the route
// answers 501.
func (d Dependencies) proxyGrantAuthority() nodecontrol.ProxyGrantAuthority {
	if d.DB == nil || d.RedisClient == nil || d.Config == nil {
		return nil
	}
	secret := func() string { return d.CurrentConfig().Auth.JWTSecret }
	authority := proxyauth.Authority{
		Secret: secret,
		Grants: noderecipe.NewProxyGrantStore(d.RedisClient, 0),
		Logins: auth.NewSessionRepository(d.DB),
	}
	// Never a nil pointer inside the interface.
	if deny := d.streamDeny(); deny != nil {
		authority.Deny = deny
	}
	return &proxyauth.Core{
		Authority:     authority,
		CacheMillis:   d.proxyGrantCacheMillis,
		RelayProofs:   proxyauth.NewRelayProofs(secret),
		DeliveryProof: d.proxyDeliveryProofMinter(),
	}
}

// proxyGrantCacheMillis is grant_cache_ms, how long a proxy may reuse an
// allowed decision. No setting configures it: it is the proxy
// configuration's own default (nodecontrol.DefaultGrantCacheMillis, two
// seconds), so the core never answers a longer reuse than a proxy assumes.
func (d Dependencies) proxyGrantCacheMillis() int {
	return nodecontrol.DefaultGrantCacheMillis
}

// proxyDeliveryProofMinter mints the delivery proof an authorize answer
// carries (proxyauth.Core.DeliveryProof): the token service's, the same proof
// an Ed25519 playback token carries in its dprf claim, so a proxy's report
// proves a /stream/v3 session and a token-route session alike
// (proxyDeliveryProofs). Nil without the token service, which sends none.
func (d Dependencies) proxyDeliveryProofMinter() func(proxyID int, playbackSessionID string, expires time.Time) (string, error) {
	if d.StreamTokens == nil {
		return nil
	}
	return d.StreamTokens.DeliveryProof
}
