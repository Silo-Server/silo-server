package apiv2

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
)

// Two-step sign-in: the second step of a password login, and the account's
// own authenticator app and recovery codes (docs/auth-api.md, "Two-step
// sign-in").

// secondFactorDomain names two-step sign-in in its problems.
const secondFactorDomain = "two-step sign-in"

// bucketSecondFactor is the rate-limit budget of an account's changes to and
// proofs of its two-step sign-in (ratelimit.auth.second_factor.*).
const bucketSecondFactor = "second_factor"

// SecondFactorChallenge is the second_factor member of a
// second_factor_required problem.
type SecondFactorChallenge struct {
	Challenge string   `json:"challenge,omitempty" doc:"What completeLoginSecondFactor, or completeAppSignInSecondFactor for signInAppWithPassword, answers for: secret, single use and valid until expires_at. Absent on continueAppSignIn and the account's own two-step sign-in operations, which are sent again with second_factor, and on recent_second_factor_required, which verifySecondFactor answers" example:"Zm9yIGRvY3VtZW50YXRpb24gb25seSwgbm90IGEga2V5"`
	Methods   []string `json:"methods" nullable:"false" doc:"The methods the account can answer with now: totp, recovery_code. More values may be added; ignore an unknown one" example:"[\"totp\",\"recovery_code\"]"`
	ExpiresAt *Instant `json:"expires_at,omitempty" doc:"When the challenge ends; absent without one"`
}

// SecondFactorAnswer is one proof of the second step.
type SecondFactorAnswer struct {
	Method string `json:"method" enum:"totp,recovery_code" doc:"totp: a code from the authenticator app. recovery_code: one of the account's recovery codes, which it uses up" example:"totp"`
	Code   string `json:"code" minLength:"1" maxLength:"64" doc:"The code; spaces, dashes and letter case do not matter" example:"492039"`
}

func (a *SecondFactorAnswer) domain() *auth.SecondFactorAnswer {
	if a == nil {
		return nil
	}
	return &auth.SecondFactorAnswer{Method: auth.SecondFactorMethod(a.Method), Code: a.Code}
}

// SecondFactorCapability is what this server supports of two-step sign-in.
type SecondFactorCapability struct {
	Capability
	SignIn     bool `json:"sign_in" doc:"Whether login accepts second_factor and completeLoginSecondFactor completes it" example:"true"`
	Enrollment bool `json:"enrollment" doc:"Whether an account can set up an authenticator app now (beginTOTPEnrollment, confirmTOTPEnrollment). While it is false an account that already has one still signs in with it, removes it and replaces its recovery codes" example:"false"`
	// AppBrowserSignIn does not depend on anyone being enrolled, unlike the
	// provider entry itself.
	AppBrowserSignIn bool     `json:"app_browser_sign_in" doc:"Whether apps that cannot ask for the second step can sign in on this server's own page in the browser: the server has a public URL and takes passwords. The listAuthProviders entry for it appears once an account has two-step sign-in. While this is false, say before a setup that such apps will not be able to sign in with the password" example:"true"`
	Methods          []string `json:"methods" nullable:"false" doc:"The methods this server knows: totp, recovery_code. More values may be added; ignore an unknown one" example:"[\"totp\",\"recovery_code\"]"`
}

// SecondFactorCapabilityOutput answers getSecondFactorCapability.
type SecondFactorCapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         SecondFactorCapability
}

// CompleteLoginSecondFactorInput answers a login's challenge.
type CompleteLoginSecondFactorInput struct {
	SignInDeviceHeaders
	RawBody []byte
	Body    struct {
		Challenge string `json:"challenge" minLength:"1" maxLength:"128" doc:"The challenge of the login's second_factor_required problem" example:"Zm9yIGRvY3VtZW50YXRpb24gb25seSwgbm90IGEga2V5"`
		SecondFactorAnswer
	}
}

