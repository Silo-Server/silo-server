package playback

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/clientmetadata"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/streamlocation"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// Transport output facts are independent of the whole-session play method.
const (
	OutputContainerFMP4   = "fmp4"
	OutputContainerMPEGTS = "mpegts"
	OutputProtocolHLS     = "hls"
	OutputProtocolHTTP    = "http"
)

// Session represents an active playback session.
type Session struct {
	ID                   string
	UserID               int
	ProfileID            string
	MediaFileID          int
	RequestedMediaFileID int
	PlayMethod           PlayMethod
	BasePlayMethod       PlayMethod
	TranscodeAudio       bool // when true, remux should transcode audio to AAC
	RemuxDVMode          RemuxDVMode
	// RemuxResumeLeadingPictureDrop freezes the planner's best-effort request
	// to drop open-GOP leading pictures from a seeked progressive remux.
	RemuxResumeLeadingPictureDrop bool
	ClientIP                      string // resolved client IP for the playback session
	StreamLocation                string // local/remote policy classification fixed at playback negotiation
	ClientName                    string // reported playback client name, when available
	ClientVersion                 string // reported playback client version, when available
	ClientBuild                   string // opaque reported client build identifier, when available
	ClientChannel                 string // opaque reported client distribution channel, when available
	ClientUserAgent               string // trimmed request user agent for the playback session
	// DeviceID and DevicePlatform are the device the client declared when the
	// session started (see ClientInfo); empty when it declared none.
	DeviceID       string
	DevicePlatform string
	// Origin is what the client said the play came from when the session
	// started: "tv", or empty for the library. A label only.
	Origin           string
	IsJellyfinCompat bool // immutable origin identity for Jellyfin compatibility sessions
	// RequireMediaAuthorization distinguishes v3 transports whose session ID is
	// only a route identifier from legacy HLS transports where that UUID also
	// acts as the bearer capability. Secure transports carry no reconstruction
	// token; a session rebuilt from the API's server-side recovery card gets the
	// flag back from that card (RecipeCard.RequireMediaAuthorization).
	RequireMediaAuthorization bool

	TranscodeNodeURL     string // URL of assigned transcode node (empty = local/integrated)
	TranscodeTransportID string // remote node process identity; empty means session ID
	// TransportGeneration identifies the HLS transport the session's current
	// plan published (see TransportQueryParam). A replan that starts a new
	// transport replaces it; a seek restart or an executor move keeps it, since
	// the client's playlist stays valid across both. Empty for sessions that
	// predate it and for non-HLS deliveries.
	TransportGeneration string
	PlanID              string // committed v3 plan ID that produced this live route snapshot
	AudioTrackIndex     int

	// RoutingNetworkProvider is the validated access path selected when preparing
	// playback: nil means unknown, an empty value means the default network.
	// RoutingWorkload and the execution/egress fields describe the committed
	// node-routing assignment independently from the transcode process route.
	// Node URLs are internal identities used by the session sync layer to join
	// stable stream-node IDs; they are never returned as client media origins.
	RoutingNetworkProvider  *string
	RoutingWorkload         string
	RoutingExecution        string
	RoutingExecutionNodeID  int
	RoutingExecutionNodeURL string
	RoutingEgress           string
	RoutingEgressNodeID     int
	RoutingEgressNodeURL    string
	// ReportingNode is the API node identity recovered from playback_sessions_sync
	// when another replica finalizes a session it does not hold in memory.
	ReportingNode string

	// MediaTransport and PathGeneration attribute the session's connection
	// readings: the transport its plan's media uses (regular or direct, empty on
	// a session that predates the field) and, for direct, the generation of the
	// API host's path to the device when the plan was made.
	MediaTransport string
	PathGeneration uint64

	StreamBitrateKbps      int          // currently delivered bitrate, when known
	TargetResolution       string       // requested output resolution for transcodes
	TargetVideoCodec       string       // requested output video codec for transcodes
	OutputContainer        string       // selected muxer/segment container; empty when unreported
	OutputProtocol         string       // hls or http, independent of the container
	TargetAudioCodec       string       // requested output audio codec when audio is transcoded
	SourceAudioChannels    int          // selected source track channels; zero means unknown/legacy
	TargetAudioChannels    int          // requested encoded audio channel count
	TargetAudioBitrateKbps int          // requested encoded audio bitrate cap
	TargetBitrateKbps      int          // requested output bitrate cap for transcodes
	TranscodeHWAccel       string       // effective hardware acceleration mode for transcodes
	ToneMapMode            tonemap.Mode // effective HDR-to-SDR executor for transcodes
	// AdaptationReasons says why the route changes the file (see
	// AdaptationReasons); empty for direct play or an unplanned session.
	AdaptationReasons []string
	// Subtitle is the subtitle the current plan delivers, for the admin
	// views; nil when it shows none or the session has no plan.
	Subtitle *SessionSubtitle

	// Byte-affecting transcode recipe fields the offloaded restart path needs to
	// rebuild the exact same stream after an audio switch. Local transcodes read
	// these from the live ts.Opts(); offloaded transcodes own no local runtime, so
	// the session is the only place to recover them (see the track_change replan
	// operation in internal/api/handlers/playback_v3.go).
	SubtitleTrackIndex int // -1 = no subtitles
	SubtitleBurnIn     bool
	SegmentDuration    int // HLS segment length in seconds (cadence)

	Position float64
	// PositionAt is when Position was last observed or the pause state last
	// changed. While playing, the player is near Position plus the time since
	// PositionAt; admin views extrapolate from it between reports.
	PositionAt time.Time
	IsPaused   bool
	// Watch measures how much of the session was actually watched; Position
	// is only where the player is now. See WatchTime.
	Watch WatchTime
	// TimelineDuration is the length in seconds of the timeline Position is
	// measured on when that is more than the session's file, such as a whole
	// Audiobookshelf book of several files. Zero means the file's own
	// duration.
	TimelineDuration float64
	// ReportedListening is the highest running listening total the client
	// has reported for the play (see UpdateProgressReported).
	ReportedListening float64
	// PreparingParty occupies a stream slot but has yet to start playback.
	PreparingParty bool
	// StopReported marks a session a client reported stopped without an ID
	// that could end it (#1454). It only hides the session from the live
	// admin view: pause state and idle grace are untouched, so a stale stop
	// can't shorten the lifetime of a play that is really paused. The next
	// progress report clears it.
	StopReported               bool
	HasWebSocket               bool
	HasRealtimeConnection      bool
	DisableProgressPersistence bool
	StartedAt                  time.Time
	UpdatedAt                  time.Time
	LastActivityAt             time.Time
	LastPlaybackAt             time.Time // when the play last made progress; see TouchPlayback and TouchPosition
	PlanCommittedAt            time.Time // when the current plan reached the client; see StartupSessionGrace
	sharedStartupUntil         time.Time
	reconstructionClaim        *SharedClaim
	activeTransportCount       int
	replacement                *replacementReservation
	streamRevision             uint64
	// progressRevision counts the streamRevision steps that only moved the
	// play head or its pause state. See executionRevisionLocked.
	progressRevision uint64
	// confirmedPauseSequence fences progress already accepted when a realtime
	// pause state was confirmed; replaying it must not undo that confirmation.
	confirmedPauseSequence int64
	// positionSequence is the latest accepted progress sequence the live
	// position reflects or supersedes (a sample, or a seek planned after it).
	positionSequence int64
	// ControlOnly marks a copy restored for a control request on a server that
	// does not play the session; see control_copy.go.
	ControlOnly bool
	// adoptedControl is the control-only copy this session replaced. A
	// reconstruction that fails gives it back.
	adoptedControl *Session
	// remoteTransport marks a session whose media bytes are served by another
	// node, so this server never sees the transport request that would
	// otherwise keep it alive. See SetRemoteTransport.
	remoteTransport bool
	// recentSegments is the media TouchPlayback counted last.
	recentSegments httpstream.RecentSegments
	// position is what TouchPosition judges the next report against.
	position positionProgress
	// progress is what this server saves to the shared store (saveProgress).
	progress savedProgress
	// ExpiredStalled is set only on the copy the reaper hands to the expire
	// hooks, for a play that ends for lack of progress. That is already
	// decided: the copy's contact, which is fresh, says nothing about it.
	ExpiredStalled bool
}

// SessionStreamState stores the mutable stream-specific details that can
// change after a session is created (audio track, client IP, transcode target,
// and reported bitrate).
type SessionStreamState struct {
	PlayMethod                    PlayMethod
	BasePlayMethod                PlayMethod
	AudioTrackIndex               int
	TranscodeAudio                bool
	RemuxDVMode                   RemuxDVMode
	RemuxResumeLeadingPictureDrop bool
	ClientIP                      string
	ClientName                    string
	ClientVersion                 string
	ClientUserAgent               string
	StreamBitrateKbps             int
	TargetResolution              string
	TargetVideoCodec              string
	OutputContainer               string
	OutputProtocol                string
	TargetAudioCodec              string
	SourceAudioChannels           int
	TargetAudioChannels           int
	TargetAudioBitrateKbps        int
	TargetBitrateKbps             int
	TranscodeHWAccel              string
	ToneMapMode                   tonemap.Mode
	AdaptationReasons             []string
	Subtitle                      *SessionSubtitle
	TranscodeNodeURL              string
	TranscodeTransportID          string
	PlanID                        string
	TransportGeneration           string
	TranscodeRouteSet             bool
	RoutingNetworkProvider        *string
	RoutingWorkload               string
	RoutingExecution              string
	RoutingExecutionNodeID        int
	RoutingExecutionNodeURL       string
	RoutingEgress                 string
	RoutingEgressNodeID           int
	RoutingEgressNodeURL          string
	MediaTransport                string
	PathGeneration                uint64
	RequireMediaAuthorization     bool
	MediaAuthorizationSet         bool

	// Byte-affecting transcode recipe fields preserved so an offloaded restart
	// (e.g. audio switch) can rebuild the exact same stream. SubtitleTrackIndex
	// defaults to 0 on a zero-value state; callers that manage subtitles must set
	// it explicitly (-1 for none) — burn-in is additionally gated by
	// SubtitleBurnIn so a zero index never burns track 0 by accident.
	SubtitleTrackIndex int
	SubtitleBurnIn     bool
	SegmentDuration    int
}

// TranscodeRoute identifies the process serving a playback session. An empty
// NodeURL means the integrated server owns the process; an empty TransportID
// means a remote process uses the public playback session ID.
type TranscodeRoute struct {
	NodeURL     string
	TransportID string
}

// NodeRoutingAssignment is the committed placement of one playback workload.
// The string vocabulary belongs to the routing package; playback stores it as
// opaque session state to avoid coupling session lifetime management to route
// selection.
type NodeRoutingAssignment struct {
	NetworkProvider  *string
	Workload         string
	Execution        string
	ExecutionNodeID  int
	ExecutionNodeURL string
	Egress           string
	EgressNodeID     int
	EgressNodeURL    string
}

// SessionReplacement is the complete mutable session state associated with a
// protocol-v3 replacement plan. Position is optional because ordinary failure
// recovery must preserve the player's latest progress while seek recovery
// intentionally moves the authoritative timeline.
type SessionReplacement struct {
	EffectiveMediaFileID int
	StreamState          SessionStreamState
	PositionSeconds      *float64
	// PositionSequence is the latest accepted progress sequence when the
	// replacement was planned; PositionSeconds supersedes samples up to it.
	// A sample another replica accepts after that read but before the
	// replacement applies still counts as newer, so a realtime confirmation
	// may show its pre-seek position until the player's next report.
	PositionSequence int64
	IsPaused         bool
	PreservePaused   bool
}

// SessionReplacementRollback is an opaque compare-and-swap token returned by
// ApplyReplacement. It can restore the previous session state only while no
// newer stream or progress mutation has superseded the replacement.
type SessionReplacementRollback struct {
	sessionID                    string
	appliedRevision              uint64
	previousEffectiveMediaFileID int
	previousStreamState          SessionStreamState
	previousPosition             float64
	previousPositionAt           time.Time
	previousPaused               bool
	previousPositionSequence     int64
	previousWatch                WatchTime
	restoreProgress              bool
	replacement                  *replacementReservation
	previousPlanCommittedAt      time.Time
}

// ErrSessionReplacementSuperseded means a replacement rollback would overwrite
// a newer session mutation. Callers should terminate the session rather than
// expose state that disagrees with the durable playback plan.
var ErrSessionReplacementSuperseded = errors.New("session replacement was superseded")

type clientInfoContextKey struct{}

