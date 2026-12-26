package apiv2

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

// Cross-origin access (docs/architecture/api-contract.md, "Browser origins").
// Every native operation authorizes by a credential the caller sends itself:
// a bearer token, an API key, or a signed URL. So a page on any origin may read
// any answer, with an uncredentialed wildcard. Browsers then never attach
// cookies to a preflighted request and never expose a response to one that
// did. The few operations that act on what the request itself is (its
// network, or a server without an administrator) set Operation.SameOrigin and
// get no CORS at all.
const (
	corsAllowMethods = "GET, HEAD, POST, PUT, PATCH, DELETE"
	// The wildcard covers every response header on current engines; the
	// names keep the ones clients read visible on engines that predate it.
	corsExposeHeaders = "*, Accept-Ranges, Content-Disposition, Content-Encoding, Content-Length, Content-Range, ETag, Last-Modified, Location, Retry-After, " + RequestIDHeader + ", " + playback.StreamEndHeader
	// Chromium caps a preflight cache entry at two hours.
	corsMaxAge = "7200"
)

// forwardingHeaders say where a request came from. The server honors them
// from trusted proxies, by default every private address, so a page in a
// visitor's browser must never be allowed to send one.
var forwardingHeaders = map[string]bool{
	"forwarded": true, "x-forwarded-for": true, "x-forwarded-host": true, "x-forwarded-proto": true,
	"x-real-ip": true, "x-silo-ingress-token": true, "x-silo-ingress-peer": true,
}

// crossOrigin answers preflights before routing and authorization, and puts
// the wildcard on every other answer, refusals included, so a page reads the
// problem rather than an opaque network error. The headers do not depend on
// the request's Origin, so a cache that ignores Vary serves them correctly.
// Plugin mounts get no CORS (their pages run on the server's own origin), and
// so are SameOrigin operations: without a granted preflight, a page on
// another origin cannot send them JSON.
func crossOrigin(sameOrigin func(path string) bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isPluginMount(r.URL.Path) || sameOrigin(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", "*")
			if isPreflight(r) {
				h.Set("Access-Control-Allow-Methods", corsAllowMethods)
				// Reflecting the requested names lets every header through,
				// Authorization included, which the wildcard would not cover.
				if granted := grantableHeaders(strings.Join(r.Header.Values("Access-Control-Request-Headers"), ",")); granted != "" {
					h.Set("Access-Control-Allow-Headers", granted)
				}
				h.Set("Access-Control-Max-Age", corsMaxAge)
				h.Add("Vary", "Access-Control-Request-Method, Access-Control-Request-Headers")
				w.WriteHeader(http.StatusNoContent)
				return
			}
			h.Set("Access-Control-Expose-Headers", corsExposeHeaders)
			next.ServeHTTP(w, r)
		})
	}
}

// isPreflight reports a CORS preflight: an OPTIONS a browser sends with both
// Origin and Access-Control-Request-Method. Any other OPTIONS is routed.
func isPreflight(r *http.Request) bool {
	_, hasOrigin := r.Header["Origin"]
	return r.Method == http.MethodOptions && hasOrigin && r.Header.Get("Access-Control-Request-Method") != ""
}

// grantableHeaders is the requested header list without forwarding headers.
// A browser refuses the request when a name it asked for is missing. A header
// named "*" is never granted either: an uncredentialed request reads that
// grant as a wildcard, which would let the forwarding headers back in.
func grantableHeaders(requested string) string {
	var granted []string
	for name := range strings.SplitSeq(requested, ",") {
		if name = strings.TrimSpace(name); name != "" && name != "*" && !forwardingHeaders[strings.ToLower(name)] {
			granted = append(granted, name)
		}
	}
	return strings.Join(granted, ", ")
}

func isPluginMount(path string) bool {
	return strings.HasPrefix(path, plugins.ContentPrefix+"/plugins/") ||
		strings.HasPrefix(path, plugins.ContentPrefix+"/plugin-assets/")
}

// fetchedCrossSite reports the browser's own Fetch Metadata verdict that a
// page on another origin sent the request. Browsers send Sec-Fetch-Site only
// to HTTPS and loopback origins.
func fetchedCrossSite(r *http.Request) bool {
	sites := r.Header.Values("Sec-Fetch-Site")
	return len(sites) > 1 || (len(sites) == 1 && sites[0] != "same-origin" && sites[0] != "none")
}

// crossSiteBrowserRequest reports a request a browser sent from a page on
// another origin. Without Fetch Metadata it judges Origin against the origin
// the request arrived on; a page cannot steer that origin, because no
// preflight grants it a forwarding header. Native clients send neither header
// and are never cross-site.
func crossSiteBrowserRequest(r *http.Request) bool {
	if len(r.Header.Values("Sec-Fetch-Site")) > 0 {
		return fetchedCrossSite(r)
	}
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return false
	}
	// Ambiguous proxy scheme metadata cannot confirm the page's origin.
	if len(origins) != 1 || clientip.RequestScheme(r) == "" {
		return true
	}
	// "null" (a file:// or sandboxed page) parses with no host.
	u, err := url.Parse(origins[0])
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return true
	}
	return clientip.SerializeOrigin(u.Scheme, u.Host) != clientip.RequestOrigin(r)
}