// AccountSecondFactor is the caller's own two-step sign-in.
type AccountSecondFactor struct {
	Enrolled       bool     `json:"enrolled" doc:"Whether a password sign-in to this account asks for a second step" example:"true"`
	CanSetUp       bool     `json:"can_set_up" doc:"Whether this account can set an authenticator app up: it signs in with a password beginTOTPEnrollment can check, its Silo password or its directory password, and demo mode does not refuse the caller. Whether the server offers setups at all is enrollment in getSecondFactorCapability. The answer can be stale; the operation decides again" example:"true"`
	PasswordSignIn bool     `json:"password_sign_in" doc:"Whether this account can sign in with a password now, which is what two-step sign-in protects. False for an account that signs in only through a provider: removeTOTP then takes no current_password. can_set_up says whether there is a password beginTOTPEnrollment and regenerateRecoveryCodes can check; without one they are 409 conflict" example:"true"`
	FreshUntil     *Instant `json:"fresh_until,omitempty" doc:"Until when this session's proved second step counts: until then second_factor may be left out of the account's two-step operations, and actions that need a recent second step are allowed. Absent without one"`
	// TOTP is the authenticator app in use.
	TOTP                   *AccountTOTP `json:"totp,omitempty" doc:"The authenticator app in use; absent when there is none"`
	RecoveryCodesRemaining int          `json:"recovery_codes_remaining" doc:"Recovery codes not used yet" example:"9"`
	RecoveryCodesCreatedAt *Instant     `json:"recovery_codes_created_at,omitempty" doc:"When the current set of recovery codes was made; absent when there is none"`
}

// AccountTOTP is an account's authenticator app.
type AccountTOTP struct {
	ConfirmedAt Instant  `json:"confirmed_at" doc:"When the app was set up"`
	LastUsedAt  *Instant `json:"last_used_at,omitempty" doc:"When a code from it was last accepted; absent before the first"`
}

// AccountSecondFactorOutput answers getAccountSecondFactor.
type AccountSecondFactorOutput struct {
	Body AccountSecondFactor
}

// BeginTOTPEnrollmentInput starts an authenticator setup.
type BeginTOTPEnrollmentInput struct {
	RawBody []byte
	Body    struct {
		CurrentPassword string              `json:"current_password" minLength:"1" maxLength:"1024" doc:"The password the account signs in with" example:"correct horse battery staple"`
		SecondFactor    *SecondFactorAnswer `json:"second_factor,omitempty" doc:"Needed when the account already has two-step sign-in, unless this session proved a second step in the last 10 minutes (fresh_until in getAccountSecondFactor)"`
	}
}

// TOTPEnrollment is a started authenticator setup.
type TOTPEnrollment struct {
	EnrollmentID string  `json:"enrollment_id" doc:"The setup, for confirmTOTPEnrollment" example:"7f1c7f0e-5d0a-4c55-9a27-0a3a8f0a4b11"`
	Secret       string  `json:"secret" doc:"The key to type into an authenticator app that cannot scan (base32). It is answered only here" example:"JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"`
	OTPAuthURI   string  `json:"otpauth_uri" format:"uri" doc:"The same key as an otpauth:// URI, to show as a QR code" example:"otpauth://totp/Silo:alice?secret=JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP&issuer=Silo"`
	ExpiresAt    Instant `json:"expires_at" doc:"When the setup ends if it is not confirmed"`
}

// TOTPEnrollmentOutput answers beginTOTPEnrollment.
type TOTPEnrollmentOutput struct {
	Body TOTPEnrollment
}

// ConfirmTOTPEnrollmentInput turns a started authenticator setup on.
type ConfirmTOTPEnrollmentInput struct {
	RawBody []byte
	Body    struct {
		EnrollmentID string `json:"enrollment_id" minLength:"1" maxLength:"64" doc:"The setup beginTOTPEnrollment answered" example:"7f1c7f0e-5d0a-4c55-9a27-0a3a8f0a4b11"`
		Code         string `json:"code" minLength:"1" maxLength:"64" doc:"The code the app shows now" example:"492039"`
		// RevokeAPIKeys is optional: absent and empty delete nothing.
		RevokeAPIKeys []ID `json:"revoke_api_keys,omitempty" maxItems:"200" doc:"The caller's own API keys to delete in the same step. API keys keep working after two-step sign-in is turned on, so offer the list" example:"[\"12\"]"`
	}
}

// TOTPConfirmed is what turning an authenticator app on did.
type TOTPConfirmed struct {
	RecoveryCodes
	SignInsEnded bool `json:"sign_ins_ended" doc:"Whether every other way into the account ended: true for the account's first app, false when it replaced one" example:"true"`
}

// TOTPConfirmedOutput answers confirmTOTPEnrollment.
type TOTPConfirmedOutput struct {
	Body TOTPConfirmed
}

// VerifySecondFactorInput proves the second step in the caller's session.
type VerifySecondFactorInput struct {
	RawBody []byte
	Body    SecondFactorAnswer
}

