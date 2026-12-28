package requests

import "context"

// Store holds discovery settings and the limits the host enforces.
// The request system owns all request records.
type Store interface {
	GetSettings(context.Context) (Settings, error)
	UserExists(context.Context, int) (bool, error)
	GetUserLimit(context.Context, int) (*UserLimit, error)
	ListIntegrations(context.Context) ([]Integration, error)

	// For conditional writes, -1 forces an overwrite and 0 expects a missing row.
	// Positive revisions identify one generation, even after delete and recreate.
	UpdateSettingsConditional(context.Context, Settings, int64) (Settings, error)
	UpsertUserLimitConditional(context.Context, UserLimit, int64) (*UserLimit, error)
}
