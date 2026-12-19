package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	mediacatalog "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/onboarding"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// effectivePlaybackSettings resolves every profile's quality and subtitle
// mode as an administrator default would: 480p and always.
type effectivePlaybackSettings struct{ SettingValuesService }

func (effectivePlaybackSettings) ResolveEffectiveSettings(_ context.Context, _ int, q handlers.EffectiveSettingsQuery) ([]handlers.EffectiveSettingValueView, error) {
	values := map[string]string{"playback.preferred_quality": `"480p"`, "playback.subtitle_mode": `"always"`}
	var out []handlers.EffectiveSettingValueView
	for _, key := range q.Keys {
		out = append(out, handlers.EffectiveSettingValueView{Key: key, Value: json.RawMessage(values[key]), Source: "admin_default"})
	}
	return out, nil
}

// noInvitationTour is an account no invitation skipped the tour for.
type noInvitationTour struct{}

func (noInvitationTour) SkippedTour(context.Context, int, string) (bool, error) { return false, nil }

// onboardingTaskHandler serves the onboarding routes from the real service
// over one in-memory store holding p-owner, p-primary and the child p-kid.
func onboardingTaskHandler(t *testing.T, gates onboarding.Gates) http.Handler {
	t.Helper()
	return onboardingHandlerWithDemo(t, gates, false)
}

func onboardingHandlerWithDemo(t *testing.T, gates onboarding.Gates, demo bool) http.Handler {
	t.Helper()
	store := newScopedSectionStore(t, "p-owner", "p-primary")
	if err := store.CreateProfile(t.Context(), userstore.Profile{ID: "p-kid", Name: "Kid", IsChild: true, QualityPreference: "4k", SubtitleMode: "off"}); err != nil {
		t.Fatal(err)
	}
	deps := parityDeps(demo)
	deps.Onboarding = handlers.NewOnboardingHandler(scopedSectionStores{store}, gates, noInvitationTour{})
	deps.SettingValues = effectivePlaybackSettings{}
	return newTestHandler(t, deps)
}

// compactFlowDoc keeps each step's raw fields, so a test can tell an absent
// field from a zero one.
type compactFlowDoc struct {
	TourID string                       `json:"tour_id"`
	Steps  []map[string]json.RawMessage `json:"steps"`
}

func decodeOnboarding[T any](t *testing.T, code int, body []byte) T {
	t.Helper()
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", code, body)
	}
	var out T
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return out
}

func TestOnboardingCapabilitiesAdvertiseCompactFlowAndTasks(t *testing.T) {
	h := onboardingTaskHandler(t, onboarding.Gates{})
	rec := do(t, h, http.MethodGet, Prefix+"/onboarding/capabilities", "", with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	got := decodeOnboarding[map[string]any](t, rec.Code, rec.Body.Bytes())
	want := map[string]any{"available": true, "revision_guarded": true, "compact_flow": true, "tasks": true}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %v, want %v (body %s)", key, got[key], value, rec.Body.String())
		}
	}
	// Flags for parts not served yet are absent, which reads as false, so
	// adding them later stays an additive change.
	for _, key := range []string{"replays", "policy"} {
		if _, ok := got[key]; ok {
			t.Errorf("%s is present (body %s); a part not served yet leaves its flag out", key, rec.Body.String())
		}
	}
}

