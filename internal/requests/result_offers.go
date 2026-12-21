package requests

import (
	"context"
	"slices"
	"time"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
)

// A result reference names the provider's promise across connections.
// The binding also covers the particular rule, connection and variant.
type resultAction struct {
	pick                chosenAction
	ref, label, binding string
	requestable         bool
}

type resultChoice struct {
	intent VersionIntent
	picks  []chosenAction
}

func (s *Service) RequestResultsSupported(ctx context.Context, viewer Viewer) bool {
	store, ok := s.store.(RoutingModeStore)
	if !ok || s.router == nil {
		return false
	}
	active, err := store.GetRoutingSettings(ctx)
	if err != nil || !active.PlanMovies && !active.PlanSeries {
		return false
	}
	policy, err := s.requestPolicy(ctx, viewer.UserID)
	return err == nil && policy.Versions.hasResults()
}

func (v *versionPermissions) hasSpecificPolicy(results []resultRequirement) bool {
	for _, r := range results {
		ref := r.selectionRef()
		if _, ok := v.Results[ref]; ok {
			return true
		}
	}
	return false
}

func (v *versionPermissions) authorizeResult(intent *VersionIntent) error {
	if !isResultRef(intent.Selection) || len(intent.ResultRefs) == 0 || intent.ResultRefs[0] != intent.Selection {
		return errUnavailableVersion
	}
	intent.RequiresApproval = false
	for _, ref := range intent.ResultRefs {
		access := v.Results[ref]
		switch ref {
		case legacyStandardSlot:
			access = v.Standard
		case versionUHD:
			access = v.UHD
		}
		if !access.Allowed {
			return errUnavailableVersion
		}
		intent.RequiresApproval = intent.RequiresApproval || access.RequireApproval
	}
	return nil
}

func (s *Service) resultVariants(ctx context.Context, fc *fulfillContext, media MediaType, in Integration) ([]*v1.FulfillmentVariant, error) {
	resolver, ok := s.router.(FulfillmentResolver)
	if !ok || !eligibleRouterConnection(in, media) {
		return nil, errUnavailableVersion
	}
	f, err := s.routerFeatures(ctx, fc, *in.InstallationID, in.CapabilityID)
	if err != nil || f.FulfillmentRevision != 1 || !f.matchesProvider(in) {
		return nil, errUnavailableVersion
	}
	in.supportsResults = f.SupportsResults
	if fc.standardOn {
		in = legacyPlanIntegration(in, media)
	}
	client, err := resolver.FulfillmentClient(ctx, *in.InstallationID, in.CapabilityID)
	if err != nil {
		return nil, errUnavailableVersion
	}
	conn, err := resolvedConnection(in)
	if err != nil {
		return nil, errUnavailableVersion
	}
	host := in.fulfillmentHost()
	desc, err := client.DescribeConnection(ctx, &v1.DescribeConnectionRequest{CapabilityId: in.CapabilityID, Connection: conn, MediaType: string(media), Host: host})
	if err != nil || fulfillment.ValidateDescriptionForHost(host, desc) != nil || len(desc.Diagnostics) > 0 || !slices.Contains(desc.MediaTypes, string(media)) {
		return nil, errUnavailableVersion
	}
	return desc.Variants, nil
}

func describeResultAction(in Integration, pick chosenAction, variant *v1.FulfillmentVariant) (resultAction, error) {
	ref := resultRef(in, variant.ResultId)
	if ref == "" {
		// Only a known legacy tier can accompany a negotiated choice.
		if variant.ResultId != "" || (pick.Slot != legacyStandardSlot && pick.Slot != versionUHD) || (pick.Slot == versionUHD) != isUHDVariant(variant) {
			return resultAction{}, errUnavailableVersion
		}
		ref = pick.Slot
	}
	label := safeResultLabel(in, variant)
	if label == "" {
		return resultAction{}, errUnavailableVersion
	}
	pick.VariantID = variant.Id
	binding := pick.RouteAction
	binding.ProfilePolicy = nil // policy edits expire field choices, not the result
	return resultAction{pick: pick, ref: ref, label: label, requestable: variant.Requestable,
		binding: optionID(binding, pick.routeID, in.InstallationID, in.BaseURL, in.PluginID, in.CapabilityID, ref, variant.Attributes)}, nil
}

