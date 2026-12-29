package playback

import (
	"testing"
	"time"
)

// A client that keeps HLS segments plays an HLS copy in place of the original
// only when nothing is converted for it, and gets the original back once the
// copy has failed.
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

	// Every route converts this track the same way, so the copy costs nothing.
	stereo := request(FeatureHLSClientCacheV3)
	progressive := stereo.ClientPlaybackContext.Deliveries[DeliveryClassOriginalHTTPV3]
	progressive.AudioDecodeCodecs = []string{"aac"}
	delete(stereo.ClientPlaybackContext.Deliveries, DeliveryClassOriginalHTTPV3)
	stereo.ClientPlaybackContext.Deliveries[DeliveryClassProgressiveV3] = progressive
	stereo.Capabilities.CodecsAudio = []string{"aac"}
	if result := plan(stereo, "truehd"); result.Plan == nil || result.Plan.Delivery != DeliveryRemuxHLSV3 || !result.TranscodeAudio || !result.ClientCacheCopy {
		t.Fatalf("want the HLS copy in place of a remux that converts the same audio, got %s", ExplainPlannerResultV3(result))
	}
}
