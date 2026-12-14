package artworkurl

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/s3client"
)

// testHex64 stands for the 64-hex encoded-bytes revision that catalog art and
// admin uploads carry in their file names.
const testHex64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestSignerRejectsExpiryAndTamper(t *testing.T) {
	s := NewSigner("secret", time.Hour)
	now := time.Now()
	u, exp := s.Sign("a.webp", now)
	sig := strings.Split(strings.Split(u, "sig=")[1], "&")[0]
	if err := s.Verify("b.webp", exp.Unix(), sig, now); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("err=%v", err)
	}
	if err := s.Verify("a.webp", exp.Unix(), sig, exp); !errors.Is(err, ErrExpired) {
		t.Fatalf("expiry err=%v", err)
	}
}

type fakeDirect struct{}

func (fakeDirect) DirectURL(_ context.Context, key string, ttl, _ time.Duration) (string, time.Time, error) {
	if key == "missing" {
		return "", time.Time{}, errors.New("unavailable")
	}
	return "https://example/" + key, time.Now().Add(ttl), nil
}

// Both resolvers report the key they signed, that it is the key asked for, and
// the expiry the issuer gave the link.
func TestResolversReportKeyAndLinkExpiry(t *testing.T) {
	key := "tmdb/movies/550/poster/w500." + testHex64 + ".webp"
	for name, resolver := range map[string]Resolver{
		"server": NewServerResolver(NewSigner("secret", time.Hour)),
		"direct": NewDirectResolver(fakeDirect{}, time.Hour),
	} {
		t.Run(name, func(t *testing.T) {
			ttlResolver, ok := resolver.(TTLResolver)
			if !ok {
				t.Fatalf("%T does not resolve with a lifetime", resolver)
			}
			byLifetime, ok := ttlResolver.ResolveURLFor(t.Context(), key, time.Hour)
			if !ok {
				t.Fatal("ResolveURLFor produced no URL")
			}
			for how, got := range map[string]catalog.ResolvedImageURL{
				"ResolveURLs":   resolver.ResolveURLs(t.Context(), []string{key})[key],
				"ResolveURLFor": byLifetime,
			} {
				if got.URL == "" || got.ExpiresAt == nil {
					t.Fatalf("%s: resolved %+v, want a URL with an expiry", how, got)
				}
				if got.Key != key {
					t.Errorf("%s: Key = %q, want %q", how, got.Key, key)
				}
				if !got.Exact {
					t.Errorf("%s: Exact = false, want true", how)
				}
				if !got.LinkExpiresAt.Equal(*got.ExpiresAt) {
					t.Errorf("%s: LinkExpiresAt = %s, want the issuer's expiry %s", how, got.LinkExpiresAt, *got.ExpiresAt)
				}
			}
		})
	}
}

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

