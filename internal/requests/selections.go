package requests

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

const versionAutomatic = "automatic"

// RequestSelection exposes only an active result and the viewer's relationship
// to it. The lifecycle row owns the selection's stable ID, orders and events.
type RequestSelection struct {
	ID, Version                             string
	ResultLabels                            []string
	Status                                  Status
	Seasons                                 []int
	RequestedByViewer, Following, CanCancel bool
}

type selectionReader interface {
	ListActiveSelections(context.Context, MediaType, []int) (map[int][]*Request, error)
}

func (s *Service) activeSelections(ctx context.Context, media MediaType, id int) ([]*Request, error) {
	if store, ok := s.store.(selectionReader); ok {
		active, err := store.ListActiveSelections(ctx, media, []int{id})
		return active[id], err
	}
	active, err := s.store.ListActiveByTMDB(ctx, media, []int{id})
	if req := active[id]; req != nil {
		return []*Request{req}, err
	}
	return nil, err
}

// Reserve every live copy against duplicate orders. Only required copies
// determine the result a follower waits for and the files that must arrive.
func selectionVersion(req *Request) string {
	return requestVersion(req, true)
}

func requestVersion(req *Request, includeOptional bool) string {
	if intent := req.RequesterChoices.Intent; intent != nil {
		// The public version field is an enum. A provider reference or
		// companion label cannot represent a legacy tier.
		if intent.Selection != legacyStandardSlot && intent.Selection != versionUHD && intent.Selection != versionBoth {
			return versionAutomatic
		}
		if len(intent.Includes) != 0 {
			return versionBoth
		}
		return intent.Selection
	}
	// Older routers described the acquisition quality, but promised one
	// notification for the title. Do not treat those targets as exact
	// versions or admit an overlapping selection while they are active.
	// An explicit copy closure narrows that reservation to its siblings.
	if !req.hasPlannedOrders() && req.RequesterChoices.AutomaticVersion == "" && !slices.ContainsFunc(req.Targets, func(t Target) bool { return t.Closed }) {
		return versionAutomatic
	}
	if len(req.Targets) > 0 {
		return targetVersion(req.Targets, includeOptional)
	}
	if v := req.RequesterChoices.AutomaticVersion; v != "" {
		return v
	}
	return versionAutomatic
}

func targetVersion(targets []Target, includeOptional bool) string {
	var hd, uhd bool
	for _, t := range targets {
		if t.Closed || t.Optional && (!includeOptional || !isLiveTarget(t)) {
			continue
		}
		switch t.Quality {
		case Quality1080p:
			hd = true
		case Quality2160p:
			uhd = true
		default:
			if t.OperationKey == "" {
				return versionAutomatic
			}
			// The compatibility column has no label for e.g. 4320p.
			// Retain the authorized tier without changing the file requirement.
			if plan, err := readStoredPlan(t.Job); err == nil && plan.UHD {
				uhd = true
			} else {
				hd = true
			}
		}
	}
	return versionLabel(hd, uhd)
}

func versionLabel(hd, uhd bool) string {
	switch {
	case hd && uhd:
		return versionBoth
	case hd:
		return legacyStandardSlot
	case uhd:
		return versionUHD
	default:
		return versionAutomatic
	}
}

// Before planning, the approved requirements reserve the result. Once
// planned, use the remaining operations, including live optional orders
// only for duplicate checks. Follows cover required deliveries alone.
func selectionResults(req *Request, includeOptional bool) ([]resultRequirement, bool) {
	saved := req.RequesterChoices.RequiredResults
	if !req.hasPlannedOrders() {
		if len(saved) == 0 && req.RequesterChoices.Intent != nil && requestVersion(req, false) == versionAutomatic {
			return nil, false
		}
		return saved, !slices.ContainsFunc(saved, func(r resultRequirement) bool { return r.unsupported != nil })
	}
	results, ok := plannedResults(req.Targets, includeOptional)
	if !ok || len(results) == 0 && len(saved) > 0 {
		return nil, false
	}
	if !slices.ContainsFunc(results, func(r resultRequirement) bool { return r.ResultID != "" }) {
		return nil, true
	}
	return results, true
}

