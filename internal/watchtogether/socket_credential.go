package watchtogether

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/events"
)

const RoomSocketTicketTTL = 30 * time.Second
const RoomSocketMaxLifetime = 5 * time.Minute
const roomSocketTicketPrefix = "silo:watch-together:v2:ticket:"

var ErrRoomSocketCredential = errors.New("invalid or unavailable room socket credential")

// RoomSocketCredential delegates existing authority, never an independent login.
// Session PIN proof and opaque credentials must never enter logs or messages.
// The handler must validate current login/profile/room authority before minting,
// after consumption and throughout the bounded connection lifetime.
type RoomSocketCredential struct {
	RoomID             string                `json:"room_id"`
	Session            events.SocketIdentity `json:"session"`
	RoomProofExpiresAt time.Time             `json:"room_proof_expires_at"`
	ExpiresAt          time.Time             `json:"expires_at"`
	// OtherApp marks a session another app opened with a grant: once
	// connected, its transport requests are refused.
	OtherApp bool `json:"other_app,omitempty"`
}

type RoomSocketCredentialStore struct{ redis *redis.Client }

// NewRoomSocketCredentialStore requires shared Redis. Failure never switches to
// local storage, so a delegated handshake can be consumed at most once cluster-wide.
func NewRoomSocketCredentialStore(client *redis.Client) *RoomSocketCredentialStore {
	return &RoomSocketCredentialStore{redis: client}
}

func validRoomSocketCredential(c RoomSocketCredential, now time.Time) bool {
	return c.RoomID != "" && c.Session.UserID > 0 && c.Session.SessionID != "" && c.Session.ProfileID != "" &&
		c.Session.AccessFingerprint != "" && c.Session.AccessExpiresAt.After(now) && c.RoomProofExpiresAt.After(now)
}

func (s *RoomSocketCredentialStore) Mint(ctx context.Context, credential RoomSocketCredential) (string, error) {
	now := time.Now()
	if s == nil || s.redis == nil || !validRoomSocketCredential(credential, now) {
		return "", ErrRoomSocketCredential
	}
	credential.ExpiresAt = now.Add(RoomSocketTicketTTL)
	for _, expiry := range []time.Time{credential.Session.AccessExpiresAt, credential.RoomProofExpiresAt} {
		if expiry.Before(credential.ExpiresAt) {
			credential.ExpiresAt = expiry
		}
	}
	return mintSocketTicket(ctx, s.redis, roomSocketTicketPrefix, credential, credential.ExpiresAt)
}

// Consume burns the credential even on a room mismatch. Storage consumption is
// not authority validation or admission to a live room.
func (s *RoomSocketCredentialStore) Consume(ctx context.Context, ticket, roomID string) (RoomSocketCredential, error) {
	var credential RoomSocketCredential
	if s == nil || s.redis == nil || !takeSocketTicket(ctx, s.redis, roomSocketTicketPrefix, ticket, &credential) {
		return RoomSocketCredential{}, ErrRoomSocketCredential
	}
	now := time.Now()
	if credential.RoomID != roomID || !validRoomSocketCredential(credential, now) || !credential.ExpiresAt.After(now) {
		return RoomSocketCredential{}, ErrRoomSocketCredential
	}
	return credential, nil
}

// mintSocketTicket stores credential under a new single-use ticket until
// expires.
func mintSocketTicket(ctx context.Context, client *redis.Client, prefix string, credential any, expires time.Time) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	ticket := base64.RawURLEncoding.EncodeToString(raw)
	payload, err := json.Marshal(credential)
	if err != nil {
		return "", err
	}
	ttl := time.Until(expires)
	if ttl <= 0 {
		return "", ErrRoomSocketCredential
	}
	result, err := client.SetArgs(ctx, prefix+ticket, payload, redis.SetArgs{Mode: "NX", TTL: ttl}).Result()
	if err != nil || result != "OK" {
		return "", ErrRoomSocketCredential
	}
	return ticket, nil
}

// takeSocketTicket reads the ticket's credential and uses the ticket up.
func takeSocketTicket(ctx context.Context, client *redis.Client, prefix, ticket string, credential any) bool {
	if len(ticket) != 43 {
		return false
	}
	if raw, err := base64.RawURLEncoding.DecodeString(ticket); err != nil || len(raw) != 32 {
		return false
	}
	data, err := client.GetDel(ctx, prefix+ticket).Bytes()
	return err == nil && json.Unmarshal(data, credential) == nil
}
