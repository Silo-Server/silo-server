package recommendations

import (
	"context"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// axisVector is a full-width vector pointing along axis, nudged along the
// axes in nudges, so test items sit next to each other and away from the
// rest of a shared test database.
//
// Every component also gets random noise far below the nudges. Without it,
// each vector sits at exactly the same distance from every other test's
// vectors, and sibling items at exactly the same distance from each other.
// The HNSW index breaks those ties against new elements, so once neighbor
// lists are full (after a vacuum refills them, or when a test seeds dozens
// of siblings) items can be inserted with no incoming edges, and the index
// scan never reaches them.
func axisVector(axis int, nudges map[int]float32) []float32 {
	v := make([]float32, CanonicalEmbeddingDimensions)
	for i := range v {
		v[i] = rand.Float32() * 1e-4
	}
	v[axis] = 1
	for i, n := range nudges {
		v[i] += n
	}
	return v
}

// newTasteTestAccount inserts an account and one of its profiles, removed
// with the account when the test ends.
func newTasteTestAccount(t *testing.T, pool *pgxpool.Pool, name string) (int, string) {
	t.Helper()
	ctx := context.Background()
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username, role) VALUES($1, 'user') RETURNING id`, name+uuid.NewString()).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	profileID := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO user_profiles(id, user_id, name) VALUES($1, $2, $3)`, profileID, userID, name); err != nil {
		t.Fatalf("insert profile: %v", err)
	}
	return userID, profileID
}

func countRows(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return n
}

// deletingStoreProvider deletes a profile, and purges its recommendation
// state as the profile handler does, right after the first time a refresh
// checks that the profile exists: the deletion lands between that check and
// the refresh's writes.
type deletingStoreProvider struct {
	userstore.UserStoreProvider
	repo    *Repo
	userID  int
	profile string
	checks  int
}

func (p *deletingStoreProvider) ForUser(ctx context.Context, userID int) (userstore.UserStore, error) {
	store, err := p.UserStoreProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	return deletingStore{UserStore: store, p: p}, nil
}

type deletingStore struct {
	userstore.UserStore
	p *deletingStoreProvider
}

func (s deletingStore) GetProfile(ctx context.Context, profileID string) (*userstore.Profile, error) {
	profile, err := s.UserStore.GetProfile(ctx, profileID)
	s.p.checks++
	if err != nil || s.p.checks > 1 || profileID != s.p.profile {
		return profile, err
	}
	if _, err := s.DeleteProfile(ctx, profileID); err != nil {
		return nil, err
	}
	return profile, s.p.repo.PurgeProfile(ctx, s.p.userID, profileID)
}

