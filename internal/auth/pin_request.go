package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

var (
	// ErrPINRequestNotFound is every request that cannot be used: unknown,
	// replaced, ended, started by a session that is no longer live, or for a
	// PIN that has since changed. Callers must not tell these apart.
	ErrPINRequestNotFound = errors.New("PIN request not found")
	// ErrPINRequestNoProfile is a start for a profile the account does not
	// have, or one without a PIN.
	ErrPINRequestNoProfile = errors.New("profile not found or has no PIN")
)

// The states of a PIN request. Expired is never stored.
const (
	PINRequestStatusPending  = "pending"
	PINRequestStatusApproved = "approved"
	PINRequestStatusFailed   = "failed"
	PINRequestStatusCanceled = "canceled"
	PINRequestStatusExpired  = "expired"
)

const (
	pinRequestTTL          = 5 * time.Minute
	pinRequestPollInterval = 2 * time.Second
	pinRequestCodeBytes    = 32
	pinRequestMaxAttempts  = 5
	// pinRequestCheckGrace is how long after the last check began a request
	// with no checks left still counts as being checked. A hashing turn is
	// waited for at most two seconds, so a request pending past it has a check
	// that never finished: the hashing queue was busy (503), the connection
	// dropped or the server stopped. It reads as failed.
	pinRequestCheckGrace = 30 * time.Second
	// pinRequestRetention keeps an expired request long enough for its
	// device to read that it expired.
	pinRequestRetention = time.Hour
)

// ProfilePINChecker is the check verifyProfilePIN runs
// (handlers.ProfileHandler.CheckPIN), so both ways of entering a PIN share
// one attempt count, lock and hashing queue. admit runs after the attempt is
// counted and before the PIN is hashed; its error ends the check.
// clearAttempts resets the profile's count, which the caller does once the PIN is accepted.
type ProfilePINChecker interface {
	CheckPIN(ctx context.Context, userID int, profile *userstore.Profile, pin string, admit func(context.Context) error) (valid bool, clearAttempts func(context.Context), err error)
}

// PINRequestService lets a phone enter a profile's PIN for a device waiting
// at that profile's PIN prompt. See docs/architecture/phone-pin-entry.md.
type PINRequestService struct {
	pool   *pgxpool.Pool
	stores userstore.UserStoreProvider
	tokens *access.ProfileTokenService
	pins   ProfilePINChecker
}

// NewPINRequestService returns the service, or nil when a dependency is
// missing.
func NewPINRequestService(pool *pgxpool.Pool, stores userstore.UserStoreProvider, tokens *access.ProfileTokenService, pins ProfilePINChecker) *PINRequestService {
	if pool == nil || stores == nil || tokens == nil || pins == nil {
		return nil
	}
	return &PINRequestService{pool: pool, stores: stores, tokens: tokens, pins: pins}
}

// PINRequestStartInput opens a request for the login session SessionID.
type PINRequestStartInput struct {
	UserID         int
	SessionID      string
	ProfileID      string
	DeviceName     string
	DevicePlatform string
	UserAgent      string
	BaseURL        string
}

// PINRequestStart is an opened request. Code is a secret returned only here,
// also inside VerificationURI.
type PINRequestStart struct {
	ID              string
	Code            string
	VerificationURI string
	ExpiresAt       time.Time
	ExpiresIn       int
	PollAfter       int
}

// PINRequestPoll is a request as the device that started it polls it.
// ProfileToken is set only while the request is approved.
type PINRequestPoll struct {
	Status                string
	ExpiresAt             time.Time
	PollAfter             int
	ProfileToken          string
	ProfileTokenExpiresAt time.Time
}

// PINRequestSummary is a request as the person entering the PIN sees it.
type PINRequestSummary struct {
	Status         string
	ProfileName    string
	DeviceName     string
	DevicePlatform string
	ExpiresAt      time.Time
}

// PINRequestVerification is the outcome of one PIN check. It never carries a
// token: only the waiting device collects one.
type PINRequestVerification struct {
	Valid  bool
	Status string
}

