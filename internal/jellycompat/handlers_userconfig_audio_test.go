package jellycompat

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

// An unset audio language plays each item's original language, so Jellyfin
// clients see OriginalLanguage for it, and an unchanged echo of that value
// leaves the profile unset rather than pinning an explicit row.
func TestConfigurationReportsUnsetAudioLanguageAsOriginal(t *testing.T) {
	store := newJellycompatUserStore(t)
	h := NewAuthHandler(func() *config.Config { return &config.Config{} }, nil, nil).WithUserStore(compatTestUserStoreProvider{store: store})
	session := &Session{StreamAppUserID: 1, ProfileID: "profile-1", PseudoUserID: uuid.New()}

	read := func() string {
		t.Helper()
		dto, err := h.resolvedUserDTO(t.Context(), session)
		if err != nil {
			t.Fatal(err)
		}
		return dto.Configuration.AudioLanguagePreference
	}
	update := func(body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.HandleUpdateConfiguration(rec, viewerRequest("POST", "/", body, "", "", session))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("update %s: %d %s", body, rec.Code, rec.Body.String())
		}
	}

	if got := read(); got != compatAudioOriginalLanguage {
		t.Fatalf("unset audio language reads %q, want %q", got, compatAudioOriginalLanguage)
	}
	update(`{"AudioLanguagePreference":"OriginalLanguage"}`)
	if rows, err := store.ListAllSettingValues(t.Context()); err != nil || len(rows) != 0 {
		encoded, _ := json.Marshal(rows)
		t.Fatalf("echoing OriginalLanguage stored rows %s (err %v)", encoded, err)
	}
	update(`{"AudioLanguagePreference":"eng"}`)
	if got := read(); got != "eng" {
		t.Fatalf("explicit language reads %q, want eng", got)
	}
	update(`{"AudioLanguagePreference":""}`)
	if got := read(); got != compatAudioOriginalLanguage {
		t.Fatalf("Any language reads %q, want %q", got, compatAudioOriginalLanguage)
	}
}

// Item detail streams flag the viewer's effective audio track as default, the
// same one DefaultAudioStreamIndex names, so a client that follows IsDefault
// plays (and doesn't remember) the original-language track over a default dub.
func TestDetailStreamsFlagTheEffectiveAudioTrack(t *testing.T) {
	version := catalog.FileVersion{
		VideoTracks:              []models.VideoTrack{{Codec: "h264"}},
		AudioTracks:              []models.AudioTrack{{Language: "de", Codec: "dts", Default: true}, {Language: "ko", Codec: "dts"}},
		EffectiveAudioTrackIndex: new(1),
	}
	var defaults []int
	for _, stream := range buildMediaStreams("item", "source", version) {
		if stream.Type == "Audio" && stream.IsDefault {
			defaults = append(defaults, stream.Index)
		}
	}
	if len(defaults) != 1 || defaults[0] != 2 || *defaultAudioStreamIndex(version) != 2 {
		t.Fatalf("default audio streams = %v, DefaultAudioStreamIndex = %d; want only stream 2", defaults, *defaultAudioStreamIndex(version))
	}
}