func plannedResults(targets []Target, includeOptional bool) ([]resultRequirement, bool) {
	var results []resultRequirement
	var legacy bool
	for _, t := range targets {
		if t.Closed || t.Optional && (!includeOptional || !isLiveTarget(t)) {
			continue
		}
		order, err := readStoredPlan(t.Job)
		if err != nil {
			// Earlier hosts stored only the quality and optional flag.
			var old struct{ Job json.RawMessage }
			if len(t.Job) != 0 && (json.Unmarshal(t.Job, &old) != nil || old.Job != nil) {
				return nil, false
			}
			legacy = true
			continue
		}
		if order.Job.ResultId != "" && (order.PluginID == "" || order.Capability == "") {
			return nil, false
		}
		results, err = addRequirement(results, resultRequirement{
			PluginID: order.PluginID, CapabilityID: order.Capability, Label: safeOptionLabel(t.Variant, ""),
			ResultID: order.Job.ResultId, Attributes: order.Job.Attributes,
		})
		if err != nil {
			return nil, false
		}
	}
	return results, !legacy || len(results) == 0
}

func (r resultRequirement) tier() string {
	if r.Attributes.GetHeight() >= 2160 {
		return versionUHD
	}
	return legacyStandardSlot
}

func (r resultRequirement) selectionRef() string {
	if r.ResultID == "" {
		return r.tier()
	}
	return resultRef(Integration{PluginID: r.PluginID, CapabilityID: r.CapabilityID}, r.ResultID)
}

// Unreadable or ambiguous reservations cannot establish disjoint work.
// A changed file requirement under the same result ID still conflicts.
func shareResult(a, b *Request) bool {
	left, okA := selectionResults(a, true)
	right, okB := selectionResults(b, true)
	if !okA || !okB {
		return true
	}
	if len(left) == 0 && len(right) == 0 {
		x, y := selectionVersion(a), selectionVersion(b)
		if x == versionUHD && y == legacyStandardSlot || x == legacyStandardSlot && y == versionUHD {
			return false
		}
		return true
	}
	if len(left) == 0 || len(right) == 0 {
		return true
	}
	for _, x := range left {
		for _, y := range right {
			if x.ResultID == "" || y.ResultID == "" || x.sameIdentity(y) {
				return true
			}
		}
	}
	return false
}

// An unnamed scope covers every season.
func selectionOverlap(a, b *Request) bool {
	overlap := len(a.Seasons) == 0 || len(b.Seasons) == 0 || slices.ContainsFunc(a.Seasons, func(n int) bool { return slices.Contains(b.Seasons, n) })
	return overlap && shareResult(a, b)
}

func (s *Service) selectionSummaries(ctx context.Context, viewer Viewer, rows []*Request) ([]RequestSelection, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	follows, err := s.store.FollowedRequests(ctx, ids, viewer)
	if err != nil {
		return nil, err
	}
	out := make([]RequestSelection, 0, len(rows))
	for _, r := range rows {
		if r.Status == StatusCompleted {
			continue
		}
		own := r.requestedBy(viewer)
		// A reservation prevents duplicate orders but an administrator
		// can still approve a different automatic route before planning.
		version := versionAutomatic
		if r.RequesterChoices.Intent != nil || len(r.Targets) > 0 && len(r.RequesterChoices.RequiredResults) == 0 {
			version = requestVersion(r, false)
		}
		withdrawable := r.Status == StatusPending ||
			r.Status == StatusApproved && (r.SubmitLeaseUntil == nil || !r.SubmitLeaseUntil.After(s.now())) ||
			r.CanWithdrawPrepared()
		out = append(out, RequestSelection{
			ID: r.ID, Version: version, Status: r.Status, Seasons: r.Seasons,
			ResultLabels:      r.RequesterChoices.ResultLabels(),
			RequestedByViewer: own, Following: own || follows[r.ID], CanCancel: own && withdrawable,
		})
	}
	return out, nil
}

func conflictsWith(req Request, active []*Request) bool {
	return slices.ContainsFunc(active, func(other *Request) bool { return selectionOverlap(&req, other) })
}

// File evidence is independent from a viewer's playback ceiling. The same
// requirements used for dispatch and notification gate upgrades.
type deliveryLookup interface {
	DeliveredMovies(context.Context, []string, catalog.DeliveryRequirements) (map[string]bool, error)
	DeliveredSeasons(context.Context, []string, catalog.DeliveryRequirements) (map[string]map[int]catalog.SeasonAvailability, error)
}

