package pgstore

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/settingsresolve"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// PostgresProvider implements userstore.UserStoreProvider using shared Postgres tables.
type PostgresProvider struct {
	pool          *pgxpool.Pool
	adminDefaults settingsresolve.ServerSettings
}

// WithAdminDefaults gives every store the administrator's defaults reader
// the settings read routes resolve with, so the stores judge a setting edit
// on the same effective value those routes answer.
func (p *PostgresProvider) WithAdminDefaults(defaults settingsresolve.ServerSettings) *PostgresProvider {
	p.adminDefaults = defaults
	return p
}

// NewPostgresProvider creates a provider backed by a pgx pool.
func NewPostgresProvider(pool *pgxpool.Pool) *PostgresProvider {
	return &PostgresProvider{pool: pool}
}

// Compile-time interface check.
var _ userstore.UserStoreProvider = (*PostgresProvider)(nil)

// ForUser returns a PostgresUserStore scoped to the given user.
// This is lightweight — no per-user connection, just a struct with the pool + userID.
func (p *PostgresProvider) ForUser(_ context.Context, userID int) (userstore.UserStore, error) {
	store := newStore(p.pool, userID)
	store.adminDefaults = p.adminDefaults
	return store, nil
}

// Close is a no-op for Postgres — the pool is managed externally.
func (p *PostgresProvider) Close() error {
	return nil
}

// SupportsAtomicSectionProfileReset requires the pool that owns all accounts'
// overrides, so their reset can join the section-definition transaction.
func (p *PostgresProvider) SupportsAtomicSectionProfileReset(pool *pgxpool.Pool) bool {
	return p != nil && pool != nil && p.pool == pool
}

// StoresAccountsIn reports whether every account's profiles and setting
// values live in pool's shared tables, so a caller may read them there
// directly, batched with its own reads. As with
// SupportsAtomicSectionProfileReset, a decorator may forward it only when it
// preserves this provider's storage for every account.
func (p *PostgresProvider) StoresAccountsIn(pool *pgxpool.Pool) bool {
	return p != nil && pool != nil && p.pool == pool
}

var _ userstore.SessionBinder = (*PostgresProvider)(nil)

// BindSession returns a store for userID whose profile reads, profile update,
// preference-settings transaction, profile delete, watchlist entry read and
// promotion insert run on conn when this provider stores accounts in pool.
// Otherwise it returns nil and false. Other methods keep the pool.
// The store is valid only while the caller holds conn.
func (p *PostgresProvider) BindSession(pool *pgxpool.Pool, conn *pgx.Conn, userID int) (userstore.UserStore, bool) {
	if conn == nil || !p.StoresAccountsIn(pool) {
		return nil, false
	}
	store := newStore(p.pool, userID)
	store.db = conn
	return store, true
}

// CreateProfileInTransaction joins account provisioning's transaction so the
// profile can reference the new user before the account and invite commit.
func (p *PostgresProvider) CreateProfileInTransaction(ctx context.Context, tx pgx.Tx, userID int, profile userstore.Profile) error {
	writer := &preferenceSettingsTx{exec: tx, userID: userID, defaults: p.adminDefaults}
	_, err := userstore.CreateProfileWithSubtitles(ctx, writer, profile, nil)
	return err
}
