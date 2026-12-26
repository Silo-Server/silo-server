package migrations

import "testing"

func TestClearRetiredScannedMediaRootsPostgres(t *testing.T) {
	const migration = "20261226045006_clear_retired_scanned_media_roots"
	tx, schema := adminMigrationFixture(t)
	migrationExec(t, tx, `
		CREATE TABLE media_folders (id integer PRIMARY KEY);
		CREATE TABLE users (id integer PRIMARY KEY);
		CREATE TABLE media_items (content_id text PRIMARY KEY);
		CREATE TABLE media_files (media_folder_id integer);`)
	for _, name := range []string{"074_scanned_media_roots", "075_media_root_overrides", "078_content_groups_and_locations"} {
		migrationExec(t, tx, adminMigrationSQL(t, name, schema, false))
	}
	migrationExec(t, tx, `
		INSERT INTO media_folders VALUES (1), (2);
		INSERT INTO scanned_media_roots (media_folder_id, root_path) VALUES (1, '/movie'), (2, '/show');
		INSERT INTO media_root_overrides (media_folder_id, root_path, forced_title) VALUES (1, '/movie', 'Root');
		INSERT INTO scanned_media_groups (media_folder_id, group_key_version, content_group_key, base_title) VALUES (1, 1, 'movie', 'Group');
		INSERT INTO media_group_overrides (media_folder_id, group_key_version, content_group_key, forced_title) VALUES (1, 1, 'movie', 'Manual');`)
	migrationExec(t, tx, adminMigrationSQL(t, migration, schema, false))
	var roots int
	if err := tx.QueryRow(t.Context(), `SELECT count(*) FROM scanned_media_roots`).Scan(&roots); err != nil {
		t.Fatal(err)
	}
	if roots != 0 {
		t.Fatalf("%d retired root summaries remain", roots)
	}

	// An older scanner can still write during a rolling upgrade. Down must keep that write.
	migrationExec(t, tx, `
		INSERT INTO scanned_media_roots (media_folder_id, root_path, title) VALUES (1, '/movie', 'Rescan')
		ON CONFLICT (media_folder_id, root_path) DO UPDATE SET title = EXCLUDED.title;`)
	migrationExec(t, tx, adminMigrationSQL(t, migration, schema, true))
	var title, rootOverride, group, groupOverride string
	if err := tx.QueryRow(t.Context(), `SELECT
		(SELECT title FROM scanned_media_roots), (SELECT forced_title FROM media_root_overrides),
		(SELECT base_title FROM scanned_media_groups), (SELECT forced_title FROM media_group_overrides)`).
		Scan(&title, &rootOverride, &group, &groupOverride); err != nil {
		t.Fatal(err)
	}
	if title != "Rescan" || rootOverride != "Root" || group != "Group" || groupOverride != "Manual" {
		t.Fatalf("rescan, root override, group, group override = %q, %q, %q, %q", title, rootOverride, group, groupOverride)
	}
}
