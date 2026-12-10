package apiv2

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// The unavailable-seasons list splits aired from upcoming at the calendar
// date the client sends, so a season page and its picker agree on the
// viewer's local date; without one the server's UTC date is used.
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
	var body struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil || len(body.Items) != 2 {
		t.Fatalf("body %s: %v", res.Body, err)
	}
	if body.Items[0]["state"] != "missing" || body.Items[0]["aired_episode_count"] != float64(9) || body.Items[1]["state"] != "upcoming" || body.Items[1]["first_air_date"] != "2027-01-16" {
		t.Fatalf("items = %v", body.Items)
	}

	before := time.Now().UTC().Format("2006-01-02")
	if res := do(t, h, http.MethodGet, path, "", viewerHeaders()); res.Code != http.StatusOK {
		t.Fatalf("status %d: %s", res.Code, res.Body)
	}
	if got, after := fake.lastToday.Format("2006-01-02"), time.Now().UTC().Format("2006-01-02"); got != before && got != after {
		t.Fatalf("default today = %s, want the server's UTC date %s", got, after)
	}

	requireProblem(t, do(t, h, http.MethodGet, path+"?today=tomorrow", "", viewerHeaders()), TypeForStatus(http.StatusUnprocessableEntity))
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/catalog/items/series:hidden/unavailable-seasons", "", viewerHeaders()), TypeForStatus(http.StatusNotFound))
}

// Clients detect the season list through the unavailable-episodes capability.
func TestUnavailableEpisodesCapabilityAdvertisesSeasons(t *testing.T) {
	deps, _ := catalogDeps(t)
	res := do(t, newTestHandler(t, deps), http.MethodGet, Prefix+"/capabilities/unavailable-episodes", "", viewerHeaders())
	var body map[string]any
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil || res.Code != http.StatusOK {
		t.Fatalf("status %d: %s", res.Code, res.Body)
	}
	if body["state"] != "available" || body["unavailable_seasons"] != true {
		t.Fatalf("capability = %v, want available with unavailable_seasons", body)
	}
}
