package apiv2

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/auth/passwordhash"
	"github.com/Silo-Server/silo-server/internal/models"
)

// The account domain: the login account, independent of any profile.

// Impersonation says an administrator is acting as this account.
type Impersonation struct {
	Active               bool   `json:"active" doc:"Always true when the object is present" example:"true"`
	ImpersonatorUserID   ID     `json:"impersonator_user_id" doc:"The administrator account acting as this account" example:"7"`
	ImpersonatorUsername string `json:"impersonator_username" doc:"The administrator's username; empty when the account no longer exists" example:"alice"`
}

// Account is the authenticated caller's login account.
type Account struct {
	ID                     ID             `json:"id" doc:"Account identifier" example:"1"`
	Username               string         `json:"username" doc:"Login name" example:"alice"`
	Email                  string         `json:"email" doc:"Contact email; empty when none is set" example:"alice@example.test"`
	Role                   string         `json:"role" enum:"admin,user" doc:"Server-wide role" example:"user"`
	Permissions            []Permission   `json:"permissions" doc:"Assignable permissions the account holds after its access group's mask; empty for a disabled account. An admin lists only explicitly assigned permissions: its role grants every permission only while it acts as administrator (on the primary profile, or with no profile on a household that does not require one), and clients apply that grant from role and profile" example:"[\"marker_edit\"]"`
	DownloadAllowed        bool           `json:"download_allowed" doc:"Whether the effective policy permits downloads" example:"true"`
	PasswordChangeRequired bool           `json:"password_change_required" doc:"Whether the account holds a temporary password. Until changePassword replaces it, the session may only read the account, change the password, and log out; other operations return 403 password_change_required. Refresh the tokens after the change to lift the restriction" example:"false"`
	Impersonation          *Impersonation `json:"impersonation,omitempty" doc:"Present only while an administrator impersonates this account"`
}

// AccountOutput is the getCurrentUser response.
type AccountOutput struct {
	Body Account
}

// AccountPasswordCapability is the self-service password capability document
// of the caller's account and declared profile. The password is
// account-wide, so allowed is true only for the primary profile (or an admin
// with no profile declared) on a plain login session: never for an API key,
// an impersonated session, or a secondary profile. add_password answers the
// same for addAccountPassword, by that operation's rules: an account with no
// password gets add_password true and allowed false.
type AccountPasswordCapability struct {
	Capability
	RequiresCurrentPassword bool `json:"requires_current_password" doc:"True: changePassword always needs current_password. An account with no password adds one with addAccountPassword instead (see add_password)" example:"true"`
	MinimumPasswordLength   int  `json:"minimum_password_length" doc:"Fewest characters a new password may have. getPasswordPolicy describes the rest of the password policy" example:"8"`
	MaximumPasswordBytes    int  `json:"maximum_password_bytes" doc:"Most UTF-8 bytes a new password may have" example:"72"`
	SignOutOtherSessions    bool `json:"sign_out_other_sessions" doc:"Whether changePassword accepts sign_out_other_sessions. A server that omits this field rejects the member with 422, so send it only when this is true" example:"true"`
	AddPassword             bool `json:"add_password" doc:"Whether addAccountPassword would accept this caller now: its own login session (not an API key, an administrator acting as the account, a session another app's key or demo sign-in opened, or one tied to a sign-in provider identity that has since been removed), as the household's verified main profile, on an account with no password that no sign-in provider manages and that may sign in with a local password on this server. It stays true for a session the operation refuses with 403 recent_sign_in_required: a device sign-in session older than its 10-minute window or not approved from the Silo app or a password or sign-in provider session, and every session with no recorded origin, since nothing records how it was approved. The answer can be stale; the operation decides again. A server that omits the field has no addAccountPassword" example:"false"`
}

// AccountPasswordCapabilityOutput is the getAccountPasswordCapability response.
type AccountPasswordCapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         AccountPasswordCapability
}

