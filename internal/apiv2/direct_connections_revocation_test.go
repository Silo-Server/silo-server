package apiv2

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/darthShadow/shunpike/coordination/protocol"
	"github.com/darthShadow/shunpike/coordination/server"
	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/directconn"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type directUserStores struct{ store userstore.UserStore }

func (p directUserStores) ForUser(context.Context, int) (userstore.UserStore, error) {
	return p.store, nil
}
func (directUserStores) Close() error { return nil }

// newDirectDeviceHandler is the real device handler over an in-memory user
// store that knows devices "tv" and "phone" for profile p-owner.
func newDirectDeviceHandler(t *testing.T, revoker handlers.DirectRevoker) *handlers.DeviceHandler {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := userdb.InitSchema(db); err != nil {
		t.Fatal(err)
	}
	store := userdb.NewSQLiteUserStore(db)
	for _, device := range []string{"tv", "phone"} {
		if err := store.RegisterDevice(t.Context(), userstore.DeviceEntry{ProfileID: "p-owner", DeviceID: device, DeviceName: device, DevicePlatform: "tvOS"}); err != nil {
			t.Fatal(err)
		}
	}
	h := handlers.NewDeviceHandler(directUserStores{store: store})
	h.DirectRevoker = revoker
	return h
}

// register stores a registration for an enrolled device, as the registration
// operation does, so the entry is also held by the peer cache.
func (e *directTestEnv) register(device string, key protocol.NodeKey) {
	e.registerFor("1", device, key)
}

func (e *directTestEnv) registerFor(account, device string, key protocol.NodeKey) {
	e.t.Helper()
	reg := protocol.Registration{NodeKey: key, DiscoKey: protocol.DiscoKey{1}, Endpoints: []netip.AddrPort{netip.MustParseAddrPort("203.0.113.9:41641")}}
	ref := server.DeviceRef{Account: server.AccountID(account), Device: server.DeviceID(device)}
	if err := e.store.PutRegistration(e.t.Context(), ref, reg, e.clock.Now().Add(time.Minute), e.clock.Now()); err != nil {
		e.t.Fatal(err)
	}
}

// createDirectTestUser creates an account whose password is "original-password"
// and deletes it when the test ends.
func createDirectTestUser(t *testing.T, users *auth.UserRepository, prefix string) *models.User {
	t.Helper()
	user, err := users.Create(t.Context(), models.CreateUserInput{Username: prefix + uuid.NewString(), Email: uuid.NewString() + "@example.test", Password: "original-password", Role: models.RoleUser})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = users.Delete(context.WithoutCancel(t.Context()), user.ID) })
	return user
}

// requireDirectTicketsLive fails unless every ticket, keyed by device, still
// authorizes; what names the event that must have left them alone.
func requireDirectTicketsLive(t *testing.T, e *directTestEnv, what string, tickets map[string]string) {
	t.Helper()
	for device, ticket := range tickets {
		if _, _, err := e.coord.Authorize(t.Context(), ticket); err != nil {
			t.Fatalf("%s: %s lost its entry: %v", what, device, err)
		}
	}
}

