package nodesource

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestOpenRetries429HonoringRetryAfter(t *testing.T) {
	path := writeSource(t, "book.m4b", "audio")
	core := approvedCore(t, path)
	attempts := 0
	opener := quietOpener(func(ctx context.Context, grant string) (*OpenResponse, error) {
		attempts++
		if attempts <= 2 {
			return nil, &StatusError{Op: "open", Status: http.StatusTooManyRequests, RetryAfter: 5 * time.Millisecond}
		}
		return core.open(ctx, grant)
	})
	t.Cleanup(func() { _ = opener.Close() })

	src, err := opener.Open(t.Context(), "dispatched")
	if err != nil {
		t.Fatalf("Open failed after transient 429s: %v", err)
	}
	defer func() { _ = src.Close() }()
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
}

func TestJitteredRenewIntervalBoundedBelowBase(t *testing.T) {
	base := 2 * time.Minute
	minBound := base - base/5
	seenDifferent := false
	first := jitteredRenewInterval(base)
	for range 32 {
		d := jitteredRenewInterval(base)
		if d < minBound || d > base {
			t.Fatalf("jitteredRenewInterval(%v) = %v, outside [%v, %v]", base, d, minBound, base)
		}
		if d != first {
			seenDifferent = true
		}
	}
	if !seenDifferent {
		t.Fatal("jitteredRenewInterval produced identical values across 32 samples")
	}
}
