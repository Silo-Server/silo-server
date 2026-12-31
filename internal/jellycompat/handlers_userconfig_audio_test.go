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
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/userstore"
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

// Jellyfin's configuration has one subtitle language. Saving it, or clearing
// it, must leave the fallback the viewer set in Silo.
func TestConfigurationKeepsFallbackSubtitleLanguage(t *testing.T) {
	store := newJellycompatUserStore(t)
	h := NewAuthHandler(func() *config.Config { return &config.Config{} }, nil, nil).WithUserStore(compatTestUserStoreProvider{store: store})
	session := &Session{StreamAppUserID: 1, ProfileID: "profile-1", PseudoUserID: uuid.New()}
	fallback := userstore.SettingIdentity{Key: settingskeys.PlaybackSubtitleFallbackLanguage, Scope: settingscontract.ScopeProfile, ProfileID: "profile-1"}
	if _, err := store.UpsertSettingValue(t.Context(), fallback, json.RawMessage(`"en"`)); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{"SubtitleLanguagePreference":"dut"}`, `{"SubtitleLanguagePreference":""}`} {
		rec := httptest.NewRecorder()
		h.HandleUpdateConfiguration(rec, viewerRequest("POST", "/", body, "", "", session))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("update %s: %d %s", body, rec.Code, rec.Body.String())
		}
		stored, err := store.GetSettingValue(t.Context(), fallback)
		if err != nil || stored == nil || string(stored.Value) != `"en"` {
			t.Fatalf("after %s the fallback is %+v (err %v), want en", body, stored, err)
		}
	}
}
