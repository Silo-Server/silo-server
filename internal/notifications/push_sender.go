package notifications

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/telemetry"

	"github.com/Silo-Server/silo-server/internal/secret"
)

var pushRetrySchedule = []time.Duration{
	0,
	30 * time.Second,
	2 * time.Minute,
	10 * time.Minute,
	30 * time.Minute,
}

const (
	pushMaxAttempts         = 5
	pushDispatchQueue       = 512
	pushRelayRequestTimeout = 15 * time.Second
	// pushFinalizeMargin is the part of a claim's lease kept for recording a
	// send's result after the send's own deadline.
	pushFinalizeMargin = 5 * time.Second
	// pushSendBudget is how much of its lease a claimed attempt must have left
	// for its send to start: two relay requests, with a margin for recording
	// the result. A send can make up to six (a credential renewal or
	// registration, a capability retry, and both again after credential
	// recovery); it runs under the lease that is left (see processAttempt),
	// so the context ends any request past it, and the Idempotency-Key lets
	// the relay drop a resend from the worker that reclaims the attempt.
	pushSendBudget = 2*pushRelayRequestTimeout + pushFinalizeMargin
	// pushRetryClaimLimit sizes a retry batch so the sweep can send each
	// attempt in it, one at a time, inside the lease.
	pushRetryClaimLimit    = int(webhookClaimLease / pushSendBudget)
	pushRelayMaxRetryAfter = 23 * time.Hour
	relayAppleSendPath     = "/v1/apple/send"
	relayFcmSendPath       = "/v1/fcm/send"
	relayModePrivateAlert  = "private_alert"

	// relayCodeIdempotencyKeyReuse is the relay's 422 code for a retry whose
	// payload differs from the one recorded under its idempotency key.
	relayCodeIdempotencyKeyReuse = "idempotency_key_reuse"
	relayCodeDeliveryUnknown     = "delivery_unknown"

	// relayTargetRecheck is how long sends to a relay that rejected the push
	// target fields omit them before trying again.
	relayTargetRecheck = time.Hour

	// relayReplacementCooldown bounds automatic re-registration after the
	// relay rejects a capability.
	relayReplacementCooldown = 15 * time.Minute
)

var errRelayReplacementCoolingDown = errors.New("push relay credential was rejected; replacement is cooling down")

func pushRetryDelay(completedAttempt int) (time.Duration, bool) {
	if completedAttempt < 1 || completedAttempt >= pushMaxAttempts {
		return 0, false
	}
	return pushRetrySchedule[completedAttempt] - pushRetrySchedule[completedAttempt-1], true
}

// Use one database clock reading for both Retry-After forms, the scheduled
// retry and the cutoff. A hint can lengthen the wait but never shorten it.
func pushRetryAt(now time.Time, deadline *time.Time, delay time.Duration, retryAfter string) *time.Time {
	delay = max(delay, parseRetryAfter(retryAfter, now))
	next := now.Add(delay)
	if delay > pushRelayMaxRetryAfter || (deadline != nil && !next.Before(*deadline)) {
		return nil
	}
	return &next
}

func terminalAPNsDeviceRejection(status int, code, message string) bool {
	if status != http.StatusUnprocessableEntity || code != "apns_rejected" {
		return false
	}
	const prefix = "APNs rejected the notification:"
	reason := strings.TrimSpace(strings.TrimPrefix(message, prefix))
	switch reason {
	case "BadDeviceToken", "InvalidToken", "DeviceTokenNotForTopic", "Unregistered", "ExpiredToken":
		return true
	default:
		return false
	}
}

// terminalFCMDeviceRejection recognizes the relay's fcm_rejected responses
// whose FCM error code means the registration token is permanently gone.
// Request-level rejections (e.g. INVALID_ARGUMENT payload complaints) keep the
// device enabled, matching the conservative APNs list above.
func terminalFCMDeviceRejection(status int, code, message string) bool {
	if status != http.StatusUnprocessableEntity || code != "fcm_rejected" {
		return false
	}
	const prefix = "FCM rejected the notification:"
	reason := strings.TrimSpace(strings.TrimPrefix(message, prefix))
	return reason == "UNREGISTERED"
}

func shouldRetireDevice(device *PushDevice, status int, response pushRelayErrorResponse) bool {
	e := response.Error
	reason := e.ProviderReason
	if reason == "" {
		reason = e.Message
	}
	// Old relays carry the reason only in the message. A new relay can
	// explicitly preserve the device even on a terminal request error.
	if e.DeviceAction != "" && e.DeviceAction != "retire" {
		return false
	}
	if device.Platform == PushPlatformAndroid {
		return terminalFCMDeviceRejection(status, e.Code, reason)
	}
	if e.InvalidatedAtMS > 0 && device.LastSeenAt != nil && device.LastSeenAt.After(time.UnixMilli(e.InvalidatedAtMS)) {
		return false
	}
	return terminalAPNsDeviceRejection(status, e.Code, reason)
}

// pushRelayTarget names the deployment and profile a push belongs to, so a
// device signed into several servers or profiles fetches its display data
// from the right one. Both are omitted when the server identity cannot be
// read, and for a relay that predates them.
type pushRelayTarget struct {
	ServerID  string `json:"server_id,omitempty"`
	ProfileID string `json:"profile_id,omitempty"`
}

