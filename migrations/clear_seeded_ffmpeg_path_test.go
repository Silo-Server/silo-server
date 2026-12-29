package migrations

import "testing"

// The FFmpeg path the first schema seeded names the package the image no
// longer ships; a row still holding it is cleared to blank, which discovers
// the installed build. Any other value, and a missing row, stay as they are.
func TestClearSeededFFmpegPathMigrationPostgres(t *testing.T) {
	const migration = "20261208162845_clear_seeded_ffmpeg_path"
	for _, tc := range []struct {
		name   string
		stored string // "" leaves the row out
		want   string
	}{
		{"old seed", "/usr/lib/jellyfin-ffmpeg/ffmpeg", ""},
		{"admin path", "/usr/local/bin/ffmpeg", "/usr/local/bin/ffmpeg"},
		{"shipped path", "/opt/silo-ffmpeg/bin/ffmpeg", "/opt/silo-ffmpeg/bin/ffmpeg"},
		{"no row", "", "no row"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, schema := adminMigrationFixture(t)
			migrationExec(t, tx, `CREATE TABLE server_settings (key text PRIMARY KEY, value text NOT NULL);`)
			if tc.stored != "" {
				if _, err := tx.Exec(t.Context(), `INSERT INTO server_settings (key, value) VALUES ('playback.ffmpeg_path', $1)`, tc.stored); err != nil {
					t.Fatal(err)
				}
			}
			migrationExec(t, tx, adminMigrationSQL(t, migration, schema, false))
			var got string
			if err := tx.QueryRow(t.Context(), `SELECT
    COALESCE((SELECT value FROM server_settings WHERE key = 'playback.ffmpeg_path'), 'no row')`).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("playback.ffmpeg_path = %q, want %q", got, tc.want)
			}
		})
	}
}
