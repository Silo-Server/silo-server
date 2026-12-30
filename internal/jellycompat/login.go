package jellycompat

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/auth/passwordhash"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

var (
	// ErrProfileRequired indicates the user omitted the required profile suffix.
	ErrProfileRequired = errors.New("username must include a profile suffix like username#profile")
	// ErrProfileNotFound indicates the requested profile does not exist.
	ErrProfileNotFound = errors.New("profile not found")
	// ErrProfileAmbiguous indicates multiple profiles matched case-insensitively.
	ErrProfileAmbiguous = errors.New("profile name is ambiguous")
	// ErrProfileHasPIN indicates the matched profile requires PIN verification.
	ErrProfileHasPIN = errors.New("profile is PIN protected")
	// ErrInvalidPIN indicates the provided PIN did not match.
	ErrInvalidPIN = errors.New("invalid profile PIN")
	// ErrQuickConnectNotAuthorized indicates a Quick Connect secret that is
	// not an approved, uncollected request.
	ErrQuickConnectNotAuthorized = errors.New("quick connect request is not authorized")
)

// quickConnectCollector exchanges an approved Quick Connect secret for a
// login session of the approving account and names the approved profile
// (auth.DeviceLoginService.CollectQuickConnect).
type quickConnectCollector interface {
	CollectQuickConnect(ctx context.Context, secret string, persist auth.QuickConnectPersist) (*auth.DeviceLoginPollResult, error)
}

// LoginResolver performs username#profile login resolution against Silo.
type LoginResolver struct {
	authService    *auth.Service
	storeProvider  userstore.UserStoreProvider
	sessions       *SessionStore
	tokenGenerator func() string
	now            func() time.Time
	// pinAttempts is the native API's profile PIN limiter, so password#pin
	// guesses here count against the same per-profile budget. Nil allows
	// every attempt.
	pinAttempts *ratelimit.AttemptLimiter
	// quickConnect collects approved Quick Connect requests. Nil refuses
	// every Quick Connect sign-in.
	quickConnect quickConnectCollector
}

// NewLoginResolver creates a new login resolver using direct auth service.
func NewLoginResolver(authService *auth.Service, storeProvider userstore.UserStoreProvider, sessions *SessionStore, tokenGenerator func() string, now func() time.Time) *LoginResolver {
	if tokenGenerator == nil {
		tokenGenerator = uuidNewString
	}
	if now == nil {
		now = time.Now
	}
	return &LoginResolver{
		authService:    authService,
		storeProvider:  storeProvider,
		sessions:       sessions,
		tokenGenerator: tokenGenerator,
		now:            now,
	}
}

// WithPINAttempts sets the per-profile PIN attempt limiter and returns r.
func (r *LoginResolver) WithPINAttempts(l *ratelimit.AttemptLimiter) *LoginResolver {
	r.pinAttempts = l
	return r
}

// WithQuickConnect sets the Quick Connect collector and returns r.
func (r *LoginResolver) WithQuickConnect(c quickConnectCollector) *LoginResolver {
	r.quickConnect = c
	return r
}

