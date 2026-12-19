package handlers

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestAudioOverrideOriginalSurvivesPreferenceRead(t *testing.T) {
	ctx := t.Context()
	store := newPlaybackTestStore(t)
	provider := testUserStoreProvider{store: store}
	series := NewAudioPrefHandler(provider)
	libraries := NewLibraryPlaybackPrefHandler(provider)
	if err := store.SetAudioPreference(ctx, userstore.AudioPreference{ProfileID: "profile-1", SeriesID: "series-1", AudioTrackIndex: -1}); err != nil {
		t.Fatal(err)
	}
	readSeries := func() string {
		t.Helper()
		pref, err := series.GetAudioPreferenceCanonical(ctx, 1, "profile-1", "series-1")
		if err != nil {
			t.Fatal(err)
		}
		return pref.AudioLanguage
	}
	if got := readSeries(); got != "" {
		t.Fatalf("absent series language = %q, want empty", got)
	}
	for _, id := range []userstore.SettingIdentity{
		{Key: settingskeys.PlaybackAudioLanguage, ProfileID: "profile-1", Scope: settingscontract.ScopeProfileSeries, SeriesID: "series-1"},
		{Key: settingskeys.PlaybackAudioLanguage, ProfileID: "profile-1", Scope: settingscontract.ScopeProfileLibrary, LibraryID: 7},
	} {
		if _, err := store.UpsertSettingValue(ctx, id, []byte("null")); err != nil {
			t.Fatal(err)
		}
	}
	if got := readSeries(); got != "x-silo-original" {
		t.Errorf("explicit series language = %q, want x-silo-original", got)
	}
	prefs, err := libraries.ListLibraryPlaybackPreferencesCanonical(ctx, 1, "profile-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(prefs) != 1 || !prefs[0].HasAudioLanguage || prefs[0].AudioLanguage != "x-silo-original" {
		t.Errorf("explicit library language = %+v, want x-silo-original", prefs)
	}
}
