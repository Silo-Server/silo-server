package jellycompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

func TestDecodeDeviceProfileKeepsCodecProfiles(t *testing.T) {
	profile, err := decodeDeviceProfile(strings.NewReader(`{
		"DeviceProfile": {
			"CodecProfiles": [{
				"Type": "Video",
				"Codec": "hevc",
				"Conditions": [{
					"Condition": "LessThanEqual",
					"Property": "VideoLevel",
					"Value": 153,
					"IsRequired": false
				}],
				"ApplyConditions": [{
					"Condition": "EqualsAny",
					"Property": "VideoProfile",
					"Value": "main 10"
				}]
			}]
		}
	}`))
	if err != nil {
		t.Fatalf("decodeDeviceProfile: %v", err)
	}
	if !profile.HasData() {
		t.Fatal("HasData = false, want true for CodecProfiles-only payload")
	}
	if len(profile.CodecProfiles) != 1 {
		t.Fatalf("CodecProfiles length = %d, want 1", len(profile.CodecProfiles))
	}
	condition := profile.CodecProfiles[0].Conditions[0]
	if condition.Value != "153" {
		t.Fatalf("condition Value = %q, want numeric value stringified", condition.Value)
	}
}

func TestMatchesCodecProfileContainerUsesJellyfinLiteralTokens(t *testing.T) {
	tests := []struct {
		name              string
		profileContainers string
		inputContainers   string
		want              bool
	}{
		{name: "asterisk is a literal", profileContainers: "*", inputContainers: "mkv", want: false},
		{name: "ts does not alias mpegts", profileContainers: "ts", inputContainers: "mpegts", want: false},
		{name: "negative ts allows mpegts", profileContainers: "-ts", inputContainers: "mpegts", want: true},
		{name: "case insensitive literal", profileContainers: "MKV", inputContainers: "mkv", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := matchesCodecProfileContainer(tt.profileContainers, tt.inputContainers); got != tt.want {
				t.Fatalf("matchesCodecProfileContainer(%q, %q) = %v, want %v",
					tt.profileContainers, tt.inputContainers, got, tt.want)
			}
		})
	}
}

func TestDV8HDR10BaseLayerDoesNotWidenOriginalMKVDirectPlay(t *testing.T) {
	version := hlsRemuxDV8HDR10BaseLayerTestVersion()
	profile := DeviceProfile{
		DirectPlayProfiles: []DirectPlayProfile{{Type: "Video", Container: "mkv", VideoCodec: "hevc", AudioCodec: "eac3"}},
		CodecProfiles: []CodecProfile{{
			Type: "Video", Container: "mkv", Codec: "hevc",
			Conditions: []ProfileCondition{{
				Condition: "EqualsAny", Property: "VideoRangeType", Value: "HDR10|DOVI", IsRequired: true,
			}},
		}},
	}
	if profile.SupportsDirectPlay(version) {
		t.Fatal("original MKV direct play unexpectedly accepted the HLS-only DV8 range exception")
	}
}

func TestHLSRemuxDV8HDR10BaseLayerFailsClosedWithoutProvenSingleLayerMetadata(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*models.VideoTrack)
	}{
		{name: "missing base layer", mutate: func(video *models.VideoTrack) { video.DVBLPresent = false }},
		{name: "profile 5", mutate: func(video *models.VideoTrack) { video.DVProfile = 5 }},
		{name: "enhancement layer", mutate: func(video *models.VideoTrack) { video.DVELPresent = true }},
		{name: "unknown enhancement layer", mutate: func(video *models.VideoTrack) { video.DVEnhancementLayer = "unknown" }},
		{name: "HDR10 only declaration", mutate: func(video *models.VideoTrack) {}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			version := hlsRemuxDV8HDR10BaseLayerTestVersion()
			tt.mutate(&version.VideoTracks[0])
			conditions := []ProfileCondition{{Condition: "EqualsAny", Property: "VideoRangeType", Value: "HDR10|DOVI", IsRequired: true}}
			if tt.name == "HDR10 only declaration" {
				conditions[0].Value = "HDR10"
			}
			profile := hlsRemuxDV8HDR10BaseLayerTestProfile(conditions)
			if profile.SupportsHLSRemuxForAudioStream(version, defaultAudioStreamIndex(version)) {
				t.Fatal("unproven or non-DV declaration unexpectedly gained an HLS remux route")
			}
		})
	}
}

