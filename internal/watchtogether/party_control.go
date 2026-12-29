package watchtogether

import (
	"context"
	"errors"
	"time"
)

// PartyControl is accepted only on the socket holding the current registration.
// Setting a policy on an older client always drops the additional seek grant.
type PartyControl struct {
	Type               string             `json:"type"`
	Preparation        bool               `json:"preparation"`
	TransitionID       string             `json:"transition_id"`
	Action             string             `json:"action"`
	AutoAdvance        *bool              `json:"auto_advance"`
	GuestControlPolicy GuestControlPolicy `json:"guest_control_policy"`
	GuestsCanSeek      bool               `json:"guests_can_seek"`
	ContentID          string             `json:"content_id"`
	Hidden             bool               `json:"hidden"`
	Resume             bool               `json:"resume"`
	SessionID          string             `json:"session_id"`
}

func (s *Service) HandlePartyControl(ctx context.Context, reg *Registration, user int, profile string, msg PartyControl) (string, error) {
	if reg == nil || reg.memberKey != buildMemberKey(user, profile) {
		return "", ErrRoomForbidden
	}
	id := reg.roomID
	_, err := withRoomOperation(ctx, s, id, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, s.partyControl(ctx, reg, user, profile, msg)
	})
	if err != nil {
		return "", err
	}
	if msg.Type == "party_options" && msg.GuestControlPolicy != "" {
		s.rememberGuestControlPolicy(ctx, id, user, profile, msg.GuestControlPolicy)
	}
	return id, nil
}

