package handlers

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/recommendations"
	"github.com/Silo-Server/silo-server/internal/sections"
)

// fakeRecsEngine answers a fixed list and records what it was asked.
type fakeRecsEngine struct {
	items        []recommendations.ScoredItem
	similarCalls int
	becauseCalls int
	becauseLimit int
	becauseWith  catalog.AccessFilter
}

func (f *fakeRecsEngine) SimilarItems(context.Context, int, string, string, int, catalog.AccessFilter) ([]recommendations.ScoredItem, error) {
	f.similarCalls++
	return f.items, nil
}

func (f *fakeRecsEngine) SimilarItemsWithReasons(ctx context.Context, userID int, profileID, itemID string, limit int, filter catalog.AccessFilter) ([]recommendations.ScoredItem, error) {
	return f.SimilarItems(ctx, userID, profileID, itemID, limit, filter)
}

func (f *fakeRecsEngine) BecauseYouWatched(_ context.Context, _ int, _, _ string, limit int, filter catalog.AccessFilter) ([]recommendations.ScoredItem, error) {
	f.becauseCalls++
	f.becauseLimit = limit
	f.becauseWith = filter
	return f.items, nil
}

func (f *fakeRecsEngine) GetTasteProfileSummary(context.Context, int, string) (*recommendations.TasteProfileSummary, error) {
	return nil, nil
}

// fakeAccessibleIDs admits every item outside hidden, and outside
// aboveCeiling while the filter carries a playback-quality ceiling.
type fakeAccessibleIDs struct {
	hidden       map[string]struct{}
	aboveCeiling map[string]struct{}
	err          error
}

func (f fakeAccessibleIDs) FilterAccessibleItemIDs(_ context.Context, ids []string, filter catalog.AccessFilter) (map[string]struct{}, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, hidden := f.hidden[id]; hidden {
			continue
		}
		if _, above := f.aboveCeiling[id]; above && filter.MaxPlaybackQuality != "" {
			continue
		}
		out[id] = struct{}{}
	}
	return out, nil
}

func scored(ids ...string) []recommendations.ScoredItem {
	items := make([]recommendations.ScoredItem, len(ids))
	for i, id := range ids {
		items[i] = recommendations.ScoredItem{MediaItemID: id, Score: float64(len(ids) - i)}
	}
	return items
}

func scoredIDs(items []recommendations.ScoredItem) []string {
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i] = item.MediaItemID
	}
	return ids
}

