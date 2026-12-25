package catalog

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
)

// repairMovieQuality corrects the movie quality stored on library memberships
// (MembershipCeilingSQL) wherever it differs from the movie's files. Triggers
// keep it with every write, except when two transactions that change one
// movie's files commit at the same moment, or another transaction holds the
// membership row. The first run after the migration that adds the columns fills
// them.
func repairMovieQuality(ctx context.Context, pool *pgxpool.Pool) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquiring a connection to repair movie quality: %w", err)
	}
	defer conn.Release()
	// The table's statement triggers keep the plan of their first run on a
	// connection. One made for a single changed row reads every changed row
	// again for each of them: repairing 15,000 rows took 16 seconds instead of
	// 0.6, with the rows held.
	if _, err := conn.Exec(ctx, `DISCARD PLANS`); err != nil {
		return fmt.Errorf("discarding plans before repairing movie quality: %w", err)
	}
	var repaired int64
	// A file that changes while the statement runs can get the older answer, so
	// it runs again until nothing is left to correct.
	for range 3 {
		// It holds many rows, so it must not wait for one.
		tag, err := conn.Exec(ctx, `
			WITH stale AS MATERIALIZED (
				SELECT * FROM stale_movie_quality
			), free AS MATERIALIZED (
				SELECT content_id, media_folder_id
				FROM media_item_libraries mil JOIN stale USING (content_id, media_folder_id)
				FOR NO KEY UPDATE OF mil SKIP LOCKED
			)
			UPDATE media_item_libraries mil
			SET movie_1080p_libraries = stale.within_1080p, movie_2160p_libraries = stale.within_2160p
			FROM stale JOIN free USING (content_id, media_folder_id)
			WHERE mil.content_id = stale.content_id AND mil.media_folder_id = stale.media_folder_id`)
		if err != nil {
			return fmt.Errorf("updating stored movie quality: %w", err)
		}
		if tag.RowsAffected() == 0 {
			break
		}
		repaired += tag.RowsAffected()
	}
	if repaired == 0 {
		return nil
	}
	slog.InfoContext(ctx, "repaired stored movie quality", "component", "catalog", "memberships", repaired)
	// The first repair rewrites a share of the table that autovacuum may leave
	// alone. Until a vacuum, every listing that reads memberships from an index
	// alone has to visit the table as well, for viewers without a ceiling too.
	if _, err := conn.Exec(ctx, `VACUUM (ANALYZE) media_item_libraries`); err != nil {
		return fmt.Errorf("vacuuming library memberships: %w", err)
	}
	return nil
}