// SecondFactorVerified is a second step proved in the caller's session.
type SecondFactorVerified struct {
	SecondFactorAt Instant `json:"second_factor_at" doc:"When this session proved the second step"`
	FreshUntil     Instant `json:"fresh_until" doc:"Until when actions that need a recent second step are allowed in this session"`
}

// SecondFactorVerifiedOutput answers verifySecondFactor.
type SecondFactorVerifiedOutput struct {
	Body SecondFactorVerified
}

// ResetAdminUserSecondFactorInput names the account to reset.
type ResetAdminUserSecondFactorInput struct {
	UserID ID `path:"user_id" doc:"The account" example:"2"`
}

// SecondFactorReset is what a reset did beside turning two-step sign-in off.
type SecondFactorReset struct {
	DeliveryStatus string `json:"delivery_status" enum:"sent,not_configured,no_address,failed_or_unknown" doc:"What became of the email that tells the person. sent: the mail server took it. not_configured: this server sends no mail. no_address: the account has no email address. failed_or_unknown: it could not be sent, or that is uncertain. The reset stands either way; unless it is sent, tell the person yourself" example:"sent"`
}

// SecondFactorResetOutput answers resetAdminUserSecondFactor.
type SecondFactorResetOutput struct {
	Body SecondFactorReset
}

// RemoveTOTPInput proves the account's password, when it signs in with one,
// and second step.
type RemoveTOTPInput struct {
	RawBody []byte
	Body    struct {
		CurrentPassword string              `json:"current_password,omitempty" maxLength:"1024" doc:"The password the account signs in with. Required, except for an account that cannot sign in with a password (password_sign_in false in getAccountSecondFactor), where it is ignored" example:"correct horse battery staple"`
		SecondFactor    *SecondFactorAnswer `json:"second_factor,omitempty" doc:"A code from the authenticator app or a recovery code. It may be left out while this session proved a second step in the last 10 minutes; otherwise the answer is 403 second_factor_required with the methods the account has"`
	}
}

// SecondFactorChangeInput proves the account's password and second step.
type SecondFactorChangeInput struct {
	RawBody []byte
	Body    struct {
		CurrentPassword string              `json:"current_password" minLength:"1" maxLength:"1024" doc:"The password the account signs in with" example:"correct horse battery staple"`
		SecondFactor    *SecondFactorAnswer `json:"second_factor,omitempty" doc:"A code from the authenticator app or a recovery code. It may be left out while this session proved a second step in the last 10 minutes; otherwise the answer is 403 second_factor_required with the methods the account has"`
	}
}

// RecoveryCodes is a new set of recovery codes.
type RecoveryCodes struct {
	RecoveryCodes []string `json:"recovery_codes" nullable:"false" doc:"The codes, answered only here. Each signs in once in place of the authenticator app" example:"[\"J4QK-7M2P-XA9D-3TBN\"]"`
}

// RecoveryCodesOutput answers the operations that make recovery codes.
type RecoveryCodesOutput struct {
	Body RecoveryCodes
}

const (
	completeSecondFactorDescription = "Send login with second_factor true; for an account with two-step sign-in it answers 403 second_factor_required, whose second_factor member carries the challenge and the methods. This operation answers that challenge with a code from the authenticator app or a recovery code, and opens the login session. The account is checked again first. A wrong or already used code is 422 at body.code and can be tried again. A challenge that is unknown, used, older than 5 minutes, answered wrongly 5 times, or overtaken by a change to the account's password or two-step sign-in is 401 challenge_invalid: start over at login. " +
		"The account's wrong codes are also counted across challenges: 10 authenticator codes and 5 recovery codes an hour, once for sign-ins from addresses where a second step of the account succeeded in the last 30 days, once for sign-ins from anywhere else, and once more for sessions that are already signed in. Neither a right nor a changed password resets a count. Past it the answer is 429 rate_limited, with Retry-After until codes of that kind are taken again; a code of the other kind may still work. The other refusals are login's. Spends the login rate-limit budget. A recovery code that signs in is audited as user.recovery_code_used."
	secondFactorCallerRule  = " Only the account's own login session may call it: an API key, an administrator acting as the account, a session another app's key or demo sign-in opened, and a caller who is not an administrator while the server is in demo mode are 403 permission_denied."
	secondFactorProofRule   = " A wrong password is 422 at body.current_password, a wrong or already used code 422 at body.second_factor.code, and an account that signs in with no password 409 conflict, except where the operation says otherwise. While two-step sign-in is on, second_factor may be left out if this session proved a second step in the last 10 minutes; otherwise leaving it out is 403 second_factor_required. Too many wrong passwords or codes are 429 rate_limited with Retry-After."
	secondFactorBudgetRule  = " Spends the second_factor rate-limit budget." + secondFactorProfileRule
	secondFactorProfileRule = " Only the household's main profile may call it, verified with X-Profile-Token when it has a PIN: 403 main_profile_required or profile_verification_required otherwise, by the same rule as addAccountPassword."
)

