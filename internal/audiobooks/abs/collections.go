package abs

import (
	"context"
	"strings"
	"time"

	"golang.org/x/net/html"
)

// CollectionStore is the narrow slice of user_personal_collections
// (collection_type='manual', native=false) and user_personal_collection_items
// (sub_item_id=”) the collections handlers need. Implemented by
// ABSCollectionStore in internal/audiobooks/abs_collection_store.go.
//
// Collections follow Audiobookshelf: each belongs to one library and every
// reader of that library sees it. The row still records who created it.
type CollectionStore interface {
	// ListVisibleCollections returns every collection the principal may see:
	// the shared (library-wide) ones and its own private ones, oldest first.
	// Empty slice (never nil) when none.
	ListVisibleCollections(ctx context.Context, userID, profileID string) ([]Collection, error)
	// GetCollection fetches by ID without a visibility check (caller
	// authorizes). Returns ErrNotFound when absent.
	GetCollection(ctx context.Context, id string) (Collection, error)
	// CreateCollection inserts c and its c.Books, in that order, in one
	// transaction. ID must be set by the caller (ULID).
	CreateCollection(ctx context.Context, c Collection) error
	// UpdateCollection writes name and description and bumps updated_at.
	UpdateCollection(ctx context.Context, c Collection) error
	// DeleteCollection removes the collection and its items. Returns nil
	// even if no row matched.
	DeleteCollection(ctx context.Context, id string) error
	// ListCollectionItems returns items in collection order. Empty slice
	// (never nil) when none.
	ListCollectionItems(ctx context.Context, collectionID string) ([]CollectionItem, error)
	// AddCollectionItems appends the books not yet in the collection, in the
	// order given.
	AddCollectionItems(ctx context.Context, collectionID string, libraryItemIDs []string) error
	// RemoveCollectionItems removes the given books; absent ones are ignored.
	RemoveCollectionItems(ctx context.Context, collectionID string, libraryItemIDs []string) error
	// ReorderCollectionItems orders the collection's books as libraryItemIDs
	// lists them (Audiobookshelf's rule: a book the list leaves out sorts
	// first) and bumps updated_at when the order changed. It reports whether
	// it did.
	ReorderCollectionItems(ctx context.Context, collectionID string, libraryItemIDs []string) (bool, error)
}

// Collection is the in-memory representation of an Audiobookshelf
// collection row in user_personal_collections.
type Collection struct {
	ID        string
	UserID    string
	ProfileID string
	// LibraryID is the collection's audiobook library; 0 for a row written
	// before collections recorded one, which every library lists.
	LibraryID   int64
	Name        string
	Description string
	// IsPublic marks a collection every reader of its library sees. Every
	// collection created through this API is public, as in Audiobookshelf;
	// a private one is a row from before, which only its creator sees.
	IsPublic  bool
	CreatedAt time.Time
	UpdatedAt time.Time
	// Books are the library item IDs CreateCollection inserts with the row.
	Books []string
}

// CollectionItem is the in-memory representation of a
// user_personal_collection_items row scoped to a manual collection
// (sub_item_id=”).
type CollectionItem struct {
	CollectionID  string
	LibraryItemID string
	AddedAt       time.Time
}

// absCollection is Audiobookshelf's Collection.toOldJSONExpanded: books are
// expanded library items and timestamps epoch milliseconds.
type absCollection struct {
	ID          string           `json:"id"`
	LibraryID   string           `json:"libraryId"`
	Name        string           `json:"name"`
	Description *string          `json:"description"`
	Books       []map[string]any `json:"books"`
	LastUpdate  int64            `json:"lastUpdate"`
	CreatedAt   int64            `json:"createdAt"`
	// RSSFeed is the collection's feed (Feed.toOldJSON) for include=rssfeed,
	// left out when it has none.
	RSSFeed *rssFeedJSON `json:"rssFeed,omitempty"`
}

func collectionToABS(c Collection, libraryID string, books []map[string]any) *absCollection {
	if books == nil {
		books = []map[string]any{}
	}
	return &absCollection{
		ID:          c.ID,
		LibraryID:   libraryID,
		Name:        c.Name,
		Description: optionalText(c.Description),
		Books:       books,
		LastUpdate:  c.UpdatedAt.UnixMilli(),
		CreatedAt:   c.CreatedAt.UnixMilli(),
	}
}

// optionalText is a text field Audiobookshelf stores as null when unset.
func optionalText(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// stripAllTags removes HTML tags from a name the way Audiobookshelf's
// htmlSanitizer.stripAllTags does: tags are dropped, the text between them is
// kept with entities decoded, and the content of script-like elements is
// discarded.
func stripAllTags(s string) string {
	if !strings.ContainsAny(s, "<&") {
		return s
	}
	var b strings.Builder
	z := html.NewTokenizer(strings.NewReader(s))
	skip := 0
	for {
		switch z.Next() {
		case html.ErrorToken:
			return b.String()
		case html.TextToken:
			if skip == 0 {
				b.Write(z.Text())
			}
		case html.StartTagToken:
			if name, _ := z.TagName(); discardedTagContent(string(name)) {
				skip++
			}
		case html.EndTagToken:
			if name, _ := z.TagName(); discardedTagContent(string(name)) && skip > 0 {
				skip--
			}
		}
	}
}

// discardedTagContent names the elements whose text sanitize-html drops
// along with the tag.
func discardedTagContent(tag string) bool {
	switch tag {
	case "script", "style", "textarea", "option", "noscript":
		return true
	}
	return false
}
