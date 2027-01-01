package main

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/backup/backuptest"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/policy"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// TestMain drops the template database the backup command tests copy.
func TestMain(m *testing.M) { backuptest.Main(m) }

type sharedTablesProbeProvider struct {
	wantPool *pgxpool.Pool
	called   int
	gotPool  *pgxpool.Pool
}

func (p *sharedTablesProbeProvider) ForUser(context.Context, int) (userstore.UserStore, error) {
	return nil, nil
}

func (p *sharedTablesProbeProvider) Close() error { return nil }

func (p *sharedTablesProbeProvider) StoresAccountsIn(pool *pgxpool.Pool) bool {
	p.called++
	p.gotPool = pool
	return pool != nil && pool == p.wantPool
}

type plainUserStoreProvider struct{}

func (plainUserStoreProvider) ForUser(context.Context, int) (userstore.UserStore, error) {
	return nil, nil
}

func (plainUserStoreProvider) Close() error { return nil }

// buildViewerResolver wires WithSharedTables(db) on policy-backed resolvers so
// PostgreSQL-backed stores (raw or notification-wrapped) batch their viewer
// reads, while staying nil-safe and automatically skipping unshared stores.
func TestBuildViewerResolverWiresSharedTables(t *testing.T) {
	pool := new(pgxpool.Pool)
	policySys := &policy.System{}

	t.Run("raw shared store queries StoresAccountsIn with pool", func(t *testing.T) {
		probe := &sharedTablesProbeProvider{wantPool: pool}
		got := buildViewerResolver(pool, policySys, nil, probe, nil, nil, nil, nil)
		if _, ok := got.(*policy.ViewerResolver); !ok {
			t.Fatalf("got %T, want *policy.ViewerResolver", got)
		}
		if probe.called != 1 || probe.gotPool != pool {
			t.Fatalf("StoresAccountsIn called %d times with %p, want 1 call with %p", probe.called, probe.gotPool, pool)
		}
	})

	t.Run("notification-wrapped shared store forwards StoresAccountsIn", func(t *testing.T) {
		probe := &sharedTablesProbeProvider{wantPool: pool}
		wrapped := notifications.WrapUserStoreProvider(probe, &notifications.System{})
		got := buildViewerResolver(pool, policySys, nil, wrapped, nil, nil, nil, nil)
		if _, ok := got.(*policy.ViewerResolver); !ok {
			t.Fatalf("got %T, want *policy.ViewerResolver", got)
		}
		if probe.called != 1 || probe.gotPool != pool {
			t.Fatalf("StoresAccountsIn called %d times with %p, want 1 call with %p", probe.called, probe.gotPool, pool)
		}
	})

	t.Run("nil pool skips shared tables safely", func(t *testing.T) {
		probe := &sharedTablesProbeProvider{wantPool: pool}
		got := buildViewerResolver(nil, policySys, nil, probe, nil, nil, nil, nil)
		if _, ok := got.(*policy.ViewerResolver); !ok {
			t.Fatalf("got %T, want *policy.ViewerResolver", got)
		}
		if probe.called != 0 {
			t.Fatalf("StoresAccountsIn called %d times for nil pool, want 0", probe.called)
		}
	})

	t.Run("unshared store disables batching without error", func(t *testing.T) {
		got := buildViewerResolver(pool, policySys, nil, plainUserStoreProvider{}, nil, nil, nil, nil)
		if _, ok := got.(*policy.ViewerResolver); !ok {
			t.Fatalf("got %T, want *policy.ViewerResolver", got)
		}
	})

	t.Run("nil policy system falls back to legacy resolver", func(t *testing.T) {
		probe := &sharedTablesProbeProvider{wantPool: pool}
		got := buildViewerResolver(pool, nil, nil, probe, nil, nil, nil, nil)
		if _, ok := got.(*access.Resolver); !ok {
			t.Fatalf("got %T, want *access.Resolver", got)
		}
		if probe.called != 0 {
			t.Fatalf("StoresAccountsIn called %d times on legacy resolver, want 0", probe.called)
		}
	})
}
