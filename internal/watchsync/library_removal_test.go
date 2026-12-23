package watchsync

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// requestTitles tracks whether a library item has an open watchlist request.
type requestTitles struct {
	WatchlistTitles
	open            bool
	afterWithdrawal func()
}

// WithdrawLibraryItemRequest reads the open request before asking whether the
// item is still listed, as the requests service does.
func (r *requestTitles) WithdrawLibraryItemRequest(_ context.Context, _ int, _ string, _ string, stillListed func() (bool, error)) error {
	open := r.open
	if listed, err := stillListed(); err != nil || listed || !open {
		return err
	}
	r.open = false
	if next := r.afterWithdrawal; next != nil {
		r.afterWithdrawal = nil
		next()
	}
	return nil
}

type readdingWatchlist struct {
	userstore.UserStore
	afterAbsent func()
}

func (s *readdingWatchlist) InWatchlist(ctx context.Context, profile, item string) (bool, error) {
	listed, err := s.UserStore.InWatchlist(ctx, profile, item)
	if next := s.afterAbsent; err == nil && !listed && next != nil {
		s.afterAbsent = nil
		next()
	}
	return listed, err
}

// A provider dropping a library item withdraws the item's watchlist request.
// An add that lands during the removal keeps both its entry and its request.
func TestProviderRemovalWithdrawsOnlyTheRemovedEntrysRequest(t *testing.T) {
	const item = "movie:603"
	for _, readd := range []string{"", "before delete", "after absence"} {
		t.Run("readd "+readd, func(t *testing.T) {
			store, repo, conn := favoriteImportFixture(t)
			titles := &requestTitles{}
			add := func() {
				if _, err := store.AddToWatchlist(t.Context(), conn.ProfileID, item); err != nil {
					t.Fatal(err)
				}
				titles.open = true
			}
			add()
			wrapped := &readdingWatchlist{UserStore: store}
			switch readd {
			case "before delete":
				titles.afterWithdrawal = func() {
					if _, err := store.RemoveFromWatchlist(t.Context(), conn.ProfileID, item); err != nil {
						t.Fatal(err)
					}
					add()
				}
			case "after absence":
				wrapped.afterAbsent = add
			}
			service := NewService(repo, NewRegistry())
			service.SetWatchlistTitles(titles)
			if err := service.removeLibraryWatchlistItem(t.Context(), wrapped, conn, service.watchlistBinding(), item); err != nil {
				t.Fatal(err)
			}
			listed, err := store.InWatchlist(t.Context(), conn.ProfileID, item)
			if want := readd != ""; err != nil || listed != want || titles.open != want {
				t.Fatalf("listed=%v, request open=%v, err=%v, want both %v", listed, titles.open, err, want)
			}
		})
	}
}
