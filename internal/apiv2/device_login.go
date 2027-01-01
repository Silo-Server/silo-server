package apiv2

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/branding"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/netaccess"
)

// The device-pairing domain: a device without a keyboard opens a pairing
// request, shows a code, and polls; a logged-in browser looks the request up
// and approves or denies it. One state machine, seven operations plus the
// capability document. The states and their poll/lookup answers:
//
//	pending   — waiting for a decision (poll: 200, keep polling)
//	approved  — decided but not yet collected (lookup: 200; poll collects it
//	            and answers 200 with the token pair, moving to consumed)
//	consumed  — the device collected its tokens (poll/lookup: 200)
//	denied    — refused by the approver (poll/lookup: 200)
//	canceled  — withdrawn by the device through cancelDeviceLogin
//	            (poll/lookup: 200)
//	expired   — the request outlived its window (poll/lookup: 200 with
//	            status expired; a decision on it: 410 device_login_expired)
//
// A decision on a request that is already consumed, denied, withdrawn by the
// device, approved by another identity, or of the other purpose is 409
// conflict; an unknown request is 404 not_found.
//
// User codes are unique only among one server's requests, and the
// verification URI is always this server's own address: there is no
// cross-deployment code space. Every operation that takes a user code (the
// lookup and the three decisions) spends the per-address device_lookup
// budget, which bounds guessing; see docs/architecture/device-login.md.
//
// Jellyfin Quick Connect requests (client_purpose jellyfin_quick_connect)
// are opened by Jellyfin apps on the Jellyfin-compatible API and carry
// six-digit codes. Those codes are found only for a signed-in login session,
// which the public lookup reads when a bearer token is sent (401 without a
// valid one, 403 from an impersonation session), and every
// lookup or decision with one also spends the account's Quick Connect code
// budget (429 rate_limited once spent). They are approved for a profile
// through approve-handoff; approve answers 409 conflict.
//
// Session binding: a device may start a request with binding, base64url
// (no padding) of SHA-256 of a 32-byte secret it keeps. The lookup shows the
// binding to the approver, and every poll of a bound request must send the
// secret as binding_secret; without it the poll is 403
// device_binding_mismatch and the request is left as it was. A copy of the
// binding therefore cannot collect tokens. See
// docs/architecture/device-login.md, "Session binding".

// TokenPair is the credential response login, setup, signup and device poll
// share. Every response carrying it is Cache-Control: no-store.
type TokenPair struct {
	AccessToken  string  `json:"access_token" doc:"Bearer access token" example:"eyJhbGciOi..."`
	RefreshToken string  `json:"refresh_token" doc:"Refresh token for POST /auth/refresh" example:"eyJhbGciOi..."`
	ExpiresIn    int     `json:"expires_in" doc:"Access token lifetime in seconds" example:"3600"`
	User         Account `json:"user" doc:"The account the tokens authenticate"`
	// AccountCreatedAt is not an Instant: Instant truncates to
	// milliseconds, and this value must come back exactly as stored.
	AccountCreatedAt *time.Time `json:"account_created_at,omitempty" doc:"When the account was made: RFC 3339 in UTC at the stored microsecond precision, with trailing zeros of the fraction left out. Nothing rewrites it after the account is made, and a full restore brings it back exactly. Compare it as an instant, never as text. Left out of an answer to another app's key, one enrolled through a grant" example:"2026-03-14T09:26:53.589793Z"`
}

// tokenPairFromView is the token pair every answer carrying one gives;
// account_created_at is set here, so no path can leave it out.
// A sealed reply to another app's key removes it (sealAppKeyAnswer).
func tokenPairFromView(v handlers.TokenPairView) TokenPair {
	return TokenPair{AccessToken: v.AccessToken, RefreshToken: v.RefreshToken, ExpiresIn: v.ExpiresIn, User: accountFromView(v.User),
		AccountCreatedAt: accountCreatedAt(v.User.CreatedAt)}
}

// accountCreatedAt is account_created_at for a stored creation time, in
// UTC; nil when there is none to give.
func accountCreatedAt(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	utc := t.UTC()
	return &utc
}

