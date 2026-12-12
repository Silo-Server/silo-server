package handlers

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/onboarding"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func (h *OnboardingHandler) ReadOnboardingFlow(ctx context.Context, userID int, profileID, surface string) (onboarding.Flow, error) {
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return onboarding.Flow{}, err
	}
	profile, err := store.GetProfile(ctx, profileID)
	if err != nil {
		return onboarding.Flow{}, err
	}
	if profile == nil {
		return onboarding.Flow{}, apiError(http.StatusNotFound, "not_found", "Profile not found")
	}
	return onboarding.FlowFor(ctx, h.gates, surface, profile.IsChild || profile.RequestsBlocked), nil
}

type onboardingStore interface {
	userstore.OnboardingProgressStore
	GetProfile(context.Context, string) (*userstore.Profile, error)
}

func (h *OnboardingHandler) progressStore(ctx context.Context, userID int) (onboardingStore, error) {
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	progress, ok := store.(onboardingStore)
	if !ok {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Onboarding progress is unavailable")
	}
	return progress, nil
}

func (h *OnboardingHandler) ReadOnboardingProgress(ctx context.Context, userID int, profileID string) (*userstore.OnboardingProgress, error) {
	store, err := h.progressStore(ctx, userID)
	if err != nil {
		return nil, err
	}
	progress, err := store.ReadOnboardingProgress(ctx, profileID, onboarding.TourID)
	if err != nil || progress.Revision != 0 {
		return progress, err
	}
	// A claim need not create a profile. Materialize its skip in the
	// primary profile's own store only when that profile first asks.
	skip, err := h.invitations.SkippedTour(ctx, userID, onboarding.TourID)
	if err != nil || !skip {
		return progress, err
	}
	profile, err := store.GetProfile(ctx, profileID)
	if err != nil || profile == nil || !profile.IsPrimary {
		return progress, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	saved, err := store.SaveOnboardingProgress(ctx, userstore.OnboardingState{
		ProfileID: profileID, TourID: onboarding.TourID, SkippedAt: now, UpdatedAt: now,
	}, 0)
	if errors.Is(err, userstore.ErrOnboardingRevision) {
		// Another first request won. Return its revision for If-Match.
		return store.ReadOnboardingProgress(ctx, profileID, onboarding.TourID)
	}
	return saved, err
}

func (h *OnboardingHandler) SaveOnboardingProgress(ctx context.Context, userID int, profileID, lastStep string, completed, skipped bool, expected int64) (*userstore.OnboardingProgress, error) {
	store, err := h.progressStore(ctx, userID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	state := userstore.OnboardingState{ProfileID: profileID, TourID: onboarding.TourID, LastStep: lastStep, UpdatedAt: now}
	if completed {
		state.CompletedAt = now
	}
	if skipped {
		state.SkippedAt = now
	}
	return store.SaveOnboardingProgress(ctx, state, expected)
}
