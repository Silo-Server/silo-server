package requests

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/structpb"
)

type optionPlanner struct {
	alternateSource   bool
	offlineConnection string
	wholeSeriesOnly   string
	noProfilesFor     string
	offline           bool
	noAdmin           bool
	jobs              map[string]string
	samplePlanner
	version  string
	required bool
}

func (p *optionPlanner) DescribeConnection(ctx context.Context, in *v1.DescribeConnectionRequest, opts ...grpc.CallOption) (*v1.DescribeConnectionResponse, error) {
	d, _ := p.samplePlanner.DescribeConnection(ctx, in, opts...)
	d.SupportsSeasons = p.wholeSeriesOnly == "" || in.Connection.GetId() != p.wholeSeriesOnly
	if (in.Action != nil && p.offline) || (p.offlineConnection != "" && in.Connection.GetId() == p.offlineConnection) {
		return nil, context.DeadlineExceeded
	}
	profile := &v1.AdminFormField{Key: "profile_id", Label: "Quality profile", Control: v1.AdminFormControl_ADMIN_FORM_CONTROL_SELECT, Options: []*v1.AdminFormOption{{Value: "7", Label: "Balanced"}, {Value: "9", Label: "Small"}}, DefaultValue: structpb.NewStringValue("7")}
	folder := &v1.AdminFormField{Key: "root_folder", Label: "Library folder", Control: v1.AdminFormControl_ADMIN_FORM_CONTROL_SELECT, Options: []*v1.AdminFormOption{{Value: "/private/films", Label: "/private/films"}, {Value: "/private/archive", Label: "/private/archive"}}, DefaultValue: structpb.NewStringValue("/private/films")}
	if p.required {
		folder.DefaultValue = nil
		folder.Required = true
	}
	if p.noProfilesFor != "" && in.GetAction().GetVariantId() == p.noProfilesFor {
		profile.Required = true
		profile.Options = nil
		profile.DefaultValue = nil
	}
	d.RequesterFields = []*v1.AdminFormField{profile, folder}
	d.ApproverFields = []*v1.AdminFormField{profile, folder}
	if p.noAdmin {
		d.ApproverFields = nil
	}
	d.Revision = p.version
	if p.alternateSource {
		d.RouteFields = []*v1.AdminFormField{{Key: "backend", Label: "Backend", Control: v1.AdminFormControl_ADMIN_FORM_CONTROL_TEXT}}
		if in.GetAction().GetOverrides().AsMap()["backend"] == "other" {
			d.Revision = "other"
		}
	}
	return d, nil
}

type optionProvider struct {
	groupingProvider
	pluginID string
}

func (p optionProvider) RouterFeatures(context.Context, int, string) (RouterFeatures, error) {
	return RouterFeatures{PluginID: p.pluginID, FulfillmentRevision: 1}, nil
}

func optionFixture() (*Service, *fakeStore, *optionPlanner) {
	return optionFixtureFor("silo.requests.arr")
}

func optionFixtureFor(pluginID string) (*Service, *fakeStore, *optionPlanner) {
	st := newFakeStore()
	for _, id := range []string{"private-west", "private-east"} {
		in := routerInst(id)
		in.PluginID = pluginID
		in.RequestOptions = map[string]string{"profile_id": "both", "root_folder": "requester"}
		st.integrations = append(st.integrations, in)
	}
	st.routes = []Route{{ID: "r", IsFallback: true, MediaType: MediaTypeMovie, Enabled: true, Actions: []RouteAction{{Slot: "original", IntegrationID: "private-west", VariantID: "regular", Required: true}, {Slot: "dub", IntegrationID: "private-east", VariantID: "regular", Required: true}}}}
	s := newTestService(st)
	s.store = &previewActivationStore{fakeStore: st, settings: RoutingSettings{Mode: RoutingAdvanced, PlanMovies: true}}
	p := &optionPlanner{samplePlanner: samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "regular", Label: "Regular", IsDefault: true}}}, version: "1"}
	s.SetRouterProvider(optionProvider{groupingProvider{orderProvider{&fakeRouterProvider{}, p.samplePlanner}, p}, pluginID})
	return s, st, p
}

