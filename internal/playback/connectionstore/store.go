// Package connectionstore keeps device connection observations shared by API replicas.
package connectionstore

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/streamlocation"
)

const (
	labelRemote = "remote"
	labelLocal  = "local"
	labelDirect = "direct"
)

// Class is the transport class a connection key identifies.
type Class uint8

const (
	// ClassRegular keys the connection by how the request reaches the server
	// over the regular network: provider, local or remote.
	ClassRegular Class = iota
	// ClassDirect keys the connection by the device's direct path.
	ClassDirect
)

const (
	// TTL is the maximum learned-limit lifetime (Strike 3+) and the fallback
	// for rows written by replicas predating escalating TTLs.
	TTL = 24 * time.Hour
	// LimitTTLStrike1, LimitTTLStrike2 and LimitTTLStrike3 are the escalating
	// learned-limit lifetimes: a one-off dip heals within an episode, while
	// repeated stalls on a slow link settle at 24 hours.
	LimitTTLStrike1 = 20 * time.Minute
	LimitTTLStrike2 = 4 * time.Hour
	LimitTTLStrike3 = 24 * time.Hour
	// LimitStrikeWindow is how long strike history persists across recoveries
	// or expiries so a persistently slow link escalates rather than oscillates.
	LimitStrikeWindow = 6 * time.Hour
	// LimitStrikeCooldown deduplicates rapid step-downs during one dip.
	LimitStrikeCooldown = 10 * time.Minute
	// MaxLimitStrikes caps the escalation ladder.
	MaxLimitStrikes = 3
	// MaxAutoClearStrikes is the highest strike an automatic probe or playback
	// headroom may clear. A limit seen again within LimitStrikeWindow holds
	// until it expires, a manual Test speed beats it, or the viewer resets it.
	MaxAutoClearStrikes = 1
	// RetestCooldown is the wait after a first-strike step-down, or after a
	// failed recovery probe, before an automatic quick probe may re-measure the
	// connection. It is shorter than LimitTTLStrike1 so one recovery probe can
	// run before the limit expires on its own.
	RetestCooldown = 10 * time.Minute
	// RecoveryMinCleanPlayed is the continuous stall-free playing time a plan
	// must sustain before its playback headroom can clear a limit or slow probe.
	RecoveryMinCleanPlayed = 2 * time.Minute
	// Retention is how long a row survives without an update.
	Retention = 30 * 24 * time.Hour
)

// Limit is a learned limit: the step-down estimate a buffering client last
// reported for one device on one connection.
type Limit struct {
	Kbps       int
	ObservedAt time.Time
	ExpiresAt  time.Time
	// Strikes is the limit's place on the escalation ladder; 0 for a limit an
	// older replica wrote.
	Strikes int
}

// Probe is the latest connection speed test a device reported. LowerBound
// marks a test that proved only "at least Kbps".
type Probe struct {
	Kbps       int
	LowerBound bool
	MeasuredAt time.Time
	Transport  string
}

// Sample is the best throughput playback reached on a connection, kept as a
// lower bound on its speed.
type Sample struct {
	Kbps       int
	MeasuredAt time.Time
}

// ProbeResult is one reported speed test, bounded by the API before it
// reaches the store. Manual marks a test the viewer started.
type ProbeResult struct {
	Kbps       int
	Bytes      int64
	DurationMS int
	Transport  string
	LowerBound bool
	Manual     bool
}

// State is what the calling device sees for the connection it is using now.
type State struct {
	Probe          *Probe
	PlaybackSample *Sample
	AutoBudgetKbps *int
	Connection     string
	LearnedLimit   *Limit
	RetestAfter    *time.Time
}

// Store reads and writes playback_connections. Every method on a nil Store,
// and every per-device method without a device or connection key, does
// nothing: a request with no device identity neither learns nor applies.
type Store struct{ Pool *pgxpool.Pool }

