package apiv2

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/auth"
)

// The phone PIN entry domain: a device at a profile's PIN prompt opens a
// request, shows its code as a QR code and polls; the PIN is then entered on
// a phone, in the app (by request id, signed in to the same account) or on
// the server's public page (by code). The device collects the profile token
// itself. See docs/architecture/phone-pin-entry.md.

// PINRequestCapability is the phone PIN entry capability document.
type PINRequestCapability struct {
	Capability
}

// PINRequestCapabilityOutput is the getPINRequestCapability response.
type PINRequestCapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         PINRequestCapability
}

// StartPINRequestInput opens a request for the caller's login session.
type StartPINRequestInput struct {
	RawBody []byte
	Body    struct {
		ProfileID      ID     `json:"profile_id" doc:"The PIN-locked profile the device wants to open" example:"1"`
		DeviceName     string `json:"device_name,omitempty" maxLength:"128" doc:"Human-readable device name shown on the phone" example:"Living room TV"`
		DevicePlatform string `json:"device_platform,omitempty" maxLength:"64" doc:"Platform label shown on the phone" example:"tvos"`
	}
}

// PINRequestStarted is the opened request as the device sees it.
type PINRequestStarted struct {
	ID              string  `json:"id" doc:"Request id for polling and canceling, and for a phone signed in to the same account. Not a secret" example:"6f1c2a1e-8d3b-4f0e-9a7c-2b5d8e1f3a4c"`
	Code            string  `json:"code" doc:"Secret that lets anyone holding it try the profile's PIN: 32 random bytes as unpadded base64url. Only in this answer; show it only inside the QR code" example:"Zmh6rfhivXdsj8GLjp-OIAiXFIVu4jOzkCpZHQ1fKSU"`
	VerificationURI string  `json:"verification_uri" format:"uri" doc:"Link for the QR code: the PIN page on this server, with the code in the fragment. The base is server.public_url when configured, otherwise the address the device used" example:"https://silo.example.test/unlock#Zmh6rfhivXdsj8GLjp-OIAiXFIVu4jOzkCpZHQ1fKSU"`
	ExpiresAt       Instant `json:"expires_at" doc:"When the request expires. It is never extended; start a new one while the prompt stays open" example:"2026-01-02T03:09:05.678Z"`
	ExpiresIn       int     `json:"expires_in" doc:"Seconds until the request expires" example:"300"`
	PollAfter       int     `json:"poll_after" doc:"Seconds to wait before polling" example:"2"`
}

// PINRequestStartedOutput is the startPINRequest response.
type PINRequestStartedOutput struct {
	Body PINRequestStarted
}

// PINRequestInput names a request by id.
type PINRequestInput struct {
	ID ID `path:"id" doc:"The request id" example:"6f1c2a1e-8d3b-4f0e-9a7c-2b5d8e1f3a4c"`
}

// PINRequestState is a request as the device that started it polls it.
type PINRequestState struct {
	Status                string          `json:"status" enum:"pending,approved,failed,canceled,expired" doc:"pending while waiting for the PIN; approved carries the profile token; failed after five PIN checks without a match, or once the profile's PIN was changed or removed or the profile deleted" example:"pending"`
	ExpiresAt             Instant         `json:"expires_at" doc:"When the request expires" example:"2026-01-02T03:09:05.678Z"`
	PollAfter             int             `json:"poll_after" doc:"Seconds to wait before polling again" example:"2"`
	ProfileToken          string          `json:"profile_token,omitempty" doc:"Only while approved: send as X-Profile-Token with X-Profile-Id to act as the unlocked profile, as after verifyProfilePIN. An approved request can be polled again for a new token until it expires" example:"pvt_5f3a9c1e7b2d4e8fa0c6"`
	ProfileTokenExpiresAt NullableInstant `json:"profile_token_expires_at" doc:"When the token stops being accepted; null when there is no token or it does not expire" example:"2026-01-02T15:04:05.000Z"`
}

// PINRequestStateOutput is the pollPINRequest response.
type PINRequestStateOutput struct {
	Body PINRequestState
}

