package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
// to it: one it approved within $3 seconds before $4 (now when $4 is null;
// the repair passes when the session ended), or a playback handoff at any
// age, and on from those. A device past the window is not followed, so what
// it let in stands with it.
const tiedSessionsSQL = `WITH RECURSIVE tied AS (
		SELECT id FROM auth_sessions WHERE id = $1 AND user_id = $2
		UNION
		SELECT s.id FROM auth_sessions s JOIN tied t ON s.approved_by_session_id = t.id
		WHERE s.user_id = $2 AND (s.purpose = '` + models.SessionPurposeRemotePlayback + `'
			OR s.created_at > COALESCE($4::timestamptz, NOW()) - make_interval(secs => $3))
	) SELECT id FROM tied`

// fromSetupCodeSQL reports whether session $1 of account $2 was opened by a
// setup code or let in, directly or through others, by a session one opened
// (setup_code_limited, recorded when the device collected its approval, so
// it holds after the approving session's row is gone).
const fromSetupCodeSQL = `SELECT s.opened_via IS NOT DISTINCT FROM 'setup_code' OR s.setup_code_limited
	FROM auth_sessions s WHERE s.id = $1 AND s.user_id = $2`

// endTiedSessionsTx ends session rootID and every session still tied to it
// (tiedSessionsSQL), and denies any approval among them that no device has
// collected yet. tx holds the account row lock (a device collecting an
// approval takes it too, so none slips in between) and the provider
// identities, taken before the sessions as every path that ends sessions
// does. It answers the sessions it ended, rootID first when it was live.
func endTiedSessionsTx(ctx context.Context, tx pgx.Tx, userID int, rootID string) ([]string, error) {
	return endTiedSessionsAsOfTx(ctx, tx, userID, rootID, nil)
}

