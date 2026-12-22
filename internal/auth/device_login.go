package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/clientmetadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

var (
	ErrDeviceLoginNotFound   = errors.New("device login request not found")
	ErrDeviceLoginExpired    = errors.New("device login request expired")
	ErrDeviceLoginDenied     = errors.New("device login request denied")
	ErrDeviceLoginConsumed   = errors.New("device login request already consumed")
	ErrDeviceLoginUnapproved = errors.New("device login request not approved")
	ErrDeviceLoginBadPurpose = errors.New("invalid device login purpose")
	ErrDeviceLoginPurpose    = errors.New("device login purpose mismatch")
	ErrDeviceLoginConflict   = errors.New("device login already approved by another identity")
	ErrDeviceLoginNoProfile  = errors.New("device login profile not found")
	ErrDeviceLoginCanceled   = errors.New("device login request canceled by the device")
	// ErrDeviceLoginBadBinding is a start whose binding is not 43 characters
	// of unpadded base64url.
	ErrDeviceLoginBadBinding = errors.New("invalid device login binding")
	// ErrDeviceLoginBindingMismatch is a poll of a bound request without the
	// secret its binding was made from. The request is left as it was.
	ErrDeviceLoginBindingMismatch = errors.New("device login binding secret does not match")
)

// QuickConnectAttemptsError refuses a Quick Connect code lookup or decision
// once the account has spent its attempt budget.
type QuickConnectAttemptsError struct {
	RetryAfter time.Duration
}

func (e *QuickConnectAttemptsError) Error() string {
	return "too many Quick Connect code attempts"
}

const (
	DeviceLoginStatusPending  = "pending"
	DeviceLoginStatusApproved = "approved"
	DeviceLoginStatusDenied   = "denied"
	DeviceLoginStatusConsumed = "consumed"
	DeviceLoginStatusCanceled = "canceled"
	DeviceLoginStatusExpired  = "expired"
	DeviceLoginPurposeLogin   = "device_login"
	DeviceLoginPurposeRemote  = "remote_playback"
	// DeviceLoginPurposeQuickConnect is a Jellyfin app signing in to the
	// Jellyfin-compatible API with Quick Connect. Its approval names the
	// profile the app's session is bound to.
	DeviceLoginPurposeQuickConnect = "jellyfin_quick_connect"

	deviceLoginTTL           = 15 * time.Minute
	deviceLoginPollInterval  = 3 * time.Second
	remotePlaybackSessionTTL = 24 * time.Hour
	deviceCodeBytes          = 32
	browserCodeBytes         = 32
	userCodeLength           = 8
	userCodeAttempts         = 5
	// Jellyfin apps show Quick Connect codes as six digits.
	quickConnectCodeLength  = 6
	quickConnectSecretBytes = 32
	maxDeviceNameLen        = 120
	maxDevicePlatformLen    = 80
	maxUserAgentLen         = 256

	// An approver lookup holds a pending code at least this long, so the
	// device doesn't replace it while someone is approving it...
	deviceLoginOpenedHold = 5 * time.Minute
	// ...but never past this age, so repeated lookups can't keep a code
	// alive indefinitely.
	deviceLoginMaxLifetime = 30 * time.Minute
)

// User codes are digits: they are typed on phone keypads and read aloud.
// They are unique only among this server's requests; a code means nothing
// without the server that issued it.
var deviceCodeAlphabet = []byte("0123456789")

