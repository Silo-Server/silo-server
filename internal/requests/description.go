package requests

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
)

const newIntegrationID = "new"

// IntegrationDescription is the public part of a live connection probe. Do
// not return the plugin response directly, including its diagnostics or
// execution settings. Suggestions are for empty fields on a draft only.
type IntegrationDescription struct {
	// Keep the original offers for validation without exposing the raw
	// provider description, defaults or execution settings to API clients.
	descriptor         *v1.DescribeConnectionResponse
	host               *v1.FulfillmentHost
	ProfileCatalogs    []ProfileCatalog          `json:"profile_catalogs,omitempty"`
	RequesterFields    []IntegrationRouteControl `json:"requester_fields,omitempty"`
	ApproverFields     []IntegrationRouteControl `json:"approver_fields,omitempty"`
	DisplayName        string                    `json:"display_name"`
	MediaTypes         []string                  `json:"media_types"`
	SupportsSeasons    bool                      `json:"supports_seasons"`
	SupportsDelegation bool                      `json:"supports_delegation"`
	Variants           []IntegrationVariant      `json:"variants"`
	RouteFields        []string                  `json:"route_fields"`
	RouteControls      []IntegrationRouteControl `json:"route_controls,omitempty"`
	SuggestedConfig    map[string]any            `json:"suggested_config"`
}

// IntegrationRouteControl deliberately excludes defaults and execution config.
type IntegrationRouteControl struct {
	Key            string         `json:"key"`
	Role           string         `json:"role,omitempty"`
	Label          string         `json:"label"`
	Control        string         `json:"control"`
	DynamicOptions bool           `json:"dynamic_options,omitempty"`
	Options        []RouterOption `json:"options,omitempty"`
}

type IntegrationVariant struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Default     bool   `json:"default"`
	ResultRef   string `json:"result_ref,omitempty"`
	Requestable bool   `json:"requestable,omitempty"`
}

