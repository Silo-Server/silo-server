package userstore

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SessionBinder is the optional capability of a provider that keeps every
// account's profiles in one PostgreSQL pool: it returns a store whose profile
// reads, profile update, preference-settings transaction, profile delete,
// watchlist entry read and promotion insert run on conn, and true, only
// when the provider stores accounts in pool.
// Otherwise it returns nil and false and the caller keeps the store it has.
// The bound store is valid only while the caller holds conn, and no other
// path may see it.
type SessionBinder interface { //nolint:iface // implemented by pgstore and the notifications wrapper, asserted by profileavatar
	BindSession(pool *pgxpool.Pool, conn *pgx.Conn, userID int) (UserStore, bool)
}

// DeferredProfileDeleter deletes a profile row and hands back the follow-up
// work a decorator would have run after the delete, so the caller can run it
// once it has released what it holds. audit runs in the delete's transaction
// as AuditedProfileDeleter says; a nil audit records nothing. A store whose
// backend has no audited delete deletes without an audit row. followUp is nil
// when there is none.
type DeferredProfileDeleter interface { //nolint:iface // implemented by the notifications wrapper, asserted by the profile handlers
	DeleteProfileDeferred(ctx context.Context, id string, audit func(pgx.Tx, *Profile) error) (collections []string, followUp func(context.Context), err error)
}