// Resolve authenticates the account and profile, returning a compat session.
//
// PIN-protected profiles are supported via the password#pin convention:
// the user appends their profile PIN after a '#' in the password field.
// The resolver tries the full password first, then falls back to splitting
// at the last '#' if the password was wrong and a '#' is present. The
// convention applies to local accounts only: a name that signs in with a
// directory (LDAP) gets exactly one attempt with the password as typed, so
// a PIN never reaches the directory and a failed bind is never doubled.
func (r *LoginResolver) Resolve(ctx context.Context, combinedUsername, password, userAgent, remoteIP string) (*Session, error) {
	accountUsername, requestedProfile, hasExplicitProfile, err := r.parseLogin(ctx, combinedUsername)
	if err != nil {
		return nil, err
	}

	// Try auth with full password first, fall back to base#pin split.
	basePw, pinCandidate := auth.SplitPasswordPIN(password)
	// CompatLogin refuses a temporary password: Jellyfin clients cannot run the
	// password change it requires.
	// The attempt IDs use what was typed, not the account parseLogin found,
	// so the budget does not tell a stranger which accounts exist.
	signInCtx := auth.WithSignInTypedName(ctx, combinedUsername)
	tokenPair, user, usedFallback, err := r.authService.CompatLoginWithLocalFallback(signInCtx, accountUsername, password, basePw, userAgent, remoteIP, signInBudgetName(combinedUsername))
	if err != nil {
		return nil, mapAuthError(err)
	}
	if !usedFallback {
		// Full password succeeded — no PIN was split out.
		pinCandidate = ""
	}

	store, err := r.storeProvider.ForUser(ctx, user.ID)
	if err != nil {
		return nil, fmt.Errorf("open user store: %w", err)
	}

	storeProfiles, err := store.ListProfiles(ctx)
	if err != nil {
		return nil, fmt.Errorf("list profiles: %w", err)
	}

	profiles := make([]upstreamProfile, 0, len(storeProfiles))
	for _, p := range storeProfiles {
		profiles = append(profiles, upstreamProfile{
			ID:     p.ID,
			Name:   p.Name,
			Avatar: p.Avatar,
			HasPIN: p.PINHash != "",
		})
	}

	// Restored accounts can have an email but no username.
	profileName := cmp.Or(user.Username, accountUsername)
	profile, err := selectProfile(profileName, requestedProfile, hasExplicitProfile, profiles)
	if err != nil {
		return nil, err
	}

	if profile.HasPIN {
		if pinCandidate == "" {
			return nil, fmt.Errorf("%w: use password#pin format to access PIN-protected profiles", ErrProfileHasPIN)
		}
		// A locked profile fails like a wrong PIN: Jellyfin clients have no
		// lockout response, so only the message says why. The check waits
		// for a hashing turn ahead of sign-ins, then reads the PIN hash
		// current at that moment: the session carries no PIN revision.
		attemptKey := ratelimit.ProfilePINKey(user.ID, profile.ID)
		if _, ok := r.pinAttempts.Reserve(ctx, attemptKey); !ok {
			return nil, fmt.Errorf("%w: too many incorrect PINs for profile %s; try again later", ErrInvalidPIN, profile.Name)
		}
		valid, verifyErr := checkProfilePIN(ctx, store, profile.ID, pinCandidate)
		if verifyErr != nil {
			return nil, fmt.Errorf("verifying profile PIN: %w", verifyErr)
		}
		if !valid {
			return nil, fmt.Errorf("%w: incorrect PIN for profile %s", ErrInvalidPIN, profile.Name)
		}
		r.pinAttempts.Reset(ctx, attemptKey)
	}

	session, err := r.newSession(r.tokenGenerator(), combinedUsername, user, tokenPair, profile.ID, profile.Name)
	if err != nil {
		return nil, err
	}
	if err := r.sessions.Put(session); err != nil {
		return nil, err
	}
	if err := r.keepIfProfileExists(ctx, store, session); err != nil {
		return nil, err
	}
	return &session, nil
}

// keepIfProfileExists re-reads the profile of a session the sign-in has just
// written. A profile deleted while the sign-in ran has already had its
// sessions purged, so the session is dropped and the sign-in refused.
func (r *LoginResolver) keepIfProfileExists(ctx context.Context, store userstore.UserStore, session Session) error {
	current, err := store.GetProfile(ctx, session.ProfileID)
	if err != nil {
		return errors.Join(fmt.Errorf("re-reading profile: %w", err), r.dropSession(ctx, session.Token))
	}
	if current == nil {
		// A failed delete may leave the session behind, so it is not reported
		// as a plain refusal, and its storage error stays off the response.
		if err := r.dropSession(ctx, session.Token); err != nil {
			return fmt.Errorf("dropping the session of a deleted profile: %w", err)
		}
		return ErrProfileNotFound
	}
	return nil
}

// dropSession deletes a session the sign-in has just written. The delete
// outlives a canceled request but is bounded, so a busy store cannot hold the
// sign-in up.
func (r *LoginResolver) dropSession(ctx context.Context, token string) error {
	deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), signedOutDeleteTimeout)
	defer cancel()
	return r.sessions.delete(deleteCtx, token)
}

