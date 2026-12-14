package s3client

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

const windowTestKey = "tmdb/movie/1/poster/w500.0123abcd.webp"

func windowTestConfig() BucketConfig {
	return BucketConfig{Endpoint: "https://s3.example.test", Region: "us-east-1", Bucket: "silo", AccessKey: "k", SecretKey: "s", PathStyle: true}
}

// presignedValidity reads the signing time and lifetime a SigV4 URL carries.
func presignedValidity(t *testing.T, raw string) (time.Time, time.Duration) {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := time.Parse("20060102T150405Z", parsed.Query().Get("X-Amz-Date"))
	if err != nil {
		t.Fatal(err)
	}
	seconds, err := strconv.Atoi(parsed.Query().Get("X-Amz-Expires"))
	if err != nil {
		t.Fatal(err)
	}
	return signed, time.Duration(seconds) * time.Second
}

// Clients and CDNs cache images by full URL. Over a simulated day of
// per-minute resolves, a day-long window keeps at most two presigned URLs (one
// UTC midnight rollover), a second replica mints the same URL, and every URL
// stays valid for at least the requested expiry.
func TestPresignGetURLAtHoldsPresignedURLForTheWindow(t *testing.T) {
	ctx := context.Background()
	a, b := NewClient(windowTestConfig()), NewClient(windowTestConfig())
	const expiry, window = 4 * time.Hour, 24 * time.Hour
	start := time.Date(2026, 1, 2, 3, 7, 0, 0, time.UTC)
	distinct := map[string]bool{}
	for i := range 24 * 60 {
		now := start.Add(time.Duration(i) * time.Minute)
		u, expires, err := a.PresignGetURLAt(ctx, "silo", windowTestKey, now, expiry, window)
		if err != nil {
			t.Fatal(err)
		}
		replica, _, err := b.PresignGetURLAt(ctx, "silo", windowTestKey, now.Add(20*time.Second), expiry, window)
		if err != nil {
			t.Fatal(err)
		}
		if replica != u {
			t.Fatalf("replicas disagree at %s:\n%s\n%s", now, u, replica)
		}
		signed, lifetime := presignedValidity(t, u)
		if !signed.Add(lifetime).Equal(expires) {
			t.Fatalf("reported expiry %s, URL expires %s", expires, signed.Add(lifetime))
		}
		if remaining := expires.Sub(now); remaining < expiry {
			t.Fatalf("remaining lifetime %s at %s", remaining, now)
		}
		distinct[u] = true
	}
	t.Logf("distinct presigned URLs over a day of per-minute resolves: %d", len(distinct))
	if len(distinct) > 2 {
		t.Fatalf("presigned URL took %d values in a day, want at most 2", len(distinct))
	}
}

// tokenIssuedAt reads the issuance time a Cloudflare token URL carries: the
// token parameter is "<unix seconds>-<signature>".
func tokenIssuedAt(t *testing.T, raw string) int64 {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	stamp, _, ok := strings.Cut(parsed.Query().Get("verify"), "-")
	if !ok {
		t.Fatalf("no token in %s", raw)
	}
	issued, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return issued
}

func tokenTestConfig(tokenSeconds int) BucketConfig {
	cfg := windowTestConfig()
	cfg.PublicEndpoint, cfg.URLAuth, cfg.TokenSecret, cfg.TokenTTL = "https://cdn.example.test", URLAuthCloudflareToken, "secret", tokenSeconds
	return cfg
}