// ClientInfo carries best-effort client metadata from request handling into
// the playback session manager.
type ClientInfo struct {
	Name    string
	Version string
	// Build is the client's opaque per-platform build identifier (Android
	// versionCode, Apple CFBundleVersion, …). The server never parses or
	// compares it; it exists so an admin can name the exact build.
	Build string
	// Channel is the client's opaque distribution channel ("release", "beta",
	// "sideload", "dev", …). Stored verbatim — deliberately not validated
	// against an enum so a new channel needs no server change.
	Channel   string
	UserAgent string
	// DeviceID and DevicePlatform name the device: the profile device
	// registry's identity (X-Silo-Device-Id and X-Silo-Device-Platform) on the
	// native API, the MediaBrowser DeviceId on a Jellyfin play. The platform
	// is only ever what the client declared; it is never derived from the
	// user agent.
	DeviceID       string
	DevicePlatform string
	// Origin is what the client declared the play came from on a native
	// start: "tv", or empty for the library (PlayOriginV3).
	Origin   string
	IsCompat bool
}

// Normalized returns the identity with every field trimmed and clamped to the
// bound published for it (docs/settings-api.md, and maxLength in the v3 request
// schemas). This is the single definition of those bounds, and callers apply it
// at the request boundary: a session stamps normalized values, but the decision
// logs and playback_route_events are written straight from the resolved
// identity, so clamping only at session creation would let a client's oversized
// header through to both.
func (c ClientInfo) Normalized() ClientInfo {
	c.Name = clientmetadata.NormalizeName(c.Name)
	c.Version = normalizeClientMetadataValue(c.Version, clientmetadata.Version)
	c.Build = normalizeClientMetadataValue(c.Build, clientmetadata.Build)
	c.Channel = normalizeClientMetadataValue(c.Channel, clientmetadata.Channel)
	c.UserAgent = normalizeClientMetadataValue(c.UserAgent, clientmetadata.UserAgent)
	c.DeviceID = normalizeClientMetadataValue(c.DeviceID, 128)
	c.DevicePlatform = normalizeClientMetadataValue(c.DevicePlatform, 40)
	c.Origin = storedPlayOrigin(c.Origin)
	return c
}

// LogAttrs renders the app identity as slog key/value pairs, skipping the
// fields the client did not report. This is the single definition of those log
// keys — every playback decision and the session-expiry line share it, so a
// rename cannot leave one surface keyed differently from another. Skipping
// empty values matters as much: browsers and Jellyfin-ecosystem clients report
// none of them, and opslog persists the attrs it is handed, so emitting four
// empty keys per decision would grow /admin/logs for no diagnostic value.
func (c ClientInfo) LogAttrs() []any {
	attrs := make([]any, 0, 8)
	for _, pair := range [...]struct{ key, value string }{
		{"client_name", c.Name},
		{"client_version", c.Version},
		{"client_build", c.Build},
		{"client_channel", c.Channel},
	} {
		if pair.value != "" {
			attrs = append(attrs, pair.key, pair.value)
		}
	}
	return attrs
}

// storedPlayOrigin is an origin as a session, a recovery card and a row keep
// it: "tv", or empty for the library.
func storedPlayOrigin(origin string) string {
	if NormalizePlayOrigin(origin) == PlayOriginTVV3 {
		return string(PlayOriginTVV3)
	}
	return ""
}

// ClientInfo returns the app identity stamped on the session when it was
// created. Surfaces that only hold a session — expiry logging, route events
// posted out of band — recover the reporting client through this instead of
// re-reading request headers that may no longer be present.
func (s *Session) ClientInfo() ClientInfo {
	if s == nil {
		return ClientInfo{}
	}
	return ClientInfo{
		Name:           s.ClientName,
		Version:        s.ClientVersion,
		Build:          s.ClientBuild,
		Channel:        s.ClientChannel,
		UserAgent:      s.ClientUserAgent,
		DeviceID:       s.DeviceID,
		DevicePlatform: s.DevicePlatform,
		Origin:         s.Origin,
		IsCompat:       s.IsJellyfinCompat,
	}
}

// WithClientInfo stores playback client metadata on a context.
func WithClientInfo(ctx context.Context, info ClientInfo) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, clientInfoContextKey{}, info)
}

// ClientInfoFromContext returns playback client metadata stored on a context.
func ClientInfoFromContext(ctx context.Context) ClientInfo {
	if ctx == nil {
		return ClientInfo{}
	}
	info, _ := ctx.Value(clientInfoContextKey{}).(ClientInfo)
	return info
}

// SessionManager tracks active playback sessions and enforces stream limits.
type SessionManager struct {
	sessions             map[string]*Session
	mu                   sync.RWMutex
	maxStreams           int
	maxTranscodes        int
	limitProvider        SessionLimitProvider
	admissionDecider     AdmissionDecider
	sharedAdmission      SharedAdmission
	sharedRelease        func(context.Context, *Session)
	activeGrace          time.Duration
	pausedGrace          time.Duration
	expireHooks          []func(*Session)
	finishHooks          []func(context.Context, *Session)
	lifecycleHooks       []LifecycleHooks
	compatActivityReader SessionActivityReader
	compatExpiryClaimer  SessionExpiryClaimer
	compatAdminEnd       CompatAdminEnd
	// deliveryActivityReader reports media that another node served for a
	// remote-transport session. See SetDeliveryActivityReader.
	deliveryActivityReader DeliveryActivityReader
	// sharedProgress decides with every server's progress whether a stalled
	// play ends. See SetSharedProgress.
	sharedProgress       SharedProgressStore
	sharedProgressStopID func(sessionID string) string
	// controls is the control-only copies, by session ID (control_copy.go). An
	// ID is never in both maps.
	controls map[string]*Session
	// controlConnected holds the sessions whose player has an open control
	// connection here, whether or not a session is held for it now.
	controlConnected map[string]bool
	// unheld is the progress seen for sessions with no copy here, by session ID.
	unheld map[string]*unheldProgress
	// transportStops holds the stop channels of media transports this replica
	// is currently serving, keyed by session ID. See WatchTransportStop.
	transportStops map[string]map[chan struct{}]struct{}
	// otherStreams counts an account's streams that are not playback
	// sessions (live TV channels). See SetOtherStreams.
	otherStreams   OtherStreams
	acquireAccount AccountAcquirer
}

// OtherStreams counts an account's streams of another kind, and how many of
// them are charged a transcode, so that one stream limit counts them all.
// It is called with the manager's lock held and must not block.
type OtherStreams func(ctx context.Context, userID int) (streams, transcodes int, err error)

// SetOtherStreams makes admission count an account's other streams with its
// playback sessions: live TV channels
// (docs/architecture/tv-live-contract.md, "Admission and channel switches").
// Nil counts none. A count that fails counts none.
func (m *SessionManager) SetOtherStreams(count OtherStreams) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.otherStreams = count
}

// otherStreamsLocked is the account's other streams. Caller holds the lock.
func (m *SessionManager) otherStreamsLocked(userID int) (streams, transcodes int) {
	if m.otherStreams == nil {
		return 0, 0
	}
	streams, transcodes, err := m.otherStreams(context.Background(), userID)
	if err != nil {
		return 0, 0
	}
	return streams, transcodes
}

// OtherStreams counts the account's streams that are not playback sessions,
// for a caller that quotes the account's room before a start. Like admission,
// it takes a count that fails for none.
func (m *SessionManager) OtherStreams(ctx context.Context, userID int) int {
	m.mu.RLock()
	count := m.otherStreams
	m.mu.RUnlock()
	if count == nil {
		return 0
	}
	streams, _, err := count(ctx, userID)
	if err != nil {
		return 0
	}
	return streams
}

// AccountAcquirer locks admission for an account and returns the number
// of active streams and transcodes on the other replicas. The manager
// releases the account once its local decision is visible to those peers.
type AccountAcquirer func(ctx context.Context, userID int, excludeSessionID string) (streams, transcodes int, release func(), err error)

// SetAcquireAccount installs the coordinator shared with live TV admission.
func (m *SessionManager) SetAcquireAccount(acquire AccountAcquirer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.acquireAccount = acquire
}

type remoteCounts struct {
	streams, transcodes int
}

// lockAdmission counts what the account plays on the other replicas. When
// they cannot be counted it admits on this server's own count: a replica
// that is gone must not stop playback on the ones left.
//
// A peer can ask for our counts while we are waiting for its account
// lock. Never hold the manager mutex while acquiring or releasing it.
func (m *SessionManager) lockAdmission(ctx context.Context, userID int, excludeSessionID string, limits SessionLimits) (remoteCounts, func()) {
	m.mu.RLock()
	acquire := m.acquireAccount
	m.mu.RUnlock()
	if acquire == nil || (limits.MaxStreams <= 0 && limits.MaxTranscodes <= 0) {
		return remoteCounts{}, func() {}
	}
	streams, transcodes, release, err := acquire(ctx, userID, excludeSessionID)
	if err != nil {
		slog.WarnContext(ctx, "the other servers' streams could not be counted; playback is admitted on this server's count alone", "component", "playback",
			"user_id", userID, "error", err)
		return remoteCounts{}, func() {}
	}
	return remoteCounts{streams, transcodes}, release
}

// PlaybackCounts counts an account's playback sessions alone, as admission
// counts them, without its other streams: what live TV admission adds its
// own sessions to.
func (m *SessionManager) PlaybackCounts(userID int) (streams, transcodes int) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.playbackCountsLocked(userID, "", nil)
}

// Reservation describes the slots one library session holds. A paused
// stream may give back its stream slot while still holding a transcode.
type Reservation struct {
	Stream    bool
	Transcode bool
}

// PlaybackReservations lets peers count a session reconstructed on more
// than one replica once. Only the account's active library slots are sent.
func (m *SessionManager) PlaybackReservations(userID int, excludeSessionID string) map[string]Reservation {
	m.mu.RLock()
	defer m.mu.RUnlock()
	slots := make(map[string]Reservation)
	m.playbackCountsLocked(userID, excludeSessionID, slots)
	return slots
}

// SessionLimits stores per-user admission limits. Zero values mean unlimited,
// but for the live stream counts: a negative conditional one does, and the
// reserved one always has a limit.
type SessionLimits struct {
	MaxStreams               int
	ReservedLiveStreams      int
	ConditionalLiveStreams   int
	LiveStreamPriority       int
	MaxTranscodes            int
	TranscodingDisabled      bool
	AudioTranscodingDisabled bool
}

// LiveStreams is how many live streams the account may have, and false when it
// may have any number.
func (l SessionLimits) LiveStreams() (int, bool) {
	if l.ConditionalLiveStreams < 0 {
		return 0, false
	}
	return l.ReservedLiveStreams + l.ConditionalLiveStreams, true
}

// SessionLimitProvider returns the current admission limits for a user.
type SessionLimitProvider func(ctx context.Context, userID int) (SessionLimits, error)

// AdmissionRequest is the fact set passed to an optional policy admission
// decider. Counts are computed by SessionManager from live in-memory sessions.
type AdmissionRequest struct {
	UserID                  int
	Limits                  SessionLimits
	CurrentActiveStreams    int
	CurrentActiveTranscodes int
	RequestedMethod         PlayMethod
	RequiresVideoTranscode  bool
	RequiresAudioTranscode  bool
}

// AdmissionDecision is the result of an optional policy admission decision.
// Reason is free text for logs; ReasonCode is the typed contract mapped to
// sentinel errors (values mirror the vendor policy reason_code output).
type AdmissionDecision struct {
	Allowed    bool
	Reason     string
	ReasonCode string
}

// Admission reason codes recognized by admissionDenyError. They mirror the
// policy package's ReasonCode* constants; playback cannot import policy
// (policy's adapters import playback), so the shared values are pinned by
// tests on both sides.
const (
	AdmissionReasonMaxStreamsExceeded       = "max_streams_exceeded"
	AdmissionReasonMaxTranscodesExceeded    = "max_transcodes_exceeded"
	AdmissionReasonTranscodingDisabled      = "transcoding_disabled"
	AdmissionReasonAudioTranscodingDisabled = "audio_transcoding_disabled"
)

// AdmissionDecider can replace SessionManager's inline limit comparison while
// keeping session counting in Go.
type AdmissionDecider func(ctx context.Context, req AdmissionRequest) (AdmissionDecision, error)

