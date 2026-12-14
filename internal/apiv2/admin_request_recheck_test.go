package apiv2

import (
	"context"
	"net/http"
	"strings"
	"testing"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

type recheckAdmin struct{ *fakeAdminRequests }

func (r recheckAdmin) RecheckOrder(_ context.Context, v mediarequests.Viewer, id string, target int64) (*mediarequests.Target, error) {
	if !v.IsAdmin {
		return nil, mediarequests.ErrForbidden
	}
	if id != "r-1" || target != 42 {
		return nil, mediarequests.ErrNotFound
	}
	return &mediarequests.Target{ID: target, Dispatch: "uncertain", Status: mediarequests.StatusQueued, OperationKey: "secret", Job: []byte("sensitive")}, nil
}

func TestAdminOrderRecheck(t *testing.T) {
	deps := requestDeps(fixtureRequests())
	deps.AdminRequests = recheckAdmin{fixtureAdminRequests()}
	h := NewHandler(deps)
	path := Prefix + "/admin/requests/r-1/targets/42/recheck"
	requireProblem(t, do(t, h, http.MethodPost, path, "{}", requestOwner), TypePermissionDenied)
	r := do(t, h, http.MethodPost, path, "{}", actingRequestAdmin)
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"dispatch":"uncertain"`) || strings.Contains(r.Body.String(), "secret") || strings.Contains(r.Body.String(), "sensitive") {
		t.Fatal(r.Code, r.Body.String())
	}
	requireProblem(t, do(t, h, http.MethodPost, strings.Replace(path, "r-1", "r-2", 1), "{}", actingRequestAdmin), TypeNotFound)
}

func (r recheckAdmin) ConfirmOrderRejection(_ context.Context, v mediarequests.Viewer, id string, target int64, attempt int) (*mediarequests.Target, error) {
	if !v.IsAdmin {
		return nil, mediarequests.ErrForbidden
	}
	if attempt != 2 {
		return nil, mediarequests.ErrInvalidState
	}
	return &mediarequests.Target{ID: target, Dispatch: "rejected", Status: mediarequests.StatusFailed}, nil
}

func TestAdminOrderRejectionMustBeExplicit(t *testing.T) {
	deps := requestDeps(fixtureRequests())
	deps.AdminRequests = recheckAdmin{fixtureAdminRequests()}
	h := NewHandler(deps)
	path := Prefix + "/admin/requests/r-1/targets/42/confirm-rejection"
	ok := `{"attempt":2,"confirm_not_accepted":true}`
	requireProblem(t, do(t, h, http.MethodPost, path, ok, requestOwner), TypePermissionDenied)
	requireProblem(t, do(t, h, http.MethodPost, path, `{"attempt":2,"confirm_not_accepted":false}`, actingRequestAdmin), TypeValidationFailed)
	requireProblem(t, do(t, h, http.MethodPost, path, `{"attempt":1,"confirm_not_accepted":true}`, actingRequestAdmin), TypeConflict)
	r := do(t, h, http.MethodPost, path, ok, actingRequestAdmin)
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"dispatch":"rejected"`) {
		t.Fatal(r.Code, r.Body.String())
	}
}
