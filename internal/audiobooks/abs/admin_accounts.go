package abs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// Audiobookshelf's admin routes (users, playback sessions of every user, API
// keys, server statistics, auth settings) map onto Silo's own accounts,
// sessions and keys. An Audiobookshelf user is a Silo login account, never a
// household profile: its ID is the account ID, its name the account's
// username, and what it can see is what its primary profile sees, as an
// account API key acts on this listener.

// AdminStore reads and changes what Audiobookshelf's admin routes manage.
// Accounts are read here and changed through AccountManager, which applies
// Silo's account administration rules.
type AdminStore interface {
	// ListAccounts returns every login account, oldest first.
	ListAccounts(ctx context.Context) ([]AdminAccount, error)
	// GetAccount returns one account, or ErrNotFound.
	GetAccount(ctx context.Context, userID string) (AdminAccount, error)
	// ListLibraryIDs returns the ID of every library, of any kind.
	ListLibraryIDs(ctx context.Context) ([]int, error)
	// OnlineAccounts returns, for each account with an Audiobookshelf
	// access token used since since, how many such tokens it has.
	OnlineAccounts(ctx context.Context, since time.Time) (map[string]int, error)

	// ListSessions returns a page of the playback sessions with listening
	// time of every account, or of one, and how many match in all.
	ListSessions(ctx context.Context, q AdminSessionQuery) ([]AdminSession, int, error)
	// ListOpenSessions returns every open /play session, most recently
	// started first.
	ListOpenSessions(ctx context.Context) ([]AdminSession, error)
	// DeleteSessions deletes the session records with these IDs and returns
	// the rows it deleted.
	DeleteSessions(ctx context.Context, ids []string) ([]ABSPlaybackSession, error)

	// ServerStats totals every audiobook on the server.
	ServerStats(ctx context.Context) (ServerStats, error)
	// YearStats aggregates the server's listening and additions between
	// from and before.
	YearStats(ctx context.Context, from, before time.Time) (YearStats, error)

	// ListAPIKeys returns every Silo API key, newest first.
	ListAPIKeys(ctx context.Context) ([]AdminAPIKey, error)
	// GetAPIKey returns one key, or ErrNotFound.
	GetAPIKey(ctx context.Context, id string) (AdminAPIKey, error)
	// CreateAPIKey mints an unscoped account key named name on account
	// userID for actorID, and returns it with its secret. ErrAdminForbidden
	// when Silo's Owner rules refuse the actor the account.
	CreateAPIKey(ctx context.Context, actorID, userID, name string) (AdminAPIKey, string, error)
	// DeleteAPIKey deletes the key: ErrNotFound when it does not exist,
	// ErrAdminForbidden when Silo's Owner rules refuse the actor its
	// account.
	DeleteAPIKey(ctx context.Context, actorID, id string) error
}

// AdminAccount is a Silo login account as the user routes report it.
type AdminAccount struct {
	ID       string
	Username string
	// Email is empty when the account has none, or only a placeholder.
	Email   string
	Admin   bool
	Owner   bool
	Enabled bool
	// PrimaryProfileID is the profile the account acts as here; empty for
	// an account without profiles.
	PrimaryProfileID string
	CreatedAt        time.Time
	// LastSeen is the last use of any of the account's Audiobookshelf
	// sign-ins; nil when it has none.
	LastSeen *time.Time
}

// principal is the account acting as its primary profile.
func (a AdminAccount) principal() ctxAuth {
	return ctxAuth{UserID: a.ID, ProfileID: a.PrimaryProfileID}
}

// absType is the account's Audiobookshelf user type: the Owner's admin
// account is root, another admin account admin, every other account user.
func (a AdminAccount) absType() string {
	return absUserType(Account{ActingAdmin: a.Admin, Owner: a.Owner})
}

// root reports whether the account is Audiobookshelf's root user.
func (a AdminAccount) root() bool { return a.absType() == absTypeRoot }