// PINRequestSummary is a request as the person entering the PIN sees it.
type PINRequestSummary struct {
	Status         string  `json:"status" enum:"pending,approved,failed,canceled,expired" doc:"The request's state; a lookup by code finds only pending requests" example:"pending"`
	ProfileName    string  `json:"profile_name" doc:"The profile the PIN opens" example:"Alex"`
	DeviceName     string  `json:"device_name" doc:"The device that is waiting" example:"Living room TV"`
	DevicePlatform string  `json:"device_platform" doc:"Platform the device gave" example:"tvos"`
	ServerName     string  `json:"server_name" doc:"Server display name" example:"Silo"`
	ServerID       string  `json:"server_id,omitempty" doc:"This deployment's server identity, for app links that must reach the same server; absent when unavailable" example:"3f2a9d5e-6b1c-4c7e-9a0d-2f4b8c1e7a35"`
	ExpiresAt      Instant `json:"expires_at" doc:"When the request expires" example:"2026-01-02T03:09:05.678Z"`
}

// PINRequestSummaryOutput is the summary response.
type PINRequestSummaryOutput struct {
	Body PINRequestSummary
}

// PINRequestPINInput checks a PIN for a request named by id.
type PINRequestPINInput struct {
	ID      ID `path:"id" doc:"The request id" example:"6f1c2a1e-8d3b-4f0e-9a7c-2b5d8e1f3a4c"`
	RawBody []byte
	Body    ProfilePINCheck
}

// PINRequestCodeInput looks a request up by its code.
type PINRequestCodeInput struct {
	RawBody []byte
	Body    struct {
		Code string `json:"code" pattern:"^[A-Za-z0-9_-]{43}$" doc:"The code from the QR code's fragment" example:"Zmh6rfhivXdsj8GLjp-OIAiXFIVu4jOzkCpZHQ1fKSU"`
	}
}

// PINRequestCodePINInput checks a PIN for a request named by its code.
type PINRequestCodePINInput struct {
	RawBody []byte
	Body    struct {
		Code string `json:"code" pattern:"^[A-Za-z0-9_-]{43}$" doc:"The code from the QR code's fragment" example:"Zmh6rfhivXdsj8GLjp-OIAiXFIVu4jOzkCpZHQ1fKSU"`
		PIN  string `json:"pin" minLength:"1" maxLength:"72" doc:"The PIN to check" example:"1234"`
	}
}

// PINRequestCheck is the outcome of a PIN check. It never carries a token.
type PINRequestCheck struct {
	Valid  bool   `json:"valid" doc:"Whether the PIN matched and the waiting device may open the profile" example:"true"`
	Status string `json:"status" enum:"pending,approved,failed" doc:"The request's state after the check: approved on a match, pending while another PIN can be tried, failed after the fifth" example:"approved"`
}

// PINRequestCheckOutput is the response of both PIN checks.
type PINRequestCheckOutput struct {
	Body PINRequestCheck
}

const (
	bucketPINRequestStart  = "pin_request_start"
	bucketPINRequestLookup = "pin_request_lookup"
	bucketPINRequestVerify = "pin_request_verify"

	pinRequestsTag  = "profiles"
	pinRequestsPath = Prefix + "/pin-requests"

	pinRequestSessionRule = "Only the account's own signed-in session, one opened by device sign-in included: an API key, an impersonation session, a remote-playback session and a session another app's key opened are 403 permission_denied."
	pinRequestCheckRule   = "The attempt counts and locks exactly as verifyProfilePIN's do for the household's own devices, in the same count: 429 rate_limited with Retry-After while the profile is locked, the right PIN included. A request also allows five checks in all. The answer never carries a token; the waiting device collects it. A request that ended, also while the PIN was being checked, is 404 not_found and does not say whether the PIN matched. Each check affects the count and must not be automatically retried."
	pinRequestCodeRule    = " An unknown, replaced or ended code is the same 404 not_found."
)

