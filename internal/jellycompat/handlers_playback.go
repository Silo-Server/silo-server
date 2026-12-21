package jellycompat

import (
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/bandwidthprobe"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/telemetry"
	"github.com/Silo-Server/silo-server/internal/transcodeproxy"
	"github.com/Silo-Server/silo-server/internal/watchstate"

	"github.com/go-chi/chi/v5"
	"golang.org/x/sync/singleflight"
	"golang.org/x/text/language"
	"golang.org/x/text/language/display"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/lang"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/mediatrack"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamlocation"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/subtitles"
	"github.com/Silo-Server/silo-server/internal/tonemap"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// Tests override this to exercise indeterminate remote-start failures without
// waiting through the production cold-probe budget.
var compatRemoteTranscodeStartTimeout time.Duration

const (
	compatRemoteNodeProbeFallbackTimeout = 2 * time.Minute
	compatToneMapNegotiationTimeout      = 5 * time.Second
	compatResolution720p                 = "720p"
	compatResolution1080p                = "1080p"
)

type playbackInfoRequest struct {
	// accountTranscodingDisabled is the account's transcode_allowed=false.
	// Every HLS route starts its session as a transcode, which admission
	// refuses such an account, so it is offered none, as Jellyfin offers a
	// user without EnableVideoPlaybackTranscoding none.
	accountTranscodingDisabled bool
	serverBitrateCapKbps       int
	// episode says the item is an episode, which picks its end-credits
	// window (see PlaybackMediaSource.EndCreditsStart).
	episode                             bool
	streamLocation                      string
	SiloSeekReanchor                    bool            `json:"SiloSeekReanchor"`
	UserID                              string          `json:"UserId"`
	MediaSourceID                       string          `json:"MediaSourceId"`
	AudioStreamIndex                    compatIntValue  `json:"AudioStreamIndex"`
	SubtitleStreamIndex                 compatIntValue  `json:"SubtitleStreamIndex"`
	MaxStreamingBitrate                 int64           `json:"MaxStreamingBitrate"`
	MaxAudioChannels                    int             `json:"MaxAudioChannels"`
	AlwaysBurnInSubtitleWhenTranscoding bool            `json:"AlwaysBurnInSubtitleWhenTranscoding"`
	StartTimeTicks                      int64           `json:"StartTimeTicks"`
	EnableDirectPlay                    *bool           `json:"EnableDirectPlay"`
	EnableDirectStream                  *bool           `json:"EnableDirectStream"`
	EnableTranscoding                   *bool           `json:"EnableTranscoding"`
	AllowVideoStreamCopy                *bool           `json:"AllowVideoStreamCopy"`
	AllowAudioStreamCopy                *bool           `json:"AllowAudioStreamCopy"`
	DeviceProfile                       json.RawMessage `json:"DeviceProfile"`
}

var compatLanguageNames = map[string]string{
	"ar": "Arabic", "ara": "Arabic",
	"bg": "Bulgarian", "bul": "Bulgarian",
	"bn": "Bengali", "ben": "Bengali",
	"cs": "Czech", "ces": "Czech", "cze": "Czech",
	"da": "Danish", "dan": "Danish",
	"de": "German", "deu": "German", "ger": "German",
	"el": "Greek", "ell": "Greek", "gre": "Greek",
	"en": "English", "eng": "English",
	"es": "Spanish", "spa": "Spanish",
	"fa": "Persian", "fas": "Persian", "per": "Persian",
	"fi": "Finnish", "fin": "Finnish",
	"fr": "French", "fra": "French", "fre": "French",
	"he": "Hebrew", "heb": "Hebrew",
	"hi": "Hindi", "hin": "Hindi",
	"hr": "Croatian", "hrv": "Croatian",
	"hu": "Hungarian", "hun": "Hungarian",
	"id": "Indonesian", "ind": "Indonesian",
	"it": "Italian", "ita": "Italian",
	"ja": "Japanese", "jpn": "Japanese",
	"ko": "Korean", "kor": "Korean",
	"ms": "Malay", "may": "Malay", "msa": "Malay",
	"nl": "Dutch", "dut": "Dutch", "nld": "Dutch",
	"no": "Norwegian", "nor": "Norwegian",
	"pl": "Polish", "pol": "Polish",
	"pt": "Portuguese", "por": "Portuguese",
	"ro": "Romanian", "ron": "Romanian", "rum": "Romanian",
	"ru": "Russian", "rus": "Russian",
	"sk": "Slovak", "slk": "Slovak", "slo": "Slovak",
	"sl": "Slovenian", "slv": "Slovenian",
	"sv": "Swedish", "swe": "Swedish",
	"ta": "Tamil", "tam": "Tamil",
	"te": "Telugu", "tel": "Telugu",
	"th": "Thai", "tha": "Thai",
	"tr": "Turkish", "tur": "Turkish",
	"uk": "Ukrainian", "ukr": "Ukrainian",
	"vi": "Vietnamese", "vie": "Vietnamese",
	"zh": "Chinese", "chi": "Chinese", "zho": "Chinese",
}

// SessionManagerInterface matches the playback session manager's API.
type SessionManagerInterface interface {
	StartSession(userID int, profileID string, fileID int, method playback.PlayMethod, transcodeAudio bool) (*playback.Session, error)
	UpdateProgress(sessionID string, position float64, isPaused bool) error
	UpdateAudioTrack(sessionID string, audioTrackIndex int, method playback.PlayMethod) error
	StopSession(sessionID string) error
	GetSession(sessionID string) (*playback.Session, error)
	SetTranscodeNodeURL(sessionID, url string) error
	BeginTransport(sessionID string) error
	EndTransport(sessionID string) error
	// TouchPlayback records media that reached the client, which is playback
	// progress (see playback.SessionManager.TouchPlayback).
	TouchPlayback(sessionID string, segment int)
	// TouchPosition records a report that shows playback moving, for a client
	// that already has all its media (see playback.SessionManager.TouchPosition).
	TouchPosition(sessionID string, report playback.PositionReport)
}

// playbackLimitsReader reads the account limits session admission enforces.
type playbackLimitsReader interface {
	LimitsForUser(ctx context.Context, userID int) (playback.SessionLimits, error)
}

// compatPlaybackLimits returns the account limits admission enforces, so
// negotiation offers only routes admission accepts. A manager without limits
// reports none. A failed lookup is returned: admission refuses every play
// while it fails, so no route negotiated without the limits would start.
func compatPlaybackLimits(ctx context.Context, manager any, userID int) (playback.SessionLimits, error) {
	reader, ok := manager.(playbackLimitsReader)
	if !ok || userID <= 0 {
		return playback.SessionLimits{}, nil
	}
	return reader.LimitsForUser(ctx, userID)
}

type sessionStarterContext interface {
	StartSessionWithContext(ctx context.Context, userID int, profileID string, fileID int, method playback.PlayMethod, transcodeAudio bool) (*playback.Session, error)
}

// compatTranscodeNodeEnumerator lists the enabled transcode pool for capability
// discovery before a Jellyfin-compatible session is placed.
type compatTranscodeNodeEnumerator interface {
	TranscodeNodeURLs() []string
}

// compatProxyNodeEnumerator lists enabled proxy nodes so a proxy-executed
// remux can be restricted to binaries advertising its frozen recipe version.
type compatProxyNodeEnumerator interface {
	ProxyNodeURLs() []string
}

type compatSessionReservationReleaser interface {
	ReleaseSession(sessionID string)
}

// compatSessionProxyReservationReleaser drops only the proxy half of a
// reservation, so a route whose proxy authority failed can retry an API-egress
// shape without giving up the transcode node it already started on.
type compatSessionProxyReservationReleaser interface {
	ReleaseSessionProxy(sessionID string)
}

// compatTranscodeNodeHealth reports whether a pooled transcode node is
// currently healthy and enabled. Remote-start adoption is gated on it so a
// recipe another API server published is only adopted while its node still
// serves; *nodepool.Planner implements it.
type compatTranscodeNodeHealth interface {
	TranscodeNodeHealthy(nodeURL string) bool
}

// compatTranscodeNodeDrain reports whether a pooled transcode node has
// drained; *nodepool.Planner implements it.
type compatTranscodeNodeDrain interface {
	TranscodeNodeDrained(nodeURL string) bool
}

// compatTranscodeNodeLookup resolves the pooled record behind a transcode node
// URL, which carries that node's own acceleration override. Optional, like the
// enumerators above: without it dispatch falls back to the cluster-wide
// acceleration setting. *nodepool.Planner implements it.
type compatTranscodeNodeLookup interface {
	TranscodeNodeByURL(nodeURL string) (*nodepool.Node, bool)
}

// compatProxyNodeLookup resolves the pooled record behind a proxy node URL, so
// capability-budget pricing can read a proxy's stored report and overrides —
// the transcode lookup above answers nothing for a proxy URL, and pricing
// proxies from the cluster policy alone undersizes a sweep whose slowest
// member is a cold proxy. Optional for the same reason. *nodepool.Planner
// implements it.
type compatProxyNodeLookup interface {
	ProxyNodeByURL(nodeURL string) (*nodepool.Node, bool)
}

// transcodeStreamDetailsSetter is implemented by the native SessionManager.
// Optional (like sessionStarterContext) so lightweight test fakes don't have
// to; without it the session keeps transport-level defaults only.
type transcodeStreamDetailsSetter interface {
	SetTranscodeStreamDetails(sessionID, targetVideoCodec, targetAudioCodec string, transcodeAudio bool, hwAccel string, toneMapMode tonemap.Mode, targetResolution string, targetBitrateKbps int) error
}

type outputFormatSetter interface {
	SetOutputFormat(sessionID, container, protocol string) error
}

// recordOutputFormat reports whether it recorded a changed format. Repeated
// progressive range requests must not trigger an admin-store flush each time.
func (h *PlaybackHandler) recordOutputFormat(sessionID, container, protocol string) bool {
	setter, ok := h.sessionMgr.(outputFormatSetter)
	if !ok {
		return false
	}
	if current, err := h.sessionMgr.GetSession(sessionID); err == nil && current != nil &&
		current.OutputContainer == container && current.OutputProtocol == protocol {
		return false
	}
	return setter.SetOutputFormat(sessionID, container, protocol) == nil
}

type nodeRoutingAssignmentSetter interface {
	SetNodeRoutingAssignment(sessionID string, assignment playback.NodeRoutingAssignment) error
}

// recordNodeRoutingAssignment commits the compat-owned route marker before
// mirroring it onto the native session used by admin and session sync views.
// Child HLS requests trust the durable compat marker, so its write is fatal;
// the native mirror remains best-effort as it was before route markers existed.
func (h *PlaybackHandler) recordNodeRoutingAssignment(ctx context.Context, play *PlaybackSession, worker *compatWorkerRoute, assignment playback.NodeRoutingAssignment) error {
	playSessionID, sessionID := play.ID, play.UpstreamSessionID
	assignment.NetworkProvider = new(netaccess.PathFromContext(ctx).Provider)
	if h.playbackStore != nil {
		if worker != nil && ctx.Err() != nil && play.RoutingAssignment != nil {
			return errUpstreamReplaced
		}
		// A sibling can commit a route during the playlist read. The store
		// may replay this write on a newer row, so each application records
		// the assignment it actually replaces.
		var previous atomic.Pointer[playback.NodeRoutingAssignment]
		update := h.playbackStore.Update
		if play.UpstreamPlayMethod == string(playback.PlayTranscode) {
			update = h.publishMaster
		}
		err := update(playSessionID, func(current *PlaybackSession) error {
			// The worker may have moved while this reader fetched the
			// playlist. Compare against the row we are about to update.
			if play.UpstreamPlayMethod == string(playback.PlayTranscode) && current.UpstreamSessionID != sessionID {
				return errUpstreamReplaced
			}
			if worker != nil && !worker.matches(current, play) {
				return errUpstreamReplaced
			}
			previous.Store(current.RoutingAssignment)
			current.RoutingAssignment = &assignment
			return nil
		})
		if err != nil {
			// A failed durable write can already be visible in memory.
			// Only restore this attempt, never a subsequent route change.
			if play.UpstreamPlayMethod == string(playback.PlayTranscode) && !errors.Is(err, errUpstreamReplaced) && !errors.Is(err, ErrSessionNotFound) {
				restoreErr := h.playbackStore.Update(playSessionID, func(current *PlaybackSession) error {
					// The same route may have been written by another reader.
					// Only undo this callback's assignment, including on replay.
					if current.UpstreamSessionID != sessionID || current.RoutingAssignment != &assignment ||
						worker != nil && !worker.matches(current, play) {
						return errUpstreamReplaced
					}
					current.RoutingAssignment = previous.Load()
					return nil
				})
				err = errors.Join(err, restoreErr)
				if previous.Load() != nil {
					// A failed reader cannot stop another reader's working route.
					err = errors.Join(err, errUpstreamReplaced)
				}
			}
			return fmt.Errorf("persist Jellyfin-compatible node route: %w", err)
		}
	}
	setter, ok := h.sessionMgr.(nodeRoutingAssignmentSetter)
	if !ok {
		return nil
	}
	if err := setter.SetNodeRoutingAssignment(sessionID, assignment); err != nil {
		slog.WarnContext(ctx, "record Jellyfin-compatible node route failed", "component", "jellycompat",
			"error", err, "playback_session_id", sessionID)
		return nil
	}
	h.syncSessionsNow(ctx, "compat_node_routing")
	return nil
}

// recordTranscodeStreamDetails mirrors the encode decisions of a started
// transcode onto the upstream session. StartSession only records the transport
// method (play_method "transcode", transcodeAudio false), so without this an
// audio-only re-encode — video copied — syncs to session sync and the admin
// activity views as a full video transcode, and the admin views show the
// source's resolution and bitrate instead of the encode's target. Shared by the
// local (ensureTranscodeSession) and remote (startRemoteTranscode) paths.
func (h *PlaybackHandler) recordTranscodeStreamDetails(ctx context.Context, upstreamSessionID string, opts playback.TranscodeOpts) {
	h.recordOutputFormat(upstreamSessionID, playback.HLSOutputContainer(opts), playback.OutputProtocolHLS)
	setter, ok := h.sessionMgr.(transcodeStreamDetailsSetter)
	if !ok {
		return
	}
	transcodeAudio := playback.TranscodesAudio(opts.TargetCodecAudio)
	targetResolution, targetBitrateKbps := opts.TargetResolution, opts.TargetBitrateKbps
	if opts.TargetCodecVideo == compatCopyCodec {
		// Copying video applies neither target; keep them only in the recipe
		// used to match or reconstruct the negotiated stream.
		targetResolution, targetBitrateKbps = "", 0
	}
	if err := setter.SetTranscodeStreamDetails(upstreamSessionID, opts.TargetCodecVideo, opts.TargetCodecAudio, transcodeAudio, opts.EffectiveEncoderHWAccel(), opts.ToneMapMode, targetResolution, targetBitrateKbps); err != nil {
		slog.WarnContext(ctx, "record transcode stream details failed", "component", "jellycompat",
			"error", err, "playback_session_id", upstreamSessionID)
		return
	}
	// The "compat_start" sync inside ensureUpstreamPlayback already flushed
	// this session with transport-level defaults, so flush again now that the
	// real encode decisions are on it — otherwise the admin view shows a
	// video-copy stream as a full video transcode until the next reconciler
	// tick.
	h.syncSessionsNow(ctx, "compat_transcode_details")
}

// FilePathResolver looks up media files by ID.
type FilePathResolver interface {
	GetByID(ctx context.Context, id int) (*models.MediaFile, error)
}

// SettingsReader reads server settings by key.
type SettingsReader interface {
	Get(ctx context.Context, key string) (string, error)
}

type sessionExpirationHookAdder interface {
	AddExpirationHook(func(*playback.Session))
}

type sessionFinisher interface {
	FinishSession(ctx context.Context, sessionID string) error
}

// lifecycleAnnouncer tells the admin lifecycle a Jellyfin play started and
// what pause state its reports carry (playback.SessionManager).
type lifecycleAnnouncer interface {
	AnnounceStart(ctx context.Context, sessionID, frontend string)
	ReportPause(ctx context.Context, sessionID string, paused bool)
}

// detachedFinisher records the end of a play this replica no longer holds a
// native copy of (playback.SessionManager.FinishDetached).
type detachedFinisher interface {
	FinishDetached(ctx context.Context, s playback.Session)
}

// PlaybackSessionSyncer flushes the in-memory native-session snapshot into the
// shared admin live-session table (playback_sessions_sync). Without it, compat
// session starts and stops only become visible on the periodic reconciler
// tick, leaving ghost rows in the activity dashboard for several seconds.
type PlaybackSessionSyncer interface {
	SyncNow(ctx context.Context) error
}

// PlaybackWatchScrobbler forwards a playback lifecycle to connected watch
// providers. The watchsync service implements this interface.
type PlaybackWatchScrobbler interface {
	ScrobbleStart(ctx context.Context, event watchsync.ScrobbleEvent) error
	ScrobblePause(ctx context.Context, event watchsync.ScrobbleEvent) error
	ScrobbleStop(ctx context.Context, event watchsync.ScrobbleEvent) error
}

// PlaybackWatchStopConfirmer is implemented by watch-sync services that can
// wait for a terminal stop to be accepted by every provider. Jellycompat uses
// it before deleting its durable terminal record.
type PlaybackWatchStopConfirmer interface {
	ScrobbleStopConfirmed(ctx context.Context, event watchsync.ScrobbleEvent) error
}

// PlaybackHandler serves Jellyfin playback negotiation endpoints.
type PlaybackHandler struct {
	cfg            *config.Config
	content        ContentService
	codec          *ResourceIDCodec
	deviceProfiles *DeviceProfileStore
	playbackStore  CompatPlaybackStore
	sessionMgr     SessionManagerInterface
	fileResolver   FilePathResolver
	downloads      DownloadServer       // nil refuses /Items/{id}/Download
	accessFilter   AccessFilterResolver // the viewer's scope for downloads
	storeProvider  userstore.UserStoreProvider
	ScopeResolver  ScopeResolver
	NodePlanner    nodepool.SessionPlanner
	JWTSecret      string
	// StreamTokens mints proxy stream tokens in the format the proxy
	// verifies; nil keeps every token HS256 under JWTSecret.
	StreamTokens *auth.StreamTokens
	// NodeKeys signs calls to transcode nodes with each node's own key.
	NodeKeys nodeauth.Keyring
	// SourceGrants grants a transcode node the source of each start; nil
	// sends none.
	SourceGrants    nodesource.FileGranter
	signalsNotifier signalsChangedNotifier
	// completionObserver hears about each item a progress report marks
	// watched; it takes a finished movie off the watchlist. Optional.
	completionObserver      watchstate.CompletionObserver
	FFmpegPath              string
	HWAccel                 string
	TranscodeDir            string
	SubtitleCache           *playback.SubtitleCache
	SegmentRetentionSeconds func() int
	PlaybackConfig          func() config.PlaybackConfig
	// tm is the shared transcode-session lifecycle (live map, reconstruct) — the
	// same type the native handler uses, so jellycompat gets the reconstruct cap
	// and node-affinity rule for free. The reconstruction recipe is carried in the
	// compat playback store (PlaybackSession.Recipe), since Jellyfin clients cannot
	// round-trip a native stream token.
	tm            *playback.TranscodeManager
	SubtitleRepo  subtitles.Repository // optional; enables downloaded subtitles
	SubtitleBlobs subtitles.BlobStore  // optional; backs downloaded subtitle reads
	// AudioPreferences and SubtitlePreferences save the tracks Jellyfin
	// clients report as the series' remembered tracks; nil saves none.
	AudioPreferences    AudioPreferenceWriter
	SubtitlePreferences SubtitlePreferenceWriter
	// ExternalTimings finds sidecar timing corrections; nil serves sidecars
	// as they are on disk.
	ExternalTimings subtitles.ExternalTimingLookup
	// PlaySync aligns a subtitle the first time a client is served it, when
	// it was never synced; nil leaves that to a request.
	PlaySync               subtitles.PlaySyncer
	Trickplay              TrickplaySheets       // optional; serves seek-bar preview sheets
	SettingsRepo           SettingsReader        // optional; reads watched threshold setting
	SessionSyncer          PlaybackSessionSyncer // optional; enables immediate session sync to shared admin view
	WatchScrobbler         PlaybackWatchScrobbler
	StableIdentityResolver watchsync.ScrobbleIdentityResolver
	terminalFallbackDelay  time.Duration
	terminalRequestWait    time.Duration
	// RecipeNodeStore hands a remote transcode's reconstruction recipe to the
	// control-plane recipe store (Redis) so a dedicated transcode node that
	// restarts can rebuild ffmpeg from it. The node-hop token is server-minted and
	// could carry the recipe, but it is mutated in place and the client can't be
	// driven to refresh a stale token, so the node reconstructs from this
	// server-authoritative store instead (see internal/noderecipe). Optional
	// (nil disables it — integrated/no-node deployments need no handoff).
	RecipeNodeStore recipeNodePutter
	// OpenStreams is the registry a direct-play or progressive response joins
	// so that a deny of its upstream session ends it mid-write. Nil ends none.
	OpenStreams *playback.OpenStreams
	// StreamDeny is the playback deny marker store every relay to a transcode
	// node checks before it signs the request. Nil denies nothing.
	StreamDeny         *playback.StreamDeny
	compatToneMapProbe func(context.Context, string, string, string) (tonemap.ProbeResult, error)
	// Test hooks for the Dolby Vision strip: the per-file RPU probe and the
	// API host's dovi_rpu filter check.
	compatDVRPUProbe         func(context.Context, string) bool
	compatDVStripLocalProbe  func() bool
	compatAudioRegistryMu    sync.Mutex
	compatAudioRegistry      *playback.TransformationRegistryV3
	compatAudioRegistryPath  string
	compatAudioRegistryProbe func(context.Context, string, tonemap.Capabilities) (*playback.TransformationRegistryV3, error)
	// compatMasterStarts tracks the pending master for each play and selection.
	compatMasterStarts sync.Map
	// compatLocalStarts maps each upstream ID to the first attempt of a
	// local start until its owner publishes the winning recipe or fails.
	compatLocalStarts sync.Map
	// compatLocalTranscodeReady is a test seam invoked after manifest readiness
	// and before lifecycle-locked publication. Production leaves it nil.
	compatLocalTranscodeReady func(*playback.TranscodeSession)
	// compatAutoTranscodePipeline is a test seam for the hw_accel=auto
	// fallback pipeline; nil uses playback.NewAutoTranscodePipeline.
	compatAutoTranscodePipeline func(context.Context, playback.TranscodeOpts) *playback.AutoTranscodePipeline
	// compatScrobbleLocks orders each upstream session's start, report, and
	// terminal-staging scrobbles; see sendCompatResumeStart, applyCompatReport,
	// and stageCompatStop.
	compatScrobbleLocks compatScrobbleLocks
	// compatMoves single-flights moving a transcode off a node that stopped
	// answering, so every request that finds the node dead waits on one move.
	compatMoves singleflight.Group
	// ratings decides which external ratings the /Sessions NowPlayingItem
	// carries; nil shows only IMDb and TMDB.
	ratings *shownRatings
	// transcodePresetMu guards lastTranscodePreset so bounded lifecycle lookups
	// can preserve the prior preset if the settings repository times out.
	transcodePresetMu      sync.Mutex
	lastTranscodePreset    string
	transcodePresetTimeout time.Duration
}

func (h *PlaybackHandler) serverBitrateCap(ctx context.Context, session *Session) (int, error) {
	if h.ScopeResolver == nil {
		return 0, nil
	}
	scope, err := h.ScopeResolver.Resolve(ctx, compatScopeInput(session.StreamAppUserID, session.ProfileID))
	if err != nil {
		return 0, err
	}
	return streamlocation.BitrateCap(ctx, scope.MaxLocalStreamBitrateKbps, scope.MaxRemoteStreamBitrateKbps), nil
}

// recipeNodePutter persists and removes a remote transcode's reconstruction
// recipe in a control-plane store keyed by upstream session id. *noderecipe.Store
// implements it. Delete is nil-safe and treats a missing key as a no-op success;
// it is called on deliberate teardown so a stopped session cannot be resurrected
// from a leaked recipe.
type recipeNodePutter interface {
	Put(ctx context.Context, sessionID string, card playback.RecipeCard) error
	Delete(ctx context.Context, sessionID string) error
}

// playbackThresholds reads the watched and min-resume threshold settings.
// Zero values mean "use defaults".
func (h *PlaybackHandler) playbackThresholds(ctx context.Context) userstore.ProgressThresholds {
	return userstore.ThresholdsFromSettings(ctx, h.SettingsRepo)
}

// sourceThresholds is playbackThresholds with the end credits of source, the
// version whose runtime a report's position is measured against. identified
// is false when source is only a guess at what plays (the first listed one),
// whose credits could belong to another cut; the percentage rule alone
// applies then.
func (h *PlaybackHandler) sourceThresholds(ctx context.Context, source *PlaybackMediaSource, identified bool) userstore.ProgressThresholds {
	t := h.playbackThresholds(ctx)
	if identified && source != nil {
		t.CreditsStartSeconds = source.EndCreditsStart
	}
	return t
}

var errTranscode4KDisallowed = errors.New("4k video transcode disallowed by server settings")
var errHDRTranscodeUnsupported = errors.New("HDR video transcode requires an enabled validated tone-map executor")
var errToneMapCapabilityUnavailable = errors.New("tone-map capability discovery is temporarily unavailable")
var errRemoteAtCapacity = errors.New("transcode worker is at capacity")
var errRemoteTranscodeStartFailed = errors.New("remote transcode start failed")
var errRemoteSoftwareToneMapStartFailed = errors.New("remote software tone-map start failed")
var errRemoteStartAdoptedLocal = errors.New("remote start superseded by local transcode")
var errRemoteStartAdoptedRemote = errors.New("remote start adopted an already-published remote transcode")

// errRemoteKeyframePlanLost reports a node restart of a keyframe-planned
// session whose replacement keeps FFmpeg's playlist: its segments don't match
// the planned playlist the player holds.
var errRemoteKeyframePlanLost = errors.New("transcode node did not plan the keyframe playlist the player holds")

type remoteStartAdoptedRemoteError struct {
	nodeURL string
}

func (e *remoteStartAdoptedRemoteError) Error() string { return errRemoteStartAdoptedRemote.Error() }
func (e *remoteStartAdoptedRemoteError) Unwrap() error { return errRemoteStartAdoptedRemote }

// compatToneMapRecipe freezes the safe source classification and executor facts
// that Jellyfin clients cannot round-trip in their protocol.
type compatToneMapRecipe struct {
	policy              tonemap.Policy
	mode                tonemap.Mode
	sourceKind          tonemap.SourceKind
	filter              string
	recipeVersion       string
	hwAccel             string
	preflightRequired   bool
	sourceRevision      tonemap.SourceRevision
	dvConfigPresent     bool
	dvBLCompatIDPresent bool
	dvBLPresent         bool
	dvRPUPresent        bool
}

// downgradeToSoftwareToneMap replaces a failed hardware selection with a
// validated software executor only when the frozen policy permits the change.
func downgradeToSoftwareToneMap(
	policy tonemap.Policy,
	mode *tonemap.Mode,
	filter, hwAccel *string,
	kind tonemap.SourceKind,
	capabilities tonemap.Capabilities,
) bool {
	if mode == nil || filter == nil || hwAccel == nil || *mode != tonemap.ModeHardware ||
		!policy.Allows(tonemap.ModeSoftware) || !capabilities.Supports(tonemap.ModeSoftware, kind) {
		return false
	}
	*mode = tonemap.ModeSoftware
	*filter = capabilities.FilterFor(tonemap.ModeSoftware, kind)
	*hwAccel = playback.HWAccelNone
	return true
}

// requireCompatToneMapMode narrows an already validated recipe without
// widening policy. Software failover must stay software even when the next
// executor also advertises hardware, or it can repeat the failure class that
// triggered the replan.
func requireCompatToneMapMode(recipe *compatToneMapRecipe, capabilities tonemap.Capabilities, required tonemap.Mode) error {
	if required == "" {
		return nil
	}
	if recipe == nil || recipe.mode == "" {
		return errHDRTranscodeUnsupported
	}
	if recipe.mode == required {
		return nil
	}
	if required == tonemap.ModeSoftware && downgradeToSoftwareToneMap(
		recipe.policy, &recipe.mode, &recipe.filter, &recipe.hwAccel,
		recipe.sourceKind, capabilities,
	) {
		return nil
	}
	return errHDRTranscodeUnsupported
}

// apply copies a non-empty compatibility recipe into transcode options without
// disturbing ordinary SDR or source-preserving requests.
func (r compatToneMapRecipe) apply(opts *playback.TranscodeOpts) {
	if opts == nil || r.mode == "" {
		return
	}
	opts.ToneMapPolicy = r.policy
	opts.ToneMapMode = r.mode
	opts.ToneMapSourceKind = r.sourceKind
	opts.ToneMapFilter = r.filter
	opts.ToneMapRecipeVersion = r.recipeVersion
	opts.ToneMapPreflightRequired = r.preflightRequired
	opts.ToneMapSourceRevision = r.sourceRevision
	opts.ToneMapDVConfigPresent = r.dvConfigPresent
	opts.ToneMapDVBLCompatIDPresent = r.dvBLCompatIDPresent
	opts.ToneMapDVBLPresent = r.dvBLPresent
	opts.ToneMapDVRPUPresent = r.dvRPUPresent
	opts.HWAccel = r.hwAccel
}

// toneMapPolicy reads the independent hardware and software settings used by
// Jellyfin-compatible transcode negotiation.
func (h *PlaybackHandler) toneMapPolicy(ctx context.Context) tonemap.Policy {
	policy, _ := h.toneMapPolicyResult(ctx)
	return policy
}

func (h *PlaybackHandler) toneMapPolicyResult(ctx context.Context) (tonemap.Policy, error) {
	if h.SettingsRepo == nil {
		return tonemap.PolicyNone, nil
	}
	hardware, err := h.SettingsRepo.Get(ctx, config.PlaybackTranscodeHardwareToneMapSettingKey)
	if err != nil {
		return tonemap.PolicyNone, fmt.Errorf("load hardware tone-map setting: %w", err)
	}
	software, err := h.SettingsRepo.Get(ctx, config.PlaybackTranscodeSoftwareToneMapSettingKey)
	if err != nil {
		return tonemap.PolicyNone, fmt.Errorf("load software tone-map setting: %w", err)
	}
	return tonemap.NewPolicy(
		config.AdminSettingEnabled(config.PlaybackTranscodeHardwareToneMapSettingKey, hardware),
		config.AdminSettingEnabled(config.PlaybackTranscodeSoftwareToneMapSettingKey, software),
	), nil
}

// resolveCompatToneMapRecipe classifies an HDR source and freezes the preferred
// enabled executor from the supplied validated capability inventory.
func (h *PlaybackHandler) resolveCompatToneMapRecipe(ctx context.Context, file *models.MediaFile, capabilities tonemap.ProbeResult, requiredMode tonemap.Mode) (compatToneMapRecipe, error) {
	policy, err := h.toneMapPolicyResult(ctx)
	if err != nil {
		return compatToneMapRecipe{}, fmt.Errorf("%w: %w", errToneMapCapabilityUnavailable, err)
	}
	return resolveCompatToneMapRecipeWithPolicy(file, capabilities, policy, requiredMode)
}

func resolveCompatToneMapRecipeWithPolicy(file *models.MediaFile, capabilities tonemap.ProbeResult, policy tonemap.Policy, requiredMode tonemap.Mode) (compatToneMapRecipe, error) {
	metadata := tonemap.MetadataForFile(file)
	if metadata.DynamicRange == "" || metadata.DynamicRange == playback.DynamicRangeSDRV3 {
		return compatToneMapRecipe{}, nil
	}
	resolution := tonemap.ResolveSource(metadata)
	kind := resolution.Kind
	mode := capabilities.PreferredMode(policy, kind)
	if kind == "" || mode == "" {
		// A retry pinned to software cannot use the pending Vulkan route.
		if requiredMode != tonemap.ModeSoftware && capabilities.ProbePending(policy, kind) {
			return compatToneMapRecipe{}, errToneMapCapabilityUnavailable
		}
		return compatToneMapRecipe{}, errHDRTranscodeUnsupported
	}
	hwAccel := playback.HWAccelNone
	if mode == tonemap.ModeHardware {
		hwAccel = capabilities.BackendFor(mode, kind)
	}
	return compatToneMapRecipe{
		policy: policy, mode: mode, sourceKind: kind,
		filter:            capabilities.FilterFor(mode, kind),
		recipeVersion:     playback.TransformationHDRToSDRToneMapRecipeVersionV3,
		hwAccel:           hwAccel,
		preflightRequired: resolution.PreflightRequired,
		sourceRevision:    tonemap.RevisionForFile(file),
		dvConfigPresent:   metadata.DVConfigPresent, dvBLCompatIDPresent: metadata.DVBLCompatIDPresent,
		dvBLPresent: metadata.DVBLPresent, dvRPUPresent: metadata.DVRPUPresent,
	}, nil
}

// localToneMapCapabilities probes the API host's live FFmpeg backend and device.
func (h *PlaybackHandler) localToneMapCapabilities(ctx context.Context) (tonemap.ProbeResult, error) {
	hwDevice := ""
	if h.cfg != nil {
		hwDevice = h.cfg.Playback.HWDevice
	}
	backend := playback.ResolveHWAccelWithFFmpegContext(ctx, h.HWAccel, h.FFmpegPath, hwDevice)
	if err := ctx.Err(); err != nil {
		return tonemap.ProbeResult{}, err
	}
	probe := tonemap.ProbeAvailable
	if h.compatToneMapProbe != nil {
		probe = h.compatToneMapProbe
	}
	return probe(ctx, playback.ResolveFFmpegPath(h.FFmpegPath), backend, playback.ToneMapProbeDevice(hwDevice, backend))
}

// remoteToneMapCapabilities retrieves one transcode node's authenticated,
// smoke-tested executor inventory under a bounded request deadline.
func (h *PlaybackHandler) remoteToneMapCapabilities(ctx context.Context, nodeURL string) (tonemap.ProbeResult, error) {
	info, err := h.remoteToneMapCapabilityInfo(ctx, nodeauth.TargetTranscode, nodeURL)
	return info.ToneMapProbe(), err
}

// remoteToneMapCapabilityInfo reads the capability report of the worker of
// kind target at nodeURL. The caller names the kind from where it got the
// URL (the proxy or the transcode pool); proxies serve the same route.
func (h *PlaybackHandler) remoteToneMapCapabilityInfo(ctx context.Context, target nodeauth.Target, nodeURL string) (playback.HWAccelInfo, error) {
	info, status, err := transcodenode.FetchHWCapabilities(ctx, transcodeproxy.NodeClient(), nodeURL, target, h.NodeKeys)
	if err != nil {
		nodepool.ReportConnectFailure(h.NodePlanner, nodeURL, err)
		return playback.HWAccelInfo{}, err
	}
	if status != http.StatusOK {
		return playback.HWAccelInfo{}, fmt.Errorf("transcode node returned %d", status)
	}
	return info, nil
}

// compatAudioBoostNodeURLs returns only nodes that advertise the exact
// audio-to-AAC recipe which understands SourceAudioChannels. Older nodes can
// still transcode ordinary audio, but sending them a surround-to-stereo recipe
// would silently lose the level correction because they ignore the new field.
func (h *PlaybackHandler) compatAudioBoostNodeURLs(ctx context.Context, timeout time.Duration) (map[string]struct{}, error) {
	enumerator, ok := h.NodePlanner.(compatTranscodeNodeEnumerator)
	if !ok {
		return map[string]struct{}{}, nil
	}
	return h.compatAudioBoostNodeURLsFor(ctx, nodeauth.TargetTranscode, enumerator.TranscodeNodeURLs(), timeout)
}

func (h *PlaybackHandler) compatAudioBoostProxyNodeURLs(ctx context.Context, timeout time.Duration) (map[string]struct{}, error) {
	enumerator, ok := h.NodePlanner.(compatProxyNodeEnumerator)
	if !ok {
		return map[string]struct{}{}, nil
	}
	return h.compatAudioBoostNodeURLsFor(ctx, nodeauth.TargetProxy, enumerator.ProxyNodeURLs(), timeout)
}

func (h *PlaybackHandler) compatAudioBoostNodeURLsFor(ctx context.Context, target nodeauth.Target, nodeURLs []string, timeout time.Duration) (map[string]struct{}, error) {
	result := make(map[string]struct{})
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type capabilityResult struct {
		info playback.HWAccelInfo
		err  error
	}
	results := make([]capabilityResult, len(nodeURLs))
	var wg sync.WaitGroup
	for i, nodeURL := range nodeURLs {
		wg.Add(1)
		go func(i int, nodeURL string) {
			defer wg.Done()
			results[i].info, results[i].err = h.remoteToneMapCapabilityInfo(fetchCtx, target, nodeURL)
		}(i, nodeURL)
	}
	wg.Wait()

	var probeErr error
	for i, capability := range results {
		if capability.err != nil {
			probeErr = errors.Join(probeErr, capability.err)
			continue
		}
		if compatSupportsAudioBoost(capability.info.Transformations) {
			result[strings.TrimRight(nodeURLs[i], "/")] = struct{}{}
		}
	}
	return result, probeErr
}

// compatProxyEligibility keeps surround-to-stereo remux execution on proxies
// that advertise audio_to_aac v2. A nil predicate accepts any healthy proxy; a
// planner that cannot enumerate its proxies cannot prove a mixed-version node
// understands the byte-affecting recipe, so it rejects the whole pool rather
// than silently producing the legacy low-level mix.
func (h *PlaybackHandler) compatProxyEligibility(ctx context.Context, requiresAudioBoost bool) func(*nodepool.Node) bool {
	if !requiresAudioBoost {
		return nil
	}
	if _, enumerable := h.NodePlanner.(compatProxyNodeEnumerator); !enumerable {
		return func(*nodepool.Node) bool { return false }
	}
	capable, _ := h.compatAudioBoostProxyNodeURLs(ctx, h.toneMapCapabilityTimeout())
	return func(node *nodepool.Node) bool {
		if node == nil {
			return false
		}
		_, supported := capable[strings.TrimRight(node.URL, "/")]
		return supported
	}
}

func (h *PlaybackHandler) resolveCompatIdentityRouteWithPolicy(
	ctx context.Context,
	sessionID string,
	method string,
	bitrateKbps int,
	requiresAudioBoost bool,
	policy config.PlaybackRoutingPolicy,
) noderouting.Decision {
	workload := noderouting.WorkloadDirectPlay
	delivery := noderouting.DeliveryDirect
	if method == string(playback.PlayRemux) {
		workload = noderouting.WorkloadRemux
		delivery = noderouting.DeliveryProgressiveRemux
	}
	// Narrowed to proxies the client can reach on its access path: a client
	// that arrived through a network access provider never receives a LAN
	// origin, and with no reachable proxy the API-egress shapes apply.
	proxyEligible := nodepool.ClientReachableVia(netaccess.PathFromContext(ctx), h.compatProxyEligibility(ctx, requiresAudioBoost))
	decision, err := noderouting.Resolve(noderouting.AdaptSessionPlanner(h.NodePlanner), noderouting.ResolveRequest{
		Request: noderouting.Request{
			Workload: workload, Delivery: delivery,
			Policy: policy, ProxyAllowed: h.JWTSecret != "",
		},
		SessionID: sessionID, EstimatedBitrateKbps: bitrateKbps,
		ProxyEligible:          proxyEligible,
		ProxyExecutionEligible: proxyEligible,
		// The progressive transcode-to-proxy relay is a native-v3 token/grant
		// contract. Compatibility redirects keep their existing proxy/API remux
		// executor until that protocol can describe the two-node route.
		ExcludedShapeIDs: map[string]struct{}{noderouting.ShapeProgressiveRemuxTranscodeProxy: {}},
	})
	if err != nil {
		slog.ErrorContext(ctx, "compile Jellyfin-compatible playback route", "component", "noderouting", "error", err)
		return noderouting.Decision{Outcome: noderouting.OutcomePolicyUnsatisfied}
	}
	return decision
}

func compatSupportsAudioBoost(transformations []playback.TransformationV3) bool {
	for _, transformation := range transformations {
		if strings.EqualFold(strings.TrimSpace(transformation.Name), playback.TransformationAudioToAACV3) &&
			strings.EqualFold(strings.TrimSpace(transformation.Executor), playback.ExecutorServerV3) &&
			strings.TrimSpace(transformation.RecipeVersion) == playback.TransformationAudioToAACRecipeVersionV3 {
			return true
		}
	}
	return false
}

func compatSupportsHEVCEncoding(transformations []playback.TransformationV3) bool {
	for _, transformation := range transformations {
		if strings.EqualFold(strings.TrimSpace(transformation.Name), playback.TransformationVideoToHEVCV3) &&
			strings.EqualFold(strings.TrimSpace(transformation.Executor), playback.ExecutorServerV3) &&
			strings.TrimSpace(transformation.RecipeVersion) == playback.TransformationVideoToHEVCRecipeVersionV3 {
			return true
		}
	}
	return false
}

// toneMapCapabilityTimeout bounds one capability sweep. Every caller wraps a
// single deadline around concurrent per-node fetches (plus the local probe),
// so the budget has to cover the slowest node in the fan-out, not a typical
// one: each pooled node is priced the way the v3 and download paths price a
// cold read — ColdCapabilityRequestTimeout over its stored report and its
// effective override — and the sweep takes the maximum, with the fixed
// fallback as the floor for the local probe and for nodes this process cannot
// resolve. Without the derivation, a node with enough configured devices to
// out-price two minutes was canceled while still inside its own advertised
// probe budget, and HDR or audio-boost planning excluded it for no fault.
func (h *PlaybackHandler) toneMapCapabilityTimeout() time.Duration {
	hwDevice := ""
	if h.cfg != nil {
		hwDevice = h.cfg.Playback.HWDevice
	}
	// The local probe runs under the same deadline, priced by the cluster
	// policy; this is also the whole answer when no pool is reachable.
	budget := playback.ColdCapabilityRequestTimeout(nil, h.HWAccel, hwDevice, compatRemoteNodeProbeFallbackTimeout)

	// A URL its lookup cannot resolve — a record that left the pool, or a
	// planner without the lookup at all — prices as a nil node: cluster policy
	// over the fallback, which is the pre-derivation behavior.
	price := func(node *nodepool.Node) {
		cold := playback.ColdCapabilityRequestTimeout(
			node.StoredCapabilities(),
			node.EffectiveHWAccel(h.HWAccel),
			node.EffectiveHWDevice(hwDevice),
			compatRemoteNodeProbeFallbackTimeout,
		)
		if cold > budget {
			budget = cold
		}
	}
	if enumerator, ok := h.NodePlanner.(compatTranscodeNodeEnumerator); ok {
		lookup, canLookup := h.NodePlanner.(compatTranscodeNodeLookup)
		for _, nodeURL := range enumerator.TranscodeNodeURLs() {
			var node *nodepool.Node
			if canLookup {
				node, _ = lookup.TranscodeNodeByURL(nodeURL)
			}
			price(node)
		}
	}
	// Proxy nodes answer the audio-boost recipe sweep under this same
	// deadline, resolved through their own pool: the transcode lookup answers
	// nothing for a proxy URL, and a cold proxy whose report or override
	// out-prices the fallback would otherwise be canceled inside its own
	// budget and dropped from planning.
	if enumerator, ok := h.NodePlanner.(compatProxyNodeEnumerator); ok {
		lookup, canLookup := h.NodePlanner.(compatProxyNodeLookup)
		for _, nodeURL := range enumerator.ProxyNodeURLs() {
			var node *nodepool.Node
			if canLookup {
				node, _ = lookup.ProxyNodeByURL(nodeURL)
			}
			price(node)
		}
	}
	return budget
}

func (h *PlaybackHandler) remoteTranscodeStartTimeout(request transcodenode.TranscodeStartRequest, nodeProbeTimeoutMillis int64) time.Duration {
	if compatRemoteTranscodeStartTimeout > 0 {
		return compatRemoteTranscodeStartTimeout
	}
	if request.ToneMapMode == "" {
		timeout := 20 * time.Second
		if request.RequireReady || request.AutoFallbackReady {
			// The node answers only after its first manifest, which under
			// hw_accel=auto can follow an early exit on each safer path.
			timeout += transcodenode.TranscodeStartReadyMaxDuration
		}
		return timeout
	}
	timeout := playback.NormalizeProbeRequestTimeout(nodeProbeTimeoutMillis, h.toneMapCapabilityTimeout()) + playback.ManifestStartupTimeout
	if request.ToneMapPreflightRequired {
		timeout += tonemap.SourcePreflightTimeout(request.TotalDuration)
	}
	if request.RequireReady {
		timeout += transcodenode.TranscodeStartReadinessTimeout
	}
	return timeout
}

func compatToneMapProbeUnavailable(caps tonemap.ProbeResult, err error, policy tonemap.Policy, kind tonemap.SourceKind) bool {
	return (err != nil && kind != "" && !caps.SupportsPolicy(policy, kind)) || caps.ProbePending(policy, kind)
}

// compatToneMapCapabilityInventory returns both a planning union and per-node
// records so heterogeneous pools can be placed without losing executor identity.
func (h *PlaybackHandler) compatToneMapCapabilityInventory(ctx context.Context, timeout time.Duration) (tonemap.ProbeResult, map[string]tonemap.ProbeResult, error) {
	return h.compatToneMapCapabilityInventoryWithPolicy(ctx, timeout, h.playbackRoutingPolicy())
}

func (h *PlaybackHandler) compatToneMapCapabilityInventoryWithPolicy(
	ctx context.Context,
	timeout time.Duration,
	routingPolicy config.PlaybackRoutingPolicy,
) (tonemap.ProbeResult, map[string]tonemap.ProbeResult, error) {
	var available tonemap.ProbeResult
	byNode := make(map[string]tonemap.ProbeResult)
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type capabilityResult struct {
		probe tonemap.ProbeResult
		err   error
	}
	localAllowed := compatLocalHLSRouteAllowed(noderouting.WorkloadVideoTranscode, routingPolicy)
	var localResult capabilityResult
	var localWG sync.WaitGroup
	if localAllowed {
		localWG.Add(1)
		go func() {
			defer localWG.Done()
			localResult.probe, localResult.err = h.localToneMapCapabilities(fetchCtx)
		}()
	}

	var remoteResults []capabilityResult
	var nodeURLs []string
	workerAllowed := compatWorkerHLSRouteAllowed(noderouting.WorkloadVideoTranscode, routingPolicy)
	if enumerator, ok := h.NodePlanner.(compatTranscodeNodeEnumerator); ok && workerAllowed {
		nodeURLs = enumerator.TranscodeNodeURLs()
		remoteResults = make([]capabilityResult, len(nodeURLs))
		var wg sync.WaitGroup
		for i, nodeURL := range nodeURLs {
			wg.Add(1)
			go func(i int, nodeURL string) {
				defer wg.Done()
				remoteResults[i].probe, remoteResults[i].err = h.remoteToneMapCapabilities(fetchCtx, nodeURL)
			}(i, nodeURL)
		}
		wg.Wait()
	}
	localWG.Wait()

	var probeErr error
	for i, result := range remoteResults {
		if result.err != nil {
			probeErr = errors.Join(probeErr, result.err)
			continue
		}
		byNode[strings.TrimRight(nodeURLs[i], "/")] = result.probe
		available.Merge(result.probe)
	}
	if localAllowed {
		if localResult.err != nil {
			probeErr = errors.Join(probeErr, localResult.err)
		} else {
			available.Merge(localResult.probe)
		}
	}
	return available, byNode, probeErr
}

// applyCompatToneMapAvailability suppresses unsafe HDR video transcodes from a
// media source when no enabled validated executor can run them.
func (h *PlaybackHandler) applyCompatToneMapAvailability(ctx context.Context, source PlaybackMediaSource, capabilities tonemap.ProbeResult) PlaybackMediaSource {
	return applyCompatToneMapAvailabilityWithPolicy(source, capabilities, h.toneMapPolicy(ctx))
}

func applyCompatToneMapAvailabilityWithPolicy(source PlaybackMediaSource, capabilities tonemap.ProbeResult, policy tonemap.Policy) PlaybackMediaSource {
	if !source.SupportsTranscoding || compatHLSCopiesVideo(source) {
		return source
	}
	file := &models.MediaFile{
		ID:          source.Version.FileID,
		HDR:         source.Version.HDR,
		VideoTracks: source.Version.VideoTracks,
	}
	metadata := tonemap.MetadataForFile(file)
	if metadata.DynamicRange == "" || metadata.DynamicRange == playback.DynamicRangeSDRV3 {
		return source
	}
	if _, err := resolveCompatToneMapRecipeWithPolicy(file, capabilities, policy, ""); err != nil {
		source.SupportsTranscoding = false
	}
	return source
}

// compatVersionRequiresToneMap reports whether transcoding the catalog version's
// video would require an HDR-to-SDR executor.
func compatVersionRequiresToneMap(version catalog.FileVersion) bool {
	metadata := tonemap.MetadataForFile(&models.MediaFile{HDR: version.HDR, VideoTracks: version.VideoTracks})
	return metadata.DynamicRange != "" && metadata.DynamicRange != playback.DynamicRangeSDRV3
}

// compatTranscodeEligibility restricts transcode-node selection to nodes that
// can execute the resolved recipe: the surround downmix when one is needed, and
// a validated tone-map executor for the preferred policy mode and source kind.
// requiredToneMapMode pins the executor to one mode after a start failure
// downgraded the recipe; excluded holds the node URLs earlier attempts already
// exhausted, so a retry makes forward progress instead of following session
// affinity back to an executor that just rejected the recipe. A nil predicate
// means every pooled node is acceptable.
func (h *PlaybackHandler) compatTranscodeEligibility(
	ctx context.Context,
	file *models.MediaFile,
	videoTranscode bool,
	sourceAudioChannels int,
	requiredToneMapMode tonemap.Mode,
	excluded map[string]struct{},
	routingPolicy config.PlaybackRoutingPolicy,
) (func(*nodepool.Node) bool, error) {
	metadata := tonemap.MetadataForFile(file)
	requiresToneMap := videoTranscode && metadata.DynamicRange != "" && metadata.DynamicRange != playback.DynamicRangeSDRV3
	requiresAudioBoost := sourceAudioChannels > 2
	if !requiresToneMap && !requiresAudioBoost && len(excluded) == 0 {
		return nil, nil
	}

	audioBoostNodes := map[string]struct{}{}
	if requiresAudioBoost {
		audioBoostNodes, _ = h.compatAudioBoostNodeURLs(ctx, h.toneMapCapabilityTimeout())
	}
	var policy tonemap.Policy
	var kind tonemap.SourceKind
	var nodeCapabilities map[string]tonemap.ProbeResult
	if requiresToneMap {
		var err error
		policy, err = h.toneMapPolicyResult(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errToneMapCapabilityUnavailable, err)
		}
		kind = tonemap.ResolveSource(metadata).Kind
		if kind == "" || policy == tonemap.PolicyNone {
			return nil, errHDRTranscodeUnsupported
		}
		available, byNode, capabilityErr := h.compatToneMapCapabilityInventoryWithPolicy(
			ctx, h.toneMapCapabilityTimeout(), routingPolicy,
		)
		if requiredToneMapMode == tonemap.ModeHardware && policy.Allows(tonemap.ModeHardware) {
			policy = tonemap.PolicyHardwareOnly
		}
		if requiredToneMapMode != tonemap.ModeSoftware && available.ProbePending(policy, kind) {
			capabilityErr = errors.Join(capabilityErr, context.DeadlineExceeded)
		}
		if requiredToneMapMode != "" && !available.Supports(requiredToneMapMode, kind) && capabilityErr != nil {
			return nil, fmt.Errorf("%w: %w", errToneMapCapabilityUnavailable, capabilityErr)
		}
		if requiredToneMapMode == "" && available.PreferredMode(policy, kind) == "" {
			if capabilityErr != nil {
				return nil, fmt.Errorf("%w: %w", errToneMapCapabilityUnavailable, capabilityErr)
			}
			return nil, errHDRTranscodeUnsupported
		}
		nodeCapabilities = byNode
	}

	return func(node *nodepool.Node) bool {
		if node == nil {
			return false
		}
		nodeURL := strings.TrimRight(node.URL, "/")
		if _, skip := excluded[nodeURL]; skip {
			return false
		}
		if requiresAudioBoost {
			if _, supported := audioBoostNodes[nodeURL]; !supported {
				return false
			}
		}
		if !requiresToneMap {
			return true
		}
		if requiredToneMapMode != "" {
			return nodeCapabilities[nodeURL].Supports(requiredToneMapMode, kind)
		}
		return nodeCapabilities[nodeURL].PreferredMode(policy, kind) != ""
	}, nil
}

