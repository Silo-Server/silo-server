package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auth/passwordhash"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

var (
	// ErrPasswordAlreadySet refuses adding a password to an account that
	// has one (models.User.HasLocalPassword): it changes it with
	// changePassword, which asks for the current one.
	ErrPasswordAlreadySet = errors.New("the account already has a password")
	// ErrPasswordProviderManaged refuses adding a password to an account a
	// sign-in provider manages (providerManagesAccountSQL): its password
	// sign-in was turned off when the provider was linked, and turning it
	// back on would take the account out from under the provider's checks.
	// An administrator can still give it a password.
	ErrPasswordProviderManaged = errors.New("a sign-in provider manages the account")
	// ErrSessionIdentityGone refuses adding a password from a session tied
	// to a sign-in provider identity that has since been removed
	// (sessionProviderChain.outlivedProvider). No provider sign-in fixes
	// it; an administrator can give the account a password.
	ErrSessionIdentityGone = errors.New("the session's sign-in provider identity was removed")
	// ErrRecentSignInRequired refuses adding a password from a session
	// opened by device sign-in unless it is within
	// AddPasswordDeviceSignInWindow of being opened and the session that
	// approved it may manage the account's keys, and from a session with no
	// record of how it was opened, which never has that approval recorded
	// (deviceSignInRefused). The person signs in to the browser again,
	// approving from the Silo app, and adds the password within the window.
	ErrRecentSignInRequired = errors.New("sign in again with the Silo app to add a password")
)

// AddPasswordDeviceSignInWindow is how long after a device sign-in opened a
// session that session may add a password. A device sign-in session is one a
// TV or shared device may hold, not only the person's own browser; a password
// outlives revoking it, so only a sign-in the person has just approved from
// their own app, a password or a provider session may set one. Refreshing a
// session keeps its row and its created_at, so the window runs from the
// sign-in, not the last refresh.
const AddPasswordDeviceSignInWindow = 10 * time.Minute

// deviceSignInRefused reports whether the session sessionID, opened by
// openedVia, may not add a password. Sessions opened by password, a sign-in
// provider or the person's own device key never are. Any other (a device
// sign-in, no recorded origin, an origin added later) is refused when it was
// opened more than AddPasswordDeviceSignInWindow ago by the database clock,
// or when its approver is not recorded as one that may manage the account's
// keys (auth_sessions.device_approver_manages_keys is NULL or false). Without
// the approver test a device sign-in session past the window could approve
// another device sign-in and add the password from that fresh session. tx
// holds the session row lock (sessionProviderChainOf).
func deviceSignInRefused(ctx context.Context, tx pgx.Tx, sessionID, openedVia string) (bool, error) {
	switch openedVia {
	case models.SessionOpenedPassword, models.SessionOpenedProvider, models.SessionOpenedAppKey:
		// The person signed in themselves; any other origin, a future one
		// included, is held to the device sign-in rule.
		return false, nil
	}
	var refused bool
	if err := tx.QueryRow(ctx, `SELECT created_at <= clock_timestamp() - make_interval(secs => $2)
			OR device_approver_manages_keys IS NOT TRUE
		FROM auth_sessions WHERE id = $1`, sessionID, AddPasswordDeviceSignInWindow.Seconds()).Scan(&refused); err != nil {
		return false, fmt.Errorf("reading how the session was approved: %w", err)
	}
	return refused, nil
}

