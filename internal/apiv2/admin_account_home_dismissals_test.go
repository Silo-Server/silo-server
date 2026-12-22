package apiv2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/models"
)

// listingDismissals is recordingDismissals that also lists, recording the
// account and profile the list was read for.
type listingDismissals struct {
	*recordingDismissals
	listed string
}

func (f *listingDismissals) ListHomeDismissals(_ context.Context, userID int, profileID string) ([]handlers.HomeDismissalView, error) {
	f.calls++
	f.listed = fmt.Sprint(userID, " ", profileID)
	at, stamp := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC), time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	return []handlers.HomeDismissalView{
		{Surface: "continue_watching", ItemID: "movie:heat-1995", ProgressUpdatedAt: &stamp, DismissedAt: at},
		{Surface: "next_up", ItemID: "series:x", SeriesID: "series:x", DismissedAt: at, DroppedSeries: true},
	}, nil
}

// The dismissal list is read for the addressed account and profile, by any
// administrator (no Owner rule on a read), and never for a member or a
// profile of another account.
func TestAdminProfileHomeDismissalList(t *testing.T) {
	deps, _, _, recorded := adminHouseholdDeps()
	dismissals := &listingDismissals{recordingDismissals: recorded}
	deps.HomeDismissals = dismissals
	accounts := fixtureAdminAccounts()
	accounts.snapshot.User.Role = models.RoleAdmin
	deps.AdminAccounts = accounts
	h := NewHandler(deps)
	path := adminHouseholdBase + "/profiles/p-kid/home/dismissals"

	requireProblem(t, do(t, h, http.MethodGet, path, "", bearer(memberToken)), TypePermissionDenied)
	requireProblem(t, do(t, h, http.MethodGet, adminHouseholdBase+"/profiles/p-elsewhere/home/dismissals", "", actingRequestAdmin), TypeNotFound)
	if dismissals.calls != 0 {
		t.Fatal("a member or a foreign profile reached the dismissal list")
	}

	rec := do(t, h, http.MethodGet, path, "", actingRequestAdmin)
	var body struct {
		Items []map[string]any `json:"items"`
	}
	if rec.Code != http.StatusOK || dismissals.listed != "7 p-kid" || json.Unmarshal(rec.Body.Bytes(), &body) != nil || len(body.Items) != 2 {
		t.Fatalf("list = %d %s, read for %q", rec.Code, rec.Body, dismissals.listed)
	}
	card, drop := body.Items[0], body.Items[1]
	if card["surface"] != "continue_watching" || card["item_id"] != "movie:heat-1995" || card["progress_updated_at"] != "2026-03-01T10:00:00.000Z" ||
		card["dismissed_at"] != "2026-03-02T00:00:00.000Z" || card["dropped_series"] != false || card["series_id"] != nil {
		t.Fatalf("card row = %v", card)
	}
	if drop["surface"] != "next_up" || drop["item_id"] != "series:x" || drop["series_id"] != "series:x" || drop["dropped_series"] != true || drop["progress_updated_at"] != nil {
		t.Fatalf("drop row = %v", drop)
	}
}