const (
	// DefaultActiveSessionGrace is how long an unpaused session may go without
	// observed playback activity before it stops counting toward limits.
	DefaultActiveSessionGrace = 45 * time.Second

	// StartupSessionGrace is how long after a plan is committed the liveness
	// policy keeps the session, however long it has been idle. A client that
	// cannot start the plan sends no progress (its player has no position
	// yet) and asks for the next fallback only when its startup timeout runs
	// out, so this must outlast every client's startup timeout plus a replan
	// round trip (issue #3202). docs/architecture/playback-protocol-v3.md
	// §2.5 publishes it to clients.
	StartupSessionGrace = 90 * time.Second

	// PausedStreamSlotGrace is how long a paused session keeps holding one of
	// its user's stream slots without activity. Clients report progress every
	// 10 seconds while paused, but a browser throttles the timers of a hidden
	// tab to about once a minute, so this outlasts that. A paused session quiet
	// for longer has lost its player (a closed tab, a killed app): it frees the
	// stream slot, while cleanup still keeps it for DefaultPausedSessionGrace so
	// a returning client can resume (#243). Its transcode slot stays held until
	// then, because its encoder does.
	PausedStreamSlotGrace = 2 * time.Minute

	// noPausedSlotCap keeps a paused session in a count for its whole paused
	// grace. The transcode count uses it: a quiet paused session keeps its
	// encoder until cleanup, so it keeps that slot too.
	noPausedSlotCap time.Duration = 0

	// remoteTransportIdleGrace is the floor on the idle windows for a session
	// whose media is served by another node. See remoteTransportGrace: it must
	// outlast a heartbeat gap on an otherwise healthy proxy stream, while still
	// reaping a session whose client vanished without stopping.
	remoteTransportIdleGrace = 5 * time.Minute

	// DefaultPausedSessionGrace is the longer grace period for paused
	// sessions. It must comfortably cover an intentional pause (dinner
	// break, phone call): reaping a paused session kills its transcode
	// and there is currently no revival path, so a too-short grace makes
	// pressing Play after a long pause freeze the client (issue #243).
	// Keep in sync with pausedSessionGrace in internal/worker/cleanup.go.
	DefaultPausedSessionGrace = 30 * time.Minute

	// NoProgressSlotGrace is how long a session may go without playback
	// progress (LastPlaybackAt) before it stops holding one of its user's
	// stream slots, paused or not and native or Jellyfin alike (#666, #5497).
	// Progress is media reaching its client or, for a play sent as one
	// response, its position moving forward (TouchPosition). The session is
	// not ended: it stays resumable, and counts again once it progresses.
	NoProgressSlotGrace = 5 * time.Minute

	// NoProgressSessionGrace is how long a session may go without playback
	// progress before it ends, under the same terms, except a native session
	// whose last report was a pause: the paused timeout decides that one
	// (pausedLeftToTimeout). Progress on every server counts: see
	// SharedProgressStore and SessionExpiryCandidate.
	NoProgressSessionGrace = 30 * time.Minute
)

// NewSessionManager creates a SessionManager with the given concurrency limits.
// maxStreams limits total active streams per user.
// maxTranscodes limits concurrent transcode streams per user.
func NewSessionManager(maxStreams, maxTranscodes int) *SessionManager {
	return &SessionManager{
		sessions:      make(map[string]*Session),
		maxStreams:    maxStreams,
		maxTranscodes: maxTranscodes,
		activeGrace:   DefaultActiveSessionGrace,
		pausedGrace:   DefaultPausedSessionGrace,
	}
}

// SetLimitProvider overrides the manager defaults with dynamic per-user
// limits. The constructor limits remain the fallback when no provider is set.
func (m *SessionManager) SetLimitProvider(provider SessionLimitProvider) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.limitProvider = provider
}

// SetAdmissionDecider installs an optional policy admission hook. A nil decider
// keeps the legacy inline comparison.
func (m *SessionManager) SetAdmissionDecider(decider AdmissionDecider) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.admissionDecider = decider
}

// SetLivenessGracePeriods overrides the grace periods used by admission
// control and stale-session cleanup.
func (m *SessionManager) SetLivenessGracePeriods(active, paused time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if active > 0 {
		m.activeGrace = active
	}
	if paused > 0 {
		m.pausedGrace = paused
	}
}

// AddExpirationHook registers a callback that runs after a session is removed
// by stale cleanup, without replacing the cleanup owned by another playback
// frontend sharing this session manager. Hooks run outside the manager lock.
func (m *SessionManager) AddExpirationHook(fn func(*Session)) {
	if fn == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireHooks = append(m.expireHooks, fn)
}

// AddFinishHook registers a callback that runs after FinishSession removes a
// session. The hook executes outside the manager lock.
func (m *SessionManager) AddFinishHook(fn func(context.Context, *Session)) {
	if fn == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finishHooks = append(m.finishHooks, fn)
}

func normalizeClientMetadataValue(value string, maxLen int) string {
	return clientmetadata.Normalize(value, maxLen)
}

// StartSession creates a new playback session using the same file as both the
// requested and effective source.
func (m *SessionManager) StartSession(userID int, profileID string, fileID int, method PlayMethod, transcodeAudio bool) (*Session, error) {
	return m.StartSessionWithContext(context.Background(), userID, profileID, fileID, method, transcodeAudio)
}

// StartSessionWithContext creates a new playback session using the same file
// as both the requested and effective source.
func (m *SessionManager) StartSessionWithContext(
	ctx context.Context,
	userID int,
	profileID string,
	fileID int,
	method PlayMethod,
	transcodeAudio bool,
) (*Session, error) {
	return m.StartSessionWithFilesContext(ctx, userID, profileID, fileID, fileID, method, transcodeAudio)
}

// StartSessionWithFiles creates a new playback session after checking
// concurrency limits. requestedFileID is the user's requested version while
// effectiveFileID is the file currently backing playback.
// Returns ErrTooManyStreams if the user has reached the max active stream count.
// Returns ErrTooManyTranscodes if the user has reached the max transcode count
// and the requested method is transcode.
// Returns ErrTranscodingDisabled when the user may not start a video or audio transcode.
func (m *SessionManager) StartSessionWithFiles(
	userID int,
	profileID string,
	effectiveFileID int,
	requestedFileID int,
	method PlayMethod,
	transcodeAudio bool,
) (*Session, error) {
	return m.StartSessionWithFilesContext(context.Background(), userID, profileID, effectiveFileID, requestedFileID, method, transcodeAudio)
}

// StartSessionWithFilesContext creates a new playback session after checking
// concurrency limits with request-scoped limit lookup.
func (m *SessionManager) StartSessionWithFilesContext(
	ctx context.Context,
	userID int,
	profileID string,
	effectiveFileID int,
	requestedFileID int,
	method PlayMethod,
	transcodeAudio bool,
) (*Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	limits, err := m.limitsForUser(ctx, userID)
	if err != nil {
		return nil, err
	}

	// A start that takes over from a session must not count it on the other
	// replicas either (WithReplacedSession).
	remote, release := m.lockAdmission(ctx, userID, ReplacedSession(ctx), limits)
	defer release()
	session, err := m.startLocal(ctx, userID, profileID, effectiveFileID, requestedFileID, method, transcodeAudio, limits, remote)
	if err != nil {
		return nil, err
	}
	if err := m.admitShared(ctx, session, nil, limits); err != nil {
		return nil, err
	}
	return session, nil
}

func (m *SessionManager) startLocal(ctx context.Context, userID int, profileID string, effectiveFileID, requestedFileID int, method PlayMethod, transcodeAudio bool, limits SessionLimits, remote remoteCounts) (*Session, error) {
	for {
		m.mu.Lock()
		decider := m.admissionDecider
		if decider == nil {
			if err := m.inlineAdmissionErrorLocked(userID, method, transcodeAudio, limits, remote); err != nil {
				m.mu.Unlock()
				return nil, err
			}
			s := newSession(ctx, userID, profileID, effectiveFileID, requestedFileID, method, transcodeAudio)
			m.sessions[s.ID] = s
			m.mu.Unlock()
			return s, nil
		}
		activeStreams, activeTranscodes := m.localCountsLocked(userID, "")
		m.mu.Unlock()

		if err := askDecider(ctx, decider, userID, limits, activeStreams+remote.streams, activeTranscodes+remote.transcodes, method, transcodeAudio); err != nil {
			return nil, err
		}

		m.mu.Lock()
		streams, transcodes := m.localCountsLocked(userID, "")
		if activeStreams != streams || activeTranscodes != transcodes {
			m.mu.Unlock()
			continue
		}
		s := newSession(ctx, userID, profileID, effectiveFileID, requestedFileID, method, transcodeAudio)
		m.sessions[s.ID] = s
		m.mu.Unlock()
		return s, nil
	}
}

// CheckAdmissionPolicy asks the policy admission hook about a start that is
// not a playback session (a live TV channel), as a playback session's start
// asks it. The caller counts the account's streams and transcodes, and
// compares them with its limits. Without a hook every start is allowed.
func (m *SessionManager) CheckAdmissionPolicy(ctx context.Context, userID int, limits SessionLimits, streams, transcodes int, method PlayMethod) error {
	m.mu.RLock()
	decider := m.admissionDecider
	m.mu.RUnlock()
	if decider == nil {
		return nil
	}
	return askDecider(ctx, decider, userID, limits, streams, transcodes, method, false)
}

// askDecider is what the policy admission hook answers about a start: nil, or
// the error that refuses it. A hook that fails refuses it too.
func askDecider(ctx context.Context, decider AdmissionDecider, userID int, limits SessionLimits, streams, transcodes int, method PlayMethod, transcodeAudio bool) error {
	decision, err := decider(ctx, AdmissionRequest{
		UserID:                  userID,
		Limits:                  limits,
		CurrentActiveStreams:    streams,
		CurrentActiveTranscodes: transcodes,
		RequestedMethod:         method,
		RequiresVideoTranscode:  method == PlayTranscode,
		RequiresAudioTranscode:  transcodeAudio,
	})
	if err != nil {
		// Fail closed, but make an engine outage distinguishable from a
		// genuine concurrency-limit denial in the logs.
		slog.WarnContext(ctx, "playback admission decider error; denying session", "component", "playback",
			"user_id", userID, "method", method, "error", err)
		return admissionDenyError("")
	}
	if !decision.Allowed {
		return admissionDenyError(decision.ReasonCode)
	}
	return nil
}

func (m *SessionManager) inlineAdmissionErrorLocked(userID int, method PlayMethod, transcodeAudio bool, limits SessionLimits, remote remoteCounts) error {
	if err := transcodingDisabledError(method == PlayTranscode, transcodeAudio, limits); err != nil {
		return err
	}

	if limits.MaxStreams <= 0 && (method != PlayTranscode || limits.MaxTranscodes <= 0) {
		return nil
	}
	streams, transcodes := m.localCountsLocked(userID, "")
	if limits.MaxStreams > 0 && streams+remote.streams >= limits.MaxStreams {
		return ErrTooManyStreams
	}

	if method == PlayTranscode && limits.MaxTranscodes > 0 && transcodes+remote.transcodes >= limits.MaxTranscodes {
		return ErrTooManyTranscodes
	}
	return nil
}

func newSession(
	ctx context.Context,
	userID int,
	profileID string,
	effectiveFileID int,
	requestedFileID int,
	method PlayMethod,
	transcodeAudio bool,
) *Session {
	now := time.Now()
	// Normalize here as well as at the request boundary: identities also reach
	// the manager from the Jellyfin and Audiobookshelf compat surfaces, which
	// build a ClientInfo from their own header vocabularies.
	clientInfo := ClientInfoFromContext(ctx).Normalized()
	preparing, _ := ctx.Value(partyPreparationKey{}).(bool)
	return &Session{
		PreparingParty:         preparing,
		ID:                     uuid.New().String(),
		UserID:                 userID,
		ProfileID:              profileID,
		MediaFileID:            effectiveFileID,
		RequestedMediaFileID:   requestedFileID,
		PlayMethod:             method,
		BasePlayMethod:         method,
		TranscodeAudio:         transcodeAudio,
		ClientIP:               clientip.FromContext(ctx),
		StreamLocation:         string(streamlocation.FromContext(ctx)),
		RoutingNetworkProvider: new(netaccess.PathFromContext(ctx).Provider),
		Position:               0,
		IsPaused:               preparing,
		ClientName:             clientInfo.Name,
		ClientVersion:          clientInfo.Version,
		ClientBuild:            clientInfo.Build,
		ClientChannel:          clientInfo.Channel,
		ClientUserAgent:        clientInfo.UserAgent,
		DeviceID:               clientInfo.DeviceID,
		DevicePlatform:         clientInfo.DevicePlatform,
		Origin:                 clientInfo.Origin,
		IsJellyfinCompat:       clientInfo.IsCompat,
		StartedAt:              now,
		UpdatedAt:              now,
		PositionAt:             now,
		LastActivityAt:         now,
		LastPlaybackAt:         now,
		PlanCommittedAt:        now,
	}
}

// admissionDenyError maps a typed reason code to a sentinel error. Anything
// unrecognized — custom-override denials, engine failures — is a generic
// policy denial, not a concurrency-limit error.
func admissionDenyError(reasonCode string) error {
	switch reasonCode {
	case AdmissionReasonMaxStreamsExceeded:
		return ErrTooManyStreams
	case AdmissionReasonMaxTranscodesExceeded:
		return ErrTooManyTranscodes
	case AdmissionReasonTranscodingDisabled:
		return ErrTranscodingDisabled
	case AdmissionReasonAudioTranscodingDisabled:
		return ErrAudioTranscodingDisabled
	default:
		return ErrPlaybackNotAllowed
	}
}

