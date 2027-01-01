package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/policy"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// socketValidity is what the fixture validator answers: nil until a test
// stores the error the next periodic check should fail with.
type socketValidity struct{ err atomic.Pointer[error] }

func (v *socketValidity) fail(err error) { v.err.Store(&err) }

func socketTestHandler() (*EventsSocketV2, *socketValidity) {
	validity := new(socketValidity)
	h := &EventsSocketV2{Events: NewEventsHandler(evt.NewHub("socket-fixture", nil), nil, nil, nil, nil, nil), Tickets: evt.NewSocketTicketStore(nil, evt.SocketAudienceEvents), checkInterval: time.Millisecond * 10}
	h.Validate = func(ctx context.Context, proof evt.SocketIdentity) (context.Context, *auth.Claims, error) {
		if err := validity.err.Load(); err != nil {
			return ctx, nil, *err
		}
		return ctx, &auth.Claims{UserID: proof.UserID, Role: proof.Role, SessionID: proof.SessionID}, nil
	}
	return h, validity
}
func socketTestTicket(t *testing.T, h *EventsSocketV2, expires time.Time) string {
	t.Helper()
	ticket, err := h.Tickets.Mint(t.Context(), evt.SocketIdentity{UserID: 7, Role: "user", SessionID: "session", ProfileID: "profile", AccessFingerprint: "scope", AccessExpiresAt: expires})
	if err != nil {
		t.Fatal(err)
	}
	return ticket
}
func TestEventsSocketV2ProofOriginProtocolAndReplay(t *testing.T) {
	h, _ := socketTestHandler()
	server := httptest.NewServer(h)
	defer server.Close()
	ticket := socketTestTicket(t, h, time.Now().Add(time.Minute))
	endpoint := "ws" + strings.TrimPrefix(server.URL, "http") + "?channels=user_state"
	dialer := websocket.Dialer{Subprotocols: []string{EventsSocketProtocol, eventsTicketProtocolPrefix + ticket}}
	// The ticket authorizes; a page on any origin may present it.
	conn, resp, err := dialer.DialContext(t.Context(), endpoint, http.Header{"Origin": []string{"http://tv-app.example.test"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	defer func() { _ = resp.Body.Close() }()
	if conn.Subprotocol() != EventsSocketProtocol {
		t.Fatal("credential protocol echoed")
	}
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	_, body, err := conn.ReadMessage()
	if err != nil || !strings.Contains(string(body), `"type":"hello"`) || strings.Contains(string(body), ticket) {
		t.Fatalf("hello: %s %v", body, err)
	}
	again, replay, err := dialer.DialContext(t.Context(), endpoint, nil)
	if again != nil {
		_ = again.Close()
	}
	if err == nil || replay.StatusCode != 401 {
		t.Fatal("ticket replay accepted")
	}
	_ = replay.Body.Close()
}

// Every way the server ends an open events socket sends a close frame whose
// code and reason tell the client what to do next; an access change also
// sends the access_changed frame first.
func TestEventsSocketV2ClosesWithCodeForCause(t *testing.T) {
	for name, tc := range map[string]struct {
		cause      error
		lifetime   time.Duration
		wantCode   int
		wantReason string
	}{
		"access changed":     {cause: errSocketAccessChanged, wantCode: SocketCloseAccessChanged, wantReason: "access_changed"},
		"credential invalid": {cause: errSocketCredentialInvalid, wantCode: SocketCloseCredentialInvalid, wantReason: "credential_invalid"},
		"plain refusal":      {cause: evt.ErrSocketTicket, wantCode: SocketCloseCredentialInvalid, wantReason: "credential_invalid"},
		"check failed":       {cause: socketAuthorityUnavailable(context.DeadlineExceeded), wantCode: SocketCloseAuthorityUnavailable, wantReason: "authority_unavailable"},
		"lifetime ended":     {lifetime: 150 * time.Millisecond, wantCode: SocketCloseLifetimeEnded, wantReason: "lifetime_ended"},
	} {
		t.Run(name, func(t *testing.T) {
			h, validity := socketTestHandler()
			server := httptest.NewServer(h)
			defer server.Close()
			lifetime := tc.lifetime
			if lifetime == 0 {
				lifetime = time.Minute
			}
			ticket := socketTestTicket(t, h, time.Now().Add(lifetime))
			dialer := websocket.Dialer{Subprotocols: []string{EventsSocketProtocol, eventsTicketProtocolPrefix + ticket}}
			conn, resp, err := dialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http")+"?channels=user_state", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			defer func() { _ = resp.Body.Close() }()
			if _, _, err := conn.ReadMessage(); err != nil {
				t.Fatal("connection did not become live", err)
			}
			if tc.cause != nil {
				validity.fail(tc.cause)
			}
			frames, err := readUntilClosed(t, conn)

			var closeErr *websocket.CloseError
			if !errors.As(err, &closeErr) || closeErr.Code != tc.wantCode || closeErr.Text != tc.wantReason {
				t.Fatalf("close = %v, want %d %q", err, tc.wantCode, tc.wantReason)
			}
			signaled := slices.Contains(frames, `{"type":"access_changed"}`)
			if wantSignal := tc.wantCode == SocketCloseAccessChanged; signaled != wantSignal {
				t.Fatalf("frames %q: access_changed frame = %v, want %v", frames, signaled, wantSignal)
			}
			if signaled && frames[len(frames)-1] != `{"type":"access_changed"}` {
				t.Fatalf("frames %q: access_changed must be the last frame before the close", frames)
			}
		})
	}
}

// socketSessionFixture is one session of account: valid or ended, and a
// remote-playback handoff bound to remoteProfile when that is set. Like the
// repository, it reports the account's current role.
type socketSessionFixture struct {
	valid         bool
	account       *socketUserFixture
	remoteProfile string
}

func (s *socketSessionFixture) ActiveSession(context.Context, string, int) (auth.SessionAuthority, bool, error) {
	if !s.valid {
		return auth.SessionAuthority{}, false, nil
	}
	if s.remoteProfile != "" {
		return auth.SessionAuthority{Role: models.RoleUser, Purpose: models.SessionPurposeRemotePlayback, BoundProfileID: s.remoteProfile}, true, nil
	}
	return auth.SessionAuthority{Role: s.account.user.Role, Purpose: models.SessionPurposeAccount}, true, nil
}

// socketUserFixture is one account; err, when set, is the read's failure.
type socketUserFixture struct {
	user  models.User
	err   error
	calls atomic.Int64
}

func (s *socketUserFixture) GetByID(context.Context, int) (*models.User, error) {
	s.calls.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	return &s.user, nil
}

type socketViewerFixture struct {
	scope access.Scope
	err   error
}

func (s *socketViewerFixture) Resolve(context.Context, access.ResolveInput) (access.Scope, error) {
	return s.scope, s.err
}

func TestEventsSocketV2ValidatesCurrentSessionAccountAndProfile(t *testing.T) {
	events, _ := socketTestHandler()
	users := &socketUserFixture{user: models.User{ID: 7, Role: "admin", Enabled: true}}
	sessions := &socketSessionFixture{valid: true, account: users}
	viewer := &socketViewerFixture{scope: access.Scope{UserID: 7, ProfileID: "secondary", ProfileVerified: true, PolicyRevision: 1}}
	primaryFlag := false
	h := NewEventsSocketV2(events.Events, events.Tickets, sessions, users, viewer, apimw.NewActingAdminDecider(func(context.Context, int, string) (bool, bool, error) { return primaryFlag, true, nil }, nil), nil)
	proof := evt.SocketIdentity{UserID: 7, SessionID: "session", Role: "admin", ProfileID: "secondary", AccessExpiresAt: time.Now().Add(time.Minute)}
	ticket, err := h.Mint(t.Context(), proof)
	if err != nil {
		t.Fatal(err)
	}
	proof, err = h.Tickets.Consume(t.Context(), ticket)
	if err != nil {
		t.Fatal(err)
	}
	_, claims, err := h.Validate(t.Context(), proof)
	if err != nil || claims.Role == "admin" {
		t.Fatal("secondary profile gained administrator channels")
	}
	// Access changes under a valid session are told apart from a dead
	// credential, and both still fail validation.
	accessChanged := func(name string) {
		t.Helper()
		_, _, err := h.Validate(t.Context(), proof)
		if !errors.Is(err, errSocketAccessChanged) || !errors.Is(err, evt.ErrSocketTicket) {
			t.Fatalf("%s: error = %v, want an access change", name, err)
		}
	}
	credentialEnded := func(name string) {
		t.Helper()
		_, _, err := h.Validate(t.Context(), proof)
		if !errors.Is(err, evt.ErrSocketTicket) || errors.Is(err, errSocketAccessChanged) {
			t.Fatalf("%s: error = %v, want an ended credential", name, err)
		}
	}
	primaryFlag = true
	accessChanged("changed administrator-profile authority")
	primaryFlag = false
	sessions.valid = false
	credentialEnded("revoked session")
	sessions.valid = true
	users.user.Enabled = false
	credentialEnded("disabled account")
	users.user.Enabled = true
	users.user.Role = "user"
	accessChanged("changed account role")
	users.user.Role = "admin"
	viewer.scope.PolicyRevision++
	accessChanged("changed viewer policy")
	viewer.scope.PolicyRevision--
	viewer.scope.ProfileVerified = false
	accessChanged("profile no longer verified")
	viewer.scope.ProfileVerified = true
	viewer.err = access.ErrProfileUnverified
	accessChanged("stale profile token")
	viewer.err = evt.ErrSocketTicket
	credentialEnded("lost profile proof")
	viewer.err = nil
	// Preferences that fell back to their defaults during a failed read are
	// not an access change, even though the fallback scope hashes
	// differently.
	viewer.scope.DisabledLibraryIDs = []int{3}
	accessChanged("hidden libraries changed")
	viewer.scope.PreferencesDegraded = true
	if _, _, err := h.Validate(t.Context(), proof); err != nil {
		t.Fatalf("degraded preferences: error = %v, want the check skipped", err)
	}
	// Nor does a ticket carry a fingerprint of fallback preferences.
	if _, err := h.Mint(t.Context(), evt.SocketIdentity{UserID: 7, SessionID: "session", Role: "admin", ProfileID: "secondary", AccessExpiresAt: time.Now().Add(time.Minute)}); !errors.Is(err, evt.ErrSocketAuthorityUnavailable) {
		t.Fatalf("mint with degraded preferences: error = %v, want refused as retryable", err)
	}
}

// readUntilClosed reads frames until the server ends the connection and
// returns the text frames and the read error that ended it.
func readUntilClosed(t *testing.T, conn *websocket.Conn) ([]string, error) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var frames []string
	for {
		_, body, err := conn.ReadMessage()
		if err != nil {
			if strings.Contains(err.Error(), "timeout") {
				t.Fatal("connection was not closed")
			}
			return frames, err
		}
		frames = append(frames, strings.TrimSpace(string(body)))
	}
}

// A remote-playback handoff's ticket validates as its bound profile with the
// account role "user", even on an admin account, and a ticket naming another
// profile is refused.
func TestSocketValidatorBindsRemotePlayback(t *testing.T) {
	events, _ := socketTestHandler()
	users := &socketUserFixture{user: models.User{ID: 7, Role: "admin", Enabled: true}}
	sessions := &socketSessionFixture{valid: true, account: users, remoteProfile: "kid"}
	viewer := &socketViewerFixture{scope: access.Scope{UserID: 7, ProfileID: "kid", ProfileVerified: true, PolicyRevision: 1}}
	h := NewEventsSocketV2(events.Events, events.Tickets, sessions, users, viewer, apimw.NewActingAdminDecider(func(context.Context, int, string) (bool, bool, error) { return true, true, nil }, nil), nil)
	identity := evt.SocketIdentity{UserID: 7, SessionID: "session", Role: "user", ProfileID: "kid", AccessExpiresAt: time.Now().Add(time.Minute)}
	_, claims, err := h.Validate(t.Context(), identity)
	if err != nil || claims.Role != "user" || !claims.IsRemotePlayback() || claims.IsOwnLoginSession() {
		t.Fatalf("handoff ticket = %+v, %v", claims, err)
	}
	identity.ProfileID = "parent"
	if _, _, err := h.Validate(t.Context(), identity); !errors.Is(err, errSocketAccessChanged) {
		t.Fatalf("ticket for another profile: %v", err)
	}
	// A ticket an older release minted with the admin role is an access
	// change: the client fetches a new one.
	identity.ProfileID, identity.Role = "kid", "admin"
	if _, _, err := h.Validate(t.Context(), identity); !errors.Is(err, errSocketAccessChanged) {
		t.Fatalf("admin ticket for a handoff: %v", err)
	}
}

// The Watch Together socket refuses a handoff's ticket, at the handshake and
// on every recheck, even one naming the bound profile that the events socket
// accepts: one minted before the session was bound, or by an older node.
func TestWatchTogetherSocketRefusesRemotePlayback(t *testing.T) {
	users := &socketUserFixture{user: models.User{ID: 7, Role: "user", Enabled: true}}
	sessions := &socketSessionFixture{valid: true, account: users, remoteProfile: "kid"}
	viewer := &socketViewerFixture{scope: access.Scope{UserID: 7, ProfileID: "kid", ProfileVerified: true, PolicyRevision: 1}}
	primary := func(context.Context, int, string) (bool, bool, error) { return false, true, nil }
	identity := evt.SocketIdentity{UserID: 7, SessionID: "session", Role: "user", ProfileID: "kid", AccessExpiresAt: time.Now().Add(time.Minute)}
	room := NewWatchTogetherSocketV2(nil, nil, sessions, users, viewer, apimw.NewActingAdminDecider(primary, nil))
	if _, _, err := room.Validate(t.Context(), identity); !errors.Is(err, evt.ErrSocketTicket) {
		t.Fatalf("handoff room ticket: %v", err)
	}
	sessions.remoteProfile = ""
	if _, claims, err := room.Validate(t.Context(), identity); err != nil || claims.IsRemotePlayback() {
		t.Fatalf("ordinary room ticket = %+v, %v", claims, err)
	}
}

// A profile-less admin session holds the administrator role only while its
// household does not require a profile, the rule the HTTP admin routes apply:
// a ticket minted after the household gains a PIN or a limit carries the user
// role, and one minted before it stops validating.
func TestSocketValidatorProfileLessAdminFollowsHouseholdRequirement(t *testing.T) {
	events, _ := socketTestHandler()
	users := &socketUserFixture{user: models.User{ID: 7, Role: "admin", Enabled: true}}
	sessions := &socketSessionFixture{valid: true, account: users}
	viewer := &socketViewerFixture{scope: access.Scope{UserID: 7, ProfileVerified: true, PolicyRevision: 1}}
	var requiresProfile atomic.Bool
	var householdDown atomic.Bool
	decide := apimw.NewActingAdminDecider(
		func(context.Context, int, string) (bool, bool, error) { return true, true, nil },
		func(context.Context, int) (bool, error) {
			if householdDown.Load() {
				return false, errors.New("profile store down")
			}
			return requiresProfile.Load(), nil
		})
	h := NewEventsSocketV2(events.Events, events.Tickets, sessions, users, viewer, decide, nil)
	identity := evt.SocketIdentity{UserID: 7, SessionID: "session", Role: "admin", AccessExpiresAt: time.Now().Add(time.Minute)}
	mint := func() evt.SocketIdentity {
		t.Helper()
		ticket, err := h.Mint(t.Context(), identity)
		if err != nil {
			t.Fatal(err)
		}
		proof, err := h.Tickets.Consume(t.Context(), ticket)
		if err != nil {
			t.Fatal(err)
		}
		return proof
	}

	open := mint()
	if _, claims, err := h.Validate(t.Context(), open); err != nil || claims.Role != "admin" {
		t.Fatalf("household without a requirement: %+v, %v", claims, err)
	}

	requiresProfile.Store(true)
	if _, _, err := h.Validate(t.Context(), open); !errors.Is(err, errSocketAccessChanged) {
		t.Fatalf("open admin socket after the household gained a PIN: %v, want an access change", err)
	}
	demoted := mint()
	if demoted.EffectiveRole != "user" {
		t.Fatalf("profile-less ticket effective role = %q, want user", demoted.EffectiveRole)
	}
	_, claims, err := h.Validate(t.Context(), demoted)
	if err != nil || claims.Role != "user" {
		t.Fatalf("profile-less ticket on a household that requires a profile: %+v, %v", claims, err)
	}
	if channels := allowedChannelsForClaims(claims); slices.Contains(channels, evt.ChannelSessions) {
		t.Fatalf("profile-less session offered the administrator channels: %v", channels)
	}

	householdDown.Store(true)
	// Refused, but as a check that failed: the credential may still hold.
	if _, _, err := h.Validate(t.Context(), demoted); !errors.Is(err, evt.ErrSocketAuthorityUnavailable) {
		t.Fatalf("failed household lookup: %v, want the check refused as unavailable", err)
	}
}

// socketKeyFixture is one API key's current configuration; nil once deleted.
// err, when set, is the read's failure.
type socketKeyFixture struct {
	key atomic.Pointer[models.APIKeyMetadata]
	err error
}

func (s *socketKeyFixture) GetMetadataByID(_ context.Context, id int64) (*models.APIKeyMetadata, error) {
	if s.err != nil {
		return nil, s.err
	}
	key := s.key.Load()
	if key == nil || key.ID != id {
		return nil, auth.ErrAPIKeyNotFound
	}
	copied := *key
	return &copied, nil
}

func (s *socketKeyFixture) edit(change func(*models.APIKeyMetadata)) {
	key := *s.key.Load()
	change(&key)
	key.Revision++
	s.key.Store(&key)
}

// monitorKeySocket is an events socket whose account 7 is an enabled
// administrator holding monitor key 3 at revision 40. acting is the
// acting-admin decision's answer.
type monitorKeySocket struct {
	h        *EventsSocketV2
	users    *socketUserFixture
	sessions *socketSessionFixture
	viewer   *socketViewerFixture
	keys     *socketKeyFixture
	acting   *atomic.Bool
	identity evt.SocketIdentity
}

func newMonitorKeySocket(t *testing.T) *monitorKeySocket {
	events, _ := socketTestHandler()
	f := &monitorKeySocket{users: &socketUserFixture{user: models.User{ID: 7, Role: "admin", Enabled: true}}, keys: new(socketKeyFixture), acting: new(atomic.Bool)}
	f.sessions = &socketSessionFixture{valid: true, account: f.users}
	f.viewer = &socketViewerFixture{scope: access.Scope{UserID: 7, ProfileVerified: true, PolicyRevision: 1}}
	f.keys.key.Store(&models.APIKeyMetadata{ID: 3, UserID: 7, Scopes: []string{auth.ScopeAdminMonitorRead}, Revision: 40})
	f.acting.Store(true)
	decide := func(_ context.Context, in apimw.ActingAdminRequest) (bool, error) {
		if in.Claims.TokenType != auth.TokenTypeAPIKey || in.ProfileID != "" {
			t.Errorf("acting-admin decision for a key got %+v, profile %q", in.Claims, in.ProfileID)
		}
		return f.acting.Load(), nil
	}
	f.h = NewEventsSocketV2(events.Events, events.Tickets, f.sessions, f.users, f.viewer, decide, f.keys)
	f.h.checkInterval = 10 * time.Millisecond
	f.identity = evt.SocketIdentity{UserID: 7, Role: "admin", APIKeyID: 3, AccessExpiresAt: time.Now().Add(evt.APIKeySocketMaxLifetime)}
	return f
}

// An admin:monitor:read key opens the events socket as itself: bound to the
// key's revision at mint, rechecked against the key and its account, held
// to the monitoring channels, and refused by the login-only sockets.
func TestEventsSocketV2AdmitsMonitorKey(t *testing.T) {
	f := newMonitorKeySocket(t)
	h, users, keys, acting, identity := f.h, f.users, f.keys, f.acting, f.identity
	mint := func() evt.SocketIdentity {
		t.Helper()
		ticket, err := h.Mint(t.Context(), identity)
		if err != nil {
			t.Fatal(err)
		}
		proof, err := h.Tickets.Consume(t.Context(), ticket)
		if err != nil {
			t.Fatal(err)
		}
		return proof
	}
	proof := mint()
	if proof.APIKeyRevision != 40 || proof.SessionID != "" || proof.MaxLifetime() != evt.APIKeySocketMaxLifetime {
		t.Fatalf("key ticket = %+v", proof)
	}
	_, claims, err := h.Validate(t.Context(), proof)
	if err != nil || claims.Role != "admin" || claims.TokenType != auth.TokenTypeAPIKey || claims.SessionID != "" {
		t.Fatalf("key claims = %+v, %v", claims, err)
	}
	if channels := allowedChannelsForClaims(claims); !slices.Equal(channels, []evt.EventChannel{evt.ChannelCatalog, evt.ChannelSessions, evt.ChannelDownloads, evt.ChannelTVAdmin}) {
		t.Fatalf("monitor key channels = %v", channels)
	}
	login := newSocketAuthorityValidator(f.sessions, users, f.viewer, apimw.NewActingAdminDecider(nil, nil))
	withSession := proof
	withSession.SessionID = "session"
	for _, keyProof := range []evt.SocketIdentity{proof, withSession} {
		if _, _, err := login(t.Context(), keyProof); !errors.Is(err, evt.ErrSocketTicket) {
			t.Fatalf("login-only socket validator accepted a key: %v", err)
		}
	}

	accessChanged := func(name string) {
		t.Helper()
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketAccessChanged) {
			t.Fatalf("%s: error = %v, want an access change", name, err)
		}
	}
	credentialEnded := func(name string) {
		t.Helper()
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketCredentialInvalid) {
			t.Fatalf("%s: error = %v, want an ended credential", name, err)
		}
	}
	// A failed read says nothing about the credential: it must not be
	// reported as revoked.
	uncheckable := func(name string) {
		t.Helper()
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, evt.ErrSocketAuthorityUnavailable) || errors.Is(err, evt.ErrSocketTicket) {
			t.Fatalf("%s: error = %v, want an unavailable check", name, err)
		}
	}
	users.user.Enabled = false
	credentialEnded("disabled account")
	users.user.Enabled = true
	users.err = auth.ErrNotFound
	credentialEnded("deleted account")
	users.err = context.DeadlineExceeded
	uncheckable("account read timed out")
	users.err = nil
	keys.err = errors.New("connection refused")
	uncheckable("key read failed")
	keys.err = nil
	users.user.Role = "user"
	accessChanged("demoted account")
	users.user.Role = "admin"
	acting.Store(false)
	accessChanged("acting-admin decision refused")
	acting.Store(true)
	keys.edit(func(k *models.APIKeyMetadata) { k.Label = "renamed" })
	accessChanged("edited key")
	proof = mint()
	keys.edit(func(k *models.APIKeyMetadata) { k.Scopes = []string{auth.ScopeAdminSessionsControl} })
	accessChanged("monitor scope removed")
	if _, err := h.Mint(t.Context(), identity); err == nil {
		t.Fatal("key without the monitor scope minted")
	}
}