type compatWorkerRead struct {
	play      *PlaybackSession
	published bool
}

// resolveCompatHLSRouteOnNodeWithPolicy optionally pins worker execution to an
// already-running transcode node. Concurrent master requests can plan different
// nodes before one publishes its runtime; the losing request must then replace
// its whole provisional route around the published executor, including the
// executor reservation and any same-group proxy.
func (h *PlaybackHandler) resolveCompatHLSRouteOnNodeWithPolicy(
	ctx context.Context,
	session *playback.Session,
	file *models.MediaFile,
	source PlaybackMediaSource,
	requiredToneMapMode tonemap.Mode,
	requiredTranscodeURL string,
	reader compatWorkerRead,
	excludedNodes map[string]struct{},
	excludedShapes map[string]struct{},
	policy config.PlaybackRoutingPolicy,
) (noderouting.Decision, error) {
	request, err := h.compatHLSResolveRequest(
		ctx, session, file, source, requiredToneMapMode, requiredTranscodeURL, excludedNodes, excludedShapes, policy,
	)
	// A canceled capability request can leave only part of the node
	// inventory. Resolving that inventory can move a running worker or
	// release its reservation before the handler notices the cancellation.
	if ctx.Err() != nil {
		return noderouting.Decision{}, fmt.Errorf("%w: %w", playback.ErrManifestNotReady, ctx.Err())
	}
	if err != nil {
		return noderouting.Decision{}, err
	}
	// Reuse only a serving worker. Otherwise retain normal assignment
	// and error handling for an unhealthy, missing or drained node.
	request.ReadCurrentTranscode = reader.published && h.compatWorkerServing(request.CurrentTranscodeURL)
	request.ExclusiveStart = reader.play != nil && !reader.play.TranscodeStarted
	return noderouting.Resolve(noderouting.AdaptSessionPlanner(h.NodePlanner), request)
}

