package apiv2

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
)

// Two-step sign-in: the second step of a password login, and the account's
// own authenticator app and recovery codes (docs/auth-api.md, "Two-step
// sign-in").

// secondFactorDomain names two-step sign-in in its problems.
const secondFactorDomain = "two-step sign-in"

// SecondFactorChallenge is the second_factor member of a
// second_factor_required problem.
type SecondFactorChallenge struct {
	Challenge string   `json:"challenge,omitempty" doc:"What completeLoginSecondFactor, or completeAppSignInSecondFactor for signInAppWithPassword, answers for: secret, single use and valid until expires_at. Absent on continueAppSignIn and the account's own two-step sign-in operations, which are sent again with second_factor" example:"Zm9yIGRvY3VtZW50YXRpb24gb25seSwgbm90IGEga2V5"`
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
	SignIn     bool     `json:"sign_in" doc:"Whether login accepts second_factor and completeLoginSecondFactor completes it" example:"true"`
	Enrollment bool     `json:"enrollment" doc:"Whether an account can set up an authenticator app now (beginTOTPEnrollment, confirmTOTPEnrollment). While it is false an account that already has one still signs in with it, removes it and replaces its recovery codes" example:"false"`
	Methods    []string `json:"methods" nullable:"false" doc:"The methods this server knows: totp, recovery_code. More values may be added; ignore an unknown one" example:"[\"totp\",\"recovery_code\"]"`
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
	Enrolled bool `json:"enrolled" doc:"Whether a password sign-in to this account asks for a second step" example:"true"`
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
		SecondFactor    *SecondFactorAnswer `json:"second_factor,omitempty" doc:"Required when the account already has two-step sign-in"`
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
	}
}

// SecondFactorChangeInput proves the account's password and second step.
type SecondFactorChangeInput struct {
	RawBody []byte
	Body    struct {
		CurrentPassword string              `json:"current_password" minLength:"1" maxLength:"1024" doc:"The password the account signs in with" example:"correct horse battery staple"`
		SecondFactor    *SecondFactorAnswer `json:"second_factor,omitempty" doc:"A code from the authenticator app or a recovery code. Left out, the answer is 403 second_factor_required with the methods the account has"`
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
		"The account's wrong codes are also counted across challenges, recovery codes separately from authenticator codes, and a right password never resets the count; past the limit the answer is 429 rate_limited with Retry-After. The other refusals are login's. Spends the login rate-limit budget. A recovery code that signs in is audited as user.recovery_code_used."
	secondFactorChangeRule  = " Only the account's own login session may call it: an API key, an administrator acting as the account, a session another app's key or demo sign-in opened, and a caller who is not an administrator while the server is in demo mode are 403 permission_denied. A wrong password is 422 at body.current_password, a wrong or already used code 422 at body.second_factor.code, and an account that signs in with no password 409 conflict. Too many wrong passwords or codes are 429 rate_limited with Retry-After. Spends the password_change rate-limit budget." + secondFactorProfileRule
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
		op.Description = description + secondFactorChangeRule
		op.Errors = []int{http.StatusForbidden, http.StatusConflict}
		return withOrigins(mainProfileOnly(Operation{
			Operation:       op,
			RetrySafety:     retry,
			ServiceBacked:   true,
			RateLimitBucket: bucketPasswordChange,
			Audited:         true,
			// Demo visitors share one account: a second step locks the
			// others out.
			DemoRestricted: true,
		}), grantedRefusedSignIn)
	}
	Register(reg, change("totp", "beginTOTPEnrollment", "Start setting up an authenticator app.",
		"Proves the password, and the second step when the account already has two-step sign-in, and answers a new key for the authenticator app. Nothing changes until confirmTOTPEnrollment gets a code from it. The setup lasts 10 minutes, belongs to this session, replaces an earlier unconfirmed one, and ends when the password or two-step sign-in changes. While getSecondFactorCapability answers enrollment false this is 409 capability_disabled.",
		RetrySafetyNonRetryable), reg.beginTOTPEnrollment)
	confirm := change("totp/confirm", "confirmTOTPEnrollment", "Finish setting up an authenticator app.",
		"Turns the app on once a code from it matches; from then on a password sign-in to the account asks for a second step. The first app also makes the account's recovery codes, answered here and never again. Replacing an app ends the old one, keeps the recovery codes and answers an empty list. It takes no password: beginTOTPEnrollment proved it for this session. A setup that is unknown, expired, another session's or overtaken by a change is 404 not_found, and a wrong code 422 at body.code. Audited as user.second_factor_added.",
		RetrySafetyNonRetryable)
	confirm.Errors = append(confirm.Errors, http.StatusNotFound)
	Register(reg, confirm, reg.confirmTOTPEnrollment)
	remove := change("totp/remove", "removeTOTP", "Remove the authenticator app and turn two-step sign-in off.",
		"Deletes the app and the recovery codes; the password alone signs in again. An account without two-step sign-in is 409 conflict. Audited as user.second_factor_removed. Answers 204.",
		// A repeat after a lost 204 answers 409 and changes nothing.
		RetrySafetyNaturalIdempotent)
	remove.DefaultStatus = http.StatusNoContent
	Register(reg, remove, reg.removeTOTP)
	Register(reg, change("recovery-codes", "regenerateRecoveryCodes", "Replace the account's recovery codes.",
		"Makes a new set, answered here and never again; the old codes stop working. An account without two-step sign-in is 409 conflict. Audited as user.recovery_codes_regenerated.",
		RetrySafetyNonRetryable), reg.regenerateRecoveryCodes)
}

