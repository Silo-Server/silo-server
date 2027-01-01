package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// Two-step sign-in (docs/auth-api.md, "Two-step sign-in"). An account that
// set up an authenticator app needs a code from it, or a recovery code,
// after its Silo or directory (LDAP) password. Sign-ins that use no password
// (OIDC, a network identity, app keys, an approved device) are not asked.

// SecondFactorMethod is a way to answer the second step.
type SecondFactorMethod string

const (
	SecondFactorTOTP         SecondFactorMethod = "totp"
	SecondFactorRecoveryCode SecondFactorMethod = "recovery_code"
)

const (
	// SecondFactorChallengeLifetime is how long a sign-in waits for its
	// second step.
	SecondFactorChallengeLifetime = 5 * time.Minute
	// secondFactorChallengeAnswers is how many wrong answers end a challenge.
	secondFactorChallengeAnswers = 5
	// secondFactorOpenChallenges bounds the challenges an account has at
	// once from its known addresses, and again from all others; a newer one
	// replaces the oldest.
	secondFactorOpenChallenges = 5

	secondFactorPurposeSignIn = "sign_in"

	recoveryCodeCount  = 10
	recoveryCodeBytes  = 10
	recoveryCodeLength = 16
)

// secondFactorOrigin is where an answer comes from. Each has its own budgets,
// so whoever learned the password and uses up the attempts from elsewhere
// locks the account's people out neither where they usually sign in nor in a
// session they have, as SignInAttemptLimiter does for passwords.
type secondFactorOrigin string

const (
	// originSession is a session of the account.
	originSession secondFactorOrigin = "session"
	// originKnownAddress is a sign-in from an address where the account's
	// second step succeeded within secondFactorAddressTTL.
	originKnownAddress secondFactorOrigin = "known_address"
	originOther        secondFactorOrigin = "other"
)

const (
	secondFactorAddressTTL = 30 * 24 * time.Hour
	// secondFactorAddresses bounds the addresses kept for an account; the
	// ones used longest ago go first.
	secondFactorAddresses = 20
)

// secondFactorBudget bounds an account's wrong answers of one kind from one
// origin. Only a right answer of the same kind and origin clears it: neither
// a correct nor a changed password does, since whoever is guessing codes
// already has the password.
type secondFactorBudget struct {
	lane     string
	failures int
	window   time.Duration
}

var secondFactorBudgets = map[SecondFactorMethod]secondFactorBudget{
	SecondFactorTOTP:         {lane: "code", failures: 10, window: time.Hour},
	SecondFactorRecoveryCode: {lane: "recovery_code", failures: 5, window: time.Hour},
}

var (
	// ErrSecondFactorRequired: the password was right and the account needs
	// its second step. *SecondFactorRequiredError and
	// ErrSecondFactorUnsupported both match it.
	ErrSecondFactorRequired = errors.New("a second sign-in step is required")
	// ErrSecondFactorUnsupported is ErrSecondFactorRequired for a sign-in that
	// cannot ask for the step: a client that did not say it can, or the
	// Jellyfin and Audiobookshelf surfaces. It also matches
	// ErrLocalLoginDisabled, whose refusal every client already shows.
	ErrSecondFactorUnsupported error = secondFactorUnsupportedError{}
	// ErrSecondFactorUnavailable is ErrSecondFactorRequired for an account
	// that has nothing left to answer the step with. Only a client that said
	// it can ask for the step gets it.
	ErrSecondFactorUnavailable error = secondFactorUnavailableError{}
	// ErrSecondFactorChallengeInvalid: the challenge is unknown, used,
	// expired or answered wrongly too often, or the account changed since.
	// The person starts again with the password.
	ErrSecondFactorChallengeInvalid = errors.New("the sign-in challenge is no longer valid")
	// ErrSecondFactorCodeInvalid: the code is wrong or was already used.
	ErrSecondFactorCodeInvalid = errors.New("the code is not valid")
	// ErrSecondFactorEnrollmentOff: this server does not offer setting up an
	// authenticator app.
	ErrSecondFactorEnrollmentOff = errors.New("setting up two-step sign-in is not available")
	// ErrSecondFactorNotEnrolled: the account has no second factor to change.
	ErrSecondFactorNotEnrolled = errors.New("the account does not use two-step sign-in")
	// ErrSecondFactorEnrollmentGone: the enrollment is unknown, expired or
	// replaced, belongs to another session, or the account changed since.
	ErrSecondFactorEnrollmentGone = errors.New("the authenticator setup is no longer valid")
)