// A provider with no competing destination owns its default as well as
// the independent variants it exposes.
func (s *Service) singleResultActions(ctx context.Context, fc *fulfillContext, media MediaType, owner Integration) []resultAction {
	variants, err := s.resultVariants(ctx, fc, media, owner)
	if err != nil {
		return nil
	}
	var out []resultAction
	for _, variant := range variants {
		if !variant.Requestable {
			continue
		}
		pick := chosenAction{RouteAction: RouteAction{Slot: resultRef(owner, variant.ResultId), IntegrationID: owner.ID}}
		if a, err := describeResultAction(owner, pick, variant); err == nil {
			out = append(out, a)
		}
	}
	return out
}

func (fc *fulfillContext) singleDestination(media MediaType) *Integration {
	var single *Integration
	for i := range fc.integrations {
		in := &fc.integrations[i]
		if !eligibleRouterConnection(*in, media) || !serverServes(*in, media) {
			continue
		}
		if single != nil {
			return nil
		}
		single = in
	}
	return single
}

// Only the first matching action for each slot counts. An unavailable
// required action blocks the selection. Optional actions may disappear.
func (s *Service) resultActions(ctx context.Context, req Request, fc *fulfillContext) []resultAction {
	if !fc.activation.plansActive(req.MediaType) {
		return nil
	}
	routes := fc.routesFor(req.MediaType)
	req.RequesterChoices.Intent = &VersionIntent{}
	picks := selectActions(routes, req)
	if len(routes) == 0 || fc.standardOn && !fc.settings.ForceDualQuality {
		if in := fc.singleDestination(req.MediaType); in != nil {
			if !fc.settings.ForceDualQuality || !legacyConnectionFor(*in).tiered {
				return s.singleResultActions(ctx, fc, req.MediaType, *in)
			}
			// A single legacy connection may supply both tiers itself.
			// Impose the saved pair only on providers that used those tiers.
			picks = fc.versionCandidates(req)
		}
	}
	var out []resultAction
	forcedTiers := 0
	variants := make(map[string][]*v1.FulfillmentVariant)
	for _, pick := range picks {
		// Only an explicit action names a variant. The synthesized HD
		// default on a tier route is mandatory for automatic orders only.
		// Preserve its original binding when offering an independent result.
		required := pick.Required && pick.VariantID != ""
		in := integrationByID(fc, pick.IntegrationID)
		if in == nil {
			if required || fc.settings.ForceDualQuality && pick.VariantID == "" {
				return nil
			}
			continue
		}
		forced := fc.settings.ForceDualQuality && pick.usesTierPolicy(*in)
		if forced {
			pick.Required, required = true, true
			forcedTiers++
		}
		offers, seen := variants[in.ID]
		if !seen {
			offers, _ = s.resultVariants(ctx, fc, req.MediaType, *in)
			variants[in.ID] = offers
		}
		id := pick.VariantID
		if id == "" {
			id, _ = legacyVariant(pick.Slot, offers)
		}
		i := slices.IndexFunc(offers, func(v *v1.FulfillmentVariant) bool { return v.Id == id })
		if i < 0 || forced && !representsTier(pick.Slot, offers[i]) {
			if required {
				return nil
			}
			continue
		}
		a, err := describeResultAction(*in, pick, offers[i])
		if err != nil {
			if required {
				return nil
			}
			continue
		}
		a.pick.Required = required
		out = append(out, a)
	}
	// Each slot is selected at most once. An incomplete pair cannot
	// authorize a single copy, even when a rule skipped the other one.
	if forcedTiers == 1 {
		return nil
	}
	return out
}

