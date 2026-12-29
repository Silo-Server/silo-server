package database

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/pressly/goose/v3"
)

const snapshotScopePathIndexesVersion int64 = 20261210172525

// snapshotScopePathIndex is one of the text_pattern_ops indexes the scan
// scope reads use, and the table columns it covers.
type snapshotScopePathIndex struct{ name, table, column string }

// snapshotScopePathIndexes are the pattern indexes this migration builds.
// Scan scope reads bound their path range with ~>=~ and ~<~, which an
// en_US.utf8 btree cannot serve.
var snapshotScopePathIndexes = []snapshotScopePathIndex{
	{"idx_scanned_media_groups_folder_sample_root_pattern", "scanned_media_groups", "sample_observed_root_path"},
	{"idx_observed_media_locations_folder_observed_root_pattern", "observed_media_locations", "observed_root_path"},
	{"idx_media_group_locations_folder_observed_root_pattern", "media_group_locations", "observed_root_path"},
}

const (
	// groupLocationsPatternIndex also serves the plain lookups the index it
	// replaces served.
	groupLocationsPatternIndex = "idx_media_group_locations_folder_observed_root_pattern"
	groupLocationsPlainIndex   = "idx_media_group_locations_observed_root"
	groupLocationsPlainColumns = "media_group_locations (media_folder_id, observed_root_path)"
)

// snapshotScopePathIndexesMigration builds the scan scope pattern indexes and
// drops the plain group-locations index they replace.
//
// A Go migration for the reason pushAttemptKeyScopeMigration is: goose records
// the version only after the last statement, so an attempt that dropped the
// plain index but was not recorded runs again, and a retry must keep the
// replacement it built, not drop it and rebuild while the table has neither.
func snapshotScopePathIndexesMigration() *goose.Migration {
	m := goose.NewGoMigration(
		snapshotScopePathIndexesVersion,
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			return buildSnapshotScopePathIndexes(ctx, db, "public")
		}},
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			return dropSnapshotScopePathIndexes(ctx, db, "public")
		}},
	)
	m.Source = fmt.Sprintf("%d_snapshot_scope_path_indexes.go", snapshotScopePathIndexesVersion)
	return m
}

// buildSnapshotScopePathIndexes builds each pattern index, keeping a valid one
// an earlier attempt built, and drops the plain index only once its
// replacement is valid.
func buildSnapshotScopePathIndexes(ctx context.Context, db *sql.DB, schema string) error {
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	for _, index := range snapshotScopePathIndexes {
		build := snapshotScopePathIndexBuild(quotedSchema, index)
		name := quotedSchema + "." + pgx.Identifier{index.name}.Sanitize()
		if index.name == groupLocationsPatternIndex {
			if err := replaceIndexConcurrently(ctx, db, name, build, quotedSchema+"."+groupLocationsPlainIndex); err != nil {
				return err
			}
			continue
		}
		if err := ensureIndexConcurrently(ctx, db, name, build); err != nil {
			return err
		}
	}
	return nil
}

// dropSnapshotScopePathIndexes restores the plain index, keeping a valid one
// an earlier attempt built, before it drops the pattern indexes.
func dropSnapshotScopePathIndexes(ctx context.Context, db *sql.DB, schema string) error {
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	if err := ensureIndexConcurrently(ctx, db, quotedSchema+"."+groupLocationsPlainIndex, fmt.Sprintf(
		"CREATE INDEX CONCURRENTLY %s ON %s.%s", groupLocationsPlainIndex, quotedSchema, groupLocationsPlainColumns)); err != nil {
		return err
	}
	for _, index := range snapshotScopePathIndexes {
		name := quotedSchema + "." + pgx.Identifier{index.name}.Sanitize()
		if _, err := db.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+name); err != nil {
			return fmt.Errorf("dropping %s: %w", name, err)
		}
	}
	return nil
}

func snapshotScopePathIndexBuild(quotedSchema string, index snapshotScopePathIndex) string {
	return fmt.Sprintf("CREATE INDEX CONCURRENTLY %s ON %s.%s (media_folder_id, %s text_pattern_ops)",
		pgx.Identifier{index.name}.Sanitize(), quotedSchema, pgx.Identifier{index.table}.Sanitize(), index.column)
}
