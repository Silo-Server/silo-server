package requests

import (
	"context"
	"fmt"
	"slices"
	"strings"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"google.golang.org/protobuf/types/known/structpb"
)

// Profile IDs are local to a provider's downstream server. Source binds
// the list to that server independently of its changing list of profiles.
type ProfilePolicy struct {
	Allowed []string `json:"allowed"`
	Default string   `json:"default"`
	Source  string   `json:"source"`
}

func profilePolicyKey(media MediaType, variant string) string {
	return string(media) + ":" + variant
}

func (p ProfilePolicy) subsetOf(server ProfilePolicy) bool {
	if p.Source != server.Source {
		return false
	}
	for _, id := range p.Allowed {
		if !slices.Contains(server.Allowed, id) {
			return false
		}
	}
	return true
}

func profileSource(in Integration, revision string) string {
	return optionID(in.CapabilityID, in.InstallationID, strings.TrimRight(in.BaseURL, "/"), revision)
}

// The policy source travels through clients as an opaque binding. Include
// the declared field in that binding so a route transaction can identify
// overrides under the row lock without another provider call.
func profileFieldSource(in Integration, d *v1.DescribeConnectionResponse, key string) string {
	source := profileSource(in, d.Revision)
	if !legacyProfileField(in, key) && (in.supportsResults || d.FieldRoles[key] != "") {
		return source + ":" + optionID(key)
	}
	return source
}

func (p ProfilePolicy) appliesTo(key string) bool {
	if _, field, declared := strings.Cut(p.Source, ":"); declared {
		return field == optionID(key)
	}
	return legacyFieldRole(key) == fulfillment.FieldRoleProfile
}

// There is one profile policy per destination. A provider may offer the
// same field to both roles, or reserve it for the approver.
func (in Integration) profileField(d *v1.DescribeConnectionResponse) *v1.AdminFormField {
	var profile *v1.AdminFormField
	for _, fields := range [][]*v1.AdminFormField{d.RequesterFields, d.ApproverFields} {
		for _, f := range fields {
			if in.fieldRole(d, f.Key) != fulfillment.FieldRoleProfile {
				continue
			}
			if profile == nil {
				profile = f
			} else if profile.Key != f.Key {
				return nil
			}
		}
	}
	return profile
}

func (in Integration) hasOptions(media MediaType) bool {
	return len(in.RequestOptions) > 0 || in.restrictedProfiles(media)
}

func (in Integration) restrictedProfiles(media MediaType) bool {
	for key := range in.ProfilePolicies {
		if strings.HasPrefix(key, string(media)+":") {
			return true
		}
	}
	return false
}

func (c *optionCatalog) restrictProfiles(in Integration, media MediaType, a *v1.FulfillmentAction, rule *ProfilePolicy, d *v1.DescribeConnectionResponse) error {
	server, restricted := in.ProfilePolicies[profilePolicyKey(media, a.VariantId)]
	if !restricted && rule == nil {
		return nil
	}
	profile := in.profileField(d)
	if profile == nil {
		return errStaleOptions
	}
	key := profile.Key
	source := profileFieldSource(in, d, key)
	if restricted && server.Source != source || rule != nil && rule.Source != source {
		return errStaleOptions
	}
	fallback := server.Default
	if rule != nil {
		fallback = rule.Default
	}
	if value, ok := a.Overrides.AsMap()[key]; ok {
		fallback = fmt.Sprint(value)
	}
	for _, fields := range [][]*v1.AdminFormField{d.RequesterFields, d.ApproverFields} {
		for _, field := range fields {
			if field.Key != key {
				continue
			}
			field.Options = slices.DeleteFunc(field.Options, func(v *v1.AdminFormOption) bool {
				return restricted && !slices.Contains(server.Allowed, v.Value) || rule != nil && !slices.Contains(rule.Allowed, v.Value)
			})
			if !slices.ContainsFunc(field.Options, func(v *v1.AdminFormOption) bool { return v.Value == fallback }) {
				return errNoCompatibleProfile
			}
			field.DefaultValue = structpb.NewStringValue(fallback)
		}
	}
	if c.defaults == nil {
		c.defaults = map[string]actionSettings{}
	}
	c.defaults[a.Id] = actionSettings{revision: d.Revision, values: map[string]any{key: fallback}}
	return nil
}

