package catalogseed

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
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

// Another transaction can give an episode one of the bundle's provider IDs
// and commit only once the import is waiting on it. The import leaves that ID
// out instead of failing.
func TestImportSkipsProviderIDTakenConcurrentlyDB(t *testing.T) {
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
	bundle := importTestBundle(root, run, 1, 2)
	taken, contested := bundle.Episodes[0].TmdbID, bundle.Episodes[0].ContentID
	other := fmt.Sprintf("import-test-%d-other", run)
	itemIDs := []string{other}
	for _, item := range bundle.Items {
		itemIDs = append(itemIDs, item.ContentID)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id IN (SELECT media_folder_id FROM media_folder_paths WHERE path LIKE $1)`, root+"/%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id = ANY($1)`, itemIDs)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Other Show')`, other); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, 1, 'Other')`, other+"-e1", other); err != nil {
		t.Fatal(err)
	}

	rival, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rival.Rollback(ctx) //nolint:errcheck // a no-op once the rival commits
	if _, err := rival.Exec(ctx, `UPDATE episodes SET tmdb_id = $1 WHERE content_id = $2`, taken, other+"-e1"); err != nil {
		t.Fatal(err)
	}
	data, err := encodeBundle(bundle)
	if err != nil {
		t.Fatal(err)
	}
	imported := make(chan error, 1)
	go func() {
		_, err := NewService(pool, catalog.NewPersonRepository(pool), nil).
			Import(ctx, data, ImportOptions{ConflictMode: ConflictModeSkipExisting})
		imported <- err
	}()
	// Commit only once the import is waiting on the rival's uncommitted ID.
	deadline := time.After(30 * time.Second)
	for waiting := false; !waiting; {
		select {
		case err := <-imported:
			t.Fatalf("import finished before the rival committed: %v", err)
		case <-deadline:
			t.Fatal("import never waited on the rival's provider ID")
		case <-time.After(50 * time.Millisecond):
		}
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%UPDATE episodes e SET tmdb_id%')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := rival.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-imported; err != nil {
		t.Fatalf("import failed on a provider ID taken while it ran: %v", err)
	}
	var tmdbID, tvdbID string
	if err := pool.QueryRow(ctx, `SELECT tmdb_id, tvdb_id FROM episodes WHERE content_id = $1`, contested).Scan(&tmdbID, &tvdbID); err != nil {
		t.Fatal(err)
	}
	if tmdbID == taken || tvdbID == "" {
		t.Fatalf("contested episode has tmdb_id %q and tvdb_id %q; want the taken ID left out and the TVDB ID kept", tmdbID, tvdbID)
	}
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
