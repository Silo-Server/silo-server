package playback

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// #3479: ffprobe names xHE-AAC "aac" too, so a browser that decodes only
// ordinary AAC was sent the track unchanged, by direct play and again by the
// remux that followed the decoder error.
func TestPlanPlaybackV3XHEAACFollowsTheClientsDecoder(t *testing.T) {
	audiobook := func() (*models.MediaFile, StartRequestV3) {
		req := validStartRequestV3()
		req.Capabilities.Containers = []string{"mp4"}
		return audioOnlyFixtureFileV3(), req
	}
	movie := func() (*models.MediaFile, StartRequestV3) {
		return declaredRemuxFixtureV3(models.AudioTrack{Codec: "aac", Channels: 2, Layout: "stereo"}, "aac", "hevc", "aac")
	}
	for _, test := range []struct {
		name        string
		fixture     func() (*models.MediaFile, StartRequestV3)
		profile     string
		refuses     bool
		undecodable bool
		want        string
		converts    bool
	}{
		{name: "refused audiobook is converted", fixture: audiobook, profile: "xHE-AAC", refuses: true, want: "server_remux_progressive:audio_adaptation", converts: true},
		{name: "refused video audio is converted", fixture: movie, profile: "xHE-AAC", refuses: true, want: "server_remux_progressive:audio_adaptation", converts: true},
		{name: "ordinary AAC still plays directly", fixture: audiobook, profile: "LC", refuses: true, want: "original_http:validated_original_playback"},
		{name: "a client that refuses nothing keeps direct play", fixture: audiobook, profile: "xHE-AAC", undecodable: true, want: "original_http:validated_original_playback"},
		{name: "refused audiobook the server cannot decode", fixture: audiobook, profile: "xHE-AAC", refuses: true, undecodable: true, want: "terminal:audio_conversion_unsupported"},
		{name: "refused video audio the server cannot decode", fixture: movie, profile: "xHE-AAC", refuses: true, undecodable: true, want: "terminal:audio_conversion_unsupported"},
	} {
		t.Run(test.name, func(t *testing.T) {
			file, req := test.fixture()
			file.AudioTracks[0].Profile = test.profile
			if test.refuses {
				req.ClientPlaybackContext = WithoutXHEAACV3(req.ClientPlaybackContext)
			}
			result := PlanPlaybackV3(PlannerInputV3{
				Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0,
				Settings: PlannerSettingsV3{TranscodeEnabled: true}, Registry: testTransformationRegistryV3(),
				AudioDecodable: func() bool { return !test.undecodable },
			})
			if got := ExplainPlannerResultV3(result); got != test.want || result.TranscodeAudio != test.converts {
				t.Fatalf("result = %s (converts %v), want %s (converts %v)", got, result.TranscodeAudio, test.want, test.converts)
			}
		})
	}
}
