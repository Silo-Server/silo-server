package api

import "github.com/Silo-Server/silo-server/internal/nodecontrol"

// proxySyncAuthority is the authority of POST self/proxy/sync: the
// revocations a proxy reconciles its open responses and cached grants with.
// This server serves none yet, so the route answers 501.
func (d Dependencies) proxySyncAuthority() nodecontrol.ProxySyncAuthority {
	return nil
}

// proxyDeliveryProofs checks the delivery proofs in a proxy's report before
// its delivery records are written (nodecontrol.ProxyOptions.Deliveries).
// Nil until this server mints delivery proofs: a report's records are then
// scoped to the sessions it lists, as before.
func (d Dependencies) proxyDeliveryProofs() nodecontrol.DeliveryProofVerifier {
	return nil
}
