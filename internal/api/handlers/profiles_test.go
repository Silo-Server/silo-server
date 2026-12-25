package handlers

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/profileavatar"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore/pgstoretest"
)

type testProfileUserRepo struct {
	user *models.User
	err  error
}

func (r testProfileUserRepo) GetByID(context.Context, int) (*models.User, error) {
	return r.user, r.err
}

func newProfileTestStore(t *testing.T) userstore.UserStore {
	t.Helper()
	return pgstoretest.New(t, "profile-1")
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
