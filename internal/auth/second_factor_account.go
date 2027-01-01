package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/models"
)

// totpEnrollmentLifetime is how long a started authenticator setup waits for
// its first code.
const totpEnrollmentLifetime = 10 * time.Minute

// Audit field names. They never carry a value.
const (
	auditFieldTOTP          = "totp"
	auditFieldRecoveryCodes = "recovery_codes"
)

// SecondFactorStatus is what an account sees of its own second step.
type SecondFactorStatus struct {
	Enrolled bool
	// HasPassword: the account signs in with a password BeginTOTP can check.
	HasPassword bool
	// PasswordSignIn: a password signs the account in to this server now.
	PasswordSignIn bool
	// FreshUntil is until when the asking session's second step is recent
	// (RequireFreshSecondFactor); nil when it is not.
	FreshUntil *time.Time
	// TOTPConfirmedAt is when the authenticator app was set up; nil without
	// one, or while its secret cannot be read.
	TOTPConfirmedAt        *time.Time
	TOTPLastUsedAt         *time.Time
	RecoveryCodesRemaining int
	RecoveryCodesCreatedAt *time.Time
}

// Status reads the second-step state of the account claims signed in to.
func (f *SecondFactors) Status(ctx context.Context, claims *Claims) (SecondFactorStatus, error) {
	var out SecondFactorStatus
	userID := claims.UserID
	err := f.service.sessions.pool.QueryRow(ctx, `SELECT a.enrolled,
			(SELECT s.second_factor_at + make_interval(secs => $3) FROM auth_sessions s WHERE s.id = $2 AND s.user_id = a.user_id
				AND a.enrolled AND s.second_factor_at > clock_timestamp() - make_interval(secs => $3)),
			 a.recovery_codes_created_at, f.confirmed_at, f.last_used_at,
			(SELECT count(*) FROM auth_recovery_codes r WHERE r.user_id = a.user_id AND r.used_at IS NULL)
		FROM auth_second_factor_accounts a
		LEFT JOIN auth_second_factors f ON f.user_id = a.user_id AND f.kind = 'totp' AND f.confirmed_at IS NOT NULL
		WHERE a.user_id = $1`, userID, claims.SessionID, SecondFactorFreshness.Seconds()).
		Scan(&out.Enrolled, &out.FreshUntil, &out.RecoveryCodesCreatedAt, &out.TOTPConfirmedAt, &out.TOTPLastUsedAt, &out.RecoveryCodesRemaining)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return SecondFactorStatus{}, fmt.Errorf("reading the account's second factors: %w", err)
	}
	if out.TOTPConfirmedAt != nil {
		state, err := f.readState(ctx, f.service.sessions.pool, userID)
		if err != nil {
			return SecondFactorStatus{}, err
		}
		if !state.totp {
			out.TOTPConfirmedAt, out.TOTPLastUsedAt = nil, nil
		}
	}
	user, err := f.service.users.GetByID(ctx, userID)
	if err != nil {
		return SecondFactorStatus{}, err
	}
	signIn, err := f.service.passwordSignInOf(ctx, user)
	if err != nil {
		return SecondFactorStatus{}, err
	}
	out.PasswordSignIn = signIn.Local || signIn.Directory
	switch _, err := f.passwordToConfirm(ctx, user); {
	case err == nil:
		out.HasPassword = true
	case !errors.Is(err, ErrPasswordLoginDisabled):
		return SecondFactorStatus{}, err
	}
	return out, nil
}

// SecondFactorChange is the proof every change to an account's own second
// step needs: the session making it, the main profile it acts as (checked by
// the route, and again under the account lock), the current password, and
// the second factor while one is on.
type SecondFactorChange struct {
	Claims *Claims
	Acting ActingProfile
	// Password is "" when the caller gave none.
	Password string
	// Answer is nil when the caller gave no second factor. It may be left out
	// while the session's own second step is recent (SecondFactorFreshness).
	Answer *SecondFactorAnswer
}

// TOTPEnrollment is a started authenticator setup, shown to the person once.
type TOTPEnrollment struct {
	ID        string
	Secret    string
	URI       string
	ExpiresAt time.Time
}

