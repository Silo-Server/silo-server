package auth_test

import (
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/golang-jwt/jwt/v5"
)

const testSecret = "super-secret-test-key-for-jwt-testing"

func newTestJWTService() *auth.JWTService {
	return auth.NewJWTService(testSecret, 15*time.Minute, 7*24*time.Hour)
}

func TestJWT_ExpiredToken(t *testing.T) {
	// Create a service with a negative expiry so tokens are immediately expired.
	svc := auth.NewJWTService(testSecret, -1*time.Second, -1*time.Second)

	token, err := svc.GenerateAccessToken(1, "user", "sess-expired")
	if err != nil {
		t.Fatalf("GenerateAccessToken() error: %v", err)
	}

	_, err = svc.ValidateToken(token)
	if err == nil {
		t.Fatal("ValidateToken() should return error for expired token")
	}
}

func TestJWT_TamperedToken(t *testing.T) {
	svc := newTestJWTService()

	token, err := svc.GenerateAccessToken(1, "user", "sess-tamper")
	if err != nil {
		t.Fatalf("GenerateAccessToken() error: %v", err)
	}

	// Tamper with the token by flipping a bit in the middle of the signature.
	//
	// Not the last character: an HMAC-SHA256 signature is 32 bytes, so its
	// base64url encoding is 43 characters and the last one carries only four
	// significant bits. U, V, W and X all decode to the same trailing byte, so
	// overwriting the last character with "X" left roughly one token in
	// sixteen byte-identical and validly signed — a real 6% flake, measured
	// over 50k distinct signatures.
	middle := len(token) - 20
	flipped := byte('A')
	if token[middle] == flipped {
		flipped = 'B'
	}
	tampered := token[:middle] + string(flipped) + token[middle+1:]

	_, err = svc.ValidateToken(tampered)
	if err == nil {
		t.Fatal("ValidateToken() should return error for tampered token")
	}
}

func TestJWT_WrongSigningMethod(t *testing.T) {
	// Create a token using RSA-style "none" algorithm trick.
	// We construct a token with alg=none to ensure the validator rejects it.
	claims := jwt.MapClaims{
		"user_id":    1,
		"role":       "admin",
		"session_id": "sess-none",
		"token_type": auth.TokenTypeAccess,
		"exp":        time.Now().Add(1 * time.Hour).Unix(),
		"iat":        time.Now().Unix(),
	}
	unsignedToken := jwt.NewWithClaims(jwt.SigningMethodNone, claims)
	tokenStr, err := unsignedToken.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatalf("creating unsigned token: %v", err)
	}

	svc := newTestJWTService()
	_, err = svc.ValidateToken(tokenStr)
	if err == nil {
		t.Fatal("ValidateToken() should reject token with 'none' signing method")
	}
}
