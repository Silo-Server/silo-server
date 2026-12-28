package artworkurl

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

var (
	ErrExpired      = errors.New("artwork URL expired")
	ErrBadSignature = errors.New("artwork URL signature invalid")
	// ErrRefusedKey is a key the artwork signer never signs
	// (blobstore.UnservedNamespaces).
	ErrRefusedKey = errors.New("artwork URL names a key artwork does not serve")
)

// Capability domains. Each names a distinct kind of signed URL: a key derived
// from one domain cannot verify a URL minted under another, so an artwork
// capability can never be replayed as a job-artifact download.
const (
	artworkDomain     = "silo-artwork-url-v1"
	artworkLabel      = "artwork-v1"
	artworkRoute      = "/api/v2/artwork/"
	jobArtifactDomain = "silo-job-artifact-url-v1"
	jobArtifactLabel  = "job-artifact-v1"
	jobArtifactRoute  = "/api/v2/admin/jobs/"
	// A backup object's signed key is "<backup id>/objects/<name>".
	backupObjectDomain = "silo-backup-object-url-v1"
	backupObjectLabel  = "backup-object-v1"
	backupObjectRoute  = "/api/v2/admin/backups/"
	// A preset avatar's signed key is "<preset id>.<revision>.png".
	presetAvatarDomain = "silo-preset-avatar-url-v1"
	presetAvatarLabel  = "preset-avatar-v1"
	presetAvatarRoute  = "/api/v2/profile-avatars/"
)

// Issuance windows. Clients and CDNs cache images by full URL, so every new URL
// for unchanged bytes costs a download the client already holds. The window
// lengths and the rule that picks one for a key live in artworkkey.
//
// shortURLBucket bounds every URL that is not held for a window. A mutable
// key, such as a library poster replaced in place, must change URL soon after
// its bytes do, and a capability shorter than the default keeps its extra
// lifetime within its own TTL.
const shortURLBucket = artworkkey.Short

// revisionedWindow returns the window for a local URL for key with lifetime
// ttl: artworkkey.Window when the key's bytes never change at that name, and
// zero for any other key or when ttl is shorter than defaultTTL. A zero window
// leaves the caller's short bucket.
func revisionedWindow(key string, ttl, defaultTTL time.Duration) time.Duration {
	if ttl < defaultTTL || artworkkey.URLWindow(key) != artworkkey.Window {
		return 0
	}
	return artworkkey.Window
}

// directWindow returns the window a direct (S3 or token) URL for key is
// issued for: zero when ttl is shorter than defaultTTL, else the key's own
// window (artworkkey.URLWindow). Zero issues a fresh URL on every read.
func directWindow(key string, ttl, defaultTTL time.Duration) time.Duration {
	if ttl < defaultTTL {
		return 0
	}
	return artworkkey.URLWindow(key)
}

type Signer struct {
	key   []byte
	label string
	route string
	ttl   time.Duration
	// dayWindows lets keys whose bytes never change use the long window. Job artifacts
	// are downloads, not cached images, so they keep short buckets.
	dayWindows bool
	// artwork marks the artwork signer, which never signs or accepts a key
	// under blobstore.UnservedNamespaces.
	artwork bool
}

// NewSigner signs artwork URLs. A non-positive ttl means the default Grace,
// artworkkey.DefaultGrace.
func NewSigner(jwtSecret string, ttl time.Duration) *Signer {
	if ttl <= 0 {
		ttl = artworkkey.DefaultGrace
	}
	s := newSigner(jwtSecret, artworkDomain, artworkLabel, artworkRoute, ttl)
	s.dayWindows, s.artwork = true, true
	return s
}

// NewJobArtifactSigner signs admin job artifact downloads. A presigned S3 URL
// authorizes itself, so its replacement must too: the browser opens the URL in
// a new tab and sends no Authorization header. The route is
// "/api/v2/admin/jobs/<id>/artifact", so the signed key is the job ID.
func NewJobArtifactSigner(jwtSecret string, ttl time.Duration) *Signer {
	return newSigner(jwtSecret, jobArtifactDomain, jobArtifactLabel, jobArtifactRoute, ttl)
}

// NewBackupObjectSigner signs downloads of one object of one backup from a
// destination that cannot presign. Like a job artifact link, the browser
// opens it with no Authorization header, so it authorizes itself.
func NewBackupObjectSigner(jwtSecret string, ttl time.Duration) *Signer {
	return newSigner(jwtSecret, backupObjectDomain, backupObjectLabel, backupObjectRoute, ttl)
}

