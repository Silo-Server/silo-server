package playback

import (
	"slices"
	"testing"
)

func TestPinAttemptStickyFeaturesV3(t *testing.T) {
	tests := []struct {
		name       string
		requested  []string
		negotiated []string
		want       []string
	}{
		{
			name:       "a replan cannot drop a negotiated sticky feature",
			requested:  []string{FeaturePlaybackPlanV3},
			negotiated: []string{FeaturePlaybackPlanV3, FeatureHeaderAuthenticatedMediaV3, FeatureSoftwareVideoDecodeV3},
			want:       []string{FeaturePlaybackPlanV3, FeatureHeaderAuthenticatedMediaV3, FeatureSoftwareVideoDecodeV3},
		},
		{
			name:       "a replan cannot add a sticky feature mid-attempt",
			requested:  []string{FeaturePlaybackPlanV3, FeatureHeaderAuthenticatedMediaV3, FeatureSoftwareVideoDecodeV3},
			negotiated: []string{FeaturePlaybackPlanV3},
			want:       []string{FeaturePlaybackPlanV3},
		},

		{
			name:       "case and padding do not smuggle a duplicate through",
			requested:  []string{"  Header_Authenticated_Media_V1 ", FeatureDeviceQuirksV3},
			negotiated: []string{FeatureHeaderAuthenticatedMediaV3},
			want:       []string{FeatureDeviceQuirksV3, FeatureHeaderAuthenticatedMediaV3},
		},
		{
			name:       "non-sticky features pass through in order",
			requested:  []string{FeatureDeviceQuirksV3, FeatureClientVideoTransforms},
			negotiated: []string{FeatureClientVideoTransforms},
			want:       []string{FeatureDeviceQuirksV3, FeatureClientVideoTransforms},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := PinAttemptStickyFeaturesV3(test.requested, test.negotiated); !slices.Equal(got, test.want) {
				t.Fatalf("pinned = %v, want %v", got, test.want)
			}
		})
	}
}
