package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
)

// ABSRSSFeedStore persists Audiobookshelf RSS feeds (abs_rss_feeds). A row
// exists while its feed is open; closing deletes it.
type ABSRSSFeedStore struct {
	Pool *pgxpool.Pool
}

var _ abs.RSSFeedStore = (*ABSRSSFeedStore)(nil)

const rssFeedColumns = `id, user_id, profile_id, entity_type, entity_id, collection_user_id, slug,
	server_address, title, description, prevent_indexing, owner_name, owner_email, created_at, updated_at`

func scanRSSFeed(row pgx.Row) (abs.RSSFeed, error) {
	var f abs.RSSFeed
	var uid int
	var profile *string
	var collectionUser *int
	if err := row.Scan(&f.ID, &uid, &profile, &f.EntityType, &f.EntityID, &collectionUser, &f.Slug,
		&f.ServerAddress, &f.Title, &f.Description, &f.PreventIndexing, &f.OwnerName, &f.OwnerEmail,
		&f.CreatedAt, &f.UpdatedAt); err != nil {
		return abs.RSSFeed{}, err
	}
	f.UserID = strconv.Itoa(uid)
	if profile != nil {
		f.ProfileID = *profile
	}
	if collectionUser != nil {
		f.CollectionUserID = strconv.Itoa(*collectionUser)
	}
	return f, nil
}

func (s *ABSRSSFeedStore) queryFeeds(ctx context.Context, sql string, args ...any) ([]abs.RSSFeed, error) {
	rows, err := s.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]abs.RSSFeed, 0)
	for rows.Next() {
		f, err := scanRSSFeed(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListFeeds returns every feed, oldest first.
func (s *ABSRSSFeedStore) ListFeeds(ctx context.Context) ([]abs.RSSFeed, error) {
	out, err := s.queryFeeds(ctx, `SELECT `+rssFeedColumns+` FROM abs_rss_feeds ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("abs_rss_feed_store: list: %w", err)
	}
	return out, nil
}

func (s *ABSRSSFeedStore) GetFeed(ctx context.Context, id string) (abs.RSSFeed, error) {
	return s.getFeed(ctx, `id = $1`, id)
}

func (s *ABSRSSFeedStore) GetFeedBySlug(ctx context.Context, slug string) (abs.RSSFeed, error) {
	return s.getFeed(ctx, `slug = $1`, slug)
}

func (s *ABSRSSFeedStore) getFeed(ctx context.Context, where, arg string) (abs.RSSFeed, error) {
	f, err := scanRSSFeed(s.Pool.QueryRow(ctx, `SELECT `+rssFeedColumns+` FROM abs_rss_feeds WHERE `+where, arg))
	if errors.Is(err, pgx.ErrNoRows) {
		return abs.RSSFeed{}, abs.ErrNotFound
	}
	if err != nil {
		return abs.RSSFeed{}, fmt.Errorf("abs_rss_feed_store: get: %w", err)
	}
	return f, nil
}

// FeedsForEntities returns the oldest feed of each entity that has one.
func (s *ABSRSSFeedStore) FeedsForEntities(ctx context.Context, entityType string, entityIDs []string) (map[string]abs.RSSFeed, error) {
	out := map[string]abs.RSSFeed{}
	if len(entityIDs) == 0 {
		return out, nil
	}
	feeds, err := s.queryFeeds(ctx, `
		SELECT DISTINCT ON (entity_id) `+rssFeedColumns+`
		  FROM abs_rss_feeds
		 WHERE entity_type = $1 AND entity_id = ANY($2)
		 ORDER BY entity_id, created_at, id`, entityType, entityIDs)
	if err != nil {
		return nil, fmt.Errorf("abs_rss_feed_store: entity feeds: %w", err)
	}
	for _, f := range feeds {
		out[f.EntityID] = f
	}
	return out, nil
}

// CreateFeed inserts f; a taken slug is abs.ErrSlugInUse.
func (s *ABSRSSFeedStore) CreateFeed(ctx context.Context, f abs.RSSFeed) error {
	uid, err := strconv.Atoi(f.UserID)
	if err != nil {
		return fmt.Errorf("abs_rss_feed_store: invalid user id %q: %w", f.UserID, err)
	}
	var libraryItem, collection *string
	var collectionUser *int
	switch f.EntityType {
	case abs.FeedEntityLibraryItem:
		libraryItem = &f.EntityID
	case abs.FeedEntityCollection:
		cu, err := strconv.Atoi(f.CollectionUserID)
		if err != nil {
			return fmt.Errorf("abs_rss_feed_store: invalid collection user id %q: %w", f.CollectionUserID, err)
		}
		collection, collectionUser = &f.EntityID, &cu
	}
	_, err = s.Pool.Exec(ctx, `
		INSERT INTO abs_rss_feeds (id, user_id, profile_id, entity_type, entity_id, library_item_id,
		       collection_user_id, collection_id, slug, server_address, title, description,
		       prevent_indexing, owner_name, owner_email)
		VALUES ($1, $2, $3::uuid, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
		f.ID, uid, profileArg(f.ProfileID), f.EntityType, f.EntityID, libraryItem,
		collectionUser, collection, f.Slug, f.ServerAddress, f.Title, f.Description,
		f.PreventIndexing, f.OwnerName, f.OwnerEmail)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return abs.ErrSlugInUse
	}
	if err != nil {
		return fmt.Errorf("abs_rss_feed_store: create: %w", err)
	}
	return nil
}

// DeleteFeed removes the feed and reports whether it existed.
func (s *ABSRSSFeedStore) DeleteFeed(ctx context.Context, id string) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM abs_rss_feeds WHERE id = $1`, id)
	if err != nil {
		return false, fmt.Errorf("abs_rss_feed_store: delete: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
