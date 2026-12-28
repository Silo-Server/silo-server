package jellycompat

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

func TestBuildPlaybackSourceHEVCEncodingRequiresFlagAndFMP4Profile(t *testing.T) {
	version := catalog.FileVersion{
		FileID: 42, Container: "mkv", CodecVideo: "vp9", CodecAudio: "eac3",
		VideoTracks: []models.VideoTrack{{Codec: "vp9", Width: 1920, Height: 1080}},
		AudioTracks: []models.AudioTrack{{Codec: "eac3", Channels: 6, Default: true}},
	}
	hevcFMP4 := DeviceProfile{TranscodingProfiles: []TranscodingProfile{{
		Type: "Video", Protocol: "hls", Container: "mp4", VideoCodec: "hevc", AudioCodec: "aac",
	}}}
	h264TS := DeviceProfile{TranscodingProfiles: []TranscodingProfile{{
		Type: "Video", Protocol: "hls", Container: "ts", VideoCodec: "h264", AudioCodec: "aac",
	}}}
	tests := []struct {
		name    string
		profile DeviceProfile
		flag    bool
		want    string
	}{
		{name: "HEVC fMP4 profile and enabled flag", profile: hevcFMP4, flag: true, want: "hevc"},
		{name: "flag disabled keeps no unverified HEVC route", profile: hevcFMP4, want: "h264"},
		{name: "TS HEVC profile cannot authorize fMP4 HEVC", profile: DeviceProfile{TranscodingProfiles: []TranscodingProfile{{Type: "Video", Protocol: "hls", Container: "ts", VideoCodec: "hevc", AudioCodec: "aac"}}}, flag: true, want: "h264"},
		{name: "implicit profile cannot authorize HEVC", profile: DeviceProfile{TranscodingProfiles: []TranscodingProfile{{Type: "Video", VideoCodec: "hevc", AudioCodec: "aac"}}}, flag: true, want: "h264"},
		{name: "H264 profile remains fallback", profile: h264TS, flag: true, want: "h264"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := (&PlaybackHandler{codec: NewResourceIDCodec()}).buildPlaybackSource("item", "play", version, tt.profile, playbackInfoRequest{}, true, tt.flag)
			if source.TargetVideoCodec != tt.want {
				t.Fatalf("TargetVideoCodec = %q, want %q", source.TargetVideoCodec, tt.want)
			}
			if tt.want == "hevc" {
				if !source.SupportsTranscoding {
					t.Fatal("HEVC fMP4 route not advertised")
				}
				dto := (&PlaybackHandler{}).mediaSourceDTO("item", "play", source)
				if dto.TranscodingContainer != "mp4" {
					t.Fatalf("TranscodingContainer = %q, want mp4", dto.TranscodingContainer)
				}
			}
		})
	}
}
