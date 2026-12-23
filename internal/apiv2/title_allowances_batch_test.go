package apiv2

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

func TestPatchAllowedTitlesEndpoint(t *testing.T) {
	viewer := with(bearer(memberToken), "X-Profile-Id", "p-owner")

	deps := fixtureDeps()
	recAllowances := &recordingAllowances{}
	deps.TitleAllowances = recAllowances
	h := newTestHandler(t, deps)

	capRec := do(t, h, http.MethodGet, Prefix+"/capabilities/title-allowances", "", viewer)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d, want 200", capRec.Code)
	}
	var caps map[string]any
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatal(err)
	}
	if caps["batch_allowed_titles"] != true {
		t.Fatalf("batch_allowed_titles = %v, want true", caps["batch_allowed_titles"])
	}

	if rec := do(t, h, http.MethodPatch, Prefix+"/profiles/p-child/allowed-titles", `{}`, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty status = %d, want 422", rec.Code)
	}
	if rec := do(t, h, http.MethodPatch, Prefix+"/profiles/p-child/allowed-titles", `{"add":["m1"],"remove":["m1"]}`, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("overlap status = %d, want 422", rec.Code)
	}

	if rec := do(t, h, http.MethodPatch, Prefix+"/profiles/p-child/allowed-titles", `{"add":["movie:heat-1995"],"remove":["movie:old"]}`, viewer); rec.Code != http.StatusNoContent {
		t.Fatalf("valid patch status = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}

	// Verify domain validation error codes map cleanly to locations.
	for _, tc := range []struct {
		code, wantLoc string
	}{
		{codeNoMaturityLimits, "path.id"},
		{codeNotATitle, "body.add"},
		{codeNoLibraryAccess, "body.add"},
	} {
		depsErr := fixtureDeps()
		depsErr.TitleAllowances = refusingTitleAllowances{err: &handlers.APIError{Status: http.StatusUnprocessableEntity, Code: tc.code, Message: "refused"}}
		hErr := newTestHandler(t, depsErr)
		rec := do(t, hErr, http.MethodPatch, Prefix+"/profiles/p-child/allowed-titles", `{"add":["movie:heat-1995"]}`, viewer)
		p := requireProblem(t, rec, TypeValidationFailed)
		if len(p.Errors) != 1 || p.Errors[0].Code != tc.code || p.Errors[0].Location != tc.wantLoc {
			t.Fatalf("code=%s got errors=%+v, want loc=%s", tc.code, p.Errors, tc.wantLoc)
		}
	}
}
