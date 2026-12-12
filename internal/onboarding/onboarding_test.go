package onboarding

import (
	"context"
	"slices"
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