// ChangePasswordInput replaces the account password.
type ChangePasswordInput struct {
	RawBody []byte
	Body    struct {
		CurrentPassword      string `json:"current_password" minLength:"1" maxLength:"1024" doc:"The password in use" example:"correct horse battery staple"`
		NewPassword          string `json:"new_password" minLength:"1" maxLength:"1024" doc:"The replacement; getPasswordPolicy describes the rules it must meet" example:"margin fossil quench hollow"`
		SignOutOtherSessions bool   `json:"sign_out_other_sessions,omitempty" doc:"Also sign the account out everywhere except this session, in the same transaction: its other login sessions (including View as user sessions it opened or that view it), its Jellyfin- and Audiobookshelf-compatible sessions, and device sign-ins it approved that were not collected yet. API keys are kept. False or omitted signs nothing else out" example:"false"`
	}
}

// AddAccountPasswordInput gives an account with no password its first one.
type AddAccountPasswordInput struct {
	RawBody []byte
	Body    struct {
		NewPassword string `json:"new_password" minLength:"1" maxLength:"1024" doc:"The password; getPasswordPolicy describes the rules it must meet" example:"margin fossil quench hollow"`
	}
}

// bucketPasswordChange is the v1 rate-limit budget POST /auth/account/password
// spends (ratelimit.auth.password_change.*). addAccountPassword spends it too.
const bucketPasswordChange = "password_change"

// addAccountPasswordDescription is addAccountPassword's contract text.
const addAccountPasswordDescription = "Gives the caller's account, which has no password, its first one, with no current password to prove: an account that joined through the Silo app with app keys only, for example. Only the account's own login session may call it, a session opened by device sign-in included: an API key, an administrator acting as the account, and a session another app's key or demo sign-in opened are 403 permission_denied, and so is a caller who is not an administrator while the server is in demo mode. So is a session tied to a sign-in provider identity that has since been removed (unlinked, or its plugin uninstalled): an administrator can give the account a password. A session opened by device sign-in may add a password only within 10 minutes of being opened and only when the person approved that sign-in from the Silo app or a password or sign-in provider session (or approved it in advance); a session with no record of how it was opened has no approval recorded and never may. Either is otherwise 403 recent_sign_in_required, and the person signs in again, approving from the Silo app. " +
	"An account that has a password is 409 conflict: it changes it with changePassword. An account a sign-in provider manages (it has a sign-in provider account at a provider that is not a network provider only; linking one turned its own password sign-in off) is 403 local_login_disabled: an administrator can give it a password. The password must also be able to sign in on this server: a break-glass account always may; any other is 403 local_login_disabled while auth.local_password_login is off, and 403 not_permitted while a network sign-in provider refuses the account. " +
	"The password passes the rules changePassword checks (422 at body.new_password). The operation stores it, turns the account's own password sign-in on, and ends the account's sign-in links (the link, the app code its redeem left and its set-password token). It signs nothing out: the account's sessions, app keys and device sign-ins stay, since no password they could have come from existed. Spends the password_change rate-limit budget that changePassword spends. Audited as user.password_added. Answers 204. getAccountPasswordCapability's add_password says beforehand whether this caller may." + mainProfileRule