type pushRelayAppleRequest struct {
	Token          string  `json:"token"`
	Environment    string  `json:"environment"`
	Topic          string  `json:"topic"`
	Mode           string  `json:"mode"`
	ServerDeviceID string  `json:"server_device_id"`
	DeliveryID     string  `json:"delivery_id"`
	CollapseID     *string `json:"collapse_id,omitempty"`
	pushRelayTarget
}

type pushRelayAppleResponse struct {
	RequestID string `json:"request_id"`
	APNsID    string `json:"apns_id"`
	Status    string `json:"status"`
}

// pushRelayFcmRequest matches the relay's /v1/fcm/send contract: no
// environment or topic — the relay's Firebase project is the boundary.
type pushRelayFcmRequest struct {
	Token          string  `json:"token"`
	Mode           string  `json:"mode"`
	ServerDeviceID string  `json:"server_device_id"`
	DeliveryID     string  `json:"delivery_id"`
	CollapseID     *string `json:"collapse_id,omitempty"`
	pushRelayTarget
}

type pushRelayErrorResponse struct {
	Error struct {
		Code            string `json:"code"`
		Message         string `json:"message"`
		RequestID       string `json:"request_id"`
		ProviderReason  string `json:"provider_reason"`
		DeviceAction    string `json:"device_action"`
		InvalidatedAtMS int64  `json:"invalidated_at_ms"`
	} `json:"error"`
}

// A refusal before ledger lookup settles only this request. A lost reply
// leaves even the first submission uncertain. A ledger answer applies to the
// whole attempt, including any earlier POST whose response was lost.
type relayEvidence uint8

const (
	relayNoLedgerAnswer relayEvidence = iota
	relayAdmissionLimited
	relayDispatchUncertain
	relayLedgerAnswer
)

type pushSendResult struct {
	claimUnavailable bool
	evidence         relayEvidence
	OK               bool
	HTTPStatus       int
	retryAfter       string
	RelayRequestID   string
	UpstreamReason   string
	Message          string
	deviceResult     *pushDeviceResult
}

type pushSender struct {
	devices             *PushDeviceRepository
	deliveries          *DeliveryRepository
	cipher              *secret.Cipher
	settings            *Settings
	client              *http.Client
	logger              *slog.Logger
	developmentRelayURL string
	now                 func() time.Time
	// serverID reads the deployment identity getServerIdentity reports.
	serverID func(context.Context) (string, error)

	// renewMu serializes credential renewal and replacement in this process;
	// lastRelayReplacement is guarded by it.
	renewMu              sync.Mutex
	lastRelayReplacement time.Time

	// targetMu guards relayWithoutTarget: per relay base URL, the time until
	// which sends omit the push target fields that relay rejected.
	targetMu           sync.Mutex
	relayWithoutTarget map[string]time.Time
}

func newPushSender(devices *PushDeviceRepository, deliveries *DeliveryRepository, cipher *secret.Cipher, settings *Settings) *pushSender {
	// Leave time beyond the Worker's 12 second budget for routing and the reply.
	client := newNotificationHTTPClient(nil, pushRelayRequestTimeout)
	return &pushSender{
		devices:             devices,
		deliveries:          deliveries,
		cipher:              cipher,
		settings:            settings,
		client:              client,
		logger:              slog.Default().With("component", "notifications.apple_push"),
		developmentRelayURL: os.Getenv("SILO_PUSH_RELAY_DEVELOPMENT_URL"),
		now:                 time.Now,
		relayWithoutTarget:  map[string]time.Time{},
	}
}

