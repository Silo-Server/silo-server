package apiv2

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

// refusingTitleAllowances refuses every allowance write with the given error.
type refusingTitleAllowances struct {
	TitleAllowanceService
	err               error
	serverCollections bool
}

func (f refusingTitleAllowances) SetTitleAllowance(context.Context, handlers.AllowanceActor, string, string, bool) error {
	return f.err
}
func (f refusingTitleAllowances) PatchTitleAllowances(context.Context, handlers.AllowanceActor, string, []string, []string) error {
	return f.err
}

func (f refusingTitleAllowances) SetServerCollectionAllowance(context.Context, handlers.AllowanceActor, string, string, bool) error {
	return f.err
}

func (f refusingTitleAllowances) AllowCollectionTitles(context.Context, handlers.AllowanceActor, string, string) (int, error) {
	return 0, f.err
}

func (f refusingTitleAllowances) Supported(context.Context, int) bool { return true }

func (f refusingTitleAllowances) ServerCollectionsSupported(context.Context, int) bool {
	return f.serverCollections
}

// An allowance refusal names its reason as a field code at the request
// location it is about, so clients can tell the refusals apart without
// reading the English detail.
func TestAllowTitleRefusalCarriesFieldCode(t *testing.T) {
	refusal := &handlers.APIError{Status: http.StatusUnprocessableEntity, Code: "no_library_access", Message: "The profile cannot see the library this title is in"}
	deps := fixtureDeps()
	deps.TitleAllowances = refusingTitleAllowances{err: refusal, serverCollections: true}
	h := newTestHandler(t, deps)
	rec := do(t, h, http.MethodPut, Prefix+"/profiles/p-kid/allowed-titles/movie-1", "", with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	p := requireProblem(t, rec, TypeValidationFailed)
	requireProblemAt(t, p, "path.item_id", "no_library_access")
	if p.Detail != refusal.Message {
		t.Fatalf("detail = %q, want %q", p.Detail, refusal.Message)
	}

	limitRefusal := &handlers.APIError{Status: http.StatusUnprocessableEntity, Code: "no_maturity_limits", Message: "The profile has no rating or advisory-age limit to make an exception to"}
	deps.TitleAllowances = refusingTitleAllowances{err: limitRefusal, serverCollections: true}
	h = newTestHandler(t, deps)
	rec = do(t, h, http.MethodPut, Prefix+"/profiles/p-teen/allowed-server-collections/srv-1", "", with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	p = requireProblem(t, rec, TypeValidationFailed)
	requireProblemAt(t, p, "path.id", "no_maturity_limits")

	capRec := do(t, h, http.MethodGet, Prefix+"/capabilities/title-allowances", "", with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	if capRec.Code != http.StatusOK || !strings.Contains(capRec.Body.String(), `"server_collections":true`) {
		t.Fatalf("capability = %d %s, want server_collections:true", capRec.Code, capRec.Body)
	}

	// When server collections are not wired, the capability reports false.
	deps.TitleAllowances = refusingTitleAllowances{err: limitRefusal, serverCollections: false}
	h = newTestHandler(t, deps)
	capRec = do(t, h, http.MethodGet, Prefix+"/capabilities/title-allowances", "", with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	if capRec.Code != http.StatusOK || !strings.Contains(capRec.Body.String(), `"server_collections":false`) {
		t.Fatalf("unwired capability = %d %s, want server_collections:false", capRec.Code, capRec.Body)
	}

	// Admin profile allowance writes carry the same field codes at path.profile_id.
	adminDeps, _, _, _ := adminHouseholdDeps()
	adminDeps.TitleAllowances = refusingTitleAllowances{err: limitRefusal, serverCollections: true}
	adminH := NewHandler(adminDeps)
	adminRec := do(t, adminH, http.MethodPut, adminHouseholdBase+"/profiles/p-kid/allowed-server-collections/srv-1", "", actingRequestAdmin)
	adminP := requireProblem(t, adminRec, TypeValidationFailed)
	requireProblemAt(t, adminP, "path.profile_id", "no_maturity_limits")

	// copy-collection POST routes report invalid_query at body.collection_id (not path.collection_id).
	queryRefusal := &handlers.APIError{Status: http.StatusUnprocessableEntity, Code: "invalid_query", Message: "The smart collection's query cannot be read"}
	deps.TitleAllowances = refusingTitleAllowances{err: queryRefusal, serverCollections: true}
	h = newTestHandler(t, deps)
	copyRec := do(t, h, http.MethodPost, Prefix+"/profiles/p-kid/allowed-titles/copy-collection", `{"collection_id":"col-1"}`, with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	requireProblemAt(t, requireProblem(t, copyRec, TypeValidationFailed), "body.collection_id", codeInvalid)

	adminDeps.TitleAllowances = refusingTitleAllowances{err: queryRefusal, serverCollections: true}
	adminH = NewHandler(adminDeps)
	adminCopyRec := do(t, adminH, http.MethodPost, adminHouseholdBase+"/profiles/p-kid/allowed-titles/copy-collection", `{"collection_id":"col-1"}`, actingRequestAdmin)
	requireProblemAt(t, requireProblem(t, adminCopyRec, TypeValidationFailed), "body.collection_id", codeInvalid)
}