// compatHLSResolveRequest builds the route request for a Jellyfin-compatible
// HLS transcode: the workload, the capability filter for the frozen recipe,
// and the proxy filter for the client's access path.
func (h *PlaybackHandler) compatHLSResolveRequest(
	ctx context.Context,
	session *playback.Session,
	file *models.MediaFile,
	source PlaybackMediaSource,
	requiredToneMapMode tonemap.Mode,
	requiredTranscodeURL string,
	excludedNodes map[string]struct{},
	excludedShapes map[string]struct{},
	policy config.PlaybackRoutingPolicy,
) (noderouting.ResolveRequest, error) {
	videoTranscode := !compatHLSCopiesVideo(source)
	workload := noderouting.WorkloadRemux
	delivery := noderouting.DeliveryHLSRemux
	if videoTranscode {
		workload = noderouting.WorkloadVideoTranscode
		delivery = noderouting.DeliveryHLSVideo
	}
	eligible, err := h.compatTranscodeEligibility(ctx, file, videoTranscode,
		compatHLSRecipeSourceAudioChannels(source), requiredToneMapMode, excludedNodes, policy)
	if err != nil {
		return noderouting.ResolveRequest{}, err
	}
	if source.DVStripToHDR10 && !videoTranscode {
		eligible, excludedShapes = h.compatDVStripRouting(ctx, eligible, excludedShapes, compatHLSRecipeSourceAudioChannels(source))
	}
	if compatSourceTargetVideoCodec(source) == compatVideoCodecHEVC {
		eligible, excludedShapes = h.compatHEVCRouting(ctx, source, eligible, excludedShapes)
	}
	currentTranscodeURL := session.TranscodeNodeURL
	if requiredTranscodeURL != "" {
		requiredTranscodeURL = strings.TrimRight(requiredTranscodeURL, "/")
		baseEligible := eligible
		eligible = func(node *nodepool.Node) bool {
			return node != nil && strings.TrimRight(node.URL, "/") == requiredTranscodeURL &&
				(baseEligible == nil || baseEligible(node))
		}
		currentTranscodeURL = requiredTranscodeURL
	}
	return noderouting.ResolveRequest{
		Request: noderouting.Request{
			Workload: workload, Delivery: delivery,
			Policy: policy, ProxyAllowed: h.JWTSecret != "",
		},
		SessionID: session.ID, CurrentTranscodeURL: currentTranscodeURL,
		EstimatedBitrateKbps: source.Version.Bitrate,
		TranscodeEligible:    eligible,
		// Proxy egress only through a proxy the client can reach on its access
		// path; nil on the default path, so every healthy proxy stays eligible.
		ProxyEligible:    nodepool.ClientReachableVia(netaccess.PathFromContext(ctx), nil),
		ExcludedShapeIDs: excludedShapes,
		TranscodesAudio:  compatHLSTranscodesAudio(source),
	}, nil
}

func (h *PlaybackHandler) releaseCompatSessionReservation(sessionID string) {
	if releaser, ok := h.NodePlanner.(compatSessionReservationReleaser); ok {
		releaser.ReleaseSession(sessionID)
	}
}

// allow4KVideoTranscode reads the allow_4k_transcode server setting like the
// native playback handler: an unset row is the server default, and an
// unreadable setting denies.
func (h *PlaybackHandler) allow4KVideoTranscode(ctx context.Context) bool {
	if h.SettingsRepo == nil {
		return false
	}
	v, err := h.SettingsRepo.Get(ctx, config.Allow4KTranscodeSettingKey)
	return err == nil && config.AdminSettingEnabled(config.Allow4KTranscodeSettingKey, v)
}

// allowHEVCVideoEncoding reads opt-in HEVC encoding. Missing or unreadable
// settings fail closed and retain the H.264 ladder.
func (h *PlaybackHandler) allowHEVCVideoEncoding(ctx context.Context) bool {
	if h.SettingsRepo == nil {
		return false
	}
	v, err := h.SettingsRepo.Get(ctx, config.PlaybackAllowHEVCEncodingSettingKey)
	return err == nil && config.AdminSettingEnabled(config.PlaybackAllowHEVCEncodingSettingKey, v)
}

func is4KResolution(res string) bool {
	return access.CompareQuality(res, "2160p") >= 0
}

// compatVideoToolboxToneMapBitrateKbps chooses a resolution-aware bitrate for
// Jellyfin-compatible VideoToolbox tone maps. Those requests intentionally
// preserve source dimensions, so leaving the bitrate unset would make the
// encoder use its 1080p fallback even for 4K sources.
func compatVideoToolboxToneMapBitrateKbps(version catalog.FileVersion, recipe compatToneMapRecipe, clientBitrateKbps int) int {
	if clientBitrateKbps > 0 {
		return 0
	}
	if recipe.mode != tonemap.ModeHardware || recipe.hwAccel != tonemap.BackendVideoToolbox {
		return 0
	}

	height := 0
	for _, track := range version.VideoTracks {
		if track.Height > 0 {
			height = track.Height
			break
		}
	}
	if height == 0 {
		resolution := strings.ToLower(strings.TrimSpace(version.Resolution))
		switch resolution {
		case "8k":
			height = 4320
		case "4k", "uhd":
			height = 2160
		default:
			height, _ = strconv.Atoi(strings.TrimSuffix(resolution, "p"))
		}
	}

	switch {
	case height >= 2160:
		return 20_000
	case height >= 1080:
		return 6_000
	case height >= 720:
		return 2_000
	case height > 0:
		return 1_500
	case version.Bitrate > 0:
		return version.Bitrate
	default:
		return 0
	}
}

// compatTargetResolutionForBitrate is the encoder height a Jellyfin client's
// bitrate limit earns on Silo's shared ladder (playback.LadderClassForBitrate),
// fit to the source's aspect ratio. Empty leaves the source unscaled: at 20
// Mbps and above, and whenever the source already fits the class.
func compatTargetResolutionForBitrate(kbps int64, track models.VideoTrack) string {
	if kbps <= 0 {
		return ""
	}
	class := playback.LadderClassForBitrate(int(kbps), parseCompatFrameRate(track.FrameRate), compatTargetVideoCodec)
	if class >= 2160 {
		return ""
	}
	width, height := playback.FitLadderBox(track.Width, track.Height, class)
	switch {
	case height == 0:
		return strconv.Itoa(class) + "p"
	case width == track.Width && height == track.Height:
		return ""
	default:
		return strconv.Itoa(height) + "p"
	}
}

// NewPlaybackHandler creates a playback handler.
func NewPlaybackHandler(
	cfg *config.Config,
	content ContentService,
	codec *ResourceIDCodec,
	deviceProfiles *DeviceProfileStore,
	playbackStore CompatPlaybackStore,
	sessionMgr SessionManagerInterface,
	fileResolver FilePathResolver,
	storeProvider userstore.UserStoreProvider,
) *PlaybackHandler {
	transcodeDir := filepath.Join(os.TempDir(), "silo-transcode")
	ffmpegPath := ""
	hwAccel := ""
	segmentRetentionSeconds := 600
	if cfg != nil {
		if cfg.Playback.TranscodeDir != "" {
			transcodeDir = cfg.Playback.TranscodeDir
		}
		ffmpegPath = cfg.Playback.FFmpegPath
		hwAccel = cfg.Playback.HWAccel
		segmentRetentionSeconds = cfg.Playback.SegmentRetentionSeconds
	}

	h := &PlaybackHandler{
		cfg:                     cfg,
		content:                 content,
		codec:                   codec,
		deviceProfiles:          deviceProfiles,
		playbackStore:           playbackStore,
		sessionMgr:              sessionMgr,
		fileResolver:            fileResolver,
		storeProvider:           storeProvider,
		FFmpegPath:              ffmpegPath,
		HWAccel:                 hwAccel,
		TranscodeDir:            transcodeDir,
		SegmentRetentionSeconds: func() int { return segmentRetentionSeconds },
		tm:                      playback.NewTranscodeManager(),
	}
	h.SubtitleCache = playback.NewSubtitleCache(func() string { return h.TranscodeDir })
	// Wire the shared transcode manager with closures so it reads the handler's
	// (late-set) JWTSecret lazily, matching the native handler.
	h.tm.NodeKeysFn = func() nodeauth.Keyring { return h.NodeKeys }
	h.tm.NodeRecipesFn = func() playback.NodeRecipeDeleter {
		deleter, _ := h.RecipeNodeStore.(playback.NodeRecipeDeleter)
		return deleter
	}
	h.tm.Config = func() playback.TranscodeRuntimeConfig {
		lookupCtx, cancel := context.WithTimeout(context.Background(), h.transcodePresetLookupTimeout())
		defer cancel()
		return playback.TranscodeRuntimeConfig{
			TranscodeDir:            h.TranscodeDir,
			FFmpegPath:              h.FFmpegPath,
			HWAccel:                 h.HWAccel,
			HWDevice:                h.localHWDevice(),
			TranscodePreset:         h.transcodePreset(lookupCtx),
			SegmentRetentionSeconds: h.segmentRetentionSeconds(),
		}
	}
	h.tm.StartThrottler = func(ctx context.Context, session *playback.TranscodeSession) {
		playback.StartConfiguredTranscodeThrottler(ctx, h.SettingsRepo, session)
	}
	if reg, ok := sessionMgr.(interface {
		GetSession(string) (*playback.Session, error)
		RegisterReconstructed(*playback.Session) *playback.Session
		RegisterReconstructedWithLimits(context.Context, *playback.Session) (*playback.Session, error)
	}); ok {
		h.tm.Sessions = reg
	}
	if adder, ok := sessionMgr.(sessionExpirationHookAdder); ok {
		adder.AddExpirationHook(h.handleExpiredSession)
	}
	if registrar, ok := sessionMgr.(compatAdminEndRegistrar); ok {
		registrar.SetCompatAdminEnd(h.endUpstreamSessionAsAdmin)
	}
	return h
}

// compatAdminEndRegistrar and transportStopWatcher are probed for on the
// session manager at run time, so a manager without them would switch an
// administrator's end, or the abort of a progressive remux, off without a
// sign. The assertions below fail the build if the production manager stops
// providing either.
type compatAdminEndRegistrar interface {
	SetCompatAdminEnd(playback.CompatAdminEnd)
}

type transportStopWatcher interface {
	WatchTransportStop(sessionID string) (<-chan struct{}, func())
}

var (
	_ compatAdminEndRegistrar = (*playback.SessionManager)(nil)
	_ transportStopWatcher    = (*playback.SessionManager)(nil)
)

func (h *PlaybackHandler) handleExpiredSession(session *playback.Session) {
	if h == nil || session == nil {
		return
	}
	if h.playbackStore != nil {
		h.playbackStore.ExpireUpstreamSession(session.ID)
	}
	if h.tm == nil {
		return
	}
	sessionCopy := *session
	go h.tm.CloseTranscodeSession(sessionCopy.ID, sessionCopy.TranscodeNodeURL)
}

// endUpstreamSessionAsAdmin ends the play attached to an upstream session an
// administrator stopped or terminated, and reports whether it found one.
// Stopping the native session does not end a Jellyfin play: the client's next
// segment, manifest or progress request would rebuild the session from the
// play's row and adopt the transcode, which runs in this handler's manager.
// The row is retired first, so those requests answer not found on every
// server sharing the store, and then the local transcode is closed.
//
// Only a play whose stream the server produces is ended this way. A
// direct-play play keeps its row (adminEndRetiresPlay) and is not reported
// as found.
//
// The native session is left to the administrator path that called this,
// which stops it and records the play. A request already past its row lookup
// can still rebuild what this ends, and no later request reaches what it
// rebuilt. After the session stop, it registers the session and a transcode
// again, and the idle sweep reaps the session and closes the transcode.
// Between the close below and the session stop, it restarts the transcode
// under a session that is then stopped, which no expiry hook reaches; the
// second close, once the session has stopped, is for that transcode.
func (h *PlaybackHandler) endUpstreamSessionAsAdmin(ctx context.Context, upstreamSessionID string) bool {
	if h == nil || h.playbackStore == nil || upstreamSessionID == "" {
		return false
	}
	retired, err := h.playbackStore.RetireUpstreamSession(upstreamSessionID)
	if err != nil {
		slog.WarnContext(ctx, "jellycompat could not retire a play an administrator ended; retrying", "component", "jellycompat",
			"upstream_session_id", upstreamSessionID, "error", err)
		h.scheduleCompatAdminEndRetry(upstreamSessionID, time.Now().Add(playback.MaxTokenTTL), 1)
	}
	if h.tm != nil {
		h.tm.CloseTranscodeSession(upstreamSessionID, "")
		if retired {
			h.closeTranscodeOnceSessionStops(upstreamSessionID)
		}
	}
	return retired
}

// compatAdminEndStopWait bounds the wait for the administrator path to stop
// the native session of a play this handler retired. The stop follows the
// retirement at once; the bound only ends the wait if it never comes.
const compatAdminEndStopWait = 30 * time.Second

// closeTranscodeOnceSessionStops closes the play's transcode again once its
// native session has stopped, so a transcode a request started in between is
// not left without a session to expire it. A session this server does not
// hold counts as stopped, and closing an absent transcode does nothing.
func (h *PlaybackHandler) closeTranscodeOnceSessionStops(upstreamSessionID string) {
	watcher, ok := h.sessionMgr.(transportStopWatcher)
	if !ok {
		return
	}
	stopped, release := watcher.WatchTransportStop(upstreamSessionID)
	go func() {
		defer release()
		select {
		case <-stopped:
		case <-time.After(compatAdminEndStopWait):
		}
		h.tm.CloseTranscodeSession(upstreamSessionID, "")
	}()
}

// scheduleCompatAdminEndRetry repeats a retirement whose write failed until
// the store accepts it, as scheduleCompatTerminalHide does for a client's
// stop, so the other servers do not keep routing the play. It retries by
// upstream session, not by play: a server that does not hold the play never
// learned its id. deadline is the default lifetime of a play's row.
func (h *PlaybackHandler) scheduleCompatAdminEndRetry(upstreamSessionID string, deadline time.Time, attempt int) {
	time.AfterFunc(compatTerminalRetryDelay(attempt), func() {
		if !time.Now().Before(deadline) {
			return
		}
		if _, err := h.playbackStore.RetireUpstreamSession(upstreamSessionID); err != nil {
			h.scheduleCompatAdminEndRetry(upstreamSessionID, deadline, attempt+1)
		}
	})
}

// localHWDevice is the configured playback.hw_device for transcodes this API
// host runs itself. Remote dispatch resolves the executor's own device instead.
func (h *PlaybackHandler) localHWDevice() string {
	if h.cfg == nil {
		return ""
	}
	return h.cfg.Playback.HWDevice
}

const compatTranscodePresetLookupTimeout = 2 * time.Second

func (h *PlaybackHandler) transcodePresetLookupTimeout() time.Duration {
	if h != nil && h.transcodePresetTimeout > 0 {
		return h.transcodePresetTimeout
	}
	return compatTranscodePresetLookupTimeout
}

func (h *PlaybackHandler) settingsTranscodePreset(ctx context.Context) (string, bool) {
	if h.SettingsRepo == nil {
		return "", false
	}
	v, err := h.SettingsRepo.Get(ctx, config.PlaybackTranscodePresetSettingKey)
	if err != nil {
		h.transcodePresetMu.Lock()
		prev := h.lastTranscodePreset
		h.transcodePresetMu.Unlock()
		return prev, prev != ""
	}
	preset := ""
	if strings.TrimSpace(v) != "" {
		preset = config.PlaybackTranscodePreset(v)
	}
	h.transcodePresetMu.Lock()
	h.lastTranscodePreset = preset
	h.transcodePresetMu.Unlock()
	return preset, preset != ""
}

func (h *PlaybackHandler) transcodePreset(ctx context.Context) string {
	if preset, ok := h.settingsTranscodePreset(ctx); ok {
		return preset
	}
	if h.PlaybackConfig != nil {
		if preset := strings.TrimSpace(h.PlaybackConfig().TranscodePreset); preset != "" {
			return config.PlaybackTranscodePreset(preset)
		}
	}
	if h.cfg != nil && strings.TrimSpace(h.cfg.Playback.TranscodePreset) != "" {
		return config.PlaybackTranscodePreset(h.cfg.Playback.TranscodePreset)
	}
	return config.DefaultPlaybackTranscodePreset
}

func (h *PlaybackHandler) segmentRetentionSeconds() int {
	if h.SegmentRetentionSeconds != nil {
		return h.SegmentRetentionSeconds()
	}
	return 600
}

func (h *PlaybackHandler) playbackRoutingPolicy() config.PlaybackRoutingPolicy {
	if h.PlaybackConfig != nil {
		return config.EffectivePlaybackRoutingPolicy(h.PlaybackConfig().Routing)
	}
	if h.cfg != nil {
		return config.EffectivePlaybackRoutingPolicy(h.cfg.Playback.Routing)
	}
	return config.DefaultPlaybackRoutingPolicy()
}

// compatProgressiveRemuxRouteAvailable reports whether a Jellyfin client may
// use any progressive-remux transport admitted by the current policy. This is
// a structural check only: temporary node capacity remains a runtime concern.
func compatProgressiveRemuxRouteAvailable(policy config.PlaybackRoutingPolicy, proxyAllowed bool) bool {
	routes, err := noderouting.Candidates(noderouting.Request{
		Workload: noderouting.WorkloadRemux, Delivery: noderouting.DeliveryProgressiveRemux,
		Policy: policy, ProxyAllowed: proxyAllowed,
	})
	return err == nil && len(routes.Candidates) > 0
}

func (h *PlaybackHandler) compatTranscodeNodeID(nodeURL string, planned *nodepool.Node) int {
	normalizedURL := strings.TrimRight(nodeURL, "/")
	if planned != nil && strings.TrimRight(planned.URL, "/") == normalizedURL {
		return planned.ID
	}
	lookup, ok := h.NodePlanner.(compatTranscodeNodeLookup)
	if !ok {
		return 0
	}
	node, found := lookup.TranscodeNodeByURL(nodeURL)
	if !found || node == nil {
		return 0
	}
	return node.ID
}

// CleanupOrphanedTranscodes removes stale per-session transcode dirs, sparing
// those whose recipe card still exists. Delegates to the shared manager.
func (h *PlaybackHandler) CleanupOrphanedTranscodes() (int, error) {
	return h.tm.CleanupOrphanedTranscodes()
}

// buildProxyRedirectURL signs a stream token and builds the redirect URL for
// the given proxy node (the planner's pick for this session) on the client's
// access path. A proxy with no origin on that path is an error, which every
// caller treats like an unavailable proxy transport: the reservation is
// released and the stream is served from this server.
func (h *PlaybackHandler) buildProxyRedirectURL(
	playSessionID string,
	upstreamSessionID string,
	method string,
	file *models.MediaFile,
	source PlaybackMediaSource,
	compatSession *Session,
	createdAt time.Time,
	transcodeNodeURL string,
	seekSeconds float64,
	proxyNode *nodepool.Node,
	path netaccess.Path,
) (string, error) {
	if proxyNode == nil || h.JWTSecret == "" {
		return "", fmt.Errorf("proxy transport unavailable")
	}
	base := proxyNode.ClientURLFor(path)
	if base == "" {
		return "", fmt.Errorf("proxy %d has no client origin on access path %q", proxyNode.ID, path.Provider)
	}

	audioTrackIndex := 0
	if resolvedAudioTrackIndex, ok := compatAudioTrackIndex(source); ok {
		audioTrackIndex = resolvedAudioTrackIndex
	}

	sourceAudioChannels := 0
	if method == string(playback.PlayTranscode) {
		sourceAudioChannels = compatHLSRecipeSourceAudioChannels(source)
	} else if method == string(playback.PlayRemux) && source.TranscodeAudio {
		sourceAudioChannels = compatSourceAudioChannels(source)
	}
	targetAudioCodec := compatTargetAudioCodec
	if method == string(playback.PlayTranscode) && !compatHLSTranscodesAudio(source) {
		targetAudioCodec = compatCopyCodec
	}
	claims := streamtoken.Claims{
		SessionID:              upstreamSessionID,
		MediaPath:              file.FilePath,
		PlayMethod:             method,
		TranscodeAudio:         source.TranscodeAudio,
		TargetCodecAudio:       targetAudioCodec,
		AudioTrackIndex:        audioTrackIndex,
		SourceAudioChannels:    sourceAudioChannels,
		AudioOnly:              file.IsAudioOnly(),
		TranscodeNode:          transcodeNodeURL,
		DVProfile:              file.PrimaryDVProfile(),
		RoutingWorkload:        string(noderouting.WorkloadDirectPlay),
		RoutingExecution:       string(noderouting.ExecutionNone),
		RoutingEgress:          string(noderouting.EgressProxy),
		RoutingEgressNodeID:    proxyNode.ID,
		RoutingNetworkProvider: new(path.Provider),
	}
	switch method {
	case string(playback.PlayRemux):
		if !source.TranscodeAudio {
			claims.CopyAudioCodec = compatSourceAudioCodec(source)
		}
		claims.RoutingWorkload = string(noderouting.WorkloadRemux)
		claims.RoutingExecution = string(noderouting.ExecutionProxy)
		claims.RoutingExecutionNodeID = proxyNode.ID
	case string(playback.PlayTranscode):
		if targetAudioCodec == compatCopyCodec {
			claims.CopyAudioCodec = compatSourceAudioCodec(source)
		}
		claims.RoutingWorkload = string(noderouting.WorkloadVideoTranscode)
		if compatHLSCopiesVideo(source) {
			claims.RoutingWorkload = string(noderouting.WorkloadRemux)
		}
		claims.RoutingExecution = string(noderouting.ExecutionTranscode)
		claims.RoutingExecutionNodeID = h.compatTranscodeNodeID(transcodeNodeURL, nil)
	}
	if playback.IsAudioToAACStereoDownmixV3(claims.SourceAudioChannels, claims.TargetCodecAudio, claims.TargetAudioChannels) {
		// Compatibility AAC output is stereo by default. Freeze that effective
		// value so the proxy's versioned route can validate the whole downmix
		// shape before starting FFmpeg.
		claims.TargetAudioChannels = 2
		switch method {
		case string(playback.PlayTranscode):
			claims.PlayMethod = streamtoken.PlayMethodAudioDownmixTranscode
		case string(playback.PlayRemux):
			claims.PlayMethod = streamtoken.PlayMethodAudioDownmixRemux
		}
	} else {
		// SourceAudioChannels is meaningful only inside the versioned recipe.
		// Keep ordinary tokens safe for mixed-generation proxy fleets.
		claims.SourceAudioChannels = 0
	}
	if claims.SourceAudioChannels == 0 && method == string(playback.PlayTranscode) && !compatHLSCopiesVideo(source) && compatVersionRequiresToneMap(source.Version) {
		// Older binaries do not understand the frozen tone-map claims. Give them
		// a method they reject rather than let a proxy serve HDR bytes the plan
		// promised as tone-mapped SDR.
		claims.PlayMethod = streamtoken.PlayMethodToneMapTranscode
	}
	if method == string(playback.PlayTranscode) && compatHLSCopiesVideo(source) {
		claims.PlayMethod = streamtoken.PlayMethodCopyFMP4Transcode
		claims.CopyFMP4RecipeVersion = playback.CopyFMP4RecipeVersion
		claims.CopyVideoMPEGTS = source.HLSRemuxMPEGTS
		claims.KeyframePlaylist = source.KeyframePlaylist
	}
	if compatSession != nil {
		claims.UserID = compatSession.StreamAppUserID
		claims.ProfileID = compatSession.ProfileID
		claims.MediaFileID = source.FileID
	}
	if !createdAt.IsZero() {
		claims.OriginalStartedAtUnixNano = createdAt.UnixNano()
	}
	token, err := auth.SignStreamTokenFor(h.StreamTokens, h.JWTSecret, proxyNode, claims, 24*time.Hour)
	if err != nil {
		return "", err
	}

	switch method {
	case string(playback.PlayDirect):
		return nodepool.NodeEndpoint(base, "/stream/direct/"+token), nil
	case string(playback.PlayRemux):
		remuxPath := "/stream/remux/"
		if claims.PlayMethod == streamtoken.PlayMethodAudioDownmixRemux {
			remuxPath = "/stream/remux/audio-v2/"
		}
		redirectURL := nodepool.NodeEndpoint(base, remuxPath+token)
		if seekSeconds > 0 {
			redirectURL += "?seek=" + strconv.FormatFloat(seekSeconds, 'f', -1, 64)
		}
		return redirectURL, nil
	case string(playback.PlayTranscode):
		return nodepool.NodeEndpoint(base,
			"/stream/transcode/"+token+"/master.m3u8?"+playback.SourceTimelineQueryParam+"=1"), nil
	default:
		return "", fmt.Errorf("unsupported proxy method %q", method)
	}
}

// clampSeekSeconds caps a client-supplied seek position to the longest
// negotiated source duration. Clients sometimes pass StartTimeTicks values
// that exceed the source runtime (e.g. when a stale resume position is read
// from a Played item). Letting that through makes ffmpeg seek past EOF and
// stalls the HLS pipeline (1+s init.mp4 latency, dead segments after init).
func clampSeekSeconds(seekSeconds float64, sources []PlaybackMediaSource) float64 {
	if seekSeconds <= 0 {
		return 0
	}
	var maxDuration float64
	for _, s := range sources {
		if d := float64(s.Version.Duration); d > maxDuration {
			maxDuration = d
		}
	}
	if maxDuration > 0 && seekSeconds > maxDuration {
		return maxDuration
	}
	return seekSeconds
}

// remoteDispatchHWAccel picks the acceleration backend to name in a start
// request to one node: that node's own hw_accel_override when it carries one,
// and otherwise the cluster-wide setting this host runs under. A node under an
// override resolves to its own answer regardless, so naming it keeps the
// request and what runs in agreement. The cluster value passes through
// untouched otherwise — "auto" included, because the node honors a named
// backend verbatim and must be left to resolve it against live hardware. This
// mirrors the v1 dispatch path in internal/api/handlers/playback_v3.go.
func (h *PlaybackHandler) remoteDispatchHWAccel(nodeURL string) string {
	lookup, ok := h.NodePlanner.(compatTranscodeNodeLookup)
	if !ok {
		return h.HWAccel
	}
	node, found := lookup.TranscodeNodeByURL(nodeURL)
	if !found {
		return h.HWAccel
	}
	return node.EffectiveHWAccel(h.HWAccel)
}

// compatRemoteAutoFallbackEligible reports a video transcode dispatched with
// hw_accel=auto and no tone map. The node can fall back to a safer path for
// it, but only while it waits for the first manifest, and only the node knows
// whether its live hardware enables that fallback.
func compatRemoteAutoFallbackEligible(request transcodenode.TranscodeStartRequest) bool {
	return request.ToneMapMode == "" &&
		!strings.EqualFold(strings.TrimSpace(request.TargetCodecVideo), compatCopyCodec) &&
		strings.EqualFold(strings.TrimSpace(request.HWAccel), "auto")
}

