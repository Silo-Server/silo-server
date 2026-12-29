package artworkurl

import (
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"
)

// testHex64 stands for the 64-hex encoded-bytes revision that catalog art and
// admin uploads carry in their file names.
const testHex64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestSignerRejectsWrongSecretAndExpiryTamper(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 7, 0, 0, time.UTC)
	signer := NewSigner("secret", time.Hour)
	path, exp := signer.Sign("a.webp", now)
	parsed, err := url.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	sig := parsed.Query().Get("sig")
	if err := NewSigner("other", time.Hour).Verify("a.webp", exp.Unix(), sig, now); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("wrong secret: %v", err)
	}
	if err := signer.Verify("a.webp", exp.Add(time.Minute).Unix(), sig, now); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("tampered expiry: %v", err)
	}
}

// In local mode a versioned key keeps one URL for the 72-hour window on every
// replica, and the URL works for the Grace past the window.
func TestSignerHoldsVersionedURLForTheWindow(t *testing.T) {
	const key = "tmdb/movies/550/poster/w500." + testHex64 + ".webp"
	a, b := NewSigner("secret", 4*time.Hour), NewSigner("secret", 4*time.Hour)
	// Truncating by a literal 72 hours lands on a UTC midnight.
	start := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC).Truncate(72 * time.Hour)
	wantExpiry := start.Add(72*time.Hour + 4*time.Hour)

	first, expiry := a.Sign(key, start)
	if !expiry.Equal(wantExpiry) {
		t.Fatalf("expiry = %s, want window start + 72h + 4h = %s", expiry, wantExpiry)
	}
	for _, offset := range []time.Duration{0, time.Hour, 72*time.Hour - time.Second} {
		now := start.Add(offset)
		for name, signer := range map[string]*Signer{"first replica": a, "second replica": b} {
			got, exp := signer.Sign(key, now)
			if got != first {
				t.Errorf("%s at start+%s: URL changed inside the window", name, offset)
			}
			if !exp.Equal(wantExpiry) {
				t.Errorf("%s at start+%s: expiry = %s, want %s", name, offset, exp, wantExpiry)
			}
		}
	}
	if next, _ := a.Sign(key, start.Add(72*time.Hour)); next == first {
		t.Error("URL did not change in the next window")
	}
}

func TestSignedKeyAcceptsOnlyItsOwnValidURLs(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	signer := NewSigner("secret", time.Hour)
	key := "uploads/a b#c?d%25.webp"
	signed, exp := signer.Sign(key, now)
	if got, ok := signer.SignedKey(signed, now); !ok || got != key {
		t.Fatalf("SignedKey(%s) = %q, %v", signed, got, ok)
	}

	other, _ := NewSigner("other", time.Hour).Sign(key, now)
	artifact, _ := NewJobArtifactSigner("secret", time.Hour).Sign("job-1", now)
	for name, rawURL := range map[string]string{
		"expired":        signed,
		"other secret":   other,
		"other domain":   artifact,
		"tampered key":   strings.Replace(signed, "uploads/", "uploadz/", 1),
		"absolute":       "https://cdn.example" + signed,
		"invalid key":    strings.Replace(signed, "uploads/", "../", 1),
		"not a URL":      "%zz",
		"missing expiry": strings.Split(signed, "?")[0],
	} {
		at := now
		if name == "expired" {
			at = exp
		}
		if got, ok := signer.SignedKey(rawURL, at); ok {
			t.Errorf("%s: SignedKey(%s) = %q, want rejection", name, rawURL, got)
		}
	}
}

// The artwork signer never signs, and never accepts, a key under a namespace
// that shares a local root with artwork but is not artwork: a backup's
// database dump, a diagnostic bundle, a job artifact. Other signers (job
// artifacts, backup objects) sign their own keys as before.
func TestArtworkSignerRefusesOperationalKeys(t *testing.T) {
	s := NewSigner("secret", time.Hour)
	now := time.Now()
	for _, key := range []string{"backups/server/20261102t040000z/db.dump", "/backups/x", "diagnostics/1/report.tar.gz", "catalog-seeds/a.json"} {
		if u, _ := s.Sign(key, now); u != "" {
			t.Errorf("signed %s as artwork: %s", key, u)
		}
		exp := now.Add(time.Hour).Unix()
		// A signature made as if the key were artwork is refused too.
		if err := s.Verify(key, exp, s.signature(key, exp), now); !errors.Is(err, ErrRefusedKey) {
			t.Errorf("verifying %s = %v, want ErrRefusedKey", key, err)
		}
	}
	if u, _ := s.Sign("local/movies/m1/abcd1234/poster/original.r1.jpg", now); u == "" {
		t.Error("an artwork key was refused")
	}
	if u, _ := NewBackupObjectSigner("secret", time.Hour).Sign(BackupObjectKey("20261102t040000z", "db.dump"), now); u == "" {
		t.Error("the backup object signer refused its own key")
	}
}
