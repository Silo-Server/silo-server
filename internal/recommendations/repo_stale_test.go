package recommendations

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// staleTestProfile is one taste profile row in the test database.
type staleTestProfile struct {
	t       *testing.T
	pool    *pgxpool.Pool
	repo    *Repo
	userID  int
	profile string
	dims    int
}

// newStaleTestProfile stores a taste profile refreshed an hour ago and never
// marked since.
func newStaleTestProfile(t *testing.T) *staleTestProfile {
	t.Helper()
	pool := newEngineTestPool(t)
	ctx := context.Background()
	p := &staleTestProfile{t: t, pool: pool, repo: NewRepo(pool), profile: "p1"}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`,
		"taste-stale-"+uuid.NewString()).Scan(&p.userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, p.userID)
	})
	if err := pool.QueryRow(ctx, `
		SELECT atttypmod FROM pg_attribute
		WHERE attrelid = 'public.user_taste_profiles'::regclass AND attname = 'embedding'`).Scan(&p.dims); err != nil {
		t.Fatalf("read embedding dimensions: %v", err)
	}
	p.upsert(p.now().Add(-time.Hour))
	return p
}

func (p *staleTestProfile) now() time.Time {
	p.t.Helper()
	now, err := p.repo.Now(context.Background())
	if err != nil {
		p.t.Fatalf("read database time: %v", err)
	}
	return now
}

// upsert stores the taste profile as a refresh that started at started would.
func (p *staleTestProfile) upsert(started time.Time) {
	p.t.Helper()
	if err := p.repo.UpsertTasteProfile(context.Background(), p.userID, p.profile, make([]float32, p.dims), tasteTerms{}, map[string]int{}, "", started); err != nil {
		p.t.Fatalf("store taste profile: %v", err)
	}
}

func (p *staleTestProfile) mark() {
	p.t.Helper()
	if err := p.repo.MarkProfileStale(context.Background(), p.userID, p.profile); err != nil {
		p.t.Fatalf("mark profile stale: %v", err)
	}
}

// pending reports whether the stale sweep would refresh the profile.
func (p *staleTestProfile) pending() bool {
	p.t.Helper()
	stale, err := p.repo.GetStaleProfiles(context.Background(), StaleProfilesPage{Limit: 1000})
	if err != nil {
		p.t.Fatalf("get stale profiles: %v", err)
	}
	for _, s := range stale {
		if s.UserID == p.userID && s.ProfileID == p.profile {
			return true
		}
	}
	return false
}

// failingStoreProvider fails every user store lookup, so a refresh fails
// before it reads any signal.
type failingStoreProvider struct{}

func (failingStoreProvider) ForUser(context.Context, int) (userstore.UserStore, error) {
	return nil, errors.New("user store unavailable")
}

func (failingStoreProvider) Close() error { return nil }

// One sweep takes every profile marked before it started, beyond one batch,
// and steps past a profile already queued on its server, whose mark stays at
// the front until the queue clears it. A refresh that fails marks its profile
// again; the sweep leaves that newer mark to the next sweep instead of taking
// the profile again.
func TestStaleSweepDrainsEveryMarkOncePostgres(t *testing.T) {
	p := newStaleTestProfile(t)
	ctx := t.Context()
	const profiles = staleSweepBatch + 10
	if _, err := p.pool.Exec(ctx, `
		INSERT INTO user_taste_profiles (user_id, profile_id, embedding, updated_at, stale_at)
		SELECT $1, 'drain-' || lpad(g::text, 3, '0'), NULL, to_timestamp(0),
		       NOW() - interval '1 hour' + g * interval '1 millisecond'
		FROM   generate_series(1, $2) g`, p.userID, profiles); err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(p.pool, nil, nil, nil, failingStoreProvider{}, config.RecommendationsConfig{})
	w := newJobTestWorker(&fakeLocker{}, nil)
	w.engine = engine
	w.staleMarker = engine.repo
	// The oldest mark is already queued on this server.
	if !w.claimProfileRefresh(profileRefreshKey(p.userID, "drain-001")) {
		t.Fatal("could not queue drain-001")
	}
	pending, err := p.repo.StaleProfileCount(ctx)
	if err != nil {
		t.Fatal(err)
	}

	sweepStart := p.now()
	res, err := w.sweepStaleProfiles(ctx, nil, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if res.Stale != pending || res.Queued != 1 || res.Failed != pending-1 || res.OutOfTime {
		t.Fatalf("sweep = %+v with %d pending; want each pending profile taken once, one of them queued", res, pending)
	}
	rows, err := p.pool.Query(ctx, `
		SELECT profile_id FROM user_taste_profiles
		WHERE  user_id = $1 AND profile_id LIKE 'drain-%' AND stale_at <= $2`, p.userID, sweepStart)
	if err != nil {
		t.Fatal(err)
	}
	untaken, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	// Every refresh failed and marked its profile again, after the sweep
	// started; only the queued profile keeps its old mark.
	if len(untaken) != 1 || untaken[0] != "drain-001" {
		t.Fatalf("profiles the sweep did not refresh = %v; want only the queued drain-001", untaken)
	}
}

// Every node announces a policy generation once it loads it, but only the
// first announcement of a generation newer than the last marked one marks the
// profiles: one full-table update per change, not one per node.
func TestMarkAllProfilesStaleForPolicyMarksOncePerGenerationPostgres(t *testing.T) {
	p := newStaleTestProfile(t)
	ctx := context.Background()
	var saved *string
	_ = p.pool.QueryRow(ctx, `SELECT value FROM server_settings WHERE key = $1`, policyMarkedGenerationKey).Scan(&saved)
	t.Cleanup(func() {
		if saved == nil {
			_, _ = p.pool.Exec(context.Background(), `DELETE FROM server_settings WHERE key = $1`, policyMarkedGenerationKey)
			return
		}
		_, _ = p.pool.Exec(context.Background(), `UPDATE server_settings SET value = $2 WHERE key = $1`, policyMarkedGenerationKey, *saved)
	})
	if _, err := p.pool.Exec(ctx, `DELETE FROM server_settings WHERE key = $1`, policyMarkedGenerationKey); err != nil {
		t.Fatal(err)
	}

	mark := func(generation int64) int64 {
		t.Helper()
		n, err := p.repo.MarkAllProfilesStaleForPolicy(ctx, generation)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := mark(5); n == 0 || !p.pending() {
		t.Fatalf("first node's mark for generation 5 marked %d profiles, pending = %v", n, p.pending())
	}
	p.upsert(p.now())
	if err := p.repo.ClearStaleAt(ctx, p.userID, p.profile, p.now()); err != nil {
		t.Fatal(err)
	}
	if n := mark(5); n != 0 || p.pending() {
		t.Fatalf("a second node's mark for generation 5 marked %d profiles; want none", n)
	}
	if n := mark(4); n != 0 {
		t.Fatalf("an older generation marked %d profiles; want none", n)
	}
	if n := mark(6); n == 0 || !p.pending() {
		t.Fatalf("generation 6 marked %d profiles, pending = %v", n, p.pending())
	}
}

// A server that has not loaded the stored policy generation does not
// refresh: the refresh would build under the old scope and clear the mark the
// change left. The profile stays pending for a server, or a later sweep, that
// has loaded it.
func TestRefreshWaitsForThePolicyChangePostgres(t *testing.T) {
	p := newStaleTestProfile(t)
	p.mark()
	engine := NewEngine(p.pool, nil, nil, nil, failingStoreProvider{}, config.RecommendationsConfig{})
	w := newJobTestWorker(&fakeLocker{}, nil)
	w.engine = engine
	w.staleMarker = engine.repo
	w.WithPolicyCheck(func(context.Context) (bool, error) { return false, nil })

	// failingStoreProvider would fail the refresh's first read; the policy
	// check stops it before that.
	if err := w.refreshProfile(t.Context(), nil, p.userID, p.profile); !errors.Is(err, errPolicyNotLoaded) {
		t.Fatalf("refresh on a server behind the policy = %v, want errPolicyNotLoaded", err)
	}
	if !p.pending() {
		t.Fatal("the profile is no longer pending")
	}
}
