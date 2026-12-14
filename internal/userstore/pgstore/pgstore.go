package pgstore

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/settingsresolve"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// PostgresUserStore implements userstore.UserStore using shared Postgres tables.
// Each instance is scoped to a specific user via the userID field.
type PostgresUserStore struct {
	pool   *pgxpool.Pool
	userID int
	// adminDefaults is the administrator's defaults reader the settings read
	// routes resolve with, so an edit is judged on the same effective value
	// (nil resolves every default from the contract).
	adminDefaults settingsresolve.ServerSettings
	// db runs the profile reads, the profile update, the preference-settings
	// transaction and the profile delete. It is the pool, or the connection of
	// a session the caller holds a lock on (BindSession).
	db storeExecutor
}

// storeExecutor is the pool or one connection: what the profile methods that
// can run on a caller's session need.
type storeExecutor interface {
	preferenceSettingsExecutor
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Compile-time interface check.
var _ userstore.UserStore = (*PostgresUserStore)(nil)
var _ userstore.DeviceRegistry = (*PostgresUserStore)(nil)
var _ userstore.WatchedBatchWriter = (*PostgresUserStore)(nil)
var _ userstore.SectionOverrideEnumerator = (*PostgresUserStore)(nil)

// newStore creates a PostgresUserStore scoped to a user.
func newStore(pool *pgxpool.Pool, userID int) *PostgresUserStore {
	return &PostgresUserStore{pool: pool, userID: userID, db: pool}
}

// profilePlanArgs plans a profile-scoped read for its bound values on every
// execution. A cached statement switches to a generic plan after five runs,
// and the generic plan's row estimate for (user_id, profile_id) is the
// average across profiles: for a profile with a long watch history it
// materializes every history row instead of probing the item index, turning
// a millisecond lookup into hundreds of milliseconds.
func profilePlanArgs(args ...any) []any {
	return append([]any{pgx.QueryExecModeCacheDescribe}, args...)
}

func generateUUID() string {
	return uuid.New().String()
}

func nowUTC() string {
	return time.Now().UTC().Format(time.RFC3339)
}

// timeToString formats a time.Time as an RFC3339 string.
// Used when scanning TIMESTAMPTZ columns from Postgres into string fields.
func timeToString(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}
