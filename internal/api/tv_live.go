package api

import (
	"context"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/channellogo"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// liveTV is the live core as the API holds it: its parts, assembled, and the
// one service that is the API's own.
//
// Each part of the live core comes from a file of its own
// (tv_live_<part>.go) that registers a liveTVPart from an init function
// (docs/architecture/tv-live-contract.md, "Ownership and shutdown").
type liveTV struct {
	livetv.Parts
	// ViewerSessions is what the session routes call: Parts.Sessions with
	// the viewer filled in from the request.
	ViewerSessions apiv2.TVLiveService
	// PerformanceAdmin is how channels arrive and play, for administrators.
	PerformanceAdmin apiv2.AdminTVPerformanceService
	// Settings reads the TV settings, for a part that needs a number from
	// them (the window, the limits). It is stored's.
	Settings func(context.Context) (tv.Settings, error)
	stored   *liveSettings
	// viewers resolves a request's scope as the router's gates do; nil
	// without a user store.
	viewers apimw.ViewerResolver
	// Events publishes tv.session_ended, tv.source_updated and
	// tv.capacity_changed. Nil publishes nothing, and its methods accept
	// that.
	Events *tv.Events

	// The lifetime of every service belongs to this core, including when
	// a router builds it without starting background work.
	hubPart              *liveHubPart
	guideStart           liveTVGuideStart
	sourcesPart          liveSourcesPart
	stopHLS              func(context.Context) error
	logos, programImages *channellogo.Service
	programImagesPart    *programImagesPart
	coordinator          *liveCoordinator
	// fetchLimiter counts each session's delivery requests (admitFetch); nil
	// on a server without a rate limiter.
	fetchLimiter ratelimit.RateLimiter

	// running is the context the parts were started under; it ends when
	// the server does. Nil until startLiveTV.
	running context.Context //nolint:containedctx // the started core's lifetime, read by work it starts later
	// onLiveEnabled are what parts registered with OnLiveEnabled.
	onLiveMu      sync.Mutex
	onLiveEnabled []func(context.Context)
	// onWritten are what parts registered with OnSettingsWritten.
	onWritten []func(context.Context)

	// built lists the parts whose Build succeeded, in registration order:
	// the ones to start and, at shutdown, to close.
	built []liveTVPart
	// started is set once every built part's Start has succeeded. Until
	// then, and for good in a router that starts nothing, live channels are
	// not ready.
	started atomic.Bool
	// turnedOn are the channels turned on whose guide rows the worker
	// (turnedOnWorker) has yet to ask for; wake tells it there are some.
	turnedOnMu sync.Mutex
	turnedOn   keptTurnedOn
	wake       chan struct{}
	// turnedOnRetry is the first wait before the worker reads the live
	// setting again after a read failed; it doubles up to a minute.
	turnedOnRetry time.Duration
	// turnedOnRecheck is how often the worker reads the live setting again
	// while it keeps channels with live channels off: another API server
	// may take the write that turns them on, and that wakes no worker
	// here. A minute when zero.
	turnedOnRecheck time.Duration
	// rechecking is set while a recheck is waiting.
	rechecking atomic.Bool
}

// keptTurnedOn is what the worker has yet to hand the guide part, within
// livetv.MaxTurnedOnKept channel ids.
type keptTurnedOn struct {
	ids     map[string]struct{}
	sources map[string]struct{}
	all     bool
}

func (k *keptTurnedOn) empty() bool { return len(k.ids) == 0 && len(k.sources) == 0 && !k.all }

// add keeps turned: its channels, or past the bound, their source, or
// failing one, every channel.
func (k *keptTurnedOn) add(turned livetv.TurnedOn) {
	if k.all {
		return
	}
	if turned.All {
		*k = keptTurnedOn{all: true}
		return
	}
	for _, source := range turned.Sources {
		k.keepSource(source)
	}
	if turned.Source != "" {
		if _, kept := k.sources[turned.Source]; kept {
			return
		}
	}
	fresh := 0
	for _, id := range turned.ChannelIDs {
		if _, kept := k.ids[id]; !kept {
			fresh++
		}
	}
	if len(k.ids)+fresh > livetv.MaxTurnedOnKept {
		if turned.Source == "" {
			*k = keptTurnedOn{all: true}
			return
		}
		k.keepSource(turned.Source)
		return
	}
	if k.ids == nil {
		k.ids = make(map[string]struct{}, len(turned.ChannelIDs))
	}
	for _, id := range turned.ChannelIDs {
		k.ids[id] = struct{}{}
	}
}

func (k *keptTurnedOn) keepSource(source string) {
	if k.sources == nil {
		k.sources = map[string]struct{}{}
	}
	k.sources[source] = struct{}{}
}

// take is what was kept, as the guide part is told of it.
func (k *keptTurnedOn) take() livetv.TurnedOn {
	turned := livetv.TurnedOn{All: k.all}
	if !k.all {
		turned.ChannelIDs = slices.Sorted(maps.Keys(k.ids))
		turned.Sources = slices.Sorted(maps.Keys(k.sources))
	}
	*k = keptTurnedOn{}
	return turned
}

// liveTVPart is one part of the live core. The parts are built in no
// particular order, and they depend on each other in a circle (sessions
// issue grants; delivery reads sessions), so the rule is:
//
//   - Build makes the part's own members and sets them on core. It may keep
//     core, and reads a neighbor's member through it only later, when it
//     serves a call. It must not read a neighbor while it builds, start a
//     goroutine, open a connection or touch the disk. A part that cannot be
//     built at all (a required setting is missing) returns an error: its
//     members are left out and the other parts stay.
//   - Start runs once every part is built, so every member that will exist
//     does. It starts what runs in the background: a reaper, a sweeper, a
//     schedule. It may also keep a neighbor's member here instead of
//     reading it on each call. A neighbor that is nil here is a part that
//     is not in this build: the part starts what it can without it and
//     returns nil. An error is for a failure of its own; a part whose Start
//     failed is not closed.
//   - Close ends what Start began and waits for it. It runs when the server
//     shuts down. The hub stops before the packager and history drains last.
//
// A part serving a call whose neighbor is nil answers
// livetv.ErrNotAvailable.
type liveTVPart struct {
	// Name is the part's file name without its prefix: "hub", "sources".
	Name  string
	Build func(deps Dependencies, core *liveTV) error
	Start func(ctx context.Context, core *liveTV) error
	Close func(ctx context.Context, core *liveTV) error
	// The hub stops viewers and feeds before the packager closes and
	// before the server waits for outstanding guide jobs.
	CloseFirst bool
	// CloseLast closes the part after every other: one that keeps what the
	// others end at shutdown (the live history).
	CloseLast bool
}

var liveTVParts []liveTVPart

// registerLiveTVPart adds a part. Parts call it from an init function.
func registerLiveTVPart(part liveTVPart) { liveTVParts = append(liveTVParts, part) }

// liveTVCloseTimeout bounds the shutdown of all parts together.
const liveTVCloseTimeout = 20 * time.Second

// buildLiveTV builds every registered part into one core, around the job
// runner it is given, which it always is: a part's handler may start a job
// in a router that never starts its parts. It starts nothing: see
// startLiveTV.
func buildLiveTV(jobs livetv.Jobs, deps Dependencies, settings *tv.SettingsReader, events *tv.Events, viewers apimw.ViewerResolver) *liveTV {
	core := &liveTV{Events: events, viewers: viewers, wake: make(chan struct{}, 1)}
	core.Jobs = jobs
	core.ChannelsTurnedOn = core.channelsTurnedOn
	if deps.DB != nil {
		core.Credentials = liveCredentials{deps.DB}
	}
	core.GuideRequests = &livetv.GuideRequests{Admin: func() livetv.GuideAdmin { return core.GuideAdmin },
		Context: func() context.Context {
			core.onLiveMu.Lock()
			defer core.onLiveMu.Unlock()
			return core.running
		}}
	core.LiveEnabled = func(context.Context) (bool, error) { return false, nil }
	if settings != nil {
		core.stored = &liveSettings{read: settings.Settings}
		core.Settings = core.stored.Settings
		core.LiveEnabled = func(ctx context.Context) (bool, error) {
			s, err := core.Settings(ctx)
			return liveSwitchedOn(s), err
		}
	}
	for _, part := range liveTVParts {
		if part.Build != nil {
			parts, viewer := core.Parts, core.ViewerSessions
			if err := part.Build(deps, core); err != nil {
				// What the part set before it failed goes with it, and it
				// is neither started nor closed.
				core.Parts, core.ViewerSessions = parts, viewer
				slog.Error("a part of live TV channels could not be built and is left out", "component", "tv", "part", part.Name, "error", err)
				continue
			}
		}
		core.built = append(core.built, part)
	}
	if core.hubPart != nil && deps.DB != nil && core.ViewerReady() {
		core.coordinator = newLiveCoordinator(deps, core)
	}
	return core
}

// startLiveTV owns shutdown. The hub closes its streams before the rest of
// the core drains. Only then may another API process acquire its lease.
func startLiveTV(ctx context.Context, core *liveTV) (done <-chan struct{}) {
	jobs := core.Jobs
	var started []liveTVPart
	var failed []string
	for _, part := range core.built {
		if part.Start != nil {
			if err := part.Start(ctx, core); err != nil {
				// Its members are in the core and half alive: live channels
				// stay not ready rather than fail one viewer at a time.
				failed = append(failed, part.Name)
				slog.ErrorContext(ctx, "a part of live TV channels did not start; live channels are not offered", "component", "tv", "part", part.Name, "error", err)
				continue
			}
		}
		started = append(started, part)
	}
	core.onLiveMu.Lock()
	core.running = ctx //nolint:fatcontext // kept once, for work the settings write starts later
	core.onLiveMu.Unlock()
	if c := core.coordinator; c != nil {
		// Administration, and what other servers ask of this one, need the
		// lease worker whatever became of a part that plays channels.
		if len(failed) > 0 && c.fault == "" {
			c.fault = "a part of it did not start on this server (" + strings.Join(failed, ", ") + ")"
		}
		c.start(ctx)
		if c.origin != "" && c.part.playback != nil {
			c.part.playback.SetAcquireAccount(c.acquireForLibrary)
		}
	}
	core.started.Store(len(failed) == 0)
	worker := make(chan struct{})
	go func() {
		defer close(worker)
		core.turnedOnWorker(ctx)
	}()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		<-ctx.Done()
		core.started.Store(false)
		closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), liveTVCloseTimeout)
		defer cancel()
		slices.Reverse(started)
		closePart := func(part liveTVPart) {
			if part.Close == nil {
				return
			}
			if err := part.Close(closing, core); err != nil {
				slog.WarnContext(closing, "a part of live TV channels did not shut down cleanly", "component", "tv", "part", part.Name, "error", err)
			}
		}
		for _, part := range started {
			if part.CloseFirst {
				closePart(part)
			}
		}
		select {
		case <-worker:
		case <-closing.Done():
		}
		if jobs != nil {
			_ = jobs.Close(closing)
		}
		for _, last := range []bool{false, true} {
			for _, part := range started {
				if !part.CloseFirst && part.CloseLast == last {
					closePart(part)
				}
			}
		}
	}()
	return closed
}