// withdrawDeviceSignInApprovalsInTransaction prevents an approved device from
// minting a fresh native session after account-wide revocation. Callers lock
// the approving accounts first, as approval and collection do, and commit this
// update together with session revocation. Already-issued playback grants and
// requests approved by other accounts are unchanged.
func withdrawDeviceSignInApprovalsInTransaction(ctx context.Context, tx sessionExecQuerier, userIDs []int) (int64, error) {
	// In id order, so two withdrawals over shared rows never hold each
	// other's. Callers end the account's sessions first: session rows
	// before request rows.
	if _, err := tx.Exec(ctx, `SELECT id FROM device_login_requests
		WHERE approved_by_user_id = ANY($1::int[]) AND `+uncollectedApprovalSQL+` ORDER BY id FOR UPDATE`,
		userIDs); err != nil {
		return 0, fmt.Errorf("locking device sign-in approvals: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE device_login_requests SET status = $2, updated_at = NOW()
		WHERE approved_by_user_id = ANY($1::int[]) AND `+uncollectedApprovalSQL,
		userIDs, DeviceLoginStatusDenied)
	if err != nil {
		return 0, fmt.Errorf("withdrawing device sign-in approvals: %w", err)
	}
	return tag.RowsAffected(), nil
}

type DeviceLoginStartInput struct {
	DeviceName     string
	DevicePlatform string
	IPAddress      string
	UserAgent      string
	BaseURL        string
	ClientPurpose  string
	Temporary      bool
	// Binding is base64url (no padding) of SHA-256 of a secret the device
	// keeps; empty starts an unbound request. Every poll of a bound request
	// must present the secret (see "Session binding" in
	// docs/architecture/device-login.md). Only v2 sets it, and v2 refuses an
	// explicit empty binding at its schema, so empty here always means the
	// device sent none.
	Binding string
}

type DeviceLoginStartResult struct {
	DeviceCode              string
	UserCode                string
	MatchCode               string
	VerificationURI         string
	VerificationURIComplete string
	ExpiresAt               time.Time
	ExpiresIn               int
	Interval                int
	DeviceName              string
	DevicePlatform          string
	ClientPurpose           string
	Temporary               bool
}

type DeviceLoginLookupInput struct {
	BrowserCode string
	UserCode    string
	// MarkOpened lets a lookup of a pending request record opened_at and
	// hold its code (v2 getDeviceLogin). The frozen v1 lookup leaves the row
	// untouched. Only Lookup reads it.
	MarkOpened bool
	// AccountID is the signed-in account making the lookup or decision. A
	// six-digit Quick Connect code is found only for an account, and every
	// such attempt spends that account's Quick Connect code budget; without
	// one the code reads as unknown. The frozen v1 routes never set it, so
	// they never see a Quick Connect request.
	AccountID int
}

// QuickConnectStartInput opens a Jellyfin Quick Connect request with what the
// app's MediaBrowser authorization header says about it.
type QuickConnectStartInput struct {
	// DeviceName is the header's Device, shown to the approver.
	DeviceName string
	// AppName is the header's Client, shown as the platform.
	AppName   string
	IPAddress string
	UserAgent string
}

// QuickConnectStart is the opened request as the Jellyfin app sees it.
type QuickConnectStart struct {
	// Secret is the device code: the app polls and collects with it.
	Secret     string
	Code       string
	DeviceName string
	AppName    string
	CreatedAt  time.Time
	ExpiresAt  time.Time
}

// QuickConnectState is a Quick Connect request as its app polls it.
type QuickConnectState struct {
	Status string
	// Code is the request's code, derived from the secret (QuickConnectCode).
	Code       string
	DeviceName string
	AppName    string
	CreatedAt  time.Time
}

type DeviceLoginInfo struct {
	Status         string
	UserCode       string
	MatchCode      string
	DeviceName     string
	DevicePlatform string
	IPAddressHint  string
	ExpiresAt      time.Time
	// RequestedAt is when the device opened the request.
	RequestedAt   time.Time
	ClientPurpose string
	Temporary     bool
	// Binding is the request's session binding, empty when it has none.
	Binding string
}

type DeviceLoginPollResult struct {
	Status    string
	PollAfter int
	// Opened reports that an approver has looked the pending request up, so
	// the device can say "continue on your phone" and keep its code.
	Opened bool
	// ExpiresAt is the pending request's current expiry, which approver
	// lookups can move later than the start answer said. Zero otherwise.
	ExpiresAt time.Time
	TokenPair *TokenPair
	User      *models.User
	ProfileID string
	// ProfileName names the bound profile of a remote-playback or Quick
	// Connect request.
	ProfileName      string
	ProfileToken     string
	Temporary        bool
	SessionExpiresAt time.Time
}

type deviceLoginRecord struct {
	ID                 string
	DeviceCodeHash     string
	BrowserCodeHash    string
	UserCodeHash       string
	MatchCode          string
	DeviceName         string
	DevicePlatform     string
	IPAddress          string
	RequestedUserAgent string
	Status             string
	ApprovedByUserID   *int
	ApprovedProfileID  *string
	AuthSessionID      *string
	ClientPurpose      string
	Temporary          bool
	ExpiresAt          time.Time
	ApprovedAt         *time.Time
	DeniedAt           *time.Time
	ConsumedAt         *time.Time
	OpenedAt           *time.Time
	CanceledAt         *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
	// ApprovedIdentityID and ApprovedProviderSince are the provider chain of
	// the session that approved the request, which the device's session
	// continues.
	ApprovedIdentityID    *int64
	ApprovedProviderSince *time.Time
	// BindingHash is the session binding the device started with; nil for
	// an unbound request. It never changes after start.
	BindingHash *string
	// PreapprovedAt is set on a request approved in advance
	// (device_login_preapproval.go); nil for every other request.
	PreapprovedAt *time.Time
	// ApprovedByDemoSession reports that a demo session approved the
	// request: the device collects a demo session, no more trusted than the
	// one that let it in.
	ApprovedByDemoSession bool
	// SetupApprovedAt marks a setup approval (device_login_setup.go): a
	// setup code's session, or one it let in, approved the request, which
	// stays pending so an older server doesn't collect it.
	SetupApprovedAt *time.Time
}

type DeviceLoginService struct {
	pool     *pgxpool.Pool
	users    *UserRepository
	jwt      *JWTService
	sessions *SessionRepository
	stores   userstore.UserStoreProvider
	profiles *access.ProfileTokenService
	// quickConnectAttempts is the per-account budget for six-digit Quick
	// Connect codes. Nil allows every attempt.
	quickConnectAttempts AttemptReserver
	// newUserCode draws a user code and newQuickConnectSecret a Quick
	// Connect secret, which fixes its code; tests replace them to force a
	// collision.
	newUserCode           func() (string, error)
	newQuickConnectSecret func() (string, error)
	// preapprovalAttempts counts wrong binding secrets per pre-approved
	// request. Nil allows every attempt.
	preapprovalAttempts AttemptCounter
	// now is the clock pre-approval reads; tests move it.
	now func() time.Time
}

const deviceLoginSelectColumns = `
	SELECT id, device_code_hash, browser_code_hash, user_code_hash, match_code,
		device_name, device_platform, COALESCE(host(ip_address), '') AS ip_address, requested_user_agent,
		status, approved_by_user_id, approved_profile_id, auth_session_id,
		client_purpose, temporary, expires_at, approved_at,
		denied_at, consumed_at, opened_at, canceled_at, created_at, updated_at,
		approved_identity_id, approved_provider_since, binding_hash, preapproved_at,
		approved_by_demo_session, setup_approved_at
	FROM device_login_requests
`

func NewDeviceLoginService(
	pool *pgxpool.Pool,
	users *UserRepository,
	jwt *JWTService,
	sessions *SessionRepository,
	stores userstore.UserStoreProvider,
	profiles *access.ProfileTokenService,
) *DeviceLoginService {
	if pool == nil || users == nil || jwt == nil || sessions == nil {
		return nil
	}
	return &DeviceLoginService{
		pool:                  pool,
		users:                 users,
		jwt:                   jwt,
		sessions:              sessions,
		stores:                stores,
		profiles:              profiles,
		newUserCode:           randomUserCode,
		newQuickConnectSecret: randomQuickConnectSecret,
		now:                   time.Now,
	}
}

// AttemptReserver counts one attempt at a guessable secret under key and
// reports whether it may go ahead, or how long the key stays locked
// (ratelimit.AttemptLimiter under ratelimit.QuickConnectCodePolicy).
type AttemptReserver interface {
	Reserve(ctx context.Context, key string) (retryAfter time.Duration, ok bool)
}

// WithQuickConnectAttempts sets the per-account Quick Connect code limiter
// and returns s.
func (s *DeviceLoginService) WithQuickConnectAttempts(l AttemptReserver) *DeviceLoginService {
	s.quickConnectAttempts = l
	return s
}

// reserveQuickConnectAttempt spends one of the account's Quick Connect code
// attempts. Every attempt counts, a hit included, and nothing resets the
// count: an account that could reset it by looking up a request it opened
// itself would have no limit.
func (s *DeviceLoginService) reserveQuickConnectAttempt(ctx context.Context, accountID int) (time.Duration, bool) {
	if s.quickConnectAttempts == nil {
		return 0, true
	}
	return s.quickConnectAttempts.Reserve(ctx, "quick_connect_code:"+strconv.Itoa(accountID))
}

// deviceLoginCodes are the secrets drawn for one request.
type deviceLoginCodes struct {
	deviceCode, browserCode, userCode, matchCode string
}

// createWithFreshCodes stores a pending request built from record, drawing
// its secrets and user code. A user code leaves room for collisions, and
// user_code_hash is unique across every stored request, so a clash draws
// fresh codes.
func (s *DeviceLoginService) createWithFreshCodes(
	ctx context.Context,
	record deviceLoginRecord,
	ttl time.Duration,
	newDeviceCode func() (string, error),
	newUserCode func(deviceCode string) (string, error),
) (deviceLoginCodes, deviceLoginRecord, error) {
	for attempt := 1; ; attempt++ {
		var (
			codes deviceLoginCodes
			err   error
		)
		if codes.deviceCode, err = newDeviceCode(); err != nil {
			return codes, record, fmt.Errorf("generate device code: %w", err)
		}
		// No start answer hands out the browser code any more; lookups by it
		// keep working for links issued before user codes moved into the URL.
		if codes.browserCode, err = randomToken(browserCodeBytes); err != nil {
			return codes, record, fmt.Errorf("generate browser code: %w", err)
		}
		if codes.userCode, err = newUserCode(codes.deviceCode); err != nil {
			return codes, record, fmt.Errorf("generate user code: %w", err)
		}
		if codes.matchCode, err = randomMatchCode(); err != nil {
			return codes, record, fmt.Errorf("generate match code: %w", err)
		}

		now := time.Now().UTC()
		record.ID = uuid.New().String()
		record.DeviceCodeHash = hashDeviceLoginSecret(codes.deviceCode)
		record.BrowserCodeHash = hashDeviceLoginSecret(codes.browserCode)
		record.UserCodeHash = hashDeviceLoginSecret(normalizeUserCode(codes.userCode))
		record.MatchCode = codes.matchCode
		record.Status = DeviceLoginStatusPending
		record.ExpiresAt = now.Add(ttl)
		record.CreatedAt = now
		record.UpdatedAt = now
		if record.ClientPurpose == DeviceLoginPurposeQuickConnect {
			// Six digits are few, so an expired Quick Connect request gives
			// its code back at once instead of holding it until retention
			// deletes the row a day later.
			if _, err := s.pool.Exec(ctx, `
				DELETE FROM device_login_requests
				WHERE user_code_hash = $1 AND client_purpose = $2 AND expires_at <= NOW()
			`, record.UserCodeHash, DeviceLoginPurposeQuickConnect); err != nil {
				return codes, record, fmt.Errorf("free expired quick connect code: %w", err)
			}
		}
		err = s.create(ctx, record)
		if err == nil {
			return codes, record, nil
		}
		if !isDuplicateKeyError(err) || attempt >= userCodeAttempts {
			return codes, record, err
		}
	}
}

func (s *DeviceLoginService) Start(ctx context.Context, input DeviceLoginStartInput) (*DeviceLoginStartResult, error) {
	purpose, temporary, err := normalizeDeviceLoginPurpose(input.ClientPurpose, input.Temporary)
	if err != nil {
		return nil, err
	}
	var binding *string
	if input.Binding != "" {
		if !validDeviceLoginBinding(input.Binding) {
			return nil, ErrDeviceLoginBadBinding
		}
		binding = &input.Binding
	}
	codes, record, err := s.createWithFreshCodes(ctx, deviceLoginRecord{
		DeviceName:         fallbackDeviceName(input.DeviceName, input.UserAgent),
		DevicePlatform:     trimDeviceField(input.DevicePlatform, maxDevicePlatformLen),
		IPAddress:          trimDeviceField(input.IPAddress, 64),
		RequestedUserAgent: trimDeviceField(input.UserAgent, maxUserAgentLen),
		ClientPurpose:      purpose,
		Temporary:          temporary,
		BindingHash:        binding,
	}, deviceLoginTTL, func() (string, error) { return randomToken(deviceCodeBytes) }, func(string) (string, error) { return s.newUserCode() })
	if err != nil {
		return nil, err
	}

	verificationURI := strings.TrimRight(strings.TrimSpace(input.BaseURL), "/") + "/activate"
	return &DeviceLoginStartResult{
		DeviceCode:              codes.deviceCode,
		UserCode:                codes.userCode,
		MatchCode:               codes.matchCode,
		VerificationURI:         verificationURI,
		VerificationURIComplete: verificationURI + "?code=" + normalizeUserCode(codes.userCode),
		ExpiresAt:               record.ExpiresAt,
		ExpiresIn:               int(deviceLoginTTL.Seconds()),
		Interval:                int(deviceLoginPollInterval.Seconds()),
		DeviceName:              record.DeviceName,
		DevicePlatform:          record.DevicePlatform,
		ClientPurpose:           record.ClientPurpose,
		Temporary:               record.Temporary,
	}, nil
}

// StartQuickConnect opens a Jellyfin Quick Connect request: a device sign-in
// request with a six-digit code that the app shows and a signed-in person
// approves for one of their profiles. It lives as long as a device sign-in
// request and follows the same lookup, decision and expiry rules.
func (s *DeviceLoginService) StartQuickConnect(ctx context.Context, input QuickConnectStartInput) (*QuickConnectStart, error) {
	codes, record, err := s.createWithFreshCodes(ctx, deviceLoginRecord{
		DeviceName:         fallbackDeviceName(input.DeviceName, input.UserAgent),
		DevicePlatform:     trimDeviceField(input.AppName, maxDevicePlatformLen),
		IPAddress:          trimDeviceField(input.IPAddress, 64),
		RequestedUserAgent: trimDeviceField(input.UserAgent, maxUserAgentLen),
		ClientPurpose:      DeviceLoginPurposeQuickConnect,
	}, deviceLoginTTL, s.newQuickConnectSecret, func(secret string) (string, error) { return QuickConnectCode(secret), nil })
	if err != nil {
		return nil, err
	}
	return &QuickConnectStart{
		Secret:     codes.deviceCode,
		Code:       codes.userCode,
		DeviceName: record.DeviceName,
		AppName:    record.DevicePlatform,
		CreatedAt:  record.CreatedAt,
		ExpiresAt:  record.ExpiresAt,
	}, nil
}

// QuickConnectState reports a Quick Connect request's state to the app that
// holds its secret, without collecting it. A secret of any other request
// reads as unknown.
func (s *DeviceLoginService) QuickConnectState(ctx context.Context, secret string) (*QuickConnectState, error) {
	record, err := scanDeviceLogin(s.pool.QueryRow(ctx, deviceLoginSelectColumns+`
		WHERE device_code_hash = $1`, hashDeviceLoginSecret(strings.TrimSpace(secret))))
	if err != nil {
		return nil, err
	}
	if record.ClientPurpose != DeviceLoginPurposeQuickConnect {
		return nil, ErrDeviceLoginNotFound
	}
	status := record.Status
	if isDeviceLoginExpired(record) {
		status = DeviceLoginStatusExpired
	}
	return &QuickConnectState{
		Status:     status,
		Code:       QuickConnectCode(secret),
		DeviceName: record.DeviceName,
		AppName:    record.DevicePlatform,
		CreatedAt:  record.CreatedAt,
	}, nil
}

// QuickConnectPersist stores what collecting a Quick Connect request gives
// the Jellyfin app, in tx, the transaction that consumes the request. The
// request is consumed only if it succeeds, so a failed write leaves the
// request approved for the app to collect again.
type QuickConnectPersist func(ctx context.Context, tx pgx.Tx, result *DeviceLoginPollResult) error

// CollectQuickConnect exchanges an approved Quick Connect request's secret
// for a login session of the approving account, once, as a device poll
// does, and runs persist before the request is consumed. The result names
// the approved profile. A request in any other state answers with its
// status and no tokens.
func (s *DeviceLoginService) CollectQuickConnect(ctx context.Context, secret string, persist QuickConnectPersist) (*DeviceLoginPollResult, error) {
	return s.poll(ctx, secret, "", true, persist)
}

func (s *DeviceLoginService) Lookup(ctx context.Context, input DeviceLoginLookupInput) (*DeviceLoginInfo, error) {
	record, userCode, err := s.findByLookup(ctx, input)
	if err != nil {
		return nil, err
	}

	status := record.collectedStatus()
	if isDeviceLoginExpired(record) {
		status = DeviceLoginStatusExpired
	} else if input.MarkOpened && status == DeviceLoginStatusPending {
		if err := s.markOpened(ctx, record); err != nil {
			return nil, err
		}
	}

	info := &DeviceLoginInfo{
		Status:         status,
		UserCode:       userCode,
		MatchCode:      record.MatchCode,
		DeviceName:     record.DeviceName,
		DevicePlatform: record.DevicePlatform,
		IPAddressHint:  maskDeviceIPAddress(record.IPAddress),
		ExpiresAt:      record.ExpiresAt,
		RequestedAt:    record.CreatedAt,
		ClientPurpose:  record.ClientPurpose,
		Temporary:      record.Temporary,
	}
	if record.BindingHash != nil {
		info.Binding = *record.BindingHash
	}
	return info, nil
}

func (s *DeviceLoginService) Approve(ctx context.Context, input DeviceLoginLookupInput, approverUserID int) error {
	record, _, err := s.findByLookup(ctx, input)
	if err != nil {
		return err
	}
	if record.ClientPurpose != DeviceLoginPurposeLogin || record.Temporary {
		return ErrDeviceLoginPurpose
	}
	if err := validateDeviceLoginDecision(record); err != nil {
		return err
	}

	if err := s.validateApprovingUser(ctx, approverUserID); err != nil {
		return err
	}

	if record.approved() && record.ApprovedByUserID != nil && *record.ApprovedByUserID == approverUserID {
		return nil
	}
	if record.approved() {
		return ErrDeviceLoginConflict
	}

	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		chain, err := s.approvingProviderChain(ctx, tx, approverUserID)
		if err != nil {
			return err
		}

		now := time.Now().UTC()
		tag, err := tx.Exec(ctx, `
			UPDATE device_login_requests
			SET status = $2,
				approved_by_user_id = $3,
				approved_at = $4,
				approved_identity_id = $7,
				approved_provider_since = $8,
				approved_by_demo_session = $9,
				approver_manages_keys = $10,
				approved_by_session_id = $11,
				setup_approved_at = CASE WHEN $12::boolean THEN $4::timestamptz END,
				denied_at = NULL,
				updated_at = $4
			WHERE id = $1
				AND status = $5
				AND setup_approved_at IS NULL
				AND client_purpose = $6
				AND temporary = FALSE
				AND expires_at > NOW()
		`,
			record.ID,
			approvalStatus(chain.setupLimited),
			approverUserID,
			now,
			DeviceLoginStatusPending,
			DeviceLoginPurposeLogin,
			chain.identityID,
			chain.providerSince,
			chain.openedVia == models.SessionOpenedDemo,
			chain.managesKeys,
			nullableText(chain.sessionID),
			chain.setupLimited,
		)
		if err != nil {
			return fmt.Errorf("approve device login: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return s.reloadApprovalState(ctx, tx, record.ID, approverUserID, "")
		}
		return nil
	})
}

// ApproveForProfile approves a request that signs its device in as one
// profile: a temporary remote-playback request, or a Jellyfin Quick Connect
// request. The handler must obtain profileID from RequireViewerAccess, which
// has verified the profile's PIN, rather than accepting an untrusted body
// field.
func (s *DeviceLoginService) ApproveForProfile(
	ctx context.Context,
	input DeviceLoginLookupInput,
	approverUserID int,
	profileID string,
) error {
	return s.approveForProfile(ctx, input, approverUserID, profileID, DeviceLoginPurposeRemote, DeviceLoginPurposeQuickConnect)
}

// ApproveQuickConnectAsSession approves a Quick Connect request for the
// profile of a Jellyfin-compatible session, on behalf of the login session
// behind it. accessToken is that session's access token, which stands in for
// the request claims the native API's middleware would provide; it must be
// the account's own login session, as for every approval.
func (s *DeviceLoginService) ApproveQuickConnectAsSession(
	ctx context.Context,
	code string,
	accessToken string,
	profileID string,
) error {
	claims, err := s.jwt.ValidateToken(accessToken)
	if err != nil || claims.TokenType != TokenTypeAccess || claims.UserID <= 0 || !claims.IsOwnLoginSession() {
		return ErrSessionRevoked
	}
	input := DeviceLoginLookupInput{UserCode: code, AccountID: claims.UserID}
	return s.approveForProfile(WithClaims(ctx, claims), input, claims.UserID, profileID, DeviceLoginPurposeQuickConnect)
}

func (s *DeviceLoginService) approveForProfile(
	ctx context.Context,
	input DeviceLoginLookupInput,
	approverUserID int,
	profileID string,
	purposes ...string,
) error {
	profileID = strings.TrimSpace(profileID)
	if profileID == "" {
		return ErrDeviceLoginNoProfile
	}
	record, _, err := s.findByLookup(ctx, input)
	if err != nil {
		return err
	}
	if !slices.Contains(purposes, record.ClientPurpose) || record.Temporary != (record.ClientPurpose == DeviceLoginPurposeRemote) {
		return ErrDeviceLoginPurpose
	}
	if err := validateDeviceLoginDecision(record); err != nil {
		return err
	}
	if err := s.validateApprovingProfile(ctx, approverUserID, profileID); err != nil {
		return err
	}

	if record.approved() {
		if sameApprovedIdentity(record, approverUserID, profileID) {
			return nil
		}
		return ErrDeviceLoginConflict
	}

	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		chain, err := s.approvingProviderChain(ctx, tx, approverUserID)
		if err != nil {
			return err
		}
		// A setup code's session may hand playback to a TV, but not let a
		// Jellyfin client in by Quick Connect.
		if chain.openedVia == models.SessionOpenedSetupCode && record.ClientPurpose == DeviceLoginPurposeQuickConnect {
			return ErrSetupCodeSessionNotAllowed
		}

		now := time.Now().UTC()
		tag, err := tx.Exec(ctx, `
			UPDATE device_login_requests
			SET status = $2,
				approved_by_user_id = $3,
				approved_profile_id = $4,
				approved_at = $5,
				approved_identity_id = $8,
				approved_provider_since = $9,
				approved_by_demo_session = $11,
				approver_manages_keys = $12,
				approved_by_session_id = $13,
				setup_approved_at = CASE WHEN $14::boolean THEN $5::timestamptz END,
				denied_at = NULL,
				updated_at = $5
			WHERE id = $1
				AND status = $6
				AND setup_approved_at IS NULL
				AND client_purpose = $7
				AND temporary = $10
				AND expires_at > NOW()
		`,
			record.ID,
			approvalStatus(chain.setupLimited),
			approverUserID,
			profileID,
			now,
			DeviceLoginStatusPending,
			record.ClientPurpose,
			chain.identityID,
			chain.providerSince,
			record.Temporary,
			chain.openedVia == models.SessionOpenedDemo,
			chain.managesKeys,
			nullableText(chain.sessionID),
			chain.setupLimited,
		)
		if err != nil {
			return fmt.Errorf("approve %s login: %w", record.ClientPurpose, err)
		}
		if tag.RowsAffected() == 0 {
			return s.reloadApprovalState(ctx, tx, record.ID, approverUserID, profileID)
		}
		return nil
	})
}

// approvingProviderChain locks the approving account and its current login
// session before the device row is changed. Provider re-checks take that
// account lock before revoking sessions and withdrawing approvals, so a
// request authenticated before a revocation cannot approve afterwards.
func (s *DeviceLoginService) approvingProviderChain(ctx context.Context, tx pgx.Tx, approverUserID int) (sessionProviderChain, error) {
	user, err := lockUser(ctx, tx, approverUserID)
	if err != nil {
		return sessionProviderChain{}, err
	}
	if !user.Enabled {
		return sessionProviderChain{}, ErrUserDisabled
	}
	// Identities before the approving session and the device row, in the
	// order revocation and an uninstall take them (lockIdentitiesBeforeSessions).
	if err := lockIdentitiesBeforeSessions(ctx, tx, approverUserID, false); err != nil {
		return sessionProviderChain{}, err
	}
	claims := ClaimsFromContext(ctx)
	if claims == nil {
		// Trusted internal callers can approve directly as the account.
		return sessionProviderChain{}, nil
	}
	if claims.UserID != approverUserID || !claims.IsOwnLoginSession() {
		return sessionProviderChain{}, ErrSessionRevoked
	}
	// A session another app opened with a grant-enrolled key may not approve
	// a device: the device's session would outlive revoking that app's key.
	origin, err := allowedSessionOrigin(ctx, tx, claims, ActionApproveDeviceSignIn)
	if err != nil {
		return sessionProviderChain{}, err
	}
	chain, err := sessionProviderChainOf(ctx, tx, claims.SessionID, approverUserID)
	if err != nil {
		return sessionProviderChain{}, err
	}
	// Whether a demo session approves is ReadSessionOrigin's answer, which
	// also counts a session with no recorded origin on the demo account, so
	// the device collects a demo session from it too.
	if origin.OpenedVia == models.SessionOpenedDemo {
		chain.openedVia = models.SessionOpenedDemo
	}
	// Recorded on the request so the device's session can tell whether the
	// person's own app, a password or a provider session let it in, rather
	// than another device sign-in (addAccountPassword reads it).
	chain.managesKeys = origin.Allows(ActionManageKeys)
	chain.sessionID = claims.SessionID
	chain.setupLimited = origin.OpenedVia == models.SessionOpenedSetupCode || origin.FromSetupCode
	return chain, nil
}

// markOpened records the first approver lookup of a pending request and
// holds its code for at least deviceLoginOpenedHold, capped at
// deviceLoginMaxLifetime after creation. It updates record in place.
func (s *DeviceLoginService) markOpened(ctx context.Context, record *deviceLoginRecord) error {
	var expiresAt time.Time
	var openedAt *time.Time
	err := s.pool.QueryRow(ctx, `
		UPDATE device_login_requests
		SET opened_at = COALESCE(opened_at, NOW()),
			expires_at = GREATEST(expires_at, LEAST(NOW() + make_interval(secs => $2), created_at + make_interval(secs => $3))),
			updated_at = NOW()
		WHERE id = $1
			AND status = $4
			AND expires_at > NOW()
		RETURNING expires_at, opened_at
	`,
		record.ID,
		deviceLoginOpenedHold.Seconds(),
		deviceLoginMaxLifetime.Seconds(),
		DeviceLoginStatusPending,
	).Scan(&expiresAt, &openedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// Decided, canceled or expired since it was read: report it as read.
		return nil
	}
	if err != nil {
		return fmt.Errorf("mark device login opened: %w", err)
	}
	record.ExpiresAt = expiresAt
	record.OpenedAt = openedAt
	return nil
}

// Cancel withdraws the device's own request, identified by its device code.
// A live pending or approved (not yet collected) request becomes canceled,
// so its code can no longer be approved or collected; any other request is
// left as it is. It returns the request's status afterwards: canceled,
// denied, consumed or expired.
func (s *DeviceLoginService) Cancel(ctx context.Context, deviceCode string) (string, error) {
	hash := hashDeviceLoginSecret(strings.TrimSpace(deviceCode))
	var status string
	err := s.pool.QueryRow(ctx, `
		UPDATE device_login_requests
		SET status = $2,
			canceled_at = NOW(),
			updated_at = NOW()
		WHERE device_code_hash = $1
			AND status IN ($3, $4)
			AND expires_at > NOW()
			AND preapproved_at IS NULL
		RETURNING status
	`,
		hash,
		DeviceLoginStatusCanceled,
		DeviceLoginStatusPending,
		DeviceLoginStatusApproved,
	).Scan(&status)
	if err == nil {
		return status, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("cancel device login: %w", err)
	}
	row := s.pool.QueryRow(ctx, deviceLoginSelectColumns+`
		WHERE device_code_hash = $1
	`, hash)
	record, err := scanDeviceLogin(row)
	if err != nil {
		return "", err
	}
	if record.PreapprovedAt != nil {
		// Cancel takes no binding secret, so a device code alone must not
		// end a sign-in approved in advance; its account revokes it.
		return "", ErrDeviceLoginNotFound
	}
	if isDeviceLoginExpired(record) {
		return DeviceLoginStatusExpired, nil
	}
	return record.Status, nil
}

// Deny refuses a pending request, or withdraws an approval that
// denierUserID made and the device has not collected yet. An approval by
// another account is refused with ErrDeviceLoginConflict, as Approve refuses
// it, so a second account cannot cancel a sign-in someone else approved. An
// approval whose approver was deleted (the foreign keys set it NULL) can no
// longer be collected, so anyone may deny it.
func (s *DeviceLoginService) Deny(ctx context.Context, input DeviceLoginLookupInput, denierUserID int) error {
	record, _, err := s.findByLookup(ctx, input)
	if err != nil {
		return err
	}
	if isDeviceLoginExpired(record) {
		return ErrDeviceLoginExpired
	}
	if record.Status == DeviceLoginStatusConsumed {
		return ErrDeviceLoginConsumed
	}
	if record.Status == DeviceLoginStatusCanceled {
		return ErrDeviceLoginCanceled
	}
	if record.Status == DeviceLoginStatusDenied {
		return nil
	}
	if record.approved() && record.ApprovedByUserID != nil && *record.ApprovedByUserID != denierUserID {
		return ErrDeviceLoginConflict
	}

	now := time.Now().UTC()
	tag, err := s.pool.Exec(ctx, `
		UPDATE device_login_requests
		SET status = $2,
			approved_by_user_id = NULL,
			approved_profile_id = NULL,
			approved_identity_id = NULL,
			approved_provider_since = NULL,
			approved_at = NULL,
			denied_at = $3,
			updated_at = $3
		WHERE id = $1
			AND ((status = $4 AND setup_approved_at IS NULL)
				OR ((status = $5 OR `+setupApprovalSQL+`) AND (approved_by_user_id IS NULL OR approved_by_user_id = $6)))
			AND expires_at > NOW()
	`,
		record.ID,
		DeviceLoginStatusDenied,
		now,
		DeviceLoginStatusPending,
		DeviceLoginStatusApproved,
		denierUserID,
	)
	if err != nil {
		return fmt.Errorf("deny device login: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return s.reloadDenyState(ctx, record.ID)
	}
	return nil
}

// withdrawQuickConnectApproval refuses a Quick Connect collection for an
// account that must replace a temporary password, as Jellyfin password
// sign-in does: the app cannot run the password change. The approval is
// withdrawn and committed so the app stops polling instead of retrying until
// the code expires. It returns ErrPasswordChangeRequired once committed.
func withdrawQuickConnectApproval(ctx context.Context, tx pgx.Tx, requestID string) error {
	if _, err := tx.Exec(ctx, `
		UPDATE device_login_requests SET status = $2, denied_at = NOW(), updated_at = NOW()
		WHERE id = $1`, requestID, DeviceLoginStatusDenied); err != nil {
		return fmt.Errorf("withdraw quick connect approval: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit quick connect withdrawal: %w", err)
	}
	return ErrPasswordChangeRequired
}

// deviceLoginSession is the login session, and the claims of its tokens,
// that collecting record gives the device as user.
func (s *DeviceLoginService) deviceLoginSession(record *deviceLoginRecord, user *models.User, profileID string, now time.Time) (models.AuthSession, Claims) {
	sessionID := uuid.New().String()
	sessionExpiresAt := now.Add(s.jwt.RefreshExpiry())
	if record.Temporary {
		remoteExpiry := now.Add(remotePlaybackSessionTTL)
		if remoteExpiry.Before(sessionExpiresAt) {
			sessionExpiresAt = remoteExpiry
		}
	}
	session := models.AuthSession{
		ID:     sessionID,
		UserID: user.ID,
		// The name and platform the device started with. Device headers on
		// the poll that collects the session replace them and add the
		// device's id (applyClientDevice).
		DeviceName:     record.DeviceName,
		DevicePlatform: clampClientDeviceValue(record.DevicePlatform, maxClientDevicePlatformLen),
		IPAddress:      record.IPAddress,
		ExpiresAt:      sessionExpiresAt,
		// The device continues the approving session's provider chain, so a
		// provider that cannot re-check it ends the device's session when it
		// would have ended the approver's.
		IdentityID:    record.ApprovedIdentityID,
		ProviderSince: record.ApprovedProviderSince,
		// Device sign-in, Quick Connect and the remote-playback handoff all
		// open their session here; LimitedToItself reads this.
		OpenedVia: models.SessionOpenedDeviceLogin,
	}
	if record.ApprovedByDemoSession {
		// A demo session let the device in: its session is a demo session
		// too, refused everything that creates lasting access, with demo
		// mode on or off (SessionOrigin.Allows).
		session.OpenedVia = models.SessionOpenedDemo
	}
	claims := Claims{
		UserID:                 user.ID,
		Role:                   user.Role,
		SessionID:              sessionID,
		PasswordChangeRequired: user.PasswordChangeRequired,
	}
	if record.ClientPurpose == DeviceLoginPurposeRemote {
		// The handoff is a session of the approved profile alone that ends
		// at sessionExpiresAt; refresh cannot extend it, and it carries no
		// admin or account-management powers.
		session.Purpose = models.SessionPurposeRemotePlayback
		session.BoundProfileID = profileID
		session.AbsoluteExpiresAt = &sessionExpiresAt
		claims = remotePlaybackClaims(claims, &session)
	}
	return session, claims
}

// remotePlaybackProfileToken mints the X-Profile-Token a remote-playback
// handoff session carries for its bound profile.
func (s *DeviceLoginService) remotePlaybackProfileToken(user *models.User, sessionID, profileID string, profile *userstore.Profile) (string, error) {
	if s.profiles == nil {
		return "", errors.New("profile token service is not configured")
	}
	token, _, err := s.profiles.Mint(access.ProfileTokenClaims{
		UserID:      user.ID,
		SessionID:   sessionID,
		ProfileID:   profileID,
		PINRevision: profile.PINRevision,
		// Only for nodes running an older release during a rolling deploy.
		PolicyRevision: user.AccessPolicyRevision,
	})
	if err != nil {
		return "", fmt.Errorf("mint remote playback profile token: %w", err)
	}
	return token, nil
}

// pollPreview reads a request without locks and answers the poll when it
// cannot be collected now. Otherwise it returns the approving account, which
// is immutable once assigned: poll locks it before the device row, so
// collection and revocation both lock user -> device; inserting a session
// while holding only the device row would invert the user foreign-key lock
// against account-wide revocation.
func (s *DeviceLoginService) pollPreview(ctx context.Context, deviceCode, bindingSecret string, quickConnect bool) (*deviceLoginRecord, *DeviceLoginPollResult, error) {
	preview, err := scanDeviceLogin(s.pool.QueryRow(ctx, deviceLoginSelectColumns+`
		WHERE device_code_hash = $1`, hashDeviceLoginSecret(strings.TrimSpace(deviceCode))))
	if err != nil {
		return nil, nil, err
	}
	if (preview.ClientPurpose == DeviceLoginPurposeQuickConnect) != quickConnect {
		return nil, nil, ErrDeviceLoginNotFound
	}
	// The binding is fixed at start, so checking it on this read covers the
	// locked read that follows. It comes before any state is reported or
	// changed: a device holding only a copied binding learns nothing and
	// consumes nothing.
	if err := s.checkPollBinding(ctx, preview, bindingSecret); err != nil {
		return nil, nil, err
	}
	if result, err := deviceLoginPollState(preview); result != nil || err != nil {
		return nil, result, err
	}
	if preview.ApprovedByUserID == nil {
		if !quickConnect {
			// The approving account was deleted: the request can never be
			// collected, so the device stops polling.
			return nil, deviceLoginDeniedResult(), nil
		}
		return nil, nil, ErrDeviceLoginUnapproved
	}
	return preview, nil, nil
}

// approvedProfile loads the profile a remote-playback or Quick Connect
// request was approved for, which must belong to userID. Other requests
// name no profile and answer nil.
func (s *DeviceLoginService) approvedProfile(ctx context.Context, record *deviceLoginRecord, userID int) (*userstore.Profile, error) {
	switch record.ClientPurpose {
	case DeviceLoginPurposeRemote, DeviceLoginPurposeQuickConnect:
	default:
		return nil, nil
	}
	if record.Temporary != (record.ClientPurpose == DeviceLoginPurposeRemote) ||
		record.ApprovedProfileID == nil || strings.TrimSpace(*record.ApprovedProfileID) == "" {
		return nil, ErrDeviceLoginNoProfile
	}
	return s.loadOwnedProfile(ctx, userID, strings.TrimSpace(*record.ApprovedProfileID))
}

// deviceLoginPollState answers a request that cannot be collected now.
// An approved, live request returns nil so Poll can collect under row locks.
func deviceLoginPollState(record *deviceLoginRecord) (*DeviceLoginPollResult, error) {
	if isDeviceLoginExpired(record) {
		return &DeviceLoginPollResult{Status: DeviceLoginStatusExpired, PollAfter: int(deviceLoginPollInterval.Seconds())}, nil
	}
	if record.setupApproval() {
		return nil, nil
	}
	switch record.Status {
	case DeviceLoginStatusApproved:
		return nil, nil
	case DeviceLoginStatusPending, DeviceLoginStatusCanceled, DeviceLoginStatusDenied, DeviceLoginStatusConsumed:
		result := &DeviceLoginPollResult{Status: record.Status, PollAfter: int(deviceLoginPollInterval.Seconds())}
		if record.Status == DeviceLoginStatusPending {
			result.Opened = record.OpenedAt != nil
			result.ExpiresAt = record.ExpiresAt
		}
		return result, nil
	default:
		return nil, fmt.Errorf("unexpected device login status %q", record.Status)
	}
}

// Poll advances a request for the device holding its device code.
// bindingSecret is the secret a bound request's binding was made from, as
// unpadded base64url; it is ignored for a request started without a binding.
// A bound request polled without its secret is ErrDeviceLoginBindingMismatch
// whatever its state, and is left unchanged.
func (s *DeviceLoginService) Poll(ctx context.Context, deviceCode, bindingSecret string) (*DeviceLoginPollResult, error) {
	return s.poll(ctx, deviceCode, bindingSecret, false, nil)
}

// poll advances a request for the device holding its device code. A Jellyfin
// Quick Connect request is collected only through CollectQuickConnect and
// every other request only through Poll: a Quick Connect approval grants one
// profile to a Jellyfin app, not a native session that could pick any.
func (s *DeviceLoginService) poll(ctx context.Context, deviceCode, bindingSecret string, quickConnect bool, persist QuickConnectPersist) (*DeviceLoginPollResult, error) {
	preview, answer, err := s.pollPreview(ctx, deviceCode, bindingSecret, quickConnect)
	if answer != nil || err != nil {
		return answer, err
	}
	approverID := *preview.ApprovedByUserID

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin device login poll: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	user, err := lockUser(ctx, tx, approverID)
	if errors.Is(err, ErrNotFound) && !quickConnect {
		// Deleted since the unlocked read.
		return deviceLoginDeniedResult(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("load approved user: %w", err)
	}
	// Identities before the device row and the new session, in the order
	// revocation and an uninstall take them (lockIdentitiesBeforeSessions).
	// A pre-approved request's own identity is taken first, with the
	// stronger lock a provider sign-in takes: asking for it after the
	// shared lock on the same row would be an upgrade, which can deadlock
	// with an uninstall waiting between the two.
	identityErr := lockPreapprovalIdentity(ctx, tx, preview, user.ID)
	if err := lockIdentitiesBeforeSessions(ctx, tx, approverID, false); err != nil {
		return nil, err
	}

	record, err := s.getByDeviceCodeTx(ctx, tx, deviceCode)
	if err != nil {
		return nil, err
	}

	if result, err := deviceLoginPollState(record); result != nil || err != nil {
		return result, err
	}
	if record.ApprovedByUserID == nil || *record.ApprovedByUserID != user.ID {
		return nil, ErrDeviceLoginUnapproved
	}

	if !user.Enabled {
		if !quickConnect {
			// A disabled approver's request is refused like a denied one.
			return deviceLoginDeniedResult(), nil
		}
		return nil, ErrUserDisabled
	}
	if quickConnect && user.PasswordChangeRequired {
		return nil, withdrawQuickConnectApproval(ctx, tx, record.ID)
	}

	profile, err := s.approvedProfile(ctx, record, user.ID)
	if err != nil {
		return nil, err
	}
	profileID, profileName := "", ""
	if profile != nil {
		profileID, profileName = strings.TrimSpace(*record.ApprovedProfileID), profile.Name
	}

	now := time.Now().UTC()
	session, claims := s.deviceLoginSession(record, user, profileID, now)
	if record.PreapprovedAt != nil {
		if answer, err := preapprovedSession(ctx, tx, record, identityErr, &session); answer != nil || err != nil {
			return answer, err
		}
	}
	sessionID, sessionExpiresAt := session.ID, session.ExpiresAt
	if err := s.sessions.createWithQuerier(ctx, tx, session); err != nil {
		return nil, err
	}
	// The session keeps whether its approver may manage the account's keys;
	// the request that records it can be deleted while the session lives.
	if _, err := tx.Exec(ctx, `UPDATE auth_sessions s SET device_approver_manages_keys = r.approver_manages_keys,
		verified_login_binding = r.binding_hash, `+collectionTieSQL+`
		FROM device_login_requests r WHERE r.id = $1 AND s.id = $2`, record.ID, sessionID); err != nil {
		return nil, fmt.Errorf("record the device sign-in's approver: %w", err)
	}

	pair, err := s.generateTokenPair(claims)
	if err != nil {
		return nil, err
	}

	profileToken := ""
	if record.ClientPurpose == DeviceLoginPurposeRemote {
		if profileToken, err = s.remotePlaybackProfileToken(user, sessionID, profileID, profile); err != nil {
			return nil, err
		}
	}

	// binding_checked records that this release checked any binding before
	// collecting; the schema refuses to consume a bound request without it,
	// so a node from an older release cannot collect one. In the same way
	// demo_collection_checked records that this release read
	// approved_by_demo_session, so an older node cannot collect a demo
	// approval as an ordinary device sign-in.
	if _, err := tx.Exec(ctx, `
		UPDATE device_login_requests
		SET status = $2,
			auth_session_id = $3,
			consumed_at = $4,
			updated_at = $4,
			binding_checked = TRUE,
			demo_collection_checked = TRUE
		WHERE id = $1
	`,
		record.ID,
		DeviceLoginStatusConsumed,
		sessionID,
		now,
	); err != nil {
		return nil, fmt.Errorf("consume device login: %w", err)
	}

	result := &DeviceLoginPollResult{
		Status:           "approved",
		PollAfter:        int(deviceLoginPollInterval.Seconds()),
		TokenPair:        pair,
		User:             user,
		ProfileID:        profileID,
		ProfileName:      profileName,
		ProfileToken:     profileToken,
		Temporary:        record.Temporary,
		SessionExpiresAt: sessionExpiresAt,
	}
	if persist != nil {
		if err := persist(ctx, tx, result); err != nil {
			return nil, fmt.Errorf("store quick connect session: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit device login poll: %w", err)
	}
	return result, nil
}

func (s *DeviceLoginService) generateTokenPair(claims Claims) (*TokenPair, error) {
	accessToken, err := s.jwt.generateAccessToken(claims)
	if err != nil {
		return nil, fmt.Errorf("generating access token: %w", err)
	}
	refreshToken, err := s.jwt.generateRefreshToken(claims)
	if err != nil {
		return nil, fmt.Errorf("generating refresh token: %w", err)
	}
	return &TokenPair{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresIn:    s.jwt.accessExpiresIn(claims),
		SessionID:    claims.SessionID,
	}, nil
}

func (s *DeviceLoginService) create(ctx context.Context, record deviceLoginRecord) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO device_login_requests (
			id, device_code_hash, browser_code_hash, user_code_hash, match_code,
			device_name, device_platform, ip_address, requested_user_agent,
			status, client_purpose, temporary, expires_at, created_at, updated_at,
			binding_hash
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, '')::inet, $9, $10, $11, $12, $13, $14, $15, $16)
	`,
		record.ID,
		record.DeviceCodeHash,
		record.BrowserCodeHash,
		record.UserCodeHash,
		record.MatchCode,
		record.DeviceName,
		record.DevicePlatform,
		record.IPAddress,
		record.RequestedUserAgent,
		record.Status,
		record.ClientPurpose,
		record.Temporary,
		record.ExpiresAt,
		record.CreatedAt,
		record.UpdatedAt,
		record.BindingHash,
	)
	if err != nil {
		return fmt.Errorf("create device login request: %w", err)
	}
	return nil
}

func (s *DeviceLoginService) findByLookup(ctx context.Context, input DeviceLoginLookupInput) (*deviceLoginRecord, string, error) {
	if token := strings.TrimSpace(input.BrowserCode); token != "" {
		record, err := s.getByHash(ctx, "browser_code_hash", hashDeviceLoginSecret(token))
		if err == nil && record.PreapprovedAt != nil {
			return nil, "", ErrDeviceLoginNotFound
		}
		return record, "", err
	}

	code := normalizeUserCode(input.UserCode)
	if code == "" {
		return nil, "", ErrDeviceLoginNotFound
	}
	if IsQuickConnectCode(code) {
		// Six digits are few enough to guess, so a Quick Connect code is
		// looked up only for a signed-in account, and every attempt counts
		// against that account as well as the caller's address.
		if input.AccountID <= 0 {
			return nil, "", ErrDeviceLoginNotFound
		}
		if retryAfter, ok := s.reserveQuickConnectAttempt(ctx, input.AccountID); !ok {
			return nil, "", &QuickConnectAttemptsError{RetryAfter: retryAfter}
		}
	}
	record, err := s.getByHash(ctx, "user_code_hash", hashDeviceLoginSecret(code))
	if err == nil && record.PreapprovedAt != nil {
		// A request approved in advance is reached only by its device code.
		return nil, "", ErrDeviceLoginNotFound
	}
	return record, formatUserCode(code), err
}

func (s *DeviceLoginService) getByHash(ctx context.Context, column, hash string) (*deviceLoginRecord, error) {
	var query string
	switch column {
	case "browser_code_hash":
		query = deviceLoginSelectColumns + `
		WHERE browser_code_hash = $1
	`
	case "user_code_hash":
		query = deviceLoginSelectColumns + `
		WHERE user_code_hash = $1
	`
	default:
		return nil, fmt.Errorf("unsupported device login lookup column %q", column)
	}

	row := s.pool.QueryRow(ctx, query, hash)
	record, err := scanDeviceLogin(row)
	if err != nil {
		return nil, err
	}
	return record, nil
}

func (s *DeviceLoginService) getByID(ctx context.Context, db dbQuerier, id string) (*deviceLoginRecord, error) {
	row := db.QueryRow(ctx, deviceLoginSelectColumns+`
		WHERE id = $1
	`, id)
	return scanDeviceLogin(row)
}

func (s *DeviceLoginService) getByDeviceCodeTx(ctx context.Context, tx pgx.Tx, deviceCode string) (*deviceLoginRecord, error) {
	hash := hashDeviceLoginSecret(strings.TrimSpace(deviceCode))
	row := tx.QueryRow(ctx, deviceLoginSelectColumns+`
		WHERE device_code_hash = $1
		FOR UPDATE
	`, hash)
	return scanDeviceLogin(row)
}

func (s *DeviceLoginService) reloadApprovalState(
	ctx context.Context,
	db dbQuerier,
	recordID string,
	approverUserID int,
	profileID string,
) error {
	record, err := s.getByID(ctx, db, recordID)
	if err != nil {
		return err
	}
	if isDeviceLoginExpired(record) {
		return ErrDeviceLoginExpired
	}
	switch record.collectedStatus() {
	case DeviceLoginStatusConsumed:
		return ErrDeviceLoginConsumed
	case DeviceLoginStatusDenied:
		return ErrDeviceLoginDenied
	case DeviceLoginStatusCanceled:
		return ErrDeviceLoginCanceled
	case DeviceLoginStatusApproved:
		if sameApprovedIdentity(record, approverUserID, profileID) {
			return nil
		}
		return ErrDeviceLoginConflict
	default:
		return ErrDeviceLoginConflict
	}
}

func (s *DeviceLoginService) reloadDenyState(ctx context.Context, recordID string) error {
	record, err := s.getByID(ctx, s.pool, recordID)
	if err != nil {
		return err
	}
	if isDeviceLoginExpired(record) {
		return ErrDeviceLoginExpired
	}
	switch record.Status {
	case DeviceLoginStatusConsumed:
		return ErrDeviceLoginConsumed
	case DeviceLoginStatusDenied:
		return nil
	case DeviceLoginStatusCanceled:
		return ErrDeviceLoginCanceled
	default:
		return ErrDeviceLoginConflict
	}
}

func (s *DeviceLoginService) validateApprovingUser(ctx context.Context, userID int) error {
	user, err := s.users.GetByID(ctx, userID)
	if err != nil {
		return fmt.Errorf("load approving user: %w", err)
	}
	if !user.Enabled {
		return ErrUserDisabled
	}
	return nil
}

func (s *DeviceLoginService) validateApprovingProfile(ctx context.Context, userID int, profileID string) error {
	if err := s.validateApprovingUser(ctx, userID); err != nil {
		return err
	}
	_, err := s.loadOwnedProfile(ctx, userID, profileID)
	return err
}

// loadOwnedProfile returns the user's profile, or ErrDeviceLoginNoProfile
// when the user has no such profile.
func (s *DeviceLoginService) loadOwnedProfile(ctx context.Context, userID int, profileID string) (*userstore.Profile, error) {
	if s.stores == nil {
		return nil, errors.New("user store provider is not configured")
	}
	store, err := s.stores.ForUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("load approving user store: %w", err)
	}
	profile, err := store.GetProfile(ctx, profileID)
	if err != nil {
		return nil, fmt.Errorf("load approving profile: %w", err)
	}
	if profile == nil {
		return nil, ErrDeviceLoginNoProfile
	}
	return profile, nil
}