func TestOriginalAudioFallbackPrefersCompatibleMainMix(t *testing.T) {
	version := catalog.FileVersion{
		FileID: 42, Container: "mkv", CodecVideo: "h264",
		VideoTracks: []models.VideoTrack{{Codec: "h264"}},
		AudioTracks: []models.AudioTrack{
			{Language: "de", Codec: "aac", Channels: 2, Default: true},
			{Language: "ko", Codec: "truehd", Channels: 8},
			{Language: "kor", Codec: "ac3", Channels: 6},
			{Language: "ko", Codec: "aac", Channels: 2, Title: "Director commentary"},
			{Language: "ko", Codec: "aac", Channels: 2},
		},
		EffectiveAudioTrackIndex: new(1),
	}
	h := &PlaybackHandler{codec: NewResourceIDCodec()}
	for _, tc := range []struct {
		codecs                  string
		maxChannels, wantStream int
	}{
		{"ac3,aac", 6, 3},
		{"aac", 6, 5},
		{"ac3,aac", 2, 5},
	} {
		profile := DeviceProfile{DirectPlayProfiles: []DirectPlayProfile{{Type: "Video", AudioCodec: tc.codecs}}}
		req := playbackInfoRequest{MaxAudioChannels: tc.maxChannels, accountTranscodingDisabled: true}
		source := h.buildPlaybackSource("item", "play", version, profile, req, true)
		got := source.SelectedAudioStreamIndex
		if got == nil {
			t.Fatal("missing fallback stream")
		}
		if *got != tc.wantStream || !source.SupportsDirectPlay {
			t.Errorf("%s up to %d channels got stream %d, direct play %t, want stream %d with direct play", tc.codecs, tc.maxChannels, *got, source.SupportsDirectPlay, tc.wantStream)
		}
	}

	// AC3 only works in a different container. With copying disabled
	// the AAC main mix is the only direct route for this file.
	profile := DeviceProfile{DirectPlayProfiles: []DirectPlayProfile{
		{Type: "Video", Container: "mp4", AudioCodec: "ac3"},
		{Type: "Video", Container: "mkv", AudioCodec: "aac"},
	}}
	req := playbackInfoRequest{EnableDirectStream: new(false), EnableTranscoding: new(false)}
	source := h.buildPlaybackSource("item", "play", version, profile, req, true)
	if !source.SupportsDirectPlay || source.SelectedAudioStreamIndex == nil || *source.SelectedAudioStreamIndex != 5 {
		t.Fatal("expected direct play of the Korean AAC main mix in MKV")
	}
}

func TestLosslessFallbackKeepsSavedAudioDescription(t *testing.T) {
	version := catalog.FileVersion{
		AudioTracks: []models.AudioTrack{
			{Language: "de", Codec: "aac", Default: true},
			{Language: "ko", Codec: "truehd", Title: "Audio Description"},
			{Language: "ko", Codec: "ac3", Title: "Commentary"},
			{Language: "ko", Codec: "aac", Title: "Audio Description"},
		},
		EffectiveAudioTrackIndex: new(1),
	}
	h := &PlaybackHandler{codec: NewResourceIDCodec()}
	source := h.buildPlaybackSource("item", "play", version, DeviceProfile{}, playbackInfoRequest{}, true)
	if got := source.SelectedAudioStreamIndex; got == nil || *got != 3 {
		t.Fatal("expected the Korean audio description in AAC")
	}
}

func TestLosslessFallbackCopiesAudioAllowedByHLSProfile(t *testing.T) {
	version := catalog.FileVersion{
		FileID: 42, Container: "mkv", CodecVideo: "h264",
		VideoTracks: []models.VideoTrack{{Codec: "h264"}},
		AudioTracks: []models.AudioTrack{
			{Language: "ko", Codec: "truehd", Channels: 8, Default: true},
			{Language: "ko", Codec: "ac3", Channels: 6},
			{Language: "ko", Codec: "aac", Channels: 2},
		},
	}
	profile := DeviceProfile{
		DirectPlayProfiles:  []DirectPlayProfile{{Type: "Video", VideoCodec: "h264", AudioCodec: "ac3,aac"}},
		TranscodingProfiles: []TranscodingProfile{{Type: "Video", Protocol: "hls", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac"}},
	}
	h := &PlaybackHandler{codec: NewResourceIDCodec()}
	req := playbackInfoRequest{EnableDirectPlay: new(false)}
	source := h.buildPlaybackSource("item", "play", version, profile, req, true)
	if !source.SupportsTranscoding || !source.HLSRemux || source.TranscodeAudio || source.SelectedAudioStreamIndex == nil || *source.SelectedAudioStreamIndex != 3 {
		t.Errorf("expected HLS copy of existing AAC, got codec %q, remux %t, audio conversion %t", compatAudioCodec(version, source.SelectedAudioStreamIndex), source.HLSRemux, source.TranscodeAudio)
	}

	// The default stays on the copy route even if the viewer explicitly
	// chooses the track that requires conversion.
	req.AudioStreamIndex = compatIntValue{value: 2, set: true}
	source = h.buildPlaybackSource("item", "play", version, profile, req, true)
	if source.DefaultAudioStreamIndex == nil || *source.DefaultAudioStreamIndex != 3 ||
		source.SelectedAudioStreamIndex == nil || *source.SelectedAudioStreamIndex != 2 || !source.TranscodeAudio {
		t.Fatal("expected AAC as the default and the requested AC3 stream converted to AAC")
	}
}
