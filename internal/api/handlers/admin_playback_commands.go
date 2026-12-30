package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// Sequenced administrator playback commands (v2 port of pause, resume, stop
// and message, plus seek, set_volume, set_audio_track and set_subtitle_track).
//
// The frozen v1 handlers mint a fresh command id on every call and dispatch
// unconditionally, so a delayed retry that lands after the opposite command
// reverts the newer playback state. The v2 port carries an ordered command
// identity chosen by the client: a canonical UUID command_id and a positive
// sequence scoped to the playback session. The server keeps one ledger per
// session and applies each identity at most once:
//
//   - a new command_id with a sequence above the session's latest applied
//     sequence is dispatched once and recorded with its delivery (202,
//     outcome "applied"); a failed dispatch records nothing;
//   - the same command_id, sequence, action, actor and payload again is a
//     replay of the recorded receipt (200, outcome "replayed"), nothing is
//     dispatched;
//   - the same command_id with a different sequence, action, actor or payload
//     is an idempotency conflict (409);
//   - a new command_id whose sequence is at or below the latest applied one is
//     stale and refused (409) so it can never revert newer state. The refusal
//     carries the latest applied sequence: several administrators share one
//     ledger but no counter, so a client whose allocation runs behind (a
//     clock behind another browser's, a step backwards) reissues above it
//     instead of being locked out for as long as the skew lasts.
//
// The ledger lives with the realtime lane the command is delivered on: both
// are per-process. A command that reaches a replica without the lane is
// relayed to the replica holding it (admin_playback_relay.go), so the one
// ledger next to the lane orders every command for the session. It is
// bounded per session and released once the session is gone: terminate and
// the stop fallback drop it directly, and a throttled sweep on the command
// path prunes the ledgers of sessions that ended by any other route (client
// stop, liveness reap), so a long-lived replica does not retain one entry per
// session ever commanded.

// Command outcomes and delivery states on the wire.
const (
	AdminPlaybackCommandApplied  = "applied"
	AdminPlaybackCommandReplayed = "replayed"

	// AdminPlaybackDeliveryDispatched means the command was written to the
	// session's realtime connection. It does not say whether the player
	// confirmed it; a connection whose peer died without closing still takes
	// the write.
	AdminPlaybackDeliveryDispatched        = "dispatched"
	AdminPlaybackDeliveryFallbackScheduled = "fallback_scheduled"
	// AdminPlaybackDeliveryAcknowledged means the player answered a message
	// with a completed result. A player may answer before showing it.
	AdminPlaybackDeliveryAcknowledged = "acknowledged"
	// AdminPlaybackDeliveryRejected means the player answered a seek, volume
	// or track command with a rejected result, typically because it does not
	// support that command. A message rejection stays "dispatched".
	AdminPlaybackDeliveryRejected = "rejected"

	// adminPlaybackMessageResultWait bounds how long a message, seek, volume
	// or track command waits for the player's result after the write. A
	// connected player answers in milliseconds. A relayed command adds this
	// wait to the relay's reply timeout (ControlRelay.ForwardWaiting, admin_playback_relay.go).
	adminPlaybackMessageResultWait = 3 * time.Second

	// adminPlaybackCommandLedgerLimit bounds the receipts remembered per
	// session; the oldest sequence is evicted first.
	adminPlaybackCommandLedgerLimit = 256

	// AdminPlaybackCommandMaxSequence is the largest sequence accepted:
	// 2^53-1, so every client, including the web client working in
	// JavaScript numbers, represents the latest applied sequence exactly
	// and can allocate above it. The v2 schema declares the same maximum.
	AdminPlaybackCommandMaxSequence = 1<<53 - 1

	// adminPlaybackLedgerSweepInterval throttles the sweep that prunes the
	// ledgers of ended sessions; it runs on the command path, so the map
	// holds at most the sessions commanded within one interval plus the
	// live ones.
	adminPlaybackLedgerSweepInterval = time.Minute

	// display_message payload keys, matching the frozen v1 HandleMessageSession.
	displayMessageTitleKey = "title"
	displayMessageTextKey  = "message"

	// Payload keys of the seek, volume and track commands, as players read them.
	seekPositionKey          = "position_seconds"
	setVolumeKey             = "volume"
	setAudioTrackIndexKey    = "audio_track_index"
	setSubtitleTrackIndexKey = "subtitle_track_index"
)