// RegisterReconstructed re-inserts a session under an existing ID after the
// in-memory state was lost (e.g. a server restart). Unlike StartSession* it
// does NOT mint a new UUID and does NOT run admission/limit accounting: the
// session already existed and was admitted before the restart, so counting it
// again would be wrong. If a live session with the same ID already exists
// (a concurrent reconstruct won the race), the existing one is returned and
// the caller's copy is discarded.
//
// The caller is responsible for having re-bound s.UserID to the live
// authenticated request before calling this — RegisterReconstructed performs
// no authorization itself.
func (m *SessionManager) RegisterReconstructed(s *Session) *Session {
	if s == nil || s.ID == "" {
		return s
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.sessions[s.ID]; ok {
		return existing
	}
	m.registerRebuiltLocked(s)
	return s
}

// RegisterReconstructedWithLimits is RegisterReconstructed plus the same per-user
// admission caps StartSession enforces. Token-carried reconstruct replays a
// signed recipe to rebuild a session lost to a restart; without a cap check a
// client could replay one token repeatedly (or after legitimately reaching its
// limit) and reconstruct past the per-user concurrent stream/transcode caps,
// since RegisterReconstructed skips admission accounting.
//
// Legitimately reconstructing a user's own surviving sessions still succeeds:
// the cap counts the user's *currently-live* sessions, and the one being rebuilt
// is not yet in the map, so the first MaxStreams reconstructs admit. Only the
// over-cap replay or disabled transcode is refused. If an
// identical session id is already live (a concurrent reconstruct won), it is
// returned without re-counting. Caps are looked up via the same limit provider
// as StartSession.
func (m *SessionManager) RegisterReconstructedWithLimits(ctx context.Context, s *Session) (*Session, error) {
	if s == nil || s.ID == "" {
		return s, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	limits, err := m.limitsForUser(ctx, s.UserID)
	if err != nil {
		return nil, err
	}
	remote, release := m.lockAdmission(ctx, s.UserID, s.ID, limits)
	defer release()

	// Check a missing replica copy against the same account reservations
	// as a new start. Rebuilding the same session keeps its original slot.
	m.mu.RLock()
	existing, admit := m.sessions[s.ID], m.sharedAdmission
	m.mu.RUnlock()
	if existing != nil {
		return existing, nil
	}
	var claim SharedClaim
	if admit != nil {
		if err := transcodingDisabledError(s.PlayMethod == PlayTranscode, s.TranscodeAudio, limits); err != nil {
			return nil, err
		}
		claim, err = admit(ctx, *s, limits, true)
		if errors.Is(err, ErrTooManyStreams) || errors.Is(err, ErrTooManyTranscodes) {
			return nil, err
		}
		if err != nil {
			// What other servers play is unknown. The account's limits are
			// not, so keep them for the players on this one.
			slog.WarnContext(ctx, "playback session reconstruct checked against this server's sessions only", "component", "playback",
				"session", s.ID, "playback_session_id", s.ID, "error", err)
		}
	}

	m.mu.Lock()
	if existing := m.sessions[s.ID]; existing != nil {
		m.mu.Unlock()
		return existing, nil
	}
	// A start on this replica can take the local slot while we wait for
	// the account lock. Return any provisional claim outside the mutex.
	if err := m.inlineAdmissionErrorLocked(s.UserID, s.PlayMethod, s.TranscodeAudio, limits, remote); err != nil {
		m.mu.Unlock()
		if claim.Release != nil {
			claim.Release()
		}
		return nil, err
	}
	if admit != nil {
		s.reconstructionClaim = &claim
	}
	m.registerRebuiltLocked(s)
	m.mu.Unlock()
	return s, nil
}

func (m *SessionManager) registerRebuiltLocked(s *Session) {
	now := time.Now()
	if s.StartedAt.IsZero() {
		s.StartedAt = now
	}
	s.UpdatedAt = now
	if s.PositionAt.IsZero() {
		s.PositionAt = now
	}
	s.LastActivityAt = now
	// A rebuilt copy may carry the play's shared progress (SharedProgressAt).
	if s.LastPlaybackAt.IsZero() || s.LastPlaybackAt.After(now) {
		s.LastPlaybackAt = now
	}
	// A retry can arrive after this server dropped its idle copy while
	// another server kept the attempt alive.
	if u := m.unheld[s.ID]; u != nil {
		s.recentSegments = u.segments
	}
	s.PlanCommittedAt = now
	m.adoptControlOnlyLocked(s)
	m.sessions[s.ID] = s
}

// RollbackReconstructedToneMap removes a failed tone-map reconstruction only
// while expected is still the exact session registered by that attempt. A
// concurrently started or reconstructed successor under the same ID is left
// untouched.
func (m *SessionManager) RollbackReconstructedToneMap(expected *Session) bool {
	if expected == nil || expected.ID == "" {
		return false
	}
	m.mu.Lock()
	if m.sessions[expected.ID] != expected {
		m.mu.Unlock()
		return false
	}
	claim := expected.reconstructionClaim
	delete(m.sessions, expected.ID)
	m.returnControlOnlyLocked(expected)
	m.mu.Unlock()
	if claim != nil && claim.Release != nil {
		claim.Release()
	}
	return true
}

// executionRevisionLocked changes with the session's stream and not with its
// progress. Players go on reporting progress while a runtime is rebuilt, and a
// report must not cost the session what that rebuild chose.
func (s *Session) executionRevisionLocked() uint64 {
	return s.streamRevision - s.progressRevision
}

// CaptureReconstructedExecution records the session incarnation and execution
// revision before a runtime rebuild. The pointer is only an ownership token.
func (m *SessionManager) CaptureReconstructedExecution(sessionID string) (*Session, uint64) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	current := m.sessions[sessionID]
	if current == nil {
		return nil, 0
	}
	revision := current.executionRevisionLocked()
	return current, revision
}

// CaptureTokenExecution is CaptureReconstructedExecution for a runtime about to
// be built from the client's token, which names the original route. While a
// replan's plan or a node owns the session it returns revision zero, so that
// runtime can confirm only the original execution.
func (m *SessionManager) CaptureTokenExecution(sessionID string) (*Session, uint64) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	current := m.sessions[sessionID]
	if current == nil || current.PlanID != "" || current.TranscodeNodeURL != "" {
		return current, 0
	}
	revision := current.executionRevisionLocked()
	return current, revision
}

// ConfirmReconstructedExecution publishes the executors selected by a successful
// runtime reconstruction only while expected still owns the session ID. It
// returns the current session so callers yield to a concurrent legitimate
// successor instead of overwriting it with stale execution facts. An empty
// encoderHWAccel keeps the session's own: a stream token names no encoder, and
// RestoreReconstructedClient may have found it.
func (m *SessionManager) ConfirmReconstructedExecution(expected *Session, revision uint64, mode tonemap.Mode, encoderHWAccel string) *Session {
	if expected == nil || expected.ID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current := m.sessions[expected.ID]
	if current == expected && current.executionRevisionLocked() == revision {
		if encoderHWAccel == "" {
			encoderHWAccel = current.TranscodeHWAccel
		}
		if current.ToneMapMode != mode || current.TranscodeHWAccel != encoderHWAccel {
			current.ToneMapMode = mode
			current.TranscodeHWAccel = encoderHWAccel
			current.streamRevision++
		}
		m.touchSessionLocked(current)
	}
	return current
}

func (m *SessionManager) limitsForUser(ctx context.Context, userID int) (SessionLimits, error) {
	m.mu.RLock()
	provider := m.limitProvider
	limits := SessionLimits{
		MaxStreams:             m.maxStreams,
		MaxTranscodes:          m.maxTranscodes,
		ConditionalLiveStreams: models.UnlimitedLiveStreams,
		LiveStreamPriority:     models.DefaultLiveStreamPriority,
	}
	m.mu.RUnlock()

	if provider == nil {
		return limits, nil
	}
	limits, err := provider(ctx, userID)
	if err != nil {
		// Tag provider failures with ErrLimitProviderUnavailable so the
		// reconstruct admission path can distinguish a transient limit-lookup
		// failure (which it may fail open on) from a genuine over-cap rejection.
		return SessionLimits{}, fmt.Errorf("load session limits for user %d: %w",
			userID, errors.Join(ErrLimitProviderUnavailable, err))
	}
	return limits, nil
}

// LimitsForUser returns the account-level playback limits admission enforces
// for userID, so planning can avoid offering routes admission would refuse.
func (m *SessionManager) LimitsForUser(ctx context.Context, userID int) (SessionLimits, error) {
	return m.limitsForUser(ctx, userID)
}

// CheckTranscodingAllowed verifies account-level restrictions before an
// existing session switches to video or audio transcoding.
func (m *SessionManager) CheckTranscodingAllowed(ctx context.Context, userID int, requiresVideoTranscode bool) error {
	limits, err := m.limitsForUser(ctx, userID)
	if err != nil {
		return err
	}
	return transcodingDisabledError(requiresVideoTranscode, !requiresVideoTranscode, limits)
}

// CheckReplacementAllowed applies current user limits and admission policy to
// an in-place protocol-v3 recipe replacement. The existing session is excluded
// from the counts because the replacement inherits its stream slot; a direct
// to transcode change still has to acquire an available transcode slot.
func (m *SessionManager) CheckReplacementAllowed(ctx context.Context, sessionID string, method PlayMethod, transcodeAudio bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s, err := m.GetSession(sessionID)
	if err != nil {
		return err
	}
	userID := s.UserID
	limits, err := m.limitsForUser(ctx, userID)
	if err != nil {
		return err
	}
	if err := transcodingDisabledError(method == PlayTranscode, transcodeAudio, limits); err != nil {
		return err
	}
	remote, release := m.lockAdmission(ctx, userID, sessionID, limits)
	defer release()
	// Bounded CAS avoids spinning during persistent count churn.
	const maxAdmissionRetries = 8
	for attempt := 0; attempt < maxAdmissionRetries; attempt++ {
		m.mu.Lock()
		current, ok := m.sessions[sessionID]
		if !ok || current.UserID != userID {
			m.mu.Unlock()
			return ErrSessionNotFound
		}
		currentMethod := current.PlayMethod
		// Exclude the replaced session from both counts instead of decrementing
		// the totals: a failed session idle past the liveness grace is already
		// absent from the count, and a blind decrement would free a slot that
		// belongs to another live session.
		otherStreams, otherTranscodes := m.localCountsLocked(userID, sessionID)
		decider := m.admissionDecider
		if decider == nil {
			if limits.MaxStreams > 0 && otherStreams+remote.streams >= limits.MaxStreams {
				m.mu.Unlock()
				return ErrTooManyStreams
			}
			if limits.MaxTranscodes > 0 && method == PlayTranscode && otherTranscodes+remote.transcodes >= limits.MaxTranscodes {
				m.mu.Unlock()
				return ErrTooManyTranscodes
			}
			reservation := &replacementReservation{method: method}
			current.replacement = reservation
			m.mu.Unlock()
			return m.admitShared(ctx, current, reservation, limits)
		}
		m.mu.Unlock()
		decision, err := decider(ctx, AdmissionRequest{
			UserID: userID, Limits: limits, CurrentActiveStreams: otherStreams + remote.streams,
			CurrentActiveTranscodes: otherTranscodes + remote.transcodes, RequestedMethod: method,
			RequiresVideoTranscode: method == PlayTranscode, RequiresAudioTranscode: transcodeAudio,
		})
		if err != nil {
			// Fail closed, but make an engine outage distinguishable from a
			// genuine concurrency-limit denial in the logs.
			slog.WarnContext(ctx, "playback replacement admission decider error; denying replacement", "component", "playback",
				"user_id", userID, "session", sessionID, "method", method, "error", err)
			return ErrPlaybackNotAllowed
		}
		if !decision.Allowed {
			return admissionDenyError(decision.ReasonCode)
		}
		m.mu.Lock()
		stillCurrent, stillExists := m.sessions[sessionID]
		streams, transcodes := m.localCountsLocked(userID, sessionID)
		if stillExists && stillCurrent == current && stillCurrent.PlayMethod == currentMethod && otherStreams == streams && otherTranscodes == transcodes {
			reservation := &replacementReservation{method: method}
			stillCurrent.replacement = reservation
			m.mu.Unlock()
			return m.admitShared(ctx, stillCurrent, reservation, limits)
		}
		m.mu.Unlock()
	}
	return ErrPlaybackNotAllowed
}