// BeginTOTP starts setting up an authenticator app, in place of the current
// one when the account has one. Nothing about signing in changes until
// ConfirmTOTP gets a code from the app.
func (f *SecondFactors) BeginTOTP(ctx context.Context, in SecondFactorChange) (TOTPEnrollment, error) {
	if !f.enrollment {
		return TOTPEnrollment{}, ErrSecondFactorEnrollmentOff
	}
	issuer, err := f.serverName(ctx)
	if err != nil {
		return TOTPEnrollment{}, err
	}
	id := uuid.New()
	out := TOTPEnrollment{ID: id.String(), Secret: newTOTPSecret()}
	sealed, err := f.cipher.Encrypt(out.Secret, totpSecretAAD(id))
	if err != nil {
		return TOTPEnrollment{}, fmt.Errorf("sealing the authenticator secret: %w", err)
	}
	err = f.change(ctx, in, secondFactorChangeRule{}, func(tx pgx.Tx, user *models.User, state secondFactorState) (*auditmutation.Entry, error) {
		name := user.Username
		if name == "" {
			name = user.Email
		}
		// A colon separates the issuer from the account in an otpauth label.
		out.URI = totpURI(out.Secret, strings.ReplaceAll(issuer, ":", " "), name)
		if _, err := tx.Exec(ctx, `DELETE FROM auth_second_factors WHERE user_id = $1 AND kind = 'totp' AND confirmed_at IS NULL`, user.ID); err != nil {
			return nil, fmt.Errorf("replacing the authenticator setup: %w", err)
		}
		if err := tx.QueryRow(ctx, `INSERT INTO auth_second_factors
				(id, user_id, kind, totp_secret, pending_session_id, pending_generation, pending_password_mark, pending_expires_at)
			VALUES ($1, $2, 'totp', $3, $4, $5, $6, clock_timestamp() + make_interval(secs => $7)) RETURNING pending_expires_at`,
			id, user.ID, sealed, in.Claims.SessionID, state.generation, passwordMark(user), totpEnrollmentLifetime.Seconds()).
			Scan(&out.ExpiresAt); err != nil {
			return nil, fmt.Errorf("starting the authenticator setup: %w", err)
		}
		return nil, nil
	})
	if err != nil {
		return TOTPEnrollment{}, err
	}
	return out, nil
}

func (f *SecondFactors) serverName(ctx context.Context) (string, error) {
	const fallback = "Silo"
	if f.service.settings == nil {
		return fallback, nil
	}
	name, err := f.service.settings.Get(ctx, "branding.server_name")
	if err != nil {
		return "", fmt.Errorf("reading the server name: %w", err)
	}
	if name = strings.TrimSpace(name); name == "" {
		return fallback, nil
	}
	return name, nil
}

// TOTPConfirmation finishes a started authenticator setup.
type TOTPConfirmation struct {
	EnrollmentID string
	Code         string
	// RevokeAPIKeys are the account's API keys to delete with it.
	RevokeAPIKeys []int64
}

// ConfirmedTOTP is what turning an authenticator app on did.
type ConfirmedTOTP struct {
	// RecoveryCodes are the account's new codes; none when the app replaced
	// another one.
	RecoveryCodes []string
	// SignInsEnded reports that every other way into the account ended.
	SignInsEnded bool
}

