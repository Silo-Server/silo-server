package watchtogether

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

const (
	episodeCountdown = 10 * time.Second
	episodeGrace     = 3 * time.Second
)

// partyRuntime lives in the same transaction as the room anchor. A participant
// can be between sessions for several seconds, so capture the previous audience
// before replacing the selection. It is never exposed as a list of profile IDs.
type partyRuntime struct {
	ExplicitHold          bool      `json:"explicit_hold,omitempty"`
	ManualAdvance         bool      `json:"manual_advance,omitempty"`
	GuestsCanSeek         bool      `json:"guests_can_seek,omitempty"`
	ResumePositionSeconds float64   `json:"resume_position_seconds,omitempty"`
	UpNext                *UpNext   `json:"up_next,omitempty"`
	Audience              []string  `json:"audience,omitempty"`
	ReleaseUntil          time.Time `json:"release_until,omitzero"`
	ReleasedTransition    string    `json:"released_transition,omitempty"`
}

func (s *Service) SetCancelPreparation(cancel func(context.Context, string, string)) {
	s.cancelPreparation = cancel
}

func (s *Service) cleanupPreparation(roomID, transitionID string) {
	if cancel := s.cancelPreparation; cancel != nil {
		go func() {
			ctx, done := context.WithTimeout(context.Background(), 10*time.Second)
			defer done()
			cancel(ctx, roomID, transitionID)
		}()
	}
}

func (live *liveRoom) clearAdvance() {
	live.UpNext = nil
	live.Audience = nil
}

func (live *liveRoom) stopAdvanceTimer() {
	if live.advanceTimer != nil {
		live.advanceTimer.Stop()
		live.advanceTimer = nil
	}
	live.advanceWake = time.Time{}
}

func (live *liveRoom) advanceSnapshot() *UpNext {
	if live.UpNext == nil {
		return nil
	}
	next := *live.UpNext
	for _, key := range live.Audience {
		m := live.members[key]
		if !memberConnected(m) {
			continue
		}
		next.ParticipantCount++
		if prepared(m) {
			next.ReadyCount++
		}
	}
	return &next
}

func prepared(m *memberState) bool {
	return memberConnected(m) && m.sessionID != "" && m.isReady && !m.isBuffering
}

// A room must have a host ready to watch. A new viewer can catch up using
// the existing late join path and cannot extend the original deadline.
func (s *Service) shouldCancelAdvanceLocked(live *liveRoom) bool {
	host := live.members[buildMemberKey(live.room.HostUserID, live.room.HostProfileID)]
	return s.advanceDisabled || s.preparationDisabled || !memberConnected(host) || (!prepared(host) && !s.now().Before(live.UpNext.StartsAt.Add(episodeGrace)))
}

func (s *Service) advanceReadyLocked(live *liveRoom) bool {
	now := s.now()
	if !prepared(live.members[buildMemberKey(live.room.HostUserID, live.room.HostProfileID)]) || now.Add(s.highestPingLocked(live)).Before(live.UpNext.StartsAt) {
		return false
	}
	pastGrace := !now.Before(live.UpNext.StartsAt.Add(episodeGrace))
	for _, key := range live.Audience {
		m := live.members[key]
		if !memberConnected(m) || prepared(m) {
			continue
		}
		if !pastGrace {
			return false
		}
		m.ignoreWait = true
		m.lastStallAt = now
	}
	return true
}

// A precise wakeup schedules the command ahead of zero. Reconciliation
// independently reads the persisted deadline if this node disappears.
func (s *Service) scheduleAdvanceLocked(live *liveRoom) {
	if live.UpNext == nil || !hasLocalRoomWork(live) {
		live.stopAdvanceTimer()
		return
	}
	now := s.now()
	at := live.UpNext.StartsAt.Add(-s.highestPingLocked(live))
	if !at.After(now) {
		at = live.UpNext.StartsAt.Add(episodeGrace)
		if s.advanceReadyForWakeLocked(live) || !at.After(now) {
			at = now.Add(10 * time.Millisecond)
		}
	}
	if live.advanceTimer != nil && at.Equal(live.advanceWake) {
		return
	}
	live.stopAdvanceTimer()
	live.advanceWake = at
	id := live.room.ID
	live.advanceTimer = time.AfterFunc(at.Sub(now), func() { s.queueRoomReconciliation(id) })
}

func (s *Service) advanceReadyForWakeLocked(live *liveRoom) bool {
	n := live.advanceSnapshot()
	return n.ParticipantCount == n.ReadyCount
}

type successor struct {
	checked    bool
	revision   int64
	fileID     int
	members    []MemberSummary
	choice     *ResolvedSelection
	suggestion *CreateSuggestionInput
}

