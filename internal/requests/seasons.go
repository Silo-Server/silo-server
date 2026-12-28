package requests

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

// SeasonCounts is one season's episodes: aired, dated to air later, and
// present in a library.
type SeasonCounts struct {
	Aired    int
	Upcoming int
	Have     int
}

// Complete reports whether the season is fully in the library.
func (c SeasonCounts) Complete() bool {
	if c.Aired > 0 {
		return c.Have >= c.Aired
	}
	return c.Upcoming == 0 && c.Have > 0
}

// SeasonPresenceResolver reports per-season episode counts for series in the
// library, by series content ID. CatalogPresence implements it.
type SeasonPresenceResolver interface {
	SeasonAvailability(ctx context.Context, seriesContentIDs []string) (map[string]map[int]SeasonCounts, error)
}

// SeasonProgress is one requested season's episode counts.
type SeasonProgress struct {
	Season int
	SeasonCounts
}

// RequestSeason is one season of a series as the detail page shows it.
type RequestSeason struct {
	Number       int          `json:"-"`
	Name         string       `json:"-"`
	EpisodeCount int          `json:"-"`
	AirDate      string       `json:"-"`
	PosterPath   string       `json:"-"`
	Availability Availability `json:"-"`
	// Requested reports that the title's active request covers the season.
	Requested bool `json:"-"`
}

// AvailabilityPartial marks a season some, but not all, of whose aired
// episodes are in the library.
const AvailabilityPartial Availability = "partial"

// seasonCounts reads a series' per-season counts, or nil when the presence
// resolver cannot report seasons or the series is not in the library.
func (s *Service) seasonCounts(ctx context.Context, match PresenceMatch) (map[int]SeasonCounts, error) {
	resolver, ok := s.presence.(SeasonPresenceResolver)
	if !ok || !match.Available || match.ContentID == "" {
		return nil, nil
	}
	bySeries, err := resolver.SeasonAvailability(ctx, []string{match.ContentID})
	if err != nil {
		return nil, err
	}
	// A series in the library with no episode rows yet still has counts: none.
	if counts := bySeries[match.ContentID]; counts != nil {
		return counts, nil
	}
	return map[int]SeasonCounts{}, nil
}

// seasonProgress reports how far each requested season is, from the series'
// counts.
func seasonProgress(seasons []int, counts map[int]SeasonCounts) []SeasonProgress {
	out := make([]SeasonProgress, 0, len(seasons))
	for _, season := range seasons {
		out = append(out, SeasonProgress{Season: season, SeasonCounts: counts[season]})
	}
	return out
}

// seasonDelivered reports whether a requested season counts as in the
// library. A complete season always does; once the request is completed, so
// does a season with any episode present. A season with no episode in the
// library never does: it may not have aired yet.
func seasonDelivered(c SeasonCounts, completed bool) bool {
	return c.Complete() || (completed && c.Have > 0)
}

// seasonsDelivered reports whether every season in progress is delivered.
func seasonsDelivered(progress []SeasonProgress, completed bool) bool {
	for _, p := range progress {
		if !seasonDelivered(p.SeasonCounts, completed) {
			return false
		}
	}
	return len(progress) > 0
}

// requestSeasons builds the detail page's season list: TMDB's regular
// seasons with their library availability.
func requestSeasons(detail *tmdb.MediaDetail, counts map[int]SeasonCounts) []RequestSeason {
	var out []RequestSeason
	for _, season := range detail.Seasons {
		if season.Number <= 0 {
			continue
		}
		availability := AvailabilityMissing
		if c := counts[season.Number]; c.Complete() {
			availability = AvailabilityAvailable
		} else if c.Have > 0 {
			availability = AvailabilityPartial
		}
		out = append(out, RequestSeason{
			Number: season.Number, Name: season.Name, EpisodeCount: season.EpisodeCount, AirDate: season.AirDate,
			PosterPath: season.PosterPath, Availability: availability,
		})
	}
	return out
}

// seriesHasOpenSeason reports whether a series in the library has a regular
// season it lacks: aired and incomplete, or not aired yet. The series detail
// then stays requestable, for the missing seasons or the upcoming ones.
func seriesHasOpenSeason(detail *tmdb.MediaDetail, counts map[int]SeasonCounts) bool {
	for _, season := range detail.Seasons {
		if season.Number > 0 && !counts[season.Number].Complete() {
			return true
		}
	}
	return false
}
