package sections

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// countingPromoter counts the watchlist promotions a fetch runs.
type countingPromoter struct{ calls int }

func (p *countingPromoter) PromoteWatchlist(context.Context, catalog.AccessFilter) { p.calls++ }

// A watchlist row promotes the profile's arrived titles before listing, unless
// the fetch is a read that must change nothing (an administrator's preview of
// another profile's row).
func TestWatchlistRowSkipsPromotionWhenTheFetchMustNotWritePostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	prefix := "watchlist-promote-" + uuid.NewString()[:8]
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username,role) VALUES ($1,'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, userID) })
	provider := pgstore.NewPostgresProvider(pool)
	store, err := provider.ForUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	profileID := prefix + "-profile"
	if err := store.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: "Watchlist"}); err != nil {
		t.Fatal(err)
	}

	promoter := &countingPromoter{}
	fetcher := NewFetcher(pool)
	fetcher.StoreProvider = provider
	fetcher.WatchlistPromoter = promoter
	row := ResolvedSection{SectionType: SectionWatchlist, ItemLimit: 10}

	if _, err := fetcher.FetchOne(WithoutWatchlistPromotion(ctx), row, nil, nil, userID, profileID, catalog.AccessFilter{}); err != nil {
		t.Fatal(err)
	}
	if promoter.calls != 0 {
		t.Fatalf("a fetch that must not write promoted the watchlist %d times", promoter.calls)
	}
	if _, err := fetcher.FetchOne(ctx, row, nil, nil, userID, profileID, catalog.AccessFilter{}); err != nil {
		t.Fatal(err)
	}
	if promoter.calls != 1 {
		t.Fatalf("the profile's own fetch promoted %d times, want 1", promoter.calls)
	}
}
