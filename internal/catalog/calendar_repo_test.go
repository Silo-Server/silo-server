package catalog

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/metadata/showstatus"
)

func TestBuildListEventsQuery_RejectsExplicitLibraryOutsideAllowedScope(t *testing.T) {
	t.Parallel()

	repo := &CalendarRepository{}
	libraryID := 7
	query, _ := repo.buildListEventsQuery(CalendarFilter{
		Start:             time.Date(2026, time.April, 6, 0, 0, 0, 0, time.UTC),
		End:               time.Date(2026, time.April, 12, 0, 0, 0, 0, time.UTC),
		LibraryID:         &libraryID,
		AllowedLibraryIDs: []int{1, 2},
	})

	if !strings.Contains(query, "WHERE mi.type = 'movie' AND LEAST(mi.digital_release_date, mi.physical_release_date) BETWEEN $1::date AND $2::date AND 1 = 0") {
		t.Fatalf("expected movie branch to short-circuit inaccessible library selection, got:\n%s", query)
	}
	if !strings.Contains(query, "e.air_date BETWEEN $1::date AND $2::date AND e.season_number > 0 AND "+episodeShownSQL("e")+" AND 1 = 0") {
		t.Fatalf("expected episode branch to short-circuit inaccessible library selection, got:\n%s", query)
	}
	if !strings.Contains(query, "s.air_date BETWEEN $1::date AND $2::date AND s.season_number > 0 AND (NOT EXISTS (SELECT 1 FROM episodes e WHERE e.series_id = s.series_id AND e.season_number = s.season_number) OR EXISTS (SELECT 1 FROM episodes e WHERE e.series_id = s.series_id AND e.season_number = s.season_number AND "+episodeShownSQL("e")+")) AND 1 = 0") {
		t.Fatalf("expected season branch to short-circuit inaccessible library selection, got:\n%s", query)
	}
}

