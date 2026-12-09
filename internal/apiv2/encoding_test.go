package apiv2

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"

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
	strong := func() http.Header {
		h := http.Header{}
		h.Set("ETag", `"v"`)
		return h
	}
	weak := func() http.Header {
		h := http.Header{}
		h.Set("ETag", `W/"v"`)
		return h
	}
	for _, tt := range []struct {
		name string
		path string
		h    http.Header
		want bool
	}{
		{"strong v2 guarded", "/api/v2/probe/guarded/a", strong(), true},
		{"strong v2 static", "/api/v2/openapi.json", strong(), true},
		{"weak v2 openapi", "/api/v2/openapi.json", weak(), false},
		{"weak v2 capability", "/api/v2/playback/capabilities", weak(), false},
		{"weak v2 docs", "/api/v2/docs/swagger-ui-bundle.js", weak(), false},
		{"no etag v2", "/api/v2/probe/list", http.Header{}, false},
		{"strong v1", "/api/v1/things/1", strong(), false},
		{"strong non-v2 prefix", "/api/v2x/things/1", strong(), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := IdentityEncoded(httptest.NewRequest(http.MethodGet, tt.path, nil), tt.h); got != tt.want {
				t.Fatalf("IdentityEncoded(%s) = %v, want %v", tt.path, got, tt.want)
			}
			if !tt.want && (tt.h.Get("Content-Encoding") != "" || strings.Contains(tt.h.Get("Cache-Control"), "no-transform")) {
				t.Fatalf("unexcluded response was mutated: %v", tt.h)
			}
		})
	}
}

