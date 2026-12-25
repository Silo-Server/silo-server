package watchtogether

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/envutil"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

var (
	ErrRoomClosed    = errors.New("watch together room is closed")
	ErrRoomForbidden = errors.New("watch together room action forbidden")
	// ErrMemberAlreadyConnected refuses a session another app opened that
	// would take over a member already connected (Service.ConnectOtherApp).
	ErrMemberAlreadyConnected = fmt.Errorf("%w: the member is already connected", ErrRoomForbidden)
	ErrInvalidJoinRequest     = errors.New("watch together join request is invalid")
	ErrSessionMismatch        = errors.New("watch together playback session mismatch")
	ErrTransportNotAllowed    = errors.New("watch together transport action not allowed")
	ErrConnectionNotAttached  = errors.New("watch together session is not attached")
	ErrInvalidSelection       = errors.New("watch together selection is invalid")
	ErrSuggestionNotFound     = errors.New("watch together suggestion not found")
	// ErrSuggestionLimitReached refuses a new suggestion in a room that
	// already holds maxRoomSuggestions.
	ErrSuggestionLimitReached = errors.New("watch together room suggestion limit reached")
	// ErrNotVoteWinner preserves the v1 winner-only promotion contract.
	ErrNotVoteWinner = errors.New("watch together suggestion is not the vote winner")
	// ErrNoVotesCast is returned by VoteWinner when nobody has voted yet, so
	// there is no leader to report.
	ErrNoVotesCast = errors.New("watch together room has no votes yet")
	// ErrVoteRoomSelection is returned when a vote room's selection is set
	// directly instead of through the vote.
	ErrVoteRoomSelection = errors.New("watch together vote room selects by vote")
	ErrDuplicateVote     = errors.New("watch together already voted")
	ErrNotVoted          = errors.New("watch together not voted")
	ErrInvalidPosition   = errors.New("watch together position is invalid")
	// ErrRoomNotInLobby is returned when a lobby-only action (staging,
	// switching the selection mode, marking ready) arrives after playback
	// has started.
	ErrRoomNotInLobby = errors.New("watch together room is not in the lobby")
	// ErrNoStagedSelection is returned when the host starts playback with
	// nothing staged.
	ErrNoStagedSelection = errors.New("watch together room has nothing staged")
)

const (
	roomPayloadKey       = "room"
	snapshotMessageType  = "snapshot"
	transportMessageType = "transport_command"
	commandPayloadKey    = "command"
	defaultTransportLead = 500 * time.Millisecond
	minTransportLead     = 350 * time.Millisecond
	// maxTransportLead bounds how far in the future transport commands may be
	// scheduled, so a single member with a huge (or bogus) measured latency
	// cannot stall the whole room. A member whose round trip exceeds it
	// receives commands late; clients project a late command forward to the
	// room's position, so it still lands in sync.
	maxTransportLead = 2 * time.Second
	// pingSmoothingWeight is the weight of a slower round-trip sample in a
	// member's latency. One slow sample (the read loop is sequential, so a slow
	// transaction delays the pong) must not move every command's lead.
	pingSmoothingWeight = 0.25
	// guestCorrectionRetryInterval prevents repeated state reports from
	// rebuilding a guest's stream while the previous correction is still being
	// applied. Clients converge small drift by playback rate over tens of
	// seconds, so a correction that is still converging is not resent sooner.
	guestCorrectionRetryInterval = 10 * time.Second
	// guestCorrectionDriftSeconds is how far a member's reported position may
	// sit from the room before the server corrects it. A client with the rate
	// loop closes the drift itself; a correction only refreshes its reference,
	// and it still converges by rate, never a seek, under 5 s. For an older
	// client without the loop, this is what keeps it near the room.
	guestCorrectionDriftSeconds = 1.0
	// guestCorrectionStrikes is how many consecutive reports must exceed
	// guestCorrectionDriftSeconds before a correction is sent, so one late or
	// noisy report never moves a member.
	guestCorrectionStrikes = 2
	// commandSettleWindow is how long after a command's execute_at a member's
	// reports may still describe the state before it. A report in that window
	// is neither corrected nor, from the host, taken as a room decision.
	commandSettleWindow = 1500 * time.Millisecond
	// namedCommandWait is how long a report naming an older command than the
	// member was last sent is taken to predate that command. A client names
	// the last command it applied, so until it names the newest one it has not
	// run it; the bound covers a client that legitimately drops a command.
	namedCommandWait = 10 * time.Second
	// convergingDriftSeconds and convergingProgressSeconds describe a member
	// that is already closing its drift by rate: within the clients' 5 s
	// hard-seek band, and closer than at its last report by this much. Such a
	// member is not corrected again; a correction would only restart it.
	convergingDriftSeconds    = 5.0
	convergingProgressSeconds = 0.1
	// seekRepeatSeconds is how close a seek request may be to the seek the
	// room is already waiting on and still be the same seek. Clients compute
	// a relative skip from their own position, which stays on the old stream
	// until the room's seek runs there, so a burst of presses repeats the
	// pending target; each repeat would restart the barrier for everyone.
	seekRepeatSeconds = 1.0
	// stuckCorrectionSeconds is how far a paused member must move after a
	// correction before it is corrected again. One that has not moved cannot
	// apply it in place (a transcode lands on segment boundaries), and
	// repeating it changes nothing.
	stuckCorrectionSeconds = 0.1
	// stuckCorrectionRetry is how long such a member is left alone before
	// the correction is tried again, since a failure to apply it can pass.
	stuckCorrectionRetry = time.Minute
	// stallSeekToleranceSeconds is how close a stalled guest must land to the
	// waiting room's position before it counts as ready, when its ready names
	// the seek it ran. A rebuilt stream lands on a segment boundary, often
	// short of the target; clients close anything inside their 5 s hard-seek
	// band by playback rate once the room resumes, so a short landing must not
	// cost the guest the barrier. A ready without the command ID could come
	// from before the seek, so it keeps readySeekToleranceSeconds.
	stallSeekToleranceSeconds = 5.0
	// maxBufferingAnchorDriftSeconds bounds how far a buffering member's
	// reported position may move the shared room anchor.
	maxBufferingAnchorDriftSeconds = 5.0
	// readySeekToleranceSeconds allows media clock rounding after a seek,
	// while rejecting readiness from the stream that is being replaced.
	readySeekToleranceSeconds = 1.0
	// hostReadySeekToleranceSeconds is the seek tolerance for the host. A
	// rebuilt stream lands on a keyframe or segment boundary short of the
	// requested position; the host's real position becomes the room anchor
	// rather than holding everyone until the exact target is reached.
	hostReadySeekToleranceSeconds = 15.0
	// maxPositionSeconds rejects corrupt client reports before they can poison
	// the shared anchor or produce unusable transport commands.
	maxPositionSeconds = 7 * 24 * 60 * 60
	// waitingResumeDeadline is how long a room stays in the waiting state
	// before stragglers are skipped and playback resumes for everyone ready.
	// It is a safety net past any legitimate seek plus stream reload, not the
	// expected path: readiness is reported on every media event and state tick.
	waitingResumeDeadline = 10 * time.Second
	// memberStallCooldown is how long a member must play without stalling
	// before a stall of theirs may pause the room again. The room waits for a
	// viewer once; a viewer who keeps stalling catches up on their own instead
	// of pausing everyone each time.
	memberStallCooldown = 5 * time.Minute
	// bufferingWaitSpacing bounds how often buffering may pause the room,
	// whoever stalls, so several slow viewers cannot take turns pausing it.
	bufferingWaitSpacing = time.Minute
	// bufferingCorrectionHold is how long a buffering member is left without
	// position corrections. Its stalled stream cannot apply a target, and on
	// copy remux every correction would rebuild the stream. Recovery is
	// acknowledged with ready; the hold bounds a client that never does.
	bufferingCorrectionHold = 30 * time.Second
	// hostAuthorityDriftSeconds is how far the host's passive position may
	// drift before it moves the room anchor. Every client sends its seeks as
	// transport requests, so passive drift is almost always the host's stream
	// falling behind, not a decision; it is corrected on the host like any
	// viewer's instead of pulling every other viewer to it. Only a jump far
	// beyond what a correction would fix is taken as the host's choice.
	hostAuthorityDriftSeconds = 10.0
	// roomIdleTTL is how long a room may go without any playback-anchor
	// activity before the janitor closes it.
	roomIdleTTL = 24 * time.Hour
	// janitorInterval is how often idle rooms are swept.
	janitorInterval = 10 * time.Minute
)

type RoomConnection interface {
	WriteJSON(v any) error
	Close() error
}

// A socket adapter can deliver a terminal replacement reason before closing.
// Older adapters retain their existing close behavior.
func closeReplacedConnection(conn RoomConnection) {
	if replacement, ok := conn.(interface{ CloseReplaced() error }); ok {
		_ = replacement.CloseReplaced()
		return
	}
	_ = conn.Close()
}

type RoomStore interface {
	CreateRoom(ctx context.Context, room Room) (*Room, error)
	GetRoomByID(ctx context.Context, roomID string) (*Room, error)
	GetRoomByCode(ctx context.Context, code string) (*Room, error)
	GetRoomByJoinToken(ctx context.Context, joinToken string) (*Room, error)
	UpdatePolicy(ctx context.Context, roomID string, policy GuestControlPolicy, generation int64, expectedGeneration int64) (*Room, error)
	UpdateAnchor(
		ctx context.Context,
		roomID string,
		positionSeconds float64,
		isPaused bool,
		playbackState RoomPlaybackState,
		resumeOnReady bool,
		anchorUpdatedAt time.Time,
		generation int64,
		expectedGeneration int64,
	) (*Room, error)
	CloseRoom(ctx context.Context, roomID string, closedAt time.Time) (*Room, error)
	ListIdleRoomIDs(ctx context.Context, cutoff time.Time, limit int) ([]string, error)
	UpdateSelection(
		ctx context.Context,
		roomID string,
		selection SelectItemInput,
		phase RoomPhase,
		playbackState RoomPlaybackState,
		resumeOnReady bool,
		anchorPosition float64,
		isPaused bool,
		anchorUpdatedAt time.Time,
		selectionRevision int64,
		generation int64,
		expectedGeneration int64,
	) (*Room, error)
	// UpdateSelectionMode switches a lobby between host_pick and vote and
	// drops whatever was staged: the staged item belonged to the old way of
	// deciding.
	UpdateSelectionMode(
		ctx context.Context,
		roomID string,
		mode RoomSelectionMode,
		anchorUpdatedAt time.Time,
		generation int64,
		expectedGeneration int64,
	) (*Room, error)
	// UpdateStagedSelection replaces the lobby's staged item without leaving
	// the lobby. It never touches phase, playback state or the selection
	// revision; only a start does.
	UpdateStagedSelection(
		ctx context.Context,
		roomID string,
		selection SelectItemInput,
		anchorUpdatedAt time.Time,
		generation int64,
		expectedGeneration int64,
	) (*Room, error)
}

type RoomSessionLookup interface {
	GetSession(sessionID string) (*playback.Session, error)
}

type MediaFileLookup interface {
	GetByID(ctx context.Context, id int) (*models.MediaFile, error)
}

type WatchTogetherSelectionResolver interface {
	ResolveSelection(ctx context.Context, userID int, profileID string, input SelectItemInput) (*ResolvedSelection, error)
}

type Registration struct {
	roomID       string
	memberKey    string
	connection   RoomConnection
	connectionID string
}

type pendingDisconnect struct {
	registration *Registration
	explicit     bool
}

type memberState struct {
	partyFeatures   bool
	playedInRoom    bool
	preparation     bool
	connectionID    string
	remoteConnected bool
	leaseUntil      time.Time
	disconnectedAt  time.Time
	lastCommandID   string
	userID          int
	profileID       string
	displayName     string
	sessionID       string
	connection      RoomConnection
	isReady         bool
	isBuffering     bool
	// otherApp marks the member's current connection as one a session
	// another app's key opened (ConnectOtherApp). It belongs to that
	// connection, not to the seat: it is set and cleared with connection, and
	// only frames sent on that connection leave out the powers such a session
	// is refused. A member holds one connection at a time, and the person's own
	// device asking over REST is never stripped by it.
	otherApp bool
	// correctionCommand is the most recent normal-playing correction sent to
	// this member. It is persisted with the room runtime so another API server
	// does not immediately resend the same correction.
	correctionCommand *TransportCommand
	// waitingCommand is the command this member must finish before resuming.
	waitingCommand *TransportCommand
	// ignoreWait marks a member who is catching up on their own: they are
	// excluded from room-wide readiness barriers and their stalls do not pause
	// the room. It is set when the member misses waitingResumeDeadline or
	// stalls while the room does not wait for them. Reporting ready or
	// attaching again clears it.
	ignoreWait bool
	// lastStallAt is when the member last stalled while the room played,
	// missed a waiting deadline, or started a stream in a playing room. It
	// survives reconnects and recovery so a viewer who keeps stalling cannot
	// pause the room every time.
	lastStallAt time.Time
	// syncingToRoom marks a freshly attached session that has been told the
	// room's position but has not confirmed it yet. Until then the member's
	// state reports describe the stream's starting point, not where the room
	// is, so they are treated as a guest's: corrected, never authoritative.
	// Cleared by a matching state report or the member's transport request.
	syncingToRoom bool
	// lobbyReady is the member's "I'm ready" in the lobby. It is unrelated to
	// isReady, which is the buffering barrier bound to an attached playback
	// session, and it is cleared whenever what the room is about to play
	// changes: staging a different item, starting, or switching modes.
	lobbyReady bool
	// loginSessionID is the login the host's connection was opened with; empty
	// for every other member.
	loginSessionID string
	// lastPingMS is the member's smoothed round-trip time.
	lastPingMS int64
	// driftStrikes counts consecutive state reports beyond
	// guestCorrectionDriftSeconds. It is local to this server's connection.
	driftStrikes int
	// settleUntil is commandSettleWindow past the execute_at of the last
	// command sent to this member. Reports before it may predate the command,
	// unless they name lastSentCommandID as the command they last applied.
	settleUntil       time.Time
	lastSentCommandID string
	// correctedFrom is the position the member reported when its pending
	// correction was sent.
	correctedFrom float64
	// lastSentPaused is whether that command left the member paused, and
	// lastSentAt when it was sent.
	lastSentPaused bool
	lastSentAt     time.Time
	// bestDrift is the smallest out-of-sync drift reported since the last
	// command, used to tell a converging member from a stuck one.
	bestDrift float64
}

// resetForSelection drops everything bound to the previous playback epoch.
// A new selection starts every member afresh, including their stall history.
func (m *memberState) resetForSelection() {
	m.playedInRoom = false
	m.sessionID = ""
	m.isReady = false
	m.isBuffering = false
	m.ignoreWait = false
	m.lastStallAt = time.Time{}
	m.waitingCommand = nil
	m.correctionCommand = nil
	m.lastCommandID = ""
	m.syncingToRoom = false
	m.lobbyReady = false
	m.driftStrikes = 0
	m.settleUntil = time.Time{}
	m.lastSentCommandID = ""
	m.lastSentPaused = false
	m.lastSentAt = time.Time{}
	m.bestDrift = 0
}