// DescribeIntegration probes either a new connection or edits to a saved
// one. A saved credential belongs to one installation, capability and URL.
func (s *Service) DescribeIntegration(ctx context.Context, viewer Viewer, in Integration, media MediaType) (*IntegrationDescription, error) {
	if !viewer.IsAdmin {
		return nil, ErrForbidden
	}
	in.APIKeyRef = strings.TrimSpace(in.APIKeyRef)
	if err := s.resolveDescriptionDraft(ctx, &in); err != nil {
		return nil, err
	}
	if in.InstallationID == nil || *in.InstallationID < 1 || in.CapabilityID == "" {
		return nil, ErrInvalidInput
	}
	features, err := s.routerFeatures(ctx, &fulfillContext{}, *in.InstallationID, in.CapabilityID)
	if err != nil {
		return nil, ErrIntegrationUnreachable
	}
	// Only the saved binding or the installed owner can name a result.
	// Reject a mismatched installation before sending a saved credential.
	if in.ID == "" || in.ID == newIntegrationID || in.PluginID == "" {
		in.PluginID = features.PluginID
	} else if features.PluginID != "" && in.PluginID != features.PluginID {
		return nil, ErrInvalidInput
	}
	resolver, ok := s.router.(FulfillmentResolver)
	if !ok || features.FulfillmentRevision != 1 {
		return nil, ErrInvalidInput
	}
	if in.APIKeyRef == "" && !features.APIKeyOptional {
		return nil, &ValidationError{FieldErrors: map[string]string{fieldKeyRef: integrationKeyMissing}}
	}
	if in.BaseURL == "" && !features.BaseURLOptional {
		return nil, &ValidationError{FieldErrors: map[string]string{fieldBaseURL: integrationAddressMessage}}
	}
	conn, err := resolvedConnection(in)
	if err != nil {
		return nil, ErrInvalidInput
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	client, err := resolver.FulfillmentClient(ctx, *in.InstallationID, in.CapabilityID)
	if err != nil {
		return nil, ErrIntegrationUnreachable
	}
	in.supportsResults = features.SupportsResults
	host := in.fulfillmentHost()
	d, err := client.DescribeConnection(ctx, &v1.DescribeConnectionRequest{CapabilityId: in.CapabilityID, Connection: conn, Probe: true, MediaType: string(media), Host: host})
	if err != nil || len(d.GetDiagnostics()) != 0 || fulfillment.ValidateDescriptionForHost(host, d) != nil {
		return nil, ErrIntegrationUnreachable
	}
	out := in.projectDescription(d, host)
	if len(out.MediaTypes) == 0 {
		return nil, ErrInvalidInput
	}
	out.loadProfileCatalogs(ctx, in, media, client, conn)
	if err := rejectCredentialEcho(in.APIKeyRef, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (in Integration) projectDescription(d *v1.DescribeConnectionResponse, host *v1.FulfillmentHost) *IntegrationDescription {
	out := &IntegrationDescription{DisplayName: d.DisplayName, SupportsSeasons: d.SupportsSeasons, SupportsDelegation: d.SupportsDelegation, RouteFields: []string{}, SuggestedConfig: d.GetSuggestedConfig().AsMap()}
	out.descriptor, out.host = d, host
	out.RequesterFields = in.policyFields(d, d.RequesterFields)
	out.ApproverFields = in.policyFields(d, d.ApproverFields)
	for _, kind := range d.MediaTypes {
		if MediaType(kind) == MediaTypeMovie || MediaType(kind) == MediaTypeSeries {
			out.MediaTypes = append(out.MediaTypes, kind)
		}
	}
	for _, v := range d.Variants {
		variant := IntegrationVariant{ID: v.Id, Label: v.Label, Default: v.IsDefault}
		if in.supportsResults {
			variant.Label = safeResultLabel(in, v)
			variant.ResultRef = resultRef(in, v.ResultId)
			variant.Requestable = v.Requestable && variant.ResultRef != "" && variant.Label != ""
		}
		out.Variants = append(out.Variants, variant)
	}
	for _, field := range d.RouteFields {
		out.RouteFields = append(out.RouteFields, field.Key)
		control := strings.TrimPrefix(field.Control.String(), "ADMIN_FORM_CONTROL_")
		switch control {
		case "NUMBER", "TEXT", "SELECT", "MULTI_SELECT", "SWITCH":
		default:
			continue
		}
		item := IntegrationRouteControl{Key: field.Key, Role: in.controlRole(d, field.Key), Label: field.Label, Control: control, DynamicOptions: field.DynamicOptions}
		for _, option := range field.Options {
			if option.GetValue() != "" {
				item.Options = append(item.Options, RouterOption{Value: option.Value, Label: option.Label})
			}
		}
		out.RouteControls = append(out.RouteControls, item)
	}
	return out
}

// Resolve saved fields only for the same installation and capability.
// A change of address always requires a fresh credential.
func (s *Service) resolveDescriptionDraft(ctx context.Context, in *Integration) error {
	if in.ID == "" || in.ID == newIntegrationID {
		return nil
	}
	saved, err := s.store.GetIntegration(ctx, in.ID)
	if err != nil {
		return err
	}
	if saved == nil {
		return ErrNotFound
	}
	if saved.InstallationID == nil || (in.InstallationID != nil && *in.InstallationID != *saved.InstallationID) || (in.CapabilityID != "" && in.CapabilityID != saved.CapabilityID) {
		return ErrInvalidInput
	}
	in.InstallationID = saved.InstallationID
	in.CapabilityID = saved.CapabilityID
	in.PluginID = saved.PluginID
	if in.BaseURL == "" && !in.BaseURLCleared {
		in.BaseURL = saved.BaseURL
	}
	if in.APIKeyRef == "" && sameIntegrationBaseURL(in.BaseURL, saved.BaseURL) {
		in.APIKeyRef = saved.APIKeyRef
	}
	if in.PluginConfig == nil {
		in.PluginConfig = saved.PluginConfig
	}
	return nil
}

func rejectCredentialEcho(credential string, out any) error {
	if credential != "" {
		// A misconfigured plugin might echo its credential in a label or default.
		data, err := json.Marshal(out)
		key, _ := json.Marshal(credential)
		if err != nil || bytes.Contains(data, key[1:len(key)-1]) {
			return ErrIntegrationUnreachable
		}
	}
	return nil
}

// Connection editing requires field definitions only. The dynamic values can
// depend on the title and selected route, so they are read by requestCatalog.
func (in Integration) policyFields(d *v1.DescribeConnectionResponse, fields []*v1.AdminFormField) []IntegrationRouteControl {
	out := make([]IntegrationRouteControl, 0, len(fields))
	for _, f := range fields {
		out = append(out, IntegrationRouteControl{Key: f.Key, Role: in.controlRole(d, f.Key), Label: f.Label, Control: "SELECT", DynamicOptions: true})
	}
	return out
}

func (in Integration) controlRole(d *v1.DescribeConnectionResponse, key string) string {
	switch role := in.fieldRole(d, key); role {
	case fulfillment.FieldRoleProfile, fulfillment.FieldRoleFolder:
		return role
	default:
		return ""
	}
}

func (s *Service) validateOptionPolicy(ctx context.Context, in Integration) error {
	if len(in.RequestOptions) == 0 && len(in.ProfilePolicies) == 0 {
		return nil
	}
	bad := optionError("request_options", "Select a supported request setting and who may change it.")
	if s.router == nil || in.InstallationID == nil {
		return bad
	}
	// Credentials have already been resolved by validateViaPlugin. A newly
	// assigned ID may not be present in the repository until the save commits.
	in.ID = newIntegrationID
	d, err := s.DescribeIntegration(ctx, Viewer{IsAdmin: true}, in, "")
	if err != nil {
		return err
	}
	for key, policy := range in.ProfilePolicies {
		if !d.acceptsProfilePolicy(key, policy) {
			return optionError("profile_policies", "Choose available profiles and a default on the selected server.")
		}
	}
	for key, owner := range in.RequestOptions {
		has := func(f IntegrationRouteControl) bool { return f.Key == key }
		requester := slices.ContainsFunc(d.RequesterFields, has)
		approver := slices.ContainsFunc(d.ApproverFields, has)
		switch owner {
		case choiceRequester:
			if !requester {
				return bad
			}
		case choiceApprover:
			if !approver {
				return bad
			}
		case choiceBoth:
			if !requester || !approver {
				return bad
			}
		default:
			return bad
		}
	}
	return nil
}