// DeviceLoginCapability is the device-pairing capability document.
type DeviceLoginCapability struct {
	Capability
	RemotePlaybackHandoff bool  `json:"remote_playback_handoff" doc:"Whether approve-handoff (remote playback pairing) is supported" example:"true"`
	JellyfinQuickConnect  bool  `json:"jellyfin_quick_connect" doc:"Whether a signed-in approver can look up six-digit Jellyfin Quick Connect codes and approve them for a profile through approve-handoff" example:"true"`
	ProtocolVersions      []int `json:"protocol_versions" doc:"Pairing protocol versions this server speaks" example:"[2]"`
	Cancel                bool  `json:"cancel" doc:"Whether a device can withdraw its own request with cancelDeviceLogin" example:"true"`
	OpenedSignal          bool  `json:"opened_signal" doc:"Whether pollDeviceLogin reports opened once an approver has looked the request up, and lookups hold the code while it is being approved" example:"true"`
	SessionBinding        bool  `json:"session_binding" doc:"Whether startDeviceLogin accepts binding, getDeviceLogin reports it, and pollDeviceLogin requires the matching binding_secret for a bound request" example:"true"`
	Preapprove            bool  `json:"preapprove" doc:"Whether a signed-in session can approve a device sign-in in advance with preapproveDeviceLogin, list and revoke those approvals, and the device can redeem one with pollDeviceLogin" example:"true"`
	NearbyApproval        bool  `json:"nearby_approval,omitempty" doc:"Whether approveDeviceLogin accepts nearby; absent means it does not" example:"true"`
}

// DeviceLoginCapabilityOutput is the getDeviceLoginCapability response.
type DeviceLoginCapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         DeviceLoginCapability
}

// StartDeviceLoginInput opens a pairing request.
type StartDeviceLoginInput struct {
	RawBody []byte
	Body    struct {
		DeviceName     string `json:"device_name,omitempty" maxLength:"128" doc:"Human-readable device name shown to the approver" example:"Living room TV"`
		DevicePlatform string `json:"device_platform,omitempty" maxLength:"64" doc:"Platform label shown to the approver" example:"tvos"`
		ClientPurpose  string `json:"client_purpose,omitempty" enum:"device_login,remote_playback" doc:"Pairing purpose; defaults to device_login. remote_playback requires temporary=true and is approved through approve-handoff" example:"device_login"`
		Temporary      bool   `json:"temporary,omitempty" doc:"Request a temporary session bound to the approver's profile; required for remote_playback" example:"false"`
		Binding        string `json:"binding,omitempty" pattern:"^[A-Za-z0-9_-]{43}$" doc:"Session binding: base64url without padding of SHA-256 of a 32-byte secret the device keeps. getDeviceLogin shows it to the approver, and every poll of the request must send the secret as binding_secret. Omit for an unbound request; an empty string is malformed like any other value" example:"Zmh6rfhivXdsj8GLjp-OIAiXFIVu4jOzkCpZHQ1fKSU"`
	}
}

// DeviceLoginStart is the opened pairing request as the device sees it.
type DeviceLoginStart struct {
	DeviceCode              string  `json:"device_code" doc:"Secret the device polls with; never shown to a person" example:"d3v1c3c0d3"`
	UserCode                string  `json:"user_code" doc:"Short code a person types into the approving browser or app: eight digits, shown grouped 4+4. Lookups ignore spaces and dashes. Unique only on this server" example:"4821-7730"`
	MatchCode               string  `json:"match_code" doc:"Legacy confirmation words; clients compare user_code instead and do not display this" example:"warm pony"`
	VerificationURI         string  `json:"verification_uri" format:"uri" doc:"Page on this server where the approver enters the user code; server.public_url when configured, otherwise the address the device used" example:"https://silo.example.test/activate"`
	VerificationURIComplete string  `json:"verification_uri_complete" doc:"verification_uri with the user code prefilled, for the QR code" example:"https://silo.example.test/activate?code=48217730"`
	ExpiresAt               Instant `json:"expires_at" doc:"When the request expires" example:"2026-01-02T03:14:05.678Z"`
	ExpiresIn               int     `json:"expires_in" doc:"Seconds until the request expires" example:"900"`
	Interval                int     `json:"interval" doc:"Minimum seconds between polls" example:"5"`
	DeviceName              string  `json:"device_name" doc:"Device name as recorded" example:"Living room TV"`
	DevicePlatform          string  `json:"device_platform" doc:"Platform as recorded" example:"tvos"`
	ClientPurpose           string  `json:"client_purpose" doc:"Effective purpose after defaulting" example:"device_login"`
	Temporary               bool    `json:"temporary" doc:"Whether the resulting session is temporary" example:"false"`
}

