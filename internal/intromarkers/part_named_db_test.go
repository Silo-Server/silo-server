package intromarkers

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

// TestPartNamedEpisodeJoinsItsSeasonGroupPostgres seeds a season of three
// ordinary episode files and one whole episode whose file name carries a part
// ("Part 1") but no part total, as the scanner leaves a lone part-named file.
// Detection must compare it with the rest of its season.
func TestPartNamedEpisodeJoinsItsSeasonGroupPostgres(t *testing.T) {
	pool := movieTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("part-named-%d-", time.Now().UnixNano())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	seriesID, seasonID := prefix+"series", prefix+"s1"
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled, intro_detection_enabled) VALUES ('series', $1, true, true) RETURNING id`, prefix).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		for _, stmt := range []string{
			`DELETE FROM media_files WHERE media_folder_id = $1`,
			`DELETE FROM media_folders WHERE id = $1`,
		} {
			if _, err := pool.Exec(cleanup, stmt, folderID); err != nil {
				t.Errorf("clean part-named fixture: %v", err)
			}
		}
		if _, err := pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $1`, seriesID); err != nil {
			t.Errorf("clean part-named fixture: %v", err)
		}
	})
	exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Part named')`, seriesID)
	exec(`INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $2, 1)`, seasonID, seriesID)
	file := func(episode int, name, kind, groupKey string, partIndex *int) int {
		t.Helper()
		episodeID := fmt.Sprintf("%se%d", prefix, episode)
		exec(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number) VALUES ($1, $2, $3, 1, $4)`, episodeID, seriesID, seasonID, episode)
		var id int
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_files (media_folder_id, file_path, episode_id, season_number, episode_number, file_size, duration,
			                         presentation_kind, presentation_group_key, presentation_part_index)
			VALUES ($1, $2, $3, 1, $4, 1000000, 1453, $5, $6, $7)
			RETURNING id`,
			folderID, fmt.Sprintf("/%s/Season 01/%s.mkv", prefix, name), episodeID, episode, kind, groupKey, partIndex,
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	one := 1
	want := []int{
		file(1, "Show - S01E01 - Pilot", "", "", nil),
		file(2, "Show - S01E02 - Second", "", "", nil),
		file(3, "Show - S01E03 - Third", "", "", nil),
		file(4, "Show - S01E04 - The Story, Part 1", "split_episode", "Show S01E04 The Story,", &one),
	}
	// One part of a real split stays out of the page, the group and the reload.
	split := file(5, "Show - S01E05 - Finale, Part 1", "split_episode", "Show S01E05 Finale,", &one)
	exec(`UPDATE media_files SET presentation_part_total = 2 WHERE id = $1`, split)

	repo := NewRepository(pool)
	page, err := repo.ListEligibleCandidatePage(ctx, &episodeCandidateCursor{seasonID: prefix}, 1, seasonCheckRules{analysisHashes: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	candidates := page.candidates
	got := candidateIDs(candidates)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("eligible files = %v, want %v", got, want)
	}

	groups := groupCandidates(seasonGroupFiles(candidates), kindIntro, 2)
	if len(groups) != 1 {
		keys := make([]string, 0, len(groups))
		for _, g := range groups {
			keys = append(keys, fmt.Sprintf("%s (%d files)", g.AnalysisGroupKey, len(g.Candidates)))
		}
		t.Fatalf("season split into %d comparison groups %v, want one holding every file", len(groups), keys)
	}
	grouped := candidateIDs(groups[0].Candidates)
	slices.Sort(grouped)
	if !slices.Equal(grouped, want) {
		t.Fatalf("comparison group files = %v, want %v", grouped, want)
	}

	// A single-group reload (as a retry or one file's analysis does) finds the
	// same files.
	partNamed := candidates[slices.IndexFunc(candidates, func(c Candidate) bool { return c.FileID == want[3] })]
	reloaded, err := repo.ListCandidatesForGroup(ctx, folderID, seasonID, partNamed.AnalysisGroupKey())
	if err != nil {
		t.Fatal(err)
	}
	reloadedIDs := candidateIDs(reloaded)
	slices.Sort(reloadedIDs)
	if !slices.Equal(reloadedIDs, want) {
		t.Fatalf("group reload for the part-named file = %v, want %v", reloadedIDs, want)
	}
}