// Key never retains a public address. IPv6 rotations within a /64 share a key.
// An unresolved address has no identity and must not share another viewer's limit.
//
// ClassDirect returns directKey, the device's direct key from the direct
// state; an empty directKey is an unresolved path with no identity, never the
// regular key. ClassRegular never reads the direct path of ctx: an address
// keys the same way whichever transport carried the request.
func Key(ctx context.Context, secret string, class Class, directKey string) (key, label string) {
	if class == ClassDirect {
		return directKey, labelDirect
	}
	if provider := netaccess.PathFromContext(ctx).Provider; provider != "" {
		return "provider:" + provider, "provider:" + provider
	}
	ip := net.ParseIP(clientip.FromContext(ctx))
	if ip == nil {
		return "", labelRemote
	}
	// The address alone classifies the request: Path.Direct makes
	// streamlocation.FromContext answer remote, which would key a LAN request
	// that also holds a direct path as a remote one.
	if !clientip.ForwardedClientUnknown(ctx) && streamlocation.FromMetadata(clientip.FromContext(ctx), "") == streamlocation.Local {
		return labelLocal, labelLocal
	}
	if secret == "" {
		return "", labelRemote
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	} else {
		ip = ip.Mask(net.CIDRMask(64, 128))
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("playback-connection-v1\x00"))
	mac.Write(ip)
	return "remote:" + hex.EncodeToString(mac.Sum(nil)), labelRemote
}

// Get returns the unexpired learned limit for a device on a connection.
// Reads remain compatible with older replicas that update observed_at without
// updating limit_expires_at: limit_expires_at is honored only when
// limit_expiry_observed_at matches observed_at, else the legacy TTL window applies.
func (s *Store) Get(ctx context.Context, user int, device, key string) (*Limit, error) {
	if s == nil || device == "" || key == "" {
		return nil, nil
	}
	var limit Limit
	err := s.Pool.QueryRow(ctx, `
		SELECT limit_kbps, observed_at,
		       CASE WHEN limit_expires_at IS NOT NULL AND limit_expiry_observed_at = observed_at
		            THEN limit_expires_at
		            ELSE observed_at + $4::interval END,
		       limit_strikes
		FROM playback_connections
		WHERE user_id = $1 AND device_id = $2 AND connection_key = $3
		  AND limit_kbps IS NOT NULL AND observed_at IS NOT NULL
		  AND (CASE WHEN limit_expires_at IS NOT NULL AND limit_expiry_observed_at = observed_at
		            THEN limit_expires_at > now()
		            ELSE observed_at > now() - $4::interval END)`,
		user, device, key, TTL).Scan(&limit.Kbps, &limit.ObservedAt, &limit.ExpiresAt, &limit.Strikes)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &limit, err
}