func TestScopedRequesterOffer(t *testing.T) {
	s, st, _ := optionFixture()
	ctx := t.Context()
	viewer := Viewer{UserID: 1, ProfileID: "profile"}
	if !s.RequestOptionsSupported(ctx) {
		t.Fatal("active options not advertised")
	}
	offer, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550)
	if err != nil || len(offer.Options) != 4 || offer.Token == "" {
		t.Fatalf("movie options: %+v %v", offer, err)
	}
	raw, _ := json.Marshal(offer)
	if strings.Contains(string(raw), "private") || strings.Contains(string(raw), `"7"`) {
		t.Fatalf("private upstream identity leaked: %s", raw)
	}
	a, b := offer.Options[0], offer.Options[2]
	if a.Key == b.Key || a.Destination == b.Destination || a.Default == "" || a.Default == b.Default {
		t.Fatalf("overlapping choices: %+v", offer)
	}
	viewer.ProfileID = "other"
	other, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550)
	if err != nil || offer.Token == other.Token {
		t.Fatalf("wrong viewer binding: %v", err)
	}
	for i := range st.integrations {
		st.integrations[i].RequestOptions = nil
	}
	if s.RequestOptionsSupported(ctx) {
		t.Fatal("locked fields advertised")
	}
	locked, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550)
	if err != nil || len(locked.Options) > 0 {
		t.Fatalf("locked fields offered: %+v %v", locked, err)
	}
}

func TestApprovalBindsChosenSettings(t *testing.T) {
	s, st, p := optionFixture()
	ctx := t.Context()
	viewer := Viewer{UserID: 1, ProfileID: "profile"}
	admin := Viewer{UserID: 2, ProfileID: "staff", IsAdmin: true}
	offer, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550)
	if err != nil || len(offer.Options) != 4 {
		t.Fatalf("offer: %v %v", offer, err)
	}
	input := fightClubInput
	first, folder, other := offer.Options[0], offer.Options[1], offer.Options[2]
	input.OptionsOffer = offer.Token
	input.Options = map[string]string{first.Key: other.Choices[1].Value}
	if _, err = s.CreateRequest(ctx, viewer, input); err == nil {
		t.Fatal("cross-connection value accepted")
	}
	input.Options[first.Key] = first.Choices[1].Value
	input.Options[folder.Key] = folder.Choices[0].Value
	st.integrations[0].Revision++
	if _, err = s.CreateRequest(ctx, viewer, input); err == nil {
		t.Fatal("old offer accepted after revision change")
	}
	st.integrations[0].Revision--
	req, err := s.CreateRequest(ctx, viewer, input)
	if err != nil || len(req.RequesterChoices.Choices) != 2 {
		t.Fatalf("pending: %+v %v", req, err)
	}
	if _, err = s.ApproverOptions(ctx, viewer, req.ID); err == nil {
		t.Fatal("non-admin offered approval choices")
	}
	a, err := s.ApproverOptions(ctx, admin, req.ID)
	if err != nil || len(a.Options) != 2 || a.Options[0].Default != a.Options[0].Choices[1].Value {
		t.Fatalf("approval: %+v %v", a, err)
	}
	p.version = "changed"
	if _, err = s.ApproveWithOptions(ctx, admin, req.ID, a.Token, map[string]string{a.Options[0].Key: a.Options[0].Default}); err == nil {
		t.Fatal("accepted after upstream changed")
	}
	if _, err = s.Approve(ctx, admin, req.ID); err == nil {
		t.Fatal("batch silently dropped stale choices")
	}
	p.version = "1"
	chosen := a.Options[0]
	got, err := s.ApproveWithOptions(ctx, admin, req.ID, a.Token, map[string]string{chosen.Key: chosen.Choices[0].Value})
	if err != nil || len(got.RequesterChoices.Choices) != 2 {
		t.Fatalf("saved: %+v %v", got, err)
	}
	for _, c := range got.RequesterChoices.Choices {
		if c.Key == "root_folder" && (c.ByAdmin || c.ActorID != 1 || c.Value != "/private/archive") {
			t.Fatalf("lost requester choice: %v", c)
		}
		if c.Key == "profile_id" && (!c.ByAdmin || c.ActorID != 2 || c.Value != "7") {
			t.Fatalf("wrong admin pick: %v", c)
		}
	}
}