// Audiobookshelf's user types.
const (
	absTypeRoot  = "root"
	absTypeAdmin = "admin"
	absTypeUser  = "user"
)

// AdminSession is a playback session with its account's username.
type AdminSession struct {
	ABSPlaybackSession
	Username string
}

// AdminSessionQuery selects a page of sessions for /api/sessions.
type AdminSessionQuery struct {
	// UserID keeps one account's sessions; empty keeps every account's.
	UserID string
	// Sort is one of Audiobookshelf's session sort keys (adminSessionSorts);
	// any other value sorts by updatedAt.
	Sort string
	Desc bool
	// Limit 0 returns every match.
	Limit  int
	Offset int
}

// ServerStats are the server's audiobook totals.
type ServerStats struct {
	NumItems      int
	TotalSize     int64
	NumAudioFiles int
}

// YearStats are the server's listening and additions in one year.
type YearStats struct {
	NumListeningSessions int
	TotalListeningTime   float64
	// Listening is the listening time of each book listened to, by content
	// ID.
	Listening map[string]float64

	BooksAdded         int
	BooksAddedSize     int64
	BooksAddedDuration float64
	// BooksAddedWithCovers lists up to 25 books added with a poster, in
	// random order.
	BooksAddedWithCovers []string
	AuthorsAdded         int

	// The Total fields count every book added before the end of the year.
	TotalBooks         int
	TotalBooksSize     int64
	TotalBooksDuration float64
}

// AdminAPIKey is a Silo API key as Audiobookshelf's API key routes report it.
type AdminAPIKey struct {
	ID   string
	Name string
	// UserID is the account the key acts as.
	UserID    string
	Username  string
	UserAdmin bool
	UserOwner bool
	// Usable reports whether this listener accepts the key: an unscoped
	// account key. Scoped and profile keys are refused here.
	Usable     bool
	CreatedAt  time.Time
	LastUsedAt *time.Time
}

// userType is the Audiobookshelf type of the account the key acts as.
func (k AdminAPIKey) userType() string {
	return absUserType(Account{ActingAdmin: k.UserAdmin, Owner: k.UserOwner})
}

// AccountManager changes Silo login accounts through Silo's account
// administration, with its rules: only the Owner grants the admin role or
// changes another admin, the Owner is never demoted, disabled or deleted, a
// password meets the server's policy, and the last break-glass admin stays.
// actorID is the account making the change.
type AccountManager interface {
	// CreateAccount creates an account with a default profile, as Silo's
	// account administration does, and returns its ID.
	CreateAccount(ctx context.Context, actorID string, in NewAccount) (string, error)
	UpdateAccount(ctx context.Context, actorID, userID string, in AccountChanges) error
	DeleteAccount(ctx context.Context, actorID, userID string) error
	// ChangePassword replaces the account's password after checking the
	// current one, and signs the account out everywhere.
	ChangePassword(ctx context.Context, userID, current, next string) error
}

// NewAccount is an account Audiobookshelf's POST /api/users creates.
type NewAccount struct {
	Username string
	// Email is empty when the request named none.
	Email    string
	Password string
	Admin    bool
	// Disabled creates the account disabled.
	Disabled        bool
	DownloadAllowed *bool
	// LibraryIDs is the account's library allowance; nil leaves every
	// library open.
	LibraryIDs []int
}

// AccountChanges are the account fields a PATCH /api/users/{id} changes; a
// nil field is left alone.
type AccountChanges struct {
	Username        *string
	Email           *string
	Password        *string
	Admin           *bool
	Enabled         *bool
	DownloadAllowed *bool
	// Libraries maps the account's effective library allowance (nil: every
	// library) to its new one, and reports whether it changed.
	Libraries func(current []int) (next []int, changed bool)
}

