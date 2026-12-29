package scanbench

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

const (
	artworkLibraryBatch = 128
	createArtworkScope  = "CREATE TEMP TABLE scanbench_libraries (id bigint PRIMARY KEY) ON COMMIT DROP"
	copyArtworkScope    = "COPY pg_temp.scanbench_libraries (id) FROM STDIN"
)

type artworkScope struct {
	from     string
	copyData string
}

// series_id names the owning item for every non-person target. A single
// EXISTS counts a shared item once, even across library batches.
func selectedArtworkJobs(libraryIDs []string) (artworkScope, error) {
	ids, err := liveLibraryIDs(libraryIDs)
	if err != nil {
		return artworkScope{}, err
	}
	if len(ids) == 0 {
		return artworkScope{}, errors.New("no libraries for artwork measurement")
	}
	var scope artworkScope
	var selection string
	if len(ids) <= artworkLibraryBatch {
		selection = strings.Join(ids, ",")
	} else {
		// COPY streams the validated numeric IDs as data. Neither the SQL
		// text nor the docker exec arguments grow with the selection.
		selection = "SELECT id FROM pg_temp.scanbench_libraries"
		scope.copyData = strings.Join(ids, "\n") + "\n"
	}
	scope.from = `FROM metadata_image_cache_jobs j WHERE j.target_type <> 'person'
		AND EXISTS (SELECT 1 FROM media_item_libraries m
		            WHERE m.content_id = j.series_id AND m.media_folder_id IN (` + selection + `))`
	return scope, nil
}

// Keep the temporary relation and the query on the same connection. The
// drain timestamp and the queue check must come from one database snapshot.
func (s artworkScope) queryLines(ctx context.Context, db liveSQL, sql string) ([]string, error) {
	if s.copyData == "" {
		return db.queryLines(ctx, sql)
	}
	data := strings.NewReader(s.copyData)
	switch d := db.(type) {
	case *pgxLiveSQL:
		var lines []string
		err := pgx.BeginFunc(ctx, d.conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, createArtworkScope); err != nil {
				return fmt.Errorf("create artwork scope: %w", err)
			}
			if _, err := tx.Conn().PgConn().CopyFrom(ctx, data, copyArtworkScope); err != nil {
				return fmt.Errorf("load artwork scope: %w", err)
			}
			var err error
			lines, err = d.queryLines(ctx, sql)
			return err
		})
		return lines, err
	case *dockerLiveSQL:
		return d.runPSQL(ctx, data, "-1", "-c", createArtworkScope, "-c", copyArtworkScope, "-c", sql)
	default:
		return nil, errors.New("live SQL transport cannot load artwork scope")
	}
}