type secondFactorUnsupportedError struct{}

func (secondFactorUnsupportedError) Error() string {
	return "this account uses two-step sign-in, which this app does not support"
}

func (secondFactorUnsupportedError) Is(target error) bool {
	return target == ErrSecondFactorRequired || target == ErrLocalLoginDisabled
}

type secondFactorUnavailableError struct{}

func (secondFactorUnavailableError) Error() string {
	return "this account uses two-step sign-in, and nothing is left to complete it with"
}

func (secondFactorUnavailableError) Is(target error) bool { return target == ErrSecondFactorRequired }

// SecondFactorRequiredError is a password sign-in that waits for its second
// step, answered with SecondFactors.CompleteSignIn. An account operation
// that needs the step returns it with Methods alone.
type SecondFactorRequiredError struct {
	Challenge string
	Methods   []SecondFactorMethod
	ExpiresAt time.Time
}

func (*SecondFactorRequiredError) Error() string        { return ErrSecondFactorRequired.Error() }
func (*SecondFactorRequiredError) Is(target error) bool { return target == ErrSecondFactorRequired }

// SecondFactorThrottledError refuses an answer unchecked: the account has
// used its budget of wrong answers of this kind.
type SecondFactorThrottledError struct{ RetryAfter time.Duration }

func (*SecondFactorThrottledError) Error() string { return "too many wrong codes for this account" }

// SecondFactorAnswer is what a person gives as the second step.
type SecondFactorAnswer struct {
	Method SecondFactorMethod
	Code   string
}

// normalize drops the spaces and dashes codes are shown with, and reports
// whether the answer has the shape of its method. One that does not is
// refused without costing an attempt.
func (a SecondFactorAnswer) normalize() (SecondFactorAnswer, bool) {
	a.Code = strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(a.Code))
	switch a.Method {
	case SecondFactorTOTP:
		return a, len(a.Code) == totpDigits && strings.Trim(a.Code, "0123456789") == ""
	case SecondFactorRecoveryCode:
		return a, len(a.Code) == recoveryCodeLength && strings.Trim(a.Code, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") == ""
	}
	return a, false
}

// SecondFactors owns the second step: the accounts' factors, the sign-ins
// that wait for one, and the changes a person makes to their own.
type SecondFactors struct {
	service *Service
	cipher  *secret.Cipher
	now     func() time.Time
	// enrollment lets accounts set up an authenticator app. Accounts that are
	// already enrolled keep needing their second step, and can manage it,
	// whichever way this is set.
	enrollment bool
}

// NewSecondFactors returns the second-step half of service, sealing secrets
// with cipher.
func NewSecondFactors(service *Service, cipher *secret.Cipher) *SecondFactors {
	return &SecondFactors{service: service, cipher: cipher, now: time.Now, enrollment: true}
}

// EnrollmentEnabled reports whether an account can set up an authenticator
// app.
func (f *SecondFactors) EnrollmentEnabled() bool { return f.enrollment }

// SetSecondFactors lets password sign-ins wait for their second step.
// Without it an account that needs one is refused.
func (s *Service) SetSecondFactors(f *SecondFactors) { s.secondFactors = f }

// secondFactorState is an account's stored second-step state.
type secondFactorState struct {
	enrolled   bool
	generation int64
	// totp: there is an authenticator app. readState also checks that its
	// secret can be read.
	totp       bool
	totpID     uuid.UUID
	totpSecret string
	recovery   int
}

func (s secondFactorState) methods() []SecondFactorMethod {
	methods := []SecondFactorMethod{}
	if s.totp {
		methods = append(methods, SecondFactorTOTP)
	}
	if s.recovery > 0 {
		methods = append(methods, SecondFactorRecoveryCode)
	}
	return methods
}

