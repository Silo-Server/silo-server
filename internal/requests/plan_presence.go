package requests

import (
	"context"
	"encoding/json"
	"maps"
	"slices"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

type deliveryCheck struct {
	req   *Request
	key   string
	attrs *v1.FulfillmentAttributes
}

// preparePlannedPresence checks accepted orders before reconciliation. Only
// legacy and unsubmitted requests need the ordinary title-level lookup.
func (s *Service) preparePlannedPresence(ctx context.Context, fc *fulfillContext, candidates []*Request) ([]*Request, error) {
	ids := make([]string, 0, len(candidates))
	for _, req := range candidates {
		ids = append(ids, req.ID)
	}
	targets, err := s.store.ListTargetsForRequests(ctx, ids)
	if err != nil {
		return nil, err
	}
	fc.plannedTargets = map[string][]Target{}
	var ordinary []*Request
	byMedia := map[MediaType][]deliveryCheck{}
	for _, req := range candidates {
		rows := targets[req.ID]
		// A partially closed legacy pair now requires its remaining tier.
		req.Targets = rows
		if len(rows) == 0 || rows[0].OperationKey == "" {
			ordinary = append(ordinary, req)
			continue
		}
		fc.plannedTargets[req.ID] = rows
		for _, t := range rows {
			if t.Dispatch != "accepted" || t.Status == StatusCompleted || t.Status == StatusFailed {
				continue
			}
			var saved plannedJob
			if err := json.Unmarshal(t.Job, &saved); err != nil || saved.Job == nil {
				// processOrder reports invalid jobs individually without blocking siblings.
				continue
			}
			byMedia[req.MediaType] = append(byMedia[req.MediaType], deliveryCheck{req, t.OperationKey, saved.Job.Attributes})
		}
	}
	fc.plannedDelivery = map[string]bool{}
	for media, checks := range byMedia {
		if err := s.checkDeliveries(ctx, media, checks, fc.plannedDelivery); err != nil {
			return nil, err
		}
	}
	return ordinary, nil
}

// A direct submission or a newly accepted operation may not have been in
// the pass snapshot. Never borrow another operation's result.
func (s *Service) cachedPlannedPresence(ctx context.Context, fc *fulfillContext, req Request, t Target, attrs *v1.FulfillmentAttributes) (bool, error) {
	if fc != nil {
		if delivered, ok := fc.plannedDelivery[t.OperationKey]; ok {
			return delivered, nil
		}
	}
	return s.plannedPresence(ctx, req, attrs)
}

func (s *Service) plannedPresence(ctx context.Context, req Request, attrs *v1.FulfillmentAttributes) (bool, error) {
	out := map[string]bool{}
	err := s.checkDeliveries(ctx, req.MediaType, []deliveryCheck{{req: &req, attrs: attrs}}, out)
	return out[""], err
}

// Resolve titles once per media type. For each distinct file requirement
// query all matching content IDs together, then evaluate the requested
// seasons independently, including when two orders refer to the same title.
func (s *Service) checkDeliveries(ctx context.Context, media MediaType, checks []deliveryCheck, out map[string]bool) error {
	items := s.deliveryLookup()
	if items == nil {
		return nil
	}
	candidates := map[int]PresenceCandidate{}
	for _, c := range checks {
		out[c.key] = false
		candidates[c.req.TMDBID] = requestPresenceCandidate(*c.req)
	}
	matches, err := s.lookupPresence(ctx, media, slices.Collect(maps.Values(candidates)))
	if err != nil {
		return err
	}
	return checkMatchedDeliveries(ctx, items, media, checks, matches, out)
}

func checkMatchedDeliveries(ctx context.Context, items deliveryLookup, media MediaType, checks []deliveryCheck, matches map[int]PresenceMatch, out map[string]bool) error {
	groups := map[catalog.DeliveryRequirements]map[string][]deliveryCheck{}
	for _, c := range checks {
		attrs := c.attrs
		if attrs.GetEdition() != "" || attrs.GetDynamicRange() != "" || len(attrs.ProtoReflect().GetUnknown()) > 0 {
			continue
		}
		m := matches[c.req.TMDBID]
		if !m.Available || m.ContentID == "" {
			continue
		}
		// A zero-height job is Standard when its tier can be inferred.
		// Leave older unconstrained requests alone. A UHD companion still
		// requires a distinct Standard file even if the primary lacks a tier.
		standard := attrs.GetHeight() == 0 && (c.req.requiredIntent() != nil ||
			slices.ContainsFunc(c.req.Targets, func(t Target) bool { return t.OperationKey != "" || t.Quality == Quality2160p }))
		d := catalog.DeliveryRequirements{Standard: standard, Height: attrs.GetHeight(), AudioLanguage: attrs.GetAudioLanguage()}
		if groups[d] == nil {
			groups[d] = map[string][]deliveryCheck{}
		}
		groups[d][m.ContentID] = append(groups[d][m.ContentID], c)
	}
	for d, group := range groups {
		ids := slices.Collect(maps.Keys(group))
		switch media {
		case MediaTypeMovie:
			movies, err := items.DeliveredMovies(ctx, ids, d)
			if err != nil {
				return err
			}
			for id, orders := range group {
				for _, op := range orders {
					out[op.key] = movies[id]
				}
			}
		case MediaTypeSeries:
			series, err := items.DeliveredSeasons(ctx, ids, d)
			if err != nil {
				return err
			}
			for id, orders := range group {
				for _, op := range orders {
					out[op.key] = deliveredSeasons(op.req, series[id])
				}
			}
		}
	}
	return nil
}

func deliveredSeasons(req *Request, rows map[int]catalog.SeasonAvailability) bool {
	if len(req.Seasons) == 0 {
		for n, row := range rows {
			// Legacy whole-series orders accepted any matching episode.
			if !req.AutomaticSeasons && row.Have > 0 {
				return true
			}
			if req.AutomaticSeasons && catalogSeasonCounts(row).hasPremieredEpisode(n) {
				return true
			}
		}
		return false
	}
	for _, n := range req.Seasons {
		if !catalogSeasonCounts(rows[n]).Complete() {
			return false
		}
	}
	return true
}

// Before a plan exists, pending requests can still be satisfied by a scan.
// Check each required version independently, just as recorded orders do.
func (s *Service) waitingVersions(ctx context.Context, media MediaType, reqs []*Request, out map[string]bool) error {
	return s.matchedVersions(ctx, media, reqs, nil, out)
}

func (s *Service) matchedVersions(ctx context.Context, media MediaType, reqs []*Request, matches map[int]PresenceMatch, out map[string]bool) error {
	var checks []deliveryCheck
	for _, req := range reqs {
		intent := req.requiredIntent()
		if intent == nil {
			continue
		}
		standard, uhd := intent.requiredVersions()
		if standard {
			checks = append(checks, deliveryCheck{req: req, key: req.ID + "/standard"})
		}
		if uhd {
			checks = append(checks, deliveryCheck{req: req, key: req.ID + "/uhd", attrs: &v1.FulfillmentAttributes{Height: 2160}})
		}
		out[req.ID] = true
	}
	if len(checks) == 0 {
		return nil
	}
	results := map[string]bool{}
	var err error
	if matches == nil {
		err = s.checkDeliveries(ctx, media, checks, results)
	} else if items := s.deliveryLookup(); items != nil {
		err = checkMatchedDeliveries(ctx, items, media, checks, matches, results)
	}
	if err != nil {
		return err
	}
	for _, check := range checks {
		if !results[check.key] {
			out[check.req.ID] = false
		}
	}
	return nil
}
