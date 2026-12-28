package requestsystem

import (
	"context"
	"errors"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

// Followed answers a whole page at once, scoped to one viewer and plugin.
func (s *Store) Followed(ctx context.Context, owner Owner, person Person, ids []string) (map[string]bool, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT r.id FROM request_system_follows f
        JOIN request_system_records r ON r.id = f.record_id
        WHERE r.plugin_id=$1 AND r.capability_id=$2 AND f.user_id=$3 AND f.profile_id=$4
        AND r.id=ANY($5) AND `+openPhases, owner.PluginID, owner.CapabilityID, person.AccountID, person.ProfileID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// SetFollow subscribes to a visible open record. An empty ID withdraws the
// profile's subscriptions for that title, even after it lost request access.
func (s *Store) SetFollow(ctx context.Context, owner Owner, person Person, target mediarequests.FollowTarget, id string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if target.CatalogSeriesID != "" {
			var raw string
			err := tx.QueryRow(ctx, `SELECT coalesce(tmdb_id, '') FROM media_items WHERE content_id=$1 AND type='series' FOR SHARE`, target.CatalogSeriesID).Scan(&raw)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if target.MediaType != mediarequests.MediaTypeSeries || catalog.NormalizeTMDBID(raw) != strconv.Itoa(target.TMDBID) {
				return mediarequests.ErrInvalidState
			}
		}
		key := string(target.MediaType) + ":tmdb:" + strconv.Itoa(target.TMDBID)
		if id == "" {
			_, err := tx.Exec(ctx, `DELETE FROM request_system_follows f USING request_system_records r
                WHERE f.record_id=r.id AND f.user_id=$1 AND f.profile_id=$2 AND r.plugin_id=$3 AND r.capability_id=$4
                    AND r.title_keys @> ARRAY[$5::text] AND ($6::int IS NULL OR cardinality(r.seasons)=0 OR $6=ANY(r.seasons))`,
				person.AccountID, person.ProfileID, owner.PluginID, owner.CapabilityID, key, target.Season)
			return err
		}
		// Serialize with completion and plugin switches. Never attach a late
		// follow to an already delivered record or to a replacement request.
		var open bool
		err := tx.QueryRow(ctx, `WITH selected AS (
            SELECT r.id FROM request_system_records r JOIN request_system_settings s USING (plugin_id,capability_id)
            WHERE r.plugin_id=$1 AND r.capability_id=$2 AND r.id=$3 AND s.ready AND `+openPhases+`
                AND r.title_keys @> ARRAY[$4::text] AND ($5::int IS NULL OR cardinality(r.seasons)=0 OR $5=ANY(r.seasons))
            FOR SHARE OF r,s
        ), subscribed AS (
            INSERT INTO request_system_follows(record_id,user_id,profile_id) SELECT id, $6, $7 FROM selected ON CONFLICT DO NOTHING
        ) SELECT EXISTS(SELECT FROM selected)`, owner.PluginID, owner.CapabilityID, id, key, target.Season, person.AccountID, person.ProfileID).Scan(&open)
		if err == nil && !open {
			return mediarequests.ErrInvalidState
		}
		return err
	})
}
