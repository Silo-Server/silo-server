package ratelimit

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// AttemptPolicy bounds guesses at a short secret such as a profile PIN.
//
// Up to MaxAttempts attempts are allowed per key. The first attempt opens a
// Window-long counting window; the attempt that brings the count to
// MaxAttempts restarts that window, so the key is then locked for a full
// Window. While locked every attempt is refused, a correct secret included.
// A correct secret entered while not locked clears the count (Reset), and
// the count disappears when its window expires.
type AttemptPolicy struct {
	MaxAttempts int
	Window      time.Duration
	// MaxRepeats is how many repeats of attempts it already counted a key's
	// window lets through without counting them (ReserveAttempt); later
	// repeats count like new attempts. Zero counts every repeat.
	MaxRepeats int
}

// ProfilePINPolicy is the household profile PIN limit: five attempts, then
// five minutes locked.
var ProfilePINPolicy = AttemptPolicy{MaxAttempts: 5, Window: 5 * time.Minute}

// ProfilePINKey is the attempt key for one profile's PIN. It is per profile,
// not per client address: whoever guesses a PIN already shares the account's
// sign-in, usually on the same device.
func ProfilePINKey(userID int, profileID string) string {
	return "profile_pin:" + strconv.Itoa(userID) + ":" + profileID
}

// GrantedAppPINPolicy is the PIN limit of a login session another app's key
// opened (a key enrolled through a grant): three attempts, then an hour
// locked. Such an app counts under its own key (GrantedAppPINKey) and never
// spends the household's count, so its wrong guesses cannot lock the
// person's own devices out of a profile. The allowance is smaller than the
// household's because the app needs one attempt to act as a profile the
// person unlocks for it, and a person typing into the app who misses twice
// still gets in; the longer lock holds an app that keeps guessing to about
// seventy guesses a day at one profile, against the household's
// fourteen hundred.
var GrantedAppPINPolicy = AttemptPolicy{MaxAttempts: 3, Window: time.Hour}

// GrantedAppPINKey is the attempt key for one profile's PIN as tried by one
// app device key. It names the key, not the login session, so the app does
// not get a fresh allowance by signing in again with the same key.
func GrantedAppPINKey(userID int, profileID, deviceKeyID string) string {
	return "profile_pin_app:" + strconv.Itoa(userID) + ":" + profileID + ":" + deviceKeyID
}

// QuickConnectCodePolicy bounds how many six-digit Jellyfin Quick Connect
// codes one account may try: twenty lookups or decisions, then fifteen
// minutes locked. Approving one device takes two (the lookup and the
// decision), so a household can set up several in a sitting, while the
// window, at least a request's fifteen-minute life, leaves an account a few
// dozen guesses at any one code. The device sign-in service keys it per
// account (auth.DeviceLoginService).
var QuickConnectCodePolicy = AttemptPolicy{MaxAttempts: 20, Window: 15 * time.Minute}

// DevicePreapprovalPolicy bounds wrong binding secrets sent with one
// pre-approved device sign-in's device code: ten, then fifteen minutes
// locked. The secret is 32 random bytes, so the budget is not what keeps it
// from being guessed; it stops someone who learned a device code from
// polling it without end. The device sign-in service keys it per request
// and never spends or consults it for the correct secret, which clears the
// count, so the lock cannot be used to keep the device itself out
// (auth.DeviceLoginService).
var DevicePreapprovalPolicy = AttemptPolicy{MaxAttempts: 10, Window: 15 * time.Minute}

// SignInNamePolicy bounds password sign-ins per sign-in name: ten attempts,
// then fifteen minutes locked. The client address budgets cannot bound
// guessing at one name from many addresses; this holds it near a thousand
// guesses a day, while a person who mistypes a few times never meets it.
// The lock holds only for addresses the account is not known to sign in
// from, so a stranger who keeps spending it cannot shut the account's people
// out where they usually sign in (SignInLimiter).
//
// A password already counted in the window is checked again without counting
// up to a hundred times, so clients that send each sign-in several times or
// keep retrying a stale password every few minutes do not lock the name,
// while repeats still cannot check a password without end.
var SignInNamePolicy = AttemptPolicy{MaxAttempts: 10, Window: 15 * time.Minute, MaxRepeats: SignInMaxRepeats}

// SignInMaxRepeats is how many repeats of counted passwords each sign-in
// budget lets through per window (AttemptPolicy.MaxRepeats).
const SignInMaxRepeats = 100

// AttemptLimiter counts attempts at a secret per key under an AttemptPolicy.
// The Redis backend shares the count across every node of a cluster; the
// memory backend is per process and serves Redis-less single-node
// deployments.
//
// Callers Reserve before checking the secret and Reset after a match.
// Counting the attempt before the check means concurrent guesses cannot
// overrun the limit. ReserveAttempt counts each distinct attempt once per
// window instead, for clients that send one attempt several times. A nil
// *AttemptLimiter allows everything.
type AttemptLimiter struct {
	policy  AttemptPolicy
	backend attemptBackend
}

