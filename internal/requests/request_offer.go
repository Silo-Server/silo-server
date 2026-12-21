package requests

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"google.golang.org/protobuf/proto"
)

const (
	choiceRequester = "requester"
	choiceApprover  = "approver"
	choiceBoth      = "both"
)

// Public IDs only name one field or value within a freshly recomputed offer.
// They never grant permission. The server resolves every pick again on write.
func optionID(parts ...any) string {
	raw, err := json.Marshal(parts)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:16])
}

type optionField struct {
	role                                                                  string
	Binding, Action, IntegrationID, Revision, Owner, Destination, Version string
	Field                                                                 *v1.AdminFormField
}
type optionCatalog struct {
	bindResults  bool
	required     []resultRequirement
	defaults     map[string]actionSettings
	destinations int
	profiles     map[string]func(context.Context) string
	Fields       []optionField
	Scope        []string
}

func (s *Service) RequestOptionsSupported(ctx context.Context) bool {
	store, ok := s.store.(RoutingModeStore)
	if !ok || s.router == nil {
		return false
	}
	activation, err := store.GetRoutingSettings(ctx)
	if err != nil || !activation.PlanMovies && !activation.PlanSeries {
		return false
	}
	servers, err := s.store.ListIntegrations(ctx)
	return err == nil && slices.ContainsFunc(servers, func(in Integration) bool {
		return len(in.RequestOptions) > 0 && (activation.PlanMovies && eligibleRouterConnection(in, MediaTypeMovie) || activation.PlanSeries && eligibleRouterConnection(in, MediaTypeSeries))
	})
}

func (s *Service) RequesterOptions(ctx context.Context, viewer Viewer, media MediaType, id int, seasons ...int) (RequesterOffer, error) {
	if err := validateViewer(viewer); err != nil {
		return RequesterOffer{}, err
	}
	if err := s.ensureRequestsEnabled(ctx); err != nil {
		return RequesterOffer{}, err
	}
	if err := s.ensureViewerRequestsAllowed(ctx, viewer); err != nil {
		return RequesterOffer{}, err
	}
	input, err := normalizeCreateInput(CreateRequestInput{MediaType: media, TMDBID: id, Title: "Options", Seasons: seasons})
	if err != nil {
		return RequesterOffer{}, err
	}
	if err = s.ensureCreateAllowedByCeiling(ctx, viewer, input); err != nil {
		return RequesterOffer{}, err
	}
	policy, err := s.EffectivePolicy(ctx, viewer.UserID)
	if err != nil {
		return RequesterOffer{}, err
	}
	if err = validateCreateAccess(policy); err != nil {
		return RequesterOffer{}, err
	}
	fc, err := s.newFulfillContext(ctx)
	if err != nil {
		return RequesterOffer{}, err
	}
	versions := fc.activation.plansActive(input.MediaType) && (policy.Versions.Standard.Allowed || policy.Versions.UHD.Allowed || policy.Versions.hasResults())
	active, err := s.activeSelections(ctx, input.MediaType, id)
	if err != nil {
		return RequesterOffer{}, err
	}
	summaries, err := s.selectionSummaries(ctx, viewer, active)
	if err != nil {
		return RequesterOffer{}, err
	}
	if !versions && (len(summaries) > 0 || !fc.optionsEnabled(input.MediaType)) {
		return RequesterOffer{Selections: summaries, Upgrade: len(summaries) > 0, AutomaticUnavailable: len(summaries) > 0}, nil
	}
	detail := s.requestDetail(ctx, input.MediaType, id)
	match, err := s.offerPresence(ctx, &input, versions)
	if err != nil {
		return RequesterOffer{}, err
	}
	upgrade := versions && (len(active) > 0 || match.Available)
	if input.MediaType == MediaTypeSeries {
		scope := match
		if upgrade {
			scope = PresenceMatch{}
		}
		input.Seasons, err = s.resolveRequestedSeasons(ctx, seasons, detail, scope)
		if err != nil {
			return RequesterOffer{}, err
		}
		input.AutomaticSeasons = len(seasons) == 0 && !match.Available
	}
	req := optionRequest(viewer, input, s.routingFacts(ctx, detail))
	if upgrade {
		out := RequesterOffer{Upgrade: true, AutomaticUnavailable: true, Selections: summaries}
		var candidates []int
		browseSeasons := input.MediaType == MediaTypeSeries && len(seasons) == 0
		if browseSeasons {
			candidates = regularSeasonNumbers(detail)
			// Upgrades always submit named seasons. Preview that capability
			// even before the premiere, when no aired seasons were resolved.
			req.Seasons = candidates
			req.AutomaticSeasons = false
		}
		if browseSeasons && len(candidates) == 0 {
			return out, nil
		}
		offers := s.versionOffers(ctx, req, fc, policy, viewer)
		files, err := s.existingVersions(ctx, input.MediaType, match, offers)
		if err != nil {
			return RequesterOffer{}, err
		}
		out.Versions = filterUpgradeOffers(req, offers, candidates, active, files)
		return out, nil
	}
	return s.newTitleOffer(ctx, req, fc, policy, viewer, versions)
}

