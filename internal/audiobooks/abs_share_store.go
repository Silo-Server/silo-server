package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
)

// ABSShareStore persists Audiobookshelf media item shares
// (abs_media_item_shares) and their listener sessions
// (abs_media_item_share_sessions). An expired share and a session idle for
// abs.ShareSessionTTL are treated as gone; writes remove them.
type ABSShareStore struct {
	Pool           *pgxpool.Pool
	lastPrunedUnix atomic.Int64
}

var (
	_ abs.ShareStore            = (*ABSShareStore)(nil)
	_ abs.OpenShareSessionStore = (*ABSShareStore)(nil)
)

const (
	shareColumns  = `id, slug, media_item_id, media_item_type, user_id, profile_id, is_downloadable, expires_at, created_at, updated_at`
	shareLiveCond = `(expires_at IS NULL OR expires_at > now())`
)

func scanShare(row pgx.Row) (abs.MediaItemShare, error) {
	var s abs.MediaItemShare
	var uid int
	var profile *string
	if err := row.Scan(&s.ID, &s.Slug, &s.MediaItemID, &s.MediaItemType, &uid, &profile, &s.IsDownloadable,
		&s.ExpiresAt, &s.CreatedAt, &s.UpdatedAt); err != nil {
		return abs.MediaItemShare{}, err
	}
	s.UserID = strconv.Itoa(uid)
	if profile != nil {
		s.ProfileID = *profile
	}
	return s, nil
}

// CreateShare inserts s after removing expired shares, so an expired share
// never blocks its book or slug.
func (st *ABSShareStore) CreateShare(ctx context.Context, s abs.MediaItemShare) error {
	uid, err := strconv.Atoi(s.UserID)
	if err != nil {
		return fmt.Errorf("abs_share_store: invalid user id %q: %w", s.UserID, err)
	}
	if _, err := st.Pool.Exec(ctx, `DELETE FROM abs_media_item_shares WHERE NOT `+shareLiveCond); err != nil {
		return fmt.Errorf("abs_share_store: drop expired: %w", err)
	}
	_, err = st.Pool.Exec(ctx, `
		INSERT INTO abs_media_item_shares (id, slug, media_item_id, media_item_type, user_id, profile_id,
		       is_downloadable, expires_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6::uuid, $7, $8, $9, $10)`,
		s.ID, s.Slug, s.MediaItemID, s.MediaItemType, uid, profileArg(s.ProfileID),
		s.IsDownloadable, s.ExpiresAt, s.CreatedAt, s.UpdatedAt)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		if pgErr.ConstraintName == "abs_media_item_shares_media_item_id_key" {
			return abs.ErrItemAlreadyShared
		}
		return abs.ErrSlugInUse
	}
	if err != nil {
		return fmt.Errorf("abs_share_store: create: %w", err)
	}
	return nil
}

func (st *ABSShareStore) getShare(ctx context.Context, where, arg string) (abs.MediaItemShare, error) {
	s, err := scanShare(st.Pool.QueryRow(ctx, `SELECT `+shareColumns+` FROM abs_media_item_shares WHERE `+where+` AND `+shareLiveCond, arg))
	if errors.Is(err, pgx.ErrNoRows) {
		return abs.MediaItemShare{}, abs.ErrNotFound
	}
	if err != nil {
		return abs.MediaItemShare{}, fmt.Errorf("abs_share_store: get: %w", err)
	}
	return s, nil
}

func (st *ABSShareStore) GetShare(ctx context.Context, id string) (abs.MediaItemShare, error) {
	return st.getShare(ctx, `id = $1`, id)
}

func (st *ABSShareStore) GetShareBySlug(ctx context.Context, slug string) (abs.MediaItemShare, error) {
	return st.getShare(ctx, `slug = $1`, slug)
}