func validateDeviceLoginDecision(record *deviceLoginRecord) error {
	if isDeviceLoginExpired(record) {
		return ErrDeviceLoginExpired
	}
	switch record.Status {
	case DeviceLoginStatusConsumed:
		return ErrDeviceLoginConsumed
	case DeviceLoginStatusDenied:
		return ErrDeviceLoginDenied
	case DeviceLoginStatusCanceled:
		return ErrDeviceLoginCanceled
	case DeviceLoginStatusPending, DeviceLoginStatusApproved:
		return nil
	default:
		return ErrDeviceLoginConflict
	}
}

func sameApprovedIdentity(record *deviceLoginRecord, userID int, profileID string) bool {
	if record.ApprovedByUserID == nil || *record.ApprovedByUserID != userID {
		return false
	}
	if profileID == "" {
		return record.ApprovedProfileID == nil || strings.TrimSpace(*record.ApprovedProfileID) == ""
	}
	return record.ApprovedProfileID != nil && strings.TrimSpace(*record.ApprovedProfileID) == profileID
}

func normalizeDeviceLoginPurpose(value string, temporary bool) (string, bool, error) {
	purpose := strings.TrimSpace(value)
	if purpose == "" {
		purpose = DeviceLoginPurposeLogin
	}
	switch purpose {
	case DeviceLoginPurposeLogin:
		if temporary {
			return "", false, ErrDeviceLoginBadPurpose
		}
		return purpose, false, nil
	case DeviceLoginPurposeRemote:
		if !temporary {
			return "", false, ErrDeviceLoginBadPurpose
		}
		return purpose, true, nil
	default:
		return "", false, ErrDeviceLoginBadPurpose
	}
}

