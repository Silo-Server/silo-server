package transcodenode

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/telemetry"
)

// A proxy that reads the database signs its relays with this node's own key.
// A proxy without the database holds no node's key: the core gives it a relay
// permit for one transport or one download artifact on this node instead
// (nodeauth.RelayPermit; docs/architecture/proxy-nodes.md, "Relay permits").
// The routes a proxy relays from accept either. Every other route accepts
// only the node's key.

// relayRouteScope is what a relay permit must cover to reach one route.
type relayRouteScope struct {
	// op is the nodeauth.RelayOp constant the permit must list.
	op string
	// param is the route parameter that holds the transport or artifact id.
	param string
	// artifact reports whether that id is a download artifact's and not a
	// transport's.
	artifact bool
}

type relayRouteKey struct {
	method, pattern string
}

// The route parameters that hold the id a permit names, and the patterns of
// the two relay routes that take more than one method.
const (
	relaySessionParameter  = "session_id"
	relayArtifactParameter = "artifact_id"
	relayRemuxPattern      = "/remux/{" + relaySessionParameter + "}"
	relayArtifactPattern   = "/downloads/artifacts/{" + relayArtifactParameter + "}"
)

// relayRoutes is every route of this listener a relay permit can reach, by
// method and route pattern as router registers them. A route that is not
// here refuses every permit, also when it is registered behind
// requireBearerOrRelayPermit by mistake.
var relayRoutes = map[relayRouteKey]relayRouteScope{
	{http.MethodGet, "/transcode/{session_id}/master.m3u8"}:                {op: nodeauth.RelayOpManifest, param: relaySessionParameter},
	{http.MethodGet, "/transcode/{session_id}/segment/{name}"}:             {op: nodeauth.RelayOpSegment, param: relaySessionParameter},
	{http.MethodPost, "/transcode/{session_id}/segment/{name}/downloaded"}: {op: nodeauth.RelayOpSegmentAck, param: relaySessionParameter},
	{http.MethodGet, relayRemuxPattern}:                                    {op: nodeauth.RelayOpRemux, param: relaySessionParameter},
	{http.MethodHead, relayRemuxPattern}:                                   {op: nodeauth.RelayOpRemux, param: relaySessionParameter},
	{http.MethodGet, relayArtifactPattern}:                                 {op: nodeauth.RelayOpArtifact, param: relayArtifactParameter, artifact: true},
	{http.MethodHead, relayArtifactPattern}:                                {op: nodeauth.RelayOpArtifact, param: relayArtifactParameter, artifact: true},
}

// relayNodeID is the node this node's key names, which a relay permit must be
// minted for. The core seals a key only onto the row it names
// (nodepool.EncryptNodeKey), so this is the node's row id without asking the
// core. ok is false for a node that has no key or one that names no node:
// such a node can check no permit.
func (s *Server) relayNodeID() (nodeID int, ok bool) {
	if s.nodeKey == "" {
		return 0, false
	}
	nodeID, err := nodepool.ParseNodeKey(s.nodeKey)
	return nodeID, err == nil
}

// signedByNodeKey reports whether r carries this node's own key's signature.
func (s *Server) signedByNodeKey(r *http.Request) bool {
	return s.nodeKey != "" && nodeauth.VerifySigned(r, s.nodeKey) == nil
}

// requireBearerOrRelayPermit is the middleware of the routes a proxy relays
// from. It admits what requireBearer admits, a request signed with this
// node's own key, and also one signed under a relay permit the core minted
// with that key for this node, when the permit covers the route the request
// reached. The scheme of the Authorization header picks which of the two
// judges the request; neither is tried after the other refused.
//
// Every refusal is a plain 401, the one status a relay reads as the node
// refusing its credential (transcodeproxy.NodeRefusedRelay).
//
// The name keeps "requireBearer" because the route inventory classifies a
// listener's routes by it.
func (s *Server) requireBearerOrRelayPermit(next http.Handler) http.Handler {
	next = telemetry.TrustedHTTPHandler("worker", next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !nodeauth.IsRelayRequest(r) {
			if !s.signedByNodeKey(r) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		nodeID, ok := s.relayNodeID()
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		permit, err := nodeauth.VerifyRelay(r, s.nodeKey, nodeID)
		if err == nil {
			err = authorizeRelayOperation(r, permit)
		}
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// authorizeRelayOperation checks permit against the route the router matched
// r to and the id the handler will read from it: the route must be one of
// relayRoutes, and permit must list its operation for exactly that transport
// or artifact. nodeauth.VerifyRelay already made the same decision from the
// request line. This one is made from what the handler acts on, so the two
// cannot come apart, and a route that was never meant to take a permit
// refuses one whatever the request line reads as. Like VerifyRelay's, its
// refusal matches nodeauth.ErrUnauthorized and nodeauth.ErrRelayScope.
func authorizeRelayOperation(r *http.Request, permit *nodeauth.RelayPermit) error {
	if permit == nil {
		return errRelayOutOfScope
	}
	routed := chi.RouteContext(r.Context())
	if routed == nil {
		return errRelayOutOfScope
	}
	pattern := routed.RoutePattern()
	scope, ok := relayRoutes[relayRouteKey{method: r.Method, pattern: pattern}]
	if !ok {
		warnRelayRouteMismatch(r, permit, pattern, "the route takes no relay permit")
		return errRelayOutOfScope
	}
	route := nodeauth.RelayRoute{Op: scope.op}
	if id := routed.URLParam(scope.param); scope.artifact {
		route.Artifact = id
	} else {
		route.Transport = id
	}
	if !permit.Allows(route) {
		warnRelayRouteMismatch(r, permit, pattern, "the permit does not cover the routed operation, transport or artifact")
		return errRelayOutOfScope
	}
	return nil
}

var errRelayOutOfScope = fmt.Errorf("%w: %w", nodeauth.ErrUnauthorized, nodeauth.ErrRelayScope)

// relayRouteMismatchLogged is the Unix second of the last
// warnRelayRouteMismatch line.
var relayRouteMismatchLogged atomic.Int64

// warnRelayRouteMismatch logs a permit that nodeauth.VerifyRelay accepted for
// the request line and authorizeRelayOperation refused for the routed
// request, at most once a minute. The two read the same five routes, so this
// is a defect in the node (a route registered behind the wrong middleware, or
// the two tables out of step), not something a proxy did wrong.
func warnRelayRouteMismatch(r *http.Request, permit *nodeauth.RelayPermit, pattern, reason string) {
	now := time.Now().Unix()
	if last := relayRouteMismatchLogged.Load(); now-last < 60 || !relayRouteMismatchLogged.CompareAndSwap(last, now) {
		return
	}
	slog.WarnContext(r.Context(), "refused a relay permit that passed verification; this node's relay routes and its permit checks disagree, report it as a defect",
		"component", "transcodenode", "reason", reason, "method", r.Method, "route", pattern,
		"proxy_id", permit.ProxyID, "permit_ops", strings.Join(permit.Ops, ","))
}
