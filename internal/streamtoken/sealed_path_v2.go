package streamtoken

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"strings"
)

// An Ed25519 stream token is verified by one proxy that does not hold the
// shared secret, so its media path is sealed for that proxy alone: AES-256-GCM
// under a key derived from the proxy's own node key. The signing key id, the
// session id, the play method and the proxy id are the additional data, so a
// sealed path opens only in a token with the same kid, session, operation and
// egress proxy, and only with that proxy's key. The info label is distinct
// from the v1 path label and the node request labels in nodeauth, so the
// derived key is used for nothing else.
const (
	mediaPathV2KeyInfo = "silo/stream-token-media-path/v2"
	mediaPathV2ADLabel = "silo-stream-token-media-path-v2"
)

// ErrNoProxyKey reports that the node key a v2 sealed path needs is missing.
var ErrNoProxyKey = errors.New("stream token: proxy node key is not available")

// pathBinding is what a v2 sealed path is bound to besides the proxy's key.
type pathBinding struct {
	kid       string
	sessionID string
	method    string
	proxyID   int
}

func mediaPathV2AEAD(nodeKey string) (cipher.AEAD, error) {
	if strings.TrimSpace(nodeKey) == "" {
		return nil, ErrNoProxyKey
	}
	key, err := hkdf.Key(sha256.New, []byte(nodeKey), nil, mediaPathV2KeyInfo, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// additionalData encodes the binding with length prefixes, so no two
// bindings encode alike.
func (b pathBinding) additionalData() []byte {
	ad := make([]byte, 0, len(mediaPathV2ADLabel)+len(b.kid)+len(b.sessionID)+len(b.method)+33)
	ad = append(ad, mediaPathV2ADLabel...)
	ad = append(ad, 0)
	for _, field := range []string{b.kid, b.sessionID, b.method} {
		ad = binary.BigEndian.AppendUint64(ad, uint64(len(field)))
		ad = append(ad, field...)
	}
	return binary.BigEndian.AppendUint64(ad, uint64(b.proxyID)) //nolint:gosec // proxyID is checked positive by every caller
}

// sealMediaPathV2 encrypts path for b.proxyID as base64url(nonce ||
// ciphertext). The 96-bit nonce is random; one proxy key seals far fewer than
// the 2^32 paths GCM allows per key before a rotation.
func sealMediaPathV2(path, nodeKey string, b pathBinding) (string, error) {
	if b.proxyID <= 0 {
		return "", ErrProxyBinding
	}
	aead, err := mediaPathV2AEAD(nodeKey)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nonce, nonce, []byte(path), b.additionalData())
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func openMediaPathV2(sealed, nodeKey string, b pathBinding) (string, error) {
	if b.proxyID <= 0 {
		return "", ErrProxyBinding
	}
	aead, err := mediaPathV2AEAD(nodeKey)
	if err != nil {
		return "", err
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(sealed)
	if err != nil || len(data) < aead.NonceSize()+aead.Overhead() {
		return "", errSealedMediaPath
	}
	path, err := aead.Open(nil, data[:aead.NonceSize()], data[aead.NonceSize():], b.additionalData())
	if err != nil {
		return "", errSealedMediaPath
	}
	return string(path), nil
}
