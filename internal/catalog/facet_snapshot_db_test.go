package catalog

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

// TestFacetSnapshotMatchesLiveFacetsDB pins that a facet snapshot answers
// every filter list it serves exactly as the live query does, across library
// scopes, item types, file access and quality ceilings, including the first
// 1,000 studios of a scope holding more.
func TestFacetSnapshotMatchesLiveFacetsDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	movies, movies2, tv := seedFacetSnapshotLibraries(t, pool)

	snapshots := NewFacetSnapshots(pool, nil)
	if built, err := snapshots.buildAllIfStale(ctx); err != nil || !built {
		t.Fatalf("building snapshots: built %v, err %v", built, err)
	}
	cappedStudios := false
	for _, libraryID := range []int{0, movies, tv} {
		for _, libraryIDs := range [][]int{nil, {movies}, {movies, movies2}, {movies2, tv}} {
			for _, itemType := range []string{"", "movie", "movie,series"} {
				for _, fa := range []struct {
					scope   bool
					quality string
				}{{false, ""}, {true, ""}, {true, "1080p"}, {true, "4K"}} {
					filters := BrowseFilters{
						Type: itemType, LibraryID: libraryID, LibraryIDs: libraryIDs,
						ScopeFacetFilesToAccess: fa.scope, MaxPlaybackQuality: fa.quality,
					}
					if compareFacetSnapshotWithLive(t, pool, snapshots, filters) {
						cappedStudios = true
					}
				}
			}
		}
	}
	if !cappedStudios {
		t.Error("no scope reached the studio cap")
	}

	// A repository with the snapshots answers from them.
	served, err := NewBrowseRepository(nil).WithFacetSnapshots(snapshots).ListStudios(ctx, BrowseFilters{LibraryID: movies2})
	if err != nil || len(served) != 602 {
		t.Fatalf("repository with snapshots: %d studios, err %v; want 602", len(served), err)
	}

	// A scan of Movies 2 also rebuilds Movies, whose snapshot holds the
	// files of the title they share.
	sharing, err := facetSnapshotSharingLibraryIDs(ctx, pool, []int{movies2})
	if err != nil || !slices.Equal(sharing, []int{movies}) {
		t.Fatalf("libraries sharing a title with Movies 2: %v, err %v; want [%d]", sharing, err, movies)
	}
	// Movies holds a file stored in Movies 2, so a scan of Movies 2 that
	// removes it rebuilds Movies even once no title links them.
	if holding := snapshots.holdingFilesOf([]int{movies2}); !slices.Equal(holding, []int{movies}) {
		t.Fatalf("libraries holding files stored in Movies 2: %v; want [%d]", holding, movies)
	}

	// When Redis does not take that rebuild, the retry keeps Movies: once
	// the scan removed the file, the snapshot the rebuild replaced was the
	// only record of it.
	server := miniredis.RunT(t)
	shared := NewFacetSnapshots(pool, redis.NewClient(&redis.Options{Addr: server.Addr()}))
	if built, err := shared.buildAllIfStale(ctx); err != nil || !built {
		t.Fatalf("building shared snapshots: built %v, err %v", built, err)
	}
	// The scan removed the file and the title that linked the two, so only
	// the snapshot the rebuild replaces, and on retry only unshared, name
	// Movies.
	batchEquivExec(t, pool, `DELETE FROM media_item_libraries WHERE media_folder_id = $1
		AND content_id IN (SELECT content_id FROM media_item_libraries WHERE media_folder_id = $2)`, movies, movies2)
	batchEquivExec(t, pool, `DELETE FROM media_files WHERE media_folder_id = $2
		AND content_id IN (SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, movies, movies2)
	if err := server.Set(facetSnapshotManifestKey, "not a manifest"); err != nil {
		t.Fatal(err)
	}
	shared.LibraryChanged(movies2)
	if _, _, err := shared.buildPending(ctx); err == nil {
		t.Fatal("rebuild shared through an unreadable manifest")
	}
	shared.pendingMu.Lock()
	_, kept := shared.unshared[movies]
	_, pending := shared.pending[movies2]
	shared.pendingMu.Unlock()
	if !kept || !pending {
		t.Fatalf("after a failed share: Movies kept %t, Movies 2 pending %t", kept, pending)
	}
	server.Del(facetSnapshotManifestKey)
	if built, _, err := shared.buildPending(ctx); err != nil || !built {
		t.Fatalf("retrying the share: built %v, err %v", built, err)
	}
	manifest, err := shared.readManifest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := manifest.Libraries[movies]; !ok {
		t.Fatalf("retry did not share Movies: %v", manifest.Libraries)
	}
}

// seedFacetSnapshotLibraries seeds two movie libraries and a TV library whose
// titles and files exercise every facet, and returns their IDs.
func seedFacetSnapshotLibraries(t *testing.T, pool *pgxpool.Pool) (movies, movies2, tv int) {
	t.Helper()
	ctx := t.Context()
	p := fmt.Sprintf("facetsnap-%d", time.Now().UnixNano())
	exec := func(sql string, args ...any) { t.Helper(); batchEquivExec(t, pool, sql, args...) }

	for _, row := range []struct {
		kind, name string
		id         *int
	}{{"movies", p + "-movies", &movies}, {"movies", p + "-movies2", &movies2}, {"series", p + "-tv", &tv}} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ($1, $2, true) RETURNING id`, row.kind, row.name).Scan(row.id); err != nil {
			t.Fatal(err)
		}
	}
	folders := []int{movies, movies2, tv}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE content_id LIKE $1`, p+"-%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, p+"-%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = ANY($1)`, folders)
	})

	id := func(name string) string { return p + "-" + name }
	// Movies holds 1,100 studios of its own and Movies 2 another 600, mixed
	// case and punctuation so that byte order and the database's collation
	// disagree; a padded and a blank studio test trimming.
	var studiosA, studiosB []string
	for i := range 1100 {
		studiosA = append(studiosA, fmt.Sprintf("%s Studio-%04d", []string{"a", "B", "c"}[i%3], i))
	}
	for i := range 600 {
		studiosB = append(studiosB, fmt.Sprintf("%s Studio %04d", []string{"A", "b", "C"}[i%3], i))
	}
	studiosA = append(studiosA, "  Padded Studio ", " ")
	exec(`INSERT INTO media_items (content_id, type, title, year, genres, studios, countries, original_language, content_rating) VALUES
		($1, 'movie', 'One', 1999, '{" Drama ",Crime}', $5, '{US," "}', ' en ', 'R'),
		($2, 'movie', 'Two', 2005, '{Comedy}', '{Zeta,Alpha}', '{FR}', 'fr', ''),
		($3, 'movie', 'Three', 0, '{}', $6, '{}', '', 'PG-13'),
		($4, 'series', 'Show', 2010, '{Drama,"Sci-Fi"}', '{}', '{GB}', 'en', 'TV-MA')`,
		id("m1"), id("m2"), id("m3"), id("s1"), studiosA, studiosB)
	exec(`UPDATE media_items SET networks = '{HBO," BBC "}' WHERE content_id = $1`, id("s1"))
	// An item in no library adds nothing.
	exec(`INSERT INTO media_items (content_id, type, title, year, genres, studios) VALUES ($1, 'movie', 'Orphan', 1970, '{Orphaned}', '{Orphan Studio}')`, id("orphan"))
	exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES
		($1, $5), ($2, $5), ($2, $6), ($3, $6), ($4, $7)`, id("m1"), id("m2"), id("m3"), id("s1"), movies, movies2, tv)

	file := func(contentID string, folder int, name, resolution, audio, subtitles, external string, missing bool) {
		t.Helper()
		var missingSince *time.Time
		if missing {
			now := time.Now()
			missingSince = &now
		}
		exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, resolution, audio_tracks, subtitle_tracks, external_subtitles, missing_since)
			VALUES ($1, $2, $3, NULLIF($4, '<null>'), $5::jsonb, $6::jsonb, NULLIF($7, 'null')::jsonb, $8)`,
			contentID, folder, "/"+p+"/"+name, resolution, audio, subtitles, external, missingSince)
	}
	tracks := func(languages ...string) string {
		var parts []string
		for _, language := range languages {
			parts = append(parts, fmt.Sprintf(`{"language":%q}`, language))
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	file(id("m1"), movies, "m1-1080.mkv", "1080p", tracks("eng", "fre"), tracks("spa"), tracks("GER"), false)
	// Stored in Movies 2: a viewer without access to it cannot play it.
	file(id("m1"), movies2, "m1-2160.mkv", "2160p", tracks("jpn"), tracks("zh-Hant"), `[]`, false)
	file(id("m1"), movies, "m1-missing.mkv", "720p", tracks("kor"), tracks("kor"), tracks("kor"), true)
	file(id("m2"), movies2, "m2-720.mkv", " 720p ", tracks("ita"), `[]`, tracks("pt-BR", ""), false)
	file(id("m3"), movies2, "m3-4k.mkv", "4K", tracks("deu"), tracks("eng"), `null`, false)
	file(id("m3"), movies2, "m3-blank.mkv", " ", `[]`, `[]`, `[]`, false)
	file(id("s1"), tv, "s1-480.mkv", "480p", tracks("eng"), tracks("eng", "fre"), `[]`, false)
	file(id("s1"), tv, "s1-sd.mkv", "SD", tracks("hin"), `[]`, tracks("ara"), false)
	file(id("s1"), tv, "s1-none.mkv", "<null>", tracks("tha"), `[]`, `[]`, false)
	// A file without tracks still has a resolution.
	file(id("s1"), tv, "s1-bare.mkv", "1080i", `[]`, `[]`, `[]`, false)
	file(id("orphan"), movies, "orphan.mkv", "4320p", tracks("swe"), tracks("swe"), `[]`, false)

	return movies, movies2, tv
}

// compareFacetSnapshotWithLive fails the test where a snapshot list for
// filters differs from the live one, and reports whether the live studio list
// reached the cap.
func compareFacetSnapshotWithLive(t *testing.T, pool *pgxpool.Pool, snapshots *FacetSnapshots, filters BrowseFilters) (cappedStudios bool) {
	t.Helper()
	ctx := t.Context()
	live := NewBrowseRepository(pool)
	name := fmt.Sprintf("library %d, libraries %v, type %q, file access %v %q",
		filters.LibraryID, filters.LibraryIDs, filters.Type, filters.ScopeFacetFilesToAccess, filters.MaxPlaybackQuality)
	columns := map[string]func(context.Context, BrowseFilters) ([]string, error){
		columnGenres:           live.ListGenres,
		columnStudios:          live.ListStudios,
		columnNetworks:         live.ListNetworks,
		columnCountries:        live.ListCountries,
		columnOriginalLanguage: live.ListOriginalLanguages,
		columnContentRating:    live.ListContentRatings,
	}
	for column, list := range columns {
		want, err := list(ctx, filters)
		if err != nil {
			t.Fatalf("%s: live %s: %v", name, column, err)
		}
		got, ok := snapshots.columnValues(column, filters, mediaItemsBaseRelation, "")
		if !ok {
			t.Fatalf("%s: snapshot did not serve %s", name, column)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %s\nsnapshot %q\nlive     %q", name, column, got, want)
		}
		if column == columnStudios && len(want) == catalogFacetMaxValues {
			cappedStudios = true
		}
	}
	files := map[string]func(context.Context, BrowseFilters) ([]string, error){
		facetSnapshotResolution: live.ListResolutions,
		facetSnapshotAudio:      live.ListAudioLanguages,
		facetSnapshotSubtitle:   live.ListSubtitleLanguages,
	}
	for facet, list := range files {
		want, err := list(ctx, filters)
		if err != nil {
			t.Fatalf("%s: live %s: %v", name, facet, err)
		}
		got, ok := snapshots.fileValues(facet, filters, mediaItemsBaseRelation, "")
		if !ok {
			t.Fatalf("%s: snapshot did not serve %s", name, facet)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %s\nsnapshot %q\nlive     %q", name, facet, got, want)
		}
	}
	want, err := live.ListYears(ctx, filters)
	if err != nil {
		t.Fatalf("%s: live years: %v", name, err)
	}
	got, ok := snapshots.years(filters)
	if !ok {
		t.Fatalf("%s: snapshot did not serve years", name)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: years\nsnapshot %v\nlive     %v", name, got, want)
	}
	return cappedStudios
}
