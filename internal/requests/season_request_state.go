package requests

import (
	"context"
	"errors"
	"slices"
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

// SetProviderIDs normalizes the catalog IDs identically at offer and insert.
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
	// When requested: whether the viewing profile made the active request,
	// whether it will be notified when the title arrives (it requested or
	// follows it), and the title's TMDB ID, which following is keyed by.
	RequestedByViewer bool
	Following         bool
	TMDBID            int
}

// SeasonRequestState answers what may be requested for one season of a series
// in the library, never offering more than the series request page (GetDetail
// and its season list, gated on the request capability and on missing seasons
// being requestable) offers for it, except a season TMDB does not list (see
// below), and sometimes less. It reads the database
// alone and writes nothing: no TMDB call, no watchlist observation
// and no provider ID backfill. A season page
// reads it for every view, so it must stay that cheap.
//
// requestable promises that the season is in the library series, not
// complete in versions the viewer may play, not covered by an active request,
// and that the viewer may request it. One input of the page is not available
// here: the page lists TMDB's seasons, so a season TMDB does not list (yet, or
// under another number) is answered requestable and createRequest then refuses
// it when it can read the series from TMDB. The page also hides
// titles above the profile's US certification ceiling, which needs TMDB, so a
// profile with an age-rating limit gets none here and requests from that page.
func (s *Service) SeasonRequestState(ctx context.Context, viewer Viewer, title SeasonRequestTitle) (SeasonRequestState, error) {
	none := SeasonRequestState{State: SeasonRequestNone}
	if s == nil || s.store == nil || title.SeriesContentID == "" || title.TMDBID <= 0 || title.Season <= 0 || title.Order.Renumbered {
		return none, nil
	}
	ctx = withPolicyCache(ctx)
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

	active, err := s.store.ListActiveByTMDB(ctx, MediaTypeSeries, []int{title.TMDBID})
	if err != nil {
		return none, err
	}
	request := active[title.TMDBID]
	if request != nil && (len(request.Seasons) == 0 || slices.Contains(request.Seasons, title.Season)) {
		following, err := s.followedTitles(ctx, viewer, MediaTypeSeries, map[int]*Request{title.TMDBID: request})
		if err != nil {
			return none, err
		}
		return SeasonRequestState{State: SeasonRequestRequested, RequestedByViewer: request.requestedBy(viewer),
			Following: following[title.TMDBID], TMDBID: title.TMDBID}, nil
	}
	// An active request for other seasons rules out requesting this one (one
	// active request per title), so the counts below are not needed.
	if request != nil {
		return none, nil
	}
	// Use the same copy as Create when several series share external IDs.
	// Reading a season page must never attach a provider ID to a library item.
	// Only versions within the viewer's playback-quality limit count.
	quality := s.viewerPresenceQuality(ctx, viewer)
	matches, err := s.lookupPresence(withoutPresenceBackfill(ctx), MediaTypeSeries, []PresenceCandidate{{
		TMDBID: title.TMDBID, TVDBID: title.TVDBID, IMDbID: title.IMDbID,
	}}, quality)
	if err != nil {
		return none, err
	}
	match := matches[title.TMDBID]
	if !match.Available {
		match = PresenceMatch{Available: true, ContentID: title.SeriesContentID}
	}
	counts, err := s.seasonCounts(ctx, match, quality)
	if err != nil {
		return none, err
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
	if !requestStateFor(viewer, policy, false, nil).Requestable {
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
