package artworkurl

import (
	"context"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/netguard"
)

// serverURLTTL bounds a URL the server signs for its own immediate request.
const serverURLTTL = 5 * time.Minute

// originProbeKey names no object. FetchTarget presigns it only to learn the
// origin the store's direct URLs use.
const originProbeKey = "origin-probe"

// FetchTarget returns the context and URL for the server's own request to an
// artwork URL it resolved, sent through a netguard transport. Resolved URLs are
// made for clients, so one for store's objects is replaced with the store's
// ServerURL: the server may be unable to reach the address clients use. That
// request may reach the server's local network, where S3-compatible storage
// often runs. Any other URL reaches public addresses only: catalog artwork can
// still be a metadata provider's URL, kept when caching it failed or not yet
// cached, and a provider's URL is untrusted. For the same reason a URL naming a
// private namespace is never signed. See
// docs/architecture/outbound-address-guard.md.
func FetchTarget(ctx context.Context, store blobstore.Store, rawURL string) (context.Context, string) {
	direct, ok := store.(blobstore.DirectURLer)
	if !ok {
		return ctx, rawURL
	}
	key, ok := directStoreKey(ctx, direct, rawURL)
	if !ok {
		return ctx, rawURL
	}
	// Avatars are private too, and an install whose public and private storage
	// share a bucket keeps them beside artwork. Nothing fetches them this way.
	if !blobstore.Unserved(key) && !strings.HasPrefix(key, artworkkey.AvatarPrefix) {
		if serverURL, err := direct.ServerURL(ctx, key, serverURLTTL); err == nil {
			rawURL = serverURL
		}
	}
	return netguard.WithPrivateAccess(ctx), rawURL
}

// directStoreKey returns the object key rawURL reads when it is under the
// scheme, host, and path prefix (bucket, key prefix, or read endpoint path) of
// the URLs direct's DirectURL issues. The path must already be clean, so dot
// segments cannot step outside the prefix.
func directStoreKey(ctx context.Context, direct blobstore.DirectURLer, rawURL string) (string, bool) {
	target, err := url.Parse(rawURL)
	if err != nil || target.Host == "" || target.Path == "" || path.Clean(target.Path) != target.Path {
		return "", false
	}
	probeURL, _, err := direct.DirectURL(ctx, originProbeKey, time.Minute, 0)
	if err != nil {
		return "", false
	}
	probe, err := url.Parse(probeURL)
	if err != nil || probe.Host == "" {
		return "", false
	}
	prefix, ok := strings.CutSuffix(probe.Path, originProbeKey)
	if !ok {
		return "", false
	}
	if !equalASCIIFold(probe.Scheme, target.Scheme) || !equalASCIIFold(probe.Host, target.Host) {
		return "", false
	}
	return strings.CutPrefix(target.Path, prefix)
}

// equalASCIIFold compares a and b ignoring ASCII case only. Unicode folding
// (strings.EqualFold) would match host names that resolve as different IDNA
// names, such as σ and ς, so every non-ASCII byte must match exactly.
func equalASCIIFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}