type attemptBackend interface {
	isLocked(ctx context.Context, key string, p AttemptPolicy) (locked bool, retryAfter time.Duration, err error)
	// reserve counts one attempt for key; an attempt ID other than "" that
	// key's current window already counted is allowed without counting it
	// again (ReserveAttempt).
	reserve(ctx context.Context, key, attempt string, p AttemptPolicy) (allowed bool, retryAfter time.Duration, err error)
	reset(ctx context.Context, key string) error
	locked(ctx context.Context, key string, p AttemptPolicy) (bool, time.Duration, error)
}

// NewMemoryAttemptLimiter returns a process-local AttemptLimiter.
func NewMemoryAttemptLimiter(p AttemptPolicy) *AttemptLimiter {
	return &AttemptLimiter{policy: p, backend: newMemoryAttempts(time.Now)}
}

// NewRedisAttemptLimiter returns an AttemptLimiter whose counts live in Redis.
func NewRedisAttemptLimiter(client *redis.Client, p AttemptPolicy) *AttemptLimiter {
	return &AttemptLimiter{policy: p, backend: redisAttempts{client: client}}
}

// NewProfilePINAttemptLimiter returns the profile PIN limiter: on Redis
// whenever the deployment has Redis, so every node shares one count per
// profile regardless of the request rate limiter's backend or whether request
// rate limiting is enabled, and process-local only on a Redis-less (single
// node) deployment.
func NewProfilePINAttemptLimiter(client *redis.Client) *AttemptLimiter {
	return newSharedAttemptLimiter(client, ProfilePINPolicy)
}

// NewGrantedAppPINAttemptLimiter returns the PIN limiter for login sessions
// another app's key opened (GrantedAppPINPolicy), shared through Redis on the
// same terms as the profile PIN limiter.
func NewGrantedAppPINAttemptLimiter(client *redis.Client) *AttemptLimiter {
	return newSharedAttemptLimiter(client, GrantedAppPINPolicy)
}

// NewQuickConnectCodeAttemptLimiter returns the per-account Quick Connect
// code limiter, shared through Redis on the same terms as the profile PIN
// limiter.
func NewQuickConnectCodeAttemptLimiter(client *redis.Client) *AttemptLimiter {
	return newSharedAttemptLimiter(client, QuickConnectCodePolicy)
}

// NewDevicePreapprovalAttemptLimiter returns the per-request limiter on
// wrong binding secrets for pre-approved device sign-ins, shared through
// Redis on the same terms as the profile PIN limiter.
func NewDevicePreapprovalAttemptLimiter(client *redis.Client) *AttemptLimiter {
	return newSharedAttemptLimiter(client, DevicePreapprovalPolicy)
}

func newSharedAttemptLimiter(client *redis.Client, p AttemptPolicy) *AttemptLimiter {
	if client != nil {
		return NewRedisAttemptLimiter(client, p)
	}
	return NewMemoryAttemptLimiter(p)
}

// IsLocked reports whether key is currently locked out without counting a new
// attempt. Callers that only want to charge misses (such as public capability
// slug lookups) check IsLocked before the lookup and call Reserve on misses.
func (l *AttemptLimiter) IsLocked(ctx context.Context, key string) (retryAfter time.Duration, locked bool) {
	if l == nil {
		return 0, false
	}
	locked, retryAfter, err := l.backend.isLocked(ctx, key, l.policy)
	if err != nil {
		if ctx.Err() != nil {
			return 0, true
		}
		slog.WarnContext(ctx, "attempt limit lockout check failed, allowing request", "component", "ratelimit", "error", err, "key", key)
		return 0, false
	}
	return retryAfter, locked
}

// Reserve counts one attempt for key. It reports false with the time left on
// the lockout when the key is locked; the attempt is then not counted and the
// secret must not be checked. Like the request limiter, a backend error fails
// open (logged), so a Redis outage does not lock every profile. A request
// whose own context is done is refused instead: a client that drops its
// connection mid-request must not get an uncounted guess.
func (l *AttemptLimiter) Reserve(ctx context.Context, key string) (retryAfter time.Duration, ok bool) {
	return l.ReserveAttempt(ctx, key, "")
}