func (s *Service) deliveryLookup() deliveryLookup {
	p, ok := s.presence.(*CatalogPresence)
	if !ok || p == nil {
		return nil
	}
	items, _ := p.items.(deliveryLookup)
	return items
}

// Keep upgrade checks tied to the same file requirements as reconciliation.
// One request can include both negotiated results and legacy companions.
func (o VersionOffer) fileRequirements() []catalog.DeliveryRequirements {
	var out []catalog.DeliveryRequirements
	for _, result := range o.required {
		out = append(out, fileRequirement(result.Attributes, result.ResultID == ""))
	}
	if len(out) == 0 {
		standard, uhd := o.requiredVersions()
		if standard {
			out = append(out, catalog.DeliveryRequirements{Standard: true})
		}
		if uhd {
			out = append(out, catalog.DeliveryRequirements{Height: 2160})
		}
	}
	return out
}

type versionFile struct {
	movie   bool
	seasons map[int]catalog.SeasonAvailability
}

type versionFiles map[catalog.DeliveryRequirements]versionFile

func (s *Service) existingVersions(ctx context.Context, media MediaType, match PresenceMatch, offers []VersionOffer) (versionFiles, error) {
	if !match.Available || len(offers) == 0 {
		return nil, nil
	}
	items := s.deliveryLookup()
	if items == nil || match.ContentID == "" {
		return nil, ErrAlreadyAvailable
	}
	files := versionFiles{}
	for _, offer := range offers {
		for _, d := range offer.fileRequirements() {
			files[d] = versionFile{}
		}
	}
	ids := []string{match.ContentID}
	read := func(items deliveryLookup) error {
		for d := range files {
			if media == MediaTypeMovie {
				movies, err := items.DeliveredMovies(ctx, ids, d)
				if err != nil {
					return err
				}
				files[d] = versionFile{movie: movies[match.ContentID]}
			} else {
				seasons, err := items.DeliveredSeasons(ctx, ids, d)
				if err != nil {
					return err
				}
				files[d] = versionFile{seasons: seasons[match.ContentID]}
			}
		}
		return nil
	}
	return files, readDeliverySnapshot(ctx, items, len(files), read)
}

func (files versionFiles) overlaps(offer VersionOffer, seasons []int) bool {
	if isResultRef(offer.Selection) {
		// A required companion may already be present. Its own delivery
		// check will skip dispatch. Only the primary determines eligibility.
		i := slices.IndexFunc(offer.required, func(r resultRequirement) bool {
			return r.selectionRef() == offer.Selection
		})
		if i < 0 {
			return true
		}
		offer.required = offer.required[i : i+1]
	}
	for _, d := range offer.fileRequirements() {
		f := files[d]
		if f.movie || slices.ContainsFunc(seasons, func(n int) bool { return catalogSeasonCounts(f.seasons[n]).Complete() }) {
			return true
		}
	}
	return false
}

type selectionFollows interface {
	FollowSelection(context.Context, string, Viewer) error
	UnfollowSelection(context.Context, string, Viewer) error
}

func (s *Service) FollowSelection(ctx context.Context, viewer Viewer, id string) error {
	if strings.TrimSpace(viewer.ProfileID) == "" {
		return ErrForbidden
	}
	if err := validateViewer(viewer); err != nil {
		return err
	}
	if err := s.ensureViewerRequestsAllowed(ctx, viewer); err != nil {
		return err
	}
	policy, err := s.EffectivePolicy(ctx, viewer.UserID)
	if err != nil {
		return err
	}
	if err = validateCreateAccess(policy); err != nil {
		return err
	}
	req, err := s.store.GetRequest(ctx, id)
	if err != nil {
		return err
	}
	if req.Status == StatusCompleted || req.Outcome != OutcomeActive {
		return ErrNotRequested
	}
	if err := s.ensureCreateAllowedByCeiling(ctx, viewer, CreateRequestInput{MediaType: req.MediaType, TMDBID: req.TMDBID}); err != nil {
		return err
	}
	if req.requestedBy(viewer) {
		return nil
	}
	store, ok := s.store.(selectionFollows)
	if !ok {
		return ErrInvalidState
	}
	return store.FollowSelection(ctx, id, viewer)
}

