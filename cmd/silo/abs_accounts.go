package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

// absAccountAdministration is the slice of Silo's account administration
// (*handlers.AdminHandler) the Audiobookshelf user routes change accounts
// through, so they apply its rules: the Owner rules, the password policy,
// break-glass, access groups, and the sign-outs a change requires.
type absAccountAdministration interface {
	GetAdminAccount(ctx context.Context, id int) (handlers.AdminAccountView, error)
	CreateAdminAccount(ctx context.Context, input auth.CreateAccountInput) (int, error)
	UpdateAdminAccount(ctx context.Context, id int, revision, groupRevision int64, input models.UpdateUserInput) (int64, error)
	DeleteAdminAccount(ctx context.Context, id int, revision, groupRevision int64) error
}

// absPasswordChanger is Silo's self-service password change
// (*handlers.AuthHandler).
type absPasswordChanger interface {
	ChangePassword(ctx context.Context, claims *auth.Claims, currentPassword, newPassword string, signOutOtherSessions bool) error
}

// absAccountManager implements abs.AccountManager on Silo's account
// administration and password change.
type absAccountManager struct {
	admin     absAccountAdministration
	passwords absPasswordChanger
	pool      *pgxpool.Pool
}

var _ abs.AccountManager = (*absAccountManager)(nil)

// absAccountUpdateAttempts bounds the retries of an update that raced another
// change to the account.
const absAccountUpdateAttempts = 3

// absAsActor is ctx as account actorID acting through its authenticated ABS
// credential, which is how Silo's account administration identifies who makes a
// change.
func absAsActor(ctx context.Context, actorID string) (context.Context, error) {
	id, ok := absAccountID(actorID)
	if !ok {
		return nil, abs.ErrAdminForbidden
	}
	claims := &auth.Claims{UserID: id, Role: models.RoleAdmin, TokenType: auth.TokenTypeAccess}
	if _, keyID, hasCred := abs.RequestCredential(ctx); hasCred && keyID != 0 {
		claims.TokenType = auth.TokenTypeAPIKey
		claims.APIKeyID = keyID
	}
	return apimw.SetClaims(ctx, claims), nil
}

// absPlaceholderEmail is the reserved address an account created without one
// gets: Silo accounts need an email, and .invalid can never be delivered or
// asserted by a sign-in provider (RFC 2606).
func absPlaceholderEmail() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "abs-" + hex.EncodeToString(b) + "@audiobookshelf.invalid", nil
}

// CreateAccount implements abs.AccountManager with a default profile named
// after the account, as Silo's account administration creates one. An
// account asked for disabled is disabled right after; if that fails it is
// deleted again, so it never stays enabled.
func (m *absAccountManager) CreateAccount(ctx context.Context, actorID string, in abs.NewAccount) (string, error) {
	ctx, err := absAsActor(ctx, actorID)
	if err != nil {
		return "", err
	}
	email := in.Email
	if email == "" {
		if email, err = absPlaceholderEmail(); err != nil {
			return "", err
		}
	}
	role := models.RoleUser
	if in.Admin {
		role = models.RoleAdmin
	}
	enabled := !in.Disabled
	id, err := m.admin.CreateAdminAccount(ctx, auth.CreateAccountInput{
		User: models.CreateUserInput{
			Username: in.Username, Email: email, Password: in.Password, Role: role,
			Enabled: &enabled, LibraryIDs: in.LibraryIDs, DownloadAllowed: in.DownloadAllowed,
		},
		DefaultProfile: auth.DefaultProfileOptions{Enabled: true, Name: in.Username},
	})
	if err != nil {
		return "", m.accountError(ctx, in.Username, err)
	}
	return strconv.Itoa(id), nil
}

// UpdateAccount implements abs.AccountManager. It reads the account, maps
// the changes onto it, and saves them guarded by the revision it read,
// rereading when another change got there first.
func (m *absAccountManager) UpdateAccount(ctx context.Context, actorID, userID string, ch abs.AccountChanges) error {
	ctx, err := absAsActor(ctx, actorID)
	if err != nil {
		return err
	}
	id, ok := absAccountID(userID)
	if !ok {
		return abs.ErrNotFound
	}
	for attempt := 1; ; attempt++ {
		view, err := m.admin.GetAdminAccount(ctx, id)
		if err != nil {
			return m.accountError(ctx, "", err)
		}
		input, changed := absAccountInput(view.User, ch)
		if !changed {
			return nil
		}
		_, err = m.admin.UpdateAdminAccount(ctx, id, view.Revision, view.GroupRevision, input)
		if errors.Is(err, auth.ErrAdminUserRevision) && attempt < absAccountUpdateAttempts {
			continue
		}
		if err != nil {
			name := ""
			if ch.Username != nil {
				name = *ch.Username
			}
			return m.accountError(ctx, name, err)
		}
		return nil
	}
}

