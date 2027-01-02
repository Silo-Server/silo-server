package jellycompat

import (
	"context"
	"time"
)

func fixedNow() time.Time {
	return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
}

// rowSessionRepo keeps stored sessions in a map, standing in for the
// jellycompat_sessions table.
type rowSessionRepo struct {
	rows    map[string]Session
	deletes int
	// deleteErr, when set, is returned by DeleteByToken, which then keeps the row.
	deleteErr error
	// afterGet and afterUpdate, when set, run after GetByToken has read a row
	// or UpdateByToken or RenewExpiry has written one, as a revocation committing then.
	afterGet    func()
	afterUpdate func()
}

func (r *rowSessionRepo) Upsert(_ context.Context, session Session) error {
	r.rows[session.Token] = session
	return nil
}

func (r *rowSessionRepo) UpdateByToken(_ context.Context, session Session) error {
	if _, ok := r.rows[session.Token]; !ok {
		return ErrSessionNotFound
	}
	r.rows[session.Token] = session
	if r.afterUpdate != nil {
		r.afterUpdate()
	}
	return nil
}

func (r *rowSessionRepo) RenewExpiry(ctx context.Context, token string, ttl time.Duration) (time.Time, error) {
	session, ok := r.rows[token]
	if !ok {
		return time.Time{}, ErrSessionNotFound
	}
	session.ExpiresAt = session.ExpiresAt.Add(ttl)
	return session.ExpiresAt, r.UpdateByToken(ctx, session)
}

func (r *rowSessionRepo) GetByToken(_ context.Context, token string, _ time.Time) (*Session, error) {
	session, ok := r.rows[token]
	if !ok {
		return nil, ErrSessionNotFound
	}
	if r.afterGet != nil {
		r.afterGet()
	}
	return &session, nil
}

func (r *rowSessionRepo) DeleteByToken(_ context.Context, token string) error {
	r.deletes++
	if r.deleteErr != nil {
		return r.deleteErr
	}
	delete(r.rows, token)
	return nil
}
