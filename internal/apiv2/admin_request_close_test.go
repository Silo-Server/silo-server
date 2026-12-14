package apiv2

import (
	"context"
	"net/http"
	"testing"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

func (a *fakeAdminRequests) CloseQueued(_ context.Context, v mediarequests.Viewer, id string, target int64, attempt int) (*mediarequests.Request, error) {
	if !v.IsAdmin || v.UserID == 0 {
		return nil, mediarequests.ErrForbidden
	}
	if id != "r-1" {
		return nil, mediarequests.ErrNotFound
	}
	if target != 0 && (target != 42 || attempt == 1) {
		return nil, mediarequests.ErrInvalidState
	}
	a.writes++
	return fixtureRequests().requests[0], nil
}

func TestAdminCloseQueued(t *testing.T) {
	deps := requestDeps(fixtureRequests())
	admin := fixtureAdminRequests()
	deps.AdminRequests = admin
	h := NewHandler(deps)
	path := Prefix + "/admin/requests/r-1/close"
	const whole = `{"scope":"request","confirm":true}`
	const copyBody = `{"scope":"copy","target_id":"42","attempt":2,"confirm":true}`
	requireProblem(t, do(t, h, http.MethodPost, path, whole, requestOwner), TypePermissionDenied)
	for _, body := range []string{
		`{"confirm":true}`, `{"scope":"request","confirm":false}`,
		`{"scope":"request","confirm":true,"target_id":"42"}`,
		`{"scope":"request","confirm":true,"attempt":0}`,
		`{"scope":"copy","confirm":true}`,
		`{"scope":"copy","confirm":true,"target_id":"42"}`,
		`{"scope":"copy","confirm":true,"target_id":"0","attempt":0}`,
		`{"scope":"copy","confirm":true,"target_id":"42","attempt":-1}`,
		`{"scope":"copy","confirm":true,"target_id":"9999999999999999999","attempt":0}`,
	} {
		requireProblem(t, do(t, h, http.MethodPost, path, body, actingRequestAdmin), TypeValidationFailed)
	}
	requireProblem(t, do(t, h, http.MethodPost, path, `{"scope":"copy","confirm":true,"target_id":"42","attempt":1}`, actingRequestAdmin), TypeConflict)
	if admin.writes != 0 {
		t.Fatal("unconfirmed or stale close accepted")
	}
	for _, body := range []string{whole, copyBody, `{"scope":"copy","confirm":true,"target_id":"42","attempt":0}`} {
		if rec := do(t, h, http.MethodPost, path, body, actingRequestAdmin); rec.Code != http.StatusOK {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
}

// A local closure must remain distinguishable from a provider failure even
// for the requester who cannot see the administrative controls.
func TestRequestClosedCopyVisibility(t *testing.T) {
	svc := fixtureRequestPlanActions()
	r := svc.requests[0]
	r.Targets[1].Closed = true
	r.Targets[0].Attempt = 2
	h := NewHandler(requestDeps(svc))
	rec := do(t, h, http.MethodGet, Prefix+"/requests/"+r.ID, "", requestOwner)
	var body struct {
		CanClose *bool            `json:"can_close"`
		Targets  []map[string]any `json:"targets"`
	}
	decodeBody(t, rec.Body, &body)
	if rec.Code != 200 || len(body.Targets) != 2 || body.Targets[1]["closed"] != true || body.CanClose != nil {
		t.Fatal(rec.Code, body)
	}
	for _, target := range body.Targets {
		if target["can_close"] != nil || target["attempt"] != nil || target["dispatch"] != nil {
			t.Fatal(target)
		}
	}
}
