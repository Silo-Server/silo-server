package pgstore

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/settingskeys"
)

// ListMetadataLanguages lists the metadata languages any profile on the server
// chose, for everything or for items in one original language. The tags are as
// stored: access.OriginalMetadataLanguage can be among them.
func ListMetadataLanguages(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	rows, err := pool.Query(ctx, `
		SELECT value #>> '{}' FROM user_setting_values
		WHERE key = $1 AND scope = 'profile' AND jsonb_typeof(value) = 'string'
		UNION
		SELECT target.value #>> '{}'
		FROM (
			-- The CASE keeps jsonb_each from a value that isn't an object.
			SELECT CASE WHEN jsonb_typeof(value) = 'object' THEN value ELSE '{}' END AS overrides
			FROM user_setting_values WHERE key = $2 AND scope = 'profile'
		) stored, jsonb_each(stored.overrides) target
		WHERE jsonb_typeof(target.value) = 'string'
	`, settingskeys.CatalogMetadataLanguage, settingskeys.CatalogMetadataLanguageOverrides)
	if err != nil {
		return nil, fmt.Errorf("listing profile metadata languages: %w", err)
	}
	languages, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("listing profile metadata languages: %w", err)
	}
	return languages, nil
}