func readSecondFactorState(ctx context.Context, db rowQuerier, userID int) (secondFactorState, error) {
	var state secondFactorState
	err := db.QueryRow(ctx, `SELECT a.enrolled, a.generation, f.id IS NOT NULL,
			COALESCE(f.id, '00000000-0000-0000-0000-000000000000'), COALESCE(f.totp_secret, ''),
			(SELECT count(*) FROM auth_recovery_codes r WHERE r.user_id = a.user_id AND r.used_at IS NULL)
		FROM auth_second_factor_accounts a
		LEFT JOIN auth_second_factors f ON f.user_id = a.user_id AND f.kind = 'totp' AND f.confirmed_at IS NOT NULL
		WHERE a.user_id = $1`, userID).
		Scan(&state.enrolled, &state.generation, &state.totp, &state.totpID, &state.totpSecret, &state.recovery)
	if errors.Is(err, pgx.ErrNoRows) {
		return secondFactorState{}, nil
	}
	if err != nil {
		return secondFactorState{}, fmt.Errorf("reading the account's second factors: %w", err)
	}
	return state, nil
}

// readState is readSecondFactorState without an authenticator app whose
// secret this server cannot read, after its encryption key was replaced: no
// code could match, so the app is not offered.
func (f *SecondFactors) readState(ctx context.Context, db rowQuerier, userID int) (secondFactorState, error) {
	state, err := readSecondFactorState(ctx, db, userID)
	if err != nil || !state.totp {
		return state, err
	}
	if _, err := f.cipher.Decrypt(state.totpSecret, totpSecretAAD(state.totpID)); err != nil {
		slog.ErrorContext(ctx, "an authenticator secret cannot be read; the account needs a recovery code or a reset of its two-step sign-in",
			"component", "auth", "user_id", userID, "error", err)
		state.totp = false
	}
	return state, nil
}

// passwordSignIn is a password sign-in that passed every other check.
type passwordSignIn struct {
	evidence SignInEvidence
	// identityID is the directory identity the password was checked for; 0
	// for a Silo password.
	identityID int64
	// canAnswer: the client said it can ask for the second step.
	canAnswer bool
	// app: the sign-in is an app's, on the server's own page.
	app *appSignInTarget
}

// challengePurpose keeps the challenges of the server's own app sign-in page
// apart from those of login.
func challengePurpose(app *appSignInTarget) string {
	if app != nil {
		return secondFactorPurposeAppSignIn
	}
	return secondFactorPurposeSignIn
}

// gatePasswordSignIn is the one decision between opening a session on a
// password and asking for the second step. db holds the account's row lock,
// which every factor change takes too. It returns the proof to open the
// session with, or a challenge: the caller then opens nothing, commits, and
// returns the challenge as its error.
func (s *Service) gatePasswordSignIn(ctx context.Context, db OAuthSessionDB, user *models.User, in passwordSignIn) (SignInProof, *SecondFactorRequiredError, error) {
	state, err := readSecondFactorState(ctx, db, user.ID)
	if err != nil {
		return SignInProof{}, nil, err
	}
	if !state.enrolled {
		return proofOf(in.evidence), nil, nil
	}
	if !in.canAnswer || s.secondFactors == nil {
		return SignInProof{}, nil, ErrSecondFactorUnsupported
	}
	if state, err = s.secondFactors.readState(ctx, db, user.ID); err != nil {
		return SignInProof{}, nil, err
	}
	methods := state.methods()
	if len(methods) == 0 {
		return SignInProof{}, nil, ErrSecondFactorUnavailable
	}
	token, tokenHash, err := NewLinkToken()
	if err != nil {
		return SignInProof{}, nil, err
	}
	origin, err := signInOrigin(ctx, db, user.ID)
	if err != nil {
		return SignInProof{}, nil, err
	}
	known := origin == originKnownAddress
	// The account keeps its newest open challenges, so sign-ins that never
	// finish leave a bounded number of rows. Those from its known addresses
	// count apart: sign-ins from elsewhere cannot push them out.
	if _, err := db.Exec(ctx, `DELETE FROM auth_sign_in_challenges WHERE user_id = $1 AND (expires_at <= clock_timestamp()
		OR (known_address = $3 AND id NOT IN (SELECT id FROM auth_sign_in_challenges WHERE user_id = $1 AND known_address = $3
			ORDER BY created_at DESC, id LIMIT $2)))`,
		user.ID, secondFactorOpenChallenges-1, known); err != nil {
		return SignInProof{}, nil, fmt.Errorf("clearing old sign-in challenges: %w", err)
	}
	required := &SecondFactorRequiredError{Challenge: token, Methods: methods}
	if err := db.QueryRow(ctx, `INSERT INTO auth_sign_in_challenges
			(id, token_hash, user_id, purpose, evidence, password_mark, identity_id, generation, known_address, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, clock_timestamp() + make_interval(secs => $10)) RETURNING expires_at`,
		uuid.New(), tokenHash, user.ID, challengePurpose(in.app), string(in.evidence), passwordMark(user), identityRef(in.identityID),
		state.generation, known, SecondFactorChallengeLifetime.Seconds()).Scan(&required.ExpiresAt); err != nil {
		return SignInProof{}, nil, fmt.Errorf("issuing the sign-in challenge: %w", err)
	}
	return SignInProof{}, required, nil
}