// CancelReplacementReservation releases a protocol-v3 capacity reservation
// after a replacement fails before UpdateStreamState commits its new method.
func (m *SessionManager) CancelReplacementReservation(sessionID string) {
	m.mu.Lock()
	var reservation *replacementReservation
	if session := m.sessions[sessionID]; session != nil {
		reservation, session.replacement = session.replacement, nil
	}
	m.mu.Unlock()
	if reservation != nil && reservation.undo != nil {
		reservation.undo()
	}
}

func transcodingDisabledError(requiresVideoTranscode, requiresAudioTranscode bool, limits SessionLimits) error {
	if requiresVideoTranscode && limits.TranscodingDisabled {
		return ErrTranscodingDisabled
	}
	if requiresAudioTranscode && limits.TranscodingDisabled && limits.AudioTranscodingDisabled {
		return ErrAudioTranscodingDisabled
	}
	return nil
}

// UpdateProgress updates the playback position and pause state for a session.
func (m *SessionManager) UpdateProgress(sessionID string, position float64, isPaused bool) error {
	return m.updateProgress(sessionID, position, isPaused, -1)
}

// UpdateProgressReported is UpdateProgress for a playing client that reports
// its listening as a running total for the play: the session credits how far
// the total rose past the highest one seen (see WatchTime.Credit), so a late
// or repeated report credits nothing. A report that does not raise the total
// leaves the listening baseline where it was, so the next rise is still
// capped by all the time since the last one. A client that has not reported a
// total is measured from its position instead, as UpdateProgress does.
// For direct Audiobookshelf playback a moving position also counts as
// progress. An HLS transcode needs delivered segments.
func (m *SessionManager) UpdateProgressReported(sessionID string, position, total float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	s.Position = position
	s.IsPaused = false
	s.StopReported = false
	s.streamRevision++
	s.progressRevision++
	m.touchSessionLocked(s)
	s.PositionAt = s.UpdatedAt
	if s.OutputProtocol != OutputProtocolHLS && s.position.observe(PositionReport{Position: position, Runtime: s.TimelineDuration}, s.UpdatedAt) {
		s.progressLocked(s.UpdatedAt)
	}
	switch {
	case total <= 0 && s.ReportedListening <= 0:
		s.Watch.Observe(position, false, s.UpdatedAt)
	case total > s.ReportedListening:
		listened := total - s.ReportedListening
		s.ReportedListening = total
		s.Watch.Credit(position, listened, s.StartedAt, s.UpdatedAt)
	}
	return nil
}

// UpdateProgressSample keeps a confirmed pause state when an already accepted
// sequenced sample is replayed. Position and activity still persist normally.
func (m *SessionManager) UpdateProgressSample(sessionID string, sample ProgressSampleV3) error {
	return m.updateProgress(sessionID, sample.Position, sample.IsPaused, sample.Sequence)
}

func (m *SessionManager) updateProgress(sessionID string, position float64, isPaused bool, sequence int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s := m.copyLocked(sessionID)
	if s == nil {
		return ErrSessionNotFound
	}

	// Progress side effects re-apply the latest accepted sample on retries
	// and on another replica's passes. Measuring a sample it has already seen
	// would restart the watch-time interval and make the next report look
	// like a seek, so only a sample newer than any applied is observed.
	unseen := sequence < 0 || sequence > s.positionSequence
	wasPaused := s.IsPaused
	s.Position = position
	s.positionSequence = max(s.positionSequence, sequence)
	if sequence < 0 || sequence > s.confirmedPauseSequence {
		s.IsPaused = isPaused
	}
	s.StopReported = false
	s.streamRevision++
	s.progressRevision++
	m.touchSessionLocked(s)
	// The first advancing frame, not the transport setup time, starts
	// the play. Initial preparation calls UpdateProgress with isPaused=true.
	if s.PreparingParty && !s.IsPaused {
		s.PreparingParty = false
		s.StartedAt = s.UpdatedAt
		s.Watch = WatchTime{}
	}
	// A replayed sample is not a new observation of the play head; stamping
	// it would make admin views step the extrapolated position back.
	if unseen || s.IsPaused != wasPaused {
		s.PositionAt = s.UpdatedAt
	}
	if unseen {
		s.Watch.Observe(s.Position, s.IsPaused, s.UpdatedAt)
	}
	return nil
}

// SetPaused records the pause state the player confirmed for a remote pause
// or resume. A non-nil latest is the latest accepted progress, which another
// replica may have accepted without this live session seeing it; its position
// replaces the live one unless the live position already reflects it or a
// later seek. It reports whether the pause state changed.
func (m *SessionManager) SetPaused(sessionID string, paused bool, acceptedSequence int64, latest *ProgressSampleV3) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	s := m.copyLocked(sessionID)
	if s == nil {
		return false, ErrSessionNotFound
	}
	s.confirmedPauseSequence = max(s.confirmedPauseSequence, acceptedSequence)
	now := time.Now()
	adopted, moved := false, false
	if latest != nil && latest.Sequence > s.positionSequence {
		adopted = true
		s.positionSequence = latest.Sequence
		moved = s.Position != latest.Position
		s.Position = latest.Position
		// This session never measured the adopted report. Measuring it at
		// the pause state it reported keeps a seek made while paused, then
		// confirmed as a resume, from being credited as viewing.
		s.Watch.Observe(latest.Position, latest.IsPaused, now)
	}
	changed := s.IsPaused != paused
	if changed {
		s.IsPaused = paused
		m.touchSessionLocked(s)
	}
	if changed || moved {
		s.streamRevision++
		s.progressRevision++
	}
	if changed || adopted {
		// A resume restarts the play head from Position now, and an adopted
		// report is the newest position this session knows.
		s.PositionAt = now
		// The measurement then follows the confirmed state, which the adopted
		// report may not share. A confirmation carries no position of its
		// own, so s.Position can predate the pause. Measuring a pause there
		// would drop the viewing since the last report; the pause is marked
		// and the next report measures up to it. A resume starts from where
		// the pause held the player.
		if paused {
			s.Watch.Pause(now)
		} else {
			s.Watch.Observe(s.Position, false, now)
		}
	}
	return changed, nil
}

// MarkStopReported records that a client reported this session stopped
// without an ID that could end it. It does not count as activity and leaves
// pause state alone; see Session.StopReported.
func (m *SessionManager) MarkStopReported(sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	s.StopReported = true
	return nil
}

// UpdateAudioTrack updates the audio track index and optionally the play
// method for a session. Used when switching audio tracks mid-playback.
func (m *SessionManager) UpdateAudioTrack(sessionID string, audioTrackIndex int, method PlayMethod) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}

	s.AudioTrackIndex = audioTrackIndex
	s.BasePlayMethod = method
	if s.PlayMethod != PlayTranscode || method == PlayTranscode {
		s.PlayMethod = method
	}
	s.streamRevision++
	m.touchSessionLocked(s)
	return nil
}

// UpdateStreamState updates the live stream details for a session. This keeps
// the session manager's authoritative copy in sync with user-driven changes
// like audio track switches and quality changes.
func (m *SessionManager) UpdateStreamState(sessionID string, state SessionStreamState) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}

	applySessionStreamStateLocked(s, state)
	s.streamRevision++
	m.touchSessionLocked(s)
	return nil
}

// MarkPlanCommitted restarts the StartupSessionGrace window once a start has
// committed the plan it is about to return. Admission sets the window too, but
// preparing the transport can take long enough to eat into it before the
// client has even received the plan. Ordinary stream-state updates leave it.
// It also starts the session's watch-time measurement.
func (m *SessionManager) MarkPlanCommitted(sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	m.touchSessionLocked(s)
	s.PlanCommittedAt = s.LastActivityAt
	// The start position is the play's first watch sample, taken now that
	// its transport is ready: time spent preparing it was not viewing, and
	// measuring from admission would let a seek in the player's first report
	// pass as play. No report can precede this; the attempt the client
	// reports against is saved after it.
	s.Watch = WatchTime{}
	if !s.PreparingParty {
		s.Watch.Observe(s.Position, s.IsPaused, s.PlanCommittedAt)
	}
	return nil
}