// SharesForItems returns the live share of each book that has one.
func (st *ABSShareStore) SharesForItems(ctx context.Context, contentIDs []string) (map[string]abs.MediaItemShare, error) {
	out := map[string]abs.MediaItemShare{}
	if len(contentIDs) == 0 {
		return out, nil
	}
	rows, err := st.Pool.Query(ctx, `SELECT `+shareColumns+` FROM abs_media_item_shares
		WHERE media_item_id = ANY($1) AND `+shareLiveCond, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("abs_share_store: shares for items: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		s, err := scanShare(rows)
		if err != nil {
			return nil, fmt.Errorf("abs_share_store: shares for items scan: %w", err)
		}
		out[s.MediaItemID] = s
	}
	return out, rows.Err()
}

// DeleteShare removes a share (its sessions cascade).
func (st *ABSShareStore) DeleteShare(ctx context.Context, id string) (bool, error) {
	tag, err := st.Pool.Exec(ctx, `DELETE FROM abs_media_item_shares WHERE id = $1`, id)
	if err != nil {
		return false, fmt.Errorf("abs_share_store: delete: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

const shareSessionPruneIntervalSeconds = 60

// PutShareSession inserts a new listener session and periodically prunes idle
// sessions (at most once per minute per server). Existing rows are never
// overwritten on ID collision.
func (st *ABSShareStore) PutShareSession(ctx context.Context, s abs.ShareSession) error {
	nowUnix := time.Now().Unix()
	last := st.lastPrunedUnix.Load()
	if nowUnix-last >= shareSessionPruneIntervalSeconds && st.lastPrunedUnix.CompareAndSwap(last, nowUnix) {
		if _, err := st.Pool.Exec(ctx, `DELETE FROM abs_media_item_share_sessions WHERE updated_at <= now() - make_interval(secs => $1)`,
			abs.ShareSessionTTL.Seconds()); err != nil {
			st.lastPrunedUnix.Store(last)
			return fmt.Errorf("abs_share_store: drop stale sessions: %w", err)
		}
	}
	_, err := st.Pool.Exec(ctx, `
		INSERT INTO abs_media_item_share_sessions (id, share_id, current_time_seconds, start_time_seconds,
		       duration_seconds, ip_address, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (id) DO NOTHING`,
		s.ID, s.ShareID, s.CurrentTime, s.StartTime, s.Duration, s.IPAddress, s.CreatedAt, s.UpdatedAt)
	if err != nil {
		return fmt.Errorf("abs_share_store: put session: %w", err)
	}
	return nil
}

// GetShareSession returns a session used within abs.ShareSessionTTL.
func (st *ABSShareStore) GetShareSession(ctx context.Context, id string) (abs.ShareSession, error) {
	var s abs.ShareSession
	err := st.Pool.QueryRow(ctx, `
		SELECT id, share_id, current_time_seconds, start_time_seconds, duration_seconds, ip_address, created_at, updated_at
		  FROM abs_media_item_share_sessions
		 WHERE id = $1 AND updated_at > now() - make_interval(secs => $2)`, id, abs.ShareSessionTTL.Seconds()).
		Scan(&s.ID, &s.ShareID, &s.CurrentTime, &s.StartTime, &s.Duration, &s.IPAddress, &s.CreatedAt, &s.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return abs.ShareSession{}, abs.ErrNotFound
	}
	if err != nil {
		return abs.ShareSession{}, fmt.Errorf("abs_share_store: get session: %w", err)
	}
	return s, nil
}

// UpdateShareSessionTime records a listener's position.
func (st *ABSShareStore) UpdateShareSessionTime(ctx context.Context, id string, currentTime float64) error {
	if _, err := st.Pool.Exec(ctx, `UPDATE abs_media_item_share_sessions
		SET current_time_seconds = $2, updated_at = now() WHERE id = $1`, id, currentTime); err != nil {
		return fmt.Errorf("abs_share_store: update session: %w", err)
	}
	return nil
}

// ListOpenShareSessions returns active listener sessions on live shares for
// GET /api/sessions/open.
func (st *ABSShareStore) ListOpenShareSessions(ctx context.Context) ([]abs.OpenShareSession, error) {
	rows, err := st.Pool.Query(ctx, `
		SELECT ss.id, ss.share_id, ss.current_time_seconds, ss.start_time_seconds,
		       ss.duration_seconds, ss.ip_address, ss.created_at, ss.updated_at,
		       s.id, s.slug, s.media_item_id, s.media_item_type, s.user_id, s.profile_id,
		       s.is_downloadable, s.expires_at, s.created_at, s.updated_at
		  FROM abs_media_item_share_sessions ss
		  JOIN abs_media_item_shares s ON s.id = ss.share_id
		 WHERE ss.updated_at > now() - make_interval(secs => $1)
		   AND (s.expires_at IS NULL OR s.expires_at > now())
		 ORDER BY ss.updated_at DESC`, abs.ShareSessionTTL.Seconds())
	if err != nil {
		return nil, fmt.Errorf("abs_share_store: list open share sessions: %w", err)
	}
	defer rows.Close()
	out := []abs.OpenShareSession{}
	for rows.Next() {
		var row abs.OpenShareSession
		var uid int
		var profile *string
		if err := rows.Scan(
			&row.Session.ID, &row.Session.ShareID, &row.Session.CurrentTime, &row.Session.StartTime,
			&row.Session.Duration, &row.Session.IPAddress, &row.Session.CreatedAt, &row.Session.UpdatedAt,
			&row.Share.ID, &row.Share.Slug, &row.Share.MediaItemID, &row.Share.MediaItemType, &uid, &profile,
			&row.Share.IsDownloadable, &row.Share.ExpiresAt, &row.Share.CreatedAt, &row.Share.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("abs_share_store: scan open share session: %w", err)
		}
		row.Share.UserID = strconv.Itoa(uid)
		if profile != nil {
			row.Share.ProfileID = *profile
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