func TestChoiceSubmission(t *testing.T) {
	s, st, p := optionFixture()
	ctx := t.Context()
	viewer := Viewer{UserID: 1, ProfileID: "profile"}
	offer, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550)
	if err != nil || len(offer.Options) != 4 {
		t.Fatalf("offer: %+v %v", offer, err)
	}
	input := fightClubInput
	input.OptionsOffer = offer.Token
	first, second := offer.Options[0], offer.Options[2]
	input.Options = map[string]string{first.Key: first.Choices[1].Value, second.Key: second.Choices[0].Value}
	req, err := s.CreateRequest(ctx, viewer, input)
	if err != nil {
		t.Fatal(err)
	}
	st.integrations[1].Revision++ // unrelated edit must preserve the picks
	if _, err = s.Approve(ctx, Viewer{IsAdmin: true, UserID: 2}, req.ID); err != nil {
		t.Fatal(err)
	}
	if len(p.jobs) != 2 || p.jobs["private-west"] != "9" || p.jobs["private-east"] != "7" {
		t.Fatalf("wrong profile order: %v", p.jobs)
	}
}

func (p *optionPlanner) Plan(ctx context.Context, in *v1.PlanRequest, opts ...grpc.CallOption) (*v1.PlanResponse, error) {
	p.jobs = map[string]string{}
	for _, a := range in.Actions {
		p.jobs[a.ConnectionId] = a.Choices.GetFields()["profile_id"].GetStringValue()
	}
	return p.samplePlanner.Plan(ctx, in, opts...)
}

func TestDelayedChoiceRequiresReapproval(t *testing.T) {
	s, st, p := optionFixture()
	ctx := t.Context()
	viewer := Viewer{UserID: 1, ProfileID: "profile"}
	offer, err := s.RequesterOptions(ctx, viewer, MediaTypeMovie, 550)
	if err != nil || len(offer.Options) != 4 {
		t.Fatalf("offer: %+v %v", offer, err)
	}
	input := fightClubInput
	input.OptionsOffer = offer.Token
	first := offer.Options[0]
	input.Options = map[string]string{first.Key: first.Choices[1].Value}
	req, err := s.CreateRequest(ctx, viewer, input)
	if err != nil {
		t.Fatal(err)
	}
	admin := Viewer{UserID: 2, IsAdmin: true}
	approved, err := st.SavePending(ctx, *req, StatusApproved, admin, req.RequesterChoices, false)
	if err != nil {
		t.Fatal(err)
	}
	p.version = "changed"
	held, err := s.submitApprovedRequest(ctx, *approved, admin, nil)
	if err != nil || held.Status != StatusPending || held.LastError == "" || p.jobs != nil {
		t.Fatalf("stale send: %+v %v %v", held, p.jobs, err)
	}
	a, err := s.ApproverOptions(ctx, admin, held.ID)
	if err != nil || len(a.Options) != 2 {
		t.Fatalf("fresh options: %+v %v", a, err)
	}
	picks := map[string]string{}
	for _, o := range a.Options {
		picks[o.Key] = o.Choices[0].Value
	}
	if _, err = s.ApproveWithOptions(ctx, admin, req.ID, a.Token, picks); err != nil || len(p.jobs) != 2 {
		t.Fatalf("reapprove: %v %v", err, p.jobs)
	}
}

func TestIntegrationPolicyUsesAdvertisedRoles(t *testing.T) {
	s, st, _ := optionFixture()
	admin := Viewer{UserID: 1, IsAdmin: true}
	in := st.integrations[0]
	ctx := t.Context()
	d, err := s.DescribeIntegration(ctx, admin, in, MediaTypeMovie)
	if err != nil || len(d.RequesterFields) != 2 || len(d.ApproverFields) != 2 || len(d.RequesterFields[1].Options) != 0 {
		t.Fatalf("private or missing controls: %+v %v", d, err)
	}
	for _, setting := range []map[string]string{{"profile_id": "any"}, {"unknown": "approver"}} {
		in.RequestOptions = setting
		if _, err = s.UpdateIntegration(ctx, admin, in); err == nil {
			t.Fatalf("unrecognized setting allowed: %+v", setting)
		}
	}
}