type ProfileCatalog struct {
	MediaType string         `json:"media_type"`
	VariantID string         `json:"variant_id"`
	Source    string         `json:"source"`
	Default   string         `json:"default,omitempty"`
	Profiles  []RouterOption `json:"profiles"`
}

func (d *IntegrationDescription) destinationAction(connection, variant string, overrides *structpb.Struct) (*v1.FulfillmentAction, error) {
	a := &v1.FulfillmentAction{Id: variant, ConnectionId: connection, VariantId: variant, Overrides: overrides}
	if d.host != nil {
		i := slices.IndexFunc(d.descriptor.Variants, func(v *v1.FulfillmentVariant) bool { return v.Id == variant })
		if i < 0 || fulfillment.BindAction(a, d.descriptor.Variants[i]) != nil {
			return nil, errStaleOptions
		}
		a.DescriptionRevision = d.descriptor.Revision
	}
	return a, nil
}

func (d *IntegrationDescription) describeProfileAction(ctx context.Context, client v1.RequestFulfillmentClient, conn *v1.RouterConnection, capability, media, variant string, overrides *structpb.Struct) (*v1.DescribeConnectionResponse, error) {
	plan := &v1.PlanRequest{CapabilityId: capability, Connections: []*v1.RouterConnection{conn}, Request: &v1.RequestDescriptor{MediaType: media}, Host: d.host}
	action, err := d.destinationAction(conn.Id, variant, overrides)
	if err != nil {
		return nil, err
	}
	return describeOptionFields(ctx, client, plan, action, d.descriptor.GetFieldRoles())
}

// Only the admin receives raw IDs. Fetch the choices for each configured
// destination, since the connection-level descriptor only declares fields.
func (d *IntegrationDescription) loadProfileCatalogs(ctx context.Context, in Integration, media MediaType, client v1.RequestFulfillmentClient, conn *v1.RouterConnection) {
	if in.profileField(d.descriptor) == nil {
		return
	}
	for _, kind := range d.MediaTypes {
		if media != "" && string(media) != kind {
			continue
		}
		for _, variant := range d.Variants {
			desc, err := d.describeProfileAction(ctx, client, conn, in.CapabilityID, kind, variant.ID, nil)
			if err != nil {
				// A missing destination may be what the admin is fixing.
				continue
			}
			f := in.profileField(desc)
			if f == nil {
				continue
			}
			catalog := ProfileCatalog{MediaType: kind, VariantID: variant.ID, Source: profileFieldSource(in, desc, f.Key), Default: f.DefaultValue.GetStringValue(), Profiles: []RouterOption{}}
			for _, v := range f.Options {
				catalog.Profiles = append(catalog.Profiles, RouterOption{Value: v.Value, Label: v.Label})
			}
			d.ProfileCatalogs = append(d.ProfileCatalogs, catalog)
		}
	}
}

func (d *IntegrationDescription) acceptsProfilePolicy(key string, policy ProfilePolicy) bool {
	if len(policy.Allowed) == 0 || len(policy.Allowed) > 512 || !slices.Contains(policy.Allowed, policy.Default) {
		return false
	}
	for _, catalog := range d.ProfileCatalogs {
		if profilePolicyKey(MediaType(catalog.MediaType), catalog.VariantID) != key || catalog.Source != policy.Source {
			continue
		}
		available := map[string]bool{}
		for _, profile := range catalog.Profiles {
			available[profile.Value] = true
		}
		for _, value := range policy.Allowed {
			if !available[value] {
				return false
			}
			delete(available, value)
		}
		return true
	}
	return false
}

// Both editors and the transaction that serializes their writes enforce the
// subset. A server edit cannot strand an existing rule on a forbidden default.
func (a RouteAction) profilesFit(in Integration, media MediaType) bool {
	server, restricted := in.ProfilePolicies[profilePolicyKey(media, a.VariantID)]
	policy := a.ProfilePolicy
	if policy == nil && !restricted {
		return true
	}
	if policy == nil {
		policy = &server
	} else if restricted && !policy.subsetOf(server) {
		return false
	}
	for key, value := range a.Overrides {
		if policy.appliesTo(key) && !slices.Contains(policy.Allowed, fmt.Sprint(value)) {
			return false
		}
	}
	return true
}