func registerSecondFactor(reg *Registry) {
	Register(reg, Operation{
		Operation: humaOp(http.MethodGet, Prefix+"/auth/second-factor/capability", "getSecondFactorCapability", "auth",
			"Describe whether this server supports two-step sign-in and lets an account set it up."),
		Class: ClassPublic,
	}, reg.getSecondFactorCapability)

	complete := humaOp(http.MethodPost, Prefix+"/auth/login/second-factor", "completeLoginSecondFactor", "auth",
		"Complete a password login with its second step and open a login session.")
	complete.Description = completeSecondFactorDescription
	complete.Errors = []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusConflict, http.StatusTooManyRequests}
	Register(reg, Operation{
		Operation:   complete,
		RetrySafety: RetrySafetyNonRetryable,
		Class:       ClassPublic, ServiceBacked: true, RateLimitBucket: loginDomain,
		Audited: true,
	}, reg.completeLoginSecondFactor)

	status := humaOp(http.MethodGet, Prefix+"/account/second-factor", "getAccountSecondFactor", "account",
		"Get the caller's two-step sign-in: whether it is on, its authenticator app and how many recovery codes are left.")
	status.Description = "Answers the callers that may change it: the account's own login session, not an API key, an administrator acting as the account, or a session another app's key or demo sign-in opened (403 permission_denied)." + secondFactorProfileRule
	status.Errors = []int{http.StatusForbidden}
	Register(reg, withOrigins(mainProfileOnly(Operation{Operation: status, ServiceBacked: true}), grantedRefusedSignIn), reg.getAccountSecondFactor)

	change := func(path, id, summary, description string, retry RetrySafety) Operation {
		op := humaOp(http.MethodPost, Prefix+"/account/second-factor/"+path, id, "account", summary)
		op.Description = description + secondFactorCallerRule + secondFactorProofRule + secondFactorBudgetRule
		op.Errors = []int{http.StatusForbidden, http.StatusConflict}
		return withOrigins(mainProfileOnly(Operation{
			Operation:       op,
			RetrySafety:     retry,
			ServiceBacked:   true,
			RateLimitBucket: bucketSecondFactor,
			Audited:         true,
			// Demo visitors share one account: a second step locks the
			// others out.
			DemoRestricted: true,
		}), grantedRefusedSignIn)
	}
	Register(reg, change("totp", "beginTOTPEnrollment", "Start setting up an authenticator app.",
		"Proves the password, and the second step when the account already has two-step sign-in, and answers a new key for the authenticator app. Nothing changes until confirmTOTPEnrollment gets a code from it. The setup lasts 10 minutes, belongs to this session, replaces an earlier unconfirmed one, and ends when the password or two-step sign-in changes. While getSecondFactorCapability answers enrollment false this is 409 capability_disabled.",
		RetrySafetyNonRetryable), reg.beginTOTPEnrollment)
	confirm := change("totp/confirm", "confirmTOTPEnrollment", "Finish setting up an authenticator app.", "", RetrySafetyNonRetryable)
	// The setup proved the password and second step already, so none of the refusals of a change's proof apply.
	confirm.Description = "Turns the app on once a code from it matches; from then on a password sign-in to the account asks for a second step. The first app also makes the account's recovery codes, answered here and never again. Replacing an app ends the old one, keeps the recovery codes and answers an empty list. The first app also ends, in the same step, every other way into the account: login sessions, Jellyfin and Audiobookshelf sign-ins, device sign-ins not collected yet and approvals made in advance, sign-in links, password reset links, app codes and app keys. This session stays signed in, sign_ins_ended is true, and its second step counts as just proved. API keys keep working except those in revoke_api_keys, which are deleted with it; one that is not the caller's is 422 at body.revoke_api_keys and nothing changes. It takes no password: beginTOTPEnrollment proved it for this session. A setup that is unknown, expired, another session's or overtaken by a change is 404 not_found, and a wrong code 422 at body.code. While getSecondFactorCapability answers enrollment false this is 409 capability_disabled. Audited as user.second_factor_added." + secondFactorCallerRule + secondFactorBudgetRule
	confirm.Errors = append(confirm.Errors, http.StatusNotFound)
	Register(reg, confirm, reg.confirmTOTPEnrollment)
	verify := humaOp(http.MethodPost, Prefix+"/account/second-factor/verify", "verifySecondFactor", "account",
		"Prove the second step again in this session, for actions that need a recent one.")
	verify.Description = "An account with two-step sign-in needs a second step proved in the last 10 minutes to create an API key, create an administrator or make an account one, create or resend an invitation for an administrator, link or unlink a sign-in, approve a device sign-in, a Quick Connect code or a waiting app device, enroll app keys, replace the person key, bind a passkey that approves app devices, make an app code, transfer ownership, act as another account, set or reset another account's credentials, or change another account's email address. One exception: approveDeviceLogin with nearby accepts an older step, under the conditions it lists. Without the step they need those operations are 403 recent_second_factor_required, whose second_factor member lists the methods: call this and send the request again, enrollAppKeys with a fresh challenge. A two-step sign-in counts as proved when it completes. Any profile of the account may call it, from the account's own login session only: an API key, an administrator acting as the account, a session another app's key or demo sign-in opened, and a caller who is not an administrator while the server is in demo mode are 403 permission_denied. An account without two-step sign-in is 409 conflict and needs no such step. A wrong or already used code is 422 at body.code, and too many are 429 rate_limited with Retry-After. Spends the second_factor rate-limit budget. A recovery code used here is spent."
	verify.Errors = []int{http.StatusForbidden, http.StatusConflict}
	Register(reg, withOrigins(Operation{
		Operation: verify, Class: ClassAuthenticated, RetrySafety: RetrySafetyNonRetryable, ServiceBacked: true,
		RateLimitBucket: bucketSecondFactor, Audited: true, DemoRestricted: true,
	}, grantedRefusedSignIn), reg.verifySecondFactor)

	reset := adminAccountOperation(http.MethodPost, "/{user_id}/second-factor/reset", "resetAdminUserSecondFactor", false)
	reset.Summary = "Turn an account's two-step sign-in off, for a person who lost their authenticator app and recovery codes."
	reset.Description = "Removes the account's authenticator app, recovery codes and wrong-code counts, and signs it out everywhere: login sessions, Jellyfin and Audiobookshelf sign-ins, device sign-ins, app keys, app codes, sign-in links and password reset links end with it. If the account signs in with a password, the password alone is enough again. Any administrator may reset an ordinary account; only the server Owner may reset another administrator, nobody resets the Owner here, and nobody their own account (403 permission_denied): the server's command line can (silo auth second-factor reset). An administrator with two-step sign-in needs a recent second step (403 recent_second_factor_required, see verifySecondFactor). An account without two-step sign-in is 409 conflict. If the server sends mail and the account has an address, the person is told by email. That email is best effort: delivery_status says whether it was sent, and unless it was, tell the person yourself. Audited as user.second_factor_reset."
	// A repeat after a lost answer is 409 and changes nothing.
	reset.RetrySafety = RetrySafetyNaturalIdempotent
	reset.Errors = []int{http.StatusForbidden, http.StatusNotFound, http.StatusConflict}
	Register(reg, reset, reg.resetAdminUserSecondFactor)
	remove := change("totp/remove", "removeTOTP", "Remove the authenticator app and turn two-step sign-in off.",
		"Deletes the app and the recovery codes; the password alone signs in again. An account that cannot sign in with a password leaves current_password out. An account without two-step sign-in is 409 conflict. Audited as user.second_factor_removed. Answers 204.",
		// A repeat after a lost 204 answers 409 and changes nothing.
		RetrySafetyNaturalIdempotent)
	remove.DefaultStatus = http.StatusNoContent
	Register(reg, remove, reg.removeTOTP)
	Register(reg, change("recovery-codes", "regenerateRecoveryCodes", "Replace the account's recovery codes.",
		"Makes a new set, answered here and never again; the old codes stop working. An account without two-step sign-in is 409 conflict. Audited as user.recovery_codes_regenerated.",
		RetrySafetyNonRetryable), reg.regenerateRecoveryCodes)
}

