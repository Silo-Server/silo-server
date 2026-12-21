package auth

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

// ErrSessionNotAllowed refuses an account change from a caller that may not
// make it: a login session a device sign-in, demo sign-in or another app
// opened, one older than the record of how sessions are opened, an API key, a
// remote-playback session, or an administrator acting as the account
// (SessionAllows).
var ErrSessionNotAllowed = errors.New("this sign-in cannot make that change")

// ErrActingAsAccount is ErrSessionNotAllowed for an administrator acting as
// the account. errors.Is matches both; a caller that tells the person what
// to do next checks this one first, since signing in again as the account
// is not open to the administrator.
var ErrActingAsAccount = fmt.Errorf("%w: an administrator acting as the account", ErrSessionNotAllowed)

// ErrSetupCodeSessionNotAllowed is ErrSessionNotAllowed for a session a
// setup code opened (models.SessionOpenedSetupCode): it may do nothing that
// outlives it (SessionOrigin.Allows). errors.Is matches both; a caller that
// tells the person what to do next checks this one first, since the answer
// is to sign the app in another way, not to sign in again here.
var ErrSetupCodeSessionNotAllowed = fmt.Errorf("%w: a session a setup code opened", ErrSessionNotAllowed)

// originRefusal is the refusal for a session whose origin may not take an
// action: ErrSetupCodeSessionNotAllowed for a setup code's session,
// ErrSessionNotAllowed for every other.
func originRefusal(origin SessionOrigin) error {
	if origin.OpenedVia == models.SessionOpenedSetupCode {
		return ErrSetupCodeSessionNotAllowed
	}
	return ErrSessionNotAllowed
}

// NotOwnSessionError is the refusal for claims that are not the account's
// own login session (Claims.IsOwnLoginSession): ErrActingAsAccount for an
// administrator acting as the account, ErrSessionNotAllowed otherwise.
func NotOwnSessionError(claims *Claims) error {
	if claims != nil && claims.ImpersonatorUserID != nil {
		return ErrActingAsAccount
	}
	return ErrSessionNotAllowed
}

// SessionAction is an account change that only some login sessions may make.
type SessionAction int

const (
	// ActionManageKeys: enrolling app keys, replacing the person key,
	// revoking another device's key, sending the profile set, and the changes
	// that lead to lasting access in the same way (minting an app code,
	// approving a waiting admin device, and approving a device sign-in in
	// advance or withdrawing one).
	ActionManageKeys SessionAction = iota + 1
	// ActionApproveDeviceSignIn: approving a device sign-in that is waiting
	// now.
	ActionApproveDeviceSignIn
	// ActionReadKeys: reading the account's key list or its waiting devices,
	// and denying a waiting device. The list names every device the person
	// signed in, which a TV or another app has no business seeing, and a TV
	// must not refuse the administrator's new phone.
	ActionReadKeys
	// ActionIssueCredential: handing the account a credential that outlives
	// the session asking for it, by a route older than app keys: a personal
	// API key, linking a sign-in provider account, or changing the account's
	// password.
	ActionIssueCredential
)

// SessionOrigin is how a login session was opened.
type SessionOrigin struct {
	// OpenedVia is one of the models.SessionOpened values; empty for a
	// session older than the record, except on the demo account, where
	// ReadSessionOrigin reads such a session as a demo session.
	OpenedVia string
	// DeviceKeyID is the device key that opened the session, or "".
	DeviceKeyID string
	// GrantKey reports that the device key was enrolled through a grant: it
	// belongs to another app the person allowed. A session naming a key whose
	// row is not stored counts too, failing closed.
	GrantKey bool
	// FromSetupCode reports that a setup code's session let this session in,
	// directly or through others: it approved the device sign-in or handoff
	// that opened it (auth_sessions.approved_by_session_id, followed up the
	// chain). Such a session keeps the setup code's limits, so nothing it
	// does outlives "Not you? Remove it" either.
	FromSetupCode bool
}

