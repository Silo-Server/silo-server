package handlers

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

type partyGuestSocketFixture struct {
	pool    *pgxpool.Pool
	service *watchtogether.Service
	guest   watchtogether.GuestPrincipal
	tickets *watchtogether.GuestSocketCredentialStore
	url     string
}

func newPartyGuestSocketFixture(t *testing.T) *partyGuestSocketFixture {
	t.Helper()
	pool := connectionTestPool(t)
	id := uuid.NewString()
	var host int
	if err := pool.QueryRow(t.Context(), `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, "party-guest-socket-"+id).Scan(&host); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM server_settings WHERE key = 'watch_party.guests_enabled'`)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, host)
	})
	if _, err := pool.Exec(t.Context(), `INSERT INTO server_settings (key, value) VALUES ('watch_party.guests_enabled', 'true')`); err != nil {
		t.Fatal(err)
	}
	repo := watchtogether.NewRepository(pool)
	if _, err := repo.CreateRoom(t.Context(), watchtogether.Room{ID: id, Code: id, JoinToken: id, HostUserID: host, HostProfileID: "host",
		Phase: watchtogether.RoomPhaseLobby, PlaybackState: watchtogether.RoomPlaybackStateIdle, SelectionMode: watchtogether.RoomSelectionModeHostPick,
		GuestControlPolicy: watchtogether.GuestControlPolicyGuestPlayPause, Generation: 1, AnchorUpdatedAt: time.Now(), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	service := watchtogether.NewService(repo, nil, nil, nil, nil, nil)
	service.SetGuestStore(watchtogether.NewGuestStore(pool))
	t.Cleanup(service.Close)
	invite, err := service.CreateGuestInvite(t.Context(), id, host, "host")
	if err != nil {
		t.Fatal(err)
	}
	guest, err := service.ClaimGuestInvite(t.Context(), invite.Token, "wpg_"+base64.RawURLEncoding.EncodeToString(make([]byte, 32)), "Alex")
	if err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	f := &partyGuestSocketFixture{pool: pool, service: service, guest: guest, tickets: watchtogether.NewGuestSocketCredentialStore(client)}
	h := &WatchPartyGuestHandler{Room: &WatchTogetherHandler{Service: service}, Tickets: f.tickets, checkInterval: 5 * time.Millisecond}
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	f.url = "ws" + strings.TrimPrefix(server.URL, "http")
	return f
}

func (f *partyGuestSocketFixture) dial(t *testing.T, ticket string) (*websocket.Conn, int) {
	t.Helper()
	dialer := websocket.Dialer{Subprotocols: []string{watchtogether.GuestSocketProtocol, eventsTicketProtocolPrefix + ticket}}
	conn, resp, err := dialer.DialContext(t.Context(), f.url, nil)
	if resp == nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if conn != nil {
		t.Cleanup(func() { _ = conn.Close() })
	}
	return conn, resp.StatusCode
}

func (f *partyGuestSocketFixture) connect(t *testing.T) *websocket.Conn {
	t.Helper()
	ticket, _, err := f.tickets.Mint(t.Context(), f.guest)
	if err != nil {
		t.Fatal(err)
	}
	conn, status := f.dial(t, ticket)
	if conn == nil {
		t.Fatalf("handshake %d", status)
	}
	return conn
}

// readPartyFrame returns the next frame of this type.
func readPartyFrame(t *testing.T, conn *websocket.Conn, kind string) map[string]any {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		var frame map[string]any
		if err := conn.ReadJSON(&frame); err != nil {
			t.Fatalf("no %s frame: %v", kind, err)
		}
		if frame["type"] == kind {
			return frame
		}
	}
}

func TestPartyGuestSocketDB(t *testing.T) {
	f := newPartyGuestSocketFixture(t)
	first := f.connect(t)
	room, _ := readPartyFrame(t, first, "snapshot")["room"].(map[string]any)
	if room["room_id"] != f.guest.RoomID || room["code"] != nil {
		t.Fatalf("snapshot %v", room)
	}
	for body, code := range map[string]string{
		`{"type":"transport_request","action":"pause"}`: "forbidden",
		`{"type":"party_start"}`:                        "bad_request",
		`{"type":"ready","session_id":["a"]}`:           "bad_request",
		`[[]]`:                                          "bad_request",
		`{"type":"attach_session","session_id":"not-a-session"}`:         "bad_request",
		`{"type":"state_report","session_id":"x","position_seconds":{}}`: "bad_request",
	} {
		if err := first.WriteMessage(websocket.TextMessage, []byte(body)); err != nil {
			t.Fatal(err)
		}
		if frame := readPartyFrame(t, first, "error"); frame["code"] != code {
			t.Errorf("%s: %v, want %s", body, frame, code)
		}
	}

	second := f.connect(t)
	readPartyFrame(t, second, "snapshot")
	readPartyFrame(t, first, "connection_replaced")

	// The seat ends where nobody tells this server.
	if _, err := f.pool.Exec(t.Context(), `UPDATE watch_together_guests SET ended_at = now(), end_reason = 'removed' WHERE id = $1`, f.guest.GuestID); err != nil {
		t.Fatal(err)
	}
	if frame := readPartyFrame(t, second, "guest_ended"); frame["reason"] != watchtogether.GuestEndRemoved {
		t.Fatalf("ended frame %v", frame)
	}
	ticket, _, err := f.tickets.Mint(t.Context(), f.guest)
	if err != nil {
		t.Fatal(err)
	}
	if conn, status := f.dial(t, ticket); conn != nil || status != http.StatusUnauthorized {
		t.Fatalf("ended seat connected again: %d", status)
	}
}
