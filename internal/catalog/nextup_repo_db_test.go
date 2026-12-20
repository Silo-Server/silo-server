package catalog

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// A special the profile watched must not decide where the regular seasons
// resume: specials carry no airing position, so season 0 sorts before season 1
// and anchoring on one offers the next special instead of the next episode.
// Series that only have specials still step through them in order.
func TestNextUpSkipsSpecialAnchorsPostgres(t *testing.T) {
	ctx := t.Context()
	f := newNextUpSpecialsFixture(t)

	type episode = nextUpTestEpisode
	cases := []struct {
		name     string
		episodes []episode
		watched  []episode // oldest first
		want     string    // the offered episode, "" for no row
	}{
		{
			name:     "special after regular episodes",
			episodes: []episode{{0, 5, false}, {0, 6, false}, {2, 4, false}, {2, 5, false}},
			watched:  []episode{{2, 4, false}, {0, 5, false}},
			want:     "s02e05",
		},
		{
			name:     "special before starting the show",
			episodes: []episode{{0, 1, false}, {0, 2, false}, {1, 1, false}, {1, 2, false}},
			watched:  []episode{{0, 1, false}},
			want:     "s01e01",
		},
		{
			name:     "series with only specials",
			episodes: []episode{{0, 1, false}, {0, 2, false}},
			watched:  []episode{{0, 1, false}},
			want:     "s00e02",
		},
		{
			// Continue Watching carries S02E05; Next Up must not skip past it.
			name:     "unfinished regular episode before a special",
			episodes: []episode{{0, 5, false}, {0, 6, false}, {2, 4, false}, {2, 5, false}, {2, 6, false}},
			watched:  []episode{{2, 4, false}, {2, 5, true}, {0, 5, false}},
			want:     "",
		},
		{
			// An unfinished special still holds the series back, as before.
			name:     "special started after the anchor moved",
			episodes: []episode{{0, 5, false}, {0, 6, false}, {2, 4, false}, {2, 5, false}},
			watched:  []episode{{2, 4, false}, {0, 5, false}, {0, 6, true}},
			want:     "",
		},
		{
			name:     "regular seasons finished",
			episodes: []episode{{0, 1, false}, {0, 2, false}, {1, 1, false}},
			watched:  []episode{{1, 1, false}, {0, 1, false}},
			want:     "",
		},
	}

	start := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	wantBySeries := make(map[string]string, len(cases))
	for i, tc := range cases {
		series := fmt.Sprintf("%s-series-%d", f.prefix, i)
		f.seedSeries(t, series, tc.episodes, tc.watched, start.Add(time.Duration(i)*time.Hour))
		if tc.want != "" {
			wantBySeries[series] = series + "-" + tc.want
		}
	}

	// Series-scoped and global lookups anchor through different SQL; each
	// must agree. Neither includes resumable rows, as on Home.
	repo := NewNextUpRepository(f.pool, pgstore.NewPostgresProvider(f.pool))
	global, err := repo.ListNextUp(ctx, NextUpQuery{UserID: f.userID, ProfileID: f.profileID, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			series := fmt.Sprintf("%s-series-%d", f.prefix, i)
			scoped, err := repo.ListNextUp(ctx, NextUpQuery{UserID: f.userID, ProfileID: f.profileID, SeriesID: series, Limit: 5})
			if err != nil {
				t.Fatal(err)
			}
			var gotScoped, gotGlobal string
			if len(scoped) > 0 {
				gotScoped = scoped[0].ContentID
			}
			for _, res := range global {
				if res.SeriesID == series {
					gotGlobal = res.ContentID
				}
			}
			if gotScoped != wantBySeries[series] || gotGlobal != wantBySeries[series] {
				t.Fatalf("next up = %q (series), %q (global); want %q", gotScoped, gotGlobal, wantBySeries[series])
			}
		})
	}
}

// nextUpTestEpisode is one episode of a seeded series; partial marks a watched
// episode the profile stopped partway through.
type nextUpTestEpisode struct {
	season, number int
	partial        bool
}

// nextUpSpecialsFixture is a series library, an account and one of its
// profiles, removed with everything named after prefix.
type nextUpSpecialsFixture struct {
	pool              *pgxpool.Pool
	prefix, profileID string
	folder, userID    int
}

