package playback

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/clientmetadata"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/telemetry"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// TranscodeRuntimeConfig is the subset of playback configuration the transcode
// manager needs to (re)start ffmpeg. It is a small, config-package-free struct so
// internal/playback does not import internal/config (avoiding an import cycle);
// each embedding handler adapts its own config snapshot into this shape.
type TranscodeRuntimeConfig struct {
	TranscodeDir            string
	FFmpegPath              string
	HWAccel                 string
	HWDevice                string
	SegmentRetentionSeconds int
	TranscodePreset         string
}

// sessionReconstructor is the SessionManager capability used to re-register a
// session under an existing ID during reconstruct. *SessionManager implements it.
// RegisterReconstructedWithLimits additionally enforces the per-user admission
// caps so replaying a token cannot reconstruct past the concurrent stream /
// transcode limits a fresh StartSession would reject.
type sessionReconstructor interface {
	RegisterReconstructed(s *Session) *Session
	RegisterReconstructedWithLimits(ctx context.Context, s *Session) (*Session, error)
}

type atomicSessionReconstructor interface {
	RollbackReconstructedToneMap(expected *Session) bool
	CaptureReconstructedExecution(sessionID string) (*Session, uint64)
	ConfirmReconstructedExecution(expected *Session, revision uint64, mode tonemap.Mode, encoderHWAccel string) *Session
}

// TranscodeManager owns the transcode-session lifecycle shared by every playback
// front end (native API and jellycompat): the live in-memory transcode map, the
// recipe-card persistence used to reconstruct a session after a server restart,
// and the reconstruct machinery (single-flight + concurrency cap) that rebuilds a
// lost ffmpeg from a card. Both PlaybackHandlers embed one and delegate to it so
// the card lifetime rules, the reconstruct cap, and the node-affinity constraint
// live in exactly one place.
//
// Dependencies are injected as function fields so an embedding handler can wire
// them lazily from its own (often late-set) fields without an ordering hazard.
type TranscodeManager struct {
	// Sessions re-registers a reconstructed session under its existing id.
	Sessions sessionReconstructor
	// Config returns the current transcode runtime config (ffmpeg path, dir,
	// hwaccel) so operator changes apply to newly (re)started transcodes.
	Config func() TranscodeRuntimeConfig
	// LogSinkFn returns the ffmpeg log sink for reconstructed processes.
	LogSinkFn func() FFmpegLogSink
	// NodeKeysFn returns the keyring that signs remote transcode-node
	// DELETEs with each node's own key.
	NodeKeysFn func() nodeauth.Keyring
	// NodeRecipesFn returns the store transcode nodes rebuild their
	// transports from (internal/noderecipe). StopRemoteTranscode deletes the
	// stopped transport's recipe there before it sends the node its DELETE,
	// unless the recipe names another node. Nil, or a nil result, deletes
	// nothing.
	NodeRecipesFn func() NodeRecipeDeleter
	// StartThrottler optionally starts the segment throttler for a (re)started
	// transcode, reading the embedding handler's settings. No-op when nil.
	StartThrottler func(ctx context.Context, ts *TranscodeSession)
	// RestoreReconstructedClient fills in the client metadata of a card that
	// carries none (a stream token's card never does) from what the embedding
	// handler stored for the session, so a session rebuilt after a restart
	// keeps its client. No-op when nil.
	RestoreReconstructedClient func(ctx context.Context, card *RecipeCard)
	// TrackPartyPreparation makes a recovered stream follow the same durable
	// first frame or cancellation as the node which admitted it.
	TrackPartyPreparation func(sessionID string)
	// RestoreReconstructedWatch returns the watch-time measurement the
	// embedding handler saved for a session, so a session rebuilt after a
	// restart or on another server keeps measuring the same play. ok is false
	// when none was saved. No-op when nil.
	RestoreReconstructedWatch func(ctx context.Context, sessionID string) (watch WatchTime, ok bool)
	// StreamEndsFn returns the recorder that stores where a transcode found a
	// file's media ends. Nil, or a nil result, stores nothing.
	StreamEndsFn func() *StreamEndRecorder

	// Package-private execution seams keep reconstruction lifecycle tests
	// deterministic without invoking a host FFmpeg binary. Production always
	// falls through to ResolveToneMapExecutor and StartTranscode.
	resolveToneMapExecutor func(context.Context, TranscodeOpts) (TranscodeOpts, error)
	startTranscode         func(context.Context, TranscodeOpts) (*TranscodeSession, error)
	autoTranscodePipeline  func(context.Context, TranscodeOpts) *AutoTranscodePipeline

	transcodeMu sync.RWMutex
	transcodes  map[string]*TranscodeSession
	// shuttingDown is set under transcodeMu before the shutdown drain takes the
	// live map. Every publication path checks it under the same lock so a late
	// FFmpeg process cannot escape the drain and leave its cache behind.
	shuttingDown bool

	// inFlightMu guards reconstructInFlight, the set of session ids whose ffmpeg
	// is mid-reconstruct. Cleanup unions it with the live map so a dir being
	// rebuilt right now is never reaped (token-carried reconstruction has no
	// durable card index to consult instead).
	inFlightMu          sync.Mutex
	reconstructInFlight map[string]struct{}

	// reconstructGroup single-flights transcode reconstruction per session id so
	// concurrent manifest/segment requests for a lost session spawn exactly one
	// ffmpeg writing to the shared output directory, never a racing duplicate.
	reconstructGroup singleflight.Group
	// reconstructSem bounds how many transcodes may be reconstructed (ffmpeg
	// re-spawned) at once. After a restart, every buffered client re-requests at
	// once; without a cap that is a thundering herd of simultaneous cold-start
	// ffmpeg launches. The semaphore paces the burst — sessions still all
	// reconstruct, just not all in the same instant. Lazily sized on first use.
	reconstructSemOnce sync.Once
	reconstructSem     chan struct{}
	// rehomeGroup single-flights moving a session's transcode off an executor
	// that stopped answering, so every request that finds the node dead waits
	// on one move instead of each starting its own replacement.
	rehomeGroup singleflight.Group

	// lifecycleMu guards lifecycleLocks, the per-session mutexes that serialize
	// every path which spawns ffmpeg into a session's output directory (fresh
	// start, quality/audio restart, and reconstruct). reconstructGroup only
	// single-flights reconstructs against each other; without this a reconstruct
	// racing a fresh start could run two ffmpeg writers against the same dir.
	lifecycleMu    sync.Mutex
	lifecycleLocks map[string]*lifecycleLock
}

// lifecycleLock is a refcounted per-session mutex. The refcount lets the manager
// drop the map entry once no path holds or waits on it, so the map does not grow
// unbounded across the lifetime of a long-running server.
type lifecycleLock struct {
	mu   sync.Mutex
	refs int
}

// NewTranscodeManager returns a manager with its internal maps initialized. The
// caller wires the dependency function fields before use.
func NewTranscodeManager() *TranscodeManager {
	return &TranscodeManager{
		transcodes:          make(map[string]*TranscodeSession),
		reconstructInFlight: make(map[string]struct{}),
	}
}

func (m *TranscodeManager) nodeKeys() nodeauth.Keyring {
	if m.NodeKeysFn == nil {
		return nil
	}
	return m.NodeKeysFn()
}

func (m *TranscodeManager) logSink() FFmpegLogSink {
	if m.LogSinkFn == nil {
		return nil
	}
	return m.LogSinkFn()
}

func (m *TranscodeManager) runtimeConfig() TranscodeRuntimeConfig {
	if m.Config == nil {
		return TranscodeRuntimeConfig{TranscodeDir: filepath.Join(os.TempDir(), "silo-transcode")}
	}
	return m.Config()
}

// defaultReconstructConcurrency caps simultaneous transcode reconstructs when no
// explicit limit is configured. One in-flight ffmpeg launch per CPU paces the
// post-restart spawn burst without starving a host that genuinely ran many
// concurrent transcodes before the restart.
func defaultReconstructConcurrency() int {
	if n := runtime.NumCPU(); n > 0 {
		return n
	}
	return 4
}

// acquireReconstructSlot blocks until a reconstruct slot is free or the request
// context is canceled. It returns a release func and true on success, or a nil
// func and false if the caller gave up (so the burst does not queue work no one
// is waiting for). The semaphore is lazily initialized so struct-literal-built
// managers (tests) work without a constructor.
func (m *TranscodeManager) acquireReconstructSlot(ctx context.Context) (func(), bool) {
	m.reconstructSemOnce.Do(func() {
		if m.reconstructSem == nil {
			m.reconstructSem = make(chan struct{}, defaultReconstructConcurrency())
		}
	})
	select {
	case m.reconstructSem <- struct{}{}:
		return func() { <-m.reconstructSem }, true
	case <-ctx.Done():
		return nil, false
	}
}

// WithReconstructSlot runs fn while holding one of the slots that pace
// transcode reconstruction. Work that starts an FFmpeg process on another node
// on a session's behalf takes the same slot as a local reconstruct, so a dead
// node with many sessions is replaced at the same pace as a restart wave. It
// returns the context error when ctx ends before a slot frees up.
func (m *TranscodeManager) WithReconstructSlot(ctx context.Context, fn func() error) error {
	release, ok := m.acquireReconstructSlot(ctx)
	if !ok {
		return ctx.Err()
	}
	defer release()
	return fn()
}

