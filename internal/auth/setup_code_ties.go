package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// sessionTieWindow is how long a device stays tied to the setup code's
// session (or a session it let in) that approved it: ending the approver
// within it also ends the device. After it the device stands on its own and
// is ended only by name. A playback handoff stays tied for its whole life.
const sessionTieWindow = 24 * time.Hour

// tiedSessionsSQL lists session $1 of account $2 and every session still tied
// to it: one it approved ($3 seconds ago at most, or a playback handoff at any
// age), and on from those. A device past the window is not followed, so what
// it let in stands with it.
const tiedSessionsSQL = `WITH RECURSIVE tied AS (
		SELECT id FROM auth_sessions WHERE id = $1 AND user_id = $2
		UNION
		SELECT s.id FROM auth_sessions s JOIN tied t ON s.approved_by_session_id = t.id
		WHERE s.user_id = $2 AND (s.purpose = '` + models.SessionPurposeRemotePlayback + `' OR s.created_at > NOW() - make_interval(secs => $3))
	) SELECT id FROM tied`

// fromSetupCodeSQL reports whether session $1 was opened by a setup code or
// let in, directly or through others, by a session one opened.
const fromSetupCodeSQL = `SELECT s.opened_via IS NOT DISTINCT FROM 'setup_code' OR (s.approved_by_session_id IS NOT NULL AND EXISTS (
		WITH RECURSIVE up AS (
			SELECT a.id, a.approved_by_session_id, a.opened_via FROM auth_sessions a WHERE a.id = s.approved_by_session_id
			UNION
			SELECT p.id, p.approved_by_session_id, p.opened_via FROM auth_sessions p JOIN up ON p.id = up.approved_by_session_id
		) SELECT 1 FROM up WHERE up.opened_via = 'setup_code'))
	FROM auth_sessions s WHERE s.id = $1 AND s.user_id = $2`

// endTiedSessionsTx ends session rootID and every session still tied to it
// (tiedSessionsSQL), and denies any approval among them that no device has
// collected yet. tx holds the account row lock (a device collecting an
// approval takes it too, so none slips in between) and the provider
// identities, taken before the sessions as every path that ends sessions
// does. It answers the sessions it ended, rootID first when it was live.
func endTiedSessionsTx(ctx context.Context, tx pgx.Tx, userID int, rootID string) ([]string, error) {
	window := sessionTieWindow.Seconds()
	if err := lockSessionsInOrder(ctx, tx, `s.id IN (`+tiedSessionsSQL+`) AND s.revoked_at IS NULL`, rootID, userID, window); err != nil {
		return nil, err
	}
	var ended []string
	if err := tx.QueryRow(ctx, `WITH ended AS (
			UPDATE auth_sessions SET revoked_at = NOW()
			WHERE id IN (`+tiedSessionsSQL+`) AND revoked_at IS NULL AND expires_at > NOW() RETURNING id
		)
		SELECT COALESCE(array_agg(id ORDER BY id <> $1, id), '{}') FROM ended`, rootID, userID, window).Scan(&ended); err != nil {
		return nil, fmt.Errorf("ending the tied sessions: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE device_login_requests SET status = $4, denied_at = NOW(), updated_at = NOW()
		WHERE approved_by_session_id IN (`+tiedSessionsSQL+`) AND status = $5`,
		rootID, userID, window, DeviceLoginStatusDenied, DeviceLoginStatusApproved); err != nil {
		return nil, fmt.Errorf("withdrawing the tied sessions' approvals: %w", err)
	}
	return ended, nil
}

// endSetupCodeSessionTx undoes what a setup code's session did, in tx, which
// holds the account row lock: it ends the session and every session still
// tied to it (endTiedSessionsTx), taking the provider identities first. It
// answers the sessions it ended, the setup code's own first when it was live.
func endSetupCodeSessionTx(ctx context.Context, tx pgx.Tx, userID int, sessionID string) ([]string, error) {
	if err := lockIdentitiesBeforeSessions(ctx, tx, userID, false); err != nil {
		return nil, err
	}
	return endTiedSessionsTx(ctx, tx, userID, sessionID)
}

// setupCodeTie reads, before any lock, the account that owns session id and
// whether ending the session must also end the sessions tied to it: whether
// a setup code opened it or let it in (fromSetupCodeSQL). A session's
// ancestry is fixed when it is created, so the unlocked read holds. An
// unknown session answers tied false, so the caller's own path reports it.
func (r *SessionRepository) setupCodeTie(ctx context.Context, id string) (owner int, tied bool, err error) {
	err = r.pool.QueryRow(ctx, `SELECT user_id FROM auth_sessions WHERE id = $1`, id).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("reading the session's account: %w", err)
	}
	if err := r.pool.QueryRow(ctx, fromSetupCodeSQL, id, owner).Scan(&tied); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, false, fmt.Errorf("reading whether a setup code let the session in: %w", err)
	}
	return owner, tied, nil
}

// lockTiedSessionsTx takes, in tx, which already holds userID's account row,
// the provider identities and then session id and every session tied to it
// in id order: the order every path that ends sessions takes them in, so
// ending a phone and its TVs together can't deadlock with another of them.
func lockTiedSessionsTx(ctx context.Context, tx pgx.Tx, userID int, id string) error {
	if err := lockIdentitiesBeforeSessions(ctx, tx, userID, false); err != nil {
		return err
	}
	return lockSessionsInOrder(ctx, tx, `s.id IN (`+tiedSessionsSQL+`)`, id, userID, sessionTieWindow.Seconds())
}

// endSessionAndTied ends session id of userID, which a setup code opened or
// let in, together with every session still tied to it, in one
// transaction: the account row, the identities, then the sessions in id
// order. It answers the tied sessions it ended, not id itself; an unknown
// session is ErrSessionNotFound.
func (r *SessionRepository) endSessionAndTied(ctx context.Context, userID int, id string) ([]string, error) {
	var tied []string
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := lockUser(ctx, tx, userID); err != nil {
			return err
		}
		if err := lockTiedSessionsTx(ctx, tx, userID, id); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE auth_sessions SET revoked_at = NOW() WHERE id = $1 AND user_id = $2`, id, userID)
		if err != nil {
			return fmt.Errorf("revoking session: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrSessionNotFound
		}
		tied, err = endTiedSessionsTx(ctx, tx, userID, id)
		return err
	})
	return tied, err
}
