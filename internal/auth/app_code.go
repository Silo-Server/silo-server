package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/models"
)

// AppCodeLifetime is how long an app code stays good. A join code never
// outlives its invitation.
const AppCodeLifetime = 10 * time.Minute

// AppCodeStatusRetention is how long a redeemed session code's row stays
// after its redeem, even past its expiry, so the issuing session's status
// read and undo still work for a code used near the end of its ten minutes.
const AppCodeStatusRetention = time.Hour

// App code kinds (auth_app_codes.kind).
const (
	appCodeKindJoin       = "join"
	appCodeKindSession    = "session"
	appCodeKindSignInLink = "sign_in_link"
)

// AppCodePurposeSetup is a session code issued for the Set up a phone or
// tablet panel (auth_app_codes.purpose). It may travel in a setup link that
// a verified Silo app receives, so it is never issued with LinkAllowed for
// an administrator's account and is refused at redeem when the account has
// become an administrator's since, as a sign-in link's code is.
const AppCodePurposeSetup = "setup"

// The states ReadSessionAppCode reports.
const (
	AppCodeStatePending = "pending"
	AppCodeStateUsed    = "used"
	AppCodeStateExpired = "expired"
)

// What redeeming an app code did with the request's person key: enrolled
// as the account's person key (or already it), kept out because the
// account holds a different one (a session code), or put in place of a
// different one, which is revoked (a sign-in link's code).
const (
	PersonKeyEnrolled = "enrolled"
	PersonKeyKept     = "kept"
	PersonKeyReplaced = "replaced"
)

var (
	// ErrAppCodeInvalid refuses an app code that is unknown, already
	// redeemed or expired, and a join code whose invitation can no longer be
	// claimed or a session code whose session has ended.
	ErrAppCodeInvalid = errors.New("app code unknown, used or expired")
	// ErrAppCodeNameTaken refuses a join whose account name or email another
	// account holds, or another unspent join code reserves.
	ErrAppCodeNameTaken = errors.New("that account name is taken")
	// ErrJoinNotAvailable refuses a join that would create an account
	// whose only credential is its keys: the server has local password
	// sign-in off, so the person joins through the sign-in provider.
	ErrJoinNotAvailable = errors.New("this server adds accounts through its sign-in provider")
)

// The fields and keys a refused app code names (NameTakenError.Field,
// KeyEnrolledError.Member): the request members that carry them.
const (
	NameFieldUsername = "username"
	NameFieldEmail    = "email"
	KeyMemberPerson   = "person_key"
	KeyMemberDevice   = "device_key"
)

// NameTakenError is ErrAppCodeNameTaken with what clashed: Field is
// "username" or "email" when the issue could tell, "" at redeem, where the
// account insert refuses without saying which.
type NameTakenError struct{ Field string }

func (e *NameTakenError) Error() string { return ErrAppCodeNameTaken.Error() }
func (e *NameTakenError) Unwrap() error { return ErrAppCodeNameTaken }

// KeyEnrolledError is ErrAppKeyAlreadyEnrolled at a redeem, saying which key
// is enrolled already: Member is "person_key" or "device_key". The app makes
// that key again; a name taken (NameTakenError) needs the page instead.
type KeyEnrolledError struct{ Member string }

func (e *KeyEnrolledError) Error() string { return ErrAppKeyAlreadyEnrolled.Error() }
func (e *KeyEnrolledError) Unwrap() error { return ErrAppKeyAlreadyEnrolled }

// keyEnrolledAs names the key a redeem's enrollment found enrolled already.
func keyEnrolledAs(member string, err error) error {
	if errors.Is(err, ErrAppKeyAlreadyEnrolled) {
		return &KeyEnrolledError{Member: member}
	}
	return err
}

// IssuedAppCode is an app code as its creator hands it to the page.
type IssuedAppCode struct {
	Code      string
	ExpiresAt time.Time
	// LinkAllowed reports that a page may put the code in a link: redeeming
	// it creates a new account with no administrative power. A link can be
	// received by an app other than Silo, which would redeem the code first,
	// so every other code (a session code, a join code for an administrator's
	// invitation) moves only by the person's own hands.
	LinkAllowed bool
	// Handle names a session code for its issuing session's status read
	// (ReadSessionAppCode). It is not the code and redeems nothing.
	Handle string
}

// AppCodeStatus is a session code as its issuing session reads it.
type AppCodeStatus struct {
	State     string
	ExpiresAt time.Time
	UsedAt    *time.Time
	// Device is the device key the redeem enrolled, while it exists.
	Device *AppCodeDevice
	// Session is the login session a setup code was traded for
	// (SignInWithSetupCode), while it is live.
	Session *AppCodeSession
}

// AppCodeSession names the login session a setup code opened.
type AppCodeSession struct {
	ID         string
	DeviceName string
	Platform   string
}

// AppCodeDevice names the device a redeemed code enrolled.
type AppCodeDevice struct {
	ID       string
	Name     string
	Platform string
}

// AppCodePreview is what an app shows before it redeems a code ("Continue
// as Alex").
type AppCodePreview struct {
	AccountName string
	ExpiresAt   time.Time
}