// passwordMark identifies the account's stored password without holding it:
// it changes whenever the password does.
func passwordMark(user *models.User) []byte {
	sum := sha256.Sum256([]byte("silo password mark v1\x00" + strconv.Itoa(user.ID) + "\x00" + user.PasswordHash))
	return sum[:]
}

// SecondFactorSignIn completes a password sign-in that waits for its second
// step.
type SecondFactorSignIn struct {
	Challenge  string
	Answer     SecondFactorAnswer
	DeviceName string
	IP         string
}

type signInChallenge struct {
	id         uuid.UUID
	userID     int
	evidence   SignInEvidence
	mark       []byte
	identityID int64
	generation int64
}

// CompleteSignIn answers a sign-in challenge and opens the login session.
// Everything the password sign-in checked is checked again under the account
// lock before the answer is judged, so a disabled account, a changed
// password, a removed or refused directory identity, or changed factors end
// the challenge whatever the answer. The challenge is spent in the
// transaction that opens the session. A wrong answer is counted against the
// challenge and the account, and that count is committed.
func (f *SecondFactors) CompleteSignIn(ctx context.Context, in SecondFactorSignIn) (*TokenPair, *models.User, error) {
	return f.completeSignIn(ctx, in, nil)
}

// completeSignIn is CompleteSignIn, or with app the end of a sign-in on the
// server's own page.
func (f *SecondFactors) completeSignIn(ctx context.Context, in SecondFactorSignIn, app *appSignInTarget) (*TokenPair, *models.User, error) {
	answer, ok := in.Answer.normalize()
	if !ok {
		return nil, nil, ErrSecondFactorCodeInvalid
	}
	tokenHash := HashLinkToken(in.Challenge)
	pool := f.service.sessions.pool
	seen, err := readSignInChallenge(ctx, pool, tokenHash, challengePurpose(app), false)
	if err != nil {
		return nil, nil, err
	}
	var (
		pair    *TokenPair
		user    *models.User
		audit   *auditmutation.Entry
		refusal error
	)
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var err error
		user, err = lockEnabledUser(ctx, tx, seen.userID)
		if IsNotFound(err) {
			return ErrSecondFactorChallengeInvalid
		}
		if err != nil {
			return err
		}
		if err := f.recheckPasswordSignIn(ctx, tx, user, seen); err != nil {
			return err
		}
		// Identities, then challenges: removing an identity deletes its
		// challenges in that order.
		challenge, err := readSignInChallenge(ctx, tx, tokenHash, challengePurpose(app), true)
		if err != nil {
			return err
		}
		origin, err := signInOrigin(ctx, tx, user.ID)
		if err != nil {
			return err
		}
		accepted, entry, err := f.judge(ctx, tx, user.ID, answer, origin)
		if err != nil {
			return err
		}
		if !accepted {
			refusal = ErrSecondFactorCodeInvalid
			return countWrongAnswer(ctx, tx, challenge.id)
		}
		audit = entry
		if _, err := tx.Exec(ctx, `DELETE FROM auth_sign_in_challenges WHERE id = $1`, challenge.id); err != nil {
			return fmt.Errorf("spending the sign-in challenge: %w", err)
		}
		pair, err = f.service.finishPasswordSignIn(ctx, tx, app, user,
			SignInProof{Evidence: challenge.evidence.withSecondFactor(), SecondFactorAt: time.Now()},
			models.AuthSession{DeviceName: in.DeviceName, IPAddress: in.IP, IdentityID: identityRef(challenge.identityID), OpenedVia: evidenceOrigins[challenge.evidence]})
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	if refusal != nil {
		return nil, nil, refusal
	}
	auditmutation.CommitMutation(ctx, audit)
	f.service.trustSignInSource(ctx, user)
	return pair, user, nil
}

