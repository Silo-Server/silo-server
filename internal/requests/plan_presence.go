package requests

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strconv"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

type deliveryCheck struct {
	req   *Request
	key   string
	attrs *v1.FulfillmentAttributes
	bound bool
}

// Ignore extra host metadata, but never drop a provider requirement or
// recovery constraint during a rolling downgrade. Settings remain opaque.
func readStoredPlan(raw []byte) (plannedJob, error) {
	var saved struct {
		plannedJob
		Job json.RawMessage
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		return plannedJob{}, errPlanUnavailable
	}
	job := json.NewDecoder(bytes.NewReader(saved.Job))
	job.DisallowUnknownFields()
	if err := job.Decode(&saved.plannedJob.Job); err != nil || saved.plannedJob.Job == nil {
		return plannedJob{}, errPlanUnavailable
	}
	return saved.plannedJob, nil
}

func orderDelivery(req *Request, t Target) (deliveryCheck, bool) {
	saved, err := readStoredPlan(t.Job)
	if err != nil {
		return deliveryCheck{}, false
	}
	return deliveryCheck{req: req, key: t.OperationKey, attrs: saved.Job.Attributes, bound: saved.Job.ResultId != ""}, true
}

// Orders written before job requirements were saved have only a tier.
// A present, malformed job must never fall back to title or tier matching.
func hasSavedRequirements(req *Request) bool {
	return slices.ContainsFunc(req.Targets, func(t Target) bool {
		return !t.Closed && !t.Optional && t.OperationKey != "" && len(t.Job) != 0 && string(t.Job) != "{}"
	})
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
			// Previously verified copies can disappear while another order
			// is pending. Check them in the same batch as the live targets.
			if t.Closed || t.Status == StatusFailed || (t.Dispatch != dispatchAccepted && t.Dispatch != dispatchPrepared && t.Dispatch != dispatchVerified) {
				continue
			}
			if check, ok := orderDelivery(req, t); ok {
				byMedia[req.MediaType] = append(byMedia[req.MediaType], check)
			}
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
func (s *Service) cachedPlannedPresence(ctx context.Context, fc *fulfillContext, req Request, t Target, job *v1.FulfillmentJob) (bool, error) {
	if delivered, ok := fc.plannedDelivery[t.OperationKey]; ok {
		return delivered, nil
	}
	checks := []deliveryCheck{{req: &req, key: t.OperationKey, attrs: job.GetAttributes(), bound: job.GetResultId() != ""}}
	for _, sibling := range req.Targets {
		if sibling.OperationKey != t.OperationKey && !sibling.Closed && !sibling.Optional {
			if check, ok := orderDelivery(&req, sibling); ok {
				checks = append(checks, check)
			}
		}
	}
	results := map[string]bool{}
	if err := s.checkDeliveries(ctx, req.MediaType, checks, results); err != nil {
		return false, err
	}
	if fc.plannedDelivery == nil {
		fc.plannedDelivery = map[string]bool{}
	}
	maps.Copy(fc.plannedDelivery, results)
	return results[t.OperationKey], nil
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

func fileRequirement(attrs *v1.FulfillmentAttributes, legacyTier bool) catalog.DeliveryRequirements {
	return catalog.DeliveryRequirements{
		Standard: legacyTier && attrs.GetHeight() == 0 && attrs.GetMaxHeight() == 0,
		Height:   attrs.GetHeight(), MaxHeight: attrs.GetMaxHeight(), AudioLanguage: attrs.GetAudioLanguage(),
	}
}

func checkMatchedDeliveries(ctx context.Context, items deliveryLookup, media MediaType, checks []deliveryCheck, matches map[int]PresenceMatch, out map[string]bool) error {
	groups := map[catalog.DeliveryRequirements]map[string][]deliveryCheck{}
	host := resultsHost()
	for _, c := range checks {
		attrs := c.attrs
		if fulfillment.CheckEvidence(host, attrs) != nil {
			continue
		}
		m := matches[c.req.TMDBID]
		if !m.Available || m.ContentID == "" {
			continue
		}
		// Only older plans infer Standard. A negotiated result carries all
		// its requirements, including a possible ceiling or no height at all.
		legacyTier := !c.bound && (len(c.req.RequesterChoices.RequiredResults) > 0 || c.req.requiredIntent() != nil ||
			slices.ContainsFunc(c.req.Targets, func(t Target) bool { return t.OperationKey != "" || t.Quality == Quality2160p }))
		d := fileRequirement(attrs, legacyTier)
		if groups[d] == nil {
			groups[d] = map[string][]deliveryCheck{}
		}
		groups[d][m.ContentID] = append(groups[d][m.ContentID], c)
	}
	return readDeliverySnapshot(ctx, items, len(groups), func(snapshot deliveryLookup) error {
		return readDeliveryGroups(ctx, snapshot, media, groups, out)
	})
}

func readDeliverySnapshot(ctx context.Context, items deliveryLookup, requirements int, read func(deliveryLookup) error) error {
	if repo, ok := items.(*catalog.ItemRepository); ok && requirements > 1 {
		return repo.ReadDeliveries(ctx, func(snapshot catalog.DeliverySnapshot) error {
			return read(snapshot)
		})
	}
	return read(items)
}

func readDeliveryGroups(ctx context.Context, items deliveryLookup, media MediaType, groups map[catalog.DeliveryRequirements]map[string][]deliveryCheck, out map[string]bool) error {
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
		if hasSavedRequirements(req) {
			// Closures and promotion can change the required set. Saved
			// operations take precedence over the original selection.
			out[req.ID] = false
			for _, t := range req.Targets {
				if t.Optional || t.Closed {
					continue
				}
				check, ok := orderDelivery(req, t)
				if !ok {
					out[req.ID] = false
					break
				}
				checks = append(checks, check)
				out[req.ID] = true
			}
			continue
		}
		if len(req.RequesterChoices.RequiredResults) > 0 {
			out[req.ID] = true
			for i, result := range req.RequesterChoices.RequiredResults {
				if result.unsupported != nil {
					out[req.ID] = false
					break
				}
				checks = append(checks, deliveryCheck{req: req, key: req.ID + "/" + strconv.Itoa(i), attrs: result.Attributes, bound: result.ResultID != ""})
			}
			continue
		}
		// A legacy resolver can still check ordinary season counts when
		// there are neither saved requirements nor an explicit selection.
		if matches != nil && s.deliveryLookup() == nil && req.RequesterChoices.deliveryIntent() == nil {
			continue
		}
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
