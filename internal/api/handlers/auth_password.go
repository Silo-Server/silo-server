package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

// AccountPasswordCapabilityView is the self-service password capability of
// one account and active profile.
type AccountPasswordCapabilityView struct {
	// Configured is false when no password service is wired.
	Configured bool
	// ChangePassword is whether this caller may replace the account password.
	ChangePassword          bool
	RequiresCurrentPassword bool
	MinimumPasswordLength   int
	MaximumPasswordBytes    int
	// SignOutOtherSessions is whether ChangePassword can also sign the
	// account out of its other sessions. v1 does not offer it.
	SignOutOtherSessions bool
	// AddPasswordAccount is whether the account's state lets the caller's
	// own login session add a password (auth.AppKeySignIn.AddPasswordAvailable):
	// it has none, no sign-in provider manages it, password sign-in's rule
	// accepts it, and the session is live and not tied to a sign-in provider
	// identity that has since been removed. The rest of the session and
	// profile rules are the route's.
	AddPasswordAccount bool
}

// AccountPasswordCapability answers the password capability for the caller
// and its declared profile. v1 GET /auth/account/capability and v2
// getAccountPasswordCapability both call it.
func (h *AuthHandler) AccountPasswordCapability(ctx context.Context, claims *auth.Claims, profileID string) (AccountPasswordCapabilityView, error) {
	allowed, err := h.passwordChangeAllowed(ctx, claims, profileID)
	if err != nil {
		return AccountPasswordCapabilityView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to verify the active profile")
	}
	if allowed && h.passwords != nil {
		allowed, err = h.passwords.PasswordChangeAvailable(ctx, claims.UserID)
		if err != nil {
			return AccountPasswordCapabilityView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to load password capabilities")
		}
	} else {
		allowed = false
	}
	policy, err := h.PasswordPolicy(ctx)
	if err != nil {
		return AccountPasswordCapabilityView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to load the password policy")
	}
	addPassword := false
	if h.appKeys != nil && claims.IsOwnLoginSession() {
		addPassword, err = h.appKeys.AddPasswordAvailable(ctx, claims.UserID, claims.SessionID)
		if err != nil {
			return AccountPasswordCapabilityView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to load password capabilities")
		}
	}
	return AccountPasswordCapabilityView{
		Configured:              h.passwords != nil,
		ChangePassword:          allowed,
		RequiresCurrentPassword: true,
		MinimumPasswordLength:   policy.MinimumLength,
		MaximumPasswordBytes:    auth.MaximumPasswordBytes,
		SignOutOtherSessions:    h.passwords != nil,
		AddPasswordAccount:      addPassword,
	}, nil
}

// AddPassword gives the caller's account, which has no password, its first
// one (auth.AppKeySignIn.AddPassword). v2 addAccountPassword calls it after
// its session and main-profile checks, with the profile it checked. The auth
// sentinels and password rule errors pass through unchanged for the route to
// map; without app key sign-in wired it answers 503.
func (h *AuthHandler) AddPassword(ctx context.Context, claims *auth.Claims, acting auth.ActingProfile, newPassword string) error {
	if h.appKeys == nil {
		return apiError(http.StatusServiceUnavailable, "password_change_unavailable", "Adding a password is unavailable")
	}
	return h.appKeys.AddPassword(ctx, claims, acting, newPassword)
}

// AuthorizePasswordChange decides whether the caller may replace the account
// password before any body is read: the active profile must be the primary
// one (or an admin with no profile selected), and a password service must be
// wired. v1 POST /auth/account/password and v2 changePassword both call it,
// then ChangePassword.
func (h *AuthHandler) AuthorizePasswordChange(ctx context.Context, claims *auth.Claims, profileID string) error {
	allowed, err := h.passwordChangeAllowed(ctx, claims, profileID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to verify the active profile")
	}
	if !allowed {
		return apiError(http.StatusForbidden, "password_change_forbidden", "Changing the account password requires the account's primary profile")
	}
	if h.passwords == nil {
		return apiError(http.StatusServiceUnavailable, "password_change_unavailable", "Password changes are unavailable")
	}
	return nil
}

// ChangePassword replaces the account password after AuthorizePasswordChange
// allowed it, and with signOutOtherSessions signs the account out everywhere
// except the caller's session. A rejected password names the member in Field
// so v2 renders it as a validation problem there.
func (h *AuthHandler) ChangePassword(ctx context.Context, claims *auth.Claims, currentPassword, newPassword string, signOutOtherSessions bool) error {
	if currentPassword == "" || newPassword == "" {
		return apiError(http.StatusBadRequest, "bad_request", "Current password and new password are required")
	}
	err := h.passwords.ChangePassword(ctx, claims.UserID, claims.SessionID, currentPassword, newPassword, signOutOtherSessions)
	if apiErr := passwordPolicyError(err, "new_password"); apiErr != nil {
		return apiErr
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, auth.ErrCurrentPasswordInvalid):
		return &APIError{Status: http.StatusBadRequest, Code: "invalid_current_password", Message: "Current password is incorrect", Field: "current_password"}
	case errors.Is(err, auth.ErrPasswordUnchanged):
		return &APIError{Status: http.StatusBadRequest, Code: codeWeakPassword, Message: "Choose a password different from the temporary one", Field: "new_password"}
	case errors.Is(err, auth.ErrPasswordLoginDisabled):
		return apiError(http.StatusConflict, "password_login_disabled", "This account does not use local password sign-in")
	}
	if apiErr := busyError(err); apiErr != nil {
		return apiErr
	}
	return apiError(http.StatusInternalServerError, "internal_error", "Failed to change password")
}

func (h *AuthHandler) passwordChangeAllowed(ctx context.Context, claims *auth.Claims, profileID string) (bool, error) {
	if claims == nil || claims.TokenType != auth.TokenTypeAccess || claims.SessionID == "" || claims.ImpersonatorUserID != nil {
		return false, nil
	}
	// A session holding a temporary password can do nothing else, including
	// pick a profile, and was opened by whoever knew the account password.
	if claims.PasswordChangeRequired {
		return true, nil
	}
	profileID = strings.TrimSpace(profileID)
	if profileID == "" {
		return claims.Role == models.RoleAdmin, nil
	}
	if h.checkPrimaryProfile == nil {
		return false, nil
	}
	isPrimary, found, err := h.checkPrimaryProfile(ctx, claims.UserID, profileID)
	if err != nil {
		return false, err
	}
	return found && isPrimary, nil
}
