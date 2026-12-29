package database

import (
	"maps"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/migrations"
)

// The migration unlinks only files whose title is of the other kind, only in
// mixed libraries, and never where an admin forced the kind or ignored the title.
// A video on a show must also be a film by its name: an episode or a sample that
// the scanner types as a film keeps its link, as nothing would bring it back. It
// drops the claims that would link them back, and queues only those files.
func TestUnlinkCrossedMixedLibraryFilesMigrationDB(t *testing.T) {
	const before, migration = 20261228181333, 20261229061008
	ctx := t.Context()
	pool := startupTestDatabase(t)
	provider, err := newMigrationProvider(pool, migrations.FS, "sql")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = provider.Close() }()
	if _, err := provider.UpTo(ctx, before); err != nil {
		t.Fatal(err)
	}
	execSQL(t, pool, `
		INSERT INTO media_folders (id, name, type) VALUES (901, 'Mixed', 'mixed'), (902, 'Shows', 'series');
		INSERT INTO media_items (content_id, type, title, status, genres) VALUES
			('show', 'series', 'Show', 'matched', '{}'), ('film', 'movie', 'Film', 'matched', '{}'), ('ignored', 'series', 'Ignored', 'unmatched', '{}');
		UPDATE media_items SET match_ignored_at = NOW() WHERE content_id = 'ignored';
		INSERT INTO media_files (media_folder_id, file_path, observed_root_path, base_type, content_group_key, group_key_version, content_id, file_size)
		SELECT folder, '/' || folder || path, '/' || folder || '/' || split_part(path, '/', 2), kind, 'v1|' || kind || '|' || grp, 1, item, 1
		FROM (VALUES
			(901, '/Show/E01.mkv', 'series', 'show', 'show'),
			(901, '/Show/E02.mkv', 'series', 'show', 'film'),
			(901, '/Other/Other 2005-01-12.mkv', 'series', 'other', 'film'),
			(901, '/Parked/E04.mkv', 'series', 'parked', 'film'),
			(901, '/Franchise/Specials/Film.mkv', 'series', 'franchise', 'film'),
			(901, '/Franchise/Specials/Concert 2005-01-12.mkv', 'series', 'franchise', 'film'),
			(901, '/Franchise/Season_00/Concert 2005-01-12.mkv', 'series', 'franchise', 'film'),
			(901, '/Franchise/Franchise.skip.mkv', 'movie', 'franchise', NULL),
			(901, '/Other/Other.mkv', 'movie', 'other', 'show'),
			(901, '/Show/Film.mkv', 'movie', 'film', 'show'),
			(901, '/Show/Own.mkv', 'movie', 'own', 'film'),
			(901, '/Show/Forced.mkv', 'movie', 'forced', 'show'),
			(901, '/Show/Split.mkv', 'movie', 'split', 'show'),
			(901, '/Show/Ignored.mkv', 'movie', 'ignored', 'ignored'),
			(901, '/Show/New.mkv', 'movie', 'new', NULL),
			(902, '/Show/Stale.mkv', 'movie', 'stale', 'show')) AS file(folder, path, kind, grp, item);
		-- What a scan stores about each name.
		UPDATE media_files SET identity_json = '{"has_episode_shape": false, "parent_title": "Show", "parent_year": 2005, "stem_title": "Film", "stem_year": 1995, "stem_remainder": ""}'
			WHERE base_type = 'movie';
		UPDATE media_files SET identity_json = '{"has_episode_pattern": true}' WHERE file_path IN ('/901/Show/E02.mkv', '/901/Parked/E04.mkv');
		INSERT INTO media_files (media_folder_id, file_path, observed_root_path, base_type, content_group_key, group_key_version, content_id, file_size, identity_json)
		SELECT 901, '/901/Show/' || name, '/901/Show', 'movie', 'v1|movie|' || name, 1, 'show', 1, evidence::jsonb
		FROM (VALUES
			('Tagged (2005) {tmdb-5}.mkv', '{"has_episode_shape": false, "parent_title": "Show", "parent_year": 2005, "stem_title": "Tagged", "stem_year": 2005, "stem_remainder": ""}'),
			('Show {tvdb-6}.mkv', '{"has_episode_shape": false, "parent_title": "Show", "parent_year": 2005, "stem_title": "", "stem_year": 0, "stem_remainder": ""}'),
			('Show (2005) - S03E03 [2160p].mp4', '{"has_episode_shape": true, "parent_title": "Show", "parent_year": 2005, "stem_title": "Show", "stem_year": 2005, "stem_remainder": "- S03E03 [2160p]"}'),
			('Show (2005).skip.mkv', '{"has_episode_shape": false, "parent_title": "Show", "parent_year": 2005, "stem_title": "Show", "stem_year": 2005, "stem_remainder": "skip"}'),
			('The Show (2005) - Pilot.mkv', '{"has_episode_shape": false, "parent_title": "Show", "parent_year": 2005, "stem_title": "The Show", "stem_year": 2005, "stem_remainder": "- Pilot"}'),
			('The Show (2010) - Special.mkv', '{"has_episode_shape": false, "parent_title": "Show", "parent_year": 2005, "stem_title": "The Show", "stem_year": 2010, "stem_remainder": "- Special"}'),
			('Show (2010) - Special.mkv', '{"has_episode_shape": false, "parent_title": "Show", "parent_year": 2005, "stem_title": "Show", "stem_year": 2010, "stem_remainder": "- Special"}'),
			('Show (2005) - Range.mkv', '{"has_episode_shape": false, "parent_title": "The Show (2005 - 2010)", "parent_year": 0, "stem_title": "Show", "stem_year": 2005, "stem_remainder": "- Range"}'),
			('Show (US) (2010) - Region.mkv', '{"has_episode_shape": false, "parent_title": "Show (US)", "parent_year": 2005, "stem_title": "Show (US)", "stem_year": 2010, "stem_remainder": "- Region"}'),
			('Sample/sample.mkv', '{"has_episode_shape": false, "parent_title": "Show", "parent_year": 2005, "stem_title": "", "stem_year": 0, "stem_remainder": ""}'),
			('Show Special (2010) - 2010-12-25.mkv', '{"has_episode_shape": false, "parent_title": "Show", "parent_year": 2005, "stem_title": "Show Special", "stem_year": 2010, "stem_remainder": "- 2010-12-25"}'),
			('Linked Special (2010).mkv', '{"has_episode_shape": false, "parent_title": "Show", "parent_year": 2005, "stem_title": "Linked Special", "stem_year": 2010, "stem_remainder": ""}'),
			('Untagged {tmdb-0}.mkv', '{"has_episode_shape": false, "parent_title": "Show", "parent_year": 2005, "stem_title": "", "stem_year": 0, "stem_remainder": ""}'),
			('Unknown.mkv', '{}')) AS file(name, evidence);
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ('special', 'show', 0, 1, 'Special');
		UPDATE media_files SET episode_id = 'special' WHERE file_path = '/901/Show/Linked Special (2010).mkv';
		INSERT INTO media_group_overrides (media_folder_id, group_key_version, content_group_key, forced_type)
			VALUES (901, 1, 'v1|movie|forced', 'series');
		INSERT INTO media_identity_overrides (media_folder_id, scope, file_path, forced_type)
			VALUES (901, 'file', '/901/Show/Split.mkv', 'series');
		INSERT INTO media_item_groups (media_folder_id, group_key_version, content_group_key, content_id) VALUES
			(901, 1, 'v1|series|show', 'film'), (901, 1, 'v1|movie|film', 'show'),
			(901, 1, 'v1|movie|own', 'film'), (901, 1, 'v1|movie|forced', 'show'), (901, 1, 'v1|movie|ignored', 'ignored');
		INSERT INTO series_root_match_queue (media_folder_id, observed_root_path, available_at) VALUES
			(901, '/901/Show', NOW() + INTERVAL '1 day'), (901, '/901/Elsewhere', NOW() + INTERVAL '1 day');
		INSERT INTO series_root_match_queue (media_folder_id, observed_root_path, state, parked_at, available_at)
			VALUES (901, '/901/Parked', 'parked', NOW(), NOW());
		INSERT INTO movie_match_queue (media_file_id, media_folder_id, state, parked_at, available_at)
		SELECT id, 901, 'parked', NOW(), NOW() + INTERVAL '1 day' FROM media_files
		WHERE file_path IN ('/901/Show/Film.mkv', '/901/Show/New.mkv')`)
	if _, err := provider.UpTo(ctx, migration); err != nil {
		t.Fatal(err)
	}
	read := func(query string) map[string]string {
		t.Helper()
		rows, err := pool.Query(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		pairs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Key, Value string }])
		if err != nil {
			t.Fatal(err)
		}
		out := make(map[string]string, len(pairs))
		for _, pair := range pairs {
			out[pair.Key] = pair.Value
		}
		return out
	}
	for _, check := range []struct {
		what, query string
		want        map[string]string
	}{
		{"file links", `SELECT file_path, COALESCE(content_id, '') FROM media_files`, map[string]string{
			"/901/Show/E01.mkv": "show", "/901/Show/E02.mkv": "", "/901/Other/Other 2005-01-12.mkv": "", "/901/Parked/E04.mkv": "", "/901/Other/Other.mkv": "", "/901/Show/Film.mkv": "", "/901/Show/Own.mkv": "film",
			"/901/Show/Forced.mkv": "show", "/901/Show/Split.mkv": "show", "/901/Show/Ignored.mkv": "ignored", "/901/Show/New.mkv": "",
			"/901/Franchise/Specials/Film.mkv": "film", "/901/Franchise/Franchise.skip.mkv": "",
			"/901/Franchise/Specials/Concert 2005-01-12.mkv": "film", "/901/Franchise/Season_00/Concert 2005-01-12.mkv": "film",
			"/901/Show/Tagged (2005) {tmdb-5}.mkv": "", "/901/Show/Show {tvdb-6}.mkv": "show", "/901/Show/Show (2005) - S03E03 [2160p].mp4": "show", "/901/Show/Show (2005).skip.mkv": "show",
			"/901/Show/The Show (2005) - Pilot.mkv": "show", "/901/Show/Show (2010) - Special.mkv": "show", "/901/Show/The Show (2010) - Special.mkv": "show",
			"/901/Show/Show Special (2010) - 2010-12-25.mkv": "show", "/901/Show/Linked Special (2010).mkv": "show",
			"/901/Show/Show (2005) - Range.mkv": "show", "/901/Show/Show (US) (2010) - Region.mkv": "show", "/901/Show/Sample/sample.mkv": "show", "/901/Show/Untagged {tmdb-0}.mkv": "show", "/901/Show/Unknown.mkv": "show",
			"/902/Show/Stale.mkv": "show"}},
		{"group claims", `SELECT content_group_key, content_id FROM media_item_groups`, map[string]string{
			"v1|movie|own": "film", "v1|movie|forced": "show", "v1|movie|ignored": "ignored"}},
		{"due jobs", `SELECT observed_root_path, (state = 'pending' AND available_at <= NOW())::text FROM series_root_match_queue
			UNION ALL SELECT mf.file_path, (q.state = 'pending' AND q.available_at <= NOW())::text
			FROM movie_match_queue q JOIN media_files mf ON mf.id = q.media_file_id`, map[string]string{
			"/901/Show": "true", "/901/Other": "true", "/901/Parked": "true", "/901/Elsewhere": "false",
			"/901/Show/Film.mkv": "true", "/901/Show/Tagged (2005) {tmdb-5}.mkv": "true", "/901/Other/Other.mkv": "true", "/901/Show/New.mkv": "false"}},
	} {
		if got := read(check.query); !maps.Equal(got, check.want) {
			t.Errorf("%s: got %v, want %v", check.what, got, check.want)
		}
	}
}
