package catalog

import "time"

// CatalogSource identifies the catalog surface or exact source a request targets.
type CatalogSource string

const (
	CatalogSourceQuery             CatalogSource = "query"
	CatalogSourceSection           CatalogSource = "section"
	CatalogSourceLibraryCollection CatalogSource = "library_collection"
	CatalogSourceUserCollection    CatalogSource = "user_collection"
	CatalogSourceFavorites         CatalogSource = "favorites"
	CatalogSourceWatchlist         CatalogSource = "watchlist"
	CatalogSourceHistory           CatalogSource = "history"
	CatalogSourcePerson            CatalogSource = "person"
)

// CatalogRequest is the normalized request shape shared by catalog parsing and resolution.
type CatalogRequest struct {
	Source         CatalogSource
	Scope          string
	SectionID      string
	LibraryID      int
	CollectionID   string
	PersonID       int64
	NamePrefix     string
	SearchQuery    string
	Query          QueryDefinition
	Limit          int
	Offset         int
	CursorPaging   bool
	GroupByWork    bool
	After          *QueryCursor
	Seek           *int
	UseSourceOrder bool
	SkipTotal      bool
	// SnapshotAt freezes the result set to items created at or before this
	// timestamp, preventing offset-based pagination drift when new items are
	// added during a scan.  Nil means the server will generate a snapshot.
	SnapshotAt *time.Time
	// ResolvedSort freezes saved/default sort resolution the same way SnapshotAt
	// freezes the result set. A caller that pages a single logical request
	// (grouped browse) sets it from the first page's EffectiveSort so a
	// preference edited mid-pagination cannot order later pages differently than
	// the order already advertised to the client. Nil resolves normally.
	ResolvedSort *QuerySort
	// SearchMediaScope, when set, replaces Query.MediaScope for a text search
	// on the query source. It carries search-only scopes such as
	// MediaScopeVideoWithEpisodes, whose item types span media items and the
	// episode catalog; Query.MediaScope then holds the scope every other read
	// of the request uses.
	SearchMediaScope string
	// SearchSessionAccount is the account whose search sessions hold this
	// request's ranking (CatalogSearchRequest.SessionAccount); zero uses
	// Access.UserID. An administrator's read of another account's profile
	// sets the administrator, so it never evicts that account's sessions.
	SearchSessionAccount int
	// SkipWatchlistPromotion keeps a watchlist-source read from promoting the
	// profile's watchlist title entries first (WatchlistPromoter), so it lists
	// the stored library watchlist and writes nothing. An administrator's
	// read of another account's profile sets it.
	SkipWatchlistPromotion bool
	// rowSource, when set, holds the members of a custom filter or genre row
	// whose own sort is hidden; Query then carries only the listing's sort.
	rowSource *CustomRowQuery
	// collectionViewer, when set, is the viewer's own access, for a collection
	// row whose access was narrowed to the libraries the row shows.
	collectionViewer *AccessFilter
}

// collectionAccess is the access that decides whether the viewer may see the
// request's collection: access, unless a row narrowed it.
func (req CatalogRequest) collectionAccess(access AccessFilter) AccessFilter {
	if req.collectionViewer != nil {
		return *req.collectionViewer
	}
	return access
}
