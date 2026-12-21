package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/mediatrack"
	"github.com/Silo-Server/silo-server/internal/onboarding"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type OnboardingService interface {
	ReadOnboardingFlow(context.Context, int, string, string) (onboarding.Flow, error)
	ReadOnboardingProgress(context.Context, int, string) (*userstore.OnboardingProgress, error)
	PeekOnboardingProgress(ctx context.Context, userID int, profileID string) (*userstore.OnboardingProgress, error)
	SaveOnboardingProgress(context.Context, int, string, string, bool, bool, int64) (*userstore.OnboardingProgress, error)
	ReadCompactOnboardingFlow(ctx context.Context, userID int, profileID, surface string, prefs onboarding.CompactPreferences, offers onboarding.CompactOffers) (onboarding.Flow, error)
	ListOnboardingTasks(ctx context.Context, userID int, profileID string) ([]userstore.OnboardingTask, error)
	SaveOnboardingTask(ctx context.Context, userID int, profileID, taskID, scope, state, surface string) (*userstore.OnboardingTask, error)
}

// OnboardingWatchHistory says whether the compact introduction offers the
// active profile its Bring your watch history step, and the web route that
// starts it. History import implements it; without it (nil) the step is
// never offered. It must answer false for a child profile: children are never
// offered history import.
type OnboardingWatchHistory interface {
	OnboardingWatchHistoryOffer(ctx context.Context, userID int, profileID string) (route string, offered bool)
}

// OnboardingSkipMarkers says whether the server has intro and recap markers,
// so the compact introduction offers to skip them. Without it (nil) neither
// skip choice is offered.
type OnboardingSkipMarkers interface {
	SkipMarkersPresent(ctx context.Context) (intro, recap bool, err error)
}

type OnboardingFlowInput struct {
	Surface string `query:"surface" default:"web" enum:"web,phone,tv"`
	Format  string `query:"format" enum:"compact" doc:"compact returns the one-sheet introduction (a single sheet step) instead of the multi-step tour. Check compact_flow on GET /onboarding/capabilities first."`
	// The sheet's values are profile-wide either way; the device only lets
	// the server mark the keys it overrides (device_override).
	DeviceID       string `header:"X-Silo-Device-Id" doc:"With format=compact: the client's stable device identifier. The sheet's values are profile-wide either way, the scope the sheet writes; this header only lets the server mark a setting this device overrides with device_override: true. With the header, an absent device_override means no override was found for that setting on this device; the server also leaves it out when it could not read the device settings, so absence is not proof. Without the header, an absent device_override says nothing about any device. Only the first 128 characters are read; the tour (no format) ignores it" example:"iphone-1"`
	DeviceName     string `header:"X-Silo-Device-Name" doc:"With format=compact: optional device name (only the first 120 characters are read); the tour ignores it" example:"Living room"`
	DevicePlatform string `header:"X-Silo-Device-Platform" doc:"With format=compact: optional platform (only the first 40 characters are read); the tour ignores it" example:"iOS"`
}
type OnboardingFlowOutput struct{ Body onboarding.Flow }
type OnboardingState struct {
	TourID      string   `json:"tour_id"`
	LastStep    string   `json:"last_step,omitempty"`
	CompletedAt *Instant `json:"completed_at,omitempty"`
	SkippedAt   *Instant `json:"skipped_at,omitempty"`
	Done        bool     `json:"done"`
}
type OnboardingStateOutput struct {
	Status int
	ETag   string `header:"ETag"`
	Body   OnboardingState
}
type OnboardingStateInput struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}
type OnboardingProgressInput struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        struct {
		TourID    string `json:"tour_id" minLength:"1" maxLength:"128"`
		LastStep  string `json:"last_step,omitempty" maxLength:"128"`
		Completed bool   `json:"completed,omitzero"`
		Skipped   bool   `json:"skipped,omitzero"`
	}
}
type OnboardingCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         OnboardingCapabilitiesOutputBody
}

