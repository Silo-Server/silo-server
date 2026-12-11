package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

type calendarFilterRecorder struct{ filters []catalog.CalendarFilter }

func (r *calendarFilterRecorder) ListEvents(_ context.Context, f catalog.CalendarFilter) ([]catalog.CalendarEvent, error) {
	r.filters = append(r.filters, f)
	return nil, nil
}

type calendarPersonalIDs struct{}

func (calendarPersonalIDs) ListFollowedItemIDs(context.Context, int, string) ([]string, error) {
	return []string{"series-1"}, nil
}

func (calendarPersonalIDs) ListFavoriteItemIDs(context.Context, int, string) ([]string, error) {
	return []string{"movie-1"}, nil
}

func (calendarPersonalIDs) ListWatchlistItemIDs(context.Context, int, string) ([]string, error) {
	return []string{"movie-1"}, nil
}

func (calendarPersonalIDs) ListWatchedItemIDs(context.Context, int, string, []string) (map[string]bool, error) {
	return nil, nil
}

// The calendar applies the viewer's quality ceiling to movies, except on the
// following, favorites and watchlist presets, which read the profile's own
// records.
func TestCalendarAppliesQualityCeilingOutsideRecords(t *testing.T) {
	for _, tc := range []struct {
		filter string
		want   string
	}{
		{calendarFilterAll, "1080p"},
		{calendarFilterFollowing, ""},
		{calendarFilterFavorites, ""},
		{calendarFilterWatchlist, ""},
	} {
		repo := &calendarFilterRecorder{}
		h := &CalendarHandler{repo: repo, personal: calendarPersonalIDs{}}
		start := time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC)
		q := CalendarQuery{Start: start, End: start.AddDate(0, 0, 7), Filter: tc.filter, Location: time.UTC}
		if _, err := h.Calendar(t.Context(), q, catalog.AccessFilter{UserID: 1, ProfileID: "p1", MaxPlaybackQuality: "1080p"}); err != nil {
			t.Fatalf("%s: %v", tc.filter, err)
		}
		if len(repo.filters) != 1 || repo.filters[0].MaxPlaybackQuality != tc.want {
			t.Errorf("%s: filters %+v, want one query with ceiling %q", tc.filter, repo.filters, tc.want)
		}
	}
}
