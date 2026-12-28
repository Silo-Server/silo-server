package delivery_test

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/delivery"
)

// TestAGrantNamesOneSessionAndNothingElse issues grants and verifies them
// back, then tries every way a grant could be made or reused for something
// it was not issued for: one byte changed anywhere, cut short, made longer,
// another session's MAC on this id, the empty text, another spelling of
// the same bytes, and a grant from a server with another signing secret.
func TestAGrantNamesOneSessionAndNothingElse(t *testing.T) {
	grants := delivery.NewGrants(func() string { return "first-secret" })
	a, err := grants.Issue("3f2b6c1e-6a0f-4b8e-9a5d-0c1d2e3f4a5b")
	if err != nil {
		t.Fatal(err)
	}
	b, err := grants.Issue("7c9d0e1f-2a3b-4c5d-8e6f-7a8b9c0d1e2f")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := grants.Verify(a); err != nil || got != "3f2b6c1e-6a0f-4b8e-9a5d-0c1d2e3f4a5b" {
		t.Fatalf("Verify(own grant) = %q, %v", got, err)
	}
	if strings.ContainsAny(a, "/?#%+=") {
		t.Fatalf("a grant is not one path element as it is: %q", a)
	}

	refused := map[string]string{"empty": "", "cut short": a[:len(a)-1], "made longer": a + "A", "half": a[:len(a)/2],
		"a line feed inside": a[:10] + "\n" + a[10:], "a carriage return inside": a[:20] + "\r" + a[20:], "a line end at the end": a + "\r\n",
		"not base64": strings.Repeat("!", len(a)), "overlong": strings.Repeat("A", delivery.MaxGrantLen+4)}
	for i := range a {
		flipped := []byte(a)
		if flipped[i] == 'A' {
			flipped[i] = 'B'
		} else {
			flipped[i] = 'A'
		}
		refused[fmt.Sprintf("byte %d changed", i)] = string(flipped)
	}
	// Session b's MAC on session a's id.
	rawA, _ := base64.RawURLEncoding.DecodeString(a)
	rawB, _ := base64.RawURLEncoding.DecodeString(b)
	refused["another session's MAC"] = base64.RawURLEncoding.EncodeToString(append(append([]byte{}, rawA[:len(rawA)-32]...), rawB[len(rawB)-32:]...))
	// The same bytes spelled with non-zero trailing bits.
	last := a[len(a)-1]
	for _, c := range "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_" {
		if byte(c) != last {
			if raw, err := base64.RawURLEncoding.DecodeString(a[:len(a)-1] + string(c)); err == nil && string(raw) == string(rawA) {
				refused["another spelling"] = a[:len(a)-1] + string(c)
			}
		}
	}
	for name, grant := range refused {
		if id, err := grants.Verify(grant); !errors.Is(err, livetv.ErrNotFound) {
			t.Errorf("%s: Verify = %q, %v; want not found", name, id, err)
		}
	}

	other := delivery.NewGrants(func() string { return "second-secret" })
	if _, err := other.Verify(a); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("another installation's grant verified: %v", err)
	}
	if _, err := delivery.NewGrants(func() string { return "" }).Issue("x"); !errors.Is(err, livetv.ErrNotAvailable) {
		t.Errorf("Issue without a secret: %v", err)
	}
	if _, err := grants.Issue(strings.Repeat("x", livetv.MaxIDBytes+1)); err == nil {
		t.Error("Issue took an id past livetv.MaxIDBytes")
	}
	long, err := grants.Issue(strings.Repeat("x", livetv.MaxIDBytes))
	if err != nil || len(long) > delivery.MaxGrantLen {
		t.Errorf("the longest id: %d bytes, %v", len(long), err)
	}
}

// TestARotatedSecretEndsEveryGrant: the key follows the secret it is read
// from, as a rotated signing secret signs out every login session.
func TestARotatedSecretEndsEveryGrant(t *testing.T) {
	secret := "before"
	grants := delivery.NewGrants(func() string { return secret })
	grant, err := grants.Issue("s1")
	if err != nil {
		t.Fatal(err)
	}
	secret = "after"
	if _, err := grants.Verify(grant); !errors.Is(err, livetv.ErrNotFound) {
		t.Fatalf("a grant of the old secret: %v", err)
	}
	again, _ := grants.Issue("s1")
	if id, err := grants.Verify(again); err != nil || id != "s1" {
		t.Fatalf("a grant of the new secret: %q, %v", id, err)
	}
}
