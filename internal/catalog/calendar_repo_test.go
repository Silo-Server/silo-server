package catalog

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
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

// TestCalendarMovieHomeReleaseDB pins the movie calendar date: a movie is
// listed once, on its earliest home release (digital or physical), never on
// its primary (usually theatrical) date, and the event names which release it
// is. A movie with no home release yet is not listed.
func TestCalendarMovieHomeReleaseDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	suffix := time.Now().UnixNano()

	var libraryID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`,
		fmt.Sprintf("calendar-digital-%d", suffix),
	).Scan(&libraryID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, libraryID)
	})

	date := func(s string) *string { return &s }
	movies := []struct {
		name     string
		primary  *string
		digital  *string
		physical *string
		wantDate string
		wantKind string
	}{
		{"digital only", date("2026-10-02"), date("2026-11-05"), nil, "2026-11-05", HomeReleaseDigital},
		{"physical first", nil, date("2026-11-20"), date("2026-11-03"), "2026-11-03", HomeReleasePhysical},
		{"digital first", nil, date("2026-11-08"), date("2026-11-22"), "2026-11-08", HomeReleaseDigital},
		{"same day", nil, date("2026-11-12"), date("2026-11-12"), "2026-11-12", HomeReleaseDigital},
		{"physical only", nil, nil, date("2026-11-18"), "2026-11-18", HomeReleasePhysical},
		{"theatrical only", date("2026-11-14"), nil, nil, "", ""},
		{"home release after the window", date("2026-11-25"), date("2026-12-15"), nil, "", ""},
	}

	itemRepo := NewItemRepository(pool)
	ids := make(map[string]string, len(movies))
	for i, m := range movies {
		id := fmt.Sprintf("movie:calendar-digital-%d-%d", suffix, i)
		ids[id] = m.name
		if err := itemRepo.Upsert(ctx, &models.MediaItem{
			ContentID:           id,
			Type:                "movie",
			Title:               fmt.Sprintf("Calendar Digital %d %s", suffix, m.name),
			Status:              "matched",
			ReleaseDate:         m.primary,
			DigitalReleaseDate:  m.digital,
			PhysicalReleaseDate: m.physical,
		}); err != nil {
			t.Fatalf("upsert %s: %v", m.name, err)
		}
		batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, libraryID)
		t.Cleanup(func() {
			batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id = $1`, id)
		})

		// The item round-trips the dates, so a later upsert of the read-back
		// item cannot clear them.
		stored, err := itemRepo.GetByID(ctx, id)
		if err != nil {
			t.Fatalf("get %s: %v", m.name, err)
		}
		got := [2]string{derefDate(stored.DigitalReleaseDate), derefDate(stored.PhysicalReleaseDate)}
		if want := [2]string{derefDate(m.digital), derefDate(m.physical)}; got != want {
			t.Fatalf("%s: stored (digital, physical) = %q, want %q", m.name, got, want)
		}
	}

	events, err := NewCalendarRepository(pool).ListEvents(ctx, CalendarFilter{
		Start:             time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC),
		End:               time.Date(2026, time.November, 30, 0, 0, 0, 0, time.UTC),
		AllowedLibraryIDs: []int{libraryID},
	})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}

	got := make(map[string]CalendarEvent)
	for _, ev := range events {
		name, ok := ids[ev.ContentID]
		if !ok {
			continue
		}
		if _, dup := got[name]; dup {
			t.Fatalf("%s: listed more than once", name)
		}
		got[name] = ev
	}
	for _, m := range movies {
		ev, listed := got[m.name]
		if m.wantDate == "" {
			if listed {
				t.Errorf("%s: listed on %s, want it outside the window", m.name, ev.AirDate.Format(time.DateOnly))
			}
			continue
		}
		if d := ev.AirDate.Format(time.DateOnly); !listed || d != m.wantDate || ev.HomeRelease != m.wantKind {
			t.Errorf("%s: listed %v on %s as %q, want %s as %q", m.name, listed, d, ev.HomeRelease, m.wantDate, m.wantKind)
		}
	}

	// Under a 1080p ceiling the calendar lists only a movie with a file the
	// viewer may play.
	for id, name := range ids {
		switch name {
		case "digital only":
			batchEquivExec(t, pool, `INSERT INTO media_files (content_id, media_folder_id, file_path, resolution) VALUES ($1, $2, $3, '2160p')`, id, libraryID, "/"+id+".mkv")
		case "physical first":
			batchEquivExec(t, pool, `INSERT INTO media_files (content_id, media_folder_id, file_path, resolution) VALUES ($1, $2, $3, '1080p')`, id, libraryID, "/"+id+".mkv")
		}
	}
	capped, err := NewCalendarRepository(pool).ListEvents(ctx, CalendarFilter{
		Start:              time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC),
		End:                time.Date(2026, time.November, 30, 0, 0, 0, 0, time.UTC),
		AllowedLibraryIDs:  []int{libraryID},
		MaxPlaybackQuality: "1080p",
	})
	if err != nil {
		t.Fatalf("ListEvents under a ceiling: %v", err)
	}
	var cappedNames []string
	for _, ev := range capped {
		if name, ok := ids[ev.ContentID]; ok {
			cappedNames = append(cappedNames, name)
		}
	}
	if len(cappedNames) != 1 || cappedNames[0] != "physical first" {
		t.Errorf("under a 1080p ceiling: listed %v, want [physical first]", cappedNames)
	}
}

