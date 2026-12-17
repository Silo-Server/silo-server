package api

import (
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
		Authority:   authority,
		CacheMillis: d.proxyGrantCacheMillis,
		RelayProofs: proxyauth.NewRelayProofs(secret),
	}
}

// proxyGrantCacheMillis is grant_cache_ms, how long a proxy may reuse an
// allowed decision: two seconds, the proxy configuration's default.
func (d Dependencies) proxyGrantCacheMillis() int {
	return proxyauth.DefaultGrantCacheMillis
}
