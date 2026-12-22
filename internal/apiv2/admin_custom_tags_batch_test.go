package apiv2

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestPatchAdminItemsCustomTagsEndpoint(t *testing.T) {
	deps := fixtureDeps()
	meta := &fakeAdminItemMetadata{}
	deps.AdminItemMetadata = meta
	h := newTestHandler(t, deps)

	// Capability flag advertised on GET /api/v2/admin/catalog/capabilities.
	capRec := do(t, h, http.MethodGet, Prefix+"/admin/catalog/capabilities", "", bearer(adminToken))
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d, want 200", capRec.Code)
	}
	var caps map[string]any
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatal(err)
	}
	if caps["batch_custom_tags"] != true {
		t.Fatalf("batch_custom_tags = %v, want true", caps["batch_custom_tags"])
	}

	// Empty delta -> 422.
	if rec := do(t, h, http.MethodPatch, Prefix+"/admin/items/custom-tags", `{"item_ids":["movie:1"]}`, bearer(memberToken)); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty delta status = %d, want 422", rec.Code)
	}
	// Duplicate item_ids -> 422.
	if rec := do(t, h, http.MethodPatch, Prefix+"/admin/items/custom-tags", `{"item_ids":["movie:1","movie:1"],"add":["noir"]}`, bearer(memberToken)); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("dup item_ids status = %d, want 422", rec.Code)
	}
	// Missing item -> 404.
	if rec := do(t, h, http.MethodPatch, Prefix+"/admin/items/custom-tags", `{"item_ids":["movie:missing"],"add":["noir"]}`, bearer(memberToken)); rec.Code != http.StatusNotFound {
		t.Fatalf("missing item status = %d, want 404", rec.Code)
	}
	// Non-title item -> 422.
	if rec := do(t, h, http.MethodPatch, Prefix+"/admin/items/custom-tags", `{"item_ids":["ebook:dune"],"add":["noir"]}`, bearer(memberToken)); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("ebook status = %d, want 422", rec.Code)
	}
	// Valid request -> 200 with counts.
	rec := do(t, h, http.MethodPatch, Prefix+"/admin/items/custom-tags", `{"item_ids":["movie:1","series:2"],"add":["noir"],"remove":["old"]}`, bearer(memberToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("valid status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var body AdminItemsCustomTagsPatchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Updated != 2 || body.Unchanged != 0 {
		t.Fatalf("result = %+v, want {Updated:2 Unchanged:0}", body)
	}
}
