package userstore

import "time"

// CollectionByRefInput is a personal collection an administrator writes into
// this account for one of its profiles. ExternalRef is the caller's opaque
// name for it: a repeat with the same reference on the same profile replaces
// that collection. Items is the whole-item membership of a manual collection,
// in order; a smart collection has none.
type CollectionByRefInput struct {
	ProfileID              string
	ExternalRef            string
	Name                   string
	Description            string
	CollectionType         string
	IsShared               bool
	QueryDefinition        string
	SortConfig             string
	DisplayQueryDefinition string
	// KeepPoster leaves a replaced collection's poster in place, for a
	// caller that stores a new one after the commit; otherwise the write
	// clears it.
	KeepPoster bool
	Items      []CollectionItemReplacement
}

// CollectionByRefResult names the collection and whether this write created
// it. PreviousPosterURL is the poster a replace cleared, for the caller to
// remove after the commit.
type CollectionByRefResult struct {
	ID                string
	Created           bool
	PreviousPosterURL string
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
}

// OwnedCollectionsPageKey is the position after which a page continues.
type OwnedCollectionsPageKey struct {
	CreatedAt time.Time `json:"c"`
	ID        string    `json:"i"`
}
