package appkeys

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
)

// SealedReply is an answer only the holder of the request's reply key can
// read. Each field is base64url without padding.
type SealedReply struct {
	// EphemeralKey is the 1,088-byte ML-KEM-768 ciphertext.
	EphemeralKey string `json:"epk"`
	// Nonce is the 12-byte AES-256-GCM nonce.
	Nonce string `json:"nonce"`
	// Ciphertext is the sealed plaintext with the 16-byte tag appended.
	Ciphertext string `json:"ciphertext"`
}

// Seal encapsulates a new shared secret for the request's reply key.
// Only the recipient can open the result. The connection authenticates the server.
func Seal(replyKey *mlkem.EncapsulationKey768, challenge, plaintext []byte) (SealedReply, error) {
	if replyKey == nil || len(challenge) != ChallengeSize {
		return SealedReply{}, errors.New("appkeys: missing reply key or invalid challenge")
	}
	z, e := replyKey.Encapsulate()
	nonce := make([]byte, sealNonceSize)
	rand.Read(nonce)
	return sealWith(z, e, replyKey.Bytes(), nonce, challenge, plaintext)
}

func sealWith(z, e, p, nonce, challenge, plaintext []byte) (SealedReply, error) {
	aead, err := replyCipher(z, e, p, challenge)
	if err != nil {
		return SealedReply{}, err
	}
	return SealedReply{
		EphemeralKey: encoding.EncodeToString(e),
		Nonce:        encoding.EncodeToString(nonce),
		Ciphertext:   encoding.EncodeToString(aead.Seal(nil, nonce, plaintext, nil)),
	}, nil
}

// The KDF binds both the KEM ciphertext E and the recipient key P.
func replyCipher(z, e, p, challenge []byte) (cipher.AEAD, error) {
	input := make([]byte, 0, len(z)+len(e)+len(p))
	input = append(append(append(input, z...), e...), p...)
	key, err := hkdf.Key(sha256.New, input, challenge, ReplyLabel, sealKeySize)
	if err != nil {
		return nil, fmt.Errorf("appkeys: deriving reply key: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("appkeys: reply cipher: %w", err)
	}
	return cipher.NewGCM(block)
}

// Open opens a sealed reply with the reply key's 64-byte seed, as
// the device does. The server never opens one; tests and tools do.
func Open(replyPrivate []byte, challenge []byte, sealed SealedReply) ([]byte, error) {
	priv, err := mlkem.NewDecapsulationKey768(replyPrivate)
	if err != nil {
		return nil, fail(CodeOpenFailed)
	}
	epk, err := decodeB64(sealed.EphemeralKey)
	if err != nil {
		return nil, fail(CodeOpenFailed)
	}
	z, err := priv.Decapsulate(epk)
	if err != nil || len(challenge) != ChallengeSize {
		return nil, fail(CodeOpenFailed)
	}
	nonce, err := decodeB64(sealed.Nonce)
	if err != nil || len(nonce) != sealNonceSize {
		return nil, fail(CodeOpenFailed)
	}
	ciphertext, err := decodeB64(sealed.Ciphertext)
	if err != nil {
		return nil, fail(CodeOpenFailed)
	}
	aead, err := replyCipher(z, epk, priv.EncapsulationKey().Bytes(), challenge)
	if err != nil {
		return nil, fail(CodeOpenFailed)
	}
	plaintext, err := aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, fail(CodeOpenFailed)
	}
	return plaintext, nil
}