func registerPINRequests(reg *Registry) {
	Register(reg, Operation{
		Operation: humaOp(http.MethodGet, pinRequestsPath+"/capability", "getPINRequestCapability", pinRequestsTag,
			"Describe support for entering a profile's PIN on a phone."),
		Class: ClassPublic,
	}, reg.getPINRequestCapability)

	start := humaOp(http.MethodPost, pinRequestsPath, "startPINRequest", pinRequestsTag,
		"Open a request to enter a profile's PIN on a phone, from the device waiting at the PIN prompt.")
	start.Description = pinRequestSessionRule + " A login session has one request: starting another replaces it, and the old id and code stop working at once. A profile the account does not have, or one without a PIN, is 404 not_found. Starts are limited per account."
	start.DefaultStatus = http.StatusCreated
	start.Errors = []int{http.StatusForbidden, http.StatusNotFound}
	Register(reg, Operation{
		Operation: start, RetrySafety: RetrySafetyNonRetryable, MaxBodyBytes: 8 << 10,
		Class: ClassAuthenticated, ServiceBacked: true, RateLimitBucket: bucketPINRequestStart,
		Origins: grantedRefusedPINRequests,
	}, reg.startPINRequest)

	poll := humaOp(http.MethodGet, pinRequestsPath+"/{id}", "pollPINRequest", pinRequestsTag,
		"Poll a PIN request from the device that started it and collect the profile token once the PIN was entered.")
	poll.Description = pinRequestSessionRule + " Any session but the one that started the request gets 404 not_found."
	poll.Errors = []int{http.StatusForbidden}
	Register(reg, Operation{
		Operation: poll, Class: ClassAuthenticated, ServiceBacked: true, Origins: grantedRefusedPINRequests,
	}, reg.pollPINRequest)

	cancel := humaOp(http.MethodDelete, pinRequestsPath+"/{id}", "cancelPINRequest", pinRequestsTag,
		"Withdraw the device's own PIN request, so its code stops working and no token can be collected.")
	cancel.Description = pinRequestSessionRule + " Repeating it is 204 again. Any session but the one that started the request gets 404 not_found."
	cancel.DefaultStatus = http.StatusNoContent
	cancel.Errors = []int{http.StatusForbidden}
	Register(reg, Operation{
		Operation: cancel, RetrySafety: RetrySafetyNaturalIdempotent,
		Class: ClassAuthenticated, ServiceBacked: true, Origins: grantedRefusedPINRequests,
	}, reg.cancelPINRequest)

	summary := humaOp(http.MethodGet, pinRequestsPath+"/{id}/summary", "getPINRequestSummary", pinRequestsTag,
		"Describe a waiting device's PIN request to another device of the same account.")
	summary.Description = pinRequestSessionRule + " A request of another account is 404 not_found."
	summary.Errors = []int{http.StatusForbidden}
	Register(reg, Operation{
		Operation: summary, Class: ClassAuthenticated, ServiceBacked: true, Origins: grantedRefusedPINRequests,
	}, reg.getPINRequestSummary)

	verify := humaOp(http.MethodPost, pinRequestsPath+"/{id}/verify", "verifyPINRequest", pinRequestsTag,
		"Enter the PIN for a waiting device of the same account.")
	verify.Description = pinRequestSessionRule + " A request of another account is 404 not_found. " + pinRequestCheckRule
	verify.Errors = []int{http.StatusForbidden}
	Register(reg, Operation{
		Operation: verify, RetrySafety: RetrySafetyNonRetryable, MaxBodyBytes: 4 << 10,
		Class: ClassAuthenticated, ServiceBacked: true, Origins: grantedRefusedPINRequests,
	}, reg.verifyPINRequest)

	lookup := humaOp(http.MethodPost, pinRequestsPath+"/lookup", "lookupPINRequest", pinRequestsTag,
		"Describe the PIN request a QR code names, without signing in.")
	lookup.Description = "Changes nothing." + pinRequestCodeRule
	lookup.Errors = []int{http.StatusNotFound}
	Register(reg, Operation{
		Operation: lookup, RetrySafety: RetrySafetyNaturalIdempotent, MaxBodyBytes: 4 << 10,
		Class: ClassPublic, ServiceBacked: true, RateLimitBucket: bucketPINRequestLookup,
	}, reg.lookupPINRequest)

	verifyCode := humaOp(http.MethodPost, pinRequestsPath+"/verify", "verifyPINRequestByCode", pinRequestsTag,
		"Enter the PIN for the waiting device whose QR code was scanned, without signing in.")
	verifyCode.Description = "The account and profile come from the request alone; credentials sent along are ignored. " + pinRequestCheckRule + pinRequestCodeRule
	verifyCode.Errors = []int{http.StatusNotFound}
	Register(reg, Operation{
		Operation: verifyCode, RetrySafety: RetrySafetyNonRetryable, MaxBodyBytes: 4 << 10,
		Class: ClassPublic, ServiceBacked: true, RateLimitBucket: bucketPINRequestVerify,
	}, reg.verifyPINRequestByCode)
}

