package watchtogether

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/playback"
)

var _ PartyGuestAuthority = (*Service)(nil)

func (s *Service) SetGuestStore(store *GuestStore) { s.guests = store }

// SetGuestStreamKick has the service call kick after a change that may end
// guest streams, so the sweep need not wait for its next run.
func (s *Service) SetGuestStreamKick(kick func()) { s.kickGuestStreams = kick }

func (s *Service) kickGuests() {
	if s.kickGuestStreams != nil {
		s.kickGuestStreams()
	}
}

// guestStore returns the store, or ErrGuestsUnavailable where guests are not
// wired.
func (s *Service) guestStore() (*GuestStore, error) {
	if s == nil || s.guests == nil {
		return nil, ErrGuestsUnavailable
	}
	return s.guests, nil
}

// asGuestHost runs fn as an operation on an open room the caller hosts.
func asGuestHost[T any](ctx context.Context, s *Service, roomID string, userID int, profileID string, fn func(context.Context, *GuestStore, *liveRoom, Room) (T, error)) (T, error) {
	var none T
	store, err := s.guestStore()
	if err != nil {
		return none, err
	}
	if _, err := uuid.Parse(roomID); err != nil {
		return none, ErrRoomNotFound
	}
	return withRoomOperation(ctx, s, roomID, func(ctx context.Context) (T, error) {
		room, live, err := s.getOrLoadLiveRoom(ctx, roomID)
		if err != nil {
			return none, err
		}
		if room.HostUserID != userID || room.HostProfileID != profileID {
			return none, ErrRoomForbidden
		}
		return fn(ctx, store, live, *room)
	})
}

// CreateGuestInvite makes an invite that works for a day: for one person, or
// for anyone with the link when it is reusable.
func (s *Service) CreateGuestInvite(ctx context.Context, roomID string, userID int, profileID string, reusable bool) (GuestInvite, error) {
	token, hash, err := newGuestInviteToken()
	if err != nil {
		return GuestInvite{}, err
	}
	for attempt := 1; ; attempt++ {
		view, err := asGuestHost(ctx, s, roomID, userID, profileID, func(ctx context.Context, store *GuestStore, _ *liveRoom, room Room) (GuestView, error) {
			return store.createInvite(ctx, room, hash, reusable)
		})
		if errors.Is(err, errGuestHostMoved) && attempt < 3 {
			continue
		}
		if err != nil {
			return GuestInvite{}, err
		}
		return GuestInvite{Guest: view, Token: token}, nil
	}
}

// ListGuests returns the party's usable invites and guests, and how many it
// may have.
func (s *Service) ListGuests(ctx context.Context, roomID string, userID int, profileID string) ([]GuestView, int, error) {
	limit := 0
	views, err := asGuestHost(ctx, s, roomID, userID, profileID, func(ctx context.Context, store *GuestStore, live *liveRoom, _ Room) ([]GuestView, error) {
		views, err := store.list(ctx, roomID)
		if err != nil {
			return nil, err
		}
		if limit, err = store.maxGuests(ctx); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		for i := range views {
			views[i].Connected = memberConnected(live.members[guestMemberKey(views[i].ID)])
		}
		return views, nil
	})
	return views, limit, err
}

// EndGuestAsHost revokes an invite or removes a guest. Ending one that
// has already ended succeeds.
func (s *Service) EndGuestAsHost(ctx context.Context, roomID string, userID int, profileID, guestID string) error {
	if _, err := uuid.Parse(guestID); err != nil {
		return ErrGuestNotFound
	}
	_, err := asGuestHost(ctx, s, roomID, userID, profileID, func(ctx context.Context, store *GuestStore, live *liveRoom, _ Room) (struct{}, error) {
		if err := store.endAsHost(ctx, roomID, guestID); err != nil {
			return struct{}{}, err
		}
		s.dropGuest(ctx, live, guestID)
		return struct{}{}, nil
	})
	if err == nil {
		s.kickGuests()
	}
	return err
}

