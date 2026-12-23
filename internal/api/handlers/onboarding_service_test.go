package handlers

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/onboarding"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type skippedInvitation struct{}

func (skippedInvitation) SkippedTour(_ context.Context, userID int, tourID string) (bool, error) {
	return userID == 1 && tourID == onboarding.TourID, nil
}

func TestInvitationSkipsOnlyThePrimaryTour(t *testing.T) {
	ctx := t.Context()
	store := newHouseholdTestStore(t)
	for _, id := range []string{"owner", "guest"} {
		if err := store.CreateProfile(ctx, userstore.Profile{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	h := NewOnboardingHandler(testUserStoreProvider{store}, onboarding.Gates{}, skippedInvitation{})
	// A different household member can sign in first.
	guest, err := h.ReadOnboardingProgress(ctx, 1, "guest")
	if err != nil || guest.SkippedAt != "" || guest.Revision != 0 {
		t.Fatalf("guest progress = %+v, err = %v", guest, err)
	}
	owner, err := h.ReadOnboardingProgress(ctx, 1, "owner")
	if err != nil || owner.SkippedAt == "" || owner.Revision == 0 {
		t.Fatalf("owner progress = %+v, err = %v", owner, err)
	}
	// A manual replay must be writable with the returned revision.
	replay, err := h.SaveOnboardingProgress(ctx, 1, "owner", "welcome", false, false, owner.Revision)
	if err != nil {
		t.Fatal(err)
	}
	again, err := h.ReadOnboardingProgress(ctx, 1, "owner")
	if err != nil || again.Revision != replay.Revision || again.LastStep != "welcome" || again.SkippedAt != owner.SkippedAt {
		t.Fatalf("replayed progress = %+v, err = %v", again, err)
	}
}
