package streamtoken

import (
	"encoding/base64"
	"errors"
	"testing"
	"time"
)

func TestDeliveryProofBindsProxySessionAndExpiry(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	expires := t0.Add(time.Hour)
	proof, err := SignDeliveryProof(testSharedKey, testProxyA, testSessionID, expires)
	if err != nil {
		t.Fatal(err)
	}
	if len(proof) > 64 {
		t.Fatalf("proof is %d characters; it rides in every token and report", len(proof))
	}
	if err := VerifyDeliveryProof(testSharedKey, proof, testProxyA, testSessionID, expires); err != nil {
		t.Fatalf("at its expiry second: %v", err)
	}
	refused := map[string]error{
		"another proxy":   VerifyDeliveryProof(testSharedKey, proof, testProxyB, testSessionID, t0),
		"another session": VerifyDeliveryProof(testSharedKey, proof, testProxyA, "session-2", t0),
		"another secret":  VerifyDeliveryProof("another-shared-secret", proof, testProxyA, testSessionID, t0),
		"expired":         VerifyDeliveryProof(testSharedKey, proof, testProxyA, testSessionID, expires.Add(time.Second)),
		"empty":           VerifyDeliveryProof(testSharedKey, "", testProxyA, testSessionID, t0),
		"truncated":       VerifyDeliveryProof(testSharedKey, proof[:len(proof)-2], testProxyA, testSessionID, t0),
		"line break":      VerifyDeliveryProof(testSharedKey, proof[:10]+"\n"+proof[10:], testProxyA, testSessionID, t0),
		"padded":          VerifyDeliveryProof(testSharedKey, proof+"=", testProxyA, testSessionID, t0),
		"no proxy":        VerifyDeliveryProof(testSharedKey, proof, 0, testSessionID, t0),
	}
	for name, err := range refused {
		if !errors.Is(err, ErrDeliveryProof) {
			t.Errorf("%s = %v, want ErrDeliveryProof", name, err)
		}
	}

	// A later expiry cannot be written into a proof: the expiry is signed.
	raw, err := base64.RawURLEncoding.DecodeString(proof)
	if err != nil {
		t.Fatal(err)
	}
	raw[7]++
	if err := VerifyDeliveryProof(testSharedKey, base64.RawURLEncoding.EncodeToString(raw), testProxyA, testSessionID, t0); !errors.Is(err, ErrDeliveryProof) {
		t.Fatalf("a proof with its expiry moved = %v, want ErrDeliveryProof", err)
	}

	// The proof's key is its own: it is not the HS256 signing key, and a
	// proof cannot be made or checked without the shared secret.
	if _, err := SignDeliveryProof("", testProxyA, testSessionID, expires); !errors.Is(err, ErrNoSecret) {
		t.Fatalf("signing without a secret = %v, want ErrNoSecret", err)
	}
	if err := VerifyDeliveryProof(" ", proof, testProxyA, testSessionID, t0); !errors.Is(err, ErrNoSecret) {
		t.Fatalf("verifying without a secret = %v, want ErrNoSecret", err)
	}
	for name, sign := range map[string]func() (string, error){
		"no proxy":   func() (string, error) { return SignDeliveryProof(testSharedKey, 0, testSessionID, expires) },
		"no session": func() (string, error) { return SignDeliveryProof(testSharedKey, testProxyA, "", expires) },
		"no expiry": func() (string, error) {
			return SignDeliveryProof(testSharedKey, testProxyA, testSessionID, time.Time{})
		},
	} {
		if proof, err := sign(); err == nil || proof != "" {
			t.Errorf("%s: signed %q", name, proof)
		}
	}
}

// Session ids are length-prefixed, so a proof for one (proxy, session) pair
// is not a proof for a pair that concatenates to the same bytes.
func TestDeliveryProofFieldsDoNotRunTogether(t *testing.T) {
	expires := time.Now().Add(time.Hour)
	proof, err := SignDeliveryProof(testSharedKey, 1, "2session", expires)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyDeliveryProof(testSharedKey, proof, 12, "session", time.Now()); !errors.Is(err, ErrDeliveryProof) {
		t.Fatalf("a proof for (1, 2session) verified for (12, session): %v", err)
	}
}
