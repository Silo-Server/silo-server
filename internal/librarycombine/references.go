package librarycombine

import (
	"context"
	"fmt"
	"strings"
)

// Every place in the database that names a library is listed in this file, with
// what happens to it when its library is combined into another. A test compares
// the list with the schema, so a new table cannot be forgotten.

// treatment says what happens to the rows of the library that goes.
type treatment string

const (
	// withBooks rows move in the transaction that moves their book.
	withBooks treatment = "with books"
	// moved rows get the other library's ID. Where that library has a row with
	// the same key, that one stays and this one goes.
	moved treatment = "moved"
	// choice rows are what people chose for a library. They move like moved ones,
	// but only in the closing transaction, which keeps their writers out.
	choice treatment = "choice"
	// special rows have code of their own.
	special treatment = "special"
	// derived rows are kept by triggers or refreshed views.
	derived treatment = "derived"
	// gone rows go with the library.
	gone treatment = "gone"
	// video rows belong to films and shows. A books library has none.
	video treatment = "video"
)

type reference struct {
	table, column string
	how           treatment
	// key names the other columns of the primary key or of a unique key, for
	// moved rows and for withBooks rows of a table without code of its own.
	key []string
}

var references = []reference{
	{"media_files", "media_folder_id", withBooks, nil},
	{"media_item_libraries", "media_folder_id", withBooks, nil},
	{"book_format_hidden_items", "media_folder_id", withBooks, nil},
	{"book_info_files", "media_folder_id", withBooks, []string{"root_path"}},
	{"media_item_roots", "media_folder_id", withBooks, []string{"canonical_root_path"}},

	// Which books were announced. It moves before the books do.
	{"item_availability", "library_id", moved, []string{"item_id", "kind"}},
	{"notification_content_seed_state", "library_id", special, nil},
	{"release_events", "library_id", moved, nil},
	{"notification_deliveries", "library_id", moved, nil},

	// What scans remember, so that the next one has nothing to read again.
	{"skipped_media_roots", "media_folder_id", moved, []string{"root_path"}},
	{"scanned_media_roots", "media_folder_id", moved, []string{"root_path"}},
	{"scanned_media_groups", "media_folder_id", moved, []string{"group_key_version", "content_group_key"}},
	{"observed_media_locations", "media_folder_id", moved, []string{"observed_root_path"}},
	{"media_item_groups", "media_folder_id", moved, []string{"group_key_version", "content_group_key"}},
	{"media_group_locations", "media_folder_id", moved, []string{"group_key_version", "content_group_key", "observed_root_path"}},
	{"media_group_overrides", "media_folder_id", moved, []string{"group_key_version", "content_group_key"}},
	{"media_root_overrides", "media_folder_id", moved, []string{"root_path"}},
	{"media_identity_overrides", "media_folder_id", moved, []string{"scope", "root_path", "file_path"}},
	{"local_artwork_observations", "media_folder_id", moved, []string{"content_id", "target_type"}},
	{"local_sidecar_fingerprints", "media_folder_id", moved, []string{"content_id", "target_type"}},
	{"item_theme_songs", "media_folder_id", moved, []string{"file_path"}},
	{"scanner_no_video_files", "media_folder_id", moved, nil},
	{"metadata_refresh_debt", "match_folder_id", moved, nil},

	{"abs_playback_sessions", "library_id", special, nil}, // open ones move
	{"watch_together_rooms", "selected_library_id", moved, nil},
	{"user_personal_collections", "abs_library_id", moved, nil},

	{"user_library_playback_preferences", "library_id", choice, []string{"user_id", "profile_id"}},
	{"user_setting_values", "library_id", choice, []string{"user_id", "profile_id", "key"}},

	{"media_folder_paths", "media_folder_id", special, nil},
	{"scan_runs", "media_folder_id", special, nil}, // files name the run that found them
	{"library_provider_chains", "media_folder_id", special, nil},
	{"page_sections", "library_id", special, nil},
	{"library_collections", "library_id", special, nil},
	{"library_collection_libraries", "library_id", special, nil},
	{"library_collection_groups", "library_id", special, nil},
	{"library_combines", "source_library_id", special, nil},
	{"library_combines", "target_library_id", special, nil},

	{"access_groups", "library_ids", special, nil},
	{"users", "library_ids", special, nil},
	{"invitations", "library_ids", special, nil},
	{"user_profile_allowed_libraries", "library_id", special, nil},

	{"audiobook_item_file_stats", "media_folder_id", derived, nil},

	{"ebook_enrichment_reconcile_cursors", "folder_id", gone, nil},
	{"library_monitor_status", "library_id", gone, nil},
	{"notification_library_seed_state", "library_id", gone, nil},
	{"library_collection_order_revisions", "library_id", gone, nil},
	{"page_section_scope_revisions", "library_id", gone, nil},
	{"local_metadata_default_on_chain_backup", "media_folder_id", gone, nil},

	{"catalog_item_change_events", "library_id", video, nil},
	{"episode_availability", "library_id", video, nil},
	{"episode_catalog_entries", "media_folder_id", video, nil},
	{"episode_libraries", "media_folder_id", video, nil},
	{"intro_season_analysis_state", "media_folder_id", video, nil},
	{"movie_availability", "library_id", video, nil},
	{"movie_match_queue", "media_folder_id", video, nil},
	{"profile_series_interest", "library_id", video, nil},
	{"series_match_queue", "media_folder_id", video, nil},
	{"series_root_match_queue", "media_folder_id", video, nil},
}