// LookupGuestInvite shows who invites, without using the invite.
func (s *Service) LookupGuestInvite(ctx context.Context, token string) (GuestInviteInfo, error) {
	store, err := s.guestStore()
	if err != nil {
		return GuestInviteInfo{}, err
	}
	if !validGuestSecret(token, guestInvitePrefix) {
		return GuestInviteInfo{}, ErrGuestInviteInvalid
	}
	userID, profileID, expires, err := store.usableInvite(ctx, guestSecretHash(token))
	if err != nil {
		return GuestInviteInfo{}, err
	}
	info := GuestInviteInfo{HostName: fallbackMemberName, ExpiresAt: expires}
	if s.profileNames != nil {
		info.HostName = s.profileNames.ProfileDisplayName(ctx, userID, profileID)
	}
	return info, nil
}

// ClaimGuestInvite seats the holder of pass. The caller has validated
// displayName.
func (s *Service) ClaimGuestInvite(ctx context.Context, token, pass, displayName string) (GuestPrincipal, error) {
	store, err := s.guestStore()
	if err != nil {
		return GuestPrincipal{}, err
	}
	if !validGuestSecret(token, guestInvitePrefix) {
		return GuestPrincipal{}, ErrGuestInviteInvalid
	}
	invite, passHash := guestSecretHash(token), guestSecretHash(pass)
	seat, err := store.claim(ctx, invite, passHash, displayName)
	if !errors.Is(err, ErrGuestInviteInvalid) {
		return seat, err
	}
	return s.claimReusableInvite(ctx, store, invite, passHash, displayName)
}

func (s *Service) claimReusableInvite(ctx context.Context, store *GuestStore, invite, pass []byte, name string) (GuestPrincipal, error) {
	roomID, err := store.reusableInviteRoom(ctx, invite)
	if err != nil {
		return GuestPrincipal{}, err
	}
	for attempt := 1; ; attempt++ {
		seat, err := withRoomOperation(ctx, s, roomID, func(ctx context.Context) (GuestPrincipal, error) {
			room, _, err := s.getOrLoadLiveRoom(ctx, roomID)
			if err != nil {
				return GuestPrincipal{}, err
			}
			return store.claimReusable(ctx, *room, invite, pass, name)
		})
		switch {
		case errors.Is(err, errGuestHostMoved) && attempt < 3:
			continue
		case errors.Is(err, ErrRoomClosed), errors.Is(err, ErrRoomNotFound), errors.Is(err, ErrGuestsDisabled), errors.Is(err, ErrGuestsNotAllowed):
			err = ErrGuestInviteInvalid
		}
		return seat, err
	}
}

// ValidGuestPass reports whether pass has the form a guest's client makes.
func ValidGuestPass(pass string) bool { return validGuestSecret(pass, guestPassPrefix) }

// AuthenticateGuest resolves a pass to its live seat: ErrGuestUnknown when no
// seat has it, *GuestEndedError when that seat has ended.
func (s *Service) AuthenticateGuest(ctx context.Context, pass string) (GuestPrincipal, error) {
	store, err := s.guestStore()
	if err != nil {
		return GuestPrincipal{}, err
	}
	if !ValidGuestPass(pass) {
		return GuestPrincipal{}, ErrGuestUnknown
	}
	return store.seat(ctx, `g.pass_hash = $1`, guestSecretHash(pass))
}

// SeatByID is AuthenticateGuest for a guest that was admitted earlier.
func (s *Service) SeatByID(ctx context.Context, guestID string) (GuestPrincipal, error) {
	store, err := s.guestStore()
	if err != nil {
		return GuestPrincipal{}, err
	}
	return store.seat(ctx, `g.id = $1`, guestID)
}

// EndGuest ends a seat and takes the guest out of the room.
func (s *Service) EndGuest(ctx context.Context, guestID, reason string) error {
	store, err := s.guestStore()
	if err != nil {
		return err
	}
	if err := store.end(ctx, guestID, reason); err != nil {
		return err
	}
	s.leaveRoomAsGuest(ctx, store, guestID)
	s.kickGuests()
	return nil
}