// ExpiresIn is the code's remaining life in whole seconds, at least one.
func (c IssuedAppCode) ExpiresIn(now time.Time) int {
	return max(int(c.ExpiresAt.Sub(now)/time.Second), 1)
}

// newAppCode makes a code and the hash stored for it.
func newAppCode() (string, []byte, error) {
	raw := make([]byte, appkeys.AppCodeSize)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, fmt.Errorf("generating app code: %w", err)
	}
	sum := sha256.Sum256(raw)
	return base64.RawURLEncoding.EncodeToString(raw), sum[:], nil
}

// appCodeHash is the stored hash of a code as the redeem payload carries it
// (base64url of the 32 bytes); ok is false for anything else.
func appCodeHash(code string) ([]byte, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(code)
	if err != nil || len(raw) != appkeys.AppCodeSize {
		return nil, false
	}
	sum := sha256.Sum256(raw)
	return sum[:], true
}

// JoinAppCode is a join code about to be issued for an invitation.
type JoinAppCode struct {
	InvitationID int64
	// Username and Email are the account the redeem creates; Email may be
	// empty.
	Username string
	Email    string
	// InvitationExpiresAt bounds the code's life.
	InvitationExpiresAt time.Time
}

// IssueJoinAppCodeTx issues a join code for an invitation. tx holds the
// invitation's row lock, taken by the caller after checking it can be
// claimed, so two codes for one invitation are issued one after the other;
// the new code replaces any unspent one, which stops working. The name and
// email must be free: no account holds either, and no other unspent join
// code reserves either as its name or its email. The reservation is advisory: redeeming creates the
// account, and a name taken in between refuses the redeem.
func IssueJoinAppCodeTx(ctx context.Context, tx pgx.Tx, in JoinAppCode) (IssuedAppCode, error) {
	if err := lockAppKeySwitch(ctx, tx); err != nil {
		return IssuedAppCode{}, err
	}
	username := NormalizeUsername(in.Username)
	email := NormalizeEmail(in.Email)
	if _, err := tx.Exec(ctx, `DELETE FROM auth_app_codes WHERE invitation_id = $1 AND redeemed_at IS NULL`, in.InvitationID); err != nil {
		return IssuedAppCode{}, fmt.Errorf("replacing the invitation's app code: %w", err)
	}
	if err := clearDeadReservationsTx(ctx, tx, username, email); err != nil {
		return IssuedAppCode{}, err
	}
	for _, check := range []struct{ field, name string }{{NameFieldUsername, username}, {NameFieldEmail, email}} {
		if check.name == "" {
			continue
		}
		taken, err := loginIdentifierTaken(ctx, tx, check.name)
		if err != nil {
			return IssuedAppCode{}, err
		}
		if !taken {
			taken, err = reservedByAnotherCode(ctx, tx, check.name)
			if err != nil {
				return IssuedAppCode{}, err
			}
		}
		if taken {
			return IssuedAppCode{}, &NameTakenError{Field: check.field}
		}
	}
	code, hash, err := newAppCode()
	if err != nil {
		return IssuedAppCode{}, err
	}
	var out IssuedAppCode
	err = tx.QueryRow(ctx, `INSERT INTO auth_app_codes (code_hash, kind, invitation_id, reserved_username, reserved_email, expires_at)
		VALUES ($1, $2, $3, $4, $5, LEAST(clock_timestamp() + make_interval(secs => $6), $7))
		RETURNING expires_at`, hash, appCodeKindJoin, in.InvitationID, username, nullIfBlank(email),
		AppCodeLifetime.Seconds(), in.InvitationExpiresAt).Scan(&out.ExpiresAt)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23505" {
		// Only the reserved name is unique among unspent codes.
		return IssuedAppCode{}, &NameTakenError{Field: NameFieldUsername}
	}
	if err != nil {
		return IssuedAppCode{}, fmt.Errorf("storing app code: %w", err)
	}
	out.Code = code
	return out, nil
}

// clearDeadReservationsTx deletes the unspent join codes that reserve name
// or email (as either) but can never be redeemed: expired, or for an
// invitation that can no longer be claimed (accepted, revoked, replaced by a
// resend or superseded, or expired; a deleted invitation's codes are gone
// with it). A dead code reserves nothing, so it is removed before the
// reservation check and the insert, which keeps one rule for both: the
// unique index on reserved_username then holds only live codes. Retention
// would delete an expired code later anyway; one whose invitation was
// revoked would otherwise block the name for up to its ten minutes. The
// caller holds the settings lock, which every issue and claim takes first.
func clearDeadReservationsTx(ctx context.Context, tx pgx.Tx, username, email string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM auth_app_codes c
		WHERE c.kind = $3 AND c.redeemed_at IS NULL
			AND (c.reserved_username IN ($1::citext, NULLIF($2, '')::citext) OR c.reserved_email IN ($1::citext, NULLIF($2, '')::citext))
			AND (c.expires_at <= clock_timestamp() OR NOT EXISTS (
				SELECT 1 FROM invitations i WHERE i.id = c.invitation_id
					AND i.accepted_at IS NULL AND i.revoked_at IS NULL AND i.expires_at > clock_timestamp()))`,
		username, email, appCodeKindJoin); err != nil {
		return fmt.Errorf("clearing dead reservations: %w", err)
	}
	return nil
}

// reservedByAnotherCode reports whether another unspent, unexpired join code
// reserves name as its username or its email, compared case-insensitively as
// sign-in compares them. The caller deleted its invitation's own code first,
// so a renewal doesn't clash with itself, and holds the settings lock, which
// every issue takes first, so two issues can't both pass.
func reservedByAnotherCode(ctx context.Context, tx pgx.Tx, name string) (bool, error) {
	var reserved bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM auth_app_codes
		WHERE kind = $2 AND redeemed_at IS NULL AND expires_at > clock_timestamp()
			AND (reserved_username = $1::citext OR reserved_email = $1::citext))`, name, appCodeKindJoin).Scan(&reserved)
	if err != nil {
		return false, fmt.Errorf("checking app code reservations: %w", err)
	}
	return reserved, nil
}

