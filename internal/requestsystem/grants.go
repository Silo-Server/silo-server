package requestsystem

import (
	"context"

	"github.com/jackc/pgx/v5"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

const (
	// PermissionRequest is the permission every request uses, whether or not
	// the plugin names it.
	PermissionRequest = "request"
	// PermissionApprove lets a person approve and decline requests.
	PermissionApprove = "request.approve"
)

const (
	levelApproval = pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL
	levelAllowed  = pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_ALLOWED
)

// Limit is how many requests may use a permission in a rolling window. Zero
// requests is a limit too.
type Limit struct {
	Requests int
	Days     int
}

// Grant is one permission a person holds.
type Grant struct {
	Level pluginv1.RequestPermissionLevel
	// AccountLimit counts the requests of every profile of the account,
	// including profiles deleted since. ProfileLimit counts the person's own
	// profile. Both apply; nil is no limit.
	AccountLimit *Limit
	ProfileLimit *Limit
}

func (g Grant) held() bool { return g.Level == levelApproval || g.Level == levelAllowed }

// GrantResolver says what a person may do.
type GrantResolver interface {
	// ResolveGrants returns the permissions person holds now for one media
	// type, by key. It leaves out a permission that is off, that the plugin
	// does not declare for the media type, and every permission of a blocked
	// account or profile: whatever is missing is refused.
	//
	// It reads through tx, which holds the account's lock (see the package
	// comment), so settings committed before the lock was taken are seen. It
	// may lock settings rows, shared, and must not lock accounts, profiles or
	// records.
	ResolveGrants(ctx context.Context, tx pgx.Tx, owner Owner, person Person, mediaType string) (map[string]Grant, error)
}