func (reg *Registry) getSecondFactorCapability(ctx context.Context, _ *CapabilityInput) (*SecondFactorCapabilityOutput, error) {
	body := SecondFactorCapability{Capability: Capability{State: StateNotConfigured}, Methods: []string{}}
	if f := reg.deps.SecondFactors; f != nil {
		body = SecondFactorCapability{
			Capability: Capability{State: StateAvailable},
			SignIn:     true,
			Enrollment: f.EnrollmentEnabled(),
			Methods:    []string{string(auth.SecondFactorTOTP), string(auth.SecondFactorRecoveryCode)},
		}
		if pages := reg.deps.AppSignIns; pages != nil {
			available, err := pages.Available(ctx)
			if err != nil {
				return nil, serviceProblem(err)
			}
			body.AppBrowserSignIn = available
		}
	}
	return &SecondFactorCapabilityOutput{CacheControl: cachePrivateNoCache, Body: body}, nil
}

func (reg *Registry) completeLoginSecondFactor(ctx context.Context, in *CompleteLoginSecondFactorInput) (*LoginOutput, error) {
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	if reg.deps.Sessions == nil {
		return nil, unavailable(loginDomain)
	}
	input := auth.SecondFactorSignIn{
		Challenge:  in.Body.Challenge,
		Answer:     *in.Body.domain(),
		DeviceName: userAgentOf(ctx),
		IP:         clientip.FromContext(ctx),
	}
	view, err := reg.deps.Sessions.CompleteSecondFactor(withClientDevice(ctx), input)
	if err != nil {
		return nil, loginProblem(err)
	}
	return &LoginOutput{Body: tokenPairFromView(view)}, nil
}

