package historyimport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// TaskWatchHistory is the onboarding task "Bring your watch history"
// (onboarding.TaskWatchHistory; this package cannot import it).
const TaskWatchHistory = "watch_history"

// ProfileRules holds the per-profile side of personal imports: the
// child-profile rule, and recording that a profile brought its history in.
// It reads profiles through the user store provider, which serves either
// user store backend. History import and watch-provider syncs share it
// (watchsync.ProfileImportPolicy).
type ProfileRules struct {
	stores userstore.UserStoreProvider
}

// NewProfileRules reads profiles through stores. A nil provider admits every
// profile and records nothing, as on a server with no user stores.
func NewProfileRules(stores userstore.UserStoreProvider) *ProfileRules {
	return &ProfileRules{stores: stores}
}

// AdmitPersonalProfile refuses a personal import operation that acts as,
// or writes into, a child profile of the account (ErrChildProfileImport).
// profileID "" is the account acting with no profile: refused with
// ErrProfileRequired when the account has a child profile, so leaving the
// profile out can't get around the rule. A profile the account doesn't hold
// passes here; the operation's own ownership check answers it. A failed read
// refuses with ErrPersonalPolicyUnavailable, so nothing is allowed on a
// guess.
func (r *ProfileRules) AdmitPersonalProfile(ctx context.Context, userID int, profileID string) error {
	if r == nil || r.stores == nil {
		return nil
	}
	store, err := r.stores.ForUser(ctx, userID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPersonalPolicyUnavailable, err)
	}
	if profileID == "" {
		profiles, err := store.ListProfiles(ctx)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrPersonalPolicyUnavailable, err)
		}
		for _, profile := range profiles {
			if profile.IsChild {
				return ErrProfileRequired
			}
		}
		return nil
	}
	profile, err := store.GetProfile(ctx, profileID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPersonalPolicyUnavailable, err)
	}
	if profile != nil && profile.IsChild {
		return ErrChildProfileImport
	}
	return nil
}

// onboardingTaskWriter is the user store side of onboarding tasks.
type onboardingTaskWriter interface {
	SaveOnboardingTask(ctx context.Context, task userstore.OnboardingTask, tipLimit int) (*userstore.OnboardingTask, error)
}

// RecordWatchHistoryStarted records the profile's onboarding task
// "watch_history" as answered once a personal import actually starts: a run
// is accepted, or a watch-provider connection imports. It is best effort and
// never fails the import; the task store keeps states monotonic, so an
// earlier answer is never weakened. A missing profile records nothing.
func (r *ProfileRules) RecordWatchHistoryStarted(ctx context.Context, userID int, profileID string) {
	if r == nil || r.stores == nil || profileID == "" {
		return
	}
	store, err := r.stores.ForUser(ctx, userID)
	if err != nil {
		slog.WarnContext(ctx, "history import: recording the watch history task failed", "user_id", userID, "error", err)
		return
	}
	tasks, ok := store.(onboardingTaskWriter)
	if !ok {
		return
	}
	_, err = tasks.SaveOnboardingTask(ctx, userstore.OnboardingTask{ProfileID: profileID, TaskID: TaskWatchHistory, State: "answered"}, 0)
	if err != nil && !errors.Is(err, userstore.ErrOnboardingProfileGone) {
		slog.WarnContext(ctx, "history import: recording the watch history task failed", "user_id", userID, "error", err)
	}
}