// The live core of the process. A server builds one router, and with it one
// core; a second router built in the same process (tests do this) gets the
// same core and starts nothing again.
var (
	liveTVProcess sync.Mutex
	// liveTVUntil is the application context's Done channel the core was
	// started under: a router of another application (a second test server
	// in one process) starts its own.
	liveTVUntil     <-chan struct{}
	liveTVOfProcess *liveTV
)

// liveTVFor is the live core for a router: the process's one, built and
// started on first use, when the server has an application context that can
// end; and a fresh one that is built and never started, so never ready, for
// a router made without one or with one that never ends (a test's
// context.Background): such a core could not be shut down, and sharing it
// would hand one test's dependencies to the next.
func liveTVFor(deps Dependencies, settings *tv.SettingsReader, events *tv.Events, viewers apimw.ViewerResolver) *liveTV {
	if deps.AppContext == nil || deps.AppContext.Done() == nil {
		return buildLiveTV(livetv.NewMemoryJobs(context.Background()), deps, settings, events, viewers)
	}
	until := deps.AppContext.Done()
	liveTVProcess.Lock()
	defer liveTVProcess.Unlock()
	if liveTVOfProcess != nil && liveTVUntil == until {
		return liveTVOfProcess
	}
	core := buildLiveTV(livetv.NewMemoryJobs(deps.AppContext), deps, settings, events, viewers)
	done := startLiveTV(deps.AppContext, core)
	if deps.RegisterShutdownWork != nil {
		deps.RegisterShutdownWork(done)
	}
	liveTVUntil, liveTVOfProcess = until, core
	if missing := core.Missing(); len(missing) > 0 {
		slog.InfoContext(deps.AppContext, "live TV channels are not offered: parts are missing from this build", "component", "tv", "missing", missing)
	}
	return core
}