// startRemoteTranscode submits a frozen compatibility recipe to a selected node.
func (h *PlaybackHandler) startRemoteTranscode(
	ctx context.Context,
	playSessionID string,
	upstreamSessionID string,
	source PlaybackMediaSource,
	file *models.MediaFile,
	initialSeekSeconds float64,
	transcodeNodeURL string,
) error {
	return h.startRemoteTranscodeWithToneMapMode(
		ctx, playSessionID, upstreamSessionID, source, file,
		initialSeekSeconds, transcodeNodeURL, "", false,
	)
}

// startRemoteTranscodeWithToneMapMode is startRemoteTranscode with a required
// tone-map mode. requireKeyframePlan rejects a node that keeps FFmpeg's
// playlist: a restart of a session whose player holds the planned one.
func (h *PlaybackHandler) startRemoteTranscodeWithToneMapMode(
	ctx context.Context,
	playSessionID string,
	upstreamSessionID string,
	source PlaybackMediaSource,
	file *models.MediaFile,
	initialSeekSeconds float64,
	transcodeNodeURL string,
	requiredToneMapMode tonemap.Mode,
	requireKeyframePlan bool,
) error {
	// Remote contenders for one upstream session single-flight across route
	// binding, node start, and durable publication. This uses a dedicated key,
	// so a local software fallback can still proceed and win through the normal
	// session lifecycle fence while a node request is slow.
	if h.tm != nil {
		remoteStartUnlock := h.tm.LockSessionLifecycle("compat-remote-start\x00" + upstreamSessionID)
		defer remoteStartUnlock()
		if h.tm.GetTranscodeSession(upstreamSessionID) != nil {
			return errRemoteStartAdoptedLocal
		}
	}
	if h.playbackStore != nil {
		expectedSourceAudioChannels := compatHLSRecipeSourceAudioChannels(source)
		expectedAudioTrackIndex := compatAudioTrackIndexOrDefault(source)
		current, ok := h.playbackStore.Get(playSessionID)
		if ok {
			selected := findMediaSource(current, source.ID)
			if current.UpstreamSessionID != upstreamSessionID || selected != nil &&
				!compatOptionalIntEqual(selected.SelectedAudioStreamIndex, source.SelectedAudioStreamIndex) {
				return errUpstreamReplaced
			}
		}
		if ok && current.TranscodeStarted && current.Recipe != nil && current.Recipe.TranscodeNodeURL != "" &&
			current.Recipe.MediaFileID == source.FileID &&
			compatRecipeTargetVideoMatchesSource(current.Recipe, source) &&
			current.Recipe.SourceAudioChannels == expectedSourceAudioChannels &&
			current.Recipe.AudioTrackIndex == expectedAudioTrackIndex &&
			current.Recipe.RequireAudioTrack == compatRequiresAudioTrack(source) &&
			playback.ValidateCopyFMP4RecipeCard(*current.Recipe) == nil {
			// A drained node runs no session, so the runtime recorded on it is
			// gone; start a fresh one instead of pinning the client to it.
			drain, canDrain := h.NodePlanner.(compatTranscodeNodeDrain)
			if upstream, sessionErr := h.sessionMgr.GetSession(upstreamSessionID); sessionErr == nil && upstream != nil &&
				strings.TrimRight(upstream.TranscodeNodeURL, "/") == strings.TrimRight(current.Recipe.TranscodeNodeURL, "/") &&
				(!canDrain || !drain.TranscodeNodeDrained(current.Recipe.TranscodeNodeURL)) {
				return &remoteStartAdoptedRemoteError{nodeURL: current.Recipe.TranscodeNodeURL}
			}
		}
	}
	sourceAudioChannels := compatHLSRecipeSourceAudioChannels(source)
	hevcEncoding := compatSourceTargetVideoCodec(source) == compatVideoCodecHEVC
	if sourceAudioChannels > 0 || hevcEncoding {
		capabilityCtx, cancelCapabilityFetch := context.WithTimeout(ctx, h.toneMapCapabilityTimeout())
		info, capabilityErr := h.remoteToneMapCapabilityInfo(capabilityCtx, nodeauth.TargetTranscode, transcodeNodeURL)
		cancelCapabilityFetch()
		if capabilityErr != nil {
			return fmt.Errorf("load transcode node recipe capabilities: %w", capabilityErr)
		}
		if sourceAudioChannels > 0 && !compatSupportsAudioBoost(info.Transformations) {
			return fmt.Errorf("transcode node does not support %s recipe %s", playback.TransformationAudioToAACV3, playback.TransformationAudioToAACRecipeVersionV3)
		}
		if hevcEncoding && !compatSupportsHEVCEncoding(info.Transformations) {
			// Keep the negotiated codec and packaging frozen. The caller can
			// exclude this node and try another executor without sending it a
			// recipe it cannot run or silently replacing HEVC with H.264.
			return fmt.Errorf("transcode node does not support %s recipe %s", playback.TransformationVideoToHEVCV3, playback.TransformationVideoToHEVCRecipeVersionV3)
		}
	}
	if source.DVStripToHDR10 && compatHLSCopiesVideo(source) && !h.compatTranscodeNodeCanStrip(transcodeNodeURL) {
		return fmt.Errorf("transcode node does not support %s recipe %s", playback.TransformationServerDV7HDR10V3, compatDVStripRecipeVersion)
	}
	if h.sessionMgr != nil {
		if err := h.sessionMgr.SetTranscodeNodeURL(upstreamSessionID, transcodeNodeURL); err != nil {
			return fmt.Errorf("bind transcode node: %w", err)
		}
	}
	if !compatHLSCopiesVideo(source) && is4KResolution(source.Version.Resolution) && !h.allow4KVideoTranscode(ctx) {
		return errTranscode4KDisallowed
	}
	if d := float64(source.Version.Duration); d > 0 && initialSeekSeconds > d {
		initialSeekSeconds = d
	}
	if initialSeekSeconds < 0 {
		initialSeekSeconds = 0
	}
	segmentDuration := h.compatSegmentDuration()
	startSegmentNumber := 0
	if initialSeekSeconds > 0 && segmentDuration > 0 {
		startSegmentNumber = int(initialSeekSeconds / float64(segmentDuration))
	}
	streamOriginSeconds := 0.0
	copySeekAnchorResolved := source.SiloSeekReanchor && compatHLSCopiesVideo(source)
	if copySeekAnchorResolved {
		var seekErr error
		streamOriginSeconds, startSegmentNumber, seekErr = playback.ResolveCopySeekAnchor(ctx, h.FFmpegPath, file.FilePath, initialSeekSeconds, segmentDuration)
		if seekErr != nil {
			return fmt.Errorf("resolve compatibility seek anchor: %w", seekErr)
		}
	}
	sourceVideoCodec, sourceVideoProfile, sourceVideoBitDepth := playback.SourceVideoTranscodeFacts(file)
	sourceVideoWidth, sourceVideoHeight := playback.SourceVideoDimensions(file)
	toneMapRecipe := compatToneMapRecipe{}
	var toneMapProbe tonemap.ProbeResult
	nodeProbeTimeoutMillis := int64(0)
	if !compatHLSCopiesVideo(source) {
		metadata := tonemap.MetadataForFile(file)
		var requiredPolicy tonemap.Policy
		if requiredToneMapMode != "" {
			var policyErr error
			requiredPolicy, policyErr = h.toneMapPolicyResult(ctx)
			if policyErr != nil {
				return fmt.Errorf("%w: %w", errToneMapCapabilityUnavailable, policyErr)
			}
			if !requiredPolicy.Allows(requiredToneMapMode) {
				return errHDRTranscodeUnsupported
			}
		}
		if metadata.DynamicRange != "" && metadata.DynamicRange != playback.DynamicRangeSDRV3 {
			var capabilityErr error
			capabilityCtx, cancelCapabilityFetch := context.WithTimeout(ctx, h.toneMapCapabilityTimeout())
			var info playback.HWAccelInfo
			info, capabilityErr = h.remoteToneMapCapabilityInfo(capabilityCtx, nodeauth.TargetTranscode, transcodeNodeURL)
			toneMapProbe = info.ToneMapProbe()
			nodeProbeTimeoutMillis = info.ProbeRequestTimeoutMillis
			cancelCapabilityFetch()
			if capabilityErr != nil {
				err := fmt.Errorf("load transcode node tone-map capabilities: %w", capabilityErr)
				if requiredToneMapMode == tonemap.ModeSoftware && ctx.Err() == nil {
					return fmt.Errorf("%w: %w", errRemoteSoftwareToneMapStartFailed, err)
				}
				return err
			}
		}
		var toneMapErr error
		if requiredToneMapMode != "" {
			toneMapRecipe, toneMapErr = resolveCompatToneMapRecipeWithPolicy(file, toneMapProbe, requiredPolicy, requiredToneMapMode)
		} else {
			toneMapRecipe, toneMapErr = h.resolveCompatToneMapRecipe(ctx, file, toneMapProbe, requiredToneMapMode)
		}
		if toneMapErr != nil {
			kind := tonemap.ResolveSource(metadata).Kind
			if requiredToneMapMode == tonemap.ModeSoftware && kind != "" && !toneMapProbe.Supports(tonemap.ModeSoftware, kind) {
				return fmt.Errorf("%w: %w", errRemoteSoftwareToneMapStartFailed, toneMapErr)
			}
			return toneMapErr
		}
		if toneMapErr = requireCompatToneMapMode(&toneMapRecipe, toneMapProbe.Capabilities, requiredToneMapMode); toneMapErr != nil {
			if requiredToneMapMode == tonemap.ModeSoftware && !toneMapProbe.Supports(tonemap.ModeSoftware, toneMapRecipe.sourceKind) {
				return fmt.Errorf("%w: %w", errRemoteSoftwareToneMapStartFailed, toneMapErr)
			}
			return toneMapErr
		}
	}

	// A Jellyfin transcode runs under its playback session's own id.
	reqBody := transcodenode.TranscodeStartRequest{
		SessionID:              upstreamSessionID,
		PlaybackSessionID:      upstreamSessionID,
		MediaFileID:            file.ID,
		InputPath:              file.FilePath,
		SourceVideoCodec:       sourceVideoCodec,
		SourceVideoProfile:     sourceVideoProfile,
		SourceVideoBitDepth:    sourceVideoBitDepth,
		SourceVideoProgressive: playback.SourceVideoProgressive(file),
		SourceVideoWidth:       sourceVideoWidth,
		SourceVideoHeight:      sourceVideoHeight,
		SourceFrameRate:        playback.FileFrameRate(file),
		SeekSeconds:            initialSeekSeconds,
		StreamOriginSeconds:    streamOriginSeconds,
		CopySeekAnchorResolved: copySeekAnchorResolved,
		StartSegmentNumber:     startSegmentNumber,
		SubtitleBurnIn:         source.SubtitleBurnIn,
		SubtitleTrackIndex:     source.SubtitleTrackIndex,
		SubtitleCodec:          source.SubtitleCodec,
		TargetBitrateKbps:      source.TargetBitrateKbps,
		TargetResolution:       source.TargetResolution,
		TargetAudioChannels:    source.TargetAudioChannels,
		TargetCodecVideo:       compatSourceTargetVideoCodec(source),
		TargetCodecAudio:       compatTargetAudioCodec,
		VideoSampleEntry:       compatSourceVideoSampleEntry(source),
		SegmentDuration:        segmentDuration,
		HWAccel:                h.remoteDispatchHWAccel(transcodeNodeURL),
		TranscodePreset:        h.transcodePreset(ctx),
		AudioTrackIndex:        compatAudioTrackIndexOrDefault(source),
		RequireAudioTrack:      compatRequiresAudioTrack(source),
		SourceAudioChannels:    compatHLSRecipeSourceAudioChannels(source),
		TotalDuration:          float64(source.Version.Duration),
		RequireReady:           toneMapRecipe.mode != "",
		ThrottleSeconds:        playback.ConfiguredTranscodeThrottleSeconds(ctx, h.SettingsRepo),
	}
	if h.sessionMgr != nil {
		if upstream, err := h.sessionMgr.GetSession(upstreamSessionID); err == nil && upstream != nil {
			reqBody.UserID, reqBody.ProfileID = upstream.UserID, upstream.ProfileID
		}
	}
	if playback.IsAudioToAACStereoDownmixV3(reqBody.SourceAudioChannels, reqBody.TargetCodecAudio, reqBody.TargetAudioChannels) {
		reqBody.AudioRecipeVersion = playback.TransformationAudioToAACRecipeVersionV3
		reqBody.TargetAudioChannels = 2
		reqBody.RequireReady = true
	} else {
		reqBody.SourceAudioChannels = 0
	}
	if toneMapRecipe.mode != "" {
		reqBody.ToneMapPolicy = toneMapRecipe.policy
		reqBody.ToneMapMode = toneMapRecipe.mode
		reqBody.ToneMapSourceKind = toneMapRecipe.sourceKind
		reqBody.ToneMapRecipeVersion = toneMapRecipe.recipeVersion
		reqBody.ToneMapPreflightRequired = toneMapRecipe.preflightRequired
		reqBody.ToneMapSourceRevision = toneMapRecipe.sourceRevision
		reqBody.ToneMapDVConfigPresent = toneMapRecipe.dvConfigPresent
		reqBody.ToneMapDVBLCompatIDPresent = toneMapRecipe.dvBLCompatIDPresent
		reqBody.ToneMapDVBLPresent = toneMapRecipe.dvBLPresent
		reqBody.ToneMapDVRPUPresent = toneMapRecipe.dvRPUPresent
		reqBody.HWAccel = toneMapRecipe.hwAccel
	}
	autoVideoToolboxBitrate := compatVideoToolboxToneMapBitrateKbps(source.Version, toneMapRecipe, source.TargetBitrateKbps)
	if autoVideoToolboxBitrate > 0 && (reqBody.TargetBitrateKbps == 0 || autoVideoToolboxBitrate < reqBody.TargetBitrateKbps) {
		reqBody.TargetBitrateKbps = autoVideoToolboxBitrate
	}
	if compatHLSCopiesVideo(source) {
		reqBody.TargetCodecVideo = compatCopyCodec
		reqBody.VideoSampleEntry, reqBody.VideoBitstreamFilter = compatCopyVideoRecipe(source, file.PrimaryDVProfile())
		reqBody.CopyVideoMPEGTS = source.HLSRemuxMPEGTS
		reqBody.KeyframePlaylist = source.KeyframePlaylist
		reqBody.CopyFMP4RecipeVersion = playback.CopyFMP4RecipeVersion
	}
	if !compatHLSTranscodesAudio(source) {
		reqBody.TargetCodecAudio = compatCopyCodec
		reqBody.CopyAudioCodec = compatSourceAudioCodec(source)
	}
	// Jellyfin-compat remote starts are not otherwise waited on. Let the node
	// wait only when its live auto pipeline can fall back.
	reqBody.AutoFallbackReady = compatRemoteAutoFallbackEligible(reqBody)
	// An explicit hardware backend has no pipeline, but the node's decoder can
	// still reject the source, and the node moves to CPU decoding only for a
	// start it waits on.
	if playback.HardwareDecodeRetryEligible(playback.TranscodeOpts{
		HWAccel:             reqBody.HWAccel,
		ToneMapMode:         reqBody.ToneMapMode,
		TargetCodecVideo:    reqBody.TargetCodecVideo,
		SourceVideoCodec:    reqBody.SourceVideoCodec,
		SourceVideoProfile:  reqBody.SourceVideoProfile,
		SourceVideoBitDepth: reqBody.SourceVideoBitDepth,
	}) {
		reqBody.RequireReady = true
	}

	// The grant names the node the start is signed for. Every start, the first
	// candidate's or a later one's, mints its own.
	if h.SourceGrants != nil {
		nodeID, err := nodepool.SignedTranscodeNodeID(h.NodeKeys, transcodeNodeURL)
		if err != nil {
			return fmt.Errorf("grant transcode node its source: %w", err)
		}
		grant, err := nodesource.GrantFile(ctx, h.SourceGrants, nodeID, file)
		if err != nil {
			return fmt.Errorf("grant transcode node its source: %w", err)
		}
		reqBody.SourceGrant = grant
	}

	var atCapacity bool
	dispatch := func(request transcodenode.TranscodeStartRequest) (transcodenode.TranscodeStartResponse, int, bool, error) {
		body, err := json.Marshal(request)
		if err != nil {
			return transcodenode.TranscodeStartResponse{}, 0, false, fmt.Errorf("marshal transcode request: %w", err)
		}
		requestCtx, cancel := context.WithTimeout(ctx, h.remoteTranscodeStartTimeout(request, nodeProbeTimeoutMillis))
		defer cancel()
		httpReq, err := http.NewRequestWithContext(requestCtx, http.MethodPost, nodepool.NodeEndpoint(transcodeNodeURL, "/transcode/start"), strings.NewReader(string(body)))
		if err != nil {
			return transcodenode.TranscodeStartResponse{}, 0, false, fmt.Errorf("build transcode request: %w", logredact.SanitizeURLError(err))
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if err := nodeauth.SignTranscode(httpReq, transcodeNodeURL, h.NodeKeys); err != nil {
			return transcodenode.TranscodeStartResponse{}, 0, false, fmt.Errorf("sign transcode request: %w", err)
		}
		resp, err := telemetry.DoTrustedNode(transcodeproxy.NodeClient(), httpReq, "transcode_start")
		if err != nil {
			nodepool.ReportConnectFailure(h.NodePlanner, transcodeNodeURL, err)
			startErr := fmt.Errorf("remote transcode start failed: %w", logredact.SanitizeURLError(err))
			if nodepool.IsConnectFailure(err) {
				// Stopped in the background rather than by the caller, which
				// would wait on the unreachable node before trying another.
				h.tm.StopRemoteTranscodeAfterFailure(upstreamSessionID, transcodeNodeURL, err)
				return transcodenode.TranscodeStartResponse{}, 0, false, startErr
			}
			return transcodenode.TranscodeStartResponse{}, 0, true, startErr
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusAccepted {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			// The caller tries the next candidate on any refused start; a
			// node at its own job cap is also held back from the next one.
			atCapacity = nodepool.RefusedAtCapacity(resp)
			if atCapacity {
				nodepool.ReportAtCapacity(h.NodePlanner, transcodeNodeURL)
			}
			if request.ToneMapMode != "" {
				if validationErr := transcodenode.ToneMapExecutionErrorForResponse(
					resp.StatusCode,
					resp.Header.Get(transcodenode.ToneMapExecutionErrorHeader),
				); validationErr != nil {
					return transcodenode.TranscodeStartResponse{}, resp.StatusCode, false, validationErr
				}
			}
			return transcodenode.TranscodeStartResponse{}, resp.StatusCode, false, nil
		}
		// Older nodes returned an empty 202 response. Accept that response for
		// ordinary transcodes, while decoding current-node execution facts when
		// present. Tone-mapped recipes still require a confirmed mode below.
		var result transcodenode.TranscodeStartResponse
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			if errors.Is(err, io.EOF) && request.ToneMapMode == "" {
				return transcodenode.TranscodeStartResponse{}, resp.StatusCode, false, nil
			}
			return transcodenode.TranscodeStartResponse{}, resp.StatusCode, true, err
		}
		return result, resp.StatusCode, false, nil
	}
	nodeResponse, status, cleanupRequired, err := dispatch(reqBody)
	initialValidationErr := error(nil)
	if isCompatToneMapExecutionError(err) {
		initialValidationErr = err
		err = nil
	}
	if err == nil && status == http.StatusAccepted && reqBody.ToneMapMode != "" && nodeResponse.ToneMapMode != reqBody.ToneMapMode {
		err = errors.New("remote transcode node did not confirm tone-map mode")
		cleanupRequired = true
	}
	initialStatus := status
	initialErr := err
	validationErr := initialValidationErr
	retryWithSoftware := false
	if err != nil {
		if cleanupRequired {
			h.tm.StopRemoteTranscode(upstreamSessionID, transcodeNodeURL)
		}
		if cleanupRequired && ctx.Err() == nil {
			retryWithSoftware = downgradeToSoftwareToneMap(
				toneMapRecipe.policy, &toneMapRecipe.mode, &toneMapRecipe.filter, &toneMapRecipe.hwAccel,
				toneMapRecipe.sourceKind, toneMapProbe.Capabilities,
			)
		}
		if !retryWithSoftware {
			return fmt.Errorf("%w: %w", errRemoteTranscodeStartFailed, err)
		}
	} else if status == http.StatusUnprocessableEntity || status == http.StatusNotImplemented || errors.Is(initialValidationErr, playback.ErrToneMapExecutorUnavailable) {
		retryWithSoftware = downgradeToSoftwareToneMap(
			toneMapRecipe.policy, &toneMapRecipe.mode, &toneMapRecipe.filter, &toneMapRecipe.hwAccel,
			toneMapRecipe.sourceKind, toneMapProbe.Capabilities,
		)
	}
	if retryWithSoftware {
		reqBody.ToneMapMode = toneMapRecipe.mode
		reqBody.HWAccel = toneMapRecipe.hwAccel
		if autoVideoToolboxBitrate > 0 {
			reqBody.TargetBitrateKbps = source.TargetBitrateKbps
		}
		nodeResponse, status, cleanupRequired, err = dispatch(reqBody)
		validationErr = nil
		if isCompatToneMapExecutionError(err) {
			validationErr = err
			err = nil
		}
		if err != nil {
			if cleanupRequired {
				h.tm.StopRemoteTranscode(upstreamSessionID, transcodeNodeURL)
			}
			if initialErr != nil {
				return fmt.Errorf("%w: remote hardware tone-map start failed: %w; software retry failed: %w", errRemoteSoftwareToneMapStartFailed, initialErr, err)
			}
			return fmt.Errorf("%w: %w", errRemoteSoftwareToneMapStartFailed, err)
		}
	}
	if status != http.StatusAccepted {
		var startErr error
		if retryWithSoftware {
			if initialErr != nil {
				startErr = fmt.Errorf("remote hardware tone-map start failed: %w; software tone-map retry status %d", initialErr, status)
			} else {
				startErr = fmt.Errorf("remote transcode start rejected: initial status %d; software tone-map retry status %d", initialStatus, status)
			}
		} else {
			startErr = fmt.Errorf("remote transcode start rejected: status %d", status)
		}
		if atCapacity {
			startErr = errors.Join(errRemoteAtCapacity, startErr)
		}
		if retryWithSoftware && initialValidationErr != nil && validationErr != nil {
			validationErr = errors.Join(initialValidationErr, validationErr)
		}
		if validationErr != nil {
			startErr = errors.Join(validationErr, startErr)
		}
		if reqBody.ToneMapMode == tonemap.ModeSoftware || validationErr != nil {
			return fmt.Errorf("%w: %w", errRemoteSoftwareToneMapStartFailed, startErr)
		}
		return fmt.Errorf("%w: %w", errRemoteTranscodeStartFailed, startErr)
	}
	if err := transcodenode.ValidateAudioRecipeAttestation(reqBody, nodeResponse); err != nil {
		h.tm.StopRemoteTranscode(upstreamSessionID, transcodeNodeURL)
		return fmt.Errorf("%w: %w", errRemoteTranscodeStartFailed, err)
	}
	if err := transcodenode.ValidateCopyFMP4RecipeAttestation(reqBody, nodeResponse); err != nil {
		h.tm.StopRemoteTranscode(upstreamSessionID, transcodeNodeURL)
		return err
	}
	if err := transcodenode.ValidateThrottleAttestation(reqBody, nodeResponse); err != nil {
		h.tm.StopRemoteTranscode(upstreamSessionID, transcodeNodeURL)
		return fmt.Errorf("%w: %w", errRemoteTranscodeStartFailed, err)
	}
	if err := transcodenode.ValidateKeyframePlaylistAttestation(reqBody, nodeResponse); err != nil {
		h.tm.StopRemoteTranscode(upstreamSessionID, transcodeNodeURL)
		return fmt.Errorf("%w: %w", errRemoteTranscodeStartFailed, err)
	}
	if requireKeyframePlan && !nodeResponse.KeyframePlanned {
		h.tm.StopRemoteTranscode(upstreamSessionID, transcodeNodeURL)
		return fmt.Errorf("%w: %w", errRemoteTranscodeStartFailed, errRemoteKeyframePlanLost)
	}
	if err := transcodenode.ValidateCopyVideoMPEGTSAttestation(reqBody, nodeResponse); err != nil {
		h.tm.StopRemoteTranscode(upstreamSessionID, transcodeNodeURL)
		return fmt.Errorf("%w: %w", errRemoteTranscodeStartFailed, err)
	}
	if err := transcodenode.ValidateCopyAudioCodecAttestation(reqBody, nodeResponse); err != nil {
		h.tm.StopRemoteTranscode(upstreamSessionID, transcodeNodeURL)
		return fmt.Errorf("%w: %w", errRemoteTranscodeStartFailed, err)
	}
	if reqBody.ToneMapMode != "" && nodeResponse.ToneMapMode != reqBody.ToneMapMode {
		h.tm.StopRemoteTranscode(upstreamSessionID, transcodeNodeURL)
		err := errors.New("remote transcode node did not confirm tone-map mode")
		if reqBody.ToneMapMode == tonemap.ModeSoftware {
			return fmt.Errorf("%w: %w", errRemoteSoftwareToneMapStartFailed, err)
		}
		return err
	}

	// A remote HTTP start may finish after another request has installed a
	// local fallback for the same upstream generation. Serialize publication
	// with local replacement and adopt that winner without overwriting its
	// execution facts or durable recipe.
	publishUnlock := h.tm.LockSessionLifecycle(upstreamSessionID)
	remoteStillOwnsRoute := true
	localWinner := h.tm.GetTranscodeSession(upstreamSessionID) != nil
	if h.playbackStore != nil {
		if currentPlay, ok := h.playbackStore.Get(playSessionID); !ok || currentPlay.UpstreamSessionID != upstreamSessionID {
			remoteStillOwnsRoute = false
		}
	}
	if h.sessionMgr != nil {
		if currentUpstream, currentErr := h.sessionMgr.GetSession(upstreamSessionID); currentErr != nil || currentUpstream == nil ||
			strings.TrimRight(currentUpstream.TranscodeNodeURL, "/") != strings.TrimRight(transcodeNodeURL, "/") {
			remoteStillOwnsRoute = false
		}
	}
	if localWinner {
		remoteStillOwnsRoute = false
	}
	if !remoteStillOwnsRoute {
		publishUnlock()
		h.tm.StopRemoteTranscode(upstreamSessionID, transcodeNodeURL)
		if localWinner {
			return errRemoteStartAdoptedLocal
		}
		return errors.New("remote transcode route ownership changed before publication")
	}
	defer publishUnlock()

	// Mirror the byte-affecting opts sent to the node into a RecipeCard and persist
	// it for restart resilience. The node-hop token is identity-only by design (see
	// internal/noderecipe), and central serves Jellyfin clients that carry no native
	// token of their own, so without a persisted recipe a node or central restart
	// cannot rebuild ffmpeg and segment serves 404.
	opts := playback.TranscodeOpts{
		SessionID:              upstreamSessionID,
		InputPath:              reqBody.InputPath,
		SourceVideoCodec:       reqBody.SourceVideoCodec,
		SourceVideoProfile:     reqBody.SourceVideoProfile,
		SourceVideoBitDepth:    reqBody.SourceVideoBitDepth,
		SourceVideoProgressive: reqBody.SourceVideoProgressive,
		SourceVideoWidth:       reqBody.SourceVideoWidth,
		SourceVideoHeight:      reqBody.SourceVideoHeight,
		SourceFrameRate:        reqBody.SourceFrameRate,
		SeekSeconds:            reqBody.SeekSeconds,
		StreamOriginSeconds:    reqBody.StreamOriginSeconds,
		CopySeekAnchorResolved: reqBody.CopySeekAnchorResolved,
		StartSegmentNumber:     reqBody.StartSegmentNumber,
		TargetCodecVideo:       reqBody.TargetCodecVideo,
		TargetCodecAudio:       reqBody.TargetCodecAudio,
		CopyAudioCodec:         reqBody.CopyAudioCodec,
		TargetResolution:       reqBody.TargetResolution,
		SubtitleBurnIn:         reqBody.SubtitleBurnIn,
		SubtitleTrackIndex:     reqBody.SubtitleTrackIndex,
		SubtitleCodec:          reqBody.SubtitleCodec,
		TargetBitrateKbps:      reqBody.TargetBitrateKbps,
		VideoSampleEntry:       reqBody.VideoSampleEntry,
		VideoBitstreamFilter:   reqBody.VideoBitstreamFilter,
		CopyVideoMPEGTS:        reqBody.CopyVideoMPEGTS,
		KeyframePlaylist:       reqBody.KeyframePlaylist,
		KeyframePlanned:        nodeResponse.KeyframePlanned,
		KeyframePlanResume:     nodeResponse.KeyframePlanResume,
		SegmentDuration:        reqBody.SegmentDuration,
		TranscodePreset:        reqBody.TranscodePreset,
		AudioTrackIndex:        reqBody.AudioTrackIndex,
		RequireAudioTrack:      reqBody.RequireAudioTrack,
		SourceAudioChannels:    reqBody.SourceAudioChannels,
		TargetAudioChannels:    reqBody.TargetAudioChannels,
		TotalDuration:          reqBody.TotalDuration,
		ThrottleSeconds:        reqBody.ThrottleSeconds,
		// Record the decode path the node executed so a reconstruct keeps
		// it; an older node omits the field.
		SoftwareVideoDecode: reqBody.SoftwareVideoDecode || nodeResponse.SoftwareVideoDecode,
	}
	if nodeResponse.KeyframePlanned {
		opts.KeyframePlanTimeline = nodeResponse.KeyframePlanTimeline
	}
	toneMapRecipe.apply(&opts)
	opts.HWAccel = strings.TrimSpace(nodeResponse.HWAccel)
	opts.EncoderHWAccel = strings.TrimSpace(nodeResponse.EncoderHWAccel)
	opts.ToneMapMode = nodeResponse.ToneMapMode
	if compatHLSCopiesVideo(source) {
		opts.TargetCodecVideo = compatCopyCodec
	}

	if err := h.persistTranscodeRecipe(ctx, playSessionID, upstreamSessionID, opts); err != nil {
		// A concurrent start on this node uses the same transport ID.
		// An unconditional stop would also terminate that job.
		if errors.Is(err, errUpstreamReplaced) {
			current, ok := h.playbackStore.Get(playSessionID)
			if ok && current.UpstreamSessionID == upstreamSessionID && current.TranscodeStarted &&
				current.Recipe != nil && sameCompatNode(current.Recipe.TranscodeNodeURL, transcodeNodeURL) {
				return err
			}
		}
		// Roll back the already-started node ffmpeg so it isn't leaked.
		h.tm.StopRemoteTranscode(upstreamSessionID, transcodeNodeURL)
		return err
	}

	// Publish admin/session execution facts only after the durable recipe
	// commits. A failed recipe write must not leave the upstream mirror claiming
	// the rejected audio tuple after the selection transaction rolls back.
	h.recordTranscodeStreamDetails(ctx, upstreamSessionID, opts)

	return nil
}

// persistTranscodeRecipe builds the reconstruction recipe from the upstream
// session's identity and persists it for restart resilience. It is shared by the
// local (ensureLocalTranscode) and remote (startRemoteTranscode) transcode paths
// so both stores stay in lock-step.
//
// For dedicated nodes, the recipe is first committed to the node recipe store
// (Redis), then recorded in the compat store in the same Update that marks the
// transcode started. The node
// URL is taken from the upstream session (bound before start on the remote path),
// so it is "" for integrated transcodes and the node-store write is skipped.
// A Jellyfin client carries no native token of its own and the node-hop token is
// deliberately identity-only (see internal/noderecipe), so the persisted recipe is
// the only way a node or central restart can rebuild ffmpeg.
//
// The caller owns rolling back its transcode when either durable write fails.
// A missing upstream session (no session manager in tests) is logged and the
// live transcode is left serving — only restart resilience is forfeited. A
// local start closes its transcode before this when the session went away
// while it was starting.
func (h *PlaybackHandler) persistTranscodeRecipe(
	ctx context.Context,
	playSessionID, upstreamSessionID string,
	opts playback.TranscodeOpts,
) error {
	var playSession *PlaybackSession
	if h.playbackStore != nil {
		playSession, _ = h.playbackStore.Get(playSessionID)
	}
	var recipe *playback.RecipeCard
	if h.sessionMgr != nil {
		if upstream, err := h.sessionMgr.GetSession(upstreamSessionID); err == nil && upstream != nil {
			card := playback.NewRecipeCard(upstream.UserID, upstream.ProfileID, upstream.MediaFileID, upstream.TranscodeNodeURL, opts)
			// Mirror the client metadata into the card so a session rebuilt
			// after a restart keeps its client label and Jellyfin
			// identification instead of syncing with empty client fields.
			card.ClientName = upstream.ClientName
			card.ClientVersion = upstream.ClientVersion
			card.ClientUserAgent = upstream.ClientUserAgent
			card.DeviceID = upstream.DeviceID
			card.IsJellyfinCompat = upstream.IsJellyfinCompat
			if playSession != nil {
				card.OriginalStartedAt = playSession.CreatedAt
				if assignment := playSession.RoutingAssignment; assignment != nil {
					card.RoutingNetworkProvider = assignment.NetworkProvider
					card.RoutingExecutionNodeID = assignment.ExecutionNodeID
					card.RoutingWorkload = assignment.Workload
					card.RoutingExecution = assignment.Execution
					card.RoutingEgress = assignment.Egress
					card.RoutingEgressNodeID = assignment.EgressNodeID
				}
			}
			// The play records its routing assignment only after a start
			// succeeds, so while a start runs it can name the previous
			// executor or none. The node card binds the node it was started
			// on, by the row id of the node its URL names.
			if card.TranscodeNodeURL != "" && (playSession == nil || playSession.RoutingAssignment == nil ||
				!sameCompatNode(playSession.RoutingAssignment.ExecutionNodeURL, card.TranscodeNodeURL)) {
				card.RoutingExecutionNodeID = h.compatTranscodeNodeID(card.TranscodeNodeURL, nil)
			}
			recipe = &card
		}
	}
	if recipe == nil {
		slog.WarnContext(ctx, "transcode recipe not persisted: upstream session unavailable", "component", "jellycompat",
			"playback_session_id", upstreamSessionID)
	}

	var previousRecipe *playback.RecipeCard
	generation := uuidNewString()
	previousTranscodeStarted := false
	if previous, ok := h.playbackStore.Get(playSessionID); ok && previous != nil {
		previousTranscodeStarted = previous.TranscodeStarted
		if previous.Recipe != nil {
			copy := *previous.Recipe
			previousRecipe = &copy
		}
	}
	nodeRecipeCommitted := recipe != nil && recipe.TranscodeNodeURL != "" && h.RecipeNodeStore != nil
	if nodeRecipeCommitted {
		putCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		err := h.RecipeNodeStore.Put(putCtx, upstreamSessionID, *recipe)
		cancel()
		if err != nil {
			return fmt.Errorf("persist node transcode recipe: %w", err)
		}
	}
	remoteToLocal := recipe != nil && recipe.TranscodeNodeURL == "" && previousRecipe != nil && previousRecipe.TranscodeNodeURL != ""
	oldNodeRecipeRemoved := false
	if remoteToLocal {
		if h.RecipeNodeStore != nil {
			deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			err := h.RecipeNodeStore.Delete(deleteCtx, upstreamSessionID)
			cancel()
			if err != nil {
				return fmt.Errorf("delete replaced node transcode recipe: %w", err)
			}
			oldNodeRecipeRemoved = true
		}
	}

	// Roll back to the row this attempt replaced, including when a
	// pending write replays against a newer row on another API server.
	type priorRecipe struct {
		generation string
		started    bool
		card       *playback.RecipeCard
	}
	claimID, _ := ctx.Value(masterClaimKey{}).(string)
	var replaced atomic.Pointer[priorRecipe]
	updateErr := h.publishMaster(playSessionID, func(current *PlaybackSession) error {
		if current.Terminal || current.UpstreamSessionID != upstreamSessionID {
			return errUpstreamReplaced
		}
		if recipe != nil {
			if selected := mediaSourceByFileID(current, recipe.MediaFileID); selected != nil &&
				compatAudioTrackIndexOrDefault(*selected) != recipe.AudioTrackIndex {
				return errUpstreamReplaced
			}
		}
		replaced.Store(&priorRecipe{current.WorkerGeneration, current.TranscodeStarted, current.Recipe})
		if claimID != "" && (current.MasterClaim == nil || claimID != current.MasterClaim.ID) {
			return errUpstreamReplaced
		}
		current.MasterClaim = nil
		current.WorkerGeneration = generation
		current.TranscodeStarted = true
		current.Recipe = recipe
		return nil
	})
	if updateErr != nil {
		compatRestoreErr := h.playbackStore.Update(playSessionID, func(current *PlaybackSession) error {
			prior := replaced.Load()
			if prior == nil || current.UpstreamSessionID != upstreamSessionID || !current.TranscodeStarted || current.Recipe != recipe {
				return errUpstreamReplaced
			}
			current.TranscodeStarted, current.Recipe = prior.started, prior.card
			current.WorkerGeneration = prior.generation
			return nil
		})
		if prior := replaced.Load(); prior != nil && prior.started && !previousTranscodeStarted {
			updateErr = errors.Join(updateErr, errUpstreamReplaced)
		}
		var restoreErr error
		if nodeRecipeCommitted || oldNodeRecipeRemoved {
			restoreErr = h.restoreCompatNodeRecipe(playSessionID, upstreamSessionID, recipe)
		}
		updateErr = fmt.Errorf("update playback session: %w", updateErr)
		return errors.Join(updateErr, restoreErr, compatRestoreErr)
	}
	if remoteToLocal {
		// Stop the replaced node job only once the local recipe has committed.
		// The node fences a stopped transport against reconstruction, so a
		// rollback that restored the remote recipe could not resume it; leaving
		// the job running until here keeps that rollback playable.
		h.tm.StopRemoteTranscode(upstreamSessionID, previousRecipe.TranscodeNodeURL)
	}
	return nil
}

// A different request may already have replaced the failed recipe. Restore
// the recipe that won the durable update.
func (h *PlaybackHandler) restoreCompatNodeRecipe(playSessionID, upstreamSessionID string, failed *playback.RecipeCard) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	current, ok := h.playbackStore.Get(playSessionID)
	if ok && current.UpstreamSessionID == upstreamSessionID && current.TranscodeStarted &&
		current.Recipe != nil && current.Recipe != failed && current.Recipe.TranscodeNodeURL != "" {
		if err := h.RecipeNodeStore.Put(ctx, upstreamSessionID, *current.Recipe); err != nil {
			return fmt.Errorf("restore prior node transcode recipe: %w", err)
		}
		return nil
	}
	if err := h.RecipeNodeStore.Delete(ctx, upstreamSessionID); err != nil {
		return fmt.Errorf("remove uncommitted node transcode recipe: %w", err)
	}
	return nil
}