// secondFactorSession is the caller of every operation on the account's own
// two-step sign-in: the account's own login session, not one another app or
// demo sign-in opened. The service checks the session again under the account
// lock.
func (reg *Registry) secondFactorSession(ctx context.Context) (*auth.Claims, error) {
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	if !claims.IsOwnLoginSession() {
		return nil, appKeyProblem(auth.NotOwnSessionError(claims))
	}
	if p := reg.credentialSessionProblem(ctx, claims); p != nil {
		return nil, p
	}
	if reg.deps.SecondFactors == nil || reg.deps.AppKeys == nil {
		return nil, unavailable(secondFactorDomain)
	}
	return claims, nil
}

// secondFactorCaller is secondFactorSession acting as the verified main
// profile, for reading and changing two-step sign-in (addAccountPassword's
// rule). The service checks the profile again under the account lock.
func (reg *Registry) secondFactorCaller(ctx context.Context) (*auth.Claims, auth.ActingProfile, error) {
	claims, err := reg.secondFactorSession(ctx)
	if err != nil {
		return nil, auth.ActingProfile{}, err
	}
	acting, err := verifiedMainProfile(ctx, reg.deps.AppKeys)
	return claims, acting, err
}

// secondFactorChange is secondFactorCaller with the proof of a change.
func (reg *Registry) secondFactorChange(ctx context.Context, raw []byte, password string, answer *SecondFactorAnswer) (auth.SecondFactorChange, error) {
	if p := rejectNonNullableNulls(raw, nil); p != nil {
		return auth.SecondFactorChange{}, p
	}
	claims, acting, err := reg.secondFactorCaller(ctx)
	return auth.SecondFactorChange{Claims: claims, Acting: acting, Password: password, Answer: answer.domain()}, err
}

func (reg *Registry) getAccountSecondFactor(ctx context.Context, _ *struct{}) (*AccountSecondFactorOutput, error) {
	claims, _, err := reg.secondFactorCaller(ctx)
	if err != nil {
		return nil, err
	}
	status, err := reg.deps.SecondFactors.Status(ctx, claims)
	if err != nil {
		return nil, serviceProblem(err)
	}
	body := AccountSecondFactor{
		Enrolled:               status.Enrolled,
		CanSetUp:               status.HasPassword && demoAllows(ctx, reg.deps.DemoSettings),
		PasswordSignIn:         status.PasswordSignIn,
		FreshUntil:             instantPtr(status.FreshUntil),
		RecoveryCodesRemaining: status.RecoveryCodesRemaining,
		RecoveryCodesCreatedAt: instantPtr(status.RecoveryCodesCreatedAt),
	}
	if status.TOTPConfirmedAt != nil {
		body.TOTP = &AccountTOTP{ConfirmedAt: NewInstant(*status.TOTPConfirmedAt), LastUsedAt: instantPtr(status.TOTPLastUsedAt)}
	}
	return &AccountSecondFactorOutput{Body: body}, nil
}

