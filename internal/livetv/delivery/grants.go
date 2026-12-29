// Package delivery serves a live session's playlists and segments to its
// player: the grant in the delivery path (Grants), the check every fetch
// passes (Guard), and the handler of the three delivery paths (Handler).
//
// The grant is the whole authorization of a fetch, because a player follows
// relative addresses from the master playlist and sends no header of the
// API's. So the grant names one session and nothing else, and every fetch is
// checked against that session, its login session and what its profile may
// watch now. See docs/architecture/tv-live-contract.md.
package delivery

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"sync/atomic"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// grantKeyInfo separates the grant's key from every other key derived from
// the server's signing secret.
const grantKeyInfo = "silo/livetv-delivery-grant/v1"

// macBytes is the length of a grant's MAC: HMAC-SHA256 in full.
const macBytes = sha256.Size

// MaxGrantLen bounds the grant text Verify reads: a session id of
// livetv.MaxIDBytes and the MAC, in unpadded base64url.
var MaxGrantLen = base64.RawURLEncoding.EncodedLen(livetv.MaxIDBytes + macBytes)

var _ livetv.Grants = (*Grants)(nil)

// Grants is livetv.Grants: a grant is the session's id followed by an
// HMAC-SHA256 of it, in base64url, under a key derived from the server's
// signing secret.
//
// It is signed and stateless rather than random and stored. A grant only
// has to name a session that this installation made; whether that session
// may still be watched is the session record's to say, and FetchGuard reads
// that record on every fetch. So a grant dies with its session (stopped,
// ended, expired or gone) without a store of its own, and there is no grant
// table to keep consistent with the session store, which a deployment of
// several servers would have to share as well. Every server holding the
// signing secret verifies a grant, as with playback's stream tokens. A
// changed signing secret invalidates every grant, as it signs out every
// login session.
//
// The session id is readable in the grant. It is no secret: the session
// routes answer only its own profile, and the id grants nothing.
type Grants struct {
	secret func() string
	key    atomic.Pointer[grantKey]
}

type grantKey struct {
	secret string
	key    []byte
}

// NewGrants signs with a key derived from secret, which is read on each
// call so a rotated secret takes effect at once.
func NewGrants(secret func() string) *Grants { return &Grants{secret: secret} }

// derived is the key for the current secret, nil without one.
func (g *Grants) derived() []byte {
	secret := ""
	if g.secret != nil {
		secret = g.secret()
	}
	if secret == "" {
		return nil
	}
	if k := g.key.Load(); k != nil && k.secret == secret {
		return k.key
	}
	key, err := hkdf.Key(sha256.New, []byte(secret), nil, grantKeyInfo, macBytes)
	if err != nil {
		return nil
	}
	g.key.Store(&grantKey{secret: secret, key: key})
	return key
}

func mac(key []byte, sessionID []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(sessionID)
	return h.Sum(nil)
}

// Issue answers the grant for a session.
func (g *Grants) Issue(sessionID string) (string, error) {
	if sessionID == "" || len(sessionID) > livetv.MaxIDBytes {
		return "", livetv.ErrInvalid
	}
	key := g.derived()
	if key == nil {
		return "", livetv.ErrNotAvailable
	}
	raw := make([]byte, 0, len(sessionID)+macBytes)
	raw = append(raw, sessionID...)
	raw = append(raw, mac(key, []byte(sessionID))...)
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// Verify answers the session a grant names. Anything this installation did
// not issue, the empty, the truncated, the overlong and the altered
// included, is livetv.ErrNotFound; the MAC is compared in constant time.
func (g *Grants) Verify(grant string) (string, error) {
	if len(grant) <= base64.RawURLEncoding.EncodedLen(macBytes) || len(grant) > MaxGrantLen {
		return "", livetv.ErrNotFound
	}
	// One grant has one spelling, so no altered text verifies: strict
	// decoding refuses stray trailing bits, and the length refuses the line
	// ends the decoder would otherwise skip.
	raw, err := base64.RawURLEncoding.Strict().DecodeString(grant)
	if err != nil || len(raw) <= macBytes || base64.RawURLEncoding.EncodedLen(len(raw)) != len(grant) {
		return "", livetv.ErrNotFound
	}
	key := g.derived()
	if key == nil {
		return "", livetv.ErrNotFound
	}
	id, sum := raw[:len(raw)-macBytes], raw[len(raw)-macBytes:]
	if !hmac.Equal(sum, mac(key, id)) {
		return "", livetv.ErrNotFound
	}
	return string(id), nil
}