// A client that forbids identity cannot be given the identity body a
// strong-validator response requires (RFC 9110 12.5.3), so the guard answers
// 406 before the operation runs; a client that merely prefers gzip receives
// the identity body with the same strong tag it would get without compression.
// Weak-validator operations (openapi.json, settings/contract, capabilities)
// compress normally and succeed even when identity is forbidden.
func TestValidatorBearingResponsesRefuseAcceptEncodingThatForbidsIdentity(t *testing.T) {
	h := httpstream.CompressWithExclusions(nil, IdentityEncoded)(
		NewHandler(Dependencies{testRegister: registerProbes}))
	forbid := map[string]string{"Accept-Encoding": "gzip, identity;q=0"}

	rec := gunzipped(t, do(t, h, http.MethodGet, "/api/v2/probe/guarded/a", "", forbid))
	requireProblem(t, rec, TypeNotAcceptable)
	if rec.Header().Get("ETag") != "" {
		t.Fatalf("guarded read: 406 carries ETag %q", rec.Header().Get("ETag"))
	}
	rec = gunzipped(t, do(t, h, http.MethodPut, "/api/v2/probe/guarded/a", `{"name":"beta"}`, map[string]string{"Accept-Encoding": "gzip, identity;q=0", "If-Match": RenderETag(guardedProbeScope, "a", 1).String()}))
	requireProblem(t, rec, TypeNotAcceptable)
	if got := do(t, h, http.MethodGet, "/api/v2/probe/guarded/a", "", nil); got.Header().Get("ETag") != RenderETag(guardedProbeScope, "a", 1).String() {
		t.Fatalf("refused guarded write still changed the resource: etag %q", got.Header().Get("ETag"))
	}

	// A plain gzip preference on a strong-validator read stays identity.
	plain := do(t, h, http.MethodGet, "/api/v2/probe/guarded/a", "", nil)
	gz := do(t, h, http.MethodGet, "/api/v2/probe/guarded/a", "", map[string]string{"Accept-Encoding": "gzip"})
	if gz.Code != http.StatusOK || gz.Header().Get("Content-Encoding") != "identity" || gz.Header().Get("ETag") != plain.Header().Get("ETag") || gz.Header().Get("ETag") == "" {
		t.Fatalf("gzip preference: %d enc %q etag %q (identity etag %q)", gz.Code, gz.Header().Get("Content-Encoding"), gz.Header().Get("ETag"), plain.Header().Get("ETag"))
	}

	// Weak-validator openapi.json compresses under gzip (and even identity;q=0),
	// carries exact Content-Length and Vary: Accept-Encoding, decodes to the
	// exact committed OpenAPI bytes, and answers 304 on If-None-Match.
	wantTag := `W/"` + contractDigest + `"`
	for _, tc := range []struct {
		accept  string
		wantEnc string
	}{
		{"", ""},
		{"identity", ""},
		{"gzip, identity;q=0", "gzip"},
		{"gzip", "gzip"},
		{"br", "br"},
		{"zstd", "zstd"},
		{"gzip, deflate, br, zstd", "br"},
	} {
		hdrs := map[string]string{}
		if tc.accept != "" {
			hdrs["Accept-Encoding"] = tc.accept
		}
		doc := do(t, h, http.MethodGet, "/api/v2/openapi.json", "", hdrs)
		if doc.Code != http.StatusOK || doc.Header().Get("Content-Encoding") != tc.wantEnc || doc.Header().Get("ETag") != wantTag {
			t.Fatalf("openapi.json (%s): status=%d enc=%q etag=%q", tc.accept, doc.Code, doc.Header().Get("Content-Encoding"), doc.Header().Get("ETag"))
		}
		if vary := doc.Header().Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
			t.Fatalf("openapi.json (%s): Vary=%v, want single Accept-Encoding", tc.accept, vary)
		}
		if cl := doc.Header().Get("Content-Length"); cl != strconv.Itoa(doc.Body.Len()) {
			t.Fatalf("openapi.json (%s): Content-Length=%q, body=%d", tc.accept, cl, doc.Body.Len())
		}
		decoded := decodeStaticBody(t, tc.wantEnc, doc.Body.Bytes())
		if !bytes.Equal(decoded, contracts.OpenAPI) {
			t.Fatalf("openapi.json (%s): decoded bytes differ from embedded artifact", tc.accept)
		}
		sum := sha256.Sum256(decoded)
		if hex.EncodeToString(sum[:]) != contractDigest {
			t.Fatalf("openapi.json (%s): decoded SHA-256 mismatch", tc.accept)
		}
	}
	for _, inm := range []string{wantTag, `"` + contractDigest + `"`, "*"} {
		cached := do(t, h, http.MethodGet, "/api/v2/openapi.json", "", map[string]string{"Accept-Encoding": "gzip, identity;q=0", "If-None-Match": inm})
		if cached.Code != http.StatusNotModified || cached.Body.Len() != 0 || cached.Header().Get("ETag") != wantTag || cached.Header().Get("Cache-Control") != openAPICachePolicy {
			t.Fatalf("openapi.json 304 (%s): status=%d len=%d hdr=%v", inm, cached.Code, cached.Body.Len(), cached.Header())
		}
		if vary := cached.Header().Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
			t.Fatalf("openapi.json 304 (%s): Vary=%v", inm, vary)
		}
	}
	requireProblem(t, do(t, h, http.MethodGet, "/api/v2/openapi.json", "", map[string]string{"If-Match": wantTag}), TypePreconditionFailed)
	requireProblem(t, do(t, h, http.MethodGet, "/api/v2/openapi.json", "", map[string]string{"If-None-Match": "bad"}), TypeMalformedRequest)

	// An operation without a validator is not identity-only: the client's
	// exclusion of identity is honored by compressing.
	rec = do(t, h, http.MethodGet, "/api/v2/probe/list", "", forbid)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("unvalidated list under identity;q=0: %d enc %q", rec.Code, rec.Header().Get("Content-Encoding"))
	}
}

