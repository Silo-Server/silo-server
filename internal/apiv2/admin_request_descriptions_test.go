package apiv2

import (
	"context"
	"net/http"
	"strings"
	"testing"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

type describingRequests struct{ *fakeAdminRequests }

func (d describingRequests) DescribeIntegration(_ context.Context, v mediarequests.Viewer, in mediarequests.Integration, media mediarequests.MediaType) (*mediarequests.IntegrationDescription, error) {
	if !v.IsAdmin || in.BaseURL != "http://desk.test" || in.ID != "new" {
		return nil, mediarequests.ErrInvalidInput
	}
	return &mediarequests.IntegrationDescription{
		ProfileCatalogs: []mediarequests.ProfileCatalog{{MediaType: "movie", VariantID: "ticket", Source: "opaque", Profiles: []mediarequests.RouterOption{{Value: "7", Label: "Compact"}}}},
		DisplayName:     "Ticket desk" + string(media), MediaTypes: []string{"movie"},
		Variants:        []mediarequests.IntegrationVariant{{ID: "ticket", Label: "Manual order", Default: true}},
		RouteFields:     []string{"profile_id"},
		RouteControls:   []mediarequests.IntegrationRouteControl{{Key: "profile_id", Label: "Quality profile", Control: "NUMBER"}},
		SuggestedConfig: map[string]any{},
	}, nil
}

func TestDescribeAdminIntegration(t *testing.T) {
	deps := requestDeps(fixtureRequests())
	deps.AdminRequests = describingRequests{fixtureAdminRequests()}
	h := NewHandler(deps)
	capability := do(t, h, http.MethodGet, Prefix+"/admin/requests/capabilities", "", actingRequestAdmin)
	if !strings.Contains(capability.Body.String(), `"profile_policies_supported":true`) {
		t.Fatal(capability.Code, capability.Body.String())
	}
	path := Prefix + "/admin/request-integrations/new/describe"
	body := `{"base_url":"desk.test","api_key_ref":"private-key","installation_id":"7","capability_id":"desk"}`
	if r := do(t, h, http.MethodPost, path, body, nil); r.Code != http.StatusUnauthorized {
		t.Fatal(r.Code, r.Body.String())
	}
	r := do(t, h, http.MethodPost, path, body, actingRequestAdmin)
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"control":"NUMBER"`) || !strings.Contains(r.Body.String(), `"source":"opaque"`) || strings.Contains(r.Body.String(), "private-key") || !strings.Contains(r.Body.String(), `"label":"Manual order"`) {
		t.Fatal(r.Code, r.Body.String())
	}
	for _, kind := range []string{"movie", "series"} {
		r = do(t, h, http.MethodPost, path+"?media_type="+kind, body, actingRequestAdmin)
		if r.Code != 200 || !strings.Contains(r.Body.String(), "Ticket desk"+kind) {
			t.Fatalf("missing %s scope: %d %s", kind, r.Code, r.Body.String())
		}
	}
}