// HandleCapabilitiesFull stores the client device profile reported by Jellyfin apps.
func (h *PlaybackHandler) HandleCapabilitiesFull(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}

	profile, err := decodeDeviceProfile(r.Body)
	if err != nil {
		writeDeviceProfileRequestError(w, err, "Invalid capabilities payload")
		return
	}
	if profile.HasData() {
		if err := h.deviceProfiles.PutForDevice(r.Context(), session.Token, compatRequestDeviceID(r), profile); err != nil {
			writeDeviceProfileRequestError(w, err, "Invalid capabilities payload")
			return
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

// bitrateTestMaxSize is Jellyfin's own BitrateTest limit. It stays put when
// Silo's native speed test asks for more (bandwidthprobe.MaxSize).
const bitrateTestMaxSize = 100_000_000

// HandleBitrateTest serves Size random bytes (default 102400) for clients that probe bandwidth.
func (h *PlaybackHandler) HandleBitrateTest(w http.ResponseWriter, r *http.Request) {
	// Jellyfin's authenticated bandwidth probe: transfer-observed, cap-exempt
	// (§4.2 "classify but exempt"). It resolves no play session, so the subject
	// is all the identity there is; an unauthenticated probe attaches nothing and
	// its bytes fall into Unattributed*.
	attachCompatTransfer(r.Context(), SessionFromContext(r.Context()), 0)
	w.Header().Set("Content-Type", "application/octet-stream")
	size := 102400
	if raw := firstQueryValue(r.URL.Query(), "Size"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > bitrateTestMaxSize {
			writeError(w, http.StatusBadRequest, "BadRequest", "Size must be between 1 and 100000000")
			return
		}
		size = value
	}
	w.Header().Set("Content-Length", strconv.Itoa(size))
	w.WriteHeader(http.StatusOK)
	_ = bandwidthprobe.Write(w, size)
}

// HandlePlaybackInfo negotiates media sources for a Jellyfin item.
func (h *PlaybackHandler) HandlePlaybackInfo(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}

	contentID, pathFileID, err := decodeItemOrMediaSourceID(r.Context(), h.codec, chi.URLParam(r, "id"))
	if err != nil {
		writeItemIDError(w, r, err)
		return
	}
	// pathMediaSourceID is set when the route named a media source rather than
	// an item. That version is the one the client asked for.
	var pathMediaSourceID string
	if pathFileID > 0 {
		pathMediaSourceID = h.codec.EncodeIntID(EncodedIDMediaSource, pathFileID)
	}

	req, profile, err := h.parsePlaybackRequest(r, session.Token)
	if err != nil {
		slog.InfoContext(r.Context(), "jellycompat playback info request rejected", "component", "jellycompat", "error", err)
		writeDeviceProfileRequestError(w, err, "Invalid playback request")
		return
	}
	if req.MediaSourceID == "" {
		req.MediaSourceID = pathMediaSourceID
	}
	req.serverBitrateCapKbps, err = h.serverBitrateCap(r.Context(), session)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "PlaybackUnavailable", "The server could not resolve the stream bitrate limit")
		return
	}
	req.streamLocation = string(streamlocation.FromContext(r.Context()))
	limits, err := compatPlaybackLimits(r.Context(), h.sessionMgr, session.StreamAppUserID)
	if err != nil {
		slog.WarnContext(r.Context(), "jellycompat could not load playback limits", "component", "jellycompat", "error", err)
		writeError(w, http.StatusServiceUnavailable, "PlaybackUnavailable", "The server could not load the account's playback limits")
		return
	}
	req.accountTranscodingDisabled = limits.TranscodingDisabled
	// PlaybackInfo is authorized by the token-derived session. Some clients
	// retain a previous UserId in their request body while moving to the next
	// item; that advisory value must not turn an otherwise authorized playback
	// negotiation into a 404.

	detail, err := h.content.GetItemDetail(r.Context(), session, contentID, nil)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	if len(detail.Versions) == 0 {
		writeError(w, http.StatusBadRequest, "PlaybackUnavailable", "Item does not have playable media")
		return
	}
	req.episode = detail.Type == compatEpisodeType

	routeItemID := h.codec.EncodeStringID(EncodedIDItem, detail.ContentID)
	if pathMediaSourceID != "" {
		// A client that sent a media-source id as the item id keeps using it as
		// the item id in stream URLs and session reports, so key the session and
		// the URLs it hands out on that id.
		routeItemID = pathMediaSourceID
	}
	playSessionID := h.codec.EncodeStringID(EncodedIDPlaySession, uuidNewString())
	savedSubtitleMode := savedCompatSubtitleMode(r.Context(), h.storeProvider, session)
	subtitleMode := compatJellyfinSubtitleMode(detail.SubtitleMode, detail.SubtitleModeSet, detail.ShowForcedSubtitles, savedSubtitleMode)
	sources := make([]PlaybackMediaSource, 0, len(detail.Versions))
	sourceDTOs := make([]mediaSourceDTO, 0, len(detail.Versions))
	warmSubtitles := make([]bool, 0, len(detail.Versions))
	attachmentContext, cancelAttachmentProbe := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancelAttachmentProbe()

	allow4KTranscode := h.allow4KVideoTranscode(r.Context())
	allowHEVCEncoding := h.allowHEVCVideoEncoding(r.Context())
	toneMapPolicy := tonemap.PolicyNone
	toneMapPolicyLoaded := false
	var toneMapCapabilities tonemap.ProbeResult
	var toneMapByNode map[string]tonemap.ProbeResult
	var toneMapCapabilityErr error
	toneMapCapabilitiesLoaded := false
	if req.MediaSourceID != "" {
		hasSource := func(mediaSourceID string) bool {
			return slices.ContainsFunc(detail.Versions, func(version catalog.FileVersion) bool {
				return mediaSourceIDsEqual(h.codec.EncodeIntID(EncodedIDMediaSource, int64(version.FileID)), mediaSourceID)
			})
		}
		if !hasSource(req.MediaSourceID) {
			if pathMediaSourceID != "" && !hasSource(pathMediaSourceID) {
				// The route named a version the item no longer has. Answer 404
				// rather than substituting a different version.
				writeError(w, http.StatusNotFound, "NotFound", "Media source not found")
				return
			}
			// Continue Watching and autoplay clients can carry the previous
			// episode's MediaSourceId into the next PlaybackInfo request. The
			// authenticated route remains authoritative; fall back to the version
			// it names, or to all of the item's versions, instead of returning a
			// misleading 404.
			slog.InfoContext(r.Context(), "jellycompat ignored stale playback media source", "component", "jellycompat")
			req.MediaSourceID = pathMediaSourceID
		}
	}
	unreadableSkipped := false
	const toneMapUnavailableMessage = "Tone-map capability discovery is temporarily unavailable"
	toneMapProbePending := false
	// The bitrate-cap check below finishes each version again without the cap,
	// with the downloaded subtitles this loop looked up.
	downloadedByFile := make(map[int][]subtitles.DownloadedSubtitle, len(detail.Versions))
	for _, version := range detail.Versions {
		source := h.buildPlaybackSource(routeItemID, playSessionID, version, profile, req, allow4KTranscode, allowHEVCEncoding)
		if req.MediaSourceID != "" && !mediaSourceIDsEqual(source.ID, req.MediaSourceID) {
			continue
		}
		// The native planner refuses a file ffprobe rejected (#1810); offering
		// it here would hand the client a source that fails in its player.
		if version.Unreadable {
			unreadableSkipped = true
			continue
		}
		source = h.applyCompatDVStrip(r.Context(), routeItemID, playSessionID, source, profile, req, allow4KTranscode)

		// Resolve the client's subtitle selection against both the
		// embedded/external tracks and any downloaded subtitles before
		// advertising the streams, so the chosen subtitle is marked default and
		// starts with playback (mirrors the audio-selection plumbing).
		var downloaded []subtitles.DownloadedSubtitle
		downloadedKnown := true
		if h.SubtitleRepo != nil {
			var listErr error
			downloaded, listErr = h.SubtitleRepo.ListDownloadedSubtitles(r.Context(), source.Version.FileID)
			if listErr != nil {
				// Don't treat a lookup failure as "no downloaded subtitles": that
				// would silently downgrade a valid downloaded selection to the
				// media default. Resolution falls back to honoring the request.
				downloaded = nil
				downloadedKnown = false
				slog.WarnContext(r.Context(), "jellycompat downloaded subtitle lookup failed", "component", "jellycompat",
					"file_id", source.Version.FileID,
					"error", listErr,
				)
			}
		}
		downloadedByFile[source.Version.FileID] = downloaded
		for _, dl := range downloaded {
			source.DownloadedSubtitleIDs = append(source.DownloadedSubtitleIDs, dl.ID)
		}
		source.DefaultSubtitleStreamIndex = compatDetailSubtitleStreamIndex(detail, source.Version, downloaded, savedSubtitleMode, effectiveCompatAudioStreamIndex(source))
		var requestedSubtitleIndex *int
		if index, ok := req.SubtitleStreamIndex.get(); ok {
			requestedSubtitleIndex = intPtr(index)
		}
		source.SelectedSubtitleStreamIndex = resolveSelectedSubtitleStreamIndex(source.Version, len(downloaded), downloadedKnown, requestedSubtitleIndex, source.DefaultSubtitleStreamIndex)
		if selected := effectiveCompatSubtitleStreamIndex(source); !downloadedKnown && len(profile.SubtitleProfiles) > 0 && selected != nil && *selected >= nextDownloadedSubtitleIndex(source.Version) {
			// Explicit delivery constraints require the selected subtitle's format.
			// A failed lookup cannot establish either compatibility or incompatibility.
			writeError(w, http.StatusServiceUnavailable, "PlaybackUnavailable", "Subtitle metadata is temporarily unavailable")
			return
		}
		source.HLSRemuxMPEGTS = compatWebOSDVMPEGTS(r.UserAgent(), source) || compatRokuMPEGTS(r.UserAgent(), profile, source) ||
			source.hlsRemuxInTS && compatHLSCopiesVideo(source) && !source.DVStripToHDR10
		applyCompatSubtitleDelivery(&source, profile, req.AlwaysBurnInSubtitleWhenTranscoding)
		applyCompatDownloadedSubtitleDelivery(&source, profile, downloaded)
		// Only a copy stream is served from a keyframe playlist; subtitle
		// delivery above can turn a copy into a transcode. A copy packaged as
		// MPEG-TS keeps FFmpeg's playlist here: a node plans every MPEG-TS copy
		// that asks, and only native playback asks for it.
		source.KeyframePlaylist = compatHLSCopiesVideo(source) && !source.HLSRemuxMPEGTS && h.PlaybackConfig != nil && h.PlaybackConfig().KeyframePlaylist
		if source.SupportsTranscoding && !compatHLSCopiesVideo(source) && compatVersionRequiresToneMap(version) {
			if !toneMapPolicyLoaded {
				var policyErr error
				toneMapPolicy, policyErr = h.toneMapPolicyResult(r.Context())
				if policyErr != nil {
					if !source.SupportsDirectPlay && !source.SupportsDirectStream && !source.progressiveRemuxFallback {
						writeError(w, http.StatusServiceUnavailable, "PlaybackUnavailable", "Tone-map policy is temporarily unavailable")
						return
					}
					toneMapPolicy = tonemap.PolicyNone
				}
				toneMapPolicyLoaded = true
			}
			if !toneMapCapabilitiesLoaded {
				if toneMapPolicy != tonemap.PolicyNone {
					toneMapCapabilities, toneMapByNode, toneMapCapabilityErr = h.compatToneMapCapabilityInventory(r.Context(), compatToneMapNegotiationTimeout)
				}
				toneMapCapabilitiesLoaded = true
			}
			if toneMapCapabilityErr != nil || toneMapCapabilities.VulkanTimedOut() {
				metadata := tonemap.MetadataForFile(&models.MediaFile{HDR: version.HDR, VideoTracks: version.VideoTracks})
				resolution := tonemap.ResolveSource(metadata)
				if compatToneMapProbeUnavailable(toneMapCapabilities, toneMapCapabilityErr, toneMapPolicy, resolution.Kind) &&
					!source.SupportsDirectPlay && !source.SupportsDirectStream && !source.progressiveRemuxFallback {
					// Another version may play. Keep this one out of the session
					// so a client that omits MediaSourceId cannot select it.
					toneMapProbePending = true
					continue
				}
			}
			source = applyCompatToneMapAvailabilityWithPolicy(source, toneMapCapabilities, toneMapPolicy)
		}

		// Choose the fallback before publishing codec/container URLs. A later
		// executor retry must preserve the negotiated stream format.
		if h.applyCompatHEVCFallback(r.Context(), &source, profile, toneMapByNode) {
			toneMapProbePending = true
			continue
		}
		// With the TranscodingUrl gone, the progressive remux cannot set off
		// the Jellyfin Android TV loop (#2645) and is the only route left.
		if !source.SupportsTranscoding && source.progressiveRemuxFallback {
			source.SupportsDirectStream = true
		}
		source.SiloSeekReanchor = req.SiloSeekReanchor && compatHLSCopiesVideo(source) && source.SupportsTranscoding
		// The client gets, and the play records, a per-play ETag that a
		// static stream can present as its credential (PlaybackSessionAuth).
		source.ETag = compatPlayTag(playSessionID, source.ETag)
		sources = append(sources, source)
		dto := h.mediaSourceDTO(routeItemID, playSessionID, source)
		// Jellyfin Web stops retrying a failed stream with copy refused once the
		// stream URL names both refusals; append them the way Jellyfin does.
		if dto.TranscodingURL != "" {
			if !boolDefault(req.AllowVideoStreamCopy, true) {
				dto.TranscodingURL += "&allowVideoStreamCopy=false"
			}
			if !boolDefault(req.AllowAudioStreamCopy, true) {
				dto.TranscodingURL += "&allowAudioStreamCopy=false"
			}
		}
		warmSubtitles = append(warmSubtitles, compatWarmsTextSubtitles(subtitleMode, dto.MediaStreams))
		dto.MediaAttachments = h.mediaAttachments(attachmentContext, routeItemID, playSessionID, source)

		// Append downloaded subtitles to the media streams, honoring the selection.
		if len(downloaded) > 0 {
			selectedSubtitleStreamIndex := effectiveCompatSubtitleStreamIndex(source)
			baseIndex := nextDownloadedSubtitleIndex(source.Version)
			for i, dl := range downloaded {
				streamIndex := baseIndex + i
				format := subtitleRouteFormat(string(dl.Format))
				if externalFormat, ok := profile.ExternalSubtitleFormat(string(dl.Format)); ok {
					format = externalFormat
				}
				displayTitle := downloadedSubtitleDisplayTitle(dl)
				dto.MediaStreams = append(dto.MediaStreams, mediaStreamDTO{
					Index:                  streamIndex,
					Type:                   "Subtitle",
					Codec:                  string(dl.Format),
					Language:               dl.Language,
					LocalizedLanguage:      compatLocalizedLanguage(dl.Language),
					DisplayTitle:           displayTitle,
					Title:                  displayTitle,
					IsDefault:              selectedSubtitleStreamIndex != nil && streamIndex == *selectedSubtitleStreamIndex,
					IsExternal:             true,
					IsForced:               false,
					IsHearingImpaired:      dl.HearingImpaired,
					IsTextSubtitleStream:   true,
					SupportsExternalStream: true,
					DeliveryURL:            storedSubtitleDeliveryURL(routeItemID, source.ID, streamIndex, format, playSessionID, dl.ID),
					DeliveryMethod:         "External",
					Path:                   subtitleStreamPath(routeItemID, source.ID, streamIndex, format),
					IsExternalURL:          boolPtr(false),
				})
			}
		}
		sourceDTOs = append(sourceDTOs, dto)
	}

	if len(sourceDTOs) == 0 && !toneMapProbePending {
		if unreadableSkipped {
			// Every version this request could use is unreadable. Answer as
			// Jellyfin does when nothing can play, so the client says so.
			slog.InfoContext(r.Context(), "jellycompat playback info found no readable media source", "component", "jellycompat",
				"content_id", detail.ContentID,
			)
			writeJSON(w, http.StatusOK, playbackInfoResponseDTO{
				MediaSources: []mediaSourceDTO{},
				ErrorCode:    playbackErrorNoCompatibleStream,
			})
			return
		}
		writeError(w, http.StatusNotFound, "NotFound", "Media source not found")
		return
	}

	if !slices.ContainsFunc(sources, func(source PlaybackMediaSource) bool {
		return source.SupportsDirectPlay || source.SupportsDirectStream || source.SupportsTranscoding
	}) {
		if toneMapProbePending {
			writeError(w, http.StatusServiceUnavailable, "PlaybackUnavailable", toneMapUnavailableMessage)
			return
		}
		// The server's bitrate cap is to blame only when the versions, built
		// again without it and put through the same subtitle, tone-map and
		// HEVC-executor checks as above, have a route. When a lower client or
		// profile limit, or a profile that takes no encode the server makes,
		// rules them out, they have no route either way (#3215).
		uncapped := req
		uncapped.serverBitrateCapKbps = 0
		// A tone-map lookup this check is the first to need can fail for a
		// moment; like the loop above, that is retryable, not "nothing plays".
		toneMapUnavailable := ""
		capRemovesRoutes := req.serverBitrateCapKbps > 0 && slices.ContainsFunc(sources, func(capped PlaybackMediaSource) bool {
			source := h.buildPlaybackSource(routeItemID, playSessionID, capped.Version, profile, uncapped, allow4KTranscode, allowHEVCEncoding)
			source = h.applyCompatDVStrip(r.Context(), routeItemID, playSessionID, source, profile, uncapped, allow4KTranscode)
			source.DefaultSubtitleStreamIndex = capped.DefaultSubtitleStreamIndex
			source.SelectedSubtitleStreamIndex = capped.SelectedSubtitleStreamIndex
			source.HLSRemuxMPEGTS = compatWebOSDVMPEGTS(r.UserAgent(), source) || compatRokuMPEGTS(r.UserAgent(), profile, source) ||
				source.hlsRemuxInTS && compatHLSCopiesVideo(source) && !source.DVStripToHDR10
			applyCompatSubtitleDelivery(&source, profile, uncapped.AlwaysBurnInSubtitleWhenTranscoding)
			applyCompatDownloadedSubtitleDelivery(&source, profile, downloadedByFile[capped.Version.FileID])
			if source.SupportsTranscoding && !compatHLSCopiesVideo(source) && compatVersionRequiresToneMap(source.Version) {
				if !toneMapPolicyLoaded {
					policy, err := h.toneMapPolicyResult(r.Context())
					if err != nil {
						// Unknown policy: the encode can't be shown to be possible.
						if !source.SupportsDirectPlay && !source.SupportsDirectStream {
							toneMapUnavailable = "Tone-map policy is temporarily unavailable"
						}
						source.SupportsTranscoding = false
					} else {
						toneMapPolicy, toneMapPolicyLoaded = policy, true
					}
				}
				if toneMapPolicyLoaded && !toneMapCapabilitiesLoaded {
					if toneMapPolicy != tonemap.PolicyNone {
						toneMapCapabilities, toneMapByNode, toneMapCapabilityErr = h.compatToneMapCapabilityInventory(r.Context(), compatToneMapNegotiationTimeout)
					}
					toneMapCapabilitiesLoaded = true
				}
				if toneMapPolicyLoaded && (toneMapCapabilityErr != nil || toneMapCapabilities.VulkanTimedOut()) && !source.SupportsDirectPlay && !source.SupportsDirectStream {
					resolution := tonemap.ResolveSource(tonemap.MetadataForFile(&models.MediaFile{HDR: source.Version.HDR, VideoTracks: source.Version.VideoTracks}))
					if compatToneMapProbeUnavailable(toneMapCapabilities, toneMapCapabilityErr, toneMapPolicy, resolution.Kind) {
						toneMapUnavailable = toneMapUnavailableMessage
					}
				}
				if toneMapPolicyLoaded {
					source = applyCompatToneMapAvailabilityWithPolicy(source, toneMapCapabilities, toneMapPolicy)
				}
			}
			if h.applyCompatHEVCFallback(r.Context(), &source, profile, toneMapByNode) {
				toneMapUnavailable = toneMapUnavailableMessage
			}
			return source.SupportsDirectPlay || source.SupportsDirectStream || source.SupportsTranscoding
		})
		message := "No media source supports the requested playback constraints"
		if capRemovesRoutes {
			message = "This stream exceeds the server bitrate limit, and no compliant transcoding route is available"
		}
		// Clients rarely surface this body, so record why each version was
		// refused (issue #2683). The HLS containers and HEVC encoding say why
		// no encode fit: H.264 is encoded only into MPEG-TS segments, so a
		// profile that lists only fMP4 needs HEVC (#3215).
		hlsContainers := profile.hlsVideoTranscodingContainers()
		for _, source := range sources {
			slog.InfoContext(r.Context(), "jellycompat playback info found no route", "component", "jellycompat",
				"content_id", detail.ContentID, "media_source_id", source.ID, "message", message,
				"profile", profile.Name, "container", source.Version.Container,
				"video_codec", source.Version.CodecVideo, "audio_codec", compatSourceAudioCodec(source),
				"source_bitrate_kbps", source.Version.Bitrate, "max_streaming_bitrate", req.MaxStreamingBitrate,
				"server_bitrate_cap_kbps", req.serverBitrateCapKbps,
				"hls_transcoding_containers", hlsContainers, "hevc_encoding", allowHEVCEncoding,
			)
		}
		if capRemovesRoutes {
			writeError(w, http.StatusBadRequest, "PlaybackUnavailable", message)
			return
		}
		if toneMapUnavailable != "" {
			writeError(w, http.StatusServiceUnavailable, "PlaybackUnavailable", toneMapUnavailable)
			return
		}
		// Answer as Jellyfin does when nothing can play, so the client shows an
		// error instead of waiting on a failed request (#3215).
		writeJSON(w, http.StatusOK, playbackInfoResponseDTO{
			MediaSources: []mediaSourceDTO{},
			ErrorCode:    playbackErrorNoCompatibleStream,
		})
		return
	}

	clientDeviceID := firstNonEmpty(
		firstMediaBrowserAuthorizationValue(r, "DeviceId"),
		newCaseInsensitiveQuery(r.URL.Query()).Get("DeviceId"),
	)
	clientDeviceID = stripCompatNUL(clientDeviceID)
	// Cleaned and clamped like every other client identity, since the stream
	// request that starts the native session may reuse these values.
	negotiatedClient := playback.ClientInfo{
		Name:    playback.WithoutGrantedAppClientName(firstMediaBrowserAuthorizationValue(r, "Client")),
		Version: firstMediaBrowserAuthorizationValue(r, "Version"),
	}.Normalized()
	if err := h.playbackStore.PutNegotiated(PlaybackSession{
		ID:                 playSessionID,
		CompatToken:        session.Token,
		ClientDeviceID:     clientDeviceID,
		ClientName:         negotiatedClient.Name,
		ClientVersion:      negotiatedClient.Version,
		ClientIP:           clientip.FromContext(r.Context()),
		ClientPeer:         requestPeerHost(r),
		ItemID:             detail.ContentID,
		RouteItemID:        routeItemID,
		PreferenceKey:      compatTrackPreferenceKey(detail),
		NegotiationVariant: compatNegotiationVariant(sources),
		UserID:             session.PseudoUserID.String(),
		InitialSeekSeconds: clampSeekSeconds(float64(req.StartTimeTicks)/10_000_000, sources),
		MediaSources:       sources,
	}); err != nil {
		// Other replicas could not resolve this PlaySessionId; let the client
		// retry the negotiation instead.
		writeSessionCheckUnavailable(w)
		return
	}

	writeJSON(w, http.StatusOK, playbackInfoResponseDTO{
		PlaySessionID: playSessionID,
		MediaSources:  sourceDTOs,
	})
	if played := compatLikelyPlayedSource(sources); played >= 0 && warmSubtitles[played] {
		h.warmCompatTextSubtitles(sources[played].FileID)
	}
}