func hlsRemuxDV8HDR10BaseLayerTestVersion() catalog.FileVersion {
	return catalog.FileVersion{
		FileID: 1, Container: "mkv", CodecVideo: "hevc", CodecAudio: "eac3", HDR: true,
		VideoTracks: []models.VideoTrack{{
			Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, BitDepth: 10,
			DVProfile: 8, DVBLCompatID: 1, DVConfigPresent: true, DVBLCompatIDPresent: true,
			DVBLPresent: true, DVRPUPresent: true, DVEnhancementLayer: "none", VideoRangeType: "DOVIWithHDR10",
		}},
		AudioTracks: []models.AudioTrack{{Codec: "eac3", Channels: 6, Default: true}},
	}
}

func hlsRemuxDV8HDR10BaseLayerTestProfile(conditions []ProfileCondition) DeviceProfile {
	return DeviceProfile{
		TranscodingProfiles: []TranscodingProfile{{Type: "Video", Protocol: "hls", Container: "mp4", VideoCodec: "hevc", AudioCodec: "eac3"}},
		CodecProfiles:       []CodecProfile{{Type: "Video", Container: "hls", SubContainer: "mp4", Codec: "hevc", Conditions: conditions}},
	}
}

func TestHDR10PlusSatisfiesHDR10RangeConditions(t *testing.T) {
	const (
		hdr10Display = "DOVIInvalid|DOVIWithEL|DOVIWithELHDR10Plus|DOVI|DOVIWithHDR10|DOVIWithHDR10Plus|HDR10Plus"
		sdrDisplay   = hdr10Display + "|HDR10"
	)
	supportedRanges := func(ranges string) CodecProfile {
		return CodecProfile{Type: "Video", Codec: "hevc", Conditions: []ProfileCondition{{
			Condition: "EqualsAny", Property: "VideoRangeType", Value: ranges, IsRequired: true,
		}}}
	}
	tests := []struct {
		name           string
		rangeType      string
		rangeProfile   CodecProfile
		wantDirectPlay bool
		wantHLSRemux   bool
	}{
		{
			name: "HDR10+ meets a positive list naming HDR10", rangeType: "HDR10Plus",
			rangeProfile: supportedRanges("SDR|HDR10|HLG"), wantDirectPlay: true, wantHLSRemux: true,
		},
		{
			name: "HDR10+ fails a positive list without HDR10", rangeType: "HDR10Plus",
			rangeProfile: supportedRanges("SDR|HLG"),
		},
		{
			name: "HDR10+ exclusion blocks direct play but not the copy", rangeType: "HDR10Plus",
			rangeProfile: unsupportedRangeProfile("hevc", hdr10Display), wantHLSRemux: true,
		},
		{
			name: "HDR10 exclusion blocks the HDR10+ copy", rangeType: "HDR10Plus",
			rangeProfile: unsupportedRangeProfile("hevc", sdrDisplay),
		},
		{
			name: "HDR10 meets a positive list naming HDR10", rangeType: "HDR10",
			rangeProfile: supportedRanges("SDR|HDR10|HLG"), wantDirectPlay: true, wantHLSRemux: true,
		},
		{
			name: "HDR10 is not satisfied by HDR10Plus", rangeType: "HDR10",
			rangeProfile: supportedRanges("SDR|HDR10Plus|HLG"),
		},
		{
			name: "HDR10 passes an HDR10+ exclusion", rangeType: "HDR10",
			rangeProfile: unsupportedRangeProfile("hevc", hdr10Display), wantDirectPlay: true, wantHLSRemux: true,
		},
		{
			name: "HDR10 fails an HDR10 exclusion", rangeType: "HDR10",
			rangeProfile: unsupportedRangeProfile("hevc", sdrDisplay),
		},
		{
			name: "DV 8.1 with HDR10+ meets a positive list naming DOVIWithHDR10", rangeType: "DOVIWithHDR10Plus",
			rangeProfile: supportedRanges("SDR|HDR10|DOVIWithHDR10"), wantDirectPlay: true, wantHLSRemux: true,
		},
		{
			name: "DV 8.1 with HDR10+ fails a positive list without DOVIWithHDR10", rangeType: "DOVIWithHDR10Plus",
			rangeProfile: supportedRanges("SDR|HDR10|HLG"),
		},
		{
			name: "DV 7 with HDR10+ meets a positive list naming DOVIWithEL", rangeType: "DOVIWithELHDR10Plus",
			rangeProfile: supportedRanges("SDR|HDR10|DOVIWithEL"), wantDirectPlay: true, wantHLSRemux: true,
		},
		// A profile from before the HDR10+ range types excludes HDR10 alone.
		{
			name: "HDR10+ stays excluded by an exclusion naming only HDR10", rangeType: "HDR10Plus",
			rangeProfile: unsupportedRangeProfile("hevc", "DOVI|DOVIWithHDR10|HDR10"),
		},
		{
			name: "DV 8.1 with HDR10+ stays excluded by an exclusion naming only DOVIWithHDR10", rangeType: "DOVIWithHDR10Plus",
			rangeProfile: unsupportedRangeProfile("hevc", "DOVI|DOVIWithHDR10"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			version := hdr10PlusRangeTestVersion(tt.rangeType)
			profile := DeviceProfile{
				DirectPlayProfiles:  []DirectPlayProfile{{Type: "Video", Container: "mkv", VideoCodec: "hevc", AudioCodec: "eac3"}},
				TranscodingProfiles: []TranscodingProfile{{Type: "Video", Protocol: "hls", Container: "mp4", VideoCodec: "hevc", AudioCodec: "eac3"}},
				CodecProfiles:       []CodecProfile{tt.rangeProfile},
			}
			if got := profile.SupportsDirectPlay(version); got != tt.wantDirectPlay {
				t.Fatalf("SupportsDirectPlay = %v, want %v", got, tt.wantDirectPlay)
			}
			if got := profile.SupportsHLSRemuxForAudioStream(version, defaultAudioStreamIndex(version)); got != tt.wantHLSRemux {
				t.Fatalf("SupportsHLSRemuxForAudioStream = %v, want %v", got, tt.wantHLSRemux)
			}
		})
	}
}

