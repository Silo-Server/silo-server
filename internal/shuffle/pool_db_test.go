package shuffle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// A file linked to episode 1 plays episode 2 and a third episode shown in
// another season. Neither collection includes the episode the file links to.
func TestShuffleSpannedCollectionMembersDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	series := fmt.Sprintf("shuffle-span-%d", time.Now().UnixNano())
	var library, hidden, user int
	if err := db.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, series).Scan(&library); err != nil {
		t.Fatal(err)
	}
	defer func() {
		bg := context.Background()
		_, _ = db.Exec(bg, `DELETE FROM users WHERE id = $1`, user)
		_, _ = db.Exec(bg, `DELETE FROM library_collections WHERE slug = $1`, series)
		_, _ = db.Exec(bg, `DELETE FROM media_files WHERE media_folder_id = $1`, library)
		_, _ = db.Exec(bg, `DELETE FROM media_items WHERE content_id = $1`, series)
		_, _ = db.Exec(bg, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{library, hidden})
	}()
	if err := db.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, series+"-hidden").Scan(&hidden); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1,'user') RETURNING id`, series).Scan(&user); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO user_profiles (user_id,id,name) VALUES ($1,'viewer','Viewer')`, user)
	exec(`INSERT INTO media_items (content_id,type,title,status) VALUES ($1,'series','Show','matched')`, series)
	exec(`INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES ($1,$2)`, series, library)
	exec(`INSERT INTO seasons (content_id,series_id,season_number,title)
		VALUES ($1||'-s1',$1,1,'One'), ($1||'-s2',$1,2,'Two')`, series)
	exec(`INSERT INTO episodes (content_id,series_id,season_id,season_number,episode_number,file_season_number,file_episode_number,title)
		VALUES ($1||'-a',$1,$1||'-s1',1,1,1,1,'First'), ($1||'-b',$1,$1||'-s1',1,2,1,2,'Second'),
		       ($1||'-c',$1,$1||'-s2',2,1,1,3,'Third')`, series)
	exec(`INSERT INTO episode_libraries (episode_id,media_folder_id) SELECT content_id,$2 FROM episodes WHERE series_id=$1`, series, library)
	exec(`INSERT INTO media_files (media_folder_id,file_path,file_size,content_id,episode_id,season_number,episode_number,resolution,multi_episode_start,multi_episode_end)
		VALUES ($1,$2||'.mkv',1,$2,$2||'-a',1,1,'2160p',1,3)`, library, series)
	repo := catalog.NewLibraryCollectionRepository(db)
	c, err := repo.Create(ctx, catalog.CreateLibraryCollectionInput{LibraryID: library, LibraryIDs: []int{library}, Slug: series, Title: "Span", CollectionType: "mdblist", Visibility: "visible"})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(db, catalog.NewCatalogResolver(catalog.NewBrowseRepository(db), catalog.NewItemRepository(db)))
	owner, scope := Owner{UserID: user, ProfileID: "viewer"}, Scope{Kind: ScopeLibraryCollection, ID: c.ID}
	for _, tc := range []struct{ kind, member, want string }{
		{catalog.CollectionMemberEpisode, series + "-b", series + "-b"},
		{catalog.CollectionMemberSeason, series + "-s2", series + "-c"},
	} {
		if err := repo.ReplaceItems(ctx, c.ID, []catalog.LibraryCollectionItemInput{{Kind: tc.kind, MediaItemID: tc.member}}); err != nil {
			t.Fatal(err)
		}
		access := catalog.AccessFilter{AllowedLibraryIDs: []int{library}}
		got, err := svc.Create(ctx, owner, access, scope)
		if err != nil || got.CurrentContentID != tc.want || got.NextContentID != tc.want {
			t.Errorf("%s shuffle = %+v, %v, want only %s", tc.kind, got, err, tc.want)
		}
		access.MaxPlaybackQuality = "1080p"
		if _, err := svc.Create(ctx, owner, access, scope); !errors.Is(err, ErrEmpty) {
			t.Errorf("%s above ceiling: %v, want empty", tc.kind, err)
		}
	}

	// Season two stays visible through E3. E1 (spanned) and E2 (direct)
	// also belong to a library the viewer hid, so neither may be picked.
	exec(`INSERT INTO episodes (content_id,series_id,season_id,season_number,episode_number,title)
		VALUES ($1||'-d',$1,$1||'-s2',2,2,'Fourth'), ($1||'-e',$1,$1||'-s2',2,3,'Fifth')`, series)
	exec(`INSERT INTO episode_libraries (episode_id,media_folder_id)
		VALUES ($1||'-d',$2), ($1||'-e',$2), ($1||'-c',$3), ($1||'-d',$3)`, series, library, hidden)
	exec(`INSERT INTO media_files (media_folder_id,file_path,file_size,content_id,episode_id,season_number,episode_number)
		VALUES ($1,$2||'-d.mkv',1,$2,$2||'-d',2,2), ($1,$2||'-e.mkv',1,$2,$2||'-e',2,3)`, library, series)
	access := catalog.AccessFilter{AllowedLibraryIDs: []int{library, hidden}, DisabledLibraryIDs: []int{hidden}}
	got, err := svc.Create(ctx, owner, access, scope)
	if err != nil || got.CurrentContentID != series+"-e" || got.NextContentID != series+"-e" {
		t.Fatalf("season shuffle = %+v, %v, want only the visible episode", got, err)
	}
}

