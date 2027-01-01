package catalog

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// rewatchShow is a show with three regular episodes, one file each, and what a
// profile did with it, an hour apart: "1" plays S01E01 to the end, "m1" marks it
// watched, "i1" imports a play, "p1" pauses it, "c1" clears its resume point,
// "u1" marks it unwatched and "s" in place of the number is the special S00E01.
type rewatchShow struct {
	name, history string
	special       bool
	setup         string // SQL on the files; $1 is the show
	quality       string
	next, play    string // the episode Next Up and the series' Play offer
	resume        string // what Next Up offers with resume points included
}

func (s rewatchShow) seed(t *testing.T, f nextUpSpecialsFixture, id string) {
	t.Helper()
	episodes := []nextUpTestEpisode{{1, 1, false}, {1, 2, false}, {1, 3, false}}
	if s.special {
		episodes = append(episodes, nextUpTestEpisode{0, 1, false})
	}
	f.seedSeries(t, id, episodes, nil, time.Time{})
	if s.setup != "" {
		f.exec(t, s.setup, id)
	}
	at := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	for i, event := range strings.Fields(s.history) {
		at = at.Add(time.Hour)
		kind, number := event[:len(event)-1], event[len(event)-1:]
		episode := id + "-s01e0" + number
		if number == "s" {
			episode = id + "-s00e01"
		}
		if kind == "u" {
			f.exec(t, `DELETE FROM user_watch_progress WHERE user_id=$1 AND profile_id=$2 AND media_item_id=$3`, f.userID, f.profileID, episode)
			f.exec(t, `INSERT INTO user_history_hidden_items (user_id,profile_id,media_item_id,hidden_before) VALUES ($1,$2,$3,$4)`, f.userID, f.profileID, episode, at)
			continue
		}
		source, played := map[string]string{"": "playback", "m": "manual", "i": "import"}[kind]
		position := 0
		if kind == "p" {
			position = 300
		}
		f.exec(t, `INSERT INTO user_watch_progress (user_id,profile_id,media_item_id,position_seconds,completed,updated_at) VALUES ($1,$2,$3,$4,$5,$6)
			ON CONFLICT (user_id,profile_id,media_item_id) DO UPDATE SET position_seconds=EXCLUDED.position_seconds,
				completed=user_watch_progress.completed OR EXCLUDED.completed, updated_at=EXCLUDED.updated_at`,
			f.userID, f.profileID, episode, position, played, at)
		if played {
			f.exec(t, `INSERT INTO user_watch_history (id,user_id,profile_id,media_item_id,watched_at,duration_seconds,completed,source) VALUES ($1,$2,$3,$4,$5,1800,true,$6)`,
				fmt.Sprintf("%s-%d", id, i), f.userID, f.profileID, episode, at, source)
		}
	}
}