// A user key opens the events socket as the profile it acts as: with the user
// role even on an admin account, held to the channels of its event scopes, and
// rechecked against the key, its binding and the profile's viewer scope.
func TestEventsSocketV2AdmitsUserKey(t *testing.T) {
	f := newMonitorKeySocket(t)
	h, keys := f.h, f.keys
	f.viewer.scope = access.Scope{UserID: 7, ProfileID: "kid", ProfileVerified: true, PolicyRevision: 1}
	keys.key.Store(&models.APIKeyMetadata{ID: 3, UserID: 7, ProfileID: "kid", Scopes: []string{auth.ScopeWatchRead}, Revision: 40})
	identity := evt.SocketIdentity{UserID: 7, Role: "user", APIKeyID: 3, ProfileID: "kid", AccessExpiresAt: time.Now().Add(evt.APIKeySocketMaxLifetime)}
	mint := func() evt.SocketIdentity {
		t.Helper()
		ticket, err := h.Mint(t.Context(), identity)
		if err != nil {
			t.Fatal(err)
		}
		proof, err := h.Tickets.Consume(t.Context(), ticket)
		if err != nil {
			t.Fatal(err)
		}
		return proof
	}
	proof := mint()
	if proof.AccessFingerprint == "" || proof.APIKeyRevision != 40 || proof.ProfileID != "kid" {
		t.Fatalf("user key ticket = %+v", proof)
	}
	_, claims, err := h.Validate(t.Context(), proof)
	if err != nil || claims.Role != "user" || claims.TokenType != auth.TokenTypeAPIKey || claims.APIKeyProfileID != "kid" {
		t.Fatalf("user key claims = %+v, %v", claims, err)
	}
	if channels := allowedChannelsForClaims(claims); !slices.Equal(channels, []evt.EventChannel{evt.ChannelUserState}) {
		t.Fatalf("watch:read key channels = %v", channels)
	}
	both := *claims
	both.APIKeyScopes = []string{auth.ScopeCatalogRead, auth.ScopeWatchRead, auth.ScopeNotifications, auth.ScopeRequests}
	if channels := allowedChannelsForClaims(&both); !slices.Equal(channels, []evt.EventChannel{evt.ChannelCatalog, evt.ChannelUserState, evt.ChannelNotifications}) {
		t.Fatalf("user key channels = %v", channels)
	}
	accessChanged := func(name string, proof evt.SocketIdentity) {
		t.Helper()
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketAccessChanged) {
			t.Fatalf("%s: error = %v, want an access change", name, err)
		}
	}
	other := proof
	other.ProfileID = "parent"
	accessChanged("another profile than the key's", other)
	f.viewer.scope.PolicyRevision = 2
	accessChanged("changed viewer scope", proof)
	f.viewer.scope.PolicyRevision = 1
	keys.edit(func(k *models.APIKeyMetadata) { k.Scopes = []string{auth.ScopeRequests} })
	accessChanged("event scope removed", proof)
	if _, err := h.Mint(t.Context(), identity); err == nil {
		t.Fatal("key without an event scope minted")
	}
	keys.key.Store(nil)
	if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketCredentialInvalid) {
		t.Fatalf("revoked key: %v", err)
	}
}

