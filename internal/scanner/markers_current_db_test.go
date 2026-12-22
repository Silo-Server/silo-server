package scanner

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestMarkersCurrentAgreesWithTheWriteDB: a viewer's read skips the marker
// write when MarkersCurrent says the file already holds the update, so it must
// agree with what UpsertMarkers then does, from any state the writes leave.
func TestMarkersCurrentAgreesWithTheWriteDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var folder, fileID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('movies', 'markers-current') RETURNING id`).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder) })
	if err := pool.QueryRow(ctx, `INSERT INTO media_files (media_folder_id, file_path, file_size, duration, chapters)
		VALUES ($1, '/markers-current.mkv', 1000, 3600, '[{"title":"Intro","start_seconds":0,"end_seconds":60}]') RETURNING id`, folder).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	repo := NewFileRepository(pool)
	intro := func(source, provider string, start, end float64) MarkerUpdate {
		return MarkerUpdate{MarkersSource: source, MarkersProvider: &provider, IntroStart: &start, IntroEnd: &end,
			Segments: []models.MarkerSegment{{Kind: models.MarkerSegmentIntro, StartSeconds: start, EndSeconds: end}}}
	}
	credits := func(start, end float64) MarkerUpdate {
		provider := "db"
		return MarkerUpdate{MarkersSource: models.MarkerSourceOnline, MarkersProvider: &provider,
			Segments: []models.MarkerSegment{{Kind: models.MarkerSegmentCredits, StartSeconds: start, EndSeconds: end}}}
	}
	for _, step := range []struct {
		name   string
		update MarkerUpdate
		wrote  bool
	}{
		{"no answer", MarkerUpdate{MarkersSource: models.MarkerSourceOnline}, false},
		{"scanner intro", intro(models.MarkerSourceScanner, "local", 5, 50), true},
		{"online intro", intro(models.MarkerSourceOnline, "db", 10, 60), true},
		{"same online intro", intro(models.MarkerSourceOnline, "db", 10, 60), false},
		{"moved online intro", intro(models.MarkerSourceOnline, "db", 12, 60), true},
		{"credits", credits(3500, 3590), true},
		{"misplaced credits", credits(100, 200), false},
		{"withdrawn answer", MarkerUpdate{MarkersSource: models.MarkerSourceOnline, RefreshedProviders: []string{"db"}}, true},
		{"nothing left to withdraw", MarkerUpdate{MarkersSource: models.MarkerSourceOnline, RefreshedProviders: []string{"db"}}, false},
		{"manual intro", intro(models.MarkerSourceManual, "", 1, 30), true},
		{"online intro under a manual one", intro(models.MarkerSourceOnline, "db", 10, 60), false},
	} {
		file, err := repo.GetByID(ctx, fileID)
		if err != nil {
			t.Fatal(err)
		}
		current := MarkersCurrent(file, step.update)
		wrote := false
		if step.update.HasAnySegment() {
			if wrote, err = repo.UpsertMarkers(ctx, fileID, step.update); err != nil {
				t.Fatalf("%s: %v", step.name, err)
			}
		}
		if wrote != step.wrote || current == wrote {
			t.Errorf("%s: current=%v and the write changed=%v, want changed=%v", step.name, current, wrote, step.wrote)
		}
	}
}
