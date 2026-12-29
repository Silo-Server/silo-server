package jellycompat

import (
	"fmt"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestConfiguredBrowseStateSQLiteCountAndPage(t *testing.T) {
	store := newJellycompatUserStore(t)
	browse := &stubBrowseSource{}
	now := time.Now().UTC()
	for i := range 205 {
		id := fmt.Sprintf("movie-%03d", i)
		browse.items = append(browse.items, &models.MediaItem{ContentID: id, Type: "movie", Title: id})
		if i%50 == 0 {
			if _, err := store.AddFavorite(t.Context(), "p1", id); err != nil {
				t.Fatal(err)
			}
			if err := store.SetProgressAt(t.Context(), "p1", id, 10, 100, false, now); err != nil {
				t.Fatal(err)
			}
			if err := store.AddHistory(t.Context(), userstore.WatchHistoryEntry{ProfileID: "p1", MediaItemID: id, Completed: true, WatchedAt: now.Add(-time.Hour).Format(time.RFC3339)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	svc := &directContentService{browseRepo: browse, storeProvider: compatTestUserStoreProvider{store: store}}
	params := url.Values{"type": {"movie"}, "genres": {"Drama"}, "years": {"2024"}, "is_favorite": {"true"}, "is_played": {"true"}, "compose_state": {"true"}, "is_resumable": {"true"}, "offset": {"2"}, "limit": {"2"}}
	result, err := svc.BrowseItems(t.Context(), &Session{StreamAppUserID: 1, ProfileID: "p1"}, params)
	if err != nil {
		t.Fatal(err)
	}
	if result.Total != 5 || !result.HasMore || len(result.Items) != 2 || result.Items[0].ContentID != "movie-100" || result.Items[1].ContentID != "movie-150" {
		t.Fatalf("filtered page: %+v", result)
	}
	if len(browse.calls) != 3 {
		t.Fatalf("catalog pages: %d", len(browse.calls))
	}
	for _, call := range browse.calls {
		f := call.filters
		if f.IsFavorite || f.IsPlayed != nil || f.IsResumable || !slices.Equal(f.Genres, []string{"Drama"}) || !slices.Equal(f.Years, []int{2024}) || f.Limit != compatBrowseChunkLimit {
			t.Fatalf("candidate filters: %+v", f)
		}
	}
	result, err = svc.BrowseItems(t.Context(), &Session{StreamAppUserID: 1, ProfileID: "p2"}, params)
	if err != nil || result.Total != 0 || len(result.Items) != 0 {
		t.Fatalf("profile isolation: %+v %v", result, err)
	}
	params.Set("is_favorite", "false")
	params.Set("is_resumable", "false")
	params.Set("is_played", "false")
	result, err = svc.BrowseItems(t.Context(), &Session{StreamAppUserID: 1, ProfileID: "p1"}, params)
	if err != nil || result.Total != 200 || result.Items[0].ContentID != "movie-003" {
		t.Fatalf("unplayed count/page: %+v %v", result, err)
	}
}