// SetStreamLocation preserves the negotiated bitrate-policy classification
// when a compatible client starts its media request on another network path.
func (m *SessionManager) SetStreamLocation(sessionID, location string) error {
	if location != string(streamlocation.Local) && location != string(streamlocation.Remote) {
		return fmt.Errorf("invalid stream location %q", location)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	s.StreamLocation = location
	m.touchSessionLocked(s)
	return nil
}

// applySessionStreamStateLocked applies a complete stream snapshot while the manager lock is held.
func applySessionStreamStateLocked(s *Session, state SessionStreamState) {
	if state.PlayMethod != "" {
		s.PlayMethod = state.PlayMethod
	}
	if state.BasePlayMethod != "" {
		s.BasePlayMethod = state.BasePlayMethod
	}
	s.AudioTrackIndex = state.AudioTrackIndex
	if state.TranscodeRouteSet {
		s.OutputContainer = state.OutputContainer
		s.OutputProtocol = state.OutputProtocol
		// These fields are one byte-affecting audio recipe. A full route snapshot
		// owns the whole tuple and can deliberately clear it; legacy partial
		// updates must not leave a frozen surround source paired with zero-value
		// codec, channel, or transcode facts.
		s.TranscodeAudio = state.TranscodeAudio
		s.TargetAudioCodec = state.TargetAudioCodec
		s.SourceAudioChannels = state.SourceAudioChannels
		s.TargetAudioChannels = state.TargetAudioChannels
		s.TargetAudioBitrateKbps = state.TargetAudioBitrateKbps

		// A full v3 route description owns the DV mode outright: a replan from
		// a DV strip remux to an SDR source must clear the stale mode or every
		// later remux request fails the profile check. Legacy partial updates
		// never carry a mode and must not clobber one.
		s.RemuxDVMode = state.RemuxDVMode
		s.RemuxResumeLeadingPictureDrop = state.RemuxResumeLeadingPictureDrop
	} else if state.RemuxDVMode != "" {
		s.RemuxDVMode = state.RemuxDVMode
	}
	s.ClientIP = state.ClientIP
	if value := clientmetadata.NormalizeName(state.ClientName); value != "" {
		s.ClientName = value
	}
	if value := normalizeClientMetadataValue(state.ClientVersion, 64); value != "" {
		s.ClientVersion = value
	}
	if value := normalizeClientMetadataValue(state.ClientUserAgent, 512); value != "" {
		s.ClientUserAgent = value
	}
	s.StreamBitrateKbps = state.StreamBitrateKbps
	s.TargetResolution = state.TargetResolution
	s.TargetVideoCodec = state.TargetVideoCodec
	s.TargetBitrateKbps = state.TargetBitrateKbps
	s.TranscodeHWAccel = state.TranscodeHWAccel
	s.ToneMapMode = state.ToneMapMode
	s.AdaptationReasons = state.AdaptationReasons
	s.Subtitle = state.Subtitle
	if state.TranscodeRouteSet {
		s.TranscodeNodeURL = state.TranscodeNodeURL
		s.TranscodeTransportID = state.TranscodeTransportID
		s.PlanID = state.PlanID
		s.TransportGeneration = state.TransportGeneration
		s.RoutingNetworkProvider = state.RoutingNetworkProvider
		s.RoutingWorkload = state.RoutingWorkload
		s.RoutingExecution = state.RoutingExecution
		s.RoutingExecutionNodeID = state.RoutingExecutionNodeID
		s.RoutingExecutionNodeURL = state.RoutingExecutionNodeURL
		s.RoutingEgress = state.RoutingEgress
		s.RoutingEgressNodeID = state.RoutingEgressNodeID
		s.RoutingEgressNodeURL = state.RoutingEgressNodeURL
		s.MediaTransport = state.MediaTransport
		s.PathGeneration = state.PathGeneration
	}
	if state.MediaAuthorizationSet {
		s.RequireMediaAuthorization = state.RequireMediaAuthorization
	}
	s.SubtitleTrackIndex = state.SubtitleTrackIndex
	s.SubtitleBurnIn = state.SubtitleBurnIn
	s.SegmentDuration = state.SegmentDuration
	if state.TranscodeRouteSet {
		// Only the replacement commit consumes the v3 capacity reservation;
		// unrelated legacy stream updates arriving mid-replan must not release
		// the slot and let a concurrent admission race past the transcode cap.
		s.replacement = nil
	}
}

// snapshotSessionStreamStateLocked captures replaceable stream fields while the manager lock is held.
func snapshotSessionStreamStateLocked(s *Session) SessionStreamState {
	return SessionStreamState{
		PlayMethod:                    s.PlayMethod,
		BasePlayMethod:                s.BasePlayMethod,
		AudioTrackIndex:               s.AudioTrackIndex,
		TranscodeAudio:                s.TranscodeAudio,
		RemuxDVMode:                   s.RemuxDVMode,
		RemuxResumeLeadingPictureDrop: s.RemuxResumeLeadingPictureDrop,
		ClientIP:                      s.ClientIP,
		ClientName:                    s.ClientName,
		ClientVersion:                 s.ClientVersion,
		ClientUserAgent:               s.ClientUserAgent,
		StreamBitrateKbps:             s.StreamBitrateKbps,
		TargetResolution:              s.TargetResolution,
		TargetVideoCodec:              s.TargetVideoCodec,
		OutputContainer:               s.OutputContainer,
		OutputProtocol:                s.OutputProtocol,
		TargetAudioCodec:              s.TargetAudioCodec,
		SourceAudioChannels:           s.SourceAudioChannels,
		TargetAudioChannels:           s.TargetAudioChannels,
		TargetAudioBitrateKbps:        s.TargetAudioBitrateKbps,
		TargetBitrateKbps:             s.TargetBitrateKbps,
		TranscodeHWAccel:              s.TranscodeHWAccel,
		ToneMapMode:                   s.ToneMapMode,
		AdaptationReasons:             s.AdaptationReasons,
		Subtitle:                      s.Subtitle,
		TranscodeNodeURL:              s.TranscodeNodeURL,
		TranscodeTransportID:          s.TranscodeTransportID,
		PlanID:                        s.PlanID,
		TransportGeneration:           s.TransportGeneration,
		TranscodeRouteSet:             true,
		RoutingNetworkProvider:        s.RoutingNetworkProvider,
		RoutingWorkload:               s.RoutingWorkload,
		RoutingExecution:              s.RoutingExecution,
		RoutingExecutionNodeID:        s.RoutingExecutionNodeID,
		RoutingExecutionNodeURL:       s.RoutingExecutionNodeURL,
		RoutingEgress:                 s.RoutingEgress,
		RoutingEgressNodeID:           s.RoutingEgressNodeID,
		RoutingEgressNodeURL:          s.RoutingEgressNodeURL,
		MediaTransport:                s.MediaTransport,
		PathGeneration:                s.PathGeneration,
		RequireMediaAuthorization:     s.RequireMediaAuthorization,
		MediaAuthorizationSet:         true,
		SubtitleTrackIndex:            s.SubtitleTrackIndex,
		SubtitleBurnIn:                s.SubtitleBurnIn,
		SegmentDuration:               s.SegmentDuration,
	}
}

// restoreSessionStreamStateLocked restores replaceable stream fields while the manager lock is held.
func restoreSessionStreamStateLocked(s *Session, state SessionStreamState) {
	s.PlayMethod = state.PlayMethod
	s.BasePlayMethod = state.BasePlayMethod
	s.AudioTrackIndex = state.AudioTrackIndex
	s.TranscodeAudio = state.TranscodeAudio
	s.RemuxDVMode = state.RemuxDVMode
	s.RemuxResumeLeadingPictureDrop = state.RemuxResumeLeadingPictureDrop
	s.ClientIP = state.ClientIP
	s.ClientName = state.ClientName
	s.ClientVersion = state.ClientVersion
	s.ClientUserAgent = state.ClientUserAgent
	s.StreamBitrateKbps = state.StreamBitrateKbps
	s.TargetResolution = state.TargetResolution
	s.TargetVideoCodec = state.TargetVideoCodec
	s.TargetAudioCodec = state.TargetAudioCodec
	s.OutputContainer = state.OutputContainer
	s.OutputProtocol = state.OutputProtocol
	s.SourceAudioChannels = state.SourceAudioChannels
	s.TargetAudioChannels = state.TargetAudioChannels
	s.TargetAudioBitrateKbps = state.TargetAudioBitrateKbps
	s.TargetBitrateKbps = state.TargetBitrateKbps
	s.TranscodeHWAccel = state.TranscodeHWAccel
	s.ToneMapMode = state.ToneMapMode
	s.AdaptationReasons = state.AdaptationReasons
	s.Subtitle = state.Subtitle
	s.TranscodeNodeURL = state.TranscodeNodeURL
	s.TranscodeTransportID = state.TranscodeTransportID
	s.PlanID = state.PlanID
	s.TransportGeneration = state.TransportGeneration
	s.RoutingNetworkProvider = state.RoutingNetworkProvider
	s.RoutingWorkload = state.RoutingWorkload
	s.RoutingExecution = state.RoutingExecution
	s.RoutingExecutionNodeID = state.RoutingExecutionNodeID
	s.RoutingExecutionNodeURL = state.RoutingExecutionNodeURL
	s.RoutingEgress = state.RoutingEgress
	s.RoutingEgressNodeID = state.RoutingEgressNodeID
	s.RoutingEgressNodeURL = state.RoutingEgressNodeURL
	s.MediaTransport = state.MediaTransport
	s.PathGeneration = state.PathGeneration
	s.RequireMediaAuthorization = state.RequireMediaAuthorization
	s.SubtitleTrackIndex = state.SubtitleTrackIndex
	s.SubtitleBurnIn = state.SubtitleBurnIn
	s.SegmentDuration = state.SegmentDuration
}

// ApplyReplacement atomically updates every live-session field owned by a
// protocol-v3 plan and returns a CAS rollback token for a later persistence
// failure.
func (m *SessionManager) ApplyReplacement(sessionID string, replacement SessionReplacement) (SessionReplacementRollback, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return SessionReplacementRollback{}, ErrSessionNotFound
	}
	return m.applyReplacementLocked(s, sessionID, replacement)
}

// ApplyReplacementIfRoute applies a complete replacement only while the
// session still routes to expected. It publishes route and stream state in one
// critical section so callers never expose a successor with predecessor state.
func (m *SessionManager) ApplyReplacementIfRoute(
	sessionID string,
	expected TranscodeRoute,
	replacement SessionReplacement,
) (SessionReplacementRollback, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return SessionReplacementRollback{}, false, ErrSessionNotFound
	}
	if s.TranscodeNodeURL != expected.NodeURL || s.TranscodeTransportID != expected.TransportID {
		return SessionReplacementRollback{}, false, nil
	}
	rollback, err := m.applyReplacementLocked(s, sessionID, replacement)
	return rollback, err == nil, err
}

func (m *SessionManager) applyReplacementLocked(
	s *Session,
	sessionID string,
	replacement SessionReplacement,
) (SessionReplacementRollback, error) {
	if replacement.EffectiveMediaFileID <= 0 {
		return SessionReplacementRollback{}, errors.New("replacement effective media file id is invalid")
	}

	rollback := SessionReplacementRollback{
		sessionID:                    sessionID,
		previousEffectiveMediaFileID: s.MediaFileID,
		previousStreamState:          snapshotSessionStreamStateLocked(s),
		previousPlanCommittedAt:      s.PlanCommittedAt,
	}
	if replacement.StreamState.TranscodeRouteSet {
		rollback.replacement = s.replacement
	}
	if replacement.PositionSeconds != nil {
		rollback.previousPosition = s.Position
		rollback.previousPositionAt = s.PositionAt
		rollback.previousPaused = s.IsPaused
		rollback.previousPositionSequence = s.positionSequence
		rollback.previousWatch = s.Watch
		rollback.restoreProgress = true
	}

	s.MediaFileID = replacement.EffectiveMediaFileID
	// A replacement stream means the play is active again, so a stop mark from
	// an ID-less stop no longer applies.
	s.StopReported = false
	applySessionStreamStateLocked(s, replacement.StreamState)
	if replacement.PositionSeconds != nil {
		s.Position = *replacement.PositionSeconds
		s.positionSequence = max(s.positionSequence, replacement.PositionSequence)
		if !replacement.PreservePaused {
			s.IsPaused = replacement.IsPaused
		}
	}
	s.streamRevision++
	rollback.appliedRevision = s.streamRevision
	m.touchSessionLocked(s)
	s.PlanCommittedAt = s.LastActivityAt
	if replacement.PositionSeconds != nil {
		s.PositionAt = s.UpdatedAt
		s.Watch.Observe(s.Position, s.IsPaused, s.UpdatedAt)
	}
	return rollback, nil
}

// RollbackReplacement restores the state captured by ApplyReplacement when no
// newer session mutation has superseded it.
func (m *SessionManager) RollbackReplacement(sessionID string, rollback SessionReplacementRollback) error {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return ErrSessionNotFound
	}
	if rollback.sessionID != sessionID || rollback.appliedRevision == 0 || s.streamRevision != rollback.appliedRevision {
		m.mu.Unlock()
		return ErrSessionReplacementSuperseded
	}
	s.MediaFileID = rollback.previousEffectiveMediaFileID
	// Rolling back a replacement is still an active play, not a stopped one.
	s.StopReported = false
	restoreSessionStreamStateLocked(s, rollback.previousStreamState)
	if rollback.restoreProgress {
		s.Position = rollback.previousPosition
		s.PositionAt = rollback.previousPositionAt
		s.IsPaused = rollback.previousPaused
		s.positionSequence = rollback.previousPositionSequence
		s.Watch = rollback.previousWatch
	}
	s.PlanCommittedAt = rollback.previousPlanCommittedAt
	s.streamRevision++
	m.touchSessionLocked(s)
	m.mu.Unlock()
	// ApplyReplacement consumed the reservation. When durable publication
	// fails the handler cancels the transport before rolling the session back.
	if reservation := rollback.replacement; reservation != nil && reservation.undo != nil {
		reservation.undo()
	}
	return nil
}

// SetTranscodeStreamDetails records the actual encode decisions of a running
// transcode on the session — video copy vs re-encode, whether audio is
// re-encoded, and the resolution/bitrate ceiling the encode was capped to —
// together with the confirmed hardware and tone-map executors — so session
// sync and the admin activity views describe what ffmpeg is doing rather
// than relying on requested transport defaults.
func (m *SessionManager) SetTranscodeStreamDetails(sessionID, targetVideoCodec, targetAudioCodec string, transcodeAudio bool, hwAccel string, toneMapMode tonemap.Mode, targetResolution string, targetBitrateKbps int) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}

	s.TargetVideoCodec = targetVideoCodec
	s.TargetAudioCodec = targetAudioCodec
	s.TranscodeAudio = transcodeAudio
	s.TranscodeHWAccel = hwAccel
	s.ToneMapMode = toneMapMode
	s.TargetResolution = targetResolution
	s.TargetBitrateKbps = targetBitrateKbps
	m.touchSessionLocked(s)
	return nil
}

// SetOutputFormat records the format selected by the serving transport, not
// a guess based on a codec or a whole-session playback classification.
func (m *SessionManager) SetOutputFormat(sessionID, container, protocol string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	s.OutputContainer = container
	s.OutputProtocol = protocol
	m.touchSessionLocked(s)
	return nil
}

// SetTranscodeNodeURL assigns a transcode node URL to an existing session.
func (m *SessionManager) SetTranscodeNodeURL(sessionID, url string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}

	s.TranscodeNodeURL = url
	s.streamRevision++
	m.touchSessionLocked(s)
	return nil
}

// SetNodeRoutingAssignment records the successfully prepared route exposed by
// live-session observability. Callers invoke it only after the selected route
// has enough authority to serve the client.
func (m *SessionManager) SetNodeRoutingAssignment(sessionID string, assignment NodeRoutingAssignment) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}

	s.RoutingNetworkProvider = assignment.NetworkProvider
	s.RoutingWorkload = assignment.Workload
	s.RoutingExecution = assignment.Execution
	s.RoutingExecutionNodeID = assignment.ExecutionNodeID
	s.RoutingExecutionNodeURL = assignment.ExecutionNodeURL
	s.RoutingEgress = assignment.Egress
	s.RoutingEgressNodeID = assignment.EgressNodeID
	s.RoutingEgressNodeURL = assignment.EgressNodeURL
	s.streamRevision++
	m.touchSessionLocked(s)
	return nil
}

// SetTranscodeRoute atomically assigns the node and process identity used to
// serve a transcode.
func (m *SessionManager) SetTranscodeRoute(sessionID string, route TranscodeRoute) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}

	s.TranscodeNodeURL = route.NodeURL
	s.TranscodeTransportID = route.TransportID
	s.streamRevision++
	m.touchSessionLocked(s)
	return nil
}

// TranscodeExecutorMove is the new executor for a running transcode whose
// previous executor stopped answering. The transport identity, the egress, and
// every byte-affecting field stay as they were: only where FFmpeg runs changes.
type TranscodeExecutorMove struct {
	// NodeURL is the transcode node now running the transport, or empty when
	// this API process runs it.
	NodeURL string
	// Execution and ExecutionNodeID are the routing vocabulary for the new
	// executor. They are applied only to a session that already carries a
	// committed routing assignment.
	Execution       string
	ExecutionNodeID int
	// TranscodeHWAccel is the encoder backend the new executor reported. Empty
	// keeps the previous value.
	TranscodeHWAccel string
}

