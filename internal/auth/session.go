package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/models"
)

type sessionExecQuerier interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// ErrSessionNotFound is returned when a session ID does not exist.
var ErrSessionNotFound = errors.New("session not found")

// IsSessionNotFound returns true if the error is a "session not found" error.
func IsSessionNotFound(err error) bool {
	return errors.Is(err, ErrSessionNotFound)
}

// sessionColumns is the list of columns returned by all session SELECT queries.
const sessionColumns = `id, user_id, device_name, COALESCE(device_id, '') AS device_id, COALESCE(device_platform, '') AS device_platform, COALESCE(host(ip_address), '') AS ip_address, created_at, expires_at, revoked_at, impersonator_user_id, impersonation_started_at, identity_id, provider_since, last_seen_at, purpose, COALESCE(bound_profile_id, '') AS bound_profile_id, absolute_expires_at, device_key_id::text AS device_key_id, COALESCE(verified_login_binding, '') AS verified_login_binding, COALESCE(opened_via, '') AS opened_via`

// SessionRepository provides CRUD operations for the auth_sessions table.
type SessionRepository struct {
	pool *pgxpool.Pool
}

// NewSessionRepository creates a new SessionRepository backed by the given pool.
func NewSessionRepository(pool *pgxpool.Pool) *SessionRepository {
	return &SessionRepository{pool: pool}
}

// scanSession scans a single row into a *models.AuthSession.
func scanSession(row pgx.Row) (*models.AuthSession, error) {
	var s models.AuthSession
	err := row.Scan(
		&s.ID,
		&s.UserID,
		&s.DeviceName,
		&s.DeviceID,
		&s.DevicePlatform,
		&s.IPAddress,
		&s.CreatedAt,
		&s.ExpiresAt,
		&s.RevokedAt,
		&s.ImpersonatorUserID,
		&s.ImpersonationStartedAt,
		&s.IdentityID,
		&s.ProviderSince,
		&s.LastSeenAt,
		&s.Purpose,
		&s.BoundProfileID,
		&s.AbsoluteExpiresAt,
		&s.DeviceKeyID,
		&s.VerifiedLoginBinding,
		&s.OpenedVia,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrSessionNotFound
		}
		return nil, fmt.Errorf("scanning session: %w", err)
	}
	return &s, nil
}

