package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// Every API process shares PostgreSQL, including installations without
// Redis. A single lease keeps live admission, player replacement and all
// source, server and account limits under the same locks as a local tune.
// Viewer records and media bytes stay out of the database.
//
// The database hands the lease to another server liveLeaseTTL after the
// owner's last renewal at the earliest. The owner stops liveLeaseAge after
// that renewal began, by its own clock, whatever it heard since: what is
// left is for its feeds to close. Within liveLeaseAge a renewal that fails
// or takes too long changes nothing. It is tried again every liveLeaseRetry.
//
// With live channels off the lease rests: no server holds or renews it. An
// administrator's request that needs one server for all, such as a source's
// refresh and the reads of its job, takes it for liveLeaseLinger, which
// outlasts any such job.
const (
	liveLeaseTTL     = 30 * time.Second
	liveLeaseAge     = 20 * time.Second
	liveLeaseRefresh = 5 * time.Second
	liveLeaseRetry   = time.Second
	liveLeaseTimeout = 2 * time.Second
	liveLeaseLinger  = 10 * time.Minute
)

type liveOwner struct {
	id    string
	peer  string // empty only for the local owner
	until time.Time
}

type liveCoordinator struct {
	part       *liveHubPart
	admissions *pgxpool.Pool
	events     *tv.Events
	local      string
	origin     string
	secret     func() string
	client     *http.Client
	owner      atomic.Pointer[liveOwner]
	done       chan struct{}
	// silence is peerSilence, but for a test.
	silence time.Duration
	// fault says what keeps this server from playing live channels, when
	// something does. Set before the lease worker starts.
	fault string

	// resting is set while the lease rests on this server, and until a claim
	// from rest has ended (tend). A reader that asks for the owner as well
	// loads resting first: the owner is stored before resting is cleared.
	resting atomic.Bool
	// needed is when the lease was last needed, in Unix nanoseconds.
	needed atomic.Int64
	// asks hands the lease worker a request that waits for the lease, and
	// changed tells it to look again at whether there is a use for one.
	asks    chan chan struct{}
	changed chan struct{}

	// Touched only by the lease worker: draining is set while feeds that
	// had to stop are still closing, stored while the database may hold
	// rows of this server.
	draining, stored bool
}

