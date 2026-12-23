package userstore

import (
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
