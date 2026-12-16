package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
)

// adminMetadataFixture names the rows seedAdminMetadataItems writes.
type adminMetadataFixture struct {
	prefix                      string
	moviesA, moviesB, tv        int
	clean, locked, lockedTwin   string
	noPoster, seriesClean       string
	seasonLock, episodeLock     string
	seasonNoArt, episodeNoStill string
	disabledOnly, audiobook     string
	disabled                    int
}

func seedAdminMetadataItems(t *testing.T, pool *pgxpool.Pool) adminMetadataFixture {
	t.Helper()
	ctx := t.Context()
	p := fmt.Sprintf("mdm%d", time.Now().UnixNano())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed (%s): %v", sql, err)
		}
	}
	folder := func(kind string, enabled bool) int {
		t.Helper()
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type,name,enabled) VALUES ($1,$2,$3) RETURNING id`, kind, p, enabled).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	f := adminMetadataFixture{prefix: p}
	f.moviesA, f.moviesB, f.tv = folder("movies", true), folder("movies", true), folder("series", true)
	disabled, books := folder("movies", false), folder("audiobooks", true)
	f.disabled = disabled
	folders := []int{f.moviesA, f.moviesB, f.tv, disabled, books}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE episode_id LIKE $1`, p+"-%")
		_, _ = pool.Exec(ctx, `DELETE FROM episodes WHERE content_id LIKE $1`, p+"-%")
		_, _ = pool.Exec(ctx, `DELETE FROM seasons WHERE content_id LIKE $1`, p+"-%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, p+"-%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = ANY($1)`, folders)
	})

	id := func(name string) string { return p + "-" + name }
	f.clean, f.locked, f.lockedTwin, f.noPoster = id("clean"), id("locked"), id("locked-twin"), id("no-poster")
	f.seriesClean, f.seasonLock, f.episodeLock = id("series-clean"), id("season-lock"), id("episode-lock")
	f.seasonNoArt, f.episodeNoStill = id("season-no-art"), id("episode-no-still")
	f.disabledOnly, f.audiobook = id("disabled-only"), id("audiobook")

	// Every movie and series has a poster and a backdrop unless a row below
	// says otherwise. Titles share the prefix so a search for it finds them
	// all; the clean series sorts first through its sort title.
	exec(`INSERT INTO media_items (content_id,type,title,sort_title,original_title,year,status,poster_path,backdrop_path,locked_fields) VALUES
		($1,'movie',$2||' Alpha','','',2001,'matched','p.jpg','b.jpg','{}'),
		($3,'movie',$2||' Bravo','','',2002,'unmatched','p.jpg','b.jpg','{1,2}'),
		($4,'movie',$2||' Bravo','','',2002,'matched','p.jpg','b.jpg','{7}'),
		($5,'movie',$2||' Charlie','','Kilo Original '||$2,2003,'matched','','b.jpg','{}'),
		($6,'series',$2||' Delta','Aardvark '||$2,'',2004,'matched','p.jpg','b.jpg','{}'),
		($7,'series',$2||' Echo','','',2005,'matched','p.jpg','b.jpg','{}'),
		($8,'series',$2||' Foxtrot','','',2006,'matched','p.jpg','b.jpg','{}'),
		($9,'series',$2||' Golf','','',2007,'matched','p.jpg','b.jpg','{}'),
		($10,'series',$2||' Hotel','','',2008,'pending','p.jpg','b.jpg','{}'),
		($11,'movie',$2||' India','','',2009,'matched','','','{1}'),
		($12,'audiobook',$2||' Juliet','','',2010,'matched','','','{1}')`,
		f.clean, p, f.locked, f.lockedTwin, f.noPoster, f.seriesClean, f.seasonLock, f.episodeLock,
		f.seasonNoArt, f.episodeNoStill, f.disabledOnly, f.audiobook)
	exec(`INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES
		($1,$9), ($2,$9), ($2,$10), ($3,$10), ($4,$10),
		($5,$11), ($6,$11), ($7,$11), ($8,$11), ($12,$11),
		($13,$14), ($15,$16)`,
		f.clean, f.locked, f.lockedTwin, f.noPoster, f.seriesClean, f.seasonLock, f.episodeLock, f.seasonNoArt,
		f.moviesA, f.moviesB, f.tv, f.episodeNoStill, f.disabledOnly, disabled, f.audiobook, books)

	// Each series has one season and one episode with full art, no locks and a
	// file, except for the one thing the series is named after. It also has a
	// season whose episode has no file and one whose file went missing: neither
	// has art, and neither counts, since the library doesn't have them.
	for _, s := range []string{f.seriesClean, f.seasonLock, f.episodeLock, f.seasonNoArt, f.episodeNoStill} {
		seasonPoster, seasonLocks, still, episodeLocks := "sp.jpg", "{}", any("st.jpg"), "{}"
		switch s {
		case f.seasonLock:
			seasonLocks = "{3}"
		case f.episodeLock:
			episodeLocks = "{4,5}"
		case f.seasonNoArt:
			seasonPoster = ""
		case f.episodeNoStill:
			still = nil
		}
		exec(`INSERT INTO seasons (content_id,series_id,season_number,poster_path,locked_fields) VALUES ($1||'-s1',$1,1,$2,$3::int[])`, s, seasonPoster, seasonLocks)
		exec(`INSERT INTO episodes (content_id,series_id,season_number,episode_number,still_path,locked_fields) VALUES ($1||'-e1',$1,1,1,$2,$3::int[])`, s, still, episodeLocks)
		exec(`INSERT INTO media_files (media_folder_id,file_path,episode_id) VALUES ($1,$2||'/s1e1.mkv',$2||'-e1')`, f.tv, s)
		exec(`INSERT INTO seasons (content_id,series_id,season_number,poster_path) VALUES ($1||'-s2',$1,2,''), ($1||'-s3',$1,3,'')`, s)
		exec(`INSERT INTO episodes (content_id,series_id,season_number,episode_number,still_path) VALUES ($1||'-s2e1',$1,2,1,''), ($1||'-s3e1',$1,3,1,'')`, s)
		exec(`INSERT INTO media_files (media_folder_id,file_path,episode_id,missing_since) VALUES ($1,$2||'/s3e1.mkv',$2||'-s3e1',now())`, f.tv, s)
	}
	return f
}

// listAdminMetadata walks every page of a listing and keeps this fixture's rows.
func listAdminMetadata(t *testing.T, repo *ItemRepository, f adminMetadataFixture, filter AdminMetadataItemFilter, limit int) []AdminMetadataItem {
	t.Helper()
	var out []AdminMetadataItem
	var after *AdminMetadataItemCursor
	for pages := 0; ; pages++ {
		if pages > 1000 {
			t.Fatal("listing does not terminate")
		}
		page, err := repo.ListAdminMetadataItems(t.Context(), filter, after, limit)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) > limit {
			t.Fatalf("page holds %d rows, limit %d", len(page.Items), limit)
		}
		for _, item := range page.Items {
			if strings.HasPrefix(item.ContentID, f.prefix+"-") {
				out = append(out, item)
			}
		}
		if !page.HasMore {
			return out
		}
		last := page.Items[len(page.Items)-1]
		after = &AdminMetadataItemCursor{SortKey: last.SortKey, ContentID: last.ContentID}
	}
}

// assertSelectedLibraryMissingArtwork adds a second TV library holding two of
// the fixture's shows: the episode-without-still show with no file there, and
// the clean show with a multi-episode file whose range spans a new episode
// without a still. An episode counts toward missing artwork in a library only
// when a file there serves it, a spanning file included, and never through a
// disabled library.
func assertSelectedLibraryMissingArtwork(t *testing.T, pool *pgxpool.Pool, f adminMetadataFixture, list func(AdminMetadataItemFilter) []string) {
	t.Helper()
	ctx := t.Context()
	var other int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type,name,enabled) VALUES ('series',$1,true) RETURNING id`, f.prefix+"-other").Scan(&other); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id = $1`, other)
		_, _ = pool.Exec(ctx, `DELETE FROM media_item_libraries WHERE media_folder_id = $1`, other)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, other)
	})
	for _, row := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES ($1,$2), ($3,$2)`, []any{f.episodeNoStill, other, f.seriesClean}},
		{`INSERT INTO episodes (content_id,series_id,season_number,episode_number,still_path) VALUES ($1||'-e2',$1,1,2,'')`, []any{f.seriesClean}},
	} {
		if _, err := pool.Exec(ctx, row.sql, row.args...); err != nil {
			t.Fatalf("%s: %v", row.sql, err)
		}
	}
	// The new episode's only direct file is in a disabled library, which
	// holds nothing, so it doesn't count yet.
	if _, err := pool.Exec(ctx, `INSERT INTO media_files (media_folder_id,file_path,episode_id) VALUES ($1,$2||'/s1e2.mkv',$2||'-e2')`, f.disabled, f.seriesClean); err != nil {
		t.Fatal(err)
	}
	if got := list(AdminMetadataItemFilter{MissingArtwork: true}); slices.Contains(got, f.seriesClean) {
		t.Fatalf("missing artwork = %v, want no show whose episode only a disabled library has", got)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_files (media_folder_id,file_path,episode_id,multi_episode_start,multi_episode_end) VALUES ($1,$2||'/s1e1-e2.mkv',$2||'-e1',1,2)`, other, f.seriesClean); err != nil {
		t.Fatal(err)
	}
	if got := list(AdminMetadataItemFilter{LibraryID: other}); !slices.Equal(got, []string{f.seriesClean, f.episodeNoStill}) {
		t.Fatalf("other library = %v, want both shows", got)
	}
	if got := list(AdminMetadataItemFilter{LibraryID: other, MissingArtwork: true}); !slices.Equal(got, []string{f.seriesClean}) {
		t.Fatalf("missing artwork in the other library = %v, want only the show whose spanned episode lacks a still", got)
	}
	if got := list(AdminMetadataItemFilter{LibraryID: f.tv, MissingArtwork: true}); !slices.Contains(got, f.episodeNoStill) || slices.Contains(got, f.seriesClean) {
		t.Fatalf("missing artwork in the first TV library = %v, want the episode-without-still show only", got)
	}
}

func adminMetadataIDs(items []AdminMetadataItem) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.ContentID)
	}
	return out
}

// TestListAdminMetadataItemsDB pins the Metadata Manager listing: present
// movies and series only, the locked and missing-artwork filters reaching into
// a series' seasons and episodes, search, library and type scope, and keyset
// pages that neither skip nor repeat rows on a sort-key tie.
func TestListAdminMetadataItemsDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	f := seedAdminMetadataItems(t, pool)
	repo := NewItemRepository(pool)
	list := func(filter AdminMetadataItemFilter) []string {
		t.Helper()
		return adminMetadataIDs(listAdminMetadata(t, repo, f, filter, 50))
	}

	t.Run("locked", func(t *testing.T) {
		got := list(AdminMetadataItemFilter{Locked: true})
		want := []string{f.locked, f.lockedTwin, f.seasonLock, f.episodeLock}
		if !slices.Equal(got, want) {
			t.Fatalf("locked = %v, want %v", got, want)
		}
	})

	t.Run("missing artwork", func(t *testing.T) {
		got := list(AdminMetadataItemFilter{MissingArtwork: true})
		want := []string{f.noPoster, f.seasonNoArt, f.episodeNoStill}
		if !slices.Equal(got, want) {
			t.Fatalf("missing artwork = %v, want %v", got, want)
		}
	})

	scopes := []struct {
		name   string
		filter AdminMetadataItemFilter
		want   []string
	}{
		{"title search ignores case", AdminMetadataItemFilter{Search: "  " + strings.ToUpper(f.prefix) + " charlie "}, []string{f.noPoster}},
		{"original title search", AdminMetadataItemFilter{Search: "kilo orig"}, []string{f.noPoster}},
		{"sort title search", AdminMetadataItemFilter{Search: "aardvark " + f.prefix}, []string{f.seriesClean}},
		{"search wildcards are literal", AdminMetadataItemFilter{Search: f.prefix + "%alpha"}, nil},
		{"library", AdminMetadataItemFilter{LibraryID: f.moviesB}, []string{f.locked, f.lockedTwin, f.noPoster}},
		{"type series", AdminMetadataItemFilter{Type: AdminCatalogTypeSeries, Locked: true}, []string{f.seasonLock, f.episodeLock}},
		{"type movie", AdminMetadataItemFilter{Type: AdminCatalogTypeMovie, MissingArtwork: true}, []string{f.noPoster}},
		{"filters combine", AdminMetadataItemFilter{LibraryID: f.tv, Locked: true, Search: "fox"}, []string{f.episodeLock}},
		// A curator sees a title only when every library holding it is one of
		// theirs, the rule the item gate applies to an edit.
		{"curator libraries", AdminMetadataItemFilter{CurationScope: &access.MetadataCurationScope{LibraryIDs: []int{f.moviesA}}}, []string{f.clean}},
		{"curator libraries cover a title", AdminMetadataItemFilter{CurationScope: &access.MetadataCurationScope{LibraryIDs: []int{f.moviesA, f.moviesB}}}, []string{f.clean, f.locked, f.lockedTwin, f.noPoster}},
		{"curator with no libraries", AdminMetadataItemFilter{CurationScope: &access.MetadataCurationScope{LibraryIDs: []int{}}}, nil},
		{"unrestricted curator", AdminMetadataItemFilter{CurationScope: &access.MetadataCurationScope{}, Type: AdminCatalogTypeSeries, Locked: true}, []string{f.seasonLock, f.episodeLock}},
	}
	for _, tc := range scopes {
		t.Run(tc.name, func(t *testing.T) {
			if got := list(tc.filter); !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("pages", func(t *testing.T) {
		// The two Bravo movies tie on sort key; content_id orders them, and
		// every page size walks the same rows once each.
		want := []string{f.seriesClean, f.clean, f.locked, f.lockedTwin, f.noPoster,
			f.seasonLock, f.episodeLock, f.seasonNoArt, f.episodeNoStill}
		for _, limit := range []int{1, 2, 3, 50} {
			if got := adminMetadataIDs(listAdminMetadata(t, repo, f, AdminMetadataItemFilter{}, limit)); !slices.Equal(got, want) {
				t.Fatalf("limit %d: got %v, want %v", limit, got, want)
			}
		}
	})

	// Run after the listings above: it adds a library membership. A show's
	// episode without a still counts toward missing artwork only in the
	// library that holds its file.
	t.Run("missing artwork in the selected library", func(t *testing.T) {
		assertSelectedLibraryMissingArtwork(t, pool, f, list)
	})

	t.Run("row facts", func(t *testing.T) {
		rows := listAdminMetadata(t, repo, f, AdminMetadataItemFilter{}, 50)
		type facts struct {
			locks   int
			missing bool
		}
		want := map[string]facts{
			f.clean: {0, false}, f.locked: {2, false}, f.lockedTwin: {1, false}, f.noPoster: {0, true},
			f.seriesClean: {0, false}, f.seasonLock: {1, false}, f.episodeLock: {2, false},
			f.seasonNoArt: {0, true}, f.episodeNoStill: {0, true},
		}
		if len(rows) != len(want) {
			t.Fatalf("rows = %v, want %d present movies and series", adminMetadataIDs(rows), len(want))
		}
		for _, row := range rows {
			if got := (facts{row.LockCount, row.MissingArtwork}); got != want[row.ContentID] {
				t.Errorf("%s: locks/missing = %+v, want %+v", row.ContentID, got, want[row.ContentID])
			}
		}
		locked := rows[slices.IndexFunc(rows, func(r AdminMetadataItem) bool { return r.ContentID == f.locked })]
		if locked.Type != "movie" || locked.Title != f.prefix+" Bravo" || locked.Year != 2002 || locked.Status != "unmatched" ||
			locked.PosterPath != "p.jpg" || !slices.Equal(locked.LibraryIDs, []int{f.moviesA, f.moviesB}) {
			t.Fatalf("locked row = %+v", locked)
		}
	})
}
