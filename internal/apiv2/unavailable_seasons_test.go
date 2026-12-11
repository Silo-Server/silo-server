package apiv2

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"
)

// The unavailable-seasons list splits aired from upcoming at the calendar
// date the client sends, so a season page and its picker agree on the
// viewer's local date; without one the server's UTC date is used. A today
// that is empty, or not a date Postgres can store, is rejected like a
// malformed one: empty is not omission. The
// response shapes and errors are pinned by the contract fixtures.
func TestListCatalogItemUnavailableSeasonsUsesTheClientsDate(t *testing.T) {
	deps, fake := catalogDeps(t)
	h := newTestHandler(t, deps)
	path := Prefix + "/catalog/items/series:severance/unavailable-seasons"

	res := do(t, h, http.MethodGet, path+"?today=2027-01-06", "", viewerHeaders())
	if res.Code != http.StatusOK {
		t.Fatalf("status %d: %s", res.Code, res.Body)
	}
	if got := fake.lastToday.Format("2006-01-02"); got != "2027-01-06" {
		t.Fatalf("today = %s, want the client's 2027-01-06", got)
	}

	before := time.Now().UTC().Format("2006-01-02")
	if res := do(t, h, http.MethodGet, path, "", viewerHeaders()); res.Code != http.StatusOK {
		t.Fatalf("status %d: %s", res.Code, res.Body)
	}
	if got, after := fake.lastToday.Format("2006-01-02"), time.Now().UTC().Format("2006-01-02"); got != before && got != after {
		t.Fatalf("default today = %s, want the server's UTC date %s", got, after)
	}

	for _, today := range []string{"0000-01-01", ""} { // malformed dates: the invalid_today contract fixture
		requireProblem(t, do(t, h, http.MethodGet, path+"?today="+today, "", viewerHeaders()), TypeValidationFailed)
	}
}

// A client built from the schema must decode a server that predates
// unavailable_seasons, so the field is optional; this server always sends it.
func TestUnavailableSeasonsCapabilityFieldIsOptionalAndSent(t *testing.T) {
	schemas := generatedDocument(t)["components"].(map[string]any)["schemas"].(map[string]any)
	schema := schemas["UnavailableEpisodesCapability"].(map[string]any)
	if schema["properties"].(map[string]any)["unavailable_seasons"] == nil {
		t.Fatal("schema lacks unavailable_seasons")
	}
	if required, _ := schema["required"].([]any); slices.Contains(required, any("unavailable_seasons")) {
		t.Fatal("unavailable_seasons is required; servers that predate it leave it out")
	}

	res := do(t, NewHandler(fixtureDeps()), http.MethodGet, Prefix+"/capabilities/unavailable-episodes", "", profileOwner())
	if res.Code != http.StatusOK {
		t.Fatalf("status %d: %s", res.Code, res.Body)
	}
	var body struct {
		UnavailableSeasons *bool `json:"unavailable_seasons"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.UnavailableSeasons == nil || !*body.UnavailableSeasons {
		t.Fatalf("unavailable_seasons = %v, want true: %s", body.UnavailableSeasons, res.Body)
	}
}
