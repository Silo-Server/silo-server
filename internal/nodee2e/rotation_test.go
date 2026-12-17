package nodee2e

import "testing"

// TestSigningRotationAndProxyKeyReplacement must show the two credential
// changes an operator makes, and that they are independent:
//
//   - signing-key rotation (WP6): the core's Ed25519 keyset gains a new key
//     and mints with it; tokens of the old kid keep verifying on the proxy
//     during the overlap (at least 25 h, cluster clock moved by hand), are
//     refused once the old key's not_after passes, and the proxy learns the
//     new public keyset from its configuration document without a restart;
//   - proxy key replacement: the core issues the proxy row a new node key;
//     every signed call with the old key (config, report, authorize, sync,
//     relay-permits, download-budget) is answered 401, the proxy's health
//     reports key_rejected, its cached grants stop being reused and the
//     revocation sync fails closed (open responses are not invented cut,
//     new first uses answer 503); restarted with the new key it serves again;
//   - Ed25519 tokens whose path was sealed under the old proxy key no longer
//     open after replacement (sealed path v2 is HKDF of the proxy key).
func TestSigningRotationAndProxyKeyReplacement(t *testing.T) {
	t.Skip("needs WP6 (core Ed25519 keyset, rotation and its distribution) and WP12 (key-only startup reacting to a rejected key)")
}

// TestMixedFleetCompatibility must show database, shadow and key-only proxies
// served by the same core at once, with no change in legacy behavior:
//
//   - a database-mode proxy (proxy.Server over a nodeconfig.Watcher-like
//     runtime, Redis tracker, shared secret, stored grant authority) serves
//     HS256 tokens and /stream/v3 exactly as before, and writes its own
//     records to Redis;
//   - a shadow proxy (the same, plus SILO_CORE_URL and SILO_NODE_KEY) sends
//     shadow reports the core fences separately and discards, and its real
//     reports are unaffected;
//   - a key-only proxy started through cmd/silo's core mode (WP12) serves
//     Ed25519 tokens bound to its row and refuses HS256 tokens and tokens
//     bound to a sibling;
//   - the core mints HS256 for API-local and database-mode egress and
//     Ed25519 only for a proxy that advertises stream_token_ed25519_v1, and
//     a relay permit only for a worker that advertises relay_permit_v1;
//   - a revocation reaches all three (deny markers for database and shadow
//     proxies, sync for the key-only one).
func TestMixedFleetCompatibility(t *testing.T) {
	t.Skip("needs WP6 (format negotiation by transport feature) and WP12 (SILO_PROXY_CONTROL=core startup)")
}
