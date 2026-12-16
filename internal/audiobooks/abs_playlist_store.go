package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
)

// ABSPlaylistStore implements abs.PlaylistStore against the canonical
// user_personal_collections + user_personal_collection_items tables
// (migration 156). ABS playlists live in user_personal_collections with
// collection_type = 'playlist' and native = false; their entries are rows in
// user_personal_collection_items where sub_item_id is the ABS episode_id
// (empty string for whole-book entries), ordered by position.
//
// abs.Playlist.LibraryID maps to abs_library_id. profile_id is a text column
// (NOT NULL DEFAULT ”) in the canonical schema, so the empty string stands
// in for an account without profiles.
type ABSPlaylistStore struct {
	Pool *pgxpool.Pool
}

var _ abs.PlaylistStore = (*ABSPlaylistStore)(nil)

// absCollectionTypePlaylist is the discriminator value for ABS
// playlists in the canonical user_personal_collections table.
const absCollectionTypePlaylist = "playlist"

const absPlaylistColumns = `id, user_id, profile_id, COALESCE(abs_library_id, 0), name, description, created_at, updated_at`

func scanABSPlaylist(row pgx.Row) (abs.Playlist, error) {
	var p abs.Playlist
	var uid int
	if err := row.Scan(&p.ID, &uid, &p.ProfileID, &p.LibraryID, &p.Name, &p.Description, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return abs.Playlist{}, err
	}
	p.UserID = strconv.Itoa(uid)
	return p, nil
}

func (s *ABSPlaylistStore) ListUserPlaylists(ctx context.Context, userID, profileID string) ([]abs.Playlist, error) {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return nil, fmt.Errorf("abs_playlist_store: invalid user id %q: %w", userID, err)
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT `+absPlaylistColumns+`
		FROM user_personal_collections
		WHERE collection_type = $3 AND NOT native
		  AND user_id = $1
		  AND profile_id = $2
		ORDER BY created_at, id`,
		uid, profileID, absCollectionTypePlaylist,
	)
	if err != nil {
		return nil, fmt.Errorf("abs_playlist_store: list: %w", err)
	}
	defer rows.Close()
	out := make([]abs.Playlist, 0)
	for rows.Next() {
		p, err := scanABSPlaylist(rows)
		if err != nil {
			return nil, fmt.Errorf("abs_playlist_store: list scan: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("abs_playlist_store: list rows: %w", err)
	}
	return out, nil
}

func (s *ABSPlaylistStore) GetPlaylist(ctx context.Context, id string) (abs.Playlist, error) {
	p, err := scanABSPlaylist(s.Pool.QueryRow(ctx, `
		SELECT `+absPlaylistColumns+`
		FROM user_personal_collections
		WHERE id = $1 AND collection_type = $2 AND NOT native`,
		id, absCollectionTypePlaylist,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return abs.Playlist{}, abs.ErrNotFound
	}
	if err != nil {
		return abs.Playlist{}, fmt.Errorf("abs_playlist_store: get: %w", err)
	}
	return p, nil
}

func (s *ABSPlaylistStore) CreatePlaylist(ctx context.Context, p abs.Playlist) error {
	uid, err := strconv.Atoi(p.UserID)
	if err != nil {
		return fmt.Errorf("abs_playlist_store: invalid user id %q: %w", p.UserID, err)
	}
	var libraryID *int64
	if p.LibraryID > 0 {
		libraryID = &p.LibraryID
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("abs_playlist_store: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // a no-op after Commit
	if _, err := tx.Exec(ctx, `
		INSERT INTO user_personal_collections
		    (id, user_id, profile_id, creator_profile_id, name, description,
		     collection_type, is_shared, query_definition, abs_library_id, created_at, updated_at)
		VALUES ($1, $2, $3, $3, $4, $5, $6, FALSE, '{}'::jsonb, $7, now(), now())`,
		p.ID, uid, p.ProfileID, p.Name, p.Description, absCollectionTypePlaylist, libraryID,
	); err != nil {
		return fmt.Errorf("abs_playlist_store: create: %w", err)
	}
	items, episodes := splitPlaylistEntries(p.Items)
	if err := appendCollectionEntries(ctx, tx, p.ID, absCollectionTypePlaylist, items, episodes); err != nil {
		return fmt.Errorf("abs_playlist_store: create items: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("abs_playlist_store: commit: %w", err)
	}
	return nil
}

func (s *ABSPlaylistStore) UpdatePlaylist(ctx context.Context, p abs.Playlist) error {
	if _, err := s.Pool.Exec(ctx, `
		UPDATE user_personal_collections
		   SET name = $2, description = $3, updated_at = now()
		 WHERE id = $1 AND collection_type = $4 AND NOT native`,
		p.ID, p.Name, p.Description, absCollectionTypePlaylist,
	); err != nil {
		return fmt.Errorf("abs_playlist_store: update: %w", err)
	}
	return nil
}

func (s *ABSPlaylistStore) DeletePlaylist(ctx context.Context, id string) error {
	return deleteABSCollectionRow(ctx, s.Pool, id, absCollectionTypePlaylist)
}

func (s *ABSPlaylistStore) ListPlaylistItems(ctx context.Context, playlistID string) ([]abs.PlaylistItem, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT media_item_id, sub_item_id, position, added_at
		FROM user_personal_collection_items
		WHERE collection_id = $1
		ORDER BY position ASC, added_at ASC, media_item_id ASC, sub_item_id ASC`,
		playlistID,
	)
	if err != nil {
		return nil, fmt.Errorf("abs_playlist_store: list-items: %w", err)
	}
	defer rows.Close()
	out := make([]abs.PlaylistItem, 0)
	for rows.Next() {
		var it abs.PlaylistItem
		if err := rows.Scan(&it.LibraryItemID, &it.EpisodeID, &it.Position, &it.AddedAt); err != nil {
			return nil, fmt.Errorf("abs_playlist_store: list-items scan: %w", err)
		}
		it.PlaylistID = playlistID
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("abs_playlist_store: list-items rows: %w", err)
	}
	return out, nil
}

