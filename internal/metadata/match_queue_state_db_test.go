package metadata

import (
	"strings"
	"testing"
)

func TestBoundedMatchFailureMessageRedactsAndLimits(t *testing.T) {
	t.Parallel()
	message := "provider failed?api_key=secret&token=also-secret " + strings.Repeat("x", 1200)
	got := boundedMatchFailureMessage(message)
	if strings.Contains(got, "secret") {
		t.Fatalf("failure message leaked a secret: %q", got)
	}
	if len([]rune(got)) != 1000 {
		t.Fatalf("failure message length = %d, want 1000", len([]rune(got)))
	}
}

func TestBoundedMatchFailureMessageRedactsHeaderAndBearerForms(t *testing.T) {
	t.Parallel()
	got := boundedMatchFailureMessage("Authorization: Bearer secret-token; password: hunter2")
	for _, secret := range []string{"secret-token", "hunter2"} {
		if strings.Contains(got, secret) {
			t.Fatalf("failure message leaked %q: %q", secret, got)
		}
	}
}