// leaveRoomAsGuest takes a guest whose seat has ended out of the room. The
// seat is what counts, so a failure only delays it: the guest's socket checks
// the seat again on its own.
func (s *Service) leaveRoomAsGuest(ctx context.Context, store *GuestStore, guestID string) {
	roomID, err := store.roomOf(ctx, guestID)
	if err == nil {
		_, err = withRoomOperation(ctx, s, roomID, func(ctx context.Context) (struct{}, error) {
			_, live, err := s.getOrLoadLiveRoom(ctx, roomID)
			if err == nil {
				s.dropGuest(ctx, live, guestID)
			}
			return struct{}{}, err
		})
	}
	if err != nil && !errors.Is(err, ErrGuestNotFound) && !errors.Is(err, ErrRoomClosed) && !errors.Is(err, ErrRoomNotFound) {
		slog.WarnContext(ctx, "watch party guest left the room late", "error", err)
	}
}

// dropGuest removes a guest from the room and ends their connection here. The
// server holding it otherwise ends it when it reads the room's new members.
func (s *Service) dropGuest(ctx context.Context, live *liveRoom, guestID string) {
	s.mu.Lock()
	key := guestMemberKey(guestID)
	member := live.members[key]
	if member == nil {
		s.mu.Unlock()
		return
	}
	delete(live.members, key)
	if memberConnected(member) {
		s.activityLocked(ctx, live, member, "left", 0)
	}
	dispatches := s.prepareSnapshotDispatchesLocked(live)
	s.mu.Unlock()
	if member.connection != nil {
		afterRoomCommit(ctx, func() { closeDroppedConnection(member) })
	}
	s.sendDispatches(ctx, dispatches)
}

// closeDroppedConnection closes the connection of a member who is no longer in
// the room. A guest's adapter first tells the guest why their seat ended.
func closeDroppedConnection(member *memberState) {
	if guest, ok := member.connection.(interface{ CloseGuestEnded() }); ok && member.isPartyGuest() {
		guest.CloseGuestEnded()
		return
	}
	_ = member.connection.Close()
}

