package userstore

import "context"

// CollectionItemsAppender adds several titles to a manual collection in one
// write.
type CollectionItemsAppender interface { //nolint:iface // implemented by both stores, asserted by the collection batch add
	// AppendCollectionItems adds each of mediaItemIDs the collection does not
	// hold yet after its last title, in the order given, in one transaction,
	// and returns the ids it added in that order. A title it already holds
	// keeps its position and added time, as AddCollectionItem keeps it.
	// ErrCollectionNotFound when the collection does not exist.
	AppendCollectionItems(ctx context.Context, collectionID string, mediaItemIDs []string) ([]string, error)
}

// CollectionSortPreferenceLister reads every collection sort preference one
// profile saved.
type CollectionSortPreferenceLister interface { //nolint:iface // implemented by both stores, asserted by the sort preference list
	// ListCollectionSortPreferences returns profileID's preferences ordered by
	// collection kind, then collection id. It does not check that the
	// collections still exist or that the profile may still open them.
	ListCollectionSortPreferences(ctx context.Context, profileID string) ([]CollectionSortPreference, error)
}