type OnboardingCapabilitiesOutputBody struct {
	Capability
	Available       bool `json:"available"`
	RevisionGuarded bool `json:"revision_guarded"`
	CompactFlow     bool `json:"compact_flow,omitempty" doc:"Present and true when GET /onboarding/flow accepts format=compact and returns the one-sheet introduction; absent means false, as on a server from before onboarding v2"`
	Tasks           bool `json:"tasks,omitempty" doc:"Present and true when GET /onboarding/tasks and PUT /onboarding/tasks/{id} are served; absent means false, as on a server from before onboarding v2"`
	Replays         bool `json:"replays,omitempty" doc:"Present and true when administrator replay requests are served under /onboarding/replays; absent means false, as on a server from before onboarding v2"`
	Policy          bool `json:"policy,omitempty" doc:"Present and true when the compact flow carries the administrator's onboarding policy (welcome_message, require_ack); absent means false, as on a server from before onboarding v2"`
}

// OnboardingTask is one onboarding prompt the active profile has answered,
// dismissed or deferred. A task without an entry has not been asked.
type OnboardingTask struct {
	ID        string  `json:"id" doc:"playback_preferences, favorites, watch_history, get_app, or tip.<name> for a surface tip" example:"playback_preferences"`
	State     string  `json:"state" enum:"answered,dismissed,deferred" doc:"deferred asks again on another surface; dismissed stops asking but can still become answered; answered never changes" example:"deferred"`
	Surface   string  `json:"surface,omitempty" enum:"web,phone,tv" doc:"Where the stored state was written; always present on a tip, which is kept per surface" example:"tv"`
	UpdatedAt Instant `json:"updated_at" doc:"When the stored state was written"`
}
type OnboardingTaskList struct {
	Tasks []OnboardingTask `json:"tasks"`
}
type OnboardingTaskListOutput struct{ Body OnboardingTaskList }
type OnboardingTaskOutput struct{ Body OnboardingTask }
type OnboardingTaskInput struct {
	ID   string `path:"id" maxLength:"128" doc:"Task ID: playback_preferences, favorites, watch_history, get_app, or tip.<name> (lowercase letters, digits and underscores)" example:"playback_preferences"`
	Body struct {
		State   string `json:"state" enum:"answered,dismissed,deferred" doc:"The new state. A state weaker than the stored one (deferred after answered or dismissed, dismissed after answered) leaves the stored task unchanged."`
		Surface string `json:"surface,omitempty" enum:"web,phone,tv" doc:"The surface writing the state; required for a tip"`
	}
}

func onboardingTaskOf(task userstore.OnboardingTask) OnboardingTask {
	out := OnboardingTask{ID: task.TaskID, State: task.State, Surface: task.Surface}
	if at := onboardingInstant(task.UpdatedAt); at != nil {
		out.UpdatedAt = *at
	}
	return out
}

