package directconn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

type leaseCommandHook struct {
	process func(redis.Cmder) error
}

func (h leaseCommandHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h leaseCommandHook) ProcessHook(_ redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error { return h.process(cmd) }
}
func (h leaseCommandHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// leaseOp names the Redis script a fake answers.
type leaseOp int

const (
	leaseOther leaseOp = iota
	leaseCensusTouch
	leaseCensusCount
	leaseAcquire
	leaseRenew
	leaseRelease
)

// classifyLease identifies a script command by its key and hash. Script.Run
// sends EVALSHA first, which the fakes answer without a NOSCRIPT fallback.
func classifyLease(cmd *redis.Cmd) leaseOp {
	args := cmd.Args()
	if len(args) < 4 {
		return leaseOther
	}
	switch fmt.Sprint(args[3]) {
	case "silo:api-replicas":
		if fmt.Sprint(args[len(args)-1]) == "touch" {
			return leaseCensusTouch
		}
		return leaseCensusCount
	case engineLeaseKey:
		switch fmt.Sprint(args[1]) {
		case acquireEngineLease.Hash():
			return leaseAcquire
		case renewEngineLease.Hash():
			return leaseRenew
		case releaseEngineLease.Hash():
			return leaseRelease
		}
	}
	return leaseOther
}

func TestEngineLeaseRenewalDeadline(t *testing.T) {
	client := redis.NewClient(&redis.Options{Dialer: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("unexpected network call")
	}})
	t.Cleanup(func() { _ = client.Close() })
	failed := false
	client.AddHook(leaseCommandHook{process: func(cmd redis.Cmder) error {
		if failed {
			return errors.New("redis unavailable")
		}
		switch cmd := cmd.(type) {
		case *redis.Cmd:
			cmd.SetVal(int64(1))
		default:
			t.Fatalf("unexpected command %T", cmd)
		}
		return nil
	}})
	lease := &redisEngineLease{client: client, id: "process"}
	now := time.Now()
	if ok, _, err := lease.acquire(t.Context(), now); err != nil || !ok {
		t.Fatalf("acquire = %v, %v; want true, nil", ok, err)
	}
	failed = true
	if _, err := lease.renew(t.Context(), now.Add(30*time.Second)); err == nil {
		t.Fatal("renew should fail")
	}
	if !lease.held(now.Add(59*time.Second)) || lease.held(now.Add(60*time.Second)) {
		t.Fatal("failed renewal must preserve the lease before 60s and stop at 60s")
	}
	failed = false
	if ok, err := lease.renew(t.Context(), now.Add(60*time.Second)); err != nil || !ok {
		t.Fatalf("renew = %v, %v", ok, err)
	}
	if !lease.held(now.Add(119*time.Second)) || lease.held(now.Add(120*time.Second)) {
		t.Fatal("successful renewal must move the self-stop deadline to 120s")
	}
}

