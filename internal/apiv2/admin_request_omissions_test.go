package apiv2

import (
	"context"
	"net/http"
	"testing"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

type partialRoutePreview struct{ previewRequestAdmin }

func (partialRoutePreview) PreviewRoute(context.Context, mediarequests.Viewer, mediarequests.MediaType, int, int) (*mediarequests.RoutePreview, error) {
	return &mediarequests.RoutePreview{Jobs: []mediarequests.Target{{Variant: "Original", IntegrationID: "films"}}, Omissions: []mediarequests.PlanOmission{{Variant: "Dub", Reason: "Unavailable", IntegrationID: "language"}}}, nil
}

func TestAdminPlanPreviewExplainsOmissions(t *testing.T) {
	deps := requestDeps(fixtureRequests())
	deps.AdminRequests = partialRoutePreview{previewRequestAdmin{fakeAdminRequests: fixtureAdminRequests()}}
	rec := do(t, NewHandler(deps), http.MethodPost, Prefix+"/admin/request-routes/preview", `{"media_type":"movie","tmdb_id":42}`, actingRequestAdmin)
	var body struct {
		Jobs      []map[string]any `json:"jobs"`
		Omissions []map[string]any `json:"omissions"`
	}
	decodeBody(t, rec.Body, &body)
	if rec.Code != 200 || len(body.Jobs) != 1 || len(body.Omissions) != 1 || body.Omissions[0]["reason"] != "Unavailable" || body.Omissions[0]["variant"] != "Dub" {
		t.Fatal(rec.Code, rec.Body.String())
	}
}