// DeviceLoginStartOutput is the startDeviceLogin response.
type DeviceLoginStartOutput struct {
	Body DeviceLoginStart
}

// GetDeviceLoginInput identifies a pairing request to the approver by either
// code; at least one must be given.
type GetDeviceLoginInput struct {
	Token string `query:"token" doc:"Browser code from a verification link issued before user codes moved into the link" example:"br0ws3rc0d3"`
	Code  string `query:"code" doc:"User code from the verification link or typed by the person. A six-digit Jellyfin Quick Connect code is found only when the request carries a signed-in session's bearer token" example:"48217730"`
}

// DeviceLogin is the pairing request as the approver sees it.
type DeviceLogin struct {
	Status         string   `json:"status" enum:"pending,approved,denied,consumed,canceled,expired" doc:"Current state; see the domain notes" example:"pending"`
	UserCode       string   `json:"user_code" doc:"User code: eight digits as 4821-7730, or six digits for a Jellyfin Quick Connect request; empty once the request is no longer decidable" example:"4821-7730"`
	MatchCode      string   `json:"match_code" doc:"Legacy confirmation words; not displayed" example:"warm pony"`
	DeviceName     string   `json:"device_name" doc:"Device name the request was opened with" example:"Living room TV"`
	DevicePlatform string   `json:"device_platform" doc:"Platform the request was opened with" example:"tvos"`
	IPAddressHint  string   `json:"ip_address_hint" doc:"Partially masked address the request came from" example:"192.168.1.x"`
	ExpiresAt      *Instant `json:"expires_at,omitempty" doc:"When the request expires; absent once expired or unknown" example:"2026-01-02T03:14:05.678Z"`
	RequestedAt    Instant  `json:"requested_at" doc:"When the device opened the request" example:"2026-01-02T03:04:05.678Z"`
	ClientPurpose  string   `json:"client_purpose" doc:"Purpose the request was opened with: device_login, remote_playback, or jellyfin_quick_connect for a Jellyfin app signing in with Quick Connect, which is approved for a profile through approve-handoff" example:"device_login"`
	Temporary      bool     `json:"temporary" doc:"Whether the resulting session will be temporary" example:"false"`
	ServerID       string   `json:"server_id,omitempty" doc:"This deployment's server identity, for app links that must reach the same server; absent when unavailable" example:"3f2a9d5e-6b1c-4c7e-9a0d-2f4b8c1e7a35"`
	ServerName     string   `json:"server_name" doc:"Server display name the approver signs the device in to" example:"Silo"`
	Binding        string   `json:"binding,omitempty" doc:"The session binding the device started the request with; absent for an unbound request. An approver that compared one request's code can approve later requests carrying the same binding without comparing again" example:"Zmh6rfhivXdsj8GLjp-OIAiXFIVu4jOzkCpZHQ1fKSU"`
}

// DeviceLoginOutput is the getDeviceLogin response.
type DeviceLoginOutput struct {
	Body DeviceLogin
}

// PollDeviceLoginInput is the device's poll.
type PollDeviceLoginInput struct {
	SignInDeviceHeaders
	Body struct {
		DeviceCode    string `json:"device_code" minLength:"1" doc:"The device code from startDeviceLogin" example:"d3v1c3c0d3"`
		BindingSecret string `json:"binding_secret,omitempty" maxLength:"64" doc:"For a request started with binding: the secret, as base64url without padding, whose SHA-256 is the binding. Required on every poll of a bound request; ignored otherwise" example:"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"`
	}
}

// DeviceLoginPoll is the poll answer. Tokens are present exactly once, on the
// poll that collects an approved request.
type DeviceLoginPoll struct {
	Status           string     `json:"status" enum:"pending,approved,denied,consumed,canceled,expired" doc:"State after this poll; approved carries tokens" example:"pending"`
	PollAfter        int        `json:"poll_after" doc:"Seconds to wait before polling again" example:"5"`
	Opened           bool       `json:"opened" doc:"A pending request an approver has looked up; the device keeps its code and tells the person to continue on their phone" example:"false"`
	ExpiresAt        *Instant   `json:"expires_at,omitempty" doc:"The pending request's current expiry, which approver lookups can move past the start answer's; the device moves its local deadline here. Absent on every other status" example:"2026-01-02T03:14:05.678Z"`
	Tokens           *TokenPair `json:"tokens,omitempty" doc:"The issued credentials; present only when status is approved"`
	ProfileID        string     `json:"profile_id" doc:"Profile the temporary session is bound to; empty for a full login" example:""`
	ProfileToken     string     `json:"profile_token" doc:"X-Profile-Token for the bound profile; empty for a full login" example:""`
	Temporary        bool       `json:"temporary" doc:"Whether the issued session is temporary" example:"false"`
	SessionExpiresAt *Instant   `json:"session_expires_at,omitempty" doc:"When a temporary session ends; absent otherwise" example:"2026-01-02T05:04:05.678Z"`
}

