package handlers

import (
	"context"
	"errors"
	"maps"
	"testing"

	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// countingTVHub counts what is published on the tv channel.
type countingTVHub struct{ cues []string }

func (h *countingTVHub) PublishJSON(_ context.Context, channel evt.EventChannel, event string, _ any, _ evt.PublishOptions) error {
	h.cues = append(h.cues, string(channel)+" "+event)
	return nil
}

// TestTurningTVOnOrOffTellsConnections pins when the settings write tells
// connected clients that TV channels changed state: once when the switch
// goes on and once when it goes off, the second of which is published while
// they are off. A write that leaves the switch where it was, changes another
// setting, or is refused tells no one.
func TestTurningTVOnOrOffTellsConnections(t *testing.T) {
	store := &fakeServerSettingsStore{values: map[string]string{}}
	h := NewTVSettingsHandler(store)
	hub := &countingTVHub{}
	h.SetEvents(tv.NewEvents(hub, tv.NewSettingsReader(store)))
	patch := func(want int, patch tv.SettingsPatch, guard func(tv.AdminSettings) error) {
		t.Helper()
		_, _ = h.UpdateAdminTVSettings(t.Context(), patch, guard)
		if len(hub.cues) != want {
			t.Fatalf("after %+v: %d cues published (%v), want %d", patch, len(hub.cues), hub.cues, want)
		}
	}
	patch(0, tv.SettingsPatch{TimeshiftWindowSeconds: new(60)}, nil)
	patch(0, tv.SettingsPatch{Enabled: new(false)}, nil)
	patch(0, tv.SettingsPatch{Enabled: new(true)}, func(tv.AdminSettings) error { return errors.New("stale") })
	patch(1, tv.SettingsPatch{Enabled: new(true)}, nil)
	patch(1, tv.SettingsPatch{Enabled: new(true)}, nil)
	patch(1, tv.SettingsPatch{TimeshiftWindowSeconds: new(120)}, nil)
	patch(2, tv.SettingsPatch{Enabled: new(false)}, nil)
	for _, cue := range hub.cues {
		if cue != "tv "+tv.EventGuideChanged {
			t.Errorf("published %q; want %s on the tv channel", cue, tv.EventGuideChanged)
		}
	}
}

// TestTurningLiveChannelsOnOrOffTellsConnections pins that a write which
// offers live channels, or stops offering them, tells connected clients as
// turning TV on or off does: their lineups gain or lose every live channel.
// One that changes tv.live_enabled while TV is off changes no lineup and
// tells no one; one that turns both off at once is one cue.
func TestTurningLiveChannelsOnOrOffTellsConnections(t *testing.T) {
	store := &fakeServerSettingsStore{values: map[string]string{}}
	h := NewTVSettingsHandler(store)
	hub := &countingTVHub{}
	h.SetEvents(tv.NewEvents(hub, tv.NewSettingsReader(store)))
	patch := func(want int, patch tv.SettingsPatch) {
		t.Helper()
		if _, err := h.UpdateAdminTVSettings(t.Context(), patch, nil); err != nil {
			t.Fatal(err)
		}
		if len(hub.cues) != want {
			t.Fatalf("after %+v: %d cues published (%v), want %d", patch, len(hub.cues), hub.cues, want)
		}
	}
	patch(0, tv.SettingsPatch{LiveEnabled: new(false)})
	patch(1, tv.SettingsPatch{Enabled: new(true)})
	patch(2, tv.SettingsPatch{LiveEnabled: new(true)})
	patch(2, tv.SettingsPatch{LiveEnabled: new(true)})
	patch(3, tv.SettingsPatch{LiveEnabled: new(false)})
	patch(4, tv.SettingsPatch{LiveEnabled: new(true)})
	patch(5, tv.SettingsPatch{Enabled: new(false), LiveEnabled: new(false)})
	patch(5, tv.SettingsPatch{LiveEnabled: new(true)})
	patch(6, tv.SettingsPatch{Enabled: new(true)})
	// What viewers pick from is read again too, and told once.
	patch(7, tv.SettingsPatch{ShowSourceGroups: new(false)})
	patch(7, tv.SettingsPatch{ShowSourceGroups: new(false)})
	patch(8, tv.SettingsPatch{Enabled: new(false)})
	patch(8, tv.SettingsPatch{ShowSourceGroups: new(true)})
}

// TestTVSettingsPatchWritesOnlyWhatItNames pins what the settings rows hold
// after a patch: a setting the patch names is stored, even at its default, so
// it stays put if the default changes; one it leaves out is not; an
// unreadable row is replaced; and a refused patch writes nothing.
func TestTVSettingsPatchWritesOnlyWhatItNames(t *testing.T) {
	store := &fakeServerSettingsStore{values: map[string]string{
		"branding.server_name":           "Casa",
		tv.SettingTimeshiftWindowSeconds: "99999",
	}}
	h := NewTVSettingsHandler(store)
	rows := func() map[string]string {
		got := maps.Clone(store.values)
		delete(got, "branding.server_name")
		return got
	}

	if _, err := h.UpdateAdminTVSettings(t.Context(), tv.SettingsPatch{}, nil); err != nil || store.setManyCalls != 0 {
		t.Fatalf("empty patch: err=%v writes=%d, want none", err, store.setManyCalls)
	}

	defaults := tv.DefaultSettings()
	got, err := h.UpdateAdminTVSettings(t.Context(), tv.SettingsPatch{
		Enabled:                new(true),
		TimeshiftWindowSeconds: &defaults.TimeshiftWindowSeconds,
	}, nil)
	if err != nil || !got.Enabled || got.TimeshiftWindowSeconds != defaults.TimeshiftWindowSeconds {
		t.Fatalf("patch = %+v, %v", got, err)
	}
	want := map[string]string{tv.SettingEnabled: "true", tv.SettingTimeshiftWindowSeconds: "1800"}
	if !maps.Equal(rows(), want) {
		t.Fatalf("rows after the patch = %v, want %v", rows(), want)
	}

	writes := store.setManyCalls
	if _, err := h.UpdateAdminTVSettings(t.Context(), tv.SettingsPatch{Enabled: new(true)}, nil); err != nil || store.setManyCalls != writes {
		t.Fatalf("patch to the stored value: err=%v, wrote again", err)
	}

	for field, past := range map[string]tv.SettingsPatch{
		"timeshift_window_seconds": {Enabled: new(false), TimeshiftWindowSeconds: new(tv.MaxTimeshiftWindowSeconds + 1)},
		"max_live_sources":         {Enabled: new(false), MaxLiveSources: new(tv.MaxLiveSources + 1)},
		"max_guide_sources":        {Enabled: new(false), MaxGuideSources: new(0)},
	} {
		_, err := h.UpdateAdminTVSettings(t.Context(), past, nil)
		if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != 400 || apiErr.Field != field {
			t.Fatalf("out of range: got %v, want a 400 naming %s", err, field)
		}
	}
	refused := errors.New("precondition failed")
	if _, err := h.UpdateAdminTVSettings(t.Context(), tv.SettingsPatch{Enabled: new(false)}, func(current tv.AdminSettings) error {
		if !current.Enabled {
			t.Fatalf("guard saw %+v, want the stored settings", current)
		}
		return refused
	}); !errors.Is(err, refused) {
		t.Fatalf("refused by the guard: got %v", err)
	}
	if !maps.Equal(rows(), want) || store.setManyCalls != writes {
		t.Fatalf("rows after refused patches = %v, want %v untouched", rows(), want)
	}
}

// TestGeneralSettingsRefuseTVKeys pins that the TV settings have one way in:
// the general settings operations refuse a tv. key alone or in a batch, and a
// batch holding one writes none of its other keys.
func TestGeneralSettingsRefuseTVKeys(t *testing.T) {
	store := &fakeServerSettingsStore{values: map[string]string{}}
	h := &AdminHandler{SettingsRepo: store}

	for _, key := range []string{tv.SettingEnabled, tv.SettingTimeshiftWindowSeconds, "tv.anything"} {
		if _, err := h.UpdateAdminSetting(t.Context(), key, "true", nil); adminErrorStatus(err) != 400 {
			t.Fatalf("single write of %s: got %v, want 400", key, err)
		}
	}
	_, err := h.UpdateAdminSettings(t.Context(), map[string]string{"branding.server_name": "Casa", tv.SettingEnabled: "true"}, nil)
	if adminErrorStatus(err) != 400 {
		t.Fatalf("batch with a tv key: got %v, want 400", err)
	}
	if len(store.values) != 0 {
		t.Fatalf("stored after refused writes = %v, want nothing", store.values)
	}
}

// TestTurningTVOnStartsAScheduleBuild pins when the settings write starts a
// build of every channel's timeline: once, when TV channels go from off to
// on, so the guide has programs before the next hourly run. A write that
// leaves them on, turns them off, changes another setting, or is refused
// starts none.
func TestTurningTVOnStartsAScheduleBuild(t *testing.T) {
	store := &fakeServerSettingsStore{values: map[string]string{}}
	h := NewTVSettingsHandler(store)
	started := 0
	h.SetScheduleStarter(func() { started++ })
	patch := func(patch tv.SettingsPatch, guard func(tv.AdminSettings) error) {
		t.Helper()
		_, _ = h.UpdateAdminTVSettings(t.Context(), patch, guard)
	}

	patch(tv.SettingsPatch{TimeshiftWindowSeconds: new(60)}, nil)
	patch(tv.SettingsPatch{Enabled: new(false)}, nil)
	patch(tv.SettingsPatch{Enabled: new(true)}, func(tv.AdminSettings) error { return errors.New("stale") })
	patch(tv.SettingsPatch{Enabled: new(true), TimeshiftWindowSeconds: new(tv.MaxTimeshiftWindowSeconds + 1)}, nil)
	if started != 0 {
		t.Fatalf("%d builds started while TV channels stayed off", started)
	}
	patch(tv.SettingsPatch{Enabled: new(true)}, nil)
	if started != 1 {
		t.Fatalf("turning TV channels on started %d builds, want 1", started)
	}
	patch(tv.SettingsPatch{Enabled: new(true)}, nil)
	patch(tv.SettingsPatch{TimeshiftWindowSeconds: new(120)}, nil)
	patch(tv.SettingsPatch{Enabled: new(false)}, nil)
	if started != 1 {
		t.Fatalf("writes that did not turn TV channels on started %d more builds", started-1)
	}
	patch(tv.SettingsPatch{Enabled: new(true)}, nil)
	if started != 2 {
		t.Fatalf("turning TV channels on again started %d builds in all, want 2", started)
	}
}

// TestTurningLiveChannelsOnTellsTheLiveCore pins when the settings write
// says live channels were turned on: when tv.live_enabled and tv.enabled
// are both on after a write and were not both on before it, whichever of
// the two the write changed, and at no other write. What it tells is given
// a context the end of the request does not end.
func TestTurningLiveChannelsOnTellsTheLiveCore(t *testing.T) {
	store := &fakeServerSettingsStore{values: map[string]string{}}
	h := NewTVSettingsHandler(store)
	told := 0
	var given context.Context
	h.SetLiveTurnedOn(func(ctx context.Context) { told++; given = ctx }) //nolint:fatcontext // the test reads the one context it was given
	patch := func(want int, patch tv.SettingsPatch, guard func(tv.AdminSettings) error) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		_, _ = h.UpdateAdminTVSettings(ctx, patch, guard)
		cancel()
		if told != want {
			t.Fatalf("after %+v: told %d times, want %d", patch, told, want)
		}
	}
	patch(0, tv.SettingsPatch{LiveEnabled: new(true)}, nil) // TV channels are still off
	patch(1, tv.SettingsPatch{Enabled: new(true)}, nil)     // the other switch completes it
	if given == nil || given.Err() != nil {
		t.Fatal("the context given ended with the settings request")
	}
	patch(1, tv.SettingsPatch{LiveEnabled: new(true)}, nil)
	patch(1, tv.SettingsPatch{TimeshiftWindowSeconds: new(120)}, nil)
	patch(1, tv.SettingsPatch{LiveEnabled: new(false)}, nil)
	patch(1, tv.SettingsPatch{LiveEnabled: new(true)}, func(tv.AdminSettings) error { return errors.New("stale") })
	patch(2, tv.SettingsPatch{LiveEnabled: new(true)}, nil)
	patch(2, tv.SettingsPatch{Enabled: new(false)}, nil)
	patch(3, tv.SettingsPatch{Enabled: new(true)}, nil)
}