// Refusals an AccountManager or AdminStore reports.
var (
	// ErrUsernameTaken: another account holds the username.
	ErrUsernameTaken = errors.New("username already taken")
	// ErrAccountTaken: another account holds the email address.
	ErrAccountTaken = errors.New("username or email already taken")
	// ErrAdminForbidden: Silo's Owner rules refuse the actor the change.
	ErrAdminForbidden = errors.New("refused by the owner rules")
	// ErrCurrentPassword: the current password given is wrong.
	ErrCurrentPassword = errors.New("current password incorrect")
	// ErrAdminSecondFactor: the actor uses two-step sign-in, which an
	// Audiobookshelf sign-in cannot prove, so it hands out no access.
	ErrAdminSecondFactor = errors.New("the acting account uses two-step sign-in")
	// ErrCallerSignedOut: the request's own sign-in was revoked while it ran.
	ErrCallerSignedOut = errors.New("the request's sign-in was revoked")
)

// RetryLaterError is a change Silo could not make now but may make soon, such
// as an account delete that found the account's avatar lock held. Seconds is
// the delay to ask the client to wait.
type RetryLaterError struct{ Seconds int }

func (e RetryLaterError) Error() string {
	return fmt.Sprintf("try again in %d seconds", e.Seconds)
}

// AccountInputError is a change Silo refuses for its input, such as a
// password the policy rejects; the text is the reason.
type AccountInputError string

func (e AccountInputError) Error() string { return string(e) }

// SetAccountManager wires account administration, which the router builds
// after this handler. Call before serving requests; without it the user
// routes that change accounts answer 500.
func (h *Handler) SetAccountManager(m AccountManager) {
	h.accounts = m
}

// adminStanding is the caller's Audiobookshelf user type: admin is
// isAdminOrUp (an acting admin), root the Owner acting as one.
type adminStanding struct {
	admin bool
	root  bool
}

// adminCaller resolves the caller's standing, answering 500 when it cannot
// be told.
func (h *Handler) adminCaller(w http.ResponseWriter, r *http.Request, a ctxAuth) (adminStanding, bool) {
	admin, err := h.absActingAdmin(r.Context(), a)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs admin check failed", "component", "audiobooks", "user", a.UserID, "path", r.URL.Path, "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return adminStanding{}, false
	}
	if !admin {
		return adminStanding{}, true
	}
	return adminStanding{admin: true, root: h.account(r.Context(), a, "").Owner}, true
}

// requireAdminCaller answers 403 unless the caller is an acting admin.
func (h *Handler) requireAdminCaller(w http.ResponseWriter, r *http.Request) (ctxAuth, adminStanding, bool) {
	return h.adminRequest(w, r, http.StatusForbidden)
}

// adminRequest answers refusal (403, or 404 where Audiobookshelf hides the
// route) unless the caller is an acting admin.
func (h *Handler) adminRequest(w http.ResponseWriter, r *http.Request, refusal int) (ctxAuth, adminStanding, bool) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		unauthorized(w)
		return ctxAuth{}, adminStanding{}, false
	}
	caller, ok := h.adminCaller(w, r, a)
	if !ok {
		return ctxAuth{}, adminStanding{}, false
	}
	if !caller.admin {
		writeABSStatus(w, refusal)
		return ctxAuth{}, adminStanding{}, false
	}
	return a, caller, true
}

// requireAdmin is adminRequest for a route that reads the admin store,
// answering 503 when none is wired.
func (h *Handler) requireAdmin(w http.ResponseWriter, r *http.Request, refusal int) (ctxAuth, adminStanding, bool) {
	a, caller, ok := h.adminRequest(w, r, refusal)
	if !ok {
		return ctxAuth{}, adminStanding{}, false
	}
	if h.deps.Admin == nil {
		writeABSStatus(w, http.StatusServiceUnavailable)
		return ctxAuth{}, adminStanding{}, false
	}
	return a, caller, true
}

// adminFailed logs an admin route's store failure and answers 500.
func adminFailed(w http.ResponseWriter, r *http.Request, what string, err error) {
	slog.ErrorContext(r.Context(), "abs admin route failed", "component", "audiobooks", "op", what, "path", r.URL.Path, "err", err)
	writeABSStatus(w, http.StatusInternalServerError)
}
