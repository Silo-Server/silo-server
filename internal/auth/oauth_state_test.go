package auth

import (
	"strings"
	"testing"
	"time"
)

var testStateSecret = []byte("test-secret-do-not-use-in-prod")

// Another state's payload is valid by itself, so only the signature check can
// refuse it.
func TestVerifyState_RejectsTampered(t *testing.T) {
	expires := time.Now().Add(time.Hour)
	_, signature, _ := strings.Cut(SignState(testStateSecret, StatePayload{Nonce: "n", InstallID: "i", ExpiresAt: expires}), ".")
	payload, _, _ := strings.Cut(SignState(testStateSecret, StatePayload{Nonce: "n", InstallID: "other", ExpiresAt: expires}), ".")
	if _, err := VerifyState(testStateSecret, payload+"."+signature); err == nil {
		t.Error("VerifyState should reject tampered payload")
	}
}

func TestVerifyState_RejectsExpired(t *testing.T) {
	in := StatePayload{Nonce: "n", InstallID: "i", ExpiresAt: time.Now().Add(-time.Minute)}
	signed := SignState(testStateSecret, in)
	if _, err := VerifyState(testStateSecret, signed); err == nil {
		t.Error("VerifyState should reject expired state")
	}
}