// In token mode the issuance window is the larger of the token lifetime minus
// the expiry and a quarter of the lifetime, capped at the requested window. Over
// four days of samples every client issues at the start of that window, and a
// second client agrees.
func TestPresignGetURLAtTokenWindowByLifetime(t *testing.T) {
	ctx := context.Background()
	const expiry = 4 * time.Hour
	start := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name         string
		tokenSeconds int
		window       time.Duration
		want         time.Duration // the issuance window; zero issues at now
	}{
		{"default 3 h token", 10800, 72 * time.Hour, 45 * time.Minute},
		{"4 h token", 14400, 72 * time.Hour, time.Hour},
		{"one second over 4 h", 14401, 72 * time.Hour, 14401 * time.Second / 4},
		{"5 h 20 min token", 19200, 72 * time.Hour, 80 * time.Minute},
		{"one second over 5 h 20 min", 19201, 72 * time.Hour, 4801 * time.Second},
		{"6 h token", 21600, 72 * time.Hour, 2 * time.Hour},
		{"3 days 4 h token", 273600, 72 * time.Hour, 72 * time.Hour},
		{"a short window caps the issuance window", 10800, 15 * time.Minute, 15 * time.Minute},
		{"no window issues at now", 10800, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := NewClient(tokenTestConfig(tc.tokenSeconds)), NewClient(tokenTestConfig(tc.tokenSeconds))
			tokenLifetime := time.Duration(tc.tokenSeconds) * time.Second
			for i := range 75 {
				now := start.Add(time.Duration(i) * 77 * time.Minute)
				u, expires, err := a.PresignGetURLAt(ctx, "silo", windowTestKey, now, expiry, tc.window)
				if err != nil {
					t.Fatal(err)
				}
				// Truncate with a zero duration returns now unchanged.
				issued := now.Truncate(tc.want)
				if got := tokenIssuedAt(t, u); got != issued.Unix() {
					t.Fatalf("at %s: issued at %d, want %d (window %s)", now, got, issued.Unix(), tc.want)
				}
				if want := issued.Add(tokenLifetime); !expires.Equal(want) {
					t.Fatalf("at %s: expiry %s, want issue time + token lifetime = %s", now, expires, want)
				}
				if replica, _, err := b.PresignGetURLAt(ctx, "silo", windowTestKey, now, expiry, tc.window); err != nil {
					t.Fatal(err)
				} else if replica != u {
					t.Fatalf("at %s: replicas disagree:\n%s\n%s", now, u, replica)
				}
			}
		})
	}
}

// In SigV4 mode the window and expiry arithmetic is unchanged at the new window
// sizes, and this test guards it.
func TestPresignGetURLAtSigV4WindowAndExpiry(t *testing.T) {
	ctx := context.Background()
	a, b := NewClient(windowTestConfig()), NewClient(windowTestConfig())
	presign := func(c *Client, now time.Time, expiry, window time.Duration) string {
		t.Helper()
		u, _, err := c.PresignGetURLAt(ctx, "silo", windowTestKey, now, expiry, window)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	// Truncating by a literal 72 hours lands on a UTC midnight.
	start := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC).Truncate(72 * time.Hour)

	t.Run("72 hour window", func(t *testing.T) {
		first := presign(a, start.Add(time.Hour), 4*time.Hour, 72*time.Hour)
		for _, offset := range []time.Duration{0, 36 * time.Hour, 72*time.Hour - time.Second} {
			if got := presign(b, start.Add(offset), 4*time.Hour, 72*time.Hour); got != first {
				t.Fatalf("URL changed at start+%s", offset)
			}
		}
		signed, lifetime := presignedValidity(t, first)
		if !signed.Equal(start) || lifetime != 273600*time.Second {
			t.Fatalf("signed at %s for %s, want %s for 273600s", signed, lifetime, start)
		}
		if next := presign(a, start.Add(72*time.Hour), 4*time.Hour, 72*time.Hour); next == first {
			t.Fatal("URL did not change in the next window")
		}
	})

	t.Run("15 minute window", func(t *testing.T) {
		bucket := start.Add(time.Hour)
		first := presign(a, bucket.Add(time.Minute), 6*time.Hour, 15*time.Minute)
		if got := presign(b, bucket.Add(14*time.Minute), 6*time.Hour, 15*time.Minute); got != first {
			t.Fatal("URL changed inside one bucket")
		}
		if signed, _ := presignedValidity(t, first); !signed.Equal(bucket) {
			t.Fatalf("signed at %s, want the bucket start %s", signed, bucket)
		}
		if got := presign(a, bucket.Add(15*time.Minute), 6*time.Hour, 15*time.Minute); got == first {
			t.Fatal("URL did not change across the bucket boundary")
		}
	})

	t.Run("no window", func(t *testing.T) {
		now := start.Add(time.Hour)
		if presign(a, now, 6*time.Hour, 0) == presign(a, now.Add(time.Second), 6*time.Hour, 0) {
			t.Fatal("two reads one second apart gave the same URL")
		}
		if _, lifetime := presignedValidity(t, presign(a, now, 15*time.Minute, 0)); lifetime != 900*time.Second {
			t.Fatalf("lifetime = %s, want 15m0s", lifetime)
		}
	})
}
