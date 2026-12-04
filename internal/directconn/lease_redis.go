package directconn

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

const engineLeaseKey = "silo:direct:engine-lease"

const (
	engineLeaseTTL      = 90 * time.Second
	engineLeaseSelfStop = 60 * time.Second
)

// The lease key holds a holder's presence ID while the lease is held, and a
// tombstone, released:<run_id>:<master_replid>, after a clean release. run_id and
// master_replid are the 40 hexadecimal characters INFO server and INFO
// replication report, so a tombstone binds the release to the Redis instance:
// after a restart or a failover the identity differs and the next grant is cold.
// tombstoneLifetime is how long a tombstone stays on the lease key.
const tombstoneLifetime = 10 * time.Minute

// Results of the acquire script.
const (
	acquireHeld           = 0 // another holder, or a value that is not a tombstone of ours
	acquireCold           = 1 // granted; the former holder may still be serving
	acquireClean          = 2 // granted over a tombstone of this Redis instance
	acquireColdNoIdentity = 3 // granted over a tombstone; the identity read failed
)

// Results of the release script.
const (
	releaseNotOurs           = 0 // the key holds another value; nothing written
	releaseDeleted           = 1 // plain delete
	releaseTombstoned        = 2 // tombstone written
	releaseDeletedNoIdentity = 3 // deleted because the identity read failed
)

// productionIdentity sets run_id and replid from Redis, or leaves them nil when
// either read fails or is not 40 hexadecimal characters. redis.pcall returns an
// error as a table, so a refused INFO (an ACL) reads as unreadable, not as an
// error of the script. A lease built with another fragment, as the tests do,
// builds its own scripts.
const productionIdentity = `
local run_id, replid
local server = redis.pcall('INFO', 'server')
local replication = redis.pcall('INFO', 'replication')
if type(server) == 'string' and type(replication) == 'string' then
  local r = string.match(server, 'run_id:([0-9a-f]+)')
  local m = string.match(replication, 'master_replid:([0-9a-f]+)')
  if r and m and #r == 40 and #m == 40 then
    run_id, replid = r, m
  end
end
`

// acquireScript writes this process's value when the key is free and refreshes
// the TTL when the key already holds it, so a retry after a lost reply to an
// applied write succeeds instead of reading its own value as contention. A
// tombstone is replaced; the result says whether its identity is this Redis
// instance's. The key is read before any identity read.
func acquireScript(identity string) string {
	return `
local owner = redis.call('GET', KEYS[1])
if owner == ARGV[1] then
  redis.call('PEXPIRE', KEYS[1], ARGV[2])
  return 1
end
if owner == false then
  redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
  return 1
end
local tomb_run, tomb_repl = string.match(owner, '^released:([0-9a-f]+):([0-9a-f]+)$')
if not tomb_run or #tomb_run ~= 40 or #tomb_repl ~= 40 then
  return 0
end
` + identity + `
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
if run_id == nil then
  return 3
end
if run_id == tomb_run and replid == tomb_repl then
  return 2
end
return 1
`
}

// releaseScript removes this process's value, or, when the caller says the
// release is eligible, leaves a tombstone with the given lifetime. An unreadable
// identity deletes the key instead. A key that holds another value is left
// alone.
func releaseScript(identity string) string {
	return `
if redis.call('GET', KEYS[1]) ~= ARGV[1] then
  return 0
end
if ARGV[2] ~= '1' then
  redis.call('DEL', KEYS[1])
  return 1
end
` + identity + `
if run_id == nil then
  redis.call('DEL', KEYS[1])
  return 3
end
redis.call('SET', KEYS[1], 'released:' .. run_id .. ':' .. replid, 'PX', ARGV[3])
return 2
`
}

var acquireEngineLease = redis.NewScript(acquireScript(productionIdentity))

