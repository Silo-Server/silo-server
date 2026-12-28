package handlers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/policy"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// TestPolicyOverrideCannotLockOutItsAdminDB: an override that would deny the
// administrator applying it the policy editor is refused, whichever of the two
// gates in front of the editor it closes, and nothing is saved. One already
// stored cannot be turned back on, and DisableDomain turns off one that runs.
func TestPolicyOverrideCannotLockOutItsAdminDB(t *testing.T) {
	f := newTVAdminFixture(t)
	admin := f.account()
	f.exec(`UPDATE users SET role = 'admin' WHERE id = $1`, admin)
	profile := f.profile(admin, "primary", false)
	f.exec(`UPDATE user_profiles SET is_primary = true WHERE id = $1`, profile.ProfileID)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM policy_documents WHERE starts_with(name, $1)`, f.prefix)
	})

	// The resolver's own policy is never asked: the check supplies the candidate.
	resolver := policy.NewViewerResolver(auth.NewUserRepository(f.pool), pgstore.NewPostgresProvider(f.pool), nil, nil, access.NewGroupStore(f.pool))
	managementAccess := apimw.NewPolicyManagementAccess(resolver,
		func(_ context.Context, userID int, profileID string) (bool, bool, error) {
			return userID == admin && profileID == profile.ProfileID, true, nil
		},
		func(context.Context, int) (bool, error) { return false, nil })
	store := policy.NewPolicyStore(f.pool)
	system := policy.NewSystem(store, nil, nil, policy.WithSystemEvalTimeout(time.Minute))
	if err := system.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(system.Stop)
	h := NewPolicyHandler(system, store, nil, managementAccess)
	ctx := apimw.SetProfileID(apimw.SetClaims(t.Context(), &auth.Claims{UserID: admin, Role: models.RoleAdmin}), profile.ProfileID)

	document := func(domain, body string) (policy.Document, policy.Version) {
		t.Helper()
		doc, err := h.CreateAdminPolicyDocument(ctx, domain, f.prefix+domain)
		if err != nil {
			t.Fatal(err)
		}
		return doc, addPolicyVersion(t, h, ctx, doc, body)
	}
	const denyAdmin = `override(_, i) := {"allowed": false} if i.permission == "acting_admin"`

	permission, lockout := document(policy.DomainPermission, denyAdmin)
	scope, unverified := document(policy.DomainScope, `override(_, _) := {"profile_verified": false}`)
	for _, c := range []struct {
		doc     policy.Document
		version policy.Version
	}{{permission, lockout}, {scope, unverified}} {
		if _, err := h.ActivateAdminPolicyVersion(ctx, c.doc.ID, c.version.ID, policy.AnyDocumentRevision); !errors.Is(err, policy.ErrPolicyLocksOutAdmin) {
			t.Errorf("activating the %s override: %v, want ErrPolicyLocksOutAdmin", c.doc.Domain, err)
		}
		if doc, err := store.GetDocument(ctx, c.doc.ID); err != nil || doc.ActiveVersionID != nil {
			t.Errorf("the refused %s override was saved: %+v, %v", c.doc.Domain, doc, err)
		}
	}

	other := addPolicyVersion(t, h, ctx, permission, `override(_, i) := {"allowed": false} if i.user_id == 0`)
	if _, err := h.ActivateAdminPolicyVersion(ctx, permission.ID, other.ID, policy.AnyDocumentRevision); err != nil {
		t.Fatalf("an override that denies someone else: %v", err)
	}

	// A lockout that got in anyway, as when what a rule reads changed later.
	if _, err := store.Activate(ctx, permission.ID, lockout.ID, time.Minute); err != nil {
		t.Fatal(err)
	}
	disabled, err := store.DisableDomain(ctx, policy.DomainPermission)
	if err != nil || disabled.ID != permission.ID || disabled.Enabled {
		t.Fatalf("DisableDomain = %+v, %v; want the permission document off", disabled, err)
	}
	if _, err := h.SetAdminPolicyEnabled(ctx, permission.ID, true, policy.AnyDocumentRevision); !errors.Is(err, policy.ErrPolicyLocksOutAdmin) {
		t.Errorf("enabling the lockout again: %v, want ErrPolicyLocksOutAdmin", err)
	}
	if sources, err := store.ActiveSources(ctx); err != nil || sources[policy.DomainPermission].DocumentID != 0 {
		t.Errorf("the refused override runs: %+v, %v", sources, err)
	}
}

func addPolicyVersion(t *testing.T, h *PolicyHandler, ctx context.Context, doc policy.Document, body string) policy.Version {
	t.Helper()
	version, err := h.CreateAdminPolicyVersion(ctx, doc.ID, "package silo_custom."+doc.Domain+"\n\nimport rego.v1\n\n"+body, "")
	if err != nil {
		t.Fatal(err)
	}
	if !version.CompiledOK {
		t.Fatalf("test policy did not compile: %s", *version.CompileError)
	}
	return version
}
