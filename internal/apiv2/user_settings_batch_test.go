package apiv2

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestUpdateSettingValuesBatchEndpoint(t *testing.T) {
	deps := fixtureDeps()
	h := newTestHandler(t, deps)
	viewer := with(bearer(memberToken), "X-Profile-Id", "p-owner")

	capRec := do(t, h, http.MethodGet, Prefix+"/settings/contract/capabilities", "", viewer)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d, want 200", capRec.Code)
	}
	var caps map[string]any
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatal(err)
	}
	if caps["supports_batched_writes"] != true {
		t.Fatalf("supports_batched_writes = %v, want true", caps["supports_batched_writes"])
	}

	// Empty entries -> 422.
	if rec := do(t, h, http.MethodPut, Prefix+"/settings/values/batch", `{"entries":[]}`, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty entries status = %d, want 422", rec.Code)
	}

	// Another profile without permission -> 403 preserved (not masked as 422).
	if rec := do(t, h, http.MethodPut, Prefix+"/settings/values/batch",
		`{"entries":[{"key":"ui.theme","scope":"profile","profile_id":"p-other","value":"dark"}]}`, viewer); rec.Code != http.StatusForbidden {
		t.Fatalf("other profile status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}

	bad := do(t, h, http.MethodPut, Prefix+"/settings/values/batch",
		`{"entries":[{"key":"ui.theme","scope":"profile","value":"dark"},{"key":"unknown.setting","scope":"profile","value":"any"}]}`, viewer)
	requireProblemAt(t, requireProblem(t, bad, TypeValidationFailed), "body.entries[1].key", codeInvalid)

	// Valid batch write + delete -> 200 with ordered items.
	rec := do(t, h, http.MethodPut, Prefix+"/settings/values/batch",
		`{"entries":[{"key":"ui.theme","scope":"profile","value":"dark"},{"key":"ui.theme","scope":"account","delete":true}]}`, viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid batch status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var body SettingValueCollection
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Items) != 2 || !body.Items[0].IsSet || body.Items[1].IsSet {
		t.Fatalf("unexpected items: %+v", body.Items)
	}
}
