package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/danielgtaylor/huma/v2"
	chimw "github.com/go-chi/chi/v5/middleware"
)

// ProblemTypeOrigin is the project-controlled documentation origin every
// problem `type` URI lives under. The final path segment of a type URI is the
// machine-readable problem identifier (docs/architecture/api-contract.md,
// "Problem Details").
const (
	ProblemTypeOrigin     = "https://siloserver.org/docs/api/v2/problems/"
	codeUnsupportedSource = "unsupported_source"
)

// External sign-in problem types (docs/architecture/external-sign-in.md).
// account_required: the provider admitted the person, but the server has no
// account for them and does not create one.
var (
	TypeNotPermitted            = ProblemType{"not_permitted", http.StatusForbidden, "Not permitted"}
	TypeAccountRequired         = ProblemType{"account_required", http.StatusForbidden, "Account required"}
	TypeLocalLoginDisabled      = ProblemType{"local_login_disabled", http.StatusForbidden, "Local password sign-in disabled"}
	TypeProviderPasswordExpired = ProblemType{"password_expired", http.StatusForbidden, "Password expired"}
	TypeEmailInUse              = ProblemType{"email_in_use", http.StatusConflict, "Email in use"}
	TypeIdentityLinkedElsewhere = ProblemType{"identity_linked_elsewhere", http.StatusConflict, "Identity linked elsewhere"}
	TypeProviderAlreadyEnabled  = ProblemType{"provider_already_enabled", http.StatusConflict, "Provider already enabled"}
	TypeBreakGlassRequired      = ProblemType{"break_glass_required", http.StatusConflict, "Break-glass account required"}
	TypeLastSignInMethod        = ProblemType{"last_sign_in_method", http.StatusConflict, "Last sign-in method"}
	TypeProviderUnavailable     = ProblemType{"provider_unavailable", http.StatusServiceUnavailable, "Provider unavailable"}
	// Directory linking (linkAccountIdentityWithCredentials) refusals.
	TypeAccountDisabled       = ProblemType{"account_disabled", http.StatusForbidden, "Account disabled"}
	TypeLocalPasswordRequired = ProblemType{"local_password_required", http.StatusConflict, "Local password required"}
	TypeAlreadyLinked         = ProblemType{"already_linked", http.StatusConflict, "Already linked"}
	// TypeNetworkIdentityRequired: a network identity sign-in or link came
	// in on another address than the provider's overlay listener, so there
	// is no overlay peer to sign in.
	TypeNetworkIdentityRequired = ProblemType{"network_identity_required", http.StatusForbidden, "Network identity required"}
	// TypeInvalidGrant is an OAuth completion code redeemed with a PKCE
	// verifier that does not fit it (RFC 6749 invalid_grant).
	TypeInvalidGrant = ProblemType{"invalid_grant", http.StatusBadRequest, "Invalid grant"}
)

// TypeSignInProviderRequired: local password sign-in cannot be turned off
// while no OIDC or LDAP sign-in provider is on, since only break-glass
// admins could still sign in.
var TypeSignInProviderRequired = ProblemType{"sign_in_provider_required", http.StatusConflict, "Sign-in provider required"}

// TypePreparedFileExpired: a finished download's prepared file was cleaned up
// from the server. The client keeps its copy and calls prepareDownloadAgain
// before fetching the file again.
var TypePreparedFileExpired = ProblemType{"prepared_file_expired", http.StatusConflict, "Prepared file expired"}

// TypeDeviceBindingMismatch: a poll of a device sign-in request started with
// a session binding did not carry the secret the binding was made from
// (docs/architecture/device-login.md, "Session binding").
var TypeDeviceBindingMismatch = ProblemType{"device_binding_mismatch", http.StatusForbidden, "Device binding mismatch"}

// TypeRestoreSetChanged: a restore request carries a digest the backup's
// restore set no longer has; preview the backup again.
var TypeRestoreSetChanged = ProblemType{"restore_set_changed", http.StatusConflict, "Restore set changed"}

// TypeBackupUnauthenticated: this server cannot authenticate the backup's
// manifest (another SECRET_KEY, or a build that did not record what checking
// it needs), so it reads the backup only with the admin's confirmation
// (accept_unauthenticated).
var TypeBackupUnauthenticated = ProblemType{"backup_unauthenticated", http.StatusConflict, "Backup not authenticated"}

// TypeNodeDeploymentManaged: the API servers' deployment configuration
// (SILO_TRANSCODE_NODES) owns this transcode node, so its key cannot be issued
// and its row cannot be deleted here. Remove it from that configuration and
// restart the API servers first.
var TypeNodeDeploymentManaged = ProblemType{"node_deployment_managed", http.StatusConflict, "Node managed by deployment configuration"}