// ResolveQuickConnect exchanges an approved Quick Connect secret for a compat
// session bound to the profile the approver chose. The approver already
// verified that profile, so no PIN is asked here. The session is stored in
// the transaction that consumes the request, under a token derived from the
// secret, so asking again while the request lives returns the same session,
// as Jellyfin answers a collected secret until it expires. An app that lost
// the first answer can still sign in, and no second login session is minted.
func (r *LoginResolver) ResolveQuickConnect(ctx context.Context, secret string) (*Session, error) {
	if r.quickConnect == nil {
		return nil, ErrQuickConnectNotAuthorized
	}
	token := quickConnectSessionToken(secret)
	var session *Session
	result, err := r.quickConnect.CollectQuickConnect(ctx, secret, func(ctx context.Context, tx pgx.Tx, result *auth.DeviceLoginPollResult) error {
		// Collection loaded the approved profile under the request's lock.
		newSession, err := r.newSession(token,
			quickConnectUsername(result.User.Username, result.ProfileName),
			result.User, result.TokenPair, result.ProfileID, result.ProfileName)
		if err != nil {
			return err
		}
		stored, err := r.sessions.PutTx(ctx, tx, newSession)
		if err != nil {
			return err
		}
		session = &stored
		return nil
	})
	if errors.Is(err, auth.ErrDeviceLoginNotFound) {
		return nil, ErrQuickConnectNotAuthorized
	}
	if errors.Is(err, auth.ErrDeviceLoginNoProfile) {
		return nil, ErrProfileNotFound
	}
	if err != nil {
		return nil, mapAuthError(err)
	}
	if session != nil {
		// Collection read the profile before the session committed, so a
		// delete in between may have purged the profile's sessions already.
		store, err := r.storeProvider.ForUser(ctx, session.StreamAppUserID)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("opening user store: %w", err), r.dropSession(ctx, session.Token))
		}
		if err := r.keepIfProfileExists(ctx, store, *session); err != nil {
			return nil, err
		}
		return session, nil
	}
	if result.Status != auth.DeviceLoginStatusConsumed {
		// Pending, denied, withdrawn or expired.
		return nil, ErrQuickConnectNotAuthorized
	}
	existing, err := r.sessions.Lookup(ctx, token)
	if errors.Is(err, ErrSessionNotFound) {
		// The app signed out since.
		return nil, ErrQuickConnectNotAuthorized
	}
	if err != nil {
		return nil, err
	}
	// The first collection may have stopped before its own profile check.
	// Its token is derived from the app's secret, so a session it left for a
	// since-deleted profile would otherwise be handed out again here. A
	// failed read keeps the session, which may still be valid.
	store, err := r.storeProvider.ForUser(ctx, existing.StreamAppUserID)
	if err != nil {
		return nil, fmt.Errorf("opening user store: %w", err)
	}
	profile, err := store.GetProfile(ctx, existing.ProfileID)
	if err != nil {
		return nil, fmt.Errorf("re-reading profile: %w", err)
	}
	if profile == nil {
		if err := r.dropSession(ctx, existing.Token); err != nil {
			return nil, fmt.Errorf("dropping the session of a deleted profile: %w", err)
		}
		return nil, ErrProfileNotFound
	}
	return existing, nil
}

// quickConnectSessionToken is the compat token of the session a Quick
// Connect secret buys. It is derived one-way from the secret, so only the
// app holding the secret can compute it, and the stored token says nothing
// about the secret.
func quickConnectSessionToken(secret string) string {
	sum := sha256.Sum256([]byte("silo-quick-connect-session:" + strings.TrimSpace(secret)))
	return hex.EncodeToString(sum[:16])
}

// quickConnectUsername is the name a Quick Connect session reports: the
// username#profile form password sign-in accepts for the same profile, or the
// account name alone when the profile carries it.
func quickConnectUsername(account, profile string) string {
	if strings.EqualFold(account, profile) {
		return account
	}
	return account + "#" + profile
}

// newSession builds a compat session for the account's token pair, bound to
// one profile. The session lives only as long as the pair's login session.
func (r *LoginResolver) newSession(token, username string, user *models.User, tokenPair *auth.TokenPair, profileID, profileName string) (Session, error) {
	if tokenPair.SessionID == "" {
		return Session{}, errors.New("sign-in returned no login session")
	}
	now := r.now()
	return Session{
		Token:                 token,
		Username:              username,
		AccountUsername:       user.Username,
		ProfileID:             profileID,
		ProfileName:           profileName,
		PseudoUserID:          PseudoUserID(user.ID, profileID),
		StreamAppUserID:       user.ID,
		StreamAppAccessToken:  tokenPair.AccessToken,
		StreamAppRefreshToken: tokenPair.RefreshToken,
		StreamAppTokenExpiry:  now.Add(time.Duration(tokenPair.ExpiresIn) * time.Second),
		LoginSessionID:        tokenPair.SessionID,
		CreatedAt:             now,
	}, nil
}