func TestSignerTTL(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		input, want time.Duration
	}{
		// The lifetime plus one URL bucket (15 minutes, or the TTL if shorter).
		// A zero lifetime falls back to the default Grace, 4 hours.
		{"default", 0, 4*time.Hour + 15*time.Minute}, {"minimum", time.Second, 2 * time.Minute}, {"maximum", 48 * time.Hour, 24*time.Hour + 15*time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, exp := NewSigner("secret", tc.input).Sign("a.webp", now)
			if got := exp.Sub(now); got != tc.want {
				t.Fatalf("TTL = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestSignerEscapesKey(t *testing.T) {
	key := "uploads/a b#c?d%25.webp"
	now := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	signer := NewSigner("secret", time.Hour)
	path, exp := signer.Sign(key, now)
	parsed, err := url.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimPrefix(parsed.Path, "/api/v2/artwork/"); got != key {
		t.Fatalf("decoded key = %q, want %q", got, key)
	}
	if parsed.Fragment != "" || len(parsed.Query()) != 2 {
		t.Fatalf("key escaped into URL fields: %s", path)
	}
	if err := signer.Verify(key, exp.Unix(), parsed.Query().Get("sig"), now); err != nil {
		t.Fatal(err)
	}
}

// A key that is not a stable name keeps today's short bucket, and a signer
// lifetime under 15 minutes keeps its own: a library poster is rewritten in
// place, and a legacy avatar has no revision to name its bytes.
func TestSignerMinimumLifetimeAndStableBuckets(t *testing.T) {
	for _, key := range []string{"a.webp", "library-posters/3.webp", "profile-avatars/1/p/w256.webp"} {
		for _, ttl := range []time.Duration{time.Minute, 7 * time.Minute, 15 * time.Minute, 4 * time.Hour} {
			t.Run(key+"/"+ttl.String(), func(t *testing.T) {
				signer := NewSigner("secret", ttl)
				start := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
				bucket := min(15*time.Minute, ttl)
				start = start.Truncate(bucket)
				first, _ := signer.Sign(key, start)
				for _, offset := range []time.Duration{0, bucket / 2, bucket - time.Second} {
					now := start.Add(offset)
					path, exp := signer.Sign(key, now)
					if path != first {
						t.Fatal("URL changed within bucket")
					}
					if remaining := exp.Sub(now); remaining < ttl || remaining > ttl+bucket {
						t.Fatalf("remaining lifetime %s for TTL %s", remaining, ttl)
					}
				}
				next, _ := signer.Sign(key, start.Add(bucket))
				if next == first {
					t.Fatal("URL did not rotate at bucket boundary")
				}
			})
		}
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

// A link held for the Window ends no later than 76 hours after its Window
// starts (the retention of replaced art), whatever Grace the setting names: a
// Grace of 4 hours or less signs as it reads, and a larger one stops at 4 hours.
// A key that takes no Window keeps the Grace it is signed for. The lifetimes are
// literals, so the test fails when the cap or the retention drifts.
func TestWindowLinkGraceIsCappedAtTheRetentionLocally(t *testing.T) {
	// Truncating by a literal 72 hours lands on a UTC midnight.
	start := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC).Truncate(72 * time.Hour)
	for _, key := range []string{
		"tmdb/movies/550/poster/w500." + testHex64 + ".webp",
		"chapter-images/7/3-" + testHex64 + "/w320.webp",
	} {
		for _, tc := range []struct {
			grace time.Duration
			want  time.Duration // from the Window's start to the link's expiry
		}{
			{3 * time.Hour, 75 * time.Hour},
			{4 * time.Hour, 76 * time.Hour},
			{4*time.Hour + time.Minute, 76 * time.Hour},
			{6 * time.Hour, 76 * time.Hour},
			{24 * time.Hour, 76 * time.Hour},
		} {
			t.Run(key+"/"+tc.grace.String(), func(t *testing.T) {
				signer := NewSigner("secret", tc.grace)
				for name, sign := range map[string]func(time.Time) (string, time.Time){
					"Sign":    func(now time.Time) (string, time.Time) { return signer.Sign(key, now) },
					"SignFor": func(now time.Time) (string, time.Time) { return signer.SignFor(key, now, tc.grace) },
				} {
					for _, offset := range []time.Duration{0, 36 * time.Hour, 72*time.Hour - time.Second} {
						_, expiry := sign(start.Add(offset))
						if got := expiry.Sub(start); got != tc.want {
							t.Errorf("%s at start+%s: expiry is start+%s, want start+%s", name, offset, got, tc.want)
						}
					}
				}
			})
		}
	}

	t.Run("a key without a Window keeps its Grace", func(t *testing.T) {
		now := start.Add(7 * time.Minute)
		_, expiry := NewSigner("secret", 24*time.Hour).Sign("library-posters/3.webp", now)
		// The 15-minute bucket starts at start, so the link works for the bucket plus 24 hours.
		if got, want := expiry.Sub(start), 24*time.Hour+15*time.Minute; got != want {
			t.Fatalf("expiry is start+%s, want start+%s", got, want)
		}
	})
}

// The same cap holds on a direct link: a SigV4 link for a key held for the
// Window lives at most 76 hours from its Window's start (X-Amz-Expires is the
// Window plus the Grace), a key without a Window keeps the whole Grace, and
// presigned links carry no response-cache-control parameter. A Cloudflare token
// link is not changed by the cap: its window comes from the token lifetime and
// the requested Grace, and the link ends one token lifetime after it is issued.
func TestWindowLinkGraceIsCappedAtTheRetentionOnDirectLinks(t *testing.T) {
	sigv4 := s3client.BucketConfig{Endpoint: "https://s3.example.test", Region: "us-east-1", Bucket: "silo", AccessKey: "k", SecretKey: "s", PathStyle: true}
	const (
		versioned = "tmdb/movies/550/poster/w500." + testHex64 + ".webp"
		poster    = "library-posters/3.webp"
	)
	for _, tc := range []struct {
		grace   time.Duration
		windowX int // X-Amz-Expires of the versioned key, in seconds
	}{
		{3 * time.Hour, 270000},  // 75 hours
		{4 * time.Hour, 273600},  // 76 hours
		{6 * time.Hour, 273600},  // 76 hours
		{24 * time.Hour, 273600}, // 76 hours
	} {
		t.Run("SigV4/"+tc.grace.String(), func(t *testing.T) {
			resolver := NewDirectResolver(blobstore.NewS3(s3client.NewClient(sigv4)), tc.grace)
			expires := func(key string) (string, url.Values) {
				t.Helper()
				resolved, ok := ResolveURLFor(t.Context(), resolver, key, 0)
				if !ok {
					t.Fatalf("no URL for %s", key)
				}
				parsed, err := url.Parse(resolved.URL)
				if err != nil {
					t.Fatal(err)
				}
				return parsed.Query().Get("X-Amz-Expires"), parsed.Query()
			}
			got, query := expires(versioned)
			if want := strconv.Itoa(tc.windowX); got != want {
				t.Errorf("X-Amz-Expires for a key held for the Window = %q, want %q", got, want)
			}
			if query.Has("response-cache-control") {
				t.Errorf("a presigned link carries response-cache-control: %v", query)
			}
			// A library poster takes no Window: its link works for the whole Grace.
			if got, want := firstOf(expires(poster)), strconv.Itoa(int(tc.grace/time.Second)); got != want {
				t.Errorf("X-Amz-Expires for a key without a Window = %q, want %q", got, want)
			}
		})
	}

	t.Run("Cloudflare token links are not changed", func(t *testing.T) {
		token := sigv4
		token.PublicEndpoint, token.URLAuth, token.TokenSecret, token.TokenTTL = "https://cdn.example.test", s3client.URLAuthCloudflareToken, "secret", 259200
		resolver := NewDirectResolver(blobstore.NewS3(s3client.NewClient(token)), 24*time.Hour)
		synctest.Test(t, func(t *testing.T) {
			resolved, ok := ResolveURLFor(t.Context(), resolver, "tmdb/movies/550/poster/w500."+testHex64+".webp", 0)
			if !ok || resolved.ExpiresAt == nil {
				t.Fatal("no URL")
			}
			// A 72-hour token lifetime with a 24-hour Grace issues at the
			// larger of 72h-24h = 48h and 72h/4 = 18h, so the link is issued at
			// the last 48-hour boundary and ends 72 hours later.
			want := time.Now().Truncate(48 * time.Hour).Add(72 * time.Hour)
			if !resolved.ExpiresAt.Equal(want) {
				t.Fatalf("token link expires at %s, want %s", resolved.ExpiresAt, want)
			}
		})
	})
}

func firstOf(first string, _ url.Values) string { return first }

type ttlRecordingDirect struct{}

func (ttlRecordingDirect) DirectURL(_ context.Context, key string, ttl, window time.Duration) (string, time.Time, error) {
	if key == "missing" {
		return "", time.Time{}, errors.New("unavailable")
	}
	return "https://example/" + key + "?ttl=" + ttl.String() + "&window=" + window.String(), time.Now().Add(ttl), nil
}

// The window a direct resolver asks the store for depends on the key's class and
// on the lifetime the caller requested.
func TestDirectResolverWindowByKeyClass(t *testing.T) {
	resolver := NewDirectResolver(ttlRecordingDirect{}, 6*time.Hour)
	const versioned = "tmdb/movies/550/poster/w500." + testHex64 + ".webp"
	for _, tc := range []struct {
		name string
		key  string
		ttl  time.Duration
		want string
	}{
		{"versioned catalog key", versioned, 0, "72h0m0s"},
		{"library poster", "library-posters/3.webp", 0, "0s"},
		{"legacy key", "tmdb/movies/550/poster/w500.webp", 0, "15m0s"},
		{"legacy avatar", "profile-avatars/1/p/w256.webp", 0, "0s"},
		{"versioned avatar", "profile-avatars/1/p/" + testHex64 + "/w256.webp", 0, "72h0m0s"},
		{"versioned key at a shorter lifetime", versioned, 15 * time.Minute, "0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved, ok := ResolveURLFor(t.Context(), resolver, tc.key, tc.ttl)
			if !ok {
				t.Fatal("no URL")
			}
			parsed, err := url.Parse(resolved.URL)
			if err != nil {
				t.Fatal(err)
			}
			if got := parsed.Query().Get("window"); got != tc.want {
				t.Fatalf("window = %q, want %q (URL %s)", got, tc.want, resolved.URL)
			}
		})
	}
}

// The window by key class also holds on the production signer. S3.DirectURL reads
// the clock, so the test runs in a synctest bubble and moves the bubble's clock
// between reads. The clients are built before the bubble starts.
func TestDirectResolverRealSignerByKeyClass(t *testing.T) {
	sigv4 := s3client.BucketConfig{Endpoint: "https://s3.example.test", Region: "us-east-1", Bucket: "silo", AccessKey: "k", SecretKey: "s", PathStyle: true}
	token := sigv4
	token.PublicEndpoint, token.URLAuth, token.TokenSecret, token.TokenTTL = "https://cdn.example.test", s3client.URLAuthCloudflareToken, "secret", 10800
	const (
		legacy    = "tmdb/movies/550/poster/w500.webp"
		poster    = "library-posters/3.webp"
		versioned = "tmdb/movies/550/poster/w500." + testHex64 + ".webp"
	)
	for _, mode := range []struct {
		name string
		cfg  s3client.BucketConfig
	}{{"SigV4", sigv4}, {"Cloudflare token", token}} {
		t.Run(mode.name, func(t *testing.T) {
			resolver := NewDirectResolver(blobstore.NewS3(s3client.NewClient(mode.cfg)), 6*time.Hour)
			synctest.Test(t, func(t *testing.T) {
				// The first 72-hour boundary at or after the bubble's start; 72
				// hours is a multiple of the 15-minute bucket.
				base := time.Now().Truncate(72 * time.Hour)
				if base.Before(time.Now()) {
					base = base.Add(72 * time.Hour)
				}
				at := func(offset time.Duration) {
					time.Sleep(time.Until(base.Add(offset))) //nolint:forbidigo // Inside a synctest bubble this only advances the fake clock to the sample time.
				}
				read := func(key string, ttl time.Duration) string {
					t.Helper()
					resolved, ok := ResolveURLFor(t.Context(), resolver, key, ttl)
					if !ok {
						t.Fatalf("no URL for %s", key)
					}
					return resolved.URL
				}

				// A legacy key: one URL inside a 15-minute bucket, a new one after it.
				at(time.Minute)
				first := read(legacy, 0)
				at(10 * time.Minute)
				if got := read(legacy, 0); got != first {
					t.Errorf("legacy key changed URL inside one 15-minute bucket:\n%s\n%s", first, got)
				}
				at(16 * time.Minute)
				if got := read(legacy, 0); got == first {
					t.Error("legacy key kept its URL across the bucket boundary")
				}

				// A library poster is rewritten in place: a read a second later
				// gets a new URL.
				at(20 * time.Minute)
				posterFirst := read(poster, 0)
				at(20*time.Minute + time.Second)
				if got := read(poster, 0); got == posterFirst {
					t.Error("library poster kept its URL for a second read one second later")
				}

				if mode.cfg.URLAuth != "" {
					return
				}
				// SigV4 only: a versioned key keeps one URL across the window, and a
				// 15-minute request gets exactly 15 minutes.
				at(25 * time.Minute)
				versionedFirst := read(versioned, 0)
				for _, offset := range []time.Duration{36 * time.Hour, 71 * time.Hour} {
					at(offset)
					if got := read(versioned, 0); got != versionedFirst {
						t.Errorf("versioned key changed URL at start+%s", offset)
					}
				}
				parsed, err := url.Parse(read(versioned, 15*time.Minute))
				if err != nil {
					t.Fatal(err)
				}
				if got := parsed.Query().Get("X-Amz-Expires"); got != "900" {
					t.Errorf("X-Amz-Expires for a 15-minute request = %q, want 900", got)
				}
			})
		})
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