// What a live TV session answers beside the shared types. A stream limit
// names which limit in errors[0].code (livetv.LimitScope): source, server,
// account, conversion_off, conversion_limit or conversion_too_slow.
var (
	TypeTVStreamLimitReached = ProblemType{"tv_stream_limit_reached", http.StatusConflict, "TV stream limit reached"}
	TypeTVSessionEnded       = ProblemType{"tv_session_ended", http.StatusGone, "TV session ended"}
	TypeTVUnsupportedSource  = ProblemType{"tv_unsupported_source", http.StatusUnprocessableEntity, "TV source unsupported"}
	TypeTVEpochRetired       = ProblemType{"tv_epoch_retired", http.StatusGone, "TV epoch retired"}
	TypeTVSourceRefused      = ProblemType{"tv_source_refused", http.StatusUnprocessableEntity, "TV source refused"}
	TypeTVStreamStopped      = ProblemType{"tv_stream_stopped", http.StatusConflict, "TV stream stopped"}
)

// App key sign-in refusals (docs/architecture/app-keys.md, "Problems").
var (
	// TypeChallengeInvalid: the challenge a signed request names is unknown,
	// already used or expired. Ask for a new one.
	TypeChallengeInvalid = ProblemType{"challenge_invalid", http.StatusUnauthorized, "Challenge invalid"}
	// TypeSignatureInvalid: the signed request did not verify: a bad
	// signature, a key this server doesn't hold or holds revoked, the wrong
	// purpose or server_id, or a time outside iat and exp.
	TypeSignatureInvalid = ProblemType{"signature_invalid", http.StatusUnauthorized, "Signature invalid"}
	// TypeOriginMismatch: the signed origin is one this server knows to be
	// wrong for the address the request arrived on.
	TypeOriginMismatch = ProblemType{"origin_mismatch", http.StatusForbidden, "Origin mismatch"}
	// TypeKeyDenied: an administrator denied this device key, or it waited
	// for approval too long.
	TypeKeyDenied = ProblemType{"key_denied", http.StatusForbidden, "Device key denied"}
	// TypeProviderSignInRequired: the request needs the person to sign in
	// through the server's sign-in provider first; after that it works.
	TypeProviderSignInRequired = ProblemType{"provider_sign_in_required", http.StatusConflict, "Provider sign-in required"}
	// TypeRecentSignInRequired: the session can't make this change as it was
	// signed in (too long ago, or approved in a way that doesn't qualify); the
	// person signs in again as the detail says and repeats it soon after.
	TypeRecentSignInRequired = ProblemType{"recent_sign_in_required", http.StatusForbidden, "Recent sign-in required"}
	// TypeAppGrantInvalid: the grant another app presented was already used, is
	// for another server or address, does not verify by the
	// account's live person key, or names an administrator's or disabled
	// account.
	TypeAppGrantInvalid = ProblemType{"app_grant_invalid", http.StatusForbidden, "App grant invalid"}
	// TypeAppGrantExpired: the grant's own exp has passed. A clock that is
	// wrong where the grant was signed shows up here.
	TypeAppGrantExpired = ProblemType{"app_grant_expired", http.StatusForbidden, "App grant expired"}
	// TypeAppCodeInvalid: the app code is unknown, already redeemed or
	// expired, or what it was for can no longer be done (its invitation was
	// revoked, replaced or accepted, or the session that made it ended).
	TypeAppCodeInvalid = ProblemType{"app_code_invalid", http.StatusNotFound, "App code invalid"}
)

// The two enrollment refusals that need their own client behavior: show the
// device limit, or make a new node key and enroll again.
var (
	TypeDirectDeviceLimit     = ProblemType{"direct_device_limit", http.StatusConflict, "Direct device limit"}
	TypeDirectNodeKeyConflict = ProblemType{"direct_node_key_conflict", http.StatusConflict, "Direct node key conflict"}
)

// Watch Party guest refusals.
var (
	// TypeWatchPartyInviteInvalid is the one answer for an invite that is
	// unknown, expired, revoked, already used or whose party ended, so the
	// answer tells a guesser nothing.
	TypeWatchPartyInviteInvalid = ProblemType{"watch_party_invite_invalid", http.StatusNotFound, "Watch Party invitation invalid"}
	// TypeWatchPartyGuestEnded: the guest's seat ended, for the problem's
	// reason. The client drops its pass.
	TypeWatchPartyGuestEnded = ProblemType{"watch_party_guest_ended", http.StatusGone, "Watch Party guest ended"}
	// TypeWatchPartyGuestLimit: the party has as many guests and unused
	// invites as the server allows.
	TypeWatchPartyGuestLimit = ProblemType{"watch_party_guest_limit", http.StatusConflict, "Watch Party guest limit"}
	// TypeWatchPartyGuestNotReady: the host is not playing the selection the
	// guest asked for. The client starts again once the party's can_start is true.
	TypeWatchPartyGuestNotReady = ProblemType{"watch_party_guest_not_ready", http.StatusConflict, "Watch Party not ready"}
)

