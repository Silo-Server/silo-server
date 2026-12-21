package requests

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

const dispatchPrepared = "prepared"

type PlanOmission struct {
	IntegrationID string `json:"integration_id"`
	Variant       string `json:"variant"`
	Reason        string `json:"reason"`
}

type plannedJob struct {
	Promoted            bool           `json:"promoted,omitempty"` // optional when planned, now the last remaining work
	RoutingRevisions    []int64        `json:"routing_revisions,omitempty"`
	Omissions           []PlanOmission `json:"omissions,omitempty"`
	IntegrationRevision int64          `json:"integration_revision,omitempty"`
	RouteRevision       int64          `json:"route_revision,omitempty"`
	PluginID            string
	Optional            bool `json:"optional,omitempty"`
	Installation        int
	Capability          string
	Address             [32]byte
	Job                 *v1.FulfillmentJob
	UHD                 bool
}

func resolvedConnection(in Integration) (*v1.RouterConnection, error) {
	return routerProtoConn(ResolvedRouterConnection{ID: in.ID, BaseURL: in.BaseURL, APIKey: in.APIKeyRef, Config: in.PluginConfig})
}

type destinationPlan struct {
	fieldRoles map[string]string
	settings   map[string]actionSettings
	revisions  []int64
	delegate   bool
	in         Integration
	routes     map[Quality]RouteDecision
	chosen     []chosenAction
	selected   map[string]chosenAction
	offers     map[string]*v1.FulfillmentVariant
	omitted    []PlanOmission
}

func planDestination(ctx context.Context, client v1.RequestFulfillmentClient, req Request, in Integration, routes map[Quality]RouteDecision, allowUHD bool, chosen ...chosenAction) ([]Target, error) {
	targets, omissions, err := planGroup(ctx, client, req, []destinationPlan{{in: in, routes: routes, chosen: chosen}}, allowUHD)
	if err != nil {
		return nil, err
	}
	return recordOmissions(targets, omissions)
}

// A provider needs all its authorized destinations together to detect
// incompatible orders, including distinct connections to one backend.
func planGroup(ctx context.Context, client v1.RequestFulfillmentClient, req Request, destinations []destinationPlan, allowUHD bool) ([]Target, []PlanOmission, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	plan := &v1.PlanRequest{CapabilityId: destinations[0].in.CapabilityID, Request: routerDescriptor(req), RequestId: req.ID, Source: string(req.Source), ExactSeasons: len(req.Seasons) > 0 && !req.AutomaticSeasons}
	plan.Host = destinations[0].in.fulfillmentHost()
	byConnection := make(map[string]*destinationPlan, len(destinations))
	var omitted []PlanOmission
	for i := range destinations {
		dest := &destinations[i]
		if err := dest.authorize(ctx, client, plan, allowUHD, false); err != nil {
			return nil, nil, err
		}
		omitted = append(omitted, dest.omitted...)
		if len(dest.offers) > 0 {
			byConnection[dest.in.ID] = dest
		}
	}
	if req.RequesterChoices.Intent != nil {
		for i := range destinations {
			if !destinations[i].exactVersions(req.RequesterChoices.Intent) {
				return nil, nil, errUnavailableVersion
			}
		}
	}
	if len(plan.Actions) == 0 {
		return nil, omitted, nil
	}
	if len(plan.Actions) > fulfillment.MaxJobs {
		return nil, nil, errPlanUnavailable
	}
	if destinations[0].delegate {
		if err := delegateDefault(plan, destinations); err != nil {
			return nil, nil, err
		}
	}
	resp, err := client.Plan(ctx, plan)
	if err != nil {
		return nil, nil, errors.New("request planning unavailable")
	}
	if err = fulfillment.ValidatePlanGroup(plan, resp); err != nil {
		return nil, nil, err
	}
	omissions, err := groupOmissions(plan, resp, byConnection)
	if err != nil {
		return nil, nil, err
	}
	jobs, err := plannedTargets(req, byConnection, resp.Jobs)
	return jobs, append(omitted, omissions...), err
}

// Each candidate must offer the same default. Authorize one action for
// the whole group so a provider cannot order a copy on every connection.
func delegateDefault(plan *v1.PlanRequest, destinations []destinationPlan) error {
	action := plan.Actions[0]
	first := destinations[0].offers[action.VariantId]
	for i, other := range plan.Actions[1:] {
		offer := destinations[i+1].offers[other.VariantId]
		if !proto.Equal(first, offer) || other.DescriptionRevision != action.DescriptionRevision {
			return errors.New("choose explicit request destinations")
		}
	}
	plan.Actions = plan.Actions[:1]
	return nil
}

