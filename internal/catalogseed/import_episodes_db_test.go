package catalogseed

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// An imported catalog gets no scan, so the import itself must add the episode
// library memberships that make its episodes visible, keep the provider IDs
// that stop an opened episode from counting as unmatched, and set up the
// libraries it creates. The target holds a title already, as most do, so this
// covers the upsert path rather than the COPY path for an empty catalog.
func TestImportedEpisodesAreVisibleAndMatchedDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	root := t.TempDir()
	for _, dir := range []string{"movies", "tv"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const seriesCount, episodesPerSeries = 3, 4
	run := time.Now().UnixNano()
	bundle := importTestBundle(root, run, seriesCount, episodesPerSeries)
	placeholder := fmt.Sprintf("import-test-%d-placeholder", run)
	itemIDs := []string{placeholder}
	for _, item := range bundle.Items {
		itemIDs = append(itemIDs, item.ContentID)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id IN (SELECT media_folder_id FROM media_folder_paths WHERE path LIKE $1)`, root+"/%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id = ANY($1)`, itemIDs)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'movie', 'Placeholder')`, placeholder); err != nil {
		t.Fatal(err)
	}

	var setUp []string
	service := NewService(pool, catalog.NewPersonRepository(pool), nil).
		WithLibraryCreated(func(_ context.Context, libraryID int, name, libraryType string) error {
			setUp = append(setUp, fmt.Sprintf("%s %s %t", name, libraryType, libraryID > 0))
			return nil
		})
	data, err := encodeBundle(bundle)
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.Import(ctx, data, ImportOptions{ConflictMode: ConflictModeSkipExisting})
	if err != nil {
		t.Fatal(err)
	}
	episodes := seriesCount * episodesPerSeries
	if result.EpisodesCreated != episodes {
		t.Fatalf("imported %d episodes, want %d", result.EpisodesCreated, episodes)
	}
	// The libraries it created get the Home rows a new library gets.
	if want := []string{"Imported Movies movies true", "Imported TV series true"}; !slices.Equal(setUp, want) {
		t.Fatalf("set up libraries %q, want %q", setUp, want)
	}

	var members, matched, seriesWithLatest int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM episode_libraries el JOIN episodes e ON e.content_id = el.episode_id WHERE e.series_id = ANY($1)),
			(SELECT count(*) FROM episodes WHERE series_id = ANY($1) AND tvdb_id <> '' AND tmdb_id <> ''),
			(SELECT count(*) FROM media_items WHERE content_id = ANY($1) AND type = 'series' AND latest_episode_added_at IS NOT NULL)`,
		itemIDs).Scan(&members, &matched, &seriesWithLatest); err != nil {
		t.Fatal(err)
	}
	if members != episodes || matched != episodes || seriesWithLatest != seriesCount {
		t.Fatalf("memberships %d, matched episodes %d, series with a latest episode %d; want %d, %d, %d",
			members, matched, seriesWithLatest, episodes, episodes, seriesCount)
	}

	// A catalog imported before imports added memberships has none. Importing
	// it again restores them, though every file is already in place, and sets
	// up no library a second time.
	if _, err := pool.Exec(ctx, `DELETE FROM episode_libraries el USING episodes e WHERE e.content_id = el.episode_id AND e.series_id = ANY($1)`, itemIDs); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Import(ctx, data, ImportOptions{ConflictMode: ConflictModeSkipExisting}); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM episode_libraries el JOIN episodes e ON e.content_id = el.episode_id WHERE e.series_id = ANY($1)`, itemIDs).Scan(&members); err != nil {
		t.Fatal(err)
	}
	if members != episodes || len(setUp) != 2 {
		t.Fatalf("after importing again: memberships %d, libraries set up %d; want %d, 2", members, len(setUp), episodes)
	}
}

// importBehindRival imports data while another writer holds an uncommitted TMDB
// ID for person, and commits that once the import is waiting on it.
func importBehindRival(t *testing.T, pool *pgxpool.Pool, data []byte, person int64, tmdbID string) {
	t.Helper()
	ctx := t.Context()
	rival, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rival.Rollback(context.Background()) }()
	var rivalPID int
	if err := rival.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&rivalPID); err != nil {
		t.Fatal(err)
	}
	if _, err := rival.Exec(ctx, `UPDATE people SET tmdb_id = $2 WHERE id = $1`, person, tmdbID); err != nil {
		t.Fatal(err)
	}
	imported := make(chan error, 1)
	go func() {
		_, err := NewService(pool, catalog.NewPersonRepository(pool), nil).
			Import(ctx, data, ImportOptions{ConflictMode: ConflictModeOverwrite})
		imported <- err
	}()
	deadline := time.After(30 * time.Second)
	for blocked := false; !blocked; {
		select {
		case err := <-imported:
			t.Fatalf("import finished before the rival committed: %v", err)
		case <-deadline:
			t.Fatal("import never waited on the rival's person")
		case <-time.After(50 * time.Millisecond):
		}
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, rivalPID).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
	}
	if err := rival.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-imported; err != nil {
		t.Fatalf("Import: %v", err)
	}
}

// An import keeps same-named people with different IDs apart, resolves a
// name-only credit to the name-only namesake, and leaves an ID with its holder
// instead of copying it onto a second person or failing. A person given a
// conflicting ID while the import runs gets nothing from the credit.
func TestImportKeepsNamesakesAndHeldIDsApartDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	root := t.TempDir()
	for _, dir := range []string{"movies", "tv"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run := time.Now().UnixNano()
	id := func(value string) string { return fmt.Sprintf("%s %d", value, run) }
	bundle := importTestBundle(root, run, 0, 0)
	movieID := bundle.Items[0].ContentID
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id IN (SELECT media_folder_id FROM media_folder_paths WHERE path LIKE $1)`, root+"/%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id = $1`, movieID)
		_, _ = pool.Exec(bg, `DELETE FROM people WHERE name LIKE '%' || $1`, strconv.FormatInt(run, 10))
	})

	people := catalog.NewPersonRepository(pool)
	stored := func(p models.Person) int64 {
		t.Helper()
		personID, err := people.FindOrCreate(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		return personID
	}
	// One name held twice, the older row with an ID and the newer without.
	identified := stored(models.Person{Name: id("Chris"), TmdbID: id("tmdb-old")})
	nameOnly := stored(models.Person{Name: id("Chris")})
	// One actor split over a TMDB row and an IMDb row.
	byTMDB := stored(models.Person{Name: id("Split"), TmdbID: id("tmdb-split")})
	byIMDb := stored(models.Person{Name: id("Split"), ImdbID: id("nm-split")})
	// A person whose IMDb ID the bundle gives to another TMDB person.
	holder := stored(models.Person{Name: id("Held"), TmdbID: id("tmdb-holder"), ImdbID: id("nm-held")})
	// A person another writer gives a TMDB ID while the import runs.
	raced := stored(models.Person{Name: id("Raced"), ImdbID: id("nm-raced")})

	credits := []PersonRecord{
		{Character: "raced", Name: id("Raced"), TmdbID: id("tmdb-loser"), ImdbID: id("nm-raced"), PhotoPath: "loser.jpg"},
		{Character: "first", Name: id("Chris"), TmdbID: id("tmdb-first")},
		{Character: "second", Name: id("Chris"), TmdbID: id("tmdb-second")},
		{Character: "unnamed", Name: id("Chris")},
		{Character: "split", Name: id("Split"), TmdbID: id("tmdb-split"), ImdbID: id("nm-split")},
		{Character: "held", Name: id("Held"), TmdbID: id("tmdb-newcomer"), ImdbID: id("nm-held")},
	}
	for i := range credits {
		credits[i].ContentID, credits[i].PersonID, credits[i].Kind = movieID, int64(i+1), int(models.PersonKindActor)
	}
	bundle.People = credits
	data, err := encodeBundle(bundle)
	if err != nil {
		t.Fatal(err)
	}
	importBehindRival(t, pool, data, raced, id("tmdb-rival"))

	got := creditedPeople(t, pool, movieID)
	if loser := got["raced"]; loser.id == raced || loser.tmdbID != id("tmdb-loser") || loser.imdb != "" {
		t.Errorf("credit that lost the race for a TMDB ID = %+v, want a new person apart from %d", loser, raced)
	}
	if kept, err := people.Get(ctx, raced); err != nil || kept.TmdbID != id("tmdb-rival") || kept.PhotoPath != "" {
		t.Errorf("raced person = %+v, %v, want the rival's TMDB ID and nothing from the losing credit", kept, err)
	}
	first, second := got["first"], got["second"]
	if first.id == second.id || first.id == identified || second.id == identified ||
		first.tmdbID != id("tmdb-first") || second.tmdbID != id("tmdb-second") {
		t.Errorf("namesakes with their own TMDB IDs = %+v and %+v, want two new people apart from %d", first, second, identified)
	}
	if got["unnamed"].id != nameOnly {
		t.Errorf("name-only credit = person %d, want the name-only person %d", got["unnamed"].id, nameOnly)
	}
	if want := (creditedPerson{id: byTMDB, tmdbID: id("tmdb-split")}); got["split"] != want {
		t.Errorf("split credit = %+v, want %+v with the IMDb ID left on person %d", got["split"], want, byIMDb)
	}
	if newcomer := got["held"]; newcomer.id == holder || newcomer.tmdbID != id("tmdb-newcomer") || newcomer.imdb != "" {
		t.Errorf("credit naming a held IMDb ID = %+v, want a new person without it, apart from %d", newcomer, holder)
	}

	// Another writer takes the TMDB ID of a person the import is about to create.
	bundle.People = []PersonRecord{{ContentID: movieID, PersonID: 1, Kind: int(models.PersonKindActor), Character: "late", Name: id("Late"), TmdbID: id("tmdb-late")}}
	if data, err = encodeBundle(bundle); err != nil {
		t.Fatal(err)
	}
	importBehindRival(t, pool, data, holder, id("tmdb-late"))
	if late := creditedPeople(t, pool, movieID)["late"]; late.id != holder {
		t.Errorf("credit whose TMDB ID was taken = person %d, want its holder %d", late.id, holder)
	}
}

