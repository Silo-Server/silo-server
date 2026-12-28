package logredact

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func TestSanitizersMaskSignedTokenPathSegments(t *testing.T) {
	const token = "eyJhbGciOiJIUzI1NiJ9.eyJzZXNzaW9uX2lkIjoic2VjcmV0In0.c2lnbmF0dXJl"
	for _, tc := range []struct{ name, got, want string }{
		{"url", SanitizeURL("http://node.example:8090/downloads/file/" + token), "http://node.example:8090/downloads/file/[REDACTED]"},
		{"url error", SanitizeURLError(&url.Error{Op: "Head", URL: "http://node.example:8090/downloads/file/" + token, Err: errors.New("connection refused")}).Error(),
			`Head "http://node.example:8090/downloads/file/[REDACTED]": connection refused`},
		{"wrapped url error", SanitizeURLError(fmt.Errorf("probe %s: %w", "http://node.example/stream/direct/"+token, &url.Error{Op: "Get", URL: "http://node.example/stream/direct/" + token, Err: errors.New("EOF")})).Error(),
			`probe http://node.example/stream/direct/[REDACTED]: Get "http://node.example/stream/direct/[REDACTED]": EOF`},
		{"request url", SanitizeRequestURL("/stream/transcode/" + token + "/master.m3u8?Static=true"), "/stream/transcode/[REDACTED]/master.m3u8?Static=true"},
		{"percent-encoded token", SanitizeURL("http://node.example/downloads/file/%65" + token[1:]), "http://node.example/downloads/file/[REDACTED]"},
		{"json", string(SanitizeJSON([]byte(`{"DirectStreamUrl":"https://node.example/stream/direct/` + token + `"}`))), `"https://node.example/stream/direct/[REDACTED]"`},
		{"ordinary segment", SanitizeURL("http://node.example/media/eyJane.mkv"), "http://node.example/media/eyJane.mkv"},
	} {
		if strings.Contains(tc.got, token) || !strings.Contains(tc.got, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.name, tc.got, tc.want)
		}
	}
}

func TestSanitizeURLErrorRemovesRequestedURLSecretsAndPreservesCause(t *testing.T) {
	cause := errors.New("connection refused")
	err := &url.Error{
		Op:  "Get",
		URL: "https://operator:node-password@node.example:9443/hw-capabilities?access_token=query-secret#fragment-secret",
		Err: &url.Error{
			Op:  "dial",
			URL: "tcp://operator:node-password@node.example:9443?access_token=nested-secret#nested-fragment",
			Err: cause,
		},
	}

	sanitized := SanitizeURLError(err)
	message := sanitized.Error()
	for _, secret := range []string{"operator", "node-password", "query-secret", "fragment-secret", "nested-secret", "nested-fragment"} {
		if strings.Contains(message, secret) {
			t.Fatalf("sanitized error contains %q: %q", secret, message)
		}
	}
	if !strings.Contains(message, "https://node.example:9443/hw-capabilities") ||
		!strings.Contains(message, "connection refused") {
		t.Fatalf("sanitized error lost useful diagnostics: %q", message)
	}
	if !errors.Is(sanitized, cause) {
		t.Fatalf("sanitized error does not preserve its cause: %v", sanitized)
	}
}

func TestSanitizeURLErrorSanitizesEveryJoinedURL(t *testing.T) {
	err := fmt.Errorf("fetch: %w", errors.Join(
		&url.Error{Op: "Get", URL: "https://operator:first-secret@a.example/v?token=first-token", Err: errors.New("timeout")},
		&url.Error{Op: "Get", URL: "https://operator:second-secret@b.example/v?token=second-token", Err: errors.New("refused")},
	))

	message := SanitizeURLError(err).Error()
	for _, secret := range []string{"operator", "first-secret", "first-token", "second-secret", "second-token"} {
		if strings.Contains(message, secret) {
			t.Fatalf("sanitized joined error contains %q: %q", secret, message)
		}
	}
	for _, want := range []string{"fetch: ", "https://a.example/v", "timeout", "https://b.example/v", "refused"} {
		if !strings.Contains(message, want) {
			t.Fatalf("sanitized joined error lost %q: %q", want, message)
		}
	}
}

func TestSanitizeURLFailsClosedForMalformedInput(t *testing.T) {
	const secret = "node-password"
	got := SanitizeURL("https://operator:" + secret + "@node.example/\x00")
	if strings.Contains(got, secret) {
		t.Fatalf("malformed URL leaked credentials: %q", got)
	}
}