// The sessions channel is a cue to re-read GET /api/v2/admin/sessions: its
// subscribe snapshot and sessions.replaced frames carry null, never rows.
func TestEventsSocketV2SessionsFramesCarryNoRows(t *testing.T) {
	f := newMonitorKeySocket(t)
	server := httptest.NewServer(f.h)
	defer server.Close()
	ticket, err := f.h.Mint(t.Context(), f.identity)
	if err != nil {
		t.Fatal(err)
	}
	dialer := websocket.Dialer{Subprotocols: []string{EventsSocketProtocol, eventsTicketProtocolPrefix + ticket}}
	conn, resp, err := dialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http")+"?channels=sessions", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	defer func() { _ = resp.Body.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	read := func(want string) map[string]json.RawMessage {
		t.Helper()
		for {
			var frame map[string]json.RawMessage
			if err := conn.ReadJSON(&frame); err != nil {
				t.Fatalf("waiting for %s: %v", want, err)
			}
			if string(frame["type"]) == `"`+want+`"` {
				return frame
			}
		}
	}
	if snapshot := read("snapshot"); string(snapshot["data"]) != "null" {
		t.Fatalf("sessions snapshot data = %s, want null", snapshot["data"])
	}
	if err := f.h.Events.hub.PublishJSON(t.Context(), evt.ChannelSessions, "sessions.replaced", nil, evt.PublishOptions{AdminOnly: true}); err != nil {
		t.Fatal(err)
	}
	event := read("event")
	if string(event["event"]) != `"sessions.replaced"` || string(event["data"]) != "null" {
		t.Fatalf("sessions.replaced frame = %s %s, want null data", event["event"], event["data"])
	}
}

