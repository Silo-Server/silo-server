package pgstore

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func (s *PostgresUserStore) ListOwnedCollectionSources(ctx context.Context, profileID, search string, after userstore.CollectionSourcePosition, limit int) ([]userstore.Collection, error) {
	rows, _ := s.pool.Query(ctx, `SELECT id, creator_profile_id, name, collection_type,
			CASE WHEN collection_type = 'smart' THEN query_definition::text ELSE '' END
		FROM user_personal_collections
		WHERE user_id = $1 AND creator_profile_id = $2 AND native
			AND (id = $3 OR strpos(lower(name), lower($3)) > 0)
			AND ($4 = '' OR (id <> $3, lower(name), id) > ($4 <> $3, lower($5), $4))
		ORDER BY (id <> $3), lower(name), id LIMIT $6`,
		s.userID, profileID, search, after.ID, after.Name, limit)
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (userstore.Collection, error) {
		var c userstore.Collection
		err := row.Scan(&c.ID, &c.CreatorProfileID, &c.Name, &c.CollectionType, &c.QueryDefinition)
		return c, err
	})
}
