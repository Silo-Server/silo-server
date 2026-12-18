package api

import (
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
)

// proxySyncAuthority is the authority of POST self/proxy/sync: the
// revocations a key-only proxy reconciles its open responses and cached
// grants with. It reads the login sessions and the deny markers the
// authorize route decides from, each uncached and failing closed. Without
// Postgres or Redis there is nothing to reconcile against, and the route
// answers 501.
func (d Dependencies) proxySyncAuthority() nodecontrol.ProxySyncAuthority {
	if d.DB == nil || d.RedisClient == nil {
		return nil
	}
	deny := d.streamDeny()
	if deny == nil {
		return nil
	}
	return &proxyauth.Sync{
		Logins: auth.NewSessionRepository(d.DB),
		Deny:   deny,
	}
}
