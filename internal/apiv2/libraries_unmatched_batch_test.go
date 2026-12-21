package apiv2

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestPatchUnmatchedItemsIgnoreEndpoint(t *testing.T) {
	deps, _ := libraryDeps(t)
	h := newTestHandler(t, deps)

	capRec := do(t, h, http.MethodGet, Prefix+"/libraries/capabilities", "", bearer(adminToken))
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d, want 200", capRec.Code)
	}
	var caps map[string]any
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatal(err)
	}
	if caps["batch_ignore_unmatched"] != true {
		t.Fatalf("batch_ignore_unmatched = %v, want true", caps["batch_ignore_unmatched"])
	}

	if rec := do(t, h, http.MethodPatch, Prefix+"/libraries/unmatched-items/ignore", `{}`, bearer(adminToken)); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty status = %d, want 422", rec.Code)
	}
	if rec := do(t, h, http.MethodPatch, Prefix+"/libraries/unmatched-items/ignore", `{"ignore":["movie:a"],"unignore":["movie:a"]}`, bearer(adminToken)); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("overlap status = %d, want 422", rec.Code)
	}
	if rec := do(t, h, http.MethodPatch, Prefix+"/libraries/unmatched-items/ignore", `{"ignore":["movie:missing"]}`, bearer(adminToken)); rec.Code != http.StatusNotFound {
		t.Fatalf("missing status = %d, want 404", rec.Code)
	}

	// In libraryDeps: movie:b is unignored, movie:d is ignored.
	rec := do(t, h, http.MethodPatch, Prefix+"/libraries/unmatched-items/ignore", `{"ignore":["movie:b"],"unignore":["movie:d"]}`, bearer(adminToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("valid patch status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var body PatchUnmatchedItemsIgnoreResult
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Ignored != 1 || body.Unignored != 1 || body.Unchanged != 0 {
		t.Fatalf("result = %+v, want {1 1 0}", body)
	}
}