// TranscodeRehomeTimeout bounds one move of a transcode off an unreachable
// executor, including the wait for a reconstruct slot and the new executor's
// first manifest. The move is detached from the request that triggered it,
// because every concurrent request for the session waits on the same move.
const TranscodeRehomeTimeout = 2 * time.Minute

// RehomeTranscode runs move once for all concurrent callers of the same
// session. move receives a context detached from any single request and bounded
// by TranscodeRehomeTimeout. A caller whose own context ends stops waiting
// without canceling the move the others are waiting on.
func (m *TranscodeManager) RehomeTranscode(ctx context.Context, sessionID string, move func(context.Context) error) error {
	if m == nil || sessionID == "" {
		return errors.New("transcode rehome unavailable")
	}
	detached := context.WithoutCancel(ctx)
	results := m.rehomeGroup.DoChan(sessionID, func() (interface{}, error) {
		moveCtx, cancel := context.WithTimeout(detached, TranscodeRehomeTimeout)
		defer cancel()
		return nil, move(moveCtx)
	})
	select {
	case result := <-results:
		return result.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ReconstructResumePoint reports where a rebuilt transcode should start for a
// client fetching requestedSegment. Every reconstruction uses this rule — after
// a restart, on a restarted node, or on a new executor — so segment numbers and
// timestamps continue the same way on each.
func ReconstructResumePoint(card RecipeCard, requestedSegment int) (segment int, seekSeconds float64, ok bool) {
	return fastResumeSeek(card, requestedSegment)
}

// GetTranscodeSession returns the live in-memory transcode session for sessionID,
// or nil if none is registered.
func (m *TranscodeManager) GetTranscodeSession(sessionID string) *TranscodeSession {
	if m == nil {
		return nil
	}
	m.transcodeMu.RLock()
	defer m.transcodeMu.RUnlock()
	return m.transcodes[sessionID]
}

// RegisterTranscodeSession inserts a freshly started transcode session into the
// live map. It returns false and closes the session when shutdown has begun.
func (m *TranscodeManager) RegisterTranscodeSession(sessionID string, ts *TranscodeSession) bool {
	m.transcodeMu.Lock()
	if m.shuttingDown {
		m.transcodeMu.Unlock()
		if ts != nil {
			_ = ts.Close()
		}
		return false
	}
	m.transcodes[sessionID] = ts
	m.transcodeMu.Unlock()
	return true
}

// SwapTranscodeSession atomically publishes a prepared successor and returns
// the predecessor without closing it. The boolean is false when shutdown has
// begun; in that case the successor is closed. Protocol-v3 replans use plan-scoped
// output directories, so the caller can commit state first, publish the new
// process, and only then reap the old process without either process writing to
// the other's directory.
func (m *TranscodeManager) SwapTranscodeSession(sessionID string, successor *TranscodeSession) (*TranscodeSession, bool) {
	m.transcodeMu.Lock()
	if m.shuttingDown {
		m.transcodeMu.Unlock()
		if successor != nil {
			_ = successor.Close()
		}
		return nil, false
	}
	predecessor := m.transcodes[sessionID]
	m.transcodes[sessionID] = successor
	m.transcodeMu.Unlock()
	return predecessor, true
}

// SwapTranscodeSessionIf publishes successor only while the live map still
// contains expected. Callers use it after staging a process in a distinct
// output directory so a stale replacement cannot overwrite a newer process.
func (m *TranscodeManager) SwapTranscodeSessionIf(
	sessionID string,
	expected *TranscodeSession,
	successor *TranscodeSession,
) bool {
	m.transcodeMu.Lock()
	if m.shuttingDown {
		m.transcodeMu.Unlock()
		if successor != nil {
			_ = successor.Close()
		}
		return false
	}
	defer m.transcodeMu.Unlock()
	if m.transcodes[sessionID] != expected {
		return false
	}
	m.transcodes[sessionID] = successor
	return true
}

// NodeRecipeDeleter deletes the recipe a transcode node rebuilds a transport
// from, keeping one issued for another route
// (RecipeExecutor.IssuedForAnotherRoute). *noderecipe.Store implements it.
type NodeRecipeDeleter interface {
	DeleteUnlessIssuedElsewhere(ctx context.Context, transportID string, executor RecipeExecutor) (kept bool, err error)
}

// nodeRecipeDeleteTimeout bounds the recipe deletion a remote stop runs
// before it tells the node to stop.
const nodeRecipeDeleteTimeout = 5 * time.Second

// StopRemoteTranscode removes only the remote node process. It deliberately
// leaves the local live-map entry untouched for an atomic remote-to-local v3
// replacement.
//
// The transport's stored node recipe is deleted first, so a request a relay
// forwards while the stop is in flight cannot have the node rebuild the
// session from it. The deletion keeps a recipe that names another node: a
// transport keeps its id when it moves, and jellycompat reuses one id across
// the start candidates it tries, so a late stop on one node must not remove
// the card of the node that runs the transport now. A failed deletion is
// logged and the node is told to stop either way.
func (m *TranscodeManager) StopRemoteTranscode(sessionID, transcodeNodeURL string) {
	if transcodeNodeURL == "" {
		return
	}
	m.deleteNodeRecipeUnlessMoved(sessionID, transcodeNodeURL)
	if err := m.deleteRemoteTranscode(context.Background(), sessionID, transcodeNodeURL, true, ""); err != nil {
		slog.Warn("remote transcode delete failed", "error", err, "session", sessionID, "node", transcodeNodeURL, "playback_session_id", sessionID)
	}
}

// deleteNodeRecipeUnlessMoved deletes transportID's stored node recipe unless
// it names a node other than the one at transcodeNodeURL.
func (m *TranscodeManager) deleteNodeRecipeUnlessMoved(transportID, transcodeNodeURL string) {
	if m.NodeRecipesFn == nil {
		return
	}
	recipes := m.NodeRecipesFn()
	if recipes == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), nodeRecipeDeleteTimeout)
	defer cancel()
	kept, err := recipes.DeleteUnlessIssuedElsewhere(ctx, transportID, RecipeExecutor{NodeURL: transcodeNodeURL})
	switch {
	case err != nil:
		slog.Warn("delete the stopped transport's node recipe failed", "error", err, "session", transportID, "node", transcodeNodeURL, "playback_session_id", transportID)
	case kept:
		slog.Info("kept a node recipe that names another node", "session", transportID, "node", transcodeNodeURL, "playback_session_id", transportID)
	}
}

// StopRemoteTranscodeAfterFailure stops a remote job after a call to its node
// failed. When the node could not be reached, the stop runs in the background:
// waiting on an unreachable host would hold up the next candidate, and a node
// that answers again by then still drops a job it may have started.
func (m *TranscodeManager) StopRemoteTranscodeAfterFailure(sessionID, transcodeNodeURL string, err error) {
	if nodepool.IsConnectFailure(err) {
		go m.StopRemoteTranscode(sessionID, transcodeNodeURL)
		return
	}
	m.StopRemoteTranscode(sessionID, transcodeNodeURL)
}

// CancelRemoteTranscode synchronously confirms that a remote process no longer
// exists. User-visible stop paths use this before removing the playback session
// so a node partition leaves a live session the caller can retry stopping.
func (m *TranscodeManager) CancelRemoteTranscode(ctx context.Context, sessionID, transcodeNodeURL string) error {
	return m.deleteRemoteTranscode(ctx, sessionID, transcodeNodeURL, true, "")
}

// TranscodeStopFenceQueryParam set to "0" on a node stop asks the node not to
// fence the transport against reconstruction.
const TranscodeStopFenceQueryParam = "fence"

// TranscodeStopStartIDQueryParam on a release names the start it releases;
// the node leaves a job another start published under the same id.
const TranscodeStopStartIDQueryParam = "start_id"

// ReleaseRemoteTranscode stops a remote job whose transport id lives on: the
// API is moving it between nodes. The node does not fence the id, so a replica
// or a stream token whose route still names that node can rebuild it there,
// and a release that lands late cannot lock out a successor started under the
// same id. startID names the start being released; the node then leaves a job
// any other start published. Without one the node ends only the job it holds
// when the release arrives.
func (m *TranscodeManager) ReleaseRemoteTranscode(ctx context.Context, sessionID, transcodeNodeURL, startID string) error {
	return m.deleteRemoteTranscode(ctx, sessionID, transcodeNodeURL, false, startID)
}

// LockSessionLifecycle acquires the per-session lifecycle mutex and returns a
// release func. Every path that spawns ffmpeg into a session's output directory
// (fresh start, restart, reconstruct) must hold it across "check existing → spawn
// → register" so two paths never run concurrent writers against the same dir. The
// lock is refcounted: the map entry is dropped once the last holder/waiter
// releases, so the map stays bounded.
func (m *TranscodeManager) LockSessionLifecycle(sessionID string) func() {
	m.lifecycleMu.Lock()
	if m.lifecycleLocks == nil {
		m.lifecycleLocks = make(map[string]*lifecycleLock)
	}
	lk := m.lifecycleLocks[sessionID]
	if lk == nil {
		lk = &lifecycleLock{}
		m.lifecycleLocks[sessionID] = lk
	}
	lk.refs++
	m.lifecycleMu.Unlock()

	lk.mu.Lock()
	return func() {
		lk.mu.Unlock()
		m.lifecycleMu.Lock()
		lk.refs--
		if lk.refs == 0 {
			delete(m.lifecycleLocks, sessionID)
		}
		m.lifecycleMu.Unlock()
	}
}