// readSignInChallenge reads an open challenge, locking it with lock.
func readSignInChallenge(ctx context.Context, db rowQuerier, tokenHash, purpose string, lock bool) (signInChallenge, error) {
	query := `SELECT id, user_id, evidence, password_mark, COALESCE(identity_id, 0), generation FROM auth_sign_in_challenges
		WHERE token_hash = $1 AND purpose = $2 AND expires_at > clock_timestamp() AND wrong_answers < $3`
	if lock {
		query += ` FOR UPDATE`
	}
	var c signInChallenge
	err := db.QueryRow(ctx, query, tokenHash, purpose, secondFactorChallengeAnswers).
		Scan(&c.id, &c.userID, &c.evidence, &c.mark, &c.identityID, &c.generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrSecondFactorChallengeInvalid
	}
	if err != nil {
		return c, fmt.Errorf("reading the sign-in challenge: %w", err)
	}
	return c, nil
}

// recheckPasswordSignIn repeats, for the locked account, what let the
// password sign-in through.
func (f *SecondFactors) recheckPasswordSignIn(ctx context.Context, tx pgx.Tx, user *models.User, c signInChallenge) error {
	state, err := readSecondFactorState(ctx, tx, user.ID)
	if err != nil {
		return err
	}
	if !state.enrolled || state.generation != c.generation || string(c.mark) != string(passwordMark(user)) {
		return ErrSecondFactorChallengeInvalid
	}
	if c.evidence == EvidenceDirectoryPassword {
		_, err := lockOAuthIdentity(ctx, tx, user.ID, c.identityID)
		return err
	}
	if !user.LocalPasswordLoginEnabled {
		return ErrSecondFactorChallengeInvalid
	}
	return recheckLocalPassword(ctx, tx, user)
}

func countWrongAnswer(ctx context.Context, tx pgx.Tx, challengeID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `UPDATE auth_sign_in_challenges SET wrong_answers = wrong_answers + 1 WHERE id = $1`, challengeID); err != nil {
		return fmt.Errorf("counting a wrong second-step answer: %w", err)
	}
	return nil
}

// judge checks a normalized answer against the locked account's factors and
// uses it up when it is right. A wrong answer is counted against the
// account; the caller commits that. An account out of attempts gets
// *SecondFactorThrottledError and no check. The entry is the audit record of
// a used recovery code, for the caller to publish after its commit.
func (f *SecondFactors) judge(ctx context.Context, tx pgx.Tx, userID int, answer SecondFactorAnswer, origin secondFactorOrigin) (bool, *auditmutation.Entry, error) {
	budget := secondFactorBudgets[answer.Method]
	if err := budget.check(ctx, tx, userID, origin); err != nil {
		return false, nil, err
	}
	var (
		accepted bool
		audit    *auditmutation.Entry
		err      error
	)
	if answer.Method == SecondFactorTOTP {
		accepted, err = f.useTOTP(ctx, tx, userID, answer.Code)
	} else {
		accepted, audit, err = useRecoveryCode(ctx, tx, userID, answer.Code)
	}
	if err != nil {
		return false, nil, err
	}
	if !accepted {
		return false, nil, budget.charge(ctx, tx, userID, origin)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM auth_second_factor_attempts WHERE user_id = $1 AND lane = $2 AND origin = $3`,
		userID, budget.lane, string(origin)); err != nil {
		return false, nil, fmt.Errorf("clearing second-step attempts: %w", err)
	}
	return true, audit, rememberSecondFactorAddress(ctx, tx, userID)
}

// secondFactorAddress is the request's address as an account's known addresses
// hold it: grouped as the sign-in budgets group it, or "" for one that
// strangers can share or that names nobody, which is never known.
func secondFactorAddress(ctx context.Context) string {
	return clientip.SourceKey(signInSource(ctx))
}

// signInOrigin is the origin of a sign-in from the request's address.
func signInOrigin(ctx context.Context, db rowQuerier, userID int) (secondFactorOrigin, error) {
	var known bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM auth_second_factor_addresses
		WHERE user_id = $1 AND address = $2 AND last_used_at > clock_timestamp() - make_interval(secs => $3))`,
		userID, secondFactorAddress(ctx), secondFactorAddressTTL.Seconds()).Scan(&known); err != nil {
		return "", fmt.Errorf("reading the account's known addresses: %w", err)
	}
	if known {
		return originKnownAddress, nil
	}
	return originOther, nil
}

