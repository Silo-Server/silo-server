package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/models"
)

// ErrSecondFactorResetSelf refuses an administrator resetting their own
// two-step sign-in: that is SecondFactors.RemoveTOTP, which asks for the proof.
var ErrSecondFactorResetSelf = errors.New("an administrator cannot reset their own two-step sign-in")

// endSignInsTx ends every way into the locked account except keepSessionID,
// a login session of it ("": none is kept): app keys and their sessions,
// login, Jellyfin and Audiobookshelf sessions, device sign-ins approved and
// not collected, sign-in and password reset links, app codes, and linking
// flows under way. API keys stay. It answers the sessions the app keys had
// opened, for dropEndedSignIns after the commit.
//
// Order, as docs/architecture/external-sign-in.md sets it: identities, app
// keys, sessions in id order, device sign-in requests, then links and codes.
func endSignInsTx(ctx context.Context, tx pgx.Tx, userID int, keepSessionID string) ([]string, error) {
	if err := lockIdentitiesBeforeSessions(ctx, tx, userID, false); err != nil {
		return nil, err
	}
	if keepSessionID != "" {
		// Revoking a key ends the sessions it opened, so the kept session
		// goes on without its key. Every session this ends is locked in id
		// order before that first write to one.
		if err := lockSessionsInOrder(ctx, tx, `(s.user_id = $1 OR s.impersonator_user_id = $1) AND s.revoked_at IS NULL`, userID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE auth_sessions SET device_key_id = NULL
			WHERE id = $1 AND user_id = $2 AND device_key_id IS NOT NULL`, keepSessionID, userID); err != nil {
			return nil, fmt.Errorf("keeping the current session: %w", err)
		}
	}
	ended, err := revokeAccountKeysTx(ctx, tx, userID)
	if err != nil {
		return nil, err
	}
	if err := RevokeOtherSignInsInTransaction(ctx, tx, userID, keepSessionID); err != nil {
		return nil, err
	}
	for _, statement := range []string{
		`DELETE FROM password_reset_tokens WHERE user_id = $1`,
		`DELETE FROM auth_app_codes WHERE user_id = $1`,
		`DELETE FROM oauth_link_tickets WHERE user_id = $1`,
		`DELETE FROM oauth_pending_links WHERE user_id = $1`,
		`DELETE FROM oauth_native_starts WHERE linking_user_id = $1`,
		`DELETE FROM oauth_sessions WHERE linking_user_id = $1::bigint::text`,
	} {
		if _, err := tx.Exec(ctx, statement, userID); err != nil {
			return nil, fmt.Errorf("ending the account's links and codes: %w", err)
		}
	}
	return ended, nil
}

// dropEndedSignIns runs, after endSignInsTx committed, what drops the ended
// sign-ins from every server's memory.
func (f *SecondFactors) dropEndedSignIns(ctx context.Context, userID int, keptSessionID string, ended []string) {
	s := f.service
	withdrawEndedSessions(ctx, s.withdrawer, userID, ended)
	if s.sessionsRevoked != nil {
		RunSessionCleanup(ctx, userID, func(ctx context.Context, id int) { s.sessionsRevoked(ctx, id, keptSessionID) })
	}
}

// deleteOwnAPIKeysTx deletes the locked account's API keys ids, audited one
// by one; any that is not the account's is ErrAPIKeyNotFound.
func deleteOwnAPIKeysTx(ctx context.Context, tx pgx.Tx, userID int, ids []int64) ([]*auditmutation.Entry, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ids = slices.Clone(ids)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	rows, err := tx.Query(ctx, `DELETE FROM api_keys WHERE user_id = $1 AND id = ANY($2) RETURNING `+apiKeyColumns, userID, ids)
	if err != nil {
		return nil, fmt.Errorf("deleting API keys: %w", err)
	}
	keys, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*models.APIKey, error) { return scanAPIKey(row) })
	if err != nil {
		return nil, fmt.Errorf("deleting API keys: %w", err)
	}
	if len(keys) != len(ids) {
		return nil, ErrAPIKeyNotFound
	}
	entries := make([]*auditmutation.Entry, 0, len(keys))
	for _, key := range keys {
		entry, err := recordAPIKeyMutation(ctx, tx, &models.APIKeyMetadata{ID: key.ID, UserID: key.UserID,
			Label: key.Label, RateTier: key.RateTier, Scopes: key.Scopes, ProfileID: key.ProfileID}, nil)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// resetSecondFactorsTx turns two-step sign-in off for the locked account
// without its proof and ends every sign-in, so nobody who got in before stays
// in. An account without two-step sign-in is ErrSecondFactorNotEnrolled.
func resetSecondFactorsTx(ctx context.Context, tx pgx.Tx, userID int) ([]string, *auditmutation.Entry, error) {
	state, err := readSecondFactorState(ctx, tx, userID)
	if err != nil {
		return nil, nil, err
	}
	if !state.enrolled {
		return nil, nil, ErrSecondFactorNotEnrolled
	}
	ended, err := endSignInsTx(ctx, tx, userID, "")
	if err != nil {
		return nil, nil, err
	}
	if err := clearSecondFactors(ctx, tx, userID); err != nil {
		return nil, nil, err
	}
	entry, err := recordSecondFactorChange(ctx, tx, userID, auditmutation.ActionSecondFactorReset, http.StatusNoContent, auditFieldTOTP)
	return ended, entry, err
}

// SecondFactorReset is an administrator turning another account's two-step
// sign-in off.
type SecondFactorReset struct {
	ActorID, UserID int
	// ScopedKey: a scoped API key asks; it may not touch an administrator.
	ScopedKey bool
}

// Reset removes another account's second factors and recovery codes and signs
// it out everywhere, for a person who lost their authenticator. The Owner
// rules decide who may (CheckOwnerTarget), never for the actor's own account,
// and an actor with two-step sign-in needs a fresh second step.
func (f *SecondFactors) Reset(ctx context.Context, in SecondFactorReset) error {
	if in.ActorID == in.UserID {
		return ErrSecondFactorResetSelf
	}
	var (
		ended []string
		audit *auditmutation.Entry
	)
	err := pgx.BeginFunc(ctx, f.service.sessions.pool, func(tx pgx.Tx) error {
		if err := lockAdminActorAndTarget(ctx, tx, in.ActorID, in.UserID); err != nil {
			return err
		}
		if in.ScopedKey {
			target, err := userByID(ctx, tx, in.UserID)
			if err != nil {
				return err
			}
			if target.Role == models.RoleAdmin {
				return ErrScopedKeyAdminCredentials
			}
		}
		if err := requireFreshSecondFactor(ctx, tx, in.ActorID); err != nil {
			return err
		}
		var err error
		ended, audit, err = resetSecondFactorsTx(ctx, tx, in.UserID)
		return err
	})
	if err != nil {
		return err
	}
	auditmutation.CommitMutation(ctx, audit)
	f.dropEndedSignIns(ctx, in.UserID, "", ended)
	return nil
}

// SecondFactorResetCommand is the server command that calls
// ResetSecondFactors, as messages to an administrator print it.
const SecondFactorResetCommand = "silo auth second-factor reset"

// ResetSecondFactors is SecondFactors.Reset from the server's command line,
// for any account, the Owner's included: the last way back for someone who
// lost both the authenticator and the recovery codes. login is a username or
// email. It needs only the database and decrypts nothing. Running servers
// check an ended session against the database, so they need no notice.
func (r *UserRepository) ResetSecondFactors(ctx context.Context, login string) (*models.User, error) {
	user, err := LookupLogin(ctx, r, strings.TrimSpace(login))
	if err != nil {
		return nil, err
	}
	// No request made this change; the audit row names the command instead.
	ctx = auditmutation.WithAdminAudit(auditmutation.SetLogContext(clientip.SetContext(ctx, "127.0.0.1"), &auditmutation.LogContext{
		Request: &http.Request{Method: "CLI", URL: &url.URL{Path: SecondFactorResetCommand}}, Started: time.Now()}))
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := lockUser(ctx, tx, user.ID); err != nil {
			return err
		}
		_, _, err := resetSecondFactorsTx(ctx, tx, user.ID)
		return err
	})
	return user, err
}

// EnrolledSecondFactorAccounts reports which of ids use two-step sign-in.
func EnrolledSecondFactorAccounts(ctx context.Context, pool *pgxpool.Pool, ids []int) (map[int]bool, error) {
	rows, err := pool.Query(ctx, `SELECT user_id FROM auth_second_factor_accounts WHERE user_id = ANY($1) AND enrolled`, ids)
	if err != nil {
		return nil, fmt.Errorf("reading which accounts use two-step sign-in: %w", err)
	}
	enrolled, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return nil, fmt.Errorf("reading which accounts use two-step sign-in: %w", err)
	}
	out := make(map[int]bool, len(enrolled))
	for _, id := range enrolled {
		out[id] = true
	}
	return out, nil
}
