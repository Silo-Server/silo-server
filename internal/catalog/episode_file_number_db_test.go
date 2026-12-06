package catalog

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"
)

// A show in another order than its files: the row whose file numbers are
// 2×1 is the episode a file named S02E01 holds, even though another row shows
// 2×1. A row with file numbers of its own is never found by its shown ones.
func TestGetBySeriesAndFileNumberDB(t *testing.T) {
	ctx := context.Background()
	pool := newTestPool(t)
	suffix := time.Now().UnixNano()
	seriesID := fmt.Sprintf("file-number-lookup-%d", suffix)
	named := seriesID + "-s1e21"
	shown := seriesID + "-s2e1"
	plain := seriesID + "-s1e1"
	moved := seriesID + "-s3e5"
	stale := seriesID + "-s4e1"
	dropped := seriesID + "-s5e9"
	listed := seriesID + "-s5e1"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, seriesID)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'series', 'File Number Lookup', 'matched', '{}'::text[])`, seriesID); err != nil {
		t.Fatalf("seed series: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, file_season_number, file_episode_number, title)
		VALUES ($1, $4, 1, 21, 2, 1, 'Named S02E01'),
		       ($2, $4, 2, 1, 17, 1, 'Shown S2E1'),
		       ($3, $4, 1, 1, NULL, NULL, 'Pilot'),
		       ($5, $4, 3, 5, 4, 1, 'Moved S04E01'),
		       ($6, $4, 4, 1, NULL, NULL, 'Shown S4E1')`, named, shown, plain, seriesID, moved, stale); err != nil {
		t.Fatalf("seed episodes: %v", err)
	}
	// An earlier order filed the dropped episode as S05E01; the order no
	// longer lists it.
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, file_season_number, file_episode_number, title, unlisted)
		VALUES ($1, $3, 5, 9, 5, 1, 'Dropped', true),
		       ($2, $3, 5, 1, NULL, NULL, 'Listed S5E1', false)`, dropped, listed, seriesID); err != nil {
		t.Fatalf("seed episodes: %v", err)
	}

	repo := NewEpisodeRepository(pool)
	for _, tc := range []struct {
		season, episode int
		want            string
	}{
		{2, 1, named},  // file numbers win over the row shown at 2×1
		{17, 1, shown}, // the row shown at 2×1, by its own file numbers
		{1, 1, plain},  // no file numbers: the shown numbers
		{1, 21, ""},    // the row has file numbers, so its shown ones don't match
		{4, 1, moved},  // both probes match: the file numbers win
		{5, 1, listed}, // an unlisted row's file numbers name no file
	} {
		got, err := repo.GetBySeriesAndFileNumber(ctx, seriesID, tc.season, tc.episode)
		if tc.want == "" {
			if !errors.Is(err, ErrEpisodeNotFound) {
				t.Errorf("%d×%d = %v, %v; want ErrEpisodeNotFound", tc.season, tc.episode, got, err)
			}
			continue
		}
		if err != nil || got.ContentID != tc.want {
			t.Errorf("%d×%d = %v, %v; want %s", tc.season, tc.episode, got, err, tc.want)
		}
	}
}

// A series in DVD order: the episode TVDB's default order numbers 1×8 is
// shown at 1×12, and another one is shown at 1×8. A watch service's 1×8 is
// the first. A parked (unlisted) row is never found.
func TestGetBySeriesAndProviderNumberDB(t *testing.T) {
	ctx := context.Background()
	pool := newTestPool(t)
	seriesID := fmt.Sprintf("provider-number-lookup-%d", time.Now().UnixNano())
	renumbered, shown, plain, parked := seriesID+"-s1e12", seriesID+"-s1e8", seriesID+"-s1e1", seriesID+"-s1e30"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, seriesID)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'series', 'Provider Number Lookup', 'matched', '{}'::text[])`, seriesID); err != nil {
		t.Fatalf("seed series: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, provider_season_number, provider_episode_number, unlisted, title)
		VALUES ($1, $5, 1, 12, 1, 8, false, 'TVDB 1x8'),
		       ($2, $5, 1, 8, 1, 3, false, 'TVDB 1x3'),
		       ($3, $5, 1, 1, NULL, NULL, false, 'Pilot'),
		       ($4, $5, 1, 30, 1, 30, true, 'Parked')`, renumbered, shown, plain, parked, seriesID); err != nil {
		t.Fatalf("seed episodes: %v", err)
	}

	repo := NewEpisodeRepository(pool)
	for _, tc := range []struct {
		season, episode int
		want            string
	}{
		{1, 8, renumbered}, // provider numbers win over the row shown at 1×8
		{1, 1, plain},      // no provider numbers: the shown numbers
		{1, 12, ""},        // the row has provider numbers, so its shown ones don't match
		{1, 30, ""},        // unlisted
	} {
		got, err := repo.GetBySeriesAndProviderNumber(ctx, seriesID, tc.season, tc.episode)
		if tc.want == "" {
			if !errors.Is(err, ErrEpisodeNotFound) {
				t.Errorf("%d×%d = %v, %v; want ErrEpisodeNotFound", tc.season, tc.episode, got, err)
			}
			continue
		}
		if err != nil || got.ContentID != tc.want {
			t.Errorf("%d×%d = %v, %v; want %s", tc.season, tc.episode, got, err, tc.want)
		}
	}
}

// The batch form of GetBySeriesAndProviderNumber, which MDBList episode lists
// resolve through: the same DVD-order series, plus a second series sharing
// numbers, so a ref only ever finds an episode of its own series.
func TestListByProviderNumbersDB(t *testing.T) {
	ctx := context.Background()
	pool := newTestPool(t)
	seriesID := fmt.Sprintf("provider-numbers-batch-%d", time.Now().UnixNano())
	otherID := seriesID + "-other"
	renumbered, shown, plain, parked, otherPilot := seriesID+"-s1e12", seriesID+"-s1e8", seriesID+"-s1e1", seriesID+"-s1e30", otherID+"-s1e1"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{seriesID, otherID})
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'series', 'Provider Numbers Batch', 'matched', '{}'::text[]),
		       ($2, 'series', 'Provider Numbers Other', 'matched', '{}'::text[])`, seriesID, otherID); err != nil {
		t.Fatalf("seed series: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, provider_season_number, provider_episode_number, unlisted, title)
		VALUES ($1, $5, 1, 12, 1, 8, false, 'TVDB 1x8'),
		       ($2, $5, 1, 8, 1, 3, false, 'TVDB 1x3'),
		       ($3, $5, 1, 1, NULL, NULL, false, 'Pilot'),
		       ($4, $5, 1, 30, 1, 30, true, 'Parked'),
		       ($6, $7, 1, 1, NULL, NULL, false, 'Other Pilot')`,
		renumbered, shown, plain, parked, seriesID, otherPilot, otherID); err != nil {
		t.Fatalf("seed episodes: %v", err)
	}

	ref := func(series string, season, episode int) EpisodeProviderNumber {
		return EpisodeProviderNumber{SeriesID: series, Season: season, Episode: episode}
	}
	want := map[EpisodeProviderNumber]string{
		ref(seriesID, 1, 8): renumbered, // provider numbers win over the row shown at 1×8
		ref(seriesID, 1, 1): plain,      // no provider numbers: the shown numbers
		ref(otherID, 1, 1):  otherPilot, // same numbers, the other series' episode
	}
	refs := []EpisodeProviderNumber{
		ref(seriesID, 1, 8), ref(seriesID, 1, 1), ref(otherID, 1, 1),
		ref(seriesID, 1, 12), // the row has provider numbers, so its shown ones don't match
		ref(seriesID, 1, 30), // unlisted
	}
	got, err := NewEpisodeRepository(pool).ListByProviderNumbers(ctx, refs)
	if err != nil {
		t.Fatalf("ListByProviderNumbers: %v", err)
	}
	if !maps.Equal(got, want) {
		t.Fatalf("ListByProviderNumbers = %v, want %v", got, want)
	}
}

// A multi-episode file spans the listed episode at a file place, not a parked
// (unlisted) row that kept that place from an earlier order: the parked row
// would otherwise be marked watched with the file and counted as playable.
func TestSpannedEpisodesSkipAParkedEpisodeDB(t *testing.T) {
	ctx := context.Background()
	pool := newTestPool(t)
	suffix := time.Now().UnixNano()
	seriesID := fmt.Sprintf("span-parked-%d", suffix)
	first, listed, parked := seriesID+"-s1e1", seriesID+"-s1e2", seriesID+"-s1e9"
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`,
		fmt.Sprintf("span parked %d", suffix)).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id = $1`, seriesID)
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'series', 'Span Parked', 'matched', '{}'::text[])`, seriesID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, file_season_number, file_episode_number, title, unlisted)
		VALUES ($1, $4, 1, 1, NULL, NULL, 'First', false),
		       ($2, $4, 1, 2, NULL, NULL, 'Listed', false),
		       ($3, $4, 1, 9, 1, 2, 'Parked', true)`, first, listed, parked, seriesID); err != nil {
		t.Fatal(err)
	}
	var fileID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_files (content_id, media_folder_id, file_path, season_number, episode_number,
		                         multi_episode_start, multi_episode_end, episode_id)
		VALUES ($1, $2, $3, 1, 1, 1, 2, $4) RETURNING id`,
		seriesID, folderID, fmt.Sprintf("/span-parked-%d/S01E01-E02.mkv", suffix), first).Scan(&fileID); err != nil {
		t.Fatal(err)
	}

	got, err := NewEpisodeRepository(pool).SpannedEpisodeIDs(ctx, fileID)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != fmt.Sprint([]string{listed}) {
		t.Errorf("spanned = %v, want only the listed %s", got, listed)
	}
}