func (s *Service) UnfollowSelection(ctx context.Context, viewer Viewer, id string) error {
	if strings.TrimSpace(viewer.ProfileID) == "" {
		return ErrForbidden
	}
	if err := validateViewer(viewer); err != nil {
		return err
	}
	store, ok := s.store.(selectionFollows)
	if !ok {
		return ErrInvalidState
	}
	return store.UnfollowSelection(ctx, id, viewer)
}

func (s *Service) CancelSelection(ctx context.Context, viewer Viewer, id, reason string) (*Request, error) {
	if err := validateViewer(viewer); err != nil {
		return nil, err
	}
	req, err := s.ownedRequest(ctx, viewer, id)
	if err != nil {
		return nil, err
	}
	if !req.requestedBy(viewer) {
		return nil, ErrForbidden
	}
	return s.cancel(ctx, viewer, req, reason, false)
}

func (c RequesterChoices) deliveryIntent() *VersionIntent {
	if c.Intent != nil {
		return c.Intent
	}
	if c.AutomaticVersion != "" {
		return &VersionIntent{Selection: c.AutomaticVersion}
	}
	return nil
}

// Older clients have one state per title. Prefer the viewer's own selection,
// then one they follow, otherwise the oldest outstanding request.
func (s *Service) viewerRequests(ctx context.Context, viewer Viewer, media MediaType, ids []int) (map[int]*Request, map[int]bool, error) {
	store, ok := s.store.(selectionReader)
	if !ok {
		active, err := s.store.ListActiveByTMDB(ctx, media, ids)
		if err != nil {
			return nil, nil, err
		}
		following, err := s.followedTitles(ctx, viewer, media, active)
		return active, following, err
	}
	rows, err := store.ListActiveSelections(ctx, media, ids)
	if err != nil {
		return nil, nil, err
	}
	var candidates []string
	for _, group := range rows {
		for _, r := range group {
			if r.Status != StatusCompleted && !r.requestedBy(viewer) {
				candidates = append(candidates, r.ID)
			}
		}
	}
	follows, err := s.store.FollowedRequests(ctx, candidates, viewer)
	if err != nil {
		return nil, nil, err
	}
	active := map[int]*Request{}
	following := map[int]bool{}
	for id, group := range rows {
		for _, r := range group {
			if r.Status == StatusCompleted {
				continue
			}
			own := r.requestedBy(viewer)
			if active[id] == nil || own || (!following[id] && follows[r.ID]) {
				active[id] = r
				following[id] = own || follows[r.ID]
			}
			if own {
				break
			}
		}
	}
	return active, following, nil
}

// Compare each frozen plan once, even for a series with many seasons.
func availableUpgradeSeasons(req *Request, offer VersionOffer, candidates []int, active []*Request, files versionFiles) []int {
	blocked := make(map[int]bool)
	for _, other := range active {
		if !shareResult(req, other) {
			continue
		}
		if len(other.Seasons) == 0 {
			return nil
		}
		for _, n := range other.Seasons {
			blocked[n] = true
		}
	}
	var available []int
	for _, n := range candidates {
		if !blocked[n] && !files.overlaps(offer, []int{n}) {
			available = append(available, n)
		}
	}
	return available
}

// A title-wide series offer lists eligible seasons for each version.
// With a specific scope the entire selection must be missing.
func filterUpgradeOffers(req Request, offers []VersionOffer, candidates []int, active []*Request, files versionFiles) []VersionOffer {
	var out []VersionOffer
	for _, offer := range offers {
		req.RequesterChoices.Intent = &offer.VersionIntent
		req.RequesterChoices.RequiredResults = offer.required
		if len(candidates) > 0 {
			offer.AvailableSeasons = availableUpgradeSeasons(&req, offer, candidates, active, files)
			if len(offer.AvailableSeasons) == 0 {
				continue
			}
		} else if conflictsWith(req, active) || files.overlaps(offer, req.Seasons) {
			continue
		}
		out = append(out, offer)
	}
	return out
}

// Planned orders created before automatic reservations were stored
// still identify their required versions.
func (r *Request) requiredIntent() *VersionIntent {
	if intent := r.RequesterChoices.deliveryIntent(); intent != nil {
		return intent
	}
	if v := requestVersion(r, false); v != versionAutomatic {
		return &VersionIntent{Selection: v}
	}
	return nil
}
