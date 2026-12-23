package userstore

import (
	"context"
	"testing"
)

// Reaching the end credits finishes an item below the watched threshold, and
// that is decided before the min-resume floor: credits that start under a
// raised floor still finish the play instead of discarding it.
func TestResolveProgressStateEndCredits(t *testing.T) {
	for _, tc := range []struct {
		name          string
		thresholds    ProgressThresholds
		position      float64
		wantPosition  float64
		wantCompleted bool
		wantSkip      bool
	}{
		{name: "inside credits", thresholds: ProgressThresholds{CreditsStartSeconds: 850}, position: 860, wantCompleted: true},
		{name: "before credits", thresholds: ProgressThresholds{CreditsStartSeconds: 850}, position: 840, wantPosition: 840},
		{name: "credits under a raised floor", thresholds: ProgressThresholds{WatchedPct: 90, MinResumePct: 88, CreditsStartSeconds: 850}, position: 860, wantCompleted: true},
		{name: "below the floor before credits", thresholds: ProgressThresholds{WatchedPct: 90, MinResumePct: 88, CreditsStartSeconds: 850}, position: 840, wantPosition: 840, wantSkip: true},
		{name: "credits at the end are ignored", thresholds: ProgressThresholds{CreditsStartSeconds: 1000}, position: 880, wantPosition: 880},
	} {
		t.Run(tc.name, func(t *testing.T) {
			position, completed, skip := ResolveProgressState(tc.position, 1000, tc.thresholds)
			if position != tc.wantPosition || completed != tc.wantCompleted || skip != tc.wantSkip {
				t.Fatalf("= (%v, %v, %v), want (%v, %v, %v)", position, completed, skip, tc.wantPosition, tc.wantCompleted, tc.wantSkip)
			}
		})
	}
}

// A fixed time into playback replaces the percentage floor: a minute into a
// two-hour film is kept although it is under 5% of the runtime, and progress
// before that minute is dropped even on a short episode where it is well past
// 5%. Finishing still wins over the floor.
func TestResolveProgressStateMinResumeTime(t *testing.T) {
	minute := ProgressThresholds{WatchedPct: 90, MinResumePct: 5, MinResumeSeconds: 60}
	for _, tc := range []struct {
		name          string
		position      float64
		duration      float64
		wantCompleted bool
		wantSkip      bool
	}{
		{name: "past a minute into a long film", position: 61, duration: 7200},
		{name: "at a minute", position: 60, duration: 7200},
		{name: "under a minute into a short episode", position: 50, duration: 600, wantSkip: true},
		{name: "a clip shorter than the floor finishes", position: 50, duration: 55, wantCompleted: true},
		{name: "under a minute with an unknown runtime", position: 10, duration: 0, wantSkip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, completed, skip := ResolveProgressState(tc.position, tc.duration, minute)
			if completed != tc.wantCompleted || skip != tc.wantSkip {
				t.Fatalf("= (completed %v, skip %v), want (%v, %v)", completed, skip, tc.wantCompleted, tc.wantSkip)
			}
		})
	}
}

func TestThresholdsFromSettings(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings map[string]string
		want     ProgressThresholds
	}{
		{name: "unset keeps the defaults", settings: map[string]string{}, want: ProgressThresholds{}},
		{
			name:     "percent",
			settings: map[string]string{WatchedThresholdSettingKey: "85", MinResumeThresholdSettingKey: "7", MinResumeMinutesSettingKey: "3"},
			want:     ProgressThresholds{WatchedPct: 85, MinResumePct: 7},
		},
		{
			name:     "minutes",
			settings: map[string]string{MinResumeUnitSettingKey: MinResumeUnitMinutes, MinResumeThresholdSettingKey: "7", MinResumeMinutesSettingKey: "1"},
			want:     ProgressThresholds{MinResumeSeconds: 60},
		},
		{
			// Choosing minutes and keeping the default stores only the unit.
			name:     "minutes left at the default",
			settings: map[string]string{MinResumeUnitSettingKey: MinResumeUnitMinutes, MinResumeThresholdSettingKey: "7"},
			want:     ProgressThresholds{MinResumeSeconds: 60},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, r := range []SettingsReader{mapSettings(tc.settings), batchSettings{mapSettings(tc.settings)}} {
				if got := ThresholdsFromSettings(context.Background(), r); got != tc.want {
					t.Fatalf("%T: = %+v, want %+v", r, got, tc.want)
				}
			}
		})
	}
	if got := ThresholdsFromSettings(context.Background(), nil); got != (ProgressThresholds{}) {
		t.Fatalf("nil reader: = %+v, want the defaults", got)
	}
}

// mapSettings reads one key at a time, like a store without GetMany.
type mapSettings map[string]string

func (m mapSettings) Get(_ context.Context, key string) (string, error) { return m[key], nil }

// batchSettings also reads keys in one call, like the production stores.
type batchSettings struct{ mapSettings }

func (b batchSettings) GetMany(_ context.Context, keys ...string) (map[string]string, error) {
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		if v, ok := b.mapSettings[key]; ok {
			out[key] = v
		}
	}
	return out, nil
}