func TestSettingsContractCompressionAndRevalidation(t *testing.T) {
	h := httpstream.CompressWithExclusions(nil, IdentityEncoded)(NewHandler(fixtureDeps()))
	rawBytes, err := settingscontract.PublicBytes()
	if err != nil {
		t.Fatal(err)
	}
	strongETag, err := settingscontract.PublicETag()
	if err != nil {
		t.Fatal(err)
	}
	weakETag := "W/" + strongETag

	for _, tc := range []struct {
		accept  string
		wantEnc string
	}{
		{"gzip, deflate, br, zstd", "br"},
		{"zstd", "zstd"},
		{"gzip, identity;q=0", "gzip"},
		{"", ""},
	} {
		hdrs := bearer(memberToken)
		if tc.accept != "" {
			hdrs = with(hdrs, "Accept-Encoding", tc.accept)
		}
		rec := do(t, h, http.MethodGet, "/api/v2/settings/contract", "", hdrs)
		if rec.Code != http.StatusOK || rec.Header().Get("ETag") != weakETag || rec.Header().Get("Cache-Control") != cachePrivateNoCache {
			t.Fatalf("settings/contract (%q): status=%d hdr=%v", tc.accept, rec.Code, rec.Header())
		}
		if enc := rec.Header().Get("Content-Encoding"); enc != tc.wantEnc {
			t.Fatalf("settings/contract (%q): Content-Encoding=%q, want %q", tc.accept, enc, tc.wantEnc)
		}
		if vary := rec.Header().Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
			t.Fatalf("settings/contract (%q): Vary=%v", tc.accept, vary)
		}
		if cl := rec.Header().Get("Content-Length"); cl != strconv.Itoa(rec.Body.Len()) {
			t.Fatalf("settings/contract (%q): Content-Length=%q, body=%d", tc.accept, cl, rec.Body.Len())
		}
		if decoded := decodeStaticBody(t, tc.wantEnc, rec.Body.Bytes()); !bytes.Equal(decoded, rawBytes) {
			t.Fatalf("settings/contract (%q): decoded body differs from PublicBytes()", tc.accept)
		}
	}

	// Conditional revalidation accepts both the weak ETag and the quoted strong
	// digest reported in getSettingsContractCapabilities.contract_etag.
	for _, inm := range []string{weakETag, strongETag, "*"} {
		rec := do(t, h, http.MethodGet, "/api/v2/settings/contract", "", with(bearer(memberToken), "If-None-Match", inm))
		if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 || rec.Header().Get("ETag") != weakETag || rec.Header().Get("Cache-Control") != cachePrivateNoCache {
			t.Fatalf("settings/contract 304 (%s): status=%d len=%d hdr=%v", inm, rec.Code, rec.Body.Len(), rec.Header())
		}
		if vary := rec.Header().Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
			t.Fatalf("settings/contract 304 (%s) Vary = %v, want single Accept-Encoding", inm, vary)
		}
	}
	// Unauthenticated requests still fail closed before conditional evaluation.
	requireProblem(t, do(t, h, http.MethodGet, "/api/v2/settings/contract", "", map[string]string{"If-None-Match": weakETag}), TypeAuthenticationRequired)
	requireProblem(t, do(t, h, http.MethodGet, "/api/v2/settings/contract", "", with(bearer(memberToken), "If-Match", strongETag)), TypePreconditionFailed)
	requireProblem(t, do(t, h, http.MethodGet, "/api/v2/settings/contract", "", with(bearer(memberToken), "If-None-Match", "broken")), TypeMalformedRequest)
}

func TestNegotiateStaticCoding(t *testing.T) {
	for _, tc := range []struct {
		values          []string
		wantCoding      string
		wantIdentityRef bool
	}{
		{nil, "", false},
		{[]string{""}, "", false},
		{[]string{"identity"}, "", false},
		{[]string{"gzip, deflate, br, zstd"}, "br", false},
		{[]string{"zstd;q=1, br;q=0.5"}, "zstd", false},
		{[]string{"x-gzip"}, "gzip", false},
		{[]string{"*"}, "br", false},
		{[]string{"br;q=0, *"}, "zstd", false},
		{[]string{"br;q=0, zstd;q=0, *"}, "gzip", false},
		{[]string{"identity;q=1, br;q=0.5"}, "", false},
		{[]string{"gzip, identity;q=0"}, "gzip", true},
		{[]string{"br;q=2, zstd;q=0.5"}, "zstd", false},
		{[]string{"br;q=NaN, gzip;q=0.5"}, "gzip", false},
		{[]string{"deflate", "gzip"}, "gzip", false},
		{[]string{"*;q=0"}, "", true},
	} {
		got, refused := negotiateStaticCoding(tc.values)
		if got != tc.wantCoding || refused != tc.wantIdentityRef {
			t.Errorf("negotiateStaticCoding(%q) = (%q, %v), want (%q, %v)", tc.values, got, refused, tc.wantCoding, tc.wantIdentityRef)
		}
	}
}