// Resolve omission labels from the same authorized offers as the jobs.
// The plugin only supplies the diagnostic. Never persist an upstream body.
func groupOmissions(plan *v1.PlanRequest, resp *v1.PlanResponse, byConnection map[string]*destinationPlan) ([]PlanOmission, error) {
	actions := map[string]*v1.FulfillmentAction{}
	for _, a := range plan.Actions {
		actions[a.Id] = a
	}
	var out []PlanOmission
	for _, o := range resp.Omissions {
		a := actions[o.ActionId]
		if o.Reason.Retryable {
			return nil, errPlanUnavailable
		}
		v := byConnection[a.ConnectionId].offers[a.VariantId]
		label := v.Label
		if label == "" {
			label = v.Id
		}
		reason := o.Reason.Message
		if reason == "" {
			reason = "This version is unavailable."
		}
		out = append(out, PlanOmission{IntegrationID: a.ConnectionId, Variant: label, Reason: reason})
	}
	for _, dest := range byConnection {
		if err := rejectCredentialEcho(dest.in.APIKeyRef, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Keep one copy of the omission record with a required order, even when
// the omitted work belonged to an entirely different provider.
func recordOmissions(jobs []Target, omissions []PlanOmission) ([]Target, error) {
	if len(omissions) == 0 {
		return jobs, nil
	}
	if len(omissions) > fulfillment.MaxJobs {
		return nil, errPlanUnavailable
	}
	for i, t := range jobs {
		var frozen plannedJob
		if err := json.Unmarshal(t.Job, &frozen); err != nil {
			return nil, err
		}
		if frozen.Optional {
			continue
		}
		if len(frozen.Omissions)+len(omissions) > fulfillment.MaxJobs {
			return nil, errPlanUnavailable
		}
		frozen.Omissions = append(frozen.Omissions, omissions...)
		raw, err := json.Marshal(frozen)
		if err != nil {
			return nil, err
		}
		jobs[i].Job = raw
		return jobs, nil
	}
	return nil, errPlanUnavailable
}

func (dest *destinationPlan) authorize(ctx context.Context, client v1.RequestFulfillmentClient, plan *v1.PlanRequest, allowUHD, discovery bool) error {
	in, chosen, routes := dest.in, dest.chosen, dest.routes
	conn, err := resolvedConnection(in)
	if err != nil {
		return err
	}
	desc, err := client.DescribeConnection(ctx, &v1.DescribeConnectionRequest{CapabilityId: in.CapabilityID, Connection: conn, MediaType: plan.Request.MediaType, Host: plan.Host})
	if err != nil {
		return errors.New("cannot describe request destination")
	}
	if err = fulfillment.ValidateDescriptionForHost(plan.Host, desc); err != nil {
		return err
	}
	if !slices.Contains(desc.MediaTypes, plan.Request.MediaType) || len(desc.Diagnostics) > 0 {
		return errors.New("destination unavailable for this media type")
	}
	dest.fieldRoles = desc.FieldRoles
	start := len(plan.Actions)
	if plan.ExactSeasons && !desc.SupportsSeasons {
		return errors.New("destination cannot request exact seasons")
	}
	for _, id := range desc.RequiredIds {
		if !discovery && plan.Request.ExternalIds[id] == "" {
			return fmt.Errorf("destination needs %s", id)
		}
	}
	selected, err := resolveActionVariants(chosen, desc.Variants)
	if err != nil {
		return err
	}
	offers, err := authorizeOffers(plan, conn, desc, selected, routes, allowUHD, dest.delegate)
	if err != nil {
		return err
	}
	if !discovery {
		if err := dest.validateSettings(ctx, client, plan, conn, start); err != nil {
			return err
		}
	}
	if err := dest.checkOmissions(desc, offers); err != nil {
		return err
	}
	if len(plan.Actions) == start && len(chosen) > 0 {
		return nil
	}
	if len(plan.Actions) == start || routes != nil && len(plan.Actions)-start != len(routes) {
		return errors.New("requested versions unavailable or ambiguous")
	}
	if dest.delegate && (!desc.SupportsDelegation || len(offers) != 1) {
		return errors.New("choose explicit request destinations")
	}
	dest.selected, dest.offers = selected, offers
	plan.Connections = append(plan.Connections, conn)
	return nil
}

func (dest *destinationPlan) checkOmissions(desc *v1.DescribeConnectionResponse, offers map[string]*v1.FulfillmentVariant) error {
	for _, a := range dest.chosen {
		if offers[a.VariantID] != nil {
			continue
		}
		if a.Required {
			return errors.New("required variant is not available")
		}
		label, reason := a.VariantID, "This version is no longer offered."
		for _, v := range desc.Variants {
			if v.Id == a.VariantID {
				label, reason = v.Label, "Request policy does not allow this version."
				break
			}
		}
		if label == "" {
			label = a.Slot
		}
		if err := rejectCredentialEcho(dest.in.APIKeyRef, label); err != nil {
			return err
		}
		dest.omitted = append(dest.omitted, PlanOmission{IntegrationID: dest.in.ID, Variant: label, Reason: reason})
	}
	return nil
}

func (dest *destinationPlan) validateSettings(ctx context.Context, client v1.RequestFulfillmentClient, plan *v1.PlanRequest, conn *v1.RouterConnection, start int) error {
	for _, a := range plan.Actions[start:] {
		if settings, ok := dest.settings[a.Id]; ok {
			a.DescriptionRevision = settings.revision
			choices, err := structpb.NewStruct(settings.values)
			if err != nil {
				return errStaleOptions
			}
			a.Choices = choices
		}
		check, err := client.ValidateDestination(ctx, &v1.ValidateDestinationRequest{CapabilityId: plan.CapabilityId, Connection: conn, Action: a, MediaType: plan.Request.MediaType, Host: plan.Host})
		if err != nil || check == nil || len(check.Diagnostics) > 0 || len(check.FieldErrors) > 0 {
			if a.Choices != nil && err == nil && len(check.GetFieldErrors()) > 0 {
				return errStaleOptions
			}
			return errors.New("destination rejected the request settings")
		}
	}
	return nil
}

func isUHDVariant(v *v1.FulfillmentVariant) bool { return v.Is_4K || v.Attributes.GetHeight() >= 2160 }

// The compatibility path names an output slot instead of a plugin variant.
// Exactly one offer must match before an action can select it.
func legacyVariant(slot string, variants []*v1.FulfillmentVariant) (string, error) {
	var id string
	for _, v := range variants {
		high := isUHDVariant(v)
		if (slot == versionUHD && high) || (slot == legacyStandardSlot && !high && v.IsDefault) {
			if id != "" {
				return "", errors.New("ambiguous legacy destination")
			}
			id = v.Id
		}
	}
	return id, nil
}

func resolveActionVariants(chosen []chosenAction, variants []*v1.FulfillmentVariant) (map[string]chosenAction, error) {
	selected := map[string]chosenAction{}
	for i, a := range chosen {
		if a.VariantID == "" {
			id, err := legacyVariant(a.Slot, variants)
			if err != nil {
				return nil, err
			}
			a.VariantID = id
		}
		if _, ok := selected[a.VariantID]; ok {
			return nil, errors.New("duplicate order for one destination")
		}
		chosen[i] = a
		selected[a.VariantID] = a
	}
	return selected, nil
}

func authorizeOffers(plan *v1.PlanRequest, conn *v1.RouterConnection, desc *v1.DescribeConnectionResponse, selected map[string]chosenAction, routes map[Quality]RouteDecision, allowUHD, delegate bool) (map[string]*v1.FulfillmentVariant, error) {
	offers := map[string]*v1.FulfillmentVariant{}
	for _, v := range desc.Variants {
		q := Quality1080p
		if isUHDVariant(v) {
			if !allowUHD {
				continue
			}
			q = Quality2160p
		}
		d, explicit := routes[q]
		choice, matched := selected[v.Id]
		if len(selected) > 0 {
			if !matched {
				continue
			}
			d.Overrides = choice.Overrides
		} else if routes == nil && !v.IsDefault || routes != nil && (!explicit || d.Skip || d.IntegrationID != conn.Id) {
			continue
		}
		if explicit && len(desc.Variants) > 1 && !v.IsDefault && q == Quality1080p {
			continue
		}
		if plan.Host != nil && plan.Source == string(RoutingStandard) {
			// Standard generates overrides only for older routers. A
			// negotiated provider applies its own defaults to the title.
			d.Overrides = nil
		}
		overrides, err := structpb.NewStruct(d.Overrides)
		if err != nil {
			return nil, err
		}
		a := &v1.FulfillmentAction{Id: fmt.Sprintf("%x", sha256.Sum256([]byte(conn.Id+"\x00"+v.Id))), ConnectionId: conn.Id, VariantId: v.Id, Required: true, DescriptionRevision: desc.Revision, Overrides: overrides}
		if delegate {
			a.Id = "default"
			a.ConnectionId = ""
		}
		if matched {
			a.Required = choice.Required
		}
		if plan.Host != nil {
			if err := fulfillment.BindAction(a, v); err != nil {
				return nil, err
			}
		}
		plan.Actions = append(plan.Actions, a)
		offers[v.Id] = v
	}
	return offers, nil
}

func plannedTargets(req Request, byConnection map[string]*destinationPlan, jobs []*v1.FulfillmentJob) ([]Target, error) {
	var out []Target
	for _, job := range jobs {
		dest := byConnection[job.ConnectionId]
		if dest == nil {
			return nil, errPlanUnavailable
		}
		in, routes, selected, offers := dest.in, dest.routes, dest.selected, dest.offers
		v := offers[job.VariantId]
		if v == nil {
			return nil, errors.New("unauthorized request variant")
		}
		frozen := plannedJob{RoutingRevisions: dest.revisions, IntegrationRevision: in.Revision, PluginID: in.PluginID, Capability: in.CapabilityID, Address: sha256.Sum256([]byte(in.BaseURL)), Job: job, UHD: isUHDVariant(v)}
		if choice, ok := selected[v.Id]; ok {
			frozen.Optional = !choice.Required
		}
		if in.InstallationID != nil {
			frozen.Installation = *in.InstallationID
		}
		if job.Attributes != nil && v.Attributes != nil && !proto.Equal(job.Attributes, v.Attributes) {
			return nil, errors.New("planned attributes differ from offer")
		}
		if job.Attributes == nil {
			job.Attributes = v.Attributes
		}
		// Only the original protocol needs its tier projected into a file
		// requirement. A negotiated job already carries the exact promise.
		if frozen.UHD && job.ResultId == "" {
			if job.Attributes == nil {
				job.Attributes = &v1.FulfillmentAttributes{}
			}
			if job.Attributes.Height != 0 && job.Attributes.Height != 2160 {
				return nil, errors.New("conflicting 4K requirement")
			}
			job.Attributes.Height = 2160
		}
		if job.Attributes.GetHeight() >= 2160 && !frozen.UHD {
			return nil, errors.New("unapproved resolution")
		}
		// The planning RPC can see every selected connection in this group.
		for _, peer := range byConnection {
			if err := rejectCredentialEcho(peer.in.APIKeyRef, []any{v.Label, frozen.Job}); err != nil {
				return nil, err
			}
		}
		if a, ok := selected[v.Id]; ok {
			frozen.RouteRevision = a.revision
		}
		raw, err := json.Marshal(frozen)
		if err != nil {
			return nil, err
		}
		t := Target{IntegrationID: in.ID, InstanceName: in.Name, Variant: safeResultLabel(in, v), Status: StatusQueued, OperationKey: uuid.NewString(), Job: raw, Dispatch: dispatchPrepared, IsAnime: req.IsAnime}
		switch job.Attributes.GetHeight() {
		case 1080:
			t.Quality = Quality1080p
		case 2160:
			t.Quality = Quality2160p
		}
		q := Quality1080p
		if frozen.UHD {
			q = Quality2160p
		}
		t.RouteID, t.RouteName = routes[q].RouteID, routes[q].RouteName
		if choice, ok := selected[v.Id]; ok {
			t.RouteID, t.RouteName = choice.routeID, choice.name
		}
		out = append(out, t)
	}
	return out, nil
}

type FulfillmentResolver interface {
	FulfillmentClient(context.Context, int, string) (v1.RequestFulfillmentClient, error)
}

func (p *pluginRouterProvider) FulfillmentClient(ctx context.Context, id int, capability string) (v1.RequestFulfillmentClient, error) {
	r, ok := p.resolver.(FulfillmentResolver)
	if !ok {
		return nil, errors.New("fulfillment resolver unavailable")
	}
	return r.FulfillmentClient(ctx, id, capability)
}

// planOrders is shared by preview and submission. A legacy installation keeps
// the whole media type on its existing protocol. No RPC error triggers fallback.
func (s *Service) planOrders(ctx context.Context, req Request, fc *fulfillContext) ([]Target, bool, error) {
	resolver, ok := s.router.(FulfillmentResolver)
	if !ok {
		return nil, false, nil
	}
	destinations, uhd, err := s.orderDestinations(ctx, req, fc)
	if err != nil || len(destinations) == 0 {
		return nil, false, err
	}
	if err = s.bindOptions(ctx, req, fc, destinations); err != nil {
		return nil, true, err
	}
	if fc.standardOn {
		req.Source = Source(RoutingStandard)
	}
	jobs, err := planByOwner(ctx, resolver, req, destinations, uhd)
	if err != nil {
		return nil, true, err
	}
	if len(jobs) == 0 || len(jobs) > fulfillment.MaxJobs {
		return nil, true, errors.New("unavailable or invalid request destinations")
	}
	if err := checkPlannedResults(req.RequesterChoices.RequiredResults, jobs); err != nil {
		return nil, true, err
	}
	return jobs, true, nil
}

// Only the current discovery pass may supply a preview. Approval and
// submission reconstruct the selection from the active routes and compare
// the destination binding before authorizing any work.
func (s *Service) selectedOrderActions(ctx context.Context, req Request, fc *fulfillContext, routes []Route, preview []chosenAction) ([]chosenAction, error) {
	intent := req.RequesterChoices.Intent
	switch {
	case intent == nil:
		if hasActions(routes) {
			return selectActions(routes, req), nil
		}
		return nil, nil
	case intent.ResultLabel == "":
		picks, current, err := fc.versionActions(req)
		if err != nil || current.Binding != intent.Binding {
			return nil, errUnavailableVersion
		}
		return picks, nil
	case len(preview) > 0:
		return preview, nil
	default:
		return s.savedResultActions(ctx, req, fc)
	}
}

// Discovery and submission must resolve the same owners and actions.
func (s *Service) orderDestinations(ctx context.Context, req Request, fc *fulfillContext, preview ...chosenAction) ([]destinationPlan, bool, error) {
	routes := fc.routesFor(req.MediaType)
	intent := req.RequesterChoices.Intent
	selected, err := s.selectedOrderActions(ctx, req, fc, routes, preview)
	if err != nil {
		return nil, false, err
	}
	var eligible []Integration
	for _, in := range fc.integrations {
		if len(selected) > 0 && !slices.ContainsFunc(selected, func(a chosenAction) bool { return a.IntegrationID == in.ID }) {
			continue
		}
		if !eligibleRouterConnection(in, req.MediaType) {
			continue
		}
		features, err := s.routerFeatures(ctx, fc, *in.InstallationID, in.CapabilityID)
		if err != nil {
			return nil, false, err
		}
		if !features.matchesProvider(in) {
			return nil, false, errPlanUnavailable
		}
		if features.FulfillmentRevision == 0 {
			return nil, false, nil
		}
		if features.FulfillmentRevision != 1 {
			return nil, false, errors.New("unsupported request planning revision")
		}
		in.supportsResults = features.SupportsResults
		if fc.standardOn {
			in = legacyPlanIntegration(in, req.MediaType)
		}
		eligible = append(eligible, in)
	}
	if len(eligible) == 0 {
		return nil, false, nil
	}
	if intent != nil {
		return selectedDestinations(eligible, selected, true, fc.routingRevisions(req.MediaType))
	}
	allowed, resolved := s.allowedQualities(ctx, req, fc.settings)
	uhd := slices.Contains(allowed, Quality2160p) && (resolved || fc.settings.ForceDualQuality)
	if !uhd {
		allowed = []Quality{Quality1080p}
	}
	if hasActions(routes) {
		return selectedDestinations(eligible, selected, uhd, fc.routingRevisions(req.MediaType))
	}
	byID := routeDecisionsByConnection(routes, req, allowed)
	if len(routes) > 0 && len(byID) == 0 {
		return nil, true, errors.New("no destination selected by routing rules")
	}
	delegate := len(routes) == 0 && len(eligible) > 1
	if delegate {
		first := eligible[0]
		for _, in := range eligible[1:] {
			if *in.InstallationID != *first.InstallationID || in.CapabilityID != first.CapabilityID {
				return nil, true, errors.New("choose explicit request destinations")
			}
		}
	}
	var destinations []destinationPlan
	for _, in := range eligible {
		picks := byID[in.ID]
		if len(routes) > 0 && picks == nil {
			continue
		}
		delete(byID, in.ID)
		destinations = append(destinations, destinationPlan{in: in, routes: picks, delegate: delegate, revisions: fc.routingRevisions(req.MediaType)})
	}
	if len(byID) > 0 {
		return nil, false, errPlanUnavailable
	}
	return destinations, uhd, nil
}

func routeDecisionsByConnection(routes []Route, req Request, allowed []Quality) map[string]map[Quality]RouteDecision {
	byID := map[string]map[Quality]RouteDecision{}
	if len(routes) == 0 {
		return byID
	}
	for q, d := range decideRoutes(routes, req, allowed) {
		if d.Skip || d.IntegrationID == "" {
			continue
		}
		if byID[d.IntegrationID] == nil {
			byID[d.IntegrationID] = map[Quality]RouteDecision{}
		}
		byID[d.IntegrationID][q] = d
	}
	return byID
}

func planByOwner(ctx context.Context, resolver FulfillmentResolver, req Request, destinations []destinationPlan, uhd bool) ([]Target, error) {
	type owner struct {
		installation int
		capability   string
	}
	var owners []owner
	groups := map[owner][]destinationPlan{}
	for _, d := range destinations {
		key := owner{*d.in.InstallationID, d.in.CapabilityID}
		if len(groups[key]) == 0 {
			owners = append(owners, key)
		}
		groups[key] = append(groups[key], d)
	}
	var jobs []Target
	var omissions []PlanOmission
	for _, key := range owners {
		client, err := resolver.FulfillmentClient(ctx, key.installation, key.capability)
		if err != nil {
			return nil, err
		}
		targets, skipped, err := planGroup(ctx, client, req, groups[key], uhd)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, targets...)
		omissions = append(omissions, skipped...)
	}
	return recordOmissions(jobs, omissions)
}

func selectedDestinations(eligible []Integration, picks []chosenAction, uhd bool, revisions []int64) ([]destinationPlan, bool, error) {
	// An imported fallback still requires the authorized tier when an
	// unrelated rule uses named actions. Named variants retain their policy.
	for i, a := range picks {
		if a.VariantID == "" && a.Slot == versionUHD && uhd {
			picks[i].Required = true
		}
	}
	if !slices.ContainsFunc(picks, func(a chosenAction) bool { return a.Required }) {
		return nil, true, errors.New("no required action was selected")
	}
	var destinations []destinationPlan
	for _, in := range eligible {
		var selected []chosenAction
		for _, a := range picks {
			if a.IntegrationID == in.ID {
				selected = append(selected, a)
			}
		}
		if len(selected) == 0 {
			continue
		}
		destinations = append(destinations, destinationPlan{in: in, chosen: selected, revisions: revisions})
	}
	for _, a := range picks {
		if a.Required && !slices.ContainsFunc(destinations, func(d destinationPlan) bool { return d.in.ID == a.IntegrationID }) {
			return nil, false, errPlanUnavailable
		}
	}
	return destinations, uhd, nil
}

// A recorded operation stays on this path even when activation is paused.
func (s *Service) processOrders(ctx context.Context, req Request, fc *fulfillContext, targets []Target) (*Request, error) {
	req.Targets = targets
	repo, ok := s.store.(*Repository)
	if !ok {
		return nil, errors.New("request operations require durable storage")
	}
	s.populateRequesterIdentity(ctx, &req)
	var failures []error
	for _, t := range targets {
		if t.OperationKey == "" || t.Status == StatusCompleted || t.Status == StatusFailed {
			continue
		}
		// A dead worker cannot clear its own claim. Expire it before
		// lookup so an unavailable provider cannot prevent recovery.
		if t.Dispatch == dispatchSending {
			if err := repo.expireSending(ctx, &t); err != nil {
				failures = append(failures, err)
				continue
			}
		}
		if err := s.processOrder(ctx, repo, req, fc, t); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) > 0 {
		return nil, errors.Join(failures...)
	}
	return repo.GetRequest(ctx, req.ID)
}

func (s *Service) processOrder(ctx context.Context, repo *Repository, req Request, fc *fulfillContext, t Target) error {
	saved, err := readStoredPlan(t.Job)
	if err != nil {
		return errors.New("invalid stored request operation")
	}
	if t.Dispatch == dispatchAccepted {
		// Expire before the lookup so even an offline provider or a timed-out
		// status call cannot leave a frozen percentage indefinitely.
		if err := repo.expireOrderProgress(ctx, t, s.now()); err != nil {
			return err
		}
	}
	// A companion copy may arrive between approval and dispatch. Verify
	// prepared selections as well so only missing copies reach the router.
	checkPrepared := req.RequesterChoices.Intent != nil || len(req.RequesterChoices.RequiredResults) != 0 || saved.Job.ResultId != ""
	if t.Dispatch == dispatchAccepted || t.Dispatch == dispatchPrepared && checkPrepared {
		found, err := s.cachedPlannedPresence(ctx, fc, req, t, saved.Job)
		if err != nil {
			return err
		}
		if found {
			return repo.verifyDeliveredOrder(ctx, req, t, fc.plannedDelivery)
		}
	}
	in := integrationByID(fc, t.IntegrationID)
	if !saved.matchesDestination(in, req.MediaType, t.Dispatch) {
		return repo.unavailableDestination(ctx, t)
	}
	var host *v1.FulfillmentHost
	if fulfillment.UsesResults(saved.Job) {
		features, err := s.routerFeatures(ctx, fc, *in.InstallationID, saved.Capability)
		if err != nil || !features.SupportsResults || !features.matchesProvider(*in) {
			return repo.holdOrder(ctx, t, "The original request provider must support this order before it can be processed.")
		}
		host = resultsHost()
	}
	resolver, ok := s.router.(FulfillmentResolver)
	if !ok {
		return errors.New("request provider unavailable")
	}
	client, err := resolver.FulfillmentClient(ctx, *in.InstallationID, saved.Capability)
	if err != nil {
		return err
	}
	conn, err := resolvedConnection(*in)
	if err != nil {
		return err
	}
	conns := []*v1.RouterConnection{conn}
	ops := []*v1.FulfillmentOperation{{TargetId: strconv.FormatInt(t.ID, 10), OperationKey: t.OperationKey, Job: saved.Job, ExternalId: t.ExternalID}}
	call, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if t.Dispatch != dispatchPrepared {
		resp, err := client.GetStatus(call, &v1.GetStatusRequest{CapabilityId: saved.Capability, Request: routerDescriptor(req), Connections: conns, Operations: ops, RequestId: req.ID})
		if err != nil {
			return errors.New("request status unavailable")
		}
		return recordOrderResults(ctx, repo, t, ops, resp.GetResults(), false)
	}
	submission := &v1.SubmitRequest{
		CapabilityId: saved.Capability, Request: routerDescriptor(req), Connections: conns, Operations: ops,
		RequestId: req.ID, PlanRevision: 1, Host: host, AcceptsNoWrite: host != nil,
	}
	if host != nil {
		if err := fulfillment.ValidateSubmission(submission); err != nil {
			return repo.holdOrder(ctx, t, "The saved order cannot be verified.")
		}
	}
	won, err := s.claimOrder(ctx, repo, req, fc, t, saved)
	if errors.Is(err, ErrStaleRevision) || errors.Is(err, ErrRequestsDisabled) || errors.Is(err, ErrUserBlocked) {
		return repo.observeOperation(ctx, t, dispatchRejected, StatusFailed, "", "Request permission or routing changed. Review before retrying.")
	}
	if err != nil {
		return errors.Join(err, repo.holdOrder(ctx, t, "Could not verify access. The order has not been sent."))
	}
	if !won {
		return nil
	}
	t.Dispatch = "sending"
	t.Attempt++
	resp, err := client.Submit(call, submission)
	if err != nil {
		return recordOrderResults(ctx, repo, t, ops, nil, true)
	}
	return recordOrderResults(ctx, repo, t, ops, resp.GetResults(), true)
}

func (s *Service) claimOrder(ctx context.Context, repo *Repository, req Request, fc *fulfillContext, t Target, saved plannedJob) (bool, error) {
	if req.RequesterChoices.Intent != nil && saved.Job.ResultId != "" {
		// Old tier approvals cannot authorize a result added by a later
		// plugin upgrade. Check the actual job before claiming the write.
		job := resultRequirement{PluginID: saved.PluginID, CapabilityID: saved.Capability, ResultID: saved.Job.ResultId, Attributes: saved.Job.Attributes}
		if !slices.ContainsFunc(req.RequesterChoices.RequiredResults, func(r resultRequirement) bool {
			return r.sameIdentity(job) && fulfillment.EqualRequirements(r.Attributes, job.Attributes)
		}) {
			return false, ErrUserBlocked
		}
	}
	if err := s.recheckRequestAccess(ctx, req); err != nil {
		if errors.Is(err, errUnavailableVersion) || errors.Is(err, ErrForbidden) {
			return false, ErrUserBlocked
		}
		return false, err
	}
	if saved.RouteRevision > 0 {
		route, err := repo.GetRoute(ctx, t.RouteID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return false, err
		}
		if route == nil || !route.Enabled || route.Revision != saved.RouteRevision {
			return false, ErrStaleRevision
		}
	}
	if req.RequesterChoices.Intent == nil && saved.UHD && !fc.settings.ForceDualQuality {
		qs, resolved := s.allowedQualities(ctx, req, fc.settings)
		if !resolved {
			return false, errors.New("4K eligibility unavailable")
		}
		if !slices.Contains(qs, Quality2160p) {
			return false, ErrUserBlocked
		}
	}
	return repo.beginDispatch(ctx, t)
}

func recordOrderResults(ctx context.Context, repo *Repository, t Target, ops []*v1.FulfillmentOperation, results []*v1.FulfillmentResult, sending bool) error {
	var validationErr error
	if sending {
		validationErr = fulfillment.ValidateSubmitResults(ops, &v1.SubmitResponse{Results: results})
	} else {
		validationErr = fulfillment.ValidateResults(ops, results)
	}
	if len(results) != 1 || validationErr != nil || results[0].Outcome == v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN {
		if !sending {
			return nil
		}
		return repo.observeOperation(ctx, t, "uncertain", StatusQueued, "", "Awaiting provider confirmation")
	}
	r := results[0]
	if r.Outcome == v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE {
		if !sending {
			return nil
		}
		if t.Attempt < maxSubmitAttempts {
			return repo.deferOperation(ctx, t, r.GetDiagnostic().GetRetryAfterSeconds())
		}
	}
	if r.Outcome == v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED || r.Outcome == v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE || r.Status == "failed" {
		message := "The provider could not complete this order"
		if r.Outcome == v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED {
			switch r.GetDiagnostic().GetCode() {
			case "choices", "destination", "options_changed":
				message = "The server rejected the selected settings. If the request has failed, close it and make a new request to choose different settings."
			}
		}
		return repo.observeOperation(ctx, t, dispatchRejected, StatusFailed, r.ExternalId, message)
	}
	var reuse string
	if sending && r.Outcome == v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_ALREADY_PRESENT && r.ExternalId != "" {
		reuse = reuseExisting
		if r.GetDiagnostic().GetCode() == "search_unconfirmed" {
			reuse = reuseSearchUnconfirmed
		}
	}
	status := Status(r.Status)
	var progress *DownloadProgress
	if status == StatusQueued || status == StatusDownloading {
		progress = downloadProgressFromProto(r.Progress)
	} else {
		status = StatusQueued
	}
	return repo.observeOrderProgress(ctx, t, dispatchAccepted, status, r.ExternalId, "", progress, reuse)
}

// A verified reinstall can resume observation of previously submitted work.
// Unsubmitted work remains bound to its original installation.
func (j plannedJob) sameOwner(in Integration, dispatch string) bool {
	if j.PluginID != "" && j.PluginID != in.PluginID {
		return false
	}
	return *in.InstallationID == j.Installation || (dispatch != dispatchPrepared && j.PluginID != "")
}

func (j plannedJob) matchesDestination(in *Integration, mediaType MediaType, dispatch string) bool {
	if in == nil || !eligibleRouterConnection(*in, mediaType) || !j.sameOwner(*in, dispatch) {
		return false
	}
	if dispatch == dispatchPrepared && j.IntegrationRevision > 0 && in.Revision != j.IntegrationRevision {
		return false
	}
	return in.CapabilityID == j.Capability && sha256.Sum256([]byte(in.BaseURL)) == j.Address
}
