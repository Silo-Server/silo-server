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
	// sheet writes, as stored: a limit doesn't change it. Empty means the
	// spec's default.
	Value string
	// Max is the highest value a limit lets the profile play, or empty.
	Max string
	// DeviceOverride is true when the requesting device has its own value
	// for the key, which a profile-wide choice doesn't change.
	DeviceOverride bool
}

// CompactPreferences are the profile's quality limit
// (playback.preferred_quality) and subtitle mode (playback.subtitle_mode).
// Unavailable means they couldn't be read: the sheet then leaves its
// settings out, so a client shows no playback step and writes nothing over
// a stored value it never saw.
type CompactPreferences struct {
	Quality      CompactPreference
	SubtitleMode CompactPreference
	Unavailable  bool
}

// CompactFlowFor returns the one-step compact introduction for a surface.
// Phone and web get the quality and subtitle choices prefilled with the
// profile's effective values, the optional actions in step order, the admin
// welcome message and whether it must be acknowledged. TV gets the welcome
// message and whether to mention favorites.
func CompactFlowFor(ctx context.Context, gates Gates, surface string, prefs CompactPreferences, offers CompactOffers) Flow {
	recommendations := gates.enabled(ctx, gateRecommendations)
	sheet := Step{ID: StepIDIntroduction, Kind: KindSheet, WelcomeMessage: new("")}
	if surface == SurfaceTV {
		sheet.FavoritesHint = new(recommendations)
		return Flow{Version: Version, TourID: TourID, Steps: []Step{sheet}}
	}
	sheet.RequireAck = new(false)
	if !prefs.Unavailable {
		sheet.Settings = []SettingSpec{
			withValue(qualitySetting(), prefs.Quality),
			withValue(subtitleSetting(), prefs.SubtitleMode),
		}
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

// The sheet writes the canonical settings playback reads, through
// PUT /settings/values/{key} at profile scope. The legacy profile columns
// the full tour writes are not what playback resolves.
const (
	settingPreferredQuality = "playback.preferred_quality"
	settingSubtitleMode     = "playback.subtitle_mode"
)

// playback.preferred_quality values the sheet offers.
const (
	quality720p  = "720p"
	quality1080p = "1080p"
	quality2160p = "2160p"
)

// qualityLabels names every playback.preferred_quality value, so a stored
// value the sheet doesn't offer still shows as itself.
var qualityLabels = map[string]string{
	valueAuto: "Auto", "480p": "480p", quality720p: quality720p, quality1080p: quality1080p, quality2160p: "4K", "original": "Original quality",
}

func qualitySetting() SettingSpec {
	return SettingSpec{
		Target:  TargetSetting,
		Key:     settingPreferredQuality,
		Control: "segmented",
		Options: []SettingOption{
			{Value: valueAuto, Label: qualityLabels[valueAuto]},
			{Value: quality720p, Label: qualityLabels[quality720p]},
			{Value: quality1080p, Label: qualityLabels[quality1080p]},
			{Value: quality2160p, Label: qualityLabels[quality2160p]},
		},
		Default: valueAuto,
	}
}

func subtitleSetting() SettingSpec {
	spec := tourSetting(stepIDSubtitles)
	spec.Target, spec.Key = TargetSetting, settingSubtitleMode
	spec.Options = append([]SettingOption(nil), spec.Options...)
	return spec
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

// withValue prefills a spec. An empty value means the default; a value the
// spec doesn't offer is added as an option, so the sheet shows the profile's
// real choice instead of selecting nothing.
func withValue(spec SettingSpec, pref CompactPreference) SettingSpec {
	spec.DeviceOverride = pref.DeviceOverride
	spec.Max = pref.Max
	value := pref.Value
	if value == "" {
		value = spec.Default
	}
	spec.Value = value
	for _, option := range spec.Options {
		if option.Value == value {
			return spec
		}
	}
	label := qualityLabels[value]
	if spec.Key != settingPreferredQuality || label == "" {
		label = value
	}
	spec.Options = append(append([]SettingOption(nil), spec.Options...), SettingOption{Value: value, Label: label})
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