type pinRequestRecord struct {
	ID             string
	SessionID      string
	UserID         int
	ProfileID      string
	CodeHash       string
	DeviceName     string
	DevicePlatform string
	Status         string
	PINRevision    int64
	ExpiresAt      time.Time
	// Expired and Spent are judged on the database clock. Spent is a request
	// whose last check never finished (pinRequestCheckGrace).
	Expired bool
	Spent   bool
}

// status is the state callers see.
func (r *pinRequestRecord) status() string {
	switch {
	case r.Status != PINRequestStatusPending && r.Status != PINRequestStatusApproved:
		return r.Status
	case r.Expired:
		return PINRequestStatusExpired
	case r.Spent:
		return PINRequestStatusFailed
	}
	return r.Status
}

// pinRequestSpent is Spent for the profile_pin_requests row r. Reading and
// settling share it, so a request that has read as failed is never approved.
var pinRequestSpent = fmt.Sprintf(`(r.status = 'pending' AND r.attempts >= %d
	AND r.updated_at < clock_timestamp() - make_interval(secs => %g))`, pinRequestMaxAttempts, pinRequestCheckGrace.Seconds())

// find reads the request matching where, whose account is enabled and whose
// starting session is live.
func (s *PINRequestService) find(ctx context.Context, db rowQuerier, where string, args ...any) (*pinRequestRecord, error) {
	var r pinRequestRecord
	err := db.QueryRow(ctx, `
		SELECT r.id::text, r.auth_session_id, r.user_id, r.profile_id, r.code_hash, r.device_name, r.device_platform,
			r.status, r.pin_revision, r.expires_at, r.expires_at <= clock_timestamp(),
			`+pinRequestSpent+`
		FROM profile_pin_requests r
		JOIN auth_sessions s ON s.id = r.auth_session_id AND s.revoked_at IS NULL AND s.expires_at > clock_timestamp()
		JOIN users u ON u.id = r.user_id AND u.enabled
		WHERE `+where, args...).Scan(&r.ID, &r.SessionID, &r.UserID, &r.ProfileID, &r.CodeHash, &r.DeviceName, &r.DevicePlatform,
		&r.Status, &r.PINRevision, &r.ExpiresAt, &r.Expired, &r.Spent)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrPINRequestNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading PIN request: %w", err)
	}
	return &r, nil
}

func (s *PINRequestService) findByCode(ctx context.Context, code string) (*pinRequestRecord, error) {
	return s.find(ctx, s.pool, `r.code_hash = $1`, hashDeviceLoginSecret(code))
}

// isPINRequestID reports whether id has the form Start issues. The other forms
// uuid accepts (a URN, braces, no dashes) are no request's id, and Postgres
// refuses some of them with an error.
func isPINRequestID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

func (s *PINRequestService) findForAccount(ctx context.Context, userID int, id string) (*pinRequestRecord, error) {
	if !isPINRequestID(id) {
		return nil, ErrPINRequestNotFound
	}
	return s.find(ctx, s.pool, `r.id = $1::uuid AND r.user_id = $2`, id, userID)
}

func (s *PINRequestService) findForSession(ctx context.Context, db rowQuerier, userID int, sessionID, id string) (*pinRequestRecord, error) {
	if !isPINRequestID(id) {
		return nil, ErrPINRequestNotFound
	}
	return s.find(ctx, db, `r.id = $1::uuid AND r.user_id = $2 AND r.auth_session_id = $3`, id, userID, sessionID)
}

// profile loads a profile of the account; nil when it has none by that id.
func (s *PINRequestService) profile(ctx context.Context, store userstore.UserStore, profileID string) (*userstore.Profile, error) {
	profile, err := store.GetProfile(ctx, profileID)
	if err != nil {
		return nil, fmt.Errorf("loading the profile of a PIN request: %w", err)
	}
	return profile, nil
}

// currentProfile loads the request's profile while its PIN is still the one
// the request was started for.
func (s *PINRequestService) currentProfile(ctx context.Context, store userstore.UserStore, r *pinRequestRecord) (*userstore.Profile, error) {
	profile, err := s.profile(ctx, store, r.ProfileID)
	if err != nil {
		return nil, err
	}
	if profile == nil || profile.PINHash == "" || profile.PINRevision != r.PINRevision {
		return nil, ErrPINRequestNotFound
	}
	return profile, nil
}

