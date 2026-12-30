package s3client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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

// A signature covers the host, so a link for a separate client address must be
// the one a client of that address would sign. The server keeps its endpoint.
func TestPresignGetURLSignsForTheClientAddress(t *testing.T) {
	const clientAddress = "https://images.example.test"
	now := time.Date(2026, 1, 2, 3, 7, 0, 0, time.UTC)
	presign := func(cfg BucketConfig) string {
		t.Helper()
		u, _, err := NewClient(cfg).PresignGetURLAt(context.Background(), "silo", windowTestKey, now, time.Hour, 0)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	separate, native := windowTestConfig(), windowTestConfig()
	separate.Endpoint, separate.SignedEndpoint = "http://minio:9000", clientAddress
	native.Endpoint = clientAddress
	if got, want := presign(separate), presign(native); got != want {
		t.Fatalf("link = %s\nwant %s", got, want)
	}
	if got := NewClient(separate).s3Client.Options().BaseEndpoint; *got != separate.Endpoint {
		t.Fatalf("storage calls go to %s", *got)
	}
}

// Any site can answer 200 on a wrong address, so only the object's own bytes
// prove that signed links work there.
func TestCheckSignedEndpointRequiresTheObject(t *testing.T) {
	want := []byte("silo-storage-check")
	for _, tc := range []struct {
		name, body string
		ok         bool
	}{
		{"the object", string(want), true},
		{"a web page", "<!doctype html><title>Welcome</title>", false},
		{"the object and more", string(want) + "\n", false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, tc.body) }))
		cfg := windowTestConfig()
		cfg.SignedEndpoint = server.URL
		err := NewClient(cfg).CheckSignedEndpoint(t.Context(), "silo", "probe", want)
		server.Close()
		if (err == nil) != tc.ok {
			t.Errorf("%s: error = %v, want ok %t", tc.name, err, tc.ok)
		}
	}
}
