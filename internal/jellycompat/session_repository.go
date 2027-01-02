package jellycompat

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/secret"
)

const jellycompatSessionColumns = `token, username, account_username, profile_id, profile_name, pseudo_user_id, streamapp_user_id, streamapp_access_token, streamapp_refresh_token, streamapp_token_expiry, created_at, expires_at`

// errSessionUnreadable marks a compat session row that was read but whose
// bridged tokens could not be decrypted (a changed encryption key, damaged
// ciphertext) or name no login session. Retrying cannot fix it, so lookups
// treat the session as gone and the client signs in again.
var errSessionUnreadable = errors.New("compat session cannot be read")

// SessionRepository persists compat sessions in PostgreSQL.
type SessionRepository struct {
	pool   *pgxpool.Pool
	cipher *secret.Cipher
}

// NewSessionRepository creates a new compat session repository.
func NewSessionRepository(pool *pgxpool.Pool, cipher *secret.Cipher) *SessionRepository {
	return &SessionRepository{pool: pool, cipher: cipher}
}

// jellycompatTokenAAD binds a streamapp_* token ciphertext to its session row,
// keyed by the session token (the table's primary key). The session token
// itself is not encrypted (it is matched by value on lookup), so it is a stable,
// known identifier on both the read and write paths.
func jellycompatTokenAAD(column, token string) string {
	return secret.RowAAD("jellycompat_sessions", column, token)
}

func (r *SessionRepository) scanCompatSession(row pgx.Row) (*Session, error) {
	var session Session
	err := row.Scan(
		&session.Token,
		&session.Username,
		&session.AccountUsername,
		&session.ProfileID,
		&session.ProfileName,
		&session.PseudoUserID,
		&session.StreamAppUserID,
		&session.StreamAppAccessToken,
		&session.StreamAppRefreshToken,
		&session.StreamAppTokenExpiry,
		&session.CreatedAt,
		&session.ExpiresAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrSessionNotFound
		}
		return nil, fmt.Errorf("scan compat session: %w", err)
	}
	// Decrypt the bridged Silo access/refresh tokens (read-path contract).
	if session.StreamAppAccessToken, err = r.cipher.DecryptIfEncrypted(session.StreamAppAccessToken, jellycompatTokenAAD("streamapp_access_token", session.Token)); err != nil {
		return nil, fmt.Errorf("%w: decrypt streamapp access token: %w", errSessionUnreadable, err)
	}
	if session.StreamAppRefreshToken, err = r.cipher.DecryptIfEncrypted(session.StreamAppRefreshToken, jellycompatTokenAAD("streamapp_refresh_token", session.Token)); err != nil {
		return nil, fmt.Errorf("%w: decrypt streamapp refresh token: %w", errSessionUnreadable, err)
	}
	// The login session is not a column: the bridged refresh token names
	// it, and refreshing keeps it, so rows stored before the compat session
	// tracked it are covered too. Without it the session cannot be checked,
	// so it fails closed.
	if session.LoginSessionID, err = auth.StoredRefreshTokenSessionID(session.StreamAppRefreshToken); err != nil {
		return nil, fmt.Errorf("%w: read login session: %w", errSessionUnreadable, err)
	}
	return &session, nil
}

// encryptTokens encrypts the session's bridged Silo access and refresh
// tokens for storage (write-path contract).
func (r *SessionRepository) encryptTokens(session Session) (accessToken, refreshToken string, err error) {
	accessToken, err = r.cipher.Encrypt(session.StreamAppAccessToken, jellycompatTokenAAD("streamapp_access_token", session.Token))
	if err != nil {
		return "", "", fmt.Errorf("encrypt streamapp access token: %w", err)
	}
	refreshToken, err = r.cipher.Encrypt(session.StreamAppRefreshToken, jellycompatTokenAAD("streamapp_refresh_token", session.Token))
	if err != nil {
		return "", "", fmt.Errorf("encrypt streamapp refresh token: %w", err)
	}
	return accessToken, refreshToken, nil
}

// Upsert inserts or updates a compat session.
func (r *SessionRepository) Upsert(ctx context.Context, session Session) error {
	return r.upsert(ctx, r.pool, session)
}

// UpsertTx is Upsert inside tx.
func (r *SessionRepository) UpsertTx(ctx context.Context, tx pgx.Tx, session Session) error {
	return r.upsert(ctx, tx, session)
}

