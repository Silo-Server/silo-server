package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/golang-jwt/jwt/v5"
)

type fakeEventsSocket struct {
	calls    int
	identity evt.SocketIdentity
}

func (f *fakeEventsSocket) Mint(_ context.Context, identity evt.SocketIdentity) (string, error) {
	f.calls++
	f.identity = identity
	return strings.Repeat("a", 43), nil
}
func (*fakeEventsSocket) ServeHTTP(w http.ResponseWriter, _ *http.Request) { panic("unused") }
func TestEventsSocketTicketDelegatesLoginOrMonitorKey(t *testing.T) {
	deps := pilotDeps(nil, nil)
	fake := new(fakeEventsSocket)
	deps.EventsSocket = fake
	claims := &auth.Claims{UserID: 1, Role: "user", SessionID: "s1", TokenType: auth.TokenTypeAccess, RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute))}}
	deps.Auth = apimw.NewAuthMiddleware(fakeTokens{map[string]*auth.Claims{memberToken: claims}}, fakeSessions{map[string]string{"s1": "user"}}, nil, nil)
	h := NewHandler(deps)
	path := Prefix + "/events/ws-ticket"
	rec := do(t, h, http.MethodPost, path, "", profileOwner())
	if rec.Code != 200 || fake.calls != 1 || fake.identity.UserID != 1 || fake.identity.SessionID != "s1" || fake.identity.ProfileID != "p-owner" || !strings.Contains(rec.Body.String(), `"protocol":"silo.events.v2"`) {
		t.Fatalf("delegation: %d %s %+v", rec.Code, rec.Body.String(), fake)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("credential response cacheable")
	}
	rec = do(t, h, http.MethodPost, path, "", bearer(memberToken))
	if rec.Code != 200 || fake.identity.ProfileID != "" {
		t.Fatal("account-only delegation refused", rec.Code)
	}
	claims.ExpiresAt = nil
	before := fake.calls
	rec = do(t, h, http.MethodPost, path, "", profileOwner())
	if rec.Code != 403 || fake.calls != before {
		t.Fatal("unbounded credential delegated")
	}

	// An admin:monitor:read key delegates itself, with no session or
	// profile, for the key socket lifetime. Other keys cannot mint.
	keys := fakeAPIKeys{keys: map[string]*models.APIKey{
		"sa_monitor":  {ID: 5, UserID: 2, Scopes: []string{auth.ScopeAdminMonitorRead}},
		"sa_unscoped": {ID: 6, UserID: 2},
		"sa_summary":  {ID: 7, UserID: 2, Scopes: []string{auth.ScopeAdminSessionsSummaryRead}},
		"sa_member":   {ID: 8, UserID: 1, Scopes: []string{auth.ScopeAdminMonitorRead}},
		"sa_watch":    {ID: 9, UserID: 1, Scopes: []string{auth.ScopeWatchRead}, ProfileID: "p-owner"},
		"sa_requests": {ID: 10, UserID: 1, Scopes: []string{auth.ScopeRequests}},
		"sa_mixed":    {ID: 11, UserID: 2, Scopes: []string{auth.ScopeAdminMonitorRead, auth.ScopeWatchRead}},
	}}
	deps.EventsCapability = handlers.NewEventsHandler(evt.NewHub("key-capability", nil), nil, nil, nil, nil, nil)
	deps.Auth = apimw.NewAuthMiddleware(fakeTokens{}, fakeSessions{}, keys, fakeUsers{users: map[int]*models.User{1: {ID: 1, Role: "user", Enabled: true}, 2: {ID: 2, Role: "admin", Enabled: true}}})
	h = NewHandler(deps)
	rec = do(t, h, http.MethodPost, path, "", bearer("sa_monitor"))
	if rec.Code != 200 || fake.identity.APIKeyID != 5 || fake.identity.UserID != 2 || fake.identity.SessionID != "" || fake.identity.ProfileID != "" || !strings.Contains(rec.Body.String(), `"max_connection_seconds":14400`) {
		t.Fatalf("key delegation: %d %s %+v", rec.Code, rec.Body.String(), fake.identity)
	}
	before = fake.calls
	for _, refused := range []map[string]string{bearer("sa_unscoped"), bearer("sa_summary")} {
		requireProblem(t, do(t, h, http.MethodPost, path, "", refused), TypePermissionDenied)
	}
	rec = do(t, h, http.MethodPost, path, "", with(bearer("sa_member"), "X-Profile-Id", "p-owner"))
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), "without a profile") {
		t.Fatalf("key with a profile: %d %s", rec.Code, rec.Body.String())
	}
	if fake.calls != before {
		t.Fatal("refused key minted")
	}
	allowed := func(headers map[string]string) bool {
		t.Helper()
		var body struct {
			Allowed *bool `json:"allowed"`
		}
		rec := do(t, h, http.MethodGet, Prefix+"/events/capabilities", "", headers)
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != 200 || body.Allowed == nil {
			t.Fatalf("capability: %d %s", rec.Code, rec.Body.String())
		}
		return *body.Allowed
	}
	if !allowed(bearer("sa_monitor")) || allowed(with(bearer("sa_monitor"), "X-Profile-Id", "p-owner")) || allowed(bearer("sa_member")) || allowed(bearer("sa_unscoped")) {
		t.Fatal("capability allowed does not follow the key")
	}

	// A user key holding an event scope delegates itself as the profile it
	// acts as, with the user role; one without such a scope cannot.
	rec = do(t, h, http.MethodPost, path, "", bearer("sa_watch"))
	if rec.Code != 200 || fake.identity.APIKeyID != 9 || fake.identity.UserID != 1 || fake.identity.SessionID != "" || fake.identity.ProfileID != "p-owner" || fake.identity.Role != "user" {
		t.Fatalf("user key delegation: %d %s %+v", rec.Code, rec.Body.String(), fake.identity)
	}
	before = fake.calls
	requireProblem(t, do(t, h, http.MethodPost, path, "", bearer("sa_requests")), TypePermissionDenied)
	if fake.calls != before || !allowed(bearer("sa_watch")) {
		t.Fatal("events socket does not follow the user key's scopes")
	}
	// A key holding both kinds of scope monitors with no profile and acts
	// as a user key when it names one.
	mixed := with(bearer("sa_mixed"), "X-Profile-Id", "p-owner")
	rec = do(t, h, http.MethodPost, path, "", mixed)
	if rec.Code != 200 || fake.identity.Role != "user" || fake.identity.ProfileID != "p-owner" || !allowed(mixed) {
		t.Fatalf("mixed key with a profile: %d %s %+v", rec.Code, rec.Body.String(), fake.identity)
	}
	if rec = do(t, h, http.MethodPost, path, "", bearer("sa_mixed")); rec.Code != 200 || fake.identity.Role != "admin" || fake.identity.ProfileID != "" {
		t.Fatalf("mixed key without a profile: %d %+v", rec.Code, fake.identity)
	}
}

func eventsSocketFixtureCases() []fixtureCase {
	return []fixtureCase{{name: "events_socket_ticket", operationID: "createEventsSocketTicket", method: "POST", path: Prefix + "/events/ws-ticket", headers: bearer("tok-events"), status: 200, schema: "#/components/schemas/EventsSocketTicket", assertHeaders: []string{"Content-Type", "Cache-Control"}, scenario: "An account delegates its expiring login session to an opaque single-use realtime handshake credential."}}
}
