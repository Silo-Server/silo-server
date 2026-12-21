// Package onboarding owns the server-driven first-run tour: an ordered step
// manifest filtered per server (features that are off never produce a step)
// and per surface (a TV can't type), plus per-profile completion state in
// the user store. Clients render step kinds they know and skip the rest,
// which is what lets the server add a stop without three app-store releases.
//
// Design: docs/architecture/invitations-onboarding.md
package onboarding

import "context"

// Version is the manifest contract version. Bump only for breaking changes
// to the step envelope itself; new step kinds are NOT breaking (clients skip
// unknown kinds by contract).
const Version = 1

// TourID identifies the current tour's content generation. A profile that
// completed this tour is never re-prompted for it; shipping a materially
// different tour later means minting a new ID.
const TourID = "core-2026-07"

// Surfaces a client can request the flow for.
const (
	SurfaceWeb   = "web"
	SurfacePhone = "phone"
	SurfaceTV    = "tv"
)

// Step kinds. Clients switch on these and silently skip unknown values.
const (
	KindWelcome       = "welcome"
	KindFeatureCard   = "feature_card"
	KindSettingChoice = "setting_choice"
	KindHandoff       = "handoff"
	// KindSheet (compact.go) is served only with format=compact.
)

// Gate names steps may reference (see Gates).
const (
	gateRequests        = "requests"
	gateWatchTogether   = "watch_together"
	gateAudiobooks      = "audiobooks"
	gateRecommendations = "recommendations"
	gateNotifications   = "notifications"
	gateCalendar        = "calendar"
	gateJellyfinCompat  = "jellyfin_compat"
)

// Setting targets: which existing API a setting_choice writes through.
const (
	TargetProfileField  = "profile_field"
	TargetSetting       = "setting"
	TargetDeviceSetting = "device_setting"
)

// Step is one stop in the tour.
type Step struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
	// Illustration is a client-side asset key; the server never sends URLs.
	Illustration string `json:"illustration,omitempty"`
	// Setting is present on setting_choice steps.
	Setting *SettingSpec `json:"setting,omitempty"`
	// Route is a client route for feature_card actions and handoff steps.
	Route string `json:"route,omitempty"`
	// ActionLabel labels the optional feature_card route action.
	ActionLabel string `json:"action_label,omitempty"`
	// Links are external URLs (store listings, docs) rendered as outbound
	// buttons. Additive: clients that predate the field ignore it.
	Links []StepLink `json:"links,omitempty"`

	// The fields below appear only on the compact flow's sheet step.
	// Settings are the playback choices, each with the profile's value.
	Settings []SettingSpec `json:"settings,omitempty"`
	// Actions lists the introduction's optional steps on phone and web, in
	// step order; an empty list means none.
	Actions []SheetAction `json:"actions,omitzero" doc:"Phone and web only: the introduction's optional steps, in the order to show them after the playback settings (step 1): watch_history (Bring your watch history), then favorites (Pick favorites). Each is present only when this profile is offered it; route is the web route that performs it, and native clients open their own screen by id. An empty list means only the playback settings are shown."`
	// WelcomeMessage is the administrator's welcome text, empty when unset.
	WelcomeMessage *string `json:"welcome_message,omitempty"`
	// RequireAck asks phone and web to offer no Skip, so the welcome is
	// acknowledged with Start watching.
	RequireAck *bool `json:"require_ack,omitempty"`
	// FavoritesHint tells a TV whether to mention that favorites shape
	// suggestions.
	FavoritesHint *bool `json:"favorites_hint,omitempty"`

	// needsInput marks steps unsuitable for 10-foot surfaces.
	needsInput bool
	// webOnly marks steps that only make sense in a browser (e.g. "install
	// the apps" — pointless inside the app it advertises).
	webOnly bool
	// gate names the feature flag that must be on; empty = always shown.
	gate string
}

// StepLink is one outbound link on a step.
type StepLink struct {
	Label string `json:"label"`
	URL   string `json:"url" format:"uri"`
}

