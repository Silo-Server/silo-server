package api

import (
	"context"
	"net/http"
	"reflect"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// Every proxy-only control route sits on the budget its caller needs:
// authorize, which a viewer without a credential can drive, and the
// revocation sync each on a budget of its own, so a flood of one never
// refuses the other; relay permits on the playback budget; download leases,
// four a second per capped transfer, on their own so they never refuse the
// relays; and the artifact-miss report on the background one.
func TestProxyControlRoutesSitOnTheirBudgets(t *testing.T) {
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(context.Background(), "postgres://nobody:nobody@127.0.0.1:1/none?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cipher, err := secret.New([]byte("proxy-wiring-test-master-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	repo := nodepool.NewRepository(pool)
	router := newChiRouter(Dependencies{DB: pool, Config: cfg, SecretCipher: cipher, SessionMgr: playback.NewSessionManager(0, 0),
		NodeRepo: repo, NodeKeyRegistry: nodepool.NewKeyRegistry(repo, cipher)})

	reference := nodecontrol.NewServer(nodecontrol.Options{})
	budgets := map[uintptr]string{
		reflect.ValueOf(reference.LimitNodePlayback).Pointer():        "playback",
		reflect.ValueOf(reference.LimitProxyAuthorize).Pointer():      "authorize",
		reflect.ValueOf(reference.LimitProxySync).Pointer():           "sync",
		reflect.ValueOf(reference.LimitProxyDownloadBudget).Pointer(): "download budget",
		reflect.ValueOf(reference.LimitNode).Pointer():                "background",
		reflect.ValueOf(reference.LimitNodeRegistration).Pointer():    "registration",
	}
	want := map[string]string{
		nodecontrol.PathProxyAuthorize:         "authorize",
		nodecontrol.PathProxySync:              "sync",
		nodecontrol.PathProxyRelayPermits:      "playback",
		nodecontrol.PathProxyDownloadBudget:    "download budget",
		nodecontrol.PathProxyDownloadTransfers: "download budget",
		nodecontrol.PathProxyArtifactMissing:   "background",
	}
	got := map[string][]string{}
	err = chi.Walk(router, func(method, route string, _ http.Handler, middlewares ...func(http.Handler) http.Handler) error {
		if _, ok := want[route]; !ok || method != http.MethodPost {
			return nil
		}
		for _, mw := range middlewares {
			if budget, ok := budgets[reflect.ValueOf(mw).Pointer()]; ok {
				got[route] = append(got[route], budget)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for route, budget := range want {
		if len(got[route]) != 1 || got[route][0] != budget {
			t.Errorf("%s spends %v, want the %s budget alone", route, got[route], budget)
		}
	}
}