// Errors the sequenced command path reports; each transport renders its own shape.
var (
	ErrAdminPlaybackCommandUnavailable = errors.New("playback control is unavailable")
	ErrAdminPlaybackCommandInvalid     = errors.New("invalid playback command")
	ErrAdminPlaybackCommandStale       = errors.New("playback command sequence is behind the session's latest applied command")
	ErrAdminPlaybackCommandConflict    = errors.New("playback command identity was already applied with different content")
	ErrAdminPlaybackRealtimeRequired   = errors.New("realtime connection unavailable for playback session")
)

// AdminPlaybackCommandStaleError is the stale refusal with the session's
// latest applied sequence, so the caller can allocate above it. It matches
// ErrAdminPlaybackCommandStale under errors.Is.
type AdminPlaybackCommandStaleError struct {
	Latest int64
}

func (e *AdminPlaybackCommandStaleError) Error() string {
	return ErrAdminPlaybackCommandStale.Error() + " (" + strconv.FormatInt(e.Latest, 10) + ")"
}

func (e *AdminPlaybackCommandStaleError) Is(target error) bool {
	return target == ErrAdminPlaybackCommandStale
}

// AdminPlaybackCommandInput is one sequenced command from an acting administrator.
type AdminPlaybackCommandInput struct {
	SessionID  string
	CommandID  string
	Sequence   int64
	Name       playback.CommandName
	ActorID    int
	Reason     string
	Title      string
	Message    string
	DeadlineMS int
	// The value a seek, set_volume, set_audio_track or set_subtitle_track
	// command carries; only the one belonging to the command is read.
	PositionSeconds    *float64 `json:",omitempty"`
	Volume             *float64 `json:",omitempty"`
	AudioTrackIndex    *int     `json:",omitempty"`
	SubtitleTrackIndex *int     `json:",omitempty"`
}

// AdminPlaybackCommandView is the receipt a command identity resolves to.
type AdminPlaybackCommandView struct {
	CommandID string
	Sequence  int64
	Outcome   string
	Delivery  string
}

type adminPlaybackCommandReceipt struct {
	sequence int64
	name     playback.CommandName
	actorID  int
	payload  string
	delivery string
	// answer is set for a message: its wait for the player's result, which
	// decides the delivery a replay reports.
	answer *adminPlaybackMessageAnswer
}

// adminPlaybackMessageAnswer is the outcome of one message's wait for the
// player's result. delivery is written once, before done closes, and read
// only after done closes, so the request that sent the message and every
// replay of it report the same answer without taking the ledger lock.
type adminPlaybackMessageAnswer struct {
	done     chan struct{}
	delivery string
}

type adminPlaybackCommandLedger struct {
	latest   int64
	receipts map[string]adminPlaybackCommandReceipt
}

// adminPlaybackLedgerSessions is the slice of the session manager the ledger
// sweep needs.
type adminPlaybackLedgerSessions interface {
	GetSession(sessionID string) (*playback.Session, error)
}

// AdminPlaybackCommandsAvailable reports whether sequenced commands can be
// dispatched from this process.
func (h *AdminPlaybackControlHandler) AdminPlaybackCommandsAvailable() bool {
	return h != nil && h.playback != nil && h.playback.CommandDispatcher != nil
}

// Command applies one sequenced administrator command to a playback session.
// It runs on the replica holding the session's control lane: a request that
// lands elsewhere is relayed there (admin_playback_relay.go), so one ledger
// orders every command for the session.
func (h *AdminPlaybackControlHandler) Command(ctx context.Context, in AdminPlaybackCommandInput) (AdminPlaybackCommandView, error) {
	if !h.AdminPlaybackCommandsAvailable() {
		return AdminPlaybackCommandView{}, ErrAdminPlaybackCommandUnavailable
	}
	if _, err := validateAdminPlaybackCommand(in); err != nil {
		return AdminPlaybackCommandView{}, err
	}
	if view, relayed, err := h.relayCommand(ctx, in); relayed {
		return view, err
	}
	return h.commandLocal(ctx, in)
}

