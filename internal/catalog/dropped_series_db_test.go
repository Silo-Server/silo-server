package catalog

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"
)

const droppedActivityProfile = "main"

// droppedActivityFixture is a profile with a long history and one drop for
// each way a drop can end or stay active.
type droppedActivityFixture struct {
	repo   *DroppedSeriesRepo
	userID int
	all    []string
	// active lists, sorted, the drops that stay active. Every other drop ended.
	active []string
	// An active drop over a long history.
	old string
	// An active drop whose key range holds another series' episode.
	stray string
	// An ended drop, ended through an episode with a generated ID.
	generated string
}

// droppedActivity is a progress or history-hide row a profile wrote after its
// long history.
type droppedActivity struct {
	profile, itemID string
	at              time.Time
}

// droppedActivityArgs binds rows as $2 profiles, $3 item IDs and $4 times,
// after $1 the account.
func droppedActivityArgs(userID int, rows []droppedActivity) []any {
	profiles, items, ats := make([]string, len(rows)), make([]string, len(rows)), make([]time.Time, len(rows))
	for i, r := range rows {
		profiles[i], items[i], ats[i] = r.profile, r.itemID, r.at
	}
	return []any{userID, profiles, items, ats}
}

func seedDroppedSeriesActivity(t *testing.T) droppedActivityFixture {
	t.Helper()
	pool := newTestPool(t)
	ctx := t.Context()
	nonce := time.Now().UnixNano()
	base := fmt.Sprintf("9%d", nonce%1_000_000_000_000)
	anchored := func(suffix string) string { return "series-tvdb-" + base + suffix }
	episodeOf := func(series string, season, episode int) string {
		return fmt.Sprintf("episode-%s-%d-%d", series[len("series-"):], season, episode)
	}
	f := droppedActivityFixture{
		repo: NewDroppedSeriesRepo(pool),
		// An old drop over a long history, with nothing of its own since.
		// Its key range is a prefix of oldPlus's, which ended.
		old: anchored("1"),
		// An episode ID in this series' range belongs to moved, so its newer
		// progress ends moved's drop and not this one.
		stray:     anchored("15"),
		generated: anchored("13"),
	}
	const otherProfile = "other"
	var (
		oldPlus = anchored("12") // ended by progress on an anchored episode
		hidden  = anchored("14") // ended by a history-hide stamp
		moved   = anchored("16")
		// Ended by a history-hide stamp on an episode with a generated ID.
		hiddenGenerated = anchored("17")
		// Progress and hide stamps exactly at the drop, on an anchored episode
		// and on a generated one, leave it active.
		tie = anchored("18")
		// Another profile of the account watched on; this profile's drop stays.
		shared = anchored("19")
		local  = fmt.Sprintf("local-%028x", nonce) // no provider anchor
	)
	anchoredSeries := []string{f.old, oldPlus, f.generated, hidden, f.stray, moved, hiddenGenerated, tie, shared}
	f.all = append(slices.Clone(anchoredSeries), local)
	f.active = []string{f.old, f.stray, tie, shared}
	slices.Sort(f.active)

	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, "dropped-"+base).Scan(&f.userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, f.all)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, f.userID)
	})
	now := time.Now().UTC().Truncate(time.Microsecond)
	oldDrop, drop, later := now.AddDate(-2, 0, 0), now.Add(-24*time.Hour), now.Add(-time.Hour)
	// Episodes whose IDs lie outside their series' key range.
	unanchored := func(n int64) string { return strconv.FormatInt(nonce+n, 10) }
	generatedEpisode, hiddenGeneratedEpisode, tieEpisode, sharedEpisode := unanchored(0), unanchored(1), unanchored(2), unanchored(3)
	localEpisode := fmt.Sprintf("local-%028x", nonce+1)
	strayEpisode := episodeOf(f.stray, 9, 9)

	progress := []droppedActivity{
		{droppedActivityProfile, episodeOf(oldPlus, 1, 1), later},
		{droppedActivityProfile, generatedEpisode, later},
		{droppedActivityProfile, strayEpisode, later},
		{droppedActivityProfile, localEpisode, later},
		// Progress in the oldest drop's range with no episode behind it.
		{droppedActivityProfile, episodeOf(f.old, 7, 7), later},
		{droppedActivityProfile, episodeOf(tie, 1, 1), drop},
		{droppedActivityProfile, tieEpisode, drop},
		{otherProfile, episodeOf(shared, 1, 1), later},
		{otherProfile, sharedEpisode, later},
	}
	hides := []droppedActivity{
		{droppedActivityProfile, episodeOf(hidden, 1, 2), later},
		// A hide from before the oldest drop.
		{droppedActivityProfile, episodeOf(f.old, 1, 2), oldDrop.Add(-time.Minute)},
		{droppedActivityProfile, hiddenGeneratedEpisode, later},
		{droppedActivityProfile, episodeOf(tie, 1, 1), drop},
		{droppedActivityProfile, tieEpisode, drop},
		{otherProfile, episodeOf(shared, 1, 1), later},
		{otherProfile, sharedEpisode, later},
	}
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title) SELECT id, 'series', id FROM unnest($1::text[]) id`, []any{f.all}},
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		  SELECT 'episode-' || substr(s, 8) || '-1-' || n, s, 1, n, 'E' || n
		  FROM unnest($1::text[]) s CROSS JOIN generate_series(1, 2) n`, []any{anchoredSeries}},
		// The long history: hundreds of old episodes of the oldest drop.
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		  SELECT 'episode-' || substr($1, 8) || '-2-' || n, $1, 2, n, 'E' || n FROM generate_series(1, 300) n`, []any{f.old}},
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		  SELECT e, s, 3, 1, 'G' FROM unnest($1::text[], $2::text[]) u(e, s)`,
			[]any{
				[]string{generatedEpisode, hiddenGeneratedEpisode, tieEpisode, sharedEpisode, localEpisode, strayEpisode},
				[]string{f.generated, hiddenGenerated, tie, shared, local, moved},
			}},
		{`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
		  SELECT $1, $2, e.content_id, 100, 100, true, $3::timestamptz - (row_number() OVER (ORDER BY e.content_id)) * interval '1 hour'
		  FROM episodes e WHERE e.series_id = ANY($4)`, []any{f.userID, droppedActivityProfile, oldDrop, f.all}},
		{`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
		  SELECT $1, p, m, 10, 100, false, at FROM unnest($2::text[], $3::text[], $4::timestamptz[]) u(p, m, at)
		  ON CONFLICT (user_id, profile_id, media_item_id) DO UPDATE SET updated_at = EXCLUDED.updated_at`,
			droppedActivityArgs(f.userID, progress)},
		{`INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before, updated_at)
		  SELECT $1, p, m, at, at FROM unnest($2::text[], $3::text[], $4::timestamptz[]) u(p, m, at)`,
			droppedActivityArgs(f.userID, hides)},
		{`INSERT INTO user_dropped_series (user_id, profile_id, series_id, dropped_at)
		  SELECT $1, $2, s, CASE WHEN s = $3 THEN $4::timestamptz ELSE $5::timestamptz END FROM unnest($6::text[]) s`,
			[]any{f.userID, droppedActivityProfile, f.old, oldDrop, drop, f.all}},
	} {
		if _, err := pool.Exec(ctx, step.sql, step.args...); err != nil {
			t.Fatalf("seeding: %v\n%s", err, step.sql)
		}
	}
	return f
}