func (s *PINRequestService) store(ctx context.Context, userID int) (userstore.UserStore, error) {
	store, err := s.stores.ForUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("opening the user store of a PIN request: %w", err)
	}
	return store, nil
}

// inLiveSession runs fn in a transaction that holds the account and then the
// login session, the order revocation takes them in, so neither can be
// disabled, revoked or deleted before fn's work commits. An account or
// session that is no longer live is ErrPINRequestNotFound. store reads
// profiles inside the transaction when they live in the same database;
// SQLite profiles are read beside it.
func (s *PINRequestService) inLiveSession(ctx context.Context, userID int, sessionID string,
	fn func(tx pgx.Tx, user *models.User, store userstore.UserStore) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		user, err := lockUser(ctx, tx, userID)
		if errors.Is(err, ErrNotFound) || (err == nil && !user.Enabled) {
			return ErrPINRequestNotFound
		}
		if err != nil {
			return fmt.Errorf("locking the account of a PIN request: %w", err)
		}
		var id string
		err = tx.QueryRow(ctx, `SELECT id FROM auth_sessions
			WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL AND expires_at > clock_timestamp()
			FOR SHARE`, sessionID, userID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPINRequestNotFound
		}
		if err != nil {
			return fmt.Errorf("locking the session of a PIN request: %w", err)
		}
		if binder, ok := s.stores.(userstore.SessionBinder); ok {
			if store, ok := binder.BindSession(s.pool, tx.Conn(), userID); ok {
				return fn(tx, user, store)
			}
		}
		store, err := s.store(ctx, userID)
		if err != nil {
			return err
		}
		return fn(tx, user, store)
	})
}

