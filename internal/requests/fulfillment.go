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

type plannedJob struct {
	Optional     bool `json:"optional,omitempty"`
	Installation int
	Capability   string
	Address      [32]byte
	Job          *v1.FulfillmentJob
	UHD          bool
}

func resolvedConnection(in Integration) (*v1.RouterConnection, error) {
	return routerProtoConn(ResolvedRouterConnection{ID: in.ID, BaseURL: in.BaseURL, APIKey: in.APIKeyRef, Config: in.PluginConfig})
}

func planDestination(ctx context.Context, client v1.RequestFulfillmentClient, req Request, in Integration, routes map[Quality]RouteDecision, allowUHD bool, chosen ...chosenAction) ([]Target, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := resolvedConnection(in)
	if err != nil {
		return nil, err
	}
	desc, err := client.DescribeConnection(ctx, &v1.DescribeConnectionRequest{CapabilityId: in.CapabilityID, Connection: conn, MediaType: string(req.MediaType)})
	if err != nil {
		return nil, errors.New("cannot describe request destination")
	}
	if err = fulfillment.ValidateDescription(desc); err != nil {
		return nil, err
	}
	if !slices.Contains(desc.MediaTypes, string(req.MediaType)) || len(desc.Diagnostics) > 0 {
		return nil, errors.New("destination unavailable for this media type")
	}
	plan := &v1.PlanRequest{CapabilityId: in.CapabilityID, Connections: []*v1.RouterConnection{conn}, Request: routerDescriptor(req), RequestId: req.ID, Source: string(req.Source), ExactSeasons: len(req.Seasons) > 0}
	if plan.ExactSeasons && !desc.SupportsSeasons {
		return nil, errors.New("destination cannot request exact seasons")
	}
	for _, id := range desc.RequiredIds {
		if plan.Request.ExternalIds[id] == "" {
			return nil, fmt.Errorf("destination needs %s", id)
		}
	}
	selected, err := resolveActionVariants(chosen, desc.Variants)
	if err != nil {
		return nil, err
	}
	offers, err := authorizeOffers(ctx, client, plan, in, desc, selected, routes, allowUHD)
	if err != nil {
		return nil, err
	}
	for _, a := range chosen {
		if offers[a.VariantID] == nil && a.Required {
			return nil, errors.New("required variant is not available")
		}
	}
	if len(plan.Actions) == 0 && len(chosen) > 0 {
		return nil, nil
	}
	if len(plan.Actions) == 0 || routes != nil && len(plan.Actions) != len(routes) {
		return nil, errors.New("requested versions unavailable or ambiguous")
	}
	resp, err := client.Plan(ctx, plan)
	if err != nil {
		return nil, errors.New("request planning unavailable")
	}
	if err = fulfillment.ValidatePlan(plan, resp); err != nil {
		return nil, err
	}
	return plannedTargets(req, in, routes, selected, offers, resp.Jobs)
}