func scanDeviceLogin(row pgx.Row) (*deviceLoginRecord, error) {
	var record deviceLoginRecord
	if err := row.Scan(
		&record.ID,
		&record.DeviceCodeHash,
		&record.BrowserCodeHash,
		&record.UserCodeHash,
		&record.MatchCode,
		&record.DeviceName,
		&record.DevicePlatform,
		&record.IPAddress,
		&record.RequestedUserAgent,
		&record.Status,
		&record.ApprovedByUserID,
		&record.ApprovedProfileID,
		&record.AuthSessionID,
		&record.ClientPurpose,
		&record.Temporary,
		&record.ExpiresAt,
		&record.ApprovedAt,
		&record.DeniedAt,
		&record.ConsumedAt,
		&record.OpenedAt,
		&record.CanceledAt,
		&record.CreatedAt,
		&record.UpdatedAt,
		&record.ApprovedIdentityID,
		&record.ApprovedProviderSince,
		&record.BindingHash,
		&record.PreapprovedAt,
		&record.ApprovedByDemoSession,
		&record.SetupApprovedAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrDeviceLoginNotFound
		}
		return nil, fmt.Errorf("scan device login request: %w", err)
	}
	return &record, nil
}

func isDeviceLoginExpired(record *deviceLoginRecord) bool {
	return record == nil || !record.ExpiresAt.After(time.Now())
}

