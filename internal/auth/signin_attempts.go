package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth/passwordhash"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/netaccess"
)

// SignInLane names the budget a password attempt spent.
type SignInLane uint8

const (
	// SignInLaneName is the budget shared by every attempt at a name.
	SignInLaneName SignInLane = iota
	// SignInLaneSource is the budget of one client address the name is
	// known to sign in from, spent only while the name's own budget is used.
	SignInLaneSource
)

// SignInAttemptLimiter bounds password attempts per sign-in name
// (*ratelimit.SignInLimiter; this package cannot import ratelimit).
//
// Every attempt spends the name's budget while it lasts. Once it is used,
// the name is locked for attempts from unknown addresses, but an address the
// account is known to sign in from (Trust) spends a budget of its own
// instead. Guessing stays bounded per name and per known address, and
// whoever spends the name's budget from elsewhere cannot lock the account's
// people out where they usually sign in.
type SignInAttemptLimiter interface {
	// Reserve counts one attempt at the name keyed nameKey from the client
	// address source ("" when unknown) before its password is checked. It
	// reports the lane spent, or false with the time left on the lock.
	// attempt identifies the password tried (signInAttemptID): a lane counts
	// each distinct one once per window, so copies of one sign-in spend one
	// attempt; "" counts every call.
	Reserve(ctx context.Context, nameKey, source, attempt string) (lane SignInLane, retryAfter time.Duration, ok bool)
	// Reset clears the lane's count after the password matched.
	Reset(ctx context.Context, nameKey, source string, lane SignInLane)
	// Trust records that the names keyed nameKeys sign in from source.
	// A source may also name one client: the address, a NUL, then the
	// client's device ID (signInDeviceSource). That entry is known only for
	// that device; a name keeps its devices under a cap of their own, apart
	// from its addresses.
	Trust(ctx context.Context, nameKeys []string, source string)
	// Known reports whether the name keyed nameKey signs in from source.
	Known(ctx context.Context, nameKey, source string) bool
}

// SignInThrottledError refuses a password attempt for a name that has used
// its attempt budget. No password was checked. Every name, with or without
// an account, gets the same budget and the same refusal, so the refusal does
// not tell a stranger which names exist.
type SignInThrottledError struct {
	// RetryAfter is the time left on the name's lock.
	RetryAfter time.Duration
	// KnownAddress reports that the request came from an address the name
	// signs in from, whose own budget is used up too (SignInLaneSource).
	KnownAddress bool
}

func (e *SignInThrottledError) Error() string {
	return "too many failed sign-ins for this name"
}

// SetSignInAttempts makes password sign-in spend l's per-name budget. One
// process gives every Service it runs the same limiter. Nil turns the budget
// off.
func (s *Service) SetSignInAttempts(l SignInAttemptLimiter) {
	s.signInAttempts = l
}

// signInNameKeys returns the budget keys of names, in order. Names match
// accounts trimmed and without regard to case (usernames and emails are
// citext), so they count that way too; a name typed as an email and the same
// account's username are two names. The database folds the case, with the
// lower() that citext compares by: Go's case tables cannot match every
// collation (the C collation folds ASCII letters only, a Turkish one folds
// "I" to "ı"), and two accounts must never share a key. It reports false when
// the database could not fold them; the keys then fold in Go, which still
// counts every attempt but must not decide whose budget a name is. The hash
// keeps keys short and names out of the limiter's logs.
func (s *Service) signInNameKeys(ctx context.Context, names ...string) ([]string, bool) {
	trimmed := make([]string, len(names))
	for i, name := range names {
		trimmed[i] = NormalizeUsername(name)
	}
	folded, ok := s.foldSignInNames(ctx, trimmed)
	if !ok {
		folded = make([]string, len(trimmed))
		for i, name := range trimmed {
			folded[i] = strings.ToLower(name)
		}
	}
	keys := make([]string, len(folded))
	for i, name := range folded {
		keys[i] = signInKey(name)
	}
	return keys, ok
}

// signInKey is the budget key of a name the database folded.
func signInKey(folded string) string {
	sum := sha256.Sum256([]byte(folded))
	return "signin_name:" + hex.EncodeToString(sum[:])
}