// Legacy destinations can override the same downstream server as actions.
func (r Route) profileActions() []RouteAction {
	if len(r.Actions) > 0 {
		return r.Actions
	}
	return []RouteAction{
		{VariantID: legacyStandardSlot, IntegrationID: r.HD.IntegrationID, Overrides: r.HD.Overrides},
		{VariantID: versionUHD, IntegrationID: r.UHD.IntegrationID, Overrides: r.UHD.Overrides},
	}
}

func (s *Service) checkLegacyProfileSources(ctx context.Context, r Route, integrations []Integration) error {
	for _, a := range r.profileActions() {
		if len(a.Overrides) == 0 {
			continue
		}
		index := slices.IndexFunc(integrations, func(in Integration) bool { return in.ID == a.IntegrationID })
		if index < 0 {
			return ErrInvalidInput
		}
		if err := s.checkProfileSource(ctx, integrations[index], r.MediaType, a); err != nil {
			return err
		}
	}
	return nil
}

func (r Route) profilesFit(in Integration) bool {
	for _, a := range r.profileActions() {
		if a.IntegrationID == in.ID && !a.profilesFit(in, r.MediaType) {
			return false
		}
	}
	return true
}

func (r *Route) resolveProfilePolicies(previous *Route) {
	for i := range r.Actions {
		a := &r.Actions[i]
		if a.ProfilePolicy != nil {
			if a.ProfilePolicy.Source == "" && a.ProfilePolicy.Default == "" && a.ProfilePolicy.Allowed == nil {
				a.ProfilePolicy = nil
			}
			continue
		}
		if previous == nil {
			continue
		}
		for _, prior := range previous.Actions {
			if prior.Slot == a.Slot && prior.IntegrationID == a.IntegrationID && prior.VariantID == a.VariantID {
				a.ProfilePolicy = prior.ProfilePolicy
				break
			}
		}
	}
}

func (a RouteAction) effectiveProfilePolicy(in Integration, media MediaType) (ProfilePolicy, bool) {
	if a.ProfilePolicy != nil {
		return *a.ProfilePolicy, true
	}
	policy, restricted := in.ProfilePolicies[profilePolicyKey(media, a.VariantID)]
	return policy, restricted
}

// A route can replace the downstream server. Membership on the connection's
// default destination is not proof that the same IDs belong to the override.
func (s *Service) checkProfileSource(ctx context.Context, in Integration, media MediaType, a RouteAction) error {
	policy, restricted := a.effectiveProfilePolicy(in, media)
	if !restricted {
		return nil
	}
	conn, err := resolvedConnection(in)
	if err != nil {
		return err
	}
	resolver, ok := s.router.(FulfillmentResolver)
	if !ok || in.InstallationID == nil {
		return ErrIntegrationUnreachable
	}
	features, err := s.routerFeatures(ctx, &fulfillContext{}, *in.InstallationID, in.CapabilityID)
	if err != nil || features.FulfillmentRevision != 1 {
		return ErrIntegrationUnreachable
	}
	// The editor sends only the installation and capability. Use the
	// installed owner for field roles, checking any saved binding first.
	if in.PluginID == "" {
		in.PluginID = features.PluginID
	} else if features.PluginID != "" && in.PluginID != features.PluginID {
		return ErrInvalidInput
	}
	client, err := resolver.FulfillmentClient(ctx, *in.InstallationID, in.CapabilityID)
	if err != nil {
		return ErrIntegrationUnreachable
	}
	overrides, err := structpb.NewStruct(a.Overrides)
	if err != nil {
		return ErrInvalidInput
	}
	in.supportsResults = features.SupportsResults
	desc := &IntegrationDescription{host: in.fulfillmentHost()}
	if desc.host != nil {
		desc.descriptor, err = client.DescribeConnection(ctx, &v1.DescribeConnectionRequest{
			CapabilityId: in.CapabilityID, Connection: conn, MediaType: string(media), Host: desc.host,
		})
		if err != nil || len(desc.descriptor.GetDiagnostics()) > 0 || fulfillment.ValidateDescriptionForHost(desc.host, desc.descriptor) != nil {
			return ErrIntegrationUnreachable
		}
	}
	return desc.checkProfileSource(ctx, client, conn, in, media, a.VariantID, overrides, policy.Source)
}

