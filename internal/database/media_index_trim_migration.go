package database

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/pressly/goose/v3"
)

const mediaIndexTrimVersion int64 = 20261222150114

// trimmedIndex is an index a smaller one replaces, or, without a replacement,
// one that another index makes unnecessary.
type trimmedIndex struct{ name, definition, replacement, replacementDefinition string }

// mediaTrimmedIndexes are wide indexes on the largest catalog tables that held
// columns no query reads from them.
var mediaTrimmedIndexes = []trimmedIndex{
	{
		// A second copy of every path, for one equality lookup in the
		// audiobook scan. Its hash is enough.
		name:                  "idx_media_files_folder_lower_file_path",
		definition:            "media_files (media_folder_id, lower(file_path))",
		replacement:           "idx_media_files_lower_file_path",
		replacementDefinition: "media_files USING hash (lower(file_path))",
	},
	{
		// Queries look files up by its first column alone, which
		// idx_media_files_content serves.
		name:       "idx_media_files_variant_group",
		definition: "media_files (content_id, edition_key, presentation_group_key, resolution)",
	},
	{
		// No query filters or sorts by the modification time.
		// idx_media_files_folder serves its first column.
		name:       "idx_media_files_folder_file_modified_at",
		definition: "media_files (media_folder_id, file_modified_at)",
	},
	{
		// Ties on the air date sort by the series, which this table does not
		// hold, so the columns after the date never supplied an order.
		name:                  "idx_episode_catalog_entries_air_date",
		definition:            "episode_catalog_entries (media_folder_id, episode_air_date DESC NULLS LAST, sort_key, episode_id)",
		replacement:           "idx_episode_catalog_entries_folder_air_date",
		replacementDefinition: "episode_catalog_entries (media_folder_id, episode_air_date DESC NULLS LAST)",
	},
	{
		// The library stays: a search limited to some libraries skips the
		// others' entries without reading them.
		name:                  "idx_episode_catalog_entries_search_title_normalized",
		definition:            "episode_catalog_entries (search_title_normalized text_pattern_ops, episode_id, media_folder_id)",
		replacement:           "idx_episode_catalog_entries_search_title_prefix",
		replacementDefinition: "episode_catalog_entries (search_title_normalized text_pattern_ops, media_folder_id)",
	},
}

// mediaIndexTrimMigration replaces mediaTrimmedIndexes.
//
// A Go migration for the reason pushAttemptKeyScopeMigration is: a retry must
// keep the replacements an earlier attempt built.
func mediaIndexTrimMigration() *goose.Migration {
	m := goose.NewGoMigration(
		mediaIndexTrimVersion,
		&goose.GoFunc{RunDB: trimMediaIndexes},
		&goose.GoFunc{RunDB: restoreMediaIndexes},
	)
	m.Source = fmt.Sprintf("%d_trim_media_indexes.go", mediaIndexTrimVersion)
	return m
}

func trimMediaIndexes(ctx context.Context, db *sql.DB) error {
	for _, index := range mediaTrimmedIndexes {
		if index.replacement != "" {
			if err := ensureIndexConcurrently(ctx, db, "public."+index.replacement,
				"CREATE INDEX CONCURRENTLY "+index.replacement+" ON public."+index.replacementDefinition); err != nil {
				return err
			}
		}
	}
	// An expression index has no statistics until its table is analyzed, and
	// until then the planner misprices an equality on it.
	if _, err := db.ExecContext(ctx, "ANALYZE public.media_files"); err != nil {
		return fmt.Errorf("analyzing media_files: %w", err)
	}
	for _, index := range mediaTrimmedIndexes {
		if err := dropIndexConcurrently(ctx, db, index.name); err != nil {
			return err
		}
	}
	return nil
}

func restoreMediaIndexes(ctx context.Context, db *sql.DB) error {
	for _, index := range mediaTrimmedIndexes {
		if err := ensureIndexConcurrently(ctx, db, "public."+index.name,
			"CREATE INDEX CONCURRENTLY "+index.name+" ON public."+index.definition); err != nil {
			return err
		}
		if index.replacement != "" {
			if err := dropIndexConcurrently(ctx, db, index.replacement); err != nil {
				return err
			}
		}
	}
	return nil
}

func dropIndexConcurrently(ctx context.Context, db *sql.DB, name string) error {
	if _, err := db.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS public."+name); err != nil {
		return fmt.Errorf("dropping %s: %w", name, err)
	}
	return nil
}