// ConfirmTOTP turns the authenticator app of a started setup on once a code
// from it matches. It takes no password: the setup belongs to the session,
// password and factors that BeginTOTP proved, and a change to any of them
// ends it.
//
// The account's first factor also ends, in the same transaction, every other
// way in that was opened before it (endSignInsTx); the session that confirms
// stays signed in. in.RevokeAPIKeys are deleted there too: a key the account
// does not have is ErrAPIKeyNotFound, and nothing changes.
func (f *SecondFactors) ConfirmTOTP(ctx context.Context, claims *Claims, acting ActingProfile, in TOTPConfirmation) (ConfirmedTOTP, error) {
	if !f.enrollment {
		return ConfirmedTOTP{}, ErrSecondFactorEnrollmentOff
	}
	id, err := uuid.Parse(in.EnrollmentID)
	if err != nil {
		return ConfirmedTOTP{}, ErrSecondFactorEnrollmentGone
	}
	answer, ok := SecondFactorAnswer{Method: SecondFactorTOTP, Code: in.Code}.normalize()
	if !ok {
		return ConfirmedTOTP{}, ErrSecondFactorCodeInvalid
	}
	var (
		out    ConfirmedTOTP
		ended  []string
		audits []*auditmutation.Entry
	)
	err = pgx.BeginFunc(ctx, f.service.sessions.pool, func(tx pgx.Tx) error {
		user, err := f.lockChange(ctx, tx, claims, acting, 0)
		if err != nil {
			return err
		}
		state, err := readSecondFactorState(ctx, tx, user.ID)
		if err != nil {
			return err
		}
		var sealed string
		err = tx.QueryRow(ctx, `SELECT totp_secret FROM auth_second_factors
			WHERE id = $1 AND user_id = $2 AND confirmed_at IS NULL AND pending_session_id = $3 AND pending_generation = $4
				AND pending_password_mark = $5 AND pending_expires_at > clock_timestamp()`,
			id, user.ID, claims.SessionID, state.generation, passwordMark(user)).Scan(&sealed)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSecondFactorEnrollmentGone
		}
		if err != nil {
			return fmt.Errorf("reading the authenticator setup: %w", err)
		}
		step, ok, err := f.matchSealedTOTP(id, sealed, answer.Code, 0)
		if err != nil {
			return err
		}
		if !ok {
			// Whoever holds the setup was shown its secret, so there is
			// nothing to guess and nothing to count.
			return ErrSecondFactorCodeInvalid
		}
		if _, err := tx.Exec(ctx, `DELETE FROM auth_second_factors WHERE user_id = $1 AND kind = 'totp' AND confirmed_at IS NOT NULL`, user.ID); err != nil {
			return fmt.Errorf("removing the replaced authenticator: %w", err)
		}
		// The code just used cannot also sign in.
		if _, err := tx.Exec(ctx, `UPDATE auth_second_factors SET confirmed_at = clock_timestamp(), last_used_at = clock_timestamp(),
				totp_last_step = $2, pending_session_id = NULL, pending_generation = NULL, pending_password_mark = NULL, pending_expires_at = NULL
			WHERE id = $1`, id, step); err != nil {
			return fmt.Errorf("turning the authenticator on: %w", err)
		}
		if audits, err = deleteOwnAPIKeysTx(ctx, tx, user.ID, in.RevokeAPIKeys); err != nil {
			return err
		}
		if !state.enrolled {
			if ended, err = endSignInsTx(ctx, tx, user.ID, claims.SessionID); err != nil {
				return err
			}
			out.SignInsEnded = true
			if out.RecoveryCodes, err = replaceRecoveryCodes(ctx, tx, user.ID); err != nil {
				return err
			}
		}
		if err := bumpSecondFactors(ctx, tx, user.ID, true, len(out.RecoveryCodes) > 0); err != nil {
			return err
		}
		if _, err := markSessionStepped(ctx, tx, claims.SessionID); err != nil {
			return err
		}
		if err := rememberSecondFactorAddress(ctx, tx, user.ID); err != nil {
			return err
		}
		entry, err := recordSecondFactorChange(ctx, tx, user.ID, auditmutation.ActionSecondFactorAdded, http.StatusOK, auditFieldTOTP)
		audits = append(audits, entry)
		return err
	})
	if err != nil {
		return ConfirmedTOTP{}, err
	}
	for _, entry := range audits {
		auditmutation.CommitMutation(ctx, entry)
	}
	if out.SignInsEnded {
		f.dropEndedSignIns(ctx, claims.UserID, claims.SessionID, ended)
	}
	return out, nil
}

