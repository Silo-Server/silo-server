package apiv2

import (
	"net/http"
	"strings"
	"testing"
)

// wantDeprecated asserts the three headers of the deprecated probes; sunset
// says whether the operation declared one.
func wantDeprecated(t *testing.T, h http.Header, sunset bool) {
	t.Helper()
	if got := h.Get(DeprecationHeader); got != "@1788265845" {
		t.Fatalf("Deprecation = %q", got)
	}
	if got := h.Get(LinkHeader); !strings.Contains(got, `<`+probeDeprecatedLink+`>; rel="deprecation"`) {
		t.Fatalf("Link = %q", got)
	}
	got := h.Get(SunsetHeader)
	switch {
	case sunset && got != "Mon, 01 Mar 2027 00:00:00 GMT":
		t.Fatalf("Sunset = %q", got)
	case !sunset && got != "":
		t.Fatalf("Sunset = %q on an operation with no planned removal", got)
	}
}

func TestDeprecatedOperationHeaders(t *testing.T) {
	h := newTestHandler(t, Dependencies{Auth: fakeAuth(nil)})
	t.Run("500 from a recovered panic", func(t *testing.T) {
		rec := do(t, h, http.MethodGet, "/api/v2/probe/deprecated-panic", "", nil)
		requireProblem(t, rec, TypeInternalError)
		if strings.Contains(rec.Body.String(), "boom") {
			t.Fatalf("panic detail leaked: %s", rec.Body.String())
		}
		// The recovery discards the failed response's headers but keeps
		// the operation's retirement headers, which describe the operation.
		wantDeprecated(t, rec.Header(), true)
		if requestIDHeader(rec) == "" {
			t.Fatal("recovered 500 lacks X-Request-ID")
		}
	})
	t.Run("200", func(t *testing.T) {
		rec := do(t, h, http.MethodGet, "/api/v2/probe/deprecated", "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		wantDeprecated(t, rec.Header(), true)
	})
	t.Run("401 from the auth gate", func(t *testing.T) {
		rec := do(t, h, http.MethodPost, "/api/v2/probe/deprecated-nosunset", `{"name":"x","cleared":null}`, nil)
		requireProblem(t, rec, TypeAuthenticationRequired)
		wantDeprecated(t, rec.Header(), false)
	})
	t.Run("422 from the query guard", func(t *testing.T) {
		rec := do(t, h, http.MethodGet, "/api/v2/probe/deprecated?verbose=1", "", nil)
		requireProblem(t, rec, TypeValidationFailed)
		wantDeprecated(t, rec.Header(), true)
	})
	t.Run("not deprecated", func(t *testing.T) {
		rec := do(t, h, http.MethodGet, "/api/v2/system/info", "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		for _, name := range []string{DeprecationHeader, LinkHeader, SunsetHeader} {
			if v := rec.Header().Get(name); v != "" {
				t.Fatalf("%s = %q on a live operation", name, v)
			}
		}
	})
}