// DeviceLoginPollOutput is the pollDeviceLogin response.
type DeviceLoginPollOutput struct {
	Body DeviceLoginPoll
}

// CancelDeviceLoginInput is the device withdrawing its own request.
type CancelDeviceLoginInput struct {
	Body struct {
		DeviceCode string `json:"device_code" minLength:"1" doc:"The device code from startDeviceLogin" example:"d3v1c3c0d3"`
	}
}

// DeviceLoginCancel is the request's state after the cancel.
type DeviceLoginCancel struct {
	Status string `json:"status" enum:"canceled,denied,consumed,expired" doc:"canceled when the request was pending or approved but not collected; otherwise its unchanged state" example:"canceled"`
}

// DeviceLoginCancelOutput is the cancelDeviceLogin response.
type DeviceLoginCancelOutput struct {
	Body DeviceLoginCancel
}

// ApproveDeviceLoginInput identifies the request being approved by either
// code; at least one must be given.
type ApproveDeviceLoginInput struct {
	RawBody []byte
	Body    struct {
		Token  string `json:"token,omitempty" doc:"Browser code from the verification link" example:"br0ws3rc0d3"`
		Code   string `json:"code,omitempty" doc:"User code the person typed" example:"ABCD-1234"`
		Nearby bool   `json:"nearby,omitempty" doc:"The app's own statement that it found the device on the local network and the person confirmed it there. For an account with two-step sign-in it changes which second step approveDeviceLogin asks for, as described there. The server cannot check it. Leave it out for a typed code, a QR code or a link" example:"true"`
	}
}

// DecideDeviceLoginInput identifies the request being handed a profile or
// denied by either code; at least one must be given.
type DecideDeviceLoginInput struct {
	RawBody []byte
	Body    struct {
		Token string `json:"token,omitempty" doc:"Browser code from the verification link" example:"br0ws3rc0d3"`
		Code  string `json:"code,omitempty" doc:"User code the person typed" example:"ABCD-1234"`
	}
}

// DeviceLoginDecision is the state a decision moved the request to.
type DeviceLoginDecision struct {
	Status string `json:"status" enum:"approved,denied" doc:"State after the decision" example:"approved"`
}

// DeviceLoginDecisionOutput is the approve/deny response.
type DeviceLoginDecisionOutput struct {
	Body DeviceLoginDecision
}

const (
	bucketDeviceStart  = "device_start"
	bucketDeviceLookup = "device_lookup"
	bucketDevicePoll   = "device_poll"
)

// deviceDecisionSessionRule describes who may decide a pairing request.
const deviceDecisionSessionRule = "Only a signed-in login session decides: an API key or an impersonation session is 403 permission_denied, because an approval gives the device a login session of the account."

// deviceDecisionClaims admits only a login session to a device decision
// (handlers.deviceDecisionSessionError has the reasons).
func deviceDecisionClaims(ctx context.Context) (*auth.Claims, *Problem) {
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	if !claims.IsOwnLoginSession() {
		return nil, NewProblem(TypePermissionDenied, "Approving or denying a device needs a signed-in session; API keys and impersonation sessions cannot.")
	}
	return claims, nil
}

