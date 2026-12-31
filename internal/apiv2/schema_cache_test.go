package apiv2

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
)

// TestRuntimeSchemaRegistryProductionParity compares the production
// runtimeHumaConfig() + fromSnapshot: true registration path against uncached
// humaConfig(): every operation's parameters and request body schemas (which
// Huma validates requests against) and every referenced component schema must
// match byte for byte.
func TestRuntimeSchemaRegistryProductionParity(t *testing.T) {
	uncachedAPI := huma.NewAPI(humaConfig(), noopAdapter{})
	registerAll(&Registry{api: uncachedAPI})

	cachedAPI := huma.NewAPI(runtimeHumaConfig(), noopAdapter{})
	registerAll(&Registry{api: cachedAPI, fromSnapshot: true})

	uncachedPaths := uncachedAPI.OpenAPI().Paths
	cachedPaths := cachedAPI.OpenAPI().Paths
	if len(cachedPaths) != len(uncachedPaths) {
		t.Fatalf("cached Paths len = %d, want %d", len(cachedPaths), len(uncachedPaths))
	}
	for path, wantItem := range uncachedPaths {
		gotItem := cachedPaths[path]
		if gotItem == nil {
			t.Fatalf("cached Paths missing %s", path)
		}
		for method, wantOp := range operationByMethod(wantItem) {
			gotOp := operationByMethod(gotItem)[method]
			if gotOp == nil {
				t.Fatalf("cached %s %s missing", method, path)
			}
			assertJSONEqual(t, method+" "+path+" parameters", wantOp.Parameters, gotOp.Parameters)
			assertJSONEqual(t, method+" "+path+" requestBody", wantOp.RequestBody, gotOp.RequestBody)
		}
	}

	uncachedSchemas := uncachedAPI.OpenAPI().Components.Schemas
	requests := requestSchemas(uncachedAPI.OpenAPI())
	cachedSchemas := cachedAPI.OpenAPI().Components.Schemas
	for name, wantSchema := range uncachedSchemas.Map() {
		gotSchema := cachedSchemas.SchemaFromRef(schemaRefPrefix + name)
		if gotSchema == nil {
			if requests[name] != nil {
				t.Fatalf("cached SchemaFromRef missing %s", name)
			}
			continue // only responses use it
		}
		assertJSONEqual(t, "schema "+name, wantSchema, gotSchema)
	}
}

func operationByMethod(item *huma.PathItem) map[string]*huma.Operation {
	ops := map[string]*huma.Operation{}
	for method, op := range map[string]*huma.Operation{
		http.MethodGet:     item.Get,
		http.MethodPost:    item.Post,
		http.MethodPut:     item.Put,
		http.MethodPatch:   item.Patch,
		http.MethodDelete:  item.Delete,
		http.MethodHead:    item.Head,
		http.MethodOptions: item.Options,
	} {
		if op != nil {
			ops[method] = op
		}
	}
	return ops
}

func assertJSONEqual(t *testing.T, label string, want, got any) {
	t.Helper()
	wantBytes, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("%s: marshal want: %v", label, err)
	}
	gotBytes, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("%s: marshal got: %v", label, err)
	}
	if !bytes.Equal(wantBytes, gotBytes) {
		t.Fatalf("%s diverged:\nwant: %s\ngot:  %s", label, wantBytes, gotBytes)
	}
}

// TestProductionRuntimeRegistryParity verifies the single-pass production
// registration path (productionHumaConfig + runtimeOnly: true) produces the
// exact same request-validation schemas as uncached humaConfig(), prunes all
// response-only schemas, and drops OpenAPI paths on releaseDocs.
func TestProductionRuntimeRegistryParity(t *testing.T) {
	uncachedAPI := huma.NewAPI(humaConfig(), noopAdapter{})
	registerAll(&Registry{api: uncachedAPI})

	prodCfg, prodReg := productionHumaConfig()
	prodAPI := huma.NewAPI(prodCfg, noopAdapter{})
	registerAll(&Registry{api: prodAPI, runtimeOnly: true})

	prodReg.pruneToRequestSchemas(prodAPI.OpenAPI())

	uncachedSchemas := uncachedAPI.OpenAPI().Components.Schemas
	wantRequests := requestSchemas(uncachedAPI.OpenAPI())
	for name, wantSchema := range uncachedSchemas.Map() {
		gotSchema := prodReg.SchemaFromRef(schemaRefPrefix + name)
		if wantRequests[name] == nil {
			if gotSchema != nil {
				t.Fatalf("productionSchemaRegistry retained response-only schema %s", name)
			}
			continue
		}
		if gotSchema == nil {
			t.Fatalf("productionSchemaRegistry missing request schema %s", name)
		}
		assertJSONEqual(t, "production schema "+name, wantSchema, gotSchema)
	}

	releaseDocs(prodAPI.OpenAPI())
	if prodAPI.OpenAPI().Paths != nil {
		t.Fatalf("releaseDocs left %d OpenAPI paths alive", len(prodAPI.OpenAPI().Paths))
	}
}

func TestProductionSinglePassRouterBehavior(t *testing.T) {
	h := NewHandler(Dependencies{productionSinglePass: true})

	// Public discovery works and computes contract digest lazily.
	req := httptest.NewRequest(http.MethodGet, Prefix+"/system/info", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /system/info = %d: %s", rec.Code, rec.Body.String())
	}

	// OpenAPI document works lazily.
	req = httptest.NewRequest(http.MethodGet, Prefix+"/openapi.json", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") == "" {
		t.Fatalf("GET /openapi.json = %d, etag=%q", rec.Code, rec.Header().Get("ETag"))
	}

	// Docs viewer works lazily.
	req = httptest.NewRequest(http.MethodGet, Prefix+"/docs", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") == "" {
		t.Fatalf("GET /docs = %d, etag=%q", rec.Code, rec.Header().Get("ETag"))
	}

	// 405 Method Not Allowed carries Allow header from standalone table.
	req = httptest.NewRequest(http.MethodDelete, Prefix+"/system/info", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("DELETE /system/info = %d, Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}

	// SameOrigin refuses cross-site Fetch Metadata on same-origin endpoints.
	req = httptest.NewRequest(http.MethodPost, Prefix+"/auth/setup", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST /auth/setup = %d, want 403", rec.Code)
	}
}
