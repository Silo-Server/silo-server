package playback

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type partyPreparationKey struct{}

// WithPartyPreparation gives the session manager the initial state before
// publishing the new slot to concurrent session readers.
func WithPartyPreparation(ctx context.Context) context.Context {
	return context.WithValue(ctx, partyPreparationKey{}, true)
}

// PartyPreparationChange reports a session that left preparation on another
// node. A stopped attempt no longer owns a stream slot here.
type PartyPreparationChange struct {
	SessionID string
	Stopped   bool
}

var ErrPartyPreparationExists = errors.New("another preparation is pending for this Watch Party member")

func partyPreparationConflict(a, b AttemptRecordV3) bool {
	if a.PartyPreparationRevision == 0 || b.PartyPreparationRevision == 0 || a.StoppedAt != nil || a.PlaybackAttemptID == b.PlaybackAttemptID {
		return false
	}
	pa, pb := a.NormalizedRequest.WatchPartyPreparation, b.NormalizedRequest.WatchPartyPreparation
	return pa != nil && pb != nil && pa.RoomID == pb.RoomID && a.UserID == b.UserID && a.ProfileID == b.ProfileID
}

func (s *MemoryPlanStoreV3) ActivateWatchPartyPreparation(_ context.Context, roomID, sessionID string, revision int64, saveStart func(pgx.Tx) error) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, r := s.findAttemptLocked(sessionID)
	if r == nil || r.StoppedAt != nil || revision <= 0 || r.PartyPreparationRevision != revision || r.NormalizedRequest.WatchPartyPreparation == nil || r.NormalizedRequest.WatchPartyPreparation.RoomID != roomID {
		return false, nil
	}
	if err := saveStart(nil); err != nil {
		return false, err
	}
	r.PartyPreparationRevision = 0
	r.LastSampleAt = time.Now()
	s.attempts[id] = *r
	return true, nil
}

func (s *MemoryPlanStoreV3) CancelWatchPartyPreparations(_ context.Context, roomID, transitionID string, before time.Time) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var sessions []string
	for id, r := range s.attempts {
		p := r.NormalizedRequest.WatchPartyPreparation
		if p == nil || r.PartyPreparationRevision == 0 || r.StoppedAt != nil {
			continue
		}
		if roomID == "" {
			if transitionID != "" || !r.CreatedAt.Before(before) {
				continue
			}
		} else if p.RoomID != roomID || p.TransitionID != transitionID {
			continue
		}
		r.StoppedAt = &now
		r.StopID = uuid.NewString()
		r.LastSampleAt = now
		s.attempts[id] = r
		if s.stopReceipts == nil {
			s.stopReceipts = make(map[string]StopReceiptV3)
		}
		s.stopReceipts[r.SessionID] = StopReceiptV3{StopID: r.StopID, Unplayed: true, Finalized: true}
		sessions = append(sessions, r.SessionID)
	}
	return sessions, nil
}

func (s *MemoryPlanStoreV3) PartyPreparationChanges(_ context.Context, ids []string) ([]PartyPreparationChange, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []PartyPreparationChange
	for _, id := range ids {
		_, r := s.findAttemptLocked(id)
		if r == nil || r.StoppedAt != nil || r.PartyPreparationRevision == 0 {
			out = append(out, PartyPreparationChange{SessionID: id, Stopped: r == nil || r.StoppedAt != nil})
		}
	}
	return out, nil
}