// A task never moves backwards through the API either, and each profile
// sees only its own tasks.
func TestOnboardingTasksNeverMoveBackwardsPerProfile(t *testing.T) {
	h := onboardingTaskHandler(t, onboarding.Gates{})
	owner := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	primary := with(bearer(memberToken), "X-Profile-Id", "p-primary")
	put := func(headers map[string]string, id, body string) OnboardingTask {
		t.Helper()
		rec := do(t, h, http.MethodPut, Prefix+"/onboarding/tasks/"+id, body, headers)
		return decodeOnboarding[OnboardingTask](t, rec.Code, rec.Body.Bytes())
	}

	if got := put(owner, "playback_preferences", `{"state":"deferred","surface":"tv"}`); got.State != "deferred" || got.Surface != "tv" {
		t.Fatalf("deferred write = %+v", got)
	}
	answered := put(owner, "playback_preferences", `{"state":"answered","surface":"web"}`)
	if answered.State != "answered" || answered.Surface != "web" {
		t.Fatalf("answered write = %+v", answered)
	}
	// The TV's repeated deferral answers 200 with the stored answer.
	if got := put(owner, "playback_preferences", `{"state":"deferred","surface":"tv"}`); got != answered {
		t.Fatalf("weaker write = %+v, want the stored %+v", got, answered)
	}
	put(owner, "tip.requests_after_empty_search", `{"state":"dismissed","surface":"web"}`)

	rec := do(t, h, http.MethodGet, Prefix+"/onboarding/tasks", "", primary)
	if other := decodeOnboarding[OnboardingTaskList](t, rec.Code, rec.Body.Bytes()); len(other.Tasks) != 0 {
		t.Fatalf("p-primary sees %+v; tasks leaked across profiles", other.Tasks)
	}
	rec = do(t, h, http.MethodGet, Prefix+"/onboarding/tasks", "", owner)
	list := decodeOnboarding[OnboardingTaskList](t, rec.Code, rec.Body.Bytes())
	if len(list.Tasks) != 2 || list.Tasks[0] != answered ||
		list.Tasks[1].ID != "tip.requests_after_empty_search" || list.Tasks[1].Surface != "web" || list.Tasks[1].State != "dismissed" {
		t.Fatalf("p-owner tasks = %+v", list.Tasks)
	}
}

func TestOnboardingTaskRejectsUnknownIDsAndUnscopedTips(t *testing.T) {
	h := onboardingTaskHandler(t, onboarding.Gates{})
	owner := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	for _, id := range []string{"tour", "tip.Bad", "playback"} {
		rec := do(t, h, http.MethodPut, Prefix+"/onboarding/tasks/"+id, `{"state":"answered"}`, owner)
		requireProblemAt(t, requireProblem(t, rec, TypeValidationFailed), "path.id", codeInvalid)
	}
	rec := do(t, h, http.MethodPut, Prefix+"/onboarding/tasks/tip.requests_after_empty_search", `{"state":"dismissed"}`, owner)
	requireProblemAt(t, requireProblem(t, rec, TypeValidationFailed), "body.surface", codeRequired)
	rec = do(t, h, http.MethodPut, Prefix+"/onboarding/tasks/favorites", `{"state":"later"}`, owner)
	requireProblem(t, rec, TypeValidationFailed)
}