// IssueSessionAppCode issues an app code for the claims' own account, so the
// Silo app on another device can enroll its keys ("Open in Silo") or, for
// purpose setup, sign in (SignInWithSetupCode). Only a session that may
// manage keys issues one (ActionManageKeys), acting as the household's main
// profile; acting is checked again under the account lock. The code records
// the session and its provider binding: the keys it enrolls and the session
// it opens take that binding, and a code whose session has ended by the time
// it is redeemed no longer works. An Open in Silo code needs app key
// enrollment and the auth.app_key_sign_in switch; a setup code needs
// neither, since it can always be traded for a session. An administrator's
// account asking for a setup code gets an Open in Silo code instead while
// this server enrolls app keys, and ErrSetupCodeAdministrator otherwise.
func (a *AppKeySignIn) IssueSessionAppCode(ctx context.Context, claims *Claims, acting ActingProfile, purpose string) (IssuedAppCode, error) {
	if purpose != "" && purpose != AppCodePurposeSetup {
		return IssuedAppCode{}, fmt.Errorf("unknown app code purpose %q", purpose)
	}
	enroll := a.AppKeyEnrollmentEnabled()
	if purpose != AppCodePurposeSetup && !enroll {
		return IssuedAppCode{}, ErrAppKeySignInDisabled
	}
	if err := SessionAllows(ctx, a.pool, claims, ActionManageKeys); err != nil {
		return IssuedAppCode{}, err
	}
	unlocked, err := sessionChainUnlocked(ctx, a.pool, claims.SessionID, claims.UserID)
	if err != nil {
		return IssuedAppCode{}, err
	}
	binding := unlocked.binding()
	var out IssuedAppCode
	var audit *auditmutation.Entry
	err = a.inTx(ctx, func(tx pgx.Tx) error {
		user, err := lockEnabledUser(ctx, tx, claims.UserID)
		if err != nil {
			return err
		}
		if err := recheckActingProfile(ctx, tx, user.ID, acting); err != nil {
			return err
		}
		// A setup code may go in a link a verified Silo app receives; an
		// administrator's account gets an ordinary session code instead,
		// shown only as the scan code and the code to type, and redeemable
		// with app keys. Without enrollment there is no such code to give.
		if purpose == AppCodePurposeSetup && user.Role == models.RoleAdmin {
			if !enroll {
				return ErrSetupCodeAdministrator
			}
			purpose = ""
		}
		// A password session can survive a policy change. Apply the same
		// provider and local sign-in rules here as at redemption; only an
		// Open in Silo code reads the app key switch.
		lock := lockChain
		if purpose == AppCodePurposeSetup {
			lock = lockSignInChain
		}
		if _, err := lock(ctx, tx, user, binding); err != nil {
			return sessionIdentityGone(err)
		}
		code, hash, err := newAppCode()
		if err != nil {
			return err
		}
		handle := uuid.NewString()
		if err := tx.QueryRow(ctx, `INSERT INTO auth_app_codes (code_hash, kind, user_id, session_id, identity_id, provider_bound, expires_at, handle, purpose)
			VALUES ($1, $2, $3, $4, $5, $6, clock_timestamp() + make_interval(secs => $7), $8, NULLIF($9, '')) RETURNING expires_at`,
			hash, appCodeKindSession, user.ID, claims.SessionID, binding.IdentityID, binding.ProviderBound,
			AppCodeLifetime.Seconds(), handle, purpose).Scan(&out.ExpiresAt); err != nil {
			return fmt.Errorf("storing app code: %w", err)
		}
		out.Code, out.Handle = code, handle
		out.LinkAllowed = purpose == AppCodePurposeSetup
		// The session row last; one that ended or moved under another
		// identity meanwhile rolls the code back.
		chain, err := sessionProviderChainOf(ctx, tx, claims.SessionID, user.ID)
		if err != nil {
			return err
		}
		if !chain.binding().same(binding) {
			return ErrSessionRevoked
		}
		// The code's kind and expiry only: never the code or its hash.
		fields := keyAdded{auditFieldAppCodeKind: appCodeKindSession, auditFieldExpiresAt: auditInstant(out.ExpiresAt)}
		if purpose != "" {
			fields[auditFieldAppCodePurpose] = purpose
		}
		audit, err = recordKeyAdded(ctx, tx, auditmutation.ActionAppCodeIssued, user.ID, http.StatusOK, fields)
		return err
	})
	if err != nil {
		return IssuedAppCode{}, err
	}
	auditmutation.CommitMutation(ctx, audit)
	return out, nil
}