func (reg *Registry) getSecondFactorCapability(context.Context, *CapabilityInput) (*SecondFactorCapabilityOutput, error) {
	body := SecondFactorCapability{Capability: Capability{State: StateNotConfigured}, Methods: []string{}}
	if f := reg.deps.SecondFactors; f != nil {
		body = SecondFactorCapability{
			Capability: Capability{State: StateAvailable},
			SignIn:     true,
			Enrollment: f.EnrollmentEnabled(),
			Methods:    []string{string(auth.SecondFactorTOTP), string(auth.SecondFactorRecoveryCode)},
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
		Challenge: in.Body.Challenge,
		Answer:    *in.Body.domain(),
		IP:        clientip.FromContext(ctx),
	}
	if r := requestFrom(ctx); r != nil {
		input.DeviceName = r.UserAgent()
	}
	view, err := reg.deps.Sessions.CompleteSecondFactor(withClientDevice(ctx), input)
	if err != nil {
		if p := secondFactorProblem(err, "code"); p != nil {
			return nil, p
		}
		return nil, loginProblem(err)
	}
	return &LoginOutput{Body: tokenPairFromView(view)}, nil
}

// secondFactorCaller is the caller every operation on the account's own
// two-step sign-in requires, addAccountPassword's: the account's own login
// session, not one another app or demo sign-in opened, acting as the verified
// main profile. The service checks the session and profile again under the
// account lock.
func (reg *Registry) secondFactorCaller(ctx context.Context) (*auth.Claims, auth.ActingProfile, error) {
	none := auth.ActingProfile{}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, none, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	if !claims.IsOwnLoginSession() {
		return nil, none, appKeyProblem(auth.NotOwnSessionError(claims))
	}
	if p := reg.credentialSessionProblem(ctx, claims); p != nil {
		return nil, none, p
	}
	if reg.deps.SecondFactors == nil || reg.deps.AppKeys == nil {
		return nil, none, unavailable(secondFactorDomain)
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
	status, err := reg.deps.SecondFactors.Status(ctx, claims.UserID)
	if err != nil {
		return nil, serviceProblem(err)
	}
	body := AccountSecondFactor{
		Enrolled:               status.Enrolled,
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

func (reg *Registry) confirmTOTPEnrollment(ctx context.Context, in *ConfirmTOTPEnrollmentInput) (*RecoveryCodesOutput, error) {
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	claims, acting, err := reg.secondFactorCaller(ctx)
	if err != nil {
		return nil, err
	}
	codes, err := reg.deps.SecondFactors.ConfirmTOTP(ctx, claims, acting, in.Body.EnrollmentID, in.Body.Code)
	if err != nil {
		return nil, secondFactorChangeProblem(err, "code")
	}
	return recoveryCodesOutput(codes), nil
}

func (reg *Registry) removeTOTP(ctx context.Context, in *SecondFactorChangeInput) (*struct{}, error) {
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
	p.SecondFactor = &SecondFactorChallenge{Challenge: required.Challenge, Methods: make([]string, 0, len(required.Methods))}
	for _, m := range required.Methods {
		p.SecondFactor.Methods = append(p.SecondFactor.Methods, string(m))
	}
	if required.Challenge != "" {
		expires := NewInstant(required.ExpiresAt)
		p.SecondFactor.ExpiresAt = &expires
	}
	return p
}

// secondFactorProblem renders the refusals of a second-step answer, with a
// wrong code at the body member codeField; nil for any other error.
func secondFactorProblem(err error, codeField string) *Problem {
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
	if required, ok := errors.AsType[*auth.SecondFactorRequiredError](err); ok {
		return secondFactorRequiredProblem(required)
	}
	if throttled, ok := errors.AsType[*auth.SignInThrottledError](err); ok {
		return NewProblem(TypeRateLimited, "Too many wrong passwords for this account. Try again later.").
			WithRetryAfter(ratelimit.RetryAfterSeconds(throttled.RetryAfter))
	}
	switch {
	case errors.Is(err, auth.ErrCurrentPasswordInvalid):
		return validationProblem(locationBody+".current_password", codeInvalid, "Current password is incorrect.")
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