func (s *pushSender) processAttempt(ctx context.Context, attempt PushDeliveryAttempt) *PushDeliveryAttempt {
	// An old claim without an owner or outside the replay window cannot be
	// recovered, even if the administrator restores the credential.
	if attempt.relayOwner == nil || attempt.relayExpired {
		return s.finalize(ctx, attempt, PushOutcomeFailed, uncertainSend(), nil)
	}
	device, loginLive, err := s.devices.getPushDeviceByID(ctx, attempt.PushDeviceID)
	if err != nil || device == nil {
		if err == nil {
			return s.failLocally(ctx, attempt, "", "push device deleted")
		}
		if ctx.Err() == nil {
			s.logger.WarnContext(ctx, "push device lookup failed", "attempt_id", attempt.ID, "error", err)
		}
		return nil
	}
	deliveryEnabled := s.settings.ApplePushDeliveryEnabled(ctx)
	if device.Platform == PushPlatformAndroid {
		deliveryEnabled = s.settings.AndroidPushDeliveryEnabled(ctx)
	}
	if !device.Enabled || device.PushMode != PushModePrivatePush || !deliveryEnabled {
		return s.failLocally(ctx, attempt, "delivery_disabled", "push delivery disabled")
	}
	// The attempt may have been queued while the login was live; retries run for
	// half an hour after that.
	if !loginLive {
		return s.failLocally(ctx, attempt, "login_session_ended", "login session ended")
	}
	if attempt.NotificationDeliveryID != nil {
		row, err := s.deliveries.GetRowByID(ctx, *attempt.NotificationDeliveryID)
		if err != nil {
			if ctx.Err() == nil {
				s.logger.WarnContext(ctx, "push delivery lookup failed",
					"attempt_id", attempt.ID,
					"delivery_id", *attempt.NotificationDeliveryID,
					"error", err)
			}
			return nil
		}
		if row == nil {
			return s.failLocally(ctx, attempt, "delivery_missing", "delivery row missing")
		}
		// A device re-registered under another profile, or under one with the
		// same ID on another account, no longer gets the old owner's delivery.
		if row.UserID != device.UserID || row.ProfileID != device.ProfileID {
			return s.failLocally(ctx, attempt, "device_reassigned", "push device reassigned")
		}
	}

	ciphertext, aad := device.APNsTokenCiphertext, pushDeviceAPNsTokenAAD(device.ID)
	if device.Platform == PushPlatformAndroid {
		ciphertext, aad = device.FCMTokenCiphertext, pushDeviceFCMTokenAAD(device.ID)
	}
	token, err := s.cipher.Decrypt(ciphertext, aad)
	if err != nil {
		return s.failLocally(ctx, attempt, "decrypt_failed", "push token decrypt failed")
	}
	left := webhookClaimLease - time.Since(attempt.claimedAt)
	if left < pushSendBudget {
		// Too little lease left to finish the send (a long claimed batch):
		// the retry sweep reclaims the attempt once the lease runs out,
		// rather than two workers sending it.
		return nil
	}
	// Every request the send makes, credential recovery and capability
	// retries included, ends before the claim does, leaving time to record
	// the result under it.
	sendCtx, cancel := context.WithTimeout(ctx, left-pushFinalizeMargin)
	result := s.send(sendCtx, attempt, device, token)
	cancel()
	if result.claimUnavailable {
		// As with a failed device lookup, let the sweep reclaim the lease.
		return nil
	}
	if result.OK {
		return s.finalize(ctx, attempt, PushOutcomeDelivered, result, nil)
	}
	next, err := s.nextRetry(ctx, attempt, result)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.WarnContext(ctx, "push retry window lookup failed", "attempt_id", attempt.ID, "error", err)
		}
		return nil
	}
	if next != nil {
		return s.finalize(ctx, attempt, PushOutcomeRetrying, result, next)
	}
	// Once retries end, an admission failure cannot settle a previous POST.
	if result.evidence == relayDispatchUncertain || (*attempt.relayOwner != "" && result.evidence != relayLedgerAnswer) {
		result = result.asDeliveryUnknown()
	}
	return s.finalize(ctx, attempt, PushOutcomeFailed, result, nil)
}

func (s *pushSender) nextRetry(ctx context.Context, attempt PushDeliveryAttempt, result pushSendResult) (*time.Time, error) {
	delay, more := pushRetryDelay(attempt.AttemptNumber + 1)
	if !more || !retryableHTTPStatus(result.HTTPStatus) {
		return nil, nil
	}
	now, deadline, err := s.devices.pushRetryWindow(ctx, attempt.ID)
	if err != nil {
		return nil, err
	}
	return pushRetryAt(now, deadline, delay, result.retryAfter), nil
}

func (s *pushSender) failLocally(ctx context.Context, attempt PushDeliveryAttempt, reason, message string) *PushDeliveryAttempt {
	result := pushSendResult{UpstreamReason: reason, Message: message}
	// A local stop explains why we cannot replay. It cannot settle an
	// earlier submission whose response the worker never recorded.
	if attempt.relayOwner != nil && *attempt.relayOwner != "" {
		result = uncertainSend()
		result.Message = message
	}
	return s.finalize(ctx, attempt, PushOutcomeFailed, result, nil)
}

func (s *pushSender) finalize(ctx context.Context, attempt PushDeliveryAttempt, outcome string, result pushSendResult, nextRetryAt *time.Time) *PushDeliveryAttempt {
	updated, err := s.devices.FinalizePushAttempt(ctx, attempt, outcome, result, nextRetryAt)
	if err != nil && ctx.Err() == nil {
		s.logger.WarnContext(ctx, "finalize push attempt failed", "attempt_id", attempt.ID, "error", err)
	}
	return updated
}

func (s *pushSender) send(ctx context.Context, attempt PushDeliveryAttempt, device *PushDevice, token string) (result pushSendResult) {
	ctx, finishObservation := telemetry.StartDependency(ctx, "notifications", "worker", "push")
	defer func() { finishObservation(deliveryObservationError(ctx, result.OK)) }()
	credential, err := s.prepareRelayCredential(ctx)
	if err != nil {
		return pushSendResult{HTTPStatus: http.StatusServiceUnavailable, Message: err.Error(), UpstreamReason: "relay_credential_unavailable"}
	}
	target, identityKnown := s.relayTarget(ctx, device)
	owner := relayOwner(credential, device)
	if failure := s.reserveRelay(ctx, attempt, owner, device.LastSeenAt); failure != nil {
		return *failure
	}
	result = s.sendWithCapability(ctx, attempt, device, token, target, credential.RelayURL, credential.APIKey)
	if result.HTTPStatus == http.StatusUnauthorized {
		result = s.recoverSend(ctx, attempt, device, token, target, credential, owner, result)
	}
	if !identityKnown && relayRecordedOtherTarget(result) {
		// The relay may have recorded this attempt with the target the failed
		// identity lookup could not name, so a later retry can still match it.
		return pushSendResult{HTTPStatus: http.StatusServiceUnavailable, Message: "server identity unavailable", UpstreamReason: "server_identity_unavailable"}
	}
	return result
}

