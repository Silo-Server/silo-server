package apiv2

import (
	"bytes"
	"encoding/json"
	"net/http"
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