// GuestSnapshot reads the party as the guest sees it.
func (s *Service) GuestSnapshot(ctx context.Context, p GuestPrincipal) (GuestSnapshot, error) {
	if _, err := s.guestStore(); err != nil {
		return GuestSnapshot{}, err
	}
	return withRoomOperation(ctx, s, p.RoomID, func(ctx context.Context) (GuestSnapshot, error) {
		_, live, err := s.getOrLoadLiveRoom(ctx, p.RoomID)
		if err != nil {
			return GuestSnapshot{}, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.guestSnapshotLocked(live, p.ProfileID()), nil
	})
}

// ConnectGuest connects a guest to the room, replacing their earlier
// connection. The seat is read again under the room lock, which the host's
// removal also holds, so a removed guest cannot come back in.
func (s *Service) ConnectGuest(ctx context.Context, p GuestPrincipal, conn RoomConnection) (*Registration, error) {
	store, err := s.guestStore()
	if err != nil {
		return nil, err
	}
	return withRoomOperation(ctx, s, p.RoomID, func(ctx context.Context) (*Registration, error) {
		seat, err := store.seat(ctx, `g.id = $1`, p.GuestID)
		if err != nil {
			return nil, err
		}
		reg, _, err := s.connect(ctx, p.RoomID, 0, p.ProfileID(), conn, seat.DisplayName, "", false)
		return reg, err
	})
}

// HandleGuestMessage applies one message from a guest's socket. A guest
// watches along: nothing they send holds, moves or controls the room.
func (s *Service) HandleGuestMessage(ctx context.Context, reg *Registration, p GuestPrincipal, msg GuestMessage) error {
	profileID := p.ProfileID()
	if reg == nil || reg.memberKey != buildMemberKey(0, profileID) {
		return ErrRoomForbidden
	}
	var err error
	switch msg.Type {
	case "attach_session":
		err = s.attachGuestSession(ctx, reg, p, msg.Report.SessionID)
	case "state_report":
		_, err = s.HandleStateReportForConnection(ctx, reg, 0, profileID, msg.Report)
	case "ready":
		_, err = s.HandleReadyForConnection(ctx, reg, 0, profileID, msg.Report)
	case "buffering":
		_, err = s.HandleBufferingForConnection(ctx, reg, 0, profileID, msg.Report)
	case "transport_request":
		err = ErrTransportNotAllowed
	default:
		err = ErrGuestMessage
	}
	return err
}

// attachGuestSession attaches the guest's current stream, which must be theirs
// and still have its authority.
func (s *Service) attachGuestSession(ctx context.Context, reg *Registration, p GuestPrincipal, sessionID string) error {
	stream, ok, err := s.GuestStreamAuthorized(ctx, sessionID)
	if err != nil {
		return err
	}
	if !ok || stream.GuestID != p.GuestID || s.files == nil {
		return ErrSessionMismatch
	}
	file, err := s.files.GetByID(ctx, stream.FileID)
	if err != nil {
		return err
	}
	session := &roomPlaybackSession{UserID: stream.HostUserID, ProfileID: p.ProfileID(), MediaFileID: stream.FileID}
	_, err = withRoomOperation(ctx, s, reg.roomID, func(ctx context.Context) (Snapshot, error) {
		return s.attachSessionForConnection(ctx, reg, 0, p.ProfileID(), stream.SessionID, session, file)
	})
	return err
}

// GuestInvitesAvailable reports whether the account may invite guests to the
// parties it hosts, and how many per party.
func (s *Service) GuestInvitesAvailable(ctx context.Context, userID int) (allowed bool, maxGuests int, err error) {
	if s == nil || s.guests == nil {
		return false, 0, nil
	}
	if allowed, err = s.guests.featureAllowed(ctx, userID); err != nil || !allowed {
		return false, 0, err
	}
	maxGuests, err = s.guests.maxGuests(ctx)
	return err == nil, maxGuests, err
}

func (s *Service) ReserveGuestStart(ctx context.Context, p GuestPrincipal, attemptID string, selectionRevision int64) (GuestStream, error) {
	store, err := s.guestStore()
	if err != nil {
		return GuestStream{}, err
	}
	return store.reserve(ctx, p, attemptID, selectionRevision, s.now())
}

func (s *Service) GuestStreamAllowed(ctx context.Context, attemptID string) (bool, error) {
	store, err := s.guestStore()
	if err != nil {
		return false, err
	}
	return store.streamAllowed(ctx, attemptID)
}

func (s *Service) BindGuestSession(ctx context.Context, attemptID, sessionID string, effectiveFileID int) error {
	store, err := s.guestStore()
	if err != nil {
		return err
	}
	return store.bind(ctx, attemptID, sessionID, effectiveFileID)
}

func (s *Service) GuestStreamAuthorized(ctx context.Context, sessionID string) (GuestStream, bool, error) {
	store, err := s.guestStore()
	if err != nil {
		return GuestStream{}, false, err
	}
	return store.authorized(ctx, sessionID)
}

func (s *Service) OpenGuestStreams(ctx context.Context, guestID string) ([]GuestStream, error) {
	store, err := s.guestStore()
	if err != nil {
		return nil, err
	}
	return store.open(ctx, guestID)
}

func (s *Service) ReconcileGuestSeats(ctx context.Context) error {
	store, err := s.guestStore()
	if err != nil {
		return err
	}
	return store.reconcileSeats(ctx)
}

func (s *Service) RevokeGuestStreams(ctx context.Context) error {
	store, err := s.guestStore()
	if err != nil {
		return err
	}
	return store.revokeStreams(ctx)
}

func (s *Service) NextGuestStreamsToEnd(ctx context.Context, after GuestStreamKey, limit int) ([]GuestStream, error) {
	store, err := s.guestStore()
	if err != nil {
		return nil, err
	}
	return store.nextToEnd(ctx, after, limit)
}

func (s *Service) RevokeGuestStream(ctx context.Context, attemptID string) error {
	store, err := s.guestStore()
	if err != nil {
		return err
	}
	return store.revokeStream(ctx, attemptID)
}

func (s *Service) FinishGuestStream(ctx context.Context, attemptID string, revoke bool) error {
	store, err := s.guestStore()
	if err != nil {
		return err
	}
	return store.finishStream(ctx, attemptID, revoke)
}

func (s *Service) EndGuestBySession(ctx context.Context, sessionID, reason string) (bool, error) {
	store, err := s.guestStore()
	if err != nil {
		return false, err
	}
	guestID, err := store.endBySession(ctx, sessionID, reason)
	if err != nil || guestID == "" {
		return false, err
	}
	s.leaveRoomAsGuest(ctx, store, guestID)
	return true, nil
}

func (s *Service) GuestNames(ctx context.Context, sessionIDs []string) (map[string]string, error) {
	store, err := s.guestStore()
	if err != nil {
		return nil, err
	}
	return store.names(ctx, sessionIDs)
}

func (s *Service) PurgeGuests(ctx context.Context) error {
	store, err := s.guestStore()
	if err != nil {
		return err
	}
	return store.purge(ctx)
}

func guestMemberKey(guestID string) string {
	return buildMemberKey(0, playback.PartyGuestProfileID(guestID))
}

// isPartyGuest reports whether the member is a person without an account.
func (m *memberState) isPartyGuest() bool {
	if m == nil || m.userID != 0 {
		return false
	}
	_, ok := playback.PartyGuestID(m.profileID)
	return ok
}

// accountMembers leaves out party guests, who have no library access, history
// or watch state of their own.
func accountMembers(members []MemberSummary) []MemberSummary {
	accounts := make([]MemberSummary, 0, len(members))
	for _, member := range members {
		if !member.IsGuest {
			accounts = append(accounts, member)
		}
	}
	return accounts
}

// guestSnapshotLocked builds the party as the guest with this profile ID sees
// it. Must be called with s.mu held.
func (s *Service) guestSnapshotLocked(live *liveRoom, profileID string) GuestSnapshot {
	room := live.room
	host := live.members[buildMemberKey(room.HostUserID, room.HostProfileID)]
	snapshot := GuestSnapshot{
		RoomID: room.ID, Phase: room.Phase, PlaybackState: room.PlaybackState, SelectionRevision: room.SelectionRevision,
		IsPaused: room.IsPaused, AnchorPositionSeconds: s.expectedPositionLocked(live),
		AnchorUpdatedAt: room.AnchorUpdatedAt.UTC().Format(time.RFC3339), Generation: room.Generation,
		HostName: fallbackMemberName, HostConnected: memberConnected(host),
	}
	if host != nil {
		snapshot.HostName = host.displayName
	}
	if live.UpNext != nil {
		snapshot.UpNext = &GuestUpNext{StartsAt: live.UpNext.StartsAt}
	}
	snapshot.CanStart = room.Phase == RoomPhasePlaying && live.UpNext == nil && memberConnected(host) && host.sessionID != ""
	if self := live.members[buildMemberKey(0, profileID)]; self != nil {
		snapshot.SelfIgnoreWait, snapshot.AttachedSessionID = self.ignoreWait, self.sessionID
	}
	members := s.buildSnapshotLocked(live, 0, profileID).Members
	snapshot.Members = make([]GuestMemberSummary, 0, len(members))
	for _, m := range members {
		snapshot.Members = append(snapshot.Members, GuestMemberSummary{DisplayName: m.DisplayName, IsHost: m.IsHost,
			IsSelf: m.IsSelf, IsGuest: m.IsGuest, IsReady: m.IsReady, IsBuffering: m.IsBuffering})
	}
	return snapshot
}