func newNextUpSpecialsFixture(t *testing.T) nextUpSpecialsFixture {
	t.Helper()
	f := nextUpSpecialsFixture{pool: newTestPool(t), prefix: fmt.Sprintf("nextup-specials-%d", time.Now().UnixNano())}
	ctx := t.Context()
	if err := f.pool.QueryRow(ctx, `INSERT INTO media_folders (type,name,enabled) VALUES ('series',$1,true) RETURNING id`, f.prefix).Scan(&f.folder); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `INSERT INTO users (username,role) VALUES ($1,'user') RETURNING id`, f.prefix).Scan(&f.userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = f.pool.Exec(bg, `DELETE FROM users WHERE id=$1`, f.userID)
		_, _ = f.pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id=$1`, f.folder)
		_, _ = f.pool.Exec(bg, `DELETE FROM episodes WHERE series_id LIKE $1`, f.prefix+"%")
		_, _ = f.pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, f.prefix+"%")
		_, _ = f.pool.Exec(bg, `DELETE FROM media_folders WHERE id=$1`, f.folder)
	})
	f.profileID = f.prefix + "-profile"
	f.exec(t, `INSERT INTO user_profiles (id,user_id,name) VALUES ($1,$2,'Specials fixture')`, f.profileID, f.userID)
	return f
}

func (f nextUpSpecialsFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// seedSeries creates a series whose episodes all have a file, and records the
// watched episodes a minute apart from start, oldest first. Episode IDs are
// the series ID followed by -sNNeNN.
func (f nextUpSpecialsFixture) seedSeries(t *testing.T, series string, episodes, watched []nextUpTestEpisode, start time.Time) {
	t.Helper()
	episodeID := func(e nextUpTestEpisode) string { return fmt.Sprintf("%s-s%02de%02d", series, e.season, e.number) }
	f.exec(t, `INSERT INTO media_items (content_id,type,title) VALUES ($1,'series',$1)`, series)
	for _, e := range episodes {
		id := episodeID(e)
		f.exec(t, `INSERT INTO episodes (content_id,series_id,season_number,episode_number,title) VALUES ($1,$2,$3,$4,$1)`, id, series, e.season, e.number)
		f.exec(t, `INSERT INTO media_files (episode_id,media_folder_id,file_path) VALUES ($1,$2,$3)`, id, f.folder, "/"+id)
	}
	for i, e := range watched {
		// A completed write clears the resume point, as pgstore does.
		position := 0
		if e.partial {
			position = 30
		}
		f.exec(t, `INSERT INTO user_watch_progress (user_id,profile_id,media_item_id,position_seconds,completed,updated_at) VALUES ($1,$2,$3,$4,$5,$6)`,
			f.userID, f.profileID, episodeID(e), position, !e.partial, start.Add(time.Duration(i)*time.Minute))
	}
}

// A viewer with a playback-quality ceiling never meets an episode whose every
// file exceeds it. Next Up waits for a version they can play rather than
// offering it or skipping past it, the Jellyfin season browse and Recently
// Added leave it out, and a multi-episode file within the ceiling still serves
// every episode it spans.
func TestEpisodesAboveQualityCeilingStayHiddenPostgres(t *testing.T) {
	ctx := t.Context()
	f := newNextUpSpecialsFixture(t)
	series, started := f.prefix+"-series", f.prefix+"-started"
	episode := func(n int) string { return fmt.Sprintf("%s-s01e%02d", series, n) }
	startedEpisode := started + "-s01e02"
	other := seedQualityCeilingSeries(t, f, series, started)

	all := []string{episode(1), episode(2), episode(3), episode(4)}
	for _, tc := range []struct {
		name    string
		access  AccessFilter
		nextUp  string
		resumed string // the started series' resumable episode
		browse  []string
		// adjacent is Jellyfin's AdjacentTo window around E1: a hidden E2
		// drops out rather than giving way to E3.
		adjacent []string
		recent   []string // the first library's row, where E2 arrived in 4K
	}{
		{"no ceiling", AccessFilter{}, episode(2), startedEpisode, all, all[:2], []string{episode(2), series}},
		{"1080p ceiling", AccessFilter{MaxPlaybackQuality: "1080p", DisabledLibraryIDs: []int{other}}, "", "", []string{episode(1), episode(3), episode(4)}, all[:1], []string{series}},
		{"1080p ceiling with the 1080p library", AccessFilter{MaxPlaybackQuality: "1080p"}, episode(2), "", all, all[:2], []string{series}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := NewNextUpRepository(f.pool, pgstore.NewPostgresProvider(f.pool))
			for _, q := range []NextUpQuery{
				{UserID: f.userID, ProfileID: f.profileID, AccessFilter: tc.access, Limit: 20, RankByRelease: true},
				{UserID: f.userID, ProfileID: f.profileID, AccessFilter: tc.access, SeriesID: series, Limit: 5},
				// The resumable branch offers the started E2 only when it can
				// play, and never E3 in its place.
				{UserID: f.userID, ProfileID: f.profileID, AccessFilter: tc.access, SeriesID: started, Limit: 5, EnableResumable: true},
			} {
				results, err := repo.ListNextUp(ctx, q)
				if err != nil {
					t.Fatal(err)
				}
				wantSeries, want := series, tc.nextUp
				if q.SeriesID == started {
					wantSeries, want = started, tc.resumed
				}
				got := ""
				for _, res := range results {
					if res.SeriesID == wantSeries {
						got = res.ContentID
					}
				}
				if got != want {
					t.Errorf("next up (series %q) = %q, want %q", q.SeriesID, got, want)
				}
			}

			season := 1
			browsed, _, err := NewEpisodeRepository(f.pool).BrowseEpisodes(ctx, series, "", &season, "", BrowseFilters{Limit: 20}, tc.access, false)
			if err != nil {
				t.Fatal(err)
			}
			var gotBrowse []string
			for _, ep := range browsed {
				gotBrowse = append(gotBrowse, ep.ContentID)
			}
			if fmt.Sprint(gotBrowse) != fmt.Sprint(tc.browse) {
				t.Errorf("season browse = %v, want %v", gotBrowse, tc.browse)
			}

			adjacent, err := NewEpisodeRepository(f.pool).ListAdjacentInSeriesFor(ctx, series, 1, 1, tc.access)
			if err != nil {
				t.Fatal(err)
			}
			var gotAdjacent []string
			for _, ep := range adjacent {
				gotAdjacent = append(gotAdjacent, ep.ContentID)
			}
			if fmt.Sprint(gotAdjacent) != fmt.Sprint(tc.adjacent) {
				t.Errorf("episodes adjacent to E1 = %v, want %v", gotAdjacent, tc.adjacent)
			}

			assertRecentTVTargets(t, f.pool, f.folder, f.prefix, tc.access, tc.recent)
		})
	}
}

// assertRecentTVTargets checks every recently added TV query shape for one
// library: the home row's ListNewest, the plain List, and a name-prefix List.
func assertRecentTVTargets(t *testing.T, pool *pgxpool.Pool, folder int, prefix string, access AccessFilter, want []string) {
	t.Helper()
	ctx := t.Context()
	recentRepo := NewRecentTVRepository(pool)
	q := RecentTVQuery{LibraryIDs: []int{folder}, Access: access, Limit: 10}
	newest, _, err := recentRepo.ListNewest(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	plain, _, _, err := recentRepo.List(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	q.NamePrefix = prefix
	prefixed, _, _, err := recentRepo.List(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	for name, targets := range map[string][]RecentTVTarget{"newest": newest, "plain": plain, "name prefix": prefixed} {
		var got []string
		for _, target := range targets {
			got = append(got, target.ContentID)
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("recently added (%s) = %v, want %v", name, got, want)
		}
	}
}

// seedQualityCeilingSeries seeds TestEpisodesAboveQualityCeilingStayHiddenPostgres
// and returns the second library. In series, E1 (1080p, watched), E2 (4K,
// arriving alone a week later), and E3-E4 (one 1080p multi-episode file);
// a second library holds a 1080p E2, which counts only where the viewer may
// use that library. In started, the profile finished E1 (1080p), is partway
// through a 4K-only E2, and E3 is 1080p: a capped viewer's resumable Next Up
// must wait on E2 rather than offer E3. The started series has no library
// arrival rows, so Recently Added doesn't count it.
func seedQualityCeilingSeries(t *testing.T, f nextUpSpecialsFixture, series, started string) int {
	t.Helper()
	ctx := t.Context()
	episode := func(n int) string { return fmt.Sprintf("%s-s01e%02d", series, n) }
	base := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	f.exec(t, `INSERT INTO media_items (content_id,type,title) VALUES ($1,'series',$1)`, series)
	f.exec(t, `INSERT INTO media_item_libraries (content_id,media_folder_id,first_seen_at) VALUES ($1,$2,$3)`, series, f.folder, base)
	for n, arrived := range map[int]time.Time{1: base, 2: base.Add(7 * 24 * time.Hour), 3: base, 4: base} {
		f.exec(t, `INSERT INTO episodes (content_id,series_id,season_number,episode_number,title) VALUES ($1,$2,1,$3,$1)`, episode(n), series, n)
		f.exec(t, `INSERT INTO episode_libraries (episode_id,media_folder_id,first_seen_at) VALUES ($1,$2,$3)`, episode(n), f.folder, arrived)
	}
	f.exec(t, `INSERT INTO media_files (episode_id,media_folder_id,file_path,resolution) VALUES ($1,$2,$3,'1080p')`, episode(1), f.folder, "/"+episode(1))
	f.exec(t, `INSERT INTO media_files (episode_id,media_folder_id,file_path,resolution) VALUES ($1,$2,$3,'2160p')`, episode(2), f.folder, "/"+episode(2))
	f.exec(t, `INSERT INTO media_files (episode_id,media_folder_id,file_path,resolution,multi_episode_start,multi_episode_end) VALUES ($1,$2,$3,'1080p',3,4)`, episode(3), f.folder, "/"+episode(3))
	f.exec(t, `INSERT INTO user_watch_progress (user_id,profile_id,media_item_id,position_seconds,completed,updated_at) VALUES ($1,$2,$3,0,true,$4)`,
		f.userID, f.profileID, episode(1), base.Add(time.Hour))
	var other int
	if err := f.pool.QueryRow(ctx, `INSERT INTO media_folders (type,name,enabled) VALUES ('series',$1,true) RETURNING id`, f.prefix+"-other").Scan(&other); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = f.pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id=$1`, other)
		_, _ = f.pool.Exec(bg, `DELETE FROM media_folders WHERE id=$1`, other)
	})
	f.exec(t, `INSERT INTO media_files (episode_id,media_folder_id,file_path,resolution) VALUES ($1,$2,$3,'1080p')`, episode(2), other, "/other/"+episode(2))

	f.exec(t, `INSERT INTO media_items (content_id,type,title) VALUES ($1,'series',$1)`, started)
	for n, resolution := range []string{"1080p", "2160p", "1080p"} {
		id := fmt.Sprintf("%s-s01e%02d", started, n+1)
		f.exec(t, `INSERT INTO episodes (content_id,series_id,season_number,episode_number,title) VALUES ($1,$2,1,$3,$1)`, id, started, n+1)
		f.exec(t, `INSERT INTO media_files (episode_id,media_folder_id,file_path,resolution) VALUES ($1,$2,$3,$4)`, id, f.folder, "/"+id, resolution)
	}
	f.exec(t, `INSERT INTO user_watch_progress (user_id,profile_id,media_item_id,position_seconds,completed,updated_at) VALUES ($1,$2,$3,0,true,$4)`,
		f.userID, f.profileID, started+"-s01e01", base.Add(2*time.Hour))
	f.exec(t, `INSERT INTO user_watch_progress (user_id,profile_id,media_item_id,position_seconds,completed,updated_at) VALUES ($1,$2,$3,30,false,$4)`,
		f.userID, f.profileID, started+"-s01e02", base.Add(3*time.Hour))
	return other
}