// The same attempt may be replayed through a renewed capability but never
// through a replacement ledger or registration. Keep only an opaque digest.
func relayOwner(c PushRelayCredential, device *PushDevice) string {
	identity := c.DeploymentID
	if identity == "" {
		identity = c.APIKey
	}
	parts := []string{c.RelayURL, identity, device.ServerDeviceID, device.APNsTokenHash,
		device.FCMTokenHash, device.APNsEnvironment, device.APNsTopic}
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(digest[:])
}

func uncertainSend() pushSendResult {
	return pushSendResult{HTTPStatus: http.StatusConflict, UpstreamReason: relayCodeDeliveryUnknown, Message: relayCodeDeliveryUnknown}
}

// The last refusal explains why replay stopped. Keep its actual HTTP status
// and request ID, but never treat it as a result for the registration.
func (result pushSendResult) asDeliveryUnknown() pushSendResult {
	if result.UpstreamReason != "" && result.UpstreamReason != relayCodeDeliveryUnknown {
		result.Message = strings.TrimSpace(result.UpstreamReason + " " + result.Message)
	}
	result.UpstreamReason = relayCodeDeliveryUnknown
	result.deviceResult = nil
	return result
}

func (s *pushSender) reserveRelay(ctx context.Context, attempt PushDeliveryAttempt, owner string, seenAt *time.Time) *pushSendResult {
	if s.devices == nil {
		return nil
	}
	if attempt.relayOwner != nil && (*attempt.relayOwner == "" || *attempt.relayOwner == owner) {
		ok, err := s.devices.bindRelay(ctx, attempt, *attempt.relayOwner, owner, seenAt)
		if err != nil {
			return &pushSendResult{claimUnavailable: true}
		}
		if ok {
			return nil
		}
	}
	result := uncertainSend()
	return &result
}

func (s *pushSender) recoverSend(ctx context.Context, attempt PushDeliveryAttempt, device *PushDevice,
	token string, target pushRelayTarget, credential PushRelayCredential, owner string, failed pushSendResult) pushSendResult {
	// A definitive rejection of the first submission releases its reservation
	// even if credential recovery fails. A 401 on replay cannot do that.
	if s.devices != nil && attempt.relayOwner != nil && *attempt.relayOwner == "" {
		if ok, err := s.devices.bindRelay(ctx, attempt, owner, "", nil); err != nil || !ok {
			return pushSendResult{claimUnavailable: true}
		}
	}
	recovered, err := s.recoverRelayCredential(ctx, credential, failed.UpstreamReason)
	if err != nil {
		if failed.UpstreamReason == relayCodeDeploymentDisabled {
			return failed
		}
		return pushSendResult{HTTPStatus: http.StatusServiceUnavailable, Message: err.Error(), UpstreamReason: "relay_credential_unavailable"}
	}
	if failure := s.reserveRelay(ctx, attempt, relayOwner(recovered, device), device.LastSeenAt); failure != nil {
		return *failure
	}
	return s.sendWithCapability(ctx, attempt, device, token, target, recovered.RelayURL, recovered.APIKey)
}

// relayTarget names this deployment and the device's profile. A delivery's
// profile is the device's: processAttempt refuses a reassigned device. The
// target is all or nothing, and each part must meet the relay's 1-128
// character rule: the relay answers an empty or oversized one with 400
// invalid_field, which would fail every push. Without a target the push still
// goes out and the device falls back to its active server and profile, as it
// does for an older server. identityKnown is false only when the identity
// lookup failed, so a later send may name a target this one could not.
func (s *pushSender) relayTarget(ctx context.Context, device *PushDevice) (target pushRelayTarget, identityKnown bool) {
	if s.serverID == nil {
		return pushRelayTarget{}, true
	}
	serverID, err := s.serverID(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.WarnContext(ctx, "push sent without its server identity", "error", err)
		}
		return pushRelayTarget{}, false
	}
	if !relayTargetID(serverID) || !relayTargetID(device.ProfileID) {
		return pushRelayTarget{}, true
	}
	return pushRelayTarget{ServerID: serverID, ProfileID: device.ProfileID}, true
}

// relayTargetID applies the relay's opaque-ID length rule in bytes, which is
// never fewer than the UTF-16 units the relay counts.
func relayTargetID(id string) bool {
	return id != "" && len(id) <= 128 && strings.TrimSpace(id) == id && utf8.ValidString(id)
}

// Production settings support a single SELECT for the whole credential.
// Per-key caches can mix the old deployment ID with a replacement capability.
func (s *pushSender) relaySnapshot(ctx context.Context) (PushRelayCredential, error) {
	reader, ok := s.settings.reader.(interface {
		GetMany(context.Context, ...string) (map[string]string, error)
	})
	if !ok {
		return LoadPushRelayCredential(ctx, s.settings), nil
	}
	values, err := reader.GetMany(ctx, SettingPushRelayURL, SettingPushRelayDeploymentID,
		SettingPushRelayAPIKey, SettingPushRelayExpiresAt, SettingPushRelayKeyPrefix, SettingPushRelayReregister)
	if err != nil {
		return PushRelayCredential{}, err
	}
	return credentialFromValues(values), nil
}

