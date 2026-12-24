package transferlog

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Transfer is one recorded transfer: an account sending itself one file over
// one route, however many requests it took.
type Transfer struct {
	ID            int64
	UserID        int
	Username      string
	ProfileID     string
	MediaFileID   int
	ContentID     string
	EpisodeID     string
	Title         string
	SeriesTitle   string
	FileSize      int64
	Route         string
	NodeID        string
	ClientIP      string
	ClientName    string
	ClientVersion string
	UserAgent     string
	DeviceID      string
	BytesSent     int64
	RequestCount  int64
	OpenRequests  int
	StartedAt     time.Time
	LastByteAt    *time.Time
	EndedAt       *time.Time
}

// Query selects transfers, newest first.
type Query struct {
	// UserID limits the list to one account; 0 is every account.
	UserID int
	// Active limits the list to transfers that have not ended.
	Active bool
	// Before continues after the transfer with this ID; 0 starts at the newest.
	Before int64
	Limit  int
}

// Store reads the record.
type Store struct{ pool *pgxpool.Pool }

// NewStore returns a Store over pool.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// List returns up to q.Limit transfers.
func (s *Store) List(ctx context.Context, q Query) ([]Transfer, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT m.id, m.user_id, u.username, m.profile_id, m.media_file_id, m.content_id, m.episode_id,
			COALESCE(NULLIF(e.title, ''), i.title, ''), CASE WHEN e.content_id IS NULL THEN '' ELSE COALESCE(i.title, '') END,
			m.file_size, m.route, m.node_id, m.client_ip, m.client_name, m.client_version, m.user_agent, m.device_id,
			m.bytes_sent, m.request_count, m.open_requests, m.started_at, m.last_byte_at, m.ended_at
		FROM media_transfers m
		JOIN users u ON u.id = m.user_id
		LEFT JOIN episodes e ON e.content_id = NULLIF(m.episode_id, '')
		LEFT JOIN media_items i ON i.content_id = COALESCE(e.series_id, NULLIF(m.content_id, ''))
		WHERE ($1 = 0 OR m.user_id = $1) AND (NOT $2 OR m.ended_at IS NULL) AND ($3 = 0 OR m.id < $3)
		ORDER BY m.id DESC LIMIT $4`, q.UserID, q.Active, q.Before, q.Limit)
	if err != nil {
		return nil, fmt.Errorf("list media transfers: %w", err)
	}
	transfers, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Transfer])
	if err != nil {
		return nil, fmt.Errorf("list media transfers: %w", err)
	}
	return transfers, nil
}
