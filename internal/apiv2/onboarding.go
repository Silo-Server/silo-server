package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/onboarding"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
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

type OnboardingFlowInput struct {
	Surface string `query:"surface" default:"web" enum:"web,phone,tv"`
	Format  string `query:"format" enum:"compact" doc:"compact returns the one-sheet introduction (a single sheet step) instead of the multi-step tour. Check compact_flow on GET /onboarding/capabilities first."`
	// The sheet's values are profile-wide either way; the device only lets
	// the server mark the keys it overrides (device_override).
	DeviceID       string `header:"X-Silo-Device-Id" maxLength:"128" doc:"The client's stable device identifier. With format=compact the sheet's values are profile-wide, the scope the sheet writes; if the profile's settings can't be read, each value is the spec default instead and its spec carries resolved: false, so a client writes the accepted choice even if it looks unchanged; this header only lets the server mark a setting this device overrides with device_override: true. With the header, an absent device_override means no override was found for that setting on this device; the server also leaves it out when it could not read the device settings, so absence is not proof. Without the header, an absent device_override says nothing about any device" example:"iphone-1"`
	DeviceName     string `header:"X-Silo-Device-Name" maxLength:"120" doc:"Optional display name recorded on the device registry" example:"Living room"`
	DevicePlatform string `header:"X-Silo-Device-Platform" maxLength:"40" doc:"Optional platform recorded on the device registry" example:"iOS"`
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
		var p *Problem
		device := handlers.NewDeviceMetadata(in.DeviceID, in.DeviceName, in.DevicePlatform)
		if prefs, p = reg.onboardingPreferences(ctx, device); p != nil {
			return nil, p
		}
	}
	offers := onboarding.CompactOffers{HasTitles: reg.onboardingHasTitles}
	if history := reg.deps.OnboardingWatchHistory; history != nil {
		userID, profileID := claimsFrom(ctx).UserID, profileFrom(ctx)
		offers.WatchHistory = func(ctx context.Context) (string, bool) {
			return history.OnboardingWatchHistoryOffer(ctx, userID, profileID)
		}
	}
	flow, err := reg.deps.Onboarding.ReadCompactOnboardingFlow(ctx, claimsFrom(ctx).UserID, profileFrom(ctx), in.Surface, prefs, offers)
	if err != nil {
		return nil, serviceProblem(err)
	}
	return &OnboardingFlowOutput{Body: flow}, nil
}

// onboardingPreferences resolves the active profile's quality limit and
// subtitle mode for the compact sheet. The values are profile-wide (the
// profile's own, else the administrator's default), the scope the sheet
// writes, so what it shows is what a choice changes. When the request names
// its device, a second read marks each key this device overrides, because a
// profile-wide choice won't change what plays here. A read that fails leaves
// the keys unresolved: the sheet shows defaults and the client writes the
// accepted choices. Without the settings service the sheet shows its
// defaults the same way.
func (reg *Registry) onboardingPreferences(ctx context.Context, device handlers.DeviceMetadata) (onboarding.CompactPreferences, *Problem) {
	var prefs onboarding.CompactPreferences
	if reg.deps.SettingValues == nil {
		return prefs, nil
	}
	keys := []string{settingskeys.PlaybackPreferredQuality, settingskeys.PlaybackSubtitleMode}
	pick := func(key string) *onboarding.CompactPreference {
		if key == settingskeys.PlaybackPreferredQuality {
			return &prefs.Quality
		}
		return &prefs.SubtitleMode
	}
	views, err := reg.deps.SettingValues.ResolveEffectiveSettings(ctx, claimsFrom(ctx).UserID, handlers.EffectiveSettingsQuery{
		Keys: keys, ActiveProfileID: profileFrom(ctx), ProfileOnly: true,
	})
	if err != nil {
		// The prefill is a convenience. Without it the sheet still opens,
		// each choice at its default and marked unresolved; failing here
		// would leave Home with neither the sheet nor the tour.
		slog.WarnContext(ctx, "onboarding: showing the compact sheet with defaults; resolving the profile's playback settings failed", "component", "apiv2", "user_id", claimsFrom(ctx).UserID, "profile_id", profileFrom(ctx), "error", err)
		return prefs, nil
	}
	for _, view := range views {
		var value string
		// A null or non-string value leaves the sheet's default, unresolved.
		if (view.Key == keys[0] || view.Key == keys[1]) && json.Unmarshal(view.Value, &value) == nil {
			*pick(view.Key) = onboarding.CompactPreference{Value: value, Resolved: true}
		}
	}
	if device.DeviceID == "" {
		return prefs, nil
	}
	here, err := reg.deps.SettingValues.ResolveEffectiveSettings(ctx, claimsFrom(ctx).UserID, handlers.EffectiveSettingsQuery{
		Keys: keys, ActiveProfileID: profileFrom(ctx), Device: device,
	})
	if err != nil {
		slog.WarnContext(ctx, "onboarding: can't tell whether this device overrides its playback settings", "component", "apiv2", "user_id", claimsFrom(ctx).UserID, "profile_id", profileFrom(ctx), "error", err)
		return prefs, nil
	}
	for _, view := range here {
		if (view.Key == keys[0] || view.Key == keys[1]) && view.Source == string(settingscontract.ScopeProfileDevice) {
			pick(view.Key).DeviceOverride = true
		}
	}
	return prefs, nil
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
