package handlers

import (
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// Clients that predate the fallback subtitle language reset a series or library
// with these deletes. A fallback left behind would keep overriding the profile
// with nothing on that client to show or clear it.
func TestDeletingPlaybackPreferencesClearsFallbackSubtitleLanguage(t *testing.T) {
	db, err := sql.Open("sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := userdb.InitSchema(db); err != nil {
		t.Fatal(err)
	}
	store := userdb.NewSQLiteUserStore(db)
	if err := store.CreateProfile(t.Context(), userstore.Profile{ID: "p1", Name: "Profile"}); err != nil {
		t.Fatal(err)
	}
	provider := testUserStoreProvider{store: store}
	const key = settingskeys.PlaybackSubtitleFallbackLanguage
	profile := userstore.SettingIdentity{Key: key, Scope: settingscontract.ScopeProfile, ProfileID: "p1"}
	library := userstore.SettingIdentity{Key: key, Scope: settingscontract.ScopeProfileLibrary, ProfileID: "p1", LibraryID: 7}
	series := userstore.SettingIdentity{Key: key, Scope: settingscontract.ScopeProfileSeries, ProfileID: "p1", SeriesID: "s1"}
	for _, id := range []userstore.SettingIdentity{profile, library, series} {
		if _, err := store.UpsertSettingValue(t.Context(), id, json.RawMessage(`"en"`)); err != nil {
			t.Fatal(err)
		}
	}

	if err := NewLibraryPlaybackPrefHandler(provider).DeleteLibraryPlaybackPreference(t.Context(), 1, "p1", 7); err != nil {
		t.Fatal(err)
	}
	if err := NewSubtitlePrefHandler(provider).DeleteSubtitlePreference(t.Context(), 1, "p1", "s1"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id   userstore.SettingIdentity
		want bool
	}{{library, false}, {series, false}, {profile, true}} {
		stored, err := store.GetSettingValue(t.Context(), tc.id)
		if err != nil || (stored != nil) != tc.want {
			t.Errorf("%s fallback stored = %t (err %v), want %t", tc.id.Scope, stored != nil, err, tc.want)
		}
	}
}
