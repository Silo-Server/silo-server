package userstore

import "context"

// CollectionItemsPatcher incrementally adds and removes items on a manual
// personal collection in one transaction.
type CollectionItemsPatcher interface { //nolint:iface // implemented by both stores, asserted by the personal collection batch patch
	// PatchCollectionItems deletes removeIDs and appends missing addIDs (in
	// requested order after existing members) inside one transaction locked on
	// the collection row. Returns the counts of newly added and removed rows,
	// or ErrCollectionNotFound when the collection does not exist.
	PatchCollectionItems(ctx context.Context, collectionID string, addIDs, removeIDs []string) (addedCount, removedCount int, err error)
}
