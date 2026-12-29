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
	f, ctx := newPolicyLockoutFixture(t)
	h, store := f.handler(f.access), f.store
	const denyAdmin = `override(_, i) := {"allowed": false} if i.permission == "acting_admin"`

	permission, lockout := f.document(ctx, h, policy.DomainPermission, denyAdmin)
	scope, unverified := f.document(ctx, h, policy.DomainScope, `override(_, _) := {"profile_verified": false}`)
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

// TestPolicyOverridesCannotLockOutTogetherDB: overrides are compiled together
// and one may read another, so two that are each harmless can close the policy
// editor to everyone. When another administrator applies the second while the
// first is being checked, the first is checked again and refused.
func TestPolicyOverridesCannotLockOutTogetherDB(t *testing.T) {
	const (
		denyWhenStrict = `override(_, i) := {"allowed": false} if {
	i.permission == "acting_admin"
	data.silo_custom.scope.strict
}`
		strict = "strict := true\n\noverride(_, _) := {}"
	)
	for name, apply := range map[string]func(*PolicyHandler, context.Context, policy.Document, policy.Version) error{
		"activate": func(h *PolicyHandler, ctx context.Context, doc policy.Document, version policy.Version) error {
			_, err := h.ActivateAdminPolicyVersion(ctx, doc.ID, version.ID, policy.AnyDocumentRevision)
			return err
		},
		"enable": func(h *PolicyHandler, ctx context.Context, doc policy.Document, version policy.Version) error {
			if _, err := h.SetAdminPolicyEnabled(ctx, doc.ID, false, policy.AnyDocumentRevision); err != nil {
				return err
			}
			if _, err := h.store.Activate(ctx, doc.ID, version.ID, time.Minute); err != nil {
				return err
			}
			_, err := h.SetAdminPolicyEnabled(ctx, doc.ID, true, policy.AnyDocumentRevision)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, ctx := newPolicyLockoutFixture(t)
			other := f.handler(f.access)
			permission, deny := f.document(ctx, other, policy.DomainPermission, denyWhenStrict)
			scope, version := f.document(ctx, other, policy.DomainScope, strict)

			checks := 0
			h := f.handler(func(ctx context.Context, pdp *policy.PDP) (bool, error) {
				allowed, err := f.access(ctx, pdp)
				if checks++; checks == 1 {
					if _, err := other.ActivateAdminPolicyVersion(ctx, permission.ID, deny.ID, policy.AnyDocumentRevision); err != nil {
						t.Fatalf("the other administrator's override: %v", err)
					}
				}
				return allowed, err
			})
			if err := apply(h, ctx, scope, version); !errors.Is(err, policy.ErrPolicyLocksOutAdmin) {
				t.Errorf("applying the scope override: %v, want ErrPolicyLocksOutAdmin", err)
			}
			sources, err := f.store.ActiveSources(ctx)
			if err != nil {
				t.Fatal(err)
			}
			engine, err := policy.NewEngineWithCustom(ctx, sources, policy.WithEvalTimeout(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			if allowed, err := f.access(ctx, policy.NewPDP(engine)); err != nil || !allowed {
				t.Errorf("the administrator can manage policies = %v, %v; want true", allowed, err)
			}
		})
	}
}

// TestPolicyOverrideTurnOffCannotLockOutItsAdminDB: turning off an override
// that another one needs in order to allow administrators is refused, also when
// the other is applied during the check. Turning off stays possible for an
// override that denies the administrator or no longer compiles.
func TestPolicyOverrideTurnOffCannotLockOutItsAdminDB(t *testing.T) {
	const (
		denyUnlessOpen = `override(_, i) := {"allowed": false} if {
	i.permission == "acting_admin"
	not data.silo_custom.scope.open
}`
		open = "open := true\n\noverride(_, _) := {}"
	)
	setup := func(t *testing.T, permissionBody, scopeBody string) (f *policyLockoutFixture, ctx context.Context, scope policy.Document, applyPermission func()) {
		t.Helper()
		f, ctx = newPolicyLockoutFixture(t)
		h := f.handler(f.access)
		permission, deny := f.document(ctx, h, policy.DomainPermission, permissionBody)
		scope, version := f.document(ctx, h, policy.DomainScope, scopeBody)
		if _, err := f.store.Activate(ctx, scope.ID, version.ID, time.Minute); err != nil {
			t.Fatal(err)
		}
		return f, ctx, scope, func() {
			t.Helper()
			if _, err := h.ActivateAdminPolicyVersion(ctx, permission.ID, deny.ID, policy.AnyDocumentRevision); err != nil {
				t.Fatalf("activating the permission override: %v", err)
			}
		}
	}
	requireRefused := func(t *testing.T, f *policyLockoutFixture, ctx context.Context, scope policy.Document, err error) {
		t.Helper()
		if !errors.Is(err, policy.ErrPolicyLocksOutAdmin) {
			t.Errorf("turning off the scope override: %v, want ErrPolicyLocksOutAdmin", err)
		}
		if doc, err := f.store.GetDocument(ctx, scope.ID); err != nil || !doc.Enabled {
			t.Errorf("the scope override = %+v, %v; want it still on", doc, err)
		}
		if allowed, err := f.access(ctx, f.system.PDP()); err != nil || !allowed {
			t.Errorf("the administrator can manage policies = %v, %v; want true", allowed, err)
		}
	}

	t.Run("needed by another", func(t *testing.T) {
		f, ctx, scope, applyPermission := setup(t, denyUnlessOpen, open)
		applyPermission()
		_, err := f.handler(f.access).SetAdminPolicyEnabled(ctx, scope.ID, false, policy.AnyDocumentRevision)
		requireRefused(t, f, ctx, scope, err)
	})
	t.Run("needed by one applied meanwhile", func(t *testing.T) {
		f, ctx, scope, applyPermission := setup(t, denyUnlessOpen, open)
		checks := 0
		h := f.handler(func(ctx context.Context, pdp *policy.PDP) (bool, error) {
			allowed, err := f.access(ctx, pdp)
			if checks++; checks == 1 {
				applyPermission()
			}
			return allowed, err
		})
		_, err := h.SetAdminPolicyEnabled(ctx, scope.ID, false, policy.AnyDocumentRevision)
		requireRefused(t, f, ctx, scope, err)
	})
	for name, body := range map[string]string{
		"harmful": `override(_, _) := {"profile_verified": false}`,
		"broken":  `override(_, _) := {}`,
	} {
		t.Run(name, func(t *testing.T) {
			f, ctx, scope, _ := setup(t, denyUnlessOpen, body)
			if name == "broken" {
				f.exec(`UPDATE policy_document_versions SET rego_source = 'broken' WHERE document_id = $1`, scope.ID)
			}
			result, err := f.handler(f.access).SetAdminPolicyEnabled(ctx, scope.ID, false, policy.AnyDocumentRevision)
			if err != nil || result.Document.Enabled || result.Application.Err() != nil {
				t.Errorf("turning it off = %+v, %v; want it off and loaded", result, err)
			}
		})
	}
}

// policyLockoutFixture is the policy store an administrator's requests write to
// and the check they pass. newPolicyLockoutFixture also returns the context of
// one such request, made on the administrator's primary profile.
type policyLockoutFixture struct {
	*tvAdminFixture
	store  *policy.PolicyStore
	system *policy.System
	access policy.ManagementAccess
}

func newPolicyLockoutFixture(t *testing.T) (*policyLockoutFixture, context.Context) {
	t.Helper()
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
	ctx := apimw.SetProfileID(apimw.SetClaims(t.Context(), &auth.Claims{UserID: admin, Role: models.RoleAdmin}), profile.ProfileID)
	return &policyLockoutFixture{tvAdminFixture: f, store: store, system: system, access: managementAccess}, ctx
}

func (f *policyLockoutFixture) handler(access policy.ManagementAccess) *PolicyHandler {
	return NewPolicyHandler(f.system, f.store, nil, access)
}

func (f *policyLockoutFixture) document(ctx context.Context, h *PolicyHandler, domain, body string) (policy.Document, policy.Version) {
	f.t.Helper()
	doc, err := h.CreateAdminPolicyDocument(ctx, domain, f.prefix+domain)
	if err != nil {
		f.t.Fatal(err)
	}
	return doc, addPolicyVersion(f.t, h, ctx, doc, body)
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