// ProblemType is one entry of the shared problem catalog.
type ProblemType struct {
	// ID is the stable identifier and the final path segment of the type URI.
	ID string
	// Status is the HTTP status the type always uses.
	Status int
	// Title is the short summary fixed for the type.
	Title string
}

// URI is the stable `type` member.
func (t ProblemType) URI() string { return ProblemTypeOrigin + t.ID }

// The shared type catalog. Domain-specific types are added only when a client
// needs distinct corrective behavior.
var (
	TypePlaybackInstallationChanged = ProblemType{"installation_changed", http.StatusConflict, "Playback installation changed"}
	TypePlaybackSessionEnded        = ProblemType{"playback_session_ended", http.StatusGone, "Playback session ended"}
	// TypePlaybackSessionPausedTimeout is the end of a session the server
	// stopped after it stayed paused too long, for a client that advertised
	// paused_timeout_v1; it leaves the player with its own notice.
	TypePlaybackSessionPausedTimeout = ProblemType{handlers.PlaybackCodeSessionPausedTimeout, http.StatusGone, "Playback session paused too long"}
	// TypePlaybackTransportSuperseded: a media request from a playlist whose
	// transport a replan replaced. The session lives on; play the current plan.
	TypePlaybackTransportSuperseded = ProblemType{playback.TransportSupersededCode, http.StatusNotFound, "Playback transport superseded"}
	TypePlaybackProgressConflict    = ProblemType{handlers.PlaybackCodeProgressConflict, http.StatusConflict, "Playback progress conflict"}
	TypeDeviceLoginExpired          = ProblemType{"device_login_expired", http.StatusGone, "Device login expired"}
	TypeNodePairingClosed           = ProblemType{"node_pairing_closed", http.StatusGone, "Node pairing closed"}
	TypeUnsupportedSource           = ProblemType{codeUnsupportedSource, http.StatusGone, "Unsupported source"}
	TypeSyncResetRequired           = ProblemType{"sync_reset_required", http.StatusConflict, "Progress reset required"}
	TypeSnapshotRequestConflict     = ProblemType{"snapshot_request_conflict", http.StatusConflict, "Snapshot request conflict"}
	TypeProgressSnapshotTooLarge    = ProblemType{"progress_snapshot_too_large", http.StatusRequestEntityTooLarge, "Progress snapshot too large"}

	TypeMalformedRequest                              = ProblemType{"malformed_request", http.StatusBadRequest, "Malformed request"}
	TypeInvalidCursor                                 = ProblemType{"invalid_cursor", http.StatusBadRequest, "Invalid cursor"}
	TypeAuthenticationRequired                        = ProblemType{"authentication_required", http.StatusUnauthorized, "Authentication required"}
	TypeInvalidToken                                  = ProblemType{"invalid_token", http.StatusUnauthorized, "Invalid token"}
	TypeSessionExpired                                = ProblemType{"session_expired", http.StatusUnauthorized, "Session expired"}
	TypeTokenRefreshRequired                          = ProblemType{"token_refresh_required", http.StatusUnauthorized, "Token refresh required"}
	TypePermissionDenied                              = ProblemType{"permission_denied", http.StatusForbidden, "Permission denied"}
	TypeProfileVerificationRequired                   = ProblemType{"profile_verification_required", http.StatusForbidden, "Profile verification required"}
	TypeMainProfileRequired                           = ProblemType{"main_profile_required", http.StatusForbidden, "Main profile required"}
	TypePushInstallationKeyMismatch                   = ProblemType{"push_installation_key_mismatch", http.StatusForbidden, "Push installation key mismatch"}
	TypePasswordChangeRequired                        = ProblemType{"password_change_required", http.StatusForbidden, "Password change required"}
	TypeNotFound                                      = ProblemType{"not_found", http.StatusNotFound, "Not found"}
	TypeMethodNotAllowed                              = ProblemType{"method_not_allowed", http.StatusMethodNotAllowed, "Method not allowed"}
	TypeNotAcceptable                                 = ProblemType{"not_acceptable", http.StatusNotAcceptable, "Not acceptable"}
	TypeRequestTimeout                                = ProblemType{"request_timeout", http.StatusRequestTimeout, "Request timeout"}
	TypeConflict                                      = ProblemType{"conflict", http.StatusConflict, "Conflict"}
	TypeIdempotencyConflict                           = ProblemType{"idempotency_conflict", http.StatusConflict, "Idempotency conflict"}
	TypeJobNotCancelable                              = ProblemType{"job_not_cancelable", http.StatusConflict, "Job not cancelable"}
	TypeCapabilityDisabled                            = ProblemType{"capability_disabled", http.StatusConflict, "Capability disabled"}
	TypeCapabilityNotConfigured                       = ProblemType{"capability_not_configured", http.StatusConflict, "Capability not configured"}
	TypePreconditionFailed                            = ProblemType{"precondition_failed", http.StatusPreconditionFailed, "Precondition failed"}
	TypePayloadTooLarge                               = ProblemType{"payload_too_large", http.StatusRequestEntityTooLarge, "Payload too large"}
	TypeRangeNotSatisfiable                           = ProblemType{"range_not_satisfiable", http.StatusRequestedRangeNotSatisfiable, "Range not satisfiable"}
	TypeUnsupportedMediaType                          = ProblemType{"unsupported_media_type", http.StatusUnsupportedMediaType, "Unsupported media type"}
	TypeValidationFailed                              = ProblemType{"validation_failed", http.StatusUnprocessableEntity, "Validation failed"}
	TypePreconditionRequired                          = ProblemType{"precondition_required", http.StatusPreconditionRequired, "Precondition required"}
	TypeRateLimited                                   = ProblemType{"rate_limited", http.StatusTooManyRequests, "Rate limited"}
	TypeInternalError                                 = ProblemType{"internal_error", http.StatusInternalServerError, "Internal error"}
	TypeCapabilityUnsupported                         = ProblemType{"capability_unsupported", http.StatusNotImplemented, "Capability unsupported"}
	TypeDependencyUnavailable                         = ProblemType{"dependency_unavailable", http.StatusServiceUnavailable, "Dependency unavailable"}
	TypeClientUpgradeRequired                         = ProblemType{"client_upgrade_required", http.StatusGone, "Client upgrade required"}
	TypeProfileSetStale                               = ProblemType{"profile_set_stale", http.StatusConflict, "Profile set stale"}
	catalog                                           = []ProblemType{TypeRangeNotSatisfiable, TypeDeviceLoginExpired, TypeUnsupportedSource, TypeMalformedRequest, TypeInvalidCursor, TypeAuthenticationRequired, TypeInvalidToken, TypeSessionExpired, TypePermissionDenied, TypeProfileVerificationRequired, TypePushInstallationKeyMismatch, TypeNotFound, TypeMethodNotAllowed, TypeNotAcceptable, TypeRequestTimeout, TypeConflict, TypeIdempotencyConflict, TypeJobNotCancelable, TypeCapabilityDisabled, TypeCapabilityNotConfigured, TypePreconditionFailed, TypePayloadTooLarge, TypeUnsupportedMediaType, TypeValidationFailed, TypePreconditionRequired, TypeRateLimited, TypeInternalError, TypeCapabilityUnsupported, TypeDependencyUnavailable, TypeClientUpgradeRequired, TypeSyncResetRequired, TypeSnapshotRequestConflict, TypeProgressSnapshotTooLarge, TypePlaybackInstallationChanged, TypePlaybackSessionEnded, TypePlaybackSessionPausedTimeout, TypePlaybackTransportSuperseded, TypePlaybackProgressConflict, TypePasswordChangeRequired, TypeNotPermitted, TypeAccountRequired, TypeLocalLoginDisabled, TypeProviderPasswordExpired, TypeEmailInUse, TypeIdentityLinkedElsewhere, TypeProviderAlreadyEnabled, TypeBreakGlassRequired, TypeLastSignInMethod, TypeProviderUnavailable, TypeInvalidGrant, TypeAccountDisabled, TypeLocalPasswordRequired, TypeAlreadyLinked, TypeTokenRefreshRequired, TypeNetworkIdentityRequired, TypePreparedFileExpired, TypeDeviceBindingMismatch, TypeRestoreSetChanged, TypeBackupUnauthenticated, TypeNodeDeploymentManaged, TypeUploadLimitReached, TypeChallengeInvalid, TypeSignatureInvalid, TypeOriginMismatch, TypeKeyDenied, TypeProviderSignInRequired, TypeRecentSignInRequired, TypeAppGrantInvalid, TypeAppGrantExpired, TypeProfileSetStale, TypeMainProfileRequired, TypeAppCodeInvalid, TypeSignInProviderRequired, TypeDirectDeviceLimit, TypeDirectNodeKeyConflict, TypeWatchPartyInviteInvalid, TypeWatchPartyGuestEnded, TypeWatchPartyGuestLimit, TypeWatchPartyGuestNotReady, TypeTVStreamLimitReached, TypeTVSessionEnded, TypeTVUnsupportedSource, TypeTVEpochRetired, TypeTVSourceRefused, TypeTVStreamStopped}
	defaultTypeByStatus                               = map[int]ProblemType{}
	problemContentType                                = "application/problem+json"
	_                               error             = (*Problem)(nil)
	_                               huma.StatusError  = (*Problem)(nil)
	_                               huma.HeadersError = (*Problem)(nil)
)

