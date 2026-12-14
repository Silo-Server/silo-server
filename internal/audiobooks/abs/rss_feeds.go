package abs

import (
	"context"
	"errors"
	"time"
)

// Audiobookshelf feed entity types (Feed.entityType).
const (
	FeedEntityLibraryItem = "libraryItem"
	FeedEntityCollection  = "collection"
	FeedEntitySeries      = "series"
)

// ErrSlugInUse: another feed already has the slug.
var ErrSlugInUse = errors.New("slug already in use")

// RSSFeedStore is the storage contract for the abs_rss_feeds table. A feed
// exists while it is open; closing one deletes it, as in Audiobookshelf.
type RSSFeedStore interface {
	// ListFeeds returns every feed, oldest first.
	ListFeeds(ctx context.Context) ([]RSSFeed, error)
	// GetFeed and GetFeedBySlug return ErrNotFound when no feed matches.
	GetFeed(ctx context.Context, id string) (RSSFeed, error)
	GetFeedBySlug(ctx context.Context, slug string) (RSSFeed, error)
	// FeedsForEntities returns, keyed by entity ID, the oldest feed of each of
	// entityIDs of entityType that has one (RssFeedManager.findFeedForEntityId).
	FeedsForEntities(ctx context.Context, entityType string, entityIDs []string) (map[string]RSSFeed, error)
	// CreateFeed inserts f, returning ErrSlugInUse when its slug is taken.
	CreateFeed(ctx context.Context, f RSSFeed) error
	// DeleteFeed removes the feed and reports whether there was one.
	DeleteFeed(ctx context.Context, id string) (bool, error)
}

// RSSFeed mirrors an abs_rss_feeds row: Audiobookshelf's Feed without its
// episodes, which are built from the entity's books on every read.
type RSSFeed struct {
	ID string
	// UserID and ProfileID are the administrator who opened the feed; the
	// public feed serves what they may read.
	UserID    string
	ProfileID string
	// EntityType is one of the FeedEntity* constants; EntityID the book's
	// content ID, the collection ID, or the series ID.
	EntityType string
	EntityID   string
	// CollectionUserID is the account the collection row of a collection
	// feed belongs to (its key is the account and the collection ID).
	CollectionUserID string
	Slug             string
	ServerAddress    string
	// Title and Description are the entity's when the feed was opened, for
	// the minified feed object.
	Title           string
	Description     *string
	PreventIndexing bool
	OwnerName       *string
	OwnerEmail      *string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// feedURL is the feed's root-relative URL, Feed.feedURL.
func (f RSSFeed) feedURL() string { return "/feed/" + f.Slug }

// rssFeedMinifiedJSON is Feed.toOldJSONMinified, the feed object items,
// series, and the open route carry.
type rssFeedMinifiedJSON struct {
	ID         string                  `json:"id"`
	EntityType string                  `json:"entityType"`
	EntityID   string                  `json:"entityId"`
	FeedURL    string                  `json:"feedUrl"`
	Meta       rssFeedMinifiedMetaJSON `json:"meta"`
}

type rssFeedMinifiedMetaJSON struct {
	Title           string  `json:"title"`
	Description     *string `json:"description"`
	PreventIndexing bool    `json:"preventIndexing"`
	OwnerName       *string `json:"ownerName"`
	OwnerEmail      *string `json:"ownerEmail"`
}

func rssFeedMinified(f RSSFeed) rssFeedMinifiedJSON {
	return rssFeedMinifiedJSON{
		ID:         f.ID,
		EntityType: f.EntityType,
		EntityID:   f.EntityID,
		FeedURL:    f.feedURL(),
		Meta: rssFeedMinifiedMetaJSON{
			Title:           f.Title,
			Description:     f.Description,
			PreventIndexing: f.PreventIndexing,
			OwnerName:       f.OwnerName,
			OwnerEmail:      f.OwnerEmail,
		},
	}
}

// rssFeedJSON is Feed.toOldJSON, the full feed object of GET /api/feeds and
// of collections that carry their feed.
type rssFeedJSON struct {
	ID              string              `json:"id"`
	Slug            string              `json:"slug"`
	UserID          string              `json:"userId"`
	EntityType      string              `json:"entityType"`
	EntityID        string              `json:"entityId"`
	EntityUpdatedAt *int64              `json:"entityUpdatedAt"`
	CoverPath       *string             `json:"coverPath"`
	Meta            rssFeedMetaJSON     `json:"meta"`
	ServerAddress   string              `json:"serverAddress"`
	FeedURL         string              `json:"feedUrl"`
	Episodes        []rssFeedEpisodeRow `json:"episodes"`
	CreatedAt       int64               `json:"createdAt"`
	UpdatedAt       int64               `json:"updatedAt"`
}

type rssFeedMetaJSON struct {
	Title           string  `json:"title"`
	Description     *string `json:"description"`
	Author          string  `json:"author"`
	ImageURL        string  `json:"imageUrl"`
	FeedURL         string  `json:"feedUrl"`
	Link            string  `json:"link"`
	Explicit        bool    `json:"explicit"`
	Type            string  `json:"type"`
	Language        *string `json:"language"`
	PreventIndexing bool    `json:"preventIndexing"`
	OwnerName       *string `json:"ownerName"`
	OwnerEmail      *string `json:"ownerEmail"`
}

// rssFeedEpisodeRow is FeedEpisode.getOldEpisode.
type rssFeedEpisodeRow struct {
	ID          string               `json:"id"`
	Title       string               `json:"title"`
	Description string               `json:"description"`
	Enclosure   rssFeedEnclosureJSON `json:"enclosure"`
	PubDate     string               `json:"pubDate"`
	Link        string               `json:"link"`
	Author      string               `json:"author"`
	Explicit    bool                 `json:"explicit"`
	Duration    float64              `json:"duration"`
	Season      *string              `json:"season"`
	Episode     *string              `json:"episode"`
	EpisodeType *string              `json:"episodeType"`
	FullPath    string               `json:"fullPath"`
}

type rssFeedEnclosureJSON struct {
	URL  string `json:"url"`
	Size int64  `json:"size"`
	Type string `json:"type"`
}
