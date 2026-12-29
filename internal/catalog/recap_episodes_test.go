package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// recapSeries is a series in one library whose episodes the recap queries read.
type recapSeries struct {
	pool     *pgxpool.Pool
	id       string
	folderID int
	suffix   int64
}

func (s recapSeries) name(season, number int) string {
	return fmt.Sprintf("%s-s%de%d", s.id, season, number)
}

// seedRecapSeries stores a series with season 0 (a special), season 1 (episode 3
// held by no library), season 2 (episode 4 unlisted), season 3, season 4 (its
// only episode unlisted) and season 5.
func seedRecapSeries(t *testing.T) recapSeries {
	t.Helper()
	ctx := context.Background()
	pool := newTestPool(t)
	suffix := time.Now().UnixNano()
	s := recapSeries{pool: pool, id: fmt.Sprintf("recap-episodes-%d", suffix), suffix: suffix}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`,
		fmt.Sprintf("recap episodes %d", suffix)).Scan(&s.folderID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id = $1`, s.folderID)
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id = $1`, s.id)
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, s.folderID)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'series', 'Recap Episodes', 'matched', '{}'::text[])`, s.id); err != nil {
		t.Fatalf("seed series: %v", err)
	}
	for _, e := range []struct {
		season, number int
		unlisted       bool
		held           bool
		overview       string
	}{
		{season: 0, number: 1, held: true},
		{season: 1, number: 1, held: true, overview: "The crew meets."},
		{season: 1, number: 2, held: true},
		{season: 1, number: 3},
		{season: 2, number: 1, held: true},
		{season: 2, number: 2, held: true},
		{season: 2, number: 3, held: true},
		{season: 2, number: 4, held: true, unlisted: true},
		{season: 3, number: 1, held: true},
		{season: 4, number: 1, held: true, unlisted: true},
		{season: 5, number: 1, held: true},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, unlisted, overview)
			VALUES ($1, $2, $3, $4, 'Episode', $5, $6)`, s.name(e.season, e.number), s.id, e.season, e.number, e.unlisted, e.overview); err != nil {
			t.Fatalf("seed episode: %v", err)
		}
		if e.held {
			if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, s.name(e.season, e.number), s.folderID); err != nil {
				t.Fatalf("hold episode: %v", err)
			}
		}
	}
	return s
}

// insertFile stores a file of episode (season, number) and returns its ID. start
// and end are the episode numbers a multi-episode file spans, nil for one that
// holds a single episode.
func (s recapSeries) insertFile(t *testing.T, path string, season, number int, start, end *int, missing bool) int {
	t.Helper()
	var id int
	if err := s.pool.QueryRow(context.Background(), `INSERT INTO media_files (content_id, media_folder_id, file_path, season_number, episode_number,
			multi_episode_start, multi_episode_end, episode_id, missing_since)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, CASE WHEN $9 THEN now() END) RETURNING id`,
		s.id, s.folderID, fmt.Sprintf("/recap-episodes-%d/%s.mkv", s.suffix, path), season, number, start, end, s.name(season, number), missing).Scan(&id); err != nil {
		t.Fatalf("seed file %s: %v", path, err)
	}
	return id
}

func recapIDs(rows []RecapEpisode) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.ContentID
	}
	return out
}

// TestEarlierSeriesEpisodes runs the query a Watch Companion question's plan
// reads, against Postgres: every episode shown before the playing one, from
// every season, specials and unlisted rows included, and never an episode no
// library holds.
func TestEarlierSeriesEpisodes(t *testing.T) {
	s := seedRecapSeries(t)
	repo := NewEpisodeRepository(s.pool)
	for _, tc := range []struct {
		season, number int
		want           []string
	}{
		{4, 2, []string{"s0e1", "s1e1", "s1e2", "s2e1", "s2e2", "s2e3", "s2e4", "s3e1", "s4e1"}},
		{2, 3, []string{"s0e1", "s1e1", "s1e2", "s2e1", "s2e2"}},
	} {
		rows, err := repo.EarlierSeriesEpisodes(t.Context(), s.id, tc.season, tc.number)
		if err != nil {
			t.Fatal(err)
		}
		got := recapIDs(rows)
		for i := range got {
			got[i] = strings.TrimPrefix(got[i], s.id+"-")
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("before s%de%d = %v, want %v", tc.season, tc.number, got, tc.want)
		}
	}
}

// TestRecapEpisodeQueriesDB runs the two queries a Watch Companion recap plan
// reads, against Postgres: the playing season and the nearest earlier season
// above 0 (never a special, a later season or an episode no library holds),
// and the episodes each file serves, a file spanning two episodes serving
// both and a missing file serving none.
func TestRecapEpisodeQueriesDB(t *testing.T) {
	ctx := context.Background()
	s := seedRecapSeries(t)
	repo := NewEpisodeRepository(s.pool)

	t.Run("the playing season and the nearest earlier one", func(t *testing.T) {
		got, err := repo.RecapSeasons(ctx, s.id, 2)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{s.name(2, 1), s.name(2, 2), s.name(2, 3), s.name(2, 4)}; !slices.Equal(recapIDs(got.Current), want) {
			t.Errorf("current season = %v, want %v: the unlisted row stays, a later season does not", recapIDs(got.Current), want)
		}
		if want := []string{s.name(1, 1), s.name(1, 2)}; !slices.Equal(recapIDs(got.Previous), want) {
			t.Errorf("previous season = %v, want %v: no special, and no episode a library does not hold", recapIDs(got.Previous), want)
		}
		if first := got.Previous[0]; first.Synopsis != "The crew meets." || first.Season != 1 || first.Number != 1 {
			t.Errorf("first episode of the previous season = %+v, want its synopsis and numbers", first)
		}
		if !got.Current[3].Unlisted || got.Current[0].Unlisted {
			t.Errorf("unlisted flags = %v and %v, want true for episode 4 and false for episode 1", got.Current[3].Unlisted, got.Current[0].Unlisted)
		}
	})

	t.Run("a season of unlisted episodes is not the earlier season", func(t *testing.T) {
		got, err := repo.RecapSeasons(ctx, s.id, 5)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{s.name(3, 1)}; !slices.Equal(recapIDs(got.Previous), want) {
			t.Errorf("previous season = %v, want %v: season 4 lists no episode, so season 3 is the one before season 5", recapIDs(got.Previous), want)
		}
	})

	t.Run("a special is never the earlier season", func(t *testing.T) {
		got, err := repo.RecapSeasons(ctx, s.id, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Previous) != 0 || len(got.Current) != 2 {
			t.Errorf("previous season = %v and current season = %v, want none and the two held episodes: season 0 is a special, not a season before season 1", got.Previous, got.Current)
		}
	})

	two, three := 2, 3
	single := s.insertFile(t, "S02E01", 2, 1, nil, nil, false)
	spanning := s.insertFile(t, "S02E02-E03", 2, 2, &two, &three, false)
	missing := s.insertFile(t, "S01E01-gone", 1, 1, nil, nil, true)

	t.Run("a file serves the episodes it spans and a missing file none", func(t *testing.T) {
		got, err := repo.ServedEpisodes(ctx, []int{single, spanning, missing})
		if err != nil {
			t.Fatal(err)
		}
		want := map[int][]string{single: {s.name(2, 1)}, spanning: {s.name(2, 2), s.name(2, 3)}}
		if len(got) != len(want) || !slices.Equal(got[single], want[single]) || !slices.Equal(got[spanning], want[spanning]) {
			t.Errorf("served = %v, want %v: the two-episode file serves both its episodes and the missing file has no entry", got, want)
		}
	})

	t.Run("no files ask for nothing", func(t *testing.T) {
		got, err := repo.ServedEpisodes(ctx, nil)
		if err != nil || len(got) != 0 {
			t.Errorf("served = %v, %v; want an empty map", got, err)
		}
	})
}