// RemoveTOTP takes the authenticator app off the account. It is the only
// kind of factor, so the recovery codes go too and the password alone signs
// in again. An account no password signs in to needs none here: it may have
// moved to a sign-in provider since, with its password turned off.
func (f *SecondFactors) RemoveTOTP(ctx context.Context, in SecondFactorChange) error {
	return f.change(ctx, in, secondFactorChangeRule{enrolledOnly: true, passwordIfAny: true}, func(tx pgx.Tx, user *models.User, _ secondFactorState) (*auditmutation.Entry, error) {
		if err := clearSecondFactors(ctx, tx, user.ID); err != nil {
			return nil, err
		}
		return recordSecondFactorChange(ctx, tx, user.ID, auditmutation.ActionSecondFactorRemoved, http.StatusNoContent, auditFieldTOTP)
	})
}

// RegenerateRecoveryCodes replaces the account's recovery codes, used and
// unused, and returns the new ones.
func (f *SecondFactors) RegenerateRecoveryCodes(ctx context.Context, in SecondFactorChange) ([]string, error) {
	var codes []string
	err := f.change(ctx, in, secondFactorChangeRule{enrolledOnly: true}, func(tx pgx.Tx, user *models.User, _ secondFactorState) (*auditmutation.Entry, error) {
		var err error
		if codes, err = replaceRecoveryCodes(ctx, tx, user.ID); err != nil {
			return nil, err
		}
		if err := bumpSecondFactors(ctx, tx, user.ID, true, true); err != nil {
			return nil, err
		}
		return recordSecondFactorChange(ctx, tx, user.ID, auditmutation.ActionRecoveryCodesRegenerated, http.StatusOK, auditFieldRecoveryCodes)
	})
	if err != nil {
		return nil, err
	}
	return codes, nil
}

// secondFactorChangeRule is what one kind of change asks for beside the
// proof every change needs.
type secondFactorChangeRule struct {
	// enrolledOnly refuses an account without a second factor.
	enrolledOnly bool
	// passwordIfAny asks for the password only where one signs the account in.
	passwordIfAny bool
}

// change runs apply under the account lock once in's proof holds there. The
// password is checked before the transaction, so no hash or directory call
// runs under the lock, and must still be the account's inside it. A wrong
// second factor commits its count and nothing else.
func (f *SecondFactors) change(ctx context.Context, in SecondFactorChange, rule secondFactorChangeRule,
	apply func(pgx.Tx, *models.User, secondFactorState) (*auditmutation.Entry, error),
) error {
	if !in.Claims.IsOwnLoginSession() {
		return NotOwnSessionError(in.Claims)
	}
	before, identityID, err := f.confirmPassword(ctx, in.Claims.UserID, in.Password, rule.passwordIfAny)
	if err != nil {
		return err
	}
	var (
		audits  []*auditmutation.Entry
		refusal error
	)
	err = pgx.BeginFunc(ctx, f.service.sessions.pool, func(tx pgx.Tx) error {
		user, err := f.lockChange(ctx, tx, in.Claims, in.Acting, identityID)
		if err != nil {
			return err
		}
		if user.PasswordHash != before.PasswordHash || user.LocalPasswordLoginEnabled != before.LocalPasswordLoginEnabled {
			return ErrCurrentPasswordInvalid
		}
		state, err := f.readState(ctx, tx, user.ID)
		if err != nil {
			return err
		}
		if !state.enrolled && rule.enrolledOnly {
			return ErrSecondFactorNotEnrolled
		}
		if state.enrolled && in.Answer == nil {
			fresh, err := sessionStepIsFresh(ctx, tx, in.Claims)
			if err != nil {
				return err
			}
			if !fresh {
				return &SecondFactorRequiredError{Methods: state.methods()}
			}
		}
		if state.enrolled && in.Answer != nil {
			answer, ok := in.Answer.normalize()
			if !ok {
				return ErrSecondFactorCodeInvalid
			}
			accepted, entry, err := f.judge(ctx, tx, user.ID, answer, originSession)
			if err != nil {
				return err
			}
			if !accepted {
				refusal = ErrSecondFactorCodeInvalid
				return nil
			}
			audits = append(audits, entry)
			if _, err := markSessionStepped(ctx, tx, in.Claims.SessionID); err != nil {
				return err
			}
		}
		entry, err := apply(tx, user, state)
		audits = append(audits, entry)
		return err
	})
	if err != nil {
		return err
	}
	if refusal != nil {
		return refusal
	}
	for _, entry := range audits {
		auditmutation.CommitMutation(ctx, entry)
	}
	return nil
}

