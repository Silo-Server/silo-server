package channellogo

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Route is the path prefix logos are served from:
// Route + {channel id} + "/" + {digest}, with exp and sig in the query.
const Route = "/api/v2/tv/channel-logos/"

// URL lifetime. The URL names an address digest, which only changes when the
// address does, so it is held for a UTC day: a client caches a logo by its
// full URL, and every new URL for the same bytes is a download it already
// had. The grace lets a URL issued at the end of the day live a while.
const (
	urlWindow = 24 * time.Hour
	urlGrace  = 4 * time.Hour
	// An administrator's URL (scope=admin) names a logo no viewer's read
	// shows: it is held for an hour at most, and a little more at the
	// window's end.
	adminURLWindow = time.Hour
	adminURLGrace  = 30 * time.Minute
)

// adminScope is the query value that marks an administrator's URL.
const adminScope = "admin"

// digestHexLen is the length of an address digest: 16 bytes, in hex.
const digestHexLen = 32

// signer issues and checks the capability in a logo URL, and makes the
// digest that stands for a logo address. Both are keyed by the server's
// signing secret, each under a domain of its own, so neither can be replayed
// as the other or as any other signed URL. The digest is a keyed hash, so it
// cannot be checked against a guessed address by anyone without the secret,
// and every server of a deployment makes the same one.
type signer struct {
	urlKey, adminKey, digestKey []byte
	route                       string
}

func newSignerFor(secret string, kind Kind) signer {
	derive := func(domain string) []byte {
		h := hmac.New(sha256.New, []byte(secret))
		_, _ = h.Write([]byte(domain))
		return h.Sum(nil)
	}
	return signer{urlKey: derive("silo-tv-" + kind.Domain + "-url-v1"), adminKey: derive("silo-tv-" + kind.Domain + "-admin-url-v1"),
		digestKey: derive("silo-tv-" + kind.Domain + "-address-v1"), route: kind.Route}
}

// digest stands for a logo address in URLs, on disk and in the failure
// record. Channels that share an address share its digest, so the logo is
// fetched and stored once.
func (s signer) digest(address string) string {
	h := hmac.New(sha256.New, s.digestKey)
	_, _ = h.Write([]byte(address))
	return hex.EncodeToString(h.Sum(nil)[:digestHexLen/2])
}

func (s signer) signature(channelID, digest string, exp int64) string {
	return s.signatureWith(s.urlKey, channelID, digest, exp)
}

// signatureWith signs under key: a viewer's URL under urlKey, an
// administrator's under adminKey, so neither verifies as the other.
func (s signer) signatureWith(key []byte, channelID, digest string, exp int64) string {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write([]byte(channelID + "\n" + digest + "\n" + strconv.FormatInt(exp, 10)))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil)[:16])
}

// url is the root-relative URL of a channel's logo of digest.
func (s signer) url(channelID, digest string, now time.Time) string {
	exp := now.UTC().Truncate(urlWindow).Add(urlWindow + urlGrace).Unix()
	return s.route + url.PathEscape(channelID) + "/" + digest + "?exp=" + strconv.FormatInt(exp, 10) + "&sig=" + s.signature(channelID, digest, exp)
}

// adminURL is the root-relative URL of a channel's logo of digest for an
// administrator's read: signed under adminKey and marked scope=admin, so
// the route checks it against what an administrator's read names. Only an
// admin read signs one; a viewer cannot make one without the server's
// secret, nor turn a viewer's URL into one.
func (s signer) adminURL(channelID, digest string, now time.Time) string {
	exp := now.UTC().Truncate(adminURLWindow).Add(adminURLWindow + adminURLGrace).Unix()
	return s.route + url.PathEscape(channelID) + "/" + digest + "?exp=" + strconv.FormatInt(exp, 10) + "&sig=" +
		s.signatureWith(s.adminKey, channelID, digest, exp) + "&scope=" + adminScope
}

// verify reports whether sig signs channelID and digest until exp, under
// the administrator's key when admin, and exp has not passed.
func (s signer) verify(channelID, digest string, exp int64, sig string, admin bool, now time.Time) bool {
	if now.Unix() >= exp {
		return false
	}
	key := s.urlKey
	if admin {
		key = s.adminKey
	}
	return hmac.Equal([]byte(s.signatureWith(key, channelID, digest, exp)), []byte(sig))
}

// validDigest reports whether d is a digest as digest makes them.
func validDigest(d string) bool {
	if len(d) != digestHexLen {
		return false
	}
	return strings.Trim(d, "0123456789abcdef") == ""
}