func onboardingTag(ctx context.Context, revision int64) EntityTag {
	return RenderETag("onboarding:"+strconv.Itoa(claimsFrom(ctx).UserID)+":"+profileFrom(ctx), onboarding.TourID, revision)
}
func onboardingStateOf(ctx context.Context, p *userstore.OnboardingProgress) *OnboardingStateOutput {
	return &OnboardingStateOutput{ETag: onboardingTag(ctx, p.Revision).String(), Body: OnboardingState{TourID: p.TourID, LastStep: p.LastStep, CompletedAt: onboardingInstant(p.CompletedAt), SkippedAt: onboardingInstant(p.SkippedAt), Done: p.CompletedAt != "" || p.SkippedAt != ""}}
}
func registerOnboarding(reg *Registry) {
	op := func(method, path, id string) Operation {
		return Operation{Operation: humaOp(method, Prefix+"/onboarding"+path, id, "onboarding", "Read or advance the active profile's onboarding tour."), Class: ClassProfileScoped, ServiceBacked: true}
	}
	Register(reg, withOrigins(op(http.MethodGet, "/capabilities", "getOnboardingCapabilities"), grantedCapability), func(_ context.Context, _ *CapabilityInput) (*OnboardingCapabilitiesOutput, error) {
		out := new(OnboardingCapabilitiesOutput)
		out.Body.Available = reg.deps.Onboarding != nil
		out.Body.RevisionGuarded = true
		out.Body.CompactFlow = out.Body.Available
		out.Body.Tasks = out.Body.Available
		return out, nil
	})
	Register(reg, withOrigins(op(http.MethodGet, "/flow", "getOnboardingFlow"), grantedRefusedOnboarding), func(ctx context.Context, in *OnboardingFlowInput) (*OnboardingFlowOutput, error) {
		if reg.deps.Onboarding == nil {
			return nil, unavailable("onboarding")
		}
		if in.Format == onboarding.FormatCompact {
			return reg.compactOnboardingFlow(ctx, in)
		}
		flow, err := reg.deps.Onboarding.ReadOnboardingFlow(ctx, claimsFrom(ctx).UserID, profileFrom(ctx), in.Surface)
		if err != nil {
			return nil, serviceProblem(err)
		}
		return &OnboardingFlowOutput{Body: flow}, nil
	})
	read := op(http.MethodGet, "/state", "getOnboardingState")
	read.Conditional = true
	read.Description = "In demo mode a caller that is not an administrator reads done: true with its own ETag, because demo mode refuses the progress write that would finish the introduction."
	Register(reg, withOrigins(read, grantedRefusedOnboarding), func(ctx context.Context, in *OnboardingStateInput) (*OnboardingStateOutput, error) {
		if reg.deps.Onboarding == nil {
			return nil, unavailable("onboarding")
		}
		// Demo mode refuses the progress write to everyone it restricts, so
		// their introduction could never finish and every launch would show
		// it again. Their state reads as done, from a read that writes
		// nothing (the first read may otherwise record an invitation's skip).
		visitor, p := demoVisitor(ctx, reg.deps.DemoSettings)
		if p != nil {
			return nil, p
		}
		read := reg.deps.Onboarding.ReadOnboardingProgress
		if visitor {
			read = reg.deps.Onboarding.PeekOnboardingProgress
		}
		state, err := read(ctx, claimsFrom(ctx).UserID, profileFrom(ctx))
		if err != nil {
			return nil, serviceProblem(err)
		}
		out := onboardingStateOf(ctx, state)
		tag := onboardingTag(ctx, state.Revision)
		if visitor {
			out.Body.Done = true
			// Its own validator, so one cached before demo mode can't 304.
			tag = RenderETag("onboarding-demo:"+strconv.Itoa(claimsFrom(ctx).UserID)+":"+profileFrom(ctx), onboarding.TourID, state.Revision)
			out.ETag = tag.String()
		}
		if same, p := EvaluateReadPreconditions(in.IfMatch, in.IfNoneMatch, tag); p != nil {
			return nil, p
		} else if same {
			return NotModified(out, tag), nil
		}
		return out, nil
	})
	write := op(http.MethodPut, "/progress", "updateOnboardingProgress")
	write.Guarded = true
	write.RetrySafety = RetrySafetyNonRetryable
	write.DemoRestricted = true
	write.Errors = []int{http.StatusConflict}
	Register(reg, withOrigins(write, grantedRefusedOnboarding), func(ctx context.Context, in *OnboardingProgressInput) (*OnboardingStateOutput, error) {
		svc := reg.deps.Onboarding
		if svc == nil {
			return nil, unavailable("onboarding")
		}
		if in.Body.TourID != onboarding.TourID {
			return nil, NewProblem(TypeConflict, "This tour is no longer current.")
		}
		if in.Body.Completed && in.Body.Skipped {
			return nil, NewProblem(TypeValidationFailed, "Choose completion or skipping, not both.")
		}
		if strings.TrimSpace(in.IfMatch) == "*" {
			return nil, NewProblem(TypeMalformedRequest, "An exact onboarding ETag is required.")
		}
		before, err := svc.ReadOnboardingProgress(ctx, claimsFrom(ctx).UserID, profileFrom(ctx))
		if err != nil {
			return nil, serviceProblem(err)
		}
		if p := EvaluateGuardedPreconditions(in.IfMatch, in.IfNoneMatch, onboardingTag(ctx, before.Revision)); p != nil {
			return nil, p
		}
		state, err := svc.SaveOnboardingProgress(ctx, claimsFrom(ctx).UserID, profileFrom(ctx), in.Body.LastStep, in.Body.Completed, in.Body.Skipped, before.Revision)
		if errors.Is(err, userstore.ErrOnboardingRevision) {
			current, e := svc.ReadOnboardingProgress(ctx, claimsFrom(ctx).UserID, profileFrom(ctx))
			if e != nil {
				return nil, serviceProblem(e)
			}
			return nil, StaleVersionProblem(onboardingTag(ctx, current.Revision))
		}
		if err != nil {
			return nil, serviceProblem(err)
		}
		return onboardingStateOf(ctx, state), nil
	})
	registerOnboardingTasks(reg)
}

