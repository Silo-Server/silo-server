package apiv2

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

// The API listener compresses JSON by Accept-Encoding; a v2 response that
// carries an ETag must reach the wire identity-encoded so the strong
// validator names one representation, and the tag a client received over a
// gzip-accepting request must still admit its guarded write.
func TestValidatorBearingResponsesStayIdentityEncodedUnderCompression(t *testing.T) {
	// registerProbes includes the guarded probe over a fresh store ("a" at
	// version 1) and the unvalidated list probe.
	h := httpstream.CompressWithExclusions(nil, IdentityEncoded)(
		NewHandler(Dependencies{testRegister: registerProbes}))
	gz := map[string]string{"Accept-Encoding": "gzip"}

	rec := do(t, h, http.MethodGet, "/api/v2/probe/guarded/a", "", gz)
	received := rec.Header().Get("ETag")
	if rec.Code != http.StatusOK || received != RenderETag(guardedProbeScope, "a", 1).String() {
		t.Fatalf("conditional read: %d etag %q body %s", rec.Code, received, rec.Body.String())
	}
	if enc := rec.Header().Get("Content-Encoding"); enc != "identity" {
		t.Fatalf("validator-bearing read Content-Encoding = %q, want identity", enc)
	}
	if vary := rec.Header().Values("Vary"); len(vary) != 0 {
		t.Fatalf("validator-bearing read Vary = %q, want none", vary)
	}
	if !strings.Contains(rec.Body.String(), `"alpha"`) {
		t.Fatalf("read body is not the identity JSON: %q", rec.Body.String())
	}

	rec = do(t, h, http.MethodGet, "/api/v2/probe/guarded/a", "", map[string]string{"Accept-Encoding": "gzip", "If-None-Match": received})
	if rec.Code != http.StatusNotModified || rec.Header().Get("ETag") != received || rec.Header().Get("Content-Encoding") != "identity" || rec.Body.Len() != 0 {
		t.Fatalf("If-None-Match with the received tag: %d etag %q enc %q body %q", rec.Code, rec.Header().Get("ETag"), rec.Header().Get("Content-Encoding"), rec.Body.String())
	}

	rec = do(t, h, http.MethodPut, "/api/v2/probe/guarded/a", `{"name":"beta"}`, map[string]string{"Accept-Encoding": "gzip", "If-Match": received})
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != RenderETag(guardedProbeScope, "a", 2).String() {
		t.Fatalf("guarded write with the received tag: %d etag %q body %s", rec.Code, rec.Header().Get("ETag"), rec.Body.String())
	}
	if enc := rec.Header().Get("Content-Encoding"); enc != "identity" {
		t.Fatalf("guarded write Content-Encoding = %q, want identity", enc)
	}
	if !strings.Contains(rec.Body.String(), `"beta"`) {
		t.Fatalf("write body is not the identity JSON: %q", rec.Body.String())
	}

	// A v2 JSON response without a validator is not pinned to identity: the
	// exclusion is per response, not per subtree. This list is shorter than
	// the compressor's minimum, so it goes out unlabelled rather than gzip;
	// the identity;q=0 case below shows the same response compressing.
	rec = do(t, h, http.MethodGet, "/api/v2/probe/list", "", gz)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" || strings.Contains(rec.Header().Get("Cache-Control"), "no-transform") {
		t.Fatalf("unvalidated list: %d enc %q cache %q", rec.Code, rec.Header().Get("Content-Encoding"), rec.Header().Get("Cache-Control"))
	}
	if !strings.Contains(rec.Body.String(), `"items"`) {
		t.Fatalf("list body invalid: %q", rec.Body.String())
	}
}

// gunzipped decodes a response that went out in the gzip coding the request
// accepted.
// requireWeakReadIfMatch checks RFC 9110 13.2.2 order on a weak-tag GET:
// If-Match is evaluated before If-None-Match, and its strong comparison fails
// every tag, the current one included, so a request whose If-None-Match would
// answer 304 gets 412 instead; only If-Match: * reaches the 304.
func requireWeakReadIfMatch(t *testing.T, h http.Handler, path string, headers map[string]string, tag string) {
	t.Helper()
	current := with(headers, "If-None-Match", tag)
	for _, ifMatch := range []string{`"stale"`, tag, strings.TrimPrefix(tag, "W/")} {
		rec := do(t, h, http.MethodGet, path, "", with(current, "If-Match", ifMatch))
		requireProblem(t, rec, TypePreconditionFailed)
		if rec.Header().Get("ETag") != tag {
			t.Fatalf("If-Match %s: 412 ETag = %q, want %q", ifMatch, rec.Header().Get("ETag"), tag)
		}
	}
	if rec := do(t, h, http.MethodGet, path, "", with(current, "If-Match", "*")); rec.Code != http.StatusNotModified {
		t.Fatalf("If-Match: * with a current If-None-Match: %d %s, want 304", rec.Code, rec.Body.String())
	}
}