// rememberSecondFactorAddress makes the request's address known for the
// account, after its second step succeeded there.
func rememberSecondFactorAddress(ctx context.Context, tx pgx.Tx, userID int) error {
	address := secondFactorAddress(ctx)
	if address == "" {
		return nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO auth_second_factor_addresses (user_id, address, last_used_at)
		VALUES ($1, $2, clock_timestamp()) ON CONFLICT (user_id, address) DO UPDATE SET last_used_at = excluded.last_used_at`,
		userID, address); err != nil {
		return fmt.Errorf("remembering the address: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM auth_second_factor_addresses WHERE user_id = $1
		AND (last_used_at <= clock_timestamp() - make_interval(secs => $2)
			OR address NOT IN (SELECT address FROM auth_second_factor_addresses WHERE user_id = $1 ORDER BY last_used_at DESC, address LIMIT $3))`,
		userID, secondFactorAddressTTL.Seconds(), secondFactorAddresses); err != nil {
		return fmt.Errorf("forgetting old addresses: %w", err)
	}
	return nil
}

// DeleteExpiredSecondFactorAddresses forgets the addresses where no second
// step succeeded within secondFactorAddressTTL; a sign-in clears only its own
// account's. It never waits: it skips a row a sign-in holds.
func (r *SessionRepository) DeleteExpiredSecondFactorAddresses(ctx context.Context) (int, error) {
	tag, err := r.pool.Exec(ctx, `DELETE FROM auth_second_factor_addresses WHERE (user_id, address) IN (
		SELECT user_id, address FROM auth_second_factor_addresses
		WHERE last_used_at <= clock_timestamp() - make_interval(secs => $1) FOR UPDATE SKIP LOCKED)`,
		secondFactorAddressTTL.Seconds())
	if err != nil {
		return 0, fmt.Errorf("deleting expired second-step addresses: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

func (b secondFactorBudget) check(ctx context.Context, tx pgx.Tx, userID int, origin secondFactorOrigin) error {
	var left float64
	err := tx.QueryRow(ctx, `SELECT extract(epoch FROM window_started_at + make_interval(secs => $3) - clock_timestamp())::float8
		FROM auth_second_factor_attempts WHERE user_id = $1 AND lane = $2 AND failures >= $4 AND origin = $5`,
		userID, b.lane, b.window.Seconds(), b.failures, string(origin)).Scan(&left)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading second-step attempts: %w", err)
	}
	if left <= 0 {
		return nil
	}
	return &SecondFactorThrottledError{RetryAfter: time.Duration(left * float64(time.Second))}
}

func (b secondFactorBudget) charge(ctx context.Context, tx pgx.Tx, userID int, origin secondFactorOrigin) error {
	if _, err := tx.Exec(ctx, `INSERT INTO auth_second_factor_attempts AS a (user_id, lane, origin, window_started_at, failures)
		VALUES ($1, $2, $4, clock_timestamp(), 1)
		ON CONFLICT (user_id, lane, origin) DO UPDATE SET
			failures = CASE WHEN a.window_started_at + make_interval(secs => $3) <= clock_timestamp() THEN 1 ELSE a.failures + 1 END,
			window_started_at = CASE WHEN a.window_started_at + make_interval(secs => $3) <= clock_timestamp()
				THEN clock_timestamp() ELSE a.window_started_at END`,
		userID, b.lane, b.window.Seconds(), string(origin)); err != nil {
		return fmt.Errorf("counting a wrong second-step answer: %w", err)
	}
	return nil
}

// totpSecretAAD binds a stored secret to its factor's row.
func totpSecretAAD(factorID uuid.UUID) string {
	return secret.RowAAD("auth_second_factors", "totp_secret", factorID.String())
}

func (f *SecondFactors) useTOTP(ctx context.Context, tx pgx.Tx, userID int, code string) (bool, error) {
	state, err := f.readState(ctx, tx, userID)
	if err != nil || !state.totp {
		return false, err
	}
	var lastStep int64
	if err := tx.QueryRow(ctx, `SELECT totp_last_step FROM auth_second_factors WHERE id = $1`, state.totpID).Scan(&lastStep); err != nil {
		return false, fmt.Errorf("reading the authenticator: %w", err)
	}
	step, ok, err := f.matchSealedTOTP(state.totpID, state.totpSecret, code, lastStep)
	if err != nil || !ok {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE auth_second_factors SET totp_last_step = $2, last_used_at = clock_timestamp() WHERE id = $1`, state.totpID, step); err != nil {
		return false, fmt.Errorf("recording the authenticator's use: %w", err)
	}
	return true, nil
}

func (f *SecondFactors) matchSealedTOTP(id uuid.UUID, sealed, code string, lastStep int64) (int64, bool, error) {
	plain, err := f.cipher.Decrypt(sealed, totpSecretAAD(id))
	if err != nil {
		return 0, false, fmt.Errorf("opening the authenticator secret: %w", err)
	}
	return matchTOTP(plain, code, f.now(), lastStep)
}

func useRecoveryCode(ctx context.Context, tx pgx.Tx, userID int, code string) (bool, *auditmutation.Entry, error) {
	tag, err := tx.Exec(ctx, `UPDATE auth_recovery_codes SET used_at = clock_timestamp()
		WHERE user_id = $1 AND code_hash = $2 AND used_at IS NULL`, userID, recoveryCodeHash(code))
	if err != nil {
		return false, nil, fmt.Errorf("using a recovery code: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return false, nil, nil
	}
	audit, err := auditmutation.RecordMutation(ctx, tx, auditmutation.ActionRecoveryCodeUsed, auditmutation.TargetUser,
		strconv.Itoa(userID), http.StatusOK, auditmutation.SecretChanged(auditFieldRecoveryCodes))
	return err == nil, audit, err
}

// recoveryCodeHash is a plain hash: a code is 80 random bits, which cannot
// be guessed from it. It leaves the account out, whose rows are the only ones
// looked up, so the codes still work for an account a restore set brings back
// under a new id.
func recoveryCodeHash(code string) []byte {
	sum := sha256.Sum256([]byte("silo recovery code v1\x00" + code))
	return sum[:]
}

// replaceRecoveryCodes gives the account a new set of recovery codes and
// returns them as shown to the person, in groups of four.
func replaceRecoveryCodes(ctx context.Context, tx pgx.Tx, userID int) ([]string, error) {
	if _, err := tx.Exec(ctx, `DELETE FROM auth_recovery_codes WHERE user_id = $1`, userID); err != nil {
		return nil, fmt.Errorf("removing the old recovery codes: %w", err)
	}
	shown := make([]string, recoveryCodeCount)
	ids := make([]uuid.UUID, recoveryCodeCount)
	hashes := make([][]byte, recoveryCodeCount)
	for i := range shown {
		raw := make([]byte, recoveryCodeBytes)
		_, _ = rand.Read(raw) // never fails (crypto/rand)
		code := base32.StdEncoding.EncodeToString(raw)
		shown[i] = code[:4] + "-" + code[4:8] + "-" + code[8:12] + "-" + code[12:]
		ids[i], hashes[i] = uuid.New(), recoveryCodeHash(code)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO auth_recovery_codes (id, user_id, code_hash)
		SELECT id, $1, hash FROM unnest($2::uuid[], $3::bytea[]) AS c(id, hash)`, userID, ids, hashes); err != nil {
		return nil, fmt.Errorf("storing recovery codes: %w", err)
	}
	return shown, nil
}
