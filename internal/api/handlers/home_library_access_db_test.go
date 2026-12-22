package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// startedTitle puts one title of the type in the library, leaves it unfinished
// by f's profile and answers the id of its card. minutesAgo dates the progress.
func (f *homeLibraryFixture) startedTitle(t *testing.T, id, itemType string, library, minutesAgo int) string {
	t.Helper()
	stored := itemType
	if itemType == "episode" {
		stored = "series"
	}
	f.exec(t, `INSERT INTO media_items (content_id,type,title) VALUES ($1,$2,$1)`, id, stored)
	f.exec(t, `INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES ($1,$2)`, id, library)
	card := id
	if itemType == "episode" {
		card = id + "-e1"
		f.exec(t, `INSERT INTO episodes (content_id,series_id,season_number,episode_number,title,overview,runtime) VALUES ($1,$2,1,1,$1,'',0)`, card, id)
		f.exec(t, `INSERT INTO media_files (content_id,episode_id,media_folder_id,file_path) VALUES ($1,$2,$3,$4)`, id, card, library, "/"+card)
		f.exec(t, `INSERT INTO episode_libraries (episode_id,media_folder_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`, card, library)
	}
	if itemType == "ebook" {
		f.exec(t, `WITH file AS (INSERT INTO media_files (content_id,media_folder_id,file_path) VALUES ($1,$2,$3) RETURNING id)
			INSERT INTO ebook_reader_progress (user_id,profile_id,content_id,file_id,location,progress,updated_at)
			SELECT $4,$5,$1,id,'x',0.4,NOW()-make_interval(mins=>$6) FROM file`,
			id, library, "/"+id, f.account, f.profile, minutesAgo)
		return card
	}
	f.exec(t, `INSERT INTO user_watch_progress (user_id,profile_id,media_item_id,position_seconds,duration_seconds,completed,updated_at)
		VALUES ($1,$2,$3,400,1000,false,NOW()-make_interval(mins=>$4))`, f.account, f.profile, card, minutesAgo)
	return card
}

// removeTitles deletes the titles whose ids start with prefix after the test.
func (f *homeLibraryFixture) removeTitles(t *testing.T, prefix string) {
	t.Helper()
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = f.pool.Exec(bg, `DELETE FROM media_files WHERE content_id LIKE $1`, prefix+"%")
		_, _ = f.pool.Exec(bg, `DELETE FROM episodes WHERE series_id LIKE $1`, prefix+"%")
		_, _ = f.pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
	})
}

// previewed answers the sorted titles f's profile gets from a row preview.
func (f *homeLibraryFixture) previewed(t *testing.T, req AdminSectionPreviewRequest) []string {
	t.Helper()
	ctx, viewer := f.context(t)
	preview, err := f.handler.fetchSectionPreview(ctx, req, f.account, f.profile, viewer.Access, nil, true, false)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, item := range preview.Items {
		ids = append(ids, item.ContentID)
	}
	slices.Sort(ids)
	return ids
}

// A profile's library choice doesn't bring back a row the administrator limited
// to a library the viewer cannot open.
func TestPrivateAdminRowStaysOutDB(t *testing.T) {
	f := newHomeLibraryFixture(t)
	repo := sections.NewRepository(f.pool)
	admin, err := repo.Create(t.Context(), &sections.PageSection{Scope: "home", SectionType: sections.SectionRecentlyAdded, Title: "Private",
		ItemLimit: 20, Enabled: true, Position: -1000, Config: json.RawMessage(fmt.Sprintf(`{"filter_library_ids":[%d]}`, f.b))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Delete(context.Background(), admin.ID) })
	f.saveRows(t, "home", "", userstore.SectionOverride{ID: "private", SectionID: admin.ID, Config: choiceConfig("all")})
	if _, shown := f.titles(t, admin.ID); !shown {
		t.Error("a viewer of the library doesn't get the row")
	}
	f.allowed = []int{f.a}
	if got, shown := f.titles(t, admin.ID); shown {
		t.Errorf("the row is on Home with %v", got)
	}
}

// A row's own libraries only narrow the viewer's. One the viewer can no longer
// open adds nothing, whichever key names it, on Home, in the single-row read,
// under Explore all and in a preview.
func TestHomeRowLibrariesStayWithinAccessDB(t *testing.T) {
	f := newHomeLibraryFixture(t)
	f.allowed = []int{f.a}
	prefix := f.ids[0] + "-access"
	f.removeTitles(t, prefix)
	f.exec(t, `UPDATE media_folders SET type='mixed' WHERE id=ANY($1)`, []int{f.a, f.b})
	readable := map[string]string{}
	for _, itemType := range []string{"movie", "episode", "audiobook", "ebook"} {
		readable[itemType] = f.startedTitle(t, prefix+"-a-"+itemType, itemType, f.a, 0)
		f.startedTitle(t, prefix+"-b-"+itemType, itemType, f.b, 0)
	}

	const rowID = "home-library-access"
	for _, row := range []struct {
		settings string
		want     []string
	}{
		{`"continue_type":"watching"`, []string{readable["movie"], readable["episode"]}},
		{`"continue_type":"listening"`, []string{readable["audiobook"]}},
		{`"continue_type":"reading"`, []string{readable["ebook"]}},
	} {
		for key, libraries := range map[string]string{
			"library_choice":     fmt.Sprintf(`{"mode":"only","library_ids":[%d,%d]}`, f.a, f.b),
			"filter_library_ids": fmt.Sprintf(`[%d,%d]`, f.a, f.b),
		} {
			t.Run(row.settings+" "+key, func(t *testing.T) {
				config := fmt.Sprintf(`{%s,%q:%s}`, row.settings, key, libraries)
				f.saveRows(t, "home", "", userstore.SectionOverride{ID: rowID, IsUserAdded: true, UserSectionType: "continue_watching", UserTitle: "Row", UserConfig: config})
				want := slices.Sorted(slices.Values(row.want))
				if got, _ := f.titles(t, rowID); !slices.Equal(got, want) {
					t.Errorf("titles = %v, want %v", got, want)
				}
				previewed := f.previewed(t, AdminSectionPreviewRequest{SectionType: "continue_watching", Config: json.RawMessage(config)})
				if !slices.Equal(previewed, want) {
					t.Errorf("preview = %v, want %v", previewed, want)
				}
			})
		}
	}

	t.Run("libraries a preview asks for", func(t *testing.T) {
		got := f.previewed(t, AdminSectionPreviewRequest{SectionType: "recently_added", Config: json.RawMessage(`{"filter_type":"audiobook"}`), LibraryIDs: []int{f.a, f.b}})
		if want := []string{readable["audiobook"]}; !slices.Equal(got, want) {
			t.Errorf("preview = %v, want %v", got, want)
		}
	})
}

