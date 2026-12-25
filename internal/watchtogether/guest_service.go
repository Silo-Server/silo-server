package watchtogether

import "context"

var _ PartyGuestAuthority = (*Service)(nil)

func (s *Service) SetGuestStore(store *GuestStore) { s.guests = store }

// SetGuestStreamKick has the service call kick after a change that may end
// guest streams, so the sweep need not wait for its next run.
func (s *Service) SetGuestStreamKick(kick func()) { s.kickGuestStreams = kick }

func (s *Service) CreateGuestInvite(ctx context.Context, roomID string, userID int, profileID string) (GuestInvite, error) {
	return GuestInvite{}, ErrGuestsUnavailable
}
func (s *Service) ListGuests(ctx context.Context, roomID string, userID int, profileID string) ([]GuestView, int, error) {
	return nil, 0, ErrGuestsUnavailable
}
func (s *Service) EndGuestAsHost(ctx context.Context, roomID string, userID int, profileID, guestID string) error {
	return ErrGuestsUnavailable
}
func (s *Service) LookupGuestInvite(ctx context.Context, token string) (GuestInviteInfo, error) {
	return GuestInviteInfo{}, ErrGuestsUnavailable
}
func (s *Service) ClaimGuestInvite(ctx context.Context, token, pass, displayName string) (GuestPrincipal, error) {
	return GuestPrincipal{}, ErrGuestsUnavailable
}
func (s *Service) AuthenticateGuest(ctx context.Context, pass string) (GuestPrincipal, error) {
	return GuestPrincipal{}, ErrGuestsUnavailable
}
func (s *Service) SeatByID(ctx context.Context, guestID string) (GuestPrincipal, error) {
	return GuestPrincipal{}, ErrGuestsUnavailable
}
func (s *Service) EndGuest(ctx context.Context, guestID, reason string) error {
	return ErrGuestsUnavailable
}
func (s *Service) GuestSnapshot(ctx context.Context, p GuestPrincipal) (GuestSnapshot, error) {
	return GuestSnapshot{}, ErrGuestsUnavailable
}
func (s *Service) ConnectGuest(ctx context.Context, p GuestPrincipal, conn RoomConnection) (*Registration, GuestSnapshot, error) {
	return nil, GuestSnapshot{}, ErrGuestsUnavailable
}
func (s *Service) HandleGuestMessage(ctx context.Context, reg *Registration, p GuestPrincipal, msg GuestMessage) error {
	return ErrGuestsUnavailable
}
func (s *Service) GuestInvitesAvailable(ctx context.Context, userID int) (allowed bool, maxGuests int, err error) {
	return false, 0, nil
}

func (s *Service) ReserveGuestStart(ctx context.Context, p GuestPrincipal, attemptID string, selectionRevision int64) (GuestStream, error) {
	return GuestStream{}, ErrGuestsUnavailable
}
func (s *Service) GuestStreamAllowed(ctx context.Context, attemptID string) (bool, error) {
	return false, ErrGuestsUnavailable
}
func (s *Service) BindGuestSession(ctx context.Context, attemptID, sessionID string, effectiveFileID int) error {
	return ErrGuestsUnavailable
}
func (s *Service) GuestStreamAuthorized(ctx context.Context, sessionID string) (GuestStream, bool, error) {
	return GuestStream{}, false, ErrGuestsUnavailable
}
func (s *Service) OpenGuestStreams(ctx context.Context, guestID string) ([]GuestStream, error) {
	return nil, ErrGuestsUnavailable
}
func (s *Service) ReconcileGuestSeats(ctx context.Context) error { return ErrGuestsUnavailable }
func (s *Service) RevokeGuestStreams(ctx context.Context) error  { return ErrGuestsUnavailable }
func (s *Service) NextGuestStreamsToEnd(ctx context.Context, after GuestStreamKey, limit int) ([]GuestStream, error) {
	return nil, ErrGuestsUnavailable
}
func (s *Service) RevokeGuestStream(ctx context.Context, attemptID string) error {
	return ErrGuestsUnavailable
}
func (s *Service) FinishGuestStream(ctx context.Context, attemptID string, revoke bool) error {
	return ErrGuestsUnavailable
}
func (s *Service) EndGuestBySession(ctx context.Context, sessionID, reason string) (bool, error) {
	return false, ErrGuestsUnavailable
}
func (s *Service) GuestNames(ctx context.Context, sessionIDs []string) (map[string]string, error) {
	return nil, ErrGuestsUnavailable
}
func (s *Service) PurgeGuests(ctx context.Context) error { return ErrGuestsUnavailable }