// creditedPerson is the person a title's credit landed on.
type creditedPerson struct {
	id           int64
	tmdbID, imdb string
}

// creditedPeople reads the person behind each of a title's credits, keyed by
// the credit's character.
func creditedPeople(t *testing.T, pool *pgxpool.Pool, contentID string) map[string]creditedPerson {
	t.Helper()
	rows, err := pool.Query(t.Context(), `
		SELECT ip.character, p.id, p.tmdb_id, p.imdb_id
		FROM item_people ip JOIN people p ON p.id = ip.person_id
		WHERE ip.content_id = $1`, contentID)
	if err != nil {
		t.Fatal(err)
	}
	type creditRow struct {
		Character      string
		ID             int64
		TmdbID, ImdbID string
	}
	credited, err := pgx.CollectRows(rows, pgx.RowToStructByPos[creditRow])
	if err != nil {
		t.Fatal(err)
	}
	people := make(map[string]creditedPerson, len(credited))
	for _, c := range credited {
		people[c.Character] = creditedPerson{id: c.ID, tmdbID: c.TmdbID, imdb: c.ImdbID}
	}
	return people
}

// importTestBundle is a catalog export of one movie and a few one-season
// series, each in a library of its own, with a file for every title.
func importTestBundle(root string, run int64, seriesCount, episodesPerSeries int) Bundle {
	const moviesFolder, seriesFolder = 1, 2
	added := time.Date(2025, time.March, 1, 12, 0, 0, 0, time.UTC)
	firstAir := added.AddDate(-1, 0, 0)
	item := func(id, itemType, title string) ItemRecord {
		return ItemRecord{
			ContentID: id, Type: itemType, Title: title, SortTitle: title, OriginalTitle: title, Year: firstAir.Year(),
			Genres: []string{}, Studios: []string{}, Networks: []string{}, Countries: []string{}, Keywords: []string{},
			LockedFields: []int{}, Status: "matched", CreatedAt: added, UpdatedAt: added,
		}
	}
	file := func(path string, folder int) FileRecord {
		return FileRecord{
			MediaFolderID: folder, FilePath: path, FileSize: 1 << 30, Container: "mkv", Resolution: "1080p", Duration: 2700,
			VideoTracks: []VideoTrackRecord{}, AudioTracks: []AudioTrackRecord{},
			SubtitleTracks: []SubtitleTrackRecord{}, ExternalSubtitles: []ExternalSubtitleRecord{},
			ProbeSource: "local", CreatedAt: added, UpdatedAt: added,
		}
	}

	var b Bundle
	b.Manifest.FormatVersion = CurrentBundleVersion
	b.Manifest.ExportedAt = added
	b.Libraries = []LibraryRecord{
		{ExportedID: moviesFolder, Paths: []string{root + "/movies"}, Type: "movies", Name: "Imported Movies", Enabled: true},
		{ExportedID: seriesFolder, Paths: []string{root + "/tv"}, Type: "series", Name: "Imported TV", Enabled: true},
	}
	movieID := fmt.Sprintf("import-test-%d-movie", run)
	b.Items = append(b.Items, item(movieID, "movie", "Imported Movie"))
	movieFile := file(root+"/movies/Imported Movie/Imported Movie.mkv", moviesFolder)
	movieFile.ContentID = movieID
	b.Files = append(b.Files, movieFile)
	b.LibraryLinks = append(b.LibraryLinks, LibraryLinkRecord{ContentID: movieID, MediaFolderID: moviesFolder, FirstSeenAt: added})

	for s := range seriesCount {
		seriesID := fmt.Sprintf("import-test-%d-series-%d", run, s)
		title := fmt.Sprintf("Imported Show %d", s)
		b.Items = append(b.Items, item(seriesID, "series", title))
		b.LibraryLinks = append(b.LibraryLinks, LibraryLinkRecord{ContentID: seriesID, MediaFolderID: seriesFolder, FirstSeenAt: added})
		seasonID := seriesID + "-s1"
		b.Seasons = append(b.Seasons, SeasonRecord{
			ContentID: seasonID, SeriesID: seriesID, SeasonNumber: 1, Title: "Season 1", AirDate: &firstAir, CreatedAt: added, UpdatedAt: added,
		})
		for e := 1; e <= episodesPerSeries; e++ {
			episodeID := fmt.Sprintf("%s-e%d", seasonID, e)
			airDate := firstAir.AddDate(0, 0, 7*(e-1))
			// Provider IDs are unique across episodes, so each run uses its own.
			providerID := fmt.Sprintf("%d%02d%02d", run, s, e)
			b.Episodes = append(b.Episodes, EpisodeRecord{
				ContentID: episodeID, SeriesID: seriesID, SeasonID: seasonID, SeasonNumber: 1, EpisodeNumber: e,
				Title: fmt.Sprintf("Episode %d", e), AirDate: &airDate, Runtime: 45, CreatedAt: added, UpdatedAt: added,
				TmdbID: providerID, TvdbID: providerID,
			})
			episodeFile := file(fmt.Sprintf("%s/tv/%s/Season 01/%s - S01E%02d.mkv", root, title, title, e), seriesFolder)
			episodeFile.ContentID, episodeFile.EpisodeID = seriesID, episodeID
			episodeFile.SeasonNumber, episodeFile.EpisodeNumber = 1, e
			b.Files = append(b.Files, episodeFile)
		}
	}
	return b
}
