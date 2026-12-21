package requests

import (
	"context"
	"errors"
	"regexp"
	"slices"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// VersionPolicy grants explicit acquisition separately from playback. Missing
// values inherit independently. Without a grant only automatic routing applies.
type VersionPolicy struct {
	Standard VersionRule            `json:"standard,omitzero"`
	UHD      VersionRule            `json:"uhd,omitzero"`
	Results  map[string]VersionRule `json:"results,omitzero"`
}
type VersionRule struct {
	Allowed         *bool `json:"allowed,omitempty"`
	RequireApproval *bool `json:"require_approval,omitempty"`
}

type versionAccess struct {
	Allowed, RequireApproval bool
}
type versionPermissions struct {
	Standard, UHD versionAccess
	Results       map[string]versionAccess
}

var resultRefPattern = regexp.MustCompile(`^result-[0-9a-f]{32}$`)

func isResultRef(id string) bool { return resultRefPattern.MatchString(id) }

func (p *VersionPolicy) validate() error {
	if p == nil {
		return nil
	}
	if len(p.Results) > 256 {
		return &ValidationError{FieldErrors: map[string]string{"version_policy.results": "Choose at most 256 results."}}
	}
	for id := range p.Results {
		if !isResultRef(id) {
			return &ValidationError{FieldErrors: map[string]string{"version_policy.results": "Use the result reference from the request provider."}}
		}
	}
	return nil
}

func (v *versionPermissions) hasResults() bool {
	for _, access := range v.Results {
		if access.Allowed {
			return true
		}
	}
	return false
}

// WiderThan includes a grant for a result the live server never offered,
// even when the user has unlimited request quota on both servers.
func (v *versionPermissions) WiderThan(live versionPermissions) bool {
	wider := func(next, prior versionAccess) bool {
		return next.Allowed && (!prior.Allowed || prior.RequireApproval && !next.RequireApproval)
	}
	if wider(v.Standard, live.Standard) || wider(v.UHD, live.UHD) {
		return true
	}
	for id, access := range v.Results {
		if wider(access, live.Results[id]) {
			return true
		}
	}
	// A result rule takes precedence over the old tier grants. Restore
	// cannot ask a live provider which tier could expose a removed rule.
	for id, prior := range live.Results {
		if _, kept := v.Results[id]; !kept && (wider(v.Standard, prior) || wider(v.UHD, prior)) {
			return true
		}
	}
	return false
}

func (v *versionAccess) apply(r VersionRule) {
	if r.Allowed != nil {
		v.Allowed = *r.Allowed
	}
	if r.RequireApproval != nil {
		v.RequireApproval = *r.RequireApproval
	}
}

func (v *versionPermissions) requireApproval() {
	v.Standard.RequireApproval = true
	v.UHD.RequireApproval = true
	for id, access := range v.Results {
		access.RequireApproval = true
		v.Results[id] = access
	}
}

func (v *versionPermissions) apply(p *VersionPolicy, manual bool) {
	if p == nil {
		return
	}
	v.Standard.apply(p.Standard)
	v.UHD.apply(p.UHD)
	if len(p.Results) > 0 && v.Results == nil {
		v.Results = make(map[string]versionAccess, len(p.Results))
	}
	for id, rule := range p.Results {
		access, inherited := v.Results[id]
		if !inherited {
			access.RequireApproval = manual
		}
		access.apply(rule)
		v.Results[id] = access
	}
}

// VersionIntent stays with the request through review, re-planning and retry.
// Binding fingerprints the exact actions without exposing servers to clients.
type VersionIntent struct {
	ResultLabel      string   `json:"result_label,omitempty"`
	ResultRefs       []string `json:"result_refs,omitempty"`
	Selection        string   `json:"selection"`
	Includes         []string `json:"includes,omitempty"`
	RequiresApproval bool     `json:"requires_approval"`
	Binding          string   `json:"binding"`
}

type VersionOffer struct {
	required         []resultRequirement
	AvailableSeasons []int
	Profiles         []RequestProfile
	VersionIntent
	Token   string
	Options []RequesterOption
}

const (
	versionUHD  = fieldUHD
	versionBoth = "both"
)

var errUnavailableVersion = optionError("intent", "That version is no longer available. Review the current versions and choose again.")

func (s *Service) RequestVersionsSupported(ctx context.Context, viewer Viewer) bool {
	store, ok := s.store.(RoutingModeStore)
	if !ok || s.router == nil {
		return false
	}
	active, err := store.GetRoutingSettings(ctx)
	if err != nil || (!active.PlanMovies && !active.PlanSeries) {
		return false
	}
	policy, err := s.requestPolicy(ctx, viewer.UserID)
	return err == nil && (policy.Versions.Standard.Allowed || policy.Versions.UHD.Allowed)
}

// A single connection without routes can resolve its own slots by class.
// Delegation among multiple connections would leave the exact destination open.
func (fc *fulfillContext) versionCandidates(req Request) []chosenAction {
	if routes := fc.routesFor(req.MediaType); len(routes) > 0 {
		return selectActions(routes, req)
	}
	var id string
	for _, in := range fc.integrations {
		if !eligibleRouterConnection(in, req.MediaType) {
			continue
		}
		if id != "" {
			return nil
		}
		id = in.ID
	}
	if id == "" {
		return nil
	}
	return []chosenAction{
		{RouteAction: RouteAction{Slot: legacyStandardSlot, IntegrationID: id}},
		{RouteAction: RouteAction{Slot: versionUHD, IntegrationID: id}},
	}
}

// Slots are settled by the same ordered rules as automatic requests. Never
// route around a skip, delegate an exact choice, or silently drop a required
// companion. Standard is the primary version, replaced on a 4K-only request.
func (fc *fulfillContext) versionActions(req Request) ([]chosenAction, VersionIntent, error) {
	selection := req.RequesterChoices.Intent.Selection
	intent := VersionIntent{Selection: selection}
	standard, uhd := selection == legacyStandardSlot || selection == versionBoth, selection == versionUHD || selection == versionBoth
	if !fc.activation.plansActive(req.MediaType) || (!standard && !uhd) {
		return nil, intent, errUnavailableVersion
	}
	picks := fc.versionCandidates(req)
	var selected []chosenAction
	var bindings []string
	for _, a := range picks {
		var requested bool
		switch a.Slot {
		case legacyStandardSlot:
			requested = standard
		case versionUHD:
			requested = uhd
		default:
			if a.Required {
				return nil, intent, errUnavailableVersion
			}
			continue
		}
		if !requested {
			if !fc.settings.ForceDualQuality && (a.Slot != versionUHD || !a.Required) {
				continue
			}
			intent.Includes = append(intent.Includes, a.Slot)
		}
		in := integrationByID(fc, a.IntegrationID)
		if in == nil || !eligibleRouterConnection(*in, req.MediaType) {
			return nil, intent, errUnavailableVersion
		}
		a.Required = true
		selected = append(selected, a)
		// An edited profile list expires the offer, not the requested
		// version. Keep its destination binding so the owner can pick again.
		a.ProfilePolicy = nil
		bindings = append(bindings, optionID(a.RouteAction, a.routeID, in.InstallationID, in.CapabilityID, in.PluginID, in.BaseURL))
	}
	if len(selected) == 0 || len(selected) != 2 && (selection == versionBoth || fc.settings.ForceDualQuality || selected[0].Slot != selection) {
		return nil, intent, errUnavailableVersion
	}
	intent.Binding = optionID(bindings)
	return selected, intent, nil
}

func (intent *VersionIntent) requiredVersions() (standard, uhd bool) {
	return intent.Selection != versionUHD || len(intent.Includes) > 0, intent.Selection != legacyStandardSlot || len(intent.Includes) > 0
}

func (v *versionPermissions) authorize(intent *VersionIntent) error {
	if intent.ResultLabel != "" {
		return v.authorizeResult(intent)
	}
	if intent.Selection != legacyStandardSlot && intent.Selection != versionUHD && intent.Selection != versionBoth {
		return errUnavailableVersion
	}
	standard, uhd := intent.requiredVersions()
	if standard && !v.Standard.Allowed || uhd && !v.UHD.Allowed {
		return errUnavailableVersion
	}
	intent.RequiresApproval = standard && v.Standard.RequireApproval || uhd && v.UHD.RequireApproval
	return nil
}

func (s *Service) authorizedVersionCatalog(ctx context.Context, req *Request, fc *fulfillContext, policy EffectivePolicy, selection string) (optionCatalog, error) {
	req.RequesterChoices.Intent = &VersionIntent{Selection: selection}
	_, intent, err := fc.versionActions(*req)
	if err != nil || policy.Versions.authorize(&intent) != nil {
		return optionCatalog{}, errUnavailableVersion
	}
	req.RequesterChoices.Intent = &intent
	catalog, err := s.requestCatalog(ctx, *req, fc)
	if err == nil && policy.Versions.hasSpecificPolicy(catalog.required) {
		// A compatibility slot must not bypass a result's grant or review.
		return optionCatalog{}, errUnavailableVersion
	}
	return catalog, err
}

func (s *Service) versionOffers(ctx context.Context, req Request, fc *fulfillContext, policy EffectivePolicy, viewer Viewer) []VersionOffer {
	versions := s.resultOffers(ctx, req, fc, policy, viewer)
	for _, selection := range []string{legacyStandardSlot, versionUHD, versionBoth} {
		catalog, err := s.authorizedVersionCatalog(ctx, &req, fc, policy, selection)
		if err != nil {
			continue
		}
		offer := catalog.displayOffer(ctx, req, viewer, false)
		versions = append(versions, VersionOffer{required: catalog.required, Profiles: offer.Profiles, VersionIntent: *req.RequesterChoices.Intent, Token: offer.Token, Options: offer.Options})
	}
	return versions
}

// A route slot alone cannot assert what the provider will actually order.
func (d *destinationPlan) exactVersions(intent *VersionIntent) bool {
	if len(d.offers) != len(d.chosen) {
		return false
	}
	for id, v := range d.offers {
		if intent.ResultLabel != "" {
			ref := resultRef(d.in, v.ResultId)
			if ref == intent.Selection && !v.Requestable {
				return false
			}
			if ref == "" {
				ref = d.selected[id].Slot
			}
			if !slices.Contains(intent.ResultRefs, ref) {
				return false
			}
			continue
		}
		slot := d.selected[id].Slot
		if v.ResultId != "" && !v.Requestable && (intent.Selection == versionBoth || intent.Selection == slot) {
			return false
		}
		if !representsTier(slot, v) {
			return false
		}
	}
	return true
}

// An unrestricted provider result accepts a playable copy at any height.
// Project a negotiated result into an older picker only when its evidence
// guarantees the tier the viewer would be selecting.
func representsTier(slot string, v *v1.FulfillmentVariant) bool {
	a := v.Attributes
	if a.GetDynamicRange() != "" || a.GetEdition() != "" || a.GetAudioLanguage() != "" {
		return false
	}
	if v.ResultId == "" {
		return (slot == versionUHD) == isUHDVariant(v)
	}
	if slot == versionUHD {
		return a.GetHeight() == 2160
	}
	height := max(a.GetHeight(), a.GetMaxHeight())
	return slot == legacyStandardSlot && height > 0 && height < 2160
}

type CreateVersionIntent struct {
	Version          int
	Selection, Offer string
}

func (s *Service) selectVersion(ctx context.Context, req Request, viewer Viewer, policy EffectivePolicy, input CreateRequestInput) (RequesterChoices, bool, error) {
	pick := input.Intent
	if pick.Offer == "" || (input.OptionsOffer != "" && input.OptionsOffer != pick.Offer) || input.WholeSeries || req.Source != SourceDirect {
		return RequesterChoices{}, false, errUnavailableVersion
	}
	fc, err := s.newFulfillContext(ctx)
	if err != nil {
		return RequesterChoices{}, false, err
	}
	var catalog optionCatalog
	switch pick.Version {
	case 1:
		catalog, err = s.authorizedVersionCatalog(ctx, &req, fc, policy, pick.Selection)
	case 2:
		catalog, err = s.selectedResultCatalog(ctx, &req, fc, policy, pick.Selection)
	default:
		return RequesterChoices{}, false, errUnavailableVersion
	}
	if err != nil {
		return RequesterChoices{}, false, err
	}
	if catalog.offer(req, viewer, false).Token != pick.Offer {
		return RequesterChoices{}, false, errUnavailableVersion
	}
	return catalog.selectValues(req, viewer, false, pick.Offer, input.Options)
}

// Check the original requester on every dispatch, even after an admin
// approval or a worker retry. Preserve lookup errors so an outage holds
// prepared orders for reconciliation instead of rejecting them.
func (s *Service) recheckRequestAccess(ctx context.Context, req Request) error {
	viewer := Viewer{UserID: req.RequestedByUserID, ProfileID: req.RequestedByProfileID}
	if s.users == nil {
		return errors.New("requests: user repository is not configured")
	}
	// The quota was charged at creation. Only effective access matters here.
	p, err := s.requestPolicy(ctx, viewer.UserID)
	if err != nil {
		return err
	}
	if err := validateCreateAccess(p); err != nil {
		return err
	}
	if err := s.ensureProfileRequestsAllowed(ctx, viewer); err != nil {
		return err
	}
	if err := s.ensureCreateAllowedByCeiling(ctx, viewer, CreateRequestInput{MediaType: req.MediaType, TMDBID: req.TMDBID}); err != nil {
		return err
	}
	if req.RequesterChoices.Intent == nil {
		return nil
	}
	intent := *req.RequesterChoices.Intent
	if intent.ResultLabel != "" && !intent.matchesResults(req.RequesterChoices.RequiredResults) {
		return errUnavailableVersion
	}
	if intent.ResultLabel == "" && p.Versions.hasSpecificPolicy(req.RequesterChoices.RequiredResults) {
		return errUnavailableVersion
	}
	if err = p.Versions.authorize(&intent); err != nil {
		return err
	}
	if intent.RequiresApproval && !req.RequesterChoices.Intent.RequiresApproval && req.Status != StatusPending {
		return errUnavailableVersion
	}
	return nil
}