// MoveTranscodeExecutor re-points a live transcode at a new executor only while
// the session still serves expected. It reports false, changing nothing, when a
// replan or another move already replaced that route, so a stale move can never
// overwrite a newer one. The check covers this process only: the moved route
// is not shared with other API processes, and a session rebuilt from its
// stream token still names the old node.
func (m *SessionManager) MoveTranscodeExecutor(sessionID string, expected TranscodeRoute, move TranscodeExecutorMove) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return false, ErrSessionNotFound
	}
	if s.TranscodeNodeURL != expected.NodeURL || s.TranscodeTransportID != expected.TransportID {
		return false, nil
	}
	s.TranscodeNodeURL = move.NodeURL
	// A session without a routing assignment predates node routing. Writing
	// only the execution half would read as a partially committed route, which
	// the serve paths refuse.
	if s.RoutingWorkload != "" {
		s.RoutingExecution = move.Execution
		s.RoutingExecutionNodeID = move.ExecutionNodeID
		s.RoutingExecutionNodeURL = move.NodeURL
	}
	if move.TranscodeHWAccel != "" {
		s.TranscodeHWAccel = move.TranscodeHWAccel
	}
	s.streamRevision++
	m.touchSessionLocked(s)
	return true, nil
}

// SetRealtimeConnection marks whether a realtime control connection is active for a session.
func (m *SessionManager) SetRealtimeConnection(sessionID string, connected bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if connected {
		if m.controlConnected == nil {
			m.controlConnected = make(map[string]bool)
		}
		m.controlConnected[sessionID] = true
	} else {
		delete(m.controlConnected, sessionID)
	}
	s := m.copyLocked(sessionID)
	if s == nil {
		return ErrSessionNotFound
	}
	m.applyConnectionLocked(s)
	m.touchSessionLocked(s)
	return nil
}

// SetProgressPersistenceDisabled controls whether session progress updates and
// stop events should write resume/history state. This is useful for players
// whose resume timeline is not the same as the session's file-local timeline.
func (m *SessionManager) SetProgressPersistenceDisabled(sessionID string, disabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}

	s.DisableProgressPersistence = disabled
	m.touchSessionLocked(s)
	return nil
}

// SetTimelineDuration records the length of the timeline the session's
// Position is measured on, for a player whose position spans more than the
// session's file. See Session.TimelineDuration.
func (m *SessionManager) SetTimelineDuration(sessionID string, seconds float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}

	s.TimelineDuration = seconds
	return nil
}

// TouchActivity refreshes the session's activity timestamp without changing
// any other playback state.
func (m *SessionManager) TouchActivity(sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s := m.copyLocked(sessionID)
	if s == nil {
		return ErrSessionNotFound
	}

	m.touchSessionLocked(s)
	return nil
}

// TouchPlayback records that media bytes reached the session's client, without
// counting as contact: it moves LastPlaybackAt only. Call it once bytes of a
// successful response are out (httpstream.NotifyDelivery), never for a request
// alone, or a client retrying a failing request would look like it is playing.
// Playlists, init segments, subtitles and other sidecars must not call it: a
// player that is playing fetches media too.
//
// LastPlaybackAt is the session's playback-progress clock. It starts when the
// session is created and moves when media is delivered for it (here, or by a
// node: see its delivery records) or TouchPosition sees its playback move.
// Other reports, pings, playlists, replans, open responses and control messages
// never move it. A server also shares it with the others (saveProgress). See
// NoProgressSlotGrace and NoProgressSessionGrace.
//
// segment is the media segment's index, or WholeStream for a direct or
// progressive response; httpstream.RecentSegments says which ones count. With
// no copy of the session here, the media still counts as the play's shared
// progress.
func (m *SessionManager) TouchPlayback(sessionID string, segment int) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now()
	if s, ok := m.sessions[sessionID]; ok {
		if s.recentSegments.Progress(segment) {
			s.progressLocked(now)
		}
	} else if u := m.unheldLocked(sessionID, now); u != nil && u.segments.Progress(segment) {
		u.at = now
	}
}

// WholeStream is the TouchPlayback segment of a direct or progressive response.
const WholeStream = httpstream.WholeStream

// BeginTransport increments the count of in-flight media transport requests
// for the session and refreshes its activity timestamp. Opening and closing a
// response is contact; only the media it delivers is progress (TouchPlayback).
func (m *SessionManager) BeginTransport(sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}

	s.activeTransportCount++
	m.touchSessionLocked(s)
	return nil
}

// SetRemoteTransport records whether this session's media bytes are served by
// another node (a proxy), rather than by a transport request this server
// handles itself.
//
// A locally-served stream is protected from the idle reaper by
// BeginTransport/EndTransport around the serve call. A proxy-served stream
// never enters that path: the client talks to the proxy directly, so from this
// server's point of view a healthy multi-hour stream looks identical to an
// abandoned session, and a heartbeat gap longer than the active grace would
// reap it mid-playback — after which progress, stop, and replan all fail with
// session-not-found while bytes are still flowing.
//
// This marks the session as remotely transported for its whole lifetime rather
// than per-request, because there is no request to bracket. Progress
// heartbeats still drive UI liveness; this only prevents reaping.
func (m *SessionManager) SetRemoteTransport(sessionID string, remote bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	s.remoteTransport = remote
	m.touchSessionLocked(s)
	return nil
}

// EndTransport decrements the count of in-flight media transport requests for
// the session and refreshes its activity timestamp, as BeginTransport does.
func (m *SessionManager) EndTransport(sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}

	if s.activeTransportCount > 0 {
		s.activeTransportCount--
	}
	m.touchSessionLocked(s)
	return nil
}

// WatchTransportStop returns a channel that is closed when the session is
// stopped, and the release the caller must run when its transport ends.
//
// A progressive remux is a single HTTP response whose ffmpeg is owned by the
// serving handler and canceled only by that request's context, so removing the
// session from this manager does not reach it: an unnegotiated client would go
// on consuming a stream the server has already disowned. This is the smallest
// handle that lets a stop interrupt one. Segmented transports (HLS, transcode)
// do not need it: each of their requests is short, and the next one is refused
// once the session is gone.
//
// A session that is already gone yields an immediately-closed channel. The stop
// that removed it has run and will never run again, so a watcher registered
// after it would be closed by nobody: the caller's BeginTransport can succeed
// and the session be stopped before the registration lands, and the progressive
// remux that hole leaves behind runs to EOF serving bytes the server disowned.
// Reporting the stop it missed collapses that race into the ordinary path.
//
// The channel is closed at most once: StopSession takes the whole watcher set
// out of the map under the lock before closing it, and release drops a watcher
// that was never signaled.
func (m *SessionManager) WatchTransportStop(sessionID string) (<-chan struct{}, func()) {
	if m == nil || sessionID == "" {
		return nil, func() {}
	}

	stop := make(chan struct{})
	m.mu.Lock()
	if _, live := m.sessions[sessionID]; !live {
		m.mu.Unlock()
		close(stop)
		return stop, func() {}
	}
	if m.transportStops == nil {
		m.transportStops = make(map[string]map[chan struct{}]struct{})
	}
	watchers, ok := m.transportStops[sessionID]
	if !ok {
		watchers = make(map[chan struct{}]struct{})
		m.transportStops[sessionID] = watchers
	}
	watchers[stop] = struct{}{}
	m.mu.Unlock()

	var once sync.Once
	return stop, func() {
		once.Do(func() { m.releaseTransportStop(sessionID, stop) })
	}
}

func (m *SessionManager) releaseTransportStop(sessionID string, stop chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()

	watchers, ok := m.transportStops[sessionID]
	if !ok {
		return
	}
	delete(watchers, stop)
	if len(watchers) == 0 {
		delete(m.transportStops, sessionID)
	}
}

// stopTransportsLocked signals every transport registered for the session. The
// close is cheap and never blocks, and the watchers it wakes cancel an ffmpeg
// rather than calling back into the manager, so it is safe to do under the lock.
func (m *SessionManager) stopTransportsLocked(sessionID string) {
	watchers, ok := m.transportStops[sessionID]
	if !ok {
		return
	}
	delete(m.transportStops, sessionID)
	for stop := range watchers {
		close(stop)
	}
}

// StopSession removes a session from the manager and interrupts any media
// transport it is still serving.
func (m *SessionManager) StopSession(sessionID string) error {
	m.mu.Lock()
	session, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return ErrSessionNotFound
	}
	release, claim := m.sharedRelease, session.reconstructionClaim
	delete(m.sessions, sessionID)
	m.stopTransportsLocked(sessionID)
	m.mu.Unlock()
	// A transport rollback does not emit a finish event. It still needs
	// to release capacity acquired before the first plan was stored.
	if claim != nil {
		// A dropped replica copy only owns capacity it acquired itself.
		// The original node may still be preparing its next route.
		if claim.Release != nil {
			claim.Release()
		}
	} else if release != nil {
		release(context.Background(), session)
	}
	return nil
}

// FinishSession is StopSession for a play that has ended, as opposed to a
// session replaced mid-play. The finish hooks run only when this call removed
// the session, so a retried stop, or one that loses to stale cleanup, runs
// them at most once per local copy.
func (m *SessionManager) FinishSession(ctx context.Context, sessionID string) error {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return ErrSessionNotFound
	}
	finished := *s
	delete(m.sessions, sessionID)
	m.stopTransportsLocked(sessionID)
	hooks := append([]func(context.Context, *Session){}, m.finishHooks...)
	m.mu.Unlock()

	for _, hook := range hooks {
		hook(ctx, &finished)
	}
	return nil
}

// LifecycleHooks hear a playback frontend announce a session's start and
// report a pause without a progress sequence (Jellyfin, Audiobookshelf, the
// v1 bridge), for the admin lifecycle events.
type LifecycleHooks struct {
	Started       func(ctx context.Context, s *Session, frontend string)
	PauseReported func(ctx context.Context, sessionID string, paused bool)
}

// AddLifecycleHooks registers hooks for AnnounceStart and ReportPause.
func (m *SessionManager) AddLifecycleHooks(hooks LifecycleHooks) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lifecycleHooks = append(m.lifecycleHooks, hooks)
}

// AnnounceStart tells the lifecycle hooks a frontend started this session.
// frontend names the surface: native, bridge, jellyfin or abs.
func (m *SessionManager) AnnounceStart(ctx context.Context, sessionID, frontend string) {
	m.mu.RLock()
	s, ok := m.sessions[sessionID]
	var started Session
	if ok {
		started = *s
	}
	hooks := append([]LifecycleHooks{}, m.lifecycleHooks...)
	m.mu.RUnlock()
	if !ok {
		return
	}
	for _, hook := range hooks {
		if hook.Started != nil {
			hook.Started(ctx, &started, frontend)
		}
	}
}

// AnnounceDetachedStart tells the lifecycle hooks a frontend started a play
// that no replica holds in memory, such as an Audiobookshelf play a client
// only reports. The caller supplies the snapshot; registered sessions are
// left as they are.
func (m *SessionManager) AnnounceDetachedStart(ctx context.Context, s Session, frontend string) {
	m.mu.RLock()
	hooks := append([]LifecycleHooks{}, m.lifecycleHooks...)
	m.mu.RUnlock()
	for _, hook := range hooks {
		if hook.Started != nil {
			hook.Started(ctx, &s, frontend)
		}
	}
}

// ReportPause tells the lifecycle hooks a client reported this pause state
// without a progress sequence.
func (m *SessionManager) ReportPause(ctx context.Context, sessionID string, paused bool) {
	m.mu.RLock()
	hooks := append([]LifecycleHooks{}, m.lifecycleHooks...)
	m.mu.RUnlock()
	for _, hook := range hooks {
		if hook.PauseReported != nil {
			hook.PauseReported(ctx, sessionID, paused)
		}
	}
}

// FinishDetached runs the finish hooks for a play this replica no longer
// holds: one ended on another replica's copy, or a copy this replica already
// removed. The caller supplies the snapshot; registered sessions are left as
// they are. ctx carries the end reason (WithEndReason) and marks the snapshot
// as detached (IsDetachedFinish), so the hooks can fill what it lacks from
// shared state.
func (m *SessionManager) FinishDetached(ctx context.Context, s Session) {
	m.mu.RLock()
	hooks := append([]func(context.Context, *Session){}, m.finishHooks...)
	m.mu.RUnlock()
	ctx = context.WithValue(ctx, detachedFinishKey{}, true)
	for _, hook := range hooks {
		hook(ctx, &s)
	}
}

// PositionUnknown marks a FinishDetached snapshot whose position nobody
// reported: the finish hooks take it from shared state. An explicit zero is
// a reported position and is kept.
const PositionUnknown = -1