// JoinAccount is the account a join code creates, as its invitation and
// code describe it.
type JoinAccount struct {
	InvitationID int64
	Username     string
	Email        string
}

// JoinClaimer claims an invitation for a join inside the redeem's
// transaction: it locks the invitation, checks it can still be claimed and
// that local password sign-in is on (ErrLocalLoginDisabled otherwise, under
// the settings lock), creates the account with no password and the
// invitation's role, libraries, group and first profile, and marks the
// invitation accepted. A name or email taken since the code was issued is
// ErrDuplicate. The invitation service implements it.
type JoinClaimer interface {
	ClaimJoinTx(ctx context.Context, tx pgx.Tx, join JoinAccount) (*models.User, error)
}

// SetJoinClaimer wires the invitation side of a join. Without it a join code
// can't be redeemed.
func (a *AppKeySignIn) SetJoinClaimer(claimer JoinClaimer) { a.joins = claimer }

// KeyRedeemRequest is a signed redeem: the person key travels beside the
// envelope, and the app code is in its payload.
type KeyRedeemRequest struct {
	KeyRequest
	PersonKey appkeys.PublicKey
}

// appCodeRow is an app code as redeem reads it before locking anything.
type appCodeRow struct {
	kind          string
	userID        *int
	invitationID  *int64
	username      string
	email         string
	sessionID     string
	identityID    *int64
	providerBound bool
	// signInLinkID and signInLinkCreatedBy: a sign-in link's code's link and
	// the account that made it.
	signInLinkID        *int64
	signInLinkCreatedBy *int
	// purpose: AppCodePurposeSetup or "".
	purpose string
}

func readAppCode(ctx context.Context, db rowQuerier, hash []byte) (appCodeRow, error) {
	var row appCodeRow
	var username, email, sessionID, purpose *string
	err := db.QueryRow(ctx, `SELECT kind, user_id, invitation_id, reserved_username, reserved_email, session_id, identity_id, provider_bound,
			sign_in_link_id, sign_in_link_created_by, purpose
		FROM auth_app_codes WHERE code_hash = $1 AND redeemed_at IS NULL AND expires_at > clock_timestamp()`, hash).Scan(
		&row.kind, &row.userID, &row.invitationID, &username, &email, &sessionID, &row.identityID, &row.providerBound,
		&row.signInLinkID, &row.signInLinkCreatedBy, &purpose)
	if errors.Is(err, pgx.ErrNoRows) {
		return appCodeRow{}, ErrAppCodeInvalid
	}
	if err != nil {
		return appCodeRow{}, fmt.Errorf("reading app code: %w", err)
	}
	row.username, row.email, row.sessionID = derefString(username), derefString(email), derefString(sessionID)
	row.purpose = derefString(purpose)
	return row, nil
}