// ready reports that a viewer can watch a live channel on this server. It
// reads memory only and never waits, so a part may call it on every lineup
// read and every fetch (the session part's Access does). It holds when the
// parts have started and the server is not shutting down, every part
// between a source and a player is there (livetv.Parts.ViewerReady), the
// session routes have their service, and a current lease identifies a
// local or reachable peer owner, or will as soon as a request needs one.
func (c *liveTV) ready() bool {
	if c == nil || !c.started.Load() || c.ViewerSessions == nil || !c.ViewerReady() {
		return false
	}
	return c.coordinator == nil || c.coordinator.resting.Load() || c.coordinator.current() != nil
}

// install gives the live routes their services.
func (c *liveTV) install(v2 *apiv2.Dependencies) {
	// Even when a component failed to start, owner-only jobs must go
	// through the coordinator so they cannot run on a second replica.
	if c.coordinator != nil && c.running != nil {
		v2.ForwardTVLive = c.coordinator.forward
		if v2.RateLimit != nil {
			v2.RateLimit = c.coordinator.limitIngress(v2.RateLimit)
		}
	}
	if c.ViewerSessions != nil {
		v2.TVLive = c.ViewerSessions
	}
	if c.SourceAdmin != nil {
		v2.AdminTVSources = c.SourceAdmin
	}
	if c.GuideAdmin != nil {
		v2.AdminTVGuide = c.GuideAdmin
	}
	if c.StreamAdmin != nil {
		v2.AdminTVStreams = c.StreamAdmin
	}
	if c.PerformanceAdmin != nil {
		v2.AdminTVPerformance = c.PerformanceAdmin
	}
	if c.Jobs != nil {
		v2.AdminTVJobs = c.Jobs
	}
	if c.HistoryReader != nil {
		v2.AdminTVLiveHistory = c.HistoryReader
	}
	// The delivery routes are registered whatever is in the build; they
	// answer "not available" until a delivery part has set Parts.Delivery,
	// which is read on each request.
	v2.TVLiveDelivery = func() http.Handler {
		if c.Delivery == nil {
			return nil
		}
		return c.Delivery
	}
	if c.Grants != nil {
		v2.TVLiveFetch = c.admitFetch
	}
}

