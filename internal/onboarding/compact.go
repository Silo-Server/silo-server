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
// The sheet lists them in the introduction's step order, after the playback
// settings (step 1): watch history (step 2), then favorites (step 3).
const (
	ActionFavorites    = "favorites"
	ActionWatchHistory = "watch_history"
)

// CompactOffers says which optional steps the compact introduction offers
// the active profile. A nil function offers nothing.
type CompactOffers struct {
	// HasTitles reports whether the profile can see a title to pick as a
	// favorite; it is consulted only when recommendations are on.
	HasTitles func(context.Context) bool
	// WatchHistory reports whether the profile may bring its watch history
	// in, and the web route that starts it. History import offers it.
	WatchHistory func(context.Context) (route string, offered bool)
	// SkipMarkers reports whether the server has intro and recap markers, so
	// the How you watch step offers to skip them. Without markers there is
	// nothing to skip, and the choice is left out.
	SkipMarkers func(context.Context) (intro, recap bool)
}

// SheetAction is one optional action under the compact sheet. Route is the
// web route that performs it; native clients open their own screen by ID.
type SheetAction struct {
	ID    string `json:"id"`
	Route string `json:"route,omitempty"`
}

// CompactPreference is one of the profile's playback preferences as the
// sheet shows it.
type CompactPreference struct {
	// Value is the profile-wide value (profile scope, else the
	// administrator's default, else the contract default), the scope the
	// sheet writes. Empty means unset: the spec's default, or for a language
	// its unset choice (Original language, no subtitle language).
	Value string
	// DeviceOverride is true when the requesting device has its own value
	// for the key, which a profile-wide choice doesn't change.
	DeviceOverride bool
}

// CompactPreferences are the profile's choices the How you watch step
// (step 1) shows: audio language, subtitle mode and language, and whether
// intros and recaps are skipped. Quality is deliberately absent: the
// introduction never asks about it, so nobody is nudged off Auto.
// Unavailable means they couldn't be read: the sheet then leaves its
// settings out, so a client shows no step 1 and writes nothing over a
// stored value it never saw.
type CompactPreferences struct {
	AudioLanguage    CompactPreference
	SubtitleMode     CompactPreference
	SubtitleLanguage CompactPreference
	IntroSkip        CompactPreference
	RecapSkip        CompactPreference
	Unavailable      bool
}

// CompactFlowFor returns the one-step compact introduction for a surface.
// Phone and web get the How you watch choices prefilled with the profile's
// effective values, the optional actions in step order, the admin welcome
// message and whether it must be acknowledged. TV gets the welcome message
// and whether to mention favorites.
func CompactFlowFor(ctx context.Context, gates Gates, surface string, prefs CompactPreferences, offers CompactOffers) Flow {
	recommendations := gates.enabled(ctx, gateRecommendations)
	sheet := Step{ID: StepIDIntroduction, Kind: KindSheet, WelcomeMessage: new("")}
	if surface == SurfaceTV {
		sheet.FavoritesHint = new(recommendations)
		return Flow{Version: Version, TourID: TourID, Steps: []Step{sheet}}
	}
	sheet.RequireAck = new(false)
	if !prefs.Unavailable {
		sheet.Settings = howYouWatchSettings(ctx, prefs, offers)
	}
	sheet.Actions = []SheetAction{}
	if offers.WatchHistory != nil {
		if route, ok := offers.WatchHistory(ctx); ok {
			sheet.Actions = append(sheet.Actions, SheetAction{ID: ActionWatchHistory, Route: route})
		}
	}
	if recommendations && offers.HasTitles != nil && offers.HasTitles(ctx) {
		sheet.Actions = append(sheet.Actions, SheetAction{ID: ActionFavorites, Route: tasteSeedRoute})
	}
	return Flow{Version: Version, TourID: TourID, Steps: []Step{sheet}}
}