// validateAdminPlaybackCommand checks the input and returns the command's
// payload.
func validateAdminPlaybackCommand(in AdminPlaybackCommandInput) (json.RawMessage, error) {
	if in.SessionID == "" || in.Sequence <= 0 || in.Sequence > AdminPlaybackCommandMaxSequence || in.ActorID <= 0 || !canonicalCommandID(in.CommandID) {
		return nil, ErrAdminPlaybackCommandInvalid
	}
	var payload json.RawMessage
	switch in.Name {
	case playback.CommandPause, playback.CommandUnpause, playback.CommandStop:
	case playback.CommandDisplayMessage:
		if in.Message == "" {
			return nil, ErrAdminPlaybackCommandInvalid
		}
		fields := map[string]string{displayMessageTextKey: in.Message}
		if in.Title != "" {
			// An untitled message carries no title key rather than an empty one.
			fields[displayMessageTitleKey] = in.Title
		}
		payload, _ = json.Marshal(fields) // a string map always encodes
	case playback.CommandSeek:
		if in.PositionSeconds == nil || !finite(*in.PositionSeconds) || *in.PositionSeconds < 0 {
			return nil, ErrAdminPlaybackCommandInvalid
		}
		payload, _ = json.Marshal(map[string]float64{seekPositionKey: *in.PositionSeconds})
	case playback.CommandSetVolume:
		if in.Volume == nil || !finite(*in.Volume) || *in.Volume < 0 || *in.Volume > 1 {
			return nil, ErrAdminPlaybackCommandInvalid
		}
		payload, _ = json.Marshal(map[string]float64{setVolumeKey: *in.Volume})
	case playback.CommandSetAudioTrack:
		if in.AudioTrackIndex == nil || *in.AudioTrackIndex < 0 {
			return nil, ErrAdminPlaybackCommandInvalid
		}
		payload, _ = json.Marshal(map[string]int{setAudioTrackIndexKey: *in.AudioTrackIndex})
	case playback.CommandSetSubtitleTrack:
		// -1 turns subtitles off.
		if in.SubtitleTrackIndex == nil || *in.SubtitleTrackIndex < -1 {
			return nil, ErrAdminPlaybackCommandInvalid
		}
		payload, _ = json.Marshal(map[string]int{setSubtitleTrackIndexKey: *in.SubtitleTrackIndex})
	default:
		return nil, ErrAdminPlaybackCommandInvalid
	}
	return payload, nil
}

func finite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// awaitsPlayerResult reports whether the command is sent best effort and
// waits briefly for the player's result, so its receipt can say whether the
// player took it.
func awaitsPlayerResult(name playback.CommandName) bool {
	switch name {
	case playback.CommandDisplayMessage, playback.CommandSeek, playback.CommandSetVolume, playback.CommandSetAudioTrack, playback.CommandSetSubtitleTrack:
		return true
	}
	return false
}

