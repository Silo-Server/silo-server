package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	contracts "github.com/Silo-Server/silo-server/contracts/api/v2"
	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/branding"
	"github.com/Silo-Server/silo-server/internal/config"
)

type strongBrandingFixture struct {
	svg []byte
}

func (strongBrandingFixture) HasStorage() bool { return true }
func (strongBrandingFixture) Load(context.Context) branding.Snapshot {
	return branding.Snapshot{ServerName: "Silo"}
}
func (strongBrandingFixture) AssetRef(_ context.Context, kind branding.AssetKind) (string, string, error) {
	if kind == branding.KindMark {
		return "mark-v1.svg", "image/svg+xml", nil
	}
	return "", "", branding.ErrAssetNotConfigured
}
func (f strongBrandingFixture) AssetSize(context.Context, branding.AssetKind, string) (int64, error) {
	return int64(len(f.svg)), nil
}
func (f strongBrandingFixture) AssetData(context.Context, branding.AssetKind, string) ([]byte, error) {
	return f.svg, nil
}

// The v2 subtree runs under the native listener's compression middleware.
// Strong-ETag responses stay identity-encoded so their strong validator names
// one representation (RFC 9110 8.8.1); weak-ETag read-only responses
// (openapi.json, docs assets, capability documents) and unvalidated JSON
// responses compress with Vary: Accept-Encoding and revalidate to 304.
// Driven through the real chain (useBaseMiddleware plus the wildcard
// delegation NewRouter registers) over a real socket; the guarded mutation
// round trip (strong tag received under Accept-Encoding: gzip admits If-Match)
// is pinned in internal/apiv2/encoding_test.go over the same pairing.
func TestMountedV2ValidatorBearingResponsesAreIdentityEncoded(t *testing.T) {
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatalf("LoadFromDB: %v", err)
	}
	svgBody := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64">` + strings.Repeat(`<rect width="64" height="64"/>`, 20) + `</svg>`)
	root := chi.NewRouter()
	useBaseMiddleware(root, Dependencies{Config: cfg})
	root.Handle(apiv2.DelegationPattern, apiv2.NewHandler(apiv2.Dependencies{
		Branding: strongBrandingFixture{svg: svgBody},
	}))
	server := httptest.NewServer(root)
	t.Cleanup(server.Close)
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	t.Cleanup(client.CloseIdleConnections)
	gz := map[string]string{"Accept-Encoding": "gzip"}

	// Strong-ETag compressible v2 response stays identity-encoded + no-transform.
	resp := nativeSocketRequest(t, client, http.MethodGet, server.URL+"/api/v2/branding/assets/mark", gz)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read branding mark body: %v", err)
	}
	etag := resp.Header.Get("ETag")
	if resp.StatusCode != http.StatusOK || etag != `"mark-v1.svg"` {
		t.Fatalf("branding mark: status %d ETag %q, want 200 with strong tag", resp.StatusCode, etag)
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "identity" {
		t.Fatalf("strong-validator v2 Content-Encoding = %q, want identity", enc)
	}
	if policy := resp.Header.Get("Cache-Control"); !strings.Contains(policy, "public, no-cache") || !strings.Contains(policy, "no-transform") {
		t.Fatalf("strong-validator cache policy = %q, want retained policy and no-transform", policy)
	}
	if headerValuesContain(resp.Header.Values("Vary"), "Accept-Encoding") {
		t.Fatalf("strong-validator v2 Vary = %q, want no Accept-Encoding", resp.Header.Values("Vary"))
	}
	if string(body) != string(svgBody) {
		t.Fatalf("branding mark body is not identity SVG: len=%d", len(body))
	}

	// Weak-ETag openapi.json compresses with Vary + Content-Length and answers 304.
	resp = nativeSocketRequest(t, client, http.MethodGet, server.URL+"/api/v2/openapi.json", gz)
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		t.Fatalf("openapi.json: status %d", resp.StatusCode)
	}
	etag = resp.Header.Get("ETag")
	if !strings.HasPrefix(etag, `W/"`) {
		_ = resp.Body.Close()
		t.Fatalf("openapi.json ETag = %q, want weak tag", etag)
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "gzip" {
		_ = resp.Body.Close()
		t.Fatalf("weak-validator openapi.json Content-Encoding = %q, want gzip", enc)
	}
	if policy := resp.Header.Get("Cache-Control"); policy != "public, max-age=300" {
		_ = resp.Body.Close()
		t.Fatalf("openapi.json Cache-Control = %q, want public, max-age=300 without no-transform", policy)
	}
	if vary := resp.Header.Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
		_ = resp.Body.Close()
		t.Fatalf("openapi.json Vary = %q, want single Accept-Encoding", vary)
	}
	rawOpenAPI, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read openapi.json: %v", err)
	}
	if cl := resp.Header.Get("Content-Length"); cl != strconv.Itoa(len(rawOpenAPI)) {
		t.Fatalf("openapi.json Content-Length = %q, want %d", cl, len(rawOpenAPI))
	}
	if unzipped := gunzipBytes(t, rawOpenAPI); !bytes.Equal(unzipped, contracts.OpenAPI) {
		t.Fatalf("openapi.json decodes to %d bytes that differ from the %d-byte committed document", len(unzipped), len(contracts.OpenAPI))
	}

	resp = nativeSocketRequest(t, client, http.MethodGet, server.URL+"/api/v2/openapi.json", map[string]string{"Accept-Encoding": "gzip", "If-None-Match": etag})
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified || len(body) != 0 || resp.Header.Get("ETag") != etag {
		t.Fatalf("openapi.json 304: status=%d len=%d etag=%q", resp.StatusCode, len(body), resp.Header.Get("ETag"))
	}
	if vary := resp.Header.Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
		t.Fatalf("openapi.json 304 Vary = %q, want single Accept-Encoding", vary)
	}

	// Weak-ETag capability endpoint compresses under Accept-Encoding: gzip, identity;q=0 and answers 304.
	resp = nativeSocketRequest(t, client, http.MethodGet, server.URL+"/api/v2/theme/capabilities", map[string]string{"Accept-Encoding": "gzip, identity;q=0"})
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Encoding") != "gzip" || !strings.HasPrefix(resp.Header.Get("ETag"), `W/"`) {
		_ = resp.Body.Close()
		t.Fatalf("theme/capabilities: status=%d enc=%q etag=%q", resp.StatusCode, resp.Header.Get("Content-Encoding"), resp.Header.Get("ETag"))
	}
	capETag := resp.Header.Get("ETag")
	capGzip, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read theme/capabilities: %v", err)
	}
	resp = nativeSocketRequest(t, client, http.MethodGet, server.URL+"/api/v2/theme/capabilities", nil)
	capIdentity, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.Header.Get("Content-Encoding") != "" || resp.Header.Get("ETag") != capETag {
		t.Fatalf("theme/capabilities identity: err=%v enc=%q etag=%q", err, resp.Header.Get("Content-Encoding"), resp.Header.Get("ETag"))
	}
	if unzipped := gunzipBytes(t, capGzip); !bytes.Equal(unzipped, capIdentity) {
		t.Fatalf("theme/capabilities gzip body decodes to %q, identity body is %q", unzipped, capIdentity)
	}
	resp = nativeSocketRequest(t, client, http.MethodGet, server.URL+"/api/v2/theme/capabilities", map[string]string{"Accept-Encoding": "gzip", "If-None-Match": capETag})
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified || len(body) != 0 || resp.Header.Get("ETag") != capETag {
		t.Fatalf("theme/capabilities 304: status=%d len=%d etag=%q", resp.StatusCode, len(body), resp.Header.Get("ETag"))
	}
	if vary := resp.Header.Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
		t.Fatalf("theme/capabilities 304 Vary = %q, want single Accept-Encoding", vary)
	}

	// Unvalidated JSON response still compresses.
	resp = nativeSocketRequest(t, client, http.MethodGet, server.URL+"/api/v2/system/info", gz)
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		t.Fatalf("system/info: status %d", resp.StatusCode)
	}
	if resp.Header.Get("ETag") != "" {
		t.Fatalf("system/info unexpectedly carries ETag %q; pick another unvalidated operation", resp.Header.Get("ETag"))
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "gzip" {
		t.Fatalf("unvalidated v2 JSON Content-Encoding = %q, want gzip", enc)
	}
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	unzipped, err := io.ReadAll(zr)
	_ = resp.Body.Close()
	if err != nil || !strings.Contains(string(unzipped), `"api_major"`) && !strings.Contains(string(unzipped), `"version"`) {
		t.Fatalf("compressed system/info body invalid: body=%.80q err=%v", unzipped, err)
	}
}

func gunzipBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	return out
}