// A profile deleted after a refresh checked that it exists, and purged before
// the refresh wrote, does not keep the taste row the refresh then writes: the
// refresh checks again after its last write and purges what it wrote.
func TestRefreshPurgesAProfileDeletedWhileItWritesPostgres(t *testing.T) {
	pool := newEngineTestPool(t)
	ctx := t.Context()
	const prefix = "ttaste-racing-"
	cleanupRecoMediaItems(t, pool, prefix)
	userID, _ := newTasteTestAccount(t, pool, prefix)
	movie := prefix + "movie"
	seedRecoMediaItem(t, pool, movie, "movie", "matched")
	repo := NewRepo(pool)
	if err := repo.UpsertEmbedding(ctx, movie, axisVector(1750, nil), "test-model", movie); err != nil {
		t.Fatal(err)
	}
	racing := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO user_profiles(id, user_id, name) VALUES($1, $2, 'racing')`, racing, userID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := pool.Exec(ctx, `
			INSERT INTO user_watch_history(id, user_id, profile_id, media_item_id, duration_seconds, completed)
			VALUES(gen_random_uuid()::text, $1, $2, $3, 5400, true)`, userID, racing, movie); err != nil {
			t.Fatal(err)
		}
	}
	provider := &deletingStoreProvider{UserStoreProvider: pgstore.NewPostgresProvider(pool), repo: repo, userID: userID, profile: racing}
	engine := NewEngine(pool, catalog.NewRatingsRepo(pool), catalog.NewItemRepository(pool), nil, provider, config.RecommendationsConfig{})

	stored, err := engine.refreshTasteProfile(ctx, userID, racing)
	if err != nil || !stored {
		t.Fatalf("refresh = %v, %v; want a stored vector the recheck then purges", stored, err)
	}
	if provider.checks != 2 {
		t.Fatalf("existence checks = %d, want one before the writes and one after", provider.checks)
	}
	if n := countRows(t, pool, `SELECT COUNT(*) FROM user_taste_profiles WHERE user_id = $1 AND profile_id = $2`, userID, racing); n != 0 {
		t.Fatalf("profile deleted during its refresh has %d taste rows, want none", n)
	}
}

// A refresh that finds no positive signal clears the taste vector an earlier
// refresh stored, with its clusters and cached rows, and records the signal
// counts it did find.
func TestRefreshClearsATasteProfileWithNoPositiveSignalPostgres(t *testing.T) {
	pool := newEngineTestPool(t)
	ctx := t.Context()
	const prefix = "ttaste-negative-"
	cleanupRecoMediaItems(t, pool, prefix)
	userID, profile := newTasteTestAccount(t, pool, prefix)
	movie := prefix + "movie"
	seedRecoMediaItem(t, pool, movie, "movie", "matched")
	repo := NewRepo(pool)
	if err := repo.UpsertEmbedding(ctx, movie, axisVector(1700, nil), "test-model", movie); err != nil {
		t.Fatal(err)
	}
	engine := newTasteTestEngine(pool)
	rate := func(stars int) {
		t.Helper()
		if _, err := pool.Exec(ctx, `
			INSERT INTO user_ratings(user_id, profile_id, media_item_id, rating) VALUES($1, $2, $3, $4)
			ON CONFLICT (user_id, profile_id, media_item_id) DO UPDATE SET rating = EXCLUDED.rating, rated_at = NOW()`,
			userID, profile, movie, catalog.ScoreFromStars(stars)); err != nil {
			t.Fatal(err)
		}
	}
	refresh := func(wantVector bool, wantCounts map[string]int) {
		t.Helper()
		stored, err := engine.refreshTasteProfile(ctx, userID, profile)
		if err != nil || stored != wantVector {
			t.Fatalf("refresh stored a vector = %v, %v; want %v", stored, err, wantVector)
		}
		emb, err := repo.GetTasteProfile(ctx, userID, profile)
		if err != nil || (emb != nil) != wantVector {
			t.Fatalf("taste vector = %d dims, %v; want present = %v", len(emb), err, wantVector)
		}
		meta, err := repo.GetTasteProfileMeta(ctx, userID, profile)
		if err != nil || meta == nil || !maps.Equal(meta.SignalCounts, wantCounts) {
			t.Fatalf("meta = %+v, %v; want counts %v", meta, err, wantCounts)
		}
	}

	rate(5)
	refresh(true, map[string]int{"rated_5": 1, signalCountPositiveTitles: 1})
	if n := countRows(t, pool, `SELECT COUNT(*) FROM user_taste_clusters WHERE user_id = $1 AND profile_id = $2`, userID, profile); n != 1 {
		t.Fatalf("clusters after a positive refresh = %d, want 1", n)
	}
	if err := repo.UpsertRecommendationCache(ctx, userID, profile, RecTypeForYouMain, "", []ScoredItem{{MediaItemID: "x", Score: 1}}, time.Now().Add(time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	rate(1)
	refresh(false, map[string]int{"rated_low": 1, signalCountPositiveTitles: 0})
	if n := countRows(t, pool, `SELECT COUNT(*) FROM user_taste_clusters WHERE user_id = $1 AND profile_id = $2`, userID, profile); n != 0 {
		t.Fatalf("clusters after a negative-only refresh = %d, want none", n)
	}
	if n := countRows(t, pool, `SELECT COUNT(*) FROM recommendation_cache WHERE user_id = $1 AND profile_id = $2`, userID, profile); n != 0 {
		t.Fatalf("cached rows after a negative-only refresh = %d, want none", n)
	}

	// Removing the last signal also leaves a cleared row behind.
	if _, err := pool.Exec(ctx, `DELETE FROM user_ratings WHERE user_id = $1 AND profile_id = $2`, userID, profile); err != nil {
		t.Fatal(err)
	}
	refresh(false, map[string]int{signalCountPositiveTitles: 0})
}

// newTasteTestEngine is an engine over pool with the Postgres user store.
func newTasteTestEngine(pool *pgxpool.Pool) *Engine {
	return NewEngine(pool, catalog.NewRatingsRepo(pool), catalog.NewItemRepository(pool), nil, pgstore.NewPostgresProvider(pool), config.RecommendationsConfig{})
}

// A long history builds the taste profile from a bounded set of titles:
// Not interested and non-positive titles never count, titles the profile
// rated, favorited or watched come before watchlist-only ones, and within each
// the heaviest come first.
func TestRankedPositiveTitlesPutsRealHistoryFirst(t *testing.T) {
	five := 5
	signals := map[string]*canonicalWeightComponents{
		"watched-light": {ImplicitWeight: 0.2},
		"rated":         {Rating: &five, ExplicitWeight: 2},
		"tie-b":         {ImplicitWeight: 1},
		"tie-a":         {ImplicitWeight: 1},
		"watchlist":     {IntentWeight: 9},
		"marked":        {ImplicitWeight: 9, NotInterested: true},
		"disliked":      {ImplicitWeight: -1},
	}
	want := []string{"rated", "tie-a", "tie-b", "watched-light", "watchlist"}
	if got := rankedPositiveTitles(signals); !slices.Equal(got, want) {
		t.Errorf("rankedPositiveTitles = %v, want %v", got, want)
	}
}

// The taste summary names the directors of the titles the profile rated 4
// stars or more or favorited, the most frequent first, and none it would only
// know from titles the profile can no longer open.
func TestTasteSummaryNamesFavoriteDirectorsPostgres(t *testing.T) {
	pool := newEngineTestPool(t)
	ctx := t.Context()
	const prefix = "ttaste-directors-"
	cleanupRecoMediaItems(t, pool, prefix)
	userID, profile := newTasteTestAccount(t, pool, prefix)
	library := newTestLibrary(t, pool, prefix+"library")
	people := catalog.NewPersonRepository(pool)
	person := func(name string) int64 {
		t.Helper()
		id, err := people.FindOrCreate(ctx, models.Person{Name: prefix + name})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM people WHERE id = $1`, id) })
		return id
	}
	often, once, disliked, actor := person("often"), person("once"), person("disliked"), person("actor")
	for _, film := range []struct {
		id, rating string
		age, stars int
		director   int64
	}{{"a", "PG", 8, 5, often}, {"b", "PG", 8, 4, often}, {"c", "R", 17, 5, once}, {"d", "PG", 8, 1, disliked}} {
		id := prefix + film.id
		seedRecoMediaItem(t, pool, id, "movie", "matched")
		if _, err := pool.Exec(ctx, `UPDATE media_items SET content_rating = $2, content_rating_age = $3 WHERE content_id = $1`, id, film.rating, film.age); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO item_people(id, content_id, person_id, kind)
			SELECT (SELECT COALESCE(MAX(id), 0) FROM item_people) + ROW_NUMBER() OVER (), $1, credit.*
			FROM (VALUES($2::bigint, $3::smallint), ($4, $5)) AS credit`,
			id, film.director, models.PersonKindDirector, actor, models.PersonKindActor); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO user_ratings(user_id, profile_id, media_item_id, rating) VALUES($1, $2, $3, $4)`,
			userID, profile, id, catalog.ScoreFromStars(film.stars)); err != nil {
			t.Fatal(err)
		}
	}
	if err := NewRepo(pool).UpsertTasteProfile(ctx, userID, profile, axisVector(1760, nil), tasteTerms{}, map[string]int{}, "", time.Now()); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		filter catalog.AccessFilter
		want   []string
	}{
		{"unrestricted", catalog.AccessFilter{}, []string{prefix + "often", prefix + "once"}},
		{"PG ceiling", catalog.AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}}, []string{prefix + "often"}},
	} {
		summary, err := newTasteTestEngine(pool).GetTasteProfileSummary(ctx, userID, profile, tc.filter)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(summary.FavoriteDirectors, tc.want) {
			t.Fatalf("%s: favorite directors = %v, want %v", tc.name, summary.FavoriteDirectors, tc.want)
		}
	}
}