var renewEngineLease = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('PEXPIRE', KEYS[1], ARGV[2])
end
return 0
`)

var releaseEngineLease = redis.NewScript(releaseScript(productionIdentity))

// redisEngineLease is one process's claim on engineLeaseKey. A grant is one
// stretch of ownership: a confirmed acquisition opens it, and a renewal answered
// 0, a release, or a renewal that completes after the grant's own deadline ends
// it, so the next success is a new grant even for the same process. An attempt
// that fails, even if its write applied, opens nothing: the retry is idempotent
// and opens the grant when Redis confirms it.
type redisEngineLease struct {
	client *redis.Client
	id     string
	logger *slog.Logger
	// identity is the Lua that sets run_id and replid for the scripts. Empty
	// means production: read them from Redis. A lease with another fragment
	// builds its own scripts, which tests use.
	identity string
	own      *leaseScripts
	// lastRenew is when the last acquisition or renewal that succeeded was sent;
	// zero when no grant is active.
	lastRenew time.Time
	// grant counts grants opened; grantStart is when the open grant's acquisition
	// was sent, which Redis confirmed after any write by the former holder's key
	// loss. grantStart is zero when no grant is open.
	grant      uint64
	grantStart time.Time
	// clean is set when the open grant began over a tombstone of this Redis
	// instance: the former holder released after its own engine had closed, so no
	// hold applies. open and reset clear it.
	clean bool
}

type leaseScripts struct{ acquire, release *redis.Script }

func (l *redisEngineLease) scripts() (acquire, release *redis.Script) {
	if l.identity == "" {
		return acquireEngineLease, releaseEngineLease
	}
	if l.own == nil {
		l.own = &leaseScripts{acquire: redis.NewScript(acquireScript(l.identity)), release: redis.NewScript(releaseScript(l.identity))}
	}
	return l.own.acquire, l.own.release
}

func (l *redisEngineLease) log() *slog.Logger {
	if l.logger != nil {
		return l.logger
	}
	return slog.Default()
}

// acquire opens a grant when Redis confirms the acquisition. The grant's hold
// counts from now, the moment this call was sent: an earlier attempt that failed
// says nothing about when the former holder lost the key. It reports whether the
// grant is clean: it replaced a tombstone of this Redis instance, so the former
// holder is gone and the hold does not apply.
func (l *redisEngineLease) acquire(ctx context.Context, now time.Time) (granted, clean bool, err error) {
	acquire, _ := l.scripts()
	result, err := acquire.Run(ctx, l.client, []string{engineLeaseKey}, l.id, engineLeaseTTL.Milliseconds()).Int()
	if err != nil {
		return false, false, fmt.Errorf("acquire direct engine lease: %w", err)
	}
	if result == acquireHeld {
		return false, false, nil
	}
	l.open(now)
	l.clean = result == acquireClean
	if result == acquireColdNoIdentity {
		l.log().WarnContext(ctx, "direct connections: engine lease identity unreadable; every start waits the hold because Redis refused the identity read", "component", "directconn")
	}
	return true, l.clean, nil
}

// open starts a grant whose acquisition or renewal was sent at now. A grant that
// opens this way is cold; acquire marks a clean one after it.
func (l *redisEngineLease) open(now time.Time) {
	l.grant++
	l.grantStart = now
	l.lastRenew = now
	l.clean = false
}

func (l *redisEngineLease) renew(ctx context.Context, now time.Time) (bool, error) {
	result, err := renewEngineLease.Run(ctx, l.client, []string{engineLeaseKey}, l.id, engineLeaseTTL.Milliseconds()).Int()
	if err != nil {
		return false, fmt.Errorf("renew direct engine lease: %w", err)
	}
	if result == 1 {
		l.lastRenew = now
		return true, nil
	}
	l.reset()
	return false, nil
}

// release gives the lease up. When the open grant is clean, or has lasted
// engineLeaseTTL on this process's own clock, the former holder of the key
// cannot still be serving, so the key becomes a tombstone that lets the next
// holder skip the hold; otherwise, and with no open grant, the key is deleted.
// Eligibility is decided before the grant is reset. The release script writes
// nothing when the key holds another value.
func (l *redisEngineLease) release(ctx context.Context, now time.Time) error {
	eligible := !l.grantStart.IsZero() && (l.clean || now.Sub(l.grantStart) >= engineLeaseTTL)
	l.reset()
	_, release := l.scripts()
	flag := 0
	if eligible {
		flag = 1
	}
	result, err := release.Run(ctx, l.client, []string{engineLeaseKey}, l.id, flag, tombstoneLifetime.Milliseconds()).Int()
	if err != nil {
		return fmt.Errorf("release direct engine lease: %w", err)
	}
	if result == releaseDeletedNoIdentity {
		l.log().WarnContext(ctx, "direct connections: engine lease identity unreadable; every start waits the hold because Redis refused the identity read", "component", "directconn")
	}
	return nil
}

// reset ends the open grant.
func (l *redisEngineLease) reset() {
	l.lastRenew = time.Time{}
	l.grantStart = time.Time{}
	l.clean = false
}

func (l *redisEngineLease) held(now time.Time) bool {
	return !l.lastRenew.IsZero() && now.Sub(l.lastRenew) < engineLeaseSelfStop
}