func fallbackDeviceName(deviceName, userAgent string) string {
	value := trimDeviceField(deviceName, maxDeviceNameLen)
	if value != "" {
		return value
	}
	if value = trimDeviceField(userAgent, maxDeviceNameLen); value != "" {
		return value
	}
	return "This device"
}

// trimDeviceField turns each whitespace run, tabs and line breaks included,
// into one space, then drops invalid UTF-8 and the remaining control
// characters and keeps at most limit characters. Postgres text rejects both
// invalid UTF-8 and NUL, which would fail the whole request insert.
func trimDeviceField(value string, limit int) string {
	return clientmetadata.Normalize(strings.Join(strings.Fields(value), " "), limit)
}

func maskDeviceIPAddress(ip string) string {
	ip = strings.TrimSpace(ip)
	if ip == "" {
		return ""
	}
	if strings.Count(ip, ".") == 3 {
		parts := strings.Split(ip, ".")
		return parts[0] + "." + parts[1] + ".*.*"
	}
	if strings.Contains(ip, ":") {
		parts := strings.Split(ip, ":")
		if len(parts) >= 2 {
			return parts[0] + ":" + parts[1] + ":*"
		}
	}
	return ""
}

// deviceLoginBindingLen is the length of an unpadded base64url SHA-256 sum,
// and of an unpadded base64url 32-byte binding secret.
const deviceLoginBindingLen = 43