func registerAccount(reg *Registry) {
	Register(reg, Operation{
		Operation: humaOp(http.MethodGet, Prefix+"/account/me", "getCurrentUser", "account",
			"Get the authenticated caller's login account."),
		Class:         ClassAuthenticated,
		ServiceBacked: true,
		Origins:       grantedCurrentUser,
	}, reg.getCurrentUser)
	Register(reg, Operation{
		Operation: humaOp(http.MethodGet, Prefix+"/account/password/capability", "getAccountPasswordCapability", "account",
			"Describe whether the caller may change the account password."),
		Class: ClassProfileScoped, ProfileOptional: true, ServiceBacked: true,
		Origins: grantedCapability,
	}, reg.getAccountPasswordCapability)
	change := humaOp(http.MethodPost, Prefix+"/account/password", "changePassword", "account",
		"Replace the account password.")
	change.Description = setupCodeSessionNote[1:]
	// A secondary profile, an API key or an impersonated session is 403
	// permission_denied; an account without local password sign-in is 409
	// conflict; a wrong current password or a rejected new one is 422 at the
	// member.
	change.Errors = []int{http.StatusForbidden, http.StatusConflict}
	// The current-password check is a credential check, so the operation
	// spends v1's dedicated password_change budget (10/min, burst 5, per
	// client IP) rather than the generic authenticated limiter: a caller
	// holding a session but not the password cannot brute-force it.
	Register(reg, Operation{
		Operation:   change,
		RetrySafety: RetrySafetyNaturalIdempotent,
		Class:       ClassProfileScoped, ProfileOptional: true, ServiceBacked: true,
		RateLimitBucket: bucketPasswordChange,
		Audited:         true,
		// Demo visitors share one account: a new password locks the others out.
		DemoRestricted: true,
		Origins:        grantedRefusedAccount,
	}, reg.changePassword)
	add := humaOp(http.MethodPost, Prefix+"/account/password/add", "addAccountPassword", "account",
		"Give an account with no password its first one.")
	add.Description = addAccountPasswordDescription + setupCodeSessionNote
	add.DefaultStatus = http.StatusNoContent
	add.Errors = []int{http.StatusForbidden, http.StatusConflict}
	Register(reg, withOrigins(mainProfileOnly(Operation{
		Operation: add,
		// A repeat after a lost 204 answers 409 and changes nothing.
		RetrySafety:     RetrySafetyNaturalIdempotent,
		ServiceBacked:   true,
		RateLimitBucket: bucketPasswordChange,
		Audited:         true,
		// Demo visitors share one account: a password locks the others out.
		DemoRestricted: true,
	}), grantedRefusedSignIn), reg.addAccountPassword)
}

// getAccountPasswordCapability answers from the same decision v1 GET
// /auth/account/capability makes, for the profile viewer access resolved from
// the optional X-Profile-Id. v1's change_password is the capability head's
// allowed; a server without a password service is state not_configured.
func (reg *Registry) getAccountPasswordCapability(ctx context.Context, _ *CapabilityInput) (*AccountPasswordCapabilityOutput, error) {
	if reg.deps.Accounts == nil {
		return &AccountPasswordCapabilityOutput{Body: AccountPasswordCapability{Capability: Capability{State: StateNotConfigured}}}, nil
	}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	view, err := reg.deps.Accounts.AccountPasswordCapability(ctx, claims, profileFrom(ctx))
	if err != nil {
		return nil, serviceProblem(err)
	}
	allowed := view.ChangePassword && demoAllows(ctx, reg.deps.DemoSettings)
	if allowed {
		// changePassword refuses a session another app or demo sign-in
		// opened (credentialSessionProblem).
		var p *Problem
		if allowed, p = reg.sessionMayIssueCredential(ctx, claims); p != nil {
			return nil, p
		}
	}
	addPassword, p := reg.addPasswordOffered(ctx, claims, view.AddPasswordAccount)
	if p != nil {
		return nil, p
	}
	out := &AccountPasswordCapabilityOutput{CacheControl: cachePrivateNoCache, Body: AccountPasswordCapability{
		Capability:              Capability{State: StateAvailable, Allowed: &allowed},
		RequiresCurrentPassword: view.RequiresCurrentPassword,
		MinimumPasswordLength:   view.MinimumPasswordLength,
		MaximumPasswordBytes:    view.MaximumPasswordBytes,
		SignOutOtherSessions:    view.SignOutOtherSessions,
		AddPassword:             addPassword,
	}}
	if !view.Configured {
		out.Body.State = StateNotConfigured
	}
	return out, nil
}

// changePassword runs the same two steps as v1 POST /auth/account/password:
// the authority check for the declared profile, then the replacement. Only
// v2 offers sign_out_other_sessions.
func (reg *Registry) changePassword(ctx context.Context, in *ChangePasswordInput) (*struct{}, error) {
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	if reg.deps.Accounts == nil {
		return nil, unavailable("account")
	}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	// A new password is a way in that outlives the session setting it.
	if p := reg.credentialSessionProblem(ctx, claims); p != nil {
		return nil, p
	}
	if err := reg.deps.Accounts.AuthorizePasswordChange(ctx, claims, profileFrom(ctx)); err != nil {
		return nil, passwordProblem(err)
	}
	if err := reg.deps.Accounts.ChangePassword(ctx, claims, in.Body.CurrentPassword, in.Body.NewPassword, in.Body.SignOutOtherSessions); err != nil {
		return nil, passwordProblem(err)
	}
	return nil, nil
}