// absAccountInput maps changes onto the account as it is, leaving out fields
// that already hold the value asked for.
func absAccountInput(user handlers.AdminUserView, ch abs.AccountChanges) (models.UpdateUserInput, bool) {
	var in models.UpdateUserInput
	changed := false
	if ch.Username != nil && *ch.Username != user.Username {
		in.Username, changed = ch.Username, true
	}
	if ch.Email != nil && *ch.Email != user.Email {
		in.Email, changed = ch.Email, true
	}
	if ch.Password != nil {
		in.Password, changed = ch.Password, true
	}
	if ch.Admin != nil && *ch.Admin != (user.Role == models.RoleAdmin) {
		role := models.RoleUser
		if *ch.Admin {
			role = models.RoleAdmin
		}
		in.Role, changed = &role, true
	}
	if ch.Enabled != nil && *ch.Enabled != user.Enabled {
		in.Enabled, changed = ch.Enabled, true
	}
	if ch.DownloadAllowed != nil && *ch.DownloadAllowed != user.EffectivePolicy.DownloadAllowed {
		in.DownloadAllowed, changed = models.Optional[bool]{Set: true, Value: ch.DownloadAllowed}, true
	}
	if libs, ok := applyABSLibraryChange(ch.Libraries, user.EffectivePolicy.LibraryIDs); ok {
		in.LibraryIDs, changed = libs, true
	}
	return in, changed
}

func applyABSLibraryChange(fn func([]int) ([]int, bool), current []int) (models.Optional[[]int], bool) {
	if fn == nil {
		return models.Optional[[]int]{}, false
	}
	next, ok := fn(current)
	if !ok {
		return models.Optional[[]int]{}, false
	}
	if next == nil {
		return models.ClearValue[[]int](), true
	}
	return models.Optional[[]int]{Set: true, Value: &next}, true
}

// DeleteAccount implements abs.AccountManager.
func (m *absAccountManager) DeleteAccount(ctx context.Context, actorID, userID string) error {
	ctx, err := absAsActor(ctx, actorID)
	if err != nil {
		return err
	}
	id, ok := absAccountID(userID)
	if !ok {
		return abs.ErrNotFound
	}
	err = m.admin.DeleteAdminAccount(ctx, id, -1, 0)
	// A delete that found the account's avatar lock held says when to retry.
	// Only this route does; password change and the other account writes keep
	// their answers.
	if apiErr, ok := errors.AsType[*handlers.APIError](err); ok && apiErr.Status == http.StatusServiceUnavailable && apiErr.RetryAfter > 0 {
		return abs.RetryLaterError{Seconds: apiErr.RetryAfter}
	}
	return m.accountError(ctx, "", err)
}

// ChangePassword implements abs.AccountManager: Silo's self-service change,
// signing the account out everywhere, the caller's Audiobookshelf sign-in
// included.
func (m *absAccountManager) ChangePassword(ctx context.Context, userID, current, next string) error {
	id, ok := absAccountID(userID)
	if !ok {
		return abs.ErrNotFound
	}
	if current == "" {
		return abs.ErrCurrentPassword
	}
	err := m.passwords.ChangePassword(ctx, &auth.Claims{UserID: id, TokenType: auth.TokenTypeAccess}, current, next, true)
	var apiErr *handlers.APIError
	if errors.Is(err, auth.ErrCurrentPasswordInvalid) || errors.As(err, &apiErr) && apiErr.Code == "invalid_current_password" {
		return abs.ErrCurrentPassword
	}
	return m.accountError(ctx, "", err)
}

// accountError maps an account administration error onto the refusals the
// user routes answer. username, when set, is the name the change asked for,
// to tell a taken username from a taken email.
func (m *absAccountManager) accountError(ctx context.Context, username string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, auth.ErrNotFound) {
		return abs.ErrNotFound
	}
	if errors.Is(err, auth.ErrDuplicate) {
		if username != "" && m.usernameTaken(ctx, username) {
			return abs.ErrUsernameTaken
		}
		return abs.ErrAccountTaken
	}
	if auth.NeedsSecondFactor(err) {
		return abs.ErrAdminSecondFactor
	}
	if absOwnerRefusal(err) {
		return abs.ErrAdminForbidden
	}
	var apiErr *handlers.APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.Status == http.StatusForbidden:
			return abs.ErrAdminForbidden
		case apiErr.Status == http.StatusNotFound:
			return abs.ErrNotFound
		case apiErr.Status >= 400 && apiErr.Status < 500 && apiErr.Code != "capability_not_configured":
			return abs.AccountInputError(apiErr.Message)
		}
	}
	if msg, ok := auth.PasswordRuleMessage(err); ok {
		return abs.AccountInputError(msg)
	}
	return err
}

// usernameTaken reports whether an account holds name as its username or
// email, which share one identity space. A failed read reports false.
func (m *absAccountManager) usernameTaken(ctx context.Context, name string) bool {
	if m.pool == nil {
		return false
	}
	norm := auth.NormalizeUsername(name)
	var taken bool
	_ = m.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE username = $1 OR email = $1)`, norm).Scan(&taken)
	return taken
}

// absAccountID parses an Audiobookshelf user ID, a Silo account ID.
func absAccountID(id string) (int, bool) {
	n, err := strconv.Atoi(id)
	return n, err == nil && n > 0 && strconv.Itoa(n) == id
}

// absOwnerRefusal reports whether err is a refusal under Silo's Owner rules.
func absOwnerRefusal(err error) bool {
	return errors.Is(err, auth.ErrOwnerProtected) || errors.Is(err, auth.ErrAdminProtected) ||
		errors.Is(err, auth.ErrOwnerStanding) || errors.Is(err, auth.ErrSelfStanding) ||
		errors.Is(err, auth.ErrAdminPolicyProtected)
}
