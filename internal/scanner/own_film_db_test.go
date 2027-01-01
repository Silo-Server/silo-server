package scanner

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/naming"
)

// The scanner types every video that is no episode as a film. In a mixed library
// a show's folder can hold real films as well as the show's stray videos, and
// what the scan recorded about a name, or an earlier match, tells them apart.
func TestOwnFilmsInShowFolderDB(t *testing.T) {
	pool := newScannerTestPool(t)
	repo := NewFileRepository(pool)
	const root = "/own-films/"
	folders := map[string]int{
		"mixed":  seedDeadRootTestFolder(t, pool, "mixed", "Own films, mixed"),
		"movies": seedDeadRootTestFolder(t, pool, "movies", "Own films, movies"),
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_items (content_id, type, title, status, genres) VALUES
		('own-film-matched', 'movie', 'Film', 'matched', '{}'), ('own-film-pending', 'movie', 'Film', 'pending', '{}'),
		('own-film-show-1', 'series', 'One', 'matched', '{}'), ('own-film-show-2', 'series', 'Two', 'matched', '{}')`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE 'own-film-%'`)
	})
	add := func(kind, name, contentID string) (path, observedRoot string) {
		t.Helper()
		library := root + kind
		path = library + "/" + name
		assignment := newScanRootInference(kind, library).add([]string{path})[path]
		group := naming.InferGroupIdentity(path, kind, assignment)
		if _, err := pool.Exec(t.Context(), `INSERT INTO media_files (media_folder_id, file_path, file_size, canonical_root_path, observed_root_path, base_type, content_group_key, identity_json, content_id)
			VALUES ($1, $2, 1, $3, $4, $5, $6, $7, NULLIF($8, ''))`, folders[kind], path, assignment.RootPath, group.ObservedRootPath, group.BaseType, group.ContentGroupKey, group.EvidenceJSON, contentID); err != nil {
			t.Fatal(err)
		}
		return path, group.ObservedRootPath
	}
	const film, shows = false, true
	for _, tc := range []struct {
		kind, path, linked string
		want               bool
	}{
		{kind: "mixed", path: "Show (2005)/Heat (2005) - 1080p.mkv", want: film},
		{kind: "mixed", path: "Show {tvdb-77}/Heat (1995) - 1080p.mkv", want: film},
		{kind: "mixed", path: "Show (1978)/Show (2005) - 1080p.mkv", want: film},
		{kind: "mixed", path: "Show (2005)/Show (2005).mkv", want: film},
		{kind: "mixed", path: "Show/Heat (1995).mkv", want: film},
		{kind: "mixed", path: "Downloads/Heat.1995.1080p.BluRay.x264.mkv", want: film},
		{kind: "mixed", path: "It/Italian Heat (1995) - 1080p.mkv", want: film},
		{kind: "mixed", path: "Show (2005)/Show (2005) {tmdb-949} - 1080p.mkv", want: film},
		{kind: "mixed", path: "Show (2005)/Heat {imdb-tt0113277}.mkv", want: film},
		{kind: "mixed", path: "Show (2005)/Show (2005) {tmdb-2005} - 1080p.mkv", want: film},
		{kind: "mixed", path: "Show (2005)/Show (2005) - Matched.mkv", linked: "own-film-matched", want: film},

		{kind: "mixed", path: "Show (2005)/Season 01/Show - S01E01.mkv", want: shows},
		{kind: "mixed", path: "Show (2005)/Show (2005) - S03E03 - Title [2160p].mkv", want: shows},
		{kind: "mixed", path: "Show (2005)/Show (2005) - Pending.mkv", linked: "own-film-pending", want: shows},
		{kind: "mixed", path: "Show/Show (2005) - Pilot.mkv", want: shows},
		{kind: "mixed", path: "Mr. Show/Mr.Show.2005.Pilot.1080p.mkv", want: shows},
		{kind: "mixed", path: "Show {tvdb-77}/The Show (2005) - Pilot.mkv", want: shows},
		{kind: "mixed", path: "Show (2005)/sample.mkv", want: shows},
		{kind: "mixed", path: "Show (2005) [tmdbid=77]/Show (2005) [tmdbid=77] - Pilot.mkv", want: shows},
		{kind: "mixed", path: "Show (2005)/Show (2005) {tvdb-77} - Pilot.mkv", want: shows},

		{kind: "movies", path: "Show (2005)/Heat (1995).mkv", want: shows}, // only a mixed library holds both
	} {
		path, observedRoot := add(tc.kind, tc.path, tc.linked)
		files, err := repo.ListSeriesFilesByObservedRootPath(t.Context(), folders[tc.kind], observedRoot)
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.ContainsFunc(files, func(file *models.MediaFile) bool { return file.FilePath == path }); got != tc.want {
			t.Errorf("%s: %s belongs to the show: %v, want %v", tc.kind, tc.path, got, tc.want)
		}
	}

	// A Complete Refresh keeps the link of a film that an episode beside it could
	// take. Alone in its folder, the film is matched again.
	undated, _ := add("mixed", "Undated/Undated (2005) - 1080p.mkv", "own-film-matched")
	for n, want := range []bool{false, true} {
		if got, err := repo.OnlyLinkMakesFilm(t.Context(), folders["mixed"], undated); err != nil || got != want {
			t.Errorf("only the link makes it a film: %v, %v, want %v", got, err, want)
		}
		add("mixed", fmt.Sprintf("Undated/Season 01/Undated - S01E0%d.mkv", n+1), "own-film-show-1")
	}

	// An admin can make a film of a file that reads as an episode. Its Complete
	// Refresh must not take it for an episode in the way.
	const forced = root + "mixed/Franchise/Specials/Film (2020).mkv"
	if _, err := pool.Exec(t.Context(), `WITH file AS (
		INSERT INTO media_files (media_folder_id, file_path, file_size, base_type, group_key_version, content_group_key) VALUES ($1, $2, 1, 'series', 1, 'forced'))
		INSERT INTO media_group_overrides (media_folder_id, group_key_version, content_group_key, forced_type) VALUES ($1, 1, 'forced', 'movie')`, folders["mixed"], forced); err != nil {
		t.Fatal(err)
	}
	if files, err := repo.ListSeriesFilesByPathPrefix(t.Context(), folders["mixed"], forced); err != nil || len(files) != 0 {
		t.Errorf("a file forced to be a film counts as an episode: %v, %v", files, err)
	}

	// The extras of a folder go to its show, unless it holds two,
	// also when one of them has a folder of its own in there.
	add("mixed", "Downloads/One - S01E01.mkv", "own-film-show-1")
	add("mixed", "Downloads/Heat (1995).mkv", "own-film-matched")
	showOfFolder := func(want string) {
		t.Helper()
		if got, err := findShowOfFolder(t.Context(), pool, folders["mixed"], root+"mixed/Downloads", nil); err != nil || got != want {
			t.Errorf("the show of the folder is %q, %v, want %q", got, err, want)
		}
	}
	showOfFolder("own-film-show-1")
	inner, _ := add("mixed", "Downloads/Two (2021)/Season 01/Two - S01E01.mkv", "own-film-show-2")
	showOfFolder("")
	if _, err := pool.Exec(t.Context(), `DELETE FROM media_files WHERE file_path = $1`, inner); err != nil {
		t.Fatal(err)
	}
	showOfFolder("own-film-show-1")
	add("mixed", "Downloads/Three (2021)/Season 01/Three - S01E01.mkv", "") // no scan has matched it yet
	showOfFolder("")
	if _, err := pool.Exec(t.Context(), `DELETE FROM media_files WHERE file_path LIKE '%/Three (2021)/%'`); err != nil {
		t.Fatal(err)
	}
	add("mixed", "Downloads/Two - S01E01.mkv", "own-film-show-2")
	showOfFolder("")
}
