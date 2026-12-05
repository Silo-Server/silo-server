package userstore

import (
	"context"
	"errors"
	"time"
)

// ErrCollectionProfileNotFound means the account has no profile with the
// collection's ProfileID, read in the write's own transaction.
var ErrCollectionProfileNotFound = errors.New("collection profile not found")

// CollectionByRefInput is a personal collection an administrator writes into
// this account for one of its profiles. ExternalRef is the caller's opaque
// name for it: a repeat with the same reference on the same profile replaces
// that collection. Items is the whole-item membership of a manual collection,
// in order; a smart collection has none.
type CollectionByRefInput struct {
	ProfileID      string
	ExternalRef    string
	Name           string
	Description    string
	CollectionType string
	IsShared       bool
	// IncludeInServerCollections is createCollection's flag of the same name.
	IncludeInServerCollections bool
	QueryDefinition            string
	SortConfig                 string
	DisplayQueryDefinition     string
	// PosterURL and PosterThumbhash are the poster the write sets: empty for
	// none, or an image URL or bundled path. A stored poster is written by the
	// caller after the commit instead, with KeepPoster.
	PosterURL       string
	PosterThumbhash string
	// KeepPoster leaves a replaced collection's poster in place, for a
	// caller that stores a new one after the commit; PosterURL is then
	// ignored.
	KeepPoster bool
	Items      []CollectionItemReplacement
}

// CollectionByRefResult names the collection and whether this write created
// it. PreviousPosterURL is the poster a replace dropped, for the caller to
// remove after the commit; PreviousName is the name a replace found, for the
// caller to retitle the rows that follow it.
type CollectionByRefResult struct {
	ID                string
	Created           bool
	PreviousPosterURL string
	PreviousName      string
}

// OwnedCollection is one of the account's native personal collections as
// administration reads it.
type OwnedCollection struct {
	Collection
	ExternalRef string
	// StoredItems counts the titles stored in the collection, whether or not
	// its owner can still see them. A smart collection stores none.
	StoredItems int
	// Created is CreatedAt as a time, the page key.
	Created time.Time
	// ItemIDs lists the stored titles in order; GetOwnedCollection fills it
	// in the same statement as the definition, so both are one version.
	ItemIDs []string
}

// OwnedCollectionsPageKey is the position after which a page continues.
type OwnedCollectionsPageKey struct {
	CreatedAt time.Time `json:"c"`
	ID        string    `json:"i"`
}

// CollectionAdminStore is the optional user-store capability behind the
// administrator's personal collection operations. The PostgreSQL store
// provides it.
type CollectionAdminStore interface { //nolint:iface // implemented by pgstore, asserted by the admin collection handlers
	// UpsertCollectionByRef creates or replaces the collection named by
	// (ProfileID, ExternalRef) and its items in one transaction. A replace
	// keeps the collection's id and clears any import source.
	UpsertCollectionByRef(ctx context.Context, input CollectionByRefInput) (CollectionByRefResult, error)
	// CollectionIDsByExternalRef lists the account's collections with ref,
	// of profileID only when it is set, else on any profile.
	CollectionIDsByExternalRef(ctx context.Context, profileID, ref string) ([]string, error)
	// ListOwnedCollectionsPage lists the account's native personal
	// collections, of profileID only when it is set, by creation time.
	ListOwnedCollectionsPage(ctx context.Context, profileID string, after *OwnedCollectionsPageKey, limit int) ([]OwnedCollection, bool, error)
	// GetOwnedCollection reads one native personal collection of the
	// account with its ItemIDs; ErrCollectionNotFound when there is none.
	GetOwnedCollection(ctx context.Context, id string) (*OwnedCollection, error)
}
