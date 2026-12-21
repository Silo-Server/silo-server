package apiv2

import (
	"context"
	"strconv"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

type adminRequestDescriber interface {
	DescribeIntegration(context.Context, mediarequests.Viewer, mediarequests.Integration, mediarequests.MediaType) (*mediarequests.IntegrationDescription, error)
}

type RequestProfileCatalog struct {
	MediaType string            `json:"media_type"`
	VariantID string            `json:"variant_id"`
	Source    string            `json:"source"`
	Default   string            `json:"default,omitempty"`
	Profiles  []AdminFormOption `json:"profiles"`
}

type IntegrationDescription struct {
	ProfileCatalogs    []RequestProfileCatalog   `json:"profile_catalogs,omitempty" doc:"Quality profiles available on each downstream destination."`
	RequesterFields    []IntegrationRouteControl `json:"requester_fields,omitempty" doc:"Settings the administrator may let requesters change."`
	ApproverFields     []IntegrationRouteControl `json:"approver_fields,omitempty" doc:"Settings the administrator may let approvers change."`
	DisplayName        string                    `json:"display_name"`
	MediaTypes         []string                  `json:"media_types"`
	SupportsSeasons    bool                      `json:"supports_seasons"`
	SupportsDelegation bool                      `json:"supports_delegation"`
	Variants           []IntegrationVariant      `json:"variants"`
	RouteFields        []string                  `json:"route_fields"`
	RouteControls      []IntegrationRouteControl `json:"route_controls,omitempty"`
	SuggestedConfig    map[string]any            `json:"suggested_config"`
}

type IntegrationRouteControl struct {
	Key            string            `json:"key"`
	Role           string            `json:"role,omitempty" enum:"profile,folder" doc:"Identifies the profile selector or a private folder setting."`
	Label          string            `json:"label"`
	Control        string            `json:"control"`
	DynamicOptions bool              `json:"dynamic_options,omitempty"`
	Options        []AdminFormOption `json:"options,omitempty"`
}

type IntegrationVariant struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Default     bool   `json:"default"`
	ResultRef   string `json:"result_ref,omitempty" doc:"Opaque key for this variant's result in version_policy.results."`
	Requestable bool   `json:"requestable,omitempty" doc:"The provider permits independent selection of this result, subject to policy."`
}

type AdminRequestDescriptionInput struct {
	AdminRequestOptionsInput
	MediaType string `query:"media_type" enum:"movie,series" doc:"Limit route settings to the selected media type. Omit for connection setup."`
}

type AdminRequestDescriptionOutput struct {
	Body IntegrationDescription
}

func (reg *Registry) describeAdminRequestIntegration(ctx context.Context, in *AdminRequestDescriptionInput) (*AdminRequestDescriptionOutput, error) {
	svc, ok := reg.deps.AdminRequests.(adminRequestDescriber)
	if !ok {
		return nil, unavailable("request integration descriptions")
	}
	draft, p := in.integrationDraft()
	if p != nil {
		return nil, p
	}
	description, err := svc.DescribeIntegration(ctx, adminRequestViewer(ctx), draft, mediarequests.MediaType(in.MediaType))
	if err != nil {
		return nil, requestProblem(err)
	}
	out := IntegrationDescription{
		DisplayName: description.DisplayName, MediaTypes: description.MediaTypes,
		SupportsSeasons: description.SupportsSeasons, SupportsDelegation: description.SupportsDelegation,
		RouteFields: description.RouteFields, SuggestedConfig: description.SuggestedConfig,
	}
	for _, v := range description.Variants {
		out.Variants = append(out.Variants, IntegrationVariant(v))
	}
	for _, c := range description.ProfileCatalogs {
		catalog := RequestProfileCatalog{MediaType: c.MediaType, VariantID: c.VariantID, Source: c.Source, Default: c.Default, Profiles: []AdminFormOption{}}
		for _, p := range c.Profiles {
			catalog.Profiles = append(catalog.Profiles, AdminFormOption{Value: p.Value, Label: p.Label})
		}
		out.ProfileCatalogs = append(out.ProfileCatalogs, catalog)
	}
	out.RouteControls = routeControlsOf(description.RouteControls)
	out.RequesterFields = routeControlsOf(description.RequesterFields)
	out.ApproverFields = routeControlsOf(description.ApproverFields)
	return &AdminRequestDescriptionOutput{Body: out}, nil
}

func routeControlsOf(fields []mediarequests.IntegrationRouteControl) []IntegrationRouteControl {
	var out []IntegrationRouteControl
	for _, field := range fields {
		item := IntegrationRouteControl{Key: field.Key, Role: field.Role, Label: field.Label, Control: field.Control, DynamicOptions: field.DynamicOptions}
		for _, option := range field.Options {
			item.Options = append(item.Options, AdminFormOption{Value: option.Value, Label: option.Label})
		}
		out = append(out, item)
	}
	return out
}

// A draft uses "new" for a fresh connection, or the integration ID when
// probing edits. Omitting credentials keeps them bound to the saved endpoint.
func (in *AdminRequestOptionsInput) integrationDraft() (mediarequests.Integration, *Problem) {
	b := in.Body
	var install *int
	if b.InstallationID != nil {
		id, e := strconv.Atoi(string(*b.InstallationID))
		if e != nil || id <= 0 {
			return mediarequests.Integration{}, NewProblem(TypeValidationFailed, "Invalid installation ID.")
		}
		install = &id
	}
	// An omitted base_url tests the saved address; a blank one tests none,
	// for a router that needs none.
	var baseURL string
	var p *Problem
	if b.BaseURL != nil {
		if baseURL, p = adminRequestBaseURL(*b.BaseURL); p != nil {
			return mediarequests.Integration{}, p
		}
	}
	cleared := b.BaseURL != nil && baseURL == ""
	return mediarequests.Integration{ID: string(in.ID), Name: b.Name, CapabilityID: b.CapabilityID, InstallationID: install, BaseURL: baseURL, BaseURLCleared: cleared, TestConnection: true, APIKeyRef: b.APIKey, PluginConfig: b.PluginConfig}, nil
}