// A row reads a capped number of in-progress titles. The ones in libraries it
// leaves out don't count, so an older title it can show is still found. An
// episode counts by its own library, not by those of its series.
func TestLeftOutTitlesDontFillTheProgressScanDB(t *testing.T) {
	f := newHomeLibraryFixture(t)
	prefix := f.ids[0] + "-scan"
	f.removeTitles(t, prefix)
	f.exec(t, `UPDATE media_folders SET type='mixed' WHERE id=ANY($1)`, []int{f.a, f.b})
	const older = 60 * 24
	want := map[string][]string{
		"watching":  {f.startedTitle(t, prefix+"-a-movie", "movie", f.a, older), f.startedTitle(t, prefix+"-a-episode", "episode", f.a, older)},
		"listening": {f.startedTitle(t, prefix+"-a-audiobook", "audiobook", f.a, older)},
		"reading":   {f.startedTitle(t, prefix+"-a-ebook", "ebook", f.a, older)},
	}
	for _, itemType := range []string{"movie", "ebook"} {
		f.exec(t, `INSERT INTO media_items (content_id,type,title) SELECT $1||n,$2,$1||n FROM generate_series(1,1001) n`, prefix+"-b-"+itemType, itemType)
		f.exec(t, `INSERT INTO media_item_libraries (content_id,media_folder_id) SELECT $1||n,$2 FROM generate_series(1,1001) n`, prefix+"-b-"+itemType, f.b)
	}
	shared := prefix + "-shared-series"
	f.exec(t, `INSERT INTO media_items (content_id,type,title) VALUES ($1,'series',$1)`, shared)
	f.exec(t, `INSERT INTO media_item_libraries (content_id,media_folder_id) SELECT $1,unnest($2::int[])`, shared, []int{f.a, f.b})
	f.exec(t, `INSERT INTO episodes (content_id,series_id,season_number,episode_number,title,overview,runtime) SELECT $1||'-e'||n,$1,1,n,$1,'',0 FROM generate_series(1,1001) n`, shared)
	f.exec(t, `INSERT INTO episode_libraries (episode_id,media_folder_id) SELECT $1||'-e'||n,$2 FROM generate_series(1,1001) n`, shared, f.b)
	f.exec(t, `INSERT INTO user_watch_progress (user_id,profile_id,media_item_id,position_seconds,duration_seconds,completed)
		SELECT $1,$2,started||n,400,1000,false FROM unnest($3::text[]) started, generate_series(1,1001) n`, f.account, f.profile, []string{prefix + "-b-movie", shared + "-e"})
	f.exec(t, `WITH files AS (INSERT INTO media_files (content_id,media_folder_id,file_path) SELECT $3||n,$4,'/'||$3||n FROM generate_series(1,1001) n RETURNING id,content_id)
		INSERT INTO ebook_reader_progress (user_id,profile_id,content_id,file_id,location,progress) SELECT $1,$2,content_id,id,'x',0.4 FROM files`,
		f.account, f.profile, prefix+"-b-ebook", f.b)

	const rowID = "home-library-scan"
	check := func(store string) {
		for continueType, titles := range want {
			t.Run(store+" "+continueType, func(t *testing.T) {
				f.saveRows(t, "home", "", userstore.SectionOverride{ID: rowID, IsUserAdded: true, UserSectionType: "continue_watching", UserTitle: "Row",
					UserConfig: fmt.Sprintf(`{"continue_type":%q,"library_choice":{"mode":"except","library_ids":[%d]}}`, continueType, f.b)})
				slices.Sort(titles)
				if got, _ := f.titles(t, rowID); !slices.Equal(got, titles) {
					t.Errorf("titles = %v, want %v", got, titles)
				}
			})
		}
	}
	check("Postgres")

	// SQLite holds the same progress, but no libraries to filter it by.
	entries, err := f.store.ListProgress(t.Context(), f.profile, "in_progress", 5000, 0)
	if err != nil {
		t.Fatal(err)
	}
	pool := userdb.NewUserDBPool(userdb.PoolConfig{DataDir: t.TempDir()})
	t.Cleanup(func() { _ = pool.Close() })
	f.useStore(t, userdb.NewSQLiteProvider(pool))
	db, err := pool.Get(t.Context(), f.account)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.ExecContext(t.Context(), `INSERT INTO watch_progress (profile_id,media_item_id,position_seconds,duration_seconds,updated_at)
		SELECT ?,json_extract(value,'$.MediaItemID'),400,1000,json_extract(value,'$.UpdatedAt') FROM json_each(?)`, f.profile, string(rows)); err != nil {
		t.Fatal(err)
	}
	check("SQLite")
}
