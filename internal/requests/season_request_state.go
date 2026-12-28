package requests

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// SeasonRequestStateKind is what a season page offers for one season.
type SeasonRequestStateKind string

const (
	// SeasonRequestRequestable: the season can be requested now.
	SeasonRequestRequestable SeasonRequestStateKind = "requestable"
	// SeasonRequestRequested: the title's active request covers the season.
	SeasonRequestRequested SeasonRequestStateKind = "requested"
	// SeasonRequestNone: nothing to offer (requests off or not allowed, the
	// season complete, another season of the title already requested).
	SeasonRequestNone SeasonRequestStateKind = "none"
)

// SeasonRequestTitle is a library series and one of its seasons, with the
// identifiers the catalog holds for it.
type SeasonRequestTitle struct {
	Order catalog.SeasonRequestOrder
	// SeasonContentID is empty for a synthetic season derived from episodes.
	SeasonContentID string
	// SeriesContentID is the library series' content ID; the season's counts
	// use it when the external IDs have no match.
	SeriesContentID string
	TMDBID          int
	TVDBID          *int
	IMDbID          string
	Title           string
	Year            *int
	Season          int
}

// SetProviderIDs normalizes the catalog IDs when showing or rechecking a season offer.
func (t *SeasonRequestTitle) SetProviderIDs(tmdb, tvdb, imdb string) {
	t.TMDBID, _ = strconv.Atoi(catalog.NormalizeTMDBID(tmdb))
	t.TVDBID = nil
	if id, err := strconv.Atoi(strings.TrimSpace(tvdb)); err == nil && id > 0 {
		t.TVDBID = &id
	}
	t.IMDbID = strings.TrimSpace(imdb)
}

// SeasonRequestState is the request state of one season, and when it is
// requestable, the create input that requests exactly that season.
type SeasonRequestState struct {
	State   SeasonRequestStateKind
	Request *CreateRequestInput
	// The viewing profile may have requested this season or followed it.
	RequestedByViewer bool
	Following         bool
	TMDBID            int
}

// SeasonRequestState checks catalog availability without making TMDB calls
// or writing provider IDs. The bridge overlays the active plugin's requests.
// Profiles with a rating ceiling must use discovery, where the certification
// can be checked.
func (s *Service) SeasonRequestState(ctx context.Context, viewer Viewer, title SeasonRequestTitle) (SeasonRequestState, error) {
	none := SeasonRequestState{State: SeasonRequestNone}
	if s == nil || s.store == nil || title.SeriesContentID == "" || title.TMDBID <= 0 || title.Season <= 0 || title.Order.Renumbered {
		return none, nil
	}
	if err := s.ensureDiscoveryAllowed(ctx, viewer); err != nil {
		if errors.Is(err, ErrRequestsDisabled) || errors.Is(err, ErrForbidden) {
			return none, nil
		}
		return none, err
	}
	ceiling, err := s.viewerContentCeiling(ctx, viewer)
	if err != nil || ceiling != "" {
		return none, err
	}
	allowed, err := s.RequestCapabilityAllowed(ctx, viewer)
	if err != nil || !allowed {
		return none, err
	}
	more, err := s.moreSeasonsRequestable(ctx)
	if err != nil || !more {
		return none, err
	}

	// Use the same copy as Create when several series share external IDs.
	// Reading a season page must never attach a provider ID to a library item.
	matches, err := s.lookupPresence(withoutPresenceBackfill(ctx), MediaTypeSeries, []PresenceCandidate{{
		TMDBID: title.TMDBID, TVDBID: title.TVDBID, IMDbID: title.IMDbID,
	}})
	if err != nil {
		return none, err
	}
	match := matches[title.TMDBID]
	if !match.Available {
		match = PresenceMatch{Available: true, ContentID: title.SeriesContentID}
	}
	counts, err := s.seasonCounts(ctx, match)
	if err != nil {
		return none, err
	}
	if counts[title.Season].Complete() {
		return none, nil
	}
	return SeasonRequestState{State: SeasonRequestRequestable, Request: &CreateRequestInput{
		MediaType: MediaTypeSeries,
		TMDBID:    title.TMDBID,
		TVDBID:    title.TVDBID,
		IMDbID:    strings.TrimSpace(title.IMDbID),
		Title:     title.Title,
		Year:      title.Year,
		Seasons:   []int{title.Season},
	}}, nil
}