func registerDeviceLogin(reg *Registry) {
	// The lookups identify the request by a code, not a path parameter, so
	// their 404 is the operation's own; a decision on a finished request is
	// 409 and on an expired one 410 (device_login_expired).
	lookup := humaOp(http.MethodGet, Prefix+"/auth/device", "getDeviceLogin", "device-login",
		"Describe a pairing request to the person approving it.")
	lookup.Description = "A six-digit Jellyfin Quick Connect code is looked up only for the account's own signed-in session: send its bearer token. Without a valid one the lookup is 401, and from an impersonation session 403. Each such lookup also spends the account's Quick Connect code budget."
	lookup.Errors = []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests}
	lookup.Metadata = map[string]any{metaAttachSession: true}
	Register(reg, Operation{
		Operation: lookup,
		Class:     ClassPublic, ServiceBacked: true, RateLimitBucket: bucketDeviceLookup,
	}, reg.getDeviceLogin)
	approve := humaOp(http.MethodPost, Prefix+"/auth/device/approve", "approveDeviceLogin", "device-login",
		"Approve a pairing request as the caller's account.")
	approve.Description = deviceDecisionSessionRule + " For an account with two-step sign-in the session also needs a second step proved in the last 10 minutes: 403 recent_second_factor_required otherwise, see verifySecondFactor. With nearby true, a session opened with a password, a provider or the person's own device key needs a second step proved at any time instead, but for the account's current second factors: after a new authenticator app or new recovery codes even a recent one is refused the same way. Any other session keeps the 10-minute rule."
	approve.Errors = []int{http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusGone}
	// The decisions take a user code too, so they spend the lookup's
	// guessing budget rather than only the generic authenticated limiter.
	Register(reg, Operation{
		Operation: approve, RetrySafety: RetrySafetyDomainIdentity,
		Class: ClassAuthenticated, ServiceBacked: true, RateLimitBucket: bucketDeviceLookup,
		Origins: grantedRefusedSignIn,
	}, reg.approveDeviceLogin)
	handoff := humaOp(http.MethodPost, Prefix+"/auth/device/approve-handoff", "approveDeviceHandoff", "device-login",
		"Approve a pairing request for the caller's verified profile: a remote-playback handoff or a Jellyfin Quick Connect request.")
	handoff.Description = deviceDecisionSessionRule
	handoff.Errors = []int{http.StatusForbidden, http.StatusConflict, http.StatusGone}
	Register(reg, Operation{
		Operation: handoff, RetrySafety: RetrySafetyDomainIdentity,
		Class: ClassProfileScoped, ServiceBacked: true, RateLimitBucket: bucketDeviceLookup,
		Origins: grantedRefusedSignIn,
	}, reg.approveDeviceHandoff)
	Register(reg, Operation{
		Operation: humaOp(http.MethodGet, Prefix+"/auth/device/capability", "getDeviceLoginCapability", "device-login",
			"Describe device pairing support."),
		Class: ClassPublic,
	}, reg.getDeviceLoginCapability)
	deny := humaOp(http.MethodPost, Prefix+"/auth/device/deny", "denyDeviceLogin", "device-login",
		"Deny a pairing request.")
	deny.Description = deviceDecisionSessionRule
	deny.Errors = []int{http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusGone}
	Register(reg, Operation{
		Operation: deny, RetrySafety: RetrySafetyDomainIdentity,
		Class: ClassAuthenticated, ServiceBacked: true, RateLimitBucket: bucketDeviceLookup,
		Origins: grantedRefusedAccountSetup,
	}, reg.denyDeviceLogin)
	poll := humaOp(http.MethodPost, Prefix+"/auth/device/poll", "pollDeviceLogin", "device-login",
		"Poll a pairing request from the device and collect its tokens once approved.")
	poll.Description = "A request started with binding is polled only with its binding_secret: a poll without it, or with another secret, is 403 device_binding_mismatch and leaves the request unchanged."
	poll.Description += " A request approved in advance answers 429 rate_limited to a wrong secret after too many wrong secrets for its device code (the right secret is never refused by that budget), and 503 provider_unavailable while the sign-in provider it was approved through is disabled. A request whose approving account was disabled or deleted answers status denied."
	poll.Errors = []int{http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests, http.StatusServiceUnavailable}
	Register(reg, Operation{
		Operation: poll, RetrySafety: RetrySafetyNonRetryable,
		Class: ClassPublic, ServiceBacked: true, RateLimitBucket: bucketDevicePoll,
	}, reg.pollDeviceLogin)
	cancel := humaOp(http.MethodPost, Prefix+"/auth/device/cancel", "cancelDeviceLogin", "device-login",
		"Withdraw the device's own pairing request so its code can no longer be approved.")
	cancel.Errors = []int{http.StatusNotFound}
	Register(reg, Operation{
		Operation: cancel, RetrySafety: RetrySafetyNaturalIdempotent,
		Class: ClassPublic, ServiceBacked: true, RateLimitBucket: bucketDevicePoll,
	}, reg.cancelDeviceLogin)
	start := humaOp(http.MethodPost, Prefix+"/auth/device/start", "startDeviceLogin", "device-login",
		"Open a pairing request from a device.")
	start.DefaultStatus = http.StatusCreated
	Register(reg, Operation{
		Operation: start, RetrySafety: RetrySafetyNonRetryable,
		Class: ClassPublic, ServiceBacked: true, RateLimitBucket: bucketDeviceStart,
	}, reg.startDeviceLogin)
}