// Observe records a learned limit with escalating TTLs (20m -> 4h -> 24h).
// Step-downs within LimitStrikeCooldown share the current strike; incidents
// within LimitStrikeWindow escalate up to MaxLimitStrikes.
func (s *Store) Observe(ctx context.Context, user int, device, key string, kbps int) error {
	if s == nil || device == "" || key == "" {
		return nil
	}
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO playback_connections (
			user_id, device_id, connection_key,
			limit_kbps, observed_at, limit_expires_at, limit_expiry_observed_at,
			limit_strikes, strike_observed_at, updated_at
		)
		VALUES ($1, $2, $3, $4, now(), now() + $5::interval, now(), 1, now(), now())
		ON CONFLICT (user_id, device_id, connection_key) DO UPDATE
		SET limit_kbps = EXCLUDED.limit_kbps,
		    observed_at = now(),
		    limit_expiry_observed_at = now(),
		    limit_strikes = CASE
		        WHEN playback_connections.strike_observed_at IS NULL
		          OR playback_connections.strike_observed_at <= now() - $8::interval THEN 1
		        WHEN playback_connections.strike_observed_at > now() - $9::interval
		          THEN GREATEST(playback_connections.limit_strikes, 1)
		        ELSE LEAST(playback_connections.limit_strikes + 1, $10)
		    END,
		    limit_expires_at = now() + CASE
		        WHEN playback_connections.strike_observed_at IS NULL
		          OR playback_connections.strike_observed_at <= now() - $8::interval THEN $5::interval
		        WHEN playback_connections.strike_observed_at > now() - $9::interval THEN CASE
		            WHEN GREATEST(playback_connections.limit_strikes, 1) <= 1 THEN $5::interval
		            WHEN playback_connections.limit_strikes = 2 THEN $6::interval
		            ELSE $7::interval
		        END
		        ELSE CASE
		            WHEN LEAST(playback_connections.limit_strikes + 1, $10) <= 1 THEN $5::interval
		            WHEN LEAST(playback_connections.limit_strikes + 1, $10) = 2 THEN $6::interval
		            ELSE $7::interval
		        END
		    END,
		    strike_observed_at = now(),
		    updated_at = now()`,
		user, device, key, kbps,
		LimitTTLStrike1, LimitTTLStrike2, LimitTTLStrike3,
		LimitStrikeWindow, LimitStrikeCooldown, MaxLimitStrikes)
	return err
}

// Clear removes a learned limit and its strike history, keeping the probe and
// plan summary.
func (s *Store) Clear(ctx context.Context, user int, device, key string) error {
	if s == nil || device == "" || key == "" {
		return nil
	}
	_, err := s.Pool.Exec(ctx, `
		UPDATE playback_connections
		SET limit_kbps = NULL, observed_at = NULL, limit_expires_at = NULL,
		    limit_expiry_observed_at = NULL,
		    limit_strikes = 0, strike_observed_at = NULL, updated_at = now()
		WHERE user_id = $1 AND device_id = $2 AND connection_key = $3`,
		user, device, key)
	return err
}

// DeleteDevices deletes every row of the named devices on the account.
func (s *Store) DeleteDevices(ctx context.Context, user int, devices []string) error {
	if s == nil || len(devices) == 0 {
		return nil
	}
	_, err := s.Pool.Exec(ctx, `DELETE FROM playback_connections WHERE user_id = $1 AND device_id = ANY($2)`, user, devices)
	return err
}

// Cleanup deletes rows that have not been updated within Retention.
func (s *Store) Cleanup(ctx context.Context) error {
	if s == nil {
		return nil
	}
	_, err := s.Pool.Exec(ctx, `DELETE FROM playback_connections WHERE updated_at < now() - $1::interval`, Retention)
	return err
}

// Reading is the connection's measured speed: the higher of the probe and the
// playback sample, or 0 without either. Callers pass only those within their
// lifetime.
func Reading(probe *Probe, sample *Sample) int {
	kbps := 0
	if probe != nil {
		kbps = probe.Kbps
	}
	if sample != nil && sample.Kbps > kbps {
		kbps = sample.Kbps
	}
	return kbps
}

// PlanningReading is the reading an Auto request without an estimate plans
// under on the connection key: the Reading, except that on a direct connection
// a playback sample counts only beside a probe. A sample is a lower bound, at
// least the rate one title's player read at, so it can raise a probe but cannot
// say the link is short. Clients never run the automatic test over a direct
// connection, only a test the viewer starts, so a sample there is usually
// alone, and treating it as the link's speed would cap Auto at 80% of what
// the last title happened to read. Callers pass only readings within their
// lifetime.
func PlanningReading(key string, probe *Probe, sample *Sample) int {
	if probe == nil && isDirectKey(key) {
		return 0
	}
	return Reading(probe, sample)
}

// isDirectKey reports whether key is a direct connection's: the key Key
// returns for ClassDirect.
func isDirectKey(key string) bool {
	return strings.HasPrefix(key, labelDirect+":")
}

// Budget uses the same margin as Auto (playback.StreamBudgetKbpsV3): 80% of
// the lower of the Reading and the learned limit, capped by capKbps. A missing
// measurement is not a zero-speed link.
func Budget(probe *Probe, sample *Sample, limit *Limit, capKbps int) *int {
	kbps := Reading(probe, sample)
	if limit != nil && (kbps == 0 || limit.Kbps < kbps) {
		kbps = limit.Kbps
	}
	if kbps == 0 {
		return nil
	}
	kbps = kbps * 8 / 10
	if capKbps > 0 {
		kbps = min(kbps, capKbps)
	}
	return &kbps
}

// RecoveryThresholdKbps returns the minimum rate required for automatic
// recovery (probe or playback headroom) to lift a constraint at kbps: ceil(1.25 * kbps).
func RecoveryThresholdKbps(kbps int) int {
	if kbps <= 0 {
		return 0
	}
	return (kbps*5 + 3) / 4
}

// RetestAfter returns when an automatic quick probe may next try to clear a
// first-strike learned limit: RetestCooldown after the step-down or after the
// latest probe, whichever is later. It is nil when automatic probes are off, no
// target is known, there is no limit, the limit is past MaxAutoClearStrikes
// (no automatic probe could clear it), or the limit expires first.
func RetestAfter(probe *Probe, limit *Limit, targetKbps int, automatic bool) *time.Time {
	if !automatic || targetKbps <= 0 || limit == nil || limit.Strikes > MaxAutoClearStrikes {
		return nil
	}
	anchor := limit.ObservedAt
	if probe != nil && probe.MeasuredAt.After(anchor) {
		anchor = probe.MeasuredAt
	}
	at := anchor.Add(RetestCooldown)
	if !at.Before(limit.ExpiresAt) {
		return nil
	}
	return &at
}

// ReportProbe stores a device's latest speed test on a connection. A manual
// test clears the playback sample, recording when in sample_cleared_at, and
// when faster than the learned limit clears both the limit and its strike
// history. An automatic test keeps the sample and clears a learned limit at no
// more than MaxAutoClearStrikes (retaining strike history) when it beats the
// limit by at least 25%, or reaches targetKbps, the probe target, while beating
// the limit: a quick test that reaches the target stops there, so it cannot
// show more.
func (s *Store) ReportProbe(ctx context.Context, user int, device, key string, result ProbeResult, targetKbps int) error {
	if s == nil || device == "" || key == "" {
		return nil
	}
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO playback_connections (user_id, device_id, connection_key, probe_kbps, probe_bytes, probe_duration_ms, probe_transport, probe_lower_bound, measured_at, updated_at, sample_cleared_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now(), now(), CASE WHEN $9 THEN now() END)
		ON CONFLICT (user_id, device_id, connection_key) DO UPDATE
		SET probe_kbps = $4, probe_bytes = $5, probe_duration_ms = $6, probe_transport = $7, probe_lower_bound = $8, measured_at = now(), updated_at = now(),
		    limit_kbps = CASE
		        WHEN ($9 AND playback_connections.limit_kbps < $4)
		          OR (NOT $9 AND playback_connections.limit_kbps IS NOT NULL AND playback_connections.limit_strikes <= $11
		              AND ($4 >= (playback_connections.limit_kbps * 5 + 3) / 4
		                   OR ($10::integer > 0 AND $4 >= $10 AND $4 > playback_connections.limit_kbps)))
		        THEN NULL ELSE playback_connections.limit_kbps END,
		    observed_at = CASE
		        WHEN ($9 AND playback_connections.limit_kbps < $4)
		          OR (NOT $9 AND playback_connections.limit_kbps IS NOT NULL AND playback_connections.limit_strikes <= $11
		              AND ($4 >= (playback_connections.limit_kbps * 5 + 3) / 4
		                   OR ($10::integer > 0 AND $4 >= $10 AND $4 > playback_connections.limit_kbps)))
		        THEN NULL ELSE playback_connections.observed_at END,
		    limit_expires_at = CASE
		        WHEN ($9 AND playback_connections.limit_kbps < $4)
		          OR (NOT $9 AND playback_connections.limit_kbps IS NOT NULL AND playback_connections.limit_strikes <= $11
		              AND ($4 >= (playback_connections.limit_kbps * 5 + 3) / 4
		                   OR ($10::integer > 0 AND $4 >= $10 AND $4 > playback_connections.limit_kbps)))
		        THEN NULL ELSE playback_connections.limit_expires_at END,
		    limit_expiry_observed_at = CASE
		        WHEN ($9 AND playback_connections.limit_kbps < $4)
		          OR (NOT $9 AND playback_connections.limit_kbps IS NOT NULL AND playback_connections.limit_strikes <= $11
		              AND ($4 >= (playback_connections.limit_kbps * 5 + 3) / 4
		                   OR ($10::integer > 0 AND $4 >= $10 AND $4 > playback_connections.limit_kbps)))
		        THEN NULL ELSE playback_connections.limit_expiry_observed_at END,
		    limit_strikes = CASE
		        WHEN $9 AND playback_connections.limit_kbps < $4 THEN 0
		        ELSE playback_connections.limit_strikes END,
		    strike_observed_at = CASE
		        WHEN $9 AND playback_connections.limit_kbps < $4 THEN NULL
		        ELSE playback_connections.strike_observed_at END,
		    sample_kbps = CASE WHEN $9 THEN NULL ELSE playback_connections.sample_kbps END,
		    sample_at = CASE WHEN $9 THEN NULL ELSE playback_connections.sample_at END,
		    sample_cleared_at = CASE WHEN $9 THEN now() ELSE playback_connections.sample_cleared_at END`,
		user, device, key, result.Kbps, result.Bytes, result.DurationMS, result.Transport, result.LowerBound, result.Manual,
		targetKbps, MaxAutoClearStrikes)
	return err
}