// commandLocal applies the command on this replica's lane and ledger.
func (h *AdminPlaybackControlHandler) commandLocal(ctx context.Context, in AdminPlaybackCommandInput) (AdminPlaybackCommandView, error) {
	if !h.AdminPlaybackCommandsAvailable() {
		return AdminPlaybackCommandView{}, ErrAdminPlaybackCommandUnavailable
	}
	payload, err := validateAdminPlaybackCommand(in)
	if err != nil {
		return AdminPlaybackCommandView{}, err
	}

	receipt := adminPlaybackCommandReceipt{sequence: in.Sequence, name: in.Name, actorID: in.ActorID, payload: string(payload) + "\x00" + in.Reason}

	h.playback.dropEndedControlOnly(ctx, in.SessionID)

	// Session lookup, admission, dispatch and recording all happen under the
	// ledger lock. The lane is already serialized per session and the
	// dispatcher only performs one bounded lane write, so holding the lock
	// through dispatch costs nothing and means a concurrent duplicate or stale
	// command can never be dispatched alongside the winner, nor observe a
	// receipt before its dispatch finished: it either waits and replays the
	// recorded receipt, or the dispatch failed, the slot was released, and
	// the duplicate is admitted on its own. Failures are never recorded. The
	// lookup is under the lock too, so a session that ends between lookup and
	// admission cannot be given a fresh ledger after its own was dropped.
	// A message then waits for the player's result after the lock is
	// released, so one unresponsive player never delays other commands; a
	// replay of it waits for the same answer, also outside the lock.
	h.commandMu.Lock()
	locked := true
	defer func() {
		if locked {
			h.commandMu.Unlock()
		}
	}()
	session, err := playback.ControllableSession(h.playback.sessionMgr, in.SessionID)
	if err != nil {
		if errors.Is(err, playback.ErrSessionNotFound) {
			h.dropEndedCommandLedgerLocked(in.SessionID)
		}
		return AdminPlaybackCommandView{}, err
	}
	if h.commandLedgers == nil {
		h.commandLedgers = map[string]*adminPlaybackCommandLedger{}
	}
	h.sweepCommandLedgersLocked(time.Now())
	ledger := h.commandLedgers[in.SessionID]
	if ledger == nil {
		ledger = &adminPlaybackCommandLedger{receipts: map[string]adminPlaybackCommandReceipt{}}
		h.commandLedgers[in.SessionID] = ledger
	}
	if prior, ok := ledger.receipts[in.CommandID]; ok {
		if prior.sequence != receipt.sequence || prior.name != receipt.name || prior.actorID != receipt.actorID || prior.payload != receipt.payload {
			return AdminPlaybackCommandView{}, ErrAdminPlaybackCommandConflict
		}
		view := AdminPlaybackCommandView{CommandID: in.CommandID, Sequence: in.Sequence, Outcome: AdminPlaybackCommandReplayed, Delivery: prior.delivery}
		if prior.answer != nil {
			// A retry while the first request still waits must not report
			// "dispatched" before the player's time is up.
			locked = false
			h.commandMu.Unlock()
			if h.beforeReplayWait != nil {
				h.beforeReplayWait()
			}
			<-prior.answer.done
			view.Delivery = prior.answer.delivery
		}
		return view, nil
	}
	if in.Sequence <= ledger.latest {
		return AdminPlaybackCommandView{}, &AdminPlaybackCommandStaleError{Latest: ledger.latest}
	}
	if in.Name.NeedsReadyPlayer() && (session == nil || !session.HasRealtimeConnection) {
		return AdminPlaybackCommandView{}, ErrAdminPlaybackRealtimeRequired
	}
	var answered <-chan playback.RealtimeResultStatus
	if awaitsPlayerResult(in.Name) {
		var release func()
		answered, release = h.playback.awaitRealtimeResult(in.SessionID, in.CommandID)
		defer release()
	}
	delivery, err := h.dispatchSequenced(ctx, in, payload)
	if err != nil {
		return AdminPlaybackCommandView{}, err
	}
	receipt.delivery = delivery
	if answered != nil {
		receipt.answer = &adminPlaybackMessageAnswer{done: make(chan struct{})}
	}
	ledger.latest = in.Sequence
	ledger.receipts[in.CommandID] = receipt
	ledger.trim()
	view := AdminPlaybackCommandView{CommandID: in.CommandID, Sequence: in.Sequence, Outcome: AdminPlaybackCommandApplied, Delivery: delivery}
	if answered == nil {
		return view, nil
	}
	locked = false
	h.commandMu.Unlock()
	awaitMessageResult(receipt.answer, answered, in.Name != playback.CommandDisplayMessage)
	view.Delivery = receipt.answer.delivery
	return view, nil
}

// awaitMessageResult waits a bounded time for the player's result to a
// command that was written to its lane and records the outcome on answer.
// reportRejection makes a rejected result "rejected"; a message keeps
// reporting "dispatched" for it. It takes no lock, so a player's answer is
// reported without queuing behind other sessions' lane writes. The wait does not follow the caller's context:
// it is short, and stopping early would report a healthy player as
// unconfirmed.
func awaitMessageResult(answer *adminPlaybackMessageAnswer, answered <-chan playback.RealtimeResultStatus, reportRejection bool) {
	defer close(answer.done)
	answer.delivery = AdminPlaybackDeliveryDispatched
	timer := time.NewTimer(adminPlaybackMessageResultWait)
	defer timer.Stop()
	var status playback.RealtimeResultStatus
	select {
	case status = <-answered:
	case <-timer.C:
		// select picks at random when the answer lands with the deadline.
		select {
		case status = <-answered:
		default:
		}
	}
	// A rejection ends the wait at once.
	switch {
	case status == playback.RealtimeResultStatusCompleted:
		answer.delivery = AdminPlaybackDeliveryAcknowledged
	case status == playback.RealtimeResultStatusRejected && reportRejection:
		answer.delivery = AdminPlaybackDeliveryRejected
	}
}