// addPasswordOffered is the capability's add_password: whether
// addAccountPassword would pass its gates for this caller now. account is
// the account-state part the service answered (no password, no managing
// provider, password sign-in's rule); this adds the operation's own checks
// in its order: the account's own login session, demo mode, how the session
// was opened, and the verified main profile. A refusal is false, never a
// problem; only a failure to read is one.
func (reg *Registry) addPasswordOffered(ctx context.Context, claims *auth.Claims, account bool) (bool, *Problem) {
	// A session that must change its temporary password first is refused
	// at authentication (password_change_required) for every route but the
	// change itself.
	if !account || !claims.IsOwnLoginSession() || claims.PasswordChangeRequired || !demoAllows(ctx, reg.deps.DemoSettings) ||
		reg.deps.AppKeys == nil || !reg.memberPermitted(ctx, "getAccountPasswordCapability add_password") {
		return false, nil
	}
	if ok, p := reg.sessionMayIssueCredential(ctx, claims); !ok || p != nil {
		return false, p
	}
	_, err := verifiedMainProfile(ctx, reg.deps.AppKeys)
	if err == nil {
		return true, nil
	}
	p, _ := errors.AsType[*Problem](err)
	switch {
	case p == nil:
		return false, serviceProblem(err)
	case p.Type == TypeMainProfileRequired.URI(), p.Type == TypeProfileVerificationRequired.URI():
		return false, nil
	}
	return false, p
}

// addAccountPassword gives an account with no password its first one. Its
// session rule is changePassword's (the account's own login session, not one
// another app or demo sign-in opened), and its profile rule the key
// operations' (verifiedMainProfile). The service decides the rest under the
// account lock, against the profile checked here: a device sign-in's session
// passes only within auth.AddPasswordDeviceSignInWindow of being opened and
// only when the person's own app or a password or provider session approved
// it, since a person with only app keys reaches the site no other way, but a
// TV or shared device may hold such a session.
func (reg *Registry) addAccountPassword(ctx context.Context, in *AddAccountPasswordInput) (*struct{}, error) {
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	if reg.deps.Accounts == nil {
		return nil, unavailable("account")
	}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	if !claims.IsOwnLoginSession() {
		return nil, appKeyProblem(auth.NotOwnSessionError(claims))
	}
	// A password is a way in that outlives the session setting it.
	if p := reg.credentialSessionProblem(ctx, claims); p != nil {
		return nil, p
	}
	if reg.deps.AppKeys == nil {
		return nil, unavailable("account")
	}
	acting, err := verifiedMainProfile(ctx, reg.deps.AppKeys)
	if err != nil {
		return nil, err
	}
	if err := reg.deps.Accounts.AddPassword(ctx, claims, acting, in.Body.NewPassword); err != nil {
		return nil, addPasswordProblem(err)
	}
	return nil, nil
}

// addPasswordProblem renders addAccountPassword's refusals. The rest
// (auth.ErrActingProfileChanged, an ended session, a disabled account) are
// appKeyProblem's, as on the key operations.
func addPasswordProblem(err error) error {
	if p, ok := passwordRuleProblem(err, "new_password"); ok {
		return p
	}
	switch {
	case errors.Is(err, passwordhash.ErrBusy):
		return passwordHashBusyProblem()
	case errors.Is(err, auth.ErrPasswordAlreadySet):
		return NewProblem(TypeConflict, "This account already has a password; change it with changePassword.")
	case errors.Is(err, auth.ErrPasswordProviderManaged):
		return NewProblem(TypeLocalLoginDisabled, "A sign-in provider manages this account's sign-in; an administrator can give it a password.")
	case errors.Is(err, auth.ErrLocalLoginDisabled):
		return NewProblem(TypeLocalLoginDisabled, "This server has local passwords turned off; a password could not sign this account in.")
	case errors.Is(err, auth.ErrNotPermitted):
		return NewProblem(TypeNotPermitted, "The sign-in provider does not permit this account to sign in with a password.")
	case errors.Is(err, auth.ErrRecentSignInRequired):
		return NewProblem(TypeRecentSignInRequired, fmt.Sprintf("Sign in to this site again and approve the sign-in from the Silo app, then add the password within %d minutes.", int(auth.AddPasswordDeviceSignInWindow.Minutes())))
	case errors.Is(err, auth.ErrSessionIdentityGone):
		return NewProblem(TypePermissionDenied, "This session is tied to a sign-in provider identity that has since been removed; an administrator can give the account a password.")
	}
	if _, ok := errors.AsType[*handlers.APIError](err); ok {
		return passwordProblem(err)
	}
	return appKeyProblem(err)
}

