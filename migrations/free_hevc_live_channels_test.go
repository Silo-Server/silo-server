package migrations

import "testing"

// Live channels marked unplayable only because of their HEVC video are free
// after the upgrade; every other mark stays, with its age.
func TestFreeHEVCLiveChannelsMigrationPostgres(t *testing.T) {
	const migration = "20261222032104_free_hevc_live_channels"
	tx, schema := adminMigrationFixture(t)
	migrationExec(t, tx, `CREATE TABLE tv_channels (id text PRIMARY KEY, source_id text NOT NULL, video_codec text NOT NULL, audio_codec text NOT NULL,
		unsupported_reason text NOT NULL, unsupported_at timestamptz, revision bigint NOT NULL DEFAULT 1, updated_at timestamptz NOT NULL DEFAULT now());
	INSERT INTO tv_channels (id, source_id, video_codec, audio_codec, unsupported_reason, unsupported_at) VALUES
		('found at open', 'src', 'hevc', 'eac3', 'unsupported_source', now()),
		('marked by the lineup', 'src', 'hevc', '', 'unsupported_source', NULL),
		('AC-4 too', 'src', 'hevc', 'ac4', 'unsupported_source', now()),
		('AC-4 alone', 'src', 'h264', 'ac4', 'unsupported_source', now()),
		('protected', 'src', '', '', 'unsupported_source', NULL),
		('playable', 'src', 'hevc', 'aac', '', NULL);`)
	migrationExec(t, tx, adminMigrationSQL(t, migration, schema, false))
	rows, err := tx.Query(t.Context(), `SELECT id, unsupported_reason <> '', unsupported_at IS NOT NULL, revision FROM tv_channels`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type state struct {
		marked, timed bool
		revision      int64
	}
	got := map[string]state{}
	for rows.Next() {
		var id string
		var s state
		if err := rows.Scan(&id, &s.marked, &s.timed, &s.revision); err != nil {
			t.Fatal(err)
		}
		got[id] = s
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]state{
		"found at open":        {revision: 2},
		"marked by the lineup": {revision: 2},
		"AC-4 too":             {marked: true, timed: true, revision: 1},
		"AC-4 alone":           {marked: true, timed: true, revision: 1},
		"protected":            {marked: true, revision: 1},
		"playable":             {revision: 1},
	} {
		if got[id] != want {
			t.Errorf("%s: %+v, want %+v", id, got[id], want)
		}
	}
}