func (reg *Registry) beginTOTPEnrollment(ctx context.Context, in *BeginTOTPEnrollmentInput) (*TOTPEnrollmentOutput, error) {
	change, err := reg.secondFactorChange(ctx, in.RawBody, in.Body.CurrentPassword, in.Body.SecondFactor)
	if err != nil {
		return nil, err
	}
	enrollment, err := reg.deps.SecondFactors.BeginTOTP(ctx, change)
	if err != nil {
		return nil, secondFactorChangeProblem(err, "second_factor.code")
	}
	return &TOTPEnrollmentOutput{Body: TOTPEnrollment{
		EnrollmentID: enrollment.ID, Secret: enrollment.Secret, OTPAuthURI: enrollment.URI, ExpiresAt: NewInstant(enrollment.ExpiresAt),
	}}, nil
}

func (reg *Registry) confirmTOTPEnrollment(ctx context.Context, in *ConfirmTOTPEnrollmentInput) (*TOTPConfirmedOutput, error) {
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	claims, acting, err := reg.secondFactorCaller(ctx)
	if err != nil {
		return nil, err
	}
	confirmation := auth.TOTPConfirmation{EnrollmentID: in.Body.EnrollmentID, Code: in.Body.Code}
	for _, id := range in.Body.RevokeAPIKeys {
		n, err := strconv.ParseInt(string(id), 10, 64)
		if err != nil || n <= 0 {
			return nil, unknownAPIKeysProblem()
		}
		confirmation.RevokeAPIKeys = append(confirmation.RevokeAPIKeys, n)
	}
	confirmed, err := reg.deps.SecondFactors.ConfirmTOTP(ctx, claims, acting, confirmation)
	if errors.Is(err, auth.ErrAPIKeyNotFound) {
		return nil, unknownAPIKeysProblem()
	}
	if err != nil {
		return nil, secondFactorChangeProblem(err, "code")
	}
	return &TOTPConfirmedOutput{Body: TOTPConfirmed{
		RecoveryCodes: recoveryCodesOutput(confirmed.RecoveryCodes).Body, SignInsEnded: confirmed.SignInsEnded,
	}}, nil
}

func unknownAPIKeysProblem() *Problem {
	return validationProblem(locationBody+".revoke_api_keys", codeInvalid, "One of these is not an API key of this account.")
}

func (reg *Registry) verifySecondFactor(ctx context.Context, in *VerifySecondFactorInput) (*SecondFactorVerifiedOutput, error) {
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	claims, err := reg.secondFactorSession(ctx)
	if err != nil {
		return nil, err
	}
	verified, err := reg.deps.SecondFactors.Verify(ctx, claims, *in.Body.domain())
	if err != nil {
		return nil, secondFactorChangeProblem(err, "code")
	}
	return &SecondFactorVerifiedOutput{Body: SecondFactorVerified{
		SecondFactorAt: NewInstant(verified.At), FreshUntil: NewInstant(verified.FreshUntil),
	}}, nil
}

func (reg *Registry) resetAdminUserSecondFactor(ctx context.Context, in *ResetAdminUserSecondFactorInput) (*SecondFactorResetOutput, error) {
	id, p := adminAccountID(in.UserID)
	if p != nil {
		return nil, p
	}
	if reg.deps.SecondFactorResets == nil {
		return nil, unavailable(secondFactorDomain)
	}
	delivery, err := reg.deps.SecondFactorResets.ResetAccountSecondFactor(ctx, id)
	if err != nil {
		return nil, adminAccountError(err)
	}
	return &SecondFactorResetOutput{Body: SecondFactorReset{DeliveryStatus: delivery}}, nil
}

func (reg *Registry) removeTOTP(ctx context.Context, in *RemoveTOTPInput) (*struct{}, error) {
	change, err := reg.secondFactorChange(ctx, in.RawBody, in.Body.CurrentPassword, in.Body.SecondFactor)
	if err != nil {
		return nil, err
	}
	if err := reg.deps.SecondFactors.RemoveTOTP(ctx, change); err != nil {
		return nil, secondFactorChangeProblem(err, "second_factor.code")
	}
	return nil, nil
}

func (reg *Registry) regenerateRecoveryCodes(ctx context.Context, in *SecondFactorChangeInput) (*RecoveryCodesOutput, error) {
	change, err := reg.secondFactorChange(ctx, in.RawBody, in.Body.CurrentPassword, in.Body.SecondFactor)
	if err != nil {
		return nil, err
	}
	codes, err := reg.deps.SecondFactors.RegenerateRecoveryCodes(ctx, change)
	if err != nil {
		return nil, secondFactorChangeProblem(err, "second_factor.code")
	}
	return recoveryCodesOutput(codes), nil
}

func recoveryCodesOutput(codes []string) *RecoveryCodesOutput {
	return &RecoveryCodesOutput{Body: RecoveryCodes{RecoveryCodes: append([]string{}, codes...)}}
}

