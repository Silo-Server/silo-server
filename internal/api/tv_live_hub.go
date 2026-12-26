package api

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/diagnostics"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hub"
	"github.com/Silo-Server/silo-server/internal/livetv/session"
	"github.com/Silo-Server/silo-server/internal/livetv/sourcestore"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// The hub and sessions part of the live core: the hub, the in-memory
// claims and session records of a single server, the session service and
// its reaper, the account limits over playback's, and the access check the
// lineup answers. It also makes playback's admission count live sessions,
// and the lineup leave live channels out while they are not offered
// (docs/architecture/tv-live-contract.md).
func init() {
	registerLiveTVPart(liveTVPart{Name: "hub", Build: buildLiveTVHub, Start: startLiveTVHub, Close: closeLiveTVHub, CloseFirst: true})
}

// liveHubPart is the part as one core holds it.
type liveHubPart struct {
	db           *pgxpool.Pool
	playback     *playback.SessionManager
	hub          *hub.Hub
	sessions     *session.Service
	store        *session.Store
	settings     *session.Settings
	cues         tv.CueHub // nil without a realtime hub
	installation atomic.Pointer[string]

	// Set by Start.
	restoreOffered func()
}

func buildLiveTVHub(deps Dependencies, core *liveTV) error {
	if core.Settings == nil {
		return errors.New("the TV settings cannot be read")
	}
	part := &liveHubPart{db: deps.DB, playback: deps.SessionMgr, settings: session.NewSettings(core.Settings, 0)}
	if deps.EventsHub != nil {
		part.cues = deps.EventsHub
	}
	// A settings write on this server reads the table back before it
	// answers, so the next request sees it; one on another server arrives
	// with its cue or with the refresher (liveSettings). A read-back that
	// fails wakes the refresher, which tries again at once.
	core.OnSettingsWritten(func(ctx context.Context) {
		if _, err := part.settings.Refresh(ctx); err != nil {
			slog.WarnContext(ctx, "the TV settings could not be read back after a write; this server keeps its previous value until the next read",
				"component", "tv", "error", err)
		}
		core.coordinator.nudge()
	})
	owners := hub.NewOwners()
	store := session.NewStore(nil)
	part.store = store
	var capacity func(context.Context)
	if core.Events != nil {
		capacity = core.Events.CapacityChanged
	}
	var mayConvert func(context.Context, livetv.StreamInfo, livetv.RenditionPlan) error
	if deps.DB != nil {
		mayConvert = liveMayConvert(serversettings.NewServerSettingsRepo(deps.DB))
	}
	var gaps hub.GapStore
	var fixedDelay func(context.Context, string) (time.Duration, error)
	if deps.DB != nil {
		performance := sourcestore.Performance{DB: deps.DB}
		gaps, fixedDelay, core.PerformanceAdmin = performance, performance.FixedDelay, performance
	}
	limits := session.Limits{}
	if deps.SessionMgr != nil {
		limits.Playback = deps.SessionMgr
	}
	part.hub = hub.New(hub.Config{Parts: &core.Parts, Allowance: limits.Allowance, Gaps: gaps, Owners: owners, Settings: core.Settings, OnCapacityChanged: capacity,
		// Local playback has a server switch and per-account limits. The
		// session service charges the starter against the same playback counts.
		TranscodeCapacity: func() int {
			if cfg := deps.CurrentConfig(); cfg != nil && !cfg.Playback.TranscodeEnabled {
				return 0
			}
			return math.MaxInt
		},
		MayConvert: mayConvert,
		OwnsLease:  core.ownsLease})
	var events session.Events
	if core.Events != nil {
		events = core.Events
	}
	part.sessions = session.New(session.Config{Parts: &core.Parts, Store: store, Limits: limits, Events: events, FixedDelay: fixedDelay,
		AcquireAccount: func(ctx context.Context, userID int, exclude string) (int, int, func(), error) {
			return core.coordinator.acquireAccount(ctx, userID, exclude)
		},
		Installation: func() string {
			if id := part.installation.Load(); id != nil {
				return *id
			}
			return ""
		}})
	core.Hub, core.NewRing, core.Owners, core.SessionStore = part.hub, hub.NewRing, owners, store
	core.Sessions, core.AccountLimits = part.sessions, limits
	if deps.DB != nil {
		allowed := session.Access{Projection: tv.NewProjector(tv.NewRepository(deps.DB)), Settings: part.settings, Holds: core.ownsLease}
		if core.viewers != nil {
			allowed.Limits = session.NewProfileLimits(liveProfileLimits(core.viewers))
		}
		core.Access = allowed
	}
	viewers := handlers.NewTVLiveSessions(part.sessions)
	viewers.Buffers = liveBuffers(deps)
	core.ViewerSessions = viewers
	core.hubPart = part
	return nil
}