// The compact flow is opt-in: without format the tour is unchanged. Phone
// and web get the profile's choices, TV only the welcome, and a child is
// never offered Requests or history import.
func TestOnboardingCompactFlow(t *testing.T) {
	on := func(context.Context) bool { return true }
	h := onboardingTaskHandler(t, onboarding.Gates{Requests: on, Recommendations: on, WatchTogether: on})
	kid := with(bearer(memberToken), "X-Profile-Id", "p-kid")
	owner := with(bearer(memberToken), "X-Profile-Id", "p-owner")

	rec := do(t, h, http.MethodGet, Prefix+"/onboarding/flow?surface=web", "", owner)
	if tour := decodeOnboarding[onboarding.Flow](t, rec.Code, rec.Body.Bytes()); len(tour.Steps) < 2 || tour.Steps[0].Kind != onboarding.KindWelcome {
		t.Fatalf("flow without format = %+v, want the multi-step tour", tour)
	}

	rec = do(t, h, http.MethodGet, Prefix+"/onboarding/flow?surface=web&format=compact", "", kid)
	web := decodeOnboarding[compactFlowDoc](t, rec.Code, rec.Body.Bytes())
	if web.TourID != onboarding.TourID || len(web.Steps) != 1 || string(web.Steps[0]["kind"]) != `"sheet"` {
		t.Fatalf("compact web flow = %s", rec.Body.String())
	}
	sheet := web.Steps[0]
	if string(sheet["welcome_message"]) != `""` || string(sheet["require_ack"]) != "false" || sheet["favorites_hint"] != nil {
		t.Errorf("web sheet = %s, want welcome_message \"\", require_ack false and no favorites_hint", rec.Body.String())
	}
	var settings []onboarding.SettingSpec
	// The effective canonical values, not the legacy profile columns.
	if err := json.Unmarshal(sheet["settings"], &settings); err != nil || len(settings) != 2 ||
		settings[0].Key != "playback.preferred_quality" || settings[0].Value != "480p" ||
		settings[1].Key != "playback.subtitle_mode" || settings[1].Value != "always" {
		t.Errorf("web sheet settings = %s, want the effective 480p and always", sheet["settings"])
	}
	var actions []onboarding.SheetAction
	if err := json.Unmarshal(sheet["actions"], &actions); err != nil {
		t.Fatalf("web sheet actions = %s: %v", sheet["actions"], err)
	}
	for _, action := range actions {
		if action.ID != onboarding.ActionFavorites {
			t.Errorf("child offered action %q", action.ID)
		}
	}

	rec = do(t, h, http.MethodGet, Prefix+"/onboarding/flow?surface=tv&format=compact", "", owner)
	tv := decodeOnboarding[compactFlowDoc](t, rec.Code, rec.Body.Bytes())
	if len(tv.Steps) != 1 || string(tv.Steps[0]["favorites_hint"]) != "true" || string(tv.Steps[0]["welcome_message"]) != `""` ||
		tv.Steps[0]["settings"] != nil || tv.Steps[0]["actions"] != nil || tv.Steps[0]["require_ack"] != nil {
		t.Errorf("compact tv flow = %s, want only the welcome and favorites_hint", rec.Body.String())
	}

	rec = do(t, h, http.MethodGet, Prefix+"/onboarding/flow?format=full", "", owner)
	requireProblem(t, rec, TypeValidationFailed)
}

// Demo mode refuses the progress write, so a demo visitor's introduction
// reads as done (with its own validator) instead of showing on every launch.
// Writing tasks stays refused, like progress; an administrator keeps the
// stored state.
func TestOnboardingDemoVisitorReadsDone(t *testing.T) {
	owner := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	var normal *httptest.ResponseRecorder
	t.Run("outside demo mode", func(t *testing.T) {
		normal = do(t, onboardingTaskHandler(t, onboarding.Gates{}), http.MethodGet, Prefix+"/onboarding/state", "", owner)
		if state := decodeOnboarding[OnboardingState](t, normal.Code, normal.Body.Bytes()); state.Done {
			t.Fatalf("untouched state outside demo mode = %+v, want not done", state)
		}
	})

	h := onboardingHandlerWithDemo(t, onboarding.Gates{}, true)
	rec := do(t, h, http.MethodGet, Prefix+"/onboarding/state", "", owner)
	if state := decodeOnboarding[OnboardingState](t, rec.Code, rec.Body.Bytes()); !state.Done || state.CompletedAt != nil || state.SkippedAt != nil {
		t.Fatalf("demo visitor state = %+v, want done with nothing stored", state)
	}
	tag := rec.Header().Get("ETag")
	if tag == "" || tag == normal.Header().Get("ETag") {
		t.Fatalf("demo ETag %q must differ from the stored state's %q", tag, normal.Header().Get("ETag"))
	}
	if again := do(t, h, http.MethodGet, Prefix+"/onboarding/state", "", with(owner, "If-None-Match", tag)); again.Code != http.StatusNotModified {
		t.Fatalf("conditional demo read = %d, want 304", again.Code)
	}
	if stale := do(t, h, http.MethodGet, Prefix+"/onboarding/state", "", with(owner, "If-None-Match", normal.Header().Get("ETag"))); stale.Code != http.StatusOK {
		t.Fatalf("read with the pre-demo validator = %d, want 200 with done", stale.Code)
	}

	put := do(t, h, http.MethodPut, Prefix+"/onboarding/tasks/playback_preferences", `{"state":"deferred","surface":"tv"}`, owner)
	requireProblem(t, put, TypePermissionDenied)

	admin := do(t, h, http.MethodGet, Prefix+"/onboarding/state", "", with(bearer(adminToken), "X-Profile-Id", "p-owner"))
	if state := decodeOnboarding[OnboardingState](t, admin.Code, admin.Body.Bytes()); state.Done {
		t.Fatalf("administrator state in demo mode = %+v, want the stored (not done) state", state)
	}
}

