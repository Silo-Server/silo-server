package scanner

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

// A file with a series but no episode is in no season, so this list is the only
// place that names it. It must hold every such file and nothing an
// administrator can't act on.
func TestListUnlinkedEpisodeFilesDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := t.Context()
	repo := NewFileRepository(pool)

	suffix := fmt.Sprintf("unlinked%d", time.Now().UnixNano())
	series, movie, unmatched, noLibrary := suffix+"-series", suffix+"-movie", suffix+"-unmatched", suffix+"-nolibrary"
	ignored := suffix + "-ignored"
	episode, extra := suffix+"-episode", suffix+"-extra"
	folder := seedDeadRootTestFolder(t, pool, "series", suffix+" TV")
	disabled := seedDeadRootTestFolder(t, pool, "series", suffix+" Off")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{series, movie, unmatched, noLibrary, ignored})
	})
	exec(`UPDATE media_folders SET enabled = false WHERE id = $1`, disabled)
	exec(`INSERT INTO media_items (content_id, type, title, status) VALUES
		($1, 'series', $5 || ' Show', 'matched'), ($2, 'movie', $5 || ' Film', 'matched'),
		($3, 'series', $5 || ' Waiting', 'unmatched'), ($4, 'series', $5 || ' Gone', 'matched')`,
		series, movie, unmatched, noLibrary, suffix)
	exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $4), ($2, $4), ($3, $4), ($1, $5)`,
		series, movie, unmatched, folder, disabled)
	exec(`INSERT INTO media_items (content_id, type, title, status, match_ignored_at) VALUES ($1, 'series', $2 || ' Show Ignored', 'pending', now())`, ignored, suffix)
	exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, ignored, folder)
	exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number) VALUES ($1, $2, 1, 1)`, episode, series)
	exec(`INSERT INTO media_extras (content_id, parent_id, kind) VALUES ($1, $2, 'trailer')`, extra, series)

	add := func(library int, name, contentID string) string {
		t.Helper()
		path := "/" + suffix + "/" + name
		exec(`INSERT INTO media_files (media_folder_id, file_path, file_size, content_id) VALUES ($1, $2, 1024, $3)`, library, path, contentID)
		return path
	}
	special := add(folder, "Season 16/Show.S16E00.100%.mkv", series)
	unnumbered := add(folder, "Specials/Show Making Of.mkv", series)
	exec(`UPDATE media_files SET episode_id = $2 WHERE file_path = $1`, add(folder, "Season 01/Show.S01E01.mkv", series), episode)
	exec(`UPDATE media_files SET missing_since = now() WHERE file_path = $1`, add(folder, "Season 01/Show.S01E00.mkv", series))
	exec(`UPDATE media_files SET extra_id = $2 WHERE file_path = $1`, add(folder, "Trailers/Show.mkv", series), extra)
	add(folder, "Film.mkv", movie)
	add(folder, "Waiting.S01E00.mkv", unmatched)
	ofIgnored := add(folder, "Ignored.S01E00.mkv", ignored)
	add(folder, "Gone.S01E00.mkv", noLibrary)
	add(disabled, "Off/Show.S02E00.mkv", series)

	for _, tc := range []struct {
		name, search  string
		limit, offset int
		want          []string
		total         int
	}{
		{"every unlinked file", suffix, 10, 0, []string{special, unnumbered, ofIgnored}, 3},
		{"second page", suffix, 1, 1, []string{unnumbered}, 3},
		{"a percent sign is literal", suffix + "/Season 16/Show.S16E00.100%", 10, 0, []string{special}, 1},
		{"a percent sign is no wildcard", suffix + "%Making", 10, 0, nil, 0},
	} {
		files, err := repo.ListUnlinkedEpisodeFiles(ctx, tc.search, tc.limit, tc.offset)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var got []string
		for _, f := range files {
			got = append(got, f.FilePath)
			if want := map[bool]string{true: ignored, false: series}[f.FilePath == ofIgnored]; f.ContentID != want || f.LibraryID != folder || f.LibraryName != suffix+" TV" || f.FileID == 0 {
				t.Errorf("%s: row = %+v", tc.name, f)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: files = %q, want %q", tc.name, got, tc.want)
		}
		if total, err := repo.CountUnlinkedEpisodeFiles(ctx, tc.search); err != nil || total != tc.total {
			t.Errorf("%s: total = %d, %v; want %d", tc.name, total, err, tc.total)
		}
	}
}
