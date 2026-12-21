package requests

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"google.golang.org/protobuf/types/known/structpb"
)

const legacyStandardSlot = "standard"

type RouteAction struct {
	ProfilePolicy *ProfilePolicy `json:"profile_policy,omitempty"`
	ExplicitOnly  bool           `json:"explicit_only,omitempty" doc:"Offer this optional action only on explicit version requests."`
	Slot          string         `json:"slot"`
	IntegrationID string         `json:"integration_id,omitempty"`
	VariantID     string         `json:"variant_id,omitempty"`
	Skip          bool           `json:"skip"`
	Required      bool           `json:"required"`
	Overrides     map[string]any `json:"overrides,omitempty"`
}
type chosenAction struct {
	RouteAction
	routeID, name string
	revision      int64
}

func hasActions(routes []Route) bool {
	return slices.ContainsFunc(routes, func(r Route) bool { return r.Enabled && len(r.Actions) > 0 })
}

// Slots settle once. An unmatched rule or absent slot lets a later rule decide.
func selectActions(routes []Route, req Request) []chosenAction {
	var out []chosenAction
	seen := map[string]bool{}
	for _, r := range orderRoutes(routes) {
		if !r.Enabled || !r.Conditions.Matches(req) {
			continue
		}
		actions := r.Actions
		if len(actions) == 0 {
			if r.HD.IntegrationID != "" {
				actions = append(actions, RouteAction{Slot: legacyStandardSlot, IntegrationID: r.HD.IntegrationID, Required: true, Overrides: r.HD.Overrides})
			}
			if r.UHD.IntegrationID != "" || r.SkipUHD {
				actions = append(actions, RouteAction{Slot: versionUHD, IntegrationID: r.UHD.IntegrationID, Skip: r.SkipUHD, Overrides: r.UHD.Overrides})
			}
		}
		for _, a := range actions {
			if seen[a.Slot] {
				continue
			}
			seen[a.Slot] = true
			if !a.Skip && (!a.ExplicitOnly || req.RequesterChoices.Intent != nil) {
				out = append(out, chosenAction{a, r.ID, r.Name, r.Revision})
			}
		}
	}
	return out
}

func (a RouteAction) slotError(seen map[string]bool) string {
	if a.ExplicitOnly && (a.Required || a.Skip) {
		return "Only optional orders can be limited to explicit requests."
	}
	if strings.TrimSpace(a.Slot) == "" || len(a.Slot) > 100 || seen[a.Slot] {
		return "Choose a unique slot."
	}
	return ""
}

func (a RouteAction) destinationError(in Integration, media MediaType, desc *IntegrationDescription) string {
	if desc == nil || !slices.Contains(desc.MediaTypes, string(media)) || !slices.ContainsFunc(desc.Variants, func(v IntegrationVariant) bool {
		if v.ID != a.VariantID || !a.ExplicitOnly {
			return v.ID == a.VariantID
		}
		if desc.host != nil {
			return v.Requestable
		}
		return a.Slot == legacyStandardSlot || a.Slot == versionUHD
	}) {
		return "This version is unavailable."
	}
	if !a.profilesFit(in, media) || a.ProfilePolicy != nil && !desc.acceptsProfilePolicy(profilePolicyKey(media, a.VariantID), *a.ProfilePolicy) {
		return "Choose available quality profiles permitted by the server."
	}
	for k := range a.Overrides {
		if !slices.Contains(desc.RouteFields, k) {
			return "This setting cannot be overridden."
		}
	}
	return ""
}

func (s *Service) validateActions(ctx context.Context, r Route, integrations []Integration, fields map[string]string) error {
	if len(r.Actions) > fulfillment.MaxJobs || r.HD.IntegrationID != "" || r.UHD.IntegrationID != "" || r.SkipUHD {
		fields["actions"] = "Use either actions or legacy destinations."
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	seen := map[string]bool{}
	descriptions := map[string]*IntegrationDescription{}
	required := false
	for i, a := range r.Actions {
		field := fmt.Sprintf("actions.%d", i)
		if problem := a.slotError(seen); problem != "" {
			fields[field] = problem
			continue
		}
		seen[a.Slot] = true
		if a.Skip {
			if a.IntegrationID != "" || a.VariantID != "" || len(a.Overrides) != 0 || a.ProfilePolicy != nil {
				fields[field] = "A skipped slot cannot have a destination."
			}
			continue
		}
		required = required || a.Required
		ix := slices.IndexFunc(integrations, func(in Integration) bool {
			return in.ID == a.IntegrationID && eligibleRouterConnection(in, r.MediaType)
		})
		if ix < 0 {
			fields[field] = "Choose an enabled destination."
			continue
		}
		in := integrations[ix]
		desc := descriptions[in.ID]
		if desc == nil {
			var err error
			desc, err = s.DescribeIntegration(ctx, Viewer{IsAdmin: true}, in, r.MediaType)
			if err != nil {
				return err
			}
			descriptions[in.ID] = desc
		}
		if problem := a.destinationError(in, r.MediaType, desc); problem != "" {
			fields[field] = problem
		}
		if fields[field] != "" {
			continue
		}
		check, err := s.checkAction(ctx, in, r.MediaType, a, desc)
		if err != nil {
			return err
		}
		if len(check.Diagnostics) > 0 || len(check.FieldErrors) > 0 {
			fields[field] = "Check the destination settings for this version."
		}
	}
	if r.IsFallback && !required {
		fields["actions"] = "Choose a required default order."
	}
	return nil
}

var errPlanUnavailable = errors.New("the routing actions require a compatible active planner")

func (s *Service) checkAction(ctx context.Context, in Integration, media MediaType, a RouteAction, desc *IntegrationDescription) (*v1.ValidateDestinationResponse, error) {
	conn, err := resolvedConnection(in)
	if err != nil {
		return nil, err
	}
	resolver, ok := s.router.(FulfillmentResolver)
	if !ok {
		return nil, ErrIntegrationUnreachable
	}
	client, err := resolver.FulfillmentClient(ctx, *in.InstallationID, in.CapabilityID)
	if err != nil {
		return nil, ErrIntegrationUnreachable
	}
	overrides, err := structpb.NewStruct(a.Overrides)
	if err != nil {
		return nil, ErrInvalidInput
	}
	if policy, restricted := a.effectiveProfilePolicy(in, media); restricted && len(a.Overrides) != 0 {
		if err := desc.checkProfileSource(ctx, client, conn, in, media, a.VariantID, overrides, policy.Source); err != nil {
			return nil, err
		}
	}
	action, err := desc.destinationAction(in.ID, a.VariantID, overrides)
	if err != nil {
		return nil, err
	}
	action.Required = a.Required
	check, err := client.ValidateDestination(ctx, &v1.ValidateDestinationRequest{CapabilityId: in.CapabilityID, Connection: conn, MediaType: string(media), Action: action, Host: desc.host})
	if err != nil || check == nil {
		return nil, ErrIntegrationUnreachable
	}
	return check, nil
}