// RestartSessionLocked re-spawns ts under the per-session lifecycle lock so a
// restart (audio-switch or segment-recovery) can never race a fresh start,
// reconstruct, or another restart into the same output directory — the
// concurrent-writer corruption the lifecycle lock exists to prevent. It holds
// the lock only across the cancel→respawn transition inside Restart and
// releases it before the caller waits on segments. Under the lock it confirms
// ts is still the live mapped session; if a concurrent teardown or reconstruct
// replaced it, the stale handle is not re-spawned and ErrSessionSuperseded is
// returned.
func (m *TranscodeManager) RestartSessionLocked(ctx context.Context, sessionID string, ts *TranscodeSession, seekSeconds float64, startSegment int) error {
	return m.restartSessionLocked(sessionID, ts, func() error {
		return ts.Restart(ctx, seekSeconds, startSegment)
	})
}

// RestartSegmentLocked resolves and restarts one missing HLS segment under the
// per-session lifecycle lock. Copy-video resolution reads the current manifest,
// so keeping resolution and restart inside the same lock preserves the mapping
// it observed. seenGeneration is the GenerationStartedAt of the progress the
// restart was decided on (see TranscodeSession.RestartSegmentSince).
func (m *TranscodeManager) RestartSegmentLocked(
	ctx context.Context,
	sessionID string,
	ts *TranscodeSession,
	segNum int,
	seenGeneration time.Time,
) (SegmentRecoveryTarget, bool, error) {
	var target SegmentRecoveryTarget
	var ok bool
	err := m.restartSessionLocked(sessionID, ts, func() error {
		var restartErr error
		target, ok, restartErr = ts.RestartSegmentSince(ctx, segNum, seenGeneration)
		return restartErr
	})
	return target, ok, err
}

// RecoverCleanupLocked retries a failed stale-output cleanup on ts under the
// per-session lifecycle lock with a bounded timeout so playlist-only retries
// recover once directory permissions are restored. Callers whose ctx is
// canceled before or while waiting for the lifecycle lock return ctx.Err()
// without launching FFmpeg.
func (m *TranscodeManager) RecoverCleanupLocked(ctx context.Context, sessionID string, ts *TranscodeSession) error {
	if m == nil || ts == nil || !ts.NeedsCleanupRecovery() {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return m.restartSessionLocked(sessionID, ts, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !ts.NeedsCleanupRecovery() {
			return nil
		}
		recoverCtx, cancel := context.WithTimeout(ctx, cleanupRecoveryTimeout)
		defer cancel()
		return ts.RecoverPendingCleanup(recoverCtx)
	})
}

func (m *TranscodeManager) restartSessionLocked(sessionID string, ts *TranscodeSession, restart func() error) error {
	unlock := m.LockSessionLifecycle(sessionID)
	defer unlock()
	if live := m.GetTranscodeSession(sessionID); live != ts {
		return ErrSessionSuperseded
	}
	return restart()
}

// RestartSessionLockedWithCopySeekAnchor is RestartSessionLocked with the
// resolved keyframe origin for a legacy copy-video seek restart.
func (m *TranscodeManager) RestartSessionLockedWithCopySeekAnchor(
	ctx context.Context,
	sessionID string,
	ts *TranscodeSession,
	seekSeconds float64,
	startSegment int,
	streamOriginSeconds float64,
) error {
	return m.restartSessionLocked(sessionID, ts, func() error {
		return ts.RestartWithCopySeekAnchor(ctx, seekSeconds, startSegment, streamOriginSeconds)
	})
}

// markReconstructing records that sessionID's ffmpeg is mid-reconstruct and
// returns a release func to clear it. Cleanup unions this set with the live map
// so a dir being rebuilt is never reaped before it registers.
func (m *TranscodeManager) markReconstructing(sessionID string) func() {
	if m == nil || sessionID == "" {
		return func() {}
	}
	m.inFlightMu.Lock()
	if m.reconstructInFlight == nil {
		m.reconstructInFlight = make(map[string]struct{})
	}
	m.reconstructInFlight[sessionID] = struct{}{}
	m.inFlightMu.Unlock()
	return func() {
		m.inFlightMu.Lock()
		delete(m.reconstructInFlight, sessionID)
		m.inFlightMu.Unlock()
	}
}

// SessionLoadStatus is the outcome of LoadOrReconstructSession, letting each
// handler render its own error shape (native vs jellycompat) without the manager
// touching the http response.
type SessionLoadStatus int

const (
	// SessionLoaded: a live or reconstructed session is returned, ownership ok.
	SessionLoaded SessionLoadStatus = iota
	// SessionMissing: no live session and no usable card (genuine not-found).
	SessionMissing
	// SessionLoadFailed: the session backend errored (not a clean miss).
	SessionLoadFailed
	// SessionForbidden: a live session exists but belongs to another user.
	SessionForbidden
	// SessionUnavailable: a playback session was recoverable from its signed
	// recipe, but its local transcode runtime could not be reconstructed. The
	// failure is retryable and no provisional playback session remains visible.
	SessionUnavailable
	// SessionUnauthorized: the live session negotiated authenticated media
	// requests, but this request has no authenticated user identity.
	SessionUnauthorized
)

// LoadOrReconstructSession is the single front door every serve handler uses to
// obtain a playback Session: it looks the session up via getSession and, on a
// not-found miss (e.g. after a restart), reconstructs it from the recipe card,
// re-binding ownership to the live caller. The two-factor ownership rule is
// preserved exactly — a live session with a non-zero, mismatched caller is
// refused; reconstruct itself refuses a zero/mismatched caller — so this widens
// no access. A live session that requires media authorization additionally
// refuses a caller with no identity at all. getSession is supplied by the caller
// (its SessionManager.GetSession) so the manager needs no direct handle on the
// manager type.
//
// card is the reconstruction recipe the caller decoded from the verified stream
// token the client presented, or, for a header-authenticated session, the API's
// validated server-side recovery card (nil when neither exists). It is the sole
// descriptor source, so a not-found session with a nil card is a genuine miss.
func (m *TranscodeManager) LoadOrReconstructSession(ctx context.Context, getSession func(string) (*Session, error), sessionID string, requestUserID int, card *RecipeCard) (*Session, SessionLoadStatus) {
	session, status, _ := m.LoadOrReconstructSessionDetail(ctx, getSession, sessionID, requestUserID, card)
	return session, status
}

// LoadOrReconstructSessionDetail is LoadOrReconstructSession plus whether the
// session it returned was rebuilt from the card rather than found live.
//
// A handler needs the distinction when the card pins a route that may have been
// withdrawn since it was signed: a live session was already re-decided by
// whatever withdrew it, while a reconstruction replays the recipe verbatim and
// has to re-check it. See the copy-safety refusal on the stream serve path.
func (m *TranscodeManager) LoadOrReconstructSessionDetail(ctx context.Context, getSession func(string) (*Session, error), sessionID string, requestUserID int, card *RecipeCard) (*Session, SessionLoadStatus, bool) {
	session, err := getSession(sessionID)
	if err != nil {
		if !errors.Is(err, ErrSessionNotFound) {
			return nil, SessionLoadFailed, false
		}
		// A nil manager (documented optional on StreamHandler) cannot reconstruct,
		// so a missing session is simply not-found rather than a panic.
		if m == nil || card == nil {
			return nil, SessionMissing, false
		}
		// Lost the in-memory session (e.g. restart): rebuild it from the token's
		// recipe. ReconstructSession re-binds the session to the card owner and
		// refuses a non-zero caller that mismatches it (a zero caller is allowed for
		// the authless bearer routes), so a nil result here is a genuine not-found.
		session = m.ReconstructSession(ctx, sessionID, requestUserID, *card)
		if session == nil {
			return nil, SessionMissing, false
		}
		return session, SessionLoaded, true
	}
	// Live session: enforce the existing ownership check. A zero caller is
	// allowed (these routes treat the session UUID as a bearer when auth is
	// optional); a non-zero mismatch is refused.
	//
	// A session that negotiated header-authenticated media is the exception: its
	// UUID is a route identifier and never a credential, so an unauthenticated
	// caller is refused here — at the front door every serve handler shares —
	// rather than at each handler's own fast path. Sessions that never
	// negotiated the mode (legacy v3 and jellycompat alike) keep the bearer
	// behavior unchanged.
	if requestUserID == 0 && session.RequireMediaAuthorization {
		return nil, SessionUnauthorized, false
	}
	if requestUserID != 0 && session.UserID != requestUserID {
		return nil, SessionForbidden, false
	}
	return session, SessionLoaded, false
}

type transcodeLoadResult struct {
	session *Session
	runtime *TranscodeSession
	status  SessionLoadStatus
	err     error
}