// compatLikelyPlayedSource returns the index of the source Jellyfin Web plays
// from a PlaybackInfo response (getOptimalMediaSource): the first that direct
// plays, then the first that direct streams, then the first that transcodes,
// and otherwise the first source. It returns -1 for no sources.
func compatLikelyPlayedSource(sources []PlaybackMediaSource) int {
	for _, playable := range []func(PlaybackMediaSource) bool{
		func(s PlaybackMediaSource) bool { return s.SupportsDirectPlay },
		func(s PlaybackMediaSource) bool { return s.SupportsDirectStream },
		func(s PlaybackMediaSource) bool { return s.SupportsTranscoding },
	} {
		if index := slices.IndexFunc(sources, playable); index >= 0 {
			return index
		}
	}
	if len(sources) == 0 {
		return -1
	}
	return 0
}

// stripCompatNUL removes the only code point PostgreSQL rejects in JSONB text.
// DeviceId and static PlaySessionId come from clients, then become fields in a
// durable PlaybackSession. Without this boundary check one malformed value
// leaves the session cache-only; its first revalidation drops playback.
func stripCompatNUL(value string) string {
	return strings.ReplaceAll(value, "\x00", "")
}

func (h *PlaybackHandler) parsePlaybackRequest(r *http.Request, compatToken string) (playbackInfoRequest, DeviceProfile, error) {
	var req playbackInfoRequest
	body, err := readDeviceProfileRequest(r.Body)
	if err != nil {
		return req, DeviceProfile{}, err
	}
	if len(strings.TrimSpace(string(body))) != 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return req, DeviceProfile{}, err
		}
	}
	applyPlaybackQueryOverrides(&req, r.URL.Query())

	profile := DeviceProfile{}
	if len(req.DeviceProfile) > 0 {
		if err := json.Unmarshal(req.DeviceProfile, &profile); err != nil {
			return req, DeviceProfile{}, err
		}
		if profile.HasData() {
			if err := h.storeDeviceProfile(r, compatToken, profile); err != nil {
				return req, profile, err
			}
		}
	}
	if !profile.HasData() {
		stored, ok, err := h.deviceProfiles.GetForDevice(r.Context(), compatToken, compatRequestDeviceID(r))
		if err != nil {
			return req, profile, err
		}
		if ok {
			profile = stored
		} else {
			profile = DefaultDeviceProfile()
		}
	}

	return req, profile, nil
}

// storeDeviceProfile keeps a posted profile for later requests that send
// none. A profile that refuses direct play is usually a one-off retry (Roku
// clients send one after direct play fails), so it never replaces a stored
// profile; it is stored only for a device that has none yet. Either way it
// must pass the stored-profile limits before negotiation reads it.
func (h *PlaybackHandler) storeDeviceProfile(r *http.Request, compatToken string, profile DeviceProfile) error {
	deviceID := compatRequestDeviceID(r)
	if profile.refusesDirectPlay() {
		if _, err := encodeDeviceProfile(profile); err != nil {
			return err
		}
		if _, stored, err := h.deviceProfiles.GetForDevice(r.Context(), compatToken, deviceID); err != nil || stored {
			return err
		}
	}
	return h.deviceProfiles.PutForDevice(r.Context(), compatToken, deviceID, profile)
}

func (h *PlaybackHandler) buildPlaybackSource(
	routeItemID, playSessionID string,
	version catalog.FileVersion,
	profile DeviceProfile,
	req playbackInfoRequest,
	allow4KTranscode bool,
	allowHEVCEncoding ...bool,
) PlaybackMediaSource {
	maxBitrate := req.MaxStreamingBitrate
	if req.serverBitrateCapKbps > 0 {
		serverMax := int64(req.serverBitrateCapKbps) * 1000
		if maxBitrate <= 0 || serverMax < maxBitrate {
			maxBitrate = serverMax
		}
	}
	if profile.MaxStreamingBitrate > 0 && (maxBitrate <= 0 || profile.MaxStreamingBitrate < maxBitrate) {
		maxBitrate = profile.MaxStreamingBitrate
	}
	// Unknown source rates cannot establish that a copy fits a client ceiling.
	bitrateRequiresEncode := maxBitrate > 0 && (version.Bitrate <= 0 || int64(version.Bitrate)*1000 > maxBitrate)
	targetAudioChannels := 2
	if req.MaxAudioChannels == 1 {
		targetAudioChannels = 1
	}
	// An encode targets the source's rate, under the client's ceiling less
	// audio and mux overhead and the profile's own bitrate and frame size
	// limits for that codec.
	sourceVideo := compatPrimaryVideoTrack(version)
	_, aacBitrateKbps := playback.ResolveAACOutputV3(targetAudioChannels, 0)
	targetVideoCodec := compatTargetVideoCodec
	targetBitrateKbps, targetResolution, ceilingKbps := compatEncodeTarget(profile, targetVideoCodec, maxBitrate, aacBitrateKbps, version, sourceVideo)
	h264BitrateKbps, h264Resolution, h264CeilingKbps := targetBitrateKbps, targetResolution, ceilingKbps
	canEncodeOutput := profile.supportsTranscodingOutput(version, targetAudioChannels, max(targetBitrateKbps, 0), targetResolution)
	// HEVC needs server opt-in and an explicit compatible HLS fMP4 profile.
	if len(allowHEVCEncoding) > 0 && allowHEVCEncoding[0] {
		hevcBitrateKbps, hevcResolution, hevcCeilingKbps := compatEncodeTarget(profile, compatVideoCodecHEVC, maxBitrate, aacBitrateKbps, version, sourceVideo)
		if profile.supportsHEVCTranscodingOutput(version, targetAudioChannels, max(hevcBitrateKbps, 0), hevcResolution) {
			targetVideoCodec = compatVideoCodecHEVC
			targetBitrateKbps, targetResolution, ceilingKbps = hevcBitrateKbps, hevcResolution, hevcCeilingKbps
			canEncodeOutput = true
		}
	}

	// The bitrate ceiling and video encode target are the same for every
	// audio candidate. A 4K encode restriction still permits a video copy.
	allowHLS := boolDefault(req.EnableTranscoding, true) && !req.accountTranscodingDisabled &&
		(maxBitrate <= 0 || targetBitrateKbps >= compatMinEncodeKbps)
	planner := audioRoutePlanner{
		handler:               h,
		profile:               profile,
		req:                   req,
		bitrateRequiresEncode: bitrateRequiresEncode,
		allowHLS:              allowHLS,
		base: PlaybackMediaSource{
			FileID:                version.FileID,
			Version:               version,
			ServerBitrateCapKbps:  req.serverBitrateCapKbps,
			StreamLocation:        req.streamLocation,
			CanBurnSubtitle:       allowHLS && canEncodeOutput && (allow4KTranscode || !is4KResolution(version.Resolution)),
			TargetBitrateKbps:     max(targetBitrateKbps, 0),
			TargetResolution:      targetResolution,
			TargetAudioChannels:   targetAudioChannels,
			TargetVideoCodec:      targetVideoCodec,
			h264TargetBitrateKbps: max(h264BitrateKbps, 0),
			h264TargetResolution:  h264Resolution,
			encodeCeilingKbps:     max(ceilingKbps, 0),
			h264EncodeCeilingKbps: max(h264CeilingKbps, 0),
		},
	}
	defaultIndex := defaultAudioStreamIndex(version)
	source, hasPlan := planner.planAudioFallback(defaultIndex)
	if hasPlan {
		defaultIndex = source.SelectedAudioStreamIndex
	}
	if index, ok := req.AudioStreamIndex.get(); ok && isValidCompatAudioStreamIndex(version, index) {
		if !hasPlan || index != *defaultIndex {
			source = planner.plan(&index)
		}
	} else if !hasPlan {
		source = planner.plan(defaultIndex)
	}
	source.DefaultAudioStreamIndex = defaultIndex
	source.DefaultSubtitleStreamIndex = defaultSubtitleStreamIndex(version)
	source.ID = h.codec.EncodeIntID(EncodedIDMediaSource, int64(version.FileID))
	source.ETag = mediaSourceETag(version)
	source.EndCreditsStart = markers.CreditsLimitsFor(!req.episode).EndCreditsStart(version.EffectiveMarkerSegments(), float64(version.Duration))
	// Enumerate switchable streams only for the final route, once per file.
	if source.HLSRemux && !source.TranscodeAudio {
		container := compatContainerMP4
		if source.hlsRemuxInTS {
			container = compatContainerTS
		}
		source.HLSRemuxAudioStreamIndexes = supportedHLSRemuxAudioStreamIndexes(version, profile, source.SelectedAudioStreamIndex, container)
	}
	return source
}

type audioRoutePlanner struct {
	handler               *PlaybackHandler
	profile               DeviceProfile
	req                   playbackInfoRequest
	base                  PlaybackMediaSource
	bitrateRequiresEncode bool
	allowHLS              bool
}

// plan evaluates the same routes for automatic and explicit track choices.
// The base holds the file's video encode settings, shared across tracks.
func (p *audioRoutePlanner) plan(index *int) PlaybackMediaSource {
	source := p.base
	source.SelectedAudioStreamIndex = index
	version := source.Version
	if compatAudioStreamUndecodable(version, index) {
		// No route can carry a track the probe could not identify.
		source.CanBurnSubtitle = false
		return source
	}

	canCopy := !p.bitrateRequiresEncode && !compatAudioExceedsChannels(version, index, p.req.MaxAudioChannels)
	allowStream := boolDefault(p.req.EnableDirectStream, true)
	allowVideoCopy := boolDefault(p.req.AllowVideoStreamCopy, true)
	allowCopy := allowStream && allowVideoCopy && boolDefault(p.req.AllowAudioStreamCopy, true)
	source.SupportsDirectPlay = canCopy && boolDefault(p.req.EnableDirectPlay, true) && p.profile.SupportsDirectPlayForAudioStream(version, index)
	if !source.SupportsDirectPlay && p.allowHLS && !p.bitrateRequiresEncode && allowVideoCopy {
		p.planHLSRemux(&source, allowCopy && canCopy, allowStream)
	}
	source.SupportsTranscoding = source.HLSRemux || source.CanBurnSubtitle
	source.DOVIVariant = source.HLSRemux && compatDOVIVariantEligible(version) && p.profile.declaresVideoRangeType(compatPrimaryVideoTrack(version).Codec, compatRangeDOVI)

	// Jellyfin Android TV uses TranscodingUrl when DirectStream is set,
	// which would cause a restart loop for audio switches (#2645). Only
	// advertise progressive remux when there is no TranscodingUrl. Keep
	// the fallback in case PlaybackInfo drops that URL later.
	source.progressiveRemuxFallback = allowCopy && canCopy && !source.SupportsDirectPlay &&
		p.profile.SupportsVideoCodecForDirectStreamForAudioStream(version, index) &&
		p.profile.SupportsAudioCodecForDirectStreamForAudioStream(version, index) &&
		compatProgressiveRemuxRouteAvailable(p.handler.playbackRoutingPolicy(), p.handler.JWTSecret != "")
	source.SupportsDirectStream = allowCopy && source.SupportsDirectPlay ||
		!source.SupportsTranscoding && source.progressiveRemuxFallback
	return source
}

func (p *audioRoutePlanner) planHLSRemux(source *PlaybackMediaSource, canCopyAudio, allowStream bool) {
	version, index := source.Version, source.SelectedAudioStreamIndex
	// Try an unchanged copy in fMP4 first, then MPEG-TS.
	if canCopyAudio {
		if p.profile.SupportsHLSRemuxForAudioStream(version, index) {
			source.HLSRemux = true
			return
		}
		if playback.HLSCopyFitsMPEGTS(version.CodecVideo, compatAudioCodec(version, index)) &&
			p.profile.supportsHLSRemuxIn(version, index, compatContainerTS) {
			source.HLSRemux, source.hlsRemuxInTS = true, true
			return
		}
	}
	// A retry with DirectStream off still allows copying the video, but
	// re-encoding AAC within the channel target would repeat the failure.
	if p.req.serverBitrateCapKbps != 0 {
		return
	}
	audio := compatAudioTrack(version, index)
	if !allowStream && (compatHasNoAudio(version) || (strings.EqualFold(audio.Codec, "aac") && audio.Channels <= source.TargetAudioChannels)) {
		return
	}
	if !p.profile.supportsHLSRemuxWithAudioTranscodeForAudioStream(version, index, source.TargetAudioChannels) {
		if !playback.HLSCopyFitsMPEGTS(version.CodecVideo, "") ||
			!p.profile.supportsHLSRemuxWithAudioTranscodeIn(version, index, source.TargetAudioChannels, compatContainerTS) {
			return
		}
		source.hlsRemuxInTS = true
	}
	source.HLSRemux, source.TranscodeAudio = true, true
}

// compatMinEncodeKbps is the lowest video bitrate an encode can target.
const compatMinEncodeKbps = 64

// compatEncodeTarget returns the video bitrate and TargetResolution an encode
// to videoCodec aims for, and the ceiling they were fit to: the client's limit
// less audio and mux overhead, capped by the profile's own limits for that
// codec. The resolution class follows that ceiling, so a limit near a class
// floor does not earn a class its video bitrate cannot fill, and the source's
// rate never lowers the class. The bitrate stops at what the source can use
// (compatSourceEncodeKbps), since a re-encode cannot add what the source does
// not have.
func compatEncodeTarget(profile DeviceProfile, videoCodec string, maxBitrate int64, audioBitrateKbps int, version catalog.FileVersion, sourceVideo models.VideoTrack) (int, string, int) {
	maxVideoBitrate, maxHeight, maxWidth := profile.encodeLimits(videoCodec)
	budget := 0
	if maxBitrate > 0 {
		budget = int(maxBitrate*95/100/1000) - audioBitrateKbps
	}
	if limit := int(maxVideoBitrate / 1000); limit > 0 && (maxBitrate <= 0 || limit < budget) {
		budget = limit
	}
	resolution := compatFitResolution(compatTargetResolutionForBitrate(int64(max(budget, 0)), sourceVideo), sourceVideo, maxHeight, maxWidth)
	target := budget
	if source := compatSourceEncodeKbps(version, sourceVideo, videoCodec); source > 0 && target > 0 {
		target = min(target, source)
		if target < compatMinEncodeKbps && budget >= compatMinEncodeKbps {
			target = compatMinEncodeKbps
		}
	}
	return target, resolution, budget
}

// compatSourceEncodeKbps is the rate an encode of the source to videoCodec
// needs for the same quality, or 0 when the source's rate is unknown. A track
// rate above the file's is impossible and one far below it is suspect, so
// either falls back to the file's rate: a target that is too high costs only
// bandwidth, while a bogus low one ruins the picture.
func compatSourceEncodeKbps(version catalog.FileVersion, sourceVideo models.VideoTrack, videoCodec string) int {
	fileKbps := playback.SourceVideoKbps(version.Bitrate, 0)
	videoKbps := playback.SourceVideoKbps(version.Bitrate, sourceVideo.Bitrate)
	if fileKbps > 0 && (videoKbps > fileKbps || videoKbps < fileKbps/4) {
		videoKbps = fileKbps
	}
	return playback.EncodeEquivalentKbps(videoKbps, cmp.Or(sourceVideo.Codec, version.CodecVideo), videoCodec)
}

// supportedHLSRemuxAudioStreamIndexes freezes the copy-safe switch targets. A
// copy playlist reuses the same playlist and EXT-X-MAP URLs across a track
// switch, so the client's SourceBuffer keeps the init segment negotiated for
// the initial track; only tracks whose fMP4 init is interchangeable with it
// (same codec and channel layout) are safe to switch without renegotiation.
func supportedHLSRemuxAudioStreamIndexes(version catalog.FileVersion, profile DeviceProfile, selectedAudioIndex *int, container string) []int {
	selected := compatAudioTrack(version, selectedAudioIndex)
	indexes := make([]int, 0, len(version.AudioTracks))
	for audioTrackIndex, track := range version.AudioTracks {
		if !strings.EqualFold(track.Codec, selected.Codec) || track.Channels != selected.Channels {
			continue
		}
		streamIndex := len(version.VideoTracks) + audioTrackIndex
		if profile.supportsHLSRemuxIn(version, &streamIndex, container) {
			indexes = append(indexes, streamIndex)
		}
	}
	return indexes
}

func (h *PlaybackHandler) mediaSourceDTO(routeItemID, playSessionID string, source PlaybackMediaSource) mediaSourceDTO {
	selectedAudioStreamIndex := effectiveCompatAudioStreamIndex(source)
	dto := mediaSourceDTO{
		SiloSeekReanchor:                    source.SiloSeekReanchor,
		Protocol:                            "File",
		ID:                                  source.ID,
		Path:                                compatMediaPath(source.Version),
		Type:                                "Default",
		Container:                           strings.ToLower(source.Version.Container),
		Size:                                source.Version.FileSize,
		Name:                                mediaSourceName(source.Version),
		IsRemote:                            false,
		ETag:                                source.ETag,
		RunTimeTicks:                        secondsToTicks(float64(source.Version.Duration)),
		ReadAtNativeFramerate:               false,
		IgnoreDts:                           false,
		IgnoreIndex:                         false,
		GenPtsInput:                         false,
		SupportsTranscoding:                 source.SupportsTranscoding,
		SupportsDirectStream:                source.SupportsDirectStream,
		SupportsDirectPlay:                  source.SupportsDirectPlay,
		IsInfiniteStream:                    false,
		UseMostCompatibleTranscodingProfile: false,
		RequiresOpening:                     false,
		RequiresClosing:                     false,
		RequiresLooping:                     false,
		SupportsProbing:                     true,
		VideoType:                           "VideoFile",
		HasSegments:                         false,
		Formats:                             []string{strings.ToLower(source.Version.Container)},
		RequiredHTTPHeaders:                 map[string]string{},
		MediaAttachments:                    []map[string]any{},
		Bitrate:                             source.Version.Bitrate * 1000,
		DefaultAudioStreamIndex:             selectedAudioStreamIndex,
		DefaultSubtitleStreamIndex:          effectiveCompatSubtitleStreamIndex(source),
		MediaStreams:                        buildMediaStreamsWithSelection(routeItemID, source.ID, source.Version, selectedAudioStreamIndex, compatStreamSubtitleSelection(source), playSessionID),
	}
	for i := range dto.MediaStreams {
		stream := &dto.MediaStreams[i]
		if stream.Type != "Subtitle" {
			continue
		}
		delivery, ok := source.SubtitleDeliveries[stream.Index]
		if !ok && dto.DefaultSubtitleStreamIndex != nil && stream.Index == *dto.DefaultSubtitleStreamIndex {
			// Sessions negotiated before per-track delivery retain the selected
			// track's scalar settings.
			delivery = PlaybackSubtitleDelivery{Format: source.SubtitleDeliveryFormat, External: source.SubtitleExternalDelivery}
		}
		if delivery.External {
			stream.DeliveryMethod = "External"
		}
		if delivery.Format != "" {
			stream.DeliveryURL = subtitleDeliveryURL(routeItemID, source.ID, stream.Index, delivery.Format, playSessionID)
			if stream.IsExternal {
				stream.Path = subtitleStreamPath(routeItemID, source.ID, stream.Index, delivery.Format)
			}
		}
		if !source.SupportsDirectPlay {
			if source.SubtitleBurnIn && source.SelectedSubtitleStreamIndex != nil && stream.Index == *source.SelectedSubtitleStreamIndex {
				stream.DeliveryMethod = compatSubtitleEncode
				stream.DeliveryURL = ""
				continue
			}
			if stream.IsTextSubtitleStream {
				stream.DeliveryMethod = "External"
			} else {
				stream.DeliveryMethod = compatSubtitleEncode
			}
		}
	}
	if source.SupportsDirectPlay || source.SupportsDirectStream {
		// Only direct play serves the original file; direct stream executes remux.
		// PlaySessionId authorizes the URL, as for subtitleDeliveryURL.
		basePath := compatVideoPath(routeItemID, false)
		dto.DirectStreamURL = fmt.Sprintf(
			"%s/stream?static=%t&mediaSourceId=%s&PlaySessionId=%s",
			basePath, source.SupportsDirectPlay,
			url.QueryEscape(source.ID),
			url.QueryEscape(playSessionID),
		)
	}
	// Jellyfin Web and jellyfin-android play the direct URL whenever either
	// direct flag is set, and Jellyfin Web picks hls.js from the sub-protocol
	// alone, so only a transcode-only source reports hls. Swiftfin plays any
	// TranscodingUrl before the direct URL and builds its own Static=true URL
	// when there is none, so a source it can direct play carries no
	// TranscodingUrl, while a direct-stream-only source keeps the HLS route:
	// without it Swiftfin would fetch the original file instead of the remux.
	dto.TranscodingSubProtocol = compatStreamProtocolHTTP
	if source.SupportsTranscoding && !source.SupportsDirectPlay && !source.SupportsDirectStream {
		dto.TranscodingSubProtocol = compatStreamProtocolHLS
	}
	if source.SupportsTranscoding && !source.SupportsDirectPlay {
		basePath := compatVideoPath(routeItemID, false)
		if routePathSegment := compatHLSRoutePathSegment(source); routePathSegment != "" {
			basePath += "/" + routePathSegment
		}
		dto.TranscodingURL = fmt.Sprintf("%s/master.m3u8?PlaySessionId=%s&MediaSourceId=%s&TranscodeReasons=%s", basePath, playSessionID, source.ID, strings.Join(compatTranscodeReasons(source), ","))
		dto.TranscodingContainer = compatTranscodingContainer(source)
	}
	return dto
}

