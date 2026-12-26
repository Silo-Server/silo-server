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
	}
	airDate := time.Date(2027, time.January, 6, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		showStatus string
		episodes   []episode
		seasons    []int // seasons without episodes
		want       string
	}{
		{"running season with one known episode", showstatus.Returning, []episode{{season: 2, number: 1}}, nil, "S2E1 premiere"},
		{"special season does not end a season", showstatus.Returning, []episode{{season: 1, number: 2}}, []int{0}, "S1E2"},
		{"later season has episodes", showstatus.Returning, []episode{{season: 1, number: 1}, {season: 1, number: 2}, {season: 2, number: 1}}, nil, "S1E1 premiere, S1E2 finale, S2E1 premiere"},
		{"later season has no episodes yet", showstatus.Returning, []episode{{season: 1, number: 2}}, []int{2}, "S1E2 finale"},
		{"later season is unlisted", showstatus.Returning, []episode{{season: 1, number: 2}, {season: 2, number: 1, unlisted: true}}, nil, "S1E2"},
		{"ended series", showstatus.Ended, []episode{{season: 1, number: 1}, {season: 1, number: 2}}, nil, "S1E1 premiere, S1E2 finale"},
		{"canceled series", showstatus.Canceled, []episode{{season: 1, number: 2}}, nil, "S1E2 finale"},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			addSeason := func(number int) string {
				seasonID := fmt.Sprintf("%s-s%d", seriesID, number)
				exec(t, `INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, seasonID, seriesID, number)
				return seasonID
			}
			for _, number := range tc.seasons {
				addSeason(number)
			}
			for _, ep := range tc.episodes {
				seasonID := addSeason(ep.season)
				exec(t, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, air_date, unlisted)
					VALUES ($1, $2, $3, $4, $5, $1, $6, $7)`,
					fmt.Sprintf("%se%d", seasonID, ep.number), seriesID, seasonID, ep.season, ep.number, airDate, ep.unlisted)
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
			if joined := strings.Join(got, ", "); joined != tc.want {
				t.Fatalf("calendar = %q, want %q", joined, tc.want)
			}
		})
	}
}
