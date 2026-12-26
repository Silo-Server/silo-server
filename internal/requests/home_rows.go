package requests

import (
	"context"
	"errors"

	"github.com/Silo-Server/silo-server/internal/access"
)

// requestedRowWindow is how many requests a Home request row reads: the
// newest active ones that can be available (ListFilter.AvailableCandidates),
// newest first. A title whose request is older than the window leaves the
// row.
const requestedRowWindow = 200

// RequestsEnabled reports whether requests are on for the server, so a
// surface that offers request features can leave them out while they are off.
func (s *Service) RequestsEnabled(ctx context.Context) (bool, error) {
	if err := s.ensureRequestsEnabled(ctx); err != nil {
		if errors.Is(err, ErrRequestsDisabled) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// AvailableRequestedContentIDs returns the library content IDs of requested
// titles that are available, newest request first and each title once.
// With a userID and a profileID it reads the requests that profile made on
// that account; with neither, every account's. One without the other lists
// nothing, since a profile ID is unique only within its account. Available
// means what the request pages show (Request.State), so a season request
// counts once its seasons are in. It reads only the newest
// requestedRowWindow candidates and nothing while requests are off. It never
// writes: a presence match by TVDB or IMDb ID leaves the TMDB ID backfill to
// the request pages and the reconcile pass.
func (s *Service) AvailableRequestedContentIDs(ctx context.Context, userID int, profileID string) ([]string, error) {
	if (userID > 0) != (profileID != "") {
		return nil, nil
	}
	enabled, err := s.RequestsEnabled(ctx)
	if err != nil || !enabled {
		return nil, err
	}
	filter := ListFilter{
		Outcome:              OutcomeActive,
		RequestedByUserID:    userID,
		RequestedByProfileID: profileID,
		AvailableCandidates:  true,
		Limit:                maxRequestListLimit,
	}
	// Pages continue from the last request read, not an offset, so a request
	// that leaves the list between the reads can't shift the second page past
	// one that is still in it.
	var reqs []*Request
	for len(reqs) < requestedRowWindow {
		page, err := s.store.ListAdmin(ctx, filter)
		if err != nil {
			return nil, err
		}
		reqs = append(reqs, page...)
		if len(page) < filter.Limit {
			break
		}
		last := page[len(page)-1]
		filter.Before = &RequestPageKey{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	if err := s.attachLibraryContent(withoutPresenceBackfill(ctx), reqs...); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(reqs))
	seen := make(map[string]struct{}, len(reqs))
	for _, req := range reqs {
		if req.State() != StateAvailable {
			continue
		}
		if _, dup := seen[req.LibraryContentID]; dup {
			continue
		}
		seen[req.LibraryContentID] = struct{}{}
		ids = append(ids, req.LibraryContentID)
	}
	return ids, nil
}

// preloadRequesterQualities reads the ceilings of the requesters of reqs
// together into the policy cache of ctx when the viewer store supports
// batching: Recently Requested, a page of the admin list and a reconcile pass
// can name a different profile for every title.
func (s *Service) preloadRequesterQualities(ctx context.Context, reqs []*Request) {
	resolver, ok := s.entitlements.(interface {
		MaxPlaybackQualities(context.Context, []Viewer) map[Viewer]string
	})
	if !ok || s.presence == nil || len(reqs) < 2 {
		return
	}
	cache, ok := ctx.Value(policyCacheKey{}).(*policyCache)
	if !ok {
		return
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	seen := map[Viewer]bool{}
	var viewers []Viewer
	for _, req := range reqs {
		if req == nil || req.TMDBID <= 0 {
			continue
		}
		v := Viewer{UserID: req.RequestedByUserID, ProfileID: req.RequestedByProfileID}
		if _, known := cache.qualities[requesterKey{v.UserID, v.ProfileID}]; !known && !seen[v] {
			viewers = append(viewers, v)
			seen[v] = true
		}
	}
	if len(viewers) < 2 {
		return
	}
	for v, ceiling := range resolver.MaxPlaybackQualities(ctx, viewers) {
		cache.qualities[requesterKey{v.UserID, v.ProfileID}] = knownQuality{quality: access.NormalizePlaybackQuality(ceiling), ok: true}
	}
}

type skipPresenceBackfillKey struct{}

// withoutPresenceBackfill marks a read whose presence lookups must not write
// the TMDB ID they matched by another ID, such as a Home row that every page
// load reads.
func withoutPresenceBackfill(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipPresenceBackfillKey{}, true)
}

func presenceBackfillAllowed(ctx context.Context) bool {
	skip, _ := ctx.Value(skipPresenceBackfillKey{}).(bool)
	return !skip
}