// hdr10PlusRangeTestVersion is a 4K HEVC MKV without Dolby Vision whose
// primary video reports rangeType.
func hdr10PlusRangeTestVersion(rangeType string) catalog.FileVersion {
	return catalog.FileVersion{
		FileID: 1, Container: "mkv", CodecVideo: "hevc", CodecAudio: "eac3", HDR: true,
		VideoTracks: []models.VideoTrack{{
			Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, BitDepth: 10,
			HDR10Plus: rangeType == "HDR10Plus", VideoRangeType: rangeType,
		}},
		AudioTracks: []models.AudioTrack{{Codec: "eac3", Channels: 6, Default: true}},
	}
}

func TestConditionMatchesUnknownPropertyHonorsIsRequired(t *testing.T) {
	tests := []struct {
		name       string
		isRequired bool
		want       bool
	}{
		{name: "optional unknown property is satisfied", want: true},
		{name: "required unknown property fails", isRequired: true, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			condition := ProfileCondition{
				Condition:  "Equals",
				Property:   "UnsupportedProperty",
				Value:      "value",
				IsRequired: tt.isRequired,
			}
			if got := conditionMatches(condition, conditionValues{}); got != tt.want {
				t.Fatalf("conditionMatches() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConditionMatchesUsesRealTrackValues(t *testing.T) {
	tests := []struct {
		name      string
		version   catalog.FileVersion
		condition ProfileCondition
		want      bool
	}{
		{
			name:      "interlaced track fails an optional IsInterlaced NotEquals true",
			version:   catalog.FileVersion{VideoTracks: []models.VideoTrack{{Codec: "h264", Width: 720, Height: 576, Interlaced: true}}},
			condition: ProfileCondition{Condition: "NotEquals", Property: "IsInterlaced", Value: "true"},
			want:      false,
		},
		{
			name:      "60fps track fails a 30fps framerate cap",
			version:   catalog.FileVersion{VideoTracks: []models.VideoTrack{{Codec: "h264", Width: 1920, Height: 1080, FrameRate: "60/1"}}},
			condition: ProfileCondition{Condition: "LessThanOrEqual", Property: "VideoFramerate", Value: "30"},
			want:      false,
		},
		{
			name:      "23.976fps track passes a 30fps framerate cap",
			version:   catalog.FileVersion{VideoTracks: []models.VideoTrack{{Codec: "h264", Width: 1920, Height: 1080, FrameRate: "24000/1001"}}},
			condition: ProfileCondition{Condition: "LessThanOrEqual", Property: "VideoFramerate", Value: "30"},
			want:      true,
		},
		{
			name:      "missing framerate leaves an optional cap satisfied",
			version:   catalog.FileVersion{VideoTracks: []models.VideoTrack{{Codec: "h264", Width: 1920, Height: 1080}}},
			condition: ProfileCondition{Condition: "LessThanOrEqual", Property: "VideoFramerate", Value: "30"},
			want:      true,
		},
		{
			name:      "track bitrate fails a video bitrate cap",
			version:   catalog.FileVersion{VideoTracks: []models.VideoTrack{{Codec: "h264", Width: 1920, Height: 1080, Bitrate: 20_000}}},
			condition: ProfileCondition{Condition: "LessThanEqual", Property: "VideoBitrate", Value: "10000000"},
			want:      false,
		},
		{
			name: "version bitrate is the video bitrate fallback",
			version: catalog.FileVersion{
				Bitrate:     20_000,
				VideoTracks: []models.VideoTrack{{Codec: "h264", Width: 1920, Height: 1080}},
			},
			condition: ProfileCondition{Condition: "LessThanEqual", Property: "VideoBitrate", Value: "10000000"},
			want:      false,
		},
		{
			name: "96kHz audio fails a 48kHz sample rate cap",
			version: catalog.FileVersion{
				CodecAudio:  "flac",
				AudioTracks: []models.AudioTrack{{Codec: "flac", Channels: 2, SampleRate: 96_000, Default: true}},
			},
			condition: ProfileCondition{Condition: "LessThanEqual", Property: "AudioSampleRate", Value: "48000"},
			want:      false,
		},
		{
			name: "audio bitrate cap is enforced",
			version: catalog.FileVersion{
				CodecAudio:  "truehd",
				AudioTracks: []models.AudioTrack{{Codec: "truehd", Channels: 8, Bitrate: 4_000, Default: true}},
			},
			condition: ProfileCondition{Condition: "LessThanEqual", Property: "AudioBitrate", Value: "640000"},
			want:      false,
		},
		{
			// Track bitrates are kbps and caps are bits per second: 448 kbps
			// must not slip under a 320000 cap as the number 448.
			name: "kbps track bitrate is compared in bits per second",
			version: catalog.FileVersion{
				CodecAudio:  "ac3",
				AudioTracks: []models.AudioTrack{{Codec: "ac3", Channels: 6, Bitrate: 448, Default: true}},
			},
			condition: ProfileCondition{Condition: "LessThanEqual", Property: "AudioBitrate", Value: "320000"},
			want:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values := buildConditionValues(tt.version, nil)
			if got := conditionMatches(tt.condition, values); got != tt.want {
				t.Fatalf("conditionMatches() = %v, want %v", got, tt.want)
			}
		})
	}
}

// jellyfin-web sends "AudioProfile NotEquals HE-AAC" without an IsRequired key,
// which Jellyfin treats as required.
func TestConditionMatchesAudioProfileWithOmittedIsRequired(t *testing.T) {
	tests := []struct {
		name    string
		profile string
		want    bool
	}{
		{name: "he-aac track fails", profile: "HE-AAC", want: false},
		{name: "lc track passes", profile: "LC", want: true},
		{name: "unknown profile fails because the condition is required", profile: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var condition ProfileCondition
			payload := `{"Condition":"NotEquals","Property":"AudioProfile","Value":"HE-AAC"}`
			if err := json.Unmarshal([]byte(payload), &condition); err != nil {
				t.Fatalf("unmarshal ProfileCondition: %v", err)
			}
			if !condition.IsRequired {
				t.Fatal("IsRequired = false, want true for an omitted key")
			}

			values := buildConditionValues(catalog.FileVersion{
				CodecAudio:  "aac",
				AudioTracks: []models.AudioTrack{{Codec: "aac", Profile: tt.profile, Channels: 2, Default: true}},
			}, nil)
			if got := conditionMatches(condition, values); got != tt.want {
				t.Fatalf("conditionMatches() = %v, want %v", got, tt.want)
			}
		})
	}
}

func unsupportedRangeProfile(codec, ranges string) CodecProfile {
	return CodecProfile{
		Type:  "Video",
		Codec: codec,
		Conditions: []ProfileCondition{{
			Condition: "NotEquals",
			Property:  "VideoRangeType",
			Value:     ranges,
		}},
		ApplyConditions: []ProfileCondition{{
			Condition: "EqualsAny",
			Property:  "VideoRangeType",
			Value:     ranges,
		}},
	}
}

// Jellyfin labels Dolby Vision profile 10 by its base layer. A client
// without Dolby Vision lists the base-layer range types it accepts, so a
// 10.1 stream must report DOVIWithHDR10 to direct play there. Rows scanned
// before profile 10 was mapped store DOVI and are corrected from their
// compatibility id.
func TestCompatVideoRangeTypeDolbyVisionBaseLayer(t *testing.T) {
	const nonDVClient = "SDR|HDR10|HLG|DOVIWithHDR10|DOVIWithHLG|DOVIWithSDR"
	tests := []struct {
		name          string
		track         models.VideoTrack
		wantType      string
		wantRange     string
		nonDVAccepted bool
	}{
		{
			name:     "stored DOVI 10.1",
			track:    models.VideoTrack{Codec: "av1", DVProfile: 10, DVBLCompatID: 1, ColorTransfer: "smpte2084", VideoRange: "DolbyVision", VideoRangeType: "DOVI"},
			wantType: "DOVIWithHDR10", wantRange: "HDR", nonDVAccepted: true,
		},
		{
			name:     "stored DOVI 10.1 with HDR10+",
			track:    models.VideoTrack{Codec: "av1", DVProfile: 10, DVBLCompatID: 1, HDR10Plus: true, ColorTransfer: "smpte2084", VideoRangeType: "DOVI"},
			wantType: "DOVIWithHDR10Plus", wantRange: "HDR", nonDVAccepted: true,
		},
		{
			name:     "stored DOVI 10.2",
			track:    models.VideoTrack{Codec: "av1", DVProfile: 10, DVBLCompatID: 2, ColorTransfer: "bt709", VideoRangeType: "DOVI"},
			wantType: "DOVIWithSDR", wantRange: "SDR", nonDVAccepted: true,
		},
		{
			name:     "stored DOVI 10.4",
			track:    models.VideoTrack{Codec: "av1", DVProfile: 10, DVBLCompatID: 4, ColorTransfer: "arib-std-b67", VideoRangeType: "DOVI"},
			wantType: "DOVIWithHLG", wantRange: "HDR", nonDVAccepted: true,
		},
		{
			name:     "stored DOVI 10.0 stays DOVI",
			track:    models.VideoTrack{Codec: "av1", DVProfile: 10, ColorTransfer: "smpte2084", VideoRangeType: "DOVI"},
			wantType: "DOVI", wantRange: "HDR",
		},
		{
			name:     "profile from the title alone",
			track:    models.VideoTrack{Codec: "av1", DolbyVision: "Profile 10", DVBLCompatID: 1, VideoRangeType: "DOVI"},
			wantType: "DOVIWithHDR10", wantRange: "HDR", nonDVAccepted: true,
		},
		{
			name:     "no stored range type",
			track:    models.VideoTrack{Codec: "av1", DVProfile: 10, DVBLCompatID: 1, ColorTransfer: "smpte2084"},
			wantType: "DOVIWithHDR10", wantRange: "HDR", nonDVAccepted: true,
		},
		{
			name:     "no stored range type, 10.0 PQ",
			track:    models.VideoTrack{Codec: "av1", DVProfile: 10, ColorTransfer: "smpte2084"},
			wantType: "DOVI", wantRange: "HDR",
		},
		{
			name:     "profile 8.2 reports SDR",
			track:    models.VideoTrack{Codec: "hevc", DVProfile: 8, DVBLCompatID: 2, ColorTransfer: "bt709", VideoRangeType: "DOVIWithSDR"},
			wantType: "DOVIWithSDR", wantRange: "SDR", nonDVAccepted: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := compatVideoRangeType(tt.track, true); got != tt.wantType {
				t.Fatalf("compatVideoRangeType() = %q, want %q", got, tt.wantType)
			}
			if got := compatVideoRange(tt.track, true); got != tt.wantRange {
				t.Fatalf("compatVideoRange() = %q, want %q", got, tt.wantRange)
			}
			version := catalog.FileVersion{HDR: true, VideoTracks: []models.VideoTrack{tt.track}}
			condition := ProfileCondition{Condition: "EqualsAny", Property: "VideoRangeType", Value: nonDVClient, IsRequired: true}
			if got := conditionMatches(condition, buildConditionValues(version, nil)); got != tt.nonDVAccepted {
				t.Fatalf("non-DV client accepts = %v, want %v", got, tt.nonDVAccepted)
			}
		})
	}
}
