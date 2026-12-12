package handlers

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/profileavatar"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type testProfileUserRepo struct {
	user *models.User
	err  error
}

func (r testProfileUserRepo) GetByID(context.Context, int) (*models.User, error) {
	return r.user, r.err
}

func newProfileTestStore(t *testing.T) userstore.UserStore {
	return newProfileTestStoreWithSeed(t, true)
}

func newProfileTestStoreWithSeed(t *testing.T, seedProfile bool) userstore.UserStore {
	t.Helper()

	dsn := "file:" + strings.NewReplacer("/", "_", " ", "_").Replace(t.Name()) + "?mode=memory&cache=shared"
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	if err := userdb.InitSchema(db); err != nil {
		t.Fatalf("init schema: %v", err)
	}

	store := userdb.NewSQLiteUserStore(db)
	if seedProfile {
		if err := store.CreateProfile(context.Background(), userstore.Profile{ID: "profile-1", Name: "Main"}); err != nil {
			t.Fatalf("create profile: %v", err)
		}
	}

	return store
}

// TestAvatarWritesFollowTheHouseholdRule: a profile that is not the household
// manager may change only its own avatar, as the profile edit allows; before
// the fix a kids profile could upload over or clear any other profile's
// avatar on the account.
func TestAvatarWritesFollowTheHouseholdRule(t *testing.T) {
	ctx := context.Background()
	const ref = userstore.AvatarUploadPrefix + "avatars/1/p/r1/original"
	// household seeds target's avatar; "solo" is the only profile of a
	// one-profile account (profile-1).
	household := func(t *testing.T, target string) (*ProfileHandler, userstore.UserStore, string) {
		t.Helper()
		var store userstore.UserStore
		if target == "solo" {
			store, target = newProfileTestStore(t), "profile-1"
		} else {
			store = actingAdminHousehold(t, "")
		}
		if err := store.UpdateProfile(ctx, target, userstore.UpdateProfileInput{Avatar: new(ref)}); err != nil {
			t.Fatalf("seed avatar: %v", err)
		}
		return NewProfileHandler(testUserStoreProvider{store: store}), store, target
	}
	avatarOf := func(t *testing.T, store userstore.UserStore, id string) string {
		t.Helper()
		p, err := store.GetProfile(ctx, id)
		if err != nil || p == nil {
			t.Fatalf("read %s: %v", id, err)
		}
		return p.Avatar
	}

	for _, tc := range []struct {
		name, active, target string
		allowed              bool
	}{
		{"kids profile clears another profile's avatar", "kid", "alex", false},
		{"kids profile clears its own avatar", "kid", "kid", true},
		{"primary profile clears another profile's avatar", "profile-1", "alex", true},
		{"no profile clears a household member's avatar", "", "alex", false},
		{"no profile clears an account's only profile's avatar", "", "solo", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, store, target := household(t, tc.target)
			_, err := h.DeleteAvatar(profileServiceContext(tc.active), ProfileAvatarDeleteCommand{
				UserID: 1, ProfileID: target, ActiveProfileID: tc.active, VerifyProfile: noProfileVerification,
			})
			if tc.allowed {
				if err != nil {
					t.Fatalf("DeleteAvatar: %v", err)
				}
				if got := avatarOf(t, store, target); got != "" {
					t.Fatalf("avatar = %q after an allowed clear, want none", got)
				}
				return
			}
			requireAPIStatus(t, err, http.StatusForbidden)
			if got := avatarOf(t, store, target); got != ref {
				t.Fatalf("avatar = %q after a refused clear, want %q", got, ref)
			}
		})
	}

	t.Run("kids profile uploads over another profile's avatar", func(t *testing.T) {
		h, store, _ := household(t, "alex")
		h.Avatars = profileavatar.New(profileavatar.Config{Store: blobstoretest.New()})
		_, err := h.UploadAvatar(profileServiceContext("kid"), ProfileAvatarUpload{
			UserID: 1, ProfileID: "alex", ActiveProfileID: "kid", VerifyProfile: noProfileVerification,
			ContentType: "image/png", File: strings.NewReader("never read"),
		})
		requireAPIStatus(t, err, http.StatusForbidden)
		if got := avatarOf(t, store, "alex"); got != ref {
			t.Fatalf("avatar = %q after a refused upload, want %q", got, ref)
		}
	})
}

// A stored legacy ref and an old client's echo must resolve identically.
// The response must never send the old ref back to a client that builds a
// third-party URL from it.
func TestProfileAvatarPresetCompatibility(t *testing.T) {
	h := &ProfileHandler{}
	for _, raw := range []string{
		"preset:dicebear:identicon:swift-fox", "dicebear:fun-emoji:cow",
		"preset:dicebear:\u00a0initials\u2003:\u202fcow",
		"avatar-1", "preset:avatar-8",
	} {
		for id, animal := range map[string]string{"profile-1": "horse", "profile-2": "cat"} {
			profile := userstore.Profile{ID: id, Avatar: raw}
			v := h.profileResponseWith(t.Context(), profile, profilePreferences{})
			want := "preset:farm-" + animal
			if v.AvatarSource != "preset" || v.Avatar != want || v.AvatarURL != "/profile-avatars/farm-"+animal+".png" {
				t.Fatalf("%s legacy %q resolved to %q, %q, %q", id, raw, v.AvatarSource, v.Avatar, v.AvatarURL)
			}
			if got, err := normalizePresetAvatarReference(id, raw); err != nil || got != want {
				t.Errorf("normalize %q = %q, %v, want %q", raw, got, err, want)
			}
		}
	}
	for _, input := range []string{"farm-tractor", "preset:farm-tractor"} {
		if got, err := normalizePresetAvatarReference("profile-1", input); err != nil || got != "preset:farm-tractor" {
			t.Errorf("normalize %q = %q, %v", input, got, err)
		}
	}
	for _, bad := range []string{"preset:farm-unknown", "upload:other", "preset:../cow", "preset:dicebear:unknown:seed", "preset:avatar-9"} {
		if _, err := normalizePresetAvatarReference("profile-1", bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