func (reg *Registry) getDeviceLoginCapability(ctx context.Context, _ *CapabilityInput) (*DeviceLoginCapabilityOutput, error) {
	state := StateNotConfigured
	if reg.deps.Devices != nil && reg.deps.Devices.DeviceLoginConfigured() {
		state = StateAvailable
	}
	// An unreadable demo setting reports no pre-approval, as demo mode does.
	demo, err := demoMode(ctx, reg.deps.DemoSettings)
	demoKnown := err == nil
	return &DeviceLoginCapabilityOutput{
		CacheControl: cachePrivateNoCache,
		Body: DeviceLoginCapability{
			Capability:            Capability{State: state},
			RemotePlaybackHandoff: true,
			JellyfinQuickConnect:  true,
			ProtocolVersions:      []int{2},
			Cancel:                true,
			OpenedSignal:          true,
			SessionBinding:        true,
			// A demo server's visitors share one account: none of them
			// leaves a 30-day sign-in on it (preapproveDeviceLogin is
			// demo-restricted).
			Preapprove:     demoKnown && !demo,
			NearbyApproval: true,
		},
	}, nil
}

// deviceLoginBaseURL is where the approver's verification page lives: the
// configured public URL, with any path it is served under, when there is
// one, since a phone off the TV's network can't open a LAN address;
// otherwise the origin the device used.
func (reg *Registry) deviceLoginBaseURL(r *http.Request) string {
	if base := reg.publicBaseURL(); base != "" {
		return base
	}
	if r == nil {
		return ""
	}
	return handlers.RequestBaseURL(r)
}

// publicBaseURL is the configured public URL as a base for absolute links:
// its origin and any path it is served under, without a trailing slash. It
// is "" when none is configured or it is not a usable URL.
func (reg *Registry) publicBaseURL() string {
	if reg.deps.ServerConnections.PublicURL == nil {
		return ""
	}
	publicURL := strings.TrimSpace(reg.deps.ServerConnections.PublicURL())
	origin, ok := netaccess.NormalizeOrigin(publicURL)
	if !ok {
		return ""
	}
	u, err := url.Parse(publicURL)
	if err != nil {
		return ""
	}
	return origin + strings.TrimRight(u.EscapedPath(), "/")
}

func (reg *Registry) startDeviceLogin(ctx context.Context, in *StartDeviceLoginInput) (*DeviceLoginStartOutput, error) {
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}

	if reg.deps.Devices == nil {
		return nil, unavailable("device login")
	}
	r := requestFrom(ctx)
	input := auth.DeviceLoginStartInput{
		DeviceName:     in.Body.DeviceName,
		DevicePlatform: in.Body.DevicePlatform,
		IPAddress:      clientip.FromContext(ctx),
		ClientPurpose:  in.Body.ClientPurpose,
		Temporary:      in.Body.Temporary,
		Binding:        in.Body.Binding,
	}
	if r != nil {
		input.UserAgent = r.UserAgent()
	}
	input.BaseURL = reg.deviceLoginBaseURL(r)
	result, err := reg.deps.Devices.StartDeviceLogin(ctx, input)
	if err != nil {
		return nil, deviceProblem(err)
	}
	return &DeviceLoginStartOutput{Body: DeviceLoginStart{
		DeviceCode:              result.DeviceCode,
		UserCode:                result.UserCode,
		MatchCode:               result.MatchCode,
		VerificationURI:         result.VerificationURI,
		VerificationURIComplete: result.VerificationURIComplete,
		ExpiresAt:               NewInstant(result.ExpiresAt),
		ExpiresIn:               result.ExpiresIn,
		Interval:                result.Interval,
		DeviceName:              result.DeviceName,
		DevicePlatform:          result.DevicePlatform,
		ClientPurpose:           result.ClientPurpose,
		Temporary:               result.Temporary,
	}}, nil
}