func (s *pushSender) prepareRelayCredential(ctx context.Context) (PushRelayCredential, error) {
	s.renewMu.Lock()
	defer s.renewMu.Unlock()
	current, err := s.relaySnapshot(ctx)
	if err != nil {
		return PushRelayCredential{}, err
	}
	relayURL, err := NormalizePushRelayURL(current.RelayURL, s.developmentRelayURL)
	if err != nil {
		return PushRelayCredential{}, err
	}
	current.RelayURL = relayURL
	// An administrator's clear, or a relay that disabled this deployment,
	// parks the credential behind an explicit re-register; first-use
	// registration must not undo that decision.
	if current.Parked() {
		return PushRelayCredential{}, ErrRelayReregistrationRequired
	}
	// Older servers parked a capability the relay rejected while keeping it
	// stored. Heal that state instead of waiting for an administrator.
	if current.ReregistrationRequired {
		return s.replaceRejectedRelayCredentialLocked(ctx, current, "parked_by_older_server")
	}
	// Delivery is on by default, so the first send on a server that has never
	// registered self-registers with the relay instead of failing. Legacy
	// pre-capability keys take the same path.
	if current.APIKey == "" || IsLegacyPushRelayKey(current.APIKey) {
		return s.registerRelayCredential(ctx, relayURL)
	}
	if RelayCredentialNeedsRenewal(s.now(), current.ExpiresAt, current.DeploymentID) {
		result, err := RenewRelayCredential(ctx, s.settings, s.client, current)
		if err == nil {
			return s.adoptStoredRelayCredential(result.Credential)
		}
		if code, rejected := relayCredentialRejection(err); rejected {
			return s.handleRelayRejectionLocked(ctx, current, code)
		}
		// A proactive refresh must not suppress delivery while the current
		// capability is still valid. Reactive token_expired handling remains the
		// final safety net once its actual expiry is reached.
		if s.now().Before(current.ExpiresAt) {
			return current, nil
		}
		return PushRelayCredential{}, err
	}
	return current, nil
}

// registerRelayCredential provisions the relay credential on first use. If
// another replica or the admin endpoint won the race, the stored credential
// is returned instead and its own relay origin is kept: a capability only
// works against the relay that issued it.
func (s *pushSender) registerRelayCredential(ctx context.Context, relayURL string) (PushRelayCredential, error) {
	result, registered, err := RegisterRelayCredentialIfAbsent(ctx, s.settings, s.client, relayURL, false)
	if err != nil {
		return PushRelayCredential{}, err
	}
	credential := result.Credential
	if !registered {
		if credential.ReregistrationRequired || credential.APIKey == "" {
			// An administrator cleared the relay while this registration was
			// in flight; the clear wins.
			return PushRelayCredential{}, ErrRelayReregistrationRequired
		}
		storedURL, err := NormalizePushRelayURL(credential.RelayURL, s.developmentRelayURL)
		if err != nil {
			return PushRelayCredential{}, err
		}
		credential.RelayURL = storedURL
	}
	return credential, nil
}

// recoverRelayCredential answers a relay 401 for the capability that was just
// sent: an expired capability is renewed, and any other rejection is healed
// by registering a fresh deployment.
func (s *pushSender) recoverRelayCredential(ctx context.Context, failed PushRelayCredential, code string) (PushRelayCredential, error) {
	s.renewMu.Lock()
	defer s.renewMu.Unlock()

	current, err := s.relaySnapshot(ctx)
	if err != nil {
		return PushRelayCredential{}, err
	}
	if current.Parked() {
		return PushRelayCredential{}, ErrRelayReregistrationRequired
	}
	relayURL, err := NormalizePushRelayURL(current.RelayURL, s.developmentRelayURL)
	if err != nil {
		return PushRelayCredential{}, err
	}
	current.RelayURL = relayURL
	// Another sender may have renewed or replaced the capability while this
	// goroutine waited for the lock.
	if current.APIKey != "" && current.APIKey != failed.APIKey && !current.ReregistrationRequired {
		return current, nil
	}
	if code != relayCodeTokenExpired {
		return s.handleRelayRejectionLocked(ctx, current, code)
	}
	result, err := RenewRelayCredential(ctx, s.settings, s.client, current)
	if err == nil {
		return s.adoptStoredRelayCredential(result.Credential)
	}
	if rejectionCode, rejected := relayCredentialRejection(err); rejected {
		// Past the renewal grace, or no longer the relay's current
		// generation: the old identity cannot be renewed.
		return s.handleRelayRejectionLocked(ctx, current, rejectionCode)
	}
	return PushRelayCredential{}, err
}

// handleRelayRejectionLocked parks a deployment the relay disabled and
// replaces any other rejected capability. Callers hold renewMu.
func (s *pushSender) handleRelayRejectionLocked(ctx context.Context, current PushRelayCredential, code string) (PushRelayCredential, error) {
	if code == relayCodeDeploymentDisabled {
		stored, parked, err := parkRelayCredential(ctx, s.settings, current)
		if err != nil {
			return PushRelayCredential{}, err
		}
		if !parked {
			return s.adoptStoredRelayCredential(stored)
		}
		s.logger.ErrorContext(ctx, "push relay disabled this deployment; register again from the admin settings to resume push delivery",
			"deployment_id", current.DeploymentID)
		return PushRelayCredential{}, ErrRelayReregistrationRequired
	}
	return s.replaceRejectedRelayCredentialLocked(ctx, current, code)
}