// EndReasonReplaced is the end reason of a session another one replaced
// mid-play: a Jellyfin client switched play method or media source.
const EndReasonReplaced = "replaced"

type endReasonKey struct{}
type detachedFinishKey struct{}

// WithEndReason tells the finish hooks why the play ended. Without it a
// finished play ended because its client stopped it.
func WithEndReason(ctx context.Context, reason string) context.Context {
	return context.WithValue(ctx, endReasonKey{}, reason)
}

// EndReasonFromContext is the reason WithEndReason recorded, or "".
func EndReasonFromContext(ctx context.Context) string {
	reason, _ := ctx.Value(endReasonKey{}).(string)
	return reason
}

// IsDetachedFinish reports whether a finish hook runs for a FinishDetached
// snapshot rather than a copy this replica held.
func IsDetachedFinish(ctx context.Context) bool {
	detached, _ := ctx.Value(detachedFinishKey{}).(bool)
	return detached
}

// GetSession returns the session with the given ID, or ErrSessionNotFound.
func (m *SessionManager) GetSession(sessionID string) (*Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return nil, ErrSessionNotFound
	}

	// Return a copy to avoid races.
	cp := *s
	return &cp, nil
}

// RemoteTranscode returns the node URL, media file and start time of the
// session whose remote transcode runs as transportID (its
// TranscodeTransportID, or its ID when that is empty), when this server holds
// it. A transport ID begins with
// its session's 36-character UUID (see transportGenerationV3 in
// internal/api/handlers).
func (m *SessionManager) RemoteTranscode(transportID string) (nodeURL string, mediaFileID int, startedAt time.Time, ok bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, id := range []string{transportID, transportID[:min(len(transportID), 36)]} {
		s, found := m.sessions[id]
		if !found || s.TranscodeNodeURL == "" {
			continue
		}
		transport := s.TranscodeTransportID
		if transport == "" {
			transport = s.ID
		}
		if transport == transportID {
			return s.TranscodeNodeURL, s.MediaFileID, s.StartedAt, true
		}
	}
	return "", 0, time.Time{}, false
}

// GetUserSessions returns all active sessions for a user.
func (m *SessionManager) GetUserSessions(userID int) []*Session {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var result []*Session
	for _, s := range m.copiesLocked() {
		if s.UserID == userID {
			cp := *s
			result = append(result, &cp)
		}
	}
	return result
}

// GetSessionsByMediaFileID returns active sessions associated with the given file.
func (m *SessionManager) GetSessionsByMediaFileID(fileID int) []*Session {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if fileID <= 0 {
		return nil
	}

	var result []*Session
	for _, s := range m.copiesLocked() {
		if s.MediaFileID != fileID && s.RequestedMediaFileID != fileID {
			continue
		}
		cp := *s
		result = append(result, &cp)
	}
	return result
}

// ActiveCount returns the number of active sessions for a user.
func (m *SessionManager) ActiveCount(userID int) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	streams, _ := m.localCountsLocked(userID, "")
	return streams
}

// TranscodeCount returns the number of active transcode sessions for a user.
func (m *SessionManager) TranscodeCount(userID int) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, transcodes := m.localCountsLocked(userID, "")
	return transcodes
}

// localCountsLocked combines this server's live and library streams in
// one pass. Replacement and reconstruction exclude only their own ID.
func (m *SessionManager) localCountsLocked(userID int, excludeSessionID string) (int, int) {
	otherStreams, otherTranscodes := m.otherStreamsLocked(userID)
	streams, transcodes := m.playbackCountsLocked(userID, excludeSessionID, nil)
	return streams + otherStreams, transcodes + otherTranscodes
}

// playbackCountsLocked applies the same liveness and reservation rules
// for local decisions and for other replicas counting this account.
func (m *SessionManager) playbackCountsLocked(userID int, excludeSessionID string, slots map[string]Reservation) (streams, transcodes int) {
	now := time.Now()
	for _, s := range m.sessions {
		if s.UserID != userID || (excludeSessionID != "" && s.ID == excludeSessionID) {
			continue
		}
		reserved := s.replacement != nil && s.replacement.method == PlayTranscode
		held := Reservation{
			Stream:    m.countsTowardLimitsLocked(s, now, PausedStreamSlotGrace),
			Transcode: (s.PlayMethod == PlayTranscode || reserved) && m.countsTowardLimitsLocked(s, now, noPausedSlotCap),
		}
		if held.Stream {
			streams++
		}
		if held.Transcode {
			transcodes++
		}
		if slots != nil && (held.Stream || held.Transcode) {
			slots[s.ID] = held
		}
	}
	return streams, transcodes
}

// AllSessions returns a snapshot of all active sessions. Each session is
// copied to avoid data races with concurrent updates.
func (m *SessionManager) AllSessions() []*Session {
	m.mu.RLock()
	defer m.mu.RUnlock()

	result := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		cp := *s
		result = append(result, &cp)
	}
	return result
}

// CleanExpired removes sessions whose last playback activity exceeds maxIdle.
// Paused sessions receive a 3x grace period for backwards compatibility.
func (m *SessionManager) CleanExpired(maxIdle time.Duration) []*Session {
	return m.CleanInactive(maxIdle, maxIdle*3)
}

// CleanStale removes sessions that have exceeded the manager's configured
// liveness grace windows.
func (m *SessionManager) CleanStale() []*Session {
	m.mu.RLock()
	active := m.activeGrace
	paused := m.pausedGrace
	m.mu.RUnlock()
	return m.cleanInactive(active, paused, StartupSessionGrace)
}

// CleanInactive removes sessions whose last playback activity exceeds the
// provided grace period. Sessions with an active media transport request are
// preserved even if they have not emitted a recent heartbeat yet, unless they
// have made no playback progress for NoProgressSessionGrace. Unlike
// CleanStale it applies no startup window.
func (m *SessionManager) CleanInactive(activeIdle, pausedIdle time.Duration) []*Session {
	return m.cleanInactive(activeIdle, pausedIdle, 0)
}

func (m *SessionManager) cleanInactive(activeIdle, pausedIdle, startupIdle time.Duration) []*Session {
	unread := m.refreshDeliveryActivity(activeIdle, pausedIdle, startupIdle)
	protected := m.refreshCompatActivity(activeIdle, pausedIdle, startupIdle)
	// Save what this server knows before any play is judged by shared progress.
	m.saveProgress()
	m.refreshSharedProgress()
	over := m.expireStalled(activeIdle, pausedIdle, startupIdle, unread)
	m.mu.Lock()

	now := time.Now()
	claimed := m.claimCompatExpiryLocked(now, activeIdle, pausedIdle, startupIdle, protected, unread)
	var expired []*Session
	for id, s := range m.sessions {
		idle := !protected[s] && m.idleLocked(s, now, activeIdle, pausedIdle, startupIdle)
		// Without a shared store or claim, this server's own copy decides.
		stalled := !unread[s] && !protected[s] && playbackStalled(s, now, NoProgressSessionGrace)
		ends := idle || over[s] || stalled && m.sharedProgress == nil && !pausedLeftToTimeout(s)
		if s.IsJellyfinCompat {
			ends = (idle || stalled) && (claimed == nil || claimed[id])
		}
		if !ends {
			continue
		}
		// A play that made no progress can still have a response open.
		m.stopTransportsLocked(id)
		cp := *s
		cp.ExpiredStalled = over[s] || stalled && !idle
		if idle && !cp.ExpiredStalled && s.recentSegments != (httpstream.RecentSegments{}) {
			if u := m.unheldLocked(id, now); u != nil {
				u.segments = s.recentSegments
			}
		}
		expired = append(expired, &cp)
		delete(m.sessions, id)
	}
	m.cleanControlOnlyLocked(now, activeIdle, pausedIdle, startupIdle)
	hooks := append([]func(*Session){}, m.expireHooks...)
	m.mu.Unlock()

	for _, hook := range hooks {
		for _, s := range expired {
			hook(s)
		}
	}
	return expired
}

func (m *SessionManager) touchSessionLocked(s *Session) {
	now := time.Now()
	s.LastActivityAt = now
	s.UpdatedAt = now
}

// countsTowardLimitsLocked reports whether s holds one of its user's slots.
// A positive pausedSlotGrace caps how long a paused session holds the slot
// after its last activity, below its whole paused grace. Only the stream count
// passes one, and only the stream count releases a session that has gone
// NoProgressSlotGrace without playback progress.
func (m *SessionManager) countsTowardLimitsLocked(s *Session, now time.Time, pausedSlotGrace time.Duration) bool {
	if s == nil {
		return false
	}
	// A session without playback progress frees its stream slot even while its
	// client keeps reporting, Jellyfin sessions included. The sweep refreshes
	// this copy from shared progress before the slot is due for release.
	if pausedSlotGrace > 0 && playbackStalled(s, now, NoProgressSlotGrace) {
		return false
	}
	// Shared compatibility activity may be newer than this replica's snapshot.
	// Its retained slot is released by removal; admission must not infer that
	// release from a stale local timestamp before cleanup or an explicit stop.
	if s.IsJellyfinCompat && m.compatExpiryClaimer != nil {
		return true
	}
	if s.activeTransportCount > 0 {
		return true
	}
	activeGrace, pausedGrace := remoteTransportGrace(s, m.activeGrace, m.pausedGrace)
	if pausedSlotGrace > 0 {
		pausedGrace = min(pausedGrace, pausedSlotGrace)
	}
	return !m.sessionIsInactiveLocked(s, now, activeGrace, pausedGrace, StartupSessionGrace)
}

// remoteTransportGrace widens the idle windows for a session whose bytes are
// served by another node.
//
// A locally-served stream is held open by an in-flight transport request. A
// proxy-served one has no such request here, so it is protected by the
// client's progress heartbeats and by the serving node's delivery records (see
// SetDeliveryActivityReader) — and a gap in both longer than the active grace
// would reap it while media is still flowing. The windows are widened rather than
// made infinite: there is no absolute session lifetime cap in this manager, so
// unconditional immunity would leak a session forever whenever a client
// disappears without stopping. A client that has gone quiet for this long has
// genuinely stopped watching.
func remoteTransportGrace(s *Session, activeIdle, pausedIdle time.Duration) (time.Duration, time.Duration) {
	if s == nil || !s.remoteTransport {
		return activeIdle, pausedIdle
	}
	if activeIdle > 0 && activeIdle < remoteTransportIdleGrace {
		activeIdle = remoteTransportIdleGrace
	}
	if pausedIdle > 0 && pausedIdle < remoteTransportIdleGrace {
		pausedIdle = remoteTransportIdleGrace
	}
	return activeIdle, pausedIdle
}

// sessionIsInactiveLocked reports whether s has been idle past its window. A
// positive startupIdle also keeps it until that long after its plan was
// committed (see StartupSessionGrace).
func (m *SessionManager) sessionIsInactiveLocked(s *Session, now time.Time, activeIdle, pausedIdle, startupIdle time.Duration) bool {
	if s == nil {
		return true
	}

	lastActivity := s.LastActivityAt
	if lastActivity.IsZero() {
		lastActivity = s.UpdatedAt
	}
	if lastActivity.IsZero() {
		lastActivity = s.StartedAt
	}
	if lastActivity.IsZero() {
		return false
	}

	grace := activeIdle
	if s.IsPaused {
		grace = pausedIdle
	}
	if grace <= 0 {
		return !lastActivity.After(now)
	}
	if startupIdle > 0 && s.PlanCommittedAt.Add(startupIdle).After(now) {
		return false
	}
	return !lastActivity.Add(grace).After(now)
}

// playbackStalled reports whether s has gone grace without playback progress.
// Nothing else keeps it: not a pause, an open response or a replan.
func playbackStalled(s *Session, now time.Time, grace time.Duration) bool {
	return s != nil && !s.LastPlaybackAt.IsZero() && !s.LastPlaybackAt.Add(grace).After(now)
}

// pausedLeftToTimeout reports whether s is a native play whose last report was
// a pause. Such a play is not ended for lack of progress: the paused timeout
// decides, with its setting (off, or longer than NoProgressSessionGrace) and
// its Watch Together, Cast and audio-only exemptions, and the paused contact
// grace ends it once its client goes quiet. It still releases its stream slot.
// Only a server without a shared store goes by its copy's pause state; with
// one, the store judges the attempt's last accepted sample (ExpireStalled).
func pausedLeftToTimeout(s *Session) bool {
	return s != nil && !s.IsJellyfinCompat && s.IsPaused
}

// String returns a human-readable summary of a session.
func (s *Session) String() string {
	return fmt.Sprintf("Session{id=%s user=%d file=%d method=%s pos=%.1f paused=%v}",
		s.ID, s.UserID, s.MediaFileID, s.PlayMethod, s.Position, s.IsPaused)
}