// TestRedisEngineLease runs the lease scripts against miniredis. FastForward
// stands in for the 90-second TTL expiry.
func TestRedisEngineLease(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	ctx := t.Context()
	first := &redisEngineLease{client: client, id: uuid.NewString()}
	second := &redisEngineLease{client: client, id: uuid.NewString()}
	if ok, _, err := first.acquire(ctx, time.Now()); err != nil || !ok {
		t.Fatalf("first acquire = %v, %v", ok, err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		if err := first.release(cleanup, time.Now()); err != nil {
			t.Error(err)
		}
		if err := second.release(cleanup, time.Now()); err != nil {
			t.Error(err)
		}
	})
	assertRedisLeaseOwner(t, ctx, client, first.id)
	if ok, _, err := second.acquire(ctx, time.Now()); err != nil || ok {
		t.Fatalf("second acquire = %v, %v; want false, nil", ok, err)
	}
	ttlBefore, err := client.PTTL(ctx, engineLeaseKey).Result()
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := second.renew(ctx, time.Now()); err != nil || ok {
		t.Fatalf("nonholder renew = %v, %v; want false, nil", ok, err)
	}
	if ttlAfter, err := client.PTTL(ctx, engineLeaseKey).Result(); err != nil || ttlAfter > ttlBefore {
		t.Fatalf("nonholder changed TTL: before %s, after %s, error %v", ttlBefore, ttlAfter, err)
	}
	if err := second.release(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	assertRedisLeaseOwner(t, ctx, client, first.id)
	if ok, err := first.renew(ctx, time.Now()); err != nil || !ok {
		t.Fatalf("holder renew = %v, %v; want true, nil", ok, err)
	}
	if err := first.release(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if exists, err := client.Exists(ctx, engineLeaseKey).Result(); err != nil || exists != 0 {
		t.Fatalf("released key exists = %d, %v", exists, err)
	}
	if ok, _, err := first.acquire(ctx, time.Now()); err != nil || !ok {
		t.Fatalf("reacquire = %v, %v", ok, err)
	}
	mr.FastForward(engineLeaseTTL)
	if ok, _, err := second.acquire(ctx, time.Now()); err != nil || !ok {
		t.Fatalf("acquire after expiry = %v, %v; want true, nil", ok, err)
	}
	assertRedisLeaseOwner(t, ctx, client, second.id)
}

// A renewal pushes the expiry out: a second process is refused until the renewed
// TTL passes, not the original one.
func TestRedisEngineLeaseRenewalExtendsTTL(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	ctx := t.Context()
	holder := &redisEngineLease{client: client, id: uuid.NewString()}
	other := &redisEngineLease{client: client, id: uuid.NewString()}
	if ok, _, err := holder.acquire(ctx, time.Now()); err != nil || !ok {
		t.Fatalf("acquire = %v, %v", ok, err)
	}
	mr.FastForward(60 * time.Second)
	if ok, err := holder.renew(ctx, time.Now()); err != nil || !ok {
		t.Fatalf("renew = %v, %v", ok, err)
	}
	// 120 seconds in: past the original 90-second TTL, inside the renewed one.
	mr.FastForward(60 * time.Second)
	if ok, _, err := other.acquire(ctx, time.Now()); err != nil || ok {
		t.Fatalf("second acquired = %v (err %v) 60s after a renewal; the renewal did not extend the lease", ok, err)
	}
	mr.FastForward(31 * time.Second)
	if ok, _, err := other.acquire(ctx, time.Now()); err != nil || !ok {
		t.Fatalf("second acquire after the renewed TTL = %v, %v; want true", ok, err)
	}
}

// A grant is one stretch of ownership. A confirmed acquisition opens it; an
// attempt that fails, even one whose write applied, opens nothing, so the retry
// that Redis confirms dates the grant. A renewal answered 0 and a release close it.
func TestRedisEngineLeaseGrantIdentity(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	var drop atomic.Bool
	drop.Store(true)
	client.AddHook(lostReplyHook{drop: &drop})
	// Load the script, so the commands reach the hook as EVALSHA.
	if _, err := acquireEngineLease.Load(t.Context(), client).Result(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	l := &redisEngineLease{client: client, id: uuid.NewString()}
	// The write applies and its reply is lost: no grant opens.
	if ok, _, err := l.acquire(ctx, time.Now()); err == nil || ok || l.grant != 0 || !l.grantStart.IsZero() || !l.lastRenew.IsZero() {
		t.Fatalf("acquire with a lost reply = %v, %v, grant %d, start %v; want false, an error, and no grant", ok, err, l.grant, l.grantStart)
	}
	assertRedisLeaseOwner(t, ctx, client, l.id)
	// The retry finds its own value, which counts as a confirmed acquisition.
	drop.Store(false)
	sent := time.Now()
	if ok, _, err := l.acquire(ctx, sent); err != nil || !ok || l.grant != 1 || !l.grantStart.Equal(sent) {
		t.Fatalf("retry = %v, %v, grant %d, start %v; want true, nil, 1, %v", ok, err, l.grant, l.grantStart, sent)
	}
	mr.FastForward(engineLeaseTTL)
	if ok, err := l.renew(ctx, time.Now()); err != nil || ok {
		t.Fatalf("renew after expiry = %v, %v; want false, nil", ok, err)
	}
	if !l.grantStart.IsZero() || !l.lastRenew.IsZero() {
		t.Fatal("a renewal answered 0 left its grant open")
	}
	if ok, _, err := l.acquire(ctx, time.Now()); err != nil || !ok || l.grant != 2 {
		t.Fatalf("reacquire = %v, %v, grant %d; want true, nil, 2", ok, err, l.grant)
	}
}

func assertRedisLeaseOwner(t *testing.T, ctx context.Context, client *redis.Client, want string) {
	t.Helper()
	if got, err := client.Get(ctx, engineLeaseKey).Result(); err != nil || got != want {
		t.Fatalf("lease owner = %q, %v; want %q", got, err, want)
	}
}

// testLeaseIdentity is an identity fragment for the lease scripts that reads one
// test key, "<run_id>:<master_replid>", instead of Redis's INFO: miniredis does
// not answer INFO server, and a test changes the key to stand for a restart or a
// failover. A missing key reports the identity unreadable.
const testLeaseIdentity = `
local run_id, replid
local v = redis.call('GET', 'test:identity')
if v then
  run_id = string.sub(v, 1, 40)
  replid = string.sub(v, 42, 81)
end
`

var (
	testRunID  = strings.Repeat("a", 40)
	testReplID = strings.Repeat("b", 40)
)

// warnCounter counts the Warn records a lease logs.
type warnCounter struct{ n atomic.Int32 }

func (w *warnCounter) Enabled(context.Context, slog.Level) bool { return true }
func (w *warnCounter) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		w.n.Add(1)
	}
	return nil
}
func (w *warnCounter) WithAttrs([]slog.Attr) slog.Handler { return w }
func (w *warnCounter) WithGroup(string) slog.Handler      { return w }

// tombstoneRig is two processes' leases on one miniredis.
type tombstoneRig struct {
	t      *testing.T
	mr     *miniredis.Miniredis
	client *redis.Client
	warns  *warnCounter
}

func newTombstoneRig(t *testing.T) *tombstoneRig {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	rig := &tombstoneRig{t: t, mr: mr, client: client, warns: &warnCounter{}}
	rig.setIdentity(testRunID, testReplID)
	return rig
}

// lease is a process's lease with the test identity fragment.
func (r *tombstoneRig) lease(id string) *redisEngineLease {
	return &redisEngineLease{client: r.client, id: id, identity: testLeaseIdentity, logger: slog.New(r.warns)}
}

func (r *tombstoneRig) setIdentity(run, repl string) {
	r.t.Helper()
	if err := r.mr.Set("test:identity", run+":"+repl); err != nil {
		r.t.Fatal(err)
	}
}

func (r *tombstoneRig) acquire(l *redisEngineLease, now time.Time) (granted, clean bool) {
	r.t.Helper()
	granted, clean, err := l.acquire(r.t.Context(), now)
	if err != nil {
		r.t.Fatalf("acquire: %v", err)
	}
	return granted, clean
}

func (r *tombstoneRig) release(l *redisEngineLease, now time.Time) {
	r.t.Helper()
	if err := l.release(r.t.Context(), now); err != nil {
		r.t.Fatalf("release: %v", err)
	}
}

func (r *tombstoneRig) wantTombstone(step string) {
	r.t.Helper()
	want := "released:" + testRunID + ":" + testReplID
	if got, err := r.mr.Get(engineLeaseKey); err != nil || got != want {
		r.t.Fatalf("%s: lease key = %q, %v; want the tombstone %q", step, got, err, want)
	}
	if ttl := r.mr.TTL(engineLeaseKey); ttl != 600*time.Second {
		r.t.Fatalf("%s: tombstone lifetime = %v, want 600000 ms", step, ttl)
	}
}

func (r *tombstoneRig) wantAbsent(step string) {
	r.t.Helper()
	if r.mr.Exists(engineLeaseKey) {
		got, _ := r.mr.Get(engineLeaseKey)
		r.t.Fatalf("%s: lease key = %q, want it absent", step, got)
	}
}

func (r *tombstoneRig) wantWarns(step string, want int32) {
	r.t.Helper()
	if got := r.warns.n.Load(); got != want {
		r.t.Fatalf("%s: Warn records = %d, want %d", step, got, want)
	}
}

// A clean release leaves a tombstone that binds the release to this Redis
// instance. The next acquirer replaces it with a clean grant while the identity
// is unchanged; every other case is a cold grant. The sequences run on the real
// scripts in real time, with explicit now values and FastForward for Redis
// lifetimes: miniredis serves over loopback, which a synctest bubble avoids.
func TestLeaseTombstoneSequences(t *testing.T) {
	base := time.Now()
	hold := engineLeaseTTL + time.Second
	t.Run("a release after the hold, identity unchanged, is clean", func(t *testing.T) {
		rig := newTombstoneRig(t)
		a, b := rig.lease("node-a:1"), rig.lease("node-b:2")
		rig.acquire(a, base)
		rig.release(a, base.Add(hold))
		rig.wantTombstone("after the release")
		if granted, clean := rig.acquire(b, base.Add(hold)); !granted || !clean {
			t.Fatalf("second acquire = granted %v, clean %v; want a clean grant", granted, clean)
		}
		rig.wantWarns("clean sequence", 0)
	})
	t.Run("a release inside the hold deletes the key", func(t *testing.T) {
		rig := newTombstoneRig(t)
		a := rig.lease("node-a:1")
		rig.acquire(a, base)
		rig.release(a, base.Add(30*time.Second))
		rig.wantAbsent("release at 30 s")
	})
	t.Run("a changed run_id makes the next grant cold", func(t *testing.T) {
		rig := newTombstoneRig(t)
		a, b := rig.lease("node-a:1"), rig.lease("node-b:2")
		rig.acquire(a, base)
		rig.release(a, base.Add(hold))
		rig.setIdentity(strings.Repeat("c", 40), testReplID)
		if granted, clean := rig.acquire(b, base.Add(hold)); !granted || clean {
			t.Fatalf("acquire after a restart = granted %v, clean %v; want a cold grant", granted, clean)
		}
	})
	t.Run("a changed master_replid makes the next grant cold", func(t *testing.T) {
		rig := newTombstoneRig(t)
		a, b := rig.lease("node-a:1"), rig.lease("node-b:2")
		rig.acquire(a, base)
		rig.release(a, base.Add(hold))
		rig.setIdentity(testRunID, strings.Repeat("c", 40))
		if granted, clean := rig.acquire(b, base.Add(hold)); !granted || clean {
			t.Fatalf("acquire after a failover = granted %v, clean %v; want a cold grant", granted, clean)
		}
	})
	t.Run("an unreadable identity at release deletes the key and warns", func(t *testing.T) {
		rig := newTombstoneRig(t)
		a := rig.lease("node-a:1")
		rig.acquire(a, base)
		rig.mr.Del("test:identity")
		rig.release(a, base.Add(hold))
		rig.wantAbsent("release with no identity")
		rig.wantWarns("release with no identity", 1)
	})
	t.Run("a tombstone with an unreadable identity at acquire is cold and warns", func(t *testing.T) {
		rig := newTombstoneRig(t)
		b := rig.lease("node-b:2")
		if err := rig.mr.Set(engineLeaseKey, "released:"+testRunID+":"+testReplID); err != nil {
			t.Fatal(err)
		}
		rig.mr.Del("test:identity")
		if granted, clean := rig.acquire(b, base); !granted || clean {
			t.Fatalf("acquire = granted %v, clean %v; want a cold grant", granted, clean)
		}
		rig.wantWarns("acquire with no identity", 1)
	})
	t.Run("a value that only starts with released: is a holder", func(t *testing.T) {
		rig := newTombstoneRig(t)
		b := rig.lease("node-b:2")
		if err := rig.mr.Set(engineLeaseKey, "released:"+uuid.NewString()); err != nil {
			t.Fatal(err)
		}
		if granted, _ := rig.acquire(b, base); granted {
			t.Fatal("acquire replaced a presence ID that starts with released:")
		}
	})
	t.Run("a clean grant released at once leaves a tombstone", func(t *testing.T) {
		rig := newTombstoneRig(t)
		a, b := rig.lease("node-a:1"), rig.lease("node-b:2")
		rig.acquire(a, base)
		rig.release(a, base.Add(hold))
		if _, clean := rig.acquire(b, base.Add(hold)); !clean {
			t.Fatal("fixture: the second grant is not clean")
		}
		rig.release(b, base.Add(hold))
		rig.wantTombstone("clean grant released at once")
	})
	t.Run("a release by a process that no longer holds the key writes nothing", func(t *testing.T) {
		rig := newTombstoneRig(t)
		a := rig.lease("node-a:1")
		rig.acquire(a, base)
		if err := rig.mr.Set(engineLeaseKey, "node-b:2"); err != nil {
			t.Fatal(err)
		}
		rig.release(a, base.Add(hold))
		if got, _ := rig.mr.Get(engineLeaseKey); got != "node-b:2" {
			t.Fatalf("lease key after a release by a non-holder = %q, want node-b:2", got)
		}
	})
}

// An acquire whose reply is lost leaves the write applied but no grant open, so
// the process's release deletes the key rather than leaving a tombstone.
func TestLeaseTombstoneLostAcquireReply(t *testing.T) {
	base := time.Now()
	hold := engineLeaseTTL + time.Second
	t.Run("an acquire whose reply was lost opens no grant, so its release deletes", func(t *testing.T) {
		mr := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = client.Close() })
		var drop atomic.Bool
		drop.Store(true)
		client.AddHook(lostReplyHook{drop: &drop})
		// Load the production script, so the command reaches the hook as EVALSHA.
		if _, err := acquireEngineLease.Load(t.Context(), client).Result(); err != nil {
			t.Fatal(err)
		}
		a := &redisEngineLease{client: client, id: "node-a:1"}
		if granted, _, err := a.acquire(t.Context(), base); err == nil || granted {
			t.Fatalf("acquire with a lost reply = %v, %v; want an error and no grant", granted, err)
		}
		if got, _ := mr.Get(engineLeaseKey); got != "node-a:1" {
			t.Fatalf("lease key after the applied write = %q, want node-a:1", got)
		}
		drop.Store(false)
		if err := a.release(t.Context(), base.Add(hold)); err != nil {
			t.Fatal(err)
		}
		if mr.Exists(engineLeaseKey) {
			got, _ := mr.Get(engineLeaseKey)
			t.Fatalf("lease key after the release = %q, want it absent: no grant was open", got)
		}
		b := &redisEngineLease{client: client, id: "node-b:2"}
		if granted, clean, err := b.acquire(t.Context(), base.Add(hold)); err != nil || !granted || clean {
			t.Fatalf("next acquire = %v, %v, %v; want a cold grant", granted, clean, err)
		}
	})
}