func TestPendingOwnerReselectsStaleOptions(t *testing.T) {
	s, st, p := optionFixture()
	ctx := t.Context()
	owner := Viewer{UserID: 1, ProfileID: "profile"}
	req, err := s.CreateRequest(ctx, owner, fightClubInput)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.PendingOptions(ctx, Viewer{UserID: 2, ProfileID: "other", IsAdmin: true}, req.ID); err == nil {
		t.Fatal("unrelated approver gained owner permissions")
	}
	options, err := s.PendingOptions(ctx, owner, req.ID)
	if err != nil || len(options.Options) != 4 {
		t.Fatalf("owner options: %+v %v", options, err)
	}
	picks := map[string]string{}
	for _, o := range options.Options {
		picks[o.Key] = o.Choices[1].Value
	}
	p.version = "changed"
	if _, err = s.UpdatePendingOptions(ctx, owner, req.ID, options.Token, picks); err == nil {
		t.Fatal("owner could replay old token")
	}
	fresh, err := s.PendingOptions(ctx, owner, req.ID)
	if err != nil || len(fresh.Options) != 4 {
		t.Fatalf("fresh options: %+v %v", fresh, err)
	}
	picks = map[string]string{}
	for _, o := range fresh.Options {
		picks[o.Key] = o.Choices[1].Value
	}
	got, err := s.UpdatePendingOptions(ctx, owner, req.ID, fresh.Token, picks)
	if err != nil || got.ID != req.ID || got.Status != StatusPending || len(got.RequesterChoices.Choices) != 4 || len(st.created) != 1 || p.jobs != nil {
		t.Fatalf("updated: %v %v", got, err)
	}
	if _, err = s.UpdatePendingOptions(ctx, owner, req.ID, fresh.Token, picks); err == nil {
		t.Fatal("accepted old token after change")
	}
}

func TestLegacyChoiceDoesNotExposeRawLabels(t *testing.T) {
	s, st, _ := optionFixture()
	st.integrations = st.integrations[:1]
	st.routes = st.routes[:1]
	st.routes[0].Actions = st.routes[0].Actions[:1]
	old := RequesterChoices{IntegrationID: "private-west", Choices: []RequesterChoice{{Key: "root_folder", Value: "/private/archive", Label: "/private/archive", ValueLabel: "/private/archive"}}}
	st.requests["old"] = &Request{ID: "old", RequestedByUserID: 1, RequestedByProfileID: "profile", MediaType: MediaTypeMovie, TMDBID: 550, Status: StatusPending, Outcome: OutcomeActive, RequesterChoices: old}
	got, err := s.Approve(t.Context(), Viewer{UserID: 2, IsAdmin: true}, "old")
	if err != nil || len(got.RequesterChoices.Choices) != 1 {
		t.Fatalf("old choice: %v %v", got, err)
	}
	c := got.RequesterChoices.Choices[0]
	if c.Value != "/private/archive" || strings.Contains(c.ValueLabel+c.Label, "private") || c.Binding == "" || c.Destination != "" {
		t.Fatalf("legacy choice retained private details or lost value: %v", c)
	}
}

func TestBothRequiresBothRoles(t *testing.T) {
	s, _, p := optionFixture()
	p.noAdmin = true
	offer, err := s.RequesterOptions(t.Context(), Viewer{UserID: 1, ProfileID: "profile"}, MediaTypeMovie, 550)
	if err == nil || len(offer.Options) > 0 {
		t.Fatal("unavailable approver choices still offered with both")
	}
}

func TestMissingDefaultBlocksAutomaticApproval(t *testing.T) {
	s, st, p := optionFixture()
	p.required = true
	st.settings.GlobalAutoApprovalEnabled = true
	viewer := Viewer{UserID: 1, ProfileID: "profile"}
	req, err := s.CreateRequest(t.Context(), viewer, fightClubInput)
	if err != nil || req.Status != StatusPending || req.LastError == "" || p.jobs != nil {
		t.Fatalf("auto approval: %+v %v", req, err)
	}
	if _, err = s.Approve(t.Context(), Viewer{UserID: 2, IsAdmin: true}, req.ID); err == nil {
		t.Fatal("approved absent required default without selection")
	}
}