// SettingSpec describes the control a setting_choice renders and where the
// chosen value is written. Target selects the API: profile_field goes
// through PATCH /profiles/{id}, setting through PUT /settings/values/{key},
// device_setting through PUT /settings/device/{key}.
type SettingSpec struct {
	Target  string          `json:"target"`
	Key     string          `json:"key"`
	Control string          `json:"control" doc:"segmented, select or toggle; the compact sheet also uses language. A toggle switches between its two options, off first and on second. A language control picks from the settings manifest's option set named by option_set, plus an unset choice named by unset_label"` // "segmented" | "toggle" | "select" | "language"
	Options []SettingOption `json:"options,omitempty"`
	Default string          `json:"default,omitempty"`
	// Label annotates toggle controls.
	Label string `json:"label,omitempty"`
	// Value is the profile's current choice, sent on the compact sheet.
	Value string `json:"value,omitempty" doc:"Compact sheet: the profile's current choice. Absent on a language control means unset (its unset_label choice). On a toggle, any value other than its second option shows as off"`
	// OptionSet names the settings manifest option set a language control
	// picks from.
	OptionSet string `json:"option_set,omitempty" doc:"Compact sheet, language controls: the settings manifest option set (suggested_options) to offer, such as playback_audio_languages"`
	// UnsetLabel names a language control's unset choice.
	UnsetLabel string `json:"unset_label,omitempty" doc:"Compact sheet, language controls: the English name of the unset choice (Original language for audio, None for subtitles). Clients show their own translation; writing it clears the profile's value (null)"`
	// DeviceOverride is true, on the compact sheet, when the requesting
	// device keeps its own value for the key, which a profile-wide choice
	// doesn't change; absent otherwise.
	DeviceOverride bool `json:"device_override,omitempty"`
}

// SettingOption is one choice of a segmented/select control.
type SettingOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// Flow is the response of GET /onboarding/flow.
type Flow struct {
	Version int    `json:"version"`
	TourID  string `json:"tour_id"`
	Steps   []Step `json:"steps"`
}

// Gates reports which optional server features are on. Each check is
// consulted at request time so admin toggles apply without a restart; a nil
// check means "off".
type Gates struct {
	Requests        func(ctx context.Context) bool
	WatchTogether   func(ctx context.Context) bool
	Audiobooks      func(ctx context.Context) bool
	Recommendations func(ctx context.Context) bool
	Notifications   func(ctx context.Context) bool
	Calendar        func(ctx context.Context) bool
	JellyfinCompat  func(ctx context.Context) bool
}

func (g Gates) enabled(ctx context.Context, gate string) bool {
	check := map[string]func(context.Context) bool{
		gateRequests:        g.Requests,
		gateWatchTogether:   g.WatchTogether,
		gateAudiobooks:      g.Audiobooks,
		gateRecommendations: g.Recommendations,
		gateNotifications:   g.Notifications,
		gateCalendar:        g.Calendar,
		gateJellyfinCompat:  g.JellyfinCompat,
	}[gate]
	if check == nil {
		return false
	}
	return check(ctx)
}

// FlowFor returns the ordered steps for one surface with gated and
// unsuitable steps removed. noRequests drops the requests step for a profile
// that may not request: a child profile, or one the household manager
// blocked from requests.
func FlowFor(ctx context.Context, gates Gates, surface string, noRequests bool) Flow {
	// Steps behind the same gate must see the same setting for this flow.
	enabled := make(map[string]bool)
	steps := make([]Step, 0, len(tourSteps))
	for _, step := range tourSteps {
		if step.gate != "" {
			if _, checked := enabled[step.gate]; !checked {
				enabled[step.gate] = gates.enabled(ctx, step.gate)
			}
			if !enabled[step.gate] {
				continue
			}
		}
		if surface == SurfaceTV && step.needsInput {
			continue
		}
		if surface != SurfaceWeb && step.webOnly {
			continue
		}
		if noRequests && step.gate == gateRequests {
			continue
		}
		steps = append(steps, step)
	}
	return Flow{Version: Version, TourID: TourID, Steps: steps}
}
