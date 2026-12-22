package metadata

import (
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A TBA/TBD episode whose debt is parked is checked again a day after it airs,
// so its title arrives without a manual refresh (#5531). Once that day has
// passed it keeps its cadence, as do a missing still and an undated episode.
func TestParkedProvisionalEpisodeTitleIsCheckedAroundItsAirDate(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	parked := refreshDebtEpisodeTerminalAttempts
	day := 24 * time.Hour
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	for _, tc := range []struct {
		name string
		ep   *models.Episode
		want time.Time
	}{
		{"airs in 10 days", &models.Episode{Title: "TBA", AirDate: at(10 * day)}, now.Add(11 * day)},
		{"airs in 2 hours", &models.Episode{Title: "TBD", AirDate: at(2 * time.Hour)}, now.Add(day + 2*time.Hour)},
		{"aired 2 hours ago", &models.Episode{Title: "TBD", AirDate: at(-2 * time.Hour)}, now.Add(22 * time.Hour)},
		{"aired exactly a day ago", &models.Episode{Title: "TBD", AirDate: at(-day)}, now.Add(44*day + time.Minute)},
		{"aired 3 days ago", &models.Episode{Title: "TBD", AirDate: at(-3 * day)}, now.Add(42*day + time.Minute)},
		{"titled, aired 2 hours ago", &models.Episode{Title: "Pilot", AirDate: at(-2 * time.Hour)}, now.Add(45*day - 2*time.Hour + time.Minute)},
		{"titled, missing still", &models.Episode{Title: "Pilot", AirDate: at(-3 * day)}, now.Add(42*day + time.Minute)},
		{"undated TBA", &models.Episode{Title: "TBA"}, now.Add(refreshDebtTerminalDelay)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := nextRefreshAtForEpisodeDebt(RefreshDebtReasonEpisodeIncomplete, parked, now, tc.ep)
			if !got.Equal(tc.want) {
				t.Fatalf("next refresh = %s, want %s", got.Sub(now), tc.want.Sub(now))
			}
		})
	}
}
