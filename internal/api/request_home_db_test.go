package api

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/policy"
	"github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

type homeRequestPage struct {
	requests.Store
	rows []*requests.Request
}

func (homeRequestPage) GetSettings(context.Context) (requests.Settings, error) {
	return requests.Settings{RequestsEnabled: true}, nil
}

func (p homeRequestPage) ListAdmin(context.Context, requests.ListFilter) ([]*requests.Request, error) {
	return p.rows, nil
}

// Every requested title in this catalog is held only in 4K.
func (homeRequestPage) Lookup(_ context.Context, _ requests.MediaType, candidates []requests.PresenceCandidate, quality string) (map[int]requests.PresenceMatch, error) {
	matches := map[int]requests.PresenceMatch{}
	if access.QualityAllowed("2160p", quality) {
		for _, c := range candidates {
			matches[c.TMDBID] = requests.PresenceMatch{Available: true, ContentID: strconv.Itoa(c.TMDBID)}
		}
	}
	return matches, nil
}

func TestRecentlyRequestedQualityBudgetDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	engine, err := policy.NewEngine(ctx, policy.WithEvalTimeout(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	resolver := policy.NewViewerResolver(
		auth.NewUserRepository(pool), pgstore.NewPostgresProvider(pool), nil,
		policy.NewPDP(engine), access.NewGroupStore(pool),
	).WithSharedTables(pool)

	var user int
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, role, max_playback_quality)
		VALUES ($1, 'user', '2160p') RETURNING id`,
		fmt.Sprintf("home-quality-%d", time.Now().UnixNano())).Scan(&user); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, user) }()
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_profiles (user_id, id, name, max_playback_quality)
		SELECT $1, 'p'||n, 'profile'||n, CASE WHEN n%2=0 THEN '1080p' ELSE '' END
		FROM generate_series(1,10) n`, user); err != nil {
		t.Fatal(err)
	}
	page := homeRequestPage{}
	// Profiles 11 and 12 have been deleted. Both inherit the account's limit.
	for n := 1; n <= 12; n++ {
		page.rows = append(page.rows, &requests.Request{
			TMDBID: n, MediaType: requests.MediaTypeMovie, Status: requests.StatusCompleted,
			RequestedByUserID: user, RequestedByProfileID: fmt.Sprintf("p%d", n),
		})
	}
	svc := requests.NewService(page, nil, page)
	svc.SetEntitlementResolver(scopeEntitlementResolver{resolver: resolver})
	start := pool.Stat().AcquireCount()
	got, err := svc.AvailableRequestedContentIDs(ctx, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"1", "3", "5", "7", "9", "11", "12"}; !slices.Equal(got, want) {
		t.Fatalf("recently requested = %v, want %v", got, want)
	}
	if trips := pool.Stat().AcquireCount() - start; trips > 2 {
		t.Fatalf("requester lookups used %d pool acquisitions, want at most two batches including deleted profiles", trips)
	}
}
