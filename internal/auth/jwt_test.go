package auth_test

import (
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
)

const testSecret = "super-secret-test-key-for-jwt-testing"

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
