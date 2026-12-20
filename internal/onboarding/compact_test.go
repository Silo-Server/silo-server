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

// Phone and web get the playback choices with the profile's values; TV
// gets only the welcome text and the favorites hint.
func TestCompactFlowPerSurface(t *testing.T) {
	profile := CompactPreferences{Quality: resolved("1080p"), SubtitleMode: resolved("")}
	for _, surface := range []string{SurfaceWeb, SurfacePhone} {
		sheet := sheetOf(t, CompactFlowFor(t.Context(), compactGates(true), surface, profile, CompactOffers{}))
		if sheet.WelcomeMessage == nil || *sheet.WelcomeMessage != "" || sheet.RequireAck == nil || *sheet.RequireAck {
			t.Errorf("%s: welcome_message %v require_ack %v, want empty and false", surface, sheet.WelcomeMessage, sheet.RequireAck)
		}
		if sheet.FavoritesHint != nil {
			t.Errorf("%s: favorites_hint is for TV only", surface)
		}
		if len(sheet.Settings) != 2 ||
			sheet.Settings[0].Key != "playback.preferred_quality" || sheet.Settings[0].Value != "1080p" ||
			sheet.Settings[0].Target != TargetSetting ||
			sheet.Settings[1].Key != "playback.subtitle_mode" || sheet.Settings[1].Value != valueAuto ||
			sheet.Settings[1].Target != TargetSetting {
			t.Errorf("%s: settings = %+v, want quality 1080p and subtitles defaulting to auto", surface, sheet.Settings)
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

// A stored value the sheet doesn't offer (480p, a legacy subtitle mode) is
// added as an option, so the sheet shows the profile's real choice.
func TestCompactFlowShowsStoredValuesItDoesNotOffer(t *testing.T) {
	sheet := sheetOf(t, CompactFlowFor(t.Context(), compactGates(false), SurfaceWeb, CompactPreferences{Quality: resolved("480p"), SubtitleMode: resolved("forced_only")}, CompactOffers{}))
	for i, want := range []string{"480p", "forced_only"} {
		spec := sheet.Settings[i]
		last := spec.Options[len(spec.Options)-1]
		if spec.Value != want || last.Value != want {
			t.Errorf("%s: value %q, options %+v; want %q offered", spec.Key, spec.Value, spec.Options, want)
		}
	}
	// The tour's own options are untouched.
	if tour := tourSetting(stepIDSubtitles); len(tour.Options) != 3 {
		t.Errorf("tour subtitle options = %+v", tour.Options)
	}
}

// A device's own value and a quality limit are marked on their specs; both
// stay absent in the common case.
func TestCompactFlowMarksDeviceValuesAndLimits(t *testing.T) {
	sheet := sheetOf(t, CompactFlowFor(t.Context(), compactGates(false), SurfaceWeb, CompactPreferences{
		Quality:      CompactPreference{Value: "2160p", Max: "1080p", DeviceOverride: true},
		SubtitleMode: CompactPreference{},
	}, CompactOffers{}))
	quality, subtitles := sheet.Settings[0], sheet.Settings[1]
	if quality.Value != "2160p" || quality.Max != "1080p" || !quality.DeviceOverride {
		t.Errorf("quality = %+v, want the stored 2160p, max 1080p and the device override", quality)
	}
	if subtitles.Max != "" || subtitles.DeviceOverride || subtitles.Value != valueAuto {
		t.Errorf("subtitles = %+v, want the default with no max or device override", subtitles)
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
