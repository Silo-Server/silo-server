package abs

import (
	"context"
	"errors"
	"time"
)

// ErrItemAlreadyShared: the book already has a share.
var ErrItemAlreadyShared = errors.New("item is already shared")

// ShareSessionTTL is how long a listener's share session lasts without a
// request, as Audiobookshelf's closeStaleOpenShareSessions (a day).
const ShareSessionTTL = 24 * time.Hour

// ShareStore persists Audiobookshelf media item shares
// (abs_media_item_shares) and the sessions of their listeners
// (abs_media_item_share_sessions). Expired shares and stale sessions are
// never returned: Audiobookshelf drops a share when it expires and a session
// a day after its last use.
type ShareStore interface {
	// CreateShare inserts s. It returns ErrItemAlreadyShared when the book
	// has a share and ErrSlugInUse when the slug is taken.
	CreateShare(ctx context.Context, s MediaItemShare) error
	// GetShare and GetShareBySlug return ErrNotFound when no live share
	// matches.
	GetShare(ctx context.Context, id string) (MediaItemShare, error)
	GetShareBySlug(ctx context.Context, slug string) (MediaItemShare, error)
	// SharesForItems returns the live share of each of the books that has
	// one, keyed by content ID.
	SharesForItems(ctx context.Context, contentIDs []string) (map[string]MediaItemShare, error)
	// DeleteShare removes a share and its sessions, reporting whether it
	// existed.
	DeleteShare(ctx context.Context, id string) (bool, error)
	// PutShareSession creates or replaces the session s.ID: a cookie names
	// one session, on one share at a time.
	PutShareSession(ctx context.Context, s ShareSession) error
	// GetShareSession returns ErrNotFound when the session is absent or
	// stale.
	GetShareSession(ctx context.Context, id string) (ShareSession, error)
	// UpdateShareSessionTime records the listener's position.
	UpdateShareSessionTime(ctx context.Context, id string, currentTime float64) error
}

// MediaItemShare mirrors an abs_media_item_shares row.
type MediaItemShare struct {
	ID            string
	Slug          string
	MediaItemID   string
	MediaItemType string
	// UserID and ProfileID are the administrator who shared the book; the
	// share serves what they may read.
	UserID         string
	ProfileID      string
	IsDownloadable bool
	ExpiresAt      *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// OpenShareSession pairs an active public share listener session with its
// live share for GET /api/sessions/open.
type OpenShareSession struct {
	Session ShareSession
	Share   MediaItemShare
}

// OpenShareSessionStore is an optional extension of ShareStore that lists
// active share listener sessions across all live shares.
type OpenShareSessionStore interface {
	ListOpenShareSessions(ctx context.Context) ([]OpenShareSession, error)
}

// ShareSession mirrors an abs_media_item_share_sessions row: the playback
// session of one listener (the share_session_id cookie) on one share.
type ShareSession struct {
	ID          string
	ShareID     string
	CurrentTime float64
	StartTime   float64
	// Duration is the book's length when the session started; a recorded
	// position never passes it.
	Duration  float64
	IPAddress string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// absDate is a time as Sequelize serializes a DATE: ISO 8601 in UTC with
// milliseconds.
func absDate(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// mediaItemShareJSON is MediaItemShare.toJSONForClient, which is also what
// ShareManager.findByMediaItemId hands items for include=share.
type mediaItemShareJSON struct {
	ID             string  `json:"id"`
	MediaItemID    string  `json:"mediaItemId"`
	MediaItemType  string  `json:"mediaItemType"`
	Slug           string  `json:"slug"`
	ExpiresAt      *string `json:"expiresAt"`
	CreatedAt      string  `json:"createdAt"`
	UpdatedAt      string  `json:"updatedAt"`
	IsDownloadable bool    `json:"isDownloadable"`
}

func mediaItemShareToJSON(s MediaItemShare) mediaItemShareJSON {
	out := mediaItemShareJSON{
		ID:             s.ID,
		MediaItemID:    s.MediaItemID,
		MediaItemType:  s.MediaItemType,
		Slug:           s.Slug,
		CreatedAt:      absDate(s.CreatedAt),
		UpdatedAt:      absDate(s.UpdatedAt),
		IsDownloadable: s.IsDownloadable,
	}
	if s.ExpiresAt != nil {
		e := absDate(*s.ExpiresAt)
		out.ExpiresAt = &e
	}
	return out
}