// resolvedSocketViewerFixture mimics policy.ViewerResolver by populating
// input.EffectivePolicyOut when populate is true, guarded by mu for live
// background rechecks.
type resolvedSocketViewerFixture struct {
	mu       sync.Mutex
	scope    access.Scope
	resolved access.ResolvedUserPolicy
	populate bool
	err      error
}

func (f *resolvedSocketViewerFixture) Resolve(_ context.Context, input access.ResolveInput) (access.Scope, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return access.Scope{}, f.err
	}
	if f.populate && input.EffectivePolicyOut != nil {
		*input.EffectivePolicyOut = f.resolved
	}
	return f.scope, nil
}

type socketPolicyUserStore struct {
	userstore.UserStore
	profile *userstore.Profile
}

func (s socketPolicyUserStore) GetProfile(_ context.Context, id string) (*userstore.Profile, error) {
	if s.profile == nil || s.profile.ID != id {
		return nil, nil
	}
	return s.profile, nil
}

func (s socketPolicyUserStore) ListSettingValuesForResolution(context.Context, userstore.SettingResolutionQuery) ([]userstore.SettingValue, error) {
	return nil, nil
}

type socketPolicyStoreProvider struct{ store userstore.UserStore }

func (p socketPolicyStoreProvider) ForUser(context.Context, int) (userstore.UserStore, error) {
	return p.store, nil
}