func (s *Service) foldSignInNames(ctx context.Context, names []string) ([]string, bool) {
	if s.users == nil || len(names) == 0 {
		return nil, false
	}
	if folded, ok := s.signInFolds.get(names); ok {
		return folded, true
	}
	ctx, cancel := context.WithTimeout(ctx, signInLookupTimeout)
	defer cancel()
	var folded []string
	err := s.users.pool.QueryRow(ctx,
		`SELECT array_agg(lower(name) ORDER BY i) FROM unnest($1::text[]) WITH ORDINALITY AS t(name, i)`,
		names).Scan(&folded)
	if err != nil || len(folded) != len(names) {
		slog.WarnContext(ctx, "sign-in budget names could not be folded by the database", "component", "auth", "error", err)
		return nil, false
	}
	s.signInFolds.put(names, folded)
	return folded, true
}

// signInLookupTimeout bounds each database lookup a sign-in's budget makes,
// which can run detached from the request after the password matched.
const signInLookupTimeout = 2 * time.Second

// signInFoldCacheMax bounds the folded names a Service remembers, and
// signInFoldCacheMaxName the length of a name it remembers: usernames and
// emails are at most 255 characters, so a longer name finds no account and
// is folded each time instead of pinning memory.
const (
	signInFoldCacheMax     = 4096
	signInFoldCacheMaxName = 256
)

// signInFoldCache remembers how the database folded names, so attempts that
// keep hitting one locked name do not each query it. A name's fold never
// changes; the cache starts over when full.
type signInFoldCache struct {
	mu     sync.Mutex
	folded map[string]string
}

func (c *signInFoldCache) get(names []string) ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	folded := make([]string, len(names))
	for i, name := range names {
		f, ok := c.folded[name]
		if !ok {
			return nil, false
		}
		folded[i] = f
	}
	return folded, true
}

func (c *signInFoldCache) put(names, folded []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.folded == nil || len(c.folded)+len(names) > signInFoldCacheMax {
		c.folded = make(map[string]string, len(names))
	}
	for i, name := range names {
		if len(name) <= signInFoldCacheMaxName {
			c.folded[name] = folded[i]
		}
	}
}

// signInSpend is what one sign-in spent of a name's budget: the name and its
// key, the client address it came from, and whether an attempt spent the
// name's own budget.
type signInSpend struct {
	name string
	// typed is the name as the person typed it (WithSignInTypedName), else
	// name. Attempt IDs use it rather than the account a lookup resolved, so
	// they do not depend on which accounts exist.
	typed     string
	key       string
	source    string
	spentName bool
	// folded reports that the database folded the key (signInNameKeys), so
	// the key may decide whose budget it is.
	folded bool
	// derived marks a budget name taken from what was typed rather than the
	// name that signed in (Jellyfin's "alice#Kids"), which can be another
	// account's.
	derived bool
}

// newSignInSpend starts a sign-in's spend of the budget of name. loginName is
// the name the sign-in looks an account up by, when it differs from name.
func (s *Service) newSignInSpend(ctx context.Context, name, loginName string) *signInSpend {
	names := []string{name}
	if loginName != "" && loginName != name {
		names = append(names, loginName)
	}
	keys, folded := s.signInNameKeys(ctx, names...)
	typed := name
	if t, ok := ctx.Value(signInTypedNameKey{}).(string); ok && t != "" {
		typed = t
	}
	return &signInSpend{
		name:    name,
		typed:   typed,
		key:     keys[0],
		source:  signInSource(ctx),
		folded:  folded,
		derived: len(keys) > 1 && keys[1] != keys[0],
	}
}

// signInSource is the client address a sign-in counts from and makes known,
// or "" when the request's address does not say where the person is, so
// only the name's own budget applies. An overlay request counts from the
// peer its network access provider vouched for, since the provider's own
// connection carries every overlay user, kept apart from the same address
// on another overlay or the default path (overlays such as Tailscale use the
// carrier-grade NAT range). An address a forwarder sent for a client the
// resolver could not identify is the forwarder's, and a loopback address is
// a proxy, plugin or relay on this host: strangers share both.
func signInSource(ctx context.Context) string {
	if path := netaccess.PathFromContext(ctx); !path.IsDefault() {
		if path.Peer.IsValid() {
			return "overlay:" + strconv.Itoa(path.InstallationID) + ":" + path.Peer.String()
		}
		return ""
	}
	if clientip.ForwardedClientUnknown(ctx) {
		return ""
	}
	ip := clientip.FromContext(ctx)
	if addr, err := netip.ParseAddr(ip); err != nil || addr.IsLoopback() || addr.IsUnspecified() {
		return ""
	}
	return ip
}