// A Redis that refuses INFO, as an ACL may, leaves the identity unreadable: the
// release deletes and the acquire is cold, each with one Warn record.
func TestLeaseTombstoneRefusedInfo(t *testing.T) {
	base := time.Now()
	hold := engineLeaseTTL + time.Second
	t.Run("the production fragment on a Redis that refuses INFO", func(t *testing.T) {
		// miniredis answers INFO server with an error, which redis.pcall returns
		// as an error table: the path an ACL refusal of INFO takes.
		mr := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = client.Close() })
		warns := &warnCounter{}
		a := &redisEngineLease{client: client, id: "node-a:1", logger: slog.New(warns)}
		b := &redisEngineLease{client: client, id: "node-b:2", logger: slog.New(warns)}
		if granted, clean, err := a.acquire(t.Context(), base); err != nil || !granted || clean {
			t.Fatalf("acquire over an absent key = %v, %v, %v; want a cold grant", granted, clean, err)
		}
		if err := a.release(t.Context(), base.Add(hold)); err != nil {
			t.Fatalf("release after the hold: %v", err)
		}
		if mr.Exists(engineLeaseKey) {
			t.Fatal("a release with an unreadable identity left the key")
		}
		if warns.n.Load() != 1 {
			t.Fatalf("Warn records after the release = %d, want 1", warns.n.Load())
		}
		if err := mr.Set(engineLeaseKey, "released:"+testRunID+":"+testReplID); err != nil {
			t.Fatal(err)
		}
		if granted, clean, err := b.acquire(t.Context(), base.Add(hold)); err != nil || !granted || clean {
			t.Fatalf("acquire over a tombstone = %v, %v, %v; want a cold grant", granted, clean, err)
		}
		if warns.n.Load() != 2 {
			t.Fatalf("Warn records after the acquire = %d, want 2", warns.n.Load())
		}
	})
}

