package watchtogether

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

// GuestSocketProtocol is the subprotocol of a party guest's room socket.
const GuestSocketProtocol = "silo.room.guest.v1"

const guestSocketTicketPrefix = "silo:watch-together:guest:ticket:"

// GuestSocketCredential lets the holder of one ticket connect as one guest. It
// names the seat and never carries the guest's pass.
type GuestSocketCredential struct {
	RoomID    string    `json:"room_id"`
	GuestID   string    `json:"guest_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

// GuestSocketCredentialStore keeps guest tickets in shared Redis, apart from
// members' tickets, so neither opens the other's socket.
type GuestSocketCredentialStore struct{ redis *redis.Client }

func NewGuestSocketCredentialStore(client *redis.Client) *GuestSocketCredentialStore {
	return &GuestSocketCredentialStore{redis: client}
}

func (s *GuestSocketCredentialStore) Mint(ctx context.Context, p GuestPrincipal) (string, time.Time, error) {
	if s == nil || s.redis == nil || p.RoomID == "" || p.GuestID == "" {
		return "", time.Time{}, ErrRoomSocketCredential
	}
	expires := time.Now().Add(RoomSocketTicketTTL)
	ticket, err := mintSocketTicket(ctx, s.redis, guestSocketTicketPrefix, GuestSocketCredential{RoomID: p.RoomID, GuestID: p.GuestID, ExpiresAt: expires}, expires)
	return ticket, expires, err
}

// Consume uses the ticket up. The caller still checks the seat it names.
func (s *GuestSocketCredentialStore) Consume(ctx context.Context, ticket string) (GuestSocketCredential, error) {
	var credential GuestSocketCredential
	if s == nil || s.redis == nil || !takeSocketTicket(ctx, s.redis, guestSocketTicketPrefix, ticket, &credential) ||
		credential.RoomID == "" || credential.GuestID == "" || !credential.ExpiresAt.After(time.Now()) {
		return GuestSocketCredential{}, ErrRoomSocketCredential
	}
	return credential, nil
}
