package requests

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

// Season requests: a series request names the seasons it wants. A request
// made before season requests (no seasons) wants the whole series and keeps
// the old rule that any episode in the library fulfills it. A season is
// complete when every aired episode of it has a file in an enabled library
// that the person's playback-quality limit lets them play: the requester's for
// a stored request, the viewer's for a read. The library's own provider
// metadata dates the episodes, so no external service is involved. A season
// whose episodes have no air dates yet counts as complete once any of its
// episodes is present. A season dated to air later is not complete before its
// first episode airs, even if one arrived early.
//
// Once a request is completed, the rule relaxes to the old one per season
// (see seasonDelivered): an episode the server could not find would otherwise
// hold its notification open for good. A request router's report alone does
// not complete a season request (see pluginCompletionStands); the library
// does.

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
// library, by series content ID, counting only episodes with a version the
// maxPlaybackQuality ceiling lets a viewer play (empty: any version).
// CatalogPresence implements it.
type SeasonPresenceResolver interface {
	SeasonAvailability(ctx context.Context, seriesContentIDs []string, maxPlaybackQuality string) (map[string]map[int]SeasonCounts, error)
}

// SeasonDetail is one requested season as TMDB numbers it: its first air
// date (YYYY-MM-DD, empty when unknown) and episode count when the request
// was made. Download services split or merge some series' seasons
// differently (one 24-episode TMDB season is two 12-episode seasons on
// Sonarr), so router plugins match a season's episodes by air date with it
// rather than by number.
type SeasonDetail struct {
	Number       int    `json:"number"`
	FirstAirDate string `json:"first_air_date,omitempty"`
	EpisodeCount int    `json:"episode_count,omitempty"`
}