// Catalog and access reads must not consume the database pool while holding
// a room row lock. Recheck the file, revision and participants under that lock.
func (s *Service) findSuccessor(ctx context.Context, id string) successor {
	s.mu.Lock()
	live := s.rooms[id]
	if live == nil || live.UpNext != nil || !s.itemFinishedLocked(live) {
		s.mu.Unlock()
		return successor{}
	}
	room := live.room
	_, fileID, _ := itemEndSourceLocked(live)
	members := accountMembers(s.buildSnapshotLocked(live, room.HostUserID, room.HostProfileID).Members)
	s.mu.Unlock()
	lookup, done := context.WithTimeout(ctx, itemEndLookupTimeout)
	defer done()
	result := successor{checked: true, revision: room.SelectionRevision, fileID: fileID, members: members}
	if s.advanceDisabled {
		return result
	}
	next, suggestion, err := s.nextEpisode(lookup, room, members)
	// The catalog reports an unavailable or restricted title as not found.
	// A timeout or a failed read leaves the selection unchecked, so the next
	// reconciliation retries without ending playback or consuming a vote.
	if errors.Is(err, catalog.ErrItemNotFound) || errors.Is(err, catalog.ErrEpisodeNotFound) || errors.Is(err, catalog.ErrWatchTargetNotPlayable) {
		return result
	}
	if err != nil {
		slog.DebugContext(ctx, "watch together successor lookup deferred", "error", err)
		return successor{}
	}
	result.choice, result.suggestion = next, suggestion
	return result
}

func sameViewers(a, b []MemberSummary) bool {
	return slices.EqualFunc(a, b, func(a, b MemberSummary) bool { return a.UserID == b.UserID && a.ProfileID == b.ProfileID })
}

// Called with s.mu held; releases it on every return. Stop and natural finish
// have separate semantics, even when no successor exists.
func (s *Service) finishEpisodeLocked(ctx context.Context, live *liveRoom, candidate successor) error {
	room := live.room
	// The clock may have crossed the end after the pre-lock check. If the
	// selection or viewers changed, recheck their access on the next tick.
	_, fileID, _ := itemEndSourceLocked(live)
	if room.SelectedFileID != nil && (!candidate.checked || candidate.fileID != fileID || room.SelectionRevision != candidate.revision ||
		!sameViewers(candidate.members, accountMembers(s.buildSnapshotLocked(live, room.HostUserID, room.HostProfileID).Members))) {
		s.mu.Unlock()
		return nil
	}
	choice := candidate.choice
	if op := operationFrom(ctx); op != nil {
		op.itemFinished = true
	}
	if room.SelectedFileID == nil || choice == nil || choice.FileID == nil || *choice.FileID == candidate.fileID {
		s.mu.Unlock()
		_, err := s.stopPlaybackOnce(ctx, room.ID, room.HostUserID, room.HostProfileID)
		return err
	}
	if op := operationFrom(ctx); op != nil && room.SelectedContentID != nil && *room.SelectedContentID == choice.ContentID {
		op.itemFinished = false
	}
	if room.SelectionMode == RoomSelectionModeVote {
		s.mu.Unlock()
		if _, err := s.stopPlaybackOnce(ctx, room.ID, room.HostUserID, room.HostProfileID); err != nil {
			return err
		}
		return s.suggestSuccessor(ctx, room, candidate.suggestion)
	}
	audience := make([]string, 0, len(live.members))
	automatic := !s.preparationDisabled && !live.ManualAdvance && s.hostConnectedLocked(live)
	hostKey := buildMemberKey(room.HostUserID, room.HostProfileID)
	for key, m := range live.members {
		if !memberConnected(m) || m.isPartyGuest() {
			continue
		}
		if !m.preparation {
			automatic = false
		}
		if m.sessionID != "" || key == hostKey {
			audience = append(audience, key)
		}
	}
	phase, state := RoomPhaseLobby, RoomPlaybackStateIdle
	if automatic {
		phase, state = RoomPhasePlaying, RoomPlaybackStateWaiting
	}
	s.mu.Unlock()
	now := s.now().UTC()
	updated, err := s.repo.UpdateSelection(ctx, room.ID, SelectItemInput(*choice), phase, state, automatic, 0, true, now, room.SelectionRevision+1, room.Generation+1, room.Generation)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.adoptSelectionWriteLocked(live, updated)
	if automatic {
		live.UpNext = &UpNext{TransitionID: uuid.NewString(), StartsAt: now.Add(episodeCountdown).Truncate(time.Millisecond)}
		live.Audience = audience
	}
	dispatches := s.prepareSnapshotDispatchesLocked(live)
	s.mu.Unlock()
	s.sendDispatches(ctx, dispatches)
	s.publishRoomStateAfterCommit(ctx, *updated)
	return nil
}