func derefDate(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

type unlistedCalendarFixture struct {
	libraryID                    int
	seriesID, s2ID, s3ID, epS1E2 string
}

func seedUnlistedCalendarSeries(t *testing.T, pool *pgxpool.Pool) unlistedCalendarFixture {
	t.Helper()
	ctx := context.Background()
	suffix := time.Now().UnixNano()

	var libraryID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`,
		fmt.Sprintf("calendar-unlisted-%d", suffix),
	).Scan(&libraryID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, libraryID)
	})

	seriesID := fmt.Sprintf("series:calendar-unlisted-%d", suffix)
	batchEquivExec(t, pool, `
		INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'series', $2, 'matched', '{}'::text[])`,
		seriesID, fmt.Sprintf("Blue Box %d", suffix))
	batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, seriesID, libraryID)
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id = $1`, seriesID)
	})

	s1ID, s2ID, s3ID := seriesID+"-s1", seriesID+"-s2", seriesID+"-s3"
	batchEquivExec(t, pool, `
		INSERT INTO seasons (content_id, series_id, season_number, title, air_date)
		VALUES ($1, $4, 1, 'Season 1', '2020-01-01'),
		       ($2, $4, 2, 'Obsolete Season 2', '2099-12-07'),
		       ($3, $4, 3, 'Announced Season 3', '2099-12-08')`,
		s1ID, s2ID, s3ID, seriesID)

	epS1E1, epS1E2 := seriesID+"-s1e1", seriesID+"-s1e2"
	epS1E3Ghost, epS1E4GhostFuture := seriesID+"-s1e3", seriesID+"-s1e4"
	epS1E5PlayableUnlisted, epS2E1Obsolete := seriesID+"-s1e5", seriesID+"-s2e1"
	batchEquivExec(t, pool, `
		INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, air_date, unlisted)
		VALUES ($1, $7, $8,  1, 1, 'Ep 1',                '2020-01-01', false),
		       ($2, $7, $8,  1, 2, 'Ep 2 Finale',         '2099-12-07', false),
		       ($3, $7, $8,  1, 3, 'TMDB Ghost Same Day', '2099-12-07', true),
		       ($4, $7, $8,  1, 4, 'TMDB Ghost Future',   '2099-12-05', true),
		       ($5, $7, $8,  1, 5, 'Playable Parked',     '2020-01-02', true),
		       ($6, $7, $9,  2, 1, 'Obsolete S2E1',       '2099-12-07', true)`,
		epS1E1, epS1E2, epS1E3Ghost, epS1E4GhostFuture, epS1E5PlayableUnlisted, epS2E1Obsolete,
		seriesID, s1ID, s2ID)

	var fileID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, episode_id, season_number, episode_number)
		VALUES ($1, $2, 1, $3, $4, 1, 5) RETURNING id`,
		libraryID, fmt.Sprintf("/tv/BlueBox-%d/S01E05.mkv", suffix), seriesID, epS1E5PlayableUnlisted).Scan(&fileID); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_files WHERE id = $1`, fileID)
	})
	batchEquivExec(t, pool, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, epS1E5PlayableUnlisted, libraryID)
	return unlistedCalendarFixture{libraryID: libraryID, seriesID: seriesID, s2ID: s2ID, s3ID: s3ID, epS1E2: epS1E2}
}