func init() {
	for _, t := range catalog {
		if _, taken := defaultTypeByStatus[t.Status]; !taken {
			defaultTypeByStatus[t.Status] = t
		}
	}
}

// Catalog lists every shared problem type.
func Catalog() []ProblemType { return append([]ProblemType(nil), catalog...) }

// TypeForStatus is the catalog type a bare status maps to: the first type
// declared for that status, or internal_error for a status the catalog does
// not name.
func TypeForStatus(status int) ProblemType {
	if t, ok := defaultTypeByStatus[status]; ok {
		return t
	}
	return TypeInternalError
}

// ProblemError is one entry of a validation problem's `errors` array. It
// never carries the rejected value.
type ProblemError struct {
	Location string `json:"location" doc:"Where the error occurred: body.*, query.*, path.* or header.*" example:"body.name"`
	Code     string `json:"code" doc:"Stable machine-readable code for the failure" example:"required"`
	Detail   string `json:"detail" doc:"Safe human-readable explanation; never the rejected value" example:"expected required property name to be present"`
}

// Problem is the RFC 9457 Problem Details envelope every v2 error uses.
// Every member the contract requires is required here; `errors` is present
// only on validation problems.
type Problem struct {
	Type     string         `json:"type" format:"uri" doc:"Stable problem type URI; the final segment is the problem identifier" example:"https://siloserver.org/docs/api/v2/problems/validation_failed"`
	Title    string         `json:"title" doc:"Short summary fixed for the problem type" example:"Validation failed"`
	Status   int            `json:"status" doc:"HTTP status code, equal to the response status" example:"422"`
	Detail   string         `json:"detail" doc:"Safe occurrence-specific explanation; not for control flow" example:"The request did not pass validation; see errors."`
	Instance string         `json:"instance" format:"uri" doc:"urn:silo:request:<request-id>, matching the X-Request-ID response header" example:"urn:silo:request:000000000000000000000003"`
	Errors   []ProblemError `json:"errors,omitempty" doc:"Field-level validation details"`
	Reason   string         `json:"reason,omitempty" enum:"admin,no_progress,watch_party,left,removed,revoked,expired,room_ended,disabled,not_allowed" doc:"On playback_session_ended from progress and replan, who ended the session when the server knows. admin: an administrator ended it. no_progress: the server ended it because it made no playback progress. watch_party: a Watch Party guest's stream ended with the party's title, its host's playback or the guest's place in it. On watch_party_guest_ended, why the guest's place ended. left: the guest left. removed: the host removed them. room_ended: the party ended. disabled: the server no longer allows guests. not_allowed: the host may no longer have guests. admin: an administrator ended their stream. Absent otherwise; more values may be added."`

	headers http.Header
}