// spendAppCode marks the code redeemed. Of two redemptions of one code, on
// any API processes, the second finds no unspent row.
func spendAppCode(ctx context.Context, tx pgx.Tx, hash []byte) error {
	tag, err := tx.Exec(ctx, `UPDATE auth_app_codes SET redeemed_at = clock_timestamp()
		WHERE code_hash = $1 AND redeemed_at IS NULL AND expires_at > clock_timestamp()`, hash)
	if err != nil {
		return fmt.Errorf("spending app code: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrAppCodeInvalid
	}
	return nil
}

// RedeemAppCode enrolls the person key beside a redeem envelope and the
// device key in it with the app code in its payload, and opens the device
// key's session. A join code creates the account, with no password, and
// claims its invitation in the same transaction. A session code enrolls
// the device key on the account that issued it: the person key is enrolled
// when the account has none, and an account holding a different one keeps
// it, with the device key enrolled under the account's key (a person who
// lost every other device replaces it afterwards with ReplacePersonKey).
// A sign-in link's code enrolls both keys on its account: a new or replacing
// person key and its device start unbound to any provider, while the
// account's own provider-bound person key sent again keeps its binding and
// the new device takes it. Its person key replaces a different one the
// account holds (redeemSignInLinkCode); it is refused for an administrator's
// account. Keys
// from a code start active, also on an administrator's account: the code
// came from the account's own session or its invitation.
func (a *AppKeySignIn) RedeemAppCode(ctx context.Context, req KeyRedeemRequest) (*KeySignInResult, error) {
	if !a.AppKeyEnrollmentEnabled() {
		return nil, ErrAppKeySignInDisabled
	}
	if err := req.Envelope.CheckShape(appkeys.PurposeRedeem); err != nil {
		return nil, err
	}
	payload, err := a.verify(ctx, req.KeyRequest, appkeys.PurposeRedeem, req.PersonKey)
	if err != nil {
		return nil, err
	}
	hash, ok := appCodeHash(payload.Code)
	if !ok {
		return nil, ErrAppCodeInvalid
	}
	code, err := readAppCode(ctx, a.pool, hash)
	if err != nil {
		return nil, err
	}
	out := &KeySignInResult{ReplyKey: payload.ReplyKey, Challenge: payload.Challenge}
	var audit *auditmutation.Entry
	switch {
	case code.kind == appCodeKindJoin && code.invitationID != nil:
		audit, err = a.redeemJoin(ctx, req, payload, hash, code, out)
	case code.kind == appCodeKindSession && code.userID != nil:
		audit, err = a.redeemSession(ctx, req, payload, hash, code, out)
	case code.kind == appCodeKindSignInLink && code.userID != nil:
		audit, err = a.redeemSignInLinkCode(ctx, req, payload, hash, code, out)
	default:
		err = ErrAppCodeInvalid
	}
	if err != nil {
		return nil, err
	}
	auditmutation.CommitMutation(ctx, audit)
	return a.signedIn(ctx, out), nil
}

// redeemJoin creates the account a join code describes and enrolls both
// keys on it. Lock order: the settings lock, the invitation, the code, then
// other invitations the claim supersedes and the new account's rows. Every
// invitation claim and every app code issue takes the settings lock before
// any invitation or code row, so they run one after the other.
func (a *AppKeySignIn) redeemJoin(ctx context.Context, req KeyRedeemRequest, payload *appkeys.Payload, hash []byte, code appCodeRow, out *KeySignInResult) (*auditmutation.Entry, error) {
	if a.joins == nil {
		return nil, ErrAppCodeInvalid
	}
	expiry := time.Now().Add(a.service.jwt.RefreshExpiry())
	var audit *auditmutation.Entry
	err := a.inTx(ctx, func(tx pgx.Tx) error {
		if err := lockServerSettings(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM invitations WHERE id = $1 FOR UPDATE`, *code.invitationID); err != nil {
			return fmt.Errorf("locking invitation: %w", err)
		}
		if err := spendAppCode(ctx, tx, hash); err != nil {
			return err
		}
		user, err := a.joins.ClaimJoinTx(ctx, tx, JoinAccount{InvitationID: *code.invitationID, Username: code.username, Email: code.email})
		switch {
		case errors.Is(err, ErrLocalLoginDisabled):
			return ErrJoinNotAvailable
		case IsDuplicate(err):
			return &NameTakenError{}
		case err != nil:
			return err
		}
		chain, err := lockChain(ctx, tx, user, KeyBinding{})
		if err != nil {
			return err
		}
		person, err := insertPersonKeyTx(ctx, tx, NewPersonKey{
			UserID: user.ID, PublicKey: req.PersonKey, EnrolledVia: models.AppKeyEnrolledAppCode, IP: req.IP,
		})
		if err != nil {
			return keyEnrolledAs(KeyMemberPerson, err)
		}
		key, err := a.enrollRedeemedDevice(ctx, tx, user, person, KeyBinding{}, payload, chain.session(req.IP, expiry), PersonKeyEnrolled, out)
		if err != nil {
			return err
		}
		audit, err = recordKeyAdded(ctx, tx, auditmutation.ActionAppCodeRedeemed, user.ID, http.StatusOK,
			keyAdded{auditFieldAppCodeKind: appCodeKindJoin}.withDevice(key).withPerson(person, true))
		return err
	})
	return audit, err
}

// redeemSession enrolls the keys of a session code on its account, bound
// as the session that issued it was. Lock order: the account, the code,
// then the provider locks, the settings lock (shared), the keys and the
// issuing session's row.
func (a *AppKeySignIn) redeemSession(ctx context.Context, req KeyRedeemRequest, payload *appkeys.Payload, hash []byte, code appCodeRow, out *KeySignInResult) (*auditmutation.Entry, error) {
	binding := KeyBinding{IdentityID: code.identityID, ProviderBound: code.providerBound}
	expiry, err := a.service.keyProviderExpiry(ctx, *code.userID, binding)
	if err != nil {
		return nil, sessionIdentityGone(err)
	}
	var audit *auditmutation.Entry
	err = a.inTx(ctx, func(tx pgx.Tx) error {
		user, err := lockEnabledUser(ctx, tx, *code.userID)
		if err != nil {
			return err
		}
		// A setup code may have traveled in a link: like a sign-in link's
		// code, it never opens an administrator's account.
		if code.purpose == AppCodePurposeSetup && user.Role == models.RoleAdmin {
			return ErrAppCodeInvalid
		}
		if err := spendAppCode(ctx, tx, hash); err != nil {
			return err
		}
		chain, err := lockChain(ctx, tx, user, binding)
		if err != nil {
			return sessionIdentityGone(err)
		}
		person, status, personCreated, err := redeemPersonKeyTx(ctx, tx, user.ID, req.PersonKey, binding, req.IP)
		if err != nil {
			return keyEnrolledAs(KeyMemberPerson, err)
		}
		key, err := a.enrollRedeemedDevice(ctx, tx, user, person, binding, payload, chain.session(req.IP, expiry), status, out)
		if err != nil {
			return err
		}
		// The issuing session's status read names the device it set up, and
		// its undo also revokes the person key this redeem enrolled.
		if _, err := tx.Exec(ctx, `UPDATE auth_app_codes SET redeemed_device_key_id = $2, redeemed_person_key_id = $3,
				redeemed_person_key_created = $4 WHERE code_hash = $1`,
			hash, key.ID, person.ID, personCreated); err != nil {
			return fmt.Errorf("recording the redeemed device: %w", err)
		}
		// The issuing session's row last: a code whose session ended, or
		// moved under another identity, since it was issued no longer works.
		issuing, err := sessionProviderChainOf(ctx, tx, code.sessionID, user.ID)
		if errors.Is(err, ErrSessionRevoked) || (err == nil && !issuing.binding().same(binding)) {
			return ErrAppCodeInvalid
		}
		if err != nil {
			return err
		}
		audit, err = recordKeyAdded(ctx, tx, auditmutation.ActionAppCodeRedeemed, user.ID, http.StatusOK,
			keyAdded{auditFieldAppCodeKind: appCodeKindSession}.withDevice(key).withPerson(person, personCreated))
		return err
	})
	return audit, err
}

// redeemPersonKeyTx returns the person key a redeemed device key enrolls
// under: key, enrolled, when the account has no live person key or already
// holds key; otherwise the account's own person key, kept. A redeem never
// replaces or revokes the account's person key, so its other devices and
// the devices waiting for approval are untouched; key was only the proof
// the device signed with, and is not stored.
func redeemPersonKeyTx(ctx context.Context, tx pgx.Tx, userID int, key appkeys.PublicKey, binding KeyBinding, ip string) (person *models.AppPersonKey, status string, created bool, err error) {
	current, err := livePersonKeyTx(ctx, tx, userID)
	if err != nil {
		return nil, "", false, err
	}
	if current != nil {
		if current.KeyID == key.KeyID() {
			return current, PersonKeyEnrolled, false, nil
		}
		return current, PersonKeyKept, false, nil
	}
	person, err = insertPersonKeyTx(ctx, tx, NewPersonKey{
		UserID: userID, PublicKey: key, IdentityID: binding.IdentityID,
		ProviderBound: binding.ProviderBound, EnrolledVia: models.AppKeyEnrolledAppCode, IP: ip,
	})
	if err != nil {
		return nil, "", false, err
	}
	return person, PersonKeyEnrolled, true, nil
}

// enrollRedeemedDevice enrolls the payload's device key under person with
// the code's provider binding, opens its session, fills the answer and
// returns the key.
func (a *AppKeySignIn) enrollRedeemedDevice(ctx context.Context, tx pgx.Tx, user *models.User, person *models.AppPersonKey,
	binding KeyBinding, payload *appkeys.Payload, session KeySession, personStatus string, out *KeySignInResult,
) (*models.AppDeviceKey, error) {
	key, err := insertDeviceKeyTx(ctx, tx, NewDeviceKey{
		UserID: user.ID, PublicKey: *payload.DeviceKey, Kind: models.DeviceKeyKindDevice,
		Name: payload.DeviceName, Platform: payload.DevicePlatform,
		EnrolledVia: models.AppKeyEnrolledAppCode, PersonKeyID: &person.ID,
		IdentityID: binding.IdentityID, ProviderBound: binding.ProviderBound, IP: session.IP,
	})
	if err != nil {
		return nil, keyEnrolledAs(KeyMemberDevice, err)
	}
	out.User, out.DeviceID, out.Status = user, key.ID, appkeys.ReplySignedIn
	out.PersonKeyStatus = personStatus
	if out.Pair, err = a.service.openKeySessionTx(ctx, tx, user, key, session); err != nil {
		return key, err
	}
	return key, out.reportPersonKey(ctx, tx, user.ID)
}

// SessionKeyAccess answers what the claims' session may do with the
// account's app keys (ReadSessionKeyAccess).
func (a *AppKeySignIn) SessionKeyAccess(ctx context.Context, claims *Claims) (SessionKeyAccess, error) {
	return ReadSessionKeyAccess(ctx, a.pool, claims)
}

// ReadSessionAppCode reports the state of a session code the claims' own
// login session issued, by its handle: pending, used (with the device the
// redeem enrolled, while that key exists, or the login session a setup code
// was traded for, while it is live) or expired. Another session's
// code, an unknown handle and a row the retention step has deleted are all
// ErrAppCodeInvalid, so a handle tells nobody else anything.
func (a *AppKeySignIn) ReadSessionAppCode(ctx context.Context, claims *Claims, handle string) (AppCodeStatus, error) {
	id, err := uuid.Parse(handle)
	if err != nil {
		return AppCodeStatus{}, ErrAppCodeInvalid
	}
	var out AppCodeStatus
	var expired bool
	var deviceID, deviceName, devicePlatform, sessionID, sessionName, sessionPlatform *string
	err = a.pool.QueryRow(ctx, `SELECT c.expires_at, c.redeemed_at, c.expires_at <= clock_timestamp(),
			d.id::text, d.name, d.platform, s.id, s.device_name, s.device_platform
		FROM auth_app_codes c
		LEFT JOIN auth_device_keys d ON d.id = c.redeemed_device_key_id AND d.user_id = c.user_id
		LEFT JOIN auth_sessions s ON s.id = c.redeemed_session_id AND s.user_id = c.user_id
			AND s.revoked_at IS NULL AND s.expires_at > clock_timestamp()
		WHERE c.handle = $1 AND c.kind = $2 AND c.user_id = $3 AND c.session_id = $4`,
		id, appCodeKindSession, claims.UserID, claims.SessionID).Scan(
		&out.ExpiresAt, &out.UsedAt, &expired, &deviceID, &deviceName, &devicePlatform, &sessionID, &sessionName, &sessionPlatform)
	if errors.Is(err, pgx.ErrNoRows) {
		return AppCodeStatus{}, ErrAppCodeInvalid
	}
	if err != nil {
		return AppCodeStatus{}, fmt.Errorf("reading app code status: %w", err)
	}
	switch {
	case out.UsedAt != nil:
		out.State = AppCodeStateUsed
		if deviceID != nil {
			out.Device = &AppCodeDevice{ID: *deviceID, Name: derefString(deviceName), Platform: derefString(devicePlatform)}
		}
		if sessionID != nil {
			out.Session = &AppCodeSession{ID: *sessionID, DeviceName: derefString(sessionName), Platform: derefString(sessionPlatform)}
		}
	case expired:
		out.State = AppCodeStateExpired
	default:
		out.State = AppCodeStatePending
	}
	return out, nil
}

// UndoSetupAppCode is "Not you? Remove it" on the panel that showed a
// session code: from the login session that issued it, it ends the login
// session a setup code was traded for (SignInWithSetupCode), or revokes the
// device key an app-key redeem enrolled and ends its sessions. When that redeem
// enrolled the account's person key (the account had none), it also revokes
// that person key and every device key it vouched for, so whoever scanned
// the code keeps no way to add devices. A person key the account held
// before the redeem is never touched. replaced reports that the person key
// the redeem enrolled was itself replaced since (replacePersonKey from a
// session): the undo can't tell whether the account's owner or whoever
// scanned the code made the new key, so it leaves that key alone and the
// panel tells the person to review their devices and ask an administrator to
// reset the account key. It answers the login sessions it ended, so the
// caller can announce each end after the commit. An unknown handle, another
// session's code and an unredeemed code are ErrAppCodeInvalid.
func (a *AppKeySignIn) UndoSetupAppCode(ctx context.Context, claims *Claims, handle string) (replaced bool, ended []string, err error) {
	if !claims.IsOwnLoginSession() {
		return false, nil, NotOwnSessionError(claims)
	}
	if _, err := allowedSessionOrigin(ctx, a.pool, claims, ActionManageKeys); err != nil {
		return false, nil, err
	}
	id, err := uuid.Parse(handle)
	if err != nil {
		return false, nil, ErrAppCodeInvalid
	}
	var audit *auditmutation.Entry
	err = a.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := lockUser(ctx, tx, claims.UserID); err != nil {
			return err
		}
		var deviceID, personID, sessionID *string
		var created bool
		var undoneAt *time.Time
		err := tx.QueryRow(ctx, `SELECT redeemed_device_key_id::text, redeemed_person_key_id::text, redeemed_person_key_created, undone_at,
				redeemed_session_id
			FROM auth_app_codes
			WHERE handle = $1 AND kind = $2 AND user_id = $3 AND session_id = $4 AND redeemed_at IS NOT NULL FOR UPDATE`,
			id, appCodeKindSession, claims.UserID, claims.SessionID).Scan(&deviceID, &personID, &created, &undoneAt, &sessionID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && deviceID == nil && sessionID == nil) {
			return ErrAppCodeInvalid
		}
		if err != nil {
			return fmt.Errorf("reading the redeemed code: %w", err)
		}
		if sessionID != nil {
			ended, audit, err = undoSetupCodeSessionTx(ctx, tx, claims.UserID, id, *sessionID)
			return err
		}
		// Only keys still live are revoked and recorded: a retried undo
		// records no revocation it didn't make.
		devices, err := liveSetupDevices(ctx, tx, claims.UserID, *deviceID, personID, created)
		if err != nil {
			return err
		}
		// The key rows first, then every session they opened with one
		// ender in id order (lockSessionsInOrder's rule), so the undo can't
		// deadlock with another path that ends several sessions.
		revoked, err := revokeSetupDeviceRowsTx(ctx, tx, claims.UserID, devices)
		if err != nil {
			return err
		}
		if len(revoked) > 0 {
			gone, err := endDeviceKeySessions(ctx, tx, claims.UserID, revoked)
			if err != nil {
				return err
			}
			ended = append(ended, gone...)
		}
		var personRevoked bool
		if created && personID != nil {
			if err := tx.QueryRow(ctx, `UPDATE auth_person_keys SET revoked_at = NOW()
					WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL RETURNING true`,
				*personID, claims.UserID).Scan(&personRevoked); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("revoking person key: %w", err)
			}
		}
		// Replaced: the account's live person key is no longer the one the
		// device enrolled under, whoever replaced it, once or several times,
		// and whether the redeem made that key or the account held it. A key
		// enrolled after an earlier undo (a retried undo whose first answer
		// was lost) is the owner's fresh start, not a replacement.
		if personID != nil {
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM auth_person_keys
					WHERE user_id = $1 AND revoked_at IS NULL AND id <> $2 AND ($3::timestamptz IS NULL OR created_at <= $3))`,
				claims.UserID, *personID, undoneAt).Scan(&replaced); err != nil {
				return fmt.Errorf("checking the account's person key: %w", err)
			}
		}
		// clock_timestamp(), read after the account lock: a key that
		// replaced the person key while this undo waited for the lock
		// started its transaction after this one did, so now() would stamp
		// the undo before it and a retry would stop reporting it.
		if _, err := tx.Exec(ctx, `UPDATE auth_app_codes SET undone_at = COALESCE(undone_at, clock_timestamp())
			WHERE handle = $1`, id); err != nil {
			return fmt.Errorf("recording the undo: %w", err)
		}
		// What ended is the before side; whether the account's key had been
		// replaced is the after side. Key IDs only, never key material.
		if len(revoked) == 0 && !personRevoked {
			return nil
		}
		before := map[string]any{auditFieldRevokedDeviceKeys: revoked}
		if personRevoked {
			before[auditFieldRevokedPersonKey] = *personID
		}
		audit, err = auditmutation.RecordMutation(ctx, tx, auditmutation.ActionAppCodeSetupUndone, auditmutation.TargetUser,
			strconv.Itoa(claims.UserID), http.StatusOK,
			auditmutation.Changes(before, map[string]any{auditFieldPersonKeyReplaced: replaced}))
		return err
	})
	if err != nil {
		return false, nil, err
	}
	auditmutation.CommitMutation(ctx, audit)
	withdrawEndedSessions(ctx, a.withdrawer, claims.UserID, ended)
	return replaced, ended, nil
}