// ReserveAttempt is Reserve for the attempt identified by attempt, which
// counts once per window: a repeat of an attempt that key's current window
// already counted is allowed without counting it again, up to the policy's
// MaxRepeats per window, so a client that sends one attempt several times
// spends one. Later repeats count like new attempts. A locked key still
// refuses every attempt, repeats included. The ID must name the attempt only
// for key (a keyed hash of the secret tried, say), since the backend stores
// it until the window ends or Reset; "" counts every call, as Reserve does.
// Distinct attempts are bounded exactly as with Reserve.
func (l *AttemptLimiter) ReserveAttempt(ctx context.Context, key, attempt string) (retryAfter time.Duration, ok bool) {
	if l == nil {
		return 0, true
	}
	allowed, retryAfter, err := l.backend.reserve(ctx, key, attempt, l.policy)
	if err != nil {
		if ctx.Err() != nil {
			return 0, false
		}
		slog.WarnContext(ctx, "attempt limit backend error, allowing attempt", "component", "ratelimit", "error", err, "key", key)
		return 0, true
	}
	return retryAfter, allowed
}

// Locked reports whether key is locked, with the time left, without counting
// an attempt or changing the count. A backend error reports not locked
// (logged), as Reserve allows on one; a request whose own context is done is
// reported locked, so it gets no check.
func (l *AttemptLimiter) Locked(ctx context.Context, key string) (retryAfter time.Duration, locked bool) {
	if l == nil {
		return 0, false
	}
	locked, retryAfter, err := l.backend.locked(ctx, key, l.policy)
	if err != nil {
		if ctx.Err() != nil {
			return 0, true
		}
		slog.WarnContext(ctx, "attempt limit backend error, treating key as unlocked", "component", "ratelimit", "error", err, "key", key)
		return 0, false
	}
	return retryAfter, locked
}

// Reset clears key's count after a correct secret.
func (l *AttemptLimiter) Reset(ctx context.Context, key string) {
	if l == nil {
		return
	}
	if err := l.backend.reset(ctx, key); err != nil {
		slog.WarnContext(ctx, "attempt limit reset failed", "component", "ratelimit", "error", err, "key", key)
	}
}

// RetryAfterSeconds rounds a lockout remainder up to whole seconds for a
// Retry-After header, never below one.
func RetryAfterSeconds(d time.Duration) int {
	// Divide before rounding: adding a second first overflows a saturated d.
	s := int(d / time.Second)
	if d%time.Second > 0 {
		s++
	}
	if s < 1 {
		return 1
	}
	return s
}

// --- memory backend ---

type attemptEntry struct {
	count   int
	expires time.Time
	// seen holds the attempt IDs the window counted, at most MaxAttempts,
	// and repeats how many repeats of them it let through uncounted.
	seen    []string
	repeats int
}

type memoryAttempts struct {
	mu        sync.Mutex
	entries   map[string]attemptEntry
	now       func() time.Time
	lastSweep time.Time
}

func newMemoryAttempts(now func() time.Time) *memoryAttempts {
	return &memoryAttempts{entries: map[string]attemptEntry{}, now: now}
}

func (m *memoryAttempts) isLocked(_ context.Context, key string, p AttemptPolicy) (bool, time.Duration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	e, ok := m.entries[key]
	if !ok || !now.Before(e.expires) {
		return false, 0, nil
	}
	if e.count >= p.MaxAttempts {
		return true, e.expires.Sub(now), nil
	}
	return false, 0, nil
}

func (m *memoryAttempts) reserve(_ context.Context, key, attempt string, p AttemptPolicy) (bool, time.Duration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	// Expired entries are dropped lazily, at most once per window, so the
	// map stays bounded without a background goroutine.
	if now.Sub(m.lastSweep) >= p.Window {
		for k, e := range m.entries {
			if !now.Before(e.expires) {
				delete(m.entries, k)
			}
		}
		m.lastSweep = now
	}
	e := m.entries[key]
	if !now.Before(e.expires) {
		e = attemptEntry{}
	}
	if e.count >= p.MaxAttempts {
		return false, e.expires.Sub(now), nil
	}
	if attempt != "" && e.repeats < p.MaxRepeats && slices.Contains(e.seen, attempt) {
		e.repeats++
		m.entries[key] = e
		return true, 0, nil
	}
	e.count++
	if attempt != "" {
		e.seen = append(e.seen, attempt)
	}
	if e.count == 1 || e.count >= p.MaxAttempts {
		e.expires = now.Add(p.Window)
	}
	m.entries[key] = e
	return true, 0, nil
}

func (m *memoryAttempts) locked(_ context.Context, key string, p AttemptPolicy) (bool, time.Duration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	e, ok := m.entries[key]
	if !ok || !now.Before(e.expires) || e.count < p.MaxAttempts {
		return false, 0, nil
	}
	return true, e.expires.Sub(now), nil
}

func (m *memoryAttempts) reset(_ context.Context, key string) error {
	m.mu.Lock()
	delete(m.entries, key)
	m.mu.Unlock()
	return nil
}

// --- Redis backend ---