// validationSummary is the detail of a validation failure whose reasons are
// only in its field errors.
const validationSummary = "The request did not pass validation; see errors."

// NewProblem builds an application problem of type t.
func NewProblem(t ProblemType, detail string) *Problem {
	return &Problem{Type: t.URI(), Title: t.Title, Status: t.Status, Detail: detail}
}

// WithErrors attaches validation details.
func (p *Problem) WithErrors(errs ...ProblemError) *Problem {
	p.Errors = append(p.Errors, errs...)
	return p
}

// promoteSoleFieldDetail gives a validation failure that says only "see
// errors" its one field error's reason as the detail, so a client that shows
// the detail (as English clients do) tells the user what to fix.
func (p *Problem) promoteSoleFieldDetail() {
	if p.Detail == validationSummary && len(p.Errors) == 1 && p.Errors[0].Detail != "" {
		p.Detail = p.Errors[0].Detail
	}
}

// WithHeader adds a response header (Retry-After, Location, ...).
func (p *Problem) WithHeader(name, value string) *Problem {
	if p.headers == nil {
		p.headers = http.Header{}
	}
	p.headers.Add(name, value)
	return p
}

// WithReason sets the reason member (see Problem.Reason).
func (p *Problem) WithReason(reason string) *Problem {
	p.Reason = reason
	return p
}

// WithRetryAfter adds `Retry-After` in delta-seconds, the form the contract
// mandates for 429 and applicable 503 responses, and for a
// tv_stream_limit_reached that passes by itself (conversion_too_slow).
func (p *Problem) WithRetryAfter(seconds int) *Problem {
	if seconds < 1 {
		seconds = 1
	}
	return p.WithHeader("Retry-After", strconv.Itoa(seconds))
}

