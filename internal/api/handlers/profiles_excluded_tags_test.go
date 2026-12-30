package handlers

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// Excluded tags are an access limit: only the household manager sets them,
// they are stored normalized, a tag past the length bound is refused, and a
// change rebuilds the profile's recommendations like its other limits.
func TestProfileExcludedTags(t *testing.T) {
	store := newProfileTestStore(t)
	ctx := context.Background()
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "kid", Name: "Kid"}); err != nil {
		t.Fatal(err)
	}
	n := &recordingScopeNotifier{}
	h := NewProfileHandler(testUserStoreProvider{store: store})
	h.RecWorker = n
	update := func(actingAs string, tags []string) error {
		t.Helper()
		_, err := h.UpdateProfile(profileServiceContext(actingAs), ProfileUpdateCommand{
			UserID: 1, ProfileID: "kid", ActiveProfileID: actingAs,
			Request: ProfileUpdateRequest{ExcludedTags: &tags}, VerifyProfile: noProfileVerification,
		})
		return err
	}
	stored := func(id string) []string {
		t.Helper()
		p, err := store.GetProfile(ctx, id)
		if err != nil || p == nil {
			t.Fatalf("GetProfile(%s) = %+v, %v", id, p, err)
		}
		return p.ExcludedTags
	}

	// The manager (profile-1, the primary) sets them; they are stored
	// trimmed, collapsed and lowercase, once each, and blanks drop.
	if err := update("profile-1", []string{" gore ", "Late   night", "GORE", " "}); err != nil {
		t.Fatal(err)
	}
	if got := stored("kid"); !slices.Equal(got, []string{"gore", "late night"}) {
		t.Fatalf("stored excluded tags = %v", got)
	}
	if !slices.Equal(n.profiles, []string{"kid"}) {
		t.Fatalf("rebuilt %v, want kid after its tags changed", n.profiles)
	}

	// The kid cannot lift its own limit.
	requireAPIStatus(t, update("kid", nil), http.StatusForbidden)
	if got := stored("kid"); len(got) != 2 {
		t.Fatalf("a refused self-update changed the tags to %v", got)
	}

	apiErr := requireAPIStatus(t, update("profile-1", []string{strings.Repeat("x", 65)}), http.StatusBadRequest)
	if apiErr.Field != "excluded_tags" {
		t.Fatalf("too-long tag rejected on field %q, want excluded_tags", apiErr.Field)
	}

	created, err := h.CreateProfile(profileServiceContext("profile-1"), ProfileCreateCommand{
		UserID: 1, ActiveProfileID: "profile-1", VerifyProfile: noProfileVerification,
		Request: ProfileCreateRequest{Name: "Teen", ExcludedTags: []string{"Gore", "gore"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := stored(created.ID); !slices.Equal(got, []string{"gore"}) {
		t.Fatalf("created excluded tags = %v", got)
	}
}
