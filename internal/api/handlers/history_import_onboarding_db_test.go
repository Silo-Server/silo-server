package handlers

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// The introduction's "Bring your watch history" offer, through the real
// history import service: a child profile is never offered it, the same
// account's other profile is, and a policy that turns personal imports off
// offers it to nobody.
func TestOnboardingWatchHistoryOfferRefusesChildProfileDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	name := fmt.Sprintf("history-offer-%d", time.Now().UnixNano())
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, name).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	if _, err := pool.Exec(ctx, `INSERT INTO user_profiles (id,user_id,name,is_child) VALUES ($1,$3,'Grown-up',false), ($2,$3,'Kid',true)`,
		name+"-adult", name+"-kid", userID); err != nil {
		t.Fatal(err)
	}

	offerWith := func(mode string) *HistoryImportHandler {
		svc := historyimport.NewService(ctx, historyimport.NewRepository(pool, nil), pgstore.NewPostgresProvider(pool))
		svc.SetPersonalPolicy(historyimport.NewPersonalPolicyReader(offerSettings{historyimport.SettingPersonalImports: mode}))
		h := NewHistoryImportHandler(svc)
		h.SetImportProviders(func() []string { return []string{"simkl"} })
		return h
	}
	h := offerWith(historyimport.PersonalImportsOwnServers)
	if route, ok := h.OnboardingWatchHistoryOffer(ctx, userID, name+"-adult"); !ok || route != HistoryImportOnboardingRoute {
		t.Errorf("grown-up profile: route %q, offered %t; want the import page", route, ok)
	}
	if route, ok := h.OnboardingWatchHistoryOffer(ctx, userID, name+"-kid"); ok || route != "" {
		t.Errorf("child profile: route %q, offered %t; want no offer", route, ok)
	}
	if _, ok := offerWith(historyimport.PersonalImportsOff).OnboardingWatchHistoryOffer(ctx, userID, name+"-adult"); ok {
		t.Errorf("personal imports off: offered, want no offer")
	}
}

type offerSettings map[string]string

func (s offerSettings) Get(_ context.Context, key string) (string, error) { return s[key], nil }