// providerManagesAccountSQL is the SQL test that the account u (the users
// row) is one a sign-in provider manages: it has a provider identity at an
// installation that is not a network provider only (installationIsNetwork).
// Linking such an identity turns the account's own password sign-in off
// unless the account is break-glass (linkIdentityTx), and a provider-created
// account starts with it off. An identity at a network provider does not
// count: that link leaves the password alone. Nothing else counts either: an
// account that joined through the app with keys only, or whose password an
// administrator never set, has no identity row whatever its own password
// sign-in flag says, so it is not managed. A refused identity counts, and so
// does one at a disabled installation: the account's way back is through an
// administrator, as it was before.
func providerManagesAccountSQL(alias string) string {
	isNetwork := plugins.AuthBindingIsNetworkSQL("b.plugin_installation_id", "b.capability_id")
	return `EXISTS (SELECT 1 FROM plugin_auth_identities i WHERE i.user_id = ` + alias + `.id
		AND NOT (EXISTS (SELECT 1 FROM plugin_auth_bindings b WHERE b.plugin_installation_id = i.plugin_installation_id AND ` + isNetwork + `)
			AND NOT EXISTS (SELECT 1 FROM plugin_auth_bindings b WHERE b.plugin_installation_id = i.plugin_installation_id AND NOT ` + isNetwork + `)))`
}

// providerManagesAccount answers providerManagesAccountSQL for one account.
func providerManagesAccount(ctx context.Context, db rowQuerier, userID int) (bool, error) {
	var managed bool
	if err := db.QueryRow(ctx, `SELECT `+providerManagesAccountSQL("u")+` FROM users u WHERE u.id = $1`, userID).Scan(&managed); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("checking for a managing sign-in provider: %w", err)
	}
	return managed, nil
}

// addPasswordRefusal is what refuses adding a password to user, by the
// account's state and the server's: ErrPasswordAlreadySet,
// ErrPasswordProviderManaged, then password sign-in's own rule
// (localPasswordPolicy: ErrLocalLoginDisabled, ErrNotPermitted). nil when the
// person may add one.
func addPasswordRefusal(ctx context.Context, db rowQuerier, user *models.User) error {
	if user.HasLocalPassword() {
		return ErrPasswordAlreadySet
	}
	managed, err := providerManagesAccount(ctx, db, user.ID)
	if err != nil {
		return err
	}
	if managed {
		return ErrPasswordProviderManaged
	}
	return localPasswordPolicy(ctx, db, user)
}

// outlivedProvider reports whether the session is tied to a sign-in provider
// identity that has since been removed (unlinked, or its plugin
// uninstalled): opened through that provider, approved from such a session,
// or attached to the identity when it was linked. The identity was set NULL
// and provider_since stays. Such a session may run out its time, but it may
// not add a password (ErrSessionIdentityGone): the account's way back after
// its provider is gone is through an administrator, and a key enrolled from
// it is refused too (ErrProviderSignInRequired).
func (c sessionProviderChain) outlivedProvider() bool {
	return c.identityID == nil && c.providerSince != nil
}

// AddPasswordAvailable reports whether the account's state lets its holder
// add a password now (addPasswordRefusal) from the session sessionID, for a
// page deciding what to offer: false too for a session that has ended or is
// tied to a sign-in provider identity that has since been removed
// (sessionProviderChain.outlivedProvider). It takes no lock, so the answer
// can be stale; AddPassword decides again under the account lock. The rest
// of the session and profile rules are the caller's.
func (a *AppKeySignIn) AddPasswordAvailable(ctx context.Context, userID int, sessionID string) (bool, error) {
	user, err := a.service.users.GetByID(ctx, userID)
	if err != nil {
		return false, err
	}
	if !user.Enabled {
		return false, nil
	}
	session, err := sessionChainUnlocked(ctx, a.pool, sessionID, userID)
	switch {
	case errors.Is(err, ErrSessionRevoked):
		return false, nil
	case err != nil:
		return false, err
	case session.outlivedProvider():
		return false, nil
	}
	switch err := addPasswordRefusal(ctx, a.pool, user); {
	case err == nil:
		return true, nil
	case errors.Is(err, ErrPasswordAlreadySet), errors.Is(err, ErrPasswordProviderManaged),
		errors.Is(err, ErrLocalLoginDisabled), errors.Is(err, ErrNotPermitted):
		return false, nil
	default:
		return false, err
	}
}