func (reg *Registry) getDeviceLogin(ctx context.Context, in *GetDeviceLoginInput) (*DeviceLoginOutput, error) {
	if reg.deps.Devices == nil {
		return nil, unavailable("device login")
	}
	if in.Token == "" && in.Code == "" {
		return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: "query.code", Code: codeRequired, Detail: "Either token or code is required."})
	}
	claims := claimsFrom(ctx)
	// The operation is public, so the origin gate does not run: a session
	// another app's key opened is refused here. It may neither approve nor
	// deny a device sign-in, and with its session attached it would look up
	// the account's Quick Connect codes and mark requests opened.
	if grantedAppSession(claims) {
		return nil, NewProblem(TypePermissionDenied, handlers.SessionNotAllowedDetail)
	}
	input := auth.DeviceLoginLookupInput{BrowserCode: in.Token, UserCode: in.Code, MarkOpened: true}
	if claims.IsOwnLoginSession() {
		input.AccountID = claims.UserID
	}
	// A Quick Connect code is looked up only for the account's own session.
	// Without one the answer is the same for every six-digit code, so it says
	// nothing about which exist, and a client holding an expired token learns
	// to refresh it instead of reading the code as unknown.
	if in.Token == "" && auth.IsQuickConnectCode(in.Code) && input.AccountID == 0 {
		if claims != nil {
			return nil, NewProblem(TypePermissionDenied, "Only the account's own signed-in session can look up a Quick Connect code.")
		}
		return nil, NewProblem(TypeAuthenticationRequired, "Sign in to look up a Quick Connect code.")
	}
	info, err := reg.deps.Devices.LookupDeviceLogin(ctx, input)
	if err != nil {
		return nil, deviceProblem(err)
	}
	out := DeviceLogin{
		Status:         info.Status,
		UserCode:       info.UserCode,
		MatchCode:      info.MatchCode,
		DeviceName:     info.DeviceName,
		DevicePlatform: info.DevicePlatform,
		IPAddressHint:  info.IPAddressHint,
		RequestedAt:    NewInstant(info.RequestedAt),
		ClientPurpose:  info.ClientPurpose,
		Temporary:      info.Temporary,
		ServerName:     reg.serverDisplayName(ctx),
		ServerID:       reg.knownServerID(ctx),
		Binding:        info.Binding,
	}
	if !info.ExpiresAt.IsZero() {
		out.ExpiresAt = ptr(NewInstant(info.ExpiresAt))
	}
	return &DeviceLoginOutput{Body: out}, nil
}

// serverDisplayName is the branded server name the approver sees.
func (reg *Registry) serverDisplayName(ctx context.Context) string {
	if reg.deps.Branding != nil {
		if name := reg.deps.Branding.Load(ctx).ServerName; name != "" {
			return name
		}
	}
	return branding.DefaultServerName
}

func (reg *Registry) pollDeviceLogin(ctx context.Context, in *PollDeviceLoginInput) (*DeviceLoginPollOutput, error) {
	if reg.deps.Devices == nil {
		return nil, unavailable("device login")
	}
	result, err := reg.deps.Devices.PollDeviceLogin(withClientDevice(ctx), in.Body.DeviceCode, in.Body.BindingSecret)
	if err != nil {
		return nil, deviceProblem(err)
	}
	out := DeviceLoginPoll{Status: result.Status, PollAfter: result.PollAfter, Opened: result.Opened}
	if result.Status == auth.DeviceLoginStatusPending && !result.ExpiresAt.IsZero() {
		out.ExpiresAt = ptr(NewInstant(result.ExpiresAt))
	}
	if result.Tokens != nil {
		out.Tokens = ptr(tokenPairFromView(*result.Tokens))
		if result.Temporary {
			out.ProfileID = result.ProfileID
			out.ProfileToken = result.ProfileToken
			out.Temporary = true
			if !result.SessionExpiresAt.IsZero() {
				out.SessionExpiresAt = ptr(NewInstant(result.SessionExpiresAt))
			}
		}
	}
	return &DeviceLoginPollOutput{Body: out}, nil
}

func (reg *Registry) cancelDeviceLogin(ctx context.Context, in *CancelDeviceLoginInput) (*DeviceLoginCancelOutput, error) {
	if reg.deps.Devices == nil {
		return nil, unavailable("device login")
	}
	status, err := reg.deps.Devices.CancelDeviceLogin(ctx, in.Body.DeviceCode)
	if err != nil {
		return nil, deviceProblem(err)
	}
	return &DeviceLoginCancelOutput{Body: DeviceLoginCancel{Status: status}}, nil
}