type sessionExecer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func (r *SessionRepository) upsert(ctx context.Context, db sessionExecer, session Session) error {
	if session.Token == "" {
		session.Token = uuid.NewString()
	}

	accessToken, refreshToken, err := r.encryptTokens(session)
	if err != nil {
		return err
	}

	_, err = db.Exec(ctx, `
		INSERT INTO jellycompat_sessions (
			token, username, account_username, profile_id, profile_name, pseudo_user_id,
			streamapp_user_id, streamapp_access_token, streamapp_refresh_token,
			streamapp_token_expiry, created_at, expires_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9,
			$10, $11, $12
		)
		ON CONFLICT (token) DO UPDATE SET
			username = EXCLUDED.username,
			account_username = EXCLUDED.account_username,
			profile_id = EXCLUDED.profile_id,
			profile_name = EXCLUDED.profile_name,
			pseudo_user_id = EXCLUDED.pseudo_user_id,
			streamapp_user_id = EXCLUDED.streamapp_user_id,
			streamapp_access_token = EXCLUDED.streamapp_access_token,
			streamapp_refresh_token = EXCLUDED.streamapp_refresh_token,
			streamapp_token_expiry = EXCLUDED.streamapp_token_expiry,
			created_at = EXCLUDED.created_at,
			expires_at = EXCLUDED.expires_at
	`,
		session.Token,
		session.Username,
		session.AccountUsername,
		session.ProfileID,
		session.ProfileName,
		session.PseudoUserID,
		session.StreamAppUserID,
		accessToken,
		refreshToken,
		session.StreamAppTokenExpiry,
		session.CreatedAt,
		session.ExpiresAt,
	)
	if err != nil {
		return fmt.Errorf("upsert compat session: %w", err)
	}
	return nil
}