// parseLogin reads username#profile. When no account has the name before
// the last '#' and that name would not go to the directory, but the whole
// name is an account, such as one named after an old Discord name like
// "name#1234", the whole name is the account and no profile is named. A name
// the directory may still provision keeps the split, so a local account can
// never block a directory user's first sign-in.
func (r *LoginResolver) parseLogin(ctx context.Context, combinedUsername string) (accountUsername string, profileName string, hasExplicitProfile bool, err error) {
	accountUsername, profileName, hasExplicitProfile, err = parseProfileLogin(combinedUsername)
	if err != nil || !hasExplicitProfile {
		return accountUsername, profileName, hasExplicitProfile, err
	}
	splitExists, err := r.authService.HasLoginName(ctx, accountUsername)
	if err != nil {
		return "", "", false, err
	}
	if splitExists {
		return accountUsername, profileName, true, nil
	}
	usesDirectory, err := r.authService.PasswordLoginUsesDirectory(ctx, accountUsername)
	if err != nil {
		return "", "", false, err
	}
	if usesDirectory {
		return accountUsername, profileName, true, nil
	}
	whole := strings.TrimSpace(combinedUsername)
	wholeExists, err := r.authService.HasLoginName(ctx, whole)
	if err != nil {
		return "", "", false, err
	}
	if wholeExists {
		return whole, "", false, nil
	}
	return accountUsername, profileName, true, nil
}

// signInBudgetName is the name whose sign-in budget a Jellyfin sign-in
// spends: the account part before the last '#' of what was typed. parseLogin
// may sign in to an account named with the whole text instead, after looking
// accounts up; keying on the typed text alone keeps the budget from telling a
// stranger which account exists. Such an account's native sign-ins spend the
// budget of its whole name.
func signInBudgetName(combinedUsername string) string {
	accountUsername, _, _, err := parseProfileLogin(combinedUsername)
	if err != nil {
		return strings.TrimSpace(combinedUsername)
	}
	return accountUsername
}

func parseProfileLogin(username string) (accountUsername string, profileName string, hasExplicitProfile bool, err error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return "", "", false, ErrProfileRequired
	}

	idx := strings.LastIndex(username, "#")
	if idx == -1 {
		return username, "", false, nil
	}
	if idx == 0 || idx >= len(username)-1 {
		return "", "", false, ErrProfileRequired
	}

	accountUsername = strings.TrimSpace(username[:idx])
	profileName = strings.TrimSpace(username[idx+1:])
	if accountUsername == "" || profileName == "" {
		return "", "", false, ErrProfileRequired
	}
	return accountUsername, profileName, true, nil
}

// checkProfilePIN compares pin with the profile's PIN hash as stored when a
// hashing turn comes (passwordhash.AdmitAhead), so a PIN changed while the
// check waited is the one compared.
func checkProfilePIN(ctx context.Context, store userstore.UserStore, profileID, pin string) (bool, error) {
	permit, err := passwordhash.AdmitAhead(ctx)
	if err != nil {
		return false, err
	}
	defer permit.Release()
	profile, err := store.GetProfile(ctx, profileID)
	if err != nil {
		return false, err
	}
	if profile == nil || profile.PINHash == "" {
		return false, fmt.Errorf("profile %s has no PIN", profileID)
	}
	return permit.Matches([]byte(profile.PINHash), []byte(pin))
}

func selectProfile(accountUsername, requestedProfile string, hasExplicitProfile bool, profiles []upstreamProfile) (upstreamProfile, error) {
	if hasExplicitProfile {
		return selectNamedProfile(requestedProfile, profiles)
	}

	accountMatches := make([]upstreamProfile, 0, 1)
	for _, profile := range profiles {
		if strings.EqualFold(profile.Name, accountUsername) {
			accountMatches = append(accountMatches, profile)
		}
	}
	switch len(accountMatches) {
	case 1:
		return accountMatches[0], nil
	case 0:
	default:
		return upstreamProfile{}, fmt.Errorf("%w: %s", ErrProfileAmbiguous, accountUsername)
	}
	if len(profiles) == 0 {
		return upstreamProfile{}, ErrProfileRequired
	}

	usableProfiles := make([]upstreamProfile, 0, len(profiles))
	for _, profile := range profiles {
		if !profile.HasPIN {
			usableProfiles = append(usableProfiles, profile)
		}
	}
	switch len(usableProfiles) {
	case 0:
		return upstreamProfile{}, fmt.Errorf("%w: use username#profile and password#pin format", ErrProfileHasPIN)
	case 1:
		return usableProfiles[0], nil
	default:
		return upstreamProfile{}, ErrProfileRequired
	}
}

func selectNamedProfile(profileName string, profiles []upstreamProfile) (upstreamProfile, error) {
	matches := make([]upstreamProfile, 0, 1)
	for _, profile := range profiles {
		if strings.EqualFold(profile.Name, profileName) {
			matches = append(matches, profile)
		}
	}

	switch len(matches) {
	case 0:
		return upstreamProfile{}, fmt.Errorf("%w: %s", ErrProfileNotFound, profileName)
	case 1:
		return matches[0], nil
	default:
		return upstreamProfile{}, fmt.Errorf("%w: %s", ErrProfileAmbiguous, profileName)
	}
}

