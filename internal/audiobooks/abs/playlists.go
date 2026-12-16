package abs

import (
	"context"
	"time"
)

// PlaylistStore is the narrow slice of user_personal_collections
// (collection_type='playlist', native=false) and
// user_personal_collection_items the playlists handlers need. Implemented by
// ABSPlaylistStore in internal/audiobooks/abs_playlist_store.go.
//
// Playlists follow Audiobookshelf: each belongs to one user (here one
// account profile) and one library.
type PlaylistStore interface {
	// ListUserPlaylists returns the principal's playlists, oldest first.
	ListUserPlaylists(ctx context.Context, userID, profileID string) ([]Playlist, error)
	GetPlaylist(ctx context.Context, id string) (Playlist, error)
	// CreatePlaylist inserts p and its p.Items, in that order, in one
	// transaction.
	CreatePlaylist(ctx context.Context, p Playlist) error
	// UpdatePlaylist writes name and description and bumps updated_at.
	UpdatePlaylist(ctx context.Context, p Playlist) error
	DeletePlaylist(ctx context.Context, id string) error
	// ListPlaylistItems returns entries in playlist order.
	ListPlaylistItems(ctx context.Context, playlistID string) ([]PlaylistItem, error)
	// AddPlaylistItems appends the entries not yet in the playlist, in the
	// order given.
	AddPlaylistItems(ctx context.Context, playlistID string, entries []PlaylistEntry) error
	// RemovePlaylistItem removes one entry; an absent one is ignored.
	RemovePlaylistItem(ctx context.Context, playlistID, libraryItemID, episodeID string) error
	// ReorderPlaylistItems orders the playlist's entries as entries lists
	// them and reports whether a position changed. Audiobookshelf's
	// lastUpdate does not move for a reorder, and neither does updated_at.
	ReorderPlaylistItems(ctx context.Context, playlistID string, entries []PlaylistEntry) (bool, error)
}

// Playlist is the in-memory representation of a user_personal_collections
// row with collection_type='playlist'.
type Playlist struct {
	ID        string
	UserID    string
	ProfileID string
	// LibraryID is the playlist's audiobook library; 0 for a row written
	// before playlists recorded one, which every library lists.
	LibraryID   int64
	Name        string
	Description string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	// Items are the entries CreatePlaylist inserts with the row.
	Items []PlaylistEntry
}

// PlaylistEntry names one playlist entry: a book, or a podcast episode of a
// library item.
type PlaylistEntry struct {
	LibraryItemID string `json:"libraryItemId"`
	EpisodeID     string `json:"episodeId,omitempty"`
}

// PlaylistItem is the in-memory representation of a
// user_personal_collection_items row scoped to a playlist (sub_item_id
// may be non-empty for podcast-episode entries).
type PlaylistItem struct {
	PlaylistID    string
	LibraryItemID string
	EpisodeID     string // empty for audiobook items
	Position      int
	AddedAt       time.Time
}

// absPlaylist is Audiobookshelf's Playlist.toOldJSONExpanded.
type absPlaylist struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	LibraryID   string            `json:"libraryId"`
	UserID      string            `json:"userId"`
	Description *string           `json:"description"`
	LastUpdate  int64             `json:"lastUpdate"`
	CreatedAt   int64             `json:"createdAt"`
	Items       []absPlaylistItem `json:"items"`
}

// absPlaylistItem is one book entry of an expanded playlist.
type absPlaylistItem struct {
	LibraryItemID string         `json:"libraryItemId"`
	LibraryItem   map[string]any `json:"libraryItem"`
}

func playlistToABS(p Playlist, libraryID string, items []absPlaylistItem) *absPlaylist {
	if items == nil {
		items = []absPlaylistItem{}
	}
	return &absPlaylist{
		ID:          p.ID,
		Name:        p.Name,
		LibraryID:   libraryID,
		UserID:      p.UserID,
		Description: optionalText(p.Description),
		LastUpdate:  p.UpdatedAt.UnixMilli(),
		CreatedAt:   p.CreatedAt.UnixMilli(),
		Items:       items,
	}
}