func (s *Service) offerPresence(ctx context.Context, input *CreateRequestInput, versions bool) (PresenceMatch, error) {
	if !versions && input.MediaType != MediaTypeSeries {
		return PresenceMatch{}, nil
	}
	if versions && input.MediaType == MediaTypeSeries {
		s.enrichExternalIDs(ctx, input)
	}
	matches, err := s.lookupPresence(ctx, input.MediaType, []PresenceCandidate{createPresenceCandidate(*input)})
	if err != nil {
		return PresenceMatch{}, err
	}
	return matches[input.TMDBID], nil
}

func (s *Service) newTitleOffer(ctx context.Context, req Request, fc *fulfillContext, policy EffectivePolicy, viewer Viewer, versions bool) (RequesterOffer, error) {
	catalog, automaticErr := s.requestCatalog(ctx, req, fc)
	out := catalog.displayOffer(ctx, req, viewer, false)
	if versions {
		out.Versions = s.versionOffers(ctx, req, fc, policy, viewer)
	}
	if automaticErr != nil && len(out.Versions) == 0 {
		return RequesterOffer{}, automaticErr
	}
	// A locked catalog has no fields to authorize. Before offering a
	// one-click default alongside exact choices, check the automatic plan
	// under its own eligibility rules, including mandatory companions.
	if automaticErr == nil && len(out.Versions) > 0 && len(catalog.Fields) == 0 {
		req.ID = previewRequestID
		_, _, automaticErr = s.planOrders(ctx, req, fc)
	}
	out.AutomaticUnavailable = automaticErr != nil
	return out, nil
}

func optionRequest(viewer Viewer, in CreateRequestInput, facts RoutingFacts) Request {
	return Request{MediaType: in.MediaType, TMDBID: in.TMDBID, TVDBID: in.TVDBID, Seasons: in.Seasons, AutomaticSeasons: in.AutomaticSeasons,
		RequestedByUserID: viewer.UserID, RequestedByProfileID: viewer.ProfileID, RoutingFacts: facts, IsAnime: facts.Anime, Source: requestSource(in.Source)}
}

func (fc *fulfillContext) optionsEnabled(media MediaType) bool {
	if !fc.activation.plansActive(media) {
		return false
	}
	return fc.restrictedProfiles(media) || slices.ContainsFunc(fc.integrations, func(i Integration) bool { return len(i.RequestOptions) > 0 && eligibleRouterConnection(i, media) })
}