// ReadSessionOrigin reads how the claims' login session was opened.
//
// A session with no recorded origin on the demo account reads as a demo
// session (models.SessionOpenedDemo). The migration that records demo
// sessions (20261128214539_record_demo_sign_in_sessions.sql) marks the demo
// account's sessions that exist when it runs, but during a rolling deploy a
// server of the previous release keeps opening demo sign-in sessions with no
// recorded origin after it ran. Read here, every rule that reads the origin
// treats those as demo sessions too. The account is the one demo.username
// names, matched by the rule demo sign-in and that migration use: the value
// trimmed of the white space Go's strings.TrimSpace trims (the btrim set
// below is the migration's), then compared case-insensitively with the
// username. An unset, empty or blank setting matches no account, and demo
// mode is not read. The setting is read in the same query, and only for a
// session with no recorded origin, so a failed read fails the whole read and
// a recorded origin is read as it always was.
func ReadSessionOrigin(ctx context.Context, db rowQuerier, claims *Claims) (SessionOrigin, error) {
	if claims == nil || claims.SessionID == "" {
		return SessionOrigin{}, ErrSessionNotAllowed
	}
	var origin SessionOrigin
	var openedVia, keyID, enrolledVia *string
	var demoAccount *bool
	var fromSetupCode bool
	err := db.QueryRow(ctx, `SELECT s.opened_via, s.device_key_id::text, k.enrolled_via,
		s.approved_by_session_id IS NOT NULL AND EXISTS (
			WITH RECURSIVE up AS (
				SELECT a.id, a.approved_by_session_id, a.opened_via FROM auth_sessions a WHERE a.id = s.approved_by_session_id
				UNION
				SELECT p.id, p.approved_by_session_id, p.opened_via FROM auth_sessions p JOIN up ON p.id = up.approved_by_session_id
			) SELECT 1 FROM up WHERE up.opened_via = 'setup_code'
		),
		CASE WHEN s.opened_via IS NULL THEN EXISTS (
			SELECT 1 FROM (
				SELECT btrim(value, U&'\0009\000A\000B\000C\000D\0020\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A\2028\2029\202F\205F\3000') AS username
				FROM server_settings WHERE key = 'demo.username'
			) d JOIN users u ON u.username = d.username::citext
			WHERE d.username <> '' AND u.id = s.user_id
		) END
		FROM auth_sessions s LEFT JOIN auth_device_keys k ON k.id = s.device_key_id
		WHERE s.id = $1 AND s.user_id = $2`, claims.SessionID, claims.UserID).Scan(&openedVia, &keyID, &enrolledVia, &fromSetupCode, &demoAccount)
	if errors.Is(err, pgx.ErrNoRows) {
		return SessionOrigin{}, ErrSessionRevoked
	}
	if err != nil {
		return SessionOrigin{}, fmt.Errorf("reading how the session was opened: %w", err)
	}
	switch {
	case openedVia != nil:
		origin.OpenedVia = *openedVia
	case demoAccount != nil && *demoAccount:
		origin.OpenedVia = models.SessionOpenedDemo
	}
	if keyID != nil {
		origin.DeviceKeyID = *keyID
	}
	// A key row that is not stored counts as another app's, as in
	// LimitedToItself: nothing stored says the key was the person's own.
	origin.GrantKey = keyID != nil && (enrolledVia == nil || *enrolledVia == models.AppKeyEnrolledGrant)
	origin.FromSetupCode = fromSetupCode
	return origin, nil
}

// Allows reports whether a session opened this way may make the change.
//
// Every action refuses a session from a grant-enrolled app key: the app's
// access ends when its key is revoked, so it must not mint access that would
// outlive that, nor read the person's devices. A session demo sign-in opened
// (models.SessionOpenedDemo) presented no credential, so it may only approve
// a device sign-in waiting now, and the device it approves is collected as a
// demo session too (DeviceLoginService.Approve). The refusal follows from the
// recorded kind alone, never from the demo setting, so it holds while demo
// mode is on, after it is turned off, and when the setting cannot be read.
// A session a setup code opened (models.SessionOpenedSetupCode) may only
// approve a device sign-in or a playback handoff for its own account, so the
// first TV can be set up from the phone: whoever held the code from a link
// could otherwise keep access after the person ends the session from the
// panel that showed it, and "Not you? Remove it" ends what it approved too
// (the sessions record approved_by_session_id). Approving in advance needs
// ActionManageKeys, and Quick Connect is refused by DeviceLoginService.
// ActionManageKeys and ActionReadKeys also refuse a session opened by device
// sign-in (a TV or shared device holds it, not the person's own app), and
// one with no record of how it was opened: only a session the person opened
// by password, by a sign-in provider or with their own device key passes.
// SessionAllows refuses an administrator acting as the account, an API key
// and a remote-playback session before this runs.
func (o SessionOrigin) Allows(action SessionAction) bool {
	if o.GrantKey {
		return false
	}
	if o.OpenedVia == models.SessionOpenedDemo {
		return action == ActionApproveDeviceSignIn
	}
	if o.OpenedVia == models.SessionOpenedSetupCode || o.FromSetupCode {
		// Its code may have traveled in a link: everything that leaves
		// access behind once "Not you? Remove it" ends the session is
		// refused, for it and for every session it let in. A device it
		// approves is traced back to it and ended with it, so that
		// approval is allowed.
		return action == ActionApproveDeviceSignIn
	}
	if action == ActionApproveDeviceSignIn || action == ActionIssueCredential {
		// These predate the record of how sessions are opened: every
		// other session keeps what the operation's own rule gives it.
		return true
	}
	switch o.OpenedVia {
	case models.SessionOpenedPassword, models.SessionOpenedProvider, models.SessionOpenedAppKey:
		return true
	}
	return false
}

