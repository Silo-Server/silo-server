package handlers

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// countingPromoter counts the watchlist promotions a read runs.
type countingPromoter struct{ calls int }

func (p *countingPromoter) PromoteWatchlist(context.Context, catalog.AccessFilter) { p.calls++ }

// A watchlist-source browse promotes the profile's watchlist titles before
// reading, except for a viewer that opts out, as an administrator's read of
// another account's profile does: that read must not write.
func TestBrowseWatchlistPromotionFollowsTheViewer(t *testing.T) {
	promoter := &countingPromoter{}
	resolver := catalog.NewCatalogResolver(catalog.NewBrowseRepository(nil), catalog.NewItemRepository(nil)).WithWatchlistPromoter(promoter)
	h := NewCatalogHandler(resolver, &ItemsHandler{})
	access := catalog.AccessFilter{UserID: 7, ProfileID: "kid"}
	req := catalog.CatalogRequest{Source: catalog.CatalogSourceWatchlist, CursorPaging: true, Limit: 10}
	for _, grouped := range []bool{false, true} {
		for _, skip := range []bool{true, false} {
			promoter.calls = 0
			// The read itself fails after the promotion point: the resolver
			// has no user store.
			_, _ = h.Browse(context.Background(), ItemViewer{Access: access, ProfileID: "kid", UserID: 7, SkipWatchlistPromotion: skip}, req, grouped)
			if want := map[bool]int{true: 0, false: 1}[skip]; promoter.calls != want {
				t.Errorf("grouped %v, skip %v: %d promotions, want %d", grouped, skip, promoter.calls, want)
			}
		}
	}
}
