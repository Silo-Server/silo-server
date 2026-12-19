package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/onboarding"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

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
	if err := store.CreateProfile(t.Context(), userstore.Profile{ID: "p-kid", Name: "Kid", IsChild: true, QualityPreference: "720p"}); err != nil {
		t.Fatal(err)
	}
	deps := parityDeps(demo)
	deps.Onboarding = handlers.NewOnboardingHandler(scopedSectionStores{store}, gates, noInvitationTour{})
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
	want := map[string]any{"available": true, "revision_guarded": true, "compact_flow": true, "tasks": true, "replays": false, "policy": false}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %v, want %v (body %s)", key, got[key], value, rec.Body.String())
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
	if err := json.Unmarshal(sheet["settings"], &settings); err != nil || len(settings) != 2 || settings[0].Value != "720p" {
		t.Errorf("web sheet settings = %s, want the profile's quality first", sheet["settings"])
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
