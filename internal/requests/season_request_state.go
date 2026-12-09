package requests

import (
	"context"
	"errors"
	"slices"
	"strings"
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
	TMDBID int
	TVDBID *int
	IMDbID string
	Title  string
	Year   *int
	Season int
}

// SeasonRequestState is the request state of one season, and when it is
// requestable, the create input that requests exactly that season.
type SeasonRequestState struct {
	State   SeasonRequestStateKind
	Request *CreateRequestInput
}

// SeasonRequestState answers what the series request page (GetDetail and its
// season list, gated on the request capability and on missing seasons being
// requestable) offers for one season of a series in the library, from the
// database alone: no TMDB call and no watchlist observation. A season page
// reads it for every view, so it must stay that cheap.
//
// Two inputs of the page are not available here. The page lists TMDB's
// seasons, so a season TMDB does not list is not offered there; and it hides a
// title above the profile's US certification ceiling, which this read leaves
// to the catalog's own visibility rules that let the viewer open the season.
func (s *Service) SeasonRequestState(ctx context.Context, viewer Viewer, title SeasonRequestTitle) (SeasonRequestState, error) {
	none := SeasonRequestState{State: SeasonRequestNone}
	if s == nil || s.store == nil || title.TMDBID <= 0 || title.Season <= 0 {
		return none, nil
	}
	ctx = withPolicyCache(ctx)
	if err := s.ensureDiscoveryAllowed(ctx, viewer); err != nil {
		if errors.Is(err, ErrRequestsDisabled) || errors.Is(err, ErrForbidden) {
			return none, nil
		}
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

	candidate := PresenceCandidate{TMDBID: title.TMDBID, TVDBID: title.TVDBID, IMDbID: strings.TrimSpace(title.IMDbID)}
	matches, err := s.lookupPresence(ctx, MediaTypeSeries, []PresenceCandidate{candidate})
	if err != nil {
		return none, err
	}
	match := matches[title.TMDBID]
	counts, err := s.seasonCounts(ctx, match)
	if err != nil {
		return none, err
	}
	active, err := s.store.ListActiveByTMDB(ctx, MediaTypeSeries, []int{title.TMDBID})
	if err != nil {
		return none, err
	}
	request := active[title.TMDBID]
	if request != nil && (len(request.Seasons) == 0 || slices.Contains(request.Seasons, title.Season)) {
		return SeasonRequestState{State: SeasonRequestRequested}, nil
	}
	if counts[title.Season].Complete() {
		return none, nil
	}
	policy, err := s.EffectivePolicy(ctx, viewer.UserID)
	if err != nil {
		return none, err
	}
	// The series is in the library but lacks this season, and missing seasons
	// are requestable (checked above), so the title counts as not available,
	// as GetDetail decides it.
	if !requestStateFor(viewer, policy, false, request).Requestable {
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
