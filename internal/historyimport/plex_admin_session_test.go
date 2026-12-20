package historyimport

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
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
