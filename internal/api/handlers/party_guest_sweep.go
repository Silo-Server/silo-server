package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/database/workpoll"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

const (
	partyGuestSweepInterval = 2 * time.Second
	partyGuestSweepPage     = 100
	partyGuestSweepWorkers  = 4
	partyGuestPurgeInterval = time.Hour
)

// EndGuestSession ends one guest's playback session.
func (h *PlaybackHandler) EndGuestSession(ctx context.Context, sessionID string) error {
	return h.endSessionUnder(ctx, sessionID, partyGuestStopID(sessionID))
}

// endGuestStream ends a guest's stream and then closes its row, which until then
// is the only record that something is left to end. The row closes once the
// database shows no live attempt and Redis holds the deny marker, whatever the
// end itself reported: a server without the session cannot tell one that ended
// from one it could not look up. The caller holds the guest's lock.
func (h *PlaybackHandler) endGuestStream(ctx context.Context, stream watchtogether.GuestStream) error {
	if stream.SessionID == "" {
		// Never bound, and a revoked stream cannot be.
		return h.PartyGuests.FinishGuestStream(ctx, stream.AttemptID, true)
	}
	if err := h.PartyGuests.RevokeGuestStream(ctx, stream.AttemptID); err != nil {
		return err
	}
	if err := h.EndGuestSession(ctx, stream.SessionID); err != nil && !errors.Is(err, playback.ErrSessionNotFound) {
		return err
	}
	attempt, err := h.PlanStoreV3.GetAttemptIdentity(ctx, stream.SessionID)
	if err != nil && !errors.Is(err, playback.ErrSessionNotFound) {
		return err
	}
	if err == nil && !attempt.Stopped {
		return fmt.Errorf("playback attempt of session %s is still live", stream.SessionID)
	}
	if !h.denyConfirmed(ctx, stream.SessionID) {
		return fmt.Errorf("deny marker of session %s is not confirmed", stream.SessionID)
	}
	return h.PartyGuests.FinishGuestStream(ctx, stream.AttemptID, true)
}

// denyConfirmed reports whether Redis holds the session's deny marker.
func (h *PlaybackHandler) denyConfirmed(ctx context.Context, sessionID string) bool {
	return h.StreamDeny != nil && h.StreamDeny.Restore(ctx, []string{sessionID})
}

// endPartyGuestSeat ends the place in the party of the guest whose stream has
// this session, and reports whether it is a guest's. An administrator's end
// would otherwise only make the guest's player start again.
func (h *PlaybackHandler) endPartyGuestSeat(ctx context.Context, sessionID string) (bool, error) {
	if h.PartyGuests == nil {
		return false, nil
	}
	return h.PartyGuests.EndGuestBySession(ctx, sessionID, watchtogether.GuestEndAdmin)
}

// lockPartyGuest serializes, across servers, everything that starts or ends a
// stream of one guest. The lock pins a database connection, so its holders share
// the replans' slots, which leave connections for the work under the lock.
func (h *PlaybackHandler) lockPartyGuest(ctx context.Context, guestID string) (release func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, partyGuestLockWait)
	defer cancel()
	releaseSlot, err := h.acquireReplanSlotV3(ctx)
	if err != nil {
		return nil, err
	}
	unlock, err := h.PlanStoreV3.AcquireSessionLock(ctx, partyGuestLockID(guestID))
	if err != nil {
		releaseSlot()
		return nil, err
	}
	return func() { unlock(); releaseSlot() }, nil
}

// tryLockPartyGuest is lockPartyGuest without the wait for another holder.
func (h *PlaybackHandler) tryLockPartyGuest(ctx context.Context, guestID string) (release func(), ok bool, err error) {
	releaseSlot, err := h.acquireReplanSlotV3(ctx)
	if err != nil {
		return nil, false, err
	}
	unlock, ok, err := h.PlanStoreV3.TryAcquireSessionLock(ctx, partyGuestLockID(guestID))
	if err != nil || !ok {
		releaseSlot()
		return nil, false, err
	}
	return func() { unlock(); releaseSlot() }, true, nil
}