func registerOnboardingTasks(reg *Registry) {
	op := func(method, path, id, summary string) Operation {
		return Operation{Operation: humaOp(method, Prefix+"/onboarding"+path, id, "onboarding", summary), Class: ClassProfileScoped, ServiceBacked: true}
	}
	Register(reg, withOrigins(op(http.MethodGet, "/tasks", "listOnboardingTasks", "List the onboarding tasks the active profile has answered, dismissed or deferred."), grantedRefusedOnboarding), func(ctx context.Context, _ *struct{}) (*OnboardingTaskListOutput, error) {
		svc := reg.deps.Onboarding
		if svc == nil {
			return nil, unavailable("onboarding")
		}
		tasks, err := svc.ListOnboardingTasks(ctx, claimsFrom(ctx).UserID, profileFrom(ctx))
		if err != nil {
			return nil, serviceProblem(err)
		}
		out := &OnboardingTaskListOutput{Body: OnboardingTaskList{Tasks: make([]OnboardingTask, 0, len(tasks))}}
		for _, task := range tasks {
			out.Body.Tasks = append(out.Body.Tasks, onboardingTaskOf(task))
		}
		return out, nil
	})
	write := op(http.MethodPut, "/tasks/{id}", "updateOnboardingTask", "Record that the active profile answered, dismissed or deferred an onboarding task. A task never moves to a weaker state; such a write answers with the stored task.")
	// Repeating a write converges: the stored state only grows stronger.
	write.RetrySafety = RetrySafetyNaturalIdempotent
	write.DemoRestricted = true
	// A profile deleted while the write was on its way.
	write.Errors = []int{http.StatusNotFound}
	Register(reg, withOrigins(write, grantedRefusedOnboarding), func(ctx context.Context, in *OnboardingTaskInput) (*OnboardingTaskOutput, error) {
		svc := reg.deps.Onboarding
		if svc == nil {
			return nil, unavailable("onboarding")
		}
		scope, err := onboarding.TaskScope(in.ID, in.Body.Surface)
		switch {
		case errors.Is(err, onboarding.ErrUnknownTask):
			return nil, NewProblem(TypeValidationFailed, validationSummary).
				WithErrors(ProblemError{Location: "path.id", Code: codeInvalid, Detail: "Unknown onboarding task."})
		case errors.Is(err, onboarding.ErrTipSurface):
			return nil, NewProblem(TypeValidationFailed, validationSummary).
				WithErrors(ProblemError{Location: locationBody + ".surface", Code: codeRequired, Detail: "A tip needs the surface it was shown on."})
		}
		task, err := svc.SaveOnboardingTask(ctx, claimsFrom(ctx).UserID, profileFrom(ctx), in.ID, scope, in.Body.State, in.Body.Surface)
		if errors.Is(err, userstore.ErrOnboardingTipLimit) {
			return nil, NewProblem(TypeValidationFailed, "This profile already keeps the most tips it can.")
		}
		if errors.Is(err, userstore.ErrOnboardingProfileGone) {
			return nil, NewProblem(TypeNotFound, "The profile no longer exists.")
		}
		if err != nil {
			return nil, serviceProblem(err)
		}
		return &OnboardingTaskOutput{Body: onboardingTaskOf(*task)}, nil
	})
}

