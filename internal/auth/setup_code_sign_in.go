package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Signing in with a setup code (docs/architecture/app-keys.md, "Signing in
// with a setup code"): a Silo app with no app keys trades a setup code (a
// session app code issued with purpose setup) for an ordinary login session
// of the account that issued it. It is the setup code's own redeem, kept
// apart from Silo Sync: it reads neither the new-enrollment setting nor the
// auth.app_key_sign_in switch, enrolls no key and signs nothing.

// ErrSetupCodeAdministrator refuses a setup code to an administrator's
// account on a server that doesn't enroll app keys: the code may travel in a
// link, so it never signs an administrator in, and without enrollment there
// is no scan-only code to give instead.
var ErrSetupCodeAdministrator = fmt.Errorf("%w: a setup code never signs in an administrator", ErrSessionNotAllowed)

// auditFieldAppCodeRedeem says how a code was redeemed: with app keys
// (absent, as before) or for a login session (setupCodeRedeemSession).
const (
	auditFieldAppCodeRedeem = "app_code_redeem"
	setupCodeRedeemSession  = "session"
	// auditFieldEndedLoginSession is the session undoing a setup code ended.
	auditFieldEndedLoginSession = "ended_login_session_id"
	// auditFieldEndedApprovedSessions are the sessions the undo ended
	// because that session let them in: a TV sign-in or a playback handoff
	// it approved, and on from those.
	auditFieldEndedApprovedSessions = "ended_approved_session_ids"
)

// lockSignInChain is lockChain without the app key switch: the provider
// locks for binding, then the settings lock (shared) with the local password
// rule read under it, in the order lockChain takes them. A setup code's
// sign-in, issue and preview take it, because none of them involves an app
// key.
func lockSignInChain(ctx context.Context, tx pgx.Tx, user *models.User, binding KeyBinding) (lockedChain, error) {
	if !binding.ProviderBound {
		if err := lockSettingsShared(ctx, tx); err != nil {
			return lockedChain{}, err
		}
		identityID, providerSince, err := keySignInPolicy(ctx, tx, user, binding)
		return lockedChain{identityID: identityID, providerSince: providerSince}, err
	}
	identityID, providerSince, policyErr := keySignInPolicy(ctx, tx, user, binding)
	if err := lockSettingsShared(ctx, tx); err != nil {
		return lockedChain{}, err
	}
	return lockedChain{identityID: identityID, providerSince: providerSince}, policyErr
}

// codeRefusal reads a refusal of the account or its sign-in policy as the
// code being no good, the one answer a setup code's sign-in and every
// preview give. A failure to check stays what it is: a provider that can't
// be reached (ErrProviderUnavailable, ErrProviderCheckIncomplete), a store
// that can't be read. The app keeps the code then and may try again.
func codeRefusal(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrUserDisabled), errors.Is(err, ErrNotFound), errors.Is(err, ErrNotPermitted),
		errors.Is(err, ErrProviderSignInRequired), errors.Is(err, ErrLocalLoginDisabled),
		errors.Is(err, ErrSessionRevoked), errors.Is(err, ErrAppKeySignInDisabled):
		return ErrAppCodeInvalid
	}
	return err
}

// SetupCodeSignIn is a setup code an app is trading for a login session.
type SetupCodeSignIn struct {
	Code string
	IP   string
	// DeviceName is the session's name when the request reported none in
	// X-Silo-Device-Name: its User-Agent, as a password sign-in records.
	DeviceName string
}

