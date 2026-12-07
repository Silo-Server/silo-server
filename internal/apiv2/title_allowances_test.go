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
	err error
}

func (f refusingTitleAllowances) SetTitleAllowance(context.Context, handlers.AllowanceActor, string, string, bool) error {
	return f.err
}

func (f refusingTitleAllowances) SetServerCollectionAllowance(context.Context, handlers.AllowanceActor, string, string, bool) error {
	return f.err
}

func (f refusingTitleAllowances) Supported(context.Context, int) bool { return true }

// An allowance refusal names its reason as a field code at the request
// location it is about, so clients can tell the refusals apart without
// reading the English detail.
func TestAllowTitleRefusalCarriesFieldCode(t *testing.T) {
	refusal := &handlers.APIError{Status: http.StatusUnprocessableEntity, Code: "no_library_access", Message: "The profile cannot see the library this title is in"}
	deps := fixtureDeps()
	deps.TitleAllowances = refusingTitleAllowances{err: refusal}
	h := newTestHandler(t, deps)
	rec := do(t, h, http.MethodPut, Prefix+"/profiles/p-kid/allowed-titles/movie-1", "", with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	p := requireProblem(t, rec, TypeValidationFailed)
	requireProblemAt(t, p, "path.item_id", "no_library_access")
	if p.Detail != refusal.Message {
		t.Fatalf("detail = %q, want %q", p.Detail, refusal.Message)
	}

	limitRefusal := &handlers.APIError{Status: http.StatusUnprocessableEntity, Code: "no_maturity_limits", Message: "The profile has no rating or advisory-age limit to make an exception to"}
	deps.TitleAllowances = refusingTitleAllowances{err: limitRefusal}
	h = newTestHandler(t, deps)
	rec = do(t, h, http.MethodPut, Prefix+"/profiles/p-teen/allowed-server-collections/srv-1", "", with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	p = requireProblem(t, rec, TypeValidationFailed)
	requireProblemAt(t, p, "path.id", "no_maturity_limits")

	capRec := do(t, h, http.MethodGet, Prefix+"/capabilities/title-allowances", "", with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	if capRec.Code != http.StatusOK || !strings.Contains(capRec.Body.String(), `"server_collections":true`) {
		t.Fatalf("capability = %d %s, want server_collections:true", capRec.Code, capRec.Body)
	}
}
