package userstore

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