// compactOnboardingFlow answers format=compact. Phone and web prefill the
// sheet with the profile's effective preferences; a TV sheet has none.
func (reg *Registry) compactOnboardingFlow(ctx context.Context, in *OnboardingFlowInput) (*OnboardingFlowOutput, error) {
	var prefs onboarding.CompactPreferences
	if in.Surface != onboarding.SurfaceTV {
		device := handlers.NewDeviceMetadata(in.DeviceID, in.DeviceName, in.DevicePlatform)
		prefs = reg.onboardingPreferences(ctx, device)
	}
	offers := onboarding.CompactOffers{HasTitles: reg.onboardingHasTitles}
	if history := reg.deps.OnboardingWatchHistory; history != nil {
		userID, profileID := claimsFrom(ctx).UserID, profileFrom(ctx)
		offers.WatchHistory = func(ctx context.Context) (string, bool) {
			return history.OnboardingWatchHistoryOffer(ctx, userID, profileID)
		}
	}
	if markers := reg.deps.OnboardingSkipMarkers; markers != nil {
		offers.SkipMarkers = func(ctx context.Context) (bool, bool) {
			intro, recap, err := markers.SkipMarkersPresent(ctx)
			if err != nil {
				slog.WarnContext(ctx, "onboarding: leaving the skip choices out of the compact sheet; checking for intro and recap markers failed", "component", "apiv2", "error", err)
				return false, false
			}
			return intro, recap
		}
	}
	flow, err := reg.deps.Onboarding.ReadCompactOnboardingFlow(ctx, claimsFrom(ctx).UserID, profileFrom(ctx), in.Surface, prefs, offers)
	if err != nil {
		return nil, serviceProblem(err)
	}
	return &OnboardingFlowOutput{Body: flow}, nil
}

