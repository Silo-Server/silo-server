package api

import "github.com/Silo-Server/silo-server/internal/nodecontrol"

// proxyControlOptions gathers the authorities of the node control routes
// only a proxy calls (/api/internal/nodes/self/proxy/). The router mounts the
// routes; each authority is built by its own factory, in its own file, so
// the package that serves a route wires it without touching the router:
//
//	proxyGrantAuthority     proxy_authority.go   self/proxy/authorize
//	proxySyncAuthority      proxy_sync.go        self/proxy/sync
//	proxyRelayAuthority     proxy_relay.go       self/proxy/relay-permits
//	proxyArtifactAuthority  proxy_aux.go         self/proxy/artifact-missing
//	proxyBudgetAuthority    proxy_aux.go         self/proxy/download-budget
//
// A factory returns nil, the nil interface and never a nil pointer inside
// one, when this server cannot serve its route; the route then answers 501.
func (d Dependencies) proxyControlOptions() nodecontrol.ProxyOptions {
	return nodecontrol.ProxyOptions{
		Grants:    d.proxyGrantAuthority(),
		Sync:      d.proxySyncAuthority(),
		Relays:    d.proxyRelayAuthority(),
		Artifacts: d.proxyArtifactAuthority(),
		Budget:    d.proxyBudgetAuthority(),
		// Not a route: what self/report checks a proxy's delivery records
		// with (proxy_sync.go).
		Deliveries: d.proxyDeliveryProofs(),
	}
}
