package streamtoken

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"
)

// A delivery proof is the core's statement that one playback session was
// routed through one proxy, valid until an expiry. The core hands it to that
// proxy with the session (in the Ed25519 stream token's dprf claim, or beside
// an authorized grant), and the proxy returns it with what it reports about
// the session, so the core can tell a session it gave this proxy from one the
// proxy only names.
//
// It is base64url(expiry || HMAC-SHA256(key, label 0x00 proxy id || session id
// length || session id || expiry)), integers as big-endian uint64, the expiry
// in Unix seconds. The key is HKDF-SHA256 over auth.jwt_secret with an info
// label used for nothing else, so a proof is not a stream token, a path seal
// or a node request signature, and none of those is a proof. A proxy that
// works from its own node key does not hold the shared secret and cannot make
// one.
const (
	deliveryProofKeyInfo = "silo/proxy-delivery-proof/v1"
	deliveryProofLabel   = "silo-proxy-delivery-proof-v1"
	deliveryProofSize    = 8 + sha256.Size
)

// ErrDeliveryProof reports a delivery proof that is malformed, expired, or
// not the core's statement for this proxy and session.
var ErrDeliveryProof = errors.New("stream token: delivery proof does not verify")

var deliveryProofEncoding = base64.RawURLEncoding.Strict()

func deliveryProofMAC(secret string, proxyID int, sessionID string, expiry uint64) ([]byte, error) {
	if strings.TrimSpace(secret) == "" {
		return nil, ErrNoSecret
	}
	if proxyID <= 0 || sessionID == "" {
		return nil, fmt.Errorf("%w: it names no proxy or no session", ErrDeliveryProof)
	}
	key, err := hkdf.Key(sha256.New, []byte(secret), nil, deliveryProofKeyInfo, sha256.Size)
	if err != nil {
		return nil, err
	}
	message := make([]byte, 0, len(deliveryProofLabel)+len(sessionID)+25)
	message = append(message, deliveryProofLabel...)
	message = append(message, 0)
	message = binary.BigEndian.AppendUint64(message, uint64(proxyID))
	message = binary.BigEndian.AppendUint64(message, uint64(len(sessionID)))
	message = append(message, sessionID...)
	message = binary.BigEndian.AppendUint64(message, expiry)
	mac := hmac.New(sha256.New, key)
	mac.Write(message)
	return mac.Sum(nil), nil
}

// SignDeliveryProof returns the core's proof that playback session sessionID
// was routed through proxy proxyID, valid up to and including expires
// (truncated to the second). secret is auth.jwt_secret.
func SignDeliveryProof(secret string, proxyID int, sessionID string, expires time.Time) (string, error) {
	unix := expires.Unix()
	if unix <= 0 {
		return "", fmt.Errorf("%w: it has no expiry", ErrDeliveryProof)
	}
	expiry := uint64(unix)
	sum, err := deliveryProofMAC(secret, proxyID, sessionID, expiry)
	if err != nil {
		return "", err
	}
	raw := make([]byte, 8, deliveryProofSize)
	binary.BigEndian.PutUint64(raw, expiry)
	return deliveryProofEncoding.EncodeToString(append(raw, sum...)), nil
}

// VerifyDeliveryProof checks that proof is the core's statement for proxy
// proxyID and playback session sessionID and has not expired at now. The
// caller supplies the proxy id it authenticated, never one the proxy sent.
func VerifyDeliveryProof(secret, proof string, proxyID int, sessionID string, now time.Time) error {
	if strings.ContainsAny(proof, "\r\n") {
		return ErrDeliveryProof
	}
	raw, err := deliveryProofEncoding.DecodeString(proof)
	if err != nil || len(raw) != deliveryProofSize {
		return ErrDeliveryProof
	}
	expiry := binary.BigEndian.Uint64(raw[:8])
	want, err := deliveryProofMAC(secret, proxyID, sessionID, expiry)
	if err != nil {
		return err
	}
	if !hmac.Equal(raw[8:], want) {
		return ErrDeliveryProof
	}
	if nowUnix := now.Unix(); nowUnix < 0 || uint64(nowUnix) > expiry {
		return fmt.Errorf("%w: it expired", ErrDeliveryProof)
	}
	return nil
}