// Keep all mandatory companions. A route with a single required default
// still controls automatic orders; explicit-only actions never join them.
func resultChoices(actions []resultAction) []resultChoice {
	var choices []resultChoice
	required := make(map[string]bool)
	for _, a := range actions {
		if a.pick.Required {
			required[a.ref] = true
		}
	}
	for _, primary := range actions {
		// An optional alias cannot add another order when the required
		// destination already covers the requested result.
		if !primary.requestable || !primary.pick.Required && required[primary.ref] {
			continue
		}
		choice := resultChoice{intent: VersionIntent{Selection: primary.ref, ResultLabel: primary.label, ResultRefs: []string{primary.ref}}}
		var bindings []string
		for _, a := range actions {
			if a.binding != primary.binding && !a.pick.Required {
				continue
			}
			a.pick.Required = true
			choice.picks = append(choice.picks, a.pick)
			bindings = append(bindings, a.binding)
			if !slices.Contains(choice.intent.ResultRefs, a.ref) {
				choice.intent.Includes = append(choice.intent.Includes, a.label)
				choice.intent.ResultRefs = append(choice.intent.ResultRefs, a.ref)
			}
		}
		choice.intent.Binding = optionID(primary.binding, bindings)
		choices = append(choices, choice)
	}
	return choices
}

func (s *Service) savedResultActions(ctx context.Context, req Request, fc *fulfillContext) ([]chosenAction, error) {
	intent := req.RequesterChoices.Intent
	if !isResultRef(intent.Selection) {
		return nil, errUnavailableVersion
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for _, choice := range resultChoices(s.resultActions(ctx, req, fc)) {
		if choice.intent.Selection == intent.Selection && choice.intent.Binding == intent.Binding && slices.Equal(choice.intent.ResultRefs, intent.ResultRefs) {
			return choice.picks, nil
		}
	}
	return nil, errUnavailableVersion
}

// Resolve the first viable alias just as discovery did. An expired form
// must be refreshed even when a different alias can provide the same file.
func (s *Service) selectedResultCatalog(ctx context.Context, req *Request, fc *fulfillContext, policy EffectivePolicy, id string) (optionCatalog, error) {
	if !isResultRef(id) || !policy.Versions.Results[id].Allowed {
		return optionCatalog{}, errUnavailableVersion
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for _, choice := range resultChoices(s.resultActions(ctx, *req, fc)) {
		if choice.intent.Selection == id {
			if catalog, err := s.resultCatalog(ctx, req, fc, policy, choice); err == nil {
				return catalog, nil
			}
		}
	}
	return optionCatalog{}, errUnavailableVersion
}

func (s *Service) resultCatalog(ctx context.Context, req *Request, fc *fulfillContext, policy EffectivePolicy, choice resultChoice) (optionCatalog, error) {
	if policy.Versions.authorizeResult(&choice.intent) != nil {
		return optionCatalog{}, errUnavailableVersion
	}
	req.RequesterChoices.Intent = &choice.intent
	catalog, err := s.requestCatalog(ctx, *req, fc, choice.picks...)
	if err != nil || !catalog.bindResults || !choice.intent.matchesResults(catalog.required) {
		return optionCatalog{}, errUnavailableVersion
	}
	return catalog, nil
}

func (intent *VersionIntent) matchesResults(results []resultRequirement) bool {
	if len(results) != len(intent.ResultRefs) {
		return false
	}
	seen := make(map[string]bool, len(results))
	for _, r := range results {
		ref := r.selectionRef()
		if r.unsupported != nil || seen[ref] || !slices.Contains(intent.ResultRefs, ref) {
			return false
		}
		seen[ref] = true
	}
	return true
}

func (s *Service) resultOffers(ctx context.Context, req Request, fc *fulfillContext, policy EffectivePolicy, viewer Viewer) []VersionOffer {
	if !policy.Versions.hasResults() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var offers []VersionOffer
	seen := make(map[string]bool)
	for _, choice := range resultChoices(s.resultActions(ctx, req, fc)) {
		if ctx.Err() != nil || len(offers) >= fulfillment.MaxJobs {
			break
		}
		if seen[choice.intent.Selection] {
			continue
		}
		catalog, err := s.resultCatalog(ctx, &req, fc, policy, choice)
		if err != nil {
			continue
		}
		seen[choice.intent.Selection] = true
		offer := catalog.displayOffer(ctx, req, viewer, false)
		offers = append(offers, VersionOffer{required: catalog.required, Profiles: offer.Profiles, VersionIntent: *req.RequesterChoices.Intent, Token: offer.Token, Options: offer.Options})
	}
	return offers
}