func (s *Service) requestCatalog(ctx context.Context, req Request, fc *fulfillContext, preview ...chosenAction) (optionCatalog, error) {
	if req.RequesterChoices.Intent != nil && req.ID != "" {
		if err := s.recheckRequestAccess(ctx, req); err != nil {
			return optionCatalog{}, err
		}
	}
	if !fc.activation.plansActive(req.MediaType) && req.RequesterChoices.bound() {
		return optionCatalog{}, &InvalidStateError{Detail: "Request planning is paused. Resume planning to review the saved choices."}
	}
	bind, err := s.hasResultProvider(ctx, fc, req)
	if err != nil {
		return optionCatalog{}, errPlanUnavailable
	}
	if !bind && !fc.optionsEnabled(req.MediaType) && req.RequesterChoices.Intent == nil {
		var locked optionCatalog
		// After the last field is relocked, an explicit review of the
		// configured defaults still belongs to one routing snapshot.
		if len(req.RequesterChoices.Choices) > 0 {
			locked.Scope = []string{optionID(fc.routingRevisions(req.MediaType), fc.settings.Revision, fc.activation.plansActive(req.MediaType))}
			for _, in := range fc.integrations {
				if eligibleRouterConnection(in, req.MediaType) {
					locked.Scope = append(locked.Scope, optionID(in.ID, in.Revision))
				}
			}
		}
		return locked, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	resolver, ok := s.router.(FulfillmentResolver)
	if !ok {
		return optionCatalog{bindResults: bind}, ErrIntegrationUnreachable
	}
	destinations, uhd, err := s.orderDestinations(ctx, req, fc, preview...)
	if err != nil || len(destinations) == 0 && req.RequesterChoices.Intent != nil {
		if req.RequesterChoices.Intent != nil {
			return optionCatalog{}, errUnavailableVersion
		}
		return optionCatalog{bindResults: bind}, ErrIntegrationUnreachable
	}
	return fc.destinationCatalog(ctx, resolver, req, destinations, uhd)
}

// Build the form and verify its promised results against the same destinations.
func (fc *fulfillContext) destinationCatalog(ctx context.Context, resolver FulfillmentResolver, req Request, destinations []destinationPlan, uhd bool) (optionCatalog, error) {
	if fc.standardOn {
		req.Source = Source(RoutingStandard)
	}
	var catalog optionCatalog
	catalog.bindResults = slices.ContainsFunc(destinations, func(d destinationPlan) bool { return d.in.supportsResults })
	if catalog.bindResults && req.ID != "" && req.RequesterChoices.Intent != nil && len(req.RequesterChoices.RequiredResults) == 0 {
		return optionCatalog{}, errUnavailableVersion
	}
	if uhd && profilePair(destinations) {
		catalog.profiles = make(map[string]func(context.Context) string)
	}
	catalog.Scope = []string{optionID(fc.routingRevisions(req.MediaType), fc.settings.Revision, req.Source, uhd)}
	for _, dest := range destinations {
		if err := catalog.addDestination(ctx, resolver, req, dest, uhd); err != nil {
			return optionCatalog{bindResults: catalog.bindResults}, err
		}
	}
	if req.ID == "" && slices.ContainsFunc(catalog.Fields, unavailableProfile) {
		if req.RequesterChoices.Intent != nil {
			return optionCatalog{}, errUnavailableVersion
		}
		return optionCatalog{bindResults: catalog.bindResults}, errNoCompatibleProfile
	}
	if req.RequesterChoices.Intent != nil && req.ID == "" {
		// A descriptor alone cannot prove that two connections do not
		// point at the same backend. Ask each provider to plan the whole set.
		req.ID = previewRequestID
		jobs, err := planByOwner(ctx, resolver, req, destinations, uhd)
		if err != nil || checkPlannedResults(catalog.required, jobs) != nil {
			return optionCatalog{}, errUnavailableVersion
		}
	}
	catalog.groupFields()
	return catalog, nil
}

// Standard routing and older rules select quality tiers directly. Keep
// their original action binding intact and use only the selected tiers
// when labeling presentation fields.
func (dest *destinationPlan) profileSlots() []string {
	var slots []string
	for _, action := range dest.chosen {
		slots = append(slots, action.Slot)
	}
	if _, ok := dest.routes[Quality1080p]; ok {
		slots = append(slots, legacyStandardSlot)
	}
	if _, ok := dest.routes[Quality2160p]; ok {
		slots = append(slots, versionUHD)
	}
	return slots
}

func (dest *destinationPlan) profileSlot(variantID string) string {
	if len(dest.routes) > 0 || len(dest.chosen) == 0 {
		if isUHDVariant(dest.offers[variantID]) {
			return versionUHD
		}
		return legacyStandardSlot
	}
	return dest.selected[variantID].Slot
}

// A single connection can advertise two defaults without any routing
// slots. Only group those settings when the actual offers prove both tiers.
func (dest *destinationPlan) automaticProfilePair() bool {
	if dest.delegate || !dest.in.supportsResults || len(dest.routes) != 0 || len(dest.chosen) != 0 || len(dest.offers) != 2 {
		return false
	}
	var standard, uhd bool
	for _, v := range dest.offers {
		standard = standard || representsTier(legacyStandardSlot, v)
		uhd = uhd || representsTier(versionUHD, v)
	}
	return standard && uhd
}

// A custom slot can represent a language or an edition. Only identify
// Standard and 4K when both are part of the same two-copy plan.
func profilePair(destinations []destinationPlan) bool {
	var standard, uhd bool
	for _, dest := range destinations {
		for _, slot := range dest.profileSlots() {
			switch slot {
			case legacyStandardSlot:
				standard = true
			case versionUHD:
				uhd = true
			default:
				return false
			}
		}
	}
	return standard && uhd
}

func (c *optionCatalog) groupFields() {
	if len(c.profiles) != 2 {
		c.profiles = nil
	}
	for i := range c.Fields {
		f := &c.Fields[i]
		switch {
		case c.profiles != nil && f.Version == legacyStandardSlot:
			f.Destination = "Standard"
		case c.profiles != nil && f.Version == versionUHD:
			f.Destination = "4K"
		default:
			f.Version = ""
			if c.destinations == 1 {
				f.Destination = ""
			}
		}
	}
}

func (catalog *optionCatalog) addDestination(ctx context.Context, resolver FulfillmentResolver, req Request, dest destinationPlan, uhd bool) error {
	in := dest.in
	catalog.Scope = append(catalog.Scope, optionID(in.ID, in.Revision, in.RequestOptions))
	if dest.delegate {
		if in.restrictedProfiles(req.MediaType) {
			return errPlanUnavailable
		}
		if !catalog.bindResults {
			return nil
		}
	}
	// Automatic requests never needed the locked connection to authorize
	// settings for another copy. Defer even its capability probe so that
	// a display outage cannot change the active fields or their tokens.
	rules := slices.ContainsFunc(dest.chosen, func(a chosenAction) bool { return a.ProfilePolicy != nil })
	if !catalog.bindResults && !in.hasOptions(req.MediaType) && !rules && req.RequesterChoices.Intent == nil {
		if catalog.profiles != nil {
			for _, slot := range dest.profileSlots() {
				catalog.profiles[slot] = func(ctx context.Context) string {
					return dest.lockedProfile(ctx, resolver, req, uhd, slot)
				}
			}
		}
		return nil
	}
	client, plan, err := dest.optionPlan(ctx, resolver, req, uhd)
	if err != nil {
		return err
	}
	if dest.automaticProfilePair() {
		catalog.profiles = make(map[string]func(context.Context) string)
	}
	for _, action := range plan.Actions {
		if catalog.bindResults && action.Required {
			if err := catalog.requireResult(in, dest.offers[action.VariantId]); err != nil {
				return err
			}
		}
		if req.RequesterChoices.Intent != nil || catalog.bindResults {
			catalog.Scope = append(catalog.Scope, optionID(action, dest.offers[action.VariantId]))
		}
		if dest.delegate {
			continue
		}
		slot := dest.profileSlot(action.VariantId)
		if catalog.profiles != nil && (slot == versionUHD) != isUHDVariant(dest.offers[action.VariantId]) {
			catalog.profiles = nil
		}
		rule := dest.selected[action.VariantId].ProfilePolicy
		if !in.hasOptions(req.MediaType) && rule == nil {
			if catalog.profiles != nil {
				catalog.profiles[slot] = func(ctx context.Context) string {
					return lockedProfileLabel(ctx, client, plan, action, dest)
				}
			}
			continue
		}
		d, err := describeOptionFields(ctx, client, plan, action, dest.fieldRoles)
		if err != nil {
			return err
		}
		if err := catalog.restrictProfiles(in, req.MediaType, action, rule, d); err != nil {
			return err
		}
		if catalog.profiles != nil {
			catalog.profiles[slot] = func(context.Context) string { return profileDefault(in, d) }
		}
		if err = catalog.addFields(dest, action, d, slot); err != nil {
			return err
		}
	}
	return nil
}

func (dest *destinationPlan) optionPlan(ctx context.Context, resolver FulfillmentResolver, req Request, uhd bool) (v1.RequestFulfillmentClient, *v1.PlanRequest, error) {
	in := dest.in
	client, err := resolver.FulfillmentClient(ctx, *in.InstallationID, in.CapabilityID)
	if err != nil {
		return nil, nil, ErrIntegrationUnreachable
	}
	plan := &v1.PlanRequest{CapabilityId: in.CapabilityID, Request: &v1.RequestDescriptor{MediaType: string(req.MediaType), IsAnime: req.IsAnime}, Source: string(req.Source), Host: in.fulfillmentHost()}
	if err = dest.authorize(ctx, client, plan, uhd, true); err != nil {
		return nil, nil, ErrIntegrationUnreachable
	}
	if intent := req.RequesterChoices.Intent; intent != nil && !dest.exactVersions(intent) {
		return nil, nil, errUnavailableVersion
	}
	return client, plan, nil
}

func (dest *destinationPlan) lockedProfile(ctx context.Context, resolver FulfillmentResolver, req Request, uhd bool, slot string) string {
	client, plan, err := dest.optionPlan(ctx, resolver, req, uhd)
	if err != nil {
		return ""
	}
	for _, a := range plan.Actions {
		if dest.profileSlot(a.VariantId) == slot && (slot == versionUHD) == isUHDVariant(dest.offers[a.VariantId]) {
			return lockedProfileLabel(ctx, client, plan, a, *dest)
		}
	}
	return ""
}

func lockedProfileLabel(ctx context.Context, client v1.RequestFulfillmentClient, plan *v1.PlanRequest, action *v1.FulfillmentAction, dest destinationPlan) string {
	d, err := describeOptionFields(ctx, client, plan, action, dest.fieldRoles)
	if err != nil {
		return ""
	}
	return profileDefault(dest.in, d)
}

func describeOptionFields(ctx context.Context, client v1.RequestFulfillmentClient, plan *v1.PlanRequest, action *v1.FulfillmentAction, roles map[string]string) (*v1.DescribeConnectionResponse, error) {
	lookup := &v1.DescribeConnectionRequest{CapabilityId: plan.CapabilityId, Connection: plan.Connections[0], Action: action, Request: plan.Request, Source: plan.Source, MediaType: plan.Request.MediaType, Host: plan.Host}
	d, err := client.DescribeConnection(ctx, lookup)
	if err != nil || fulfillment.ValidateDescriptionForHost(plan.Host, d) != nil || len(d.Diagnostics) > 0 {
		return nil, ErrIntegrationUnreachable
	}
	// A lookup for destination choices must not downgrade a private field
	// or change the selected result after the initial connection probe.
	for key, role := range roles {
		if d.FieldRoles[key] != role {
			return nil, errStaleOptions
		}
	}
	if plan.Host != nil {
		i := slices.IndexFunc(d.Variants, func(v *v1.FulfillmentVariant) bool { return v.Id == action.VariantId })
		if i < 0 || fulfillment.BindAction(proto.CloneOf(action), d.Variants[i]) != nil {
			return nil, errStaleOptions
		}
	}
	return d, nil
}

func privateOptionLabel(in Integration, label, value string) bool {
	return strings.EqualFold(label, in.Name) || label == in.ID || label == value
}

func (catalog *optionCatalog) addFields(dest destinationPlan, a *v1.FulfillmentAction, d *v1.DescribeConnectionResponse, slot string) error {
	in := dest.in
	selection := dest.selected[a.VariantId]
	binding := optionID(in.ID, in.InstallationID, in.CapabilityID, in.PluginID, in.BaseURL, a.VariantId, selection.Slot, d.Revision)
	if in.supportsResults || len(d.FieldRoles) > 0 {
		binding = optionID(binding, a.ResultId, a.Attributes, d.FieldRoles)
	}
	catalog.Scope = append(catalog.Scope, optionID(binding, a))
	offered := map[string]*v1.AdminFormField{}
	for _, f := range d.ApproverFields {
		offered[f.Key] = f
	}
	fields := make([]*v1.AdminFormField, 0, len(in.RequestOptions))
	for _, f := range d.RequesterFields {
		switch in.RequestOptions[f.Key] {
		case choiceRequester:
			fields = append(fields, f)
		case choiceBoth:
			if !proto.Equal(f, offered[f.Key]) {
				return ErrIntegrationUnreachable
			}
			fields = append(fields, f)
		}
	}
	for _, f := range d.ApproverFields {
		if in.RequestOptions[f.Key] == choiceApprover {
			fields = append(fields, f)
		}
	}
	if len(fields) != len(in.RequestOptions) {
		return ErrIntegrationUnreachable
	}
	catalog.destinations++
	name := fmt.Sprintf("Destination %d", catalog.destinations)
	for _, field := range fields {
		role := in.fieldRole(d, field.Key)
		if rejectCredentialEcho(in.APIKeyRef, field) != nil {
			return ErrIntegrationUnreachable
		}
		field = proto.CloneOf(field)
		slices.SortFunc(field.Options, func(a, b *v1.AdminFormOption) int { return strings.Compare(a.Value, b.Value) })
		for i, value := range field.Options {
			if privateOptionLabel(in, value.Label, value.Value) {
				value.Label = fmt.Sprintf("Option %d", i+1)
			}
			if role == fulfillment.FieldRoleFolder {
				value.Label = fmt.Sprintf("Folder %d", i+1)
			}
		}
		catalog.Fields = append(catalog.Fields, optionField{role: role, Version: slot, Binding: binding, Action: a.Id, IntegrationID: in.ID, Revision: d.Revision, Owner: in.RequestOptions[field.Key], Destination: name, Field: field})
	}
	return nil
}

func (o optionField) allows(admin bool) bool {
	return o.Owner == choiceBoth || admin && o.Owner == choiceApprover || !admin && o.Owner == choiceRequester
}

func (o optionField) label(index int, admin bool) string {
	v := o.Field.Options[index]
	if o.role == fulfillment.FieldRoleFolder {
		if admin {
			return v.Value
		}
		return fmt.Sprintf("Folder %d", index+1)
	}
	return safeOptionLabel(v.Label, fmt.Sprintf("Option %d", index+1))
}

// Allow a slash between two resolution labels, never a path separator.
var pairedResolution = regexp.MustCompile(`(?i)\b[1-9][0-9]{2,4}p/[1-9][0-9]{2,4}p\b`)

func safeOptionLabel(label, fallback string) string {
	if strings.TrimSpace(label) == "" || strings.ContainsAny(pairedResolution.ReplaceAllString(label, ""), "/\\:@\r\n") || len(label) > 120 {
		return fallback
	}
	return label
}

func (c *optionCatalog) offer(req Request, viewer Viewer, admin bool) RequesterOffer {
	var out RequesterOffer
	token := optionID(viewer, admin, req.ID, req.UpdatedAt, req.MediaType, req.TMDBID, nonNilSeasons(req.Seasons), req.AutomaticSeasons, req.RequestedByUserID, req.RequestedByProfileID, req.RequesterChoices, c)
	// Even a read-only approval must confirm the same version the
	// administrator reviewed, including owner edits during an open dialog.
	if req.RequesterChoices.Intent != nil || req.ID != "" && len(req.RequesterChoices.RequiredResults) > 0 || admin && (len(req.RequesterChoices.Choices) > 0 || len(c.Fields) > 0) {
		out.Saved = req.RequesterChoices
		out.Token = token
	}
	validChoices := 0
	for _, f := range c.Fields {
		index, pick, valid := f.previous(req)
		if valid {
			validChoices++
		}
		if admin && !valid && (index >= 0 || f.missingDefault()) && !f.allows(true) {
			out.RequesterReselectionRequired = true
		}
		if !f.allows(admin) {
			continue
		}
		field := f.Field
		key := optionID(token, f.Binding, field.Key)
		option := RequesterOption{Version: f.Version, Key: key, Label: safeOptionLabel(field.Label, "Setting"), Destination: f.Destination}
		current := field.DefaultValue.GetStringValue()
		if valid {
			current = pick.Value
		} else if index >= 0 {
			current = ""
		}
		for i, v := range field.Options {
			value := optionID(token, key, v.Value)
			option.Choices = append(option.Choices, RouterOption{Value: value, Label: f.label(i, admin)})
			if v.Value == current {
				option.Default = value
			}
		}
		out.Token = token
		option.SingleProfile = f.role == fulfillment.FieldRoleProfile && len(option.Choices) == 1 && option.Default != ""
		out.Options = append(out.Options, option)
	}
	if admin {
		out.ReviewRequired = validChoices != len(req.RequesterChoices.Choices)
	}
	return out
}

// Only presentation reads need locked labels. They never authorize a choice
// and cannot prevent a write or change its token when a provider is offline.
func (c *optionCatalog) displayOffer(ctx context.Context, req Request, viewer Viewer, admin bool) RequesterOffer {
	out := c.offer(req, viewer, admin)
	if c.profiles == nil {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for _, slot := range []string{legacyStandardSlot, versionUHD} {
		p := RequestProfile{Version: slot}
		for _, field := range c.Fields {
			if field.Version == slot && field.role == fulfillment.FieldRoleProfile {
				p.Editable = field.allows(admin)
				if _, choice, valid := field.previous(req); valid && !p.Editable {
					p.Label = choice.ValueLabel
					p.SelectedBy = choiceRequester
					if choice.ByAdmin {
						p.SelectedBy = choiceApprover
					}
				}
				break
			}
		}
		if lookup := c.profiles[slot]; !p.Editable && p.SelectedBy == "" && lookup != nil {
			p.Label = lookup(ctx)
		}
		out.Profiles = append(out.Profiles, p)
	}
	return out
}

// A required requester choice without a single compatible candidate
// cannot be completed. Locked settings and approver-only fields retain
// their normal default and manual review paths.
func unavailableProfile(f optionField) bool {
	return f.allows(false) && f.role == fulfillment.FieldRoleProfile && f.Field.Required && len(f.Field.Options) == 0
}

func (in Integration) fieldRole(d *v1.DescribeConnectionResponse, key string) string {
	switch role := d.GetFieldRoles()[key]; role {
	case fulfillment.FieldRoleProfile, fulfillment.FieldRoleFolder:
		return role
	case "":
		if !in.supportsResults && (isLegacyArr(in) || isLegacySeerr(in)) {
			return legacyFieldRole(key)
		}
	}
	// Preserve that a new provider considered this an ordinary field.
	// Empty roles on older saved choices still use the legacy convention.
	return "generic"
}

func profileDefault(in Integration, d *v1.DescribeConnectionResponse) string {
	for _, f := range d.RequesterFields {
		if in.fieldRole(d, f.Key) != fulfillment.FieldRoleProfile || f.Secret || rejectCredentialEcho(in.APIKeyRef, f) != nil {
			continue
		}
		value := f.DefaultValue.GetStringValue()
		for _, option := range f.Options {
			label := strings.TrimSpace(option.Label)
			if value != "" && option.Value == value && !privateOptionLabel(in, label, value) {
				return safeOptionLabel(label, "")
			}
		}
	}
	return ""
}