// AddPlaylistItems appends without bumping updated_at: Audiobookshelf's
// lastUpdate does not move when entries are added or removed.
func (s *ABSPlaylistStore) AddPlaylistItems(ctx context.Context, playlistID string, entries []abs.PlaylistEntry) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("abs_playlist_store: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // a no-op after Commit
	items, episodes := splitPlaylistEntries(entries)
	if err := appendCollectionEntries(ctx, tx, playlistID, absCollectionTypePlaylist, items, episodes); err != nil {
		return fmt.Errorf("abs_playlist_store: add-items: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("abs_playlist_store: commit: %w", err)
	}
	return nil
}

func (s *ABSPlaylistStore) RemovePlaylistItem(ctx context.Context, playlistID, libraryItemID, episodeID string) error {
	if _, err := s.Pool.Exec(ctx,
		`DELETE FROM user_personal_collection_items
		 WHERE collection_id = $1 AND media_item_id = $2 AND sub_item_id = $3`,
		playlistID, libraryItemID, episodeID,
	); err != nil {
		return fmt.Errorf("abs_playlist_store: remove-item: %w", err)
	}
	return nil
}

func (s *ABSPlaylistStore) ReorderPlaylistItems(ctx context.Context, playlistID string, entries []abs.PlaylistEntry) (bool, error) {
	items, episodes := splitPlaylistEntries(entries)
	return reorderCollectionEntries(ctx, s.Pool, playlistID, absCollectionTypePlaylist, items, episodes, false)
}

func splitPlaylistEntries(entries []abs.PlaylistEntry) (items, episodes []string) {
	items = make([]string, len(entries))
	episodes = make([]string, len(entries))
	for i, e := range entries {
		items[i] = e.LibraryItemID
		episodes[i] = e.EpisodeID
	}
	return items, episodes
}