func (reg *Registry) approveDeviceLogin(ctx context.Context, in *ApproveDeviceLoginInput) (*DeviceLoginDecisionOutput, error) {
	if reg.deps.Devices == nil {
		return nil, unavailable("device login")
	}
	claims, p := deviceDecisionClaims(ctx)
	if p != nil {
		return nil, p
	}
	if p := decisionCodes(in.RawBody, in.Body.Token, in.Body.Code); p != nil {
		return nil, p
	}
	d, err := reg.deps.Devices.ApproveDeviceLogin(ctx, decisionLookup(in.Body.Token, in.Body.Code, claims.UserID), claims.UserID, in.Body.Nearby)
	if err != nil {
		return nil, deviceProblem(err)
	}
	return &DeviceLoginDecisionOutput{Body: DeviceLoginDecision{Status: d.Status}}, nil
}

func (reg *Registry) approveDeviceHandoff(ctx context.Context, in *DecideDeviceLoginInput) (*DeviceLoginDecisionOutput, error) {
	if reg.deps.Devices == nil {
		return nil, unavailable("device login")
	}
	if _, p := deviceDecisionClaims(ctx); p != nil {
		return nil, p
	}
	scope, ok := scopeFrom(ctx)
	if !ok || scope.UserID == 0 || scope.ProfileID == "" {
		return nil, NewProblem(TypePermissionDenied, "An active verified profile is required.")
	}
	if p := decisionCodes(in.RawBody, in.Body.Token, in.Body.Code); p != nil {
		return nil, p
	}
	d, err := reg.deps.Devices.ApproveDeviceHandoff(ctx, decisionLookup(in.Body.Token, in.Body.Code, scope.UserID), scope.UserID, scope.ProfileID)
	if err != nil {
		return nil, deviceProblem(err)
	}
	return &DeviceLoginDecisionOutput{Body: DeviceLoginDecision{Status: d.Status}}, nil
}

func (reg *Registry) denyDeviceLogin(ctx context.Context, in *DecideDeviceLoginInput) (*DeviceLoginDecisionOutput, error) {
	if reg.deps.Devices == nil {
		return nil, unavailable("device login")
	}
	claims, p := deviceDecisionClaims(ctx)
	if p != nil {
		return nil, p
	}
	if p := decisionCodes(in.RawBody, in.Body.Token, in.Body.Code); p != nil {
		return nil, p
	}
	d, err := reg.deps.Devices.DenyDeviceLogin(ctx, decisionLookup(in.Body.Token, in.Body.Code, claims.UserID), claims.UserID)
	if err != nil {
		return nil, deviceProblem(err)
	}
	return &DeviceLoginDecisionOutput{Body: DeviceLoginDecision{Status: d.Status}}, nil
}

// decisionLookup identifies the request a decision names. The deciding
// account is the lookup's account, so a Quick Connect code is found and
// spends that account's budget.
func decisionLookup(token, code string, accountID int) auth.DeviceLoginLookupInput {
	return auth.DeviceLoginLookupInput{BrowserCode: token, UserCode: code, AccountID: accountID}
}

// decisionCodes requires one of the two identifying codes. v1 forwards an
// empty pair to the store and answers 404; v2 names the omission.
func decisionCodes(raw []byte, token, code string) *Problem {
	if p := rejectNonNullableNulls(raw, nil); p != nil {
		return p
	}
	if token == "" && code == "" {
		return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationBody + ".code", Code: codeRequired, Detail: "Either token or code is required."})
	}
	return nil
}

// deviceProblem renders a device-login seam failure. An expired request keeps
// its 410 under the domain's own type (the status default,
// client_upgrade_required, means something else), as does a binding
// mismatch its 403; a rejected purpose or binding is a validation problem at
// the member; everything else follows the v1 status. An approval that needs a
// recent second step keeps the handler's text, which apps from before two-step
// sign-in show as it is: it says where else the device can be approved.
func deviceProblem(err error) *Problem {
	var apiErr *handlers.APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.Code == handlers.DeviceBindingMismatchCode:
			return NewProblem(TypeDeviceBindingMismatch, apiErr.Message+".")
		case apiErr.Field != "":
			return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
				WithErrors(ProblemError{Location: locationBody + "." + apiErr.Field, Code: codeInvalid, Detail: apiErr.Message})
		case apiErr.Status == http.StatusGone:
			return NewProblem(TypeDeviceLoginExpired, apiErr.Message+".")
		case apiErr.Status == http.StatusForbidden:
			if p := freshStepProblem(err); p != nil {
				p.Detail = apiErr.Message + "."
				return p
			}
		}
	}
	return serviceProblem(err)
}
