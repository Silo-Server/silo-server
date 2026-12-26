package userstore

import "context"

// CollectionSourcePosition resumes a picker in exact-ID match, name, ID
// order. The store folds the saved name under the same collation as the row.
type CollectionSourcePosition struct {
	ID, Name string
}

// OwnedCollectionSources lists only collections created by this profile,
// including ones it shares. A source picker needs the name, type, ID, creator
// and Smart rules, never a sync URL, credentials or other profiles' lists.
type OwnedCollectionSources interface {
	ListOwnedCollectionSources(ctx context.Context, profileID, search string, after CollectionSourcePosition, limit int) ([]Collection, error)
}
