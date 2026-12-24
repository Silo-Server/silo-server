package audiobooks

import (
	"errors"
	"strings"
	"testing"
)

func TestRedactedErrorMasksNestedCredentials(t *testing.T) {
	err := errors.New(`rpc error: code = Unavailable desc = api_key=sk-live-123 request failed: GET https://user:pw@example.test/b?token=abc`)
	got := redactProviderText(err.Error())
	for _, secret := range []string{"sk-live-123", "abc", "user:pw"} {
		if strings.Contains(got, secret) {
			t.Fatalf("redacted error %q still holds %q", got, secret)
		}
	}
}