// compatTranscodingContainer names the segment container of the source's HLS
// stream: fMP4 for copies and HEVC encodes, MPEG-TS for H.264 encodes and
// for copies packaged as MPEG-TS.
func compatTranscodingContainer(source PlaybackMediaSource) string {
	switch {
	case compatHLSCopiesVideo(source) && source.HLSRemuxMPEGTS:
		return compatContainerTS
	case compatHLSCopiesVideo(source), compatSourceTargetVideoCodec(source) == compatVideoCodecHEVC:
		return compatContainerMP4
	default:
		return compatContainerTS
	}
}

// compatTranscodeReasons names, in Jellyfin's TranscodeReason values, why the
// HLS stream differs from the file. Clients read them from the TranscodingUrl:
// Moonfin for Roku treats a stream whose reasons are all audio or container
// reasons as a video copy, and shows a text subtitle itself instead of asking
// for it to be burned in, which would turn the copy into a full encode.
func compatTranscodeReasons(source PlaybackMediaSource) []string {
	downmixes := source.TargetAudioChannels > 0 &&
		compatAudioTrack(source.Version, source.SelectedAudioStreamIndex).Channels > source.TargetAudioChannels
	const container = "ContainerNotSupported"
	switch {
	case compatHLSCopiesVideo(source) && !source.TranscodeAudio:
		return []string{container}
	case compatHLSCopiesVideo(source) && downmixes:
		return []string{container, "AudioChannelsNotSupported"}
	case compatHLSCopiesVideo(source):
		return []string{container, "AudioCodecNotSupported"}
	case source.SubtitleBurnIn:
		return []string{"SubtitleCodecNotSupported"}
	case source.encodeCeilingKbps > 0 && source.Version.Bitrate > source.encodeCeilingKbps:
		return []string{"VideoBitrateNotSupported"}
	case source.TargetResolution != "":
		return []string{"VideoResolutionNotSupported"}
	default:
		return []string{"VideoCodecNotSupported"}
	}
}

// buildMediaStreams flags the viewer's effective audio track as default when
// the version carries one, so IsDefault agrees with DefaultAudioStreamIndex.
func buildMediaStreams(routeItemID, mediaSourceID string, version catalog.FileVersion) []mediaStreamDTO {
	return buildMediaStreamsWithSelection(routeItemID, mediaSourceID, version, effectiveAudioStreamIndex(version), nil, "")
}

func buildMediaStreamsWithSelection(routeItemID, mediaSourceID string, version catalog.FileVersion, selectedAudioStreamIndex, selectedSubtitleStreamIndex *int, playSessionID string) []mediaStreamDTO {
	streams := make([]mediaStreamDTO, 0, len(version.VideoTracks)+len(version.AudioTracks)+len(version.SubtitleTracks))
	effectiveAudioStreamIndex := selectedAudioStreamIndex
	if effectiveAudioStreamIndex != nil && !isValidCompatAudioStreamIndex(version, *effectiveAudioStreamIndex) {
		effectiveAudioStreamIndex = nil
	}

	for index, track := range version.VideoTracks {
		// Silo stores bitrates in kbps; Jellyfin's BitRate is bits per second.
		bitrate := track.Bitrate * 1000
		if bitrate == 0 && version.Bitrate > 0 {
			bitrate = version.Bitrate * 1000
		}
		anamorphic, anamorphicKnown := compatIsAnamorphic(track)
		streams = append(streams, mediaStreamDTO{
			Index:                  index,
			Type:                   "Video",
			Codec:                  strings.ToLower(track.Codec),
			TimeBase:               "1/1000",
			DisplayTitle:           videoTrackDisplayTitle(track, version.HDR),
			Title:                  firstNonEmpty(track.Title, track.Codec),
			IsDefault:              index == 0,
			IsExternal:             false,
			IsForced:               false,
			IsHearingImpaired:      false,
			IsTextSubtitleStream:   false,
			SupportsExternalStream: false,
			IsInterlaced:           track.Interlaced,
			IsAVC:                  strings.EqualFold(track.Codec, "h264"),
			IsAnamorphic:           anamorphicKnown && anamorphic,
			NalLengthSize:          "4",
			BitDepth:               track.BitDepth,
			RefFrames:              track.ReferenceFrames,
			Profile:                track.Profile,
			Level:                  track.Level,
			AspectRatio:            track.AspectRatio,
			VideoRange:             compatVideoRange(track, version.HDR),
			VideoRangeType:         compatVideoRangeType(track, version.HDR),
			ColorRange:             compatColorRange(track.ColorRange),
			ColorPrimaries:         track.ColorPrimaries,
			ColorSpace:             track.ColorSpace,
			ColorTransfer:          track.ColorTransfer,
			PixelFormat:            track.PixelFormat,
			AudioSpatialFormat:     "None",
			AverageFrameRate:       parseCompatFrameRate(track.FrameRate),
			RealFrameRate:          parseCompatFrameRate(track.FrameRate),
			ReferenceFrameRate:     parseCompatFrameRate(track.FrameRate),
			Height:                 track.Height,
			Width:                  track.Width,
			BitRate:                bitrate,
		})
	}

	for index, track := range version.AudioTracks {
		streamIndex := len(version.VideoTracks) + index
		isDefault := track.Default || (index == 0 && !anyDefaultAudioTrack(version.AudioTracks))
		if effectiveAudioStreamIndex != nil {
			isDefault = streamIndex == *effectiveAudioStreamIndex
		}
		streams = append(streams, mediaStreamDTO{
			Index:                  streamIndex,
			Type:                   "Audio",
			Codec:                  strings.ToLower(track.Codec),
			Language:               track.Language,
			LocalizedLanguage:      compatLocalizedLanguage(track.Language),
			LocalizedOriginal:      compatLocalizedOriginal,
			TimeBase:               "1/1000",
			DisplayTitle:           audioTrackDisplayTitle(track),
			Title:                  firstNonEmpty(track.Title, track.EmbeddedTitle),
			IsDefault:              isDefault,
			IsExternal:             false,
			IsForced:               false,
			IsHearingImpaired:      false,
			IsTextSubtitleStream:   false,
			SupportsExternalStream: false,
			Profile:                track.Profile,
			AudioSpatialFormat:     compatAudioSpatialFormat(track.Profile),
			ChannelLayout:          compatChannelLayout(track.Layout),
			Channels:               track.Channels,
			BitRate:                track.Bitrate * 1000,
		})
	}

	return appendSubtitleMediaStreams(streams, routeItemID, mediaSourceID, version, selectedSubtitleStreamIndex, playSessionID)
}

// appendSubtitleMediaStreams appends version's subtitle tracks to streams,
// with delivery URLs authorized by playSessionID.
func appendSubtitleMediaStreams(streams []mediaStreamDTO, routeItemID, mediaSourceID string, version catalog.FileVersion, selectedSubtitleStreamIndex *int, playSessionID string) []mediaStreamDTO {
	for index, track := range version.SubtitleTracks {
		streamIndex := subtitleTrackIndex(version, track, index)
		format := subtitleRouteFormat(track.Codec)
		displayTitle := compatSubtitleDisplayTitle(track)
		// When the client has made an explicit subtitle selection, only that
		// stream is the default. A negative selection ("subtitles off") matches
		// no stream, which correctly clears every embedded default.
		isDefault := track.Default
		if selectedSubtitleStreamIndex != nil {
			isDefault = streamIndex == *selectedSubtitleStreamIndex
		}
		streams = append(streams, mediaStreamDTO{
			Index:                  streamIndex,
			Type:                   "Subtitle",
			Codec:                  strings.ToLower(track.Codec),
			Language:               track.Language,
			LocalizedLanguage:      compatLocalizedLanguage(track.Language),
			TimeBase:               "1/1000",
			DisplayTitle:           displayTitle,
			Title:                  displayTitle,
			IsDefault:              isDefault,
			IsExternal:             track.External,
			IsForced:               track.Forced,
			IsHearingImpaired:      track.HearingImpaired,
			IsTextSubtitleStream:   !playback.NeedsBurnIn(track.Codec),
			SupportsExternalStream: subtitleTrackStreamable(track.Codec, track.External),
			AudioSpatialFormat:     "None",
			DeliveryURL:            compatSubtitleExtractionURL(track, routeItemID, mediaSourceID, streamIndex, format, playSessionID),
			DeliveryMethod:         subtitleDeliveryMethod(track.External),
			Path:                   subtitlePath(track, routeItemID, mediaSourceID, streamIndex, format),
			IsExternalURL:          subtitleExternalURL(track),
		})
	}
	return streams
}

// compatNegotiationVariant writes source ids in their canonical spelling, so a
// negotiation stored while media-source ids still had dashes is replaced by the
// same negotiation made after the upgrade.
func compatNegotiationVariant(sources []PlaybackMediaSource) string {
	var variant strings.Builder
	for _, source := range sources {
		fmt.Fprintf(&variant, "%s|a=%s|s=%s|r=%t|ts=%t|ta=%t|dv=%t;",
			canonicalCompatID(source.ID),
			compatOptionalIndex(source.SelectedAudioStreamIndex),
			compatOptionalIndex(source.SelectedSubtitleStreamIndex),
			source.HLSRemux,
			source.HLSRemuxMPEGTS,
			source.TranscodeAudio,
			source.DVStripToHDR10,
		)
	}
	return variant.String()
}

func compatOptionalIndex(index *int) string {
	if index == nil {
		return ""
	}
	return strconv.Itoa(*index)
}

func compatColorRange(colorRange string) string {
	colorRange = strings.TrimSpace(colorRange)
	if strings.EqualFold(colorRange, "unknown") {
		// The scanner persists this sentinel so legacy probe repair converges,
		// but Jellyfin omits ColorRange when ffprobe did not provide a value.
		return ""
	}
	return colorRange
}

func mediaSourceETag(version catalog.FileVersion) string {
	sum := sha1.Sum(fmt.Appendf(nil, "%d:%s:%s:%d", version.FileID, version.Container, version.CodecVideo, version.Bitrate))
	return hex.EncodeToString(sum[:8])
}

func effectiveAudioStreamIndex(version catalog.FileVersion) *int {
	index := version.EffectiveAudioTrackIndex
	if index == nil || *index < 0 || *index >= len(version.AudioTracks) {
		return nil
	}
	return new(len(version.VideoTracks) + *index)
}

// defaultAudioStreamIndex is the stream the client should start with: the
// catalog's per-viewer choice (audio language preference, including the
// original-language preference, and the series' remembered track) when the
// detail carries one, otherwise the file's default track. Jellyfin likewise
// applies the user's audio preferences to DefaultAudioStreamIndex.
func defaultAudioStreamIndex(version catalog.FileVersion) *int {
	if len(version.AudioTracks) == 0 {
		return nil
	}
	if index := effectiveAudioStreamIndex(version); index != nil {
		return index
	}
	value := len(version.VideoTracks) + playback.SelectAudioTrack(version.AudioTracks, "", nil)
	return &value
}

// losslessPassthroughCodecs are audio codecs that require dedicated hardware
// passthrough (AV receiver or decoder chip) and cannot be decoded by
// software-only players like ExoPlayer on most Android TV devices.
var losslessPassthroughCodecs = map[string]bool{
	"truehd": true,
	"mlp":    true,
}

// compatFallbackCodecRank breaks ties between playable routes. Unlisted
// codecs rank last.
var compatFallbackCodecRank = map[string]int{
	"eac3":      1,
	"ac3":       2,
	"dts":       3,
	"aac":       4,
	"flac":      5,
	"opus":      6,
	"vorbis":    7,
	"mp3":       8,
	"pcm_s16le": 9,
	"pcm_s24le": 10,
}

type audioFallbackScore struct {
	sameLanguage bool
	directPlay   bool
	directStream bool
	codecRank    int
}

func (s audioFallbackScore) better(other audioFallbackScore) bool {
	if s.sameLanguage != other.sameLanguage {
		return s.sameLanguage
	}
	if s.directPlay != other.directPlay {
		return s.directPlay
	}
	if s.directStream != other.directStream {
		return s.directStream
	}
	return s.codecRank < other.codecRank
}

// needsPassthroughFallback avoids offering TrueHD or MLP to a device that
// has not explicitly declared support, even if it accepts a wildcard.
func (p DeviceProfile) needsPassthroughFallback(codec string) bool {
	codec = normalizeCompatToken(codec)
	if !losslessPassthroughCodecs[codec] {
		return false
	}
	for _, profile := range p.DirectPlayProfiles {
		if !matchesVideoType(profile.Type) {
			continue
		}
		for part := range strings.SplitSeq(profile.AudioCodec, ",") {
			if normalizeCompatToken(part) == codec {
				return false
			}
		}
	}
	return true
}

// planAudioFallback returns the selected plan when it checks audio routes.
// With conversion off, try a playable mix in the selected language before
// refusing the start. A valid stream index in the request still wins.
func (planner *audioRoutePlanner) planAudioFallback(defaultIdx *int) (PlaybackMediaSource, bool) {
	version := planner.base.Version
	if len(version.AudioTracks) < 2 || defaultIdx == nil || !isValidCompatAudioStreamIndex(version, *defaultIdx) {
		return PlaybackMediaSource{}, false
	}
	defaultTrackIdx := *defaultIdx - len(version.VideoTracks)
	defaultTrack := version.AudioTracks[defaultTrackIdx]
	if !planner.profile.needsPassthroughFallback(defaultTrack.Codec) {
		if planner.allowHLS {
			return PlaybackMediaSource{}, false
		}
		source := planner.plan(defaultIdx)
		if source.SupportsDirectPlay || source.SupportsDirectStream {
			return source, true
		}
	}

	var bestSource PlaybackMediaSource
	var best audioFallbackScore
	for i, track := range version.AudioTracks {
		if i == defaultTrackIdx || !sameAudioRole(defaultTrack, track) {
			continue
		}
		sameLanguage := strings.EqualFold(strings.TrimSpace(track.Language), strings.TrimSpace(defaultTrack.Language)) ||
			mediatrack.LangMatch(track.Language, defaultTrack.Language)
		// A saved commentary or description always keeps its language.
		if !sameLanguage && (!planner.allowHLS || !mediatrack.IsMainAudioTrack(defaultTrack)) {
			continue
		}
		if planner.profile.needsPassthroughFallback(track.Codec) {
			continue
		}
		index := len(version.VideoTracks) + i
		source := planner.plan(&index)
		if !source.SupportsDirectPlay && !source.SupportsDirectStream && !source.SupportsTranscoding {
			continue
		}
		score := audioFallbackScore{
			sameLanguage: sameLanguage,
			directPlay:   source.SupportsDirectPlay,
			directStream: source.SupportsDirectStream || (source.SupportsTranscoding && source.HLSRemux && !source.TranscodeAudio),
			codecRank:    cmp.Or(compatFallbackCodecRank[normalizeCompatToken(track.Codec)], math.MaxInt),
		}
		if bestSource.SelectedAudioStreamIndex == nil || score.better(best) {
			bestSource, best = source, score
		}
	}
	return bestSource, bestSource.SelectedAudioStreamIndex != nil
}

func sameAudioRole(a, b models.AudioTrack) bool {
	return mediatrack.IsMainAudioTrack(a) == mediatrack.IsMainAudioTrack(b) &&
		mediatrack.IsCommentaryTrack(a) == mediatrack.IsCommentaryTrack(b)
}

// compatAudioStreamUndecodable reports whether streamIndex names an audio
// track FFmpeg cannot decode (playback.AudioTrackDecodable).
func compatAudioStreamUndecodable(version catalog.FileVersion, streamIndex *int) bool {
	if streamIndex == nil {
		return false
	}
	index := *streamIndex - len(version.VideoTracks)
	return index >= 0 && index < len(version.AudioTracks) && !playback.AudioTrackDecodable(version.AudioTracks, index, version.CodecAudio)
}

func effectiveCompatAudioStreamIndex(source PlaybackMediaSource) *int {
	if source.SelectedAudioStreamIndex != nil && isValidCompatAudioStreamIndex(source.Version, *source.SelectedAudioStreamIndex) {
		return intPtr(*source.SelectedAudioStreamIndex)
	}
	if source.DefaultAudioStreamIndex != nil && isValidCompatAudioStreamIndex(source.Version, *source.DefaultAudioStreamIndex) {
		return intPtr(*source.DefaultAudioStreamIndex)
	}
	return nil
}

func compatAudioTrackIndex(source PlaybackMediaSource) (int, bool) {
	streamIndex := effectiveCompatAudioStreamIndex(source)
	if streamIndex == nil {
		return 0, false
	}
	audioTrackIndex := *streamIndex - len(source.Version.VideoTracks)
	if audioTrackIndex < 0 || audioTrackIndex >= len(source.Version.AudioTracks) {
		return 0, false
	}
	return audioTrackIndex, true
}

// compatRequiresAudioTrack reports whether the transcode must fail rather than
// drop the negotiated audio track when the file lacks it.
func compatRequiresAudioTrack(source PlaybackMediaSource) bool {
	return effectiveCompatAudioStreamIndex(source) != nil
}

// compatAudioRequirementMatches accepts a recipe written before negotiated audio
// became mandatory, so segment requests across an API upgrade keep their
// remote executor. A recipe may not demand audio the source no longer offers.
// Starts compare strictly instead, so a new start replaces a legacy runtime.
func compatAudioRequirementMatches(requireAudioTrack bool, source PlaybackMediaSource) bool {
	return !requireAudioTrack || compatRequiresAudioTrack(source)
}

func compatAudioTrackIndexOrDefault(source PlaybackMediaSource) int {
	if audioTrackIndex, ok := compatAudioTrackIndex(source); ok {
		return audioTrackIndex
	}
	return 0
}

func compatSourceAudioChannels(source PlaybackMediaSource) int {
	audioTrackIndex := compatAudioTrackIndexOrDefault(source)
	if audioTrackIndex < 0 || audioTrackIndex >= len(source.Version.AudioTracks) {
		return 0
	}
	channels := source.Version.AudioTracks[audioTrackIndex].Channels
	if channels <= 2 {
		return 0
	}
	return channels
}

// compatSourceAudioCodec is the selected source audio track's codec, or empty
// when the source has no such track.
func compatSourceAudioCodec(source PlaybackMediaSource) string {
	audioTrackIndex := compatAudioTrackIndexOrDefault(source)
	if audioTrackIndex < 0 || audioTrackIndex >= len(source.Version.AudioTracks) {
		return ""
	}
	return source.Version.AudioTracks[audioTrackIndex].Codec
}

func isValidCompatAudioStreamIndex(version catalog.FileVersion, streamIndex int) bool {
	audioStart := len(version.VideoTracks)
	audioEnd := audioStart + len(version.AudioTracks)
	return streamIndex >= audioStart && streamIndex < audioEnd
}

func defaultSubtitleStreamIndex(version catalog.FileVersion) *int {
	if len(version.SubtitleTracks) == 0 {
		return nil
	}
	for index, track := range version.SubtitleTracks {
		if track.Default {
			value := subtitleTrackIndex(version, track, index)
			return &value
		}
	}
	return nil
}

func subtitleTrackIndex(version catalog.FileVersion, track catalog.VersionSubtitleTrack, fallback int) int {
	if track.Index > 0 {
		return track.Index
	}
	return len(version.VideoTracks) + len(version.AudioTracks) + fallback
}

func nextDownloadedSubtitleIndex(version catalog.FileVersion) int {
	maxIndex := len(version.VideoTracks) + len(version.AudioTracks) - 1
	for index, track := range version.SubtitleTracks {
		streamIndex := subtitleTrackIndex(version, track, index)
		if streamIndex > maxIndex {
			maxIndex = streamIndex
		}
	}
	return maxIndex + 1
}

func subtitleTrackStreamable(codec string, external bool) bool {
	return external || !playback.NeedsBurnIn(codec)
}

// isValidCompatSubtitleStreamIndex reports whether streamIndex addresses a
// subtitle inventory entry: an embedded/external track or one of
// the downloaded subtitles appended after the embedded streams.
func isValidCompatSubtitleStreamIndex(version catalog.FileVersion, downloadedCount, streamIndex int) bool {
	for index, track := range version.SubtitleTracks {
		if subtitleTrackIndex(version, track, index) == streamIndex {
			return true
		}
	}
	if downloadedCount > 0 {
		base := nextDownloadedSubtitleIndex(version)
		if streamIndex >= base && streamIndex < base+downloadedCount {
			return true
		}
	}
	return false
}

// resolveSelectedSubtitleStreamIndex maps a client-requested subtitle stream
// index onto the selection stored for the session. A nil request keeps the
// media default; a negative request is preserved as an explicit "subtitles off"
// (-1); a valid request is honored; an invalid request falls back to the media
// default.
//
// downloadedKnown reports whether the downloaded-subtitle list was loaded
// successfully. When it is false, an index that does not match an
// embedded/external track is honored rather than downgraded, because it may be a
// downloaded subtitle we could not enumerate — losing the user's choice on a
// transient lookup failure is worse than echoing an index whose stream is
// temporarily absent.
func resolveSelectedSubtitleStreamIndex(version catalog.FileVersion, downloadedCount int, downloadedKnown bool, requested, mediaDefault *int) *int {
	if requested == nil {
		return mediaDefault
	}
	if *requested < 0 {
		return intPtr(-1)
	}
	if isValidCompatSubtitleStreamIndex(version, downloadedCount, *requested) {
		return intPtr(*requested)
	}
	if !downloadedKnown {
		return intPtr(*requested)
	}
	return mediaDefault
}

// effectiveCompatSubtitleStreamIndex returns the subtitle stream index to
// advertise as the default for a source: the explicit selection when present
// (collapsing "subtitles off" to none), otherwise the media default.
// compatStreamSubtitleSelection is the subtitle selection PlaybackInfo's
// stream list reflects. With no requested or default subtitle, because the
// viewer's subtitle mode chose none, no subtitle stream is marked IsDefault;
// clients that start the IsDefault stream would otherwise play a subtitle
// the viewer turned off.
func compatStreamSubtitleSelection(source PlaybackMediaSource) *int {
	if source.SelectedSubtitleStreamIndex == nil {
		return intPtr(-1)
	}
	return source.SelectedSubtitleStreamIndex
}

func effectiveCompatSubtitleStreamIndex(source PlaybackMediaSource) *int {
	if source.SelectedSubtitleStreamIndex != nil {
		if *source.SelectedSubtitleStreamIndex < 0 {
			return nil
		}
		return intPtr(*source.SelectedSubtitleStreamIndex)
	}
	return source.DefaultSubtitleStreamIndex
}

func anyDefaultAudioTrack(tracks []models.AudioTrack) bool {
	for _, track := range tracks {
		if track.Default {
			return true
		}
	}
	return false
}