// scanSessions scans multiple rows into a []*models.AuthSession slice.
func scanSessions(rows pgx.Rows) ([]*models.AuthSession, error) {
	var sessions []*models.AuthSession
	for rows.Next() {
		var s models.AuthSession
		err := rows.Scan(
			&s.ID,
			&s.UserID,
			&s.DeviceName,
			&s.DeviceID,
			&s.DevicePlatform,
			&s.IPAddress,
			&s.CreatedAt,
			&s.ExpiresAt,
			&s.RevokedAt,
			&s.ImpersonatorUserID,
			&s.ImpersonationStartedAt,
			&s.IdentityID,
			&s.ProviderSince,
			&s.LastSeenAt,
			&s.Purpose,
			&s.BoundProfileID,
			&s.AbsoluteExpiresAt,
			&s.DeviceKeyID,
			&s.VerifiedLoginBinding,
			&s.OpenedVia,
		)
		if err != nil {
			return nil, fmt.Errorf("scanning session row: %w", err)
		}
		sessions = append(sessions, &s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating session rows: %w", err)
	}
	return sessions, nil
}

// errSessionOriginMissing refuses a new login session that records no way it
// was opened. A session with none is treated as one older than the record,
// which keeps what such sessions kept (SessionOrigin.Allows), so a new
// sign-in path that forgot its OpenedVia would hand out more than its kind
// may have.
var errSessionOriginMissing = errors.New("a new login session must record how it was opened")

// Create inserts a new auth session as given; see insertSession. Tests and
// fixtures call it, and only they: it also writes a session with no
// OpenedVia, standing for one older than the record of how sessions are
// opened. Every sign-in path opens its session with createWithQuerier, which
// refuses that.
func (r *SessionRepository) Create(ctx context.Context, session models.AuthSession) error {
	return r.insertSession(ctx, r.pool, session)
}

// createWithQuerier inserts the new login session a sign-in opens, using the
// provided exec-capable database handle so callers can participate in an
// existing transaction (insertSession). The session must record how it was
// opened (OpenedVia); one that does not is errSessionOriginMissing and is not
// written.
func (r *SessionRepository) createWithQuerier(
	ctx context.Context,
	db sessionExecQuerier,
	session models.AuthSession,
) error {
	if session.OpenedVia == "" {
		return errSessionOriginMissing
	}
	return r.insertSession(ctx, db, session)
}

// insertSession inserts a new auth session. If the session's ID is empty, a
// new UUID is generated via crypto/rand (through github.com/google/uuid). The
// device a sign-in transport attached to ctx (WithClientDevice) is recorded
// on it. A session opened by an app device key carries DeviceKeyID; the
// caller holds the account and key row locks (lockDeviceKey) in the same
// transaction, so a concurrent revocation of the key also ends this session.
func (r *SessionRepository) insertSession(
	ctx context.Context,
	db sessionExecQuerier,
	session models.AuthSession,
) error {
	if session.ID == "" {
		session.ID = uuid.New().String()
	}
	applyClientDevice(ctx, &session)
	if session.Purpose == "" {
		session.Purpose = models.SessionPurposeAccount
	}

	// A session opened through a provider identity is vouched for from now
	// unless it continues an older chain (a device sign-in approved from a
	// provider session).
	if session.IdentityID != nil && session.ProviderSince == nil {
		now := time.Now()
		session.ProviderSince = &now
	}

	query := `INSERT INTO auth_sessions
		(id, user_id, device_name, ip_address, expires_at, impersonator_user_id, impersonation_started_at, identity_id, provider_since, device_id, device_platform, purpose, bound_profile_id, absolute_expires_at, device_key_id, opened_via, via_device_sign_in)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULLIF($10, ''), NULLIF($11, ''), $12, NULLIF($13, ''), $14, $15::uuid, NULLIF($16, ''), $17)`

	// ip_address is a Postgres inet column; an empty string fails the
	// inet input parser (SQLSTATE 22P02). Pass NULL when the caller
	// couldn't determine a client IP — e.g. ABS-compat logins that
	// validate creds in-process without a real request to read from.
	var ipArg any
	if session.IPAddress != "" {
		ipArg = session.IPAddress
	}

	_, err := db.Exec(ctx, query,
		session.ID,
		session.UserID,
		session.DeviceName,
		ipArg,
		session.ExpiresAt,
		session.ImpersonatorUserID,
		session.ImpersonationStartedAt,
		session.IdentityID,
		session.ProviderSince,
		session.DeviceID,
		session.DevicePlatform,
		session.Purpose,
		session.BoundProfileID,
		session.AbsoluteExpiresAt,
		session.DeviceKeyID,
		session.OpenedVia,
		// via_device_sign_in is derived, never set on its own: see
		// models.AuthSession.OpenedVia.
		session.OpenedVia == models.SessionOpenedDeviceLogin,
	)
	if err != nil {
		return fmt.Errorf("creating session: %w", err)
	}
	return nil
}

// GetByID retrieves a session by its ID.
func (r *SessionRepository) GetByID(ctx context.Context, id string) (*models.AuthSession, error) {
	query := `SELECT ` + sessionColumns + ` FROM auth_sessions WHERE id = $1`
	return scanSession(r.pool.QueryRow(ctx, query, id))
}

// OpenedByGrantedApp reports whether another app's key opened the session:
// a device key enrolled through a grant, or one whose row is not stored,
// failing closed as ReadSessionOrigin's GrantKey does.
func (r *SessionRepository) OpenedByGrantedApp(ctx context.Context, session *models.AuthSession) (bool, error) {
	if session.DeviceKeyID == nil {
		return false, nil
	}
	var enrolledVia string
	err := r.pool.QueryRow(ctx, `SELECT enrolled_via FROM auth_device_keys WHERE id = $1`, *session.DeviceKeyID).Scan(&enrolledVia)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading the session's device key: %w", err)
	}
	return enrolledVia == models.AppKeyEnrolledGrant, nil
}