func TestStaticAssetNonShrinkingFallbackNotOverriddenByHTTPStream(t *testing.T) {
	// Build >256 B of deterministic incompressible bytes so br/zstd/gzip all
	// exceed len(raw) and selectEncoding falls back to identity.
	raw := make([]byte, 0, 512)
	seed := sha256.Sum256([]byte("static-asset-incompressible"))
	for len(raw) < 512 {
		raw = append(raw, seed[:]...)
		seed = sha256.Sum256(seed[:])
	}
	asset := newStaticBytes(raw)
	tag := EntityTag{Opaque: hex.EncodeToString(seed[:]), Weak: true}
	h := httpstream.CompressWithExclusions(nil, IdentityEncoded)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, coding, err := asset.selectEncoding(r.Header.Values("Accept-Encoding"))
		if err != nil {
			t.Fatalf("selectEncoding: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", tag.String())
		if coding != "" {
			w.Header().Set("Content-Encoding", coding)
			addVaryAcceptEncoding(w.Header())
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	}))

	// When identity is acceptable, outer httpstream must not dynamically
	// re-compress on GET or overwrite Content-Length with an empty frame on HEAD.
	for _, ae := range []string{"br", "zstd", "gzip"} {
		rec := do(t, h, http.MethodGet, Prefix+"/probe/incompressible", "", map[string]string{"Accept-Encoding": ae})
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != codingIdentity || !bytes.Equal(rec.Body.Bytes(), raw) {
			t.Fatalf("GET (%s): status=%d enc=%q len=%d want identity/%d", ae, rec.Code, rec.Header().Get("Content-Encoding"), rec.Body.Len(), len(raw))
		}
		if cl := rec.Header().Get("Content-Length"); cl != strconv.Itoa(len(raw)) {
			t.Fatalf("GET (%s) Content-Length = %q, want %d", ae, cl, len(raw))
		}
		if vary := rec.Header().Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
			t.Fatalf("GET (%s) Vary = %v, want single Accept-Encoding", ae, vary)
		}
		head := do(t, h, http.MethodHead, Prefix+"/probe/incompressible", "", map[string]string{"Accept-Encoding": ae})
		if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Encoding") != codingIdentity || head.Header().Get("Content-Length") != strconv.Itoa(len(raw)) {
			t.Fatalf("HEAD (%s): status=%d body=%d hdr=%v", ae, head.Code, head.Body.Len(), head.Header())
		}
		if vary := head.Header().Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
			t.Fatalf("HEAD (%s) Vary = %v, want single Accept-Encoding", ae, vary)
		}
	}

	// When identity is explicitly refused, the negotiated coding is still honored.
	refused := do(t, h, http.MethodGet, Prefix+"/probe/incompressible", "", map[string]string{"Accept-Encoding": "br, identity;q=0"})
	if refused.Code != http.StatusOK || refused.Header().Get("Content-Encoding") != codingBrotli {
		t.Fatalf("GET (br, identity;q=0): status=%d enc=%q", refused.Code, refused.Header().Get("Content-Encoding"))
	}
	if decoded := decodeStaticBody(t, codingBrotli, refused.Body.Bytes()); !bytes.Equal(decoded, raw) {
		t.Fatal("GET (br, identity;q=0): decoded body differs from raw")
	}
}

func decodeStaticBody(t *testing.T, coding string, raw []byte) []byte {
	t.Helper()
	switch coding {
	case "":
		return raw
	case codingBrotli:
		out, err := io.ReadAll(brotli.NewReader(bytes.NewReader(raw)))
		if err != nil {
			t.Fatalf("brotli decode: %v", err)
		}
		return out
	case codingZstd:
		zr, err := zstd.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("zstd.NewReader: %v", err)
		}
		defer zr.Close()
		out, err := io.ReadAll(zr)
		if err != nil {
			t.Fatalf("zstd decode: %v", err)
		}
		return out
	case codingGzip:
		gr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("gzip.NewReader: %v", err)
		}
		defer func() { _ = gr.Close() }()
		out, err := io.ReadAll(gr)
		if err != nil {
			t.Fatalf("gzip decode: %v", err)
		}
		return out
	default:
		t.Fatalf("unexpected Content-Encoding %q", coding)
		return nil
	}
}

// gunzipped decodes a 406 problem, which carries no validator and so goes out
// in the gzip coding the request accepted, for the envelope checks.
func gunzipped(t *testing.T, rec *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	if enc := rec.Header().Get("Content-Encoding"); enc != "gzip" {
		t.Fatalf("406 Content-Encoding = %q, want the gzip coding the request accepted", enc)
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