// The hidden-library check belongs to season members. A series member's
// episode, also linked from a library the viewer hid, plays the same with or
// without a season member beside its series.
func TestShuffleSeriesMemberBesideASeasonDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	series := fmt.Sprintf("shuffle-beside-%d", time.Now().UnixNano())
	var library, hidden int
	const folder = `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`
	if err := db.QueryRow(ctx, folder, series).Scan(&library); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, folder, series+"-hidden").Scan(&hidden); err != nil {
		t.Fatal(err)
	}
	defer func() {
		bg := context.Background()
		_, _ = db.Exec(bg, `DELETE FROM media_files WHERE media_folder_id = $1`, library)
		_, _ = db.Exec(bg, `DELETE FROM media_items WHERE content_id = $1`, series)
		_, _ = db.Exec(bg, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{library, hidden})
	}()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO media_items (content_id,type,title,status) VALUES ($1,'series','Show','matched')`, series)
	exec(`INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES ($1,$2)`, series, library)
	exec(`INSERT INTO seasons (content_id,series_id,season_number,title) VALUES ($1||'-s1',$1,1,'One')`, series)
	exec(`INSERT INTO episodes (content_id,series_id,season_id,season_number,episode_number,title)
		VALUES ($1||'-a',$1,$1||'-s1',1,1,'First')`, series)
	exec(`INSERT INTO episode_libraries (episode_id,media_folder_id) VALUES ($1||'-a',$2), ($1||'-a',$3)`, series, library, hidden)
	exec(`INSERT INTO media_files (media_folder_id,file_path,file_size,content_id,episode_id,season_number,episode_number)
		VALUES ($1,$2||'-a.mkv',1,$2,$2||'-a',1,1)`, library, series)
	access := catalog.AccessFilter{AllowedLibraryIDs: []int{library, hidden}, DisabledLibraryIDs: []int{hidden}}
	alone, err := playable(ctx, db, pool{seriesIDs: []string{series}, episodes: true}, access, series+"-a")
	if err != nil {
		t.Fatal(err)
	}
	beside, err := playable(ctx, db, pool{seriesIDs: []string{series}, seasonIDs: []string{series + "-other-season"}, episodes: true}, access, series+"-a")
	if err != nil || beside != alone {
		t.Errorf("series episode playable beside a season member = %v, %v; alone = %v", beside, err, alone)
	}
}
