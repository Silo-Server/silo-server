package catalog

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSeriesSeasonAvailabilityDatabase(t *testing.T) {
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
	series, disabled, other := seedSeasonAvailabilityFixture(t, pool)
	repo := NewItemRepository(pool)
	bySeries, err := repo.SeriesSeasonAvailability(ctx, []string{series, series + "-absent"}, AccessFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(bySeries) != 1 {
		t.Fatalf("series = %d, want only the one with episodes", len(bySeries))
	}
	got := bySeries[series]
	want := map[int]SeasonAvailability{
		1:  {Aired: 2, Total: 2, Have: 2, HaveAired: 2},              // complete
		2:  {Aired: 1, Upcoming: 1, Total: 2, Have: 0, HaveAired: 0}, // its file is in a disabled library; e2 has not aired
		3:  {Aired: 0, Total: 1, Have: 1, HaveAired: 0},              // no air dates yet
		4:  {Aired: 3, Upcoming: 1, Total: 4, Have: 3, HaveAired: 2}, // e2 through the multi-episode file; e3 missing
		5:  {Aired: 0, Upcoming: 2, Total: 2, Have: 1, HaveAired: 0}, // dated, not aired yet
		6:  {Aired: 2, Total: 2, Have: 2, HaveAired: 2},              // 1080p and 2160p, both present
		7:  {Aired: 2, Total: 2, Have: 2, HaveAired: 2},              // 2160p file spans both episodes
		8:  {Aired: 12, Total: 12, Have: 11, HaveAired: 11},          // an E01-E12 file serves E01-E11 only (MaxEpisodeSpan)
		9:  {Aired: 4, Total: 4, Have: 4, HaveAired: 4},              // a parked row spanned under a listed twin is not counted
		10: {Aired: 2, Total: 2, Have: 1, HaveAired: 1},              // a spanned parked row with no listed twin is
		11: {Aired: 2, Total: 2, Have: 1, HaveAired: 1},              // so is a spanned scanner_fallback row with a twin
		12: {Aired: 2, Total: 2, Have: 1, HaveAired: 1},              // and one whose only twin is in another series
	}
	if len(got) != len(want) {
		t.Fatalf("seasons = %+v, want %+v (specials excluded)", got, want)
	}
	for season, w := range want {
		if got[season] != w {
			t.Errorf("season %d = %+v, want %+v", season, got[season], w)
		}
	}

	// A viewer allowed only the disabled library must not count the enabled
	// holdings that made season 1 complete for an unrestricted query.
	scoped, err := repo.SeriesSeasonAvailability(ctx, []string{series}, AccessFilter{AllowedLibraryIDs: []int{disabled}})
	if err != nil {
		t.Fatal(err)
	}
	for season := range want {
		if _, ok := scoped[series][season]; !ok {
			t.Fatalf("allowlist missing season %d", season)
		}
	}
	if scoped[series][1].Total != 2 {
		t.Fatalf("allowlist: season 1 total = %d, want 2", scoped[series][1].Total)
	}
	if scoped[series][1].Have != 0 {
		t.Fatalf("allowlist excluding enabled library: season 1 have = %d, want 0", scoped[series][1].Have)
	}
	if scoped[series][2].Have != 0 {
		// Season 2's only file is in the disabled (and allowed) folder, but
		// that folder is not enabled, so presence stays empty.
		t.Fatalf("disabled folder in allowlist: season 2 have = %d, want 0", scoped[series][2].Have)
	}

	// A library-scoped read (catalog.scope_versions_to_library) counts only
	// files in the presentation library, as the scoped season list does.
	// Without ScopeFilesToLibrary the presentation library narrows nothing.
	for _, tc := range []struct {
		scope bool
		have  int
	}{{scope: true, have: 0}, {scope: false, have: 2}} {
		got, err := repo.SeriesSeasonAvailability(ctx, []string{series}, AccessFilter{PresentationLibraryID: &other, ScopeFilesToLibrary: tc.scope})
		if err != nil {
			t.Fatal(err)
		}
		if got[series][1].Have != tc.have || got[series][4].Have != tc.have/2*3 {
			t.Errorf("scoped=%v: season 1 have %d, season 4 have %d; want %d and %d",
				tc.scope, got[series][1].Have, got[series][4].Have, tc.have, tc.have/2*3)
		}
	}

	// A 1080p ceiling keeps the 1080p episode and drops the 2160p-only episode
	// and the 2160p multi-episode file. A 2160p ceiling still counts both.
	cappedWant := map[int]SeasonAvailability{}
	for season, availability := range want {
		cappedWant[season] = availability
	}
	cappedWant[6] = SeasonAvailability{Aired: 2, Total: 2, Have: 1, HaveAired: 1}
	cappedWant[7] = SeasonAvailability{Aired: 2, Total: 2, Have: 0, HaveAired: 0}
	for _, tc := range []struct {
		ceiling string
		want    map[int]SeasonAvailability
	}{
		{ceiling: "1080p", want: cappedWant},
		{ceiling: "2160p", want: want},
	} {
		got, err := repo.SeriesSeasonAvailability(ctx, []string{series}, AccessFilter{MaxPlaybackQuality: tc.ceiling})
		if err != nil {
			t.Fatal(err)
		}
		if len(got[series]) != len(tc.want) {
			t.Fatalf("%s seasons = %+v, want %+v", tc.ceiling, got[series], tc.want)
		}
		for season, w := range tc.want {
			if got[series][season] != w {
				t.Errorf("%s season %d = %+v, want %+v", tc.ceiling, season, got[series][season], w)
			}
		}
	}
}

// A series shown in another order can put a multi-episode file's first
// episode in Specials while the file still covers a regular episode: that
// episode counts as held.
func TestSeasonAvailabilityCountsAFileAnchoredInSpecialsDB(t *testing.T) {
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
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	series := "series-specials-anchor-" + suffix
	folder := 890000 + int(time.Now().UnixNano()%9000)
	seed := func(stmt string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE media_folder_id = $1`, folder)
		_, _ = pool.Exec(context.Background(), `DELETE FROM episodes WHERE series_id = $1`, series)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, series)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder)
	})
	seed(`INSERT INTO media_folders (id, type, name, enabled) VALUES ($1, 'tvshows', 'Specials anchor', true)`, folder)
	seed(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Specials anchor')`, series)
	// The files are named in the default order, S01E01-E02 on the pilot; the
	// series shows the pilot in Specials and the provider's S01E02 as S01E01.
	seed(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, file_season_number, file_episode_number, air_date)
		VALUES ($1::text || '-pilot', $1::text, 0, 1, 1, 1, DATE '2020-01-01'),
		       ($1::text || '-second', $1::text, 1, 1, 1, 2, DATE '2020-01-08')`, series)
	seed(`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1::text || '-pilot', $2)`, series, folder)
	seed(`INSERT INTO media_files (media_folder_id, file_path, episode_id, resolution, multi_episode_start, multi_episode_end)
		VALUES ($1, $2, $3, '1080p', 1, 2)`, folder, "/specials-anchor/"+suffix+"/S01E01-E02.mkv", series+"-pilot")

	got, err := NewItemRepository(pool).SeriesSeasonAvailability(ctx, []string{series}, AccessFilter{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]SeasonAvailability{1: {Aired: 1, Total: 1, Have: 1, HaveAired: 1}}
	if fmt.Sprint(got[series]) != fmt.Sprint(want) {
		t.Errorf("seasons = %+v, want %+v", got[series], want)
	}
}

// seedSeasonAvailabilityFixture stores one series whose seasons cover each
// presence rule TestSeriesSeasonAvailabilityDatabase checks, and returns it
// with a disabled library and an enabled library that holds none of its files.
func seedSeasonAvailabilityFixture(t *testing.T, pool *pgxpool.Pool) (series string, disabled, other int) {
	t.Helper()
	ctx := t.Context()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	series = "series-season-test-" + suffix
	enabled := 880000 + int(time.Now().UnixNano()%9000)
	disabled = enabled + 1
	seed := func(stmt string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	other = enabled + 2
	seed(`INSERT INTO media_folders (id, type, name, enabled) VALUES ($1, 'tvshows', 'Season test', true), ($2, 'tvshows', 'Season test off', false), ($3, 'tvshows', 'Season test other', true)`, enabled, disabled, other)
	seed(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Season test')`, series)
	seed(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, air_date)
		SELECT $1::text || v.suffix, $1::text, v.season, v.episode, v.aired
		FROM (VALUES ('-s0e1', 0, 1, DATE '2020-01-01'), ('-s1e1', 1, 1, DATE '2020-01-01'), ('-s1e2', 1, 2, DATE '2020-01-08'),
		             ('-s2e1', 2, 1, DATE '2021-01-01'), ('-s2e2', 2, 2, DATE '2999-01-01'), ('-s3e1', 3, 1, NULL::date))
		     AS v(suffix, season, episode, aired)`, series)
	seed(`INSERT INTO episode_libraries (episode_id, media_folder_id)
		VALUES ($1::text || '-s0e1', $2), ($1::text || '-s1e1', $2), ($1::text || '-s1e2', $2), ($1::text || '-s2e1', $3), ($1::text || '-s3e1', $2)`,
		series, enabled, disabled)
	// Season 4: one file spans e1-e2 and links to e1 only; e3 aired but is
	// missing, and e4 is present ahead of its air date, so it must not stand
	// in for e3.
	seed(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, air_date)
		SELECT $1::text || v.suffix, $1::text, 4, v.episode, v.aired
		FROM (VALUES ('-s4e1', 1, DATE '2022-01-01'), ('-s4e2', 2, DATE '2022-01-08'), ('-s4e3', 3, DATE '2022-01-15'), ('-s4e4', 4, DATE '2999-01-01'))
		     AS v(suffix, episode, aired)`, series)
	seed(`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1::text || '-s4e1', $2), ($1::text || '-s4e4', $2)`, series, enabled)
	// Season 5 is dated but has not aired; one episode arrived early.
	seed(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, air_date)
		SELECT $1::text || v.suffix, $1::text, 5, v.episode, v.aired
		FROM (VALUES ('-s5e1', 1, DATE '2999-01-01'), ('-s5e2', 2, DATE '2999-01-08')) AS v(suffix, episode, aired)`, series)
	seed(`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1::text || '-s5e1', $2)`, series, enabled)
	// Season 6 has one 1080p episode and one 2160p-only episode. Season 7 is a
	// 2160p file spanning both episodes, linked to the first.
	seed(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, air_date)
		SELECT $1::text || v.suffix, $1::text, v.season, v.episode, DATE '2023-01-01'
		FROM (VALUES ('-s6e1', 6, 1), ('-s6e2', 6, 2), ('-s7e1', 7, 1), ('-s7e2', 7, 2))
		     AS v(suffix, season, episode)`, series)
	seed(`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES
		($1::text || '-s6e1', $2), ($1::text || '-s6e2', $2), ($1::text || '-s7e1', $2)`, series, enabled)
	fileID := time.Now().UnixNano()
	seed(`INSERT INTO media_files (id, media_folder_id, file_path, episode_id, resolution, multi_episode_start, multi_episode_end)
		VALUES ($1, $2, $3, $4, '1080p', 1, 2)`, fileID, enabled, "/season-test/"+suffix+"/S04E01-E02.mkv", series+"-s4e1")
	seed(`INSERT INTO media_files (media_folder_id, file_path, episode_id, resolution)
		SELECT $2, '/season-test/' || $1 || v.path, $3::text || v.episode, v.resolution
		FROM (VALUES
			('/S01E01.mkv', '-s1e1', '1080p'),
			('/S01E02.mkv', '-s1e2', '1080p'),
			('/S03E01.mkv', '-s3e1', '1080p'),
			('/S04E04.mkv', '-s4e4', '1080p'),
			('/S05E01.mkv', '-s5e1', '1080p'),
			('/S06E01.mkv', '-s6e1', '1080p'),
			('/S06E02.mkv', '-s6e2', '2160p')) AS v(path, episode, resolution)`,
		suffix, enabled, series)
	seed(`INSERT INTO media_files (media_folder_id, file_path, episode_id, resolution, multi_episode_start, multi_episode_end)
		VALUES ($1, $2, $3, '2160p', 1, 2)`, enabled, "/season-test/"+suffix+"/S07E01-E02.mkv", series+"-s7e1")
	// Season 8: one file claims E01-E12. Playback serves an episode from a
	// spanning file at most MaxEpisodeSpan episodes after the linked one, so
	// E12 has no playable file.
	seed(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, air_date)
		SELECT $1::text || '-s8e' || n, $1::text, 8, n, DATE '2023-06-01' FROM generate_series(1, 12) n`, series)
	seed(`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1::text || '-s8e1', $2)`, series, enabled)
	seed(`INSERT INTO media_files (media_folder_id, file_path, episode_id, resolution, multi_episode_start, multi_episode_end)
		VALUES ($1, $2, $3, '1080p', 1, 12)`, enabled, "/season-test/"+suffix+"/S08E01-E12.mkv", series+"-s8e1")
	seed(`INSERT INTO media_files (media_folder_id, file_path, episode_id, resolution)
		VALUES ($1, $2, $3, '1080p')`, disabled, "/season-test/"+suffix+"/S02E01.mkv", series+"-s2e1")
	seedParkedSpanSeasons(t, seed, series, enabled, suffix)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE file_path LIKE $1 OR id = $2`, "/season-test/"+suffix+"/%", fileID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM episodes WHERE series_id IN ($1, $1 || '-twin')`, series)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN ($1, $1 || '-twin')`, series)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id IN ($1, $2, $3)`, enabled, disabled, other)
	})

	return series, disabled, other
}

// seedParkedSpanSeasons adds seasons 9-12, shown in an explicit order whose
// files are named S19Exx. S19E01-E06 links to 9×1 and S19E02-E04 to 9×2, so
// both files span the parked (unlisted) rows at 19×3 and 19×4. A parked row
// spanned at a place a listed episode of its series now holds is not counted:
// 9×30 (19×3) sits under 9×3. One with no listed twin is (10×31 at 19×4), and
// so is a scanner_fallback row (11×32 at 19×5, twin 9×5) and one whose only
// twin is in another series (12×33 at 19×6). Seasons 10-12 each list one more
// episode with no file, so each count shows the parked row it holds.
func seedParkedSpanSeasons(t *testing.T, seed func(string, ...any), series string, folder int, suffix string) {
	t.Helper()
	seed(`INSERT INTO media_items (content_id, type, title) VALUES ($1 || '-twin', 'series', 'Season test twin')`, series)
	seed(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, file_season_number, file_episode_number,
		                       unlisted, metadata_source, air_date)
		SELECT $1::text || v.suffix, $1::text || v.owner, v.season, v.episode, 19, v.place, v.unlisted, v.source, DATE '2024-01-01'
		FROM (VALUES ('-s9e1', '', 9, 1, 1, false, 'provider'), ('-s9e2', '', 9, 2, 2, false, 'provider'),
		             ('-s9e3', '', 9, 3, 3, false, 'provider'), ('-s9e5', '', 9, 5, 5, false, 'provider'),
		             ('-s9p3', '', 9, 30, 3, true, 'provider'), ('-s10p4', '', 10, 31, 4, true, 'provider'),
		             ('-s11p5', '', 11, 32, 5, true, 'scanner_fallback'), ('-s12p6', '', 12, 33, 6, true, 'provider'),
		             ('-twin-s1e6', '-twin', 1, 6, 6, false, 'provider'))
		     AS v(suffix, owner, season, episode, place, unlisted, source)`, series)
	seed(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, air_date)
		SELECT $1::text || '-s' || n || 'e1', $1::text, n, 1, DATE '2024-01-01' FROM generate_series(10, 12) n`, series)
	seed(`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1::text || '-s9e1', $2), ($1::text || '-s9e2', $2)`, series, folder)
	seed(`INSERT INTO media_files (media_folder_id, file_path, episode_id, resolution, multi_episode_start, multi_episode_end)
		VALUES ($1, $2, $3, '1080p', 1, 6), ($1, $4, $5, '1080p', 2, 4)`,
		folder, "/season-test/"+suffix+"/S19E01-E06.mkv", series+"-s9e1", "/season-test/"+suffix+"/S19E02-E04.mkv", series+"-s9e2")
}

func TestEpisodeMetadataIncompleteSeasonsWithoutEpisodes(t *testing.T) {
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
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	complete := "series-ep-list-complete-" + suffix
	gapped := "series-ep-list-gap-" + suffix
	airedEmpty := "series-ep-list-aired-empty-" + suffix
	announced := "series-ep-list-announced-" + suffix
	ids := []string{complete, gapped, airedEmpty, announced}
	seed := func(stmt string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	seed(`INSERT INTO media_items (content_id, type, title)
		SELECT id, 'series', id FROM unnest($1::text[]) AS id`, ids)
	// gapped: season 2 has no episodes although season 3 has some, so its
	// episode fetch failed. airedEmpty: the last season aired and lists no
	// episodes. announced: the provider lists a next season with no date
	// and no episodes yet, which is how a renewal looks.
	seed(`INSERT INTO seasons (content_id, series_id, season_number, air_date) VALUES
		($1 || '-s1', $1, 1, NULL),
		($2 || '-s1', $2, 1, NULL), ($2 || '-s2', $2, 2, NULL), ($2 || '-s3', $2, 3, NULL),
		($3 || '-s1', $3, 1, NULL), ($3 || '-s2', $3, 2, DATE '2021-01-01'),
		($4 || '-s1', $4, 1, NULL), ($4 || '-s2', $4, 2, NULL), ($4 || '-s3', $4, 3, DATE '2999-01-01')`,
		complete, gapped, airedEmpty, announced)
	seed(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, air_date) VALUES
		($1 || '-s1e1', $1, 1, 1, DATE '2020-01-01'),
		($2 || '-s1e1', $2, 1, 1, DATE '2020-01-01'), ($2 || '-s3e1', $2, 3, 1, DATE '2022-01-01'),
		($3 || '-s1e1', $3, 1, 1, DATE '2020-01-01'),
		($4 || '-s1e1', $4, 1, 1, DATE '2020-01-01')`, complete, gapped, airedEmpty, announced)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM episodes WHERE series_id = ANY($1)`, ids)
		_, _ = pool.Exec(context.Background(), `DELETE FROM seasons WHERE series_id = ANY($1)`, ids)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, ids)
	})

	got, err := NewItemRepository(pool).EpisodeMetadataIncomplete(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{complete: false, gapped: true, airedEmpty: true, announced: false}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s incomplete = %v, want %v", id, got[id], w)
		}
	}
}
