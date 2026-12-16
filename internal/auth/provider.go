package auth

import (
	"context"
	"errors"
	"fmt"
	netmail "net/mail"
	"strings"

	"github.com/Silo-Server/silo-server/internal/auth/passwordhash"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Sentinel errors for authentication operations.
var (
	ErrInvalidCredentials = errors.New("invalid credentials")
	ErrUserDisabled       = errors.New("user account is disabled")
)

// Credentials holds the username and password for authentication.
type Credentials struct {
	Username string
	Password string
}

// AuthProvider is the interface for pluggable authentication backends.
// Implementations validate user credentials and session state.
type AuthProvider interface {
	// Authenticate validates the given credentials and returns the
	// authenticated user. Returns ErrInvalidCredentials if the username
	// does not exist or the password is wrong. Returns ErrUserDisabled
	// if the account is disabled.
	Authenticate(ctx context.Context, credentials Credentials) (*models.User, error)

	// ValidateSession checks whether the given session ID is still valid
	// (exists, not revoked, not expired).
	ValidateSession(ctx context.Context, sessionID string) (bool, error)
}

// LocalProvider authenticates users against the local PostgreSQL database
// using bcrypt password hashing.
type LocalProvider struct {
	users    *UserRepository
	sessions *SessionRepository
}

// looksLikeEmail reports whether the login identifier is a plausible bare
// email address, gating the email-column fallback in Authenticate.
func looksLikeEmail(identifier string) bool {
	identifier = strings.TrimSpace(identifier)
	if !strings.Contains(identifier, "@") {
		return false
	}
	parsed, err := netmail.ParseAddress(identifier)
	return err == nil && parsed.Address == identifier
}

// LoginDirectory is the account lookup behind a typed sign-in name.
// Satisfied by *UserRepository.
type LoginDirectory interface {
	GetByUsername(ctx context.Context, username string) (*models.User, error)
	GetByEmail(ctx context.Context, email string) (*models.User, error)
}

// LookupLogin resolves what someone types as their sign-in name to an
// account. The identifier may also be an email address: when the username
// lookup misses and the input parses as an email, the email column is tried.
// Invited accounts have username == email, but someone who signed up with a
// separate username should still be able to type the address they remember.
// Both columns are citext UNIQUE, and the user_login_identifiers table keeps
// them one identity space (no username equals another account's email), so
// the fallback cannot resolve ambiguously for accounts written since then.
func LookupLogin(ctx context.Context, users LoginDirectory, identifier string) (*models.User, error) {
	user, err := users.GetByUsername(ctx, identifier)
	if err != nil && IsNotFound(err) && looksLikeEmail(identifier) {
		user, err = users.GetByEmail(ctx, identifier)
	}
	return user, err
}

// NewLocalProvider creates a new LocalProvider backed by the given repositories.
func NewLocalProvider(users *UserRepository, sessions *SessionRepository) *LocalProvider {
	// Hash the placeholder now so the first sign-in that needs it does not
	// also pay for creating it.
	placeholderPasswordHash()
	return &LocalProvider{
		users:    users,
		sessions: sessions,
	}
}

// Authenticate validates the username/password pair against the database.
// Returns ErrInvalidCredentials if the user is not found or the password
// does not match. Returns ErrUserDisabled if the user's account is disabled,
// ErrLocalLoginDisabled when the server turned local password sign-in off
// and the account is not a break-glass admin, and ErrNotPermitted while a
// network identity provider refuses the account's person (networkRefused).
// Every password surface (v1, v2, Jellyfin and Audiobookshelf compatibility)
// reaches this check.
// The username may also be the account's email address (see LookupLogin).
func (p *LocalProvider) Authenticate(ctx context.Context, creds Credentials) (*models.User, error) {
	user, err := checkLocalPassword(ctx, p.users, creds)
	if err != nil {
		return nil, err
	}

	if !user.Enabled {
		return nil, &signInRefusalError{err: ErrUserDisabled, reason: "account disabled", user: user}
	}

	// The server-wide switch and a network provider's refusal are checked
	// after the password, so a refusal does not tell a stranger which names
	// have accounts.
	if err := localPasswordPolicy(ctx, p.users.pool, user); err != nil {
		if errors.Is(err, ErrLocalLoginDisabled) {
			return nil, &signInRefusalError{err: err, reason: "local password sign-in turned off", user: user}
		}
		if errors.Is(err, ErrNotPermitted) {
			return nil, &signInRefusalError{err: err, reason: "not permitted", user: user}
		}
		return nil, err
	}

	return user, nil
}

// localPasswordPolicy is what refuses an enabled account's correct local
// password: ErrLocalLoginDisabled while the server-wide switch is off, and
// ErrNotPermitted while a network identity provider refuses the account's
// person (networkRefused). Break-glass accounts are exempt so the server can
// always be recovered. It is the server-and-account-state part of password
// sign-in's refusal, and sign-in links read it too (LocalPasswordRefusal).
// It does not read the account's own local_password_login_enabled, which
// sign-in checks with the password itself and a link's set-password turns on.
func localPasswordPolicy(ctx context.Context, db rowQuerier, user *models.User) error {
	if user.BreakGlass {
		return nil
	}
	on, err := localPasswordLoginAllowed(ctx, db)
	if err != nil {
		return err
	}
	refused := false
	if on {
		if refused, err = networkRefused(ctx, db, user.ID); err != nil {
			return err
		}
	}
	return LocalPasswordRefusal(user, on, refused)
}

// LocalPasswordRefusal is localPasswordPolicy for values already read: the
// server-wide switch (LocalPasswordLoginSwitch) and whether a network
// identity provider refuses the account (NetworkRefusedAccounts), so a list
// of accounts reads each once. nil when the account may sign in with a local
// password on this server.
func LocalPasswordRefusal(user *models.User, switchOn, networkRefused bool) error {
	switch {
	case user.BreakGlass:
		return nil
	case !switchOn:
		return ErrLocalLoginDisabled
	case networkRefused:
		return ErrNotPermitted
	}
	return nil
}

// LocalPasswordLoginSwitch reads the server-wide auth.local_password_login
// switch.
func LocalPasswordLoginSwitch(ctx context.Context, db rowQuerier) (bool, error) {
	return localPasswordLoginAllowed(ctx, db)
}

// checkLocalPassword resolves the sign-in name (see LookupLogin) and checks
// the password against the account's local password. Every rejection costs
// one bcrypt comparison: a name with no account, or an account without local
// password sign-in or with no stored password (models.User.HasLocalPassword),
// is checked against placeholderPasswordHash, so the response time does not
// tell a stranger which names have accounts or which have a password. When the
// server is too busy to compare, every name gets the same
// passwordhash.ErrBusy, for the same reason.
func checkLocalPassword(ctx context.Context, users LoginDirectory, creds Credentials) (*models.User, error) {
	user, err := LookupLogin(ctx, users, creds.Username)
	if err != nil && !IsNotFound(err) {
		return nil, fmt.Errorf("looking up user: %w", err)
	}
	if err != nil || !user.HasLocalPassword() {
		if err := comparePasswordHash(ctx, placeholderPasswordHash(), []byte(creds.Password)); errors.Is(err, passwordhash.ErrBusy) {
			return nil, err
		}
		if err != nil {
			return nil, &signInRefusalError{err: ErrInvalidCredentials, reason: "unknown name"}
		}
		return nil, &signInRefusalError{err: ErrInvalidCredentials, reason: "no local password", user: user}
	}
	ok, err := CheckPassword(ctx, user, creds.Password)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &signInRefusalError{err: ErrInvalidCredentials, reason: "wrong password", user: user}
	}
	return user, nil
}

// ValidateSession checks whether the session identified by sessionID is
// currently valid (exists, not revoked, not expired).
func (p *LocalProvider) ValidateSession(ctx context.Context, sessionID string) (bool, error) {
	return p.sessions.IsValid(ctx, sessionID)
}