func (reg *Registry) getPINRequestCapability(context.Context, *CapabilityInput) (*PINRequestCapabilityOutput, error) {
	return &PINRequestCapabilityOutput{
		CacheControl: cachePrivateNoCache,
		Body:         PINRequestCapability{Capability{State: configuredCapabilityState(reg.deps.PINRequests != nil)}},
	}, nil
}

// pinRequestSession admits the account's own login session. The origin gate
// already refused a session another app's key opened; it is refused here too,
// since IsOwnLoginSession counts it as the account's own.
func (reg *Registry) pinRequestSession(ctx context.Context) (*auth.Claims, error) {
	if reg.deps.PINRequests == nil {
		return nil, unavailable("PIN request")
	}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	if !claims.IsOwnLoginSession() || claims.IsGrantedApp() {
		return nil, NewProblem(TypePermissionDenied, "Entering a PIN on another device needs the account's own signed-in session.")
	}
	return claims, nil
}

func (reg *Registry) startPINRequest(ctx context.Context, in *StartPINRequestInput) (*PINRequestStartedOutput, error) {
	claims, err := reg.pinRequestSession(ctx)
	if err != nil {
		return nil, err
	}
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	if p := reg.spendAccountBudget(ctx, bucketPINRequestStart, claims.UserID); p != nil {
		return nil, p
	}
	r := requestFrom(ctx)
	input := auth.PINRequestStartInput{
		UserID: claims.UserID, SessionID: claims.SessionID, ProfileID: string(in.Body.ProfileID),
		DeviceName: in.Body.DeviceName, DevicePlatform: in.Body.DevicePlatform,
		BaseURL: reg.deviceLoginBaseURL(r),
	}
	if r != nil {
		input.UserAgent = r.UserAgent()
	}
	started, err := reg.deps.PINRequests.Start(ctx, input)
	if err != nil {
		return nil, pinRequestProblem(err)
	}
	return &PINRequestStartedOutput{Body: PINRequestStarted{
		ID: started.ID, Code: started.Code, VerificationURI: started.VerificationURI,
		ExpiresAt: NewInstant(started.ExpiresAt), ExpiresIn: started.ExpiresIn, PollAfter: started.PollAfter,
	}}, nil
}

func (reg *Registry) pollPINRequest(ctx context.Context, in *PINRequestInput) (*PINRequestStateOutput, error) {
	claims, err := reg.pinRequestSession(ctx)
	if err != nil {
		return nil, err
	}
	poll, err := reg.deps.PINRequests.Poll(ctx, claims.UserID, claims.SessionID, string(in.ID))
	if err != nil {
		return nil, pinRequestProblem(err)
	}
	out := PINRequestState{Status: poll.Status, ExpiresAt: NewInstant(poll.ExpiresAt), PollAfter: poll.PollAfter, ProfileToken: poll.ProfileToken}
	if !poll.ProfileTokenExpiresAt.IsZero() {
		out.ProfileTokenExpiresAt = NullableInstant{Valid: true, Time: NewInstant(poll.ProfileTokenExpiresAt)}
	}
	return &PINRequestStateOutput{Body: out}, nil
}