// UpdateByToken rewrites a stored compat session. It never inserts: when the
// row is gone (signed out, swept after expiry, or deleted by an account-wide
// revocation) it returns ErrSessionNotFound, so a token refresh that races a
// revocation cannot bring the session back.
func (r *SessionRepository) UpdateByToken(ctx context.Context, session Session) error {
	accessToken, refreshToken, err := r.encryptTokens(session)
	if err != nil {
		return err
	}

	tag, err := r.pool.Exec(ctx, `
		UPDATE jellycompat_sessions SET
			username = $2,
			account_username = $3,
			profile_id = $4,
			profile_name = $5,
			pseudo_user_id = $6,
			streamapp_user_id = $7,
			streamapp_access_token = $8,
			streamapp_refresh_token = $9,
			streamapp_token_expiry = $10,
			created_at = $11,
			expires_at = $12
		WHERE token = $1
	`,
		session.Token,
		session.Username,
		session.AccountUsername,
		session.ProfileID,
		session.ProfileName,
		session.PseudoUserID,
		session.StreamAppUserID,
		accessToken,
		refreshToken,
		session.StreamAppTokenExpiry,
		session.CreatedAt,
		session.ExpiresAt,
	)
	if err != nil {
		return fmt.Errorf("update compat session: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrSessionNotFound
	}
	return nil
}

// GetByToken loads an active compat session by token.
func (r *SessionRepository) GetByToken(ctx context.Context, token string, now time.Time) (*Session, error) {
	return r.scanCompatSession(r.pool.QueryRow(ctx,
		`SELECT `+jellycompatSessionColumns+`
		FROM jellycompat_sessions
		WHERE token = $1 AND expires_at > $2`,
		token, now,
	))
}

// DeleteByToken removes a compat session by token.
func (r *SessionRepository) DeleteByToken(ctx context.Context, token string) error {
	tag, err := r.pool.Exec(ctx, `DELETE FROM jellycompat_sessions WHERE token = $1`, token)
	if err != nil {
		return fmt.Errorf("delete compat session: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrSessionNotFound
	}
	return nil
}

// PurgeProfile deletes the compat sessions signed in as a deleted profile.
// The Postgres user store deletes them in the profile's own transaction; this
// covers a profile held in another store.
func (r *SessionRepository) PurgeProfile(ctx context.Context, userID int, profileID string) error {
	if _, err := r.pool.Exec(ctx,
		`DELETE FROM jellycompat_sessions WHERE streamapp_user_id = $1 AND profile_id = $2`,
		userID, profileID); err != nil {
		return fmt.Errorf("delete compat sessions for user %d profile %s: %w", userID, profileID, err)
	}
	return nil
}

// PseudoUserTokens returns the tokens of up to limit unexpired compat
// sessions signed in as the pseudo-user id, the most recently refreshed
// first. expires_at can't give that order: it also depends on the limit each
// session was stored under. The caller checks each one's login session.
func (r *SessionRepository) PseudoUserTokens(ctx context.Context, id uuid.UUID, now time.Time, limit int) ([]string, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT token
		FROM jellycompat_sessions
		WHERE pseudo_user_id = $1 AND expires_at > $2
		ORDER BY streamapp_token_expiry DESC
		LIMIT $3`, id, now, limit)
	if err != nil {
		return nil, fmt.Errorf("find compat sessions for pseudo-user: %w", err)
	}
	tokens, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("find compat sessions for pseudo-user: %w", err)
	}
	return tokens, nil
}

// DeleteExpired removes expired compat sessions.
func (r *SessionRepository) DeleteExpired(ctx context.Context, now time.Time) (int, error) {
	tag, err := r.pool.Exec(ctx, `DELETE FROM jellycompat_sessions WHERE expires_at <= $1`, now)
	if err != nil {
		return 0, fmt.Errorf("delete expired compat sessions: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// outlastsLimitSQL matches a compat session that would last longer than the
// limit, $1 seconds, from now. Now is the database's clock, so a server whose
// own clock is behind cannot end sessions other servers serve. A session created
// after now does not match: the database's clock is behind too, as on a board
// that starts before its time is set, and an end set by it could already be over
// once it is. Sessions older than that wrong time still match.
const outlastsLimitSQL = `(expires_at > now() + make_interval(secs => $1) AND created_at <= now())`

// capExpiryBatchSize bounds how many sessions one CapExpiry statement locks.
const capExpiryBatchSize = 5000

// CapExpiry shortens every compat session that would last longer than ttl from
// now to end then (see outlastsLimitSQL). It never extends one. It never waits
// either, so it cannot deadlock with a sign-out or a token refresh: it skips a
// session another transaction holds, which is being ended or is in use and
// shortened by its next lookup. It commits in batches, so lookups wait only
// briefly for it and a pass cut short keeps what it did.
func (r *SessionRepository) CapExpiry(ctx context.Context, ttl time.Duration) error {
	for {
		tag, err := r.pool.Exec(ctx, `
			WITH long AS MATERIALIZED (
				SELECT token FROM jellycompat_sessions WHERE `+outlastsLimitSQL+`
				LIMIT $2
				FOR UPDATE SKIP LOCKED
			)
			UPDATE jellycompat_sessions s SET expires_at = now() + make_interval(secs => $1)
			FROM long WHERE s.token = long.token`, ttl.Seconds(), capExpiryBatchSize)
		if err != nil {
			return fmt.Errorf("shorten compat sessions: %w", err)
		}
		if tag.RowsAffected() < capExpiryBatchSize {
			return nil
		}
	}
}

// RenewExpiry gives a compat session in use the full ttl from the database's now
// when less than half of it is left or the session would outlast it (see
// outlastsLimitSQL), and otherwise leaves it. It returns the stored expiry, or
// ErrSessionNotFound when the session was signed out. The caller has checked
// that the session is not over: checking again here by the database's clock would
// sign out an app in use through a server whose clock is behind. It writes
// nothing else, so it cannot undo a token refresh that committed meanwhile.
func (r *SessionRepository) RenewExpiry(ctx context.Context, token string, ttl time.Duration) (time.Time, error) {
	var expiresAt time.Time
	err := r.pool.QueryRow(ctx, `
		UPDATE jellycompat_sessions SET expires_at = CASE
			WHEN expires_at < now() + make_interval(secs => $1) / 2 OR `+outlastsLimitSQL+`
			THEN now() + make_interval(secs => $1)
			ELSE expires_at END
		WHERE token = $2
		RETURNING expires_at`, ttl.Seconds(), token).Scan(&expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, ErrSessionNotFound
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("renew compat session: %w", err)
	}
	return expiresAt, nil
}
