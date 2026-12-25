package watchtogether

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func (r *Repository) lockViewers(ctx context.Context, tx pgx.Tx, viewers []MemberSummary) ([]int, []string, error) {
	users := make([]int, len(viewers))
	profiles := make([]string, len(viewers))
	for i, viewer := range viewers {
		users[i], profiles[i] = viewer.UserID, viewer.ProfileID
	}
	return r.lockCurrentProfiles(ctx, tx, users, profiles)
}

// A deleted profile may still have a socket or an outstanding room update.
// Lock the profile keys, then check that each still exists.
// A concurrent deletion either goes first or purges after this write commits.
func (r *Repository) lockCurrentProfiles(ctx context.Context, tx pgx.Tx, users []int, profiles []string) ([]int, []string, error) {
	if err := userstore.LockPartyWriters(ctx, tx, users, profiles); err != nil {
		return nil, nil, err
	}
	var active []int
	var names []string
	err := tx.QueryRow(ctx, `SELECT array_agg(m.uid ORDER BY m.ord), array_agg(m.profile ORDER BY m.ord)
		FROM unnest($1::int[], $2::text[]) WITH ORDINALITY m(uid,profile,ord)
		JOIN user_profiles p ON p.user_id=m.uid AND p.id=m.profile`, users, profiles).Scan(&active, &names)
	return active, names, err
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
