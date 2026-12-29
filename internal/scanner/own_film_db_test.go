package scanner

import (
	"context"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/naming"
)

// The scanner types every video that is no episode as a film. In a mixed library
// only the name tells a film in a show's folder from the show's stray videos.
func TestOwnFilmsAndStrayVideosDB(t *testing.T) {
	pool := newScannerTestPool(t)
	repo := NewFileRepository(pool)
	const root = "/own-films/"
	folders := map[string]int{
		"mixed":  seedDeadRootTestFolder(t, pool, "mixed", "Own films, mixed"),
		"movies": seedDeadRootTestFolder(t, pool, "movies", "Own films, movies"),
	}
	const film, shows = false, true
	for _, tc := range []struct {
		kind, path string
		override   naming.IdentityOverride
		want       bool
	}{
		{kind: "mixed", path: "Show (2005)/Heat (1995).mkv", want: film},
		{kind: "mixed", path: "Show (2005)/Show.The.Movie.2007.1080p.BluRay.x264-GRP.mkv", want: film},
		{kind: "mixed", path: "Show (2005)/Heat {tmdb-949}.mkv", want: film},
		{kind: "mixed", path: "Show (2005) {tvdb-77}/Heat (tmdb-77).mkv", want: film},
		{kind: "mixed", path: "Show (2005)/Show (2005).mkv", want: film},
		{kind: "mixed", path: "Show (2005)/Show (2005) {tmdb-55} - 1080p.mkv", want: film},
		{kind: "mixed", path: "Show (2005)/Heat [tt0113277].mkv", want: film},
		{kind: "mixed", path: "Show/Heat (1995).mkv", want: film},
		{kind: "mixed", path: "Show (2005) {tvdb-77}/Heat (1995)/Heat (1995).mkv", want: film},
		{kind: "mixed", path: "Show (2005)/sample.mkv", override: naming.IdentityOverride{ForcedTitle: "Heat"}, want: film},

		{kind: "mixed", path: "Show (2005)/Season 01/Show - S01E01.mkv", want: shows},
		{kind: "mixed", path: "Show (2005)/Show (2005) - S03E03 - Title [2160p].mp4", want: shows},
		{kind: "mixed", path: "Show (2005)/Show (2005).skip.mkv", want: shows},
		{kind: "mixed", path: "Show (2005) {tvdb-77}/Show (2005) [tvdbid=77].skip.mkv", want: shows},
		{kind: "mixed", path: "Show: Miami (2005)/Show - Miami (2005).skip.mkv", want: shows},
		{kind: "mixed", path: "Law & Show (2005)/The Law and Show (2005) - Pilot.mkv", want: shows},
		{kind: "mixed", path: "Show/Show (2005) - Pilot.mkv", want: shows},
		{kind: "mixed", path: "The Show (2005-2010)/Show (2005) - Pilot.mkv", want: shows},
		{kind: "mixed", path: "Show (US) (2005)/Show (US) (2005) - Pilot.mkv", want: shows},

		// A folder with neither year nor ID gives its files no title.
		{kind: "mixed", path: "Downloads/Heat.mkv", want: film},
		{kind: "mixed", path: "It/The Italian Job.mkv", want: film},
		{kind: "mixed", path: "Show/The Last Show.mkv", want: film},
		{kind: "mixed", path: "The_Show/The_Show.skip.mkv", want: shows},
		{kind: "mixed", path: "Show/[Group] Show - 01.mkv", want: shows},
		{kind: "mixed", path: "[Show]/[Show] - Pilot.mkv", want: shows},
		{kind: "mixed", path: "One Show/One Show - Pilot.mkv", want: shows},
		{kind: "mixed", path: "Show (US)/Show - Pilot.mkv", want: shows},
		{kind: "mixed", path: "Law & Show's/Law and Shows - Pilot.mkv", want: shows},
		{kind: "mixed", path: "Folder/Show - 002 [2160p].mkv", want: shows},
		{kind: "mixed", path: "Folder/U-571.mkv", want: film},
		{kind: "mixed", path: "Folder/sample.mkv", want: shows},

		{kind: "mixed", path: "Show (2005) [tt0123456]/Show (2005) {imdb-tt0123456}.skip.mkv", want: shows},
		{kind: "mixed", path: "Show (2005)/Extra {tmdb-0}.mkv", want: shows},
		{kind: "mixed", path: "Show (2005)/Show - 2019-01-05.mkv", want: shows},
		{kind: "mixed", path: "Show (2005)/Show with Host (2005) - 2019-01-05 - Guest.mkv", want: shows},
		{kind: "mixed", path: "Show (2005)/Sample/sample.mkv", want: shows},
		{kind: "mixed", path: "Show (2005)/01 - Chapter.mkv", want: shows},

		{kind: "movies", path: "Show (2005)/Heat (1995).mkv", want: shows}, // only a mixed library holds both
	} {
		library := root + tc.kind
		path := library + "/" + tc.path
		assignment := newScanRootInference(tc.kind, library).add([]string{path})[path]
		group := naming.InferGroupIdentity(path, tc.kind, assignment)
		naming.ApplyIdentityOverride(&group, tc.override)
		if _, err := pool.Exec(t.Context(), `INSERT INTO media_files (media_folder_id, file_path, file_size, canonical_root_path, observed_root_path, base_type, content_group_key, identity_json)
			VALUES ($1, $2, 1, $3, $4, $5, $6, $7)`, folders[tc.kind], path, assignment.RootPath, group.ObservedRootPath, group.BaseType, group.ContentGroupKey, group.EvidenceJSON); err != nil {
			t.Fatal(err)
		}
		files, err := repo.ListSeriesFilesByObservedRootPath(t.Context(), folders[tc.kind], group.ObservedRootPath)
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.ContainsFunc(files, func(file *models.MediaFile) bool { return file.FilePath == path }); got != tc.want {
			t.Errorf("%s: %s belongs to the show: %v, want %v", tc.kind, tc.path, got, tc.want)
		}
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
}

// What a stray video or an extra in a show's folder belongs to when it is found
// after the show.
func TestShowOfStrayVideosAndExtrasDB(t *testing.T) {
	pool := newScannerTestPool(t)
	repo := NewFileRepository(pool)
	const library = "/late-strays"
	folder := seedDeadRootTestFolder(t, pool, "mixed", "Late strays")
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_items (content_id, type, title, status, genres) VALUES
		('stray-show', 'series', 'Show', 'matched', '{}'),
		('stray-pending', 'series', 'Pending', 'pending', '{}'), ('stray-film', 'movie', 'Film', 'matched', '{}')`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE 'stray-%'`)
	})
	add := func(name, contentID string) (id int) {
		t.Helper()
		path := library + "/" + name
		assignment := newScanRootInference("mixed", library).add([]string{path})[path]
		group := naming.InferGroupIdentity(path, "mixed", assignment)
		if err := pool.QueryRow(t.Context(), `INSERT INTO media_files (media_folder_id, file_path, file_size, canonical_root_path, observed_root_path, base_type, content_group_key, identity_json, content_id)
			VALUES ($1, $2, 1, $3, $4, $5, $6, $7, NULLIF($8, '')) RETURNING id`,
			folder, path, assignment.RootPath, group.ObservedRootPath, group.BaseType, group.ContentGroupKey, group.EvidenceJSON, contentID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	add("Show (2005)/Season 01/Show - S01E01.mkv", "stray-show")
	add("Show (2005)/Show (1996).mkv", "stray-film")
	add("Show (2005)/(500) Nights {tmdb-949}.mkv", "stray-film")
	add("Show (2005)/[Run] {tmdb-950}.mkv", "stray-film")
	add("Two (2005)/Season 01/Two - S01E01.mkv", "stray-show")
	add("Two (2005)/Season 02/Two - S02E01.mkv", "stray-pending")
	add("Pending (2005)/Season 01/Pending - S01E01.mkv", "stray-pending")
	add("Downloads/Show - S01E01.mkv", "stray-show")
	add("The Show/Season 01/Show - S01E01.mkv", "stray-show")
	add("Show - S01E01.mkv", "stray-show")

	for name, want := range map[string]string{
		"Show (2005)/003.mkv":         "stray-show",
		"Show (2005)/Heat (1995).mkv": "",
		"Two (2005)/003.mkv":          "", // which one?
		"Pending (2005)/003.mkv":      "",
		"The Show/Show.skip.mkv":      "stray-show",
		"Downloads/Heat.mkv":          "", // no title in the folder's name
		"Heat.mkv":                    "",
	} {
		if got, err := repo.ShowOfStrayVideo(t.Context(), add(name, "")); err != nil || got != want {
			t.Errorf("%s belongs to %q, %v, want %q", name, got, err, want)
		}
	}
	for stem, want := range map[string]string{
		"":                                "stray-show", // in a folder for extras
		"Show (2005)":                     "stray-show", // names another year than the film "Show (1996)"
		"Show (1996) - Making Of":         "",
		"Show - Making Of":                "", // the show's or the film's
		"(500) nights - Making Of":        "",
		"(500) nights (2009) - Making Of": "",
		"[Run] - Making Of":               "",
		"Behind the Scenes":               "stray-show",
	} {
		if got, err := findShowOfFolder(t.Context(), pool, folder, library+"/Show (2005)", stem, nil); err != nil || got != want {
			t.Errorf("the extra %q belongs to %q, %v, want %q", stem, got, err, want)
		}
	}
}
