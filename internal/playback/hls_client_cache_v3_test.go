package playback

import (
	"slices"
	"testing"
	"time"
)

// A client that does better with an HLS copy plays one in place of a direct
// route only when it converts nothing that route would not, and gets that route
// back once the copy has failed.
func TestPlanPlaybackV3ClientCachePrefersUnconvertedHLSCopy(t *testing.T) {
	request := func(features ...string) StartRequestV3 {
		req := validStartRequestV3()
		req.Capabilities.CodecsVideo = []string{"h264"}
		req.Capabilities.CodecsAudio = []string{"aac", "flac"}
		req.Capabilities.Containers = []string{"mkv", "mp4"}
		req.Capabilities.VideoEvidence, req.Capabilities.AudioEvidence = EvidenceDeclaredV3, EvidenceDeclaredV3
		route := DeliveryCapabilityV3{
			Enabled: true, SupportedOnDevice: true, Containers: []string{"mkv", "mp4"},
			VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac", "flac"},
		}
		hls := route
		hls.Containers, hls.AudioDecodeCodecs, hls.Features = []string{"hls"}, []string{"aac"}, features
		req.ClientPlaybackContext.Deliveries = map[string]DeliveryCapabilityV3{
			DeliveryClassOriginalHTTPV3: route, DeliveryClassHLSV3: hls,
		}
		return req
	}
	plan := func(req StartRequestV3, audio string, attempted ...string) PlannerResultV3 {
		file := detailedFixtureFileV3()
		file.CodecVideo, file.CodecAudio, file.Resolution = "h264", audio, "1080p"
		video := &file.VideoTracks[0]
		video.Codec, video.Profile, video.Level, video.BitDepth = "h264", "High", 40, 8
		video.Width, video.Height, video.VideoRange, video.VideoRangeType = 1920, 1080, "SDR", "SDR"
		file.AudioTracks[0].Codec = audio
		if audio == "truehd" {
			file.AudioChannels, file.AudioTracks[0].Channels, file.AudioTracks[0].Layout = 8, 8, "7.1"
		}
		return PlanPlaybackV3(PlannerInputV3{
			Request: req, RequestedFile: file, EffectiveFile: file, AttemptedKeys: attempted, Now: time.Now(),
			Settings: PlannerSettingsV3{TranscodeEnabled: true}, Registry: testTransformationRegistryV3(),
		})
	}
	want := func(result PlannerResultV3, delivery DeliveryV3) {
		t.Helper()
		if result.Plan == nil || result.Plan.Delivery != delivery || result.TranscodeAudio {
			t.Fatalf("want %s unconverted, got %s", delivery, ExplainPlannerResultV3(result))
		}
	}

	req := request(FeatureHLSClientCacheV3)
	cached := plan(req, "aac")
	want(cached, DeliveryRemuxHLSV3)
	failed := PlanAttemptKeyV3(*cached.Plan, req.ClientPlaybackContext.Output.OutputContextID, nil)
	want(plan(req, "aac", failed), DeliveryOriginalHTTPV3)
	// HLS would convert this track.
	want(plan(req, "flac"), DeliveryOriginalHTTPV3)
	want(plan(request(), "aac"), DeliveryOriginalHTTPV3)

	// Every route converts this track to AAC, so the copy adds no conversion. It
	// keeps 5.1 where the remux mixes down to stereo, which is no reason to
	// refuse it.
	// A client whose loader reopens a progressive remux mid-stream prefers the
	// copy too, and gets the remux back once the copy has failed.
	remux := func(progressiveFeatures []string, hlsFeatures ...string) StartRequestV3 {
		req := request(hlsFeatures...)
		progressive := req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3]
		progressive.AudioDecodeCodecs, progressive.Features = []string{"aac"}, progressiveFeatures
		req.ClientPlaybackContext.Deliveries[DeliveryClassProgressiveV3] = progressive
		progressive.Features = nil
		req.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3] = progressive
		req.Capabilities.CodecsAudio = []string{"aac"}
		return req
	}
	wantConverted := func(result PlannerResultV3, delivery DeliveryV3) {
		t.Helper()
		if result.Plan == nil || result.Plan.Delivery != delivery || !result.TranscodeAudio || result.OptionalRoute() != (delivery == DeliveryRemuxHLSV3) {
			t.Fatalf("want %s with converted audio, got %s", delivery, ExplainPlannerResultV3(result))
		}
		// Administrators see why the original was passed over, whichever copy
		// replaced it.
		if !slices.Equal(result.AdaptationReasons, []string{AdaptationAudioCodecUnsupported}) {
			t.Fatalf("%s reasons = %v, want the audio codec alone", delivery, result.AdaptationReasons)
		}
	}
	wantConverted(plan(remux(nil, FeatureHLSClientCacheV3), "truehd"), DeliveryRemuxHLSV3)
	wantConverted(plan(remux(nil), "truehd"), DeliveryRemuxProgressiveV3)
	reopens := remux([]string{FeatureProgressiveRangeRefusalV3})
	copied := plan(reopens, "truehd")
	wantConverted(copied, DeliveryRemuxHLSV3)
	failed = PlanAttemptKeyV3(*copied.Plan, reopens.ClientPlaybackContext.Output.OutputContextID, nil)
	wantConverted(plan(reopens, "truehd", failed), DeliveryRemuxProgressiveV3)
}