// Roles of a password in a sign-in, kept apart in its attempt ID: a
// compatibility sign-in's fallback goes to the local provider only, while
// its full password may go to a directory, and linking checks a directory
// password for an account that is already signed in, as confirming a change
// to its second step does.
const (
	signInPasswordRole = "password"
	signInFallbackRole = "fallback"
	signInLinkRole     = "link"
	signInConfirmRole  = "confirm"
)

// signInAttemptIDLabel derives the attempt ID key from the token signing
// secret; changing it makes every stored ID unmatched once.
const signInAttemptIDLabel = "silo sign-in attempt id v1"

// signInAttemptID identifies one password check that spends spend's
// budget, so the budget counts it once per window
// (SignInAttemptLimiter.Reserve): a client that sends each sign-in several
// times at once, or keeps retrying a stale password, spends one attempt,
// while every distinct check still spends one. A check is the password, its
// role, the provider the caller asked for ("" when the name is routed, or
// the installation a link names), and the name as typed, which can differ
// from the budget's name (a Jellyfin "bob#x" spends the budget of "bob"):
// one password checked against another provider or typed name is another
// attempt. The typed name, not the account a lookup found, keeps the count
// from telling a stranger which accounts exist.
//
// It is a keyed hash whose key derives from the server's token signing
// secret, which the limiter's store (Redis) never holds, so the IDs it keeps
// until the window ends cannot be tested against guesses offline, and it is
// truncated to 128 bits. It depends only on what was sent, so it treats a
// name with no account like any other. It is "" when the server has no
// signing secret: every copy then counts.
func (s *Service) signInAttemptID(spend *signInSpend, role, provider, password string) string {
	if s.jwt == nil || len(s.jwt.secret) == 0 {
		return ""
	}
	derive := hmac.New(sha256.New, s.jwt.secret)
	derive.Write([]byte(signInAttemptIDLabel))
	mac := hmac.New(sha256.New, derive.Sum(nil))
	for _, part := range []string{spend.key, spend.typed, role, provider, password} {
		// Length-prefixed, so no two checks hash the same input.
		mac.Write(binary.BigEndian.AppendUint64(nil, uint64(len(part))))
		mac.Write([]byte(part))
	}
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

// reserveSignIn counts one password attempt against spend's name, once per
// window for each distinct attempt (signInAttemptID; "" counts every call).
// When the name is locked for the request's address it returns a
// *SignInThrottledError and the caller must not check the password; a
// request whose context is done gets the context's error instead.
func (s *Service) reserveSignIn(ctx context.Context, spend *signInSpend, attempt string) error {
	if s.signInAttempts == nil {
		return nil
	}
	lane, retryAfter, ok := s.signInAttempts.Reserve(ctx, spend.key, spend.source, attempt)
	if !ok {
		if err := ctx.Err(); err != nil {
			return err
		}
		return &SignInThrottledError{RetryAfter: retryAfter, KnownAddress: lane == SignInLaneSource}
	}
	if lane == SignInLaneName {
		spend.spentName = true
	}
	return nil
}

// finishSignIn clears the counts once the password matched (the sign-in
// succeeded, or stopped at what follows the password: passwordMatched), and
// records the address as one the name and user's own names
// sign in from. The address's own count is cleared whichever lane the
// sign-in spent, so a later lock of the name does not find it used up. The
// name's count is cleared only when the sign-in spent it: a success from a
// known address leaves the lock someone else caused in place, which keeps
// their guessing bounded. Every other outcome, outages included, keeps the
// attempts counted. The counts are cleared even when the client has already
// hung up.
func (s *Service) finishSignIn(ctx context.Context, spend *signInSpend, user *models.User, err error) {
	if s.signInAttempts == nil || (err != nil && !passwordMatched(err)) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	own, ownFolded := s.ownSignInKeys(ctx, user)
	if !ownFolded || !spend.folded || !s.ownsSignInBudget(ctx, spend, own) {
		// Clearing or extending another account's budget would let whoever
		// holds this one guess at that account without end, alternating with
		// sign-ins of their own; so would a key the database did not fold.
		if ownFolded {
			s.trustSignIn(ctx, own, spend.source)
		}
		return
	}
	if spend.spentName {
		s.signInAttempts.Reset(ctx, spend.key, spend.source, SignInLaneName)
	}
	if spend.source != "" {
		s.signInAttempts.Reset(ctx, spend.key, spend.source, SignInLaneSource)
	}
	if !slices.Contains(own, spend.key) {
		own = append(own, spend.key)
	}
	s.trustSignIn(ctx, own, spend.source)
}

// passwordMatched reports whether a sign-in that ended in err had the right
// password: it only could not go on, since the account holds a temporary
// password or waits for its second step, whose answers have a budget of
// their own.
func passwordMatched(err error) bool {
	return errors.Is(err, ErrPasswordChangeRequired) || errors.Is(err, ErrSecondFactorRequired)
}

// signInRefusedMessage is the server log message of every refused password
// sign-in.
const signInRefusedMessage = "password sign-in refused"

// signInRefusalError is a refused password sign-in's error, err, with the reason
// the server log gives for it and the account the name found, if any. It
// reads and matches as err, so the client gets the same answer for an
// unknown name as for a wrong password and only the log tells them apart.
type signInRefusalError struct {
	err    error
	reason string
	user   *models.User
}

func (e *signInRefusalError) Error() string { return e.err.Error() }
func (e *signInRefusalError) Unwrap() error { return e.err }

// logRefusedSignIn records why a password sign-in failed with err (nil logs
// nothing), so an admin can tell its person what to fix: an unknown name, a
// wrong password, a disabled account, a locked name. user is the account the
// sign-in found, when the error does not carry it. The record names the
// account and the client address, never the password, and never the typed
// name except inside an unexpected failure's error text. Only
// the password sign-ins call it: other checks that spend a name's budget,
// such as account linking, are not sign-ins. A client that hung up has
// nobody to tell.
func logRefusedSignIn(ctx context.Context, user *models.User, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	if _, waiting := errors.AsType[*SecondFactorRequiredError](err); waiting {
		// Not refused: the sign-in goes on with the second step.
		return
	}
	reason, matched, unexpected := signInRefusalReason(err)
	if matched != nil {
		user = matched
	}
	level := slog.LevelInfo
	if unexpected {
		level = slog.LevelWarn
	}
	var detail []any
	if throttled, ok := errors.AsType[*SignInThrottledError](err); ok {
		// The name is refused before any lookup, so no account is named.
		reason, level, user, unexpected = "too many attempts", slog.LevelWarn, nil, false
		detail = []any{"known_address", throttled.KnownAddress,
			"retry_after_seconds", signInRetryAfterSeconds(throttled.RetryAfter)}
	}
	attrs := append([]any{"component", "auth", "reason", reason}, detail...)
	if user != nil {
		attrs = append(attrs, "user_id", user.ID, "username", user.Username)
	}
	attrs = append(attrs, signInClientAttrs(ctx)...)
	if unexpected {
		attrs = append(attrs, "error", err)
	}
	slog.Log(ctx, level, signInRefusedMessage, attrs...)
}

// signInRefusalReason is the reason the log gives for a refused sign-in's
// err, the account err carries (if any), and whether err is an unexpected
// failure rather than a refusal. A locked name is logRefusedSignIn's own case.
func signInRefusalReason(err error) (reason string, user *models.User, unexpected bool) {
	if refusal, ok := errors.AsType[*signInRefusalError](err); ok {
		return refusal.reason, refusal.user, false
	}
	switch {
	case errors.Is(err, ErrInvalidCredentials):
		return "invalid credentials", nil, false
	case errors.Is(err, ErrProviderAccountDisabled):
		return "account disabled at the directory", nil, false
	case errors.Is(err, ErrUserDisabled):
		return "account disabled", nil, false
	case errors.Is(err, ErrPasswordChangeRequired):
		return "temporary password must be replaced first", nil, false
	case errors.Is(err, ErrSecondFactorUnsupported):
		return "two-step sign-in the app does not support", nil, false
	case errors.Is(err, ErrSecondFactorUnavailable):
		return "two-step sign-in with no working authenticator app or recovery code", nil, false
	case errors.Is(err, ErrLocalLoginDisabled):
		return "local password sign-in turned off", nil, false
	case errors.Is(err, ErrAccountRequired):
		return "no account on this server", nil, false
	case errors.Is(err, ErrNotPermitted):
		return "not permitted", nil, false
	case errors.Is(err, ErrProviderPasswordExpired):
		return "password expired at the directory", nil, false
	case errors.Is(err, ErrEmailInUse):
		return "email held by another account", nil, false
	case errors.Is(err, ErrIdentityLinkedElsewhere):
		return "directory identity linked to another account", nil, false
	case errors.Is(err, passwordhash.ErrBusy):
		return "server busy", nil, false
	default:
		return "error", nil, true
	}
}

// signInRetryAfterSeconds rounds a lock's time left up to whole seconds, at
// least one, as Retry-After gives it. It divides before rounding up: adding
// a second first overflows a saturated duration.
func signInRetryAfterSeconds(d time.Duration) int {
	seconds := int(d / time.Second)
	if d%time.Second > 0 {
		seconds++
	}
	return max(1, seconds)
}

// signInClientAttrs is where a refused sign-in came from: client_ip as the
// request log gives it and, on an overlay, the peer the network access
// provider vouched for (overlay_peer), since client_ip is then the
// provider's own connection, shared by every overlay user.
func signInClientAttrs(ctx context.Context) []any {
	attrs := []any{"client_ip", clientip.FromContext(ctx)}
	if path := netaccess.PathFromContext(ctx); !path.IsDefault() && path.Peer.IsValid() {
		attrs = append(attrs, "overlay_peer", path.Peer.String())
	}
	return attrs
}

// ownsSignInBudget reports whether the name whose budget spend spent belongs
// to the account that signed in, whose own budget keys are own, so its
// success may clear and extend that budget. One of the account's own names
// does. So does a name no account answers to, such as its directory
// username: the lookup and the key fold case alike (signInNameKeys). A name
// that finds an account does not: a directory identity of a separate account
// with the same login name, or a Jellyfin "alice#Kids" signing in to the
// account named that, whose budget name is derived from the typed text and
// counts only when it is one of the account's own names. A failed lookup
// counts as another's.
func (s *Service) ownsSignInBudget(ctx context.Context, spend *signInSpend, own []string) bool {
	if slices.Contains(own, spend.key) {
		return true
	}
	if spend.derived || s.users == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, signInLookupTimeout)
	defer cancel()
	_, err := LookupLogin(ctx, s.users, spend.name)
	return IsNotFound(err)
}

