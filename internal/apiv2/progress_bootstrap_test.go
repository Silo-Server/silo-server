package apiv2

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/progresssync"
)

const bootstrapFixtureID = "5e6af827-e7fc-4ebc-84f3-597c888b77ae"

type fakeBootstrap struct {
	err     error
	limit   int
	request string
}

func (f *fakeBootstrap) Capabilities(ctx context.Context, a progresssync.Actor) (progresssync.Support, error) {
	if _, err := a.Recheck(ctx); err != nil {
		return progresssync.Support{}, err
	}
	return progresssync.Support{InstallationID: "installation", Generation: "generation"}, f.err
}
func (f *fakeBootstrap) CheckSnapshotVisibility(ctx context.Context, a progresssync.Actor, id string) error {
	return nil
}
func (f *fakeBootstrap) CreateSnapshot(ctx context.Context, a progresssync.Actor, id string, limit int) (progresssync.Page, error) {
	if _, err := a.Recheck(ctx); err != nil {
		return progresssync.Page{}, err
	}
	f.limit = limit
	f.request = id
	return bootstrapFixture(false), f.err
}
func (f *fakeBootstrap) ReadSnapshot(ctx context.Context, a progresssync.Actor, pos progresssync.Position) (progresssync.Page, error) {
	if _, err := a.Recheck(ctx); err != nil {
		return progresssync.Page{}, err
	}
	return bootstrapFixture(true), f.err
}
func bootstrapFixture(last bool) progresssync.Page {
	at := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	s := progresssync.Snapshot{ID: bootstrapFixtureID, Identity: progresssync.Identity{UserID: 1, ProfileID: "p-owner"}, InstallationID: "installation", Generation: "generation", AccessDigest: "access", PageSize: 1, CapturedAt: at, ExpiresAt: at.Add(15 * time.Minute), ItemCount: 2}
	page := progresssync.Page{Snapshot: s, Items: []progresssync.Entry{{MediaItemID: "movie-a", PositionSeconds: 1.5, UpdatedAt: at}}}
	if !last {
		page.Next = &progresssync.Position{SnapshotID: s.ID, Identity: s.Identity, InstallationID: s.InstallationID, Generation: s.Generation, AccessDigest: s.AccessDigest, PageSize: 1, After: 1}
	} else {
		page.Items[0].MediaItemID = "movie-b"
	}
	return page
}
func TestBootstrapCurrentCredentialRevalidation(t *testing.T) {
	claims := &auth.Claims{UserID: 1, SessionID: "session", TokenType: auth.TokenTypeAccess}
	tokens := fakeTokens{claims: map[string]*auth.Claims{"credential": claims}}
	sessions := fakeSessions{roles: map[string]string{"session": "user"}}
	users := fakeUsers{users: map[int]*models.User{1: {ID: 1, Enabled: true}}}
	keys := fakeAPIKeys{map[string]*models.APIKey{"sa_synthetic": {ID: 7, UserID: 1}}}
	gate := apimw.NewAuthMiddleware(tokens, sessions, keys, users)
	recheck := func() error {
		return gate.RevalidateCurrent(t.Context(), "Bearer credential", claims, http.MethodPost, progressSnapshotPath)
	}
	if err := recheck(); err != nil {
		t.Fatal(err)
	}
	delete(sessions.roles, "session")
	if err := recheck(); !errors.Is(err, apimw.ErrCurrentCredentialInvalid) {
		t.Fatalf("revoked session=%v", err)
	}
	sessions.roles["session"] = "user"
	users.users[1].Enabled = false
	if err := recheck(); !errors.Is(err, apimw.ErrCurrentCredentialInvalid) {
		t.Fatalf("disabled account=%v", err)
	}
	users.users[1].Enabled = true
	delete(tokens.claims, "credential")
	if err := recheck(); !errors.Is(err, apimw.ErrCurrentCredentialInvalid) {
		t.Fatalf("invalidated token=%v", err)
	}
	keyClaims := &auth.Claims{UserID: 1, APIKeyID: 7, TokenType: auth.TokenTypeAPIKey}
	if err := gate.RevalidateCurrent(t.Context(), "Bearer sa_synthetic", keyClaims, http.MethodPost, progressSnapshotPath); err != nil {
		t.Fatal(err)
	}
	keys.keys["sa_synthetic"].Scopes = []string{auth.ScopeAdminUsers}
	if err := gate.RevalidateCurrent(t.Context(), "Bearer sa_synthetic", keyClaims, http.MethodPost, progressSnapshotPath); !errors.Is(err, apimw.ErrCurrentCredentialForbidden) {
		t.Fatalf("reduced scope=%v", err)
	}
	delete(keys.keys, "sa_synthetic")
	if err := gate.RevalidateCurrent(t.Context(), "Bearer sa_synthetic", keyClaims, http.MethodPost, progressSnapshotPath); !errors.Is(err, apimw.ErrCurrentCredentialInvalid) {
		t.Fatalf("deleted key=%v", err)
	}
}
