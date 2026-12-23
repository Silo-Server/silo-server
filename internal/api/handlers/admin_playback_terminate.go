package handlers

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// Administrator terminate, v2.
//
// The frozen v1 handler dispatches a terminate command and, when the lane is
// silent, ends the session after a deadline: revocation follows the client.
// On v2 the order is reversed and each fact is reported on its own:
//
//  1. The server first ends the session: the live session and its transcode
//     are stopped, the stop/history writer runs, and the stream deny marker
//     is written so no replica serves the session's tokens again.
//  2. Then the client dismissal is dispatched as best effort over the existing
//     command lane. No wait for an acknowledgement.
//  3. The receipt carries authority_revoked and client_notified separately; it
//     never promises that buffered media stops instantly.
//
// A terminate of a session whose attempt row the server already stopped for
// an administrator (an earlier terminate, the fallback for a stop the player
// did not confirm, or the player's socket confirmation of a stop when it
// reached the row first) converges: 200 with already_revoked and delivery
// "none", and nothing is dispatched. The row stays readable for at least 24
// hours after the play started (playback.MaxTokenTTL; a replan onto a new
// stream extends it). After it lapses, the session is unknown (404), as it is
// when the row records the player's own stop (including a player whose HTTP
// stop beat its confirmation of an administrator's stop), when it expired, or
// when it has no attempt row (a Jellyfin play). In a cluster the terminate runs on the replica holding the
// session's control lane (see Terminate).

const (
	AdminTerminateDeliveryDispatched  = "dispatched"
	AdminTerminateDeliveryUnavailable = "unavailable"
	AdminTerminateDeliveryFailed      = "failed"
	AdminTerminateDeliveryNone        = "none"

	// AdminTerminateDurableStopped is the only durable state a terminate
	// leaves: the session is stopped and its tokens are denied.
	AdminTerminateDurableStopped = "stopped"
)

// ErrAdminTerminateUnavailable means the playback handler is not wired.
var ErrAdminTerminateUnavailable = errors.New("administrator terminate is unavailable")

// AdminTerminateInput is one administrator terminate.
type AdminTerminateInput struct {
	SessionID string
	ActorID   int
	Reason    string
}

// AdminTerminateView reports the two facts separately.
type AdminTerminateView struct {
	SessionID        string
	AuthorityRevoked bool
	AlreadyRevoked   bool
	DurableState     string
	ClientNotified   bool
	Delivery         string
	CommandID        string
}

// AdminTerminateAvailable reports whether terminate can be served from this
// process: the playback handler and its session manager are wired. The
// command lane is optional; without it the client is simply not notified.
func (h *AdminPlaybackControlHandler) AdminTerminateAvailable() bool {
	return h != nil && h.playback != nil && h.playback.sessionMgr != nil
}

// Terminate stops first, then notifies best effort. It runs on the replica
// holding the session's control lane, so that replica ends its live session
// and the player is told; a request that lands elsewhere is relayed there
// (admin_playback_relay.go). Without a reachable lane owner it revokes from
// here.
func (h *AdminPlaybackControlHandler) Terminate(ctx context.Context, in AdminTerminateInput) (AdminTerminateView, error) {
	if !h.AdminTerminateAvailable() {
		return AdminTerminateView{}, ErrAdminTerminateUnavailable
	}
	if in.SessionID == "" || in.ActorID <= 0 {
		return AdminTerminateView{}, ErrAdminPlaybackCommandInvalid
	}
	if view, relayed, err := h.relayTerminate(ctx, in); relayed {
		return view, err
	}
	return h.terminateLocal(ctx, in)
}