type liveRoom struct {
	lastHistoryAt time.Time
	partyRuntime
	advanceTimer       *time.Timer
	advanceWake        time.Time
	operationMu        sync.Mutex
	activeOperations   int
	reconciling        bool
	reconcilePending   bool
	pendingDisconnects map[string]pendingDisconnect
	broadcastState     string
	command            *TransportCommand
	room               Room
	members            map[string]*memberState
	hostCloseTimer     *time.Timer
	waitingTimer       *time.Timer
	// waitingEpoch identifies the current waiting period; deadline callbacks
	// carry the epoch they were armed for so a stale timer cannot act on a
	// newer waiting period.
	waitingEpoch int64
	// bufferingWaitAt is when buffering last paused the room.
	bufferingWaitAt time.Time
	// itemEnd caches the playing file's duration for the reconciler.
	itemEnd itemEnd
	// pausedBeforePending is whether the room was paused before the change
	// pending at its future anchor. Members keep that state until they run it.
	pausedBeforePending bool
}

type snapshotDispatch struct {
	conn    RoomConnection
	payload map[string]any
}

type commandDispatch struct {
	conn      RoomConnection
	payload   map[string]any
	memberKey string
}

type Service struct {
	advanceDisabled     bool
	preparationDisabled bool
	historyScopes       historyScopeResolver
	cancelPreparation   func(context.Context, string, string)
	repo                RoomStore
	suggestions         SuggestionStore
	sessions            RoomSessionLookup
	attempts            interface {
		GetAttempt(context.Context, string) (*playback.AttemptRecordV3, error)
	}
	files             MediaFileLookup
	selectionResolver WatchTogetherSelectionResolver
	profileNames      ProfileNameResolver
	hostDisconnectTTL time.Duration
	now               func() time.Time

	// guestControlPreferences is the host's saved guest-control policy; nil
	// starts every room host-only.
	guestControlPreferences GuestControlPreferences

	// guests stores party guests; nil refuses them. kickGuestStreams runs the
	// sweep that ends their streams at once.
	guests           *GuestStore
	kickGuestStreams func()

	janitorStop chan struct{}

	mu            sync.Mutex
	rooms         map[string]*liveRoom
	clusterBus    cache.EventBus
	clusterCancel context.CancelFunc
	instanceID    string
	clusterMu     sync.Mutex
}

// defaultHostDisconnectTTL is how long a room survives its host's socket going
// away without an explicit leave.
//
// This is not "how long before we assume the host left" — an explicit leave and
// an explicit close both tear the room down immediately, so this timer only
// ever covers a host who has NOT said they are going. At 15s it treated any
// transient drop as a departure: a host who backgrounded the app, walked
// through a tunnel, or simply navigated somewhere the client did not hold the
// socket open lost the room for everybody, mid-conversation, with a
// hostLeftReason nobody could explain.
//
// Two minutes is long enough to survive a reconnect, an app switch, or a
// client that drops the socket while its user browses for something to
// suggest; short enough that a genuinely departed host does not leave a room
// sitting open all evening. The janitor still reaps idle rooms independently.
const defaultHostDisconnectTTL = 2 * time.Minute

func NewService(
	repo RoomStore,
	sessions RoomSessionLookup,
	files MediaFileLookup,
	selectionResolver WatchTogetherSelectionResolver,
	suggestions SuggestionStore,
	profileNames ProfileNameResolver,
) *Service {
	s := &Service{
		advanceDisabled:     !envutil.BoolDefault("SILO_WATCH_PARTY_ADVANCE", true),
		preparationDisabled: !envutil.BoolDefault("SILO_WATCH_PARTY_PREPARATION", true),
		repo:                repo,
		suggestions:         suggestions,
		sessions:            sessions,
		files:               files,
		selectionResolver:   selectionResolver,
		profileNames:        profileNames,
		hostDisconnectTTL:   defaultHostDisconnectTTL,
		now: func() time.Time {
			return time.Now().UTC()
		},
		janitorStop: make(chan struct{}),
		rooms:       make(map[string]*liveRoom),
		instanceID:  uuid.NewString(),
	}
	go s.runJanitor()
	if _, shared := repo.(*Repository); shared {
		go s.runReconciler()
	}
	return s
}

// Close stops the service's background maintenance loop.
func (s *Service) Close() {
	if s == nil || s.janitorStop == nil {
		return
	}
	s.mu.Lock()
	for _, live := range s.rooms {
		live.stopAdvanceTimer()
		s.disarmWaitingDeadlineLocked(live)
		if live.hostCloseTimer != nil {
			live.hostCloseTimer.Stop()
		}
	}
	s.mu.Unlock()
	s.clusterMu.Lock()
	if s.clusterCancel != nil {
		s.clusterCancel()
	}
	s.clusterMu.Unlock()
	select {
	case <-s.janitorStop:
	default:
		close(s.janitorStop)
	}
}

// SetClusterEventBus wires cross-node room state propagation. It is optional
// so in-process users and tests can keep the lightweight constructor.
func (s *Service) SetClusterEventBus(bus cache.EventBus) error {
	if s == nil || bus == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := bus.Subscribe(ctx, cache.ChannelPlayback, func(event cache.Event) { s.handleClusterEvent(event) }); err != nil {
		cancel()
		return err
	}
	s.clusterMu.Lock()
	oldCancel := s.clusterCancel
	s.clusterBus, s.clusterCancel = bus, cancel
	s.clusterMu.Unlock()
	if oldCancel != nil {
		oldCancel()
	}
	return nil
}

func (s *Service) JoinRoom(ctx context.Context, input JoinInput) (*Room, error) {
	if s == nil || s.repo == nil {
		return nil, fmt.Errorf("watch together service unavailable")
	}

	switch {
	case strings.TrimSpace(input.JoinToken) != "":
		return s.loadRoom(ctx, func() (*Room, error) {
			return s.repo.GetRoomByJoinToken(ctx, strings.TrimSpace(input.JoinToken))
		})
	case strings.TrimSpace(input.Code) != "":
		return s.loadRoom(ctx, func() (*Room, error) {
			return s.repo.GetRoomByCode(ctx, strings.TrimSpace(input.Code))
		})
	default:
		return nil, ErrInvalidJoinRequest
	}
}

func (s *Service) GetRoom(ctx context.Context, roomID string) (*Room, error) {
	return s.loadRoom(ctx, func() (*Room, error) {
		return s.repo.GetRoomByID(ctx, roomID)
	})
}

