package scanbench

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestScorePipelineIdentityMatchesDetectsSwappedIdentities(t *testing.T) {
	tree := &SyntheticTree{
		Kind:          kindMovies,
		Root:          "/media/movies",
		ExpectedItems: 2,
		Titles: []SyntheticTitle{
			{Title: "Bench Movie A", Year: 2020, Kind: kindMovie, ID: "500000", Folder: "Bench Movie A (2020)"},
			{Title: "Bench Movie B", Year: 2021, Kind: kindMovie, ID: "500001", Folder: "Bench Movie B (2021)"},
		},
	}
	swapped := []pipelineFileMatch{
		{filePath: "/media/movies/Bench Movie A (2020)/Bench Movie A (2020).mkv", status: "matched", tmdbID: "500001"},
		{filePath: "/media/movies/Bench Movie B (2021)/Bench Movie B (2021).mkv", status: "matched", tmdbID: "500000"},
	}
	tree.Files = []string{swapped[0].filePath, swapped[1].filePath}
	acc := scorePipelineIdentityMatches(tree, swapped)
	if acc.MatchedItems != 0 || acc.WrongItems != 2 || acc.MatchPct != 0 {
		t.Fatalf("swapped accuracy = %+v, want 0 matched, 2 wrong, 0%%", acc)
	}

	correct := []pipelineFileMatch{
		{filePath: "/media/movies/Bench Movie A (2020)/Bench Movie A (2020).mkv", status: "matched", tmdbID: "500000"},
		{filePath: "/media/movies/Bench Movie B (2021)/Bench Movie B (2021).mkv", status: "matched", tmdbID: "500001"},
	}
	accOK := scorePipelineIdentityMatches(tree, correct)
	if accOK.MatchedItems != 2 || accOK.WrongItems != 0 || accOK.MatchPct != 100 {
		t.Fatalf("correct accuracy = %+v, want 2 matched, 0 wrong, 100%%", accOK)
	}
}

// A poll after the scan finishes must see it, even when maintenance has
// deleted an older run of the same library in the meantime.
func TestLiveScanCompletionSurvivesPruningDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SILO_TEST_DATABASE_URL to run the live scan polling test")
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	db := &pgxLiveSQL{conn: conn}
	defer db.close(ctx)
	if _, err := conn.Exec(ctx, `
		CREATE TEMP TABLE scan_runs (media_folder_id int, mode text, status text, completed_at timestamptz);
		INSERT INTO scan_runs VALUES (1, 'library', 'completed', now() - interval '1 year'),
			(1, 'library', 'failed', now() - interval '1 day'), (1, 'library', 'cancelled', NULL)`); err != nil {
		t.Fatal(err)
	}
	ids := []string{"1"}
	baseline, err := readScanBaseline(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `
		DELETE FROM scan_runs WHERE completed_at < now() - interval '30 days';
		INSERT INTO scan_runs VALUES (1, 'library', 'completed', now()),
			(1, 'file', 'failed', now()), (2, 'library', 'failed', now())`); err != nil {
		t.Fatal(err)
	}
	for _, noop := range []bool{false, true} {
		if err := waitNewScanRunsComplete(ctx, &singleScanPoll{liveSQL: db}, 0, ids, baseline, noop); err != nil {
			t.Fatal(err)
		}
	}
}

type singleScanPoll struct{ liveSQL }

func (p *singleScanPoll) queryLines(ctx context.Context, sql string) ([]string, error) {
	if p.liveSQL == nil {
		return nil, errors.New("completed scan missed on first poll")
	}
	db := p.liveSQL
	p.liveSQL = nil
	return db.queryLines(ctx, sql)
}