// Error satisfies error.
func (p *Problem) Error() string { return p.Title + ": " + p.Detail }

// GetStatus satisfies huma.StatusError.
func (p *Problem) GetStatus() int { return p.Status }

// GetHeaders satisfies huma.HeadersError.
func (p *Problem) GetHeaders() http.Header {
	if p.headers == nil {
		return http.Header{}
	}
	return p.headers
}

// ContentType satisfies huma.ContentTypeFilter: problems are always
// application/problem+json.
func (p *Problem) ContentType(string) string { return problemContentType }

// RequestIDHeader is the response header carrying the canonical request ID.
// It is written through the header map, not Header.Set, because the contract
// spells it X-Request-ID and Go would canonicalize it to X-Request-Id.
const RequestIDHeader = "X-Request-ID"

// mediaTypeJSON is the one structured representation v2 speaks.
const mediaTypeJSON = "application/json"

// requestInstance renders the problem `instance` for a request ID.
func requestInstance(requestID string) string {
	return "urn:silo:request:" + requestID
}

// requestIDFrom reads the canonical request ID the foundation middleware
// stored. The chi key is reused so every existing log site keeps reading it.
func requestIDFrom(ctx context.Context) string {
	return chimw.GetReqID(ctx)
}

// fromHumaError is the error adapter: it maps a Huma-generated failure
// (status, message and huma.ErrorDetail list) onto the Silo envelope with a
// catalog type, stable codes and no echoed values.
func fromHumaError(requestID string, status int, msg string, errs []error, bodyLimit int64) *Problem {
	if formSizeFailure(status, errs) {
		// The body cap tripped inside the form parser (a chunked or
		// understated-length upload): the same 413 the multipart guard
		// writes when Content-Length declares the excess up front.
		p := NewProblem(TypePayloadTooLarge, humaDetail(TypePayloadTooLarge, msg, bodyLimit))
		p.Instance = requestInstance(requestID)
		return p
	}
	if formParseFailure(status, errs) {
		// The form decoder refused the body (no boundary, truncated
		// framing): a malformed request, as an unparseable JSON document is,
		// with a fixed detail rather than the parser's text.
		p := NewProblem(TypeMalformedRequest, humaDetail(TypeMalformedRequest, msg, bodyLimit))
		p.Instance = requestInstance(requestID)
		return p.WithErrors(ProblemError{Location: locationBody, Code: codeMalformedForm, Detail: "The request body is not a valid multipart form."})
	}
	t := humaStatusType(status, msg)
	p := NewProblem(t, humaDetail(t, msg, bodyLimit))
	p.Instance = requestInstance(requestID)
	if status != http.StatusUnprocessableEntity && status != http.StatusBadRequest {
		// Only validation-shaped failures carry field details; a 406 or 413
		// has nothing field-level to say and Huma's message would leak.
		return p
	}
	for _, err := range errs {
		if err == nil {
			continue
		}
		var detail *huma.ErrorDetail
		if !errors.As(err, &detail) {
			// An application error wrapped as a detail: keep its text, which
			// application code is responsible for keeping safe.
			p.Errors = append(p.Errors, ProblemError{Location: locationBody, Code: codeInvalid, Detail: err.Error()})
			continue
		}
		if bodyParseFailure(status, detail) {
			// Every way a body fails to parse is one stable code; the parser's
			// own text names the offset and quotes the input.
			p.Errors = append(p.Errors, ProblemError{Location: locationBody, Code: codeMalformedJSON, Detail: "The request body is not valid JSON."})
			continue
		}
		p.Errors = append(p.Errors, ProblemError{
			Location: validationLocation(detail),
			Code:     validationCode(detail.Message),
			Detail:   validationDetail(detail.Message),
		})
	}
	return p
}

// formParseFailure reports whether the failure is the multipart parser
// refusing the form as a whole (Huma reports it as one 422 detail at "body"
// prefixed "cannot read multipart form").
func formParseFailure(status int, errs []error) bool {
	return formParseDetail(status, errs) != nil
}

// formSizeFailure reports whether the form parser failed because the body cap
// installed by the multipart guard (http.MaxBytesReader) tripped mid-read.
// Huma keeps only the reader's text, not the *http.MaxBytesError, so the
// stdlib's own message is matched.
func formSizeFailure(status int, errs []error) bool {
	d := formParseDetail(status, errs)
	return d != nil && strings.Contains(d.Message, new(http.MaxBytesError).Error())
}

// formParseDetail returns the single "cannot read multipart form" detail of a
// form parse failure, or nil when the failure is anything else.
func formParseDetail(status int, errs []error) *huma.ErrorDetail {
	if status != http.StatusUnprocessableEntity || len(errs) != 1 {
		return nil
	}
	var detail *huma.ErrorDetail
	if !errors.As(errs[0], &detail) || detail.Location != locationBody || !strings.HasPrefix(detail.Message, "cannot read multipart form") {
		return nil
	}
	return detail
}