// The gate reads a clean grant as available from the first update, and keeps
// reading it so across renewals. A cold grant waits the hold; a renewal that
// completes after the grant's own deadline reopens the grant, and a reopened
// grant is cold. The hooked client makes no network call, so this test runs in a
// synctest bubble.
func TestCleanGrantOpensTheGateAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var acquireResult atomic.Int64
		client := redis.NewClient(&redis.Options{Dialer: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("unexpected network call")
		}})
		t.Cleanup(func() { _ = client.Close() })
		client.AddHook(leaseCommandHook{process: func(cmd redis.Cmder) error {
			c, ok := cmd.(*redis.Cmd)
			if !ok {
				t.Fatalf("unexpected command %T", cmd)
			}
			if classifyLease(c) == leaseAcquire {
				c.SetVal(acquireResult.Load())
				return nil
			}
			c.SetVal(int64(1))
			return nil
		}})
		newMonitor := func(result int64) *replicaMonitor {
			acquireResult.Store(result)
			return newReplicaMonitor(&censusStub{count: 1}, &redisEngineLease{client: client, id: "p"}, slog.New(slog.DiscardHandler))
		}
		wantGate := func(step string, m *replicaMonitor, available bool, reason string) {
			t.Helper()
			if g := m.snapshot(); g.Available != available || g.Reason != reason {
				t.Fatalf("%s: gate = %+v, want available %v reason %q", step, g, available, reason)
			}
		}
		sleep := func(d time.Duration) {
			time.Sleep(d) //nolint:forbidigo // Fake clock inside the synctest bubble: no wall time passes.
		}
		const pending = "replica_lease_pending"

		clean := newMonitor(acquireClean)
		clean.update(t.Context())
		wantGate("clean, first update", clean, true, "")
		sleep(30 * time.Second)
		clean.update(t.Context())
		wantGate("clean, renewal at 30 s", clean, true, "")
		// Renewals stay inside the 60 s self-stop, as the 30 s census keeps them.
		sleep(50 * time.Second)
		clean.update(t.Context())
		wantGate("clean, renewal at 80 s", clean, true, "")
		sleep(50 * time.Second)
		clean.update(t.Context())
		wantGate("clean, renewal past 90 s", clean, true, "")
		// No update for longer than the self-stop: the next renewal completes
		// after the grant's deadline and reopens it, cold.
		sleep(61 * time.Second)
		clean.update(t.Context())
		wantGate("clean, late renewal reopens the grant", clean, false, pending)

		cold := newMonitor(acquireCold)
		cold.update(t.Context())
		wantGate("cold, first update", cold, false, pending)
		sleep(30 * time.Second)
		cold.update(t.Context())
		wantGate("cold, renewal at 30 s", cold, false, pending)
		sleep(30 * time.Second)
		cold.update(t.Context())
		wantGate("cold, renewal at 60 s", cold, false, pending)
		sleep(29*time.Second + 999*time.Millisecond)
		wantGate("cold, just before 90 s", cold, false, pending)
		sleep(time.Millisecond)
		wantGate("cold, at 90 s", cold, true, "")
	})
}
