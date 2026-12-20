package auth

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// AppCodePreviewFor says which redeem a preview answers for: the one the
// app will call, so "Continue as" is never offered for a code that redeem
// refuses.
type AppCodePreviewFor struct {
	// Session previews for SignInWithSetupCode, with exactly its refusals,
	// whether or not this server enrolls app keys.
	Session bool
	// SetupOnly, for the app-key redeem, answers only a setup code, as a
	// server that doesn't enroll app keys does.
	SetupOnly bool
}

// PreviewAppCode answers who a live session or sign-in link code signs in
// as, without spending it, so the app can offer "Continue as Alex" before
// it redeems. For the app-key redeem (RedeemAppCode), a join code has no
// account yet, and an unknown, used or expired code, are ErrAppCodeInvalid,
// as redeem answers; so is a setup or sign-in link code whose account is an
// administrator's, which redeem refuses. For the session redeem
// (for.Session) only a setup code previews, under every refusal
// SignInWithSetupCode applies. A refusal is ErrAppCodeInvalid; a failure to
// check (a provider outage, a store error) is returned as it is, so the app
// keeps a code that may still work.
func (a *AppKeySignIn) PreviewAppCode(ctx context.Context, code string, previewFor AppCodePreviewFor) (AppCodePreview, error) {
	hash, ok := appCodeHash(code)
	if !ok {
		return AppCodePreview{}, ErrAppCodeInvalid
	}
	var out AppCodePreview
	var kind, role string
	var purpose, sessionID *string
	var identityID *int64
	var providerBound, enabled, passwordChange bool
	var userID int
	err := a.pool.QueryRow(ctx, `SELECT c.kind, c.purpose, c.expires_at, c.session_id, c.identity_id, c.provider_bound,
			u.id, u.username, u.role, u.enabled, u.password_change_required
		FROM auth_app_codes c JOIN users u ON u.id = c.user_id
		WHERE c.code_hash = $1 AND c.redeemed_at IS NULL AND c.expires_at > clock_timestamp()
			AND c.kind IN ($2, $3)`, hash, appCodeKindSession, appCodeKindSignInLink).Scan(
		&kind, &purpose, &out.ExpiresAt, &sessionID, &identityID, &providerBound, &userID, &out.AccountName, &role, &enabled, &passwordChange)
	if errors.Is(err, pgx.ErrNoRows) {
		return AppCodePreview{}, ErrAppCodeInvalid
	}
	if err != nil {
		return AppCodePreview{}, fmt.Errorf("previewing app code: %w", err)
	}
	setup := kind == appCodeKindSession && derefString(purpose) == AppCodePurposeSetup
	linked := kind == appCodeKindSignInLink || setup
	onlySetup := previewFor.Session || previewFor.SetupOnly
	// The session redeem refuses an account that must change a temporary
	// password first (SignInWithSetupCode); the app-key redeem doesn't.
	if !enabled || (linked && role == models.RoleAdmin) || (onlySetup && !setup) || (previewFor.Session && passwordChange) {
		return AppCodePreview{}, ErrAppCodeInvalid
	}
	// The preview names the account no sooner than a redeem would sign the
	// app in: a session code only while the session that issued it is live
	// under the same provider binding (redeemSession checks it last), and
	// every code only while the sign-in policy redeem applies still allows
	// it. A sign-in link's code is unbound, so that is the local password
	// policy.
	binding := KeyBinding{}
	if kind == appCodeKindSession {
		binding = KeyBinding{IdentityID: identityID, ProviderBound: providerBound}
		issuing, err := sessionProviderChainOf(ctx, a.pool, derefString(sessionID), userID)
		if errors.Is(err, ErrSessionRevoked) || (err == nil && !issuing.binding().same(binding)) {
			return AppCodePreview{}, ErrAppCodeInvalid
		}
		if err != nil {
			return AppCodePreview{}, err
		}
	}
	// Where only a setup code previews (the session redeem, or a server
	// that doesn't enroll app keys), its policy doesn't read the app key
	// switch, as the session sign-in's doesn't.
	if err := a.previewSignInPolicy(ctx, userID, binding, onlySetup); err != nil {
		return AppCodePreview{}, err
	}
	return out, nil
}

// previewSignInPolicy runs the sign-in policy a redeem applies (the provider
// identity's expiry, then the local password or provider check under the
// account lock) in a transaction it always rolls back, so a preview changes
// nothing. A refusal is ErrAppCodeInvalid, as the redeem's refusal reads to
// the app, which then opens normal sign-in; a failure to check (a provider
// outage, a store error) is returned as it is (codeRefusal). session is the
// session redeem's policy, lockSignInChain, which doesn't read the app key
// switch; the app-key redeem's is lockChain.
func (a *AppKeySignIn) previewSignInPolicy(ctx context.Context, userID int, binding KeyBinding, session bool) error {
	if _, err := a.service.keyProviderExpiry(ctx, userID, binding); err != nil {
		return codeRefusal(sessionIdentityGone(err))
	}
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("previewing app code: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	user, err := lockEnabledUser(ctx, tx, userID)
	if err != nil {
		return codeRefusal(err)
	}
	lock := lockChain
	if session {
		lock = lockSignInChain
	}
	if _, err := lock(ctx, tx, user, binding); err != nil {
		return codeRefusal(sessionIdentityGone(err))
	}
	return nil
}
