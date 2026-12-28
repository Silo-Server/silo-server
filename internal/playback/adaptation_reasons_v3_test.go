package playback

import (
	"slices"
	"testing"
)

// An admin must not read "Connection too slow" for a stall the player could
// not blame on the connection.
func TestAdaptationReasonForALoweredEstimate(t *testing.T) {
	for source, want := range map[string]string{
		"":                                  AdaptationBuffering,
		BandwidthEstimateObservedRebufferV3: AdaptationBuffering,
		BandwidthEstimateProbeV3:            AdaptationBandwidthLimit,
	} {
		file := cellularCapFixtureFileV3(25_000, 3840, 2160, "hevc", "2160p")
		req := cellularCapDirectPlayRequestV3()
		req.ClientFeatures = append(req.ClientFeatures, FeatureBufferingQualityV1)
		req.BandwidthEstimateKbps, req.BandwidthEstimateSource = new(10_000), source
		res := PlanPlaybackV3(PlannerInputV3{
			Request: req, RequestedFile: file, EffectiveFile: file,
			Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true},
			Registry: testTransformationRegistryV3(),
		})
		if !slices.Equal(res.AdaptationReasons, []string{want}) {
			t.Errorf("source %q: reasons = %v, want [%s]", source, res.AdaptationReasons, want)
		}
	}
}
