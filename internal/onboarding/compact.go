package onboarding

import (
	"context"
	"errors"
	"regexp"
)

// FormatCompact selects the one-sheet introduction on GET /onboarding/flow.
const FormatCompact = "compact"

// KindSheet is the compact introduction: one screen with the welcome line,
// the playback choices and optional actions on phone and web, or the
// welcome text alone on TV.
const KindSheet = "sheet"

// StepIDIntroduction is the compact flow's only step.
const StepIDIntroduction = "introduction"

// Sheet action IDs. Each is present only when it is allowed for the profile.
const (
	ActionFavorites = "favorites"
	// ActionWatchHistory is reserved for history import; the compact flow
	// does not offer it yet.
	ActionWatchHistory = "watch_history"
)

// SheetAction is one optional action under the compact sheet. Route is the
// web route that performs it; native clients open their own screen by ID.
type SheetAction struct {
	ID    string `json:"id"`
	Route string `json:"route,omitempty"`
}

// CompactProfile is what the compact flow reads from the active profile.
type CompactProfile struct {
	QualityPreference string
	SubtitleMode      string
}

// CompactFlowFor returns the one-step compact introduction for a surface.
// Phone and web get the quality and subtitle choices prefilled with the
// profile's values, the optional actions, the admin welcome message and
// whether it must be acknowledged. TV gets the welcome message and whether
// to mention favorites. hasTitles reports whether the profile can see any
// title to pick as a favorite; it is consulted only when recommendations
// are on, and a nil check means no titles.
func CompactFlowFor(ctx context.Context, gates Gates, surface string, profile CompactProfile, hasTitles func(context.Context) bool) Flow {
	recommendations := gates.enabled(ctx, gateRecommendations)
	sheet := Step{ID: StepIDIntroduction, Kind: KindSheet, WelcomeMessage: new("")}
	if surface == SurfaceTV {
		sheet.FavoritesHint = new(recommendations)
		return Flow{Version: Version, TourID: TourID, Steps: []Step{sheet}}
	}
	sheet.RequireAck = new(false)
	sheet.Settings = []SettingSpec{
		withValue(tourSetting(StepIDPlaybackQuality), profile.QualityPreference),
		withValue(tourSetting(stepIDSubtitles), profile.SubtitleMode),
	}
	sheet.Actions = []SheetAction{}
	if recommendations && hasTitles != nil && hasTitles(ctx) {
		sheet.Actions = append(sheet.Actions, SheetAction{ID: ActionFavorites, Route: tasteSeedRoute})
	}
	return Flow{Version: Version, TourID: TourID, Steps: []Step{sheet}}
}

// tourSetting returns a copy of a tour step's setting so the compact sheet
// offers the same choices as the full tour.
func tourSetting(stepID string) SettingSpec {
	for _, step := range tourSteps {
		if step.ID == stepID && step.Setting != nil {
			return *step.Setting
		}
	}
	panic("onboarding: tour has no setting step " + stepID)
}

func withValue(spec SettingSpec, value string) SettingSpec {
	spec.Value = value
	if spec.Value == "" {
		spec.Value = spec.Default
	}
	return spec
}

// Onboarding task IDs. tip.<name> tasks are scoped to a surface.
const (
	TaskPlaybackPreferences = "playback_preferences"
	TaskFavorites           = "favorites"
	TaskWatchHistory        = "watch_history"
	TaskGetApp              = "get_app"
	TaskTipPrefix           = "tip."
)

// MaxTipTasks bounds how many tip rows one profile keeps, so a client can't
// grow the table without limit by inventing tip names.
const MaxTipTasks = 100

var (
	tipTaskID = regexp.MustCompile(`^tip\.[a-z][a-z0-9_]{0,63}$`)
	// ErrUnknownTask is an ID that is neither a fixed task nor a well-formed tip.
	ErrUnknownTask = errors.New("unknown onboarding task")
	// ErrTipSurface is a tip written without a surface.
	ErrTipSurface = errors.New("a tip needs a surface")
	// ErrTooManyTips is a new tip for a profile that already keeps MaxTipTasks.
	ErrTooManyTips = errors.New("too many onboarding tips")
)

// IsTip reports whether a task ID names a surface tip.
func IsTip(id string) bool { return tipTaskID.MatchString(id) }

// TaskScope validates a task ID and returns the scope it is stored under:
// the surface for a tip, empty for every other task. surface must already
// be one of web, phone or tv, or empty.
func TaskScope(id, surface string) (string, error) {
	switch id {
	case TaskPlaybackPreferences, TaskFavorites, TaskWatchHistory, TaskGetApp:
		return "", nil
	}
	if !IsTip(id) {
		return "", ErrUnknownTask
	}
	if surface == "" {
		return "", ErrTipSurface
	}
	return surface, nil
}