// Recently Added reads the server-wide query, so it answers only the titles
// the viewer's libraries hold, newest first, and reads past hidden titles to
// fill its limit.
func TestRecentlyAddedItemsKeepsTheViewersLibrariesDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	prefix := fmt.Sprintf("recent-access-%d-", time.Now().UnixNano())
	library := func(name string) int {
		var id int
		if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type,name) VALUES ('movies',$1) RETURNING id`, prefix+name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	kids, adults := library("kids"), library("adults")
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{kids, adults})
	})
	// Created in the future so they lead the server-wide list; newest first
	// is kids-2, adult-1, kids-1, adult-0, kids-0.
	var want []string
	for i, id := range []string{"kids-0", "adult-0", "kids-1", "adult-1", "kids-2"} {
		lib := kids
		if strings.HasPrefix(id, "adult") {
			lib = adults
		} else {
			want = append([]string{prefix + id}, want...)
		}
		exec(`INSERT INTO media_items (content_id,type,title,status,genres,created_at) VALUES ($1,'movie',$1,'matched','{}',NOW() + make_interval(hours => 1000 + $2))`, prefix+id, i)
		exec(`INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES ($1,$2)`, prefix+id, lib)
	}

	h := NewRecommendationsHandler(nil, nil, nil, nil, recommendations.NewRepo(pool), true)
	filter := catalog.AccessFilter{UserID: 7, ProfileID: "profile-1", AllowedLibraryIDs: []int{kids}}
	read := func(limit int) []string {
		t.Helper()
		items, err := h.RecentlyAddedItems(t.Context(), 7, "profile-1", 14, limit, filter)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, id := range scoredIDs(items) {
			if strings.HasPrefix(id, prefix) {
				got = append(got, id)
			}
		}
		return got
	}
	if got := read(50); !slices.Equal(got, want) {
		t.Fatalf("recently added = %v, want the kids titles newest first %v", got, want)
	}

	// Hidden titles newer than every visible one do not take the list's
	// places: it reads past them to fill the limit.
	for i := range 10 {
		id := fmt.Sprintf("%snewer-adult-%d", prefix, i)
		exec(`INSERT INTO media_items (content_id,type,title,status,genres,created_at) VALUES ($1,'movie',$1,'matched','{}',NOW() + make_interval(hours => 2000 + $2))`, id, i)
		exec(`INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES ($1,$2)`, id, adults)
	}
	if got := read(2); !slices.Equal(got, want[:2]) {
		t.Fatalf("recently added with limit 2 = %v, want %v", got, want[:2])
	}
}

func TestTasteSeedRechecksCachedTitlesDB(t *testing.T) {
	pool := matchTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("picker-%d-", time.Now().UnixNano())
	library := insertTestLibrary(t, pool, prefix)
	ids := []string{prefix + "visible", prefix + "restricted", prefix + "unmatched", prefix + "no-poster"}
	if _, err := pool.Exec(ctx, `
		WITH titles AS (
			INSERT INTO media_items (content_id, type, title, status, poster_path, content_rating_age)
			SELECT id, 'movie', id, 'matched', '/poster', 0 FROM unnest($1::text[]) AS id
			RETURNING content_id
		)
		INSERT INTO media_item_libraries (content_id, media_folder_id)
		SELECT content_id, $2 FROM titles`, ids, library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM media_items WHERE content_id = ANY($1)", ids)
	})
	h := NewRecommendationsHandler(nil, nil, nil, nil, recommendations.NewRepo(pool), true)
	h.Fetcher = sections.NewFetcher(pool)
	filter := catalog.AccessFilter{AllowedLibraryIDs: []int{library}, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}}
	if cards, _, err := h.TasteSeedItems(ctx, 7, "viewer", filter, 4, 0); err != nil || len(cards) != 4 {
		t.Fatalf("initial page has %d cards, %v", len(cards), err)
	}

	// A metadata refresh can change eligibility while the ranking is cached.
	if _, err := pool.Exec(ctx, `
		UPDATE media_items SET
			content_rating_age = CASE WHEN content_id = $1 THEN 18 ELSE 0 END,
			status = CASE WHEN content_id = $2 THEN 'unmatched' ELSE 'matched' END,
			poster_path = CASE WHEN content_id = $3 THEN '' ELSE '/poster' END
		WHERE content_id = ANY($4)`, ids[1], ids[2], ids[3], ids); err != nil {
		t.Fatal(err)
	}
	cards, candidates, err := h.TasteSeedItems(ctx, 7, "viewer", filter, 4, 0)
	if err != nil || len(cards) != 1 || cards[0].ContentID != ids[0] || candidates != 4 {
		t.Fatalf("got %d cards and %d candidates, %v, want only the visible card and a cursor past all four", len(cards), candidates, err)
	}
}

func TestAnchoredRecommendationsHonorTheViewerScope(t *testing.T) {
	filter := catalog.AccessFilter{UserID: 7, ProfileID: "profile-1", AllowedLibraryIDs: []int{4}}
	engine := &fakeRecsEngine{items: scored("a", "b")}
	h := NewRecommendationsHandler(engine, nil, nil, nil, nil, true)
	h.accessibleIDs = fakeAccessibleIDs{hidden: map[string]struct{}{"hidden-anchor": {}}}
	h.Fetcher = stubDiscoverFetcher{}

	similar, err := h.SimilarCards(t.Context(), 7, "profile-1", "hidden-anchor", 10, filter)
	if err != nil || len(similar) != 0 {
		t.Fatalf("similar = %v, %v; want none", similar, err)
	}
	because, err := h.BecauseWatchedCards(t.Context(), 7, "profile-1", "hidden-anchor", 10, filter)
	if err != nil || len(because) != 0 {
		t.Fatalf("because watched = %v, %v; want none", because, err)
	}
	if engine.similarCalls != 0 || engine.becauseCalls != 0 {
		t.Fatalf("engine ran %d similar and %d because-watched reads for a hidden anchor", engine.similarCalls, engine.becauseCalls)
	}

	if _, err := h.BecauseWatched(t.Context(), 7, "profile-1", "anchor", 10, filter); err != nil {
		t.Fatal(err)
	}
	if got := engine.becauseWith; !slices.Equal(got.AllowedLibraryIDs, []int{4}) || got.UserID != 7 || got.ProfileID != "profile-1" {
		t.Fatalf("engine filter = %+v, want the viewer's scope", got)
	}
}

// A movie the ceiling rules out still opens by ID, so lists anchored on it
// still answer; the ceiling keeps applying to what they suggest.
func TestAnchoredRecommendationsAnswerForAnAnchorAboveTheCeiling(t *testing.T) {
	filter := catalog.AccessFilter{UserID: 7, ProfileID: "profile-1", MaxPlaybackQuality: "1080p"}
	engine := &fakeRecsEngine{items: scored("a", "b")}
	h := NewRecommendationsHandler(engine, nil, nil, nil, nil, true)
	h.accessibleIDs = fakeAccessibleIDs{aboveCeiling: map[string]struct{}{"uhd-anchor": {}}}

	if _, err := h.SimilarItems(t.Context(), 7, "profile-1", "uhd-anchor", 10, filter, false); err != nil {
		t.Fatal(err)
	}
	if _, err := h.BecauseWatched(t.Context(), 7, "profile-1", "uhd-anchor", 10, filter); err != nil {
		t.Fatal(err)
	}
	if engine.similarCalls != 1 || engine.becauseCalls != 1 {
		t.Fatalf("engine ran %d similar and %d because-watched reads; want one each", engine.similarCalls, engine.becauseCalls)
	}
	if got := engine.becauseWith.MaxPlaybackQuality; got != "1080p" {
		t.Fatalf("engine ceiling = %q, want the viewer's 1080p", got)
	}
}

type stubDiscoverFetcher struct {
	items, episodes []*models.MediaItem
}

func (s stubDiscoverFetcher) FetchItemsByContentIDs(
	context.Context,
	[]string,
	catalog.AccessFilter,
) ([]*models.MediaItem, error) {
	return s.items, nil
}

func (s stubDiscoverFetcher) FetchPresentEpisodesByContentIDs(
	_ context.Context,
	ids []string,
	_ catalog.AccessFilter,
) ([]*models.MediaItem, map[string]sections.SectionItemMeta, error) {
	var episodes []*models.MediaItem
	for _, episode := range s.episodes {
		if slices.Contains(ids, episode.ContentID) {
			episodes = append(episodes, episode)
		}
	}
	return episodes, map[string]sections.SectionItemMeta{}, nil
}

func (s stubDiscoverFetcher) ListOverlaySummaries(
	context.Context,
	[]string,
	catalog.AccessFilter,
) (map[string]*models.OverlaySummary, error) {
	return map[string]*models.OverlaySummary{}, nil
}
