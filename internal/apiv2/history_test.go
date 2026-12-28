package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// fakeHistory stands in for handlers.PersonalDataHandler: a keyset page over
// rows kept in (watched_at DESC, id DESC) order, cards rendered for every
// entry whose id it knows, and the removal command recorded as the seam
// received it.
type fakeHistory struct {
	entries []userstore.WatchHistoryEntry
	cards   map[string]handlers.CollectionItemView
	removed [][]handlers.HistoryRemovalTarget
	pages   []*userstore.HistoryKey
	err     error
}

func historyRows() []userstore.WatchHistoryEntry {
	return []userstore.WatchHistoryEntry{
		{ID: "h3", ProfileID: "p-owner", MediaItemID: "episode:heat-s01e02", WatchedAt: "2026-01-03T00:00:00Z", DurationSeconds: 2600, Completed: true, Source: userstore.WatchHistorySourcePlayback},
		{ID: "h2", ProfileID: "p-owner", MediaItemID: "movie:heat-1995", WatchedAt: "2026-01-02T03:04:05Z", DurationSeconds: 5400, Completed: true, Source: userstore.WatchHistorySourceManual},
		{ID: "h1", ProfileID: "p-owner", MediaItemID: "movie:hidden", WatchedAt: "2026-01-01T00:00:00Z", DurationSeconds: 100, Completed: false},
	}
}

func (f *fakeHistory) HistoryPage(_ context.Context, _ int, profileID string, after *userstore.HistoryKey, limit int) ([]userstore.WatchHistoryEntry, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.pages = append(f.pages, after)
	sorted := append([]userstore.WatchHistoryEntry(nil), f.entries...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].WatchedAt != sorted[j].WatchedAt {
			return sorted[i].WatchedAt > sorted[j].WatchedAt
		}
		return sorted[i].ID > sorted[j].ID
	})
	var rows []userstore.WatchHistoryEntry
	for _, e := range sorted {
		rows = append(rows, e)
		if len(rows) == limit {
			break
		}
	}
	return rows, nil
}

func (f *fakeHistory) HistoryPageCards(_ context.Context, _ handlers.SectionViewer, entries []userstore.WatchHistoryEntry) ([]handlers.HistoryCardView, error) {
	latest := make(map[string]userstore.WatchHistoryEntry)
	for _, e := range f.entries {
		if card, ok := f.cards[e.MediaItemID]; ok {
			old := latest[card.ContentID]
			if e.WatchedAt > old.WatchedAt || (e.WatchedAt == old.WatchedAt && e.ID > old.ID) {
				latest[card.ContentID] = e
			}
		}
	}
	var out []handlers.HistoryCardView
	for _, e := range entries {
		if card, ok := f.cards[e.MediaItemID]; ok && latest[card.ContentID].ID == e.ID {
			out = append(out, handlers.HistoryCardView{Item: card, Entry: e})
		}
	}
	return out, nil
}

func (f *fakeHistory) RemoveHistory(_ context.Context, _ int, _ string, _ catalogpkg.AccessFilter, targets []handlers.HistoryRemovalTarget) error {
	if f.err != nil {
		return f.err
	}
	found := slices.ContainsFunc(targets, func(t handlers.HistoryRemovalTarget) bool { return t.ContentID != "missing" })
	if !found {
		return &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "History target not found"}
	}
	f.removed = append(f.removed, targets)
	return nil
}

func newFakeHistory() *fakeHistory {
	return &fakeHistory{
		entries: historyRows(),
		cards: map[string]handlers.CollectionItemView{
			"episode:heat-s01e02": {ContentID: "series:heat", Type: "series", Title: "Heat: The Series", Genres: []string{"Crime"}, Status: "matched"},
			"movie:heat-1995":     {ContentID: "movie:heat-1995", Type: "movie", Title: "Heat", Year: 1995, Genres: []string{"Crime"}, Status: "matched"},
		},
	}
}

type fakeWrapped struct{}

func (fakeWrapped) Available(context.Context, int) (bool, error) { return true, nil }