// lockChange locks the account, the directory identity its password was
// checked for (0: none), and the caller's session, and checks the acting
// profile again. The account is the audit rows' only actor, so its lock
// covers theirs (AppKeySignIn.AddPassword).
func (f *SecondFactors) lockChange(ctx context.Context, tx pgx.Tx, claims *Claims, acting ActingProfile, identityID int64) (*models.User, error) {
	if !claims.IsOwnLoginSession() {
		return nil, NotOwnSessionError(claims)
	}
	user, err := lockEnabledUser(ctx, tx, claims.UserID)
	if err != nil {
		return nil, err
	}
	if identityID != 0 {
		if _, err := lockOAuthIdentity(ctx, tx, user.ID, identityID); err != nil {
			return nil, err
		}
	}
	if err := recheckActingProfile(ctx, tx, user.ID, acting); err != nil {
		return nil, err
	}
	// Ending the account's sign-ins locks identities, which come before any
	// session row.
	if err := lockIdentitiesBeforeSessions(ctx, tx, user.ID, false); err != nil {
		return nil, err
	}
	if _, err := sessionProviderChainOf(ctx, tx, claims.SessionID, user.ID); err != nil {
		return nil, err
	}
	return user, nil
}

// confirmablePassword is the password an account signs in with: its Silo
// password, or for an account without one its directory (LDAP) password,
// under username there.
type confirmablePassword struct {
	user      *models.User
	directory *PluginProvider
	username  string
}

// passwordToConfirm says which password confirmPassword checks.
// ErrPasswordLoginDisabled is an account that signs in with no password: a
// second step would never be asked for.
func (f *SecondFactors) passwordToConfirm(ctx context.Context, user *models.User) (confirmablePassword, error) {
	s := f.service
	if user.HasLocalPassword() {
		return confirmablePassword{user: user}, nil
	}
	directory, ok := s.directoryProvider()
	if !ok {
		return confirmablePassword{}, ErrPasswordLoginDisabled
	}
	provider, ok := directory.Provider.(*PluginProvider)
	if !ok {
		return confirmablePassword{}, ErrPasswordLoginDisabled
	}
	signIn, err := s.directorySignIn(ctx, user.ID, directory)
	if err != nil {
		return confirmablePassword{}, err
	}
	if !signIn.Directory {
		return confirmablePassword{}, ErrPasswordLoginDisabled
	}
	return confirmablePassword{user: user, directory: provider, username: signIn.DirectoryUsername}, nil
}

// confirmPassword checks the password the account signs in with
// (passwordToConfirm). It returns the account as it was, whose password must
// still be the same when the change is made, and the directory identity that
// answered. With ifAny an account no password signs in to is not asked.
func (f *SecondFactors) confirmPassword(ctx context.Context, userID int, password string, ifAny bool) (*models.User, int64, error) {
	user, err := f.service.users.GetByID(ctx, userID)
	if err != nil {
		return nil, 0, err
	}
	if ifAny {
		signIn, err := f.service.passwordSignInOf(ctx, user)
		if err != nil {
			return nil, 0, err
		}
		if !signIn.Local && !signIn.Directory {
			return user, 0, nil
		}
	}
	found, err := f.passwordToConfirm(ctx, user)
	if err != nil {
		return nil, 0, err
	}
	if password == "" {
		return nil, 0, ErrCurrentPasswordRequired
	}
	if found.directory == nil {
		ok, err := CheckPassword(ctx, found.user, password)
		if err != nil {
			return nil, 0, err
		}
		if !ok {
			return nil, 0, ErrCurrentPasswordInvalid
		}
		return user, 0, nil
	}
	identityID, err := f.service.confirmDirectoryPassword(ctx, found.directory, found.user, found.username, password)
	if err != nil {
		return nil, 0, err
	}
	return user, identityID, nil
}