// maxSignInDeviceBytes bounds the device ID a sign-in's admission keys on;
// Jellyfin clients send a UUID or a short hash.
const maxSignInDeviceBytes = 256

type (
	signInDeviceKey    struct{}
	signInTypedNameKey struct{}
)

// WithSignInTypedName records on ctx the name a password sign-in was typed
// with, for a caller that signs in to an account it resolved from that text
// by looking accounts up (a Jellyfin "name#Profile" or "name#1234"). The
// sign-in's attempt IDs then depend on the typed text alone.
func WithSignInTypedName(ctx context.Context, name string) context.Context {
	if name = NormalizeUsername(name); name == "" {
		return ctx
	}
	return context.WithValue(ctx, signInTypedNameKey{}, name)
}

// WithSignInDevice records on ctx the device a password sign-in comes from:
// the DeviceId a Jellyfin client names in its MediaBrowser authorization. A
// successful sign-in makes the device known for the account's names at the
// request's address (KnowsSignInDevice). "" or an over-long ID records none.
func WithSignInDevice(ctx context.Context, device string) context.Context {
	if device == "" || len(device) > maxSignInDeviceBytes {
		return ctx
	}
	return context.WithValue(ctx, signInDeviceKey{}, device)
}

func signInDevice(ctx context.Context) string {
	device, _ := ctx.Value(signInDeviceKey{}).(string)
	return device
}

