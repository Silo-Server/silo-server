package autoscan

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

// suppressor debounces repeated reports of the same observed change. A claim
// is keyed by (folder ID, reported path), matching the scanqueue dedup
// granularity so two distinct paths under one library folder are never
// collapsed into a single claim, and it records the path's observed state.
//
// The window drops a report only when the path still looks exactly as it did
// at the live claim: a duplicate delivery of a change that a scan has already
// been queued for. A report that observes a different state (the file was
// deleted, or its size or modification time changed since the claim) claims
// again and scans.
type suppressor interface {
	// ShouldScan tries to claim a different or unfinished observation with a
	// pending claim. Only a confirmed match suppresses a report.
	ShouldScan(ctx context.Context, claim suppressClaim, ttl time.Duration) bool
	// Confirm marks the claims still owned by this enqueue as covered.
	Confirm(ctx context.Context, claims []suppressClaim) error
}

type suppressClaim struct {
	key, state, pending string
	skipWait            bool
}

type RedisSuppressor struct {
	client *redis.Client
	wait   func(context.Context) error
}

// NewRedisSuppressor shares one client across polling and webhook delivery.
// Confirmation must bound socket I/O even when the Redis URL has no read timeout.
func NewRedisSuppressor(cfg config.RedisConfig) (*RedisSuppressor, error) {
	client, err := cache.NewDeadlineRedisClientForRole(cfg, "api")
	if err != nil {
		return nil, err
	}
	return &RedisSuppressor{client: client, wait: waitForEnqueue}, nil
}

func (s *RedisSuppressor) Close() error {
	return cache.CloseRedisClient(s.client)
}

// Allow a concurrent enqueue to finish, but never drop a retry just because
// another node started work. Bound the wait even if the owner disappears.
func waitForEnqueue(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(100 * time.Millisecond):
		return nil
	}
}

// Older nodes wrote bare states before enqueue. Only the queued: prefix
// proves that a matching state was covered. A matching pending claim gets
// one recheck. A changed file always proceeds immediately.
var claimStateScript = redis.NewScript(`
local current = redis.call('GET', KEYS[1])
if current == 'queued:' .. ARGV[1] then
  return 'covered'
end
-- If the claim changed during the wait, still scan but leave the newer
-- observation alone. Confirmation only succeeds for our own pending ID.
if ARGV[5] ~= '' and current ~= ARGV[5] then
  return 'scan'
end
local prefix = 'pending:' .. ARGV[1] .. ':'
if ARGV[4] == '0' and current and string.sub(current, 1, #prefix) == prefix then
  return current
end
redis.call('SET', KEYS[1], prefix .. ARGV[2], 'PX', ARGV[3])
return 'scan'
`)

func (s *RedisSuppressor) ShouldScan(ctx context.Context, claim suppressClaim, ttl time.Duration) bool {
	if s == nil || s.client == nil || ttl <= 0 {
		return true
	}
	keys := []string{suppressRedisKey(claim.key)}
	try := func(skipWait bool, expected string) (string, error) {
		return claimStateScript.Run(ctx, s.client, keys, claim.state, claim.pending, max(ttl.Milliseconds(), 1), skipWait, expected).Text()
	}
	result, err := try(claim.skipWait, "")
	if err == nil && strings.HasPrefix(result, "pending:") && s.wait(ctx) == nil {
		result, err = try(true, result)
	}
	return err != nil || result != "covered" // Redis failures must not block scans.
}

// A late completion must neither replace a newer observation nor restart the
// window. A failed enqueue needs no cleanup: pending claims never suppress.
const confirmStateScript = `
if redis.call('GET', KEYS[1]) == 'pending:' .. ARGV[2] .. ':' .. ARGV[1] then
  return redis.call('SET', KEYS[1], 'queued:' .. ARGV[2], 'KEEPTTL')
end
return 0
`

func (s *RedisSuppressor) Confirm(ctx context.Context, claims []suppressClaim) error {
	if s == nil || s.client == nil {
		return nil
	}
	_, err := s.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for _, claim := range claims {
			pipe.Eval(ctx, confirmStateScript, []string{suppressRedisKey(claim.key)}, claim.pending, claim.state)
		}
		return nil
	})
	return err
}

// suppressKeyPrefix keeps the claims under the server's silo: namespace, so a
// Redis user limited to ~silo:* can write them.
const suppressKeyPrefix = "silo:autoscan:scanned:"

func suppressRedisKey(key string) string { return suppressKeyPrefix + key }

// stateAbsent is the observed state of a path that does not exist.
const stateAbsent = "absent"

// stateUnobserved is recorded for a report that cannot be debounced (a
// directory, or a path that could not be inspected). No observation produces
// it, so it replaces any earlier claim on the path and the next debounceable
// report of that path always claims again.
const stateUnobserved = "unobserved"

// observePathState returns the debounce state of a local path and whether a
// repeated report of it may be debounced at all. A missing path is "absent";
// a regular file is identified by its size and modification time to the
// microsecond, as "file:<size>:<mtimeUs>". A delete, or a change of either,
// reads as a new state. A replacement with the same size and the same
// microsecond modification time reads as the same state, so a repeat report of
// it inside the window is dropped: the scan it would queue also decides change
// by size and microsecond modification time (internal/scanner).
//
// Anything else is never debounced. A directory's own metadata does not
// change when a file deeper in its tree does, so a repeated directory report
// cannot be told apart from a new change below it; such reports always claim
// and the scan queue's run reuse and follow-up absorb bursts. The same holds
// for a path whose state could not be inspected.
func observePathState(path string) (string, bool) {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return stateAbsent, true
	case err != nil:
		return "", false
	case info.Mode().IsRegular():
		return fmt.Sprintf("file:%d:%d", info.Size(), models.NormalizeFileModifiedAt(info.ModTime()).UnixMicro()), true
	default:
		return "", false
	}
}
