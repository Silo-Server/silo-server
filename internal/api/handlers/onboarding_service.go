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

// PeekOnboardingProgress reads the stored progress only. Unlike
// ReadOnboardingProgress it never records an invitation's skip, so a caller
// that must not write (a demo visitor) can read it.
func (h *OnboardingHandler) PeekOnboardingProgress(ctx context.Context, userID int, profileID string) (*userstore.OnboardingProgress, error) {
	store, err := h.progressStore(ctx, userID)
	if err != nil {
		return nil, err
	}
	return store.ReadOnboardingProgress(ctx, profileID, onboarding.TourID)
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

// ReadCompactOnboardingFlow returns the one-sheet introduction for the
// active profile, prefilled with its effective playback preferences, which
// the caller resolves. hasTitles reports whether the profile can see a title
// to pick as a favorite.
func (h *OnboardingHandler) ReadCompactOnboardingFlow(ctx context.Context, userID int, profileID, surface string, prefs onboarding.CompactPreferences, hasTitles func(context.Context) bool) (onboarding.Flow, error) {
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
	return onboarding.CompactFlowFor(ctx, h.gates, surface, prefs, hasTitles), nil
}

// onboardingTaskStore keeps per-profile onboarding tasks. SaveOnboardingTask
// writes only over a weaker stored state and returns the row as stored.
type onboardingTaskStore interface {
	ListOnboardingTasks(ctx context.Context, profileID string) ([]userstore.OnboardingTask, error)
	SaveOnboardingTask(ctx context.Context, task userstore.OnboardingTask, tipLimit int) (*userstore.OnboardingTask, error)
}

func (h *OnboardingHandler) taskStore(ctx context.Context, userID int) (onboardingTaskStore, error) {
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	tasks, ok := store.(onboardingTaskStore)
	if !ok {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Onboarding tasks are unavailable")
	}
	return tasks, nil
}

// ListOnboardingTasks returns every task the profile has answered, dismissed
// or deferred. A task with no row has not been asked.
func (h *OnboardingHandler) ListOnboardingTasks(ctx context.Context, userID int, profileID string) ([]userstore.OnboardingTask, error) {
	store, err := h.taskStore(ctx, userID)
	if err != nil {
		return nil, err
	}
	return store.ListOnboardingTasks(ctx, profileID)
}

// SaveOnboardingTask records a task state for the profile and returns the
// stored task, which keeps a stronger earlier state. The caller validates
// the ID, state and surface; scope comes from onboarding.TaskScope.
func (h *OnboardingHandler) SaveOnboardingTask(ctx context.Context, userID int, profileID, taskID, scope, state, surface string) (*userstore.OnboardingTask, error) {
	store, err := h.taskStore(ctx, userID)
	if err != nil {
		return nil, err
	}
	return store.SaveOnboardingTask(ctx, userstore.OnboardingTask{
		ProfileID: profileID,
		TaskID:    taskID,
		Scope:     scope,
		State:     state,
		Surface:   surface,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		// Clients name their own tips, so the store caps how many one
		// profile keeps, counting and writing under one lock.
	}, onboarding.MaxTipTasks)
}