// NewPresetAvatarSigner signs links to the bundled profile pictures. Their keys
// carry a content revision, so a link is held for the same window as
// revisioned artwork. A non-positive ttl means artworkkey.DefaultGrace.
func NewPresetAvatarSigner(jwtSecret string, ttl time.Duration) *Signer {
	if ttl <= 0 {
		ttl = artworkkey.DefaultGrace
	}
	s := newSigner(jwtSecret, presetAvatarDomain, presetAvatarLabel, presetAvatarRoute, ttl)
	s.dayWindows = true
	return s
}

// BackupObjectKey is the key a backup object link signs.
func BackupObjectKey(backupID, name string) string { return backupID + "/objects/" + name }

func newSigner(jwtSecret, domain, label, route string, ttl time.Duration) *Signer {
	ttl = clampTTL(ttl, 4*time.Hour)
	h := hmac.New(sha256.New, []byte(jwtSecret))
	_, _ = h.Write([]byte(domain))
	return &Signer{key: h.Sum(nil), label: label, route: route, ttl: ttl}
}

// clampTTL bounds a URL lifetime to [1m, 24h], substituting fallback for a
// non-positive value.
func clampTTL(ttl, fallback time.Duration) time.Duration {
	if ttl <= 0 {
		ttl = fallback
	}
	return max(time.Minute, min(ttl, 24*time.Hour))
}

func (s *Signer) signature(key string, exp int64) string {
	h := hmac.New(sha256.New, s.key)
	_, _ = fmt.Fprintf(h, "%s\n%s\n%d", s.label, key, exp)
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil)[:16])
}
func (s *Signer) Sign(key string, now time.Time) (string, time.Time) {
	return s.SignFor(key, now, s.ttl)
}

// SignFor signs key with a caller-chosen lifetime instead of the signer's
// default, clamped to the same bounds. Capabilities that were presigned for a
// short window under S3, such as avatars and chapter thumbnails, keep that
// window under local delivery. A non-positive ttl means the default.
func (s *Signer) SignFor(key string, now time.Time, ttl time.Duration) (string, time.Time) {
	if s.refuses(key) {
		return "", time.Time{}
	}
	ttl = clampTTL(ttl, s.ttl)
	// Keep URLs stable within an issuance bucket and valid for at least ttl,
	// except that a link held for the 72-hour window is valid for at least
	// the capped Grace (artworkkey.WindowGrace). Short TTLs use shorter
	// buckets, bounding the extra lifetime to ttl. A key whose bytes never
	// change, at the default lifetime, holds for the 72-hour window.
	bucket := min(shortURLBucket, ttl)
	if s.dayWindows {
		bucket = max(bucket, revisionedWindow(key, ttl, s.ttl))
		// A link held for the Window ends within the retention of replaced art.
		ttl = artworkkey.WindowGrace(bucket, ttl)
	}
	expires := now.Truncate(bucket).Add(bucket + ttl)
	exp := expires.Unix()
	route := &url.URL{Path: s.route + strings.TrimPrefix(key, "/") + s.suffix()}
	return route.EscapedPath() + "?exp=" + strconv.FormatInt(exp, 10) + "&sig=" + s.signature(key, exp), expires
}

// suffix completes a route whose signed key sits in the middle of the path
// rather than at the end. A job artifact lives at ".../jobs/<id>/artifact".
func (s *Signer) suffix() string {
	if s.label == jobArtifactLabel {
		return "/artifact"
	}
	return ""
}
func (s *Signer) Verify(key string, exp int64, sig string, now time.Time) error {
	if s.refuses(key) {
		return ErrRefusedKey
	}
	if now.Unix() >= exp {
		return ErrExpired
	}
	expected := s.signature(key, exp)
	if !hmac.Equal([]byte(expected), []byte(sig)) {
		return ErrBadSignature
	}
	return nil
}

// refuses reports whether the artwork signer must not sign or accept key:
// a backup, diagnostic bundle, or job artifact, which share a local root
// with artwork but are never artwork. Signing one, whatever stored path
// named it, would let a link holder read it without a session.
func (s *Signer) refuses(key string) bool {
	return s.artwork && blobstore.Unserved(key)
}