// dispatchSequenced sends the command exactly as the frozen v1 handlers do:
// display_message, seek, set_volume and the track commands are best effort
// over the realtime lane; pause, resume and stop carry a bounded deadline and stop falls back to ending the session
// when the lane is absent or silent.
func (h *AdminPlaybackControlHandler) dispatchSequenced(_ context.Context, in AdminPlaybackCommandInput, payload json.RawMessage) (string, error) {
	command, err := playback.NewCommandEnvelope(in.SessionID, in.CommandID, in.Name, payload)
	if err != nil {
		return "", err
	}
	command.Reason = in.Reason
	command.IssuedBy = &playback.CommandIssuedBy{Kind: eventsAdminRole}

	if awaitsPlayerResult(in.Name) {
		result := h.playback.CommandDispatcher.DispatchToSession(command, 0, nil)
		if result.DispatchErr != nil {
			if errors.Is(result.DispatchErr, playback.ErrRealtimeConnectionNotFound) {
				return "", ErrAdminPlaybackRealtimeRequired
			}
			return "", result.DispatchErr
		}
		return AdminPlaybackDeliveryDispatched, nil
	}

	deadline := boundedPlaybackControlDeadline(in.DeadlineMS)
	command.DeadlineMS = int(deadline / time.Millisecond)
	fallback := func() {
		h.playback.forgetRealtimeCommand(in.CommandID)
		err := h.endSessionForAdmin(in.SessionID)
		// The ledger goes only once the session is gone. A stop that failed
		// leaves the session live, and its applied-once ordering with it.
		if err == nil || errors.Is(err, playback.ErrSessionNotFound) {
			h.dropCommandLedger(in.SessionID)
		}
	}
	h.playback.rememberRealtimeCommand(in.CommandID, in.SessionID, in.Name)
	result := h.playback.CommandDispatcher.DispatchToSession(command, deadline, fallback)
	if result.DispatchErr == nil {
		return AdminPlaybackDeliveryDispatched, nil
	}
	h.playback.forgetRealtimeCommand(in.CommandID)
	if errors.Is(result.DispatchErr, playback.ErrRealtimeConnectionNotReady) {
		return "", ErrAdminPlaybackRealtimeRequired
	}
	if errors.Is(result.DispatchErr, playback.ErrRealtimeConnectionNotFound) {
		time.AfterFunc(deadline, fallback)
		return AdminPlaybackDeliveryFallbackScheduled, nil
	}
	return "", result.DispatchErr
}

func (h *AdminPlaybackControlHandler) dropCommandLedger(sessionID string) {
	h.commandMu.Lock()
	delete(h.commandLedgers, sessionID)
	h.commandMu.Unlock()
}

// sweepCommandLedgersLocked prunes the ledgers of sessions the manager no
// longer holds, at most once per adminPlaybackLedgerSweepInterval. Called
// with commandMu held; the manager's read lock nests inside it, the same
// order the dispatch under the ledger lock already establishes.
func (h *AdminPlaybackControlHandler) sweepCommandLedgersLocked(now time.Time) {
	if !h.commandSweptAt.IsZero() && now.Sub(h.commandSweptAt) < adminPlaybackLedgerSweepInterval {
		return
	}
	h.commandSweptAt = now
	var sessions adminPlaybackLedgerSessions
	if h.playback != nil && h.playback.sessionMgr != nil {
		sessions = h.playback.sessionMgr
	}
	if sessions == nil {
		return
	}
	for sessionID := range h.commandLedgers {
		if _, err := playback.ControllableSession(sessions, sessionID); errors.Is(err, playback.ErrSessionNotFound) {
			h.dropEndedCommandLedgerLocked(sessionID)
		}
	}
}

// dropEndedCommandLedgerLocked drops the ledger of a session this server no
// longer holds. While the player's connection is open it keeps it: the socket's
// next check restores the session or closes the connection, and a restored
// session must not run a retried command again.
func (h *AdminPlaybackControlHandler) dropEndedCommandLedgerLocked(sessionID string) {
	if !h.playback.RealtimeHub.HasLane(sessionID) {
		delete(h.commandLedgers, sessionID)
	}
}

// trim evicts the lowest-sequence receipts beyond the per-session bound.
func (l *adminPlaybackCommandLedger) trim() {
	for len(l.receipts) > adminPlaybackCommandLedgerLimit {
		oldestID, oldest := "", int64(0)
		for id, r := range l.receipts {
			if oldestID == "" || r.sequence < oldest {
				oldestID, oldest = id, r.sequence
			}
		}
		delete(l.receipts, oldestID)
	}
}

func canonicalCommandID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

// commandLedgerState is test-only introspection of one session's ledger.
func (h *AdminPlaybackControlHandler) commandLedgerState(sessionID string) (latest int64, receipts int, ok bool) {
	h.commandMu.Lock()
	defer h.commandMu.Unlock()
	ledger, ok := h.commandLedgers[sessionID]
	if !ok {
		return 0, 0, false
	}
	return ledger.latest, len(ledger.receipts), true
}
