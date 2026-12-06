package artworkurl

import (
	"context"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/s3client"
)

// fixedTimeDirect presigns through the production client at a time the test
// chooses, with the window the resolver passes: it stands in for
// blobstore.S3.DirectURL, which reads the wall clock.
type fixedTimeDirect struct {
	client *s3client.Client
	now    func() time.Time
}

func (d fixedTimeDirect) DirectURL(ctx context.Context, key string, ttl, window time.Duration) (string, time.Time, error) {
	return d.client.PresignGetURLAt(ctx, d.client.Bucket(), key, d.now(), ttl, window)
}

// TestResolvedURLReuseAtMeasurementTimes checks URL reuse with an injected
// clock at four sample times (start, +1 h, past the next UTC midnight, and
// +2 days): over four sample times inside one 72-hour window,
// two replicas hand out one URL per versioned key in each signing mode. Before
// the change the window was one UTC day, so the four times gave three URLs.
func TestResolvedURLReuseAtMeasurementTimes(t *testing.T) {
	// Truncating by a literal 72 hours lands on a UTC midnight.
	windowStart := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC).Truncate(72 * time.Hour)
	first := windowStart.Add(time.Hour)
	samples := []time.Time{
		first,
		first.Add(time.Hour),
		first.Truncate(24 * time.Hour).Add(24*time.Hour + time.Minute), // the next UTC midnight + 1 minute
		first.Add(48 * time.Hour),
	}
	keys := map[string]string{
		"Month catalog key":    "tmdb/movies/550/poster/w500." + testHex64 + ".webp",
		"admin upload key":     "collection-images/c1/poster/w500." + testHex64 + ".webp",
		"versioned avatar key": "profile-avatars/1/p/w256." + testHex64 + ".webp",
	}

	cfg := s3client.BucketConfig{Endpoint: "https://s3.example.test", Region: "us-east-1", Bucket: "silo", AccessKey: "k", SecretKey: "s", PathStyle: true}
	var sampled time.Time
	replica := func() Resolver {
		return NewDirectResolver(fixedTimeDirect{client: s3client.NewClient(cfg), now: func() time.Time { return sampled }}, 6*time.Hour)
	}
	signerA, signerB := NewSigner("secret", 6*time.Hour), NewSigner("secret", 6*time.Hour)
	directA, directB := replica(), replica()

	modes := []struct {
		name string
		urls func(key string, at time.Time) []string
	}{
		{"local signer", func(key string, at time.Time) []string {
			a, _ := signerA.Sign(key, at)
			b, _ := signerB.Sign(key, at)
			return []string{a, b}
		}},
		{"SigV4 resolver", func(key string, at time.Time) []string {
			sampled = at
			a, okA := ResolveURLFor(t.Context(), directA, key, 0)
			b, okB := ResolveURLFor(t.Context(), directB, key, 0)
			if !okA || !okB {
				t.Fatalf("no URL for %s", key)
			}
			return []string{a.URL, b.URL}
		}},
	}
	for _, mode := range modes {
		for class, key := range keys {
			distinct := map[string]bool{}
			for _, at := range samples {
				for _, u := range mode.urls(key, at) {
					distinct[u] = true
				}
			}
			t.Logf("%s, %s: %d distinct URLs at %d sample times on 2 replicas", mode.name, class, len(distinct), len(samples))
			if len(distinct) != 1 {
				t.Errorf("%s, %s: %d distinct URLs inside one 72-hour window, want 1", mode.name, class, len(distinct))
			}
		}
	}
}