// LiveSession returns the user's session when it is live: the user's own, not
// revoked and not expired. Any other session is ErrSessionNotFound.
func (r *SessionRepository) LiveSession(ctx context.Context, userID int, sessionID string) (*models.AuthSession, error) {
	session, err := r.GetByID(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if session.UserID != userID || session.RevokedAt != nil || !session.ExpiresAt.After(time.Now()) {
		return nil, ErrSessionNotFound
	}
	return session, nil
}

// SessionKey is the keyset position of one session in the
// (created_at DESC, id DESC) order ListByUserPage serves.
type SessionKey struct {
	CreatedAt time.Time
	ID        string
}

// ListByUserPage returns up to limit of the user's live sessions (not
// expired, not revoked), newest first by (created_at DESC, id DESC), and
// strictly after the key when one is given. v2 listSessions pages with it;
// v1's ListByUser is unchanged. Callers that need has_more ask for limit+1.
func (r *SessionRepository) ListByUserPage(ctx context.Context, userID int, after *SessionKey, limit int) ([]*models.AuthSession, error) {
	args := []any{userID}
	query := `SELECT ` + sessionColumns + ` FROM auth_sessions
		WHERE user_id = $1 AND expires_at > NOW() AND revoked_at IS NULL`
	if after != nil {
		args = append(args, after.CreatedAt, after.ID)
		query += fmt.Sprintf(` AND (created_at, id) < ($%d::timestamptz, $%d)`, len(args)-1, len(args))
	}
	args = append(args, limit)
	query += fmt.Sprintf(` ORDER BY created_at DESC, id DESC LIMIT $%d`, len(args))
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing session page for user %d: %w", userID, err)
	}
	defer rows.Close()

	return scanSessions(rows)
}

// lockSessionsInOrder locks the sessions sessionWhere selects (a condition
// on auth_sessions s, with args) in id order. Every path that ends or deletes
// several sessions calls it, with the condition of its own write, before
// that write: one statement updating many rows locks them in whatever order
// it scans them, and two such statements over shared rows can each hold one
// the other needs. A separate locking read with ORDER BY locks in id order
// (the lock step runs above the sort), so every multi-session ender takes
// shared rows in one order. Ending a session writes only its row, so the
// session rows come before any request row a path writes afterwards.
func lockSessionsInOrder(ctx context.Context, db sessionExecQuerier, sessionWhere string, args ...any) error {
	if _, err := db.Exec(ctx, `SELECT s.id FROM auth_sessions s WHERE `+sessionWhere+` ORDER BY s.id FOR UPDATE`, args...); err != nil {
		return fmt.Errorf("locking login sessions: %w", err)
	}
	return nil
}