// TestCalendarAndUpcomingSkipUnlistedEpisodesDB verifies that unlisted episode
// rows are hidden from Calendar (including finale calculation and obsolete
// season premieres), ListUpcoming, ListBySeriesAndAirDates, and series
// last/next air dates, while preserving announced seasons with no episodes and
// keeping playable unlisted rows with files in latest_available_episode_air_date_at
// and season availability.
func TestCalendarAndUpcomingSkipUnlistedEpisodesDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	fx := seedUnlistedCalendarSeries(t, pool)

	events, err := NewCalendarRepository(pool).ListEvents(ctx, CalendarFilter{
		Start:             time.Date(2099, time.December, 1, 0, 0, 0, 0, time.UTC),
		End:               time.Date(2099, time.December, 31, 0, 0, 0, 0, time.UTC),
		AllowedLibraryIDs: []int{fx.libraryID},
	})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	byID := make(map[string]CalendarEvent, len(events))
	for _, ev := range events {
		byID[ev.ContentID] = ev
	}
	if len(byID) != 2 {
		t.Fatalf("calendar events = %+v, want exactly 2 (S1E2, S3 premiere)", events)
	}
	if ev, ok := byID[fx.epS1E2]; !ok || !ev.IsFinale {
		t.Errorf("S1E2 event = %+v (present=%v), want present with IsFinale=true", ev, ok)
	}
	if ev, ok := byID[fx.s3ID]; !ok || ev.Type != "season_premiere" {
		t.Errorf("Season 3 premiere = %+v (present=%v), want season_premiere", ev, ok)
	}
	if _, leaked := byID[fx.s2ID]; leaked {
		t.Error("obsolete Season 2 with only unlisted episodes leaked as season_premiere")
	}

	epRepo := NewEpisodeRepository(pool)
	upcoming, _, err := epRepo.ListUpcoming(ctx, time.Date(2099, time.December, 1, 0, 0, 0, 0, time.UTC), fx.seriesID, "", fx.libraryID, 50, 0, AccessFilter{AllowedLibraryIDs: []int{fx.libraryID}}, false)
	if err != nil {
		t.Fatalf("ListUpcoming: %v", err)
	}
	if len(upcoming) != 1 || upcoming[0].ContentID != fx.epS1E2 {
		t.Fatalf("ListUpcoming = %+v, want only listed S1E2", upcoming)
	}
	byAirDate, err := epRepo.ListBySeriesAndAirDates(ctx, fx.seriesID, []string{"2099-12-07"})
	if err != nil {
		t.Fatalf("ListBySeriesAndAirDates: %v", err)
	}
	// Every same-day row comes back; linking prefers the listed one.
	if got := byAirDate["2099-12-07"]; len(got) != 3 {
		t.Fatalf("ListBySeriesAndAirDates(2099-12-07) = %+v, want the listed S1E2 and both unlisted rows", got)
	}
	// A date only an unlisted row has still finds it, so a file named by
	// that date can link.
	byAirDate, err = epRepo.ListBySeriesAndAirDates(ctx, fx.seriesID, []string{"2020-01-02"})
	if err != nil {
		t.Fatalf("ListBySeriesAndAirDates: %v", err)
	}
	if got := byAirDate["2020-01-02"]; len(got) != 1 || !got[0].Unlisted {
		t.Fatalf("ListBySeriesAndAirDates(2020-01-02) = %+v, want the unlisted row", got)
	}

	if err := RefreshSeriesAirDates(ctx, pool, []string{fx.seriesID}); err != nil {
		t.Fatalf("RefreshSeriesAirDates: %v", err)
	}
	var lastAired, lastAvail, nextAiring *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT last_air_date_at, latest_available_episode_air_date_at, next_air_date_at
		FROM media_items WHERE content_id = $1`, fx.seriesID).Scan(&lastAired, &lastAvail, &nextAiring); err != nil {
		t.Fatalf("read series air dates: %v", err)
	}
	// The unlisted 2020-01-02 row holds a file, so it counts.
	if lastAired == nil || lastAired.Format(time.DateOnly) != "2020-01-02" {
		t.Errorf("last_air_date_at = %v, want 2020-01-02 (the playable unlisted row)", lastAired)
	}
	if lastAvail == nil || lastAvail.Format(time.DateOnly) != "2020-01-02" {
		t.Errorf("latest_available_episode_air_date_at = %v, want 2020-01-02 (playable unlisted file)", lastAvail)
	}
	if nextAiring == nil || nextAiring.Format(time.DateOnly) != "2099-12-07" {
		t.Errorf("next_air_date_at = %v, want 2099-12-07 (listed S1E2, ignoring unlisted 2099-12-05)", nextAiring)
	}

	avail, err := NewItemRepository(pool).SeriesSeasonAvailability(ctx, []string{fx.seriesID}, AccessFilter{AllowedLibraryIDs: []int{fx.libraryID}})
	if err != nil {
		t.Fatalf("SeriesSeasonAvailability: %v", err)
	}
	if s1 := avail[fx.seriesID][1]; s1.Total != 3 || s1.Have != 1 {
		t.Errorf("Season 1 availability = %+v, want Total=3 (2 listed + 1 playable unlisted), Have=1", s1)
	}
}

// A season whose only shown episode is unlisted but held in a library has no
// listed rows to name its finale, so the episode is no finale rather than an
// unreadable event that fails the whole calendar.
func TestCalendarUnlistedEpisodeWithAFileAloneInItsSeasonDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	fx := seedUnlistedCalendarSeries(t, pool)
	var s2e1 string
	if err := pool.QueryRow(ctx, `SELECT content_id FROM episodes WHERE series_id = $1 AND season_number = 2 AND episode_number = 1`, fx.seriesID).
		Scan(&s2e1); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, s2e1, fx.libraryID); err != nil {
		t.Fatal(err)
	}
	events, err := NewCalendarRepository(pool).ListEvents(ctx, CalendarFilter{
		Start:             time.Date(2099, time.December, 1, 0, 0, 0, 0, time.UTC),
		End:               time.Date(2099, time.December, 31, 0, 0, 0, 0, time.UTC),
		AllowedLibraryIDs: []int{fx.libraryID},
	})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	for _, event := range events {
		if event.ContentID == s2e1 {
			if event.IsFinale {
				t.Errorf("S2E1 IsFinale = true, want false")
			}
			return
		}
	}
	t.Errorf("events = %+v, want S2E1, which a library holds", events)
}