// liveCredentials is livetv.Credentials over the API key table: a key is
// good for as long as its row exists, is its account's and that account is
// enabled, as for any request made with it.
type liveCredentials struct{ db *pgxpool.Pool }

func (c liveCredentials) APIKeyActive(ctx context.Context, userID int, keyID int64) (bool, error) {
	var active bool
	err := c.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM api_keys k JOIN users u ON u.id = k.user_id
		WHERE k.id = $1 AND k.user_id = $2 AND u.enabled)`, keyID, userID).Scan(&active)
	return active, err
}

// OnLiveEnabled registers work to run when an administrator turns live
// channels on: tv.live_enabled with tv.enabled, whichever of the two the
// settings write changed. A part registers from Build or Start what must
// not wait for its next scheduled pass: the source part its refresh of
// sources whose addresses are missing.
//
// Each registered function runs on a goroutine of its own, with a context
// that ends when the server does, once per turning on, and only on the
// server that took the settings write and only once its parts have started.
// It is a prompt, not the only trigger: a part keeps its scheduled pass,
// which is what covers a write another server took and a server that
// started with the switch already on.
func (c *liveTV) OnLiveEnabled(run func(ctx context.Context)) {
	c.onLiveMu.Lock()
	defer c.onLiveMu.Unlock()
	c.onLiveEnabled = append(c.onLiveEnabled, run)
}

// OnSettingsWritten registers what is told of every TV settings write on
// this server, after its commit and before it answers, so that a part
// keeping the settings in memory reads them back and the next request sees
// them. It runs on the request's goroutine, outside the write's
// transaction, and may read the table under a bound of its own. It is told
// as well when another server says it turned TV or live channels on or off.
// A part keeps reading them all the same: that is what covers every other
// write another server took.
func (c *liveTV) OnSettingsWritten(told func(context.Context)) {
	c.onLiveMu.Lock()
	defer c.onLiveMu.Unlock()
	c.onWritten = append(c.onWritten, told)
}

// settingsWritten is what the settings write calls (TVSettingsHandler.
// SetSettingsWritten).
func (c *liveTV) settingsWritten(ctx context.Context) {
	if c == nil {
		return
	}
	if c.stored != nil {
		c.stored.expire()
	}
	c.onLiveMu.Lock()
	registered := slices.Clone(c.onWritten)
	c.onLiveMu.Unlock()
	for _, told := range registered {
		told(ctx)
	}
}

// liveTurnedOn is what the settings write calls (TVSettingsHandler.
// SetLiveTurnedOn). It returns at once.
func (c *liveTV) liveTurnedOn(context.Context) {
	if c == nil || !c.started.Load() {
		return
	}
	c.onLiveMu.Lock()
	registered, running := slices.Clone(c.onLiveEnabled), c.running
	c.onLiveMu.Unlock()
	for _, run := range registered {
		go run(running)
	}
	// Channels turned on while live channels were off are handed on now.
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// channelsTurnedOn is Parts.ChannelsTurnedOn, what an edit that turned
// channels on calls (editTurnedOn, and the source part's switch of many
// channels). It returns at once: the channels join those the worker has
// yet to hand the guide part. Scheduled channels among them are no guide's
// and are passed over there.
func (c *liveTV) channelsTurnedOn(_ context.Context, turned livetv.TurnedOn) {
	if c == nil || (len(turned.ChannelIDs) == 0 && len(turned.Sources) == 0 && !turned.All) || !c.started.Load() {
		return
	}
	c.turnedOnMu.Lock()
	c.turnedOn.add(turned)
	c.turnedOnMu.Unlock()
	c.wakeTurnedOn()
}

// editTurnedOn is what a channel edit tells of the channels it turned on
// (TVAdminHandler.SetLiveChannelsTurnedOn).
func (c *liveTV) editTurnedOn(ctx context.Context, channelIDs []string) {
	c.channelsTurnedOn(ctx, livetv.TurnedOn{ChannelIDs: channelIDs})
}

// recheckTurnedOn wakes the worker again after turnedOnRecheck, once,
// while it keeps channels with live channels off.
func (c *liveTV) recheckTurnedOn() {
	if !c.rechecking.CompareAndSwap(false, true) {
		return
	}
	wait := c.turnedOnRecheck
	if wait <= 0 {
		wait = time.Minute
	}
	time.AfterFunc(wait, func() {
		c.rechecking.Store(false)
		c.wakeTurnedOn()
	})
}

func (c *liveTV) wakeTurnedOn() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// turnedOnWorker hands the guide part the channels turned on, one batch at
// a time, all that waited folded into one, until ctx ends. While live
// channels are off it keeps them for when they are turned on
// (liveTurnedOn wakes it), so their guide refreshes are asked for then and
// not at the guide's own schedule hours later; a wake meanwhile costs one
// read of the setting. It reads the setting again every turnedOnRecheck
// while it keeps channels, since live channels may be turned on through
// another API server. A read that fails is tried again after a wait.
func (c *liveTV) turnedOnWorker(ctx context.Context) {
	first := c.turnedOnRetry
	if first <= 0 {
		first = time.Second
	}
	retry := first
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
		}
		c.turnedOnMu.Lock()
		empty := c.turnedOn.empty()
		c.turnedOnMu.Unlock()
		if empty || c.GuideAdmin == nil {
			continue
		}
		on, err := c.LiveEnabled(ctx)
		if err != nil {
			time.AfterFunc(retry, c.wakeTurnedOn)
			retry = min(2*retry, time.Minute)
			continue
		}
		retry = first
		if !on {
			c.recheckTurnedOn()
			continue
		}
		c.turnedOnMu.Lock()
		turned := c.turnedOn.take()
		c.turnedOnMu.Unlock()
		c.GuideAdmin.ChannelsTurnedOn(ctx, turned)
	}
}

// LiveStreams counts the live TV sessions an account has running, and how
// many of them it is charged a transcode for, for the playback admission
// that counts an account's streams of every kind
// (docs/architecture/tv-live-contract.md, "Admission and channel switches").
// Both are 0 with no session part in the build.
func (c *liveTV) LiveStreams(ctx context.Context, userID int) (streams, transcodes int, err error) {
	if c == nil || c.SessionStore == nil {
		return 0, 0, nil
	}
	return c.SessionStore.CountAccount(ctx, userID)
}

func (c *liveTV) endFor(ctx context.Context, filter livetv.SessionFilter, reason livetv.EndReason) error {
	ctx = context.WithoutCancel(ctx)
	if c.coordinator != nil {
		if c.coordinator.atRest() {
			return nil // no channel plays while live channels are off
		}
		o := c.coordinator.current()
		if o == nil {
			return livetv.ErrCoordination
		}
		if o.id != c.coordinator.local {
			bounded, cancel := context.WithTimeout(ctx, liveLeaseTimeout)
			defer cancel()
			_, err := c.coordinator.control(bounded, o, liveControl{
				UserID: filter.UserID, LoginSessionID: filter.LoginSessionID, ProfileID: filter.ProfileID, Reason: reason,
			})
			return err
		}
	}
	_, err := c.Sessions.EndFor(ctx, filter, reason)
	return err
}

// EndUser ends every live session of an account whose login sessions were
// all revoked: an administrator signed it out everywhere, disabled or
// deleted it, its password was reset, or its sign-in provider withdrew it.
func (c *liveTV) EndUser(ctx context.Context, userID int) {
	if c == nil || c.Sessions == nil || userID <= 0 {
		return
	}
	if err := c.endFor(ctx, livetv.SessionFilter{UserID: userID}, livetv.EndSignedOut); err != nil {
		slog.WarnContext(ctx, "live TV sessions of a signed-out account were not ended; each ends within seconds as its player fetches, unless an API key that is still good started it", "component", "tv", "error", err)
	}
}

// WithLiveSessionsEnded wraps the server's hook for "every login session of
// this account was revoked" so that the account's live TV sessions end with
// them. The server wraps its hook once, where it makes it (cmd/silo), so
// every caller of the hook is covered: the admin routes, the password
// reset, and the sign-in provider's re-check.
func WithLiveSessionsEnded(inner func(ctx context.Context, userID int)) func(ctx context.Context, userID int) {
	return func(ctx context.Context, userID int) {
		if inner != nil {
			inner(ctx, userID)
		}
		liveTVProcess.Lock()
		core := liveTVOfProcess
		liveTVProcess.Unlock()
		core.EndUser(ctx, userID)
	}
}

// EndLoginSession ends the live sessions started under a login session that
// has ended: a sign-out, a revocation by an administrator, a deleted device.
// It is what the server calls from each of those places (liveSessionEnder in
// router.go); with no session part in the build it does nothing.
func (c *liveTV) EndLoginSession(ctx context.Context, userID int, loginSessionID string) {
	if c == nil || c.Sessions == nil || loginSessionID == "" {
		return
	}
	if err := c.endFor(ctx, livetv.SessionFilter{UserID: userID, LoginSessionID: loginSessionID}, livetv.EndSignedOut); err != nil {
		slog.WarnContext(ctx, "live TV sessions of an ended login session were not ended; each ends within seconds as its player fetches", "component", "tv", "error", err)
	}
}

// EndProfile ends the live sessions of a profile that was deleted or whose
// access changed in a way no later fetch may survive.
func (c *liveTV) EndProfile(ctx context.Context, userID int, profileID string, reason livetv.EndReason) {
	if c == nil || c.Sessions == nil || profileID == "" {
		return
	}
	if err := c.endFor(ctx, livetv.SessionFilter{UserID: userID, ProfileID: profileID}, reason); err != nil {
		slog.WarnContext(ctx, "live TV sessions of a profile were not ended; each ends within seconds as its player fetches", "component", "tv", "error", err)
	}
}

// liveSessionEnder is the server's one hook for "this login session or
// profile is over": it does what the direct-connection revoker did and then
// ends the live sessions of the same login session or profile. The router
// puts it where the revoker was, so a sign-out, an administrator's
// revocation of one login session and a profile delete all reach it. The
// revocation of all of an account's login sessions at once goes through
// another hook: WithLiveSessionsEnded.
type liveSessionEnder struct {
	inner handlers.DirectRevoker
	live  atomic.Pointer[liveTV]
}

func (e *liveSessionEnder) RevokeSession(ctx context.Context, userID int, sessionID string) {
	if e.inner != nil {
		e.inner.RevokeSession(ctx, userID, sessionID)
	}
	e.live.Load().EndLoginSession(ctx, userID, sessionID)
}

// RevokeSessions keeps direct connections on the account's single batch
// withdrawal and ends only the live streams of the signed-out sessions.
func (e *liveSessionEnder) RevokeSessions(ctx context.Context, userID int, sessionIDs []string) {
	if e.inner != nil {
		e.inner.RevokeSessions(ctx, userID, sessionIDs)
	}
	live := e.live.Load()
	for _, id := range sessionIDs {
		if ctx.Err() != nil {
			return
		}
		live.EndLoginSession(ctx, userID, id)
	}
}

// RevokeProfileDevice ends no live session: forgetting a device leaves its
// login session signed in, and a live session belongs to the login session.
func (e *liveSessionEnder) RevokeProfileDevice(ctx context.Context, userID int, deviceID, profileID string) {
	if e.inner != nil {
		e.inner.RevokeProfileDevice(ctx, userID, deviceID, profileID)
	}
}

func (e *liveSessionEnder) RevokeProfile(ctx context.Context, userID int, profileID string) {
	if e.inner != nil {
		e.inner.RevokeProfile(ctx, userID, profileID)
	}
	e.live.Load().EndProfile(ctx, userID, profileID, livetv.EndProfileChange)
}
