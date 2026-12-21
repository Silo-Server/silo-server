package onboarding

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func resolved(value string) CompactPreference {
	return CompactPreference{Value: value}
}

func compactGates(recommendations bool) Gates {
	on := func(context.Context) bool { return true }
	return Gates{
		Requests:        on,
		WatchTogether:   on,
		Notifications:   on,
		JellyfinCompat:  on,
		Recommendations: func(context.Context) bool { return recommendations },
	}
}

func sheetOf(t *testing.T, flow Flow) Step {
	t.Helper()
	if flow.TourID != TourID || len(flow.Steps) != 1 || flow.Steps[0].Kind != KindSheet {
		t.Fatalf("compact flow = %+v, want one sheet step on %s", flow, TourID)
	}
	return flow.Steps[0]
}

// keysOf lists a sheet's setting keys in order.
func keysOf(specs []SettingSpec) []string {
	keys := make([]string, 0, len(specs))
	for _, spec := range specs {
		keys = append(keys, spec.Key)
	}
	return keys
}

// Phone and web get the How you watch choices with the profile's values and
// never quality; TV gets only the welcome text and the favorites hint.
func TestCompactFlowPerSurface(t *testing.T) {
	profile := CompactPreferences{AudioLanguage: resolved("ja"), SubtitleMode: resolved(""), SubtitleLanguage: resolved("en")}
	for _, surface := range []string{SurfaceWeb, SurfacePhone} {
		sheet := sheetOf(t, CompactFlowFor(t.Context(), compactGates(true), surface, profile, CompactOffers{}))
		if sheet.WelcomeMessage == nil || *sheet.WelcomeMessage != "" || sheet.RequireAck == nil || *sheet.RequireAck {
			t.Errorf("%s: welcome_message %v require_ack %v, want empty and false", surface, sheet.WelcomeMessage, sheet.RequireAck)
		}
		if sheet.FavoritesHint != nil {
			t.Errorf("%s: favorites_hint is for TV only", surface)
		}
		want := []string{SettingAudioLanguage, SettingSubtitleMode, SettingSubtitleLanguage}
		if got := keysOf(sheet.Settings); !slices.Equal(got, want) {
			t.Fatalf("%s: settings keys = %v, want %v (no quality)", surface, got, want)
		}
		audio, mode, language := sheet.Settings[0], sheet.Settings[1], sheet.Settings[2]
		if audio.Value != "ja" || audio.Control != ControlLanguage || audio.OptionSet != "playback_audio_languages" || audio.UnsetLabel != "Original language" || audio.Target != TargetSetting {
			t.Errorf("%s: audio = %+v, want a ja language picker over playback_audio_languages", surface, audio)
		}
		if mode.Value != valueAuto || mode.Target != TargetSetting {
			t.Errorf("%s: subtitle mode = %+v, want the default auto", surface, mode)
		}
		if language.Value != "en" || language.Control != ControlLanguage || language.OptionSet != "playback_subtitle_languages" || language.UnsetLabel != "None" {
			t.Errorf("%s: subtitle language = %+v, want an en language picker over playback_subtitle_languages", surface, language)
		}
		if sheet.Actions == nil {
			t.Errorf("%s: actions must be a list, even when empty", surface)
		}
	}
	tv := sheetOf(t, CompactFlowFor(t.Context(), compactGates(true), SurfaceTV, profile, CompactOffers{HasTitles: func(context.Context) bool { return true }}))
	if tv.WelcomeMessage == nil || tv.FavoritesHint == nil || !*tv.FavoritesHint {
		t.Errorf("tv: welcome_message %v favorites_hint %v, want both present and the hint on", tv.WelcomeMessage, tv.FavoritesHint)
	}
	if tv.Settings != nil || tv.Actions != nil || tv.RequireAck != nil {
		t.Errorf("tv sheet = %+v, want no settings, actions or require_ack", tv)
	}
	tvOff := sheetOf(t, CompactFlowFor(t.Context(), compactGates(false), SurfaceTV, profile, CompactOffers{}))
	if tvOff.FavoritesHint == nil || *tvOff.FavoritesHint {
		t.Errorf("tv without recommendations: favorites_hint %v, want false", tvOff.FavoritesHint)
	}
}

// An unset language is sent without a value, so a client selects its unset
// choice (Original language, no subtitle language).
func TestCompactFlowUnsetLanguagesHaveNoValue(t *testing.T) {
	sheet := sheetOf(t, CompactFlowFor(t.Context(), compactGates(false), SurfaceWeb, CompactPreferences{}, CompactOffers{}))
	for _, spec := range []SettingSpec{sheet.Settings[0], sheet.Settings[2]} {
		if spec.Value != "" || len(spec.Options) != 0 {
			t.Errorf("%s = %+v, want no value and no options", spec.Key, spec)
		}
	}
}