// bodyParseFailure reports whether a detail is the decoder refusing the body
// rather than a schema violation: Huma reports it at "body" with the whole
// document as the status-400 failure.
func bodyParseFailure(status int, d *huma.ErrorDetail) bool {
	return status == http.StatusBadRequest && d.Location == locationBody
}

func humaStatusType(status int, msg string) ProblemType {
	switch status {
	case http.StatusBadRequest:
		return TypeMalformedRequest
	case http.StatusUnprocessableEntity:
		return TypeValidationFailed
	case http.StatusNotAcceptable:
		return TypeNotAcceptable
	case http.StatusRequestTimeout:
		return TypeRequestTimeout
	case http.StatusRequestEntityTooLarge:
		return TypePayloadTooLarge
	case http.StatusUnsupportedMediaType:
		return TypeUnsupportedMediaType
	case http.StatusMethodNotAllowed:
		return TypeMethodNotAllowed
	}
	_ = msg
	return TypeForStatus(status)
}

// humaDetail replaces Huma's message with a fixed safe detail per type so a
// framework message (which can embed limits or parser positions) never leaks.
func humaDetail(t ProblemType, msg string, bodyLimit int64) string {
	switch t.ID {
	case TypeValidationFailed.ID:
		return validationSummary
	case TypeMalformedRequest.ID:
		return "The request could not be parsed."
	case TypeNotAcceptable.ID:
		return "No acceptable representation is available for this operation."
	case TypeRequestTimeout.ID:
		return "The request body was not received before the read deadline."
	case TypePayloadTooLarge.ID:
		return fmt.Sprintf("The request body exceeds the %d-byte limit.", bodyLimit)
	case TypeUnsupportedMediaType.ID:
		return "The request media type is not supported; send application/json."
	case TypeInternalError.ID:
		return "An unexpected error occurred."
	}
	if msg == "" {
		return t.Title
	}
	return msg
}

// Error codes carried in Problem.errors[].code. They are contract values
// (docs/architecture/api-contract.md, "Problem Details"); add, never rename.
const (
	codeInvalid     = "invalid"
	codeInvalidType = "invalid_type"
	codeInvalidEnum = "invalid_enum"
	codeRequired    = "required"
	codeOutOfRange  = "out_of_range"
	// codeDuplicate: the value, such as a name, is already taken by another
	// item of the same kind.
	codeDuplicate        = "duplicate"
	codeUnknownField     = "unknown_field"
	codeUnknownParameter = "unknown_parameter"
	codeMalformedJSON    = "malformed_json"
	codeMalformedForm    = "malformed_form"
	// codeManagedByEnvironment refuses a change owned by an environment declaration.
	codeManagedByEnvironment = "managed_by_environment"
	// A new password the server's password policy refused, by the rule it
	// broke (auth.PasswordPolicy.Check).
	codePasswordTooShort       = "password_too_short"
	codePasswordTooLong        = "password_too_long"
	codePasswordNeedsUppercase = "password_needs_uppercase"
	codePasswordNeedsSpecial   = "password_needs_special"
	// codeKeyEnrolled: the public key is already enrolled on this server, so
	// the app makes a new one (docs/auth-api.md, "App codes").
	codeKeyEnrolled = "key_enrolled"
	// codeReorderedSeries refuses a change to one season or episode that
	// only the whole series can take, because it uses its own episode order.
	codeReorderedSeries = "reordered_series"
	// Title-allowance refusals (internal/api/handlers/title_allowances.go):
	// the profile has no rating or advisory-age limit to make an exception
	// to; the profile cannot reach the title's library; the item is not a
	// movie or series; the collection is not a manual one the acting primary
	// profile created, so it cannot be allowed as it changes.
	codeNoMaturityLimits  = "no_maturity_limits"
	codeNoLibraryAccess   = "no_library_access"
	codeNotATitle         = "not_a_title"
	codeCollectionNotLive = "collection_not_live"

	locationBody     = "body"
	locationBodyFile = "body.file"

	// The detail of a required image upload's missing file part.
	detailImageFileRequired = "an image file is required"
)

// validationCode maps Huma's validation messages onto stable codes. A message
// the table does not name is reported as "invalid" rather than as text a
// client would be tempted to parse.
func validationCode(msg string) string {
	switch {
	case strings.HasPrefix(msg, "unknown query parameter"):
		return codeUnknownParameter
	case strings.HasPrefix(msg, "unexpected property"):
		return codeUnknownField
	case strings.HasPrefix(msg, "expected required property"), strings.HasSuffix(msg, "parameter is missing"), msg == "request body is required":
		return codeRequired
	case strings.HasPrefix(msg, "expected value to be one of"):
		return codeInvalidEnum
	case strings.HasPrefix(msg, "expected number >"), strings.HasPrefix(msg, "expected number <"),
		strings.HasPrefix(msg, "expected length"), strings.HasPrefix(msg, "expected array length"):
		return codeOutOfRange
	case strings.HasPrefix(msg, "expected "), strings.HasPrefix(msg, "invalid "):
		return codeInvalidType
	}
	return codeInvalid
}

