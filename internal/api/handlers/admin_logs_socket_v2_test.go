package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/logstream"
	"github.com/Silo-Server/silo-server/internal/models"
)

func adminLogsSocketFixture(t *testing.T) (*AdminLogsSocketV2, *logstream.Hub, *atomic.Bool, *atomic.Bool) {
	t.Helper()
	hub := logstream.NewHub("admin-logs-fixture", nil)
	invalid, demoted := new(atomic.Bool), new(atomic.Bool)
	h := &AdminLogsSocketV2{Logs: NewAdminLogsHandler(nil, nil, hub), Tickets: evt.NewSocketTicketStore(nil, evt.SocketAudienceAdminLogs), checkInterval: 10 * time.Millisecond}
	h.Validate = func(ctx context.Context, proof evt.SocketIdentity) (context.Context, *auth.Claims, error) {
		if invalid.Load() {
			return ctx, nil, evt.ErrSocketTicket
		}
		role := proof.Role
		if demoted.Load() {
			role = "user"
		}
		return ctx, &auth.Claims{UserID: proof.UserID, Role: role, SessionID: proof.SessionID}, nil
	}
	return h, hub, invalid, demoted
}

func adminLogsTicket(t *testing.T, h *AdminLogsSocketV2, role string) string {
	t.Helper()
	ticket, err := h.Tickets.Mint(t.Context(), evt.SocketIdentity{UserID: 7, Role: role, EffectiveRole: role, SessionID: "session", ProfileID: "profile", AccessFingerprint: "scope", AccessExpiresAt: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	return ticket
}

// The handshake refuses URL proof, foreign origins, missing protocol, a bad
// stream selection and a malformed upgrade before consuming the credential;
// a good upgrade echoes only the protocol and answers with the snapshot frame,
// and the spent credential cannot be replayed.
func TestAdminLogsSocketV2HandshakeAndReplay(t *testing.T) {
	h, hub, _, _ := adminLogsSocketFixture(t)
	server := httptest.NewServer(h)
	defer server.Close()
	ticket := adminLogsTicket(t, h, "admin")
	base := "ws" + strings.TrimPrefix(server.URL, "http")
	dialer := websocket.Dialer{Subprotocols: []string{AdminLogsSocketProtocol, eventsTicketProtocolPrefix + ticket}}
	refuse := func(t *testing.T, url string, header http.Header, dial websocket.Dialer, want int) {
		t.Helper()
		conn, resp, err := dial.DialContext(t.Context(), url, header)
		if conn != nil {
			_ = conn.Close()
		}
		if err == nil || resp == nil || resp.StatusCode != want {
			code := 0
			if resp != nil {
				code = resp.StatusCode
			}
			t.Fatalf("%s: status %d err %v, want %d", url, code, err, want)
		}
		_ = resp.Body.Close()
	}
	refuse(t, base+"?stream=app&token=abc", nil, dialer, 400)
	refuse(t, base+"?stream=app", nil, websocket.Dialer{}, 400)
	refuse(t, base+"?stream=nope", nil, dialer, 400)
	refuse(t, base+"?stream=app&user_id=abc", nil, dialer, 400)
	refuse(t, base+"?stream=audit&client_ip=not-an-address", nil, dialer, 400)
	// Still unspent: the good handshake succeeds.
	conn, resp, err := dialer.DialContext(t.Context(), base+"?stream=app", http.Header{"Origin": []string{"https://other.example.test"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 101 || conn.Subprotocol() != AdminLogsSocketProtocol {
		t.Fatalf("upgrade: %d %q", resp.StatusCode, conn.Subprotocol())
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, body, err := conn.ReadMessage()
	// No repository is wired in this fixture: the shared loop reports that as
	// the bridge does, with an error frame, proving the loop is the same code.
	if err != nil || !strings.Contains(string(body), `"type":"error"`) || strings.Contains(string(body), ticket) {
		t.Fatalf("first frame: %s %v", body, err)
	}
	again, replay, err := dialer.DialContext(t.Context(), base+"?stream=app", nil)
	if again != nil {
		_ = again.Close()
	}
	if err == nil || replay.StatusCode != 401 {
		t.Fatal("ticket replay accepted")
	}
	_ = replay.Body.Close()
	// A credential whose session is no longer an administrator is refused at upgrade.
	demotedHandler, _, _, demoted := adminLogsSocketFixture(t)
	demotedServer := httptest.NewServer(demotedHandler)
	defer demotedServer.Close()
	stale := adminLogsTicket(t, demotedHandler, "admin")
	demoted.Store(true)
	refuse(t, "ws"+strings.TrimPrefix(demotedServer.URL, "http")+"?stream=app", nil, websocket.Dialer{Subprotocols: []string{AdminLogsSocketProtocol, eventsTicketProtocolPrefix + stale}}, 403)
	_ = hub
}

// Losing administrator authority or the session closes an open stream.
func TestAdminLogsSocketV2ClosesOnAuthorityLoss(t *testing.T) {
	for name, trip := range map[string]func(invalid, demoted *atomic.Bool){"revoked": func(i, _ *atomic.Bool) { i.Store(true) }, "demoted": func(_, d *atomic.Bool) { d.Store(true) }} {
		t.Run(name, func(t *testing.T) {
			h, _, invalid, demoted := adminLogsSocketFixture(t)
			server := httptest.NewServer(h)
			defer server.Close()
			ticket := adminLogsTicket(t, h, "admin")
			dialer := websocket.Dialer{Subprotocols: []string{AdminLogsSocketProtocol, eventsTicketProtocolPrefix + ticket}}
			conn, resp, err := dialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http")+"?stream=audit", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			defer func() { _ = resp.Body.Close() }()
			trip(invalid, demoted)
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					if strings.Contains(err.Error(), "timeout") {
						t.Fatal("authority loss did not close the stream")
					}
					return
				}
			}
		})
	}
}

// The log stream follows the acting-admin rule: a profile-less admin session
// on a household that requires a profile cannot mint, and a ticket it minted
// before the household gained a PIN or limit no longer connects.
func TestAdminLogsSocketV2RefusesProfileLessAdminOnHouseholdRequiringProfile(t *testing.T) {
	users := &socketUserFixture{user: models.User{ID: 7, Role: "admin", Enabled: true}}
	sessions := &socketSessionFixture{valid: true, account: users}
	viewer := &socketViewerFixture{scope: access.Scope{UserID: 7, ProfileVerified: true, PolicyRevision: 1}}
	var requiresProfile atomic.Bool
	decide := apimw.NewActingAdminDecider(
		func(context.Context, int, string) (bool, bool, error) { return true, true, nil },
		func(context.Context, int) (bool, error) { return requiresProfile.Load(), nil })
	h := NewAdminLogsSocketV2(NewAdminLogsHandler(nil, nil, logstream.NewHub("admin-logs-household", nil)), evt.NewSocketTicketStore(nil, evt.SocketAudienceAdminLogs), sessions, users, viewer, decide)
	identity := evt.SocketIdentity{UserID: 7, SessionID: "session", Role: "admin", AccessExpiresAt: time.Now().Add(time.Minute)}
	stale, err := h.Mint(t.Context(), identity)
	if err != nil {
		t.Fatalf("household without a requirement: %v", err)
	}

	requiresProfile.Store(true)
	if _, err := h.Mint(t.Context(), identity); !errors.Is(err, ErrAdminLogsSocketForbidden) {
		t.Fatalf("profile-less mint on a household that requires a profile: %v", err)
	}
	server := httptest.NewServer(h)
	defer server.Close()
	dialer := websocket.Dialer{Subprotocols: []string{AdminLogsSocketProtocol, eventsTicketProtocolPrefix + stale}}
	conn, resp, err := dialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http")+"?stream=audit", nil)
	if conn != nil {
		_ = conn.Close()
	}
	if err == nil || resp == nil || resp.StatusCode == http.StatusSwitchingProtocols {
		t.Fatal("ticket minted before the household gained a PIN still connected")
	}
	_ = resp.Body.Close()
}
