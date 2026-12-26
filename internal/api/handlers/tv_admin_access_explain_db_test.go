package handlers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/policy"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// TestExplainAdminTVAccessUnknownIsNotFoundDB: the explanation wired as the
// router wires it, through the viewer resolver, answers an account, a
// profile or a channel that does not exist as not found (404), never as a
// failure.
func TestExplainAdminTVAccessUnknownIsNotFoundDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	engine, err := policy.NewEngine(ctx, policy.WithEvalTimeout(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	resolver := policy.NewViewerResolver(auth.NewUserRepository(f.pool), pgstore.NewPostgresProvider(f.pool), nil, policy.NewPDP(engine), access.NewGroupStore(f.pool))
	f.h.SetAccessExplainer(tv.NewProjector(f.repo), func(ctx context.Context, userID int, profileID string) (access.Scope, error) {
		return resolver.Resolve(ctx, access.ResolveInput{UserID: userID, ProfileID: profileID, SkipPINVerification: true})
	})
	user := f.account()
	known := f.profile(user, "viewer", false)
	if _, err := f.h.ExplainAdminTVAccess(ctx, known.UserID, known.ProfileID, ""); err != nil {
		t.Fatalf("a known profile: %v", err)
	}
	var missing int
	if err := f.pool.QueryRow(ctx, `SELECT coalesce(max(id), 0) + 1000 FROM users`).Scan(&missing); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name               string
		userID             int
		profileID, channel string
	}{
		{"an unknown account", missing, "any", ""},
		{"an unknown profile", user, known.ProfileID + "-gone", ""},
		{"an unknown channel", user, known.ProfileID, f.prefix + "no-such-channel"},
	} {
		if _, err := f.h.ExplainAdminTVAccess(ctx, c.userID, c.profileID, c.channel); !errors.Is(err, tv.ErrNotFound) {
			t.Errorf("%s: %v, want tv.ErrNotFound", c.name, err)
		}
	}
}