// confirmDirectoryPassword asks the directory about the password of an
// account that is signed in. It spends the directory username's sign-in
// budget, as signing in would.
func (s *Service) confirmDirectoryPassword(ctx context.Context, provider *PluginProvider, user *models.User, username, password string) (_ int64, err error) {
	spend := s.newSignInSpend(ctx, username, "")
	if err = s.reserveSignIn(ctx, spend, s.signInAttemptID(spend, signInConfirmRole, strconv.Itoa(provider.InstallationID()), password)); err != nil {
		return 0, err
	}
	defer func() { s.finishSignIn(ctx, spend, user, err) }()
	answered, identityID, err := provider.authenticateCredentials(ctx, Credentials{Username: username, Password: password}, 0)
	if errors.Is(err, ErrInvalidCredentials) {
		return 0, ErrCurrentPasswordInvalid
	}
	if err != nil {
		return 0, err
	}
	if answered.ID != user.ID {
		return 0, ErrCurrentPasswordInvalid
	}
	return identityID, nil
}

// bumpSecondFactors records a factor change: the new generation ends every
// open challenge and authenticator setup made before it.
func bumpSecondFactors(ctx context.Context, tx pgx.Tx, userID int, enrolled, newCodes bool) error {
	if _, err := tx.Exec(ctx, `INSERT INTO auth_second_factor_accounts AS a (user_id, enrolled, recovery_codes_created_at)
		VALUES ($1, $2, CASE WHEN $3 THEN clock_timestamp() END)
		ON CONFLICT (user_id) DO UPDATE SET enrolled = excluded.enrolled, generation = a.generation + 1, updated_at = clock_timestamp(),
			recovery_codes_created_at = CASE WHEN NOT excluded.enrolled THEN NULL
				ELSE COALESCE(excluded.recovery_codes_created_at, a.recovery_codes_created_at) END`,
		userID, enrolled, newCodes); err != nil {
		return fmt.Errorf("recording the second-factor change: %w", err)
	}
	return nil
}

// clearSecondFactors turns two-step sign-in off for the locked account and
// removes everything it left. The generation stays, so nothing issued before
// is ever valid again.
func clearSecondFactors(ctx context.Context, tx pgx.Tx, userID int) error {
	if _, err := tx.Exec(ctx, `WITH factors AS (DELETE FROM auth_second_factors WHERE user_id = $1),
			codes AS (DELETE FROM auth_recovery_codes WHERE user_id = $1),
			challenges AS (DELETE FROM auth_sign_in_challenges WHERE user_id = $1),
			addresses AS (DELETE FROM auth_second_factor_addresses WHERE user_id = $1)
		DELETE FROM auth_second_factor_attempts WHERE user_id = $1`, userID); err != nil {
		return fmt.Errorf("removing the account's second factors: %w", err)
	}
	return bumpSecondFactors(ctx, tx, userID, false, false)
}

// markSessionStepped records that the person behind a session proved a
// second factor just now, with the generation of the account's factors, and
// answers when. The caller holds the account. A session that has ended is
// ErrSessionRevoked.
func markSessionStepped(ctx context.Context, tx pgx.Tx, sessionID string) (time.Time, error) {
	var at time.Time
	err := tx.QueryRow(ctx, `UPDATE auth_sessions SET second_factor_at = clock_timestamp(),
			second_factor_generation = (SELECT generation FROM auth_second_factor_accounts a WHERE a.user_id = auth_sessions.user_id)
		WHERE id = $1 AND revoked_at IS NULL RETURNING second_factor_at`, sessionID).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return at, ErrSessionRevoked
	}
	if err != nil {
		return at, fmt.Errorf("recording the session's second step: %w", err)
	}
	return at, nil
}

func recordSecondFactorChange(ctx context.Context, tx pgx.Tx, userID int, action string, status int, field string) (*auditmutation.Entry, error) {
	return auditmutation.RecordMutation(ctx, tx, action, auditmutation.TargetUser, strconv.Itoa(userID), status, auditmutation.SecretChanged(field))
}
