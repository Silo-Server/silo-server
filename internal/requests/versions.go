package requests

import "context"

// VersionPolicy grants explicit acquisition separately from playback. Missing
// values inherit independently. Without a grant only automatic routing applies.
type VersionPolicy struct {
	Standard VersionRule `json:"standard,omitzero"`
	UHD      VersionRule `json:"uhd,omitzero"`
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
}

func (v *versionAccess) apply(r VersionRule) {
	if r.Allowed != nil {
		v.Allowed = *r.Allowed
	}
	if r.RequireApproval != nil {
		v.RequireApproval = *r.RequireApproval
	}
}

func (v *versionPermissions) apply(p *VersionPolicy) {
	if p != nil {
		v.Standard.apply(p.Standard)
		v.UHD.apply(p.UHD)
	}
}

// VersionIntent stays with the request through review, re-planning and retry.
// Binding fingerprints the exact actions without exposing servers to clients.
type VersionIntent struct {
	Selection        string   `json:"selection"`
	Includes         []string `json:"includes,omitempty"`
	RequiresApproval bool     `json:"requires_approval"`
	Binding          string   `json:"binding"`
}

type VersionOffer struct {
	VersionIntent
	Token   string
	Options []RequesterOption
}

const (
	versionUHD  = "uhd"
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
	policy, err := s.EffectivePolicy(ctx, viewer.UserID)
	return err == nil && (policy.Versions.Standard.Allowed || policy.Versions.UHD.Allowed)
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
	routes := fc.routesFor(req.MediaType)
	picks := selectActions(routes, req)
	if len(routes) == 0 {
		var id string
		for _, in := range fc.integrations {
			if eligibleRouterConnection(in, req.MediaType) {
				if id != "" {
					return nil, intent, errUnavailableVersion
				}
				id = in.ID
			}
		}
		if id != "" {
			for _, slot := range []string{legacyStandardSlot, versionUHD} {
				picks = append(picks, chosenAction{RouteAction: RouteAction{Slot: slot, IntegrationID: id}})
			}
		}
	}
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
			if !fc.settings.ForceDualQuality && !(a.Slot == versionUHD && a.Required) {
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
		bindings = append(bindings, optionID(a.RouteAction, a.routeID, in.InstallationID, in.CapabilityID, in.PluginID, in.BaseURL))
	}
	if len(selected) == 0 || len(selected) != 2 && (selection == versionBoth || fc.settings.ForceDualQuality || selected[0].Slot != selection) {
		return nil, intent, errUnavailableVersion
	}
	intent.Binding = optionID(bindings)
	return selected, intent, nil
}

func (v versionPermissions) authorize(intent *VersionIntent) error {
	standard := intent.Selection != versionUHD || len(intent.Includes) > 0
	uhd := intent.Selection != legacyStandardSlot || len(intent.Includes) > 0
	if standard && !v.Standard.Allowed || uhd && !v.UHD.Allowed {
		return errUnavailableVersion
	}
	intent.RequiresApproval = standard && v.Standard.RequireApproval || uhd && v.UHD.RequireApproval
	return nil
}

func (s *Service) versionOffer(ctx context.Context, req Request, fc *fulfillContext, policy EffectivePolicy, viewer Viewer, selection string) (VersionOffer, error) {
	req.RequesterChoices.Intent = &VersionIntent{Selection: selection}
	_, intent, err := fc.versionActions(req)
	if err != nil || policy.Versions.authorize(&intent) != nil {
		return VersionOffer{}, errUnavailableVersion
	}
	req.RequesterChoices.Intent = &intent
	catalog, err := s.requestCatalog(ctx, req, fc)
	if err != nil {
		return VersionOffer{}, err
	}
	offer := catalog.offer(req, viewer, false)
	return VersionOffer{VersionIntent: intent, Token: offer.Token, Options: offer.Options}, nil
}

// A route slot alone cannot assert what the provider will actually order.
func (d destinationPlan) exactVersions() bool {
	if len(d.offers) != len(d.chosen) {
		return false
	}
	for id, v := range d.offers {
		a := v.Attributes
		if (d.selected[id].Slot == versionUHD) != (v.Is_4K || a.GetHeight() >= 2160) || a.GetDynamicRange() != "" || a.GetEdition() != "" || a.GetAudioLanguage() != "" {
			return false
		}
	}
	return true
}

type CreateVersionIntent struct {
	Version          int
	Selection, Offer string
}

func (s *Service) selectVersion(ctx context.Context, req Request, viewer Viewer, policy EffectivePolicy, input CreateRequestInput) (RequesterChoices, bool, error) {
	pick := input.Intent
	if pick.Version != 1 || pick.Offer == "" || (input.OptionsOffer != "" && input.OptionsOffer != pick.Offer) || input.WholeSeries || req.Source != SourceDirect {
		return RequesterChoices{}, false, errUnavailableVersion
	}
	fc, err := s.newFulfillContext(ctx)
	if err != nil {
		return RequesterChoices{}, false, err
	}
	req.RequesterChoices.Intent = &VersionIntent{Selection: pick.Selection}
	_, intent, err := fc.versionActions(req)
	if err != nil || policy.Versions.authorize(&intent) != nil {
		return RequesterChoices{}, false, errUnavailableVersion
	}
	req.RequesterChoices.Intent = &intent
	catalog, err := s.requestCatalog(ctx, req, fc)
	if err != nil {
		return RequesterChoices{}, false, err
	}
	if catalog.offer(req, viewer, false).Token != pick.Offer {
		return RequesterChoices{}, false, errUnavailableVersion
	}
	return catalog.selectValues(req, viewer, false, pick.Offer, input.Options)
}

// The requester's permissions still apply when an administrator, retry or
// background worker is the actor making the next decision.
func (s *Service) recheckVersion(ctx context.Context, req Request) error {
	viewer := Viewer{UserID: req.RequestedByUserID, ProfileID: req.RequestedByProfileID}
	if err := s.ensureViewerRequestsAllowed(ctx, viewer); err != nil {
		return err
	}
	if err := s.ensureCreateAllowedByCeiling(ctx, viewer, CreateRequestInput{MediaType: req.MediaType, TMDBID: req.TMDBID}); err != nil {
		return err
	}
	p, err := s.resolvePolicy(ctx, viewer.UserID)
	if err != nil {
		return err
	}
	if err = validateCreateAccess(p); err != nil {
		return err
	}
	intent := *req.RequesterChoices.Intent
	if err = p.Versions.authorize(&intent); err != nil {
		return err
	}
	if intent.RequiresApproval && !req.RequesterChoices.Intent.RequiresApproval && req.Status != StatusPending {
		return errUnavailableVersion
	}
	return nil
}