// howYouWatchSettings are step 1's specs: the languages and subtitles, then
// a skip switch for each kind of marker the server has.
func howYouWatchSettings(ctx context.Context, prefs CompactPreferences, offers CompactOffers) []SettingSpec {
	settings := []SettingSpec{
		withValue(audioLanguageSetting(), prefs.AudioLanguage),
		withValue(subtitleSetting(), prefs.SubtitleMode),
		withValue(subtitleLanguageSetting(), prefs.SubtitleLanguage),
	}
	if offers.SkipMarkers == nil {
		return settings
	}
	intro, recap := offers.SkipMarkers(ctx)
	if intro {
		settings = append(settings, withValue(introSkipSetting(), prefs.IntroSkip))
	}
	if recap {
		settings = append(settings, withValue(recapSkipSetting(), prefs.RecapSkip))
	}
	return settings
}

// The sheet writes the canonical settings playback reads, through
// PUT /settings/values/{key} at profile scope. The legacy profile columns
// the full tour writes are not what playback resolves.
const (
	SettingAudioLanguage    = "playback.audio_language"
	SettingSubtitleMode     = "playback.subtitle_mode"
	SettingSubtitleLanguage = "playback.subtitle_language"
	// SettingIntroSkip is the intro skip mode, which replaced the deprecated
	// playback.auto_skip_intro boolean (always is what true meant).
	SettingIntroSkip = "playback.intro_skip_mode"
	SettingRecapSkip = "playback.auto_skip_recap"
)

// Controls the compact sheet uses beyond the tour's segmented and select.
const (
	// ControlLanguage is a language picker over the settings manifest's
	// option set named by option_set, plus an unset choice named by
	// unset_label. An unset value is absent.
	ControlLanguage = "language"
	// ControlToggle is a switch between a spec's two options: the first is
	// off, the second is on. A value that is neither shows as off and is
	// kept unless the person turns the switch on.
	ControlToggle = "toggle"
)

func audioLanguageSetting() SettingSpec {
	return SettingSpec{
		Target: TargetSetting, Key: SettingAudioLanguage, Control: ControlLanguage,
		OptionSet: "playback_audio_languages", UnsetLabel: "Original language",
	}
}

func subtitleLanguageSetting() SettingSpec {
	return SettingSpec{
		Target: TargetSetting, Key: SettingSubtitleLanguage, Control: ControlLanguage,
		OptionSet: "playback_subtitle_languages", UnsetLabel: "None",
	}
}

func subtitleSetting() SettingSpec {
	spec := tourSetting(stepIDSubtitles)
	spec.Target, spec.Key = TargetSetting, SettingSubtitleMode
	spec.Options = append([]SettingOption(nil), spec.Options...)
	return spec
}

func introSkipSetting() SettingSpec {
	return SettingSpec{
		Target: TargetSetting, Key: SettingIntroSkip, Control: ControlToggle, Label: "Skip intros",
		Options: []SettingOption{{Value: "ask", Label: "Ask to skip"}, {Value: "always", Label: "Skip automatically"}},
		Default: "ask",
	}
}

func recapSkipSetting() SettingSpec {
	return SettingSpec{
		Target: TargetSetting, Key: SettingRecapSkip, Control: ControlToggle, Label: "Skip recaps",
		Options: []SettingOption{{Value: "false", Label: "Off"}, {Value: "true", Label: "On"}},
		Default: "false",
	}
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

// withValue prefills a spec. An empty value means the default (a language
// stays unset). A select value the spec doesn't offer is added as an option,
// so the sheet shows the profile's real choice instead of selecting nothing;
// a toggle keeps its two options and shows any other value as off.
func withValue(spec SettingSpec, pref CompactPreference) SettingSpec {
	spec.DeviceOverride = pref.DeviceOverride
	value := pref.Value
	if value == "" {
		value = spec.Default
	}
	spec.Value = value
	if spec.Control == ControlLanguage || spec.Control == ControlToggle || value == "" {
		return spec
	}
	for _, option := range spec.Options {
		if option.Value == value {
			return spec
		}
	}
	spec.Options = append(append([]SettingOption(nil), spec.Options...), SettingOption{Value: value, Label: value})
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
	tipTaskID = regexp.MustCompile(`^tip\.[a-z0-9_]{1,64}$`)
	// ErrUnknownTask is an ID that is neither a fixed task nor a well-formed tip.
	ErrUnknownTask = errors.New("unknown onboarding task")
	// ErrTipSurface is a tip written without a surface.
	ErrTipSurface = errors.New("a tip needs a surface")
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