func newLiveCoordinator(deps Dependencies, core *liveTV) *liveCoordinator {
	origin, fault := strings.TrimSpace(os.Getenv("SILO_PEER_URL")), ""
	if origin != "" && !livePeerOrigin(origin) {
		fault = "SILO_PEER_URL is not an HTTP or HTTPS origin"
	}
	return &liveCoordinator{
		part: core.hubPart, events: core.Events, local: core.Owners.OwnerID(), origin: origin, fault: fault,
		asks: make(chan chan struct{}), changed: make(chan struct{}, 1),
		secret: func() string {
			if cfg := deps.CurrentConfig(); cfg != nil {
				return cfg.Auth.JWTSecret
			}
			return ""
		},
		client: &http.Client{
			// The direct hop carries viewer credentials and media. Never
			// send them to an environment proxy or follow a redirect.
			Transport: &http.Transport{
				DialContext:        (&net.Dialer{Timeout: liveLeaseTimeout, KeepAlive: 30 * time.Second}).DialContext,
				DisableCompression: true, MaxIdleConnsPerHost: 64, IdleConnTimeout: time.Minute,
				TLSHandshakeTimeout: 5 * time.Second,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func livePeerOrigin(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" &&
		u.User == nil && strings.TrimSuffix(raw, "/") == u.Scheme+"://"+u.Host
}

// current never waits on PostgreSQL or a peer. Its deadline uses the start
// of the successful query on the local monotonic clock, so a slow reply
// cannot buy more time.
func (c *liveCoordinator) current() *liveOwner {
	owner := c.owner.Load()
	if owner == nil || !time.Now().Before(owner.until) {
		return nil
	}
	return owner
}

// lease is the owner for a request that needs one. A lease at rest is
// claimed first, for which the request waits.
func (c *liveCoordinator) lease(ctx context.Context) *liveOwner {
	c.needed.Store(time.Now().UnixNano())
	resting := c.resting.Load()
	if owner := c.current(); owner != nil || !resting {
		return owner
	}
	bounded, cancel := context.WithTimeout(ctx, liveLeaseTimeout)
	defer cancel()
	claimed := make(chan struct{})
	select {
	case c.asks <- claimed:
		select {
		case <-claimed:
		case <-bounded.Done():
		}
	case <-c.done:
	case <-bounded.Done():
	}
	return c.current()
}

// atRest reports that no server is known to hold the lease, and none needs to.
func (c *liveCoordinator) atRest() bool { return c.resting.Load() && c.current() == nil }

// inUse reports whether there is a use for the lease: live channels are on,
// or a request needed it within liveLeaseLinger. Turning live channels off
// leaves the sessions that run as long to end by their own access checks.
func (c *liveCoordinator) inUse(ctx context.Context) bool {
	if c.part.settings.LiveEnabled(ctx) {
		c.needed.Store(time.Now().UnixNano())
		return true
	}
	return time.Since(time.Unix(0, c.needed.Load())) < liveLeaseLinger
}

// mayOwn reports whether this server may hold the lease. While live
// channels are on, a server that cannot play them leaves the lease to those
// that can, and follows. Alone it takes it, for the administration that
// needs no channel to play.
func (c *liveCoordinator) mayOwn(ctx context.Context) bool {
	return c.fault == "" || c.origin == "" || !c.part.settings.LiveEnabled(ctx)
}

// nudge makes the lease worker look now at whether the lease has a use.
func (c *liveCoordinator) nudge() {
	if c == nil {
		return
	}
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

// liveLeaseHeldError refuses a claim because another process holds the lease
// and one of the two has no address the other could use.
type liveLeaseHeldError struct {
	left time.Duration
	// alone says neither has: most often this server before a restart.
	alone bool
}

func (e *liveLeaseHeldError) Error() string {
	if e.alone {
		return fmt.Sprintf("another process holds live TV for %d more seconds: this server before it restarted, "+
			"or another API server, and several API servers each need a direct SILO_PEER_URL", int(math.Ceil(e.left.Seconds())))
	}
	return "live TV on multiple API servers requires a direct SILO_PEER_URL on each replica"
}

// claim is the only way to gain or renew ownership. A peer never removes
// an unreachable owner's row. It can only replace it after database expiry.
//
// An error with an owner says who holds the lease all the same: another
// server, whose id is empty when it could not be read. An error without one
// says nothing of the lease.
func (c *liveCoordinator) claim(ctx context.Context) (*liveOwner, error) {
	began := time.Now()
	if c.origin != "" && !livePeerOrigin(c.origin) {
		return nil, errors.New(c.fault)
	}
	c.stored = true
	if c.origin != "" {
		if err := c.registerPeer(ctx); err != nil {
			return nil, err
		}
	}
	// A transient read failure must not leave the cluster with an owner
	// that can renew the lease but cannot start any sessions.
	if err := c.part.loadInstallation(ctx); err != nil {
		return nil, err
	}
	o := &liveOwner{until: began.Add(liveLeaseAge)}
	err := pgx.ErrNoRows
	if c.mayOwn(ctx) {
		err = c.part.db.QueryRow(ctx, `INSERT INTO tv_live_coordinator (owner_id, peer_url, expires_at)
			VALUES ($1, $2, clock_timestamp() + $3 * interval '1 second')
			ON CONFLICT (singleton) DO UPDATE SET owner_id = EXCLUDED.owner_id, peer_url = EXCLUDED.peer_url,
				expires_at = clock_timestamp() + $3 * interval '1 second'
			WHERE tv_live_coordinator.owner_id = EXCLUDED.owner_id OR tv_live_coordinator.expires_at <= clock_timestamp()
			RETURNING owner_id`, c.local, c.origin, liveLeaseTTL.Seconds()).Scan(&o.id)
	}
	switch {
	case err == nil:
		return o, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, err
	}
	var remaining float64
	err = c.part.db.QueryRow(ctx, `SELECT owner_id, peer_url, extract(epoch FROM expires_at - clock_timestamp())::float8
		FROM tv_live_coordinator WHERE singleton`).Scan(&o.id, &o.peer, &remaining)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errors.New("no server that can play live channels holds live TV")
	}
	if err != nil {
		return o, err
	}
	left := time.Duration(remaining * float64(time.Second))
	if !livePeerOrigin(o.peer) || c.origin == "" {
		return o, &liveLeaseHeldError{left: left, alone: o.peer == "" && c.origin == ""}
	}
	o.until = began.Add(min(liveLeaseAge, left-(liveLeaseTTL-liveLeaseAge)))
	if !time.Now().Before(o.until) {
		return o, livetv.ErrCoordination
	}
	// Confirm this origin reaches the owner before advertising live channels.
	_, err = c.control(ctx, o, liveControl{})
	return o, err
}

func (c *liveCoordinator) start(ctx context.Context) {
	_ = c.part.hub.Suspend(ctx)
	if c.origin != "" {
		// Without it, live channels start nowhere from this server, and
		// library playback counts its own streams alone.
		if err := c.startAdmissions(ctx); err != nil {
			slog.ErrorContext(ctx, "live TV could not start shared stream admission", "component", "tv", "error", err)
		}
	}
	c.done = make(chan struct{})
	last := c.tend(ctx, nil)
	go func() {
		defer close(c.done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(c.nextRefresh(last)):
				last = c.tend(ctx, last)
			case <-c.changed:
				last = c.tend(ctx, last)
			case claimed := <-c.asks:
				if c.current() == nil {
					last = c.tend(ctx, last)
				}
				close(claimed)
			}
		}
	}()
}

// tend renews the lease while it has a use, and otherwise lets it rest,
// which costs no statement for as long as it does.
func (c *liveCoordinator) tend(ctx context.Context, last error) error {
	if c.inUse(ctx) {
		err := c.tryRefresh(ctx, last)
		c.resting.Store(false)
		return err
	}
	if c.resting.Load() {
		return nil
	}
	// Set before the lease goes, as it is cleared after one is claimed: a
	// request that comes in between waits for this worker (lease).
	c.resting.Store(true)
	err := c.letGo(ctx)
	if err != nil {
		c.resting.Store(false)
	}
	return err
}

// letGo ends what plays here and gives the lease back.
func (c *liveCoordinator) letGo(ctx context.Context) error {
	c.owner.Store(nil)
	if err := c.suspend(ctx); err != nil {
		return err
	}
	if c.stored {
		if err := c.release(ctx); err != nil {
			return err
		}
		c.stored = false
	}
	return nil
}

// tryRefresh refreshes and logs a change for the worse or the better, once.
func (c *liveCoordinator) tryRefresh(ctx context.Context, last error) error {
	before := c.owner.Load()
	err := c.refresh(ctx)
	owner := c.current()
	lapsed := before != nil && !time.Now().Before(before.until)
	if err == nil && (lapsed || (before == nil && last != nil)) {
		// Live channels had left every lineup and are back. Told apart from
		// this worker, which has a lease to renew in time.
		go c.events.AvailabilityChanged(ctx)
	}
	switch {
	case ctx.Err() != nil:
	case err == nil && last != nil:
		slog.InfoContext(ctx, "live TV ownership is confirmed again", "component", "tv")
	case err != nil && last == nil && owner != nil:
		slog.WarnContext(ctx, "live TV ownership could not be confirmed; live channels go on while it is tried again", "component", "tv",
			"seconds_left", int(time.Until(owner.until).Seconds()), "error", err)
	case err != nil && last == nil:
		slog.WarnContext(ctx, "live TV owner unavailable", "component", "tv", "error", err)
	}
	return err
}

// nextRefresh is how long to wait before the next refresh: soon after one
// that failed, unless it failed for a reason a second does not change, and
// never past the moment this server must stop its feeds.
func (c *liveCoordinator) nextRefresh(last error) time.Duration {
	wait := liveLeaseRefresh
	if held, ok := errors.AsType[*liveLeaseHeldError](last); ok {
		wait = min(wait, max(held.left, liveLeaseRetry))
	} else if last != nil && c.fault == "" {
		wait = liveLeaseRetry
	}
	if owner := c.owner.Load(); owner != nil && owner.id == c.local {
		wait = min(wait, time.Until(owner.until))
	}
	return max(wait, 0)
}

// refresh renews what this server knows of the lease. What an earlier
// refresh learned holds until its own deadline: a database that is slow or
// gone for a moment stops nobody's channel, and no other server can claim
// the lease meanwhile. Two things end it sooner: the deadline, and a lease
// that names another server. The owner then loses admission before its feeds
// stop, and must have drained them before it may claim again.
func (c *liveCoordinator) refresh(ctx context.Context) error {
	old := c.owner.Load()
	mine := old != nil && old.id == c.local
	yield := mine && !c.mayOwn(ctx)
	if c.draining || yield || (mine && c.current() == nil) {
		if err := c.lose(ctx); err != nil {
			return err
		}
		old, mine = nil, false
	}
	if yield {
		if err := c.release(ctx); err != nil {
			return err
		}
	}
	deadline := time.Now().Add(liveLeaseTimeout)
	if mine && old.until.Before(deadline) {
		// An attempt must not hold up the stop.
		deadline = old.until
	}
	bounded, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	next, err := c.claim(bounded)
	if err == nil && !time.Now().Before(next.until) {
		err = livetv.ErrCoordination
	}
	taken := next != nil && next.id != c.local
	switch {
	case mine && (taken || (err != nil && c.current() == nil)):
		if drainErr := c.lose(ctx); drainErr != nil {
			return errors.Join(err, drainErr)
		}
	case err != nil && c.current() != nil && (!taken || next.id == old.id || next.id == ""):
		return err
	}
	if err != nil {
		c.owner.Store(nil)
		return err
	}
	if next.id == c.local && !mine {
		c.part.hub.Resume()
	}
	c.owner.Store(next)
	return nil
}

// lose gives up admission, then stops the feeds and waits for them.
func (c *liveCoordinator) lose(ctx context.Context) error {
	if c.owner.Swap(nil) != nil {
		slog.WarnContext(ctx, "this server no longer holds live TV; its live viewers are stopped", "component", "tv")
	}
	return c.suspend(ctx)
}

func (c *liveCoordinator) suspend(ctx context.Context) error {
	stop, cancel := context.WithTimeout(ctx, liveLeaseTTL-liveLeaseAge)
	defer cancel()
	err := c.part.hub.Suspend(stop)
	c.draining = err != nil
	return err
}

// shutdown joins the lease worker before the hub is closed permanently.
// Only a fully drained hub can release early.
func (c *liveCoordinator) shutdown(ctx context.Context) error {
	defer c.client.CloseIdleConnections()
	c.owner.Store(nil)
	if c.done != nil {
		select {
		case <-c.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		c.owner.Store(nil)
	}
	return nil
}

func (c *liveCoordinator) release(ctx context.Context) error {
	bounded, cancel := context.WithTimeout(ctx, liveLeaseTimeout)
	defer cancel()
	_, err := c.part.db.Exec(bounded, `WITH unregistered AS (DELETE FROM tv_live_peers WHERE owner_id = $1)
		DELETE FROM tv_live_coordinator WHERE owner_id = $1`, c.local)
	return err
}