// Skipping intros and recaps is offered only for the kinds of marker the
// server has: without markers there is nothing to skip.
func TestCompactFlowOffersSkipsOnlyWithMarkers(t *testing.T) {
	prefs := CompactPreferences{IntroSkip: resolved("always"), RecapSkip: resolved("")}
	for _, tc := range []struct {
		intro, recap bool
		want         []string
	}{
		{false, false, nil},
		{true, false, []string{SettingIntroSkip}},
		{false, true, []string{SettingRecapSkip}},
		{true, true, []string{SettingIntroSkip, SettingRecapSkip}},
	} {
		markers := func(context.Context) (bool, bool) { return tc.intro, tc.recap }
		sheet := sheetOf(t, CompactFlowFor(t.Context(), compactGates(false), SurfaceWeb, prefs, CompactOffers{SkipMarkers: markers}))
		if got := keysOf(sheet.Settings)[3:]; !slices.Equal(got, tc.want) && (len(got) != 0 || len(tc.want) != 0) {
			t.Errorf("intro %t recap %t: skip settings = %v, want %v", tc.intro, tc.recap, got, tc.want)
		}
		for _, spec := range sheet.Settings[3:] {
			if spec.Control != ControlToggle || len(spec.Options) != 2 || spec.Label == "" {
				t.Errorf("%s = %+v, want a labeled toggle with off and on", spec.Key, spec)
			}
			want := map[string]string{SettingIntroSkip: "always", SettingRecapSkip: "false"}[spec.Key]
			if spec.Value != want {
				t.Errorf("%s value = %q, want %q", spec.Key, spec.Value, want)
			}
		}
	}
	// TV is unchanged, and unreadable settings leave the skips out too.
	markers := func(context.Context) (bool, bool) { return true, true }
	if tv := sheetOf(t, CompactFlowFor(t.Context(), compactGates(false), SurfaceTV, prefs, CompactOffers{SkipMarkers: markers})); tv.Settings != nil {
		t.Errorf("tv settings = %+v, want none", tv.Settings)
	}
	if sheet := sheetOf(t, CompactFlowFor(t.Context(), compactGates(false), SurfaceWeb, CompactPreferences{Unavailable: true}, CompactOffers{SkipMarkers: markers})); sheet.Settings != nil {
		t.Errorf("unreadable settings = %+v, want none", sheet.Settings)
	}
}

// Pick favorites needs recommendations and at least one title; titles are
// counted only when recommendations are on.
func TestCompactFlowFavoritesAction(t *testing.T) {
	for _, tc := range []struct {
		recommendations, titles, want bool
	}{{true, true, true}, {true, false, false}, {false, true, false}} {
		asked := false
		hasTitles := func(context.Context) bool { asked = true; return tc.titles }
		sheet := sheetOf(t, CompactFlowFor(t.Context(), compactGates(tc.recommendations), SurfaceWeb, CompactPreferences{}, CompactOffers{HasTitles: hasTitles}))
		got := len(sheet.Actions) == 1 && sheet.Actions[0].ID == ActionFavorites && sheet.Actions[0].Route == tasteSeedRoute
		if got != tc.want || (len(sheet.Actions) > 0 && !got) {
			t.Errorf("recommendations %t titles %t: actions = %+v, want favorites %t", tc.recommendations, tc.titles, sheet.Actions, tc.want)
		}
		if !tc.recommendations && asked {
			t.Errorf("titles were counted with recommendations off")
		}
	}
}

// Child profiles never get Requests or history import, whatever is on.
func TestCompactFlowOffersChildrenNoRequestsOrHistory(t *testing.T) {
	for _, surface := range []string{SurfaceWeb, SurfacePhone, SurfaceTV} {
		sheet := sheetOf(t, CompactFlowFor(t.Context(), compactGates(true), surface, CompactPreferences{}, CompactOffers{HasTitles: func(context.Context) bool { return true }}))
		for _, action := range sheet.Actions {
			if action.ID == ActionWatchHistory || action.ID == StepIDRequests {
				t.Errorf("%s: compact sheet offers %q", surface, action.ID)
			}
		}
	}
}

func TestTaskScope(t *testing.T) {
	for _, tc := range []struct {
		id, surface, scope string
		err                error
	}{
		{TaskPlaybackPreferences, "tv", "", nil},
		{TaskFavorites, "", "", nil},
		{TaskWatchHistory, "phone", "", nil},
		{TaskGetApp, "web", "", nil},
		{"tip.requests_after_empty_search", "web", "web", nil},
		{"tip.requests_after_empty_search", "", "", ErrTipSurface},
		{"tip.", "web", "", ErrUnknownTask},
		{"tip.4k_streams", "phone", "phone", nil},
		{"tip." + strings.Repeat("a", 64), "web", "web", nil},
		{"tip." + strings.Repeat("a", 65), "web", "", ErrUnknownTask},
		{"tip.Upper", "web", "", ErrUnknownTask},
		{"tip.a.b", "web", "", ErrUnknownTask},
		{"tour", "", "", ErrUnknownTask},
		{"", "", "", ErrUnknownTask},
	} {
		scope, err := TaskScope(tc.id, tc.surface)
		if scope != tc.scope || !errors.Is(err, tc.err) {
			t.Errorf("TaskScope(%q, %q) = %q, %v; want %q, %v", tc.id, tc.surface, scope, err, tc.scope, tc.err)
		}
	}
}

