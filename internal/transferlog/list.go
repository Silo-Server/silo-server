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
	// Pace is how fast the file was sent compared with how fast it plays: 1 is
	// the speed of watching it. Nil when that is unknown.
	Pace *float64
	// AtPlaybackSpeed reports a transfer that ran for minutes at about the
	// speed the file plays, as streaming does.
	AtPlaybackSpeed bool
}

// Query selects transfers, newest first.
type Query struct {
	// UserID limits the list to one account; 0 is every account.
	UserID int
	// Active limits the list to transfers that have not ended.
	Active bool
	// AtPlaybackSpeed limits the list to transfers sent at about the speed the
	// file plays.
	AtPlaybackSpeed bool
	// From and To limit the list to transfers that started in [From, To); a
	// zero time leaves that side open.
	From, To time.Time
	// After continues past this transfer; the zero Position starts at the newest.
	After Position
	Limit int
}

// Position is a transfer's place in the list.
type Position struct {
	StartedAt time.Time `json:"s"`
	ID        int64     `json:"i"`
}

// Store reads the record.
type Store struct{ pool *pgxpool.Pool }

// NewStore returns a Store over pool.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// paceSQL compares the time the file took to send with the time that much of it
// plays for.
const paceSQL = `CASE WHEN f.duration > 0 AND m.file_size > 0 AND m.last_byte_at >= m.started_at + interval '1 second'
	THEN m.bytes_sent::float8 / m.file_size * f.duration / extract(epoch FROM m.last_byte_at - m.started_at)::float8 END`

// List returns up to q.Limit transfers.
func (s *Store) List(ctx context.Context, q Query) ([]Transfer, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT m.id, m.user_id, COALESCE(u.username, ''), m.profile_id, m.media_file_id, m.content_id, m.episode_id,
			COALESCE(NULLIF(e.title, ''), i.title, ''), CASE WHEN e.content_id IS NULL THEN '' ELSE COALESCE(i.title, '') END,
			m.file_size, m.route, m.node_id, m.client_ip, m.client_name, m.client_version, m.user_agent, m.device_id,
			m.bytes_sent, m.request_count, m.open_requests, m.started_at, m.last_byte_at, s.ended_at,
			p.pace, s.at_playback_speed
		FROM media_transfers m
		JOIN users u ON u.id = m.user_id
		LEFT JOIN episodes e ON e.content_id = NULLIF(m.episode_id, '')
		LEFT JOIN media_items i ON i.content_id = COALESCE(e.series_id, NULLIF(m.content_id, ''))
		LEFT JOIN media_files f ON f.id = m.media_file_id
		CROSS JOIN LATERAL (SELECT `+paceSQL+` AS pace) p
		-- A row stays open for a client that resumes; one that has the whole file has nothing to resume.
		CROSS JOIN LATERAL (SELECT CASE WHEN m.ended_at IS NULL AND m.open_requests = 0 AND m.file_size > 0 AND m.bytes_sent >= m.file_size
				THEN m.last_byte_at ELSE m.ended_at END AS ended_at, COALESCE(p.pace BETWEEN 0.5 AND 2 AND m.last_byte_at >= m.started_at + interval '5 minutes', false) AS at_playback_speed) s
		WHERE ($1 = 0 OR m.user_id = $1) AND (NOT $2 OR s.ended_at IS NULL) AND ($3::bigint = 0 OR (m.started_at, m.id) < ($4::timestamptz, $3::bigint))
			AND ($6::timestamptz IS NULL OR m.started_at >= $6) AND ($7::timestamptz IS NULL OR m.started_at < $7) AND (NOT $8 OR s.at_playback_speed)
		ORDER BY m.started_at DESC, m.id DESC LIMIT $5`, q.UserID, q.Active, q.After.ID, q.After.StartedAt, q.Limit,
		optionalTime(q.From), optionalTime(q.To), q.AtPlaybackSpeed)
	if err != nil {
		return nil, fmt.Errorf("list media transfers: %w", err)
	}
	transfers, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Transfer])
	if err != nil {
		return nil, fmt.Errorf("list media transfers: %w", err)
	}
	return transfers, nil
}

func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