// LoadOrReconstructTranscode atomically recovers the playback Session and its
// local TranscodeSession for native manifest/segment serving. A failed runtime
// rebuild rolls back only the exact playback Session inserted by that attempt;
// concurrent legitimate successors survive. Concurrent serve requests
// serialize the whole operation, so each re-checks state only after the prior
// attempt has either committed or rolled back.
func (m *TranscodeManager) LoadOrReconstructTranscode(
	ctx context.Context,
	getSession func(string) (*Session, error),
	sessionID string,
	requestUserID int,
	requestedSegment int,
	card *RecipeCard,
) (*Session, *TranscodeSession, SessionLoadStatus) {
	session, runtime, status, _ := m.LoadOrReconstructTranscodeWithError(ctx, getSession, sessionID, requestUserID, requestedSegment, card)
	return session, runtime, status
}

func (m *TranscodeManager) LoadOrReconstructTranscodeWithError(
	ctx context.Context,
	getSession func(string) (*Session, error),
	sessionID string,
	requestUserID int,
	requestedSegment int,
	card *RecipeCard,
) (*Session, *TranscodeSession, SessionLoadStatus, error) {
	if m == nil {
		return nil, nil, SessionMissing, nil
	}
	if card != nil {
		if card.SessionID == "" || card.SessionID != sessionID {
			return nil, nil, SessionMissing, nil
		}
		if requestUserID != 0 && requestUserID != card.UserID {
			return nil, nil, SessionMissing, nil
		}
	}

	// Serialize the whole playback+runtime attempt separately from the runtime's
	// own lifecycle lock. A waiter re-checks state after rollback/success and
	// therefore never observes a failed leader's provisional session as loaded.
	// This is deliberately separate from the runtime-only singleflight below: a
	// waiter must re-check the playback Session after the prior attempt finishes.
	unlock := m.LockSessionLifecycle("tone-map-reconstruct\x00" + sessionID)
	defer unlock()
	result := m.doLoadOrReconstructTranscode(ctx, getSession, sessionID, requestUserID, requestedSegment, card)
	if result.session != nil && requestUserID != 0 && result.session.UserID != requestUserID {
		return nil, nil, SessionForbidden, nil
	}
	return result.session, result.runtime, result.status, result.err
}

func (m *TranscodeManager) doLoadOrReconstructTranscode(
	ctx context.Context,
	getSession func(string) (*Session, error),
	sessionID string,
	requestUserID int,
	requestedSegment int,
	card *RecipeCard,
) transcodeLoadResult {
	atomicSessions, ok := m.Sessions.(atomicSessionReconstructor)
	if !ok {
		return transcodeLoadResult{status: SessionLoadFailed}
	}
	// Capture before reading the snapshot so a concurrent replacement cannot
	// authorize this reconstruction to publish stale facts onto its successor.
	expected, revision := atomicSessions.CaptureReconstructedExecution(sessionID)
	session, err := getSession(sessionID)
	var inserted *Session
	if err != nil {
		if !errors.Is(err, ErrSessionNotFound) {
			return transcodeLoadResult{status: SessionLoadFailed}
		}
		if card == nil {
			return transcodeLoadResult{status: SessionMissing}
		}
		session, inserted, _ = m.reconstructSession(ctx, sessionID, requestUserID, *card, true)
		if session == nil {
			return transcodeLoadResult{status: SessionMissing}
		}
		if inserted != nil {
			expected, revision = inserted, 0
		}
	}
	if requestUserID != 0 && session.UserID != requestUserID {
		return transcodeLoadResult{status: SessionForbidden}
	}
	if runtime := m.GetTranscodeSession(sessionID); runtime != nil {
		return m.completeTranscodeLoad(atomicSessions, getSession, session, expected, revision, runtime)
	}
	// Remote transcodes keep running on their owning node; only the playback
	// Session needs reconstructing on this API process. A reconstructed session
	// still needs its tone-map mode confirmed from the card: the reconstruct
	// defers it so the live executor's confirmation wins when a runtime exists.
	if session.TranscodeNodeURL != "" {
		if inserted != nil {
			current := atomicSessions.ConfirmReconstructedExecution(inserted, 0, card.ToneMapMode, card.EffectiveEncoderHWAccel())
			if current == nil {
				return transcodeLoadResult{status: SessionMissing}
			}
			session = current
		}
		return transcodeLoadResult{session: session, status: SessionLoaded}
	}
	// An HLS remux still needs FFmpeg to package the copied video.
	hlsRemux := session.PlayMethod == PlayRemux && card != nil && card.isJellyfinHLSRemux()
	if session.PlayMethod != PlayTranscode && !hlsRemux {
		if inserted != nil {
			atomicSessions.ConfirmReconstructedExecution(inserted, 0, card.ToneMapMode, card.EffectiveEncoderHWAccel())
		}
		return transcodeLoadResult{session: session, status: SessionLoaded}
	}
	if card == nil {
		return transcodeLoadResult{session: session, status: SessionMissing}
	}

	runtime, reconstructErr := m.ReconstructTranscodeWithError(ctx, sessionID, requestedSegment, *card)
	if runtime == nil {
		if inserted != nil {
			atomicSessions.RollbackReconstructedToneMap(inserted)
		}
		return transcodeLoadResult{status: SessionUnavailable, err: reconstructErr}
	}
	return m.completeTranscodeLoad(atomicSessions, getSession, session, expected, revision, runtime)
}

func (m *TranscodeManager) completeTranscodeLoad(
	atomicSessions atomicSessionReconstructor,
	getSession func(string) (*Session, error),
	session, expected *Session,
	revision uint64,
	runtime *TranscodeSession,
) transcodeLoadResult {
	if expected != nil {
		opts := runtime.Opts()
		current := atomicSessions.ConfirmReconstructedExecution(expected, revision, opts.ToneMapMode, opts.EffectiveEncoderHWAccel())
		if current == nil {
			m.CloseTranscodeSessionIf(session.ID, runtime, "")
			return transcodeLoadResult{status: SessionMissing}
		}
	}
	// The session can be gone although nothing above expected one. No other
	// request would then close the runtime.
	if m.CloseTranscodeSessionIfSessionGone(session.ID, runtime, func() bool {
		_, err := getSession(session.ID)
		return !errors.Is(err, ErrSessionNotFound)
	}) {
		return transcodeLoadResult{status: SessionMissing}
	}
	if current, err := getSession(session.ID); err == nil {
		session = current
	}
	return transcodeLoadResult{session: session, runtime: runtime, status: SessionLoaded}
}

// ReconstructSession rebuilds the in-memory playback Session from a persisted
// recipe card after the server lost its state (restart). It re-binds the session
// to the live authenticated caller and refuses if ownership cannot be confirmed.
// Returns the (re)registered session, or nil if reconstruct is not possible (no
// card, ownership mismatch, or unsupported session manager).
func (m *TranscodeManager) ReconstructSession(ctx context.Context, sessionID string, requestUserID int, card RecipeCard) *Session {
	session, _ := m.ReconstructSessionWithError(ctx, sessionID, requestUserID, card)
	return session
}

// ReconstructSessionWithError is ReconstructSession that also returns the
// admission error (ErrTooManyStreams, ErrTooManyTranscodes,
// ErrTranscodingDisabled or ErrAudioTranscodingDisabled) when the user's
// limits refused the rebuild. Every other refusal returns a nil session and a
// nil error.
func (m *TranscodeManager) ReconstructSessionWithError(ctx context.Context, sessionID string, requestUserID int, card RecipeCard) (*Session, error) {
	session, _, err := m.reconstructSession(ctx, sessionID, requestUserID, card, false)
	return session, err
}

// The versioned copy recipe selects the HLS runtime. Jellyfin admission
// counts it as a remux only when the recipe explicitly copies video.
func (c RecipeCard) isJellyfinHLSRemux() bool {
	return c.IsJellyfinCompat && c.PlayMethod == playMethodCopyFMP4V1 && c.VideoStreamCopy()
}

// reconstructSession returns a nil session when it cannot rebuild, with the
// admission error when the user's limits refused it.
func (m *TranscodeManager) reconstructSession(ctx context.Context, sessionID string, requestUserID int, card RecipeCard, deferToneMapConfirmation bool) (*Session, *Session, error) {
	s := m.rebuiltSession(ctx, sessionID, requestUserID, card, deferToneMapConfirmation)
	if s == nil {
		return nil, nil, nil
	}
	session, err := m.registerReconstructedSession(ctx, s)
	if err != nil {
		return nil, nil, err
	}
	slog.InfoContext(ctx, "playback session reconstructed from recipe card", "component", "playback",
		"session", sessionID, "playback_session_id", sessionID, "user", card.UserID, "method", s.PlayMethod)
	var inserted *Session
	if session == s {
		inserted = s
		if card.PreparingParty && m.TrackPartyPreparation != nil {
			m.TrackPartyPreparation(sessionID)
		}
	}
	return session, inserted, nil
}

