package scanner

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/naming"
)

// The scanner types every video that is no episode as a film. In a mixed library
// only the name tells a film in a show's folder from the show's stray videos.
func TestOwnFilmsAndStrayVideosDB(t *testing.T) {
	pool := newScannerTestPool(t)
	repo := NewFileRepository(pool)
	const library = "/own-films"
	folders := map[string]int{
		"mixed":  seedDeadRootTestFolder(t, pool, "mixed", "Own films, mixed"),
		"movies": seedDeadRootTestFolder(t, pool, "movies", "Own films, movies"),
	}
	const film, stray = false, true
	for _, tc := range []struct {
		kind, path string
		override   naming.IdentityOverride
		want       bool
	}{
		{kind: "mixed", path: "Show (2005)/Heat (1995).mkv", want: film},
		{kind: "mixed", path: "Show (2005)/Show.The.Movie.2007.1080p.BluRay.x264-GRP.mkv", want: film},
		{kind: "mixed", path: "Show (2005)/Heat {tmdb-949}.mkv", want: film},
		{kind: "mixed", path: "Show (2005)/Show (2005).mkv", want: film},
		{kind: "mixed", path: "Show (2005)/Show (2005) {tmdb-55} - 1080p.mkv", want: film},
		{kind: "mixed", path: "Show/Heat (1995).mkv", want: film},
		{kind: "mixed", path: "Show (2005) {tvdb-77}/Heat (1995)/Heat (1995).mkv", want: film},
		{kind: "mixed", path: "Show (2005)/sample.mkv", override: naming.IdentityOverride{ForcedTitle: "Heat"}, want: film},

		{kind: "mixed", path: "Show (2005)/Show (2005) - S03E03 - Title [2160p].mp4", want: stray},
		{kind: "mixed", path: "Show (2005)/Show (2005).skip.mkv", want: stray},
		{kind: "mixed", path: "Show (2005) {tvdb-77}/Show (2005) [tvdbid=77].skip.mkv", want: stray},
		{kind: "mixed", path: "Show/Show (2005) - Pilot.mkv", want: stray},
		{kind: "mixed", path: "Show (2005)/Show - 2019-01-05.mkv", want: stray},
		{kind: "mixed", path: "Show (2005)/Sample/sample.mkv", want: stray},
		{kind: "mixed", path: "Show (2005)/01 - Chapter.mkv", want: stray},

		{kind: "mixed", path: "Show (2005)/Season 01/Show - S01E01.mkv", want: film}, // an episode, so no stray video
		{kind: "movies", path: "Heat (1995)/sample.mkv", want: film},
	} {
		path := library + "/" + tc.path
		assignment := newScanRootInference(tc.kind, library).add([]string{path})[path]
		group := naming.InferGroupIdentity(path, tc.kind, assignment)
		naming.ApplyIdentityOverride(&group, tc.override)
		var id int
		if err := pool.QueryRow(t.Context(), `INSERT INTO media_files (media_folder_id, file_path, file_size, base_type, identity_json)
			VALUES ($1, $2, 1, $3, $4) RETURNING id`, folders[tc.kind], path, group.BaseType, group.EvidenceJSON).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if got, err := repo.IsStrayVideo(t.Context(), id); err != nil || got != tc.want {
			t.Errorf("%s: %s: stray = %v (%v), want %v", tc.kind, tc.path, got, err, tc.want)
		}
	}
}