func (reg *Registry) cancelPINRequest(ctx context.Context, in *PINRequestInput) (*struct{}, error) {
	claims, err := reg.pinRequestSession(ctx)
	if err != nil {
		return nil, err
	}
	if err := reg.deps.PINRequests.Cancel(ctx, claims.UserID, claims.SessionID, string(in.ID)); err != nil {
		return nil, pinRequestProblem(err)
	}
	return nil, nil
}

func (reg *Registry) getPINRequestSummary(ctx context.Context, in *PINRequestInput) (*PINRequestSummaryOutput, error) {
	claims, err := reg.pinRequestSession(ctx)
	if err != nil {
		return nil, err
	}
	summary, err := reg.deps.PINRequests.Summary(ctx, claims.UserID, string(in.ID))
	if err != nil {
		return nil, pinRequestProblem(err)
	}
	return reg.pinRequestSummary(ctx, summary), nil
}

func (reg *Registry) lookupPINRequest(ctx context.Context, in *PINRequestCodeInput) (*PINRequestSummaryOutput, error) {
	if reg.deps.PINRequests == nil {
		return nil, unavailable("PIN request")
	}
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	summary, err := reg.deps.PINRequests.Lookup(ctx, in.Body.Code)
	if err != nil {
		return nil, pinRequestProblem(err)
	}
	return reg.pinRequestSummary(ctx, summary), nil
}

func (reg *Registry) pinRequestSummary(ctx context.Context, s *auth.PINRequestSummary) *PINRequestSummaryOutput {
	return &PINRequestSummaryOutput{Body: PINRequestSummary{
		Status: s.Status, ProfileName: s.ProfileName, DeviceName: s.DeviceName, DevicePlatform: s.DevicePlatform,
		ServerName: reg.serverDisplayName(ctx), ServerID: reg.knownServerID(ctx), ExpiresAt: NewInstant(s.ExpiresAt),
	}}
}

func (reg *Registry) verifyPINRequest(ctx context.Context, in *PINRequestPINInput) (*PINRequestCheckOutput, error) {
	claims, err := reg.pinRequestSession(ctx)
	if err != nil {
		return nil, err
	}
	if p := pinRequestPINProblem(in.RawBody, in.Body.PIN); p != nil {
		return nil, p
	}
	result, err := reg.deps.PINRequests.VerifyForAccount(ctx, claims.UserID, string(in.ID), in.Body.PIN)
	return pinRequestCheck(result, err)
}

func (reg *Registry) verifyPINRequestByCode(ctx context.Context, in *PINRequestCodePINInput) (*PINRequestCheckOutput, error) {
	if reg.deps.PINRequests == nil {
		return nil, unavailable("PIN request")
	}
	if p := pinRequestPINProblem(in.RawBody, in.Body.PIN); p != nil {
		return nil, p
	}
	result, err := reg.deps.PINRequests.VerifyByCode(ctx, in.Body.Code, in.Body.PIN)
	return pinRequestCheck(result, err)
}

func pinRequestCheck(result *auth.PINRequestVerification, err error) (*PINRequestCheckOutput, error) {
	if err != nil {
		return nil, pinRequestProblem(err)
	}
	return &PINRequestCheckOutput{Body: PINRequestCheck{Valid: result.Valid, Status: result.Status}}, nil
}

// pinRequestPINProblem refuses an explicit null and a PIN past bcrypt's byte
// limit; the schema's maxLength counts characters.
func pinRequestPINProblem(raw []byte, pin string) *Problem {
	if p := rejectNonNullableNulls(raw, nil); p != nil {
		return p
	}
	if len(pin) > maxPINBytes {
		return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationPIN, Code: codeOutOfRange, Detail: detailPINTooLong})
	}
	return nil
}

func pinRequestProblem(err error) *Problem {
	switch {
	case errors.Is(err, auth.ErrPINRequestNotFound):
		return NewProblem(TypeNotFound, "This PIN request is unknown or has ended.")
	case errors.Is(err, auth.ErrPINRequestNoProfile):
		return NewProblem(TypeNotFound, "Profile not found or has no PIN")
	}
	return serviceProblem(err)
}