// ReportPlaybackRecovery applies conservative post-stall playback headroom from
// a clean plan summary. A constraint outgrows it when it predates the clean
// interval and headroom is at least 25% above it. An outgrown active learned
// limit at no more than MaxAutoClearStrikes is cleared (preserving strike
// history). An outgrown sub-target settled probe is replaced with a lower-bound
// reading of headroomKbps measured now, keeping its transport, so recovery never
// lowers the reading the next start plans with. When cleanEndAt is non-zero,
// the clean interval ends at LEAST(now(), cleanEndAt) so delayed summaries
// cannot touch constraints recorded after the summarized playback ended. It
// never writes headroom into the 7-day playback_sample.
func (s *Store) ReportPlaybackRecovery(ctx context.Context, user int, device, key string, headroomKbps int, cleanPlayed time.Duration, targetKbps int, cleanEndAt time.Time) error {
	if s == nil || device == "" || key == "" || headroomKbps < 100 || cleanPlayed < RecoveryMinCleanPlayed {
		return nil
	}
	var endBound *time.Time
	if !cleanEndAt.IsZero() {
		endBound = &cleanEndAt
	}
	// LEAST ignores a NULL $7, so the clean interval starts at
	// LEAST(now(), cleanEndAt) - cleanPlayed, or now() - cleanPlayed without an
	// end bound. Every SET expression reads the row as it was before the update.
	_, err := s.Pool.Exec(ctx, `
		UPDATE playback_connections
		SET limit_kbps = CASE
		        WHEN limit_kbps IS NOT NULL AND observed_at IS NOT NULL
		         AND observed_at <= LEAST(now(), $7::timestamptz) - $5::interval
		         AND $4 >= (limit_kbps * 5 + 3) / 4 AND limit_strikes <= $8
		        THEN NULL ELSE limit_kbps END,
		    observed_at = CASE
		        WHEN limit_kbps IS NOT NULL AND observed_at IS NOT NULL
		         AND observed_at <= LEAST(now(), $7::timestamptz) - $5::interval
		         AND $4 >= (limit_kbps * 5 + 3) / 4 AND limit_strikes <= $8
		        THEN NULL ELSE observed_at END,
		    limit_expires_at = CASE
		        WHEN limit_kbps IS NOT NULL AND observed_at IS NOT NULL
		         AND observed_at <= LEAST(now(), $7::timestamptz) - $5::interval
		         AND $4 >= (limit_kbps * 5 + 3) / 4 AND limit_strikes <= $8
		        THEN NULL ELSE limit_expires_at END,
		    limit_expiry_observed_at = CASE
		        WHEN limit_kbps IS NOT NULL AND observed_at IS NOT NULL
		         AND observed_at <= LEAST(now(), $7::timestamptz) - $5::interval
		         AND $4 >= (limit_kbps * 5 + 3) / 4 AND limit_strikes <= $8
		        THEN NULL ELSE limit_expiry_observed_at END,
		    probe_kbps = CASE
		        WHEN probe_kbps IS NOT NULL AND NOT probe_lower_bound AND measured_at IS NOT NULL
		         AND measured_at <= LEAST(now(), $7::timestamptz) - $5::interval
		         AND ($6 <= 0 OR probe_kbps < $6)
		         AND $4 >= (probe_kbps * 5 + 3) / 4
		        THEN $4 ELSE probe_kbps END,
		    probe_bytes = CASE
		        WHEN probe_kbps IS NOT NULL AND NOT probe_lower_bound AND measured_at IS NOT NULL
		         AND measured_at <= LEAST(now(), $7::timestamptz) - $5::interval
		         AND ($6 <= 0 OR probe_kbps < $6)
		         AND $4 >= (probe_kbps * 5 + 3) / 4
		        THEN NULL ELSE probe_bytes END,
		    probe_duration_ms = CASE
		        WHEN probe_kbps IS NOT NULL AND NOT probe_lower_bound AND measured_at IS NOT NULL
		         AND measured_at <= LEAST(now(), $7::timestamptz) - $5::interval
		         AND ($6 <= 0 OR probe_kbps < $6)
		         AND $4 >= (probe_kbps * 5 + 3) / 4
		        THEN NULL ELSE probe_duration_ms END,
		    probe_lower_bound = CASE
		        WHEN probe_kbps IS NOT NULL AND NOT probe_lower_bound AND measured_at IS NOT NULL
		         AND measured_at <= LEAST(now(), $7::timestamptz) - $5::interval
		         AND ($6 <= 0 OR probe_kbps < $6)
		         AND $4 >= (probe_kbps * 5 + 3) / 4
		        THEN true ELSE probe_lower_bound END,
		    measured_at = CASE
		        WHEN probe_kbps IS NOT NULL AND NOT probe_lower_bound AND measured_at IS NOT NULL
		         AND measured_at <= LEAST(now(), $7::timestamptz) - $5::interval
		         AND ($6 <= 0 OR probe_kbps < $6)
		         AND $4 >= (probe_kbps * 5 + 3) / 4
		        THEN now() ELSE measured_at END,
		    updated_at = now()
		WHERE user_id = $1 AND device_id = $2 AND connection_key = $3
		  AND (
		      (limit_kbps IS NOT NULL AND observed_at IS NOT NULL
		       AND observed_at <= LEAST(now(), $7::timestamptz) - $5::interval
		       AND $4 >= (limit_kbps * 5 + 3) / 4 AND limit_strikes <= $8)
		      OR
		      (probe_kbps IS NOT NULL AND NOT probe_lower_bound AND measured_at IS NOT NULL
		       AND measured_at <= LEAST(now(), $7::timestamptz) - $5::interval
		       AND ($6 <= 0 OR probe_kbps < $6)
		       AND $4 >= (probe_kbps * 5 + 3) / 4)
		  )`,
		user, device, key, headroomKbps, cleanPlayed, targetKbps, endBound, MaxAutoClearStrikes)
	return err
}