// endTiedSessionsAsOfTx is endTiedSessionsTx with the tie window ending at
// asOf, when rootID ended, instead of now (nil).
func endTiedSessionsAsOfTx(ctx context.Context, tx pgx.Tx, userID int, rootID string, asOf *time.Time) ([]string, error) {
	window := sessionTieWindow.Seconds()
	if err := lockSessionsInOrder(ctx, tx, `s.id IN (`+tiedSessionsSQL+`) AND s.revoked_at IS NULL`, rootID, userID, window, asOf); err != nil {
		return nil, err
	}
	var ended []string
	if err := tx.QueryRow(ctx, `WITH ended AS (
			UPDATE auth_sessions SET revoked_at = NOW()
			WHERE id IN (`+tiedSessionsSQL+`) AND revoked_at IS NULL AND expires_at > NOW() RETURNING id
		)
		SELECT COALESCE(array_agg(id ORDER BY id <> $1, id), '{}') FROM ended`, rootID, userID, window, asOf).Scan(&ended); err != nil {
		return nil, fmt.Errorf("ending the tied sessions: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE device_login_requests SET status = $5, denied_at = NOW(), updated_at = NOW()
		WHERE approved_by_session_id IN (`+tiedSessionsSQL+`) AND `+uncollectedApprovalSQL,
		rootID, userID, window, asOf, DeviceLoginStatusDenied); err != nil {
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
	return lockSessionsInOrder(ctx, tx, `s.id IN (`+tiedSessionsSQL+`)`, id, userID, sessionTieWindow.Seconds(), nil)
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

// setupTieRepairLookback bounds how far back the repair looks for a ended
// session: the time a server of the release before could have run beside
// this one, with room to spare.
const setupTieRepairLookback = 7 * 24 * time.Hour

// setupTieRepairBatch bounds the sessions one repair pass handles; the next
// pass takes the rest.
const setupTieRepairBatch = 100

// untiedEndsSQL finds sessions a setup code opened or let in that ended
// within the lookback while something tied to them lives on: a session they
// approved within the tie window before they ended (or a handoff), or an
// approval no device collected yet. The paths of this release end those in
// the same transaction, so these are sessions a server of the release
// before ended.
const untiedEndsSQL = `SELECT p.id, p.user_id, p.revoked_at FROM auth_sessions p
	WHERE (p.opened_via = 'setup_code' OR p.setup_code_limited)
		AND p.revoked_at IS NOT NULL AND p.revoked_at > NOW() - make_interval(secs => $1)
		AND (EXISTS (
			SELECT 1 FROM auth_sessions s WHERE s.approved_by_session_id = p.id AND s.user_id = p.user_id
				AND s.revoked_at IS NULL AND s.expires_at > NOW()
				AND (s.purpose = '` + models.SessionPurposeRemotePlayback + `' OR s.created_at > p.revoked_at - make_interval(secs => $2))
		) OR EXISTS (
			SELECT 1 FROM device_login_requests r WHERE r.approved_by_session_id = p.id AND ` + uncollectedApprovalSQL + `
		))
	ORDER BY p.revoked_at, p.id LIMIT $3`

// RepairSetupCodeTies ends what a server of the release before left behind
// when it ended a session a setup code opened or let in: that server has no
// cascade, so the TVs and handoffs still tied to the session, and its
// uncollected approvals, stay. Each is judged by when the session ended, as
// signing it out here would have. Each session's repair is one transaction
// with the account row, the identities and then the sessions in id order;
// two servers repairing at once only find the second pass empty. It answers
// the sessions it ended by account, and withdraws their direct-connection
// entries.
func (s *Service) RepairSetupCodeTies(ctx context.Context) (map[int][]string, error) {
	type end struct {
		id      string
		userID  int
		endedAt time.Time
	}
	rows, err := s.sessions.pool.Query(ctx, untiedEndsSQL, setupTieRepairLookback.Seconds(), sessionTieWindow.Seconds(), setupTieRepairBatch)
	if err != nil {
		return nil, fmt.Errorf("finding untied ended sessions: %w", err)
	}
	ends, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (end, error) {
		var e end
		err := row.Scan(&e.id, &e.userID, &e.endedAt)
		return e, err
	})
	if err != nil {
		return nil, fmt.Errorf("finding untied ended sessions: %w", err)
	}
	repaired := map[int][]string{}
	var firstErr error
	for _, e := range ends {
		var ended []string
		err := pgx.BeginFunc(ctx, s.sessions.pool, func(tx pgx.Tx) error {
			if _, err := lockUser(ctx, tx, e.userID); err != nil {
				return err
			}
			if err := lockIdentitiesBeforeSessions(ctx, tx, e.userID, false); err != nil {
				return err
			}
			var err error
			ended, err = endTiedSessionsAsOfTx(ctx, tx, e.userID, e.id, &e.endedAt)
			return err
		})
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("repairing the ties of session %s: %w", e.id, err)
			}
			continue
		}
		if len(ended) > 0 {
			withdrawEndedSessions(ctx, s.withdrawer, e.userID, ended)
			repaired[e.userID] = append(repaired[e.userID], ended...)
		}
	}
	return repaired, firstErr
}

// setupTieRepairInterval is how often RepairSetupCodeTies runs on each
// server: a TV an older server left behind ends within a few minutes.
const setupTieRepairInterval = 2 * time.Minute

// StartSetupCodeTieRepair runs RepairSetupCodeTies every
// setupTieRepairInterval until ctx ends, and announces each account whose
// sessions it ended through ended (the hook a single session ending runs,
// so open streams stop).
func (s *Service) StartSetupCodeTieRepair(ctx context.Context, ended func(context.Context, int)) {
	go func() {
		ticker := time.NewTicker(setupTieRepairInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			runCtx, cancel := context.WithTimeout(ctx, time.Minute)
			repaired, err := s.RepairSetupCodeTies(runCtx)
			for userID, ids := range repaired {
				slog.InfoContext(runCtx, "ended sessions an older server left tied to an ended setup-code session",
					"component", "auth", "user_id", userID, "sessions", len(ids))
				if ended != nil {
					RunSessionCleanup(runCtx, userID, ended)
				}
			}
			if err != nil {
				slog.WarnContext(runCtx, "repairing setup-code ties failed", "component", "auth", "error", err)
			}
			cancel()
		}
	}()
}