// rebuiltSession returns the unregistered playback Session a recipe card
// describes, or nil when the card is unusable for sessionID and the caller.
func (m *TranscodeManager) rebuiltSession(ctx context.Context, sessionID string, requestUserID int, card RecipeCard, deferToneMapConfirmation bool) *Session {
	if m == nil || m.Sessions == nil {
		return nil
	}
	if card.SessionID == "" || card.SessionID != sessionID {
		// The token's recipe must be for the session id in the URL; a mismatch is
		// a forged or stale request.
		return nil
	}
	if err := ValidateCopyFMP4RecipeCard(card); err != nil {
		slog.WarnContext(ctx, "transcode reconstruct copy recipe rejected", "component", "playback",
			"session", sessionID, "playback_session_id", sessionID, "error", err)
		return nil
	}
	// Re-bind ownership to the card owner. A zero caller is allowed (the authless
	// transcode delivery routes — HLS master.m3u8 / segment — treat the session
	// UUID as the bearer credential when auth is optional); a non-zero caller that
	// mismatches the card owner is refused. Either way the reconstructed session is
	// bound to card.UserID, never to the request's user.
	if requestUserID != 0 && requestUserID != card.UserID {
		slog.WarnContext(ctx, "transcode reconstruct ownership rejected", "component", "playback",
			"session", sessionID, "playback_session_id", sessionID,
			"request_user", requestUserID, "card_user", card.UserID)
		return nil
	}

	// An empty PlayMethod is a card written before direct/remux were
	// reconstructable; treat it as a transcode (the only kind then persisted).
	method := card.PlayMethod
	if card.isJellyfinHLSRemux() {
		method = PlayRemux
	} else if method == "" || method == playMethodCopyFMP4V1 {
		method = PlayTranscode
	}

	toneMapMode := card.ToneMapMode
	if deferToneMapConfirmation && method == PlayTranscode {
		toneMapMode = ""
	}
	if m.RestoreReconstructedClient != nil && card.ClientName == "" && card.ClientUserAgent == "" && card.DeviceID == "" {
		m.RestoreReconstructedClient(ctx, &card)
	}
	s := &Session{
		PreparingParty:                card.PreparingParty,
		IsPaused:                      card.PreparingParty,
		ID:                            card.SessionID,
		UserID:                        card.UserID,
		ProfileID:                     card.ProfileID,
		MediaFileID:                   card.MediaFileID,
		StartedAt:                     card.OriginalStartedAt,
		PlayMethod:                    method,
		BasePlayMethod:                method,
		TranscodeNodeURL:              card.TranscodeNodeURL,
		TranscodeTransportID:          card.TranscodeTransportID,
		RoutingNetworkProvider:        card.RoutingNetworkProvider,
		StreamLocation:                card.StreamLocation,
		RoutingWorkload:               card.RoutingWorkload,
		RoutingExecution:              card.RoutingExecution,
		RoutingExecutionNodeID:        card.RoutingExecutionNodeID,
		RoutingEgress:                 card.RoutingEgress,
		RoutingEgressNodeID:           card.RoutingEgressNodeID,
		MediaTransport:                card.MediaTransport,
		PathGeneration:                card.PathGeneration,
		AudioTrackIndex:               card.AudioTrackIndex,
		TranscodeAudio:                card.TranscodeAudio,
		RemuxDVMode:                   card.RemuxDVMode,
		RemuxResumeLeadingPictureDrop: card.RemuxResumeLeadingPictureDrop,
		TargetResolution:              card.TargetResolution,
		TargetVideoCodec:              card.TargetCodecVideo,
		TargetAudioCodec:              card.TargetCodecAudio,
		SourceAudioChannels:           card.SourceAudioChannels,
		TargetAudioChannels:           card.TargetAudioChannels,
		TargetAudioBitrateKbps:        card.TargetAudioBitrateKbps,
		TargetBitrateKbps:             card.TargetBitrateKbps,
		TranscodeHWAccel:              card.EffectiveEncoderHWAccel(),
		ToneMapMode:                   toneMapMode,
		// Client metadata survives the restart so the admin views keep the
		// client label and Jellyfin identification for the session's lifetime.
		ClientName:       clientmetadata.NormalizeName(card.ClientName),
		ClientVersion:    normalizeClientMetadataValue(card.ClientVersion, 64),
		ClientBuild:      normalizeClientMetadataValue(card.ClientBuild, 64),
		ClientChannel:    normalizeClientMetadataValue(card.ClientChannel, 32),
		ClientUserAgent:  normalizeClientMetadataValue(card.ClientUserAgent, 512),
		DeviceID:         normalizeClientMetadataValue(card.DeviceID, 128),
		DevicePlatform:   normalizeClientMetadataValue(card.DevicePlatform, 40),
		Origin:           storedPlayOrigin(card.Origin),
		IsJellyfinCompat: card.IsJellyfinCompat,
		// So do the reasons the admin views give for the adaptation.
		AdaptationReasons: NormalizeAdaptationReasons(card.AdaptationReasons),
		Subtitle:          card.Subtitle,
		// The card carries no address; the media request rebuilding the
		// session comes from the viewer's player.
		ClientIP: clientip.FromContext(ctx),
		// Preserve the byte-affecting recipe so an audio switch after a restart
		// rebuilds the same stream (subtitles/cadence) instead of dropping them.
		SubtitleTrackIndex: card.SubtitleTrackIndex,
		SubtitleBurnIn:     card.SubtitleBurnIn,
		SegmentDuration:    card.SegmentDuration,
		// Only a server-side card for a header-authenticated session sets these;
		// a token's claims never do, so token reconstruction is unchanged.
		RequireMediaAuthorization:  card.RequireMediaAuthorization,
		RequestedMediaFileID:       card.RequestedMediaFileID,
		DisableProgressPersistence: card.DisableProgressPersistence,
	}
	if card.VideoStreamCopy() {
		// A copy applies neither target; the card keeps them only to match and
		// rebuild the negotiated stream, so the admin views must not show them.
		s.TargetResolution, s.TargetBitrateKbps = "", 0
	}
	if card.IsTranscodeRecipe() {
		s.OutputContainer = HLSOutputContainer(card.TranscodeOpts("", "", nil))
		s.OutputProtocol = OutputProtocolHLS
	} else if method == PlayRemux {
		s.OutputContainer, s.OutputProtocol = OutputContainerFMP4, OutputProtocolHTTP
	}
	if m.RestoreReconstructedWatch != nil {
		if watch, ok := m.RestoreReconstructedWatch(ctx, sessionID); ok {
			s.Watch = watch
		}
	}
	if shared, ok := m.Sessions.(interface {
		SharedProgressAt(ctx context.Context, sessionID string) time.Time
	}); ok {
		s.LastPlaybackAt = shared.SharedProgressAt(ctx, sessionID)
	}
	return s
}

// registerReconstructedSession enforces the same per-user concurrency caps a
// fresh StartSession would, so a replayed token cannot reconstruct past the
// user's limit. Reconstructing the user's own surviving sessions still succeeds
// up to the cap; only the over-cap replay is rejected, with its admission error.
func (m *TranscodeManager) registerReconstructedSession(ctx context.Context, s *Session) (*Session, error) {
	session, err := m.Sessions.RegisterReconstructedWithLimits(ctx, s)
	if err == nil {
		return session, nil
	}
	// Admission denials must still refuse: a replayed token cannot reconstruct
	// past a current cap or after transcoding has been disabled for the user.
	if errors.Is(err, ErrTooManyStreams) || errors.Is(err, ErrTooManyTranscodes) || errors.Is(err, ErrTranscodingDisabled) || errors.Is(err, ErrAudioTranscodingDisabled) {
		slog.WarnContext(ctx, "playback session reconstruct refused by admission policy", "component", "playback",
			"session", s.ID, "playback_session_id", s.ID,
			"user", s.UserID, "method", s.PlayMethod, "error", err)
		return nil, err
	}
	// Otherwise the limit provider itself could not be evaluated (e.g. a
	// transient Postgres error during a post-restart reconstruct wave). Fail
	// open and admit the session WITHOUT the limit gate: denying here would
	// collapse a recoverable dependency error into a permanent 404 and stop
	// playback for a user who is within their limits. The cap will re-apply on
	// the next fresh StartSession once the provider recovers.
	slog.WarnContext(ctx, "playback session reconstruct admitting despite unevaluated limits (degraded; limit provider unavailable)", "component", "playback",
		"session", s.ID, "playback_session_id", s.ID,
		"user", s.UserID, "method", s.PlayMethod, "error", err)
	return m.Sessions.RegisterReconstructed(s), nil
}

// ReconstructTranscode rebuilds the in-memory TranscodeSession (and, if
// necessary, the ffmpeg process) for a session whose card survived a restart. It
// is only used for local/integrated transcodes (no transcode node URL).
//
// requestedSegment is the segment number the caller is fetching, or a negative
// value when there is no segment context (manifest path). When the client has
// advanced past the card's original start position, the rebuilt ffmpeg is spawned
// at that position so playback resumes near the requested segment instead of
// restarting from the original seek point and stalling while the segment-recovery
// machinery seeks forward.
//
// Reconstruction is single-flighted per session id: concurrent manifest and
// segment requests for the same lost session share one ffmpeg process rather than
// racing to spawn duplicates against the shared output directory. Spawns are
// additionally bounded by reconstructSem so a post-restart wave of buffered
// clients paces its ffmpeg launches instead of stampeding the host.
//
// NODE AFFINITY CONSTRAINT: this re-spawns ffmpeg on the LOCAL host. The playback
// SessionManager is per-process and not shared across API front-ends, but recipe
// cards are shared (Postgres). For an integrated transcode (empty
// TranscodeNodeURL) the card carries no owning-node identity, so if requests for
// one session are spread across multiple API front-ends WITHOUT sticky session
// affinity, each front-end that misses the in-memory session will reconstruct its
// OWN local ffmpeg — a split-brain with divergent segment dirs. Integrated
// transcode is therefore only safe single-front-end or with session affinity at
// the load balancer. Remote transcode-node sessions are served by relaying to
// their node. A front-end whose own copy of the session is stale (another
// front-end replanned it onto a node) can still reach this with the node's
// card, so a card with a TranscodeNodeURL is refused here rather than started
// locally.
//
// This constraint is currently documented, not enforced: a robust fix needs a
// per-session owning-instance claim in a store shared across front-ends (e.g.
// a shared Redis or the recipe store), so a front-end refuses to
// reconstruct an integrated session it does not own. The TranscodeManager has no
// such shared handle wired today — only per-process config/secret closures and
// in-memory maps — so the claim cannot be made cheaply here. Until a topology
// signal reaches the manager, deploy integrated transcode single-front-end or
// behind sticky session affinity. See M8.
// card is the reconstruction recipe decoded from the client's verified stream
// token; it carries the encode parameters formerly read from the Postgres store.
// Returns the live session, or nil if reconstruct was not possible.
func (m *TranscodeManager) ReconstructTranscode(ctx context.Context, sessionID string, requestedSegment int, card RecipeCard) *TranscodeSession {
	session, _ := m.ReconstructTranscodeWithError(ctx, sessionID, requestedSegment, card)
	return session
}