// Issue #6893: the last episode Silo knows of got the finale badge while its
// season was still running, even when that was the season's first episode.
func TestCalendarMarksFinaleOnlyInFinishedSeasonDB(t *testing.T) {
	pool := newTestPool(t)
	ctx := t.Context()
	exec := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	type episode struct {
		season, number int
		unlisted       bool
		inLibrary      bool
		synthetic      bool
		undated        bool
		date           *time.Time // nil airs on airDate unless undated
	}
	type season struct {
		number int
		date   *time.Time
	}
	currentDate := func(t *testing.T) time.Time {
		t.Helper()
		var date time.Time
		if err := pool.QueryRow(ctx, `SELECT CURRENT_DATE`).Scan(&date); err != nil {
			t.Fatalf("read CURRENT_DATE: %v", err)
		}
		return date
	}
	// Cases point at these, and each attempt sets them before seeding.
	var today, tomorrow time.Time
	airDate := time.Date(2020, time.January, 6, 0, 0, 0, 0, time.UTC)
	past := airDate.AddDate(1, 0, 0)
	future := time.Date(2999, time.January, 6, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		showStatus string
		episodes   []episode
		seasons    []season // seed these season rows before adding episodes
		want       string
	}{
		{"running season with one known episode", showstatus.Returning, []episode{{season: 2, number: 1}}, nil, "S2E1 premiere"},
		{"special season does not end a season", showstatus.Returning, []episode{{season: 1, number: 2}}, []season{{0, &past}}, "S1E2"},
		{"later episode aired outside the window", showstatus.Returning, []episode{{season: 1, number: 1}, {season: 1, number: 2}, {season: 2, number: 1, date: &past}}, nil, "S1E1 premiere, S1E2 finale"},
		{"undated renewal", showstatus.Returning, []episode{{season: 2, number: 1}}, []season{{3, nil}}, "S2E1 premiere"},
		{"future season premiere", showstatus.Returning, []episode{{season: 1, number: 7}}, []season{{2, &future}}, "S1E7"},
		{"past season premiere without episodes", showstatus.Returning, []episode{{season: 1, number: 2}}, []season{{2, &past}}, "S1E2 finale"},
		{"only unlisted episodes have aired in the later season", showstatus.Returning, []episode{{season: 1, number: 7}, {season: 2, number: 1, date: &past, unlisted: true}, {season: 2, number: 2, date: &future}}, []season{{2, &past}}, "S1E7"},
		{"later season is unlisted", showstatus.Returning, []episode{{season: 1, number: 2}, {season: 2, number: 1, unlisted: true}}, nil, "S1E2"},
		{"synthetic later season visible via episode_libraries", showstatus.Returning, []episode{{season: 1, number: 7}, {season: 2, number: 1, unlisted: true, inLibrary: true, synthetic: true}}, nil, "S1E7 finale, S2E1 premiere"},
		{"synthetic later season listed episode aired outside window", showstatus.Returning, []episode{{season: 1, number: 7}, {season: 2, number: 1, synthetic: true, date: &past}}, nil, "S1E7 finale"},
		{"synthetic later season unlisted without file", showstatus.Returning, []episode{{season: 1, number: 7}, {season: 2, number: 1, unlisted: true, synthetic: true, date: &past}}, nil, "S1E7"},
		{"later season unlisted episode visible via episode_libraries", showstatus.Returning, []episode{{season: 1, number: 7}, {season: 2, number: 1, unlisted: true, inLibrary: true, date: &past}}, nil, "S1E7 finale"},
		{"synthetic later season airs today", showstatus.Returning, []episode{{season: 1, number: 7}, {season: 2, number: 1, synthetic: true, date: &today}}, nil, "S1E7 finale"},
		{"synthetic later season airs tomorrow", showstatus.Returning, []episode{{season: 1, number: 7}, {season: 2, number: 1, synthetic: true, date: &tomorrow}}, nil, "S1E7"},
		{"synthetic later season visible via episode_libraries but future", showstatus.Returning, []episode{{season: 1, number: 7}, {season: 2, number: 1, unlisted: true, inLibrary: true, synthetic: true, date: &tomorrow}}, nil, "S1E7"},
		{"synthetic later season undated", showstatus.Returning, []episode{{season: 1, number: 7}, {season: 2, number: 1, synthetic: true, undated: true}}, nil, "S1E7"},
		{"empty later season premieres today", showstatus.Returning, []episode{{season: 1, number: 7}}, []season{{2, &today}}, "S1E7 finale"},
		{"empty later season premieres tomorrow", showstatus.Returning, []episode{{season: 1, number: 7}}, []season{{2, &tomorrow}}, "S1E7"},
		{"past season date ignored when season has only future episode", showstatus.Returning, []episode{{season: 1, number: 7}, {season: 2, number: 1, date: &tomorrow}}, []season{{2, &past}}, "S1E7"},
		{"past season date ignored when season has only undated episode", showstatus.Returning, []episode{{season: 1, number: 7}, {season: 2, number: 1, undated: true}}, []season{{2, &past}}, "S1E7"},
		{"ended series", showstatus.Ended, []episode{{season: 1, number: 1}, {season: 1, number: 2}}, nil, "S1E1 premiere, S1E2 finale"},
		{"canceled series", showstatus.Canceled, []episode{{season: 1, number: 2}}, nil, "S1E2 finale"},
	} {
		attempt := func(t *testing.T) string {
			today = currentDate(t)
			tomorrow = today.AddDate(0, 0, 1)
			seriesID := fmt.Sprintf("calendar-finale-%d", time.Now().UnixNano())
			var folderID int
			if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, seriesID).Scan(&folderID); err != nil {
				t.Fatalf("seed library: %v", err)
			}
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, seriesID)
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID)
			})
			exec(t, `INSERT INTO media_items (content_id, type, title, show_status) VALUES ($1, 'series', $1, $2)`, seriesID, tc.showStatus)
			exec(t, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, seriesID, folderID)
			addSeason := func(number int, date *time.Time) string {
				seasonID := fmt.Sprintf("%s-s%d", seriesID, number)
				exec(t, `INSERT INTO seasons (content_id, series_id, season_number, air_date) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, seasonID, seriesID, number, date)
				return seasonID
			}
			for _, s := range tc.seasons {
				addSeason(s.number, s.date)
			}
			for _, ep := range tc.episodes {
				var seasonArg any
				episodeID := fmt.Sprintf("%s-s%de%d", seriesID, ep.season, ep.number)
				if !ep.synthetic {
					seasonID := addSeason(ep.season, nil)
					seasonArg = seasonID
					episodeID = fmt.Sprintf("%se%d", seasonID, ep.number)
				}
				var dateArg any
				if !ep.undated {
					dateArg = airDate
					if ep.date != nil {
						dateArg = *ep.date
					}
				}
				exec(t, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, air_date, unlisted)
					VALUES ($1, $2, $3, $4, $5, $1, $6, $7)`,
					episodeID, seriesID, seasonArg, ep.season, ep.number, dateArg, ep.unlisted)
				if ep.inLibrary {
					exec(t, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, episodeID, folderID)
				}
			}

			events, err := NewCalendarRepository(pool).ListEvents(ctx, CalendarFilter{Start: airDate, End: airDate, LibraryID: &folderID})
			if err != nil {
				t.Fatalf("ListEvents: %v", err)
			}
			got := make([]string, 0, len(events))
			for _, ev := range events {
				badges := fmt.Sprintf("S%dE%d", *ev.SeasonNumber, *ev.EpisodeNumber)
				if ev.IsPremiere {
					badges += " premiere"
				}
				if ev.IsFinale {
					badges += " finale"
				}
				got = append(got, badges)
			}
			return strings.Join(got, ", ")
		}
		t.Run(tc.name, func(t *testing.T) {
			got := attempt(t)
			// ListEvents reads CURRENT_DATE itself. If midnight passed after
			// seeding, the fixtures were a day old, so seed again.
			if !currentDate(t).Equal(today) {
				got = attempt(t)
			}
			if got != tc.want {
				t.Fatalf("calendar = %q, want %q", got, tc.want)
			}
		})
	}
}
