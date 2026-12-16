// Package appkeys holds the wire encoding of app keys: the public signing
// keys an app holds for one account on this server (docs/architecture/app-keys.md).
// It has no database; storage lives in internal/auth.
package appkeys

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
)

// PublicKeySize is the length of SHA-256 over the ML-DSA-44 verification key.
const PublicKeySize = sha256.Size

// keyIDSize is how many bytes of the public key's SHA-256 make its key ID.
const keyIDSize = 16

// ErrInvalidPublicKey means the signing commitment has the wrong size or encoding.
var ErrInvalidPublicKey error = &Error{Code: CodeInvalidCommitment}

// encoding is base64url without padding. Strict refuses an encoding whose
// unused trailing bits are set, so each key has exactly one spelling.
var encoding = base64.RawURLEncoding.Strict()

// decodeB64 decodes base64url without padding, refusing any character outside
// the base64url alphabet first: Go's strict decoder still skips CR and LF, so
// a value with a line break in it would decode as if the break weren't there,
// giving one value two spellings.
func decodeB64(s string) ([]byte, error) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return nil, ErrInvalidBase64
		}
	}
	return encoding.DecodeString(s)
}

// ErrInvalidBase64 is returned for a value that is not base64url without
// padding.
var ErrInvalidBase64 = errors.New("appkeys: not base64url")

// PublicKey is a commitment to the verification key supplied with each signature.
type PublicKey struct {
	raw [PublicKeySize]byte
}

// ParsePublicKey decodes the base64url (no padding) form of a public key.
func ParsePublicKey(encoded string) (PublicKey, error) {
	if encoding.DecodedLen(len(encoded)) != PublicKeySize {
		return PublicKey{}, ErrInvalidPublicKey
	}
	raw, err := decodeB64(encoded)
	if err != nil {
		return PublicKey{}, ErrInvalidPublicKey
	}
	return PublicKeyFromBytes(raw)
}

// PublicKeyFromBytes reads a signing commitment. VerifySignature binds it to the supplied key.
func PublicKeyFromBytes(raw []byte) (PublicKey, error) {
	if len(raw) != PublicKeySize {
		return PublicKey{}, ErrInvalidPublicKey
	}
	var k PublicKey
	copy(k.raw[:], raw)
	return k, nil
}

// Bytes returns a copy of the signing commitment.
func (k PublicKey) Bytes() []byte {
	out := make([]byte, PublicKeySize)
	copy(out, k.raw[:])
	return out
}

// String is the key's wire form: base64url without padding.
func (k PublicKey) String() string {
	return encoding.EncodeToString(k.raw[:])
}

// KeyID is the key's identifier: base64url without padding of the first 16
// bytes of SHA-256 of the commitment.
func (k PublicKey) KeyID() string {
	sum := sha256.Sum256(k.raw[:])
	return encoding.EncodeToString(sum[:keyIDSize])
}

// TokenHash is how a 32-byte token is named where the token itself must not
// be kept: base64url of SHA-256 over the bytes the base64url token decodes
// to.
func TokenHash(token string) (string, error) {
	raw, err := decodeB64(token)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return encoding.EncodeToString(sum[:]), nil
}
