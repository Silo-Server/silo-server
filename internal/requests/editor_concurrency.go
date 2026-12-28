package requests

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ErrStaleRevision means the editor's representation was replaced or deleted.
var ErrStaleRevision = errors.New("request editor revision changed")

// ConditionalStore is implemented by the PostgreSQL repository. Negative one
// explicitly overwrites the current row; zero identifies a missing default row.
// Positive revisions identify one persisted generation, including after recreate.
type ConditionalStore interface {
	UpdateSettingsConditional(context.Context, Settings, int64) (Settings, error)
	UpsertUserLimitConditional(context.Context, UserLimit, int64) (*UserLimit, error)
	UserExists(context.Context, int) (bool, error)
}

func (r *Repository) UserExists(ctx context.Context, id int) (bool, error) {
	var exists bool
	err := r.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id=$1)`, id).Scan(&exists)
	return exists, err
}

// lockRevision holds the existing row through mutation. A missing default is
// guarded separately by the upsert conflict predicate, since absent rows cannot
// be locked.
func lockRevision(ctx context.Context, tx pgx.Tx, query string, args []any, expected int64) error {
	var revision int64
	err := tx.QueryRow(ctx, query, args...).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		if expected == 0 || expected == -1 {
			return nil
		}
		return ErrStaleRevision
	}
	if err != nil {
		return err
	}
	if expected != -1 && expected != revision {
		return ErrStaleRevision
	}
	return nil
}

func (r *Repository) UpdateSettingsConditional(ctx context.Context, in Settings, expected int64) (Settings, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Settings{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = lockRevision(ctx, tx, `SELECT revision FROM request_settings WHERE id=true FOR UPDATE`, nil, expected); err != nil {
		return Settings{}, err
	}
	out, err := r.updateSettings(ctx, tx, in, expected)
	if errors.Is(err, pgx.ErrNoRows) {
		return Settings{}, ErrStaleRevision
	}
	if err != nil {
		return Settings{}, err
	}
	return out, tx.Commit(ctx)
}

func (r *Repository) UpsertUserLimitConditional(ctx context.Context, in UserLimit, expected int64) (*UserLimit, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var user int
	if err = tx.QueryRow(ctx, `SELECT id FROM users WHERE id=$1 FOR KEY SHARE`, in.UserID).Scan(&user); errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err = lockRevision(ctx, tx, `SELECT revision FROM request_user_limits WHERE user_id=$1 FOR UPDATE`, []any{in.UserID}, expected); err != nil {
		return nil, err
	}
	out, err := r.upsertUserLimit(ctx, tx, in, expected)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrStaleRevision
	}
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) conditionalStore() (ConditionalStore, error) {
	store, ok := s.store.(ConditionalStore)
	if !ok {
		return nil, fmt.Errorf("request store does not support conditional edits")
	}
	return store, nil
}

func (s *Service) UpdateSettingsConditional(ctx context.Context, v Viewer, in Settings, expected int64) (Settings, error) {
	if !v.IsAdmin {
		return Settings{}, ErrForbidden
	}
	if in.GlobalMaxRequests < 0 || in.GlobalWindowDays <= 0 {
		return Settings{}, fmt.Errorf("%w: invalid request settings", ErrInvalidInput)
	}
	store, err := s.conditionalStore()
	if err != nil {
		return Settings{}, err
	}
	return store.UpdateSettingsConditional(ctx, in, expected)
}

func (s *Service) UpsertUserLimitConditional(ctx context.Context, v Viewer, in UserLimit, expected int64) (*UserLimit, error) {
	if !v.IsAdmin {
		return nil, ErrForbidden
	}
	in, err := normalizeUserLimit(in)
	if err != nil {
		return nil, err
	}
	store, err := s.conditionalStore()
	if err != nil {
		return nil, err
	}
	return store.UpsertUserLimitConditional(ctx, in, expected)
}