// validDeviceLoginBinding reports whether binding has the form of a session
// binding: 43 characters of the unpadded base64url alphabet. Exactly those
// strings decode to a full SHA-256 sum (the decoder skips line breaks, which
// would leave fewer bytes).
func validDeviceLoginBinding(binding string) bool {
	if len(binding) != deviceLoginBindingLen {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(binding)
	return err == nil && len(raw) == sha256.Size
}

// deviceLoginBindingMatches reports whether a poll may proceed: the request
// has no binding, or secret is the unpadded base64url secret whose SHA-256,
// so encoded, is the binding. The comparison is constant-time.
func deviceLoginBindingMatches(binding *string, secret string) bool {
	if binding == nil {
		return true
	}
	raw, err := base64.RawURLEncoding.DecodeString(secret)
	if err != nil || len(raw) == 0 {
		return false
	}
	sum := sha256.Sum256(raw)
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(*binding)) == 1
}

func hashDeviceLoginSecret(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func randomToken(size int) (string, error) {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func randomUserCode() (string, error) {
	code, err := randomDigits(userCodeLength)
	if err != nil {
		return "", err
	}
	return formatUserCode(code), nil
}

// IsQuickConnectCode reports whether a typed code has the length of a Quick
// Connect code, ignoring spaces and dashes.
func IsQuickConnectCode(code string) bool {
	return len(normalizeUserCode(code)) == quickConnectCodeLength
}

// QuickConnectCode is the six-digit code of the Quick Connect request whose
// secret is secret. The code is derived from the secret rather than drawn
// beside it, so the app polling with the secret can be told its code again
// (Jellyfin apps redraw it from every poll) while the server stores the code
// only as a hash. The derivation is one-way: the code says nothing about the
// secret. Like Jellyfin's codes, it has no leading zero, so an app that reads
// it as a number still shows six digits.
func QuickConnectCode(secret string) string {
	sum := sha256.Sum256([]byte("silo-quick-connect-code:" + strings.TrimSpace(secret)))
	n := binary.BigEndian.Uint64(sum[:8]) % 900000
	return strconv.FormatUint(100000+n, 10)
}

// randomQuickConnectSecret draws a Quick Connect secret in Jellyfin's form:
// 32 random bytes as uppercase hex.
func randomQuickConnectSecret() (string, error) {
	buf := make([]byte, quickConnectSecretBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return strings.ToUpper(hex.EncodeToString(buf)), nil
}

func randomDigits(n int) (string, error) {
	// Rejection sampling keeps every digit equally likely: bytes at or above
	// the largest multiple of the alphabet size are drawn again.
	limit := 256 - 256%len(deviceCodeAlphabet)
	code := make([]byte, 0, n)
	buf := make([]byte, n)
	for len(code) < n {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if int(b) >= limit {
				continue
			}
			code = append(code, deviceCodeAlphabet[int(b)%len(deviceCodeAlphabet)])
			if len(code) == n {
				break
			}
		}
	}
	return string(code), nil
}

func normalizeUserCode(value string) string {
	value = strings.ToUpper(strings.TrimSpace(value))
	value = strings.ReplaceAll(value, "-", "")
	value = strings.ReplaceAll(value, " ", "")
	return value
}

func formatUserCode(value string) string {
	value = normalizeUserCode(value)
	if len(value) != userCodeLength {
		return value
	}
	return value[:4] + "-" + value[4:]
}

// deviceLoginRetention is how long a request is kept after it expires, so a
// lookup of a recently expired code still says expired rather than unknown.
const deviceLoginRetention = 24 * time.Hour

// DeviceLoginRetention deletes device sign-in requests long past their
// expiry. Nothing else removes them, and user codes are unique across every
// stored request, so without it the eight-digit code space slowly fills.
type DeviceLoginRetention struct {
	pool *pgxpool.Pool
}

// NewDeviceLoginRetention returns the retention step for device sign-in
// requests.
func NewDeviceLoginRetention(pool *pgxpool.Pool) *DeviceLoginRetention {
	return &DeviceLoginRetention{pool: pool}
}

// DeleteExpired removes requests that expired more than a day ago, whatever
// their status. It skips rows another transaction holds, such as a plugin
// uninstall clearing their identity, and removes them on a later run, so it
// never waits and cannot deadlock with one.
func (r *DeviceLoginRetention) DeleteExpired(ctx context.Context) (int, error) {
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM device_login_requests
		WHERE id IN (SELECT id FROM device_login_requests
			WHERE expires_at < NOW() - make_interval(secs => $1) FOR UPDATE SKIP LOCKED)
	`, deviceLoginRetention.Seconds())
	if err != nil {
		return 0, fmt.Errorf("deleting expired device sign-in requests: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// nullableText stores "" as NULL.
func nullableText(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
