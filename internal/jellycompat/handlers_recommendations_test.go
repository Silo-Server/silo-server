package jellycompat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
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