// attemptScript reserves one attempt atomically.
// KEYS[1] = counter key; KEYS[2] = set of the attempt IDs the counter's
// window counted; KEYS[3] = how many repeats of them the window let through
// uncounted; both expire with the counter. ARGV[1] = max attempts; ARGV[2] =
// window in ms; ARGV[3] = attempt ID, "" to count every call; ARGV[4] = max
// uncounted repeats per window.
// Returns {allowed(0/1), lockout ms remaining}.
var attemptScript = redis.NewScript(`
local key = KEYS[1]
local seen = KEYS[2]
local repeats = KEYS[3]
local max = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local attempt = ARGV[3]
local maxRepeats = tonumber(ARGV[4])
local count = tonumber(redis.call('GET', key) or "0")
if count >= max then
    local ttl = redis.call('PTTL', key)
    if ttl < 0 then
        redis.call('PEXPIRE', key, window)
        ttl = window
    end
    return {0, ttl}
end
if attempt ~= "" and count > 0 and redis.call('SISMEMBER', seen, attempt) == 1 then
    local used = tonumber(redis.call('GET', repeats) or "0")
    if used < maxRepeats then
        redis.call('INCR', repeats)
        local ttl = redis.call('PTTL', key)
        -- At zero milliseconds remaining the repeat counter expires now.
        redis.call('PEXPIRE', repeats, ttl)
        return {1, 0}
    end
end
count = redis.call('INCR', key)
if count == 1 or count >= max then
    redis.call('PEXPIRE', key, window)
end
if count == 1 then
    redis.call('DEL', seen, repeats)
end
if attempt ~= "" then
    local ttl = redis.call('PTTL', key)
    if ttl < 0 then
        redis.call('PEXPIRE', key, window)
        ttl = window
    end
    redis.call('SADD', seen, attempt)
    redis.call('PEXPIRE', seen, ttl)
    if redis.call('EXISTS', repeats) == 1 then
        redis.call('PEXPIRE', repeats, ttl)
    end
end
return {1, 0}
`)

var lockedScript = redis.NewScript(`
local key = KEYS[1]
local max = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local count = tonumber(redis.call('GET', key) or "0")
if count >= max then
    local ttl = redis.call('PTTL', key)
    if ttl < 0 then
        redis.call('PEXPIRE', key, window)
        ttl = window
    end
    return {1, ttl}
end
return {0, 0}
`)

// attemptLockedScript reads whether a key is locked without changing it.
// KEYS[1] = counter key; ARGV[1] = max attempts; ARGV[2] = window in ms.
// Returns {locked(0/1), lockout ms remaining}. A locked key with no expiry,
// which attemptScript would give one on its next attempt, reports a full
// window.
var attemptLockedScript = redis.NewScript(`
local count = tonumber(redis.call('GET', KEYS[1]) or "0")
if count < tonumber(ARGV[1]) then
    return {0, 0}
end
local ttl = redis.call('PTTL', KEYS[1])
if ttl < 0 then
    ttl = tonumber(ARGV[2])
end
return {1, ttl}
`)

type redisAttempts struct {
	client *redis.Client
}

func redisAttemptKey(key string) string { return "silo:attempts:" + key }

func redisAttemptSeenKey(key string) string { return redisAttemptKey(key) + ":seen" }

func redisAttemptRepeatsKey(key string) string { return redisAttemptKey(key) + ":repeats" }

func (r redisAttempts) isLocked(ctx context.Context, key string, p AttemptPolicy) (bool, time.Duration, error) {
	res, err := lockedScript.Run(ctx, r.client, []string{redisAttemptKey(key)}, p.MaxAttempts, p.Window.Milliseconds()).Int64Slice()
	if err != nil {
		return false, 0, err
	}
	return res[0] == 1, time.Duration(res[1]) * time.Millisecond, nil
}

func (r redisAttempts) reserve(ctx context.Context, key, attempt string, p AttemptPolicy) (bool, time.Duration, error) {
	res, err := attemptScript.Run(ctx, r.client, []string{redisAttemptKey(key), redisAttemptSeenKey(key), redisAttemptRepeatsKey(key)},
		p.MaxAttempts, p.Window.Milliseconds(), attempt, p.MaxRepeats).Int64Slice()
	if err != nil {
		return false, 0, err
	}
	return res[0] == 1, time.Duration(res[1]) * time.Millisecond, nil
}

func (r redisAttempts) locked(ctx context.Context, key string, p AttemptPolicy) (bool, time.Duration, error) {
	res, err := attemptLockedScript.Run(ctx, r.client, []string{redisAttemptKey(key)}, p.MaxAttempts, p.Window.Milliseconds()).Int64Slice()
	if err != nil {
		return false, 0, err
	}
	return res[0] == 1, time.Duration(res[1]) * time.Millisecond, nil
}

func (r redisAttempts) reset(ctx context.Context, key string) error {
	return r.client.Del(ctx, redisAttemptKey(key), redisAttemptSeenKey(key), redisAttemptRepeatsKey(key)).Err()
}