// ReconstructTranscodeWithError preserves execution-time recipe failures for
// callers that must distinguish stale source facts from transient validation.
func (m *TranscodeManager) ReconstructTranscodeWithError(ctx context.Context, sessionID string, requestedSegment int, card RecipeCard) (*TranscodeSession, error) {
	if m == nil {
		return nil, nil
	}
	if card.SessionID == "" || card.SessionID != sessionID {
		return nil, nil
	}

	// A concurrent reconstruct may already have registered the session; serve it
	// directly so we never enter single-flight only to discard a duplicate.
	if existing := m.GetTranscodeSession(sessionID); existing != nil {
		return existing, nil
	}
	// A card whose committed route runs on a node is served by relaying to that
	// node, never by an FFmpeg on this server. Without session affinity a
	// replica can hold a stale copy of a session that another replica replanned
	// onto a node, and must not start a second, local encode for it (#4601).
	// Moving a transcode here clears the node from the card before calling.
	if card.TranscodeNodeURL != "" {
		slog.WarnContext(ctx, "refusing to rebuild a node transcode on this server", "component", "playback",
			"session", sessionID, "playback_session_id", sessionID, "requested_segment", requestedSegment)
		return nil, nil
	}

	v, err, _ := m.reconstructGroup.Do(sessionID, func() (interface{}, error) {
		return m.doReconstructTranscode(ctx, sessionID, requestedSegment, card)
	})
	if err != nil || v == nil {
		return nil, err
	}
	session, _ := v.(*TranscodeSession)
	return session, nil
}

// fastResumeSeek decides whether a reconstructed ffmpeg should be spawned at the
// segment the client is actually requesting instead of the card's original
// start. Resuming near requestedSegment avoids a wait-then-seek-restart stall
// when the client has already played past the card position.
//
// The returned (segment, seekSeconds) maps via seg×SegmentDuration, which is
// ONLY valid for ENCODED transcodes: their forced keyframes make every segment
// exactly SegmentDuration long. COPY-mode segments inherit the source's variable
// GOP boundaries, so seg×dur lands on the wrong source time and desyncs A/V after
// a restart — so for copy-mode cards this returns ok=false and the caller keeps
// the card's original start, letting the manifest-driven segment recovery
// (RestartSeekTarget) seek forward once the rebuilt manifest exposes the real
// per-segment timing. A negative requestedSegment (manifest path, no segment
// context) and a non-advanced client also return ok=false.
func fastResumeSeek(card RecipeCard, requestedSegment int) (segment int, seekSeconds float64, ok bool) {
	if strings.EqualFold(card.TargetCodecVideo, "copy") {
		return 0, 0, false
	}
	if requestedSegment > card.StartSegmentNumber && card.SegmentDuration > 0 {
		return requestedSegment, float64(requestedSegment * card.SegmentDuration), true
	}
	return 0, 0, false
}

// doReconstructTranscode performs the actual rebuild for a single reconstruct
// leader. It is only ever invoked inside reconstructGroup.Do, so it is the sole
// writer racing to register sessionID for this session.
func (m *TranscodeManager) doReconstructTranscode(ctx context.Context, sessionID string, requestedSegment int, card RecipeCard) (*TranscodeSession, error) {
	// Only transcode cards drive ffmpeg reconstruction. Direct/remux sessions
	// reconstruct without a runtime and must never reach here; guard so a
	// direct/remux card ID cannot accidentally spawn an encode. An empty
	// PlayMethod is back-compat for a token minted before the discriminator
	// (transcode).
	if !card.IsTranscodeRecipe() {
		return nil, nil
	}
	if err := ValidateCopyFMP4RecipeCard(card); err != nil {
		return nil, err
	}

	// Mark in-flight for the whole rebuild so a concurrent cleanup never reaps the
	// output dir between spawn and map registration.
	release := m.markReconstructing(sessionID)
	defer release()

	cfg := m.runtimeConfig()
	outputDir := reconstructionOutputDir(cfg.TranscodeDir, sessionID, card.OutputSubdir)
	opts := card.TranscodeOpts(outputDir, cfg.FFmpegPath, m.logSink())
	opts.Reconstructed = true
	// Recipe cards preserve the original launch tuning, but a reconstruction is
	// not a fresh generation: restore the conservative manifest lead so recovery
	// never exposes a hardware encoder after only one fragment.
	opts.FastStart = false
	// Re-resolve environment-specific encode knobs from current config so an
	// operator config change applies to reconstructed sessions too.
	opts.HWAccel = cfg.HWAccel
	opts.HWDevice = cfg.HWDevice
	opts.SegmentRetentionSeconds = cfg.SegmentRetentionSeconds
	opts.TranscodePreset = NormalizeTranscodePreset(opts.TranscodePreset)

	// Serialize before taking a global pacing slot. A reconstruct stalled behind
	// another start for this session must not consume capacity needed by unrelated
	// sessions after a restart.
	unlock := m.LockSessionLifecycle(sessionID)
	defer unlock()
	if existing := m.GetTranscodeSession(sessionID); existing != nil {
		return existing, nil
	}

	// Bound executor probing and any child validation commands under the same
	// pacing slot as the eventual ffmpeg spawn. A canceled request must be able
	// to leave the queue before doing that work.
	slotRelease, ok := m.acquireReconstructSlot(ctx)
	if !ok {
		return nil, ctx.Err()
	}
	defer slotRelease()
	// Past admission the rebuild serves every request waiting on it, so its
	// probes and its start must not end with the request that triggered it.
	rebuildCtx := context.WithoutCancel(ctx)
	var toneMapErr error
	resolveToneMapExecutor := m.resolveToneMapExecutor
	if resolveToneMapExecutor == nil {
		resolveToneMapExecutor = ResolveToneMapExecutor
	}
	opts, toneMapErr = resolveToneMapExecutor(rebuildCtx, opts)
	if toneMapErr != nil {
		slog.ErrorContext(ctx, "reconstruct tone-map recipe unavailable", "component", "playback", "error", toneMapErr,
			"session", sessionID, "playback_session_id", sessionID)
		return nil, toneMapErr
	}

	// Resume near the segment the client is actually requesting. The card records
	// the original start; if the client has played past it, spawning ffmpeg at the
	// old position forces a wait-then-seek-restart cycle (a visible stall). Seeking
	// straight to requestedSegment avoids it. A negative requestedSegment (manifest
	// path) carries no segment context, so the card position stands.
	//
	if seg, seek, ok := fastResumeSeek(card, requestedSegment); ok {
		opts.StartSegmentNumber = seg
		opts.SeekSeconds = seek
	}

	startTranscode := m.startTranscode
	if startTranscode == nil {
		startTranscode = StartTranscode
	}
	newPipeline := m.autoTranscodePipeline
	if newPipeline == nil {
		newPipeline = NewAutoTranscodePipeline
	}
	// Under hw_accel=auto a reconstruct walks the same safer paths as a fresh
	// start, keeping a slow process rather than duplicating it. Every other
	// recipe starts once, and only one that decodes on the GPU is waited on,
	// so a decoder that rejects the source can move to CPU decoding.
	transcodeSession, err := StartReconstructTranscode(rebuildCtx, newPipeline(rebuildCtx, opts), TranscodeStartup{Start: startTranscode})
	if err != nil {
		slog.ErrorContext(ctx, "reconstruct transcode start failed", "component", "playback", "error", err, "session", sessionID, "playback_session_id", sessionID)
		return nil, err
	}

	// Register under the map lock. The lifecycle lock guarantees no other path
	// registered since the re-check above; the existing-check is kept as defensive
	// belt-and-braces, closing only the duplicate ffmpeg process (never the shared
	// output dir the winner serves) on the should-be-impossible race.
	m.transcodeMu.Lock()
	if m.shuttingDown {
		m.transcodeMu.Unlock()
		_ = transcodeSession.Close()
		return nil, context.Canceled
	}
	if existing := m.transcodes[sessionID]; existing != nil {
		m.transcodeMu.Unlock()
		_ = transcodeSession.CloseProcess()
		return existing, nil
	}
	m.transcodes[sessionID] = transcodeSession
	m.transcodeMu.Unlock()

	// Mirror the handler's start path: re-arm the throttler and exit monitor
	// after every Restart of this reconstructed session, so seek/audio-switch
	// restarts keep the same wiring as a freshly started transcode.
	transcodeSession.SetRestartHook(func(ctx context.Context) {
		if m.StartThrottler != nil {
			m.StartThrottler(ctx, transcodeSession)
		}
		m.MonitorLocalTranscodeExit(sessionID, transcodeSession)
	})

	m.StartInitialThrottler(ctx, transcodeSession)
	m.MonitorLocalTranscodeExit(sessionID, transcodeSession)
	slog.InfoContext(ctx, "transcode process reconstructed from recipe card", "component", "playback",
		"session", sessionID, "playback_session_id", sessionID,
		"requested_segment", requestedSegment, "start_segment_number", opts.StartSegmentNumber)
	return transcodeSession, nil
}