// skippedInvitationTour is an account whose invitation skipped the tour.
type skippedInvitationTour struct{}

func (skippedInvitationTour) SkippedTour(context.Context, int, string) (bool, error) {
	return true, nil
}

// A demo visitor's read answers done without the first-read side effect that
// records an invitation's skip for an untouched primary profile.
func TestOnboardingDemoVisitorReadWritesNothing(t *testing.T) {
	store := newScopedSectionStore(t)
	if err := store.CreateProfile(t.Context(), userstore.Profile{ID: "p-owner", Name: "Owner", IsPrimary: true}); err != nil {
		t.Fatal(err)
	}
	deps := parityDeps(true)
	deps.Onboarding = handlers.NewOnboardingHandler(scopedSectionStores{store}, onboarding.Gates{}, skippedInvitationTour{})
	h := newTestHandler(t, deps)
	rec := do(t, h, http.MethodGet, Prefix+"/onboarding/state", "", with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	if state := decodeOnboarding[OnboardingState](t, rec.Code, rec.Body.Bytes()); !state.Done {
		t.Fatalf("demo visitor state = %+v, want done", state)
	}
	progress, err := store.(interface {
		ReadOnboardingProgress(context.Context, string, string) (*userstore.OnboardingProgress, error)
	}).ReadOnboardingProgress(t.Context(), "p-owner", onboarding.TourID)
	if err != nil || progress.Revision != 0 {
		t.Fatalf("stored progress after a demo read = %+v, %v; want untouched", progress, err)
	}
}

// The compact flow prefills the sheet through the real settings resolution:
// the values that play on the requesting device when it names itself, and
// the profile-wide values when it doesn't. Device-aware keys must not turn
// either request into an error.
func TestOnboardingCompactFlowResolvesRealSettings(t *testing.T) {
	store := newScopedSectionStore(t, "p-owner")
	contract, err := settingscontract.Load()
	if err != nil {
		t.Fatal(err)
	}
	deps := parityDeps(false)
	deps.Onboarding = handlers.NewOnboardingHandler(scopedSectionStores{store}, onboarding.Gates{}, noInvitationTour{})
	deps.SettingValues = handlers.NewSettingValuesHandler(scopedSectionStores{store}, contract)
	h := newTestHandler(t, deps)
	owner := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	device := with(owner, "X-Silo-Device-Id", "laptop-1")
	write := func(headers map[string]string, scope, key, value string) {
		t.Helper()
		rec := do(t, h, http.MethodPut, Prefix+"/settings/values/"+key+"?scope="+scope, `{"value":`+value+`}`, headers)
		if rec.Code != http.StatusOK {
			t.Fatalf("write %s at %s: %d %s", key, scope, rec.Code, rec.Body.String())
		}
	}
	write(owner, "profile", "playback.preferred_quality", `"1080p"`)
	write(owner, "profile", "playback.subtitle_mode", `"always"`)
	write(device, "profile_device", "playback.preferred_quality", `"720p"`)

	specs := func(headers map[string]string) []onboarding.SettingSpec {
		t.Helper()
		rec := do(t, h, http.MethodGet, Prefix+"/onboarding/flow?surface=web&format=compact", "", headers)
		flow := decodeOnboarding[onboarding.Flow](t, rec.Code, rec.Body.Bytes())
		return flow.Steps[0].Settings
	}
	// The sheet writes profile-wide, so it shows the profile-wide values and
	// marks the key this device keeps its own value for.
	here := specs(device)
	if here[0].Value != "1080p" || !here[0].DeviceOverride || here[1].Value != "always" || here[1].DeviceOverride {
		t.Errorf("with the device header: %+v; want the profile-wide 1080p marked as overridden here, and always", here)
	}
	if here[0].Resolved != nil || here[1].Resolved != nil {
		t.Errorf("resolved values carry resolved: %v, %v; want it absent", here[0].Resolved, here[1].Resolved)
	}
	elsewhere := specs(owner)
	if elsewhere[0].Value != "1080p" || elsewhere[0].DeviceOverride || elsewhere[1].Value != "always" {
		t.Errorf("without a device header: %+v; want the profile-wide 1080p and always, no override", elsewhere)
	}
}

// tasteSeedPages answers the favorites picker's pages by offset: how many
// candidates the page ranked and how many survived hydration.
type tasteSeedPages struct {
	RecommendationService
	pages map[int][2]int
}

func (f tasteSeedPages) TasteSeedItems(_ context.Context, _ int, _ string, _ mediacatalog.AccessFilter, _, offset int) ([]handlers.SectionItemView, int, error) {
	page := f.pages[offset]
	return make([]handlers.SectionItemView, page[1]), page[0], nil
}

// Pick favorites is offered only when the picker has a title to show, not
// when ranked candidates all fell out in hydration.
func TestOnboardingFavoritesNeedASelectableTitle(t *testing.T) {
	on := func(context.Context) bool { return true }
	for _, tc := range []struct {
		name  string
		pages map[int][2]int
		want  bool
	}{
		{"a candidate that lost its poster", map[int][2]int{0: {1, 0}}, false},
		{"a full page emptied, a later page selectable", map[int][2]int{0: {12, 0}, 12: {3, 1}}, true},
		{"selectable on the first page", map[int][2]int{0: {5, 2}}, true},
		{"no candidates", map[int][2]int{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newScopedSectionStore(t, "p-owner")
			deps := parityDeps(false)
			deps.Onboarding = handlers.NewOnboardingHandler(scopedSectionStores{store}, onboarding.Gates{Recommendations: on}, noInvitationTour{})
			deps.SettingValues = effectivePlaybackSettings{}
			deps.Recommendations = tasteSeedPages{pages: tc.pages}
			h := newTestHandler(t, deps)
			rec := do(t, h, http.MethodGet, Prefix+"/onboarding/flow?surface=web&format=compact", "", with(bearer(memberToken), "X-Profile-Id", "p-owner"))
			flow := decodeOnboarding[onboarding.Flow](t, rec.Code, rec.Body.Bytes())
			if got := len(flow.Steps[0].Actions) == 1; got != tc.want {
				t.Fatalf("favorites offered = %t, want %t (actions %+v)", got, tc.want, flow.Steps[0].Actions)
			}
		})
	}
}

// failingPlaybackSettings is a configured settings service whose resolution fails.
type failingPlaybackSettings struct{ SettingValuesService }

func (failingPlaybackSettings) ResolveEffectiveSettings(context.Context, int, handlers.EffectiveSettingsQuery) ([]handlers.EffectiveSettingValueView, error) {
	return nil, errors.New("settings store unreachable")
}

// The prefill is a convenience: when resolving it fails, the sheet still
// comes back with each choice at its default, rather than leaving Home with
// neither the sheet nor the tour.
func TestOnboardingCompactFlowSurvivesASettingsFailure(t *testing.T) {
	store := newScopedSectionStore(t, "p-owner")
	deps := parityDeps(false)
	deps.Onboarding = handlers.NewOnboardingHandler(scopedSectionStores{store}, onboarding.Gates{}, noInvitationTour{})
	deps.SettingValues = failingPlaybackSettings{}
	h := newTestHandler(t, deps)
	rec := do(t, h, http.MethodGet, Prefix+"/onboarding/flow?surface=web&format=compact", "", with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	flow := decodeOnboarding[onboarding.Flow](t, rec.Code, rec.Body.Bytes())
	settings := flow.Steps[0].Settings
	if len(settings) != 2 || settings[0].Value != settings[0].Default || settings[1].Value != settings[1].Default {
		t.Fatalf("sheet settings after a settings failure = %+v, want each at its default", settings)
	}
	// Marked, so the client writes the accepted choice even when it equals
	// the default shown.
	for _, spec := range settings {
		if spec.Resolved == nil || *spec.Resolved {
			t.Errorf("%s resolved = %v after a settings failure, want false", spec.Key, spec.Resolved)
		}
	}
}