// SignInWithSetupCode trades a setup code for a login session of its
// account, the session an app gets from signing in with a password (a
// TokenPair), recorded as opened by a setup code (models.SessionOpenedSetupCode)
// with the client's X-Silo-Device-* headers WithClientDevice attached to ctx.
// Only a live session code issued with purpose setup is taken; it is spent
// once. The session continues the issuing session's provider binding, as a
// key a session code enrolls would, and ends when that binding's provider
// limit does. Every refusal is ErrAppCodeInvalid: an unknown, used or expired
// code, any other kind of code, an administrator's or disabled account, a
// code whose issuing session ended or changed identity, an account that must
// change a temporary password first, and one the sign-in policy now refuses (local password sign-in off for a password session's
// code, or a provider refusing the identity).
func (a *AppKeySignIn) SignInWithSetupCode(ctx context.Context, in SetupCodeSignIn) (*TokenPair, error) {
	hash, ok := appCodeHash(in.Code)
	if !ok {
		return nil, ErrAppCodeInvalid
	}
	row, err := readAppCode(ctx, a.pool, hash)
	if err != nil {
		return nil, err
	}
	if row.kind != appCodeKindSetup || row.userID == nil {
		return nil, ErrAppCodeInvalid
	}
	binding := KeyBinding{IdentityID: row.identityID, ProviderBound: row.providerBound}
	// The phone continues the provider sign-in of the session that showed
	// the code, as a TV continues the session that approved it: the
	// provider's limits count from that session's provider_since, not from a
	// later sign-in on another device. It only ever moves later, so this
	// read can only make the phone's session shorter, never longer.
	var since *time.Time
	if binding.ProviderBound {
		if err := a.pool.QueryRow(ctx, `SELECT provider_since FROM auth_sessions WHERE id = $1 AND user_id = $2`,
			row.sessionID, *row.userID).Scan(&since); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("reading the issuing session's provider sign-in: %w", err)
		}
	}
	expiry, err := a.service.keyProviderExpiryFrom(ctx, *row.userID, binding, since)
	if err != nil {
		return nil, codeRefusal(sessionIdentityGone(err))
	}
	var pair *TokenPair
	var audit *auditmutation.Entry
	err = a.inTx(ctx, func(tx pgx.Tx) error {
		user, err := lockEnabledUser(ctx, tx, *row.userID)
		if err != nil {
			return codeRefusal(err)
		}
		// An administrator is never signed in by a code that may have
		// traveled in a link. An account that must change a temporary
		// password first can't from this session (it may not change the
		// password), so the app signs in normally and changes it there.
		if user.Role == models.RoleAdmin || user.PasswordChangeRequired {
			return ErrAppCodeInvalid
		}
		if err := spendAppCode(ctx, tx, hash); err != nil {
			return err
		}
		chain, err := lockSignInChain(ctx, tx, user, binding)
		if err != nil {
			return codeRefusal(sessionIdentityGone(err))
		}
		// keyProviderExpiry decided before the request waited on the
		// account lock; a limit that passed meanwhile ends the sign-in.
		if !expiry.After(time.Now()) {
			return ErrAppCodeInvalid
		}
		expiresAt := time.Now().Add(a.service.jwt.RefreshExpiry())
		if expiry.Before(expiresAt) {
			expiresAt = expiry
		}
		session := models.AuthSession{
			ID:            uuid.New().String(),
			UserID:        user.ID,
			DeviceName:    in.DeviceName,
			IPAddress:     in.IP,
			ExpiresAt:     expiresAt,
			IdentityID:    chain.identityID,
			ProviderSince: chain.providerSince,
			OpenedVia:     models.SessionOpenedSetupCode,
		}
		if since != nil {
			session.ProviderSince = since
		}
		if err := a.service.sessions.createWithQuerier(ctx, tx, session); err != nil {
			return fmt.Errorf("creating setup code session: %w", err)
		}
		// The issuing session's status read names this session, and its
		// undo ends it.
		if _, err := tx.Exec(ctx, `UPDATE auth_app_codes SET redeemed_session_id = $2 WHERE code_hash = $1`,
			hash, session.ID); err != nil {
			return fmt.Errorf("recording the setup code's session: %w", err)
		}
		// The issuing session's row last: a code whose session ended, or
		// moved under another identity, since it was issued no longer works.
		issuing, err := sessionProviderChainOf(ctx, tx, row.sessionID, user.ID)
		if errors.Is(err, ErrSessionRevoked) || (err == nil && !issuing.binding().same(binding)) {
			return ErrAppCodeInvalid
		}
		if err != nil {
			return err
		}
		if pair, err = a.service.generateTokenPair(Claims{
			UserID:    user.ID,
			Role:      user.Role,
			SessionID: session.ID,
		}); err != nil {
			return err
		}
		pair.User = user
		audit, err = recordKeyAdded(ctx, tx, auditmutation.ActionAppCodeRedeemed, user.ID, http.StatusOK, keyAdded{
			auditFieldAppCodeKind:   appCodeKindSetup,
			auditFieldAppCodeRedeem: setupCodeRedeemSession,
			auditFieldLoginSession:  session.ID,
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	auditmutation.CommitMutation(ctx, audit)
	// The request's address is not trusted for the account's password
	// guesses (trustSignInSource): whoever held the code may not be the
	// account's owner, and the undo couldn't take that trust back. Nor do
	// this session's refreshes (Service.Refresh).
	return pair, nil
}
