package proxyauth

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// A relay proof is the core's statement that it authorized proxy ProxyID to
// serve playback session PlaybackSessionID (transport TransportID) for one
// login, until ExpiresAt. A proxy without the shared secret mints no stream
// token for a grant relay to a transcode node; it presents this proof to
// self/proxy/relay-permits instead (WP11), and the core, which alone holds
// the key, checks it there.
//
// Format: "rp1." + base64url(JSON claims) + "." + base64url(HMAC-SHA256).
// The key is derived from the core's access-token secret under a label used
// for nothing else, so a proof is no token and a token no proof, and
// rotating the secret ends every proof with every token.

// DefaultRelayProofTTL is the lifetime of a relay proof for an access token
// without an expiry.
const DefaultRelayProofTTL = 15 * time.Minute

const (
	relayProofPrefix = "rp1."
	relayProofLabel  = "silo/proxy-relay-proof/v1"
)

// Errors of RelayProofs.Verify.
var (
	ErrRelayProofInvalid = errors.New("relay proof is invalid")
	ErrRelayProofExpired = errors.New("relay proof has expired")
	ErrRelayProofScope   = errors.New("relay proof was issued for another proxy or playback session")
)

// RelayProofClaims is what a relay proof states.
type RelayProofClaims struct {
	ProxyID           int    `json:"p"`
	PlaybackSessionID string `json:"s"`
	TransportID       string `json:"t,omitempty"`
	UserID            int    `json:"u"`
	LoginSessionID    string `json:"l"`
	ExpiresAt         int64  `json:"e"` // Unix seconds
}

// RelayProofs mints and checks relay proofs.
type RelayProofs struct {
	secret func() string
	now    func() time.Time
}

// NewRelayProofs returns proofs keyed by the current value of secret (the
// core's auth.jwt_secret).
func NewRelayProofs(secret func() string) *RelayProofs {
	return &RelayProofs{secret: secret, now: time.Now}
}

func (p *RelayProofs) key() ([]byte, error) {
	secret := ""
	if p.secret != nil {
		secret = p.secret()
	}
	if secret == "" {
		return nil, errors.New("relay proof: no secret")
	}
	return hkdf.Key(sha256.New, []byte(secret), nil, relayProofLabel, sha256.Size)
}

// Mint signs claims.
func (p *RelayProofs) Mint(claims RelayProofClaims) (string, error) {
	if claims.ProxyID <= 0 || claims.PlaybackSessionID == "" || claims.ExpiresAt <= 0 {
		return "", errors.New("relay proof: proxy, playback session and expiry are required")
	}
	key, err := p.key()
	if err != nil {
		return "", err
	}
	payload, _ := json.Marshal(claims) // ints and strings only: cannot fail
	body := base64.RawURLEncoding.EncodeToString(payload)
	return relayProofPrefix + body + "." + base64.RawURLEncoding.EncodeToString(relayProofMAC(key, body)), nil
}

// Verify checks proof and that it was issued to proxyID for
// playbackSessionID, and returns what it states. A valid proof says only
// that the core authorized the relay when it minted it: the caller still
// checks the session's deny markers and the login before it acts on one.
func (p *RelayProofs) Verify(proof string, proxyID int, playbackSessionID string) (*RelayProofClaims, error) {
	rest, ok := strings.CutPrefix(proof, relayProofPrefix)
	if !ok {
		return nil, ErrRelayProofInvalid
	}
	body, sig, ok := strings.Cut(rest, ".")
	if !ok || body == "" {
		return nil, ErrRelayProofInvalid
	}
	mac, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		return nil, ErrRelayProofInvalid
	}
	key, err := p.key()
	if err != nil {
		return nil, err
	}
	if !hmac.Equal(mac, relayProofMAC(key, body)) {
		return nil, ErrRelayProofInvalid
	}
	payload, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return nil, ErrRelayProofInvalid
	}
	var claims RelayProofClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, ErrRelayProofInvalid
	}
	if !p.now().Before(time.Unix(claims.ExpiresAt, 0)) {
		return nil, ErrRelayProofExpired
	}
	if claims.ProxyID != proxyID || claims.PlaybackSessionID != playbackSessionID {
		return nil, ErrRelayProofScope
	}
	return &claims, nil
}

func relayProofMAC(key []byte, body string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(body))
	return mac.Sum(nil)
}