// A drop ends once any episode of the series has progress or a history-hide
// stamp newer than it, whatever the episode's ID looks like, and nothing else
// ends it. The read finds anchored episode IDs by key range and every other
// episode through the series, so each kind of episode gets a case.
func TestActiveDroppedSeriesFollowsLaterActivityDB(t *testing.T) {
	f := seedDroppedSeriesActivity(t)
	ctx := t.Context()

	active, err := f.repo.ActiveSeriesIDs(ctx, f.userID, droppedActivityProfile)
	if err != nil {
		t.Fatal(err)
	}
	active = slices.Sorted(slices.Values(active))
	if !slices.Equal(active, f.active) {
		t.Fatalf("active drops = %v, want %v", active, f.active)
	}

	// checkListed fails unless listed holds exactly the drops of want, each
	// marked active only if its drop stays active.
	checkListed := func(listed []DroppedSeries, want []string) {
		t.Helper()
		got := make([]string, 0, len(listed))
		for _, d := range listed {
			got = append(got, d.SeriesID)
			if wantActive := slices.Contains(f.active, d.SeriesID); d.Active != wantActive {
				t.Errorf("drop of %s active = %v, want %v", d.SeriesID, d.Active, wantActive)
			}
		}
		slices.Sort(got)
		if want = slices.Sorted(slices.Values(want)); !slices.Equal(got, want) {
			t.Fatalf("listed drops %v, want %v", got, want)
		}
	}
	listed, err := f.repo.ListDropped(ctx, f.userID, droppedActivityProfile, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkListed(listed, f.all)
	named, err := f.repo.ListDropped(ctx, f.userID, droppedActivityProfile, []string{f.old, f.generated})
	if err != nil {
		t.Fatal(err)
	}
	checkListed(named, []string{f.old, f.generated})

	// Undropping one series prunes every ended drop and keeps the others.
	if err := f.repo.Undrop(ctx, f.userID, droppedActivityProfile, f.stray); err != nil {
		t.Fatal(err)
	}
	rest, err := f.repo.ListDropped(ctx, f.userID, droppedActivityProfile, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkListed(rest, slices.DeleteFunc(slices.Clone(f.active), func(id string) bool { return id == f.stray }))
}
