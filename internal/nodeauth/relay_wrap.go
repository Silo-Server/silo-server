package nodeauth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
)

// A permit's signing key travels from the core to the proxy inside the
// answer of a signed request, which is not encrypted by the signature. The
// core therefore wraps it for the one proxy it is meant for: AES-256-GCM under
// a key derived from that proxy's own node key and the permit, with the
// permit as additional data. Only that proxy opens it, and only beside the
// permit it was wrapped for.
const (
	// relayWrapLabel is the HKDF info string of the key that derives wrapping
	// keys from a proxy's node key. Nothing else uses it.
	relayWrapLabel = "silo/relay-key-wrap/v1"
	// relayWrapADLabel opens the additional data of a wrapped key.
	relayWrapADLabel = "silo-relay-key-wrap-v1"
)

// ErrRelayKeyWrap reports a wrapped signing key that does not open: it was
// wrapped for another proxy or another permit, or it was changed.
var ErrRelayKeyWrap = errors.New("node auth: wrapped relay key does not open")

// relayWrapAEAD is the cipher for permit's signing key under proxyKey. Each
// permit has its own wrapping key, HMAC-SHA256(HKDF(proxy key), permit), so
// one key seals only the few wraps of one permit and the random 96-bit nonce
// meets no limit however many permits a proxy is given.
func relayWrapAEAD(proxyKey, permit string) (cipher.AEAD, error) {
	base, err := derivedMACKey(relayWrapLabel, proxyKey)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, base)
	_, _ = mac.Write([]byte(permit))
	block, err := aes.NewCipher(mac.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func relayWrapAD(permit string) []byte {
	ad := make([]byte, 0, len(relayWrapADLabel)+1+len(permit))
	ad = append(ad, relayWrapADLabel...)
	ad = append(ad, 0)
	return append(ad, permit...)
}

// WrapRelayKey seals signingKey, the key MintRelayPermit returned for permit,
// for the proxy that holds proxyKey. The result is
// base64url(nonce || ciphertext), which goes in a relay permit answer beside
// the permit.
func WrapRelayKey(proxyKey, permit string, signingKey []byte) (string, error) {
	if proxyKey == "" || len(signingKey) != relaySigningKeySize {
		return "", ErrNoSecret
	}
	if _, err := ParseRelayPermit(permit); err != nil {
		return "", err
	}
	aead, err := relayWrapAEAD(proxyKey, permit)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nonce, nonce, signingKey, relayWrapAD(permit))
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

// UnwrapRelayKey opens wrapped, the signing key of permit sealed for the
// proxy that holds proxyKey. Anything that does not open is ErrRelayKeyWrap:
// another proxy's key, another permit, or changed bytes.
func UnwrapRelayKey(proxyKey, permit, wrapped string) ([]byte, error) {
	if proxyKey == "" {
		return nil, ErrNoSecret
	}
	if _, err := ParseRelayPermit(permit); err != nil {
		return nil, err
	}
	aead, err := relayWrapAEAD(proxyKey, permit)
	if err != nil {
		return nil, err
	}
	size := aead.NonceSize() + relaySigningKeySize + aead.Overhead()
	if len(wrapped) != base64.RawURLEncoding.EncodedLen(size) {
		return nil, ErrRelayKeyWrap
	}
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(wrapped)
	if err != nil {
		return nil, ErrRelayKeyWrap
	}
	key, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], relayWrapAD(permit))
	if err != nil || len(key) != relaySigningKeySize {
		return nil, ErrRelayKeyWrap
	}
	return key, nil
}
