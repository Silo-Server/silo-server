package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
)

type fakeCatalogItemsBatch struct {
	CatalogItemService
	calls   int
	lastIDs []string
	res     handlers.CatalogItemsBatchResult
}

func (f *fakeCatalogItemsBatch) ItemCardsBatch(_ context.Context, _ handlers.ItemViewer, ids []string) (handlers.CatalogItemsBatchResult, error) {
	f.calls++
	f.lastIDs = append([]string(nil), ids...)
	return f.res, nil
}

func TestCatalogItemsBatchEndpoint(t *testing.T) {
	watched, unplayed := 3, 5
	svc := &fakeCatalogItemsBatch{
		res: handlers.CatalogItemsBatchResult{
			Items: []handlers.CatalogItemBatchCard{
				{Detail: &catalogpkg.ItemDetail{ContentID: "movie:a", Type: "movie", Title: "Movie A", UserState: &catalogpkg.ItemUserState{IsFavorite: true}}},
				{Detail: &catalogpkg.ItemDetail{ContentID: "series:b", Type: "series", Title: "Series B", UserState: &catalogpkg.ItemUserState{InWatchlist: true}}, WatchedCount: &watched, UnplayedCount: &unplayed},
				{Detail: &catalogpkg.ItemDetail{ContentID: "ep:c", Type: "episode", Title: "Pilot", SeriesID: "series:b"}},
			},
			MissingIDs: []string{"hidden:d"},
		},
	}
	deps, _ := libraryDeps(t)
	deps.CatalogItems = svc
	deps.CatalogAccess = &allowlistCatalogAccess{}
	h := newTestHandler(t, deps)
	headers := with(bearer(memberToken), "X-Profile-Id", "p-owner")

	// Rejects empty, blank, and duplicate IDs.
	for _, body := range []string{`{"ids":[]}`, `{"ids":[""]}`, `{"ids":["movie:a","movie:a"]}`} {
		requireProblem(t, do(t, h, http.MethodPost, Prefix+"/catalog/items/batch", body, headers), TypeValidationFailed)
	}
	if svc.calls != 0 {
		t.Fatalf("calls = %d, want 0", svc.calls)
	}

	res := do(t, h, http.MethodPost, Prefix+"/catalog/items/batch", `{"ids":["movie:a","series:b","ep:c","hidden:d"]}`, headers)
	if res.Code != http.StatusOK {
		t.Fatalf("batch status = %d: %s", res.Code, res.Body)
	}
	var body CatalogItemsBatchResult
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !slices.Equal(svc.lastIDs, []string{"movie:a", "series:b", "ep:c", "hidden:d"}) {
		t.Fatalf("forwarded ids = %v", svc.lastIDs)
	}
	if len(body.Items) != 3 || !slices.Equal(body.MissingIDs, []ID{"hidden:d"}) {
		t.Fatalf("items=%d missing=%v", len(body.Items), body.MissingIDs)
	}
	if body.Items[0].UserState == nil || !body.Items[0].UserState.IsFavorite {
		t.Fatalf("item 0 user_state = %+v", body.Items[0].UserState)
	}
	if body.Items[1].UserState == nil || body.Items[1].UserState.WatchedCount == nil || *body.Items[1].UserState.WatchedCount != 3 {
		t.Fatalf("item 1 user_state = %+v", body.Items[1].UserState)
	}
}