func (fakeWrapped) Read(_ context.Context, viewer handlers.PersonalListViewer, year int, tz string) (handlers.WrappedReport, error) {
	if viewer.ProfileID != "p-owner" || viewer.UserID == 0 {
		return handlers.WrappedReport{}, handlers.ErrWrappedUnavailable
	}
	first := time.Date(2025, 12, 24, 18, 0, 0, 0, time.UTC)
	movie := handlers.WrappedTitle{Title: "Glass Harbor", Kind: "movie", Year: 1996, WatchSeconds: 10800}
	series := handlers.WrappedTitle{Title: "North Relay", Kind: "series", Year: 2025, WatchSeconds: 7200, Episodes: 3}
	start, end := movie, series
	start.Day, end.Day = "2026-01-02", "2026-02-04"
	january, february := movie, series
	january.Month, february.Month = 1, 2
	rewatch := movie
	rewatch.Watches = 2
	return handlers.WrappedReport{
		Year: year, TZ: tz, WatchSeconds: 18000, Movies: 1, Episodes: 3, ActiveDays: 3,
		BusiestDay: "2026-02-04", BusiestDaySeconds: 7200, Months: []float64{10800, 7200, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
		FirstWatchedAt: &first, Imports: []handlers.WrappedImport{{Source: "plex", CompletedAt: first.Add(-time.Hour)}},
		FirstTitle: &start, LatestTitle: &end, EpisodeRun: &end, Rewatch: &rewatch,
		TopMovies: []handlers.WrappedTitle{movie}, TopSeries: []handlers.WrappedTitle{series},
		MonthlyWinners: []handlers.WrappedTitle{january, february},
		Actor:          "Mira Vale", ActorTitles: 2, Genre: "Drama", Decade: 1990,
		LongestStreak: 2, StreakStart: start.Day, UsualHour: new(0),
	}, nil
}

func (fakeWrapped) Invitation(_ context.Context, viewer handlers.PersonalListViewer, year int, tz, action string, server bool) (string, error) {
	if year != 2026 || tz != "UTC" {
		return "", handlers.ErrInvalidInsightsQuery
	}
	if server && viewer.UserID == 2 && viewer.ProfileID == "p-primary" && action == "dismiss" {
		return "hidden", nil
	}
	if !server && viewer.UserID == 1 && viewer.ProfileID == "p-owner" && action == "claim" {
		return "prompt", nil
	}
	return "", handlers.ErrWrappedUnavailable
}

// Claiming a prompt changes what every device sees. In particular, an admin
// session with no profile may read Insights but cannot consume an invitation.
func TestWrappedInvitationAccess(t *testing.T) {
	const personal = Prefix + "/history/wrapped/invitation"
	const server = Prefix + "/admin/insights/wrapped/invitation"
	const body = `{"year":2026,"tz":"UTC","action":"claim"}`
	deps := parityDeps(false)
	deps.Wrapped = fakeWrapped{}
	deps.AdminInsights = &fakeAdminInsights{}
	h := newTestHandler(t, deps)
	for _, tc := range []struct {
		name, path string
		headers    map[string]string
		want       ProblemType
	}{
		{"personal PIN", personal, with(bearer(memberToken), profileHeader, "p-locked"), TypeProfileVerificationRequired},
		{"API key skips PIN", personal, with(bearer(apiKeyToken), profileHeader, "p-locked"), TypePermissionDenied},
		{"impersonation", personal, with(bearer(impersonatedToken), profileHeader, "p-owner"), TypePermissionDenied},
		{"ordinary profile", server, with(bearer(memberToken), profileHeader, "p-owner"), TypePermissionDenied},
		{"admin secondary", server, with(bearer(adminToken), profileHeader, "p-owner"), TypePermissionDenied},
		{"admin PIN", server, with(bearer(adminToken), profileHeader, "p-primary-locked"), TypeProfileVerificationRequired},
		{"admin without profile", server, bearer(adminToken), TypeValidationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireProblem(t, do(t, h, http.MethodPost, tc.path, body, tc.headers), tc.want)
		})
	}

	for path, headers := range map[string]map[string]string{
		Prefix + "/history/wrapped/capabilities": with(bearer(grantedAppToken), profileHeader, "p-owner"),
		Prefix + "/admin/insights/capabilities":  bearer(adminToken),
	} {
		rec := do(t, h, http.MethodGet, path, "", headers)
		var cap struct{ Invitations bool }
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &cap) != nil || cap.Invitations {
			t.Errorf("ineligible session on %s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
}