// SignedKey returns the key named by rawURL when it is a root-relative URL
// this signer minted and its signature still verifies. Server code that holds
// such a URL can then read the object from the store instead of requesting its
// own route over HTTP.
func (s *Signer) SignedKey(rawURL string, now time.Time) (string, bool) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return "", false
	}
	rest, ok := strings.CutPrefix(u.Path, s.route)
	if !ok {
		return "", false
	}
	key, ok := strings.CutSuffix(rest, s.suffix())
	if !ok || blobstore.ValidateKey(key) != nil {
		return "", false
	}
	query := u.Query()
	exp, err := strconv.ParseInt(query.Get("exp"), 10, 64)
	if err != nil || s.Verify(key, exp, query.Get("sig"), now) != nil {
		return "", false
	}
	return key, true
}

type Resolver interface {
	ResolveURLs(context.Context, []string) map[string]catalog.ResolvedImageURL
}

// TTLResolver resolves one key with a caller-chosen lifetime. Both resolvers
// implement it so a short-lived capability keeps its window on either backend.
type TTLResolver interface {
	Resolver
	ResolveURLFor(context.Context, string, time.Duration) (catalog.ResolvedImageURL, bool)
}

// ResolveURLFor resolves key through resolver with ttl when the resolver
// supports lifetimes, and with the resolver's default otherwise. The bool
// reports whether a URL was produced.
func ResolveURLFor(ctx context.Context, resolver Resolver, key string, ttl time.Duration) (catalog.ResolvedImageURL, bool) {
	if resolver == nil {
		return catalog.ResolvedImageURL{}, false
	}
	if ttlResolver, ok := resolver.(TTLResolver); ok {
		return ttlResolver.ResolveURLFor(ctx, key, ttl)
	}
	resolved, ok := resolver.ResolveURLs(ctx, []string{key})[key]
	return resolved, ok && resolved.URL != ""
}

type ServerResolver struct{ signer *Signer }

func NewServerResolver(signer *Signer) Resolver { return ServerResolver{signer: signer} }
func (r ServerResolver) ResolveURLs(ctx context.Context, keys []string) map[string]catalog.ResolvedImageURL {
	out := make(map[string]catalog.ResolvedImageURL, len(keys))
	for _, key := range keys {
		if ctx.Err() != nil {
			break
		}
		url, exp := r.signer.Sign(key, time.Now())
		out[key] = catalog.ResolvedImageURL{URL: url, ExpiresAt: &exp, Key: key, Exact: true, LinkExpiresAt: exp}
	}
	return out
}
func (r ServerResolver) ResolveURLFor(_ context.Context, key string, ttl time.Duration) (catalog.ResolvedImageURL, bool) {
	url, exp := r.signer.SignFor(key, time.Now(), ttl)
	return catalog.ResolvedImageURL{URL: url, ExpiresAt: &exp, Key: key, Exact: true, LinkExpiresAt: exp}, true
}

type directResolver struct {
	direct blobstore.DirectURLer
	ttl    time.Duration
}

func NewDirectResolver(direct blobstore.DirectURLer, ttl time.Duration) Resolver {
	if ttl <= 0 {
		ttl = 4 * time.Hour
	}
	return directResolver{direct: direct, ttl: ttl}
}

// ResolveURLFor issues key's URL for the window artworkkey.URLWindow names at
// the default lifetime: the 72-hour window for a key whose bytes never change,
// a fresh URL per read for a legacy library poster key, and a short bucket for
// every other key. A shorter requested lifetime takes no window.
func (r directResolver) ResolveURLFor(ctx context.Context, key string, ttl time.Duration) (catalog.ResolvedImageURL, bool) {
	if ttl <= 0 {
		ttl = r.ttl
	}
	url, expiry, err := r.direct.DirectURL(ctx, key, ttl, directWindow(key, ttl, r.ttl))
	if err != nil || url == "" {
		return catalog.ResolvedImageURL{}, false
	}
	return catalog.ResolvedImageURL{URL: url, ExpiresAt: &expiry, Key: key, Exact: true, LinkExpiresAt: expiry}, true
}
func (r directResolver) ResolveURLs(ctx context.Context, keys []string) map[string]catalog.ResolvedImageURL {
	out := make(map[string]catalog.ResolvedImageURL, len(keys))
	for _, key := range keys {
		if resolved, ok := r.ResolveURLFor(ctx, key, r.ttl); ok {
			out[key] = resolved
		}
	}
	return out
}
