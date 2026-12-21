package historyimport

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/userdb"
)

// plexAdminSessionFixture is the personal queue fixture with an enabled
// Plex source an admin set up and no admin token, which names its server.
func plexAdminSessionFixture(t *testing.T) (*Service, *Source) {
	t.Helper()
	repo := personalQueueRepository(t)
	// The fixture's table has no ID default, so the row names its own.
	if _, err := repo.pool.Exec(t.Context(), `INSERT INTO history_import_sources(id,name,source_type,base_url,system_id,enabled)
		VALUES(41,'Family Plex','plex','https://plex.example.test:32400','machine-1',true)`); err != nil {
		t.Fatal(err)
	}
	source, err := repo.GetSourceByID(t.Context(), 41)
	if err != nil {
		t.Fatal(err)
	}
	return &Service{repo: repo, personalPolicy: NewPersonalPolicyReader(policySettings{SettingPersonalImports: PersonalImportsAdminSources})}, source
}

// plexSignIn stores a completed plex.tv sign-in for an account.
func plexSignIn(t *testing.T, svc *Service, userID int, expiresAt time.Time, servers ...PlexServer) *PlexSession {
	t.Helper()
	session, err := svc.repo.CreatePlexSession(t.Context(), PlexSession{
		ID: uuid.NewString(), UserID: userID, PinID: "1", PinCode: "ABCD", AuthToken: "account-token", Servers: servers, ExpiresAt: expiresAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	return session
}

var familyServer = PlexServer{Name: "Family Plex", ClientIdentifier: "machine-1", AccessToken: "server-token"}

// A native app holds a plex.tv sign-in session, not a token: with it, a
// tokenless admin source starts a run that reads that server with the
// session's token for it, even when only admin sources are allowed, and the
// session is spent.
func TestPlexAdminSourceRunFromSignInSessionDB(t *testing.T) {
	svc, source := plexAdminSessionFixture(t)
	stores := childProfileStores(t)
	svc.stores = stores
	ctx := t.Context()
	session := plexSignIn(t, svc, 1, time.Now().Add(10*time.Minute), familyServer)

	run, err := svc.CreateRun(ctx, 1, CreateRunInput{ProfileID: "p", Source: SourceTypePlex, SourceID: source.ID, PlexSessionID: session.ID})
	if err != nil {
		t.Fatalf("admin source with a sign-in session: %v", err)
	}
	if run.ConnectionMode != ConnectionModePredefined {
		t.Fatalf("connection mode = %q, want predefined", run.ConnectionMode)
	}
	claimed, claim, err := svc.repo.claimQueuedRun(ctx)
	if err != nil || claimed == nil {
		t.Fatalf("claiming the run: %v", err)
	}
	credential, err := svc.repo.readPersonalRunCredentials(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	if credential.BaseURL != source.BaseURL || credential.ServerToken != "server-token" || credential.AccountToken != "account-token" {
		t.Fatalf("credential = base %q server token %q account token %q; want the source's address and the session's tokens",
			credential.BaseURL, credential.ServerToken, credential.AccountToken)
	}
	if _, err := svc.repo.GetPlexSession(ctx, 1, session.ID); !errors.Is(err, ErrPlexSessionUsed) {
		t.Fatalf("session after the run: err = %v, want it spent", err)
	}
	// The import has started, so "Bring your watch history" is answered.
	tasks, err := stores.store.(*userdb.SQLiteUserStore).ListOnboardingTasks(ctx, "p")
	if err != nil || len(tasks) != 1 || tasks[0].TaskID != TaskWatchHistory || tasks[0].State != "answered" {
		t.Fatalf("onboarding tasks = %+v, err = %v; want watch_history answered", tasks, err)
	}
}

// Only the account that signed in may use the session; an expired or spent
// one is refused as on the person's own server; and a source whose server
// the account can't reach is refused before a run is queued.
func TestPlexAdminSourceSessionRefusalsDB(t *testing.T) {
	svc, source := plexAdminSessionFixture(t)
	ctx := t.Context()
	input := func(sessionID string, profileID string) CreateRunInput {
		return CreateRunInput{ProfileID: profileID, Source: SourceTypePlex, SourceID: source.ID, PlexSessionID: sessionID}
	}

	others := plexSignIn(t, svc, 1, time.Now().Add(10*time.Minute), familyServer)
	if _, err := svc.CreateRun(ctx, 2, input(others.ID, "other")); !errors.Is(err, ErrPlexSessionNotFound) {
		t.Errorf("another account's session: err = %v, want ErrPlexSessionNotFound", err)
	}
	expired := plexSignIn(t, svc, 1, time.Now().Add(-time.Minute), familyServer)
	if _, err := svc.CreateRun(ctx, 1, input(expired.ID, "p")); !errors.Is(err, ErrPlexSessionExpired) {
		t.Errorf("expired session: err = %v, want ErrPlexSessionExpired", err)
	}
	elsewhere := plexSignIn(t, svc, 1, time.Now().Add(10*time.Minute), PlexServer{Name: "Other", ClientIdentifier: "machine-2", AccessToken: "t"})
	if _, err := svc.CreateRun(ctx, 1, input(elsewhere.ID, "p")); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("session without the source's server: err = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.CreateRun(ctx, 1, input(others.ID, "p")); err != nil {
		t.Fatalf("the account's own session: %v", err)
	}
	if _, err := svc.CreateRun(ctx, 1, input(others.ID, "p")); !errors.Is(err, ErrPlexSessionUsed) {
		t.Errorf("spent session: err = %v, want ErrPlexSessionUsed", err)
	}
}

// plexTVStub answers the plex.tv calls of a PIN sign-in: the PIN, its
// completion and the account's servers, here only the admin's Family Plex.
type plexTVStub struct{}

func (plexTVStub) RoundTrip(req *http.Request) (*http.Response, error) {
	var body string
	switch {
	case req.Method == http.MethodPost && req.URL.Path == "/api/v2/pins":
		body = `{"id":7,"code":"ABCD"}`
	case req.Method == http.MethodGet && req.URL.Path == "/api/v2/pins/7":
		body = `{"authToken":"account-token"}`
	case req.Method == http.MethodGet && req.URL.Path == "/api/v2/resources":
		body = `[{"name":"Family Plex","provides":"server","clientIdentifier":"machine-1","accessToken":"server-token",
			"connections":[{"uri":"https://plex.example.test:32400","local":false}]}]`
	default:
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: req}, nil
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)),
		Header: http.Header{"Content-Type": []string{"application/json"}}, Request: req}, nil
}