// signInDeviceSource is the trust source of one device at the address
// source (SignInAttemptLimiter.Trust). The limiter keeps such entries in a
// capped set per name apart from its addresses, so devices can neither grow
// the store without bound nor evict an address the name signs in from.
func signInDeviceSource(source, device string) string {
	return source + "\x00" + device
}

// KnowsSignInDevice reports whether device has signed in with a correct
// password, from ctx's client address within ratelimit.SignInTrustTTL, to
// an account that owns one of names (ownsSignInBudget). The rate limiter
// admits such a Jellyfin sign-in past the per-address login request budget.
// The name's attempt budget still applies, including its repeat rules.
// The device distinguishes clients sharing an address.
func (s *Service) KnowsSignInDevice(ctx context.Context, device string, names ...string) bool {
	if s.signInAttempts == nil || device == "" || len(device) > maxSignInDeviceBytes {
		return false
	}
	source := signInSource(ctx)
	if source == "" {
		return false
	}
	trimmed := make([]string, 0, len(names))
	for _, name := range names {
		if name = NormalizeUsername(name); name != "" {
			trimmed = append(trimmed, name)
		}
	}
	if len(trimmed) == 0 {
		return false
	}
	keys, folded := s.signInNameKeys(ctx, trimmed...)
	if !folded {
		return false
	}
	for _, key := range slices.Compact(keys) {
		if s.signInAttempts.Known(ctx, key, signInDeviceSource(source, device)) {
			return true
		}
	}
	return false
}

