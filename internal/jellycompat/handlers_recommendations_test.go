package jellycompat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/recommendations"
)

type countingRecommender struct {
	recommendations.Recommender
	calls int
}

func (c *countingRecommender) SimilarItems(context.Context, int, string, string, int, catalog.AccessFilter) ([]recommendations.ScoredItem, error) {
	c.calls++
	return []recommendations.ScoredItem{{MediaItemID: "movie-neighbor"}}, nil
}

// A Similar list anchored on an item the viewer cannot see never asks the
// recommender: it takes the genre path, which answers it as an unknown item.
func TestCompatSimilarSkipsTheRecommenderForAHiddenAnchor(t *testing.T) {
	codec := NewResourceIDCodec()
	recommender := &countingRecommender{}
	// No item repository: the anchor check finds nothing, as for an item
	// outside the viewer's libraries.
	h := &ItemsHandler{codec: codec, recommender: recommender, content: unavailableSessionContent{}}

	req := httptest.NewRequest(http.MethodGet, "/Items/x/Similar", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", codec.EncodeStringID(EncodedIDItem, "movie-hidden"))
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, rctx)
	ctx = context.WithValue(ctx, compatSessionKey, &Session{StreamAppUserID: 7, ProfileID: "kid"})
	rec := httptest.NewRecorder()
	h.HandleSimilar(rec, req.WithContext(ctx))

	if recommender.calls != 0 {
		t.Fatalf("recommender ran %d times for a hidden anchor", recommender.calls)
	}
	var result queryResultDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || len(result.Items) != 0 || result.TotalRecordCount != 0 {
		t.Fatalf("response = %d %s, want an empty result", rec.Code, rec.Body.String())
	}
}

type watchedMovieRows []recommendations.ForYouRow

func (rows watchedMovieRows) GetBecauseYouWatchedRows(context.Context, int, string, int, int, catalog.AccessFilter) ([]recommendations.ForYouRow, error) {
	return rows, nil
}

func (watchedMovieRows) GetForYouPage(context.Context, int, string, int, catalog.AccessFilter) ([]recommendations.ForYouRow, error) {
	return nil, nil
}

// A watched movie still names the row when the viewer can no longer play it.
func TestWatchedMovieNamesRecommendationsAboveLimitDB(t *testing.T) {
	pool := newCompatTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("jf-watched-anchor-%d-", time.Now().UnixNano())
	anchor, pick := prefix+"watched", prefix+"pick"
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE media_folder_id=$1`, library)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{anchor, pick})
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, library)
	})
	for id, quality := range map[string]string{anchor: "2160p", pick: "1080p"} {
		jellyfin12Exec(t, pool, `INSERT INTO media_items(content_id,type,title,status) VALUES($1,'movie',$1,'matched')`, id)
		jellyfin12Exec(t, pool, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, id, library)
		jellyfin12Exec(t, pool, `INSERT INTO media_files(content_id,media_folder_id,file_path,resolution) VALUES($1,$2,$1,$3)`, id, library, quality)
	}
	rows := watchedMovieRows{{AnchorItemID: anchor, Items: []recommendations.ScoredItem{{MediaItemID: pick}}}}
	h := NewRecommendationsHandler(rows, catalog.NewItemRepository(pool), nil, nil, NewResourceIDCodec(), &config.Config{}, func(context.Context, int, string) catalog.AccessFilter {
		return catalog.AccessFilter{MaxPlaybackQuality: "1080p"}
	})
	rec := httptest.NewRecorder()
	ctx = context.WithValue(ctx, compatSessionKey, &Session{StreamAppUserID: 7, ProfileID: "p"})
	h.HandleRecommendations(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/Movies/Recommendations", nil))
	var got []recommendationDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got) != 1 || got[0].BaselineItemName != anchor || len(got[0].Items) != 1 || got[0].Items[0].Name != pick {
		t.Fatalf("want the playable pick under the watched movie, got %s", rec.Body.String())
	}
}