// Under admin_sources a person can still sign in to plex.tv, because the
// admin's Plex source needs their own token: the real PIN steps run, and
// their session starts a run from that source. A run that uses the same
// sign-in for the person's own server is still refused.
func TestPlexAdminSourceRunFromRealPinUnderAdminSourcesDB(t *testing.T) {
	svc, source := plexAdminSessionFixture(t)
	svc.plex = NewPlexClient()
	svc.plex.limiter = nil
	svc.plex.httpClient = &http.Client{Transport: plexTVStub{}}
	ctx := t.Context()

	pin, err := svc.CreatePlexPin(ctx, 1)
	if err != nil {
		t.Fatalf("plex.tv sign-in under admin_sources: %v", err)
	}
	checked, err := svc.CheckPlexPin(ctx, 1, pin.SessionID)
	if err != nil || !checked.Authenticated {
		t.Fatalf("completing the sign-in: authenticated %v, err = %v", checked != nil && checked.Authenticated, err)
	}
	if _, err := svc.CreateRun(ctx, 1, CreateRunInput{ProfileID: "p", Source: SourceTypePlex, PlexSessionID: pin.SessionID, PlexServerID: "machine-1"}); !errors.Is(err, ErrPersonalSourceNotAllowed) {
		t.Fatalf("own server under admin_sources: err = %v, want ErrPersonalSourceNotAllowed", err)
	}
	run, err := svc.CreateRun(ctx, 1, CreateRunInput{ProfileID: "p", Source: SourceTypePlex, SourceID: source.ID, PlexSessionID: pin.SessionID})
	if err != nil {
		t.Fatalf("admin source with the sign-in: %v", err)
	}
	if run.ConnectionMode != ConnectionModePredefined {
		t.Fatalf("connection mode = %q, want predefined", run.ConnectionMode)
	}
}
