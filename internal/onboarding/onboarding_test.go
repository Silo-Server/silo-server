package onboarding

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestOnboardingRecommendationsShareGate(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		gates := Gates{Recommendations: func(context.Context) bool { return enabled }}
		flow := FlowFor(t.Context(), gates, SurfaceWeb, false)
		for _, id := range []string{StepIDRecommendations, StepIDHandoffTaste} {
			if slices.ContainsFunc(flow.Steps, func(s Step) bool { return s.ID == id }) != enabled {
				t.Errorf("step %q visibility disagrees with recommendations enabled=%t", id, enabled)
			}
		}
	}
}

func TestOnboardingAudiobooksGate(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		gates := Gates{Audiobooks: func(context.Context) bool { return enabled }}
		for _, surface := range []string{SurfaceWeb, SurfacePhone, SurfaceTV} {
			flow := FlowFor(t.Context(), gates, surface, false)
			got := slices.ContainsFunc(flow.Steps, func(s Step) bool { return s.ID == StepIDAudiobooks })
			if got != enabled {
				t.Errorf("surface %q: audiobooks step visible=%t, want %t", surface, got, enabled)
			}
		}
	}
}

func TestOnboardingWatchTogetherDoesNotRequireEnablingInSettings(t *testing.T) {
	gates := Gates{WatchTogether: func(context.Context) bool { return true }}
	flow := FlowFor(t.Context(), gates, SurfacePhone, false)
	idx := slices.IndexFunc(flow.Steps, func(s Step) bool { return s.ID == StepIDWatchTogether })
	if idx < 0 {
		t.Fatalf("expected %q step when WatchTogether gate is enabled", StepIDWatchTogether)
	}
	if strings.Contains(flow.Steps[idx].Body, "turn on Watch Party in Settings first") {
		t.Errorf("watch-together body still contains stale opt-in caveat: %q", flow.Steps[idx].Body)
	}
}
