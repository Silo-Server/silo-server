package scanner

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/overlays"
	"github.com/Silo-Server/silo-server/internal/shuffle"
)

// A multi-episode file links to its first episode only. Every episode its
// range spans must be listed in the library and resolve to the file, and lose
// its membership with the file (issue #739).
func TestMultiEpisodeFileServesSpannedEpisodesDB(t *testing.T) {
	ctx := context.Background()
	pool := newScannerTestPool(t)

	suffix := time.Now().UnixNano()
	seriesID := fmt.Sprintf("multi-episode-series-%d", suffix)
	episodeIDs := []string{
		fmt.Sprintf("multi-episode-e1-%d", suffix),
		fmt.Sprintf("multi-episode-e2-%d", suffix),
		fmt.Sprintf("multi-episode-e3-%d", suffix),
	}
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, seriesID).Scan(&folderID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, seriesID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'series', 'Multi Episode', 'matched', '{}'::text[])
	`, seriesID); err != nil {
		t.Fatalf("seed series: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		VALUES ($1, $4, 1, 1, 'One'), ($2, $4, 1, 2, 'Two'), ($3, $4, 1, 3, 'Three')
	`, episodeIDs[0], episodeIDs[1], episodeIDs[2], seriesID); err != nil {
		t.Fatalf("seed episodes: %v", err)
	}

	repo := NewFileRepository(pool)
	// Reserve a lower file ID for the tie test, but leave this file
	// unlinked until the span alone has served the second episode.
	direct, err := repo.Upsert(ctx, models.MediaFile{
		ContentID:     seriesID,
		MediaFolderID: folderID,
		FilePath:      fmt.Sprintf("/tmp/multi-episode-%d/Season 01/Show - S01E02.mkv", suffix),
		FileSize:      1024,
		SeasonNumber:  1,
		EpisodeNumber: 2,
		Resolution:    "1080p",
		CodecAudio:    "aac",
	})
	if err != nil {
		t.Fatalf("upsert direct file: %v", err)
	}
	file, err := repo.Upsert(ctx, models.MediaFile{
		ContentID:         seriesID,
		MediaFolderID:     folderID,
		FilePath:          fmt.Sprintf("/tmp/multi-episode-%d/Season 01/Show - S01E01-E02.mkv", suffix),
		FileSize:          1024,
		SeasonNumber:      1,
		EpisodeNumber:     1,
		PresentationKind:  "multi_episode",
		MultiEpisodeStart: 1,
		MultiEpisodeEnd:   2,
	})
	if err != nil {
		t.Fatalf("upsert file: %v", err)
	}
	if err := repo.UpdateEpisodeLink(ctx, file.ID, file.FilePath, episodeIDs[0], 1, 1); err != nil {
		t.Fatalf("link file: %v", err)
	}
	assertEpisodeMemberships(t, ctx, pool, folderID, episodeIDs[:2])

	spanned, err := repo.GetByEpisodeID(ctx, episodeIDs[1])
	if err != nil {
		t.Fatalf("files of the spanned episode: %v", err)
	}
	if len(spanned) != 1 || spanned[0].ID != file.ID {
		t.Fatalf("spanned episode files = %v, want file %d", spanned, file.ID)
	}
	grouped, err := repo.ListByEpisodeIDs(ctx, episodeIDs)
	if err != nil {
		t.Fatalf("files by episodes: %v", err)
	}
	if len(grouped[episodeIDs[0]]) != 1 || len(grouped[episodeIDs[1]]) != 1 || len(grouped[episodeIDs[2]]) != 0 {
		t.Fatalf("files by episode = %v, want the file under the first two episodes only", grouped)
	}
	assertEpisodeListFiles(t, ctx, pool, repo, file.ID, episodeIDs)

	assertSpannedEpisodeReaders(t, ctx, pool, file.ID, folderID, episodeIDs[1])

	t.Run("season shuffle follows the visible rows", func(t *testing.T) {
		ctx := t.Context()
		owner := shuffle.Owner{ProfileID: seriesID}
		if err := pool.QueryRow(ctx, `INSERT INTO users (role, username) VALUES ('user', $1) RETURNING id`, seriesID).Scan(&owner.UserID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM users WHERE id = $1`, owner.UserID) })
		if _, err := pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Viewer')`, owner.ProfileID, owner.UserID); err != nil {
			t.Fatal(err)
		}
		service := shuffle.NewService(pool, nil)
		scope := shuffle.Scope{Kind: shuffle.ScopeSeason, ID: seriesID + "-S1"}
		check := func(wantNext string) {
			t.Helper()
			got, err := service.Create(ctx, owner, catalog.AccessFilter{}, scope)
			if err != nil {
				t.Fatal(err)
			}
			picks := []string{got.CurrentContentID, got.NextContentID}
			slices.Sort(picks)
			if !slices.Equal(picks, []string{episodeIDs[0], wantNext}) {
				t.Fatalf("shuffle picks = %v, want E01 and %s", picks, wantNext)
			}
		}
		check(episodeIDs[0]) // The only version of E01 also plays E02.
		// With a standalone E01, E02 has a row of its own even though
		// the combined file is still its only playable version.
		if err := repo.UpdateEpisodeLink(ctx, direct.ID, direct.FilePath, episodeIDs[0], 1, 1); err != nil {
			t.Fatal(err)
		}
		check(episodeIDs[1])
		// The season list keeps that row when the standalone E01 is in a
		// switched-off library, so the shuffle does too.
		var offID int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, false) RETURNING id`, seriesID+"-off").Scan(&offID); err != nil {
			t.Fatal(err)
		}
		move := func(ctx context.Context, folder int) error {
			_, err := pool.Exec(ctx, `UPDATE media_files SET media_folder_id = $2 WHERE id = $1`, direct.ID, folder)
			return err
		}
		t.Cleanup(func() {
			ctx := context.WithoutCancel(ctx)
			if err := move(ctx, folderID); err != nil {
				t.Error(err)
			}
			_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, offID)
		})
		if err := move(ctx, offID); err != nil {
			t.Fatal(err)
		}
		check(episodeIDs[1])
	})

	if err := repo.UpdateEpisodeLink(ctx, direct.ID, direct.FilePath, episodeIDs[1], 1, 2); err != nil {
		t.Fatalf("link direct file: %v", err)
	}
	assertOverlayTie(t, ctx, pool, repo, seriesID, episodeIDs[1])
	if _, err := pool.Exec(ctx, `DELETE FROM media_files WHERE id = $1`, direct.ID); err != nil {
		t.Fatalf("remove direct tie fixture: %v", err)
	}

	// A folder reconcile restores a lost membership of a spanned episode.
	if _, err := pool.Exec(ctx, `DELETE FROM episode_libraries WHERE episode_id = $1`, episodeIDs[1]); err != nil {
		t.Fatalf("drop spanned membership: %v", err)
	}
	memberships := catalog.NewEpisodeLibraryRepository(pool)
	if _, err := memberships.ReconcileFolderMembership(ctx, folderID); err != nil {
		t.Fatalf("reconcile folder: %v", err)
	}
	assertEpisodeMemberships(t, ctx, pool, folderID, episodeIDs[:2])

	if _, err := pool.Exec(ctx, `UPDATE media_files SET missing_since = NOW() WHERE id = $1`, file.ID); err != nil {
		t.Fatalf("mark file missing: %v", err)
	}
	// A scoped scan names the file's own episode; the spanned one goes too.
	if _, err := memberships.RemoveStaleEpisodeMemberships(ctx, folderID, episodeIDs[:1]); err != nil {
		t.Fatalf("remove stale memberships: %v", err)
	}
	assertEpisodeMemberships(t, ctx, pool, folderID, nil)
}

// Replacing a span must keep each episode's own arrival, even if a later
// episode returns first or a scan stops after linking the replacement file.
func TestMultiEpisodeReplacementKeepsAddedDatesDB(t *testing.T) {
	pool := newScannerTestPool(t)
	repo := NewFileRepository(pool)
	for _, tc := range []struct {
		name  string
		files [][2]int
	}{
		{"combined", [][2]int{{1, 4}}},
		{"split", [][2]int{{3, 3}, {2, 2}, {1, 1}}},
		{"mixed", [][2]int{{2, 3}, {1, 1}}},
		{"repair after interruption", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			series := fmt.Sprintf("span-%d", time.Now().UnixNano())
			folder := seedDeadRootTestFolder(t, pool, "series", series)
			other := seedDeadRootTestFolder(t, pool, "series", series+"-other")
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := pool.Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Span')`, series)
			t.Cleanup(func() {
				_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM media_items WHERE content_id = $1`, series)
			})
			// Shown as season two, numbered by season one on disk.
			exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, file_season_number, file_episode_number)
				SELECT $1::text || '-' || n, $1, 2, 21 - n, 1, n FROM generate_series(1, 5) n`, series)
			exec(`INSERT INTO scan_runs (id, media_folder_id, mode, status)
				SELECT $1::text || '-' || n, $2, 'library', 'completed' FROM generate_series(1, 4) n`, series, folder)
			add := func(label string, library, start, end int) {
				t.Helper()
				exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, season_number, episode_number,
						multi_episode_start, multi_episode_end, created_at)
					VALUES ($1, $2, $3, 1, $4, CASE WHEN $5::int > $4 THEN $4 END, CASE WHEN $5 > $4 THEN $5 END, '2026-12-18 00:00Z')`,
					series, library, fmt.Sprintf("/%s/%s-%d.mkv", series, label, start), start, end)
			}
			link := func() {
				t.Helper()
				if _, err := repo.BulkLinkEpisodesBySeries(ctx, series); err != nil {
					t.Fatal(err)
				}
			}
			add("old", folder, 1, 4)
			add("independent", folder, 4, 4)
			link()
			exec(`UPDATE episode_libraries el SET first_seen_at = '2026-10-01 00:00Z'::timestamptz + e.file_episode_number * interval '1 day',
					first_seen_scan_run_id = e.content_id
				FROM episodes e WHERE e.content_id = el.episode_id AND el.media_folder_id = $1`, folder)
			exec(`UPDATE media_files SET missing_since = now() WHERE media_folder_id = $1 AND multi_episode_end = 4`, folder)
			memberships := catalog.NewEpisodeLibraryRepository(pool)
			if n, err := memberships.RemoveStaleEpisodeMemberships(ctx, folder, []string{series + "-1"}); err != nil || n != 3 {
				t.Fatalf("removed %d, want 3 (E4 still has a file): %v", n, err)
			}

			// A new copy in another library must neither inherit nor spend E2's date.
			add("other", other, 2, 2)
			link()
			check := func(library, number int, want time.Time, run string) {
				t.Helper()
				var at, catalogAt time.Time
				var gotRun string
				if err := pool.QueryRow(ctx, `SELECT el.first_seen_at, c.added_at, COALESCE(el.first_seen_scan_run_id, '')
					FROM episode_libraries el JOIN episode_catalog_entries c USING (episode_id, media_folder_id)
					WHERE el.media_folder_id = $1 AND el.episode_id = $2`, library, fmt.Sprintf("%s-%d", series, number)).
					Scan(&at, &catalogAt, &gotRun); err != nil {
					t.Fatal(err)
				}
				if !at.Equal(want) || !catalogAt.Equal(want) || gotRun != run {
					t.Errorf("E%d: membership %v, catalog %v, scan %q, want %v and %q", number, at, catalogAt, gotRun, want, run)
				}
			}
			replaced := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
			check(other, 2, replaced, "")
			if tc.files == nil {
				// The original file came back, but the scan stopped before
				// restoring memberships. The next pass sees a present file.
				exec(`UPDATE media_files SET missing_since = NULL WHERE media_folder_id = $1`, folder)
				if err := NewScanner(repo, "", nil, 1, false, time.Hour).syncPresentLibraryState(ctx, folder); err != nil {
					t.Fatal(err)
				}
			}
			for _, file := range tc.files {
				add("new", folder, file[0], file[1])
				link()
			}
			for n := 1; n <= 4; n++ {
				check(folder, n, time.Date(2026, 10, 1+n, 0, 0, 0, 0, time.UTC), fmt.Sprintf("%s-%d", series, n))
			}
			add("extended", folder, 4, 5)
			link()
			check(folder, 5, replaced, "")
		})
	}
}

// assertSpannedEpisodeReaders checks that the card play target, the poster
// badges, and the catalog entry that technical filters read see a
// multi-episode file under a later episode of its range.
func assertSpannedEpisodeReaders(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fileID, folderID int, episodeID string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `UPDATE media_files SET resolution = '1080p', codec_audio = 'eac3' WHERE id = $1`, fileID); err != nil {
		t.Fatalf("probe file: %v", err)
	}
	card := catalog.PlayableTargetInput{ContentID: episodeID, Type: "episode"}
	targets, err := catalog.NewPlayableTargetResolver(pool).Resolve(ctx, catalog.PlayableTargetQuery{
		UserID: 1, ProfileID: "multi-episode", Items: []catalog.PlayableTargetInput{card},
	})
	if err != nil {
		t.Fatalf("resolve play target: %v", err)
	}
	if targets[card.Key()] != episodeID {
		t.Fatalf("spanned episode play target = %q, want %q", targets[card.Key()], episodeID)
	}
	summaries, err := catalog.ListOverlaySummaries(ctx, pool, []string{episodeID}, catalog.AccessFilter{})
	if err != nil {
		t.Fatalf("overlay summaries: %v", err)
	}
	if summaries[episodeID] == nil {
		t.Fatalf("spanned episode has no overlay summary")
	}
	var resolutionCodes []string
	if err := pool.QueryRow(ctx, `
		SELECT resolution_codes FROM episode_catalog_entries
		WHERE episode_id = $1 AND media_folder_id = $2
	`, episodeID, folderID).Scan(&resolutionCodes); err != nil {
		t.Fatalf("spanned episode catalog entry: %v", err)
	}
	if len(resolutionCodes) == 0 {
		t.Fatalf("spanned episode catalog entry has no resolution")
	}
}

// The direct file has a lower file ID, but the span has the lower
// episode ID. Both badge queries and both scanner projections must agree.
func assertOverlayTie(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repo *FileRepository, seriesID, episodeID string) {
	t.Helper()
	summaries, err := catalog.ListOverlaySummaries(ctx, pool, []string{seriesID, episodeID}, catalog.AccessFilter{})
	if err != nil {
		t.Fatalf("overlay summaries: %v", err)
	}
	for _, id := range []string{seriesID, episodeID} {
		if summaries[id] == nil || summaries[id].Audio != "EAC3" {
			t.Fatalf("%s badges = %+v, want the spanning file's EAC3", id, summaries[id])
		}
	}
	byContent, err := repo.ListOverlayFilesByContentIDs(ctx, []string{seriesID})
	if err != nil {
		t.Fatalf("overlay files by content: %v", err)
	}
	byEpisode, err := repo.ListOverlayFilesByEpisodeIDs(ctx, []string{episodeID})
	if err != nil {
		t.Fatalf("overlay files by episode: %v", err)
	}
	fullContent, err := repo.ListByContentIDs(ctx, []string{seriesID})
	if err != nil {
		t.Fatalf("full files by content: %v", err)
	}
	fullEpisode, err := repo.ListByEpisodeIDs(ctx, []string{episodeID})
	if err != nil {
		t.Fatalf("full files by episode: %v", err)
	}
	for _, fallback := range []struct {
		name  string
		id    string
		files []*models.MediaFile
	}{
		{"light", seriesID, byContent[seriesID]},
		{"light", episodeID, byEpisode[episodeID]},
		{"full", seriesID, fullContent[seriesID]},
		{"full", episodeID, fullEpisode[episodeID]},
	} {
		if got := overlays.BuildSummary(fallback.files); !reflect.DeepEqual(got, summaries[fallback.id]) {
			t.Fatalf("%s %s fallback overlay summary = %+v, SQL summary %+v", fallback.name, fallback.id, got, summaries[fallback.id])
		}
	}
}

// assertEpisodeListFiles checks that the narrow projection a season's episode
// list reads agrees with full rows on every field the list renders, including
// a rejected probe.
func assertEpisodeListFiles(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repo *FileRepository, fileID int, episodeIDs []string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `UPDATE media_files SET probe_failed_at = NOW(), probe_updated_at = NULL WHERE id = $1`, fileID); err != nil {
		t.Fatalf("reject probe: %v", err)
	}
	full, err := repo.ListByEpisodeIDs(ctx, episodeIDs)
	if err != nil {
		t.Fatalf("full files by episodes: %v", err)
	}
	listed, err := repo.ListEpisodeListFilesByEpisodeIDs(ctx, episodeIDs)
	if err != nil {
		t.Fatalf("episode list files by episodes: %v", err)
	}
	type rendered struct {
		ID, FolderID         int
		Path, Resolution     string
		Size                 int64
		Rejected             bool
		EpisodeID            string
		RangeStart, RangeEnd int
	}
	view := func(files []*models.MediaFile) []rendered {
		out := make([]rendered, 0, len(files))
		for _, f := range files {
			out = append(out, rendered{f.ID, f.MediaFolderID, f.FilePath, f.Resolution, f.FileSize, f.ProbeRejected(),
				f.EpisodeID, f.MultiEpisodeStart, f.MultiEpisodeEnd})
		}
		return out
	}
	for _, episodeID := range episodeIDs {
		if got, want := view(listed[episodeID]), view(full[episodeID]); !slices.Equal(got, want) {
			t.Fatalf("episode list files of %s = %+v, want %+v", episodeID, got, want)
		}
	}
	if files := listed[episodeIDs[0]]; len(files) != 1 || !files[0].ProbeRejected() {
		t.Fatalf("episode list files = %+v, want the rejected file", files)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_files SET probe_failed_at = NULL WHERE id = $1`, fileID); err != nil {
		t.Fatalf("clear probe failure: %v", err)
	}
}

func assertEpisodeMemberships(t *testing.T, ctx context.Context, pool *pgxpool.Pool, folderID int, want []string) {
	t.Helper()
	var got []string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(array_agg(episode_id ORDER BY episode_id), ARRAY[]::text[])
		FROM episode_libraries
		WHERE media_folder_id = $1
	`, folderID).Scan(&got); err != nil {
		t.Fatalf("load episode memberships: %v", err)
	}
	want = slices.Sorted(slices.Values(want))
	if !slices.Equal(got, want) {
		t.Fatalf("episode memberships = %v, want %v", got, want)
	}
}