// onboardingPreferences resolves the active profile's How you watch choices
// for the compact sheet: audio language, subtitle mode and language, and the
// intro and recap skip settings. Quality is never read: the introduction
// doesn't ask about it. The values are profile-wide (the profile's own, else
// the administrator's default), the scope the sheet writes, so what it shows
// is what a choice changes. When the request names its device, a second read
// marks each key this device overrides, because a profile-wide choice won't
// change what plays here. When the values can't be read, or there is no
// settings service, they are Unavailable: the sheet leaves its settings out
// rather than show defaults a client could write over the stored values.
func (reg *Registry) onboardingPreferences(ctx context.Context, device handlers.DeviceMetadata) onboarding.CompactPreferences {
	unavailable := onboarding.CompactPreferences{Unavailable: true}
	if reg.deps.SettingValues == nil {
		return unavailable
	}
	var prefs onboarding.CompactPreferences
	fields := map[string]*onboarding.CompactPreference{
		onboarding.SettingAudioLanguage:    &prefs.AudioLanguage,
		onboarding.SettingSubtitleMode:     &prefs.SubtitleMode,
		onboarding.SettingSubtitleLanguage: &prefs.SubtitleLanguage,
		onboarding.SettingIntroSkip:        &prefs.IntroSkip,
		onboarding.SettingRecapSkip:        &prefs.RecapSkip,
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	views, err := reg.deps.SettingValues.ResolveEffectiveSettings(ctx, claimsFrom(ctx).UserID, handlers.EffectiveSettingsQuery{
		Keys: keys, ActiveProfileID: profileFrom(ctx), ProfileOnly: true,
	})
	if err != nil {
		// Home still gets the introduction, without its How you watch step.
		slog.WarnContext(ctx, "onboarding: leaving the How you watch step out of the compact sheet; resolving the profile's playback settings failed", "component", "apiv2", "user_id", claimsFrom(ctx).UserID, "profile_id", profileFrom(ctx), "error", err)
		return unavailable
	}
	read := map[string]bool{}
	for _, view := range views {
		pref, ok := fields[view.Key]
		if !ok {
			continue
		}
		value, ok := compactSettingValue(view.Value)
		if !ok {
			continue
		}
		// An original-language alias is the unset Original language choice.
		if view.Key == onboarding.SettingAudioLanguage && mediatrack.IsOriginalLanguagePreference(value) {
			value = ""
		}
		pref.Value = value
		read[view.Key] = true
	}
	if len(read) != len(fields) {
		slog.WarnContext(ctx, "onboarding: leaving the How you watch step out of the compact sheet; a playback setting had no readable value", "component", "apiv2", "user_id", claimsFrom(ctx).UserID, "profile_id", profileFrom(ctx))
		return unavailable
	}
	if device.DeviceID == "" {
		return prefs
	}
	here, err := reg.deps.SettingValues.ResolveEffectiveSettings(ctx, claimsFrom(ctx).UserID, handlers.EffectiveSettingsQuery{
		Keys: keys, ActiveProfileID: profileFrom(ctx), Device: device,
	})
	if err != nil {
		slog.WarnContext(ctx, "onboarding: can't tell whether this device overrides its playback settings", "component", "apiv2", "user_id", claimsFrom(ctx).UserID, "profile_id", profileFrom(ctx), "error", err)
		return prefs
	}
	for _, view := range here {
		if pref, ok := fields[view.Key]; ok && view.Source == string(settingscontract.ScopeProfileDevice) {
			pref.DeviceOverride = true
		}
	}
	return prefs
}

// compactSettingValue spells a resolved setting value as the sheet sends it:
// a string as itself, a boolean as "true" or "false", and null (an unset
// language) as "". Anything else isn't readable.
func compactSettingValue(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", true
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	switch v := value.(type) {
	case nil:
		return "", true
	case string:
		return v, true
	case bool:
		return strconv.FormatBool(v), true
	}
	return "", false
}

// onboardingHasTitles reports whether the active profile can see a title to
// pick as a favorite, the same candidates the favorites picker offers.
func (reg *Registry) onboardingHasTitles(ctx context.Context) bool {
	svc, p := reg.recommendationsService()
	if p != nil {
		return false
	}
	userID, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return false
	}
	// Count only titles the picker can show: hydration drops a candidate
	// that lost its match, poster or visibility since it was ranked, so a
	// positive candidate count alone can offer a picker with nothing in it.
	// Read on past a page that hydration emptied, a bounded number of times.
	filter := handlers.AccessFilterFromContext(ctx, "")
	for page := range onboardingFavoritesPages {
		items, candidates, err := svc.TasteSeedItems(ctx, userID, profileID, filter, onboardingFavoritesPage, page*onboardingFavoritesPage)
		if err != nil {
			return false
		}
		if len(items) > 0 {
			return true
		}
		if candidates < onboardingFavoritesPage {
			return false
		}
	}
	return false
}

// The favorites check reads at most this many pages of this many candidates.
const (
	onboardingFavoritesPage  = 12
	onboardingFavoritesPages = 3
)

func onboardingInstant(raw string) *Instant {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil
	}
	return new(NewInstant(t))
}

func (c OnboardingCapabilitiesOutputBody) capabilityState() string {
	return configuredCapabilityState(c.Available)
}
