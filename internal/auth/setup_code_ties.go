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

// EndSessionsTiedTo ends the sessions still tied to sessionID, a session of
// userID that was just ended some other way (signed out, or ended from
// Signed-in sessions): a device it approved within sessionTieWindow, a
// playback handoff it started, and on from those. It does so only for a
// session a setup code opened or let in; every other session's approvals
// stand on their own. It runs in its own transaction, after the one that
// ended sessionID, so it can take the account lock before the session rows
// as the approval and collection paths do. It answers the sessions it ended.
func (r *SessionRepository) EndSessionsTiedTo(ctx context.Context, userID int, sessionID string) ([]string, error) {
	var ended []string
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := lockUser(ctx, tx, userID); err != nil {
			return err
		}
		var fromSetupCode bool
		err := tx.QueryRow(ctx, fromSetupCodeSQL, sessionID, userID).Scan(&fromSetupCode)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !fromSetupCode) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading whether a setup code let the session in: %w", err)
		}
		if err := lockIdentitiesBeforeSessions(ctx, tx, userID, false); err != nil {
			return err
		}
		ended, err = endTiedSessionsTx(ctx, tx, userID, sessionID)
		return err
	})
	return ended, err
}
