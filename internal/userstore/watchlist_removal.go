package userstore

import (
	"context"
	"errors"
)

// ErrWatchlistChanged means a reorder and an identically dated replacement
// cannot be distinguished. Leave the current row alone until the caller retries.
var ErrWatchlistChanged = errors.New("watchlist changed during removal")

// WatchlistWithdrawal snapshots request IDs, then checks whether the entry
// changed before canceling them.
type WatchlistWithdrawal func(changed func() (bool, error)) error

// RemoveWatchlistItem only withdraws for the entry that started the removal.
// If the entry was replaced during withdrawal the conditional delete leaves
// its replacement intact, and the caller must skip its final withdrawal.
func RemoveWatchlistItem(ctx context.Context, store UserStore, profileID, itemID string, withdraw WatchlistWithdrawal) (bool, error) {
	entry, err := store.GetWatchlistEntry(ctx, profileID, itemID)
	if err != nil || entry == nil {
		return false, err
	}
	if withdraw != nil {
		changed := func() (bool, error) {
			current, err := store.GetWatchlistEntry(ctx, profileID, itemID)
			return current == nil || current.Version != entry.Version, err
		}
		if err := withdraw(changed); err != nil {
			return false, err
		}
	}
	removed, err := store.RemoveObservedWatchlistEntry(ctx, profileID, itemID, entry.Version)
	if err != nil || removed || entry.ReorderableAt == 0 {
		return removed, err
	}
	// The row's version can change with its order. A new added time proves a
	// replacement, but the same one can mean either a reorder or a fresh
	// import. Never retry the delete against the newer row here.
	current, err := store.GetWatchlistEntry(ctx, profileID, itemID)
	if err != nil || current == nil || current.ReorderableAt != entry.ReorderableAt {
		return false, err
	}
	return false, ErrWatchlistChanged
}
