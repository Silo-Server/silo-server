package database

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/pressly/goose/v3"
)

// History picks the latest play by whole second, then completed, then ID.
// An ID immediately after the second cannot order those ties. The lookup
// already reads the row for the completion flag and the hide cutoff.
func historyWitnessIndexMigration() *goose.Migration {
	const (
		original = "idx_user_watch_history_item_witness"
		narrow   = "idx_user_watch_history_item_second"
	)
	replace := func(keep, suffix, drop string) *goose.GoFunc {
		return &goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			build := "CREATE INDEX CONCURRENTLY " + keep + ` ON public.user_watch_history
				(user_id, profile_id, media_item_id,
				 (date_trunc('second', watched_at AT TIME ZONE 'UTC')) DESC` + suffix + ")"
			if err := ensureIndexConcurrently(ctx, db, "public."+keep, build); err != nil {
				return err
			}
			// PostgreSQL stores expression statistics on the index. Sample
			// the new one before dropping the old statistics, or a generic
			// plan can scan an entire profile for each history group.
			if _, err := db.ExecContext(ctx, "ANALYZE public.user_watch_history"); err != nil {
				return fmt.Errorf("analyzing history for %s: %w", keep, err)
			}
			if _, err := db.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS public."+drop); err != nil {
				return fmt.Errorf("dropping %s: %w", drop, err)
			}
			return nil
		}}
	}
	m := goose.NewGoMigration(20261226055341,
		replace(narrow, "", original),
		replace(original, ", id DESC", narrow),
	)
	m.Source = fmt.Sprintf("%d_narrow_history_witness_index.go", m.Version)
	return m
}
