package playback

import "testing"

// A Dolby Vision source whose metadata cannot be stripped, on an HDR10 output
// without Dolby Vision, needs a tone-map encode. With transcoding off, for the
// server or for the viewer's account, that is a transcoding refusal another
// version may satisfy, not a Dolby Vision one.
func TestPlanPlaybackV3UnstrippableDVWithTranscodingOff(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings PlannerSettingsV3
	}{
		{name: "account", settings: PlannerSettingsV3{TranscodeEnabled: true, ViewerTranscodeDisabled: true, Allow4KTranscode: true}},
		{name: "server", settings: PlannerSettingsV3{Allow4KTranscode: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, req := dv81NativeAndHDR10FixtureV3()
			req.Capabilities.HDRDetails = &HDRCapabilitiesV3{HDR10: true}
			req.ClientPlaybackContext.Output.HDRDetails = req.Capabilities.HDRDetails
			result := PlanPlaybackV3(PlannerInputV3{
				Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0,
				Settings:        tc.settings,
				Registry:        dvStripFallbackRegistryV3(),
				DVRPUStrippable: func() bool { return false },
			})
			if result.Terminal == nil || result.Terminal.Reason != TerminalTranscodingDisabledV3 || !result.AnotherVersionMayPlay() {
				t.Fatalf("result = plan %v, terminal %#v; want %s", result.Plan != nil, result.Terminal, TerminalTranscodingDisabledV3)
			}
		})
	}
}
