package nodee2e

import "testing"

// TestKeyOnlyWorkerRelayAndRestart must show a key-only proxy relaying an
// HLS session from the worker under a relay permit the core issued over POST
// self/proxy/relay-permits (not fixtureRelays), across a worker restart:
//
//   - the playlist and segments of a /stream/v3 session and of a token-route
//     session reach the client byte for byte through the worker, each
//     request signed under a permit scoped to the transport (manifest,
//     segment, segment_ack) and the segment acknowledgement accepted;
//   - restartWorker drops the worker's sessions; the next playlist request
//     rebuilds the transport on the worker from the shared recipe store
//     (resolve), using the forward_token the core's relay answer supplies on
//     a grant relay, since a key-only proxy mints none;
//   - a permit is refreshed before it lapses (half its lifetime), a node 401
//     drops the cached permit once (nodeauth.KeyReloader) and re-minting is
//     bounded;
//   - a permit for one transport or artifact signs nothing else: the worker
//     answers 401 to a request outside its scope, and the proxy answers its
//     client 502, never 401.
func TestKeyOnlyWorkerRelayAndRestart(t *testing.T) {
	t.Skip("needs WP11: relay permits issued by the core and the proxy's permit-backed relay authority")
}

// TestWorkerMoveReplacesPermit must show a store-backed transport following
// its authoritative executor when the worker it ran on stops answering:
//
//   - a second worker row and process join the cluster;
//   - the first worker is stopped mid-session; the proxy's relay fails to
//     connect, asks the core for a permit naming failed_nodes, and the core
//     moves the transport (its recipe's executor) and answers a permit for
//     the second worker;
//   - the old permit is not reused for the new node (nid differs), and the
//     client's playlist and next segment are served from the second worker
//     without the client seeing an error beyond one retry;
//   - a transport that is not store-backed is not followed.
func TestWorkerMoveReplacesPermit(t *testing.T) {
	t.Skip("needs WP11: relay-permits with failed_nodes and the move it triggers")
}
