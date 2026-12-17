package nodecontrol

import (
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// A forward token is the reconstruction descriptor the core hands a proxy for
// a grant relay: the stream token a transcode node passes to resolve to
// rebuild a lost session or start a progressive remux, when the client made
// its request with an access token and the proxy holds no secret to mint one
// (RelayPermitResponse.ForwardToken).
//
// It carries the claims a proxy with the shared secret mints for the same
// relay, but it is signed under a key of its own, derived from the stream
// secret under a label used for nothing else, and it is marked by a prefix.
// So it is a stream token nowhere but in resolve: no proxy and no API route
// accepts it as a client's media credential, whichever format they verify,
// and relay-permits does not accept it as the authority for another permit.

const (
	forwardTokenPrefix = "sft1."
	forwardLabel       = "silo/relay-forward-token/v1"
	// ForwardTokenTTL is the lifetime of a forward token. A proxy is handed a
	// fresh one with every relay permit, at least every
	// nodeauth.RelayPermitLifetime, and a node shows it to resolve with the
	// request that carries it, so it need not outlive a permit by much.
	ForwardTokenTTL = 2 * time.Minute
)

var errNotForwardToken = errors.New("not a forward token")

// forwardTokenKey is the HMAC secret of forward tokens under the stream
// secret.
func forwardTokenKey(secret string) (string, error) {
	if strings.TrimSpace(secret) == "" {
		return "", streamtoken.ErrNoSecret
	}
	key, err := hkdf.Key(sha256.New, []byte(secret), nil, forwardLabel, sha256.Size)
	if err != nil {
		return "", err //nolint:wrapcheck // HKDF with fixed parameters does not fail.
	}
	return hex.EncodeToString(key), nil
}

// MintForwardToken signs claims as a forward token under secret, the core's
// stream secret.
func MintForwardToken(secret string, claims streamtoken.Claims, ttl time.Duration) (string, error) {
	key, err := forwardTokenKey(secret)
	if err != nil {
		return "", err
	}
	token, err := streamtoken.Sign(claims, key, ttl)
	if err != nil {
		return "", err //nolint:wrapcheck // streamtoken's own error.
	}
	return forwardTokenPrefix + token, nil
}

// IsForwardToken reports whether token is marked as a forward token.
func IsForwardToken(token string) bool {
	return strings.HasPrefix(token, forwardTokenPrefix)
}

// VerifyForwardToken checks a forward token minted under secret and returns
// its claims.
func VerifyForwardToken(token, secret string) (*streamtoken.Claims, error) {
	body, ok := strings.CutPrefix(token, forwardTokenPrefix)
	if !ok {
		return nil, errNotForwardToken
	}
	key, err := forwardTokenKey(secret)
	if err != nil {
		return nil, err
	}
	return streamtoken.Verify(body, key) //nolint:wrapcheck // streamtoken's own error.
}