// The compatibility path names an output slot instead of a plugin variant.
// Exactly one offer must match before an action can select it.
func legacyVariant(slot string, variants []*v1.FulfillmentVariant) (string, error) {
	var id string
	for _, v := range variants {
		high := v.Is_4K || v.Attributes.GetHeight() >= 2160
		if (slot == "uhd" && high) || (slot == legacyStandardSlot && !high && v.IsDefault) {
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

func authorizeOffers(ctx context.Context, client v1.RequestFulfillmentClient, plan *v1.PlanRequest, in Integration, desc *v1.DescribeConnectionResponse, selected map[string]chosenAction, routes map[Quality]RouteDecision, allowUHD bool) (map[string]*v1.FulfillmentVariant, error) {
	offers := map[string]*v1.FulfillmentVariant{}
	for _, v := range desc.Variants {
		q := Quality1080p
		if v.Is_4K || v.Attributes.GetHeight() >= 2160 {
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
		} else if routes == nil && !v.IsDefault || routes != nil && (!explicit || d.Skip || d.IntegrationID != in.ID) {
			continue
		}
		if explicit && len(desc.Variants) > 1 && !v.IsDefault && q == Quality1080p {
			continue
		}
		overrides, err := structpb.NewStruct(d.Overrides)
		if err != nil {
			return nil, err
		}
		a := &v1.FulfillmentAction{Id: v.Id, ConnectionId: in.ID, VariantId: v.Id, Required: true, DescriptionRevision: desc.Revision, Overrides: overrides}
		if matched {
			a.Required = choice.Required
		}
		check, err := client.ValidateDestination(ctx, &v1.ValidateDestinationRequest{CapabilityId: in.CapabilityID, Connection: plan.Connections[0], Action: a, MediaType: plan.Request.MediaType})
		if err != nil || check == nil || len(check.Diagnostics) > 0 || len(check.FieldErrors) > 0 {
			return nil, errors.New("destination rejected the request settings")
		}
		plan.Actions = append(plan.Actions, a)
		offers[v.Id] = v
	}
	return offers, nil
}

func plannedTargets(req Request, in Integration, routes map[Quality]RouteDecision, selected map[string]chosenAction, offers map[string]*v1.FulfillmentVariant, jobs []*v1.FulfillmentJob) ([]Target, error) {
	var out []Target
	for _, job := range jobs {
		v := offers[job.VariantId]
		if v == nil {
			return nil, errors.New("unauthorized request variant")
		}
		frozen := plannedJob{Capability: in.CapabilityID, Address: sha256.Sum256([]byte(in.BaseURL)), Job: job, UHD: v.Is_4K || v.Attributes.GetHeight() >= 2160}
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
		if frozen.UHD {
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
		if err := rejectCredentialEcho(in.APIKeyRef, []any{v.Label, frozen.Job}); err != nil {
			return nil, err
		}
		raw, err := json.Marshal(frozen)
		if err != nil {
			return nil, err
		}
		t := Target{IntegrationID: in.ID, InstanceName: in.Name, Variant: v.Label, Status: StatusQueued, OperationKey: uuid.NewString(), Job: raw, Dispatch: "prepared", IsAnime: req.IsAnime}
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
	var eligible []Integration
	for _, in := range fc.integrations {
		if !eligibleRouterConnection(in, req.MediaType) {
			continue
		}
		features, err := s.routerFeatures(ctx, fc, *in.InstallationID, in.CapabilityID)
		if err != nil {
			return nil, false, err
		}
		if features.FulfillmentRevision == 0 {
			return nil, false, nil
		}
		if features.FulfillmentRevision != 1 {
			return nil, false, errors.New("unsupported request planning revision")
		}
		eligible = append(eligible, in)
	}
	if len(eligible) == 0 {
		return nil, false, nil
	}
	allowed, resolved := s.allowedQualities(ctx, req, fc.settings)
	uhd := slices.Contains(allowed, Quality2160p) && (resolved || fc.settings.ForceDualQuality)
	if !uhd {
		allowed = []Quality{Quality1080p}
	}
	routes := fc.routesFor(req.MediaType)
	if hasActions(routes) {
		return planSelectedActions(ctx, resolver, req, eligible, routes, uhd)
	}
	byID := routeDecisionsByConnection(routes, req, allowed, fc.standardOn)
	if len(routes) > 0 && len(byID) == 0 {
		return nil, true, errors.New("no destination selected by routing rules")
	}
	if len(routes) == 0 && len(eligible) != 1 {
		return nil, true, errors.New("choose explicit request destinations")
	}
	if fc.standardOn {
		req.Source = Source(RoutingStandard)
	}
	var jobs []Target
	for _, in := range eligible {
		picks := byID[in.ID]
		if len(routes) > 0 && picks == nil {
			continue
		}
		delete(byID, in.ID)
		client, err := resolver.FulfillmentClient(ctx, *in.InstallationID, in.CapabilityID)
		if err != nil {
			return nil, true, err
		}
		targets, err := planDestination(ctx, client, req, in, picks, uhd)
		if err != nil {
			return nil, true, err
		}
		jobs = append(jobs, targets...)
	}
	if len(byID) > 0 || len(jobs) == 0 || len(jobs) > fulfillment.MaxJobs {
		return nil, true, errors.New("unavailable or invalid request destinations")
	}
	return jobs, true, nil
}

func routeDecisionsByConnection(routes []Route, req Request, allowed []Quality, standard bool) map[string]map[Quality]RouteDecision {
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
		if standard {
			d.Overrides = nil
		}
		byID[d.IntegrationID][q] = d
	}
	return byID
}

func planSelectedActions(ctx context.Context, resolver FulfillmentResolver, req Request, eligible []Integration, routes []Route, uhd bool) ([]Target, bool, error) {
	picks := selectActions(routes, req)
	if !slices.ContainsFunc(picks, func(a chosenAction) bool { return a.Required }) {
		return nil, true, errors.New("no required action was selected")
	}
	var jobs []Target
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
		client, err := resolver.FulfillmentClient(ctx, *in.InstallationID, in.CapabilityID)
		if err != nil {
			return nil, true, err
		}
		targets, err := planDestination(ctx, client, req, in, nil, uhd, selected...)
		if err != nil {
			return nil, true, err
		}
		jobs = append(jobs, targets...)
	}
	for _, a := range picks {
		if a.Required && !slices.ContainsFunc(jobs, func(t Target) bool { return t.IntegrationID == a.IntegrationID }) {
			return nil, true, errPlanUnavailable
		}
	}
	if len(jobs) == 0 || len(jobs) > fulfillment.MaxJobs {
		return nil, true, errPlanUnavailable
	}
	return jobs, true, nil
}

// A recorded operation stays on this path even when activation is paused.
func (s *Service) processOrders(ctx context.Context, req Request, fc *fulfillContext, targets []Target) (*Request, error) {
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
	var saved plannedJob
	if err := json.Unmarshal(t.Job, &saved); err != nil || saved.Job == nil {
		return errors.New("invalid stored request operation")
	}
	if t.Dispatch == "accepted" {
		found, err := s.cachedPlannedPresence(ctx, fc, req, t, saved.Job.Attributes)
		if err != nil {
			return err
		}
		if found {
			return repo.observeOperation(ctx, t, "verified", StatusCompleted, t.ExternalID, "")
		}
	}
	in := integrationByID(fc, t.IntegrationID)
	if in == nil || !eligibleRouterConnection(*in, req.MediaType) || *in.InstallationID != saved.Installation || in.CapabilityID != saved.Capability || sha256.Sum256([]byte(in.BaseURL)) != saved.Address {
		return errors.New("original request destination unavailable")
	}
	resolver, ok := s.router.(FulfillmentResolver)
	if !ok {
		return errors.New("request provider unavailable")
	}
	client, err := resolver.FulfillmentClient(ctx, saved.Installation, saved.Capability)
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
	if t.Dispatch == "prepared" {
		won, err := s.claimOrder(ctx, repo, req, fc, t, saved)
		if err != nil || !won {
			return err
		}
		t.Dispatch = "sending"
		t.Attempt++
		resp, err := client.Submit(call, &v1.SubmitRequest{CapabilityId: saved.Capability, Request: routerDescriptor(req), Connections: conns, Operations: ops, RequestId: req.ID, PlanRevision: 1})
		if err != nil {
			return recordOrderResults(ctx, repo, t, ops, nil, true)
		}
		return recordOrderResults(ctx, repo, t, ops, resp.GetResults(), true)
	}
	resp, err := client.GetStatus(call, &v1.GetStatusRequest{CapabilityId: saved.Capability, Request: routerDescriptor(req), Connections: conns, Operations: ops, RequestId: req.ID})
	if err != nil {
		return errors.New("request status unavailable")
	}
	return recordOrderResults(ctx, repo, t, ops, resp.GetResults(), false)
}

func (s *Service) claimOrder(ctx context.Context, repo *Repository, req Request, fc *fulfillContext, t Target, saved plannedJob) (bool, error) {
	if saved.UHD && !fc.settings.ForceDualQuality {
		qs, resolved := s.allowedQualities(ctx, req, fc.settings)
		if !resolved || !slices.Contains(qs, Quality2160p) {
			return false, errors.New("4K eligibility unavailable")
		}
	}
	return repo.beginDispatch(ctx, t)
}

func recordOrderResults(ctx context.Context, repo *Repository, t Target, ops []*v1.FulfillmentOperation, results []*v1.FulfillmentResult, sending bool) error {
	if len(results) != 1 || fulfillment.ValidateResults(ops, results) != nil || results[0].Outcome == v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN {
		if !sending {
			return nil
		}
		return repo.observeOperation(ctx, t, "uncertain", StatusQueued, "", "Awaiting provider confirmation")
	}
	r := results[0]
	if r.Outcome == v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED || r.Outcome == v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE || r.Status == "failed" {
		return repo.observeOperation(ctx, t, "rejected", StatusFailed, r.ExternalId, "The provider could not complete this order")
	}
	status := StatusQueued
	if r.Status == "downloading" {
		status = StatusDownloading
	}
	if err := repo.observeOperation(ctx, t, "accepted", status, r.ExternalId, ""); err != nil {
		return err
	}
	if status == StatusDownloading && r.Progress != nil {
		return repo.UpdateTargetDownload(ctx, t.ID, downloadProgressFromProto(r.Progress))
	}
	return nil
}
