package abs

import (
	"context"
	"time"
)

// BookmarkStore is the narrow slice of the abs_bookmarks table the
// bookmarks handlers need. Implemented by ABSBookmarkStore in
// internal/audiobooks/abs_bookmark_store.go. A bookmark is keyed by
// (user, profile, item, time); times match exactly, as real ABS compares
// them with ==.
type BookmarkStore interface {
	// ListForUser returns every bookmark of (user, profile), oldest first.
	// Returns an empty slice (never nil) when none exist.
	ListForUser(ctx context.Context, userID, profileID string) ([]Bookmark, error)
	// Upsert inserts a bookmark or updates the title at the exact
	// (user, profile, item, time) tuple. ID and CreatedAt are kept on
	// update. Returns the resulting row.
	Upsert(ctx context.Context, userID, profileID, itemID string, timeSeconds float64, title string) (Bookmark, error)
	// Update sets the title of the bookmark at (user, profile, item, time)
	// and returns it, or ErrNotFound when there is none.
	Update(ctx context.Context, userID, profileID, itemID string, timeSeconds float64, title string) (Bookmark, error)
	// Delete removes the bookmark at (user, profile, item, time) and
	// returns it, or ErrNotFound when there is none.
	Delete(ctx context.Context, userID, profileID, itemID string, timeSeconds float64) (Bookmark, error)
	// CountByUser returns a map of library_item_id -> bookmark count
	// for the given (user, profile). Empty map (never nil) when none.
	// Used by the smart-collection items evaluator to hydrate the
	// `bookmark_count` personalized rule in one SQL pass.
	CountByUser(ctx context.Context, userID, profileID string) (map[string]int, error)
}

// Bookmark is the in-memory representation of an abs_bookmarks row as
// the handlers use it.
type Bookmark struct {
	ID            string // ULID
	LibraryItemID string
	Time          float64 // fractional seconds
	Title         string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// absBookmark is real ABS's bookmark object (AudioBookmarkObject): no ID, and
// createdAt in JS-epoch milliseconds.
type absBookmark struct {
	LibraryItemID string  `json:"libraryItemId"`
	Time          float64 `json:"time"`
	Title         string  `json:"title"`
	CreatedAt     int64   `json:"createdAt"`
}

// bookmarkToABS shapes a Bookmark into the ABS wire format.
func bookmarkToABS(b Bookmark) absBookmark {
	return absBookmark{
		LibraryItemID: b.LibraryItemID,
		Time:          b.Time,
		Title:         b.Title,
		CreatedAt:     b.CreatedAt.UnixMilli(),
	}
}