// Start opens a request for a PIN-locked profile and replaces the session's
// previous one, whose code and id are unknown from then on.
func (s *PINRequestService) Start(ctx context.Context, in PINRequestStartInput) (*PINRequestStart, error) {
	if strings.ContainsRune(in.ProfileID, 0) {
		// Postgres text cannot hold NUL, so no profile has this id.
		return nil, ErrPINRequestNoProfile
	}
	code, err := randomToken(pinRequestCodeBytes)
	if err != nil {
		return nil, fmt.Errorf("generating a PIN request code: %w", err)
	}
	out := &PINRequestStart{
		ID:              uuid.NewString(),
		Code:            code,
		VerificationURI: strings.TrimRight(strings.TrimSpace(in.BaseURL), "/") + "/unlock#" + code,
		ExpiresIn:       int(pinRequestTTL.Seconds()),
		PollAfter:       int(pinRequestPollInterval.Seconds()),
	}
	err = s.inLiveSession(ctx, in.UserID, in.SessionID, func(tx pgx.Tx, _ *models.User, store userstore.UserStore) error {
		profile, err := s.profile(ctx, store, in.ProfileID)
		if err != nil {
			return err
		}
		if profile == nil || profile.PINHash == "" {
			return ErrPINRequestNoProfile
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO profile_pin_requests (auth_session_id, id, user_id, profile_id, code_hash,
				device_name, device_platform, pin_revision, expires_at)
			VALUES ($1, $2::uuid, $3, $4, $5, $6, $7, $8, clock_timestamp() + make_interval(secs => $9))
			ON CONFLICT (auth_session_id) DO UPDATE SET
				id = EXCLUDED.id, user_id = EXCLUDED.user_id, profile_id = EXCLUDED.profile_id,
				code_hash = EXCLUDED.code_hash, device_name = EXCLUDED.device_name,
				device_platform = EXCLUDED.device_platform, pin_revision = EXCLUDED.pin_revision,
				expires_at = EXCLUDED.expires_at, status = 'pending', attempts = 0, wrong_checks = 0,
				created_at = now(), updated_at = now()
			RETURNING expires_at`,
			in.SessionID, out.ID, in.UserID, in.ProfileID, hashDeviceLoginSecret(code),
			fallbackDeviceName(in.DeviceName, in.UserAgent), trimDeviceField(in.DevicePlatform, maxDevicePlatformLen),
			profile.PINRevision, pinRequestTTL.Seconds(),
		).Scan(&out.ExpiresAt); err != nil {
			return fmt.Errorf("storing PIN request: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Poll answers the session that started the request. While it is approved
// each poll mints a token for that session, so a lost answer can be read
// again until the request expires. Nothing token-like is stored.
func (s *PINRequestService) Poll(ctx context.Context, userID int, sessionID, id string) (*PINRequestPoll, error) {
	r, err := s.findForSession(ctx, s.pool, userID, sessionID, id)
	if err != nil {
		return nil, err
	}
	out := &PINRequestPoll{Status: r.status(), ExpiresAt: r.ExpiresAt, PollAfter: int(pinRequestPollInterval.Seconds())}
	if out.Status == PINRequestStatusPending {
		store, err := s.store(ctx, userID)
		if err != nil {
			return nil, err
		}
		if _, err := s.currentProfile(ctx, store, r); errors.Is(err, ErrPINRequestNotFound) {
			// No PIN can approve it any more, so the device can start another.
			out.Status = PINRequestStatusFailed
		} else if err != nil {
			return nil, err
		}
	}
	if out.Status != PINRequestStatusApproved {
		return out, nil
	}
	err = s.inLiveSession(ctx, userID, sessionID, func(tx pgx.Tx, user *models.User, store userstore.UserStore) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM profile_pin_requests WHERE auth_session_id = $1 FOR SHARE`, sessionID); err != nil {
			return fmt.Errorf("locking PIN request: %w", err)
		}
		locked, err := s.findForSession(ctx, tx, userID, sessionID, id)
		if err != nil {
			return err
		}
		if out.Status = locked.status(); out.Status != PINRequestStatusApproved {
			return nil
		}
		// The account was read before the profile, so a PIN change between
		// the two is caught here or leaves the older account revision, which
		// a node of an older release refuses.
		if _, err := s.currentProfile(ctx, store, locked); errors.Is(err, ErrPINRequestNotFound) {
			// The PIN that was entered is no longer the profile's.
			out.Status = PINRequestStatusFailed
			return nil
		} else if err != nil {
			return err
		}
		out.ProfileToken, out.ProfileTokenExpiresAt, err = s.tokens.Mint(access.ProfileTokenClaims{
			UserID:      userID,
			SessionID:   sessionID,
			ProfileID:   locked.ProfileID,
			PINRevision: locked.PINRevision,
			// Only for nodes running an older release during a rolling deploy.
			PolicyRevision: user.AccessPolicyRevision,
		})
		if err != nil {
			return fmt.Errorf("minting the profile token of a PIN request: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Cancel withdraws the session's request, an approved one included, so no
// token can be collected. A request that already ended is left as it is.
func (s *PINRequestService) Cancel(ctx context.Context, userID int, sessionID, id string) error {
	r, err := s.findForSession(ctx, s.pool, userID, sessionID, id)
	if err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `UPDATE profile_pin_requests SET status = 'canceled', updated_at = now()
		WHERE id = $1::uuid AND code_hash = $2 AND status IN ('pending', 'approved') AND expires_at > clock_timestamp()`,
		r.ID, r.CodeHash); err != nil {
		return fmt.Errorf("canceling PIN request: %w", err)
	}
	return nil
}

// Summary describes a request to a session of the account that started it.
func (s *PINRequestService) Summary(ctx context.Context, userID int, id string) (*PINRequestSummary, error) {
	r, err := s.findForAccount(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	return s.summary(ctx, r)
}

// Lookup describes the waiting request a code names. A request that is not
// waiting any more reads as unknown.
func (s *PINRequestService) Lookup(ctx context.Context, code string) (*PINRequestSummary, error) {
	r, err := s.findByCode(ctx, code)
	if err != nil {
		return nil, err
	}
	if r.status() != PINRequestStatusPending {
		return nil, ErrPINRequestNotFound
	}
	return s.summary(ctx, r)
}

func (s *PINRequestService) summary(ctx context.Context, r *pinRequestRecord) (*PINRequestSummary, error) {
	store, err := s.store(ctx, r.UserID)
	if err != nil {
		return nil, err
	}
	profile, err := s.currentProfile(ctx, store, r)
	if err != nil {
		return nil, err
	}
	return &PINRequestSummary{Status: r.status(), ProfileName: profile.Name, DeviceName: r.DeviceName,
		DevicePlatform: r.DevicePlatform, ExpiresAt: r.ExpiresAt}, nil
}

// VerifyForAccount checks a PIN for a request of the caller's own account.
func (s *PINRequestService) VerifyForAccount(ctx context.Context, userID int, id, pin string) (*PINRequestVerification, error) {
	r, err := s.findForAccount(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	return s.verify(ctx, r, pin)
}

// VerifyByCode checks a PIN for the request a code names. The account and
// profile come from the request alone.
func (s *PINRequestService) VerifyByCode(ctx context.Context, code, pin string) (*PINRequestVerification, error) {
	r, err := s.findByCode(ctx, code)
	if err != nil {
		return nil, err
	}
	return s.verify(ctx, r, pin)
}

// verify counts the attempt against the profile, then against the request,
// and only then hashes. Whatever the PIN, a request that ended meanwhile is
// ErrPINRequestNotFound, so the answer says nothing about the PIN.
func (s *PINRequestService) verify(ctx context.Context, r *pinRequestRecord, pin string) (*PINRequestVerification, error) {
	if r.status() != PINRequestStatusPending {
		return nil, ErrPINRequestNotFound
	}
	store, err := s.store(ctx, r.UserID)
	if err != nil {
		return nil, err
	}
	profile, err := s.currentProfile(ctx, store, r)
	if err != nil {
		return nil, err
	}
	valid, clearAttempts, err := s.pins.CheckPIN(ctx, r.UserID, profile, pin, func(ctx context.Context) error {
		return s.takeAttempt(ctx, r)
	})
	if err != nil {
		return nil, err
	}
	status, err := s.settle(ctx, r, valid)
	if err != nil {
		return nil, err
	}
	if status == PINRequestStatusApproved {
		clearAttempts(ctx)
	}
	return &PINRequestVerification{Valid: valid, Status: status}, nil
}

// pinRequestWaiting is the condition every transition of a waiting request
// repeats: $1 its id, $2 its code hash, $3 its PIN revision.
const pinRequestWaiting = `id = $1::uuid AND code_hash = $2 AND pin_revision = $3
	AND status = 'pending' AND expires_at > clock_timestamp()`

// takeAttempt spends one of the request's checks. The count is in Postgres,
// so it bounds the request on every node, with or without Redis.
func (s *PINRequestService) takeAttempt(ctx context.Context, r *pinRequestRecord) error {
	tag, err := s.pool.Exec(ctx, `UPDATE profile_pin_requests SET attempts = attempts + 1, updated_at = clock_timestamp()
		WHERE `+pinRequestWaiting+` AND attempts < $4`, r.ID, r.CodeHash, r.PINRevision, pinRequestMaxAttempts)
	if err != nil {
		return fmt.Errorf("counting a PIN request attempt: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrPINRequestNotFound
	}
	return nil
}

// settle records a finished check: a match approves the request, and the
// fifth wrong PIN fails it. Only finished checks count towards that, so a
// right PIN still being compared is not refused because a later check
// finished first. A check that finishes after the request counts as spent
// changes nothing. updated_at stays when the last check began, so settling
// one check gives the others no more time.
func (s *PINRequestService) settle(ctx context.Context, r *pinRequestRecord, valid bool) (string, error) {
	var status string
	err := s.inLiveSession(ctx, r.UserID, r.SessionID, func(tx pgx.Tx, _ *models.User, store userstore.UserStore) error {
		if _, err := s.currentProfile(ctx, store, r); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `UPDATE profile_pin_requests r SET
				wrong_checks = wrong_checks + CASE WHEN $4 THEN 0 ELSE 1 END,
				status = CASE WHEN $4 THEN 'approved' WHEN wrong_checks + 1 >= $5 THEN 'failed' ELSE status END
			WHERE `+pinRequestWaiting+` AND NOT `+pinRequestSpent+` RETURNING status`,
			r.ID, r.CodeHash, r.PINRevision, valid, pinRequestMaxAttempts).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPINRequestNotFound
		}
		if err != nil {
			return fmt.Errorf("settling a PIN request: %w", err)
		}
		return nil
	})
	return status, err
}