// ReportSample keeps the best playback throughput on a connection: kbps
// replaces the kept sample when it is at least as high, or when the kept one
// is older than lifetime, the reading lifetime. observedAt, on the database
// clock, is when the reporting summary arrived: a Test speed that cleared the
// sample after then (sample_cleared_at) refuses the write, so a late or retried
// summary cannot undo it. Automatic probes and playback recovery never set
// sample_cleared_at. A manual test stored by a replica older than the column
// does not set it either, which during a rolling deploy reopens only the
// narrow race of a sample written late over that test. A zero observedAt skips
// the check.
func (s *Store) ReportSample(ctx context.Context, user int, device, key string, kbps int, lifetime time.Duration, observedAt time.Time) error {
	if s == nil || device == "" || key == "" {
		return nil
	}
	var observed *time.Time
	if !observedAt.IsZero() {
		observed = &observedAt
	}
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO playback_connections (user_id, device_id, connection_key, sample_kbps, sample_at, updated_at)
		VALUES ($1, $2, $3, $4, now(), now())
		ON CONFLICT (user_id, device_id, connection_key) DO UPDATE
		SET sample_kbps = EXCLUDED.sample_kbps, sample_at = now(), updated_at = now()
		WHERE (playback_connections.sample_kbps IS NULL
		       OR playback_connections.sample_kbps <= EXCLUDED.sample_kbps
		       OR playback_connections.sample_at <= now() - $5::interval)
		  AND NOT COALESCE(playback_connections.sample_cleared_at > $6::timestamptz, false)`,
		user, device, key, kbps, lifetime, observed)
	return err
}

// AdminConnection is one connection a device used, as the admin device page
// shows it. ID is the opaque connection key the admin reset addresses.
type AdminConnection struct {
	ID             string
	Connection     string
	Probe          *Probe
	PlaybackSample *Sample
	LearnedLimit   *Limit
	PlanSummary    *PlanSummary
}

// List returns a device's retained connections, most recently updated first.
func (s *Store) List(ctx context.Context, user int, device string) ([]AdminConnection, error) {
	return s.list(ctx, user, device, "")
}

// Connection returns a device's retained row for one connection, or nil: its
// readings whatever their age, and its learned limit while unexpired.
func (s *Store) Connection(ctx context.Context, user int, device, key string) (*AdminConnection, error) {
	if s == nil || device == "" || key == "" {
		return nil, nil
	}
	rows, err := s.list(ctx, user, device, key)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

// list reads a device's retained rows, only key's row when key is set.
func (s *Store) list(ctx context.Context, user int, device, key string) ([]AdminConnection, error) {
	result := []AdminConnection{}
	if s == nil {
		return result, nil
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT connection_key, probe_kbps, probe_lower_bound, measured_at, probe_transport,
		       sample_kbps, sample_at,
		       CASE WHEN limit_kbps IS NOT NULL AND observed_at IS NOT NULL
		             AND (CASE WHEN limit_expires_at IS NOT NULL AND limit_expiry_observed_at = observed_at
		                       THEN limit_expires_at > now()
		                       ELSE observed_at > now() - $3::interval END)
		            THEN limit_kbps END,
		       CASE WHEN limit_kbps IS NOT NULL AND observed_at IS NOT NULL
		             AND (CASE WHEN limit_expires_at IS NOT NULL AND limit_expiry_observed_at = observed_at
		                       THEN limit_expires_at > now()
		                       ELSE observed_at > now() - $3::interval END)
		            THEN observed_at END,
		       CASE WHEN limit_kbps IS NOT NULL AND observed_at IS NOT NULL
		             AND (CASE WHEN limit_expires_at IS NOT NULL AND limit_expiry_observed_at = observed_at
		                       THEN limit_expires_at > now()
		                       ELSE observed_at > now() - $3::interval END)
		            THEN CASE WHEN limit_expires_at IS NOT NULL AND limit_expiry_observed_at = observed_at
		                      THEN limit_expires_at
		                      ELSE observed_at + $3::interval END END,
		       limit_strikes, plan_summary
		FROM playback_connections
		WHERE user_id = $1 AND device_id = $2 AND updated_at > now() - $4::interval
		  AND ($5::text = '' OR connection_key = $5)
		ORDER BY updated_at DESC`,
		user, device, TTL, Retention, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r AdminConnection
		var probeKbps, sampleKbps, limitKbps *int
		var lowerBound bool
		var measured, sampled, observed, expires *time.Time
		var transport *string
		var strikes int
		if err := rows.Scan(&r.ID, &probeKbps, &lowerBound, &measured, &transport, &sampleKbps, &sampled, &limitKbps, &observed, &expires, &strikes, &r.PlanSummary); err != nil {
			return nil, err
		}
		r.Connection = r.ID
		if strings.HasPrefix(r.ID, labelRemote+":") {
			r.Connection = labelRemote
		}
		if isDirectKey(r.ID) {
			r.Connection = labelDirect
		}
		if probeKbps != nil && measured != nil && transport != nil {
			r.Probe = &Probe{Kbps: *probeKbps, LowerBound: lowerBound, MeasuredAt: *measured, Transport: *transport}
		}
		if sampleKbps != nil && sampled != nil {
			r.PlaybackSample = &Sample{Kbps: *sampleKbps, MeasuredAt: *sampled}
		}
		if limitKbps != nil && observed != nil && expires != nil {
			r.LearnedLimit = &Limit{Kbps: *limitKbps, ObservedAt: *observed, ExpiresAt: *expires, Strikes: strikes}
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

// PlanSummary is the latest plan_summary route event a device reported on a
// connection, with the server's receipt time.
type PlanSummary struct {
	PlanID      string            `json:"plan_id"`
	ReportedAt  time.Time         `json:"reported_at"`
	Diagnostics map[string]string `json:"diagnostics"`
}

// ReportSummary keeps the newest plan summary; an older one that arrives late
// does not replace it.
func (s *Store) ReportSummary(ctx context.Context, user int, device, key string, summary PlanSummary) error {
	if s == nil || device == "" || key == "" {
		return nil
	}
	body, err := json.Marshal(summary)
	if err != nil {
		return err
	}
	_, err = s.Pool.Exec(ctx, `
		INSERT INTO playback_connections (user_id, device_id, connection_key, plan_summary, summary_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, now())
		ON CONFLICT (user_id, device_id, connection_key) DO UPDATE
		SET plan_summary = $4, summary_at = $5, updated_at = now()
		WHERE playback_connections.summary_at IS NULL OR playback_connections.summary_at <= $5`,
		user, device, key, body, summary.ReportedAt)
	return err
}
