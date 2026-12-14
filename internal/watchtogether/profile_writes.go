package watchtogether

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// SetExternalProfiles selects the per-account SQLite profile store. The
// usual PostgreSQL path uses the room's transaction and connection.
func (r *Repository) SetExternalProfiles(profiles userstore.UserStoreProvider) {
	r.externalProfiles = profiles
}

func (r *Repository) lockViewers(ctx context.Context, tx pgx.Tx, viewers []MemberSummary) ([]int, []string, error) {
	users := make([]int, len(viewers))
	profiles := make([]string, len(viewers))
	for i, viewer := range viewers {
		users[i], profiles[i] = viewer.UserID, viewer.ProfileID
	}
	return r.lockCurrentProfiles(ctx, tx, users, profiles)
}

// A deleted profile may still have a socket or an outstanding room update.
// Lock the profile keys, then check that each still exists in its own store.
// A concurrent deletion either goes first or purges after this write commits.
func (r *Repository) lockCurrentProfiles(ctx context.Context, tx pgx.Tx, users []int, profiles []string) ([]int, []string, error) {
	if err := userstore.LockPartyWriters(ctx, tx, users, profiles); err != nil {
		return nil, nil, err
	}
	if r.externalProfiles == nil {
		var active []int
		var names []string
		err := tx.QueryRow(ctx, `SELECT array_agg(m.uid ORDER BY m.ord), array_agg(m.profile ORDER BY m.ord)
			FROM unnest($1::int[], $2::text[]) WITH ORDINALITY m(uid,profile,ord)
			JOIN user_profiles p ON p.user_id=m.uid AND p.id=m.profile`, users, profiles).Scan(&active, &names)
		return active, names, err
	}
	active, names := users[:0], profiles[:0]
	for i, user := range users {
		store, err := r.externalProfiles.ForUser(ctx, user)
		if err != nil {
			return nil, nil, err
		}
		profile, err := store.GetProfile(ctx, profiles[i])
		if err != nil {
			return nil, nil, err
		}
		if profile != nil {
			active = append(active, user)
			names = append(names, profiles[i])
		}
	}
	return active, names, nil
}

func (r *Repository) execHistory(ctx context.Context, user int, profile string, query string, args ...any) error {
	return r.withProfileWrite(ctx, user, profile, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, append([]any{user, profile}, args...)...)
		return err
	})
}

// Socket actions share the room transaction. Do not wait on a second pool
// connection while holding the room lock.
func (r *Repository) withProfileWrite(ctx context.Context, user int, profile string, apply func(pgx.Tx) error) error {
	write := func(tx pgx.Tx) error {
		current, _, err := r.lockCurrentProfiles(ctx, tx, []int{user}, []string{profile})
		if err != nil {
			return err
		}
		if len(current) == 0 {
			return ErrRoomForbidden
		}
		return apply(tx)
	}
	if op := operationFrom(ctx); op != nil {
		return write(op.tx)
	}
	return pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, write)
}

// The SQLite outbox calls these methods after the personal transaction
// commits. Keep the advisory lock through the delete even on a replay.
func (r *Repository) PurgeProfile(ctx context.Context, userID int, profileID string) error {
	return pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := userstore.LockImportedHistory(ctx, tx, userID, profileID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `WITH preferences AS (
			DELETE FROM watch_party_host_options WHERE user_id=$1 AND profile_id=$2
		), removed AS (
			DELETE FROM watch_together_dismissals WHERE user_id=$1 AND profile_id=$2
		) DELETE FROM watch_together_history WHERE user_id=$1 AND profile_id=$2`, userID, profileID)
		return err
	})
}

func (r *Repository) RemoveHistoryItems(ctx context.Context, userID int, profileID string, ids []string, at time.Time) error {
	return pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := userstore.LockImportedHistory(ctx, tx, userID, profileID); err != nil {
			return err
		}
		return userstore.RemovePartyHistory(ctx, tx, userID, profileID, ids, at)
	})
}

// An unavailable PostgreSQL cleanup must not expose a stale SQLite bookmark.
// Staging flushes before taking the room lock. Its second read runs on the
// transaction's connection and must never wait for another pool connection.
func (r *Repository) flushExternalHistory(ctx context.Context, user int, profile string) error {
	if r.externalProfiles == nil || operationFrom(ctx) != nil {
		return nil
	}
	store, err := r.externalProfiles.ForUser(ctx, user)
	if err != nil {
		return err
	}
	if flusher, ok := store.(userstore.PartyHistoryFlusher); ok {
		return flusher.FlushPartyHistory(ctx, profile)
	}
	return nil
}
