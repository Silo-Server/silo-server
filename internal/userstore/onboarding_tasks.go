package userstore

import "errors"

// OnboardingTask is one profile's answer to one onboarding prompt. State is
// deferred, dismissed or answered, in that order of strength: a stored task
// never moves to a weaker state, so a later "ask me later" can't resurrect a
// finished prompt. Scope is the surface for surface-scoped tasks (tips) and
// empty otherwise; Surface records where the stored state was written.
// UpdatedAt is RFC3339.
type OnboardingTask struct {
	ProfileID string
	TaskID    string
	Scope     string
	State     string
	Surface   string
	UpdatedAt string
}

var (
	// ErrOnboardingTipLimit refuses a new tip row for a profile that already
	// keeps the limit SaveOnboardingTask was given.
	ErrOnboardingTipLimit = errors.New("the profile keeps the most onboarding tips it can")
	// ErrOnboardingProfileGone refuses a task for a profile that no longer exists.
	ErrOnboardingProfileGone = errors.New("the profile no longer exists")
)