// Sign-out withdraws the entries its login session issued. These rows run
// against Postgres because the sessions are real rows: v1 and v2 logout share
// AuthHandler.Logout, and v1 and v2 deleteSession share AuthHandler.RevokeSession.
func TestDirectRevocationSignOutDB(t *testing.T) {
	pool := scopedRecoveryDB(t)
	users := auth.NewUserRepository(pool)
	sessions := auth.NewSessionRepository(pool)
	jwt := auth.NewJWTService("synthetic-direct-revocation-jwt-secret", time.Minute, time.Hour)
	handler := handlers.NewAuthHandler(auth.NewService(auth.NewLocalProvider(users, sessions), jwt, sessions, users, nil, nil, nil), jwt, nil)

	events := []struct {
		name    string
		signOut func(ctx context.Context, userID int, sessionID string) error
	}{
		{"v2 logout", func(ctx context.Context, userID int, sessionID string) error {
			return handler.Logout(ctx, &auth.Claims{UserID: userID, SessionID: sessionID, TokenType: auth.TokenTypeAccess})
		}},
		{"v2 deleteSession", func(ctx context.Context, userID int, sessionID string) error {
			return handler.RevokeSession(ctx, sessionID, userID)
		}},
	}
	for _, event := range events {
		for _, registered := range []bool{true, false} {
			name := event.name + "/never registered"
			if registered {
				name = event.name + "/registered"
			}
			t.Run(name, func(t *testing.T) {
				e := newDirectTestEnv(t)
				handler.SetDirectRevoker(e.coord)
				ctx := t.Context()
				user := createDirectTestUser(t, users, "direct-signout-")
				account := strconv.Itoa(user.ID)
				session := func(device string) string {
					id := uuid.NewString()
					sessionCtx := ctx
					if device != "" {
						sessionCtx = auth.WithClientDevice(ctx, http.Header{auth.ClientDeviceIDHeader: {device}})
					}
					if err := sessions.Create(sessionCtx, models.AuthSession{ID: id, UserID: user.ID, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
						t.Fatal(err)
					}
					return id
				}
				enroll := func(sessionID, device string, key protocol.NodeKey) string {
					enrollment, err := e.coord.Enroll(ctx, directconn.EnrollRequest{UserID: user.ID, ProfileID: "p-owner", SessionID: sessionID, DeviceID: device, NodeKey: key, ConnectionPath: "automatic"})
					if err != nil {
						t.Fatal(err)
					}
					return enrollment.Ticket
				}
				tvSession, phoneSession, noDeviceSession := session("tv"), session("phone"), session("")
				tv, phone := enroll(tvSession, "tv", directTestKey(1)), enroll(phoneSession, "phone", directTestKey(2))
				if registered {
					e.registerFor(account, "tv", directTestKey(1))
				}

				// A session that issued no entry withdraws none, whatever its device ID.
				if err := event.signOut(ctx, user.ID, noDeviceSession); err != nil {
					t.Fatal(err)
				}
				requireDirectTicketsLive(t, e, "a session with no device signed out", map[string]string{"tv": tv, "phone": phone})

				// A session that declares the tv's device ID but enrolled nothing does not
				// withdraw the entry the tv's own session issued.
				if err := event.signOut(ctx, user.ID, session("tv")); err != nil {
					t.Fatal(err)
				}
				requireDirectTicketsLive(t, e, "a session declaring the tv's device ID signed out", map[string]string{"tv": tv, "phone": phone})

				// A session that enrolled under a device ID other than its own loses that
				// entry when it ends.
				laptopSession := session("laptop")
				watch := enroll(laptopSession, "watch", directTestKey(4))
				if err := event.signOut(ctx, user.ID, laptopSession); err != nil {
					t.Fatal(err)
				}
				if _, _, err := e.coord.Authorize(ctx, watch); !errors.Is(err, directconn.ErrInvalidTicket) {
					t.Fatalf("ticket the signed-out session issued under another device ID: %v, want invalid", err)
				}
				requireDirectTicketsLive(t, e, "the laptop session signed out", map[string]string{"tv": tv, "phone": phone})

				if err := event.signOut(ctx, user.ID, tvSession); err != nil {
					t.Fatal(err)
				}
				if _, _, err := e.coord.Authorize(ctx, tv); !errors.Is(err, directconn.ErrInvalidTicket) {
					t.Fatalf("signed-out device's ticket: %v, want invalid", err)
				}
				requireDirectTicketsLive(t, e, "the tv session signed out", map[string]string{"phone": phone})

				// Ending a session that already ended withdraws nothing it did not issue,
				// so the device's newer enrollment by another session stays.
				newTV := enroll(session("tv"), "tv", directTestKey(3))
				if err := event.signOut(ctx, user.ID, tvSession); err != nil {
					t.Fatal(err)
				}
				requireDirectTicketsLive(t, e, "an ended session signed out again", map[string]string{"tv (newer enrollment)": newTV})
			})
		}
	}
}