func TestResumableNextUpWaitsForAccessibleFilePostgres(t *testing.T) {
	f := newNextUpSpecialsFixture(t)
	series := f.prefix + "-series"
	episodes := []nextUpTestEpisode{{1, 1, false}, {1, 2, true}, {1, 3, false}}
	f.seedSeries(t, series, episodes, episodes[:2], time.Now())
	repo := NewNextUpRepository(f.pool, pgstore.NewPostgresProvider(f.pool))
	started := series + "-s01e02"
	check := func(access AccessFilter, want string) {
		t.Helper()
		rows, err := repo.ListNextUp(t.Context(), NextUpQuery{
			UserID: f.userID, ProfileID: f.profileID, SeriesID: series,
			EnableResumable: true, AccessFilter: access, Limit: 5,
		})
		if err != nil {
			t.Fatal(err)
		}
		if want == "" && len(rows) == 0 {
			return
		}
		if len(rows) != 1 || rows[0].ContentID != want || !rows[0].IsResumable {
			t.Errorf("resumable Next Up = %v, want %q", rows, want)
		}
	}
	check(AccessFilter{DisabledLibraryIDs: []int{f.folder}}, "")
	f.exec(t, "UPDATE media_files SET missing_since = now() WHERE episode_id = $1", started)
	check(AccessFilter{}, "")
	// Importing the source's hide must still suppress this resume point
	// when the file comes back without another play.
	if eligible, err := repo.HasNextUpForImport(t.Context(), f.userID, f.profileID, series); err != nil || !eligible {
		t.Fatalf("missing episode lost import hide eligibility: eligible=%v err=%v", eligible, err)
	}
	// A replacement file covering both episodes restores the resume point.
	f.exec(t, "UPDATE media_files SET multi_episode_start = 1, multi_episode_end = 2 WHERE episode_id = $1", series+"-s01e01")
	check(AccessFilter{AllowedLibraryIDs: []int{f.folder}}, started)

	// Both series are visible, but the newer one's successor is only in a
	// hidden library. It must not consume the last slot on a page.
	hidden := newNextUpSpecialsFixture(t)
	for i, id := range []string{f.prefix + "-visible", f.prefix + "-split"} {
		f.seedSeries(t, id, episodes, episodes[:1], time.Now().Add(time.Duration(i)*time.Hour))
		f.exec(t, "INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES ($1,$2)", id, f.folder)
	}
	f.exec(t, "UPDATE media_files SET media_folder_id = $1 WHERE episode_id = $2", hidden.folder, f.prefix+"-split-s01e02")
	rows, err := repo.ListNextUp(t.Context(), NextUpQuery{
		UserID: f.userID, ProfileID: f.profileID, Limit: 1,
		AccessFilter: AccessFilter{AllowedLibraryIDs: []int{f.folder}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ContentID != f.prefix+"-visible-s01e02" {
		t.Errorf("Next Up = %v, want the visible series' second episode", rows)
	}
}

type rewatchTestSeed struct {
	unfinished       string
	unfinishedPaused string
	midRewatch       string
	want             map[string]string
}

type rewatchSeeder struct {
	f       nextUpSpecialsFixture
	histSeq int
}

func (s *rewatchSeeder) epID(series string, season, episode int) string {
	return fmt.Sprintf("%s-s%02de%02d", series, season, episode)
}

func (s *rewatchSeeder) seedEpisodes(t *testing.T, series string, eps ...nextUpTestEpisode) {
	t.Helper()
	s.f.exec(t, `INSERT INTO media_items (content_id,type,title) VALUES ($1,'series',$1)`, series)
	for _, ep := range eps {
		id := s.epID(series, ep.season, ep.number)
		s.f.exec(t, `INSERT INTO episodes (content_id,series_id,season_number,episode_number,title) VALUES ($1,$2,$3,$4,$1)`, id, series, ep.season, ep.number)
		s.f.exec(t, `INSERT INTO media_files (episode_id,media_folder_id,file_path) VALUES ($1,$2,$3)`, id, s.f.folder, "/"+id)
	}
}

func (s *rewatchSeeder) setProgress(t *testing.T, id string, pos float64, completed bool, at time.Time) {
	t.Helper()
	s.f.exec(t, `INSERT INTO user_watch_progress (user_id,profile_id,media_item_id,position_seconds,completed,updated_at)
		VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (user_id,profile_id,media_item_id) DO UPDATE SET
			position_seconds = EXCLUDED.position_seconds,
			completed = EXCLUDED.completed,
			updated_at = EXCLUDED.updated_at`,
		s.f.userID, s.f.profileID, id, pos, completed, at)
}

func (s *rewatchSeeder) complete(t *testing.T, id, source string, at time.Time) {
	t.Helper()
	s.setProgress(t, id, 0, true, at)
	s.histSeq++
	s.f.exec(t, `INSERT INTO user_watch_history (id,user_id,profile_id,media_item_id,watched_at,duration_seconds,completed,source)
		VALUES ($1,$2,$3,$4,$5,1800,true,$6)`,
		fmt.Sprintf("%s-h-%d", s.f.prefix, s.histSeq), s.f.userID, s.f.profileID, id, at, source)
}

func (s *rewatchSeeder) hideBefore(t *testing.T, id string, before time.Time) {
	t.Helper()
	s.f.exec(t, `INSERT INTO user_history_hidden_items (user_id,profile_id,media_item_id,hidden_before)
		VALUES ($1,$2,$3,$4)
		ON CONFLICT (user_id,profile_id,media_item_id) DO UPDATE SET hidden_before = GREATEST(user_history_hidden_items.hidden_before, EXCLUDED.hidden_before)`,
		s.f.userID, s.f.profileID, id, before)
}

func seedNextUpRewatchExtraSeries(t *testing.T, s *rewatchSeeder, base time.Time, want map[string]string) string {
	t.Helper()
	e1, e2, e3 := nextUpTestEpisode{1, 1, false}, nextUpTestEpisode{1, 2, false}, nextUpTestEpisode{1, 3, false}

	// Unwatched-then-bulk-marked: old history is behind hidden_before, so bulk manual mark must not start rewatch.
	sUnmarkBulk := s.f.prefix + "-unmark-bulk"
	s.seedEpisodes(t, sUnmarkBulk, e1, e2, e3)
	s.complete(t, s.epID(sUnmarkBulk, 1, 1), "playback", base)
	s.complete(t, s.epID(sUnmarkBulk, 1, 2), "playback", base.Add(time.Hour))
	s.complete(t, s.epID(sUnmarkBulk, 1, 3), "playback", base.Add(2*time.Hour))
	s.hideBefore(t, s.epID(sUnmarkBulk, 1, 1), base.Add(12*time.Hour))
	s.complete(t, s.epID(sUnmarkBulk, 1, 1), "manual", base.Add(24*time.Hour))
	want[sUnmarkBulk] = ""

	// Unfinished show with an earlier unwatched gap (E1 unwatched, E2+E3 watched, E2 replayed): must not return watched E3.
	sEarlierGap := s.f.prefix + "-earlier-gap"
	s.seedEpisodes(t, sEarlierGap, e1, e2, e3)
	s.complete(t, s.epID(sEarlierGap, 1, 2), "playback", base)
	s.complete(t, s.epID(sEarlierGap, 1, 3), "playback", base.Add(time.Hour))
	s.complete(t, s.epID(sEarlierGap, 1, 2), "playback", base.Add(24*time.Hour))
	want[sEarlierGap] = ""

	// Watching a skipped earlier episode for the very first time must not start a rewatch of E2.
	sFirstWatchEarlier := s.f.prefix + "-first-earlier"
	s.seedEpisodes(t, sFirstWatchEarlier, e1, e2, e3)
	s.complete(t, s.epID(sFirstWatchEarlier, 1, 2), "playback", base)
	s.complete(t, s.epID(sFirstWatchEarlier, 1, 3), "playback", base.Add(time.Hour))
	s.complete(t, s.epID(sFirstWatchEarlier, 1, 1), "playback", base.Add(24*time.Hour))
	want[sFirstWatchEarlier] = ""

	// Immediate successor E2 paused earlier, then E1 replayed: must hold back rather than skipping E2 to E3.
	sPausedSuccessor := s.f.prefix + "-paused-next"
	s.seedEpisodes(t, sPausedSuccessor, e1, e2, e3)
	s.complete(t, s.epID(sPausedSuccessor, 1, 1), "playback", base)
	s.complete(t, s.epID(sPausedSuccessor, 1, 2), "playback", base.Add(time.Hour))
	s.complete(t, s.epID(sPausedSuccessor, 1, 3), "playback", base.Add(2*time.Hour))
	s.setProgress(t, s.epID(sPausedSuccessor, 1, 2), 400, true, base.Add(12*time.Hour))
	s.complete(t, s.epID(sPausedSuccessor, 1, 1), "playback", base.Add(24*time.Hour))
	want[sPausedSuccessor] = ""

	// Unfinished series with E1 paused during rewatch while E3 is unwatched: must keep returning E3 (default & rewatch).
	sUnfinishedPaused := s.f.prefix + "-unfin-paused"
	s.seedEpisodes(t, sUnfinishedPaused, e1, e2, e3)
	s.complete(t, s.epID(sUnfinishedPaused, 1, 1), "playback", base)
	s.complete(t, s.epID(sUnfinishedPaused, 1, 2), "playback", base.Add(time.Hour))
	s.setProgress(t, s.epID(sUnfinishedPaused, 1, 1), 300, true, base.Add(24*time.Hour))
	want[sUnfinishedPaused] = s.epID(sUnfinishedPaused, 1, 3)

	return sUnfinishedPaused
}

func seedNextUpRewatchSeries(t *testing.T, f nextUpSpecialsFixture, base time.Time) rewatchTestSeed {
	t.Helper()
	s := &rewatchSeeder{f: f}
	e1, e2, e3, sp1 := nextUpTestEpisode{1, 1, false}, nextUpTestEpisode{1, 2, false}, nextUpTestEpisode{1, 3, false}, nextUpTestEpisode{0, 1, false}

	sPlayback := f.prefix + "-playback"
	s.seedEpisodes(t, sPlayback, e1, e2, e3)
	s.complete(t, s.epID(sPlayback, 1, 1), "playback", base)
	s.complete(t, s.epID(sPlayback, 1, 2), "playback", base.Add(time.Hour))
	s.complete(t, s.epID(sPlayback, 1, 3), "playback", base.Add(2*time.Hour))
	s.complete(t, s.epID(sPlayback, 1, 1), "playback", base.Add(24*time.Hour))

	sFinale := f.prefix + "-finale"
	s.seedEpisodes(t, sFinale, e1, e2)
	s.complete(t, s.epID(sFinale, 1, 1), "playback", base)
	s.complete(t, s.epID(sFinale, 1, 2), "playback", base.Add(time.Hour))
	s.complete(t, s.epID(sFinale, 1, 2), "playback", base.Add(24*time.Hour))

	sUnfinished := f.prefix + "-unfinished"
	s.seedEpisodes(t, sUnfinished, e1, e2, e3)
	s.complete(t, s.epID(sUnfinished, 1, 1), "playback", base)
	s.complete(t, s.epID(sUnfinished, 1, 2), "playback", base.Add(time.Hour))
	s.complete(t, s.epID(sUnfinished, 1, 1), "playback", base.Add(24*time.Hour))

	sMidRewatch := f.prefix + "-mid"
	s.seedEpisodes(t, sMidRewatch, e1, e2)
	s.complete(t, s.epID(sMidRewatch, 1, 1), "playback", base)
	s.complete(t, s.epID(sMidRewatch, 1, 2), "playback", base.Add(time.Hour))
	s.setProgress(t, s.epID(sMidRewatch, 1, 1), 600, true, base.Add(24*time.Hour))

	sCleared := f.prefix + "-cleared"
	s.seedEpisodes(t, sCleared, e1, e2, e3)
	s.complete(t, s.epID(sCleared, 1, 1), "playback", base)
	s.complete(t, s.epID(sCleared, 1, 2), "playback", base.Add(time.Hour))
	s.complete(t, s.epID(sCleared, 1, 3), "playback", base.Add(2*time.Hour))
	s.setProgress(t, s.epID(sCleared, 1, 1), 0, true, base.Add(24*time.Hour))

	sBulkManual := f.prefix + "-bulk-manual"
	s.seedEpisodes(t, sBulkManual, e1, e2, e3)
	s.complete(t, s.epID(sBulkManual, 1, 2), "playback", base)
	s.complete(t, s.epID(sBulkManual, 1, 3), "playback", base.Add(time.Hour))
	s.complete(t, s.epID(sBulkManual, 1, 1), "manual", base.Add(24*time.Hour))

	sManualRewatch := f.prefix + "-manual-rewatch"
	s.seedEpisodes(t, sManualRewatch, e1, e2)
	s.complete(t, s.epID(sManualRewatch, 1, 1), "playback", base)
	s.complete(t, s.epID(sManualRewatch, 1, 2), "playback", base.Add(time.Hour))
	s.complete(t, s.epID(sManualRewatch, 1, 1), "manual", base.Add(24*time.Hour))

	sImported := f.prefix + "-imported"
	s.seedEpisodes(t, sImported, e1, e2)
	s.complete(t, s.epID(sImported, 1, 2), "import", base)
	s.complete(t, s.epID(sImported, 1, 1), "import", base.Add(24*time.Hour))

	sSpecialDone := f.prefix + "-special-done"
	s.seedEpisodes(t, sSpecialDone, sp1, e1, e2)
	s.complete(t, s.epID(sSpecialDone, 1, 1), "playback", base)
	s.complete(t, s.epID(sSpecialDone, 1, 2), "playback", base.Add(time.Hour))
	s.complete(t, s.epID(sSpecialDone, 0, 1), "playback", base.Add(24*time.Hour))

	sSpecialMid := f.prefix + "-special-mid"
	s.seedEpisodes(t, sSpecialMid, sp1, e1, e2, e3)
	s.complete(t, s.epID(sSpecialMid, 1, 1), "playback", base)
	s.complete(t, s.epID(sSpecialMid, 1, 2), "playback", base.Add(time.Hour))
	s.complete(t, s.epID(sSpecialMid, 1, 3), "playback", base.Add(2*time.Hour))
	s.complete(t, s.epID(sSpecialMid, 1, 1), "playback", base.Add(24*time.Hour))
	s.complete(t, s.epID(sSpecialMid, 0, 1), "playback", base.Add(25*time.Hour))

	want := map[string]string{
		sPlayback: s.epID(sPlayback, 1, 2), sFinale: "", sUnfinished: s.epID(sUnfinished, 1, 3),
		sMidRewatch: "", sCleared: "", sBulkManual: "", sManualRewatch: s.epID(sManualRewatch, 1, 2),
		sImported: "", sSpecialDone: "", sSpecialMid: s.epID(sSpecialMid, 1, 2),
	}
	sUnfinishedPaused := seedNextUpRewatchExtraSeries(t, s, base, want)

	return rewatchTestSeed{
		unfinished:       sUnfinished,
		unfinishedPaused: sUnfinishedPaused,
		midRewatch:       sMidRewatch,
		want:             want,
	}
}

func TestNextUpRewatchPostgres(t *testing.T) {
	ctx := t.Context()
	f := newNextUpSpecialsFixture(t)
	repo := NewNextUpRepository(f.pool, pgstore.NewPostgresProvider(f.pool))
	base := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	seed := seedNextUpRewatchSeries(t, f, base)

	// Default (EnableRewatching=false): both unfinished series appear (including the one with a paused E1 rewatch).
	offGlobal, err := repo.ListNextUp(ctx, NextUpQuery{UserID: f.userID, ProfileID: f.profileID, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	gotOff := make(map[string]string, len(offGlobal))
	for _, r := range offGlobal {
		gotOff[r.SeriesID] = r.ContentID
	}
	wantOff := map[string]string{
		seed.unfinished:       seed.unfinished + "-s01e03",
		seed.unfinishedPaused: seed.unfinishedPaused + "-s01e03",
	}
	if len(gotOff) != len(wantOff) || gotOff[seed.unfinished] != wantOff[seed.unfinished] || gotOff[seed.unfinishedPaused] != wantOff[seed.unfinishedPaused] {
		t.Fatalf("EnableRewatching=false global = %v, want %v", gotOff, wantOff)
	}

	// EnableRewatching=true, EnableResumable=false: check both global and series-scoped.
	onGlobal, err := repo.ListNextUp(ctx, NextUpQuery{UserID: f.userID, ProfileID: f.profileID, Limit: 20, EnableRewatching: true})
	if err != nil {
		t.Fatal(err)
	}
	gotGlobal := make(map[string]string, len(onGlobal))
	for _, r := range onGlobal {
		gotGlobal[r.SeriesID] = r.ContentID
	}
	for series, want := range seed.want {
		scoped, err := repo.ListNextUp(ctx, NextUpQuery{
			UserID: f.userID, ProfileID: f.profileID, SeriesID: series, Limit: 5, EnableRewatching: true,
		})
		if err != nil {
			t.Fatalf("series-scoped %s: %v", series, err)
		}
		var gotScoped string
		if len(scoped) > 0 {
			gotScoped = scoped[0].ContentID
		}
		if gotScoped != want || gotGlobal[series] != want {
			t.Errorf("%s: got scoped=%q global=%q, want %q", series, gotScoped, gotGlobal[series], want)
		}
	}

	// EnableRewatching=true, EnableResumable=true: mid-episode rewatch returns S01E01 (resumable),
	// and respects DateCutoff.
	wantMid := seed.midRewatch + "-s01e01"
	onResumableGlobal, err := repo.ListNextUp(ctx, NextUpQuery{
		UserID: f.userID, ProfileID: f.profileID, Limit: 20, EnableRewatching: true, EnableResumable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var foundMidGlobal *NextUpResult
	for i := range onResumableGlobal {
		if onResumableGlobal[i].SeriesID == seed.midRewatch {
			foundMidGlobal = &onResumableGlobal[i]
		}
	}
	if foundMidGlobal == nil || foundMidGlobal.ContentID != wantMid || !foundMidGlobal.IsResumable {
		t.Errorf("mid-rewatch global resumable = %+v, want resumable %s", foundMidGlobal, wantMid)
	}
	cutoffAfter := base.Add(48 * time.Hour)
	cutoffGlobal, err := repo.ListNextUp(ctx, NextUpQuery{
		UserID: f.userID, ProfileID: f.profileID, Limit: 20, EnableRewatching: true, EnableResumable: true, DateCutoff: &cutoffAfter,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range cutoffGlobal {
		if r.SeriesID == seed.midRewatch {
			t.Errorf("mid-rewatch must be excluded when older than DateCutoff, got %+v", r)
		}
	}
	onResumableScoped, err := repo.ListNextUp(ctx, NextUpQuery{
		UserID: f.userID, ProfileID: f.profileID, SeriesID: seed.midRewatch, Limit: 5, EnableRewatching: true, EnableResumable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(onResumableScoped) != 1 || onResumableScoped[0].ContentID != wantMid || !onResumableScoped[0].IsResumable {
		t.Errorf("mid-rewatch scoped resumable = %+v, want resumable %s", onResumableScoped, wantMid)
	}
	assertQualityCappedRewatch(t, ctx, f, repo, base)
}

func assertQualityCappedRewatch(t *testing.T, ctx context.Context, f nextUpSpecialsFixture, repo *NextUpRepository, base time.Time) {
	t.Helper()
	// Inaccessible unwatched episode (exceeds quality ceiling) must not block rewatch of accessible episodes.
	sCap := f.prefix + "-quality-cap"
	s := &rewatchSeeder{f: f, histSeq: 900}
	s.seedEpisodes(t, sCap, nextUpTestEpisode{1, 1, false}, nextUpTestEpisode{1, 2, false}, nextUpTestEpisode{1, 3, false})
	f.exec(t, `UPDATE media_files SET resolution = '2160p' WHERE episode_id = $1`, s.epID(sCap, 1, 1))
	f.exec(t, `UPDATE media_files SET resolution = '1080p' WHERE episode_id IN ($1, $2)`, s.epID(sCap, 1, 2), s.epID(sCap, 1, 3))
	s.complete(t, s.epID(sCap, 1, 2), "playback", base)
	s.complete(t, s.epID(sCap, 1, 3), "playback", base.Add(time.Hour))
	s.complete(t, s.epID(sCap, 1, 2), "playback", base.Add(24*time.Hour))
	capped, err := repo.ListNextUp(ctx, NextUpQuery{
		UserID: f.userID, ProfileID: f.profileID, SeriesID: sCap, Limit: 5,
		EnableRewatching: true, AccessFilter: AccessFilter{MaxPlaybackQuality: "1080p"},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantCapped := s.epID(sCap, 1, 3)
	if len(capped) != 1 || capped[0].ContentID != wantCapped {
		t.Errorf("quality-capped rewatch = %+v, want %s", capped, wantCapped)
	}

	// Trailing inaccessible episode (E3 exceeds quality ceiling) must not shadow valid rewatch E2 after replaying E1.
	sTrail := f.prefix + "-quality-trail"
	s.seedEpisodes(t, sTrail, nextUpTestEpisode{1, 1, false}, nextUpTestEpisode{1, 2, false}, nextUpTestEpisode{1, 3, false})
	f.exec(t, `UPDATE media_files SET resolution = '1080p' WHERE episode_id IN ($1, $2)`, s.epID(sTrail, 1, 1), s.epID(sTrail, 1, 2))
	f.exec(t, `UPDATE media_files SET resolution = '2160p' WHERE episode_id = $1`, s.epID(sTrail, 1, 3))
	s.complete(t, s.epID(sTrail, 1, 1), "playback", base)
	s.complete(t, s.epID(sTrail, 1, 2), "playback", base.Add(time.Hour))
	s.complete(t, s.epID(sTrail, 1, 1), "playback", base.Add(24*time.Hour))
	trailed, err := repo.ListNextUp(ctx, NextUpQuery{
		UserID: f.userID, ProfileID: f.profileID, SeriesID: sTrail, Limit: 5,
		EnableRewatching: true, AccessFilter: AccessFilter{MaxPlaybackQuality: "1080p"},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantTrailed := s.epID(sTrail, 1, 2)
	if len(trailed) != 1 || trailed[0].ContentID != wantTrailed {
		t.Errorf("trailing quality-capped rewatch = %+v, want %s", trailed, wantTrailed)
	}
}
