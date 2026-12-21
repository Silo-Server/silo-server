package requests

import (
	"context"
	"errors"
	"testing"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/grpc"
)

type describingRouter struct {
	*fakeRouterProvider
	v1.RequestFulfillmentClient
}

func TestResultDescriptionUsesSavedOwner(t *testing.T) {
	svc, st, p := optionFixture()
	p.variants[0].ResultId, p.variants[0].Requestable = "original", true
	provider := &roleRouter{optionPlanner: p}
	svc.SetRouterProvider(resultProvider{groupingProvider{orderProvider{&fakeRouterProvider{}, p.samplePlanner}, provider}})
	in := &st.integrations[0]
	in.PluginID = "example.desk"
	// A saved connection preview sends only the row ID. Its policy key must
	// match the result reference used when this connection handles a request.
	d, err := svc.DescribeIntegration(t.Context(), routeAdmin, Integration{ID: in.ID}, MediaTypeMovie)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Variants) != 1 || d.Variants[0].ResultRef != resultRef(*in, "original") || !d.Variants[0].Requestable {
		t.Fatalf("wrong result reference for a saved connection: %+v", d.Variants)
	}
	if len(d.RequesterFields) < 2 || d.RequesterFields[1].Role != "folder" || len(d.RouteControls) != 1 || d.RouteControls[0].Role != "profile" {
		t.Fatalf("missing field roles: %+v %+v", d.RequesterFields, d.RouteControls)
	}
}

func (p describingRouter) RouterFeatures(context.Context, int, string) (RouterFeatures, error) {
	return RouterFeatures{FulfillmentRevision: 1}, nil
}

func (p describingRouter) FulfillmentClient(context.Context, int, string) (v1.RequestFulfillmentClient, error) {
	return p, nil
}

func (p describingRouter) DescribeConnection(_ context.Context, r *v1.DescribeConnectionRequest, _ ...grpc.CallOption) (*v1.DescribeConnectionResponse, error) {
	if r.GetConnection().GetApiKey() != "key-desk" {
		return nil, errors.New("upstream private body")
	}
	label := "Manual"
	if r.MediaType != "" {
		label += " " + r.MediaType
	}
	if r.GetConnection().GetConfig().GetFields()["echo"].GetBoolValue() {
		label = r.GetConnection().GetApiKey()
	}
	fields := []*v1.AdminFormField{
		{Key: "profile_id", Label: "Quality profile", Control: v1.AdminFormControl_ADMIN_FORM_CONTROL_NUMBER},
		{Key: "root_folder", Label: "Root folder", Control: v1.AdminFormControl_ADMIN_FORM_CONTROL_TEXT},
		{Key: "radarr_server_id", Label: "Radarr server", Control: v1.AdminFormControl_ADMIN_FORM_CONTROL_SELECT, DynamicOptions: true, Options: []*v1.AdminFormOption{{Value: "0", Label: "Movies"}}},
	}
	if r.Connection.Config.GetFields()["option_echo"].GetBoolValue() {
		fields[2].Options[0].Label = r.Connection.ApiKey
	}
	if r.Connection.Config.GetFields()["private"].GetBoolValue() {
		fields[0].Secret = true
	}
	return &v1.DescribeConnectionResponse{RouteFields: fields, DisplayName: "Desk", MediaTypes: []string{"movie"}, Variants: []*v1.FulfillmentVariant{{Id: "ticket", Label: label, IsDefault: true}}}, nil
}

func TestDescribeIntegrationCredentials(t *testing.T) {
	store := newFakeStore()
	store.integrations = []Integration{routerInst("desk")}
	svc := newTestService(store)
	svc.SetRouterProvider(describingRouter{fakeRouterProvider: &fakeRouterProvider{}})
	admin := Viewer{IsAdmin: true}
	ctx := t.Context()
	if _, err := svc.DescribeIntegration(ctx, Viewer{}, Integration{ID: "desk"}, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-admin: %v", err)
	}
	desc, err := svc.DescribeIntegration(ctx, admin, Integration{ID: "desk"}, "")
	if err != nil || len(desc.Variants) != 1 || desc.Variants[0].Label != "Manual" {
		t.Fatalf("saved connection: %v, %v", desc, err)
	}
	for _, media := range []MediaType{MediaTypeMovie, MediaTypeSeries} {
		scoped, err := svc.DescribeIntegration(ctx, admin, Integration{ID: "desk"}, media)
		if err != nil || scoped.Variants[0].Label != "Manual "+string(media) {
			t.Fatalf("wrong scope for %s: %v, %v", media, scoped, err)
		}
	}
	fields := desc.RouteControls
	if len(fields) != 3 || fields[0].Control != "NUMBER" || fields[1].Control != "TEXT" || len(fields[2].Options) != 1 || fields[2].Options[0].Value != "0" {
		t.Fatalf("route controls lost: %+v", fields)
	}
	for _, in := range []Integration{
		{ID: "desk", PluginConfig: map[string]any{"option_echo": true}},
		{ID: "desk", PluginConfig: map[string]any{"private": true}},
		{ID: "desk", BaseURL: "https://another.example.test"},
		{ID: "desk", CapabilityID: "other"},
		{ID: "desk", InstallationID: new(7)},
		{ID: "desk", BaseURLCleared: true},
		{ID: "desk", PluginConfig: map[string]any{"echo": true}},
	} {
		if _, err := svc.DescribeIntegration(ctx, admin, in, ""); err == nil {
			t.Fatalf("reused or exposed key for draft %+v", in)
		}
	}
}
