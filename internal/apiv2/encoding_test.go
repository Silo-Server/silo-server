package apiv2

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	contracts "github.com/Silo-Server/silo-server/contracts/api/v2"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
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

func TestIdentityEncoded(t *testing.T) {
	withETag := http.Header{}
	withETag.Set("ETag", `"v"`)
	weakETag := http.Header{}
	weakETag.Set("ETag", `W/"v"`)
	for _, tt := range []struct {
		path string
		h    http.Header
		want bool
	}{
		{"/api/v2/probe/guarded/a", withETag, true},
		{"/api/v2/openapi.json", weakETag, false},
		{"/api/v2/probe/list", http.Header{}, false},
		{"/api/v1/things/1", withETag, false},
		{"/api/v2x/things/1", withETag, false},
	} {
		if got := IdentityEncoded(httptest.NewRequest(http.MethodGet, tt.path, nil), tt.h); got != tt.want {
			t.Errorf("IdentityEncoded(%s, ETag=%q) = %v, want %v", tt.path, tt.h.Get("ETag"), got, tt.want)
		}
	}
}

// A client that forbids identity cannot be given the identity body a
// strong-validator response requires (RFC 9110 12.5.3), so the guard answers
// 406 before the operation runs; a client that merely prefers gzip receives
// the identity body with the same tag it would get without compression.
func TestValidatorBearingResponsesRefuseAcceptEncodingThatForbidsIdentity(t *testing.T) {
	h := httpstream.CompressWithExclusions(nil, IdentityEncoded)(
		NewHandler(Dependencies{testRegister: registerProbes}))
	forbid := map[string]string{"Accept-Encoding": "gzip, identity;q=0"}

	rec := gunzipped(t, do(t, h, http.MethodGet, "/api/v2/probe/guarded/a", "", forbid))
	requireProblem(t, rec, TypeNotAcceptable)
	if rec.Header().Get("ETag") != "" {
		t.Fatalf("406 carries ETag %q", rec.Header().Get("ETag"))
	}
	rec = gunzipped(t, do(t, h, http.MethodPut, "/api/v2/probe/guarded/a", `{"name":"beta"}`, map[string]string{"Accept-Encoding": "gzip, identity;q=0", "If-Match": RenderETag(guardedProbeScope, "a", 1).String()}))
	requireProblem(t, rec, TypeNotAcceptable)
	if got := do(t, h, http.MethodGet, "/api/v2/probe/guarded/a", "", nil); got.Header().Get("ETag") != RenderETag(guardedProbeScope, "a", 1).String() {
		t.Fatalf("refused guarded write still changed the resource: etag %q", got.Header().Get("ETag"))
	}

	// A plain gzip preference is served identity with the tag unchanged.
	plain := do(t, h, http.MethodGet, "/api/v2/probe/guarded/a", "", nil)
	gz := do(t, h, http.MethodGet, "/api/v2/probe/guarded/a", "", map[string]string{"Accept-Encoding": "gzip"})
	if gz.Code != http.StatusOK || gz.Header().Get("Content-Encoding") != "identity" || gz.Header().Get("ETag") != plain.Header().Get("ETag") || gz.Header().Get("ETag") == "" {
		t.Fatalf("gzip preference: %d enc %q etag %q (identity etag %q)", gz.Code, gz.Header().Get("Content-Encoding"), gz.Header().Get("ETag"), plain.Header().Get("ETag"))
	}

	// An operation without a validator is not identity-only: the client's
	// exclusion of identity is honored by compressing.
	rec = do(t, h, http.MethodGet, "/api/v2/probe/list", "", forbid)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("unvalidated list under identity;q=0: %d enc %q", rec.Code, rec.Header().Get("Content-Encoding"))
	}
}

// A build-immutable document carries a weak tag, so it compresses even for a
// request that refuses identity rather than drawing the 406 a strong tag
// would; every answer, identity and 304 included, varies on Accept-Encoding;
// and the tag's strong spelling, which an older server sent, revalidates it.
func TestStaticDocumentsCompressAndRevalidate(t *testing.T) {
	h := httpstream.CompressWithExclusions(nil, IdentityEncoded)(NewHandler(fixtureDeps()))
	manifest, err := settingscontract.PublicBytes()
	if err != nil {
		t.Fatal(err)
	}
	manifestTag, err := settingscontract.PublicETag()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path   string
		auth   map[string]string
		raw    []byte
		strong string
	}{
		{"/api/v2/openapi.json", nil, contracts.OpenAPI, `"` + contractDigest + `"`},
		{"/api/v2/settings/contract", bearer(memberToken), manifest, manifestTag},
	} {
		weak := "W/" + tc.strong
		varies := func(rec *httptest.ResponseRecorder) bool {
			vary := rec.Header().Values("Vary")
			return len(vary) == 1 && vary[0] == "Accept-Encoding"
		}
		identity := do(t, h, http.MethodGet, tc.path, "", tc.auth)
		if identity.Code != http.StatusOK || identity.Header().Get("ETag") != weak || identity.Header().Get("Content-Encoding") != "" || !bytes.Equal(identity.Body.Bytes(), tc.raw) || !varies(identity) {
			t.Fatalf("%s identity: %d %v", tc.path, identity.Code, identity.Header())
		}
		gz := gunzipped(t, do(t, h, http.MethodGet, tc.path, "", with(tc.auth, "Accept-Encoding", "gzip, identity;q=0")))
		if gz.Code != http.StatusOK || gz.Header().Get("ETag") != weak || !bytes.Equal(gz.Body.Bytes(), tc.raw) || !varies(gz) {
			t.Fatalf("%s gzip: %d %v", tc.path, gz.Code, gz.Header())
		}
		cached := do(t, h, http.MethodGet, tc.path, "", with(tc.auth, "If-None-Match", tc.strong))
		if cached.Code != http.StatusNotModified || cached.Body.Len() != 0 || cached.Header().Get("ETag") != weak || !varies(cached) {
			t.Fatalf("%s revalidation: %d %v", tc.path, cached.Code, cached.Header())
		}
		requireWeakReadIfMatch(t, h, tc.path, tc.auth, weak)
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

func gunzipped(t *testing.T, rec *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	if enc := rec.Header().Get("Content-Encoding"); enc != "gzip" {
		t.Fatalf("Content-Encoding = %q, want the gzip coding the request accepted", enc)
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	body, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("decode 406 body: %v", err)
	}
	rec.Body = bytes.NewBuffer(body)
	return rec
}

func TestIdentityForbidden(t *testing.T) {
	for _, tt := range []struct {
		accept string
		want   bool
	}{
		{"", false},
		{"gzip", false},
		{"gzip, deflate, br", false},
		{"identity", false},
		{"*", false},
		{"gzip, identity;q=0", true},
		{"identity;q=0", true},
		{"identity; q=0.0", true},
		{"identity;Q=0", true},
		{"gzip;q=1.0, identity; q=0.5", false},
		{"*;q=0", true},
		{"gzip, *;q=0", true},
		{"gzip;q=1, *;q=0, identity", false},
		{"identity;q=0.001, *;q=0", false},
		{"identity;q=0, *", true},
		{"IDENTITY;q=0", true},
		{"gzip;q=0", false},
		{"identity;q=abc", false},
	} {
		if got := identityForbidden(tt.accept); got != tt.want {
			t.Errorf("identityForbidden(%q) = %v, want %v", tt.accept, got, tt.want)
		}
	}
	// The guard joins repeated field lines before parsing.
	if !identityForbidden(strings.Join([]string{"gzip", "identity;q=0"}, ",")) {
		t.Error("joined field lines: identity;q=0 not honored")
	}
}
