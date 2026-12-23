package webhooksync

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSanitizeWebhookBodyExcerptJSONRedactsSensitiveFields(t *testing.T) {
	t.Parallel()

	body := []byte(`{"token":"abc","Authorization":"Bearer 123","nested":{"api_key":"secret"},"safe":"ok"}`)
	got := SanitizeWebhookBodyExcerpt("application/json", body)

	for _, forbidden := range []string{"abc", "Bearer 123", "secret"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("expected %q to be redacted from %q", forbidden, got)
		}
	}
	if !strings.Contains(got, `"safe": "ok"`) {
		t.Fatalf("expected safe field to remain visible: %q", got)
	}
}

func TestBuildWebhookRequestLogContextUsesRedactedPathPattern(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest("POST", "/api/v1/webhook-sync/webhooks/raw-secret", strings.NewReader(""))
	ctx := BuildWebhookRequestLogContext(req, "")
	if strings.Contains(ctx.PathPattern, "raw-secret") {
		t.Fatalf("expected secret to be redacted from path pattern: %q", ctx.PathPattern)
	}
	if ctx.PathPattern != "/api/v2/webhook-sync/webhooks/{secret}" {
		t.Fatalf("unexpected fallback path pattern: %q", ctx.PathPattern)
	}
}