func (socketPolicyStoreProvider) Close() error { return nil }

// When ViewerResolver populates EffectivePolicyOut with the resolved account,
// socket validation skips the separate users.GetByID lookup while keeping the
// exact same error classification for disabled, deleted, unresolved, wrong-user
// and transiently failing accounts, and keeping preference fingerprint checks
// intact.
func TestEventsSocketV2ReusesResolvedAccountFromViewerResolver(t *testing.T) {
	t.Run("login session validator", func(t *testing.T) {
		events, _ := socketTestHandler()
		users := &socketUserFixture{user: models.User{ID: 7, Role: "user", Enabled: true}}
		sessions := &socketSessionFixture{valid: true, account: users}
		viewer := &resolvedSocketViewerFixture{
			scope:    access.Scope{UserID: 7, ProfileID: "profile", ProfileVerified: true, PolicyRevision: 1},
			resolved: access.ResolvedUserPolicy{UserID: 7, Resolved: true, Enabled: true},
			populate: true,
		}
		h := NewEventsSocketV2(events.Events, events.Tickets, sessions, users, viewer, apimw.NewActingAdminDecider(func(context.Context, int, string) (bool, bool, error) { return false, true, nil }, nil), nil)
		identity := evt.SocketIdentity{UserID: 7, SessionID: "session", Role: "user", ProfileID: "profile", AccessExpiresAt: time.Now().Add(time.Minute)}

		ticket, err := h.Mint(t.Context(), identity)
		if err != nil {
			t.Fatalf("Mint() error = %v", err)
		}
		proof, err := h.Tickets.Consume(t.Context(), ticket)
		if err != nil {
			t.Fatalf("Consume() error = %v", err)
		}
		if _, _, err := h.Validate(t.Context(), proof); err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
		if got := users.calls.Load(); got != 0 {
			t.Fatalf("users.GetByID called %d times when ViewerResolver populated EffectivePolicyOut, want 0", got)
		}

		// Disabled account classifies as errSocketCredentialInvalid without a separate GetByID lookup.
		viewer.resolved = access.ResolvedUserPolicy{UserID: 7, Resolved: true, Enabled: false}
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketCredentialInvalid) || errors.Is(err, errSocketAccessChanged) {
			t.Fatalf("disabled account: error = %v, want errSocketCredentialInvalid", err)
		}
		if got := users.calls.Load(); got != 0 {
			t.Fatalf("disabled account called users.GetByID %d times, want 0", got)
		}

		// Disabled account still wins over a simultaneous role change or unverified profile flag.
		users.user.Role = "admin"
		viewer.scope.ProfileVerified = false
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketCredentialInvalid) || errors.Is(err, errSocketAccessChanged) {
			t.Fatalf("disabled + role/profile change: error = %v, want errSocketCredentialInvalid", err)
		}
		users.user.Role = "user"
		viewer.scope.ProfileVerified = true

		// Empty or mismatched UserID on a Resolved policy fails closed as errSocketCredentialInvalid.
		for name, badUserID := range map[string]int{"empty user ID": 0, "wrong user ID": 99} {
			viewer.resolved = access.ResolvedUserPolicy{UserID: badUserID, Resolved: true, Enabled: true}
			if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketCredentialInvalid) || errors.Is(err, errSocketAccessChanged) {
				t.Fatalf("%s: error = %v, want errSocketCredentialInvalid", name, err)
			}
		}
		if got := users.calls.Load(); got != 0 {
			t.Fatalf("empty/wrong resolved UserID called users.GetByID %d times, want 0", got)
		}

		// Deleted account returned from resolver classifies as errSocketCredentialInvalid.
		viewer.resolved = access.ResolvedUserPolicy{UserID: 7, Resolved: true, Enabled: true}
		viewer.err = auth.ErrNotFound
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketCredentialInvalid) || errors.Is(err, errSocketAccessChanged) {
			t.Fatalf("deleted account from resolver: error = %v, want errSocketCredentialInvalid", err)
		}

		// Transient resolver/DB errors classify as authority unavailable, never credential invalid.
		viewer.err = context.DeadlineExceeded
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, evt.ErrSocketAuthorityUnavailable) || errors.Is(err, evt.ErrSocketTicket) {
			t.Fatalf("transient resolver error: error = %v, want ErrSocketAuthorityUnavailable", err)
		}
		viewer.err = nil
		if got := users.calls.Load(); got != 0 {
			t.Fatalf("resolver error paths called users.GetByID %d times, want 0", got)
		}

		// Preference fingerprint checks still fire and still respect degraded preferences.
		viewer.scope.DisabledLibraryIDs = []int{4}
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketAccessChanged) {
			t.Fatalf("changed preference: error = %v, want errSocketAccessChanged", err)
		}
		viewer.scope.PreferencesDegraded = true
		if _, _, err := h.Validate(t.Context(), proof); err != nil {
			t.Fatalf("degraded preferences on recheck: error = %v, want nil", err)
		}
		if _, err := h.Mint(t.Context(), identity); !errors.Is(err, evt.ErrSocketAuthorityUnavailable) {
			t.Fatalf("degraded preferences on mint: error = %v, want ErrSocketAuthorityUnavailable", err)
		}
		// Disabled account still ends the credential even when preferences degraded.
		viewer.resolved.Enabled = false
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketCredentialInvalid) {
			t.Fatalf("disabled + degraded preferences: error = %v, want errSocketCredentialInvalid", err)
		}
		viewer.resolved.Enabled = true
		viewer.scope.DisabledLibraryIDs = nil
		viewer.scope.PreferencesDegraded = false
		if got := users.calls.Load(); got != 0 {
			t.Fatalf("preference checks called users.GetByID %d times, want 0", got)
		}

		// Unresolved policy (Resolved: false, e.g. a resolver that does not populate EffectivePolicyOut)
		// falls back to socketAccount with identical classification.
		viewer.resolved = access.ResolvedUserPolicy{Resolved: false}
		users.err = auth.ErrNotFound
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketCredentialInvalid) || errors.Is(err, errSocketAccessChanged) {
			t.Fatalf("unresolved fallback deleted account: error = %v, want errSocketCredentialInvalid", err)
		}
		users.err = nil
		users.user.Enabled = false
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketCredentialInvalid) || errors.Is(err, errSocketAccessChanged) {
			t.Fatalf("unresolved fallback disabled account: error = %v, want errSocketCredentialInvalid", err)
		}
		users.user.Enabled = true
		users.err = context.DeadlineExceeded
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, evt.ErrSocketAuthorityUnavailable) || errors.Is(err, evt.ErrSocketTicket) {
			t.Fatalf("unresolved fallback transient DB error: error = %v, want ErrSocketAuthorityUnavailable", err)
		}
		users.err = nil
		if _, _, err := h.Validate(t.Context(), proof); err != nil {
			t.Fatalf("unresolved fallback enabled account: error = %v, want nil", err)
		}
		if users.calls.Load() != 4 {
			t.Fatalf("unresolved fallback GetByID calls = %d, want 4", users.calls.Load())
		}
	})

	t.Run("real policy.ViewerResolver", func(t *testing.T) {
		engine, err := policy.NewEngine(t.Context(), policy.WithEvalTimeout(time.Minute))
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		pdp := policy.NewPDP(engine)
		resolverUsers := &socketUserFixture{user: models.User{ID: 7, Role: "user", Enabled: true}}
		socketUsers := &socketUserFixture{user: models.User{ID: 7, Role: "user", Enabled: true}}
		profile := &userstore.Profile{ID: "profile", PINHash: "hash", PINRevision: 2}
		tokens := access.NewProfileTokenService("socket-policy-test-secret", 0)
		token, _, err := tokens.Mint(access.ProfileTokenClaims{UserID: 7, SessionID: "session", ProfileID: "profile", PINRevision: 2})
		if err != nil {
			t.Fatalf("Mint profile token: %v", err)
		}
		resolver := policy.NewViewerResolver(resolverUsers, socketPolicyStoreProvider{store: socketPolicyUserStore{profile: profile}}, tokens, pdp)
		events, _ := socketTestHandler()
		sessions := &socketSessionFixture{valid: true, account: resolverUsers}
		h := NewEventsSocketV2(events.Events, events.Tickets, sessions, socketUsers, resolver, apimw.NewActingAdminDecider(func(context.Context, int, string) (bool, bool, error) { return false, true, nil }, nil), nil)
		identity := evt.SocketIdentity{UserID: 7, SessionID: "session", Role: "user", ProfileID: "profile", ProfileToken: token, AccessExpiresAt: time.Now().Add(time.Minute)}

		ticket, err := h.Mint(t.Context(), identity)
		if err != nil {
			t.Fatalf("Mint() error = %v", err)
		}
		proof, err := h.Tickets.Consume(t.Context(), ticket)
		if err != nil {
			t.Fatalf("Consume() error = %v", err)
		}
		if _, _, err := h.Validate(t.Context(), proof); err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
		if got := socketUsers.calls.Load(); got != 0 {
			t.Fatalf("socket users.GetByID called %d times with real ViewerResolver, want 0", got)
		}

		// Disabling the account in the resolver's repo ends the credential without calling socketUsers.
		resolverUsers.user.Enabled = false
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketCredentialInvalid) || errors.Is(err, errSocketAccessChanged) {
			t.Fatalf("disabled account via real ViewerResolver: error = %v, want errSocketCredentialInvalid", err)
		}
		if got := socketUsers.calls.Load(); got != 0 {
			t.Fatalf("disabled account called socket users.GetByID %d times, want 0", got)
		}

		// Deleted account in the resolver's repo wraps auth.ErrNotFound -> errSocketCredentialInvalid.
		resolverUsers.user.Enabled = true
		resolverUsers.err = auth.ErrNotFound
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketCredentialInvalid) || errors.Is(err, errSocketAccessChanged) {
			t.Fatalf("deleted account via real ViewerResolver: error = %v, want errSocketCredentialInvalid", err)
		}

		// Transient DB error in the resolver's repo -> ErrSocketAuthorityUnavailable.
		resolverUsers.err = errors.New("connection reset")
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, evt.ErrSocketAuthorityUnavailable) || errors.Is(err, evt.ErrSocketTicket) {
			t.Fatalf("transient error via real ViewerResolver: error = %v, want ErrSocketAuthorityUnavailable", err)
		}
		resolverUsers.err = nil
		if got := socketUsers.calls.Load(); got != 0 {
			t.Fatalf("real ViewerResolver error paths called socket users.GetByID %d times, want 0", got)
		}

		// When PIN verification fails before ViewerResolver writes EffectivePolicyOut,
		// a disabled account still closes as errSocketCredentialInvalid (not access changed).
		profile.PINRevision = 3
		resolverUsers.user.Enabled = false
		socketUsers.user.Enabled = false
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketCredentialInvalid) || errors.Is(err, errSocketAccessChanged) {
			t.Fatalf("disabled account with stale PIN: error = %v, want errSocketCredentialInvalid", err)
		}
		resolverUsers.user.Enabled = true
		socketUsers.user.Enabled = true
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketAccessChanged) {
			t.Fatalf("enabled account with stale PIN: error = %v, want errSocketAccessChanged", err)
		}
	})

	t.Run("user API key validator", func(t *testing.T) {
		events, _ := socketTestHandler()
		users := &socketUserFixture{user: models.User{ID: 7, Role: "user", Enabled: true}}
		sessions := &socketSessionFixture{valid: true, account: users}
		viewer := &resolvedSocketViewerFixture{
			scope:    access.Scope{UserID: 7, ProfileID: "kid", ProfileVerified: true, PolicyRevision: 1},
			resolved: access.ResolvedUserPolicy{UserID: 7, Resolved: true, Enabled: true},
			populate: true,
		}
		keys := new(socketKeyFixture)
		keys.key.Store(&models.APIKeyMetadata{ID: 3, UserID: 7, ProfileID: "kid", Scopes: []string{auth.ScopeWatchRead}, Revision: 40})
		h := NewEventsSocketV2(events.Events, events.Tickets, sessions, users, viewer, apimw.NewActingAdminDecider(nil, nil), keys)
		identity := evt.SocketIdentity{UserID: 7, Role: "user", APIKeyID: 3, ProfileID: "kid", AccessExpiresAt: time.Now().Add(evt.APIKeySocketMaxLifetime)}

		ticket, err := h.Mint(t.Context(), identity)
		if err != nil {
			t.Fatalf("Mint() error = %v", err)
		}
		proof, err := h.Tickets.Consume(t.Context(), ticket)
		if err != nil {
			t.Fatalf("Consume() error = %v", err)
		}
		if _, _, err := h.Validate(t.Context(), proof); err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
		if got := users.calls.Load(); got != 0 {
			t.Fatalf("user API key called users.GetByID %d times, want 0", got)
		}

		viewer.resolved.Enabled = false
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketCredentialInvalid) || errors.Is(err, errSocketAccessChanged) {
			t.Fatalf("user API key disabled account: error = %v, want errSocketCredentialInvalid", err)
		}
		viewer.resolved.Enabled = true
		viewer.err = auth.ErrNotFound
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, errSocketCredentialInvalid) {
			t.Fatalf("user API key deleted account: error = %v, want errSocketCredentialInvalid", err)
		}
		viewer.err = context.DeadlineExceeded
		if _, _, err := h.Validate(t.Context(), proof); !errors.Is(err, evt.ErrSocketAuthorityUnavailable) || errors.Is(err, evt.ErrSocketTicket) {
			t.Fatalf("user API key transient error: error = %v, want ErrSocketAuthorityUnavailable", err)
		}
		if got := users.calls.Load(); got != 0 {
			t.Fatalf("user API key checks called users.GetByID %d times, want 0", got)
		}
	})
}