// Replaying a finished show offers the wrong next episode, offers one nobody
// reached by replaying, or Home and the show's Play button disagree.
func TestRewatchNextEpisodePostgres(t *testing.T) {
	f := newNextUpSpecialsFixture(t)
	store, err := pgstore.NewPostgresProvider(f.pool).ForUser(t.Context(), f.userID)
	if err != nil {
		t.Fatal(err)
	}
	repo := NewNextUpRepository(f.pool, pgstore.NewPostgresProvider(f.pool))
	resolver := NewPlayableTargetResolver(f.pool)

	shows := []rewatchShow{
		{name: "replayed the first", history: "1 2 3 1", next: "2", play: "2", resume: "2"},
		{name: "replayed two", history: "1 2 3 1 2", next: "3", play: "3", resume: "3"},
		{name: "marked watched again", history: "1 2 3 m1", next: "2", play: "2", resume: "2"},
		{name: "finished once", history: "1 2 3", play: "1"},
		{name: "replayed the finale", history: "1 2 3 3", play: "1"},
		{name: "one left to watch", history: "1 2 1", next: "3", play: "3", resume: "3"},
		{name: "went back to a skipped one", history: "2 3 1", play: "1"},
		{name: "skipped one marked watched", history: "2 3 m1", play: "1"},
		{name: "imported out of order", history: "i2 i3 i1", play: "1"},
		{name: "cleared a resume point", history: "1 2 3 c1", play: "1"},
		{name: "marked unwatched, then watched", history: "1 2 3 u1 m1", play: "1"},
		{name: "paused the replay", history: "1 2 3 p2", play: "2", resume: "2"},
		{name: "paused the next one", history: "1 2 3 1 p2", play: "2", resume: "2"},
		{name: "finished past a paused one", history: "1 2 3 p1 2", next: "3", play: "3", resume: "3"},
		{name: "replayed after finishing past a paused one", history: "1 2 3 p2 3 1", next: "2", play: "2", resume: "2"},
		{name: "paused a replay with one left", history: "1 2 p1", next: "3", play: "3", resume: "1"},
		{name: "paused a first watch, replayed", history: "1 p2 1", next: "3", play: "2", resume: "2"},
		{name: "special left to watch", special: true, history: "1 2 3 1", next: "2", play: "2", resume: "2"},
		{name: "special after a replay", special: true, history: "1 2 3 1 s", next: "2", play: "2", resume: "2"},
		{name: "paused the special again", special: true, history: "s 1 2 3 1 ps", next: "2", play: "2", resume: "s"},
		{name: "special after the finale", special: true, history: "1 2 3 s", play: "1"},
		{name: "next one above the limit", quality: "1080p", history: "1 2 3 1", next: "3", play: "3", resume: "3",
			setup: `UPDATE media_files SET resolution = CASE WHEN episode_id = $1 || '-s01e02' THEN '2160p' ELSE '1080p' END WHERE episode_id LIKE $1 || '-%'`},
		{name: "last one above the limit", quality: "1080p", history: "1 2 1", next: "2", play: "2", resume: "2",
			setup: `UPDATE media_files SET resolution = CASE WHEN episode_id = $1 || '-s01e03' THEN '2160p' ELSE '1080p' END WHERE episode_id LIKE $1 || '-%'`},
		{name: "two in one file", history: "1 2 3 1", next: "3", play: "3", resume: "3",
			setup: `WITH gone AS (DELETE FROM media_files WHERE episode_id = $1 || '-s01e02')
				UPDATE media_files SET multi_episode_start = 1, multi_episode_end = 2 WHERE episode_id = $1 || '-s01e01'`},
	}
	for i, show := range shows {
		id := fmt.Sprintf("%s-%02d", f.prefix, i)
		show.seed(t, f, id)
		t.Run(show.name, func(t *testing.T) {
			access := AccessFilter{MaxPlaybackQuality: show.quality}
			episode := func(number string) string {
				switch number {
				case "":
					return ""
				case "s":
					return id + "-s00e01"
				}
				return id + "-s01e0" + number
			}
			for _, lookup := range []struct {
				name   string
				query  NextUpQuery
				wanted string
			}{
				{"Home", NextUpQuery{}, show.next},
				{"series", NextUpQuery{SeriesID: id}, show.next},
				{"series with resume points", NextUpQuery{SeriesID: id, EnableResumable: true}, show.resume},
			} {
				q := lookup.query
				q.UserID, q.ProfileID, q.AccessFilter, q.Limit, q.EnableRewatching = f.userID, f.profileID, access, 100, true
				rows, err := repo.ListNextUp(t.Context(), q)
				if err != nil {
					t.Fatal(err)
				}
				got := ""
				for _, row := range rows {
					if row.SeriesID == id {
						got = row.ContentID
					}
				}
				if got != episode(lookup.wanted) {
					t.Errorf("Next Up (%s) = %q, want %q", lookup.name, got, episode(lookup.wanted))
				}
			}
			season := 1
			series, first := PlayableTargetInput{ContentID: id, Type: "series"}, PlayableTargetInput{ContentID: id + "-S01", Type: "season", SeriesID: id, SeasonNumber: &season}
			targets, err := resolver.Resolve(t.Context(), PlayableTargetQuery{
				UserID: f.userID, ProfileID: f.profileID, Access: access, ProgressStore: store, EnableRewatching: true,
				Items: []PlayableTargetInput{series, first},
			})
			if err != nil {
				t.Fatal(err)
			}
			if targets[series.Key()] != episode(show.play) || targets[first.Key()] != episode(show.play) {
				t.Errorf("Play = %q on the series and %q on the season, want %q", targets[series.Key()], targets[first.Key()], episode(show.play))
			}
		})
	}

	// A paused replay takes its place by time. Listed after the other rows, the
	// client's page would cut it.
	rows, err := repo.ListNextUp(t.Context(), NextUpQuery{UserID: f.userID, ProfileID: f.profileID, Limit: 100, EnableRewatching: true, EnableResumable: true})
	if err != nil {
		t.Fatal(err)
	}
	for i, row := range rows[1:] {
		if row.replay && row.ActivityAt.After(rows[i].ActivityAt) {
			t.Errorf("paused replay %s (%s) follows %s (%s)", row.ContentID, row.ActivityAt, rows[i].ContentID, rows[i].ActivityAt)
		}
	}
}