func (s *Service) snapshot(ctx context.Context, roomID string, userID int, profileID string) (Snapshot, error) {
	_, live, err := s.getOrLoadLiveRoom(ctx, roomID)
	if err != nil {
		return Snapshot{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buildSnapshotLocked(live, userID, profileID), nil
}

func (s *Service) connect(
	ctx context.Context,
	roomID string,
	userID int,
	profileID string,
	conn RoomConnection,
	displayName string,
	loginSessionID string,
	otherApp bool,
) (*Registration, Snapshot, error) {
	room, live, err := s.getOrLoadLiveRoom(ctx, roomID)
	if err != nil {
		return nil, Snapshot{}, err
	}

	memberKey := buildMemberKey(userID, profileID)

	s.mu.Lock()
	current := live.members[memberKey]
	if otherApp && memberConnected(current) && current.connection != conn {
		s.mu.Unlock()
		return nil, Snapshot{}, ErrMemberAlreadyConnected
	}
	var previousConn RoomConnection
	if current == nil {
		current = &memberState{userID: userID, profileID: profileID}
		live.members[memberKey] = current
	} else if current.connection != nil && current.connection != conn {
		previousConn = current.connection
	}
	if otherApp {
		// The seat is free (checked above), so whatever stream a previous
		// connection attached is another device's: such a connection starts
		// with none and sees only one it attaches itself.
		current.sessionID = ""
	}
	current.otherApp = otherApp
	joined := !memberConnected(current) && (current.disconnectedAt.IsZero() || s.now().Sub(current.disconnectedAt) > partyLeaveGrace)
	current.partyFeatures = false
	current.preparation = false
	current.playedInRoom = false
	current.connection = conn
	current.connectionID = uuid.NewString()
	current.remoteConnected = false
	current.leaseUntil = s.now().Add(connectionLease)
	current.disconnectedAt = time.Time{}
	current.lastCommandID = ""
	current.correctionCommand = nil
	if live.room.PlaybackState == RoomPlaybackStateWaiting {
		current.isReady = false
	}
	current.displayName = displayName

	if room.HostUserID == userID && room.HostProfileID == profileID {
		current.loginSessionID = loginSessionID
		if live.hostCloseTimer != nil {
			live.hostCloseTimer.Stop()
			live.hostCloseTimer = nil
		}
	}

	if joined && live.room.Phase == RoomPhasePlaying {
		s.activityLocked(ctx, live, current, "joined", 0)
	}
	connectionID := current.connectionID
	snapshot := s.buildSnapshotLocked(live, userID, profileID)
	if otherApp {
		snapshot = snapshot.WithoutSessionPowers()
	}
	dispatches := s.prepareSnapshotDispatchesLocked(live)
	s.mu.Unlock()

	if previousConn != nil {
		afterRoomCommit(ctx, func() { closeReplacedConnection(previousConn) })
	}
	s.sendDispatches(ctx, dispatches)
	return &Registration{roomID: roomID, memberKey: memberKey, connection: conn, connectionID: connectionID}, snapshot, nil
}

func (s *Service) disconnect(ctx context.Context, reg *Registration, explicitLeave bool) {
	if s == nil || reg == nil {
		return
	}

	s.mu.Lock()
	live := s.rooms[reg.roomID]
	if live == nil {
		s.mu.Unlock()
		return
	}

	member := live.members[reg.memberKey]
	if member == nil || (reg.connectionID != "" && member.connectionID != reg.connectionID) ||
		(reg.connectionID == "" && member.connection != reg.connection) {
		s.mu.Unlock()
		return
	}

	isHost := member.userID == live.room.HostUserID && member.profileID == live.room.HostProfileID
	member.connection = nil
	member.otherApp = false
	member.remoteConnected = false
	member.disconnectedAt = s.now()
	if live.room.Phase == RoomPhasePlaying {
		s.departureLocked(ctx, live, member, explicitLeave)
	}
	if explicitLeave {
		delete(live.members, reg.memberKey)
	}

	if isHost {
		if explicitLeave {
			s.mu.Unlock()
			_ = s.closeRoom(ctx, reg.roomID, member.userID, member.profileID)
			return
		}
		if live.hostCloseTimer != nil {
			live.hostCloseTimer.Stop()
		}
		// Shared rooms expire from persisted presence. Local timer changes
		// cannot be rolled back with a failed reconnect or close transaction.
		if _, shared := s.repo.(*Repository); !shared {
			roomID := reg.roomID
			hostUserID := live.room.HostUserID
			hostProfileID := live.room.HostProfileID
			live.hostCloseTimer = time.AfterFunc(s.hostDisconnectTTL, func() {
				s.closeIfHostStillDisconnected(roomID, hostUserID, hostProfileID)
			})
		}
	}

	// Losing the host interrupts automatic advancement even if the
	// replacement socket arrives before the next reconciliation.
	if isHost && live.UpNext != nil {
		s.mu.Unlock()
		_, _ = s.stopPlaybackOnce(ctx, reg.roomID, member.userID, member.profileID)
		return
	}
	// A departing member may have been the last participant the room was
	// waiting on; re-evaluate readiness so the others aren't stuck.
	dispatches, commandDispatches := s.maybeResumeFromWaitingLocked(ctx, live, false)
	if dispatches == nil {
		dispatches = s.prepareSnapshotDispatchesLocked(live)
	}
	s.mu.Unlock()
	s.sendDispatches(ctx, dispatches)
	s.sendCommandDispatches(ctx, commandDispatches)
}

func (s *Service) attachSessionForConnection(
	ctx context.Context,
	reg *Registration,
	userID int,
	profileID string,
	sessionID string,
	session *roomPlaybackSession,
	file *models.MediaFile,
) (Snapshot, error) {
	if reg == nil {
		return Snapshot{}, ErrRoomForbidden
	}

	room, live, err := s.getOrLoadLiveRoom(ctx, reg.roomID)
	if err != nil {
		return Snapshot{}, err
	}

	if err := validateSessionContent(room, session, file); err != nil {
		return Snapshot{}, err
	}

	s.mu.Lock()
	member := live.members[reg.memberKey]
	if member == nil || member.connection == nil || member.connection != reg.connection {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomForbidden
	}
	if !session.matchesTransition(live, member) {
		s.mu.Unlock()
		return Snapshot{}, ErrSessionMismatch
	}
	member.correctionCommand = nil
	reattaching := member.sessionID == sessionID
	member.ignoreWait = false
	if !reattaching {
		member.playedInRoom = false
		member.sessionID = sessionID
		member.isReady = false
		// The room resumes without waiting for a party guest, so one who is
		// still loading then has not fallen behind.
		member.isBuffering = live.room.Phase == RoomPhasePlaying && live.room.PlaybackState == RoomPlaybackStateWaiting && !member.isPartyGuest()
		member.syncingToRoom = false
	}

	var commandDispatches []commandDispatch
	if live.room.Phase == RoomPhasePlaying {
		// A late joiner or replacement stream starts behind a room that keeps
		// playing. Its startup stall counts as its stall, so one viewer
		// starting a stream never pauses the others; it still takes part in
		// the room's explicit seeks.
		if !reattaching && live.room.PlaybackState == RoomPlaybackStatePlaying && s.othersWatchingLocked(live, member) {
			member.lastStallAt = s.now()
		}
		// The (re)joiner is told where the room is. Until they confirm, their
		// stream position is the file's start, not the room's; the host in
		// particular must not drag the anchor back there.
		commandDispatches = s.syncMemberToRoomLocked(live, sessionID)
		member.syncingToRoom = len(commandDispatches) > 0
	}

	snapshot := s.buildSnapshotLocked(live, userID, profileID)
	dispatches := s.prepareSnapshotDispatchesLocked(live)
	roomID := live.room.ID
	s.mu.Unlock()

	for _, dispatch := range commandDispatches {
		slog.DebugContext(ctx, "watch together sync queued",
			append(memberCommandLogAttrs(roomID, userID, dispatch), "trigger", "attach", "reattaching", reattaching)...)
	}
	s.sendDispatches(ctx, dispatches)
	s.sendCommandDispatches(ctx, commandDispatches)
	return snapshot, nil
}

func (s *Service) handleTransportRequestForConnection(
	ctx context.Context,
	reg *Registration,
	userID int,
	profileID string,
	request TransportRequest,
) (Snapshot, error) {
	if reg == nil {
		return Snapshot{}, ErrRoomForbidden
	}
	if request.PositionSeconds != nil && !validPosition(*request.PositionSeconds) {
		return Snapshot{}, ErrInvalidPosition
	}

	_, live, err := s.getOrLoadLiveRoom(ctx, reg.roomID)
	if err != nil {
		return Snapshot{}, err
	}

	s.mu.Lock()
	member := live.members[reg.memberKey]
	if member == nil || member.connection == nil || member.connection != reg.connection || member.sessionID == "" {
		s.mu.Unlock()
		return Snapshot{}, ErrConnectionNotAttached
	}
	if err := s.ensureTransportAllowedLocked(live, userID, profileID, request.Action); err != nil {
		s.mu.Unlock()
		return Snapshot{}, err
	}
	// An explicit transport request is the member's intent, which supersedes
	// any pending sync to the room's position.
	member.syncingToRoom = false
	if s.repeatsWaitingSeekLocked(live, request) {
		snapshot := s.buildSnapshotLocked(live, userID, profileID)
		s.mu.Unlock()
		return snapshot, nil
	}
	waiting := live.room.PlaybackState == RoomPlaybackStateWaiting

	// Every command carries the room's position at its execute_at, and the
	// anchor is taken there too, so the room's model and the members it
	// schedules agree. Anchoring at now while members start at now plus the
	// lead left every member that lead behind the model.
	now := s.now()
	executeAt := s.nextExecuteAtLocked(live, now)
	position := expectedPosition(live.room, executeAt)
	// A limited guest's local playhead can lag behind the group. Their
	// play and pause requests must follow the room timeline.
	if request.PositionSeconds != nil && (member.userID == live.room.HostUserID && member.profileID == live.room.HostProfileID || live.GuestsCanSeek) {
		position = math.Max(0, *request.PositionSeconds)
		// A play or pause carries where the requester was when it pressed;
		// a requester that was playing runs on until the command executes. A
		// seek target is absolute.
		if request.Action != TransportActionSeek && requesterPlayingLocked(live, now) {
			position += executeAt.Sub(now).Seconds()
		}
	}

	live.notePendingChangeLocked(now)
	live.room.AnchorPositionSeconds = position
	live.room.AnchorUpdatedAt = executeAt
	var commandDispatches []commandDispatch
	switch request.Action {
	case TransportActionPlay:
		live.room.ResumeOnReady = true
		live.room.IsPaused = false
		live.room.PlaybackState = RoomPlaybackStatePlaying
		s.disarmWaitingDeadlineLocked(live)
		commandDispatches = s.transportCommandDispatchesLocked(
			live,
			TransportActionPlay,
			position,
			executeAt,
		)
	case TransportActionPause:
		live.room.ResumeOnReady = false
		live.room.IsPaused = true
		live.room.PlaybackState = RoomPlaybackStatePaused
		s.disarmWaitingDeadlineLocked(live)
		commandDispatches = s.transportCommandDispatchesLocked(
			live,
			TransportActionPause,
			position,
			executeAt,
		)
	case TransportActionSeek:
		// During an open barrier the requester is paused by the barrier, not
		// by choice, so a further seek keeps whether the room resumes.
		if !waiting {
			live.room.ResumeOnReady = !request.IsPaused
		}
		live.room.IsPaused = true
		live.room.PlaybackState = RoomPlaybackStateWaiting
		s.resetMemberReadinessLocked(live, false)
		s.armWaitingDeadlineLocked(live)
		commandDispatches = s.transportCommandDispatchesLocked(
			live,
			TransportActionSeek,
			position,
			executeAt,
		)
	default:
		s.mu.Unlock()
		return Snapshot{}, ErrTransportNotAllowed
	}
	conflict, updateErr := s.persistAnchorLocked(ctx, live)
	if updateErr != nil {
		s.mu.Unlock()
		return Snapshot{}, updateErr
	}
	if conflict {
		snapshot := s.buildSnapshotLocked(live, userID, profileID)
		s.mu.Unlock()
		return snapshot, nil
	}
	snapshot := s.buildSnapshotLocked(live, userID, profileID)
	dispatches := s.prepareSnapshotDispatchesLocked(live)
	live.ExplicitHold = request.Action == TransportActionPause || (request.Action == TransportActionSeek && !live.room.ResumeOnReady)
	action := string(request.Action)
	if request.Action == TransportActionSeek && (request.Intent == "skip_intro" || request.Intent == "skip_recap") {
		action = request.Intent
	}
	s.activityLocked(ctx, live, member, action, position)
	s.mu.Unlock()
	s.sendDispatches(ctx, dispatches)
	s.sendCommandDispatches(ctx, commandDispatches)
	return snapshot, nil
}

func (s *Service) handleStateReportForConnection(
	ctx context.Context,
	reg *Registration,
	userID int,
	profileID string,
	report StateReport,
) (Snapshot, error) {
	if reg == nil {
		return Snapshot{}, ErrRoomForbidden
	}
	if !validPosition(report.PositionSeconds) {
		return Snapshot{}, ErrInvalidPosition
	}

	_, live, err := s.getOrLoadLiveRoom(ctx, reg.roomID)
	if err != nil {
		return Snapshot{}, err
	}

	var dispatches []snapshotDispatch
	var correctionDispatches, hostCommandDispatches []commandDispatch

	s.mu.Lock()
	member := live.members[reg.memberKey]
	if member == nil || member.connection == nil || member.connection != reg.connection {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomForbidden
	}
	if member.sessionID == "" || member.sessionID != report.SessionID {
		s.mu.Unlock()
		return Snapshot{}, ErrConnectionNotAttached
	}

	// While a seek or buffering barrier is pending, element positions may
	// still describe the old stream. Keep the waiting anchor authoritative:
	// host reports must not undo the seek, and guest corrections must not
	// supersede the transport command that is still loading. A report that
	// carries is_ready is the periodic form of the ready message, so a lost
	// or rejected acknowledgement heals on the next tick.
	if live.room.PlaybackState == RoomPlaybackStateWaiting {
		if !report.IsReady || !s.acceptReadyLocked(ctx, live, member, userID, profileID, report) {
			snapshot := s.buildSnapshotLocked(live, userID, profileID)
			s.mu.Unlock()
			return snapshot, nil
		}
		return s.finishReadyLocked(ctx, live, member, userID, profileID)
	}

	isHost := userID == live.room.HostUserID && profileID == live.room.HostProfileID
	memberIsHost := isHost
	now := s.now()
	expected := expectedPosition(live.room, now)
	pauseMismatch := report.IsPaused != live.room.IsPaused
	drift := math.Abs(report.PositionSeconds - expected)
	// A member whose report matches the room is ready, whether it just joined,
	// is catching up, or is still marked buffering. Clients acknowledge
	// recovery with ready; this keeps one that never does, and a late joiner
	// that was never asked to, from staying unready. Stall history is kept.
	caughtUp := (!member.isReady || member.isBuffering || member.ignoreWait) && !pauseMismatch && drift <= readySeekToleranceSeconds
	if caughtUp {
		member.isBuffering = false
		member.ignoreWait = false
		member.isReady = true
	}
	// A host who has just (re)attached and not yet reached the room's
	// position is reporting the stream's start, not a decision. Anchoring
	// there would rewind everyone; correct the host like a guest instead. The
	// first report that matches the room ends the sync.
	// A host that names the sync it was sent and plays as the sync said,
	// inside the host band, has run it; it may still be closing the rest by
	// rate, and its pause or resume is a decision again. Naming the sync is
	// not enough: a player whose play was refused (a browser blocking
	// autoplay after a reload) or whose correction never loaded names it
	// too, and its report would pause or rewind everyone.
	if isHost && member.syncingToRoom {
		ranSync := report.CommandID != "" && report.CommandID == member.lastSentCommandID &&
			report.IsPaused == member.lastSentPaused && drift <= hostAuthorityDriftSeconds
		if ranSync || (!pauseMismatch && drift <= 1.5) {
			member.syncingToRoom = false
		} else {
			isHost = false
		}
	}
	// A host who is buffering or catching up reports a stalled stream, and a
	// host inside the catch-up band has only drifted. Neither is a decision
	// the room should follow.
	if isHost && (member.ignoreWait || member.isBuffering || (!pauseMismatch && drift <= hostAuthorityDriftSeconds)) {
		isHost = false
	}
	// A stalled stream cannot apply a target; recovery is acknowledged with
	// ready, which sends a fresh one.
	holdCorrection := member.isBuffering && now.Sub(member.lastStallAt) < bufferingCorrectionHold
	// A report sent before this member's latest command executed, or just
	// after, can still describe the state that command replaces: neither a
	// drift to correct nor, from the host, a decision.
	settling := s.commandSettlingLocked(live, member, report, now)
	// A paused preload or mere attachment does not count as a viewer.
	if !settling && !report.IsPaused && report.PositionSeconds > 0 && drift <= readySeekToleranceSeconds &&
		live.room.PlaybackState == RoomPlaybackStatePlaying && !now.Before(live.room.AnchorUpdatedAt) {
		member.playedInRoom = true
	}
	if settling {
		isHost = false
	}

	snapshot := s.buildSnapshotLocked(live, userID, profileID)
	if isHost {
		member.driftStrikes = 0
		// The host's report becomes the room command, which members run at
		// executeAt; a playing host is that much further on by then.
		executeAt := s.nextExecuteAtLocked(live, now)
		position := math.Max(0, report.PositionSeconds)
		if !report.IsPaused {
			// A native resume supersedes an earlier transport pause. A paused
			// report alone may be the player's last frame at natural end.
			live.ExplicitHold = false
			position += executeAt.Sub(now).Seconds()
		}
		live.notePendingChangeLocked(now)
		live.room.AnchorPositionSeconds = position
		live.room.IsPaused = report.IsPaused
		// A host that pauses or resumes from the system controls reports the
		// change instead of requesting it. Corrections, re-attaches, and
		// buffering barriers read PlaybackState and ResumeOnReady, so move them
		// with IsPaused, as a transport request does; otherwise a paused room
		// keeps telling members to play.
		if live.room.Phase == RoomPhasePlaying {
			live.room.ResumeOnReady = !report.IsPaused
			live.room.PlaybackState = RoomPlaybackStatePlaying
			if report.IsPaused {
				live.room.PlaybackState = RoomPlaybackStatePaused
			}
		}
		live.room.AnchorUpdatedAt = executeAt
		conflict, updateErr := s.persistAnchorLocked(ctx, live)
		if updateErr != nil {
			s.mu.Unlock()
			return Snapshot{}, updateErr
		}
		snapshot = s.buildSnapshotLocked(live, userID, profileID)
		if conflict {
			s.clearCorrectionCommandsLocked(live)
			s.mu.Unlock()
			return snapshot, nil
		}
		s.clearCorrectionCommandsLocked(live)
		// The report is the room's transport decision, so issue it as the room
		// command, as a play or pause request would. Members here get it now,
		// members on other servers through the reconciler, and an earlier
		// command can no longer be replayed after a socket renewal.
		if live.room.Phase == RoomPhasePlaying {
			action := TransportActionPause
			if live.room.PlaybackState == RoomPlaybackStatePlaying {
				action = TransportActionPlay
			}
			hostCommandDispatches = s.transportCommandDispatchesLocked(
				live,
				action,
				live.room.AnchorPositionSeconds,
				executeAt,
			)
		}
		dispatches = s.prepareSnapshotDispatchesLocked(live)
	} else if holdCorrection {
		member.driftStrikes = 0
		member.correctionCommand = nil
	} else if settling {
		// Keep the pending correction, so its retry spacing still holds.
	} else if !pauseMismatch && drift <= guestCorrectionDriftSeconds {
		member.driftStrikes = 0
		member.bestDrift = 0
		member.correctionCommand = nil
	} else if !pauseMismatch && !live.room.IsPaused && drift <= convergingDriftSeconds &&
		(member.bestDrift == 0 || drift < member.bestDrift-convergingProgressSeconds) {
		// Closer than its best since its last command (the first report after
		// a command sets that best): the member is converging by rate, so it is
		// left to it. A member of a paused room cannot converge by rate.
		member.bestDrift = drift
		member.driftStrikes = 0
	} else if live.room.IsPaused && !pauseMismatch && member.correctionCommand != nil &&
		math.Abs(report.PositionSeconds-member.correctedFrom) < stuckCorrectionSeconds &&
		!correctionOlderThan(member.correctionCommand, now, stuckCorrectionRetry) {
		// Paused where its last correction found it: it cannot apply one.
		member.driftStrikes = 0
	} else if member.driftStrikes++; pauseMismatch || member.driftStrikes >= guestCorrectionStrikes {
		executeAt := s.nextExecuteAtLocked(live, now)
		command := TransportCommand{
			CommandID:         uuid.NewString(),
			SessionID:         report.SessionID,
			SelectionRevision: live.room.SelectionRevision,
			Action: func() TransportAction {
				if live.room.PlaybackState == RoomPlaybackStatePlaying {
					return TransportActionPlay
				}
				return TransportActionPause
			}(),
			// The room's position when the member runs it, as for every command.
			PositionSeconds: math.Max(0, expectedPosition(live.room, executeAt)),
			ExecuteAt:       executeAt.UTC().Format(time.RFC3339Nano),
			IssuedAt:        now.UTC().Format(time.RFC3339Nano),
			PlaybackState:   live.room.PlaybackState,
		}
		if !correctionCommandPending(member, command, now) {
			member.correctionCommand = &command
			member.correctedFrom = report.PositionSeconds
			correctionDispatches = s.targetedCommandDispatchesLocked(live, report.SessionID, command)
		}
	}
	if caughtUp && dispatches == nil {
		dispatches = s.prepareSnapshotDispatchesLocked(live)
	}
	roomID := live.room.ID
	s.mu.Unlock()
	s.sendDispatches(ctx, dispatches)
	if isHost {
		s.sendCommandDispatches(ctx, hostCommandDispatches)
		return snapshot, nil
	}

	for _, dispatch := range correctionDispatches {
		slog.DebugContext(ctx, "watch together correction queued",
			append(memberCommandLogAttrs(roomID, userID, dispatch),
				"host", memberIsHost, "reported_position_seconds", report.PositionSeconds,
				"drift_seconds", drift, "pause_mismatch", pauseMismatch)...)
	}
	if len(correctionDispatches) > 0 {
		s.sendCommandDispatches(ctx, correctionDispatches)
	}

	return snapshot, nil
}

// handleLobbyReadyForConnection records a member's lobby "I'm ready". It is
// advisory: the host may start regardless, and the flag is dropped the moment
// what the room is about to play changes. The flag rides in the shared room
// runtime like the rest of member state, so every API server sees it.
func (s *Service) handleLobbyReadyForConnection(
	ctx context.Context,
	reg *Registration,
	userID int,
	profileID string,
	ready bool,
) (Snapshot, error) {
	if reg == nil {
		return Snapshot{}, ErrRoomForbidden
	}

	_, live, err := s.getOrLoadLiveRoom(ctx, reg.roomID)
	if err != nil {
		return Snapshot{}, err
	}

	s.mu.Lock()
	member := live.members[reg.memberKey]
	if member == nil || member.connection == nil || member.connection != reg.connection {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomForbidden
	}
	if live.room.Phase == RoomPhaseEnded {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomClosed
	}
	if live.room.Phase != RoomPhaseLobby {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomNotInLobby
	}
	if member.lobbyReady == ready {
		snapshot := s.buildSnapshotLocked(live, userID, profileID)
		s.mu.Unlock()
		return snapshot, nil
	}
	member.lobbyReady = ready
	snapshot := s.buildSnapshotLocked(live, userID, profileID)
	dispatches := s.prepareSnapshotDispatchesLocked(live)
	s.mu.Unlock()

	s.sendDispatches(ctx, dispatches)
	return snapshot, nil
}

func (s *Service) handleReadyForConnection(
	ctx context.Context,
	reg *Registration,
	userID int,
	profileID string,
	report StateReport,
) (Snapshot, error) {
	if reg == nil {
		return Snapshot{}, ErrRoomForbidden
	}
	if !validPosition(report.PositionSeconds) {
		return Snapshot{}, ErrInvalidPosition
	}

	_, live, err := s.getOrLoadLiveRoom(ctx, reg.roomID)
	if err != nil {
		return Snapshot{}, err
	}

	s.mu.Lock()
	member := live.members[reg.memberKey]
	if member == nil || member.connection == nil || member.connection != reg.connection {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomForbidden
	}
	if member.sessionID == "" || member.sessionID != report.SessionID {
		s.mu.Unlock()
		return Snapshot{}, ErrConnectionNotAttached
	}

	if live.room.PlaybackState == RoomPlaybackStateWaiting &&
		!s.acceptReadyLocked(ctx, live, member, userID, profileID, report) {
		snapshot := s.buildSnapshotLocked(live, userID, profileID)
		s.mu.Unlock()
		return snapshot, nil
	}
	// With nobody else watching, the room ran on without an audience while
	// this viewer caught up. Resume from where the viewer is rather than
	// skipping what they have not seen.
	if live.room.PlaybackState != RoomPlaybackStateWaiting && member.ignoreWait && !member.isPartyGuest() && !s.othersWatchingLocked(live, member) {
		live.room.AnchorPositionSeconds = math.Max(0, report.PositionSeconds)
		live.room.AnchorUpdatedAt = s.now()
		if _, err := s.persistAnchorLocked(ctx, live); err != nil {
			s.mu.Unlock()
			return Snapshot{}, err
		}
	}
	return s.finishReadyLocked(ctx, live, member, userID, profileID)
}

// acceptReadyLocked validates a readiness report against the member's waiting
// command. Guests must reach a seek destination within readySeekToleranceSeconds
// so the stream being replaced cannot satisfy the seek. The host is the
// authority on position: within hostReadySeekToleranceSeconds the host's actual
// position becomes the room anchor, so a rebuilt stream that lands short of the
// target resumes from where the host really is instead of waiting out the
// deadline. It returns false, with no state change, when the report is stale
// or the destination has not arrived. Must be called with s.mu held.
func (s *Service) acceptReadyLocked(
	ctx context.Context,
	live *liveRoom,
	member *memberState,
	userID int,
	profileID string,
	report StateReport,
) bool {
	command := member.waitingCommand
	if live.UpNext != nil && (command == nil || report.CommandID == "" || !report.IsPaused ||
		math.Abs(report.PositionSeconds-live.room.AnchorPositionSeconds) > readySeekToleranceSeconds) {
		return false
	}
	if report.CommandID != "" && (command == nil || report.CommandID != command.CommandID) {
		return false
	}
	if command == nil || command.Action != TransportActionSeek {
		return true
	}
	delta := math.Abs(report.PositionSeconds - command.PositionSeconds)
	isHost := userID == live.room.HostUserID && profileID == live.room.HostProfileID
	if !isHost {
		// The member's own seek after a stall (moveStalledMemberLocked), which
		// its client confirms it ran by naming it.
		if isStallSeekLocked(live, command) && report.CommandID == command.CommandID {
			return delta <= stallSeekToleranceSeconds
		}
		return delta <= readySeekToleranceSeconds
	}
	if delta > hostReadySeekToleranceSeconds {
		return false
	}
	if delta > readySeekToleranceSeconds {
		live.room.AnchorPositionSeconds = math.Max(0, report.PositionSeconds)
		live.room.AnchorUpdatedAt = s.now()
		if _, err := s.persistAnchorLocked(ctx, live); err != nil {
			return false
		}
		// A lost race reloaded live.room from the winning row; readiness is
		// still recorded against whatever that row says.
	}
	return true
}

// finishReadyLocked records the member as ready, resumes the room when every
// participant is, and sends the resulting snapshots and commands. A member
// recovering while the room plays receives the room's current position; its
// stall cooldown is kept, so recovering does not let it pause the room again
// straight away. It must be called with s.mu held and releases it.
func (s *Service) finishReadyLocked(
	ctx context.Context,
	live *liveRoom,
	member *memberState,
	userID int,
	profileID string,
) (Snapshot, error) {
	member.isReady = true
	member.isBuffering = false
	member.ignoreWait = false

	// Past the deadline, the first viewer to become ready resumes the room.
	var dispatches []snapshotDispatch
	var commandDispatches []commandDispatch
	if !member.isPartyGuest() {
		force := s.skipUnreadyMembersLocked(live, s.now())
		dispatches, commandDispatches = s.maybeResumeFromWaitingLocked(ctx, live, force)
	}
	syncToRoom := len(commandDispatches) == 0 && live.room.Phase == RoomPhasePlaying && live.room.PlaybackState == RoomPlaybackStatePlaying
	if syncToRoom {
		commandDispatches = s.syncMemberToRoomLocked(live, member.sessionID)
		// Until the member reaches that position its reports describe where
		// it recovered, not a decision; a host must not rewind the room there.
		member.syncingToRoom = len(commandDispatches) > 0
	}
	snapshot := s.buildSnapshotLocked(live, userID, profileID)
	if dispatches == nil {
		dispatches = s.prepareSnapshotDispatchesLocked(live)
	}
	roomID := live.room.ID
	s.mu.Unlock()

	if syncToRoom {
		for _, dispatch := range commandDispatches {
			slog.DebugContext(ctx, "watch together sync queued",
				append(memberCommandLogAttrs(roomID, userID, dispatch), "trigger", "ready")...)
		}
	}
	s.sendDispatches(ctx, dispatches)
	s.sendCommandDispatches(ctx, commandDispatches)
	return snapshot, nil
}

func (s *Service) handleBufferingForConnection(
	ctx context.Context,
	reg *Registration,
	userID int,
	profileID string,
	report StateReport,
) (Snapshot, error) {
	if reg == nil {
		return Snapshot{}, ErrRoomForbidden
	}
	if !validPosition(report.PositionSeconds) {
		return Snapshot{}, ErrInvalidPosition
	}

	_, live, err := s.getOrLoadLiveRoom(ctx, reg.roomID)
	if err != nil {
		return Snapshot{}, err
	}

	var dispatches []snapshotDispatch
	var commandDispatches []commandDispatch

	s.mu.Lock()
	member := live.members[reg.memberKey]
	if member == nil || member.connection == nil || member.connection != reg.connection {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomForbidden
	}
	if member.sessionID == "" || member.sessionID != report.SessionID {
		s.mu.Unlock()
		return Snapshot{}, ErrConnectionNotAttached
	}

	// A browser can emit waiting/stalled after applying pause. A paused room
	// needs no buffering barrier; a delayed report must not reopen one.
	if live.room.PlaybackState == RoomPlaybackStatePaused {
		snapshot := s.buildSnapshotLocked(live, userID, profileID)
		s.mu.Unlock()
		return snapshot, nil
	}

	member.isBuffering = true
	member.isReady = false
	if live.room.Phase != RoomPhasePlaying {
		snapshot := s.buildSnapshotLocked(live, userID, profileID)
		s.mu.Unlock()
		return snapshot, nil
	}

	if member.isPartyGuest() {
		// The room never waits for a party guest; they catch up on their own.
		member.ignoreWait = true
		member.lastStallAt = s.now()
		member.correctionCommand = nil
	} else if live.room.PlaybackState != RoomPlaybackStateWaiting {
		now := s.now()
		alone := !s.othersWatchingLocked(live, member)
		pauseRoom := alone || s.bufferingMayPauseRoomLocked(live, member, now)
		member.lastStallAt = now
		if alone {
			// Waiting for a lone viewer costs nobody; letting the room run on
			// would only skip what they have not seen.
			member.ignoreWait = false
		}
		if !pauseRoom {
			// The room keeps playing. This member catches up on its own and
			// acknowledges recovery with ready.
			member.ignoreWait = true
			member.correctionCommand = nil
			snapshot := s.buildSnapshotLocked(live, userID, profileID)
			dispatches = s.prepareSnapshotDispatchesLocked(live)
			s.mu.Unlock()
			s.sendDispatches(ctx, dispatches)
			return snapshot, nil
		}
		// Everyone else pauses where the room is when the command runs and
		// waits there; only a stalled guest moves, forward to that point.
		// Rewinding the room to the stalled guest replayed up to
		// maxBufferingAnchorDriftSeconds for every other viewer.
		executeAt := s.nextExecuteAtLocked(live, now)
		position := math.Max(0, expectedPosition(live.room, executeAt))
		// The room resumes from where the stalled viewer is, within a bound,
		// when nobody else is watching, so it skips nothing they have not
		// seen, and when the host stalls: the host's ready re-anchors the
		// room wherever its reloaded stream lands, so moving the host forward
		// would only rewind everyone else afterwards.
		isHost := userID == live.room.HostUserID && profileID == live.room.HostProfileID
		resumeFromStall := alone || isHost
		if resumeFromStall {
			// The bound is measured where the room is now; position already
			// runs on to executeAt, which would narrow it by the lead.
			if reported := math.Max(0, report.PositionSeconds); math.Abs(reported-expectedPosition(live.room, now)) <= maxBufferingAnchorDriftSeconds {
				position = reported
			}
		}
		commandDispatches, _ = s.enterWaitingLocked(
			live,
			position,
			live.room.PlaybackState == RoomPlaybackStatePlaying || live.room.ResumeOnReady,
			executeAt,
		)
		if !resumeFromStall {
			commandDispatches = s.moveStalledMemberLocked(live, reg.memberKey, commandDispatches, now, executeAt)
		}
		conflict, updateErr := s.persistAnchorLocked(ctx, live)
		if updateErr != nil {
			s.mu.Unlock()
			return Snapshot{}, updateErr
		}
		if conflict {
			snapshot := s.buildSnapshotLocked(live, userID, profileID)
			s.mu.Unlock()
			return snapshot, nil
		}
		if !alone {
			live.bufferingWaitAt = now
		}
	}

	snapshot := s.buildSnapshotLocked(live, userID, profileID)
	dispatches = s.prepareSnapshotDispatchesLocked(live)
	s.mu.Unlock()

	s.sendDispatches(ctx, dispatches)
	s.sendCommandDispatches(ctx, commandDispatches)
	return snapshot, nil
}

// moveStalledMemberLocked replaces the stalled member's room pause with a seek
// to the room's waiting position, so the barrier waits for it to arrive there
// (acceptReadyLocked holds a seek to its tolerance) while everyone else stays
// put. Must be called with s.mu held.
func (s *Service) moveStalledMemberLocked(
	live *liveRoom,
	memberKey string,
	dispatches []commandDispatch,
	now, executeAt time.Time,
) []commandDispatch {
	member := live.members[memberKey]
	if member == nil || member.sessionID == "" {
		return dispatches
	}
	kept := dispatches[:0]
	for _, dispatch := range dispatches {
		if dispatch.memberKey != memberKey {
			kept = append(kept, dispatch)
		}
	}
	issuedAt := now.UTC().Format(time.RFC3339Nano)
	if live.command != nil {
		// Shares the wait's issue time, which marks it as this wait's command
		// for the member (see waitingCommandForLocked).
		issuedAt = live.command.IssuedAt
	}
	return append(kept, s.targetedCommandDispatchesLocked(live, member.sessionID, TransportCommand{
		CommandID:         uuid.NewString(),
		SelectionRevision: live.room.SelectionRevision,
		Action:            TransportActionSeek,
		PositionSeconds:   live.room.AnchorPositionSeconds,
		ExecuteAt:         executeAt.UTC().Format(time.RFC3339Nano),
		IssuedAt:          issuedAt,
		PlaybackState:     RoomPlaybackStateWaiting,
	})...)
}

// waitingCommandForLocked returns the command a member must finish before the
// waiting room resumes: the room's, or the seek a stalled member was sent for
// this same wait. Must be called with s.mu held.
func (s *Service) waitingCommandForLocked(live *liveRoom, sessionID string) *TransportCommand {
	if live.command == nil {
		return nil
	}
	for _, member := range live.members {
		if member != nil && member.sessionID == sessionID && isStallSeekLocked(live, member.waitingCommand) {
			return member.waitingCommand
		}
	}
	return live.command
}

// isStallSeekLocked reports whether command is the seek a stalled member was
// sent for the room's current wait. Only a stall wait sends one: the room is
// waiting on a pause, and the seek shares that pause's issue time. Any other
// room command, including the resume that ends the wait, is every member's.
// Must be called with s.mu held.
func isStallSeekLocked(live *liveRoom, command *TransportCommand) bool {
	room := live.command
	return command != nil && room != nil &&
		live.room.PlaybackState == RoomPlaybackStateWaiting && room.Action == TransportActionPause &&
		command.Action == TransportActionSeek && command.CommandID != room.CommandID &&
		command.SelectionRevision == room.SelectionRevision && command.IssuedAt == room.IssuedAt
}

// bufferingMayPauseRoomLocked reports whether a member's stall while the room
// plays should pause everyone. The room waits for a viewer once: not while
// they are already catching up, not again until they have played
// memberStallCooldown without stalling, and not within bufferingWaitSpacing of
// the last buffering pause. Must be called with s.mu held.
func (s *Service) bufferingMayPauseRoomLocked(live *liveRoom, member *memberState, now time.Time) bool {
	if member.ignoreWait {
		return false
	}
	if !member.lastStallAt.IsZero() && now.Sub(member.lastStallAt) < memberStallCooldown {
		return false
	}
	return live.bufferingWaitAt.IsZero() || now.Sub(live.bufferingWaitAt) >= bufferingWaitSpacing
}

// countsForRoom reports whether the member's playback counts when the room
// decides to wait, resume or move: connected, with playback attached, and not a
// party guest.
func countsForRoom(member *memberState) bool {
	return memberConnected(member) && member.sessionID != "" && !member.isPartyGuest()
}

// othersWatchingLocked reports whether anyone besides member and party guests
// has playback attached, whether or not they are catching up. Must be called with s.mu held.
func (s *Service) othersWatchingLocked(live *liveRoom, member *memberState) bool {
	for _, other := range live.members {
		if other != member && countsForRoom(other) {
			return true
		}
	}
	return false
}

// skipUnreadyMembersLocked lets a waiting room that has passed its deadline
// resume without the members that are still not ready, and reports whether it
// may. They catch up on their own and, like any viewer who stalls, cannot
// pause the room again until their stall cooldown passes. While nobody is
// ready the room keeps waiting: running it without an audience would only
// skip content for everyone, including a viewer watching alone. Must be called
// with s.mu held.
func (s *Service) skipUnreadyMembersLocked(live *liveRoom, now time.Time) bool {
	if live.UpNext != nil || !waitingDeadlineReached(live, now) {
		return false
	}
	anyReady := false
	for _, member := range live.members {
		if countsForRoom(member) && member.isReady {
			anyReady = true
			break
		}
	}
	if !anyReady {
		return false
	}
	for _, member := range live.members {
		if !countsForRoom(member) || member.isReady {
			continue
		}
		member.ignoreWait = true
		member.lastStallAt = now
	}
	return true
}

func (s *Service) HandlePingForConnection(
	_ context.Context,
	reg *Registration,
	userID int,
	profileID string,
	pingMS int64,
) error {
	if reg == nil {
		return ErrRoomForbidden
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	live := s.rooms[reg.roomID]
	if live == nil {
		return ErrRoomNotFound
	}
	member := live.members[buildMemberKey(userID, profileID)]
	if member == nil || member.connection == nil || member.connection != reg.connection {
		return ErrRoomForbidden
	}
	if pingMS > 0 {
		if maxMS := maxTransportLead.Milliseconds(); pingMS > maxMS {
			pingMS = maxMS
		}
		// Queueing only ever adds delay, so a faster round trip is the better
		// measurement and is taken at once; a slower one moves the estimate
		// gradually.
		if member.lastPingMS > 0 && pingMS > member.lastPingMS {
			pingMS = int64(math.Round(float64(member.lastPingMS)*(1-pingSmoothingWeight) + float64(pingMS)*pingSmoothingWeight))
		}
		member.lastPingMS = pingMS
	}
	return nil
}

func (s *Service) updatePolicy(
	ctx context.Context,
	roomID string,
	userID int,
	profileID string,
	policy GuestControlPolicy,
	guestsCanSeek bool,
) (Snapshot, error) {
	if policy != GuestControlPolicyHostOnly && policy != GuestControlPolicyGuestPlayPause {
		return Snapshot{}, ErrTransportNotAllowed
	}

	_, live, err := s.getOrLoadLiveRoom(ctx, roomID)
	if err != nil {
		return Snapshot{}, err
	}

	s.mu.Lock()
	if live.room.HostUserID != userID || live.room.HostProfileID != profileID {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomForbidden
	}

	live.GuestsCanSeek = policy == GuestControlPolicyGuestPlayPause && guestsCanSeek
	live.room.GuestControlPolicy = policy
	conflict, updateErr := s.persistRoomChangeLocked(ctx, live, func(room Room, expectedGeneration int64) (*Room, error) {
		return s.repo.UpdatePolicy(ctx, roomID, room.GuestControlPolicy, room.Generation, expectedGeneration)
	})
	if updateErr != nil {
		s.mu.Unlock()
		return Snapshot{}, updateErr
	}
	snapshot := s.buildSnapshotLocked(live, userID, profileID)
	if conflict {
		s.mu.Unlock()
		return snapshot, nil
	}
	dispatches := s.prepareSnapshotDispatchesLocked(live)
	s.mu.Unlock()

	if err := s.savePartyOptions(ctx, userID, profileID, nil, &snapshot.GuestsCanSeek); err != nil {
		return Snapshot{}, err
	}
	s.sendDispatches(ctx, dispatches)
	return snapshot, nil
}

// StageItem sets what a host-pick lobby will play without starting it. The
// room stays in the lobby; StartStagedOnce moves it to playing. Staging bumps
// the room generation but not the selection revision, because the revision is
// the playback epoch and nothing has started.
func (s *Service) StageItem(
	ctx context.Context,
	roomID string,
	userID int,
	profileID string,
	input SelectItemInput,
) (Snapshot, error) {
	if s == nil || s.selectionResolver == nil {
		return Snapshot{}, fmt.Errorf("watch together selection unavailable")
	}
	if strings.TrimSpace(input.ContentID) == "" {
		return Snapshot{}, ErrInvalidSelection
	}
	resolved, err := s.selectionResolver.ResolveSelection(ctx, userID, profileID, input)
	if err != nil {
		if errors.Is(err, catalog.ErrWatchTargetNotPlayable) {
			return Snapshot{}, ErrInvalidSelection
		}
		return Snapshot{}, err
	}
	if resolved == nil || strings.TrimSpace(resolved.ContentID) == "" {
		return Snapshot{}, ErrInvalidSelection
	}

	input.ContentID = resolved.ContentID
	source, err := s.resumeSourceForStage(ctx, roomID, userID, profileID, input)
	if err != nil {
		return Snapshot{}, err
	}
	return withRoomOperation(ctx, s, roomID, func(ctx context.Context) (Snapshot, error) {
		return s.stageResolvedItem(ctx, roomID, userID, profileID, *resolved, source)
	})
}

func (s *Service) stageResolvedItem(ctx context.Context, roomID string, userID int, profileID string, resolved ResolvedSelection, source *resumeSource) (Snapshot, error) {
	_, live, err := s.getOrLoadLiveRoom(ctx, roomID)
	if err != nil {
		return Snapshot{}, err
	}

	contentID := resolved.ContentID
	var resume float64
	if source != nil {
		planned := Room{HostUserID: userID, HostProfileID: profileID, SelectedContentID: &contentID, SelectedFileID: &source.fileID}
		resume, err = s.sharedResume(ctx, planned, source.members)
		if err != nil {
			return Snapshot{}, err
		}
		if resume > 0 {
			resolved.FileID = &source.fileID
		}
	}

	s.mu.Lock()
	if live.room.HostUserID != userID || live.room.HostProfileID != profileID {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomForbidden
	}
	if live.room.Phase == RoomPhaseEnded {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomClosed
	}
	if live.room.SelectionMode == RoomSelectionModeVote {
		s.mu.Unlock()
		return Snapshot{}, ErrVoteRoomSelection
	}
	if live.room.Phase != RoomPhaseLobby {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomNotInLobby
	}

	if source != nil && !sameViewers(source.members, accountMembers(s.buildSnapshotLocked(live, userID, profileID).Members)) {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomStateConflict
	}
	contentChanged := live.room.SelectedContentID == nil || *live.room.SelectedContentID != resolved.ContentID
	if !contentChanged && live.ResumePositionSeconds == resume &&
		equalSelectionID(live.room.SelectedFileID, resolved.FileID) && equalSelectionID(live.room.SelectedLibraryID, resolved.LibraryID) {
		snapshot := s.buildSnapshotLocked(live, userID, profileID)
		s.mu.Unlock()
		return snapshot, nil
	}
	live.room.SelectedContentID = &contentID
	live.room.SelectedFileID = resolved.FileID
	live.room.SelectedLibraryID = resolved.LibraryID
	live.ResumePositionSeconds = resume
	// Staging is activity: keep the idle janitor away from a lobby that is
	// being used.
	live.room.AnchorUpdatedAt = s.now()
	if contentChanged {
		s.clearLobbyReadyLocked(live)
	}
	conflict, updateErr := s.persistRoomChangeLocked(ctx, live, func(room Room, expectedGeneration int64) (*Room, error) {
		return s.repo.UpdateStagedSelection(
			ctx,
			roomID,
			SelectItemInput{ContentID: contentID, FileID: room.SelectedFileID, LibraryID: room.SelectedLibraryID},
			room.AnchorUpdatedAt,
			room.Generation,
			expectedGeneration,
		)
	})
	if updateErr != nil {
		s.mu.Unlock()
		return Snapshot{}, updateErr
	}
	snapshot := s.buildSnapshotLocked(live, userID, profileID)
	if conflict {
		s.mu.Unlock()
		return snapshot, nil
	}
	dispatches := s.prepareSnapshotDispatchesLocked(live)
	s.mu.Unlock()

	s.sendDispatches(ctx, dispatches)
	return snapshot, nil
}

// UpdateSelectionMode switches how the lobby decides what to play. Only the
// host may switch, only while nothing is playing. A staged item is dropped;
// suggestions and votes are rows that outlive the switch, so a room that goes
// vote → host_pick can still promote any of them.
func (s *Service) updateSelectionMode(
	ctx context.Context,
	roomID string,
	userID int,
	profileID string,
	mode RoomSelectionMode,
) (Snapshot, error) {
	if mode != RoomSelectionModeHostPick && mode != RoomSelectionModeVote {
		return Snapshot{}, ErrInvalidSelection
	}

	_, live, err := s.getOrLoadLiveRoom(ctx, roomID)
	if err != nil {
		return Snapshot{}, err
	}

	s.mu.Lock()
	if live.room.HostUserID != userID || live.room.HostProfileID != profileID {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomForbidden
	}
	if live.room.Phase == RoomPhaseEnded {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomClosed
	}
	if live.room.Phase != RoomPhaseLobby {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomNotInLobby
	}
	if live.room.SelectionMode == mode {
		snapshot := s.buildSnapshotLocked(live, userID, profileID)
		s.mu.Unlock()
		return snapshot, nil
	}

	live.ResumePositionSeconds = 0
	live.room.SelectionMode = mode
	live.room.SelectedContentID = nil
	live.room.SelectedFileID = nil
	live.room.SelectedLibraryID = nil
	live.room.AnchorUpdatedAt = s.now()
	s.clearLobbyReadyLocked(live)
	conflict, updateErr := s.persistRoomChangeLocked(ctx, live, func(room Room, expectedGeneration int64) (*Room, error) {
		return s.repo.UpdateSelectionMode(ctx, roomID, room.SelectionMode, room.AnchorUpdatedAt, room.Generation, expectedGeneration)
	})
	if updateErr != nil {
		s.mu.Unlock()
		return Snapshot{}, updateErr
	}
	snapshot := s.buildSnapshotLocked(live, userID, profileID)
	if conflict {
		s.mu.Unlock()
		return snapshot, nil
	}
	dispatches := s.prepareSnapshotDispatchesLocked(live)
	s.mu.Unlock()

	s.sendDispatches(ctx, dispatches)
	return snapshot, nil
}

// clearLobbyReadyLocked forgets every member's lobby "ready". Must be called
// with s.mu held.
func (s *Service) clearLobbyReadyLocked(live *liveRoom) {
	for _, member := range live.members {
		if member != nil {
			member.lobbyReady = false
		}
	}
}

// selectItem carries out a selection. viaVote is set only by PromoteSuggestion
// once it has confirmed the suggestion is the room's winner — that call has
// already satisfied the vote, so gating it here would leave a vote room with no
// way at all to start playback.
func (s *Service) selectItemInRoom(
	ctx context.Context,
	roomID string,
	userID int,
	profileID string,
	resolved *ResolvedSelection,
	viaVote bool,
) (Snapshot, error) {

	_, live, err := s.getOrLoadLiveRoom(ctx, roomID)
	if err != nil {
		return Snapshot{}, err
	}

	s.mu.Lock()
	if live.room.HostUserID != userID || live.room.HostProfileID != profileID {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomForbidden
	}
	// A vote room decides by tally, and a direct selection is the other door
	// into the room's selection. Gating only PromoteSuggestion would leave the
	// host able to set any title directly and bypass the vote entirely, which
	// makes the counts on everyone else's screen decoration. Once the room is
	// voting, the winner is the only way in.
	if !viaVote && live.room.SelectionMode == RoomSelectionModeVote {
		s.mu.Unlock()
		return Snapshot{}, ErrVoteRoomSelection
	}
	if live.room.Phase == RoomPhaseEnded {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomClosed
	}

	conflict, updateErr := s.applySelectionLocked(ctx, live, resolved, 0, true)
	if updateErr != nil {
		s.mu.Unlock()
		return Snapshot{}, updateErr
	}
	snapshot := s.buildSnapshotLocked(live, userID, profileID)
	if conflict {
		s.mu.Unlock()
		return snapshot, nil
	}
	dispatches := s.prepareSnapshotDispatchesLocked(live)
	s.mu.Unlock()

	s.sendDispatches(ctx, dispatches)
	return snapshot, nil
}

// applySelectionLocked replaces the shared source and invalidates every old attachment.
func (s *Service) applySelectionLocked(ctx context.Context, live *liveRoom, resolved *ResolvedSelection, position float64, resume bool) (bool, error) {
	live.clearAdvance()
	live.ReleasedTransition = ""
	live.ReleaseUntil = time.Time{}
	live.ExplicitHold = false
	live.ResumePositionSeconds = 0
	now := s.now()
	live.room.Phase = RoomPhasePlaying
	live.room.PlaybackState = RoomPlaybackStateWaiting
	live.room.ResumeOnReady = resume
	live.room.SelectedContentID = &resolved.ContentID
	live.room.SelectedFileID = resolved.FileID
	live.room.SelectedLibraryID = resolved.LibraryID
	live.room.AnchorPositionSeconds = position
	live.room.IsPaused = true
	live.room.AnchorUpdatedAt = now
	live.room.SelectionRevision++
	live.command = nil
	// Sessions attached for the previous selection are stale: readiness for
	// the new content must come from a fresh attach, not an old session.
	for _, member := range live.members {
		if member != nil {
			member.resetForSelection()
		}
	}
	live.bufferingWaitAt = time.Time{}
	s.disarmWaitingDeadlineLocked(live)

	return s.persistRoomChangeLocked(ctx, live, func(room Room, expectedGeneration int64) (*Room, error) {
		return s.repo.UpdateSelection(
			ctx,
			live.room.ID,
			SelectItemInput{
				ContentID: resolved.ContentID,
				FileID:    resolved.FileID,
				LibraryID: resolved.LibraryID,
			},
			room.Phase,
			room.PlaybackState,
			room.ResumeOnReady,
			room.AnchorPositionSeconds,
			room.IsPaused,
			room.AnchorUpdatedAt,
			room.SelectionRevision,
			room.Generation,
			expectedGeneration,
		)
	})
}

func (s *Service) closeRoom(ctx context.Context, roomID string, userID int, profileID string) error {
	if s == nil || s.repo == nil {
		return fmt.Errorf("watch together service unavailable")
	}

	var roomForAuth *Room
	s.mu.Lock()
	live := s.rooms[roomID]
	if live != nil {
		roomCopy := live.room
		roomForAuth = &roomCopy
	}
	s.mu.Unlock()

	if roomForAuth == nil {
		var err error
		roomForAuth, err = s.GetRoom(ctx, roomID)
		if err != nil {
			return err
		}
	}

	if roomForAuth.HostUserID != userID || roomForAuth.HostProfileID != profileID {
		return ErrRoomForbidden
	}

	closedAt := s.now()
	room, err := s.repo.CloseRoom(ctx, roomID, closedAt)
	if err != nil {
		return err
	}

	var dispatches []snapshotDispatch
	s.mu.Lock()
	live = s.rooms[roomID]
	if live != nil {
		live.room = *room
		dispatches = s.prepareRoomClosedDispatchesLocked(live)
		if live.hostCloseTimer != nil {
			live.hostCloseTimer.Stop()
		}
		if live.waitingTimer != nil {
			live.waitingTimer.Stop()
		}
		if operationFrom(ctx) == nil {
			delete(s.rooms, roomID)
		}
	}
	s.mu.Unlock()

	s.publishRoomStateAfterCommit(ctx, *room)
	s.sendDispatches(ctx, dispatches)
	return nil
}

func (s *Service) loadRoom(ctx context.Context, load func() (*Room, error)) (*Room, error) {
	room, err := load()
	if err != nil {
		return nil, err
	}
	if room.Phase == RoomPhaseEnded {
		return nil, ErrRoomClosed
	}
	return room, nil
}

// persistRoomChangeLocked persists a caller-applied mutation of live.room.
// It bumps the room generation, releases s.mu for the database round-trip,
// then re-acquires it and reconciles live.room with the persisted row. It
// must be called with s.mu held and always returns with s.mu held.
//
// When it returns conflict=true the caller lost an optimistic-concurrency
// race: live.room has been refreshed from the database and the caller should
// rebuild its snapshot from it and skip dispatching transport commands.
func (s *Service) persistRoomChangeLocked(
	ctx context.Context,
	live *liveRoom,
	persist func(room Room, expectedGeneration int64) (*Room, error),
) (conflict bool, err error) {
	expected := live.room.Generation
	live.room.Generation++
	roomCopy := live.room

	s.mu.Unlock()
	persisted, persistErr := persist(roomCopy, expected)
	var refreshed *Room
	if errors.Is(persistErr, ErrRoomStateConflict) {
		refreshed, _ = s.repo.GetRoomByID(ctx, roomCopy.ID)
	}
	s.mu.Lock()

	if persistErr != nil {
		// This writer's optimistic increment never landed; undo it so a
		// failed write cannot leave a phantom generation that makes every
		// later CAS conflict. Concurrent writers' stacked increments are
		// preserved because each writer undoes exactly its own.
		live.room.Generation--
		if errors.Is(persistErr, ErrRoomStateConflict) {
			// Adopt the database row only if it is at least as new as the
			// local copy — a concurrent writer may have advanced live.room
			// while the lock was released, and a stale refresh must not
			// overwrite that newer state.
			if refreshed != nil && refreshed.Generation >= live.room.Generation {
				live.room = *refreshed
			}
			return true, nil
		}
		return false, persistErr
	}
	// A concurrent writer may have advanced the local copy while the lock was
	// released; never regress it to an older persisted generation.
	if persisted != nil && persisted.Generation >= live.room.Generation {
		live.room = *persisted
	}
	s.publishRoomStateAfterCommit(ctx, live.room)
	return false, nil
}

// persistAnchorLocked persists the room's anchor/playback-state fields via
// persistRoomChangeLocked. Must be called with s.mu held; returns with it held.
func (s *Service) persistAnchorLocked(ctx context.Context, live *liveRoom) (bool, error) {
	return s.persistRoomChangeLocked(ctx, live, func(room Room, expectedGeneration int64) (*Room, error) {
		return s.repo.UpdateAnchor(
			ctx,
			room.ID,
			room.AnchorPositionSeconds,
			room.IsPaused,
			room.PlaybackState,
			room.ResumeOnReady,
			room.AnchorUpdatedAt,
			room.Generation,
			expectedGeneration,
		)
	})
}

func (s *Service) armWaitingDeadlineLocked(live *liveRoom) {
	s.disarmWaitingDeadlineLocked(live)
	if _, shared := s.repo.(*Repository); shared {
		// The reconciler checks the persisted command's issue time. Process
		// timers cannot track a barrier replaced by another API server.
		return
	}
	epoch := live.waitingEpoch
	roomID := live.room.ID
	live.waitingTimer = time.AfterFunc(waitingResumeDeadline, func() {
		s.handleWaitingDeadline(roomID, epoch)
	})
}

func (s *Service) disarmWaitingDeadlineLocked(live *liveRoom) {
	if live.waitingTimer != nil {
		live.waitingTimer.Stop()
		live.waitingTimer = nil
	}
	live.waitingEpoch++
}

// handleWaitingDeadline fires when a waiting period outlives
// waitingResumeDeadline: members that never became ready stop blocking the
// readiness barrier (ignoreWait) and playback resumes for everyone else.
func (s *Service) waitingDeadline(ctx context.Context, roomID string, epoch int64) {
	s.mu.Lock()
	live := s.rooms[roomID]
	if live == nil || live.waitingEpoch != epoch || live.room.PlaybackState != RoomPlaybackStateWaiting {
		s.mu.Unlock()
		return
	}
	// Nobody is ready yet: keep waiting. The first ready member resumes the
	// room from finishReadyLocked.
	if !s.skipUnreadyMembersLocked(live, s.now()) {
		s.mu.Unlock()
		return
	}
	dispatches, commandDispatches := s.maybeResumeFromWaitingLocked(ctx, live, true)
	s.mu.Unlock()
	s.sendDispatches(ctx, dispatches)
	s.sendCommandDispatches(ctx, commandDispatches)
}

// maybeResumeFromWaitingLocked leaves the waiting state once every remaining
// participant is ready (or unconditionally when force is set), persists the
// transition, and prepares the resulting snapshot and transport dispatches.
// It returns (nil, nil) when the room is not ready to resume. Must be called
// with s.mu held; the lock is temporarily released for persistence.
func (s *Service) maybeResumeFromWaitingLocked(
	ctx context.Context,
	live *liveRoom,
	force bool,
) ([]snapshotDispatch, []commandDispatch) {
	if live.room.Phase != RoomPhasePlaying || live.room.PlaybackState != RoomPlaybackStateWaiting {
		return nil, nil
	}
	if live.UpNext != nil {
		if s.advanceDisabled || s.preparationDisabled || !s.advanceReadyLocked(live) {
			return nil, nil
		}
	} else if !force && !s.allParticipantsReadyLocked(live) {
		return nil, nil
	}

	saved := live.room
	// The room resumes when members run the command, not when it is sent.
	now := s.now()
	executeAt := s.nextExecuteAtLocked(live, now)
	if live.UpNext != nil && live.UpNext.StartsAt.After(executeAt) {
		executeAt = live.UpNext.StartsAt
	}
	live.notePendingChangeLocked(now)
	live.room.AnchorPositionSeconds = math.Max(0, live.room.AnchorPositionSeconds)
	live.room.AnchorUpdatedAt = executeAt
	action := TransportActionPause
	if live.room.ResumeOnReady {
		live.room.IsPaused = false
		live.room.PlaybackState = RoomPlaybackStatePlaying
		action = TransportActionPlay
	} else {
		live.room.IsPaused = true
		live.room.PlaybackState = RoomPlaybackStatePaused
	}

	conflict, err := s.persistAnchorLocked(ctx, live)
	if err != nil {
		// The transition never landed in the database. Restore the waiting
		// state so snapshots keep matching persisted reality, and re-arm the
		// deadline so the resume is retried instead of silently dropped.
		live.room.AnchorPositionSeconds = saved.AnchorPositionSeconds
		live.room.AnchorUpdatedAt = saved.AnchorUpdatedAt
		live.room.IsPaused = saved.IsPaused
		live.room.PlaybackState = saved.PlaybackState
		s.armWaitingDeadlineLocked(live)
		return s.prepareSnapshotDispatchesLocked(live), nil
	}
	if conflict {
		// live.room now reflects the database row that won the race; if it is
		// still waiting the armed deadline keeps covering it.
		return s.prepareSnapshotDispatchesLocked(live), nil
	}
	if live.UpNext != nil {
		counts := live.advanceSnapshot()
		afterRoomCommit(ctx, func() {
			slog.DebugContext(ctx, "Watch Party scheduled playback", "ready", counts.ReadyCount, "participants", counts.ParticipantCount, "delay_ms", executeAt.Sub(counts.StartsAt).Milliseconds())
		})
		live.ReleasedTransition = live.UpNext.TransitionID
		live.ReleaseUntil = executeAt.Add(2 * time.Second)
		live.clearAdvance()
	}
	s.disarmWaitingDeadlineLocked(live)
	commandDispatches := s.transportCommandDispatchesLocked(
		live,
		action,
		live.room.AnchorPositionSeconds,
		executeAt,
	)
	return s.prepareSnapshotDispatchesLocked(live), commandDispatches
}

func (s *Service) runJanitor() {
	ticker := time.NewTicker(janitorInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.janitorStop:
			return
		case <-ticker.C:
			s.sweepIdleRooms()
		}
	}
}

// sweepIdleRooms evicts live rooms with no connected members from memory and
// closes rooms whose playback anchor has been idle for longer than
// roomIdleTTL, so abandoned rooms do not accumulate forever.
func (s *Service) sweepIdleRooms() {
	s.mu.Lock()
	for roomID, live := range s.rooms {
		if live == nil || (live.activeOperations == 0 && !hasLocalRoomWork(live)) {
			// Room state is fully persisted; it reloads on next access. The
			// shared host-expiry sweep does not depend on this local cache.
			if live != nil && live.waitingTimer != nil {
				live.waitingTimer.Stop()
			}
			delete(s.rooms, roomID)
		}
	}
	s.mu.Unlock()

	if s.repo == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cutoff := s.now().Add(-roomIdleTTL)
	roomIDs, err := s.repo.ListIdleRoomIDs(ctx, cutoff, 100)
	if err != nil {
		return
	}
	for _, roomID := range roomIDs {
		_, _ = withRoomOperation(ctx, s, roomID, func(ctx context.Context) (struct{}, error) {
			s.mu.Lock()
			live := s.rooms[roomID]
			hasMembers := live != nil && s.connectedMemberCountLocked(live) > 0
			s.mu.Unlock()
			if hasMembers {
				return struct{}{}, nil
			}
			room, err := s.repo.CloseRoom(ctx, roomID, s.now())
			if err == nil && room != nil {
				s.publishRoomStateAfterCommit(ctx, *room)
			}
			return struct{}{}, err
		})
	}
}

func (s *Service) getOrLoadLiveRoom(ctx context.Context, roomID string) (*Room, *liveRoom, error) {
	s.mu.Lock()
	if live := s.rooms[roomID]; live != nil {
		roomCopy := live.room
		s.mu.Unlock()
		if roomCopy.Phase == RoomPhaseEnded {
			return nil, nil, ErrRoomClosed
		}
		return &roomCopy, live, nil
	}
	s.mu.Unlock()

	room, err := s.GetRoom(ctx, roomID)
	if err != nil {
		return nil, nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if live := s.rooms[roomID]; live != nil {
		roomCopy := live.room
		return &roomCopy, live, nil
	}

	live := &liveRoom{
		room:    *room,
		members: make(map[string]*memberState),
	}
	s.rooms[roomID] = live
	return room, live, nil
}

func (s *Service) ensureTransportAllowedLocked(
	live *liveRoom,
	userID int,
	profileID string,
	action TransportAction,
) error {
	if _, guest := playback.PartyGuestID(profileID); guest {
		return ErrTransportNotAllowed
	}
	if live.room.Phase != RoomPhasePlaying || live.UpNext != nil {
		return ErrTransportNotAllowed
	}
	isHost := live.room.HostUserID == userID && live.room.HostProfileID == profileID
	if isHost {
		return nil
	}
	if live.room.GuestControlPolicy == GuestControlPolicyGuestPlayPause &&
		(action == TransportActionPlay || action == TransportActionPause || (action == TransportActionSeek && live.GuestsCanSeek)) {
		return nil
	}
	return ErrTransportNotAllowed
}

func validateSessionContent(room *Room, session *roomPlaybackSession, file *models.MediaFile) error {
	if room == nil || session == nil {
		return ErrSessionMismatch
	}
	if room.Phase != RoomPhasePlaying || room.SelectedContentID == nil || *room.SelectedContentID == "" {
		return ErrSessionMismatch
	}
	if file == nil {
		return ErrSessionMismatch
	}
	if file.ContentID != *room.SelectedContentID && file.EpisodeID != *room.SelectedContentID {
		return ErrSessionMismatch
	}
	if room.SelectedFileID != nil && session.MediaFileID != *room.SelectedFileID {
		return ErrSessionMismatch
	}
	return nil
}

func (s *Service) buildSnapshotLocked(live *liveRoom, userID int, profileID string) Snapshot {
	member := live.members[buildMemberKey(userID, profileID)]
	isHost := live.room.HostUserID == userID && live.room.HostProfileID == profileID
	canControl := isHost || (live.room.Phase == RoomPhasePlaying && live.room.GuestControlPolicy == GuestControlPolicyGuestPlayPause)
	invitePath := ""
	var resume float64
	if isHost {
		resume = live.ResumePositionSeconds
		invitePath = fmt.Sprintf("/rooms/join?token=%s", live.room.JoinToken)
	}

	members := make([]MemberSummary, 0, len(live.members))
	for _, m := range live.members {
		if !memberConnected(m) {
			continue
		}
		guest := m.isPartyGuest()
		members = append(members, MemberSummary{
			UserID:      m.userID,
			ProfileID:   m.profileID,
			DisplayName: m.displayName,
			IsHost:      m.userID == live.room.HostUserID && m.profileID == live.room.HostProfileID,
			IsSelf:      m.userID == userID && m.profileID == profileID,
			Connected:   true,
			IsReady:     m.isReady || guest, IsBuffering: m.isBuffering,
			IsSyncing:  live.room.PlaybackState == RoomPlaybackStateWaiting && countsForRoom(m) && !m.isReady && !m.ignoreWait,
			LobbyReady: m.lobbyReady || guest,
			IsGuest:    guest,
		})
	}
	slices.SortFunc(members, func(a, b MemberSummary) int {
		if a.IsHost != b.IsHost {
			if a.IsHost {
				return -1
			}
			return 1
		}
		if order := cmp.Compare(a.DisplayName, b.DisplayName); order != 0 {
			return order
		}
		if order := cmp.Compare(a.ProfileID, b.ProfileID); order != 0 {
			return order
		}
		return cmp.Compare(a.UserID, b.UserID)
	})

	result := Snapshot{
		RoomID:                  live.room.ID,
		Phase:                   live.room.Phase,
		PlaybackState:           live.room.PlaybackState,
		SelectionMode:           live.room.SelectionMode,
		SelectionRevision:       live.room.SelectionRevision,
		SelectedContentID:       live.room.SelectedContentID,
		SelectedFileID:          live.room.SelectedFileID,
		SelectedLibraryID:       live.room.SelectedLibraryID,
		Code:                    live.room.Code,
		GuestControlPolicy:      live.room.GuestControlPolicy,
		IsPaused:                live.room.IsPaused,
		AnchorPositionSeconds:   s.expectedPositionLocked(live),
		AnchorUpdatedAt:         live.room.AnchorUpdatedAt.UTC().Format(time.RFC3339),
		Generation:              live.room.Generation,
		MemberCount:             s.connectedMemberCountLocked(live),
		HostConnected:           s.hostConnectedLocked(live),
		SelfRole:                roleFor(live.room, userID, profileID),
		SelfCanControlTransport: canControl && live.UpNext == nil,
		SelfCanSeek:             live.UpNext == nil && (isHost || (canControl && live.GuestsCanSeek)),
		GuestsCanSeek:           live.GuestsCanSeek && live.room.GuestControlPolicy == GuestControlPolicyGuestPlayPause,
		AutoAdvance:             !live.ManualAdvance, ResumePositionSeconds: resume,
		UpNext:            live.advanceSnapshot(),
		SelfCanManageRoom: isHost,
		SelfIgnoreWait: func() bool {
			if member == nil {
				return false
			}
			return member.ignoreWait
		}(),
		AttachedSessionID: func() string {
			if member == nil {
				return ""
			}
			return member.sessionID
		}(),
		InvitePath: invitePath,
		Members:    members,
	}
	if userID > 0 {
		result.holdUnnegotiatedViewer(member)
	}
	return result
}

// An older client opens a player as soon as it sees a playing selection.
// During a countdown it stays in the lobby until it declares support or
// the scheduled start is published. The shared broadcast base stays intact.
func (snapshot *Snapshot) holdUnnegotiatedViewer(m *memberState) {
	if snapshot.UpNext == nil || m != nil && m.preparation {
		return
	}
	// A reconnecting player needs to distinguish this compatibility
	// snapshot from a host cancellation, even on its initial HTTP read.
	snapshot.PreparationPending = m == nil || !m.partyFeatures
	snapshot.Phase = RoomPhaseLobby
	snapshot.PlaybackState = RoomPlaybackStateIdle
	snapshot.UpNext = nil
	snapshot.AttachedSessionID = ""
	snapshot.SelfCanControlTransport = false
	snapshot.SelfCanSeek = false
}

func (s *Service) prepareSnapshotDispatchesLocked(live *liveRoom) []snapshotDispatch {
	dispatches := make([]snapshotDispatch, 0, len(live.members))
	base := s.buildSnapshotLocked(live, 0, "")
	for _, member := range live.members {
		if member == nil || member.connection == nil {
			continue
		}
		var room any
		if member.isPartyGuest() {
			room = s.guestSnapshotLocked(live, member.profileID)
		} else {
			room = personalizeSnapshot(base, live, member)
		}
		dispatches = append(dispatches, snapshotDispatch{
			conn: member.connection,
			payload: map[string]any{
				clusterMessageTypeKey: snapshotMessageType,
				roomPayloadKey:        room,
			},
		})
	}
	return dispatches
}

func (s *Service) prepareRoomClosedDispatchesLocked(live *liveRoom) []snapshotDispatch {
	dispatches := make([]snapshotDispatch, 0, len(live.members))
	for _, member := range live.members {
		if member == nil || member.connection == nil {
			continue
		}
		dispatches = append(dispatches, snapshotDispatch{
			conn: member.connection,
			payload: map[string]any{
				"type":   "room_closed",
				"reason": "host_left",
			},
		})
	}
	return dispatches
}

func (s *Service) runDispatches(dispatches []snapshotDispatch) {
	for _, dispatch := range dispatches {
		if dispatch.conn == nil {
			continue
		}
		_ = dispatch.conn.WriteJSON(dispatch.payload)
	}
}

func (s *Service) connectedMemberCountLocked(live *liveRoom) int {
	count := 0
	for _, member := range live.members {
		if memberConnected(member) {
			count++
		}
	}
	return count
}

func (s *Service) hostConnectedLocked(live *liveRoom) bool {
	member := live.members[buildMemberKey(live.room.HostUserID, live.room.HostProfileID)]
	return memberConnected(member)
}

func (s *Service) expectedPositionLocked(live *liveRoom) float64 {
	return expectedPosition(live.room, s.now())
}

func (s *Service) resetMemberReadinessLocked(live *liveRoom, markBuffering bool) {
	for _, member := range live.members {
		if !memberConnected(member) || member.sessionID == "" {
			continue
		}
		member.isReady = false
		member.correctionCommand = nil
		if markBuffering {
			member.isBuffering = true
		}
	}
}

func (s *Service) activeParticipantCountLocked(live *liveRoom) int {
	count := 0
	for _, member := range live.members {
		if !countsForRoom(member) || member.ignoreWait {
			continue
		}
		count++
	}
	return count
}

func (s *Service) allParticipantsReadyLocked(live *liveRoom) bool {
	participants := 0
	for _, member := range live.members {
		if !countsForRoom(member) || member.ignoreWait {
			continue
		}
		participants++
		if !member.isReady {
			return false
		}
	}
	return participants > 0
}

// highestPingLocked returns the scheduling lead for transport commands: the
// worst measured round-trip time across participants, bounded to
// [minTransportLead, maxTransportLead] so one member's bogus latency cannot
// stall the room.
func (s *Service) highestPingLocked(live *liveRoom) time.Duration {
	highest := defaultTransportLead
	for _, member := range live.members {
		if !countsForRoom(member) {
			continue
		}
		if member.lastPingMS <= 0 {
			continue
		}
		delay := time.Duration(member.lastPingMS) * time.Millisecond
		if delay > highest {
			highest = delay
		}
	}
	if highest < minTransportLead {
		return minTransportLead
	}
	if highest > maxTransportLead {
		return maxTransportLead
	}
	return highest
}

func (s *Service) targetedCommandDispatchesLocked(
	live *liveRoom,
	sessionID string,
	command TransportCommand,
) []commandDispatch {
	dispatches := make([]commandDispatch, 0, 1)
	for memberKey, member := range live.members {
		if member == nil || member.connection == nil || member.sessionID == "" || member.sessionID != sessionID {
			continue
		}
		payload := command
		payload.SessionID = member.sessionID
		if payload.PlaybackState == RoomPlaybackStateWaiting {
			member.waitingCommand = &payload
		}
		s.noteCommandSentLocked(member, payload)
		dispatches = append(dispatches, commandDispatch{
			conn:      member.connection,
			memberKey: memberKey,
			payload: map[string]any{
				clusterMessageTypeKey: transportMessageType,
				commandPayloadKey:     payload,
			},
		})
	}
	return dispatches
}

func (s *Service) transportCommandDispatchesLocked(
	live *liveRoom,
	action TransportAction,
	positionSeconds float64,
	executeAt time.Time,
) []commandDispatch {
	s.clearCorrectionCommandsLocked(live)
	command := TransportCommand{
		CommandID: uuid.NewString(), SelectionRevision: live.room.SelectionRevision,
		Action: action, PositionSeconds: math.Max(0, positionSeconds),
		ExecuteAt: executeAt.UTC().Format(time.RFC3339Nano),
		IssuedAt:  s.now().UTC().Format(time.RFC3339Nano), PlaybackState: live.room.PlaybackState,
	}
	live.command = &command
	dispatches := make([]commandDispatch, 0, len(live.members))
	for memberKey, member := range live.members {
		if !memberConnected(member) || member.sessionID == "" {
			continue
		}
		payload := command
		payload.SessionID = member.sessionID
		if payload.PlaybackState == RoomPlaybackStateWaiting {
			member.waitingCommand = &payload
		}
		if member.connection != nil {
			member.lastCommandID = command.CommandID
			s.noteCommandSentLocked(member, payload)
			dispatches = append(dispatches, commandDispatch{conn: member.connection, memberKey: memberKey,
				payload: map[string]any{clusterMessageTypeKey: transportMessageType, commandPayloadKey: payload}})
		}
	}
	return dispatches
}

func (s *Service) clearCorrectionCommandsLocked(live *liveRoom) {
	for _, member := range live.members {
		if member != nil {
			member.correctionCommand = nil
		}
	}
}

// memberCommandLogAttrs describes a command sent to one member to move its
// playback to the room. Clients apply these without telling the viewer, so the
// log is the only trace of how often the room moved a member.
func memberCommandLogAttrs(roomID string, userID int, dispatch commandDispatch) []any {
	command, _ := dispatch.payload[commandPayloadKey].(TransportCommand)
	return []any{
		"component", "watchtogether", "room_id", roomID, "user_id", userID,
		"session_id", command.SessionID, "command_id", command.CommandID, "action", command.Action,
		"playback_state", command.PlaybackState, "target_position_seconds", command.PositionSeconds,
	}
}

// repeatsWaitingSeekLocked reports whether request is a seek to where the room
// is already waiting to seek. Must be called with s.mu held.
func (s *Service) repeatsWaitingSeekLocked(live *liveRoom, request TransportRequest) bool {
	command := live.command
	return request.Action == TransportActionSeek && request.PositionSeconds != nil &&
		live.room.PlaybackState == RoomPlaybackStateWaiting && command != nil &&
		command.Action == TransportActionSeek && command.SelectionRevision == live.room.SelectionRevision &&
		// A host landing can move the barrier's destination; then the seek
		// is not a repeat.
		math.Abs(live.room.AnchorPositionSeconds-command.PositionSeconds) <= seekRepeatSeconds &&
		math.Abs(*request.PositionSeconds-command.PositionSeconds) <= seekRepeatSeconds
}

// correctionOlderThan reports whether command was issued at least age ago.
func correctionOlderThan(command *TransportCommand, now time.Time, age time.Duration) bool {
	issuedAt, err := time.Parse(time.RFC3339Nano, command.IssuedAt)
	return err != nil || now.Sub(issuedAt) >= age
}

// commandSettlingLocked reports whether a state report at now may predate the
// latest command this member was sent or the room's latest command. A report
// naming that command as the last one its client applied, with the play state
// the command set, describes the state after it and settles at once, as long
// as the member was also sent the room's latest command. A report naming an
// older command predates the newest one for up to namedCommandWait.
func (s *Service) commandSettlingLocked(live *liveRoom, member *memberState, report StateReport, now time.Time) bool {
	roomCommand := live.command
	if roomCommand != nil && roomCommand.SelectionRevision != live.room.SelectionRevision {
		roomCommand = nil
	}
	named := report.CommandID != "" && report.CommandID == member.lastSentCommandID
	delivered := roomCommand == nil || member.lastCommandID == roomCommand.CommandID
	if named && delivered && report.IsPaused == member.lastSentPaused {
		return false
	}
	if report.CommandID != "" && !named && now.Sub(member.lastSentAt) < namedCommandWait {
		return true
	}
	if now.Before(member.settleUntil) {
		return true
	}
	if roomCommand == nil {
		return false
	}
	executeAt, err := time.Parse(time.RFC3339Nano, roomCommand.ExecuteAt)
	return err == nil && now.Before(executeAt.Add(commandSettleWindow))
}

// notePendingChangeLocked records the room's paused state before it schedules a
// change at a future anchor. A change made while another is still pending
// keeps the state from before the first, since members have run neither.
func (live *liveRoom) notePendingChangeLocked(now time.Time) {
	if !live.room.AnchorUpdatedAt.After(now) {
		live.pausedBeforePending = live.room.IsPaused
	}
}

// requesterPlayingLocked reports whether a member sending a play or pause
// now is playing. The room's state says so once its latest command has run.
// While that command is still pending (the anchor lies at its execute_at),
// the room already shows its outcome and the requester is still in the state
// from before it. The request's is_paused is no help: clients disagree on
// whether it is the requester's state or the one it asks for.
func requesterPlayingLocked(live *liveRoom, now time.Time) bool {
	if live.room.AnchorUpdatedAt.After(now) {
		return !live.pausedBeforePending
	}
	return !live.room.IsPaused
}

// noteCommandSentLocked starts the member's settle window for a command, from
// its execute_at or, for a command delivered late, from now. Drift measured
// before the command is not evidence about the state after it, so the
// member's strikes and convergence start over.
func (s *Service) noteCommandSentLocked(member *memberState, command TransportCommand) {
	now := s.now()
	member.driftStrikes = 0
	member.bestDrift = 0
	member.lastSentCommandID = command.CommandID
	member.lastSentPaused = command.PlaybackState != RoomPlaybackStatePlaying
	member.lastSentAt = now
	executeAt, err := time.Parse(time.RFC3339Nano, command.ExecuteAt)
	if err != nil {
		return
	}
	if executeAt.Before(now) {
		executeAt = now
	}
	if until := executeAt.Add(commandSettleWindow); until.After(member.settleUntil) {
		member.settleUntil = until
	}
}

// nextExecuteAtLocked schedules a command one lead from now, and never before
// the room's own latest command or anchor. The lead can drop between commands
// (a faster round trip, the slowest member leaving), and a command that ran
// before the room's own play would start its member ahead of everyone.
func (s *Service) nextExecuteAtLocked(live *liveRoom, now time.Time) time.Time {
	at := now.Add(s.highestPingLocked(live))
	if live.room.AnchorUpdatedAt.After(at) {
		at = live.room.AnchorUpdatedAt
	}
	if command := live.command; command != nil && command.SelectionRevision == live.room.SelectionRevision {
		if executeAt, err := time.Parse(time.RFC3339Nano, command.ExecuteAt); err == nil && executeAt.After(at) {
			at = executeAt
		}
	}
	return at
}

func correctionCommandPending(member *memberState, command TransportCommand, now time.Time) bool {
	if member == nil || member.correctionCommand == nil {
		return false
	}
	pending := member.correctionCommand
	if pending.SessionID != command.SessionID ||
		pending.SelectionRevision != command.SelectionRevision ||
		pending.Action != command.Action ||
		pending.PlaybackState != command.PlaybackState {
		return false
	}
	issuedAt, err := time.Parse(time.RFC3339Nano, pending.IssuedAt)
	if err != nil {
		return false
	}
	age := now.Sub(issuedAt)
	if age < -guestCorrectionRetryInterval {
		return false
	}
	if age < 0 {
		age = 0
	}
	return age < guestCorrectionRetryInterval
}

func (s *Service) runCommandDispatches(dispatches []commandDispatch) {
	for _, dispatch := range dispatches {
		if dispatch.conn == nil {
			continue
		}
		_ = dispatch.conn.WriteJSON(dispatch.payload)
	}
}

// enterWaitingLocked pauses the room at positionSeconds, its position at
// executeAt, and waits for every participant to be ready there.
func (s *Service) enterWaitingLocked(
	live *liveRoom,
	positionSeconds float64,
	resumeOnReady bool,
	executeAt time.Time,
) ([]commandDispatch, bool) {
	if live.room.Phase != RoomPhasePlaying {
		return nil, false
	}
	live.notePendingChangeLocked(s.now())
	live.room.AnchorPositionSeconds = math.Max(0, positionSeconds)
	live.room.IsPaused = true
	live.room.PlaybackState = RoomPlaybackStateWaiting
	live.room.ResumeOnReady = resumeOnReady
	live.room.AnchorUpdatedAt = executeAt
	s.resetMemberReadinessLocked(live, false)

	if s.activeParticipantCountLocked(live) == 0 {
		return nil, false
	}
	s.armWaitingDeadlineLocked(live)
	return s.transportCommandDispatchesLocked(
		live,
		TransportActionPause,
		live.room.AnchorPositionSeconds,
		executeAt,
	), true
}

func (s *Service) syncMemberToRoomLocked(live *liveRoom, sessionID string) []commandDispatch {
	if sessionID == "" {
		return nil
	}
	var dispatches []commandDispatch
	waiting := s.waitingCommandForLocked(live, sessionID)
	if live.room.PlaybackState == RoomPlaybackStateWaiting && waiting != nil && waiting.SelectionRevision == live.room.SelectionRevision {
		dispatches = s.targetedCommandDispatchesLocked(live, sessionID, *waiting)
	} else {
		executeAt := s.nextExecuteAtLocked(live, s.now())
		position := expectedPosition(live.room, executeAt)
		action := TransportActionPause
		if live.room.PlaybackState == RoomPlaybackStatePlaying {
			action = TransportActionPlay
		}
		dispatches = s.targetedCommandDispatchesLocked(live, sessionID, TransportCommand{
			CommandID:         uuid.NewString(),
			SelectionRevision: live.room.SelectionRevision,
			Action:            action,
			PositionSeconds:   math.Max(0, position),
			ExecuteAt:         executeAt.UTC().Format(time.RFC3339Nano),
			IssuedAt:          s.now().UTC().Format(time.RFC3339Nano),
			PlaybackState:     live.room.PlaybackState,
		})
	}
	// The sync brings the member to where the room is now, so the room's last
	// command has nothing left to deliver to it. Connect clears the mark for
	// every new socket; left clear, the reconciler resends that command after
	// a socket renewal, and the member applies it on top of the sync,
	// projected from when it first ran.
	if live.command != nil {
		for _, dispatch := range dispatches {
			live.members[dispatch.memberKey].lastCommandID = live.command.CommandID
		}
	}
	return dispatches
}

func expectedPosition(room Room, now time.Time) float64 {
	position := math.Max(0, room.AnchorPositionSeconds)
	if room.IsPaused {
		return position
	}
	elapsed := now.UTC().Sub(room.AnchorUpdatedAt.UTC()).Seconds()
	if elapsed <= 0 {
		return position
	}
	return position + elapsed
}

func validPosition(position float64) bool {
	return !math.IsNaN(position) && !math.IsInf(position, 0) && position >= 0 && position <= maxPositionSeconds
}

func buildMemberKey(userID int, profileID string) string {
	return fmt.Sprintf("%d:%s", userID, profileID)
}

func roleFor(room Room, userID int, profileID string) MemberRole {
	if room.HostUserID == userID && room.HostProfileID == profileID {
		return MemberRoleHost
	}
	return MemberRoleGuest
}

// --- Suggestion and Voting methods ---

func (s *Service) CreateSuggestion(
	ctx context.Context,
	roomID string,
	userID int,
	profileID string,
	input CreateSuggestionInput,
) ([]Suggestion, error) {
	if s == nil || s.suggestions == nil {
		return nil, fmt.Errorf("watch together suggestions unavailable")
	}
	if input.ContentType != "movie" && input.ContentType != "episode" {
		return nil, ErrInvalidSelection
	}

	_, live, err := s.getOrLoadLiveRoom(ctx, roomID)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	if live.room.Phase == RoomPhaseEnded {
		s.mu.Unlock()
		return nil, ErrRoomClosed
	}
	s.mu.Unlock()

	suggestion := Suggestion{
		ID:                 uuid.NewString(),
		RoomID:             roomID,
		SuggesterUserID:    userID,
		SuggesterProfileID: profileID,
		ContentID:          input.ContentID,
		ContentType:        input.ContentType,
		Title:              input.Title,
		Subtitle:           input.Subtitle,
		PosterURL:          input.PosterURL,
		Note:               input.Note,
		VoteCount:          0,
		CreatedAt:          s.now(),
	}

	if _, err := s.suggestions.CreateSuggestion(ctx, suggestion); err != nil {
		return nil, err
	}

	suggestions, err := s.suggestions.ListSuggestions(ctx, roomID, userID, profileID)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	live = s.rooms[roomID]
	if live != nil {
		dispatches := s.prepareSuggestionDispatchesLocked(live, suggestions)
		s.mu.Unlock()
		s.sendDispatches(ctx, dispatches)
	} else {
		s.mu.Unlock()
	}
	s.publishSuggestionUpdate(roomID)

	return suggestions, nil
}

func (s *Service) ListSuggestions(
	ctx context.Context,
	roomID string,
	userID int,
	profileID string,
) ([]Suggestion, error) {
	if s == nil || s.suggestions == nil {
		return nil, fmt.Errorf("watch together suggestions unavailable")
	}
	if _, _, err := s.getOrLoadLiveRoom(ctx, roomID); err != nil {
		return nil, err
	}
	return s.suggestions.ListSuggestions(ctx, roomID, userID, profileID)
}

func (s *Service) DeleteSuggestion(
	ctx context.Context,
	roomID string,
	suggestionID string,
	userID int,
	profileID string,
) ([]Suggestion, error) {
	return s.deleteSuggestion(ctx, roomID, suggestionID, userID, profileID, true)
}

// DeleteOwnSuggestion is DeleteSuggestion without the host's power to delete
// any suggestion, for a session another app opened: it deletes only one its
// account and profile made.
func (s *Service) DeleteOwnSuggestion(ctx context.Context, roomID, suggestionID string, userID int, profileID string) ([]Suggestion, error) {
	return s.deleteSuggestion(ctx, roomID, suggestionID, userID, profileID, false)
}

func (s *Service) deleteSuggestion(ctx context.Context, roomID, suggestionID string, userID int, profileID string, hostMay bool) ([]Suggestion, error) {
	if s == nil || s.suggestions == nil {
		return nil, fmt.Errorf("watch together suggestions unavailable")
	}

	existing, err := s.suggestions.GetSuggestion(ctx, suggestionID)
	if err != nil {
		return nil, err
	}
	if existing.RoomID != roomID {
		return nil, ErrSuggestionNotFound
	}

	// Host can delete any; suggester can delete own
	_, live, err := s.getOrLoadLiveRoom(ctx, roomID)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	isHost := hostMay && live.room.HostUserID == userID && live.room.HostProfileID == profileID
	s.mu.Unlock()

	isSuggester := existing.SuggesterUserID == userID && existing.SuggesterProfileID == profileID
	if !isHost && !isSuggester {
		return nil, ErrRoomForbidden
	}

	if err := s.suggestions.DeleteSuggestion(ctx, suggestionID); err != nil {
		return nil, err
	}

	suggestions, err := s.suggestions.ListSuggestions(ctx, roomID, userID, profileID)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	live = s.rooms[roomID]
	if live != nil {
		dispatches := s.prepareSuggestionDispatchesLocked(live, suggestions)
		s.mu.Unlock()
		s.sendDispatches(ctx, dispatches)
	} else {
		s.mu.Unlock()
	}
	s.publishSuggestionUpdate(roomID)

	return suggestions, nil
}

func (s *Service) Vote(
	ctx context.Context,
	roomID string,
	suggestionID string,
	userID int,
	profileID string,
) ([]Suggestion, error) {
	if s == nil || s.suggestions == nil {
		return nil, fmt.Errorf("watch together suggestions unavailable")
	}

	if _, _, err := s.getOrLoadLiveRoom(ctx, roomID); err != nil {
		return nil, err
	}

	// Verify suggestion belongs to this room
	existing, err := s.suggestions.GetSuggestion(ctx, suggestionID)
	if err != nil {
		return nil, err
	}
	if existing.RoomID != roomID {
		return nil, ErrSuggestionNotFound
	}

	if err := s.suggestions.AddVote(ctx, suggestionID, userID, profileID); err != nil {
		return nil, err
	}

	suggestions, err := s.suggestions.ListSuggestions(ctx, roomID, userID, profileID)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	if live := s.rooms[roomID]; live != nil {
		dispatches := s.prepareSuggestionDispatchesLocked(live, suggestions)
		s.mu.Unlock()
		s.sendDispatches(ctx, dispatches)
	} else {
		s.mu.Unlock()
	}
	s.publishSuggestionUpdate(roomID)

	return suggestions, nil
}

func (s *Service) Unvote(
	ctx context.Context,
	roomID string,
	suggestionID string,
	userID int,
	profileID string,
) ([]Suggestion, error) {
	if s == nil || s.suggestions == nil {
		return nil, fmt.Errorf("watch together suggestions unavailable")
	}

	if _, _, err := s.getOrLoadLiveRoom(ctx, roomID); err != nil {
		return nil, err
	}

	// Verify suggestion belongs to this room
	existing, err := s.suggestions.GetSuggestion(ctx, suggestionID)
	if err != nil {
		return nil, err
	}
	if existing.RoomID != roomID {
		return nil, ErrSuggestionNotFound
	}

	if err := s.suggestions.RemoveVote(ctx, suggestionID, userID, profileID); err != nil {
		return nil, err
	}

	suggestions, err := s.suggestions.ListSuggestions(ctx, roomID, userID, profileID)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	if live := s.rooms[roomID]; live != nil {
		dispatches := s.prepareSuggestionDispatchesLocked(live, suggestions)
		s.mu.Unlock()
		s.sendDispatches(ctx, dispatches)
	} else {
		s.mu.Unlock()
	}
	s.publishSuggestionUpdate(roomID)

	return suggestions, nil
}

func (s *Service) PromoteSuggestion(
	ctx context.Context,
	roomID string,
	suggestionID string,
	userID int,
	profileID string,
) (Snapshot, error) {
	if s == nil || s.suggestions == nil {
		return Snapshot{}, fmt.Errorf("watch together suggestions unavailable")
	}

	_, live, err := s.getOrLoadLiveRoom(ctx, roomID)
	if err != nil {
		return Snapshot{}, err
	}

	s.mu.Lock()
	if live.room.HostUserID != userID || live.room.HostProfileID != profileID {
		s.mu.Unlock()
		return Snapshot{}, ErrRoomForbidden
	}
	s.mu.Unlock()

	suggestion, err := s.suggestions.GetSuggestion(ctx, suggestionID)
	if err != nil {
		return Snapshot{}, err
	}
	if suggestion.RoomID != roomID {
		return Snapshot{}, ErrSuggestionNotFound
	}

	// V1 keeps its frozen winner-only behavior. V2 permits the host override
	// through PromoteSuggestionOnce.
	s.mu.Lock()
	isVoteRoom := live.room.SelectionMode == RoomSelectionModeVote
	s.mu.Unlock()
	if isVoteRoom {
		winner, err := s.VoteWinner(ctx, roomID)
		if err != nil {
			return Snapshot{}, err
		}
		if winner.ID != suggestion.ID {
			return Snapshot{}, ErrNotVoteWinner
		}
	}

	return s.selectItem(ctx, roomID, userID, profileID, SelectItemInput{
		ContentID: suggestion.ContentID,
	}, isVoteRoom)
}

// VoteWinner returns the suggestion a vote-mode room has settled on.
//
// The repository already orders by vote_count DESC, created_at ASC, so the
// winner is the head of the list and ties resolve to whoever suggested first —
// deterministic, and it does not reward re-suggesting the same title.
//
// A room where nobody has voted has no winner. Returning the oldest suggestion
// there would let a host "start the vote winner" for a vote that never
// happened, which is exactly the confusion this mode exists to avoid.
func (s *Service) VoteWinner(ctx context.Context, roomID string) (Suggestion, error) {
	if s == nil || s.suggestions == nil {
		return Suggestion{}, fmt.Errorf("watch together suggestions unavailable")
	}
	if _, _, err := s.getOrLoadLiveRoom(ctx, roomID); err != nil {
		return Suggestion{}, err
	}
	suggestions, err := s.suggestions.ListSuggestions(ctx, roomID, 0, "")
	if err != nil {
		return Suggestion{}, err
	}
	if len(suggestions) == 0 || suggestions[0].VoteCount <= 0 {
		return Suggestion{}, ErrNoVotesCast
	}
	return suggestions[0], nil
}

func (s *Service) prepareSuggestionDispatchesLocked(live *liveRoom, suggestions []Suggestion) []snapshotDispatch {
	if live == nil || live.room.Phase == RoomPhaseEnded {
		return nil
	}
	// Strip voted_by_me from broadcast since it is relative to the requester.
	// Clients merge vote state from their local knowledge on receipt.
	broadcast := make([]Suggestion, len(suggestions))
	copy(broadcast, suggestions)
	for i := range broadcast {
		broadcast[i].VotedByMe = false
	}

	dispatches := make([]snapshotDispatch, 0, len(live.members))
	for _, member := range live.members {
		if member == nil || member.connection == nil || member.isPartyGuest() {
			continue
		}
		dispatches = append(dispatches, snapshotDispatch{
			conn: member.connection,
			payload: map[string]any{
				clusterMessageTypeKey: suggestionsUpdateType,
				"suggestions":         broadcast,
			},
		})
	}
	return dispatches
}

const roomTokenAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

func randomToken(length int) string {
	if length <= 0 {
		return ""
	}
	buf := make([]byte, length)
	if _, err := rand.Read(buf); err != nil {
		return uuid.NewString()
	}
	for i := range buf {
		buf[i] = roomTokenAlphabet[int(buf[i])%len(roomTokenAlphabet)]
	}
	return string(buf)
}

// The sorted roster and common room fields are built once for each broadcast.
func personalizeSnapshot(base Snapshot, live *liveRoom, member *memberState) Snapshot {
	room := live.room
	base.SelfRole = roleFor(room, member.userID, member.profileID)
	base.SelfCanManageRoom = base.SelfRole == MemberRoleHost
	base.SelfCanControlTransport = base.SelfCanManageRoom || (room.Phase == RoomPhasePlaying && room.GuestControlPolicy == GuestControlPolicyGuestPlayPause)
	base.SelfCanControlTransport = base.SelfCanControlTransport && base.UpNext == nil
	base.SelfCanSeek = base.SelfCanControlTransport && (base.SelfCanManageRoom || base.GuestsCanSeek)
	base.SelfIgnoreWait, base.AttachedSessionID = member.ignoreWait, member.sessionID
	if base.SelfCanManageRoom {
		// The host can choose to resume. Until then a previous group's
		// bookmark stays private just like the picker's history row.
		base.ResumePositionSeconds = live.ResumePositionSeconds
		base.InvitePath = fmt.Sprintf("/rooms/join?token=%s", room.JoinToken)
	}
	if member.otherApp {
		base = base.WithoutSessionPowers()
	}
	base.Members = slices.Clone(base.Members)
	for i := range base.Members {
		base.Members[i].IsSelf = base.Members[i].UserID == member.userID && base.Members[i].ProfileID == member.profileID
	}
	base.holdUnnegotiatedViewer(member)
	return base
}

// SetPlaybackAttemptStore supplies durable session ownership when a room socket
// lands on a different API server from the playback start request.
func (s *Service) SetPlaybackAttemptStore(store interface {
	GetAttempt(context.Context, string) (*playback.AttemptRecordV3, error)
}) {
	s.attempts = store
}

// Retain the attempt's preparation identity across the file lookup. The room
// can release or replace the selection before the attachment takes its lock.
type roomPlaybackSession struct {
	UserID              int
	ProfileID           string
	MediaFileID         int
	preparation         *playback.WatchPartyPreparationV3
	preparationRevision int64
}

func (r *roomPlaybackSession) matchesTransition(live *liveRoom, member *memberState) bool {
	if r.preparationRevision == 0 {
		return live.UpNext == nil
	}
	p := r.preparation
	if p == nil || p.RoomID != live.room.ID || r.preparationRevision != live.room.SelectionRevision || p.TransitionID == "" {
		return false
	}
	if live.UpNext != nil {
		return member.preparation && p.TransitionID == live.UpNext.TransitionID
	}
	// The original audience may have started while a slow viewer loaded.
	return p.TransitionID == live.ReleasedTransition
}

func (s *Service) lookupSession(ctx context.Context, sessionID string) (*roomPlaybackSession, error) {
	if s.attempts != nil {
		record, err := s.attempts.GetAttempt(ctx, sessionID)
		if err == nil && record != nil {
			if record.StoppedAt != nil {
				return nil, playback.ErrSessionNotFound
			}
			return &roomPlaybackSession{
				UserID: record.UserID, ProfileID: record.ProfileID, MediaFileID: record.EffectiveMediaFileID,
				preparation: record.NormalizedRequest.WatchPartyPreparation, preparationRevision: record.PartyPreparationRevision,
			}, nil
		}
		if !errors.Is(err, playback.ErrSessionNotFound) {
			return nil, err
		}
	}
	if s.sessions == nil {
		return nil, playback.ErrSessionNotFound
	}
	session, err := s.sessions.GetSession(sessionID)
	if err != nil || session == nil {
		return nil, err
	}
	if session.PreparingParty || (s.attempts != nil && session.RequireMediaAuthorization) {
		return nil, playback.ErrSessionNotFound
	}
	return &roomPlaybackSession{UserID: session.UserID, ProfileID: session.ProfileID, MediaFileID: session.MediaFileID}, nil
}

func hasLocalRoomWork(live *liveRoom) bool {
	if len(live.pendingDisconnects) > 0 {
		return true
	}
	for _, member := range live.members {
		if member != nil && member.connection != nil {
			return true
		}
	}
	return false
}