// ownsLease reports whether live channels play on this server now. It never
// waits.
func (c *liveTV) ownsLease() bool {
	if c.coordinator == nil {
		return true
	}
	owner := c.coordinator.current()
	return owner != nil && owner.id == c.coordinator.local
}

func (part *liveHubPart) loadInstallation(ctx context.Context) error {
	if part.installation.Load() != nil || part.db == nil {
		return nil
	}
	id, err := diagnostics.ServerInstanceID(ctx, serversettings.NewServerSettingsRepo(part.db))
	if err != nil {
		return err
	}
	part.installation.Store(&id)
	return nil
}

func startLiveTVHub(ctx context.Context, core *liveTV) error {
	part := core.hubPart
	if err := part.settings.Load(ctx); err != nil {
		slog.WarnContext(ctx, "the TV settings could not be read; live channels are not offered until they are", "component", "tv", "error", err)
	}
	part.settings.Start(ctx)
	if part.cues != nil {
		watchLiveSwitch(ctx, part.cues, core.settingsWritten)
	}
	if core.coordinator == nil {
		if err := part.loadInstallation(ctx); err != nil {
			slog.WarnContext(ctx, "the installation identity is unavailable; live sessions cannot start", "component", "tv", "error", err)
		}
	}
	settings := part.settings
	part.restoreOffered = tv.SetLiveChannelsOffered(func(ctx context.Context) bool {
		return core.ready() && settings.LiveEnabled(ctx)
	})
	part.hub.SetSessionEnder(part.sessions.HubEnded)
	part.hub.SetTranscodeAdmitter(part.sessions.AdmitReplan)
	if part.playback != nil {
		part.playback.SetOtherStreams(core.LiveStreams)
	}
	part.sessions.Run(ctx)
	return nil
}

// End the sessions while their renditions and history writer are still live.
func closeLiveTVHub(ctx context.Context, core *liveTV) error {
	part := core.hubPart
	part.restoreOffered()
	var err error
	if core.coordinator != nil {
		err = core.coordinator.shutdown(ctx)
	}
	if part.playback != nil {
		part.playback.SetOtherStreams(nil)
	}
	err = errors.Join(err, part.hub.Close(ctx), part.sessions.Close(ctx))
	part.settings.Close()
	if core.coordinator != nil {
		err = errors.Join(err, core.coordinator.closeAdmissions(ctx))
	}
	if err == nil && core.coordinator != nil {
		err = core.coordinator.release(ctx)
	}
	return err
}

// liveProfileLimits resolves a profile's maturity limits as a request's
// scope is resolved, so that the live access check decides by the limits the
// profile has now and not those its session started with. A PIN-locked
// profile is read without its PIN: this is a check of a session already
// admitted, not a request.
func liveProfileLimits(viewers apimw.ViewerResolver) func(ctx context.Context, userID int, profileID string) (access.MaturityLimits, error) {
	return func(ctx context.Context, userID int, profileID string) (access.MaturityLimits, error) {
		scope, err := viewers.Resolve(ctx, access.ResolveInput{UserID: userID, ProfileID: profileID, SkipPINVerification: true})
		return scope.MaturityLimits, err
	}
}

// liveBuffers reads viewers' tv.live_buffer_seconds, the administrator's default
// for the server included. Nil without a user store.
func liveBuffers(deps Dependencies) handlers.TVLiveBufferSource {
	if deps.DB == nil || deps.UserStoreProvider == nil {
		return nil
	}
	contract, err := settingscontract.Load()
	if err != nil {
		slog.Error("viewers' extra live TV buffer is not applied: the settings contract could not be loaded", "component", "tv", "error", err)
		return nil
	}
	defaults := deps.AdminDefaults
	if defaults == nil {
		defaults = config.NewAdminDefaults(serversettings.NewEncryptedSettingsRepo(serversettings.NewServerSettingsRepo(deps.DB), deps.SecretCipher))
	}
	values := handlers.NewSettingValuesHandler(deps.UserStoreProvider, contract)
	values.SetAdminDefaults(defaults)
	return values
}