func (desc *IntegrationDescription) checkProfileSource(ctx context.Context, client v1.RequestFulfillmentClient, conn *v1.RouterConnection, in Integration, media MediaType, variant string, overrides *structpb.Struct, source string) error {
	in.supportsResults = desc.host != nil
	d, err := desc.describeProfileAction(ctx, client, conn, in.CapabilityID, string(media), variant, overrides)
	if err != nil {
		return err
	}
	f := in.profileField(d)
	if f == nil || source != profileFieldSource(in, d, f.Key) {
		return optionError("profile_policies", "Select the downstream server in the server settings before restricting profiles.")
	}
	return nil
}

// The legacy adapter cannot express profile lists. Keep an approved
// automatic request on hold rather than silently reverting to its defaults.
func (fc *fulfillContext) restrictedProfiles(media MediaType) bool {
	for _, r := range fc.routesFor(media) {
		if r.Enabled && slices.ContainsFunc(r.Actions, func(a RouteAction) bool { return a.ProfilePolicy != nil }) {
			return true
		}
	}
	return slices.ContainsFunc(fc.integrations, func(i Integration) bool { return i.restrictedProfiles(media) && eligibleRouterConnection(i, media) })
}

func (s *Service) checkProfileActivation(ctx context.Context, next map[string]ProfilePolicy, stored *Integration) error {
	if len(next) == 0 {
		return nil
	}
	store, err := s.routingModeStore()
	if err != nil {
		return err
	}
	cfg, err := store.GetRoutingSettings(ctx)
	if err != nil {
		return err
	}
	var previous map[string]ProfilePolicy
	if stored != nil {
		previous = stored.ProfilePolicies
	}
	return cfg.validateProfileActivation(next, previous)
}

// A paused installation may retain or clear a restriction. Adding one
// would silently hold work that the legacy routing path can still handle.
func (cfg RoutingSettings) validateProfileActivation(next, previous map[string]ProfilePolicy) error {
	for key, policy := range next {
		kind, _, _ := strings.Cut(key, ":")
		if cfg.plansActive(MediaType(kind)) {
			continue
		}
		prior, exists := previous[key]
		if !exists || prior.Default != policy.Default || prior.Source != policy.Source || !slices.Equal(prior.Allowed, policy.Allowed) {
			return optionError("profile_policies", "Enable request plans for this media type before changing available quality profiles.")
		}
	}
	return nil
}

// Legacy rules name the servers they actually use. A restriction elsewhere
// must not stop those requests. Without rules the plugin chooses a server,
// and with action rules only the planner can validate the order.
func (s *Service) waitForProfilePlanning(ctx context.Context, req Request, fc *fulfillContext) bool {
	if !fc.restrictedProfiles(req.MediaType) {
		return false
	}
	routes := fc.routesFor(req.MediaType)
	if len(routes) == 0 || hasActions(routes) {
		return true
	}
	if !req.RoutingFacts.Captured() && routesUseConditions(routes, req.MediaType) {
		// Before facts have been captured any enabled destination could match.
		for _, r := range routes {
			if r.Enabled && (fc.restrictedDestination(req.MediaType, r.HD.IntegrationID) || fc.restrictedDestination(req.MediaType, r.UHD.IntegrationID)) {
				return true
			}
		}
		return false
	}
	qualities, _ := s.allowedQualities(ctx, req, fc.settings)
	return fc.restrictedDecisions(req.MediaType, decideRoutes(routes, req, qualities))
}

func (fc *fulfillContext) restrictedDestination(media MediaType, id string) bool {
	in := integrationByID(fc, id)
	return in != nil && eligibleRouterConnection(*in, media) && in.restrictedProfiles(media)
}

func (fc *fulfillContext) restrictedDecisions(media MediaType, decisions map[Quality]RouteDecision) bool {
	for _, d := range decisions {
		if !d.Skip && fc.restrictedDestination(media, d.IntegrationID) {
			return true
		}
	}
	return false
}