func TestApprovalChecksReadOnlySelections(t *testing.T) {
	s, st, p := optionFixture()
	ctx := t.Context()
	owner := Viewer{UserID: 1, ProfileID: "profile"}
	admin := Viewer{UserID: 2, IsAdmin: true}
	for i := range st.integrations {
		st.integrations[i].RequestOptions = map[string]string{"profile_id": "requester"}
	}
	req, err := s.CreateRequest(ctx, owner, fightClubInput)
	if err != nil {
		t.Fatal(err)
	}
	change := func(index int) {
		t.Helper()
		offer, err := s.PendingOptions(ctx, owner, req.ID)
		if err != nil || len(offer.Options) != 2 {
			t.Fatalf("requester options: %+v %v", offer, err)
		}
		field := offer.Options[0]
		if _, err = s.UpdatePendingOptions(ctx, owner, req.ID, offer.Token, map[string]string{field.Key: field.Choices[index].Value}); err != nil {
			t.Fatal(err)
		}
	}
	change(0)
	first, err := s.ApproverOptions(ctx, admin, req.ID)
	if err != nil || len(first.Options) != 0 || first.Token == "" {
		t.Fatalf("read-only approval missing offer: %+v %v", first, err)
	}
	change(1)
	if _, err = s.ApproveWithOptions(ctx, admin, req.ID, first.Token, map[string]string{}); err == nil || p.jobs != nil {
		t.Fatal("approved an unseen requester edit")
	}
	next, err := s.ApproverOptions(ctx, admin, req.ID)
	if err != nil || next.Token == first.Token || len(next.Saved.Choices) != 1 || next.Saved.Choices[0].ValueLabel != "Small" {
		t.Fatalf("unchanged review: %+v %v", next, err)
	}
	if _, err = s.ApproveWithOptions(ctx, admin, req.ID, next.Token, map[string]string{}); err != nil || p.jobs["private-west"] != "9" {
		t.Fatalf("fresh approval: %v %v", err, p.jobs)
	}
}