func (s *Service) partyControl(ctx context.Context, reg *Registration, user int, profile string, msg PartyControl) error {
	_, live, err := s.getOrLoadLiveRoom(ctx, reg.roomID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	m := live.members[reg.memberKey]
	if m == nil || m.connection == nil || m.connection != reg.connection || m.connectionID != reg.connectionID {
		s.mu.Unlock()
		return ErrRoomForbidden
	}
	if m.otherApp && msg.Type != "party_features" && msg.Type != "party_started" {
		s.mu.Unlock()
		return ErrRoomForbidden
	}
	host := live.room.HostUserID == user && live.room.HostProfileID == profile
	switch msg.Type {
	case "party_features":
		m.partyFeatures = true
		m.preparation = msg.Preparation
		// Only the host can withdraw the room's scheduled start. A guest
		// who cannot prepare waits in the lobby and catches up at release.
		if host && !m.otherApp && !msg.Preparation && live.UpNext != nil {
			s.mu.Unlock()
			_, err = s.stopPlaybackOnce(ctx, reg.roomID, user, profile)
			return err
		}
		var packets []snapshotDispatch
		if live.UpNext != nil {
			base := s.buildSnapshotLocked(live, 0, "")
			packets = []snapshotDispatch{{conn: m.connection, payload: map[string]any{clusterMessageTypeKey: snapshotMessageType, roomPayloadKey: personalizeSnapshot(base, live, m)}}}
		}
		s.mu.Unlock()
		s.sendDispatches(ctx, packets)
		return nil
	case "party_started":
		permitted := msg.SessionID != "" && m.sessionID == msg.SessionID && live.UpNext == nil && live.room.Phase == RoomPhasePlaying
		s.mu.Unlock()
		if !permitted {
			return ErrConnectionNotAttached
		}
		return nil
	case "hide_together", "hide_personal":
		s.mu.Unlock()
		if msg.ContentID == "" {
			return ErrInvalidSelection
		}
		if msg.Type == "hide_personal" {
			return s.HidePersonal(ctx, user, profile, msg.ContentID, msg.Hidden)
		}
		return s.HideTogether(ctx, user, profile, msg.ContentID, msg.Hidden)
	}
	if !host {
		s.mu.Unlock()
		return ErrRoomForbidden
	}
	switch msg.Type {
	case "advance_action":
		return s.playNextLocked(ctx, live, msg)
	case "party_start":
		return s.resumePartyLocked(ctx, live, msg)
	case "party_options":
		return s.setPartyOptionsLocked(ctx, live, msg)
	default:
		s.mu.Unlock()
		return ErrTransportNotAllowed
	}
}

// Called with s.mu held. Releases it before returning.
func (s *Service) playNextLocked(ctx context.Context, live *liveRoom, msg PartyControl) error {
	id, user, profile := live.room.ID, live.room.HostUserID, live.room.HostProfileID

	if msg.TransitionID == "" {
		s.mu.Unlock()
		return ErrInvalidSelection
	}
	if msg.Action == "cancel" && (live.UpNext != nil && live.UpNext.TransitionID == msg.TransitionID ||
		live.ReleasedTransition == msg.TransitionID && s.now().Before(live.ReleaseUntil)) {
		s.mu.Unlock()
		_, err := s.stopPlaybackOnce(ctx, id, user, profile)
		return err
	}
	if msg.Action != "play_now" || live.UpNext == nil || live.UpNext.TransitionID != msg.TransitionID {
		s.mu.Unlock()
		return ErrRoomStateConflict
	}
	next := *live.UpNext
	if at := s.now().Add(s.highestPingLocked(live)); at.Before(next.StartsAt) {
		next.StartsAt = at.UTC().Truncate(time.Millisecond)
	}
	live.UpNext = &next
	packets, commands := s.maybeResumeFromWaitingLocked(ctx, live, false)
	if packets == nil {
		packets = s.prepareSnapshotDispatchesLocked(live)
	}
	s.mu.Unlock()
	s.sendDispatches(ctx, packets)
	s.sendCommandDispatches(ctx, commands)
	return nil
}

// Called with s.mu held. Releases it before returning.
func (s *Service) resumePartyLocked(ctx context.Context, live *liveRoom, msg PartyControl) error {

	if !msg.Resume || live.ResumePositionSeconds <= 0 || live.room.Phase != RoomPhaseLobby || live.room.SelectedContentID == nil || live.room.SelectionMode != RoomSelectionModeHostPick {
		s.mu.Unlock()
		return ErrRoomStateConflict
	}
	room, pos := live.room, live.ResumePositionSeconds
	s.mu.Unlock()
	updated, err := s.repo.UpdateSelection(ctx, room.ID, SelectItemInput{ContentID: *room.SelectedContentID, FileID: room.SelectedFileID, LibraryID: room.SelectedLibraryID}, RoomPhasePlaying, RoomPlaybackStateWaiting, true, pos, true, s.now(), room.SelectionRevision+1, room.Generation+1, room.Generation)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.adoptSelectionWriteLocked(live, updated)
	packets := s.prepareSnapshotDispatchesLocked(live)
	s.mu.Unlock()
	s.sendDispatches(ctx, packets)
	s.publishRoomStateAfterCommit(ctx, *updated)
	return nil
}

// Called with s.mu held. Releases it before returning.
func (s *Service) setPartyOptionsLocked(ctx context.Context, live *liveRoom, msg PartyControl) error {
	id, user, profile := live.room.ID, live.room.HostUserID, live.room.HostProfileID

	if msg.AutoAdvance == nil && msg.GuestControlPolicy == "" {
		s.mu.Unlock()
		return ErrInvalidSelection
	}
	policy := live.room.GuestControlPolicy
	seek := live.GuestsCanSeek
	if msg.GuestControlPolicy != "" {
		policy = msg.GuestControlPolicy
		if policy != GuestControlPolicyGuestPlayPause && policy != GuestControlPolicyHostOnly {
			s.mu.Unlock()
			return ErrTransportNotAllowed
		}
		seek = policy == GuestControlPolicyGuestPlayPause && msg.GuestsCanSeek
	}
	auto := !live.ManualAdvance
	if msg.AutoAdvance != nil {
		auto = *msg.AutoAdvance
	}
	live.ManualAdvance, live.GuestsCanSeek = !auto, seek
	live.room.GuestControlPolicy = policy
	conflict, err := s.persistRoomChangeLocked(ctx, live, func(r Room, expected int64) (*Room, error) {
		return s.repo.UpdatePolicy(ctx, r.ID, policy, r.Generation, expected)
	})
	if conflict || err != nil {
		s.mu.Unlock()
		if err != nil {
			return err
		}
		return ErrRoomStateConflict
	}
	cancel := !auto && live.UpNext != nil
	packets := s.prepareSnapshotDispatchesLocked(live)
	s.mu.Unlock()
	var grant *bool
	if msg.GuestControlPolicy != "" {
		grant = &seek
	}
	if err := s.savePartyOptions(ctx, user, profile, msg.AutoAdvance, grant); err != nil {
		return err
	}
	if cancel {
		_, err = s.stopPlaybackOnce(ctx, id, user, profile)
		return err
	}
	s.sendDispatches(ctx, packets)
	return nil
}

// The host can operate more than one room. Keep changes made elsewhere to
// whichever setting this request leaves out.
func (s *Service) savePartyOptions(ctx context.Context, user int, profile string, auto, seek *bool) error {
	if repo, ok := s.repo.(*Repository); ok && operationFrom(ctx) != nil {
		if err := repo.execHistory(ctx, user, profile, `INSERT INTO watch_party_host_options(user_id,profile_id,auto_advance,guests_can_seek)
   VALUES($1,$2,COALESCE($3::boolean,true),COALESCE($4::boolean,false))
   ON CONFLICT(user_id,profile_id) DO UPDATE SET
   auto_advance=COALESCE($3,watch_party_host_options.auto_advance),
   guests_can_seek=COALESCE($4,watch_party_host_options.guests_can_seek)`,
			auto, seek); err != nil {
			return errors.New("could not save Watch Party options")
		}
	}
	return nil
}