// terminateLocal terminates the session from this replica.
func (h *AdminPlaybackControlHandler) terminateLocal(ctx context.Context, in AdminTerminateInput) (AdminTerminateView, error) {
	if !h.AdminTerminateAvailable() {
		return AdminTerminateView{}, ErrAdminTerminateUnavailable
	}
	if in.SessionID == "" || in.ActorID <= 0 {
		return AdminTerminateView{}, ErrAdminPlaybackCommandInvalid
	}
	view := AdminTerminateView{SessionID: in.SessionID, Delivery: AdminTerminateDeliveryNone, DurableState: AdminTerminateDurableStopped}

	// Terminates for one session serialize so a repeat observes the first
	// outcome instead of racing it.
	unlock := h.terminateLock(in.SessionID)
	defer unlock()

	// 1. End the session and deny its tokens everywhere. The attempt row is
	// stopped under the administrator stop id first, so progress and replan
	// after a terminate answer 410 and a start replay reports
	// session_expired on every replica. The play is recorded from this
	// replica's copy, or from the attempt row when another replica holds the
	// copy; that replica's copy is then reaped by the deny marker and the
	// stopped row.
	err := h.playback.endSessionAsAdmin(ctx, in.SessionID, playback.AdminStopMetadata(playback.EndCauseAdminStop, in.Reason))
	if errors.Is(err, ErrSessionEndedByAdmin) {
		// An earlier administrator end already revoked it: the call
		// converges on that outcome and tells the player nothing.
		view.AuthorityRevoked, view.AlreadyRevoked = true, true
		h.dropCommandLedger(in.SessionID)
		return view, nil
	}
	if err != nil {
		return AdminTerminateView{}, err
	}
	view.AuthorityRevoked = true
	// The session is gone on this replica; its sequenced command ledger
	// goes with it (a later command finds no session and answers 404).
	h.dropCommandLedger(in.SessionID)

	// 2. Best-effort client dismissal on the existing lane. The session is
	// already removed, so the dispatcher's own session lookup would refuse;
	// the hub lane may still be open until the client's socket notices.
	view.CommandID, view.Delivery, view.ClientNotified = h.notifyTerminated(in)
	return view, nil
}

// notifyTerminated sends the terminate command on the lane if one is open.
func (h *AdminPlaybackControlHandler) notifyTerminated(in AdminTerminateInput) (commandID, delivery string, notified bool) {
	pb := h.playback
	if pb.RealtimeHub == nil {
		return "", AdminTerminateDeliveryUnavailable, false
	}
	commandID = uuid.NewString()
	command, err := playback.NewCommandEnvelope(in.SessionID, commandID, playback.CommandTerminate, nil)
	if err != nil {
		return commandID, AdminTerminateDeliveryFailed, false
	}
	command.Reason = in.Reason
	command.IssuedBy = &playback.CommandIssuedBy{Kind: eventsAdminRole}
	command.DeadlineMS = int(defaultPlaybackControlDeadline / time.Millisecond)
	if err := pb.RealtimeHub.Send(in.SessionID, command); err != nil {
		if errors.Is(err, playback.ErrRealtimeConnectionNotFound) {
			return commandID, AdminTerminateDeliveryUnavailable, false
		}
		slog.Warn("terminate notification failed after revocation", "session", in.SessionID, "playback_session_id", in.SessionID, "error", err)
		return commandID, AdminTerminateDeliveryFailed, false
	}
	return commandID, AdminTerminateDeliveryDispatched, true
}

// adminTerminateLock is one session's terminate lock with the number of
// terminates holding or waiting for it; the entry is removed at zero.
type adminTerminateLock struct {
	mu   sync.Mutex
	refs int
}

// terminateLock acquires the per-session terminate lock and returns its
// release. The map entry is reference counted so a replica does not keep a
// mutex for every session ever terminated.
func (h *AdminPlaybackControlHandler) terminateLock(sessionID string) func() {
	h.terminateMu.Lock()
	if h.terminateLocks == nil {
		h.terminateLocks = map[string]*adminTerminateLock{}
	}
	lock := h.terminateLocks[sessionID]
	if lock == nil {
		lock = &adminTerminateLock{}
		h.terminateLocks[sessionID] = lock
	}
	lock.refs++
	h.terminateMu.Unlock()
	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		h.terminateMu.Lock()
		lock.refs--
		if lock.refs == 0 && h.terminateLocks[sessionID] == lock {
			delete(h.terminateLocks, sessionID)
		}
		h.terminateMu.Unlock()
	}
}

// terminateLockCount is test-only introspection of the lock map size.
func (h *AdminPlaybackControlHandler) terminateLockCount() int {
	h.terminateMu.Lock()
	defer h.terminateMu.Unlock()
	return len(h.terminateLocks)
}