// SessionMayIssueCredential refuses ActionIssueCredential to a session a
// grant-enrolled app opened, whose API key, linked sign-in or new password
// would outlive revoking the app's key, and to a demo session, whose visitor
// presented no credential. Every other caller is left to the operation's own
// rule, which already keeps out API keys and administrators acting as the
// account.
func SessionMayIssueCredential(ctx context.Context, db rowQuerier, claims *Claims) error {
	return refuseGrantSession(ctx, db, claims, ActionIssueCredential)
}

// refuseGrantSession answers ErrSessionNotAllowed when the claims' own login
// session may not take action, for the actions only a session another app
// opened or a demo session is refused. A caller that is not the account's
// own login session passes.
func refuseGrantSession(ctx context.Context, db rowQuerier, claims *Claims, action SessionAction) error {
	if !claims.IsOwnLoginSession() {
		return nil
	}
	origin, err := ReadSessionOrigin(ctx, db, claims)
	if err != nil {
		return err
	}
	if !origin.Allows(action) {
		return originRefusal(origin)
	}
	return nil
}

// SessionAllows refuses the change unless the claims are the account's own
// login session (Claims.IsOwnLoginSession) and the session was opened in a
// way that may make it (SessionOrigin.Allows). It is the one rule the
// operations that hand out lasting access call.
func SessionAllows(ctx context.Context, db rowQuerier, claims *Claims, action SessionAction) error {
	_, err := allowedSessionOrigin(ctx, db, claims, action)
	return err
}

// allowedSessionOrigin is SessionAllows that also answers how the session
// was opened, for a caller with one more thing to check about it.
func allowedSessionOrigin(ctx context.Context, db rowQuerier, claims *Claims, action SessionAction) (SessionOrigin, error) {
	if !claims.IsOwnLoginSession() {
		return SessionOrigin{}, NotOwnSessionError(claims)
	}
	origin, err := ReadSessionOrigin(ctx, db, claims)
	if err != nil {
		return SessionOrigin{}, err
	}
	if !origin.Allows(action) {
		return SessionOrigin{}, originRefusal(origin)
	}
	return origin, nil
}

// SessionKeyAccess is what a login session may do with the account's app
// keys, for a page deciding what to offer before it asks.
type SessionKeyAccess struct {
	// List: ActionReadKeys.
	List bool
	// Manage: ActionManageKeys.
	Manage bool
	// SignInAgain: the session is refused for how it was opened (a device
	// sign-in, a setup code, or no record of how), and a fresh sign-in in the same
	// browser would pass: the account has a local password the server
	// accepts, or a usable sign-in provider account. A person with neither only
	// ever gets a browser session by device sign-in, so offering it would be
	// a dead end.
	SignInAgain bool
}

// ReadSessionKeyAccess answers SessionKeyAccess for the claims. An API key,
// an administrator acting as the account, a remote-playback session, a
// session a grant-enrolled app opened and a demo session may do none of it.
// For the first four signing in again would not change that. A demo session
// gets no SignInAgain either, because its visitor presented no credential:
// while demo mode is off and the account has a local password the server
// accepts, a password sign-in in the same browser opens a session that may
// manage keys, but only for someone who knows that password.
func ReadSessionKeyAccess(ctx context.Context, db plugins.SignInQuerier, claims *Claims) (SessionKeyAccess, error) {
	if !claims.IsOwnLoginSession() {
		return SessionKeyAccess{}, nil
	}
	origin, err := ReadSessionOrigin(ctx, db, claims)
	if err != nil {
		return SessionKeyAccess{}, err
	}
	out := SessionKeyAccess{List: origin.Allows(ActionReadKeys), Manage: origin.Allows(ActionManageKeys)}
	switch {
	case origin.GrantKey, origin.OpenedVia == models.SessionOpenedDemo:
		// Another app, which knows no way in that a fresh sign-in would
		// accept, or a demo visitor, who presented no credential.
		return out, nil
	case origin.OpenedVia != "" && origin.OpenedVia != models.SessionOpenedDeviceLogin &&
		origin.OpenedVia != models.SessionOpenedSetupCode:
		return out, nil
	}
	out.SignInAgain, err = accountHasOtherSignIn(ctx, db, claims.UserID)
	return out, err
}

// accountHasOtherSignIn checks the same password and provider rules as
// sign-in settings. An app key alone cannot renew a browser session.
func accountHasOtherSignIn(ctx context.Context, db plugins.SignInQuerier, userID int) (bool, error) {
	allowed, err := localPasswordLoginAllowed(ctx, db)
	if err != nil {
		return false, err
	}
	providers, err := currentSignInProviders(ctx, db)
	if err != nil {
		return false, err
	}
	var yes bool
	err = db.QueryRow(ctx, `SELECT u.enabled AND (`+passwordWorksSQL("$2")+` OR `+usableIdentitySQL("$3")+`)
		FROM users u WHERE u.id = $1`, userID, allowed, providers).Scan(&yes)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrSessionRevoked
	}
	if err != nil {
		return false, fmt.Errorf("reading the account's sign-in methods: %w", err)
	}
	return yes, nil
}