// initialThrottleSettingsTimeout bounds the settings read behind a transcode's
// first throttler start. A rebuild holds the session lifecycle lock and a
// reconstruct slot across that read, so a stalled database must not keep them.
const initialThrottleSettingsTimeout = 5 * time.Second

// StartInitialThrottler starts the throttler for a transcode that was just
// started or rebuilt. The transcode outlives the request that asked for it, so
// the settings read is detached from that request and bounded instead. A
// restart hook calls StartThrottler with the context Restart gives it, which
// ends when the session closes or restartHookTimeout passes.
func (m *TranscodeManager) StartInitialThrottler(ctx context.Context, ts *TranscodeSession) {
	if m.StartThrottler == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), initialThrottleSettingsTimeout)
	defer cancel()
	m.StartThrottler(ctx, ts)
	if ctx.Err() != nil {
		slog.WarnContext(ctx, "transcode throttle settings read timed out; the transcode may run unthrottled until its next restart",
			"component", "playback", "playback_session_id", ts.Opts().SessionID, "timeout", initialThrottleSettingsTimeout)
	}
}

func reconstructionOutputDir(root, sessionID, signedSubdir string) string {
	outputSubdir := sessionID
	if candidate := filepath.Clean(signedSubdir); candidate != "." && !filepath.IsAbs(candidate) && candidate != ".." && !strings.HasPrefix(candidate, ".."+string(filepath.Separator)) {
		first, _, _ := strings.Cut(candidate, string(filepath.Separator))
		if first == sessionID || strings.HasPrefix(first, sessionID+"-") {
			outputSubdir = candidate
		}
	}
	return filepath.Join(root, outputSubdir)
}

// MonitorLocalTranscodeExit watches a local ffmpeg process and, on an error exit,
// drops the dead transcode (see closeCrashedTranscode). The playback session
// stays: the client's next segment request or replan rebuilds the transcode at
// its position, and a client that never returns lets the session expire.
// A clean exit (no error) leaves the segments servable until the client stops.
// A stopped session awaiting stale-output cleanup recovery keeps its pending
// restart target while its playback session remains live (bounded by session
// expiration and CleanupOrphanedTranscodes).
// A failure the session answers by restarting on CPU decode is restarted here
// instead (see restartCrashedOnCPUDecode).
func (m *TranscodeManager) MonitorLocalTranscodeExit(sessionID string, session *TranscodeSession) {
	if m == nil || sessionID == "" || session == nil {
		return
	}

	done := session.Done()
	if done == nil {
		return
	}

	go func() {
		<-done
		time.Sleep(2 * time.Second)

		m.transcodeMu.RLock()
		current := m.transcodes[sessionID]
		m.transcodeMu.RUnlock()
		if current != session {
			return
		}
		// When ffmpeg exits cleanly (no error), the segments are fully written and
		// should remain servable until the client stops the session. This is
		// critical for copy-mode where ffmpeg finishes writing all content much
		// faster than real-time playback. Only drop the transcode on error exits.
		//
		// Both facts come from one read: a segment request can restart the
		// transcode between separate reads, and its replacement must not be
		// dropped for the crash it recovered from.
		crashed, restartsOnCPU := session.crashState()
		if !crashed {
			if session.NeedsCleanupRecovery() {
				if getter, ok := m.Sessions.(interface {
					GetSession(string) (*Session, error)
				}); ok {
					m.CloseTranscodeSessionIfSessionGone(sessionID, session, func() bool {
						_, err := getter.GetSession(sessionID)
						return !errors.Is(err, ErrSessionNotFound)
					})
				}
			}
			return
		}
		if restartsOnCPU && m.restartCrashedOnCPUDecode(sessionID, session) {
			return
		}

		m.closeCrashedTranscode(sessionID, session, restartsOnCPU)
	}()
}

// closeCrashedTranscode frees what a crashed local transcode holds (its output
// directory, device reservation and transcode map entry) and leaves its
// playback session to the client (#5336). It runs under the session lifecycle
// lock that restarts and rebuilds hold, and only while session is still the
// registered transcode and still crashed (a failed restart counts): a segment
// request that restarted it, even one whose FFmpeg has since finished cleanly,
// or registered a successor in the meantime keeps what it started.
// sawCPUFallback reports whether the crash this monitor saw qualified for the
// CPU-decode fallback. When it did not and the session's crash now does, a
// restart crashed in the meantime; its own monitor answers that crash with
// the fallback, so this cleanup leaves it.
func (m *TranscodeManager) closeCrashedTranscode(sessionID string, session *TranscodeSession, sawCPUFallback bool) {
	unlock := m.LockSessionLifecycle(sessionID)
	defer unlock()
	crashed, restartsOnCPU := session.crashState()
	if !crashed || (restartsOnCPU && !sawCPUFallback) {
		return
	}
	m.CloseTranscodeSessionIf(sessionID, session, "")
}

// restartCrashedOnCPUDecode restarts a crashed session whose restart moves it
// to CPU decode and reports whether it should stay registered. Tearing it down
// would let the client reconstruct it on GPU decode, which fails at the same
// frame, and a stream whose playlist lists only produced segments never asks
// for the missing one.
func (m *TranscodeManager) restartCrashedOnCPUDecode(sessionID string, session *TranscodeSession) bool {
	ctx := context.Background()
	keep := true
	err := m.restartSessionLocked(sessionID, session, func() error {
		crashed, restartsOnCPU := session.crashState()
		if !restartsOnCPU {
			// A segment request restarted it while this waited for the lock.
			// Keep it unless that restart failed as well.
			keep = !crashed
			return nil
		}
		// Resume at the client's position, as a segment request would, so the
		// pruner and throttler keep a true view of it. Segments FFmpeg had
		// produced beyond that point are encoded again.
		_, _, err := session.RestartSegment(ctx, session.LastRequestedSegment())
		return err
	})
	if errors.Is(err, ErrSessionSuperseded) {
		return true
	}
	if err != nil {
		slog.WarnContext(ctx, "restarting a crashed transcode with CPU decoding failed; tearing it down",
			"component", "playback",
			"playback_session_id", sessionID,
			"error", err,
		)
		return false
	}
	return keep
}

// CloseTranscodeSession stops a transcode session. If transcodeNodeURL is
// non-empty, sends DELETE to the remote transcode node. Otherwise closes the
// local session.
//
// Under token-carried reconstruction there is no durable card to drop: a stopped
// session simply stops being served, and its segment dir is reaped by the
// in-memory-liveness + age cleanup once no live token could still reconstruct it
// (see CleanupOrphanedTranscodes). A remote node fences the stopped transport
// for the token lifetime, so its still-valid tokens cannot rebuild it there.
func (m *TranscodeManager) CloseTranscodeSession(sessionID, transcodeNodeURL string) {
	// Clean up local session if one exists (defensive).
	m.transcodeMu.Lock()
	session := m.transcodes[sessionID]
	delete(m.transcodes, sessionID)
	m.transcodeMu.Unlock()
	if session != nil {
		_ = session.Close()
	}

	m.StopRemoteTranscode(sessionID, transcodeNodeURL)
}

// StartShutdownCleanup closes every local transcode when ctx is canceled and
// returns a channel closed after cleanup finishes.
func (m *TranscodeManager) StartShutdownCleanup(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	if m == nil || ctx == nil {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		<-ctx.Done()

		m.transcodeMu.Lock()
		m.shuttingDown = true
		transcodes := m.transcodes
		m.transcodes = make(map[string]*TranscodeSession)
		m.transcodeMu.Unlock()
		// Close without the lifecycle lock. A restart holds that lock through
		// its restart hook, which can block on the FFmpeg context only Close
		// cancels. Close itself waits for a restart in flight, and none starts
		// after it: the session is gone from the map and refuses restarts.
		for _, session := range transcodes {
			if session != nil {
				_ = session.Close()
			}
		}
	}()
	return done
}