// trustSignIn makes source known for the budget keys own, and, when the
// sign-in named its device (WithSignInDevice), that device known for them at
// source too.
func (s *Service) trustSignIn(ctx context.Context, own []string, source string) {
	s.signInAttempts.Trust(ctx, own, source)
	if device := signInDevice(ctx); device != "" && source != "" {
		s.signInAttempts.Trust(ctx, own, signInDeviceSource(source, device))
	}
}

// trustSignInSource records the request's address as one user's names sign
// in from, after a sign-in that spent no budget or a session refresh.
func (s *Service) trustSignInSource(ctx context.Context, user *models.User) {
	if s.signInAttempts == nil || user == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	if own, ok := s.ownSignInKeys(ctx, user); ok && len(own) > 0 {
		s.signInAttempts.Trust(ctx, own, signInSource(ctx))
	}
}

// ownSignInKeys are the budget keys of user's username and email, folded by
// the database (signInNameKeys), without repeats, and whether it answered.
// A name signs in to the account LookupLogin finds for it, by username
// first, then by email, and a name that finds another account is left out:
// an account kept from before the single login identity space can have
// another account's username as its email, and that name is the other
// account's to clear or extend.
func (s *Service) ownSignInKeys(ctx context.Context, user *models.User) ([]string, bool) {
	if user == nil || s.users == nil {
		return nil, false
	}
	names := make([]string, 0, 2)
	for _, name := range []string{user.Username, user.Email} {
		if name = NormalizeUsername(name); name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil, true
	}
	ctx, cancel := context.WithTimeout(ctx, signInLookupTimeout)
	defer cancel()
	var folded []string
	err := s.users.pool.QueryRow(ctx, `
		SELECT coalesce(array_agg(lower(t.name) ORDER BY t.i) FILTER (WHERE coalesce(
			(SELECT u.id FROM users u WHERE u.username = t.name::citext),
			(SELECT u.id FROM users u WHERE u.email = t.name::citext)) = $2), '{}')
		FROM unnest($1::text[]) WITH ORDINALITY AS t(name, i)`,
		names, user.ID).Scan(&folded)
	if err != nil {
		slog.WarnContext(ctx, "sign-in budget names of an account could not be read", "component", "auth", "error", err)
		return nil, false
	}
	keys := make([]string, len(folded))
	for i, name := range folded {
		keys[i] = signInKey(name)
	}
	return slices.Compact(keys), true
}
