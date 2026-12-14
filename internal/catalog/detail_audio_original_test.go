package catalog

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// An unset audio language plays each item's original language: the detail's
// effective track is the original-language one even when the file flags a dub
// as default, and only a specific language keeps the file's default.
func TestEffectiveAudioSelectionUnsetPlaysOriginalLanguage(t *testing.T) {
	const library = 7
	dubbed := []models.AudioTrack{
		{Language: "ger", Default: true, Codec: "dts"},
		{Language: "kor", Codec: "dts"},
	}
	commentaryFirst := []models.AudioTrack{
		{Language: "ger", Default: true, Codec: "dts"},
		{Language: "kor", Codec: "aac", Title: "Director's Commentary"},
		{Language: "kor", Codec: "dts"},
	}
	cantonese := []models.AudioTrack{
		{Language: "zh", Default: true, Codec: "aac"},
		{Language: "yue", Codec: "aac"},
	}
	cases := []struct {
		name     string
		tracks   []models.AudioTrack
		original string
		seed     func(t *testing.T, store userstore.UserStore)
		wantIdx  int
		wantLang string
	}{
		{name: "unset picks the original language over a default-flagged dub", tracks: dubbed, original: "ko", wantIdx: 1, wantLang: "kor"},
		{name: "unset with an unknown original language keeps the default track", tracks: dubbed, original: "", wantIdx: 0, wantLang: "ger"},
		{name: "unset without an original-language track keeps the default track", tracks: dubbed, original: "ja", wantIdx: 0, wantLang: "ger"},
		{name: "the original-language main mix wins over a commentary listed first", tracks: commentaryFirst, original: "ko", wantIdx: 2, wantLang: "kor"},
		{name: "a regional main mix wins over an exactly tagged commentary", tracks: []models.AudioTrack{{Language: "fr", Default: true}, {Language: "en", Title: "Commentary"}, {Language: "en-US"}}, original: "en", wantIdx: 2, wantLang: "en-US"},
		{name: "main mix wins over audio description", tracks: []models.AudioTrack{{Language: "en", Title: "Audio Description"}, {Language: "en", Default: true}}, original: "en", wantIdx: 1, wantLang: "en"},
		{
			name:     "original language cannot validate a stale track index",
			tracks:   []models.AudioTrack{{Language: "en", Default: true}, {Language: "en", Title: "Commentary"}},
			original: "en", wantIdx: 0, wantLang: "en",
			seed: func(t *testing.T, store userstore.UserStore) {
				if err := store.SetAudioPreference(t.Context(), userstore.AudioPreference{
					ProfileID: "profile-1", SeriesID: "movie-1", AudioTrackIndex: 1,
					TrackSignature: &userstore.AudioTrackSignature{Codec: "aac"},
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{name: "an undetermined original language keeps the default track", tracks: []models.AudioTrack{{Language: "ger", Default: true}, {Language: "und"}}, original: "und", wantIdx: 0, wantLang: "ger"},
		{name: "TMDB's cn matches a Cantonese track", tracks: cantonese, original: "cn", wantIdx: 1, wantLang: "yue"},
		{
			name: "a specific language with no matching track keeps the default track", tracks: dubbed, original: "ko", wantIdx: 0, wantLang: "ger",
			seed: func(t *testing.T, store userstore.UserStore) { setProfileAudioLanguage(t, store, "en") },
		},
		{
			name: "x-silo-original with an unknown original language keeps the default track, not the profile language", tracks: dubbed, original: "", wantIdx: 0, wantLang: "ger",
			seed: func(t *testing.T, store userstore.UserStore) {
				setProfileAudioLanguage(t, store, "kor")
				setScopedAudioLanguage(t, store, settingscontract.ScopeProfileLibrary, "", library, "x-silo-original")
			},
		},
		{
			name: "a null library row overrides the profile language with the original", tracks: dubbed, original: "ko", wantIdx: 1, wantLang: "kor",
			seed: func(t *testing.T, store userstore.UserStore) {
				setProfileAudioLanguage(t, store, "de")
				if _, err := store.UpsertSettingValue(context.Background(), userstore.SettingIdentity{
					Key: settingskeys.PlaybackAudioLanguage, Scope: settingscontract.ScopeProfileLibrary, ProfileID: "profile-1", LibraryID: library,
				}, json.RawMessage("null")); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newDetailTestStore(t)
			if tc.seed != nil {
				tc.seed(t, store)
			}
			svc := &DetailService{originalLangFn: func(context.Context, string) string { return tc.original }}
			svc.SetUserStoreProvider(testDetailUserStoreProvider{store: store})
			file := &models.MediaFile{ID: 1, ContentID: "movie-1", MediaFolderID: library, AudioTracks: tc.tracks}
			got := svc.effectiveAudioSelection(t.Context(), AccessFilter{UserID: 1, ProfileID: "profile-1"}, "movie-1", file)
			if got.Index != tc.wantIdx || got.Language != tc.wantLang {
				t.Fatalf("selection = %+v, want index %d language %q", got, tc.wantIdx, tc.wantLang)
			}
		})
	}

	t.Run("a viewer without settings also gets the original language", func(t *testing.T) {
		svc := &DetailService{originalLangFn: func(context.Context, string) string { return "ko" }}
		file := &models.MediaFile{ID: 1, ContentID: "movie-1", MediaFolderID: library, AudioTracks: dubbed}
		got := svc.effectiveAudioSelection(t.Context(), AccessFilter{}, "movie-1", file)
		if got.Index != 1 || got.Language != "kor" {
			t.Fatalf("selection = %+v, want the Korean track", got)
		}
	})
}

func TestExtraWatchUsesParentPreferenceButNotParentMetadata(t *testing.T) {
	store := newDetailTestStore(t)
	svc := &DetailService{originalLangFn: func(_ context.Context, id string) string {
		if id == "parent" {
			return "ko"
		}
		return ""
	}}
	svc.SetUserStoreProvider(testDetailUserStoreProvider{store: store})
	filter := AccessFilter{UserID: 1, ProfileID: "profile-1"}
	files := []*models.MediaFile{{ID: 1, ExtraID: "trailer", AudioTracks: []models.AudioTrack{
		{Language: "en", Default: true, Codec: "aac"}, {Language: "ko", Codec: "aac"},
	}}}
	watchLanguage := func() string {
		detail := svc.newWatchDetail(t.Context(), "trailer", "extra", "Trailer", "", files, filter, "parent", nil, nil)
		return detail.Versions[0].EffectiveAudioLanguage
	}
	if got := watchLanguage(); got != "en" {
		t.Fatalf("extra played %q, want file default en", got)
	}
	setScopedAudioLanguage(t, store, settingscontract.ScopeProfileSeries, "parent", 0, "ko")
	if got := watchLanguage(); got != "ko" {
		t.Fatalf("extra played %q, want explicit parent preference ko", got)
	}
}