// CloseTranscodeSessionIf tears down a transcode session only when the live map
// still holds the exact session the caller observed dying (expected). This is
// the crash path: between a local ffmpeg's error exit and this teardown, a
// concurrent reconstruct can register a fresh successor under the same id. An
// unconditional close would delete+Close() that live successor — and Close()
// removes the shared output dir out from under it. Comparing under the same lock
// that reconstruct registers through makes the swap atomic: a non-matching entry
// is left untouched. The remote-DELETE still fires for the matched case (and is
// skipped entirely when the local successor already won, since there is nothing
// of ours to stop).
//
// Returns true iff the live entry still matched expected and was torn down;
// false iff a different (successor) or nil session held the slot and was left
// untouched. Callers MUST treat this return as the authoritative gate for any
// further teardown of what the expected transcode served: when it is false, a
// successor owns the id and must not be disturbed.
func (m *TranscodeManager) CloseTranscodeSessionIf(sessionID string, expected *TranscodeSession, transcodeNodeURL string) bool {
	m.transcodeMu.Lock()
	current := m.transcodes[sessionID]
	if current != expected {
		// A successor (or an already-completed close) holds the slot; leave it.
		m.transcodeMu.Unlock()
		return false
	}
	delete(m.transcodes, sessionID)
	m.transcodeMu.Unlock()
	if expected != nil {
		_ = expected.Close()
	}

	m.StopRemoteTranscode(sessionID, transcodeNodeURL)
	return true
}

// CloseTranscodeSessionIfSessionGone is for a start or rebuild that may have
// registered expected after its playback session ended: whatever removed the
// session closed the transcode first and found none. It reports whether
// hasSession found no session for sessionID, and in that case tears down
// expected if it is still the registered transcode.
//
// hasSession is read under the transcode map lock, which a request also takes
// to adopt a registered transcode after it has registered the session again.
// So either that request registered the session before this read, which then
// finds it, or it reads the map after the removal and starts its own
// transcode. A check followed by CloseTranscodeSessionIf would close a
// transcode adopted in between.
//
// The close removes the output directory, so it runs under the session
// lifecycle lock, which a start or rebuild holds before it writes there. The
// caller must not hold that lock, and hasSession must not call into the
// manager.
func (m *TranscodeManager) CloseTranscodeSessionIfSessionGone(sessionID string, expected *TranscodeSession, hasSession func() bool) bool {
	// The usual case takes no lock: the session is there.
	if hasSession() {
		return false
	}
	unlock := m.LockSessionLifecycle(sessionID)
	defer unlock()
	return m.CloseTranscodeSessionIfSessionGoneLocked(sessionID, expected, hasSession)
}

// CloseTranscodeSessionIfSessionGoneLocked is CloseTranscodeSessionIfSessionGone
// for a caller that already holds sessionID's lifecycle lock, such as a start
// publishing its transcode.
func (m *TranscodeManager) CloseTranscodeSessionIfSessionGoneLocked(sessionID string, expected *TranscodeSession, hasSession func() bool) bool {
	m.transcodeMu.Lock()
	if hasSession() {
		m.transcodeMu.Unlock()
		return false
	}
	registered := expected != nil && m.transcodes[sessionID] == expected
	if registered {
		delete(m.transcodes, sessionID)
	}
	m.transcodeMu.Unlock()
	if registered {
		_ = expected.Close()
	}
	return true
}

// remoteTranscodeControlClient sends stop requests to transcode nodes. Playback
// paths call the stop synchronously, so a stop aimed at a dead host must give
// up as quickly as the start that found it dead: it uses the same connect bound
// as playback's other node calls.
var remoteTranscodeControlClient = func() *http.Client {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		base = &http.Transport{}
	}
	transport := base.Clone()
	transport.DialContext = nodepool.NodeDialContext()
	transport.MaxIdleConnsPerHost = 32
	return &http.Client{Transport: transport, CheckRedirect: nodepool.RefuseRedirects}
}()

// remoteOutputBoundTimeout bounds the output-bound read a replan makes. The
// replan waits on it, and a node that cannot answer this quickly is no
// evidence for either cause of a stall.
const remoteOutputBoundTimeout = 2 * time.Second

// RemoteOutputBound asks the transcode node at transcodeNodeURL whether the
// client of transportID has fetched every segment the node produced but at
// most the newest, so the node's encoder paces playback
// (TranscodeSession.OutputBoundsClient on the node). Any failure, including a
// node that does not run the transport (404), is an error: the caller decides
// what an unknown answer means.
func (m *TranscodeManager) RemoteOutputBound(ctx context.Context, transportID, transcodeNodeURL string) (bool, error) {
	readCtx, cancel := context.WithTimeout(ctx, remoteOutputBoundTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(readCtx, http.MethodGet, transcodeNodeURL+"/transcode/"+url.PathEscape(transportID)+"/output-bound", nil)
	if err != nil {
		return false, fmt.Errorf("build output-bound read: %w", err)
	}
	if err := nodeauth.SignTranscode(req, transcodeNodeURL, m.nodeKeys()); err != nil {
		return false, fmt.Errorf("sign output-bound read: %w", err)
	}
	resp, err := telemetry.DoTrustedNode(remoteTranscodeControlClient, req, "output_bound")
	if err != nil {
		return false, fmt.Errorf("send output-bound read: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("output-bound read returned status %d", resp.StatusCode)
	}
	var answer struct {
		OutputBound *bool `json:"output_bound"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&answer); err != nil || answer.OutputBound == nil {
		return false, fmt.Errorf("decode output-bound answer: %w", cmp.Or(err, errors.New("output_bound missing")))
	}
	return *answer.OutputBound, nil
}

// deleteRemoteTranscode sends DELETE to the assigned transcode node with a
// bounded timeout. A missing process is already canceled and therefore
// succeeds; other transport and HTTP failures remain retryable by the caller.
func (m *TranscodeManager) deleteRemoteTranscode(ctx context.Context, sessionID, transcodeNodeURL string, fence bool, startID string) error {
	if transcodeNodeURL == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	deleteURL := transcodeNodeURL + "/transcode/" + sessionID
	if !fence {
		query := url.Values{TranscodeStopFenceQueryParam: {"0"}}
		if startID != "" {
			query.Set(TranscodeStopStartIDQueryParam, startID)
		}
		deleteURL += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(deleteCtx, http.MethodDelete, deleteURL, nil)
	if err != nil {
		return fmt.Errorf("build remote transcode delete request: %w", err)
	}
	if err := nodeauth.SignTranscode(req, transcodeNodeURL, m.nodeKeys()); err != nil {
		return fmt.Errorf("sign remote transcode delete: %w", err)
	}

	resp, err := telemetry.DoTrustedNode(remoteTranscodeControlClient, req, "transcode_stop")
	if err != nil {
		return fmt.Errorf("send remote transcode delete: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("remote transcode delete returned status %d", resp.StatusCode)
	}
	return nil
}

func (m *TranscodeManager) reapExpiredPendingCleanupSessions(now time.Time) {
	if m == nil {
		return
	}
	type candidate struct {
		id      string
		session *TranscodeSession
	}
	var expired []candidate
	m.transcodeMu.RLock()
	for id, session := range m.transcodes {
		if session.pendingCleanupExpired(now, pendingCleanupMaxAge) {
			expired = append(expired, candidate{id: id, session: session})
		}
	}
	m.transcodeMu.RUnlock()

	for _, c := range expired {
		unlock := m.LockSessionLifecycle(c.id)
		if c.session.pendingCleanupExpired(now, pendingCleanupMaxAge) {
			m.CloseTranscodeSessionIf(c.id, c.session, "")
		}
		unlock()
	}
}

// CleanupOrphanedTranscodes removes stale per-session temp directories for
// transcodes that are no longer reconstructable. Under token-carried
// reconstruction there is no durable card index to consult, so the liveness
// signal is: the in-process live transcode map, the set of sessions currently
// mid-reconstruct, and directory age. A dir is reaped only when it is absent from
// both sets AND older than the maximum token lifetime — past which no surviving
// token could reconstruct it. Each process owns its own TranscodeDir, so there is
// no cross-process enumeration-failure mode to fail safe against.
func (m *TranscodeManager) CleanupOrphanedTranscodes() (int, error) {
	m.reapExpiredPendingCleanupSessions(time.Now())

	// Snapshot the live map and the in-flight set under both locks held at once.
	// A reconstruct registers into m.transcodes and clears m.reconstructInFlight
	// at different moments; snapshotting the two sets separately could miss a
	// session that migrated between them, leaving its live dir absent from active
	// and exposed to reaping. inFlightMu is taken first to match the only other
	// site that holds both (none nests the reverse order).
	m.inFlightMu.Lock()
	m.transcodeMu.RLock()
	active := make(map[string]struct{}, len(m.transcodes)+len(m.reconstructInFlight))
	for sessionID := range m.transcodes {
		active[sessionID] = struct{}{}
	}
	// Spare sessions mid-reconstruct: their dir is being written right now but is
	// not yet registered in the live map.
	for sessionID := range m.reconstructInFlight {
		active[sessionID] = struct{}{}
	}
	m.transcodeMu.RUnlock()
	m.inFlightMu.Unlock()

	return CleanupOrphanedTranscodeDirs(m.runtimeConfig().TranscodeDir, active, MaxTokenTTL)
}

// ServePastEndOfStream answers a segment request past the media's end
// (TranscodeSession.ServePastEndOfStream) and records where mediaFileID's
// media ends (StreamEndRecorder), and reports whether it answered.
func (m *TranscodeManager) ServePastEndOfStream(ctx context.Context, w http.ResponseWriter, session *TranscodeSession, mediaFileID int, name string, err error) bool {
	if !session.ServePastEndOfStream(w, name, err) {
		return false
	}
	if end, ok := session.LearnedStreamEnd(); ok && m != nil && m.StreamEndsFn != nil {
		m.StreamEndsFn().Note(ctx, mediaFileID, end)
	}
	return true
}
