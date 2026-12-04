package backup

import (
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/backup/backuptest"
)

// An admin can upload an episode's still, so the restore set carries it like an
// uploaded poster, and a restore can tell where it goes.
func TestRestoreSetCarriesUploadedEpisodeStillsDB(t *testing.T) {
	pool, _ := backuptest.Database(t)
	ctx := t.Context()
	still := "local/series/series-rs/seasons/1/episodes/2/abcd1234/still/original.r1.webp"
	for _, sql := range []string{
		`INSERT INTO media_items (content_id, type, title) VALUES ('series-rs', 'series', 'Restore Show')`,
		`INSERT INTO seasons (content_id, series_id, season_number) VALUES ('season-rs', 'series-rs', 1)`,
		`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, still_path, still_source_path)
			VALUES ('episode-rs', 'series-rs', 'season-rs', 1, 2, '` + still + `', 'upload://sha256:` + strings.Repeat("cd", 32) + `')`,
		`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, still_path, still_source_path)
			VALUES ('episode-rs-provider', 'series-rs', 'season-rs', 1, 3, 'tmdb/still.webp', 'tmdb://still/x.jpg')`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	entries, err := readItemArtwork(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	var got []ItemArtworkEntry
	for _, e := range entries {
		if e.TargetType == "episode" {
			got = append(got, e)
		}
	}
	if len(got) != 1 || got[0].ContentID != "episode-rs" || got[0].ParentContentID != "series-rs" ||
		got[0].ImageType != "still" || got[0].Path != still {
		t.Fatalf("episode artwork = %+v, want the uploaded still of episode-rs", got)
	}
	if table, path, source, ok := artworkColumns(got[0]); !ok || table != "episodes" || path != "still_path" || source != "still_source_path" {
		t.Fatalf("artworkColumns = %q %q %q %v, want the episode still columns", table, path, source, ok)
	}
}