// Jellyfin's answer to a refused sign-in: the error code, and the message
// of a plain credentials failure. The message is the same for a name with no
// account, a wrong password and an account with no password, so it does not
// tell a stranger which names exist or have a password; it names Quick
// Connect for the last.
const (
	loginErrorCode            = "InvalidUsernameOrPassword"
	invalidCredentialsMessage = "Invalid username or password. Accounts without a password sign in with Quick Connect."
)

func mapLoginError(err error) (int, string, string) {
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.StatusCode {
		case http.StatusUnauthorized:
			// mapAuthError words every 401: a sign-in policy refusal names
			// its reason, anything else is a plain credentials failure.
			message := httpErr.Message
			if message == "" {
				message = invalidCredentialsMessage
			}
			return http.StatusUnauthorized, loginErrorCode, message
		case http.StatusServiceUnavailable:
			return http.StatusServiceUnavailable, "ServiceUnavailable", httpErr.Error()
		}
		return http.StatusBadGateway, "UpstreamError", httpErr.Error()
	}
	if errors.Is(err, ErrProfileRequired) || errors.Is(err, ErrProfileNotFound) || errors.Is(err, ErrProfileAmbiguous) || errors.Is(err, ErrProfileHasPIN) || errors.Is(err, ErrInvalidPIN) || errors.Is(err, auth.ErrPasswordChangeRequired) {
		return http.StatusUnauthorized, loginErrorCode, err.Error()
	}
	if errors.Is(err, passwordhash.ErrBusy) {
		return http.StatusServiceUnavailable, "ServiceUnavailable", "The server is busy; try again in a moment"
	}
	return http.StatusInternalServerError, "ServerError", "Unexpected login failure"
}

// mapAuthError converts auth.Service errors to compat HTTPError.
func mapAuthError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, auth.ErrPasswordChangeRequired) {
		// Kept as the sentinel, like the PIN errors, so the client sees why.
		return fmt.Errorf("%w: sign in to Silo to replace your temporary password", err)
	}
	if _, ok := errors.AsType[*auth.SignInThrottledError](err); ok {
		// Kept as is: the handler answers 429 with its Retry-After.
		return err
	}
	switch {
	case errors.Is(err, auth.ErrSecondFactorRequired):
		return &HTTPError{StatusCode: http.StatusUnauthorized,
			Message: "This account uses two-step sign-in. Sign in with Quick Connect instead of your password."}
	case errors.Is(err, passwordhash.ErrBusy):
		// Never a wrong password: mapLoginError answers 503.
		return err
	case errors.Is(err, auth.ErrProviderUnavailable):
		return &HTTPError{StatusCode: http.StatusServiceUnavailable, Message: "The sign-in provider is unavailable"}
	case errors.Is(err, auth.ErrLocalLoginDisabled), errors.Is(err, auth.ErrNotPermitted),
		errors.Is(err, auth.ErrEmailInUse), errors.Is(err, auth.ErrIdentityLinkedElsewhere),
		errors.Is(err, auth.ErrProviderPasswordExpired):
		// Refusals of the server's sign-in policy look like any failed
		// sign-in to a Jellyfin client; the reason goes in the message.
		return &HTTPError{StatusCode: http.StatusUnauthorized, Message: err.Error()}
	}
	// auth.Service returns plain errors for bad credentials
	errMsg := err.Error()
	if strings.Contains(errMsg, "invalid credentials") || strings.Contains(errMsg, "not found") || strings.Contains(errMsg, "disabled") {
		return &HTTPError{StatusCode: http.StatusUnauthorized, Message: invalidCredentialsMessage}
	}
	return err
}

// SignInProfile is what bare-name sign-in reads of a profile.
type SignInProfile struct {
	Name   string
	HasPIN bool
}

// BareNameSelectsProfile reports whether signing in with the bare account
// name, no #profile suffix, selects one of these profiles: the one profile
// named like the account; failing that, the one profile with no PIN.
// Otherwise the person must sign in as account#Name. It is selectProfile's
// own rule, so the two can't drift.
func BareNameSelectsProfile(accountUsername string, profiles []SignInProfile) bool {
	candidates := make([]upstreamProfile, len(profiles))
	for i, p := range profiles {
		candidates[i] = upstreamProfile{Name: p.Name, HasPIN: p.HasPIN}
	}
	_, err := selectProfile(accountUsername, "", false, candidates)
	return err == nil
}