// Revoke sets revoked_at to NOW() for the given session.
func (r *SessionRepository) Revoke(ctx context.Context, id string) error {
	query := `UPDATE auth_sessions SET revoked_at = NOW() WHERE id = $1`
	tag, err := r.pool.Exec(ctx, query, id)
	if err != nil {
		return fmt.Errorf("revoking session: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrSessionNotFound
	}
	return nil
}

// revokeChecked revokes one session in a transaction holding its row lock.
// check judges the locked session and may refuse it; an unknown session is
// ErrSessionNotFound. Revoking a revoked session succeeds and keeps its
// original revocation time. audit records the domain action only when the
// session was still live, so a repeated revocation records nothing. For a
// session a setup code opened or let in, the same transaction also ends the
// sessions still tied to it (endTiedSessionsTx), which it answers.
func (r *SessionRepository) revokeChecked(ctx context.Context, id string, check func(*models.AuthSession) error,
	audit func(pgx.Tx, *models.AuthSession) (*auditmutation.Entry, error)) ([]string, error) {
	owner, tied, err := r.setupCodeTie(ctx, id)
	if err != nil {
		return nil, err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("beginning session revocation: %w", err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanupCtx)
	}()
	// The audit row's account locks come before the session lock, the order
	// RevokeAsAdmin takes them in. Ending tied sessions also takes the
	// owner's account row, which a device collecting an approval takes too,
	// then the identities and every tied session in id order.
	if tied {
		if err := auditmutation.LockAccountWithActors(ctx, tx, owner, auditmutation.AccountNoKeyUpdate); err != nil {
			return nil, err
		}
		if err := lockTiedSessionsTx(ctx, tx, owner, id); err != nil {
			return nil, err
		}
	} else if err := auditmutation.LockActors(ctx, tx); err != nil {
		return nil, err
	}
	session, err := scanSession(tx.QueryRow(ctx, `SELECT `+sessionColumns+` FROM auth_sessions WHERE id = $1 FOR UPDATE`, id))
	if err != nil {
		return nil, err
	}
	if err := check(session); err != nil {
		return nil, err
	}
	// Expiry is judged on the database clock, as RevokeAsAdmin judges it.
	var unexpired bool
	if err := tx.QueryRow(ctx, `UPDATE auth_sessions SET revoked_at = COALESCE(revoked_at, NOW()) WHERE id = $1
		RETURNING expires_at > NOW()`, id).Scan(&unexpired); err != nil {
		return nil, fmt.Errorf("revoking session: %w", err)
	}
	var ended []string
	if tied && session.UserID == owner {
		if ended, err = endTiedSessionsTx(ctx, tx, owner, id); err != nil {
			return nil, err
		}
	}
	var entry *auditmutation.Entry
	if session.RevokedAt == nil && unexpired {
		if entry, err = audit(tx, session); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing session revocation: %w", err)
	}
	auditmutation.CommitMutation(ctx, entry)
	return ended, nil
}

// RevokeAllByUser sets revoked_at to NOW() for all active sessions owned by a user.
func (r *SessionRepository) RevokeAllByUser(ctx context.Context, userID int) error {
	query := `UPDATE auth_sessions SET revoked_at = NOW() WHERE user_id = $1 AND revoked_at IS NULL`
	if _, err := r.pool.Exec(ctx, query, userID); err != nil {
		return fmt.Errorf("revoking sessions for user %d: %w", userID, err)
	}
	return nil
}

// RevokeAllByImpersonator sets revoked_at to NOW() for all active impersonation
// sessions started by the given impersonator.
func (r *SessionRepository) RevokeAllByImpersonator(ctx context.Context, userID int) error {
	query := `UPDATE auth_sessions SET revoked_at = NOW() WHERE impersonator_user_id = $1 AND revoked_at IS NULL`
	if _, err := r.pool.Exec(ctx, query, userID); err != nil {
		return fmt.Errorf("revoking impersonation sessions for user %d: %w", userID, err)
	}
	return nil
}

// IsValid checks whether a session is active: it must exist, not be revoked
// (revoked_at IS NULL), and not be expired (expires_at > NOW()).
func (r *SessionRepository) IsValid(ctx context.Context, id string) (bool, error) {
	query := `SELECT EXISTS(
		SELECT 1 FROM auth_sessions
		WHERE id = $1 AND revoked_at IS NULL AND expires_at > NOW()
	)`
	var valid bool
	err := r.pool.QueryRow(ctx, query, id).Scan(&valid)
	if err != nil {
		return false, fmt.Errorf("checking session validity: %w", err)
	}
	return valid, nil
}

// LiveSessions reports which of the given login sessions are still signed
// in. ids[i] is a session of account userIDs[i]; a session is live while its
// row exists for that account and is neither revoked nor expired. One query
// answers for all of them. It is for a caller that rechecks many sessions at
// once and needs none of their authority: the periodic check of the login
// sessions behind the media responses a server is still writing.
func (r *SessionRepository) LiveSessions(ctx context.Context, ids []string, userIDs []int) (map[string]bool, error) {
	live := make(map[string]bool, len(ids))
	if len(ids) == 0 || len(ids) != len(userIDs) {
		return live, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT s.id FROM auth_sessions s
		JOIN unnest($1::text[], $2::int[]) AS c(id, user_id) ON s.id = c.id AND s.user_id = c.user_id
		WHERE s.revoked_at IS NULL AND s.expires_at > NOW()`, ids, userIDs)
	if err != nil {
		return nil, fmt.Errorf("checking session validity: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("checking session validity: %w", err)
		}
		live[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("checking session validity: %w", err)
	}
	return live, nil
}

// SessionAuthority is what an active login session may act with.
type SessionAuthority struct {
	// Role is the account's current role, or "user" for a remote-playback
	// session whatever the account's role is.
	Role string
	// Purpose is the session's purpose (models.SessionPurposeAccount or
	// models.SessionPurposeRemotePlayback).
	Purpose string
	// BoundProfileID is the only profile a remote-playback session may act
	// as; empty for an ordinary sign-in.
	BoundProfileID string
	// Kind is the kind of session, by how it was opened, that operations
	// decide for apart from the person's own sessions; empty for every
	// other session. The auth middleware copies it onto the claims.
	Kind SessionKind
	// GrantedAppKeyID is, for a SessionKindGrantedApp session, the device
	// key that opened it; empty for every other session. The auth
	// middleware copies it onto the claims beside Kind.
	GrantedAppKeyID string
	GrantedAppName  string
}

// SessionKind names a kind of login session, by how it was opened, that
// each operation states its own decision for (apiv2's OriginDecisions).
// Only a session another app's key opened is judged apart today.
type SessionKind string

// SessionKindGrantedApp is a login session a device key enrolled through a
// grant opened: another app the person allowed. A session naming a device
// key whose row is not stored counts too, failing closed, as in
// SessionOrigin.GrantKey.
const SessionKindGrantedApp SessionKind = "granted_app"

// IsRemotePlayback reports whether the session is a remote-playback handoff.
func (a SessionAuthority) IsRemotePlayback() bool {
	return a.Purpose == models.SessionPurposeRemotePlayback
}

// Narrow applies the session's authority to claims read from one of its
// tokens. A remote-playback session acts as its bound profile with the
// account role "user", whatever its token says: tokens an older release
// issued before the session was bound say nothing about it.
func (a SessionAuthority) Narrow(claims *Claims) {
	if claims == nil || !a.IsRemotePlayback() {
		return
	}
	claims.Role = models.RoleUser
	claims.SessionPurpose = models.SessionPurposeRemotePlayback
	claims.ProfileID = a.BoundProfileID
}

// ActiveSession reports whether a session of account userID is active, as
// IsValid does, and returns its authority: the current role of the account it
// belongs to and, for a remote-playback session, the profile it is bound to.
// All of it comes from one indexed lookup, so the per-request authentication
// check costs no extra round trip. userID is the account the credential
// names: every token Silo mints names its session's own account, so a token
// pairing one account with another account's session authenticates nobody.
// For an impersonation session the account is the one being viewed as.
// active is false, with no error, for a missing, revoked or expired session,
// a session of another account, and a remote-playback session that names no
// profile.
//
// The same lookup says whether another app's key opened the session
// (SessionKindGrantedApp): the session's device key is joined by its primary
// key, one more index lookup, so the gate that reads the kind costs no query
// of its own. The rule matches ReadSessionOrigin's GrantKey. For such a
// session the same row gives the key's id (GrantedAppKeyID), so the PIN
// check can count the app's attempts by its key without a read of its own.
func (r *SessionRepository) ActiveSession(ctx context.Context, id string, userID int) (authority SessionAuthority, active bool, err error) {
	query := `SELECT u.role, s.purpose, COALESCE(s.bound_profile_id, ''),
		s.device_key_id IS NOT NULL AND (k.id IS NULL OR k.enrolled_via = $3), COALESCE(s.device_key_id::text, ''),
		CASE WHEN k.enrolled_via = $3 AND k.grant_name_approved THEN k.name ELSE '' END
		FROM auth_sessions s
		JOIN users u ON u.id = s.user_id
		LEFT JOIN auth_device_keys k ON k.id = s.device_key_id
		WHERE s.id = $1 AND s.user_id = $2 AND s.revoked_at IS NULL AND s.expires_at > NOW()`
	var grantedApp bool
	var deviceKeyID string
	err = r.pool.QueryRow(ctx, query, id, userID, models.AppKeyEnrolledGrant).Scan(&authority.Role, &authority.Purpose, &authority.BoundProfileID, &grantedApp, &deviceKeyID, &authority.GrantedAppName)
	if errors.Is(err, pgx.ErrNoRows) {
		return SessionAuthority{}, false, nil
	}
	if err != nil {
		return SessionAuthority{}, false, fmt.Errorf("checking session validity: %w", err)
	}
	if authority.IsRemotePlayback() {
		if authority.BoundProfileID == "" {
			return SessionAuthority{}, false, nil
		}
		authority.Role = models.RoleUser
	}
	if grantedApp {
		if authority.Role == models.RoleAdmin {
			return SessionAuthority{}, false, nil
		}
		authority.Kind = SessionKindGrantedApp
		authority.GrantedAppKeyID = deviceKeyID
	}
	return authority, true, nil
}

// UpdateLastSeen records actual request activity. The database predicate also
// coalesces writes across API nodes and prevents an older observation from
// replacing a newer one. It never extends or reactivates a session.
func (r *SessionRepository) UpdateLastSeen(ctx context.Context, id string, observedAt time.Time) error {
	_, err := r.pool.Exec(ctx, `UPDATE auth_sessions SET last_seen_at = $2
		WHERE id = $1 AND revoked_at IS NULL AND expires_at > NOW()
		AND (last_seen_at IS NULL OR last_seen_at <= $2::timestamptz - INTERVAL '1 minute')`, id, observedAt)
	return err
}

// RevokeAsAdmin locks the actor and target in the same order as ownership
// transfers, so a transfer cannot race the owner-protection check. A nil
// sessionID revokes all live login sessions held by or impersonated from the
// target account and its Audiobookshelf- and Jellyfin-compatible sessions, and
// withdraws its uncollected device sign-in approvals. One session a setup
// code opened or let in ends in the same transaction as the sessions still
// tied to it (endTiedSessionsTx); RevokeAsAdminTied also answers those by
// id, so the caller can withdraw their direct connections.
func (r *SessionRepository) RevokeAsAdmin(ctx context.Context, actorID, userID int, sessionID *string) (int, error) {
	n, _, err := r.RevokeAsAdminTied(ctx, actorID, userID, sessionID)
	return n, err
}

// RevokeAsAdminTied is RevokeAsAdmin that also answers the sessions it
// ended because they were tied to the one session named.
func (r *SessionRepository) RevokeAsAdminTied(ctx context.Context, actorID, userID int, sessionID *string) (int, []string, error) {
	var tiedRoot bool
	if sessionID != nil {
		owner, tied, err := r.setupCodeTie(ctx, *sessionID)
		if err != nil {
			return 0, nil, err
		}
		tiedRoot = tied && owner == userID
	}
	return r.revokeAsAdmin(ctx, actorID, userID, sessionID, tiedRoot)
}

// revokeAsAdmin is RevokeAsAdminTied once it knows whether the one session
// named takes tied sessions along (tiedRoot).
func (r *SessionRepository) revokeAsAdmin(ctx context.Context, actorID, userID int, sessionID *string, tiedRoot bool) (int, []string, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanupCtx)
	}()
	// The audit row's accounts, an impersonator included, join that id order.
	if err := lockAdminActorAndTarget(ctx, tx, actorID, userID); err != nil {
		return 0, nil, err
	}
	// Sign out everywhere takes the account's identities, then its sessions
	// in id order (lockSessionsInOrder), then withdraws its device sign-in
	// approvals and ends its sign-in links, as revokeSignInsInTransaction does.
	var (
		withdrawn int64
		query     string
	)
	args := []any{userID}
	// A single session reports whether this call ended it: revoking a
	// session that was already over succeeds and records nothing.
	var wasLive bool
	if sessionID == nil {
		if err := lockIdentitiesBeforeSessions(ctx, tx, userID, false); err != nil {
			return 0, nil, err
		}
		if err := lockSessionsInOrder(ctx, tx, `(s.user_id = $1 OR s.impersonator_user_id = $1)
			AND s.revoked_at IS NULL AND s.expires_at > NOW()`, userID); err != nil {
			return 0, nil, err
		}
		query = `UPDATE auth_sessions SET revoked_at = NOW()
			WHERE (user_id = $1 OR impersonator_user_id = $1)
			AND revoked_at IS NULL AND expires_at > NOW()`
	} else {
		// A session a setup code let in takes the identities and every
		// session still tied to it, in id order, before its own row.
		if tiedRoot {
			if err := lockTiedSessionsTx(ctx, tx, userID, *sessionID); err != nil {
				return 0, nil, err
			}
		}
		err := tx.QueryRow(ctx, `SELECT revoked_at IS NULL AND expires_at > NOW() FROM auth_sessions
			WHERE user_id = $1 AND id = $2 FOR UPDATE`, userID, *sessionID).Scan(&wasLive)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil, ErrSessionNotFound
		}
		if err != nil {
			return 0, nil, err
		}
		query = `UPDATE auth_sessions SET revoked_at = COALESCE(revoked_at, NOW()) WHERE user_id = $1 AND id = $2`
		args = append(args, *sessionID)
	}
	tag, err := tx.Exec(ctx, query, args...)
	if err != nil {
		return 0, nil, err
	}
	if sessionID != nil && tag.RowsAffected() == 0 {
		return 0, nil, ErrSessionNotFound
	}
	if sessionID == nil {
		if withdrawn, err = withdrawDeviceSignInApprovalsInTransaction(ctx, tx, []int{userID}); err != nil {
			return 0, nil, err
		}
		if err := EndSignInLinksTx(ctx, tx, userID); err != nil {
			return 0, nil, err
		}
	}
	// Sign out everywhere also ends the account's other sign-ins; ending any
	// of them is worth a domain row, even with no login session left.
	ended := tag.RowsAffected() + withdrawn
	if sessionID == nil {
		for _, revoke := range []func(context.Context, pgx.Tx, []int) (int64, error){
			revokeAudiobookshelfSessionsInTransaction, deleteJellyfinSessionsInTransaction,
		} {
			n, err := revoke(ctx, tx, []int{userID})
			if err != nil {
				return 0, nil, err
			}
			ended += n
		}
	}
	var tied []string
	if tiedRoot {
		if tied, err = endTiedSessionsTx(ctx, tx, userID, *sessionID); err != nil {
			return 0, nil, err
		}
	}
	var audit *auditmutation.Entry
	switch {
	case sessionID != nil && wasLive:
		audit, err = auditmutation.RecordMutation(ctx, tx, auditmutation.ActionLoginSessionRevoked, auditmutation.TargetUser,
			strconv.Itoa(userID), http.StatusNoContent, auditmutation.Removed(auditFieldLoginSession, *sessionID))
	case sessionID == nil && ended > 0:
		audit, err = auditmutation.RecordMutation(ctx, tx, auditmutation.ActionLoginSessionsRevoked, auditmutation.TargetUser,
			strconv.Itoa(userID), http.StatusOK, auditmutation.Created(auditFieldRevokedLoginSessions, tag.RowsAffected()))
	}
	if err != nil {
		return 0, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, nil, err
	}
	auditmutation.CommitMutation(ctx, audit)
	return int(tag.RowsAffected()) + len(tied), tied, nil
}

// auditFieldRevokedLoginSessions counts the login sessions one sign-out
// everywhere ended.
const auditFieldRevokedLoginSessions = "revoked_login_sessions"

// ExtendExpiresAt pushes expires_at forward for an active session. The update
// only applies when the session is not revoked and has not already expired, so
// a successful call implies the session is still usable at newExpiresAt.
func (r *SessionRepository) ExtendExpiresAt(ctx context.Context, id string, newExpiresAt time.Time) error {
	query := `UPDATE auth_sessions
		SET expires_at = $2
		WHERE id = $1 AND revoked_at IS NULL AND expires_at > NOW()`
	tag, err := r.pool.Exec(ctx, query, id, newExpiresAt)
	if err != nil {
		return fmt.Errorf("extending session expiry: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrSessionNotFound
	}
	return nil
}

// DeleteExpired removes all sessions whose expires_at is in the past,
// regardless of their revocation status. Returns the number of deleted rows.
//
// Deleting a session clears the device_login_requests rows that name it
// (auth_session_id, the session a request produced, and
// preapproved_session_id, the session that approved it in advance), so the
// delete takes sessions before requests, the reverse of a plugin uninstall
// (see lockIdentitiesBeforeSessions). It therefore never waits: it skips a
// session another transaction holds, and a session naming a request row
// another transaction holds, and leaves that session for the next run.
func (r *SessionRepository) DeleteExpired(ctx context.Context) (int, error) {
	query := `
		WITH expired AS (
			SELECT id FROM auth_sessions WHERE expires_at < NOW() FOR UPDATE SKIP LOCKED
		), requests AS (
			SELECT id FROM device_login_requests
			WHERE auth_session_id IN (SELECT id FROM expired) OR preapproved_session_id IN (SELECT id FROM expired)
			FOR UPDATE SKIP LOCKED
		)
		DELETE FROM auth_sessions s USING expired e
		WHERE s.id = e.id AND NOT EXISTS (
			SELECT 1 FROM device_login_requests d
			WHERE (d.auth_session_id = s.id OR d.preapproved_session_id = s.id) AND d.id NOT IN (SELECT id FROM requests))`
	tag, err := r.pool.Exec(ctx, query)
	if err != nil {
		return 0, fmt.Errorf("deleting expired sessions: %w", err)
	}
	return int(tag.RowsAffected()), nil
}