// A stored subtitle mode the sheet doesn't offer (a legacy mode) is added as
// an option, so the sheet shows the profile's real choice. A toggle keeps its
// two options and carries any other value (intro skip "never") as it is.
func TestCompactFlowShowsStoredValuesItDoesNotOffer(t *testing.T) {
	markers := func(context.Context) (bool, bool) { return true, false }
	sheet := sheetOf(t, CompactFlowFor(t.Context(), compactGates(false), SurfaceWeb, CompactPreferences{SubtitleMode: resolved("forced_only"), IntroSkip: resolved("never")}, CompactOffers{SkipMarkers: markers}))
	mode := sheet.Settings[1]
	if last := mode.Options[len(mode.Options)-1]; mode.Value != "forced_only" || last.Value != "forced_only" {
		t.Errorf("subtitle mode: value %q, options %+v; want forced_only offered", mode.Value, mode.Options)
	}
	if skip := sheet.Settings[3]; skip.Value != "never" || len(skip.Options) != 2 {
		t.Errorf("intro skip = %+v, want never kept with its two options", skip)
	}
	// The tour's own options are untouched.
	if tour := tourSetting(stepIDSubtitles); len(tour.Options) != 3 {
		t.Errorf("tour subtitle options = %+v", tour.Options)
	}
}

// A device's own value is marked on its spec, and stays absent in the common
// case.
func TestCompactFlowMarksDeviceValues(t *testing.T) {
	sheet := sheetOf(t, CompactFlowFor(t.Context(), compactGates(false), SurfaceWeb, CompactPreferences{
		AudioLanguage: CompactPreference{Value: "fr", DeviceOverride: true},
	}, CompactOffers{}))
	audio, subtitles := sheet.Settings[0], sheet.Settings[1]
	if audio.Value != "fr" || !audio.DeviceOverride {
		t.Errorf("audio = %+v, want fr and the device override", audio)
	}
	if subtitles.DeviceOverride || subtitles.Value != valueAuto {
		t.Errorf("subtitles = %+v, want the default with no device override", subtitles)
	}
}

// Settings that couldn't be read are left out rather than shown at their
// defaults, which a client could write over the stored values.
func TestCompactFlowLeavesOutUnreadableSettings(t *testing.T) {
	sheet := sheetOf(t, CompactFlowFor(t.Context(), compactGates(false), SurfaceWeb, CompactPreferences{Unavailable: true}, CompactOffers{}))
	if sheet.Settings != nil {
		t.Errorf("settings = %+v, want none", sheet.Settings)
	}
	if sheet.Actions == nil || sheet.RequireAck == nil {
		t.Errorf("sheet = %+v, want the rest of the sheet", sheet)
	}
}

// The sheet lists its actions in the introduction's step order: watch
// history (step 2) before favorites (step 3). Each is left out when it isn't
// offered, and TV never gets either.
func TestCompactFlowActionsInStepOrder(t *testing.T) {
	titles := func(context.Context) bool { return true }
	history := func(offered bool) func(context.Context) (string, bool) {
		return func(context.Context) (string, bool) { return "/settings/history-import", offered }
	}
	for _, tc := range []struct {
		name   string
		offers CompactOffers
		want   []string
	}{
		{"both", CompactOffers{HasTitles: titles, WatchHistory: history(true)}, []string{ActionWatchHistory, ActionFavorites}},
		{"history refused", CompactOffers{HasTitles: titles, WatchHistory: history(false)}, []string{ActionFavorites}},
		{"no history import", CompactOffers{HasTitles: titles}, []string{ActionFavorites}},
		{"history only", CompactOffers{WatchHistory: history(true)}, []string{ActionWatchHistory}},
	} {
		sheet := sheetOf(t, CompactFlowFor(t.Context(), compactGates(true), SurfaceWeb, CompactPreferences{}, tc.offers))
		var got []string
		for _, action := range sheet.Actions {
			got = append(got, action.ID)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: actions = %v, want %v", tc.name, got, tc.want)
		}
		if tc.name == "both" && sheet.Actions[0].Route != "/settings/history-import" {
			t.Errorf("watch history route = %q", sheet.Actions[0].Route)
		}
	}
	tv := sheetOf(t, CompactFlowFor(t.Context(), compactGates(true), SurfaceTV, CompactPreferences{}, CompactOffers{HasTitles: titles, WatchHistory: history(true)}))
	if len(tv.Actions) != 0 {
		t.Errorf("TV actions = %+v, want none", tv.Actions)
	}
}
