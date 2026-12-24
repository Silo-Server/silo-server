package artworkurl

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestJobArtifactSignerRoutesAndVerifies(t *testing.T) {
	signer := NewJobArtifactSigner("test-secret", 15*time.Minute)
	now := time.Now()
	raw, expires := signer.SignFor("job-abc", now, 15*time.Minute)
	if !strings.HasPrefix(raw, "/api/v2/admin/jobs/job-abc/artifact?") {
		t.Fatalf("route = %s", raw)
	}
	if !expires.After(now) {
		t.Fatalf("expiry %s is not in the future", expires)
	}
	exp, sig := queryOf(t, raw)
	if err := signer.Verify("job-abc", exp, sig, now); err != nil {
		t.Fatal(err)
	}
	// A capability for one job must not open another's artifact.
	if err := signer.Verify("job-xyz", exp, sig, now); err == nil {
		t.Fatal("signature for one job verified another")
	}
	if err := signer.Verify("job-abc", exp, sig, expires.Add(time.Second)); err == nil {
		t.Fatal("expired capability accepted")
	}
}

func queryOf(t *testing.T, raw string) (int64, string) {
	t.Helper()
	_, query, ok := strings.Cut(raw, "?")
	if !ok {
		t.Fatalf("no query in %s", raw)
	}
	var exp int64
	var sig string
	for _, part := range strings.Split(query, "&") {
		key, value, _ := strings.Cut(part, "=")
		switch key {
		case "exp":
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			exp = parsed
		case "sig":
			sig = value
		}
	}
	if exp == 0 || sig == "" {
		t.Fatalf("missing exp/sig in %s", raw)
	}
	return exp, sig
}
