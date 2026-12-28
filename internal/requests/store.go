package requests

import "context"

// Store holds discovery settings and the limits the host enforces.
// The request system owns all request records.
type Store interface {
	GetSettings(context.Context) (Settings, error)
	GetUserLimit(context.Context, int) (*UserLimit, error)
	ListIntegrations(context.Context) ([]Integration, error)
}