// adoptStoredRelayCredential returns the credential another writer stored
// while this one was deciding, keeping its own relay origin: a capability only
// works against the relay that issued it. A clear wins.
func (s *pushSender) adoptStoredRelayCredential(stored PushRelayCredential) (PushRelayCredential, error) {
	if stored.Parked() || stored.APIKey == "" {
		return PushRelayCredential{}, ErrRelayReregistrationRequired
	}
	storedURL, err := NormalizePushRelayURL(stored.RelayURL, s.developmentRelayURL)
	if err != nil {
		return PushRelayCredential{}, err
	}
	stored.RelayURL = storedURL
	return stored, nil
}

// replaceRejectedRelayCredentialLocked registers a new deployment in place of
// a rejected capability, at most once per cooldown per process so a relay
// that rejects fresh credentials too is not hammered. Callers hold renewMu.
func (s *pushSender) replaceRejectedRelayCredentialLocked(ctx context.Context, current PushRelayCredential, code string) (PushRelayCredential, error) {
	now := s.now()
	if !s.lastRelayReplacement.IsZero() && now.Sub(s.lastRelayReplacement) < relayReplacementCooldown {
		return PushRelayCredential{}, errRelayReplacementCoolingDown
	}
	s.lastRelayReplacement = now
	result, replaced, err := replaceRejectedRelayCredential(ctx, s.settings, s.client, current.RelayURL, current.APIKey)
	if err != nil {
		s.logger.WarnContext(ctx, "push relay rejected the stored capability and registering a replacement failed",
			"deployment_id", current.DeploymentID, "relay_code", code, "error", err)
		return PushRelayCredential{}, err
	}
	credential := result.Credential
	if !replaced {
		return s.adoptStoredRelayCredential(credential)
	}
	s.logger.WarnContext(ctx, "push relay rejected the stored capability; registered a new deployment",
		"previous_deployment_id", current.DeploymentID, "deployment_id", credential.DeploymentID, "relay_code", code)
	return credential, nil
}

// relayCredentialRejection reports the relay's code when it refused a
// credential request with 401.
func relayCredentialRejection(err error) (string, bool) {
	relayErr, ok := errors.AsType[RelayCredentialError](err)
	if !ok || relayErr.Status != http.StatusUnauthorized {
		return "", false
	}
	return relayErr.Code, true
}

// sendWithCapability posts one attempt to the relay. A relay that predates
// the push target fields rejects them before it records the idempotency key,
// so the attempt is resent once without them under the same key, and later
// sends to that relay omit them for relayTargetRecheck.
//
// Only that rejection (400 unexpected_field naming a target field) may mark a
// relay as lacking them.
//
// The fields are part of the relay's idempotency hash, and nothing records
// which choice an attempt was first sent with: an earlier server version,
// another replica, or a send inside relayTargetRecheck may have made the
// other one. The relay answers a retry that differs with 422
// idempotency_key_reuse, so the attempt is resent once with the other choice,
// which the relay replays or resumes instead of delivering again.
func (s *pushSender) sendWithCapability(ctx context.Context, attempt PushDeliveryAttempt, device *PushDevice, token string, target pushRelayTarget, relayURL, apiKey string) pushSendResult {
	sent := target
	if sent != (pushRelayTarget{}) && s.relayLacksTarget(relayURL) {
		sent = pushRelayTarget{}
	}
	result := s.postRelay(ctx, attempt, device, token, sent, relayURL, apiKey)
	switch {
	case sent != (pushRelayTarget{}) && relayRejectedTarget(result):
		s.markRelayLacksTarget(relayURL)
		s.logger.InfoContext(ctx, "push relay does not accept server_id and profile_id yet; sending without them")
		return s.postRelay(ctx, attempt, device, token, pushRelayTarget{}, relayURL, apiKey)
	case relayRecordedOtherTarget(result) && attempt.relayOwner != nil && *attempt.relayOwner == "":
		// A stored payload contradicts the fresh claim. A second POST could
		// be refused before lookup and mistakenly free that existing key.
		return result.asDeliveryUnknown()
	case target != (pushRelayTarget{}) && relayRecordedOtherTarget(result):
		other := pushRelayTarget{}
		if sent == (pushRelayTarget{}) {
			other = target
		}
		// A relay that refuses the fields never recorded them, so its answer
		// says nothing about the payload the 422 was about.
		if retry := s.postRelay(ctx, attempt, device, token, other, relayURL, apiKey); !relayRejectedTarget(retry) {
			return retry
		}
	}
	return result
}

func (s *pushSender) markRelayLacksTarget(relayURL string) {
	s.targetMu.Lock()
	defer s.targetMu.Unlock()
	s.relayWithoutTarget[relayURL] = s.now().Add(relayTargetRecheck)
}

func (s *pushSender) relayLacksTarget(relayURL string) bool {
	s.targetMu.Lock()
	defer s.targetMu.Unlock()
	return s.now().Before(s.relayWithoutTarget[relayURL])
}

