package scanner

import (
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
		if _, err := pool.Exec(t.Context(), `INSERT INTO media_files (media_folder_id, file_path, file_size, observed_root_path, base_type, identity_json)
			VALUES ($1, $2, 1, $3, $4, $5)`, folders[tc.kind], path, library, group.BaseType, group.EvidenceJSON); err != nil {
			t.Fatal(err)
		}
		files, err := repo.ListSeriesFilesByObservedRootPath(t.Context(), folders[tc.kind], library)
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