// seasonDetails describes the requested seasons from TMDB's detail, in
// request order. A season TMDB does not list (no detail) gets no entry, and
// one without an air date yet gets no episode count either, so a plugin
// matches it by number.
func seasonDetails(detail *tmdb.MediaDetail, seasons []int) []SeasonDetail {
	if detail == nil {
		return nil
	}
	var out []SeasonDetail
	for _, number := range seasons {
		i := slices.IndexFunc(detail.Seasons, func(s tmdb.SeasonSummary) bool { return s.Number == number })
		if i >= 0 {
			season := detail.Seasons[i]
			d := SeasonDetail{Number: number, FirstAirDate: season.AirDate}
			if d.FirstAirDate != "" {
				d.EpisodeCount = season.EpisodeCount
			}
			out = append(out, d)
		}
	}
	return out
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
func (s *Service) seasonCounts(ctx context.Context, match PresenceMatch, quality string) (map[int]SeasonCounts, error) {
	resolver, ok := s.presence.(SeasonPresenceResolver)
	if !ok || !match.Available || match.ContentID == "" {
		return nil, nil
	}
	bySeries, err := resolver.SeasonAvailability(ctx, []string{match.ContentID}, quality)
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

// pluginCompletionStands reports whether a request router's word that a
// target completed is enough to complete it. For a movie or a whole-series
// request it is, unless the library already holds the title only in versions
// above the requester's playback-quality ceiling: that copy is not the one
// they asked for, so the request waits for one they may play (or for library
// completion). A season request completes only once every requested
// season is complete in the library: a router may answer for the whole series
// (Seerr's AVAILABLE does), so its word says nothing about the seasons this
// request asked for. The request is still in flight here, so the relaxed rule
// a finished request gets (seasonDelivered) does not apply. A series that is
// not in the library, or a library that cannot report seasons, holds the
// target open.
func (s *Service) pluginCompletionStands(ctx context.Context, req Request) (bool, error) {
	quality, ok := s.requesterPresenceQuality(ctx, req)
	if !ok {
		return false, nil
	}
	return s.completionStandsAt(ctx, req, quality)
}

// completionStandsAt is pluginCompletionStands judged under the playback
// quality ceiling quality ("" counts every version).
func (s *Service) completionStandsAt(ctx context.Context, req Request, quality string) (bool, error) {
	if !isSeasonRequest(req) {
		return s.titleCompletionStands(ctx, req, quality)
	}
	matches, err := s.lookupPresence(ctx, req.MediaType, []PresenceCandidate{requestPresenceCandidate(req)}, quality)
	if err != nil {
		return false, err
	}
	counts, err := s.seasonCounts(ctx, matches[req.TMDBID], quality)
	if err != nil || counts == nil {
		return false, err
	}
	return seasonsDelivered(seasonProgress(req.Seasons, counts), false), nil
}

// titleCompletionStands is pluginCompletionStands for a movie or a
// whole-series request: the router's word stands unless the title is in the
// library only above the requester's ceiling.
func (s *Service) titleCompletionStands(ctx context.Context, req Request, quality string) (bool, error) {
	if quality == "" {
		return true, nil
	}
	candidates := []PresenceCandidate{requestPresenceCandidate(req)}
	playable, err := s.lookupPresence(ctx, req.MediaType, candidates, quality)
	if err != nil || playable[req.TMDBID].Available {
		return err == nil, err
	}
	held, err := s.lookupPresence(ctx, req.MediaType, candidates, "")
	if err != nil {
		return false, err
	}
	return !held[req.TMDBID].Available, nil
}

// completionCheck answers pluginCompletionStands for one request while its
// targets' statuses are applied. The answer under the requester's ceiling is
// read at most once and a 4K target reuses it when it confirms delivery;
// otherwise a 4K target reads the library with every version counting.
type completionCheck struct {
	req    Request
	known  bool
	stands bool
	err    error
}

// newCompletionCheck starts a check for req. present, when set, is the
// reconcile pass's batched answer for req (presentRequests). For an in-flight
// season request that answer is the same full-rule check, so it is used
// instead of a second library read. For a movie or whole-series request a
// true answer already shows a version the requester may play, so the
// completion stands without one.
func newCompletionCheck(req Request, present *bool) *completionCheck {
	c := &completionCheck{req: req}
	switch {
	case present == nil:
	case isSeasonRequest(req) && req.Status != StatusCompleted:
		c.known, c.stands = true, *present
	case !isSeasonRequest(req) && *present:
		c.known, c.stands = true, true
	}
	return c
}

// reported returns the status a router's report moves a target to: the one
// reported, except that a completion that does not stand, or that could not be
// checked, keeps the target's status. The check's error is kept for the caller.
// A 4K target asked for the 4K copy, so its completion is judged with every
// version counting: it stands for a movie or whole series, and for a season
// request once the seasons are in at any quality. The requester's ceiling
// holds only the HD target.
func (c *completionCheck) reported(ctx context.Context, s *Service, quality Quality, current, reported Status) Status {
	if reported != StatusCompleted || current == StatusCompleted {
		return reported
	}
	stands := c.known && c.stands // delivered under the ceiling is delivered at any quality
	var err error
	switch {
	case stands:
	case quality == Quality2160p:
		stands, err = s.completionStandsAt(ctx, c.req, "")
	case !c.known:
		stands, err = s.pluginCompletionStands(ctx, c.req)
		c.known, c.stands = true, stands
	}
	if err != nil {
		c.err = err
	}
	if !stands {
		return current
	}
	return reported
}

// msgOnlyAboveLimit is the last_error of a target whose server reports it done
// while the library holds what was asked for only above the requester's
// ceiling. A live target carries it from the first pass that saw this, so its
// updated_at dates the hold; once it is stalledTargetHorizon old the target
// fails with it.
const msgOnlyAboveLimit = "the download server reports this as done, but the library only has a version above the requester's playback quality limit"

// onlyAboveLimit reports whether a completion reported held back is held
// because the library has what was asked for only above the requester's
// ceiling, rather than not at all. ok is false when that cannot be read.
func (c *completionCheck) onlyAboveLimit(ctx context.Context, s *Service, quality Quality) (above, ok bool) {
	if quality == Quality2160p {
		return false, true // judged with every version counting: not here yet
	}
	ceiling, ok := s.requesterPresenceQuality(ctx, c.req)
	if !ok || c.err != nil {
		return false, false
	}
	if ceiling == "" || !isSeasonRequest(c.req) {
		// titleCompletionStands holds a title back for no other reason.
		return ceiling != "", true
	}
	above, err := s.heldAtAnyQuality(ctx, c.req)
	if err != nil {
		c.err = err
	}
	return above, err == nil
}

// heldTooLong reports whether a target held back by onlyAboveLimit should
// fail: it has been for stalledTargetHorizon. Such a server counts the copy it
// has as the delivery and sends no other, and a target that is neither failed
// nor completed can be neither withdrawn nor retried. A failed one can. The
// library still completes a failed request that delivered nothing if a version
// the requester may play arrives.
func (c *completionCheck) heldTooLong(ctx context.Context, s *Service, target Target) bool {
	if target.LastError != msgOnlyAboveLimit || target.UpdatedAt.After(s.now().Add(-stalledTargetHorizon)) {
		return false
	}
	// Read again under the ceiling: a batched answer may be older than a
	// copy that arrived since, and must not fail its target.
	playable, err := s.pluginCompletionStands(ctx, c.req)
	if err != nil {
		c.err = err
	}
	return err == nil && !playable
}

// A router can report completion only once, even in the submission
// response. Remember it across a transient read error without starting the
// 24-hour timer until the library confirms an above-limit copy.
const msgCheckCompletion = "the download server reports this as done, but the library check could not finish"

func awaitingCompletion(t Target) bool {
	return isLiveTarget(t) && (t.LastError == msgOnlyAboveLimit || t.LastError == msgCheckCompletion)
}

// heldAtAnyQuality reports whether the library fulfills req with every version
// counting.
func (s *Service) heldAtAnyQuality(ctx context.Context, req Request) (bool, error) {
	matches, err := s.lookupPresence(ctx, req.MediaType, []PresenceCandidate{requestPresenceCandidate(req)}, "")
	if err != nil {
		return false, err
	}
	held, _, err := s.requestFulfilled(ctx, req, matches[req.TMDBID], "")
	return held, err
}

func isSeasonRequest(req Request) bool {
	return req.MediaType == MediaTypeSeries && len(req.Seasons) > 0
}

// requestFulfilled reports whether a request's media is in the library: a
// movie or a whole-series request when the title is, a season request when
// every requested season is complete. progress is set for season requests
// whose series is in the library.
func (s *Service) requestFulfilled(ctx context.Context, req Request, match PresenceMatch, quality string) (bool, []SeasonProgress, error) {
	if req.MediaType != MediaTypeSeries || len(req.Seasons) == 0 {
		return match.Available, nil, nil
	}
	counts, err := s.seasonCounts(ctx, match, quality)
	if err != nil || counts == nil {
		return false, nil, err
	}
	progress := seasonProgress(req.Seasons, counts)
	return seasonsDelivered(progress, req.Status == StatusCompleted), progress, nil
}

// airedSeasons returns the numbers of a series' regular seasons that have
// started airing, by TMDB's dates.
func airedSeasons(detail *tmdb.MediaDetail, today time.Time) []int {
	var out []int
	for _, season := range detail.Seasons {
		if season.Number <= 0 || season.AirDate == "" || season.EpisodeCount == 0 {
			continue
		}
		aired, err := time.Parse(time.DateOnly, season.AirDate)
		if err == nil && !aired.After(today) {
			out = append(out, season.Number)
		}
	}
	return out
}

// resolveRequestedSeasons decides which seasons a new series request asks
// for: the ones named, or every aired season, minus the seasons already
// complete in the library. It answers ErrAlreadyAvailable when nothing is left
// and ErrInvalidInput for a season TMDB does not know. With no TMDB detail it
// returns the named seasons as they are (none means the whole series).
func (s *Service) resolveRequestedSeasons(ctx context.Context, named []int, detail *tmdb.MediaDetail, match PresenceMatch, quality string) ([]int, error) {
	named = normalizeSeasons(named)
	if detail == nil {
		if match.Available && len(named) == 0 {
			return nil, ErrAlreadyAvailable
		}
		return named, nil
	}
	known := map[int]bool{}
	for _, season := range detail.Seasons {
		known[season.Number] = true
	}
	for _, season := range named {
		if !known[season] {
			return nil, fmt.Errorf("%w: season %d is not a season of this series", ErrInvalidInput, season)
		}
	}
	candidates := named
	if len(candidates) == 0 {
		candidates = airedSeasons(detail, s.now())
	}
	counts, err := s.seasonCounts(ctx, match, quality)
	if err != nil {
		return nil, err
	}
	wanted := slices.DeleteFunc(slices.Clone(candidates), func(season int) bool {
		return counts[season].Complete()
	})
	if len(wanted) == 0 {
		if len(candidates) == 0 && !match.Available {
			// TMDB lists no aired season yet: request the whole series.
			return nil, nil
		}
		return nil, ErrAlreadyAvailable
	}
	return wanted, nil
}

func normalizeSeasons(seasons []int) []int {
	out := slices.DeleteFunc(slices.Clone(seasons), func(season int) bool { return season <= 0 })
	slices.Sort(out)
	return slices.Compact(out)
}

// requestSeasons builds the detail page's season list: TMDB's regular
// seasons with their library availability and whether the active request
// covers them.
func requestSeasons(detail *tmdb.MediaDetail, counts map[int]SeasonCounts, active *Request) []RequestSeason {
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
		requested := active != nil && (len(active.Seasons) == 0 || slices.Contains(active.Seasons, season.Number))
		out = append(out, RequestSeason{
			Number: season.Number, Name: season.Name, EpisodeCount: season.EpisodeCount, AirDate: season.AirDate,
			PosterPath: season.PosterPath, Availability: availability, Requested: requested,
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
