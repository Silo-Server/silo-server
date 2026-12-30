package ratelimit

import (
	"context"
	"time"
)

const (
	// ItemPosterBucket budgets signed poster reads separately from ordinary API traffic.
	ItemPosterBucket = "item_poster"

	MaxBurst = 1<<31 - 1

	// MaxRequestsPerWindow keeps the limiter's float-to-int conversions
	// portable and bounded on both 32-bit and 64-bit platforms.
	MaxRequestsPerWindow = float64(MaxBurst)

	// The global per-second rate is also expanded into a per-minute window.
	// Use integer division so multiplying by 60 stays below the window limit
	// without a floating-point rounding edge.
	MaxGlobalRequestsPerSecond = float64(MaxBurst / 60)
)

// Rate defines the rate limits for a key.
type Rate struct {
	RequestsPerSecond float64
	RequestsPerMinute float64
	Burst             int // immediate burst allowance (token bucket or Redis second window)
}

// AllowResult contains the result of a rate limit check.
type AllowResult struct {
	Allowed    bool
	RetryAfter time.Duration
	Limit      int
	Remaining  int
	ResetAt    time.Time
}

// RateLimiter checks whether a request is allowed under the given rate.
type RateLimiter interface {
	Allow(ctx context.Context, key string, limit Rate) AllowResult
	Close()
}

// TierConfig holds the rate configuration for a tier.
type TierConfig struct {
	RequestsPerSecond float64
	RequestsPerMinute float64
	Burst             int
}

// AuthEndpointConfig holds per-endpoint rate limit settings for auth endpoints.
type AuthEndpointConfig struct {
	RequestsPerMinute float64
	Burst             int
}

// Config holds all runtime rate limit settings loaded from server_settings.
type Config struct {
	Enabled            bool
	GlobalReqPerSecond float64
	Tiers              map[string]TierConfig
	// IP-based rate limiting
	IPReqPerSecond float64
	IPReqPerMinute float64
	IPBurst        int
	// Auth endpoint per-IP limits
	AuthEndpoints map[string]AuthEndpointConfig
	// Session is the hourly quota each sign-in session gets.
	Session SessionQuotaConfig
}

// Session quota modes. Off counts nothing; log counts and logs sessions over
// the quota but serves them; enforce refuses them with 429.
const (
	SessionQuotaOff     = "off"
	SessionQuotaLog     = "log"
	SessionQuotaEnforce = "enforce"
)

// SessionQuotaConfig is a token bucket per sign-in session: it holds Burst
// requests and refills at RequestsPerHour. The per-second and per-minute
// budgets stop bursts; this one stops a client that stays under them all day.
type SessionQuotaConfig struct {
	Mode            string
	RequestsPerHour float64
	Burst           int
}

// DefaultConfig returns the default rate limit configuration.
func DefaultConfig() Config {
	return Config{
		Enabled:            true,
		GlobalReqPerSecond: 1000,
		Tiers: map[string]TierConfig{
			"standard": {RequestsPerSecond: 20, RequestsPerMinute: 1200, Burst: 20},
			"elevated": {RequestsPerSecond: 100, RequestsPerMinute: 6000, Burst: 100},
		},
		IPReqPerSecond: 120,
		IPReqPerMinute: 6000,
		IPBurst:        120,
		AuthEndpoints: map[string]AuthEndpointConfig{
			"login":           {RequestsPerMinute: 20, Burst: 10},
			"demo_login":      {RequestsPerMinute: 20, Burst: 10},
			"signup":          {RequestsPerMinute: 10, Burst: 6},
			"setup":           {RequestsPerMinute: 10, Burst: 6},
			"password_change": {RequestsPerMinute: 10, Burst: 5},
			"device_start":    {RequestsPerMinute: 20, Burst: 10},
			"device_lookup":   {RequestsPerMinute: 60, Burst: 20},
			"device_poll":     {RequestsPerMinute: 120, Burst: 30},
			// Entering a waiting device's profile PIN on a phone. Codes are 32
			// random bytes and the profile's own lock bounds PIN guesses, so
			// the lookup and the public check only slow abuse from one
			// address. Starts are counted per account
			// (KeyEndpointByAccount): one per PIN prompt, renewed while it
			// stays open.
			"pin_request_lookup": {RequestsPerMinute: 60, Burst: 20},
			"pin_request_verify": {RequestsPerMinute: 30, Burst: 15},
			"pin_request_start":  {RequestsPerMinute: 60, Burst: 30},
			// The three OAuth sign-in starts. Each costs a plugin call and a
			// stored flow, and one sign-in can spend two: a form post bounces
			// to the GET start, and a native start off the public origin
			// resumes there. Hence twice device_start.
			"oauth_start": {RequestsPerMinute: 40, Burst: 20},
			// App key sign-in. Every signed request is on a challenge, and a
			// device waiting for an administrator's approval asks again every
			// five seconds (12 a minute), so both allow a few such devices
			// behind one address.
			"key_challenge": {RequestsPerMinute: 60, Burst: 20},
			"key_sign_in":   {RequestsPerMinute: 60, Burst: 20},
			"profile_set":   {RequestsPerMinute: 20, Burst: 10},
			// A dashboard can request several hundred posters when it opens.
			ItemPosterBucket: {RequestsPerMinute: 600, Burst: 400},
			// Invitation claim lookups and accepts: single-use tokens with
			// 256-bit entropy, so this is anti-probe hygiene, not the guard.
			"invitation": {RequestsPerMinute: 20, Burst: 10},
			// Password reset link lookups and completions: same token entropy
			// and the same anti-probe role.
			"password_reset": {RequestsPerMinute: 20, Burst: 10},
			// Self-service reset requests from the sign-in page. Tighter:
			// each one can send an email. The per-account cooldown in
			// passwordreset bounds mail to one address across all IPs.
			"password_reset_request": {RequestsPerMinute: 5, Burst: 3},
			// Public autoscan webhook intake. Generous: arr fires one delivery
			// per imported file, so season packs are legitimate bursts.
			"autoscan_webhook": {RequestsPerMinute: 60, Burst: 30},
			// Pairing a Mac as a transcode node: the binary download and the
			// redeem. The pairing's 128-bit ID and 256-bit secret are the
			// guard (and a pairing closes after ten wrong secrets); this is
			// anti-probe hygiene.
			"node_pairing": {RequestsPerMinute: 20, Burst: 10},
			// Session-less Apple push retirement. The 256-bit installation
			// key is the guard; this is anti-probe hygiene.
			"apple_push_retire": {RequestsPerMinute: 20, Burst: 10},
			// Session-less Android push retirement. The 256-bit installation
			// key is the guard; this is anti-probe hygiene.
			"android_push_retire": {RequestsPerMinute: 20, Burst: 10},
			// Direct-connection registration and netmap long polls. The limit
			// is per client IP, so it fits a household of devices behind one
			// NAT: each device registers every 30 s and holds a netmap poll.
			"direct_signaling": {RequestsPerMinute: 240, Burst: 60},
		},
		// Sized from production traffic: the busiest first-party sessions
		// stayed under 20,000 in an hour and rarely above 10,000, while a
		// polling integration ran at 30,000 an hour around the clock. Log
		// until an admin chooses to enforce.
		Session: SessionQuotaConfig{Mode: SessionQuotaLog, RequestsPerHour: 10000, Burst: 30000},
	}
}
