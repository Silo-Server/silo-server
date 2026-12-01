package catalogseed

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

var syntheticTestNow = time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)

// The runtime tooling sizes test libraries from these counts, and an import
// silently drops records whose parent is missing, so the bundle has to hold
// exactly what it reports, with every reference resolvable.
func TestSyntheticBundleIsExactAndRepeatable(t *testing.T) {
	spec := SyntheticSpec{Movies: 2_000, Series: 200, Episodes: 4_000, Root: "/synthetic", Seed: 7, Now: syntheticTestNow}
	var first, second bytes.Buffer
	if _, err := WriteSyntheticBundle(&first, spec); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteSyntheticBundle(&second, spec); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first.Bytes(), second.Bytes()) {
		t.Fatal("the same spec wrote two different bundles")
	}
	bundle, err := decodeBundle(&first)
	if err != nil {
		t.Fatal(err)
	}
	if len(bundle.Items) != spec.Movies+spec.Series || len(bundle.Episodes) != spec.Episodes {
		t.Fatalf("bundle has %d items and %d episodes, want %d and %d", len(bundle.Items), len(bundle.Episodes), spec.Movies+spec.Series, spec.Episodes)
	}

	ids := map[string]bool{}
	for _, item := range bundle.Items {
		ids[item.ContentID] = true
	}
	for _, season := range bundle.Seasons {
		ids[season.ContentID] = ids[season.SeriesID]
	}
	for _, episode := range bundle.Episodes {
		if !ids[episode.SeriesID] || !ids[episode.SeasonID] || ids[episode.ContentID] {
			t.Fatalf("episode %s has an unknown parent or a duplicate id", episode.ContentID)
		}
		ids[episode.ContentID] = true
		if episode.AirDate.After(spec.Now) {
			t.Fatalf("episode %s airs after now", episode.ContentID)
		}
	}
	if len(ids) != len(bundle.Items)+len(bundle.Seasons)+len(bundle.Episodes) {
		t.Fatal("bundle repeats a content id")
	}
	roots := map[int]string{}
	for _, library := range bundle.Libraries {
		roots[library.ExportedID] = library.Paths[0] + "/"
	}
	// media_files.file_path is unique: a repeat fails a COPY import outright
	// and is dropped by an upsert.
	paths := map[string]bool{}
	for _, file := range bundle.Files {
		if !ids[file.ContentID] || (file.EpisodeID != "" && !ids[file.EpisodeID]) || !strings.HasPrefix(file.FilePath, roots[file.MediaFolderID]) {
			t.Fatalf("file %s has an unknown owner or sits outside its library", file.FilePath)
		}
		if paths[file.FilePath] {
			t.Fatalf("file path %s repeats", file.FilePath)
		}
		paths[file.FilePath] = true
	}
}

// An imported catalog gets no scan, so the import itself must add the episode
// library memberships that make its episodes visible, keep the provider IDs
// that stop an opened episode from counting as unmatched, and set up the
// libraries it creates. The target
// holds a title already, as most do, so this covers the upsert path rather
// than the COPY path for an empty catalog.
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
	spec := SyntheticSpec{Movies: 2, Series: 3, Episodes: 30, Root: root, Seed: uint64(time.Now().UnixNano()), Now: syntheticTestNow}
	var data bytes.Buffer
	if _, err := WriteSyntheticBundle(&data, spec); err != nil {
		t.Fatal(err)
	}
	bundle, err := decodeBundle(bytes.NewReader(data.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	placeholder := "synthetic-import-test-placeholder"
	itemIDs := []string{placeholder}
	for _, item := range bundle.Items {
		itemIDs = append(itemIDs, item.ContentID)
	}
	// Synthetic content IDs are fixed, so clear any a failed run left behind.
	cleanup := func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id IN (SELECT media_folder_id FROM media_folder_paths WHERE path LIKE $1)`, root+"/%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id = ANY($1)`, itemIDs)
	}
	cleanup()
	t.Cleanup(cleanup)
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'movie', 'Placeholder')`, placeholder); err != nil {
		t.Fatal(err)
	}

	var setUp []string
	service := NewService(pool, catalog.NewPersonRepository(pool), nil).
		WithLibraryCreated(func(_ context.Context, libraryID int, name, libraryType string) error {
			setUp = append(setUp, fmt.Sprintf("%s %s %t", name, libraryType, libraryID > 0))
			return nil
		})
	result, err := service.Import(ctx, data.Bytes(), ImportOptions{ConflictMode: ConflictModeSkipExisting})
	if err != nil {
		t.Fatal(err)
	}
	if result.EpisodesCreated != spec.Episodes {
		t.Fatalf("imported %d episodes, want %d", result.EpisodesCreated, spec.Episodes)
	}
	// The libraries it created get the Home rows a new library gets.
	if want := []string{"Synthetic Movies movies true", "Synthetic TV series true"}; !slices.Equal(setUp, want) {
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
	if members != spec.Episodes || matched != spec.Episodes || seriesWithLatest != spec.Series {
		t.Fatalf("memberships %d, matched episodes %d, series with a latest episode %d; want %d, %d, %d",
			members, matched, seriesWithLatest, spec.Episodes, spec.Episodes, spec.Series)
	}
}