// passwordProblem renders a password-change refusal. A rejected member (the
// wrong current password, a new one outside the limits; v1 400
// invalid_current_password, weak_password, password_too_long) is a
// validation problem at that member; a missing password service is 503
// dependency_unavailable (v1 503 password_change_unavailable); everything
// else follows the v1 status (403 permission_denied, 409 conflict).
func passwordProblem(err error) *Problem {
	if p, ok := passwordRuleProblem(err, "new_password"); ok {
		return p
	}
	var apiErr *handlers.APIError
	if errors.As(err, &apiErr) {
		if apiErr.Field != "" {
			return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
				WithErrors(ProblemError{Location: locationBody + "." + apiErr.Field, Code: codeInvalid, Detail: apiErr.Message + "."})
		}
		if errors.Is(err, passwordhash.ErrBusy) {
			return passwordHashBusyProblem()
		}
		if apiErr.Status == http.StatusServiceUnavailable {
			return NewProblem(TypeDependencyUnavailable, apiErr.Message+".").WithRetryAfter(30)
		}
	}
	return serviceProblem(err)
}

// getCurrentUser answers from the same account lookup v1 GET /auth/me uses.
func (reg *Registry) getCurrentUser(ctx context.Context, _ *struct{}) (*AccountOutput, error) {
	if reg.deps.Accounts == nil {
		return nil, unavailable("account")
	}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	view, err := reg.deps.Accounts.CurrentUser(ctx, claims)
	if err != nil {
		return nil, serviceProblem(err)
	}
	return &AccountOutput{Body: reg.accountForSession(view, judgedKind(claims))}, nil
}

// accountForSession is the account a session of kind reads about itself:
// the current-user read and a sealed reply's tokens.user both build it here,
// so the two always agree. A session another app's key opened gets the
// email as the shape's "none" (the person's address is not an app's to
// read), download_allowed false when every download operation is refused to
// it, and only the permissions whose operations are not all refused to it
// (permittedPermissions); everything else is the account's.
func (reg *Registry) accountForSession(view handlers.UserView, kind auth.SessionKind) Account {
	out := accountFromView(view)
	out.Permissions = reg.permittedPermissions(kind, out.Permissions)
	out.DownloadAllowed = out.DownloadAllowed && reg.memberPermittedFor(kind, "getCurrentUser download_allowed")
	if kind == auth.SessionKindGrantedApp {
		out.Email = ""
	}
	return out
}

func accountFromView(v handlers.UserView) Account {
	out := Account{
		ID:                     IDFromInt(int64(v.ID)),
		Username:               v.Username,
		Email:                  v.Email,
		Role:                   roleOf(v.Role),
		Permissions:            permissionsOf(v.PolicyPermissions),
		DownloadAllowed:        v.DownloadAllowed,
		PasswordChangeRequired: v.PasswordChangeRequired,
	}
	if v.Impersonation != nil {
		out.Impersonation = &Impersonation{
			Active:               v.Impersonation.Active,
			ImpersonatorUserID:   IDFromInt(int64(v.Impersonation.ImpersonatorUserID)),
			ImpersonatorUsername: v.Impersonation.ImpersonatorUsername,
		}
	}
	return out
}

// roleOf keeps the stored role inside the declared enum: the accounts table
// only holds admin and user, and anything else is reported as the least
// privileged value rather than as a value the contract does not name.
func roleOf(role string) string {
	if role == models.RoleAdmin {
		return models.RoleAdmin
	}
	return models.RoleUser
}