func parseCompatFrameRate(raw string) float64 {
	if strings.TrimSpace(raw) == "" {
		return 0
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err == nil {
		return value
	}
	if strings.Contains(raw, "/") {
		parts := strings.SplitN(raw, "/", 2)
		if len(parts) == 2 {
			num, numErr := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
			den, denErr := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
			if numErr == nil && denErr == nil && den != 0 {
				return num / den
			}
		}
	}
	return 0
}

// compatAudioSpatialFormat mirrors Jellyfin's MediaStream.AudioSpatialFormat,
// derived from the ffprobe profile string by case-insensitive substring match.
func compatAudioSpatialFormat(profile string) string {
	lower := strings.ToLower(profile)
	switch {
	case strings.Contains(lower, "dolby atmos"):
		return "DolbyAtmos"
	case strings.Contains(lower, "dts:x"):
		return "DTSX"
	default:
		return "None"
	}
}

// videoTrackDisplayTitle builds the label Jellyfin's MediaStream.DisplayTitle
// gives a video stream: resolution, upper-cased codec, then the Dolby Vision
// profile or the video range ("4K HEVC Dolby Vision Profile 8.1 (HDR10)",
// "1080p H264 SDR"). Silo also names HDR10+, which Jellyfin reports as "HDR".
// The track title is left out: when the file has none, the scanner stores
// ffprobe's codec long name there, which would only repeat the codec.
func videoTrackDisplayTitle(track models.VideoTrack, versionHDR bool) string {
	parts := make([]string, 0, 3)
	if resolution := compatVideoResolutionLabel(track.Width, track.Height, track.Interlaced); resolution != "" {
		parts = append(parts, resolution)
	}
	if codec := strings.TrimSpace(track.Codec); codec != "" {
		parts = append(parts, strings.ToUpper(codec))
	}
	rangeType := compatVideoRangeType(track, versionHDR)
	hdr10Plus := strings.HasSuffix(rangeType, compatRangeHDR10Plus)
	dolbyVision := ""
	if strings.HasPrefix(rangeType, compatRangeDOVI) {
		// The range type has no HDR10+ form for profiles other than 7, 8 and
		// 10, so read the track's own flag as well.
		dolbyVision = compatDolbyVisionTitle(track, hdr10Plus || track.HDR10Plus)
	}
	switch {
	case dolbyVision != "":
		parts = append(parts, dolbyVision)
	case hdr10Plus:
		parts = append(parts, "HDR10+")
	default:
		if videoRange := compatVideoRange(track, versionHDR); videoRange != compatRangeUnknown {
			parts = append(parts, videoRange)
		}
	}
	return strings.Join(parts, " ")
}

// compatVideoResolutionLabel follows Jellyfin's MediaStream.GetResolutionText:
// each label covers frames up to its 16:9 size, with room for ultrawide and
// 4:3 frames, so 2560x1080 is 1080p and 3840x1600 is 4K.
func compatVideoResolutionLabel(width, height int, interlaced bool) string {
	if width <= 0 || height <= 0 {
		return ""
	}
	scan := "p"
	if interlaced {
		scan = "i"
	}
	for _, step := range []struct {
		maxWidth, maxHeight int
		lines               string
	}{
		{256, 144, "144"},
		{426, 240, "240"},
		{640, 360, "360"},
		{682, 384, "384"},
		{720, 404, "404"},
		{854, 480, "480"},
		{960, 544, "540"},
		{1024, 576, "576"},
		{1280, 962, "720"},
		{2560, 1440, "1080"},
	} {
		if width <= step.maxWidth && height <= step.maxHeight {
			return step.lines + scan
		}
	}
	switch {
	case width <= 4096 && height <= 3072:
		return "4K"
	case width <= 8192 && height <= 6144:
		return "8K"
	default:
		return ""
	}
}

// compatDolbyVisionTitle follows Jellyfin's MediaStream.VideoDoViTitle
// ("Dolby Vision Profile 8.1 (HDR10)"), naming an HDR10+ base layer as
// "(HDR10+)". A track with no recorded profile, which older probes and seeded
// rows name Dolby Vision only through the range type, is "Dolby Vision". It
// is empty for profiles Jellyfin does not label.
func compatDolbyVisionTitle(track models.VideoTrack, hdr10Plus bool) string {
	title := "Dolby Vision"
	switch profile := compatDolbyVisionProfile(track); profile {
	case 0:
	case 4, 5, 7, 8, 9, 10:
		title += " Profile " + strconv.Itoa(profile)
		if track.DVBLCompatID > 0 {
			title += "." + strconv.Itoa(track.DVBLCompatID)
		}
	default:
		return ""
	}
	if hdr10Plus {
		return title + " (HDR10+)"
	}
	switch track.DVBLCompatID {
	case 1, 6: // 6 is Blu-ray, which in practice is HDR10.
		return title + " (HDR10)"
	case 2:
		return title + " (SDR)"
	case 4:
		return title + " (HLG)"
	default:
		return title
	}
}

func audioTrackDisplayTitle(track models.AudioTrack) string {
	lang := compatLanguageName(track.Language)
	// Jellyfin prefers the ffprobe profile over the codec name in audio display
	// titles (e.g. "DTS-HD MA", "Dolby Digital Plus + Dolby Atmos"), except the
	// uninformative AAC "LC" profile.
	codec := audioCodecDisplayName(track.Codec)
	if profile := strings.TrimSpace(track.Profile); profile != "" && !strings.EqualFold(profile, "lc") {
		codec = profile
	}
	channels := audioChannelsDisplayName(track.Channels)
	title := strings.TrimSpace(codec + " " + channels)
	if lang != "" {
		title = lang + " - " + title
	}
	// Append the file's own title tag only when it adds something, such as
	// "Commentary". Title is not used: for an untagged track the scanner fills
	// it with ffprobe's codec long name ("ATSC A/52B (AC-3, E-AC-3)").
	embedded := strings.TrimSpace(track.EmbeddedTitle)
	if !audioLabelRepeatsTitle(embedded, title, track) {
		title += " - " + embedded
	}
	return title
}

func audioCodecDisplayName(codec string) string {
	switch normalizeCompatToken(codec) {
	case "truehd":
		return "TrueHD"
	case "mlp":
		return "MLP"
	case "ac3":
		return "AC3"
	case "eac3":
		return "EAC3"
	case "dts":
		return "DTS"
	case "dtshd", "dtshd_ma":
		return "DTS-HD MA"
	case "aac":
		return "AAC"
	case "mp3":
		return "MP3"
	case "flac":
		return "FLAC"
	case "opus":
		return "Opus"
	case "vorbis":
		return "Vorbis"
	case "pcms16le", "pcms24le", "pcms32le", "pcmf32le":
		return "PCM"
	default:
		return strings.ToUpper(strings.TrimSpace(codec))
	}
}

// compatChannelLayout trims ffprobe's layout variant the way Jellyfin's
// ParseChannelLayout does ("5.1(side)" becomes "5.1"); clients match their
// channel badges against that form.
func compatChannelLayout(layout string) string {
	base, _, _ := strings.Cut(layout, "(")
	return base
}

func audioChannelsDisplayName(channels int) string {
	switch channels {
	case 1:
		return "Mono"
	case 2:
		return "Stereo"
	case 6:
		return "5.1"
	case 8:
		return "7.1"
	default:
		if channels > 0 {
			return fmt.Sprintf("%d ch", channels)
		}
		return ""
	}
}

// audioLabelRepeatsTitle reports whether every word of an audio title tag is
// already in the display title, one of the language's codes or the codec, or
// is a channel word that fits the track, as with tags such as "English",
// "ENG 5.1" or "EAC3 Surround 5.1". A channel word that contradicts the track,
// such as "Mono" on a stereo track, is kept.
func audioLabelRepeatsTitle(label, displayTitle string, track models.AudioTrack) bool {
	// A tag that is itself a language tag with a subtag, such as "de-DE" on a
	// de-AT track, is compared whole: a different region says something new.
	if strings.Contains(label, "-") {
		if tag := lang.CanonicalTag(label); tag != "" && lang.PrimaryLanguage(tag) != "" &&
			lang.PrimaryLanguage(tag) == lang.PrimaryLanguage(track.Language) {
			return strings.EqualFold(tag, lang.CanonicalTag(track.Language))
		}
	}
	known := map[string]bool{}
	switch {
	case track.Channels == 1:
		known["mono"], known["1.0"] = true, true
	case track.Channels == 2:
		known["stereo"], known["2.0"] = true, true
	case track.Channels > 2:
		known["surround"] = true
	}
	sources := []string{displayTitle, track.Language, track.Codec, compatChannelLayout(track.Layout)}
	sources = append(sources, lang.CodeAliases(lang.PrimaryLanguage(track.Language))...)
	for _, s := range sources {
		for _, word := range audioLabelWords(s) {
			known[word] = true
		}
	}
	for _, word := range audioLabelWords(label) {
		if !known[word] {
			return false
		}
	}
	return true
}

// audioCodecSpellings joins hyphenated codec names so "AC-3" and "E-AC-3"
// match the stored codecs ac3 and eac3.
var audioCodecSpellings = strings.NewReplacer("e-ac-3", "eac3", "ac-3", "ac3")

func audioLabelWords(s string) []string {
	words := strings.FieldsFunc(audioCodecSpellings.Replace(strings.ToLower(s)), func(r rune) bool {
		switch r {
		case '-', '_', '/', ',', '(', ')', '[', ']', ':', '|':
			return true
		}
		return unicode.IsSpace(r)
	})
	out := words[:0]
	for _, word := range words {
		// A trailing full stop ("English.") is punctuation; "5.1" keeps its dot.
		if word = strings.TrimRight(word, "."); word != "" {
			out = append(out, word)
		}
	}
	return out
}

func compatSubtitleDisplayTitle(track catalog.VersionSubtitleTrack) string {
	base := compatLanguageName(track.Language)
	tags := make([]string, 0, 4)
	if variant := subtitleVariantLabel(track.Codec, track.Language, track.Title, track.EmbeddedTitle, track.FileName); variant != "" {
		tags = append(tags, variant)
	}
	if track.Forced {
		tags = append(tags, "Forced")
	}
	if track.HearingImpaired || subtitleHasSDH(track.Title, track.EmbeddedTitle, track.FileName) {
		tags = append(tags, "SDH")
	}
	if track.External {
		tags = append(tags, "External")
	} else {
		tags = append(tags, "Embedded")
	}
	tags = append(tags, subtitleFormatLabel(track.Codec))
	return formatSubtitleLabel(base, tags...)
}

func downloadedSubtitleDisplayTitle(sub subtitles.DownloadedSubtitle) string {
	base := compatLanguageName(sub.Language)
	tags := []string{"Downloaded"}
	if sub.HearingImpaired {
		tags = append(tags, "SDH")
	}
	tags = append(tags, subtitleFormatLabel(string(sub.Format)))
	if provider := subtitleProviderLabel(sub.Provider); provider != "" {
		tags = append(tags, provider)
	}
	return formatSubtitleLabel(base, tags...)
}

// compatLocalizedOriginal is Jellyfin 12's MediaStream.LocalizedOriginal
// label, which it sets on every audio stream.
const compatLocalizedOriginal = "Original"

// compatLocalizedLanguage is Jellyfin 12's MediaStream.LocalizedLanguage: the
// display name of a stream's language, empty when the stream has none.
func compatLocalizedLanguage(code string) string {
	if strings.TrimSpace(code) == "" {
		return ""
	}
	return compatLanguageName(code)
}

func compatLanguageName(code string) string {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return "Unknown"
	}
	normalized := strings.ToLower(trimmed)
	if name, ok := compatLanguageNames[normalized]; ok {
		return name
	}
	if name := compatRegionalLanguageName(trimmed); name != "" {
		return name
	}
	if len(normalized) > 3 {
		return titleCaseWords(trimmed)
	}
	return strings.ToUpper(normalized)
}

// compatRegionalLanguageName names a tag with a script or region the way the
// web app does, using CLDR: "Brazilian Portuguese", "Traditional Chinese",
// "Portuguese (Angola)". Bare, undefined, private-use and malformed tags
// return "", and so do tags with any other subtag: CLDR names drop variants
// and extensions, so "ca-ES-valencia" and "ca-ES" would share a label.
func compatRegionalLanguageName(code string) string {
	canonical := lang.CanonicalTag(code)
	if !strings.Contains(canonical, "-") || lang.PrimaryLanguage(canonical) == "" {
		return ""
	}
	tag, err := language.Parse(canonical)
	// CanonicalTag keeps a three-letter second subtag as written, but Parse
	// reads it as an extended language and names that one instead: "es-lat"
	// would become "Latin" and "en-sdh" "Southern Kurdish".
	if err != nil || tag.String() != canonical || len(tag.Variants()) > 0 || len(tag.Extensions()) > 0 {
		return ""
	}
	base, _ := tag.Base()
	script, scriptConfidence := tag.Script()
	region, regionConfidence := tag.Region()
	scriptName, regionName := "", ""
	if scriptConfidence == language.Exact {
		scriptName = display.English.Scripts().Name(script)
	}
	if regionConfidence == language.Exact {
		regionName = display.English.Regions().Name(region)
	}
	// A subtag CLDR can't name would vanish from the label, so "ur-Aran-PK"
	// would read the same as "ur-PK" and "sr-Latn-CS" the same as "sr-Latn".
	if (scriptConfidence == language.Exact && scriptName == "") || (regionConfidence == language.Exact && regionName == "") {
		return ""
	}
	if base.String() == "sr" && script.String() == "Latn" && scriptConfidence == language.Exact {
		// CLDR names sr-Latn through its "sh" alias, "Serbo-Croatian",
		// which hides both the language and the script.
		qualifiers := []string{scriptName}
		if regionName != "" {
			qualifiers = append(qualifiers, regionName)
		}
		return display.English.Languages().Name(base) + " (" + strings.Join(qualifiers, ", ") + ")"
	}
	return display.English.Tags().Name(tag)
}

func subtitleFormatLabel(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "", "unknown":
		return "Subtitle"
	case "srt", "subrip":
		return "SRT"
	case "ass":
		return "ASS"
	case "ssa":
		return "SSA"
	case "vtt", "webvtt":
		return "VTT"
	case "mov_text":
		return "MOV_TEXT"
	case "hdmv_pgs_subtitle", "pgs":
		return "PGS"
	case "dvd_subtitle":
		return "DVD_SUB"
	case "dvb_subtitle":
		return "DVB_SUB"
	default:
		return strings.ToUpper(strings.TrimSpace(codec))
	}
}

func subtitleVariantLabel(codec, language string, values ...string) string {
	for _, value := range values {
		candidate := strings.TrimSpace(value)
		if candidate == "" {
			continue
		}
		if subtitleHasSDH(candidate) || subtitleTitleLooksGeneric(candidate, codec, language) || subtitleTitleLooksFilename(candidate) {
			continue
		}
		return titleCaseWords(candidate)
	}
	return ""
}

func subtitleHasSDH(values ...string) bool {
	for _, value := range values {
		normalized := strings.ToLower(strings.TrimSpace(value))
		switch {
		case normalized == "sdh",
			normalized == "cc",
			normalized == "hi",
			normalized == "hearing impaired",
			normalized == "hearing-impaired",
			normalized == "closed captions",
			normalized == "closed caption",
			strings.Contains(normalized, " sdh"),
			strings.Contains(normalized, "cc "),
			strings.Contains(normalized, "closed caption"),
			strings.Contains(normalized, "hearing impaired"):
			return true
		}
	}
	return false
}

func subtitleTitleLooksGeneric(title, codec, language string) bool {
	normalized := strings.ToLower(strings.TrimSpace(title))
	if normalized == "" {
		return true
	}
	if normalized == strings.ToLower(strings.TrimSpace(codec)) || normalized == strings.ToLower(subtitleFormatLabel(codec)) {
		return true
	}
	if normalized == strings.ToLower(strings.TrimSpace(language)) || normalized == strings.ToLower(compatLanguageName(language)) {
		return true
	}
	switch normalized {
	case "subtitle", "subtitles", "text", "subrip", "mov_text", "unknown":
		return true
	default:
		return false
	}
}

func subtitleTitleLooksFilename(title string) bool {
	trimmed := strings.TrimSpace(title)
	if trimmed == "" {
		return false
	}
	if filepath.Ext(trimmed) != "" {
		return true
	}
	return strings.ContainsAny(trimmed, "/\\[]")
}

func subtitleProviderLabel(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "":
		return ""
	case "opensubtitles":
		return "OpenSubtitles"
	case "subsource":
		return "SubSource"
	case "subdl":
		return "SubDL"
	default:
		return titleCaseWords(provider)
	}
}

func formatSubtitleLabel(base string, tags ...string) string {
	unique := make([]string, 0, len(tags))
	seen := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		trimmed := strings.TrimSpace(tag)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		unique = append(unique, trimmed)
	}
	if base == "" {
		base = "Unknown"
	}
	if len(unique) == 0 {
		return base
	}
	return fmt.Sprintf("%s (%s)", base, strings.Join(unique, ", "))
}

func titleCaseWords(value string) string {
	parts := strings.FieldsFunc(strings.TrimSpace(value), func(r rune) bool {
		return r == ' ' || r == '_' || r == '-'
	})
	if len(parts) == 0 {
		return ""
	}
	for i, part := range parts {
		if part == "" {
			continue
		}
		upper := strings.ToUpper(part)
		if part == upper && len(part) <= 5 {
			parts[i] = upper
			continue
		}
		parts[i] = strings.ToUpper(part[:1]) + strings.ToLower(part[1:])
	}
	return strings.Join(parts, " ")
}

func subtitleDeliveryMethod(external bool) string {
	if external {
		return "External"
	}
	return "Embed"
}

func compatVideoPath(routeItemID string, audioV2 bool) string {
	base := "/Videos/" + routeItemID
	if audioV2 {
		base += "/" + compatAudioV2PathSegment
	}
	return base
}

// subtitleDeliveryURL is a subtitle stream URL authorized by its
// PlaySessionId. It never carries the caller's token: the token authorizes the
// whole account for as long as the login lasts, and a logged URL must grant at
// most this play's media.
func subtitleDeliveryURL(routeItemID, mediaSourceID string, streamIndex int, format, playSessionID string) string {
	base := subtitleStreamPath(routeItemID, mediaSourceID, streamIndex, format)
	if playSessionID == "" {
		return base
	}
	return base + "?" + url.Values{"PlaySessionId": {playSessionID}}.Encode()
}

// storedSubtitleDeliveryURL is subtitleDeliveryURL for a stored subtitle. It
// also names the subtitle by ID, because its stream index is its position among
// the file's stored subtitles and moves when an earlier one is deleted.
func storedSubtitleDeliveryURL(routeItemID, mediaSourceID string, streamIndex int, format, playSessionID string, storedID int) string {
	query := url.Values{storedSubtitleIDQuery: {strconv.Itoa(storedID)}}
	if playSessionID != "" {
		query.Set("PlaySessionId", playSessionID)
	}
	return subtitleStreamPath(routeItemID, mediaSourceID, streamIndex, format) + "?" + query.Encode()
}

// subtitleStreamPath is the subtitle stream route without a query. An external
// subtitle's Path is this route, sidecar or stored alike, so a client that
// fetches by Path gets the subtitle. A stored subtitle's Path resolves by its
// stream index against the current stored list; only its DeliveryUrl pins it
// by ID, because a query would hide the route's extension.
func subtitleStreamPath(routeItemID, mediaSourceID string, streamIndex int, format string) string {
	return fmt.Sprintf("/Videos/%s/%s/Subtitles/%d/stream.%s", routeItemID, mediaSourceID, streamIndex, format)
}

func subtitlePath(track catalog.VersionSubtitleTrack, routeItemID, mediaSourceID string, streamIndex int, format string) string {
	if !track.External {
		return ""
	}
	return subtitleStreamPath(routeItemID, mediaSourceID, streamIndex, format)
}

func subtitleExternalURL(track catalog.VersionSubtitleTrack) *bool {
	if !track.External {
		return nil
	}
	return boolPtr(false)
}

func subtitleRouteFormat(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "ass", "ssa":
		return "ass"
	case "vtt", "webvtt":
		return "vtt"
	case "srt", "subrip":
		return "srt"
	default:
		return "vtt"
	}
}

func boolDefault(value *bool, fallback bool) bool {
	if value == nil {
		return fallback
	}
	return *value
}

func boolPtr(value bool) *bool {
	return &value
}

func applyPlaybackQueryOverrides(req *playbackInfoRequest, query url.Values) {
	if value, err := strconv.ParseInt(firstQueryValue(query, "StartTimeTicks"), 10, 64); err == nil {
		req.StartTimeTicks = value
	}
	if value, err := strconv.ParseInt(firstQueryValue(query, "MaxStreamingBitrate"), 10, 64); err == nil {
		req.MaxStreamingBitrate = value
	}
	if value, ok := parseOptionalInt(firstQueryValue(query, "MaxAudioChannels")); ok {
		req.MaxAudioChannels = value
	}
	if value, ok := parseOptionalBool(firstQueryValue(query, "SiloSeekReanchor")); ok {
		req.SiloSeekReanchor = value
	}
	if value, ok := parseOptionalBool(firstQueryValue(query, "AlwaysBurnInSubtitleWhenTranscoding")); ok {
		req.AlwaysBurnInSubtitleWhenTranscoding = value
	}
	if value := firstQueryValue(query, "UserId"); value != "" {
		req.UserID = value
	}
	if value := firstQueryValue(query, "MediaSourceId"); value != "" {
		req.MediaSourceID = value
	}
	if value, ok := parseOptionalInt(firstQueryValue(query, "AudioStreamIndex")); ok {
		req.AudioStreamIndex = compatIntValueOf(value)
	}
	if value, ok := parseOptionalInt(firstQueryValue(query, "SubtitleStreamIndex")); ok {
		req.SubtitleStreamIndex = compatIntValueOf(value)
	}
	if value, ok := parseOptionalBool(firstQueryValue(query, "EnableDirectPlay")); ok {
		req.EnableDirectPlay = &value
	}
	if value, ok := parseOptionalBool(firstQueryValue(query, "EnableDirectStream")); ok {
		req.EnableDirectStream = &value
	}
	if value, ok := parseOptionalBool(firstQueryValue(query, "EnableTranscoding")); ok {
		req.EnableTranscoding = &value
	}
	if value, ok := parseOptionalBool(firstQueryValue(query, "AllowVideoStreamCopy")); ok {
		req.AllowVideoStreamCopy = &value
	}
	if value, ok := parseOptionalBool(firstQueryValue(query, "AllowAudioStreamCopy")); ok {
		req.AllowAudioStreamCopy = &value
	}
}

func firstQueryValue(values url.Values, key string) string {
	for currentKey, entries := range values {
		if strings.EqualFold(currentKey, key) && len(entries) > 0 {
			return strings.TrimSpace(entries[0])
		}
	}
	return ""
}

func parseOptionalBool(raw string) (bool, bool) {
	if strings.TrimSpace(raw) == "" {
		return false, false
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, false
	}
	return value, true
}

func parseOptionalInt(raw string) (int, bool) {
	if strings.TrimSpace(raw) == "" {
		return 0, false
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	return value, true
}

// compatIntValue is a nullable integer from a Jellyfin request body. Like
// Jellyfin, it accepts a number or a numeric string, and reads null, an empty
// string or a blank string as unset: Jellyfin Web sends
// "SubtitleStreamIndex":"" when playback starts from a series page.
type compatIntValue struct {
	value int
	set   bool
}

func (v *compatIntValue) UnmarshalJSON(data []byte) error {
	*v = compatIntValue{}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		return nil
	}

	var number int
	if err := json.Unmarshal(data, &number); err == nil {
		*v = compatIntValue{value: number, set: true}
		return nil
	}

	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil {
		return err
	}
	*v = compatIntValue{value: parsed, set: true}
	return nil
}

// get returns the value and whether the request set one.
func (v *compatIntValue) get() (int, bool) {
	return v.value, v.set
}

func compatIntValueOf(value int) compatIntValue {
	return compatIntValue{value: value, set: true}
}

func (h *PlaybackHandler) playbackUnavailable(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrSessionNotFound):
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Authentication failed")
	default:
		writeCompatUpstreamError(w, err)
	}
}

func compatSubtitleExtractionURL(track catalog.VersionSubtitleTrack, item, source string, index int, format, session string) string {
	if !subtitleTrackStreamable(track.Codec, track.External) {
		return ""
	}
	return subtitleDeliveryURL(item, source, index, format, session)
}

// Persist delivery for every text track so clients can enable tracks later.
// The selected track determines video compatibility and any burn-in recipe.
func applyCompatSubtitleDelivery(source *PlaybackMediaSource, profile DeviceProfile, alwaysBurn bool) {
	selected := effectiveCompatSubtitleStreamIndex(*source)
	selectedTrackFound := false
	source.SubtitleDeliveries = make(map[int]PlaybackSubtitleDelivery)
	for index, track := range source.Version.SubtitleTracks {
		streamIndex := subtitleTrackIndex(source.Version, track, index)
		embed, external := len(profile.SubtitleProfiles) == 0, len(profile.SubtitleProfiles) == 0
		for _, sub := range profile.SubtitleProfiles {
			if compatSubtitleProfileFormat(sub.Format) != compatSubtitleProfileFormat(track.Codec) {
				continue
			}
			embed = embed || strings.EqualFold(sub.Method, "Embed")
			external = external || strings.EqualFold(sub.Method, "External")
		}
		// FFmpeg can't demux an index-only track, so neither can a stream
		// that carries it embedded, and it can't be burned in: only the
		// server's external delivery, which reads the index, shows it.
		if track.IndexOnly {
			embed = false
		}
		text := !playback.NeedsBurnIn(track.Codec)
		var delivery PlaybackSubtitleDelivery
		if format, ok := profile.ExternalSubtitleFormat(track.Codec); ok && text {
			external = true
			delivery.Format = format
		}
		delivery.External = text && external && !embed
		if text {
			source.SubtitleDeliveries[streamIndex] = delivery
		}
		if selected == nil || streamIndex != *selected {
			continue
		}
		selectedTrackFound = true
		source.SubtitleDeliveryFormat = delivery.Format
		source.SubtitleExternalDelivery = delivery.External
		if (track.External && !external) || (!embed && (!external || !text)) {
			source.SupportsDirectPlay = false
		}
		if !text || !external || alwaysBurn {
			// This selection rules out a remux or HLS copy, but direct play
			// still delivers the track, in the original file or alongside it,
			// so direct stream stays with direct play (#5871).
			source.SupportsDirectStream = source.SupportsDirectStream && source.SupportsDirectPlay
			source.progressiveRemuxFallback = false
			source.SupportsTranscoding = source.CanBurnSubtitle && !track.External && !track.IndexOnly
			// A burn-in is a full encode. TranscodeAudio also marks a video-copy
			// remux (compatHLSCopiesVideo), so it is cleared with HLSRemux.
			source.HLSRemux = false
			source.TranscodeAudio = false
			source.HLSRemuxAudioStreamIndexes = nil
			source.HLSRemuxMPEGTS = false
			source.DVStripToHDR10 = false
			if source.SupportsTranscoding {
				ordinal := 0
				for preceding := 0; preceding < index; preceding++ {
					if !source.Version.SubtitleTracks[preceding].External {
						ordinal++
					}
				}
				source.SubtitleBurnIn = true
				source.SubtitleTrackIndex = ordinal
				source.SubtitleCodec = track.Codec
			}
		}
	}
	if selected != nil && !selectedTrackFound && alwaysBurn && !source.HLSRemux {
		// Downloaded text is delivered externally. The burn-in flag applies only
		// when encoding video, so direct play and video-copy remux remain valid.
		// Full encoding cannot honor it until downloaded burn-in is implemented.
		source.SupportsTranscoding = false
	}
}

// Downloaded subtitles can only use the external endpoint; they cannot be
// embedded in the original file or burned by the current encoder recipe.
func applyCompatDownloadedSubtitleDelivery(source *PlaybackMediaSource, profile DeviceProfile, downloaded []subtitles.DownloadedSubtitle) {
	selected := effectiveCompatSubtitleStreamIndex(*source)
	if selected == nil || len(profile.SubtitleProfiles) == 0 {
		return
	}
	index := *selected - nextDownloadedSubtitleIndex(source.Version)
	if index < 0 {
		return
	}
	if index < len(downloaded) {
		if format, ok := profile.ExternalSubtitleFormat(string(downloaded[index].Format)); ok {
			source.SubtitleDeliveryFormat = format
			return
		}
	}

	source.SupportsDirectPlay = false
	source.SupportsDirectStream = false
	source.progressiveRemuxFallback = false
	source.SupportsTranscoding = false
}

func compatRequestDeviceID(r *http.Request) string {
	return stripCompatNUL(firstNonEmpty(firstMediaBrowserAuthorizationValue(r, "DeviceId"), firstQueryValue(r.URL.Query(), "DeviceId")))
}

func compatSubtitleProfileFormat(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "hdmv_pgs_subtitle", "pgs", "pgssub":
		return "pgssub"
	case "dvd_subtitle", "dvdsub", "vobsub":
		return "dvdsub"
	case "dvb_subtitle", "dvbsub":
		return "dvbsub"
	case "subrip", "srt":
		return "srt"
	case "webvtt", "vtt":
		return "vtt"
	case "ssa", "ass":
		return "ass"
	default:
		return strings.ToLower(strings.TrimSpace(codec))
	}
}