// undoSetupCodeSessionTx undoes a setup code traded for a session
// (SignInWithSetupCode), which enrolled no key: it ends that session, as
// signing it out from the session list would, with every session it let in
// (endSetupCodeSessionTx), marks the code undone, and records the undo only
// when it ended something.
func undoSetupCodeSessionTx(ctx context.Context, tx pgx.Tx, userID int, handle uuid.UUID, sessionID string) ([]string, *auditmutation.Entry, error) {
	ended, err := endSetupCodeSessionTx(ctx, tx, userID, sessionID)
	if err != nil {
		return nil, nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE auth_app_codes SET undone_at = COALESCE(undone_at, clock_timestamp())
		WHERE handle = $1`, handle); err != nil {
		return nil, nil, fmt.Errorf("recording the undo: %w", err)
	}
	if len(ended) == 0 {
		return nil, nil, nil
	}
	before := map[string]any{}
	var approved []string
	for _, id := range ended {
		if id == sessionID {
			before[auditFieldEndedLoginSession] = id
		} else {
			approved = append(approved, id)
		}
	}
	if len(approved) > 0 {
		before[auditFieldEndedApprovedSessions] = approved
	}
	audit, err := auditmutation.RecordMutation(ctx, tx, auditmutation.ActionAppCodeSetupUndone, auditmutation.TargetUser,
		strconv.Itoa(userID), http.StatusOK, auditmutation.Changes(before, nil))
	return ended, audit, err
}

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

// revokeSetupDeviceRowsTx revokes the device key rows an undo names, in id
// order, and answers the ones it revoked; a key gone since is skipped. tx
// holds the account row lock. Their sessions are ended afterwards with one
// endDeviceKeySessions call.
func revokeSetupDeviceRowsTx(ctx context.Context, tx pgx.Tx, userID int, devices []string) ([]string, error) {
	var revoked []string
	for _, device := range devices {
		if _, err := lockDeviceKey(ctx, tx, userID, device); errors.Is(err, ErrAppKeyNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE auth_device_keys SET revoked_at = COALESCE(revoked_at, NOW()) WHERE id = $1`, device); err != nil {
			return nil, fmt.Errorf("revoking device key: %w", err)
		}
		revoked = append(revoked, device)
	}
	return revoked, nil
}

// liveSetupDevices lists the still-live device keys an undo revokes: the
// device the redeem enrolled and, when the redeem made the person key, every
// device that key vouched for.
func liveSetupDevices(ctx context.Context, tx pgx.Tx, userID int, deviceID string, personID *string, created bool) ([]string, error) {
	var vouchedBy *string
	if created {
		vouchedBy = personID
	}
	rows, err := tx.Query(ctx, `SELECT id::text FROM auth_device_keys
		WHERE user_id = $1 AND revoked_at IS NULL AND (id = $2 OR ($3::uuid IS NOT NULL AND person_key_id = $3))
		ORDER BY id`, userID, deviceID, vouchedBy)
	if err != nil {
		return nil, fmt.Errorf("listing the setup's devices: %w", err)
	}
	devices, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("listing the setup's devices: %w", err)
	}
	return devices, nil
}
