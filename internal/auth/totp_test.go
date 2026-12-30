package auth

import (
	"testing"
	"time"
)

// The RFC 6238 test vectors (SHA-1), cut to the six digits apps show.
func TestTOTPMatchesRFC6238(t *testing.T) {
	const secret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" // "12345678901234567890"
	for at, code := range map[int64]string{
		59: "287082", 1111111109: "081804", 1111111111: "050471", 1234567890: "005924", 2000000000: "279037", 20000000000: "353130",
	} {
		now := time.Unix(at, 0)
		step, ok, err := matchTOTP(secret, code, now, 0)
		if err != nil || !ok || step != at/30 {
			t.Fatalf("at %d: step %d, %v, %v", at, step, ok, err)
		}
		for offset, want := range map[time.Duration]bool{-30 * time.Second: true, 30 * time.Second: true, -90 * time.Second: false, 90 * time.Second: false} {
			if _, ok, _ := matchTOTP(secret, code, now.Add(offset), 0); ok != want {
				t.Fatalf("code of %d at offset %s: matched %v, want %v", at, offset, ok, want)
			}
		}
		if _, ok, _ := matchTOTP(secret, code, now, step); ok {
			t.Fatalf("the code of %d matched after its step was used", at)
		}
	}
}

func TestTOTPURIEscapesNames(t *testing.T) {
	got := totpURI("ABC", "Movies & more", "a b@example.test")
	want := "otpauth://totp/Movies%20&%20more:a%20b@example.test?secret=ABC&issuer=Movies%20%26%20more"
	if got != want {
		t.Fatalf("uri = %s, want %s", got, want)
	}
}