func TestQualityProfileDisplayLabels(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"HD - 720p/1080p", "HD - 720p/1080p"},
		{"4K/1080p", "Option 1"},
		{"/private/720p/1080p", "Option 1"},
		{"720p/1080p/private", "Option 1"},
		{"https://private/720p/1080p", "Option 1"},
		{"\\\\private\\folder", "Option 1"},
	} {
		field := optionField{Field: &v1.AdminFormField{Key: "profile_id", Options: []*v1.AdminFormOption{{Label: tc.name}}}}
		if got := field.label(0, false); got != tc.want {
			t.Errorf("%q became %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestPendingMixedRoleRefresh(t *testing.T) {
	s, st, p := optionFixture()
	ctx := t.Context()
	owner := Viewer{UserID: 1, ProfileID: "profile"}
	admin := Viewer{UserID: 2, IsAdmin: true}
	for i := range st.integrations {
		st.integrations[i].RequestOptions = map[string]string{"profile_id": "requester", "root_folder": "approver"}
	}
	offer, err := s.RequesterOptions(ctx, owner, MediaTypeMovie, 550)
	if err != nil || len(offer.Options) != 2 {
		t.Fatalf("requester options: %+v %v", offer, err)
	}
	input := fightClubInput
	input.OptionsOffer = offer.Token
	input.Options = map[string]string{offer.Options[0].Key: offer.Options[0].Choices[1].Value}
	req, err := s.CreateRequest(ctx, owner, input)
	if err != nil {
		t.Fatal(err)
	}
	// Both roles chose values before a delayed submission returned the order
	// to pending. A provider ID on the new upstream means something else.
	review, err := s.ApproverOptions(ctx, admin, req.ID)
	if err != nil || len(review.Options) != 2 {
		t.Fatalf("approval choices: %+v %v", review, err)
	}
	old, _, err := s.selectOptions(ctx, *req, admin, true, review.Token, map[string]string{review.Options[0].Key: review.Options[0].Choices[0].Value})
	if err != nil {
		t.Fatal(err)
	}
	st.requests[req.ID].RequesterChoices = old
	p.version = "changed"
	blocked, err := s.ApproverOptions(ctx, admin, req.ID)
	if err != nil || !blocked.ReviewRequired || !blocked.RequesterReselectionRequired || blocked.Options[0].Default != "" {
		t.Fatalf("stale approval allowed: %+v %v", blocked, err)
	}
	next, err := s.PendingOptions(ctx, owner, req.ID)
	if err != nil || len(next.Options) != 2 || next.Options[0].Default != "" {
		t.Fatalf("stale owner: %+v %v", next, err)
	}
	if _, err = s.UpdatePendingOptions(ctx, owner, req.ID, next.Token, map[string]string{next.Options[1].Key: next.Options[1].Choices[0].Value}); err == nil {
		t.Fatal("unrelated field replaced the stale choice")
	}
	edited, err := s.UpdatePendingOptions(ctx, owner, req.ID, next.Token, map[string]string{next.Options[0].Key: next.Options[0].Choices[0].Value})
	if err != nil || len(edited.RequesterChoices.Choices) != 2 || edited.LastError == "" {
		t.Fatalf("owner update erased approver choice: %v %v", edited, err)
	}
	if _, err = s.Approve(ctx, admin, req.ID); err == nil {
		t.Fatal("approved unresolved folder")
	}
	next, err = s.ApproverOptions(ctx, admin, req.ID)
	if err != nil || !next.ReviewRequired || next.RequesterReselectionRequired {
		t.Fatalf("approver blocked: %+v %v", next, err)
	}
	if _, err = s.ApproveWithOptions(ctx, admin, req.ID, next.Token, map[string]string{next.Options[0].Key: next.Options[0].Choices[1].Value}); err != nil || p.jobs["private-west"] != "7" {
		t.Fatalf("fresh approval: %v %v", err, p.jobs)
	}
}

func TestApprovalMustConfirmRelockedDefaults(t *testing.T) {
	s, st, p := optionFixture()
	ctx := t.Context()
	owner := Viewer{UserID: 1, ProfileID: "profile"}
	admin := Viewer{UserID: 2, IsAdmin: true}
	offer, err := s.RequesterOptions(ctx, owner, MediaTypeMovie, 550)
	if err != nil || len(offer.Options) == 0 {
		t.Fatal(err)
	}
	input := fightClubInput
	input.OptionsOffer = offer.Token
	input.Options = map[string]string{offer.Options[0].Key: offer.Options[0].Choices[1].Value}
	req, err := s.CreateRequest(ctx, owner, input)
	if err != nil {
		t.Fatal(err)
	}
	for i := range st.integrations {
		st.integrations[i].RequestOptions = nil
	}
	if _, err = s.Approve(ctx, admin, req.ID); err == nil {
		t.Fatal("batch silently replaced relocked options")
	}
	review, err := s.ApproverOptions(ctx, admin, req.ID)
	if err != nil || !review.ReviewRequired || review.RequesterReselectionRequired || len(review.Options) != 0 || review.Token == "" {
		t.Fatalf("locked review: %+v %v", review, err)
	}
	st.integrations[0].Revision++
	if _, err = s.ApproveWithOptions(ctx, admin, req.ID, review.Token, map[string]string{}); err == nil {
		t.Fatal("accepted a changed locked configuration")
	}
	refreshed, err := s.ApproverOptions(ctx, admin, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.ApproveWithOptions(ctx, admin, req.ID, refreshed.Token, map[string]string{})
	if err != nil || len(got.RequesterChoices.Choices) != 0 || len(p.jobs) != 2 || p.jobs["private-west"] != "" {
		t.Fatalf("locked approval: %+v %v", got, err)
	}
}

func TestRoutePreviewMissingRequiredDefault(t *testing.T) {
	s, _, p := optionFixture()
	s.tmdb = &fakeTMDBClient{detail: &tmdb.MediaDetail{ID: 550, Title: "Movie"}}
	p.required = true
	_, err := s.PreviewRoute(t.Context(), Viewer{UserID: 1, IsAdmin: true}, MediaTypeMovie, 550, 1)
	validation, ok := errors.AsType[*ValidationError](err)
	if !ok || validation.FormError == "" || len(validation.FieldErrors) > 0 || p.jobs != nil {
		t.Fatalf("preview should explain missing default, not an expired form: %+v", validation)
	}
}

func TestRequestOptionOutage(t *testing.T) {
	s, st, p := optionFixture()
	ctx := t.Context()
	owner := Viewer{UserID: 1, ProfileID: "profile"}
	offer, err := s.RequesterOptions(ctx, owner, MediaTypeMovie, 550)
	if err != nil || len(offer.Options) == 0 {
		t.Fatal(err)
	}
	input := fightClubInput
	input.OptionsOffer = offer.Token
	input.Options = map[string]string{offer.Options[0].Key: offer.Options[0].Choices[1].Value}
	p.offline = true
	if _, err = s.CreateRequest(ctx, owner, input); !errors.Is(err, ErrIntegrationUnreachable) {
		t.Fatalf("outage misreported as stale: %v", err)
	}
	st.settings.GlobalAutoApprovalEnabled = true
	req, err := s.CreateRequest(ctx, owner, fightClubInput)
	if err != nil || req.Status != StatusApproved || req.NextSubmitAt == nil || p.jobs != nil {
		t.Fatalf("unavailable options must back off before planning: %+v %v", req, err)
	}
}

func TestPausedPlanningDoesNotUnlockSavedChoice(t *testing.T) {
	s, _, p := optionFixture()
	ctx := t.Context()
	owner := Viewer{UserID: 1, ProfileID: "profile"}
	admin := Viewer{UserID: 2, IsAdmin: true}
	offer, err := s.RequesterOptions(ctx, owner, MediaTypeMovie, 550)
	if err != nil || len(offer.Options) == 0 {
		t.Fatal(err)
	}
	input := fightClubInput
	input.OptionsOffer = offer.Token
	input.Options = map[string]string{offer.Options[0].Key: offer.Options[0].Choices[1].Value}
	req, err := s.CreateRequest(ctx, owner, input)
	if err != nil {
		t.Fatal(err)
	}
	activation := s.store.(*previewActivationStore)
	activation.settings.PlanMovies = false
	if _, err = s.ApproverOptions(ctx, admin, req.ID); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("pause interpreted as relocked defaults: %v", err)
	}
	if _, err = s.Approve(ctx, admin, req.ID); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("approved while paused: %v", err)
	}
	activation.settings.PlanMovies = true
	if _, err = s.Approve(ctx, admin, req.ID); err != nil || p.jobs["private-west"] != "9" {
		t.Fatalf("choice lost during pause: %v %v", p.jobs, err)
	}
}

func TestRetainedChoicePolicyRequiresCompatiblePlugin(t *testing.T) {
	s, st, p := optionFixture()
	admin := Viewer{UserID: 1, IsAdmin: true}
	in := st.integrations[0]
	in.RequestOptions = nil
	p.noAdmin = true
	if _, err := s.UpdateIntegration(t.Context(), admin, in); err == nil {
		t.Fatal("old editor kept unsupported approval rights")
	}
	in.RequestOptions = map[string]string{}
	if _, err := s.UpdateIntegration(t.Context(), admin, in); err != nil {
		t.Fatalf("explicit lock: %v", err)
	}
}

func TestPendingEditKeepsExpiredLegacyLabelsPrivate(t *testing.T) {
	s, st, _ := optionFixture()
	owner := Viewer{UserID: 1, ProfileID: "profile"}
	old := RequesterChoices{IntegrationID: "private-west", Choices: []RequesterChoice{{Key: "removed", Value: "/private/archive", Label: "/private/old", ValueLabel: "/private/archive", ByAdmin: true}}}
	st.requests["old"] = &Request{ID: "old", RequestedByUserID: 1, RequestedByProfileID: "profile", MediaType: MediaTypeMovie, TMDBID: 550, Status: StatusPending, Outcome: OutcomeActive, RequesterChoices: old}
	offer, err := s.PendingOptions(t.Context(), owner, "old")
	if err != nil || len(offer.Options) == 0 {
		t.Fatal(err)
	}
	edited, err := s.UpdatePendingOptions(t.Context(), owner, "old", offer.Token, map[string]string{offer.Options[0].Key: offer.Options[0].Choices[0].Value})
	if err != nil || len(edited.RequesterChoices.Choices) != 2 {
		t.Fatalf("owner update: %v %v", edited, err)
	}
	for _, c := range edited.RequesterChoices.Choices {
		if strings.Contains(c.Label+c.Destination+c.ValueLabel, "private") {
			t.Fatalf("legacy label leaked after edit: %+v", c)
		}
	}
}

func TestApprovedChoiceWaitsForPlanningResume(t *testing.T) {
	s, st, p := optionFixture()
	ctx := t.Context()
	owner := Viewer{UserID: 1, ProfileID: "profile"}
	offer, err := s.RequesterOptions(ctx, owner, MediaTypeMovie, 550)
	if err != nil || len(offer.Options) == 0 {
		t.Fatal(err)
	}
	input := fightClubInput
	input.OptionsOffer = offer.Token
	input.Options = map[string]string{offer.Options[0].Key: offer.Options[0].Choices[1].Value}
	req, err := s.CreateRequest(ctx, owner, input)
	if err != nil {
		t.Fatal(err)
	}
	// Pause after the approval commits, before a worker can submit.
	approved, err := st.SavePending(ctx, *req, StatusApproved, Viewer{UserID: 2, IsAdmin: true}, req.RequesterChoices, false)
	if err != nil {
		t.Fatal(err)
	}
	activation := s.store.(*previewActivationStore)
	activation.settings.PlanMovies = false
	if change, err := s.reconcileRequest(ctx, *approved, nil, false); err != nil || change != reconcileSkipped {
		t.Fatalf("paused: %v %v", change, err)
	}
	held, err := st.GetRequest(ctx, req.ID)
	if err != nil || held.Status != StatusApproved || held.SubmitAttempts != 0 || held.SubmitLeaseUntil != nil || p.jobs != nil {
		t.Fatalf("approval lost or attempt spent during pause: %+v %v", held, err)
	}
	activation.settings.PlanMovies = true
	if change, err := s.reconcileRequest(ctx, *held, nil, false); err != nil || change != reconcileSubmitted {
		t.Fatalf("resumed: %v %v", change, err)
	}
	// A second worker may have read the same approved candidate before the first ran.
	if _, err = s.submitApprovedRequest(ctx, *held, Viewer{}, nil); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetRequest(ctx, req.ID)
	if err != nil || got.SubmitAttempts != 1 || len(st.targets[req.ID]) != 2 || p.jobs["private-west"] != "9" {
		t.Fatalf("expected one submission with saved options: %+v %v %v", got, p.jobs, err)
	}
}

func TestSeriesUpgradeRequiresExactSeasonSupport(t *testing.T) {
	for _, name := range []string{"aired", "upcoming"} {
		t.Run(name, func(t *testing.T) {
			s, st, p := versionsFixture()
			s.store.(*previewActivationStore).settings.PlanSeries = true
			st.routes[0].MediaType = MediaTypeSeries
			p.wholeSeriesOnly = "private-east"
			detail := severanceDetail()
			if name == "upcoming" {
				detail.Seasons = detail.Seasons[3:]
			}
			s.tmdb = &fakeTMDBClient{detail: detail}
			v := Viewer{UserID: 1, ProfileID: "one"}
			first, err := s.RequesterOptions(t.Context(), v, MediaTypeSeries, 95396)
			if err != nil || len(first.Versions) != 3 {
				t.Fatalf("first automatic request: %+v %v", first, err)
			}
			st.active[MediaTypeSeries][95396] = &Request{ID: "first", MediaType: MediaTypeSeries, TMDBID: 95396, Status: StatusPending, RequesterChoices: RequesterChoices{Intent: &VersionIntent{Selection: "standard"}}}
			for _, scope := range [][]int{{3}, nil} {
				offer, err := s.RequesterOptions(t.Context(), v, MediaTypeSeries, 95396, scope...)
				if err != nil || !offer.Upgrade || len(offer.Selections) != 1 || len(offer.Versions) != 0 {
					t.Fatalf("scope %v offered an unusable upgrade: %+v %v", scope, offer, err)
				}
			}
		})
	}
}

func TestApproveAutomaticReservationAfterRouteChange(t *testing.T) {
	s, st, _ := versionsFixture()
	s.SetEntitlementResolver(fixedCeiling{q: "2160p"})
	st.settings.GlobalAutoApprovalEnabled = false
	ctx := t.Context()
	req, err := s.CreateRequest(ctx, Viewer{UserID: 1, ProfileID: "one"}, fightClubInput)
	if err != nil || req.Status != StatusPending || req.RequesterChoices.AutomaticVersion != legacyStandardSlot {
		t.Fatalf("initial reservation: %+v %v", req, err)
	}
	admin := Viewer{UserID: 2, IsAdmin: true}
	activation := s.store.(*previewActivationStore)
	activation.settings.PlanMovies = false
	held, err := s.Approve(ctx, admin, req.ID)
	if err != nil || held.Status != StatusApproved || held.SubmitAttempts != 0 || held.RequesterChoices.AutomaticVersion != legacyStandardSlot {
		t.Fatalf("paused approval lost its reservation: %+v %v", held, err)
	}
	st.routes[0].Actions[1].ExplicitOnly = false
	st.routes[0].Actions[1].Required = true
	activation.settings.PlanMovies = true
	if _, err := s.reconcileRequest(ctx, *held, nil, false); err != nil {
		t.Fatal(err)
	}
	pending, err := st.GetRequest(ctx, req.ID)
	if err != nil || pending.Status != StatusPending || len(st.targets[req.ID]) != 0 {
		t.Fatalf("worker adopted new route without approval: %+v %v", pending, err)
	}
	approved, err := s.Approve(ctx, admin, req.ID)
	if err != nil || approved.Status != StatusQueued || len(st.targets[req.ID]) != 2 {
		t.Fatalf("admin approval did not adopt current route: %+v %v", approved, err)
	}
}
