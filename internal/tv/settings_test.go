package tv

import (
	"errors"
	"slices"
	"strconv"
	"testing"
)

// TestSettingsBounds pins each numeric setting's range: the value at a bound
// is stored, the one past it is refused naming the setting, and a stored row
// outside the range (written around the admin operations) reads as the
// default instead of lifting the limit.
func TestSettingsBounds(t *testing.T) {
	defaults := DefaultSettings()
	i64 := func(v int64) *int64 { return &v }
	num := func(v int64) *int { n := int(v); return &n }
	cases := []struct {
		setting  string
		min, max int64
		patch    func(int64) SettingsPatch
		read     func(Settings) int64
	}{
		{"timeshift_window_seconds", 0, MaxTimeshiftWindowSeconds,
			func(v int64) SettingsPatch { return SettingsPatch{TimeshiftWindowSeconds: num(v)} },
			func(s Settings) int64 { return int64(s.TimeshiftWindowSeconds) }},
		{"scratch_max_bytes", MinScratchBytes, MaxScratchBytes,
			func(v int64) SettingsPatch { return SettingsPatch{ScratchMaxBytes: i64(v)} },
			func(s Settings) int64 { return s.ScratchMaxBytes }},
		{"lineup_cache_mib", MinLineupCacheMiB, MaxLineupCacheMiB,
			func(v int64) SettingsPatch { return SettingsPatch{LineupCacheMiB: num(v)} },
			func(s Settings) int64 { return int64(s.LineupCacheMiB) }},
		{"max_live_sources", 1, 200,
			func(v int64) SettingsPatch { return SettingsPatch{MaxLiveSources: num(v)} },
			func(s Settings) int64 { return int64(s.MaxLiveSources) }},
		{"max_guide_sources", 1, 400,
			func(v int64) SettingsPatch { return SettingsPatch{MaxGuideSources: num(v)} },
			func(s Settings) int64 { return int64(s.MaxGuideSources) }},
	}
	if defaults.MaxLiveSources != 20 || defaults.MaxGuideSources != 10 {
		t.Errorf("a server that set no limits takes %d live sources and %d guide sources, want 20 and 10", defaults.MaxLiveSources, defaults.MaxGuideSources)
	}
	for _, c := range cases {
		for _, bound := range []struct {
			name         string
			inside, past int64
		}{{"lower", c.min, c.min - 1}, {"upper", c.max, c.max + 1}} {
			t.Run(c.setting+"/"+bound.name, func(t *testing.T) {
				applied, err := defaults.Apply(c.patch(bound.inside))
				if err != nil || c.read(applied) != bound.inside {
					t.Fatalf("value at the bound: got %d, %v; want %d stored", c.read(applied), err, bound.inside)
				}
				if got := c.read(SettingsFromStored(applied.Stored())); got != bound.inside {
					t.Fatalf("value at the bound read back as %d, want %d", got, bound.inside)
				}

				_, err = defaults.Apply(c.patch(bound.past))
				var field *SettingsFieldError
				if !errors.As(err, &field) || field.Setting != c.setting || field.Min != c.min || field.Max != c.max {
					t.Fatalf("value past the bound: got %v, want a field error for %s [%d, %d]", err, c.setting, c.min, c.max)
				}

				stored := defaults.Stored()
				stored[SettingPrefix+c.setting] = strconv.FormatInt(bound.past, 10)
				if got := c.read(SettingsFromStored(stored)); got != c.read(defaults) {
					t.Fatalf("stored row past the bound read as %d, want the default %d", got, c.read(defaults))
				}
			})
		}
	}
}

// TestLiveChannelsAreOffByDefault pins the live switch: off on a server
// that stored nothing, stored and read back like the others, and listed in
// the capability only when the live core is ready too.
func TestLiveChannelsAreOffByDefault(t *testing.T) {
	if DefaultSettings().LiveEnabled || SettingsFromStored(map[string]string{}).LiveEnabled ||
		SettingsFromStored(map[string]string{SettingLiveEnabled: "yes"}).LiveEnabled {
		t.Fatal("live channels are on without an administrator turning them on")
	}
	on := true
	settings, err := DefaultSettings().Apply(SettingsPatch{LiveEnabled: &on})
	if err != nil || !settings.LiveEnabled || !SettingsFromStored(settings.Stored()).LiveEnabled ||
		!slices.Contains(SettingsPatch{LiveEnabled: &on}.Names(), SettingLiveEnabled) {
		t.Fatalf("the live switch is not stored and read back: %+v, %v", settings, err)
	}
	for _, tc := range []struct {
		enabled, ready bool
		want           []Mode
	}{
		{true, true, []Mode{ModeScheduled, ModeLive}},
		{true, false, []Mode{ModeScheduled}},
		{false, true, []Mode{ModeScheduled}},
	} {
		settings.LiveEnabled = tc.enabled
		if got := CapabilityOf(settings, tc.ready).SupportedModes; !slices.Equal(got, tc.want) {
			t.Errorf("live enabled %t, core ready %t: modes %v, want %v", tc.enabled, tc.ready, got, tc.want)
		}
	}
}
