package api

import "github.com/Silo-Server/silo-server/internal/nodecontrol"

// proxyGrantAuthority is the authority of POST self/proxy/authorize: the
// decision on a header-authenticated media request a proxy received. This
// server serves none yet, so the route answers 501.
func (d Dependencies) proxyGrantAuthority() nodecontrol.ProxyGrantAuthority {
	return nil
}
