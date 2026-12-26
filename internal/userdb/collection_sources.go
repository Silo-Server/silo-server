package userdb

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func (s *SQLiteUserStore) ListOwnedCollectionSources(ctx context.Context, profileID, search string, after userstore.CollectionSourcePosition, limit int) ([]userstore.Collection, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, creator_profile_id, name, collection_type,
			CASE WHEN collection_type = 'smart' THEN query_definition ELSE '' END
		FROM personal_collections
		WHERE creator_profile_id = ?1 AND (id = ?2 OR instr(lower(name), lower(?2)) > 0)
			AND (?3 = '' OR (id <> ?2, lower(name), id) > (?3 <> ?2, lower(?4), ?3))
		ORDER BY (id <> ?2), lower(name), id LIMIT ?5`,
		profileID, search, after.ID, after.Name, max(0, limit))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var collections []userstore.Collection
	for rows.Next() {
		var c userstore.Collection
		if err := rows.Scan(&c.ID, &c.CreatorProfileID, &c.Name, &c.CollectionType, &c.QueryDefinition); err != nil {
			return nil, err
		}
		collections = append(collections, c)
	}
	return collections, rows.Err()
}