// relayRejectedTarget recognizes an older relay's strict-field rejection of
// a push target field. Every other 400 keeps its ordinary handling.
func relayRejectedTarget(result pushSendResult) bool {
	if result.HTTPStatus != http.StatusBadRequest || result.UpstreamReason != "unexpected_field" {
		return false
	}
	field := strings.TrimSpace(strings.TrimPrefix(result.Message, "unexpected field:"))
	return field == "server_id" || field == "profile_id"
}

// relayRecordedOtherTarget recognizes the relay refusing a retry whose payload
// differs from the one it recorded under the attempt's idempotency key.
func relayRecordedOtherTarget(result pushSendResult) bool {
	return result.HTTPStatus == http.StatusUnprocessableEntity && result.UpstreamReason == relayCodeIdempotencyKeyReuse
}

func (s *pushSender) postRelay(ctx context.Context, attempt PushDeliveryAttempt, device *PushDevice, token string, target pushRelayTarget, relayURL, apiKey string) pushSendResult {
	deliveryID := attempt.ID
	if attempt.NotificationDeliveryID != nil {
		deliveryID = *attempt.NotificationDeliveryID
	}
	collapseID := deliveryID
	sendPath := relayAppleSendPath
	var payload any = pushRelayAppleRequest{
		Token:           token,
		Environment:     device.APNsEnvironment,
		Topic:           device.APNsTopic,
		Mode:            relayModePrivateAlert,
		ServerDeviceID:  device.ServerDeviceID,
		DeliveryID:      deliveryID,
		CollapseID:      &collapseID,
		pushRelayTarget: target,
	}
	if device.Platform == PushPlatformAndroid {
		sendPath = relayFcmSendPath
		payload = pushRelayFcmRequest{
			Token:           token,
			Mode:            relayModePrivateAlert,
			ServerDeviceID:  device.ServerDeviceID,
			DeliveryID:      deliveryID,
			CollapseID:      &collapseID,
			pushRelayTarget: target,
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return pushSendResult{Message: "relay payload build failed", UpstreamReason: "payload_build_failed"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, relayURL+sendPath, bytes.NewReader(body))
	if err != nil {
		return pushSendResult{Message: "invalid push relay URL", UpstreamReason: "invalid_relay_url"}
	}
	if req.URL.Scheme != schemeHTTPS {
		return pushSendResult{Message: "invalid push relay URL", UpstreamReason: "invalid_relay_url"}
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Silo-Push/1.0")
	// One logical delivery attempt keeps the same key across every transport
	// retry. The relay can then distinguish a safe retry from a new delivery and
	// refuse to resend an ambiguous APNs outcome.
	req.Header.Set("Idempotency-Key", attempt.ID)
	// net/http may transparently replay a rewindable POST with this header.
	// A refusal of that replay would say nothing about the first dispatch.
	req.GetBody = nil

	resp, err := s.client.Do(req)
	if err != nil {
		return pushSendResult{evidence: relayDispatchUncertain, Message: classifyWebhookError(err), UpstreamReason: "relay_unreachable"}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var parsed pushRelayAppleResponse
		_ = json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&parsed)
		if parsed.RequestID == "" {
			parsed.RequestID = resp.Header.Get("X-Request-ID")
		}
		return pushSendResult{
			OK:             true,
			evidence:       relayLedgerAnswer,
			HTTPStatus:     resp.StatusCode,
			RelayRequestID: parsed.RequestID,
			deviceResult:   &pushDeviceResult{device: device},
		}
	}

	return relaySendFailure(resp, device)
}

// The relay can reject a request before it reaches the deployment object.
// Only specific status and error code pairs identify a ledger response.
func relaySendFailure(resp *http.Response, device *PushDevice) pushSendResult {
	var parsed pushRelayErrorResponse
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil || json.Unmarshal(data, &parsed) != nil {
		parsed = pushRelayErrorResponse{}
	}
	code := parsed.Error.Code
	if code == "" {
		code = fmt.Sprintf("http_%d", resp.StatusCode)
	}
	message := parsed.Error.Message
	if message == "" {
		message = http.StatusText(resp.StatusCode)
	}
	if message == "" {
		message = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	result := pushSendResult{
		HTTPStatus:     resp.StatusCode,
		retryAfter:     resp.Header.Get("Retry-After"),
		RelayRequestID: parsed.Error.RequestID,
		UpstreamReason: code,
		Message:        strings.TrimSpace(message),
	}
	// Only the relay's provider rejection for this platform describes a
	// failed delivery to this registration. Limits and outages do not.
	rejected := "apns_rejected"
	if device.Platform == PushPlatformAndroid {
		rejected = "fcm_rejected"
	}
	switch {
	case resp.StatusCode == http.StatusUnprocessableEntity && code == rejected:
		result.evidence = relayLedgerAnswer
		result.deviceResult = &pushDeviceResult{device: device, code: code, disable: shouldRetireDevice(device, resp.StatusCode, parsed)}
	case resp.StatusCode == http.StatusConflict && code == relayCodeDeliveryUnknown,
		resp.StatusCode == http.StatusTooManyRequests && code == "upstream_rate_limited",
		resp.StatusCode == http.StatusBadGateway && code == "upstream_auth_error",
		resp.StatusCode == http.StatusServiceUnavailable && code == "upstream_unavailable":
		result.evidence = relayLedgerAnswer
	case resp.StatusCode == http.StatusTooManyRequests && (code == "ingress_rate_limited" ||
		code == "deployment_rate_limited" || code == "device_rate_limited"):
		result.evidence = relayAdmissionLimited
	case resp.StatusCode == http.StatusRequestTimeout, resp.StatusCode == http.StatusTooEarly, resp.StatusCode >= 500:
		result.evidence = relayDispatchUncertain
	default:
		result.evidence = relayNoLedgerAnswer
	}
	return result
}

// PushDispatcher implements the channel Dispatcher interface for Apple push
// on top of the shared channelDispatcher core, with the retry/recovery sweep
// integrated.
type PushDispatcher struct {
	core channelDispatcher[PushDeliveryAttempt]
}

func newPushDispatcher(sender *pushSender) *PushDispatcher {
	return &PushDispatcher{core: channelDispatcher[PushDeliveryAttempt]{
		channel:      "apple push",
		queue:        make(chan string, pushDispatchQueue),
		logger:       slog.Default().With("component", "notifications.apple_push.dispatch"),
		claimPending: sender.devices.ClaimPendingPushForDelivery,
		process: func(ctx context.Context, attempt PushDeliveryAttempt) {
			sender.processAttempt(ctx, attempt)
		},
		// The dispatcher claims attempts for every platform; processAttempt
		// applies the per-platform delivery toggle to each device.
		enabled:    sender.settings.PushDeliveryEnabled,
		claimDue:   sender.devices.ClaimDuePushAttempts,
		claimLimit: pushRetryClaimLimit,
	}}
}

// Dispatch queues the delivery's Apple push attempts for immediate send.
func (d *PushDispatcher) Dispatch(_ context.Context, delivery DeliveryRow) error {
	if d == nil {
		return nil
	}
	d.core.dispatch(delivery.ID)
	return nil
}

// Run consumes the dispatch queue and the retry/recovery sweep until ctx is
// canceled.
func (d *PushDispatcher) Run(ctx context.Context) {
	d.core.run(ctx)
}

type ApplePushTestResult struct {
	AttemptID      string
	PushDeviceID   string
	ServerDeviceID string
	// DeliveryID is the notification the test carried; empty when the
	// profile had none.
	DeliveryID     string
	Outcome        string
	RelayRequestID string
	UpstreamStatus *int
	UpstreamReason string
	FailureMessage string
}

func (s *System) SendApplePushTest(ctx context.Context, userID int, profileID, serverDeviceID string) (*ApplePushTestResult, error) {
	return s.sendPushTest(ctx, PushPlatformApple, userID, profileID, serverDeviceID)
}

func (s *System) SendAndroidPushTest(ctx context.Context, userID int, profileID, serverDeviceID string) (*ApplePushTestResult, error) {
	return s.sendPushTest(ctx, PushPlatformAndroid, userID, profileID, serverDeviceID)
}

func (s *System) sendPushTest(ctx context.Context, platform string, userID int, profileID, serverDeviceID string) (*ApplePushTestResult, error) {
	if s == nil || s.pushDeviceRepo == nil || s.pushSender == nil {
		return nil, ErrPushDeliveryUnavailable
	}
	deliveryEnabled := s.Settings.ApplePushDeliveryEnabled(ctx)
	if platform == PushPlatformAndroid {
		deliveryEnabled = s.Settings.AndroidPushDeliveryEnabled(ctx)
	}
	if !deliveryEnabled {
		return nil, ErrPushDeliveryUnavailable
	}
	// No relay-credential gate here: a test push on a fresh install goes
	// through the same first-use registration as an ordinary delivery.
	attempt, device, err := s.pushDeviceRepo.EnqueueTestAttempt(ctx, platform, userID, profileID, serverDeviceID)
	if err != nil {
		return nil, err
	}
	claimed, err := s.pushDeviceRepo.ClaimPushAttemptByID(ctx, attempt.ID)
	if err != nil {
		return nil, err
	}
	if len(claimed) != 1 {
		return nil, fmt.Errorf("push test attempt was not claimable")
	}
	updated := s.pushSender.processAttempt(ctx, claimed[0])
	if updated == nil {
		updated, _ = s.pushDeviceRepo.GetPushAttempt(ctx, attempt.ID)
	}
	if updated == nil {
		return nil, fmt.Errorf("push test attempt disappeared")
	}
	result := &ApplePushTestResult{
		AttemptID:      updated.ID,
		PushDeviceID:   updated.PushDeviceID,
		ServerDeviceID: device.ServerDeviceID,
		Outcome:        updated.Outcome,
		UpstreamStatus: updated.UpstreamStatus,
	}
	if updated.NotificationDeliveryID != nil {
		result.DeliveryID = *updated.NotificationDeliveryID
	}
	if updated.RelayRequestID != nil {
		result.RelayRequestID = *updated.RelayRequestID
	}
	if updated.UpstreamReason != nil {
		result.UpstreamReason = *updated.UpstreamReason
	}
	if updated.FailureMessage != nil {
		result.FailureMessage = *updated.FailureMessage
	}
	return result, nil
}