func partyGuestLockID(guestID string) string { return "party-guest:" + guestID }

// StartPartyGuestSweep ends guest streams that lost their authority, until ctx
// ends. kick runs it at once. Every way a guest loses the stream is committed to
// the database first, so any server finishes what another one left.
func (h *PlaybackHandler) StartPartyGuestSweep(ctx context.Context, queues *workpoll.Poller) (kick func()) {
	if ctx == nil || h.PartyGuests == nil {
		return func() {}
	}
	pending := queues.Watch(workpoll.Queue{
		Name: "watch_party_guests",
		HasWork: `EXISTS (SELECT 1 FROM watch_together_guests WHERE ended_at IS NULL)
			OR EXISTS (SELECT 1 FROM watch_together_guest_streams WHERE ended_at IS NULL)`,
		Every: partyGuestSweepInterval,
	})
	kicked := make(chan struct{}, 1)
	go func() {
		var nextPurge time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-pending.C:
			case <-kicked:
			case <-time.After(pending.Interval):
			}
			h.sweepPartyGuests(ctx)
			if now := time.Now(); !now.Before(nextPurge) {
				h.partyGuestSweepStep(ctx, "purge ended guests", h.PartyGuests.PurgeGuests)
				nextPurge = now.Add(partyGuestPurgeInterval)
			}
		}
	}()
	return func() {
		select {
		case kicked <- struct{}{}:
		default:
		}
	}
}

// sweepPartyGuests ends every guest stream that has lost its authority. One that
// cannot be ended now is met again by the next sweep and does not hold up the
// others.
func (h *PlaybackHandler) sweepPartyGuests(ctx context.Context) {
	h.partyGuestSweepStep(ctx, "end guests of ended parties", h.PartyGuests.ReconcileGuestSeats)
	h.partyGuestSweepStep(ctx, "revoke guest streams", h.PartyGuests.RevokeGuestStreams)
	var after watchtogether.GuestStreamKey
	for ctx.Err() == nil {
		var page []watchtogether.GuestStream
		h.partyGuestSweepStep(ctx, "list guest streams to end", func(ctx context.Context) (err error) {
			page, err = h.PartyGuests.NextGuestStreamsToEnd(ctx, after, partyGuestSweepPage)
			return err
		})
		streams := make(chan watchtogether.GuestStream)
		var workers sync.WaitGroup
		for range min(partyGuestSweepWorkers, len(page)) {
			workers.Go(func() {
				for stream := range streams {
					h.partyGuestSweepStep(ctx, "end a guest stream", func(ctx context.Context) error {
						return h.endLostGuestStream(ctx, stream)
					})
				}
			})
		}
		for _, stream := range page {
			streams <- stream
		}
		close(streams)
		workers.Wait()
		if len(page) < partyGuestSweepPage {
			return
		}
		after = page[len(page)-1].Key()
	}
}

func (h *PlaybackHandler) partyGuestSweepStep(ctx context.Context, step string, run func(context.Context) error) {
	stepCtx, cancel := context.WithTimeout(ctx, partyGuestEndTimeout)
	defer cancel()
	if err := run(stepCtx); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "watch party guest sweep step failed; it runs again", "component", "api", "step", step, "error", err)
	}
}

// endLostGuestStream ends a listed stream unless a start of the guest is still
// running, which ends its own, or has saved the stream's attempt since the list
// was read.
func (h *PlaybackHandler) endLostGuestStream(ctx context.Context, listed watchtogether.GuestStream) error {
	release, ok, err := h.tryLockPartyGuest(ctx, listed.GuestID)
	if err != nil || !ok {
		return err
	}
	defer release()
	open, err := h.PartyGuests.OpenGuestStreams(ctx, listed.GuestID)
	if err != nil {
		return err
	}
	for _, stream := range open {
		if stream.AttemptID != listed.AttemptID {
			continue
		}
		if !stream.Revoked {
			if _, authorized, err := h.PartyGuests.GuestStreamAuthorized(ctx, stream.SessionID); err != nil || authorized {
				return err
			}
		}
		return h.endGuestStream(ctx, stream)
	}
	return nil
}
