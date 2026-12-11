package apiv2

import (
	"net/http"
	"testing"
	"time"
)

// The unavailable-seasons list splits aired from upcoming at the calendar
// date the client sends, so a season page and its picker agree on the
// viewer's local date; without one the server's UTC date is used. A today
// that is not a date Postgres can store is rejected like a malformed one. The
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

	for _, today := range []string{"tomorrow", "2027-13-01", "0000-01-01"} {
		requireProblem(t, do(t, h, http.MethodGet, path+"?today="+today, "", viewerHeaders()), TypeValidationFailed)
	}
}
