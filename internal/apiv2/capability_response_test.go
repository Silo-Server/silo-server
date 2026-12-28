package apiv2

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// Discover operations, not schema names: several capability endpoints historically
// used anonymous Body schemas, and the two subtitle probes have status paths.
func capabilityOperations(t *testing.T) (map[string]any, map[string]map[string]any) {
	t.Helper()
	doc := generatedDocument(t)
	operations := map[string]map[string]any{}
	for path, raw := range doc["paths"].(map[string]any) {
		item := raw.(map[string]any)
		operation, ok := item["get"].(map[string]any)
		if !ok {
			continue
		}
		if strings.Contains(path, "/capabilities") || strings.HasSuffix(path, "/capability") || strings.HasSuffix(path, "/command-capabilities") || path == Prefix+"/requests/status" || path == Prefix+"/issues/status" || path == Prefix+"/subtitles/providers/status" || path == Prefix+"/subtitles/ai/status" {
			operations[path] = operation
		}
	}
	return doc, operations
}

func TestCapabilityOperationsRuntimeAndRevalidation(t *testing.T) {
	_, operations := capabilityOperations(t)
	h := NewHandler(fixtureDeps())
	for path, op := range operations {
		t.Run(op["operationId"].(string), func(t *testing.T) {
			headers := profileOwner()
			switch op["x-silo-class"] {
			case string(ClassPublic):
				headers = map[string]string{}
			case string(ClassActingAdmin):
				headers = bearer(adminToken)
			case string(ClassWatchPartyGuest):
				headers = bearer(partyGuestTestPass)
			}
			rec := do(t, h, http.MethodGet, path, "", headers)
			if rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			revision, ok := body["revision"].(string)
			if !ok || revision == "" {
				t.Fatal("missing opaque revision", body)
			}
			state, ok := body["state"].(string)
			if !ok || !slices.Contains([]string{StateAvailable, StateDisabled, StateNotConfigured, StateUnsupported}, state) {
				t.Fatal("invalid state", body)
			}
			if op["x-silo-class"] != string(ClassPublic) {
				allowed, ok := body["allowed"].(bool)
				if !ok || (state != StateAvailable && allowed) {
					t.Fatal("invalid effective allowed", body)
				}
			}
			tag := rec.Header().Get("ETag")
			if !strings.HasPrefix(tag, `W/"`) || rec.Header().Get("Cache-Control") != cachePrivateNoCache {
				t.Fatal("missing weak private revalidation", rec.Header())
			}
			// The strong spelling is the tag an older server sent.
			cached := do(t, h, http.MethodGet, path, "", with(headers, "If-None-Match", strings.TrimPrefix(tag, "W/")))
			if cached.Code != http.StatusNotModified || cached.Body.Len() != 0 || cached.Header().Get("ETag") != tag {
				t.Fatalf("revalidation: %d %s", cached.Code, cached.Body.String())
			}
			if vary := cached.Header().Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
				t.Fatalf("revalidation Vary = %v, want Accept-Encoding", vary)
			}
			requireWeakReadIfMatch(t, h, path, headers, tag)
			if op["x-silo-class"] != string(ClassPublic) {
				requireProblem(t, do(t, h, http.MethodGet, path, "", map[string]string{"If-None-Match": tag}), TypeAuthenticationRequired)
			}
		})
	}
}