// twinSQL is true for a row t of the library that goes ($1) when the other
// library ($2) has one with the same key.
func (r reference) twinSQL() string {
	if len(r.key) == 0 {
		return `false`
	}
	var same strings.Builder
	for _, column := range r.key {
		same.WriteString(` AND other.` + column + ` = t.` + column)
	}
	return `EXISTS (SELECT 1 FROM ` + r.table + ` other WHERE other.` + r.column + ` = $2` + same.String() + `)`
}

// move moves the rows that have no twin, or with books only those of the books. It
// waits for someone who changes one of them.
func (r reference) move(ctx context.Context, q querier, source, target int, books []string) error {
	where, args := ``, []any{source, target}
	if books != nil {
		where, args = ` AND t.content_id = ANY($3::text[])`, append(args, books)
	}
	if _, err := q.Exec(ctx, `UPDATE `+r.table+` t SET `+r.column+` = $2 WHERE t.`+r.column+` = $1 AND NOT `+r.twinSQL()+where, args...); err != nil {
		return fmt.Errorf("moving the rows of %s: %w", r.table, err)
	}
	return nil
}

// moveBatch is move for up to rowBatch rows, and reports how many it moved. It
// passes over a row that someone changes meanwhile, so move has to come last.
func (r reference) moveBatch(ctx context.Context, q querier, source, target int) (int64, error) {
	tag, err := q.Exec(ctx, `
		UPDATE `+r.table+` SET `+r.column+` = $2
		WHERE ctid = ANY(ARRAY(SELECT t.ctid FROM `+r.table+` t WHERE t.`+r.column+` = $1 AND NOT `+r.twinSQL()+` LIMIT $3))`, source, target, rowBatch)
	if err != nil {
		return 0, fmt.Errorf("moving the rows of %s: %w", r.table, err)
	}
	return tag.RowsAffected(), nil
}

// dropTwins deletes the rows that stayed because the target has its own.
func (r reference) dropTwins(ctx context.Context, q querier, source, target int) error {
	if len(r.key) == 0 {
		return nil
	}
	if _, err := q.Exec(ctx, `DELETE FROM `+r.table+` t WHERE t.`+r.column+` = $1 AND `+r.twinSQL(), source, target); err != nil {
		return fmt.Errorf("removing the rows of %s: %w", r.table, err)
	}
	return nil
}