// Live WebSocket connect and periodic recheck using NewEventsSocketV2 must not
// call users.GetByID when ViewerResolver populates EffectivePolicyOut, and must
// still close with the exact close code when the account is disabled, the
// resolver fails transiently, or preferences change.
func TestEventsSocketV2LiveRecheckSkipsRedundantAccountLookup(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate     func(*resolvedSocketViewerFixture)
		wantCode   int
		wantReason string
		wantFrame  bool
	}{
		"disabled account": {
			mutate: func(v *resolvedSocketViewerFixture) {
				v.mu.Lock()
				v.resolved.Enabled = false
				v.mu.Unlock()
			},
			wantCode:   SocketCloseCredentialInvalid,
			wantReason: "credential_invalid",
		},
		"transient resolver error": {
			mutate: func(v *resolvedSocketViewerFixture) {
				v.mu.Lock()
				v.err = context.DeadlineExceeded
				v.mu.Unlock()
			},
			wantCode:   SocketCloseAuthorityUnavailable,
			wantReason: "authority_unavailable",
		},
		"preference changed": {
			mutate: func(v *resolvedSocketViewerFixture) {
				v.mu.Lock()
				v.scope.DisabledLibraryIDs = []int{9}
				v.mu.Unlock()
			},
			wantCode:   SocketCloseAccessChanged,
			wantReason: "access_changed",
			wantFrame:  true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			events, _ := socketTestHandler()
			users := &socketUserFixture{user: models.User{ID: 7, Role: "user", Enabled: true}}
			sessions := &socketSessionFixture{valid: true, account: users}
			viewer := &resolvedSocketViewerFixture{
				scope:    access.Scope{UserID: 7, ProfileID: "profile", ProfileVerified: true, PolicyRevision: 1},
				resolved: access.ResolvedUserPolicy{UserID: 7, Resolved: true, Enabled: true},
				populate: true,
			}
			h := NewEventsSocketV2(events.Events, events.Tickets, sessions, users, viewer, apimw.NewActingAdminDecider(func(context.Context, int, string) (bool, bool, error) { return false, true, nil }, nil), nil)
			h.checkInterval = 10 * time.Millisecond
			server := httptest.NewServer(h)
			defer server.Close()

			ticket, err := h.Mint(t.Context(), evt.SocketIdentity{UserID: 7, SessionID: "session", Role: "user", ProfileID: "profile", AccessExpiresAt: time.Now().Add(time.Minute)})
			if err != nil {
				t.Fatalf("Mint() error = %v", err)
			}
			dialer := websocket.Dialer{Subprotocols: []string{EventsSocketProtocol, eventsTicketProtocolPrefix + ticket}}
			conn, resp, err := dialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http")+"?channels=user_state", nil)
			if err != nil {
				t.Fatalf("DialContext() error = %v", err)
			}
			defer func() { _ = conn.Close() }()
			defer func() { _ = resp.Body.Close() }()
			if _, _, err := conn.ReadMessage(); err != nil {
				t.Fatalf("hello read error = %v", err)
			}

			tc.mutate(viewer)
			frames, err := readUntilClosed(t, conn)
			var closeErr *websocket.CloseError
			if !errors.As(err, &closeErr) || closeErr.Code != tc.wantCode || closeErr.Text != tc.wantReason {
				t.Fatalf("close = %v, want %d %q", err, tc.wantCode, tc.wantReason)
			}
			if got := slices.Contains(frames, `{"type":"access_changed"}`); got != tc.wantFrame {
				t.Fatalf("frames %q: access_changed = %v, want %v", frames, got, tc.wantFrame)
			}
			if got := users.calls.Load(); got != 0 {
				t.Fatalf("users.GetByID called %d times across connect and rechecks, want 0", got)
			}
		})
	}
}