// AddPassword gives the account of claims, which has no password, the
// password newPassword, with no current password to prove. The route has
// already decided the session may do this (its own login session, not one
// another app or demo sign-in opened) and that it acts as the household's
// main profile (acting). The password passes changePassword's rules first,
// and is hashed before the transaction so no hash runs under the lock.
//
// Under the account lock, then the settings lock (the order a sign-in link's
// set-password takes), it refuses an account that has a password
// (ErrPasswordAlreadySet), one a sign-in provider manages
// (ErrPasswordProviderManaged), and one password sign-in's own rule refuses
// (ErrLocalLoginDisabled, ErrNotPermitted; a break-glass account never), then
// checks the acting profile again (ErrActingProfileChanged) and the caller's
// session last (ErrSessionRevoked; ErrSessionIdentityGone for a session tied
// to a removed provider identity, sessionProviderChain.outlivedProvider;
// ErrRecentSignInRequired for a device sign-in session past
// AddPasswordDeviceSignInWindow or not approved by a session that may manage
// keys, and for one with no recorded origin, deviceSignInRefused).
// The write stores the hash, turns the account's own password sign-in on,
// settles password_change_required and ends the account's sign-in links, and
// records user.password_added. No session, key or device sign-in ends: no
// credential that signs in was replaced, so nobody holds an old one.
func (a *AppKeySignIn) AddPassword(ctx context.Context, claims *Claims, acting ActingProfile, newPassword string) error {
	if !claims.IsOwnLoginSession() {
		return NotOwnSessionError(claims)
	}
	if err := CheckNewPassword(ctx, a.service.settings, newPassword); err != nil {
		return err
	}
	hash, err := passwordhash.Generate(ctx, []byte(newPassword), passwordHashCost)
	if err != nil {
		return fmt.Errorf("hashing password: %w", err)
	}
	userID := claims.UserID
	var audit *auditmutation.Entry
	err = a.inTx(ctx, func(tx pgx.Tx) error {
		// The account is the audit row's only actor (a session of its own,
		// never an administrator acting as it), so this lock covers the
		// audit row's: no auditmutation.LockActors, whose KEY SHARE lock
		// taken first would deadlock two of these upgrading to FOR UPDATE.
		user, err := lockEnabledUser(ctx, tx, userID)
		if err != nil {
			return err
		}
		if err := lockServerSettings(ctx, tx); err != nil {
			return err
		}
		if err := addPasswordRefusal(ctx, tx, user); err != nil {
			return err
		}
		if err := recheckActingProfile(ctx, tx, userID, acting); err != nil {
			return err
		}
		chain, err := sessionProviderChainOf(ctx, tx, claims.SessionID, userID)
		if err != nil {
			return err
		}
		if chain.outlivedProvider() {
			return ErrSessionIdentityGone
		}
		refused, err := deviceSignInRefused(ctx, tx, claims.SessionID, chain.openedVia)
		if err != nil {
			return err
		}
		if refused {
			return ErrRecentSignInRequired
		}
		tag, err := tx.Exec(ctx, `UPDATE users SET password_hash = $2, local_password_login_enabled = true,
			password_change_required = false, updated_at = NOW()
			WHERE id = $1 AND NOT (`+passwordSignsInSQL("users")+`)`, userID, string(hash))
		if err != nil {
			return fmt.Errorf("adding the password: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return ErrPasswordAlreadySet
		}
		if err := EndSignInLinksTx(ctx, tx, userID); err != nil {
			return err
		}
		audit, err = auditmutation.RecordMutation(ctx, tx, auditmutation.ActionPasswordAdded, auditmutation.TargetUser,
			strconv.Itoa(userID), http.StatusNoContent, auditmutation.SecretChanged(auditmutation.FieldPassword))
		return err
	})
	if err != nil {
		return err
	}
	auditmutation.CommitMutation(ctx, audit)
	return nil
}
