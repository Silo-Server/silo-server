package requests

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"time"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
)

// IntegrationDescription is the public part of a live connection probe. Do
// not return the plugin response directly, including its diagnostics or
// execution settings. Suggestions are for empty fields on a draft only.
type IntegrationDescription struct {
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
	Label          string         `json:"label"`
	Control        string         `json:"control"`
	DynamicOptions bool           `json:"dynamic_options,omitempty"`
	Options        []RouterOption `json:"options,omitempty"`
}

type IntegrationVariant struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Default bool   `json:"default"`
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
	resolver, ok := s.router.(FulfillmentResolver)
	if !ok || features.FulfillmentRevision != 1 {
		return nil, ErrInvalidInput
	}
	if in.APIKeyRef == "" && !features.APIKeyOptional {
		return nil, &ValidationError{FieldErrors: map[string]string{fieldAPIKey: integrationKeyMissing}}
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
	d, err := client.DescribeConnection(ctx, &v1.DescribeConnectionRequest{CapabilityId: in.CapabilityID, Connection: conn, Probe: true, MediaType: string(media)})
	if err != nil || len(d.GetDiagnostics()) != 0 || fulfillment.ValidateDescription(d) != nil {
		return nil, ErrIntegrationUnreachable
	}
	out := &IntegrationDescription{DisplayName: d.DisplayName, SupportsSeasons: d.SupportsSeasons, SupportsDelegation: d.SupportsDelegation, RouteFields: []string{}, SuggestedConfig: d.GetSuggestedConfig().AsMap()}
	for _, kind := range d.MediaTypes {
		if MediaType(kind) == MediaTypeMovie || MediaType(kind) == MediaTypeSeries {
			out.MediaTypes = append(out.MediaTypes, kind)
		}
	}
	if len(out.MediaTypes) == 0 {
		return nil, ErrInvalidInput
	}
	for _, v := range d.Variants {
		out.Variants = append(out.Variants, IntegrationVariant{ID: v.Id, Label: v.Label, Default: v.IsDefault})
	}
	for _, field := range d.RouteFields {
		out.RouteFields = append(out.RouteFields, field.Key)
		control := strings.TrimPrefix(field.Control.String(), "ADMIN_FORM_CONTROL_")
		switch control {
		case "NUMBER", "TEXT", "SELECT", "MULTI_SELECT", "SWITCH":
		default:
			continue
		}
		item := IntegrationRouteControl{Key: field.Key, Label: field.Label, Control: control, DynamicOptions: field.DynamicOptions}
		for _, option := range field.Options {
			if option.GetValue() != "" {
				item.Options = append(item.Options, RouterOption{Value: option.Value, Label: option.Label})
			}
		}
		out.RouteControls = append(out.RouteControls, item)
	}
	if err := rejectCredentialEcho(in.APIKeyRef, out); err != nil {
		return nil, err
	}
	return out, nil
}

// Resolve saved fields only for the same installation and capability.
// A change of address always requires a fresh credential.
func (s *Service) resolveDescriptionDraft(ctx context.Context, in *Integration) error {
	if in.ID == "" || in.ID == "new" {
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
