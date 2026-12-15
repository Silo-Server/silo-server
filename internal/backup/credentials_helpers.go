package backup

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

func absRSSFeedOwnedCondition(columns []string) string {
	cond := ownerCarried(columnUserID)
	if slices.Contains(columns, "collection_id") && slices.Contains(columns, "collection_user_id") {
		cond += `
			AND (r.library_item_id IS NULL OR EXISTS (SELECT 1 FROM media_items m WHERE m.content_id = r.library_item_id))
			AND (r.collection_id IS NULL OR EXISTS (SELECT 1 FROM user_personal_collections c
				WHERE c.user_id = r.collection_user_id AND c.id = r.collection_id))`
	} else {
		// Pre-expansion schema has library_item_id NOT NULL and no
		// collection_id/collection_user_id columns; drop live
		// collection/series feeds instead of failing restore.
		cond += `
			AND r.library_item_id IS NOT NULL
			AND EXISTS (SELECT 1 FROM media_items m WHERE m.content_id = r.library_item_id)`
	}
	if slices.Contains(columns, columnProfileID) {
		cond += `
			AND (r.profile_id IS NULL OR ` + profileOf("r.user_id", "r.profile_id::text") + `)`
	}
	return cond
}

// stageCarried moves the staged column of every restored row the upsert
// will update to a space followed by its key, which no live row holds:
// names are trimmed before they are stored. Each upserted row then writes
// its live value over a staged one, so live rows that swapped values since
// the backup land without a unique violation, whichever schema the backup
// has.
func (c *carrySpec) stageCarried(ctx context.Context, tx pgx.Tx, table string, columns, keyColumns []string, rows, owned, live string) error {
	if c.staged == "" || !slices.Contains(columns, c.staged) || len(keyColumns) != 1 {
		return nil
	}
	key := keyColumns[0]
	_, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s t SET %s = ' ' || t.%s::text
		WHERE EXISTS (SELECT 1 FROM %s WHERE (%s) AND r.%s = t.%s)`,
		table, c.staged, key, rows, owned, key, key), live)
	return err
}

// primaryKeyColumns lists the columns of table's primary key, in key order;
// none when it has no primary key.
func primaryKeyColumns(ctx context.Context, tx pgx.Tx, table string) ([]string, error) {
	return collectStrings(ctx, tx, `
		SELECT a.attname::text
		FROM pg_index i
		JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY (i.indkey)
		WHERE i.indrelid = $1::regclass AND i.indisprimary
		ORDER BY array_position(i.indkey::int2[], a.attnum)`, table)
}

// sameColumns reports whether a and b name the same columns in any order.
func sameColumns(a, b []string) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(col string) bool { return !slices.Contains(b, col) })
}

func prefixed(prefix string, columns []string) string {
	out := make([]string, len(columns))
	for i, col := range columns {
		out[i] = prefix + col
	}
	return strings.Join(out, ", ")
}
