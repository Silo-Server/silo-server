package api

import "github.com/Silo-Server/silo-server/internal/nodecontrol"

// proxyRelayAuthority is the authority of POST self/proxy/relay-permits: the
// credential for a proxy's relay to a transcode node. This server serves
// none yet, so the route answers 501.
func (d Dependencies) proxyRelayAuthority() nodecontrol.ProxyRelayAuthority {
	return nil
}
