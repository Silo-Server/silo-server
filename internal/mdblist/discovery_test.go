package mdblist

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// assertErrorOmitsAPIKey fails when the key appears anywhere errors.Unwrap
// can reach, not only in the top-level message. It never prints the key.
func assertErrorOmitsAPIKey(t *testing.T, err error, apiKey string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	for e := err; e != nil; e = errors.Unwrap(e) {
		if msg := e.Error(); strings.Contains(msg, apiKey) {
			t.Fatalf("error chain leaks the API key: %q", strings.ReplaceAll(msg, apiKey, "[KEY]"))
		}
		// What errors.As hands out must be masked too.
		var urlErr *url.Error
		if errors.As(e, &urlErr) {
			for _, text := range []string{urlErr.URL, urlErr.Error(), errorText(urlErr.Err)} {
				if strings.Contains(text, apiKey) {
					t.Fatalf("url.Error from errors.As leaks the API key: %q", strings.ReplaceAll(text, apiKey, "[KEY]"))
				}
			}
		}
		var netErr net.Error
		if errors.As(e, &netErr) && strings.Contains(netErr.Error(), apiKey) {
			t.Fatalf("net.Error from errors.As leaks the API key: %q", strings.ReplaceAll(netErr.Error(), apiKey, "[KEY]"))
		}
	}
}

// urlQuotingTransport fails every request with an error that quotes the full
// request URL, as some transports and proxies do.
type urlQuotingTransport struct{ cause error }

func (t urlQuotingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("dial %s: %w", req.URL, t.cause)
}

func TestTransportErrorRedactsAPIKeyInWrappedError(t *testing.T) {
	secretKey := "super-secret-mdblist-key-12345"
	cause := errors.New("connection refused")
	c := NewClient(secretKey, &http.Client{Transport: urlQuotingTransport{cause: cause}})

	_, err := c.Search(context.Background(), "test")
	assertErrorOmitsAPIKey(t, err, secretKey)
	// The transport quoted the URL in its own text, so the key is masked there.
	if !strings.Contains(err.Error(), "REDACTED") {
		t.Fatalf("expected REDACTED in the sanitized error: %q", strings.ReplaceAll(err.Error(), secretKey, "[KEY]"))
	}
	if !errors.Is(err, cause) {
		t.Fatalf("sanitized error no longer matches its cause: %q", strings.ReplaceAll(err.Error(), secretKey, "[KEY]"))
	}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