// secondFactorRequiredProblem is the 403 that asks for the second step, with
// the challenge when a login waits for it.
func secondFactorRequiredProblem(required *auth.SecondFactorRequiredError) *Problem {
	p := NewProblem(TypeSecondFactorRequired, "This account uses two-step sign-in; a code is needed too.")
	p.SecondFactor = &SecondFactorChallenge{Challenge: required.Challenge, Methods: methodNames(required.Methods)}
	if required.Challenge != "" {
		expires := NewInstant(required.ExpiresAt)
		p.SecondFactor.ExpiresAt = &expires
	}
	return p
}

func methodNames(methods []auth.SecondFactorMethod) []string {
	names := make([]string, 0, len(methods))
	for _, m := range methods {
		names = append(names, string(m))
	}
	return names
}

// freshStepProblem renders the refusals of auth.RequireFreshSecondFactor,
// also inside a shared handler's error; nil for any other error. Every
// mapping an operation guarded by it uses asks here first.
func freshStepProblem(err error) *Problem {
	if stale, ok := errors.AsType[*auth.FreshSecondFactorRequiredError](err); ok {
		p := NewProblem(TypeRecentSecondFactorRequired, "This account uses two-step sign-in; enter a code again to do this.")
		p.SecondFactor = &SecondFactorChallenge{Methods: methodNames(stale.Methods)}
		return p
	}
	if errors.Is(err, auth.ErrSecondFactorSessionRequired) {
		return NewProblem(TypePermissionDenied, "This account uses two-step sign-in, so only its own signed-in session can do this.")
	}
	return nil
}

// secondFactorProblem renders the request for a second step and the refusals
// of its answer, with a wrong code at the body member codeField; nil for any
// other error.
func secondFactorProblem(err error, codeField string) *Problem {
	if required, ok := errors.AsType[*auth.SecondFactorRequiredError](err); ok {
		return secondFactorRequiredProblem(required)
	}
	if throttled, ok := errors.AsType[*auth.SecondFactorThrottledError](err); ok {
		return NewProblem(TypeRateLimited, "Too many wrong codes for this account. Try again later.").
			WithRetryAfter(ratelimit.RetryAfterSeconds(throttled.RetryAfter))
	}
	switch {
	case errors.Is(err, auth.ErrSecondFactorChallengeInvalid):
		return NewProblem(TypeChallengeInvalid, "The sign-in has expired or can no longer be completed; sign in again.")
	case errors.Is(err, auth.ErrSecondFactorCodeInvalid):
		return validationProblem(locationBody+"."+codeField, codeInvalid, "The code is wrong or was already used.")
	}
	return nil
}

// secondFactorChangeProblem renders the refusals of a change to the account's
// two-step sign-in. The rest (a changed profile, an ended session, a disabled
// account, a directory's refusal) are appKeyProblem's, as on the key
// operations.
func secondFactorChangeProblem(err error, codeField string) error {
	if p := secondFactorProblem(err, codeField); p != nil {
		return p
	}
	if throttled, ok := errors.AsType[*auth.SignInThrottledError](err); ok {
		return NewProblem(TypeRateLimited, "Too many wrong passwords for this account. Try again later.").
			WithRetryAfter(ratelimit.RetryAfterSeconds(throttled.RetryAfter))
	}
	switch {
	case errors.Is(err, auth.ErrCurrentPasswordInvalid):
		return validationProblem(locationBody+".current_password", codeInvalid, "Current password is incorrect.")
	case errors.Is(err, auth.ErrCurrentPasswordRequired):
		return validationProblem(locationBody+".current_password", codeRequired, "The account's current password is required.")
	case errors.Is(err, auth.ErrSecondFactorEnrollmentOff):
		return NewProblem(TypeCapabilityDisabled, "This server does not let accounts set up two-step sign-in.")
	case errors.Is(err, auth.ErrSecondFactorEnrollmentGone):
		return NewProblem(TypeNotFound, "The authenticator setup has expired or was replaced; start it again.")
	case errors.Is(err, auth.ErrPasswordLoginDisabled):
		return NewProblem(TypeConflict, "This account does not sign in with a password, so it has no second step.")
	case errors.Is(err, auth.ErrSecondFactorNotEnrolled):
		return NewProblem(TypeConflict, "This account does not use two-step sign-in.")
	}
	return appKeyProblem(err)
}

var _ SecondFactorService = (*auth.SecondFactors)(nil)