// msgExpectedURI opens Huma's message for a uri or uri-reference value that
// does not parse; the rest is the parser's error, which quotes the value.
const msgExpectedURI = "expected string to be RFC 3986 uri: "

// validationDetail keeps Huma's message except where it echoes the rejected
// value: a multipart part's media type is restated without it, and a URL
// that does not parse, which can carry a token, loses the parser's quote of it.
func validationDetail(msg string) string {
	if strings.HasPrefix(msg, msgExpectedURI) {
		return strings.TrimSuffix(msgExpectedURI, ": ")
	}
	if strings.HasPrefix(msg, "Invalid mime type: ") {
		if _, want, ok := strings.Cut(msg, ", expected "); ok {
			return "expected a part of media type " + strings.ReplaceAll(want, ",", ", ")
		}
	}
	return msg
}

// validationLocation lifts the property a "required" message names into the
// location, so a missing body.name is reported at body.name like every other
// field-level failure rather than at its parent.
func validationLocation(d *huma.ErrorDetail) string {
	location := d.Location
	// Huma validates a multipart text field at form.<name>; the contract's
	// grammar puts it under the body, like a file part.
	if location == "form" || strings.HasPrefix(location, "form.") {
		location = locationBody + strings.TrimPrefix(location, "form")
	}
	const prefix = "expected required property "
	if strings.HasPrefix(d.Message, prefix) {
		name := strings.TrimSuffix(strings.TrimPrefix(d.Message, prefix), " to be present")
		if name != "" && !strings.ContainsAny(name, " .[") {
			return location + "." + name
		}
	}
	if location != d.Location {
		return location
	}
	// A multipart part the form decoder refused is reported at the bare part
	// name; the contract's grammar puts it under the body.
	if d.Location != "" && d.Location != locationBody && !strings.ContainsAny(d.Location, ".[") {
		return locationBody + "." + d.Location
	}
	return d.Location
}

// installErrorAdapter replaces Huma's error constructors process-wide. The
// package owns the only Huma API in the binary, so the override is global by
// design; it is installed once from init.
func installErrorAdapter() {
	huma.NewErrorWithContext = func(ctx huma.Context, status int, msg string, errs ...error) huma.StatusError {
		requestID := ""
		limit := MaxJSONBodyBytes
		if ctx != nil {
			requestID = requestIDFrom(ctx.Context())
			limit = operationBodyLimit(ctx.Operation())
		}
		return fromHumaError(requestID, status, msg, errs, limit)
	}
	huma.NewError = func(status int, msg string, errs ...error) huma.StatusError {
		return fromHumaError("", status, msg, errs, MaxJSONBodyBytes)
	}
}

// operationBodyLimit is the body cap the operation declared, so a 413 names
// the limit the caller actually hit rather than the package default.
func operationBodyLimit(op *huma.Operation) int64 {
	if op == nil {
		return MaxJSONBodyBytes
	}
	if v, ok := op.Metadata[metaMaxBodyBytes].(int64); ok && v > 0 {
		return v
	}
	return MaxJSONBodyBytes
}

// problemTransformer completes an application problem on its way out: the
// instance is filled from the request, and the status is forced to the
// envelope's own. It is the only transformer configured; Huma's default
// schema-link transformer is deliberately absent.
func problemTransformer(ctx huma.Context, _ string, v any) (any, error) {
	p, ok := v.(*Problem)
	if !ok {
		return v, nil
	}
	if p.Instance == "" {
		p.Instance = requestInstance(requestIDFrom(ctx.Context()))
	}
	p.promoteSoleFieldDetail()
	noteProblem(ctx.Context(), p)
	return p, nil
}

// writeProblem renders a problem straight to a ResponseWriter for the paths
// that never reach Huma (router fallbacks, recovered panics, denials).
func writeProblem(w http.ResponseWriter, r *http.Request, p *Problem) {
	if p.Instance == "" {
		p.Instance = requestInstance(requestIDFrom(r.Context()))
	}
	p.promoteSoleFieldDetail()
	noteProblem(r.Context(), p)
	h := w.Header()
	for name, values := range p.GetHeaders() {
		for _, v := range values {
			h.Add(name, v)
		}
	}
	h.Set("Content-Type", problemContentType)
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(p.Status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(p)
}
