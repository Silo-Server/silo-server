package apiv2

import (
	"context"
	"errors"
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
// an impersonated session, or a secondary profile.
type AccountPasswordCapability struct {
	Capability
	RequiresCurrentPassword bool `json:"requires_current_password" doc:"Whether changePassword needs current_password; always true today" example:"true"`
	MinimumPasswordLength   int  `json:"minimum_password_length" doc:"Fewest characters a new password may have. getPasswordPolicy describes the rest of the password policy" example:"8"`
	MaximumPasswordBytes    int  `json:"maximum_password_bytes" doc:"Most UTF-8 bytes a new password may have" example:"72"`
	SignOutOtherSessions    bool `json:"sign_out_other_sessions" doc:"Whether changePassword accepts sign_out_other_sessions. A server that omits this field rejects the member with 422, so send it only when this is true" example:"true"`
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

// bucketPasswordChange is the v1 rate-limit budget POST /auth/account/password
// spends (ratelimit.auth.password_change.*).
const bucketPasswordChange = "password_change"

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
	out := &AccountPasswordCapabilityOutput{CacheControl: cachePrivateNoCache, Body: AccountPasswordCapability{
		Capability:              Capability{State: StateAvailable, Allowed: &allowed},
		RequiresCurrentPassword: view.RequiresCurrentPassword,
		MinimumPasswordLength:   view.MinimumPasswordLength,
		MaximumPasswordBytes:    view.MaximumPasswordBytes,
		SignOutOtherSessions:    view.SignOutOtherSessions,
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
