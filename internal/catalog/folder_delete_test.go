package catalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// withFastDeadlockRetry shrinks retry timing/attempts for tests and restores
// the originals on cleanup. Tests using it must not call t.Parallel().
func withFastDeadlockRetry(t *testing.T, maxAttempts int) {
	t.Helper()
	oldMax, oldBackoff := deadlockMaxAttempts, deadlockBaseBackoff
	deadlockMaxAttempts = maxAttempts
	deadlockBaseBackoff = time.Millisecond
	t.Cleanup(func() {
		deadlockMaxAttempts = oldMax
		deadlockBaseBackoff = oldBackoff
	})
}

func TestRetryOnDeadlockGivesUpAfterMaxAttempts(t *testing.T) {
	withFastDeadlockRetry(t, 4)
	calls := 0
	err := retryOnDeadlock(context.Background(), func() error {
		calls++
		return &pgconn.PgError{Code: "40P01"}
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "40P01" {
		t.Fatalf("expected 40P01 pg error, got %v", err)
	}
	if calls != 4 {
		t.Fatalf("expected 4 calls, got %d", calls)
	}
}

// Deleting one library of a multi-library admin collection must keep the
// collection, whichever library the admin picked first. Only a collection with
// no other library goes with the library.
func TestFolderDeleteKeepsMultiLibraryCollectionsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	folders := NewFolderRepository(pool)
	collections := NewLibraryCollectionRepository(pool)

	// Libraries are indexes into three seeded libraries; the collection covers
	// scope, in the order the admin picked them.
	for _, tc := range []struct {
		name        string
		scope       []int
		deleted     int
		slugTakenIn []int
		wantLibrary int
		wantSuffix  string
	}{
		{name: "delete the first library", scope: []int{0, 1}, deleted: 0, wantLibrary: 1},
		{name: "delete the second library", scope: []int{0, 1}, deleted: 1, wantLibrary: 0},
		{name: "slug taken in the only other library", scope: []int{0, 1}, deleted: 0, slugTakenIn: []int{1}, wantLibrary: 1, wantSuffix: "-2"},
		{name: "slug free in a later library", scope: []int{0, 1, 2}, deleted: 0, slugTakenIn: []int{1}, wantLibrary: 2},
		{name: "slug taken in every other library", scope: []int{0, 1, 2}, deleted: 0, slugTakenIn: []int{1, 2}, wantLibrary: 1, wantSuffix: "-2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := fmt.Sprintf("folder-delete-collection-%d", time.Now().UnixNano())
			libraries, items := seedLibrariesWithOneItemEach(t, pool, prefix)
			scope := make([]int, len(tc.scope))
			for i, l := range tc.scope {
				scope[i] = libraries[l]
			}

			multi, err := collections.Create(ctx, CreateLibraryCollectionInput{LibraryIDs: scope, Slug: prefix, Title: "Across libraries", CollectionType: "manual"})
			if err != nil {
				t.Fatal(err)
			}
			single, err := collections.Create(ctx, CreateLibraryCollectionInput{LibraryIDs: []int{libraries[tc.deleted]}, Slug: prefix + "-single", Title: "Deleted library only", CollectionType: "manual"})
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range tc.slugTakenIn {
				if _, err := collections.Create(ctx, CreateLibraryCollectionInput{LibraryIDs: []int{libraries[l]}, Slug: prefix, Title: "Same slug", CollectionType: "manual"}); err != nil {
					t.Fatal(err)
				}
			}
			var wantMembers []string
			for i, l := range tc.scope {
				if err := collections.AddItem(ctx, multi.ID, items[l], i); err != nil {
					t.Fatal(err)
				}
				if l != tc.deleted {
					wantMembers = append(wantMembers, items[l])
				}
			}
			if _, err := pool.Exec(ctx, `INSERT INTO library_collection_poster_variants(collection_id,variant_key,poster_path) VALUES($1,'v','p')`, multi.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO library_collection_sync_runs(id,collection_id,status) VALUES($1,$2,'success')`, prefix+"-run", multi.ID); err != nil {
				t.Fatal(err)
			}

			if err := folders.Delete(ctx, libraries[tc.deleted]); err != nil {
				t.Fatal(err)
			}

			got, err := collections.GetByID(ctx, multi.ID)
			if err != nil {
				t.Fatalf("multi-library collection after deleting its library %d: %v", tc.deleted, err)
			}
			if got.LibraryID != libraries[tc.wantLibrary] || got.Slug != prefix+tc.wantSuffix {
				t.Fatalf("library_id=%d slug=%q, want %d %q", got.LibraryID, got.Slug, libraries[tc.wantLibrary], prefix+tc.wantSuffix)
			}
			var members []string
			if err := pool.QueryRow(ctx, `SELECT COALESCE(array_agg(media_item_id ORDER BY media_item_id), '{}') FROM library_collection_items WHERE collection_id=$1`, multi.ID).Scan(&members); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(members, wantMembers) || len(got.LibraryIDs) != len(tc.scope)-1 {
				t.Fatalf("members=%v library_ids=%v, want members %v", members, got.LibraryIDs, wantMembers)
			}
			var variants, runs int
			if err := pool.QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM library_collection_poster_variants WHERE collection_id=$1), (SELECT COUNT(*) FROM library_collection_sync_runs WHERE collection_id=$1)`, multi.ID).Scan(&variants, &runs); err != nil {
				t.Fatal(err)
			}
			if variants != 1 || runs != 1 {
				t.Fatalf("poster variants=%d sync runs=%d, want 1 and 1", variants, runs)
			}
			// An editor save resubmits the scope in ID order.
			renamed := "Renamed"
			if err := collections.Update(ctx, UpdateLibraryCollectionInput{ID: multi.ID, Title: &renamed, LibraryIDs: &got.LibraryIDs}); err != nil {
				t.Fatalf("saving the collection after the delete: %v", err)
			}
			if _, err := collections.GetByID(ctx, single.ID); !errors.Is(err, ErrLibraryCollectionNotFound) {
				t.Fatalf("single-library collection after deleting its library: %v", err)
			}
		})
	}
}

// The parent scanned last, so it owns the file row even though both libraries
// list the movie. The child's rules exclude one of the editions.
func TestFolderDeleteKeepsOverlappingLibraryFilesDB(t *testing.T) {
	t.Run("destination path replaced", func(t *testing.T) { deleteOverlappingLibrary(t, true) })
	t.Run("ignore rules changed during lock wait", func(t *testing.T) { deleteOverlappingLibrary(t, false) })
}

// Deleting a books library that another one's folder lies in keeps the ebook that the
// other library holds, though it hides ebooks.
func TestFolderDeleteKeepsFilesOfHiddenBooksDB(t *testing.T) {
	ctx, pool, root := t.Context(), newTestPool(t), t.TempDir()
	if err := os.Mkdir(root+"/Shared", 0o755); err != nil {
		t.Fatal(err)
	}
	ebook := fmt.Sprintf("folder-delete-hidden-%d", time.Now().UnixNano())
	library := func(path string, formats ...string) (id int) {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled, book_formats) VALUES ('books',$1,true,$2) RETURNING id`,
			ebook, formats).Scan(&id); err != nil {
			t.Fatal(err)
		}
		batchEquivExec(t, pool, `INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1,$2)`, id, path)
		return id
	}
	deleted, hiding := library(root, "audiobook", "ebook"), library(root+"/Shared", "audiobook")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, ebook)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = ANY($1)`, []int{deleted, hiding})
	})
	batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1,'ebook',$1,'released','{}')`, ebook)
	batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1,$2), ($1,$3)`, ebook, deleted, hiding)
	batchEquivExec(t, pool, `INSERT INTO media_files (media_folder_id, content_id, file_path) VALUES ($1,$2,$3)`, deleted, ebook, root+"/Shared/Book.epub")

	if _, err := NewFolderRepository(pool).DeleteWithStats(ctx, deleted, nil); err != nil {
		t.Fatal(err)
	}
	var owner int
	if err := pool.QueryRow(ctx, `SELECT media_folder_id FROM media_files WHERE content_id = $1`, ebook).Scan(&owner); err != nil || owner != hiding {
		t.Errorf("the ebook's file belongs to library %d (%v), want %d", owner, err, hiding)
	}
}

func deleteOverlappingLibrary(t *testing.T, replacePath bool) {
	ctx := t.Context()
	pool := newTestPool(t)
	prefix := fmt.Sprintf("folder-delete-overlap-%d", time.Now().UnixNano())
	libraries, items := seedLibrariesWithOneItemEach(t, pool, prefix)
	parent, child := libraries[0], libraries[1]
	unique, shared := items[0], items[1]
	root := t.TempDir()
	kids := root + "/Kids"
	if err := os.Mkdir(kids, 0o755); err != nil {
		t.Fatal(err)
	}
	// A regular file in place of a directory makes rule lookup fail even as root.
	if err := os.WriteFile(kids+"/Unavailable", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	batchEquivExec(t, pool, `INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1,$2), ($3,$4)`,
		parent, root, child, kids)
	batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1,$2)`, shared, parent)

	path := kids + "/Shared.mkv"
	var fileID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_files (media_folder_id, content_id, file_path, identity_json)
		VALUES ($1,$2,$3,'{"pending_departure":{"key":"old","version":1,"root":"old","scan_id":"old"},"pending_provider_check":true}')
		RETURNING id`, parent, shared, path).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	batchEquivExec(t, pool, `INSERT INTO downloaded_subtitles (media_file_id, provider, language, format, s3_key)
		VALUES ($1,'test','en','srt',$2)`, fileID, prefix+".srt")
	neighbor := kids + "-4K/Shared.mkv"
	onlyParent := root + "/Unique.mkv"
	ignored := kids + "/Ignored.mkv"
	batchEquivExec(t, pool, `INSERT INTO media_files (media_folder_id, content_id, file_path, edition_key)
		VALUES ($1,$2,$3,'extended'), ($1,$4,$5,''), ($1,$2,$6,'ignored')`, parent, shared, neighbor, unique, onlyParent, ignored)
	var missingID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_files (media_folder_id, content_id, file_path, missing_since)
		VALUES ($1,$2,$3,NOW()) RETURNING id`, parent, shared, kids+"/Offline.mkv").Scan(&missingID); err != nil {
		t.Fatal(err)
	}

	var unreadableID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_files (media_folder_id, content_id, file_path)
		VALUES ($1,$2,$3) RETURNING id`, parent, shared, kids+"/Unavailable/Movie.mkv").Scan(&unreadableID); err != nil {
		t.Fatal(err)
	}

	// Both libraries list the series, but the child lists only one of its
	// episodes. Its unreadable rules may be what excludes the other, which a
	// two-episode file would bring along.
	show := prefix + "-show"
	batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1,'series',$1,'released','{}')`, show)
	batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1,$2), ($1,$3)`, show, parent, child)
	batchEquivExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		VALUES ($1 || '-listed',$1,1,1,'One'), ($1 || '-unlisted',$1,1,2,'Two')`, show)
	batchEquivExec(t, pool, `INSERT INTO episode_libraries (episode_id, media_folder_id)
		VALUES ($1 || '-listed',$2), ($1 || '-unlisted',$2), ($1 || '-listed',$3)`, show, parent, child)
	batchEquivExec(t, pool, `INSERT INTO media_files (media_folder_id, content_id, episode_id, file_path)
		SELECT $2, $1, $1 || e, $3 || '/Unavailable/' || e || '.mkv' FROM unnest(ARRAY['-listed','-unlisted']) e`, show, parent, kids)
	batchEquivExec(t, pool, `INSERT INTO media_files (media_folder_id, content_id, episode_id, file_path, multi_episode_start, multi_episode_end)
		VALUES ($2, $1, $1 || '-listed', $3 || '/Unavailable/both.mkv', 1, 2)`, show, parent, kids)

	// Hold the destination path until cleanup has read the old rules and
	// is waiting on the path. Folder edits replace even unchanged paths.
	edit, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = edit.Rollback(context.Background()) }()
	if replacePath {
		if _, err := edit.Exec(ctx, `DELETE FROM media_folder_paths WHERE media_folder_id = $1`, child); err != nil {
			t.Fatal(err)
		}
		if _, err := edit.Exec(ctx, `INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1,$2)`, child, kids); err != nil {
			t.Fatal(err)
		}
	} else if _, err := edit.Exec(ctx, `SELECT 1 FROM media_folder_paths WHERE media_folder_id = $1 FOR UPDATE`, child); err != nil {
		t.Fatal(err)
	}
	var stats *DeleteFolderStats
	done := make(chan error, 1)
	go func() {
		var deleteErr error
		stats, deleteErr = NewFolderRepository(pool).DeleteWithStats(ctx, parent, nil)
		done <- deleteErr
	}()
	waitForLockWaiter(t, pool, edit.Conn().PgConn().PID())
	if err := os.WriteFile(kids+"/.ignore", []byte("Ignored.mkv\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !replacePath {
		// A scan of the surviving library keeps writing its rows. Cleanup must
		// outwait more holders than the library changes it tolerates.
		for range 3 {
			edit = queueNextHolder(t, pool, edit, child)
			waitForLockWaiter(t, pool, edit.Conn().PgConn().PID())
		}
	}
	if err := edit.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if stats.MediaFiles != 5 || stats.MediaItemLinks != 3 || stats.OrphanedItems != 1 {
		t.Errorf("deleted %d files, %d links and %d items, want 5, 3 and 1", stats.MediaFiles, stats.MediaItemLinks, stats.OrphanedItems)
	}
	var kept bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM media_files mf
		JOIN media_item_libraries mil USING (content_id, media_folder_id)
		JOIN downloaded_subtitles ds ON ds.media_file_id = mf.id
		WHERE mf.id = $1 AND mf.media_folder_id = $2 AND mf.content_id = $3
		  AND mf.file_path = $4 AND mf.missing_since IS NULL AND ds.s3_key = $5
	)`, fileID, child, shared, path, prefix+".srt").Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if !kept {
		t.Errorf("library %d lost shared file %d, its movie membership or its downloaded subtitle", child, fileID)
	}
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_files
		WHERE id = $1 AND identity_json = '{"pending_provider_check":true}'::jsonb)`, fileID).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if !kept {
		t.Error("expected only the source library's pending departure to be retired")
	}
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_files
		WHERE id = $1 AND media_folder_id = $2 AND missing_since IS NULL)`, unreadableID, child).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if !kept {
		t.Error("file with unreadable rules must keep its ID and stay listed")
	}
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_files
		WHERE id = $1 AND media_folder_id = $2 AND missing_since IS NOT NULL)`, missingID, child).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if !kept {
		t.Error("temporarily missing file lost its row or missing state")
	}
	var episodes []string
	if err := pool.QueryRow(ctx, `SELECT array_agg(episode_id) FROM episode_libraries
		WHERE media_folder_id = $1`, child).Scan(&episodes); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(episodes, []string{show + "-listed"}) {
		t.Errorf("child library lists episodes %v, want only the one it listed before", episodes)
	}
	var files, titles int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM media_files WHERE file_path IN ($1,$2,$4)),
		(SELECT count(*) FROM media_items WHERE content_id = $3)`, neighbor, onlyParent, unique, ignored).Scan(&files, &titles); err != nil {
		t.Fatal(err)
	}
	if files != 0 || titles != 0 {
		t.Errorf("kept %d excluded files and %d parent-only titles, want neither", files, titles)
	}
}

// queueNextHolder lines up another transaction for the library's path behind the
// waiting cleanup, then releases holder. Cleanup gets the path once, lets go to
// read the rules again, and finds it held by the returned transaction.
func queueNextHolder(t *testing.T, pool *pgxpool.Pool, holder pgx.Tx, library int) pgx.Tx {
	t.Helper()
	ctx := t.Context()
	next, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = next.Rollback(context.Background()) })
	cleanup := waitForLockWaiter(t, pool, holder.Conn().PgConn().PID())
	held := make(chan error, 1)
	go func() {
		_, err := next.Exec(ctx, `SELECT 1 FROM media_folder_paths WHERE media_folder_id = $1 FOR UPDATE`, library)
		held <- err
	}()
	waitForLockWaiter(t, pool, cleanup)
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-held; err != nil {
		t.Fatal(err)
	}
	return next
}

// seedLibrariesWithOneItemEach creates three movie libraries named after prefix,
// each holding one item, and removes them and any collection using the prefix
// as its slug when the test ends.
func seedLibrariesWithOneItemEach(t *testing.T, pool *pgxpool.Pool, prefix string) ([]int, []string) {
	t.Helper()
	ctx := t.Context()
	libraries := make([]int, 3)
	items := make([]string, 3)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM library_collections WHERE slug LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = ANY($1)`, libraries)
	})
	for i := range libraries {
		items[i] = fmt.Sprintf("%s-item-%d", prefix, i)
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, fmt.Sprintf("%s-%d", prefix, i)).Scan(&libraries[i]); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title,status,genres) VALUES($1,'movie',$1,'released','{}')`, items[i]); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, items[i], libraries[i]); err != nil {
			t.Fatal(err)
		}
	}
	return libraries, items
}

// A play can name the movie itself or an episode that cascades with its series.
// Each kind of playback record must protect the title on its own.
func TestCleanupKeepsPlaybackTitlesDB(t *testing.T) {
	pool := newTestPool(t)
	for _, mode := range []string{"scan", "delete library"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			prefix := fmt.Sprintf("playback-cleanup-%d", time.Now().UnixNano())
			var folder, user int
			if err := pool.QueryRow(ctx, `INSERT INTO users(username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&user); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				batchEquivExec(t, pool, `DELETE FROM users WHERE id=$1`, user)
				batchEquivExec(t, pool, `DELETE FROM media_files WHERE media_folder_id=$1`, folder)
				batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
				batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id=$1`, folder)
			})
			if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES ('mixed',$1) RETURNING id`, prefix).Scan(&folder); err != nil {
				t.Fatal(err)
			}
			admin, watched, series, unused := prefix+"-admin", prefix+"-watched", prefix+"-series", prefix+"-unused"
			episode := prefix + "-episode"
			ids := []string{admin, watched, series, unused}
			batchEquivExec(t, pool, `INSERT INTO media_items(content_id,type,title,status)
				SELECT id, CASE WHEN id=$2 THEN 'series' ELSE 'movie' END, id, 'released' FROM unnest($1::text[]) id`, ids, series)
			batchEquivExec(t, pool, `INSERT INTO media_item_libraries(content_id,media_folder_id) SELECT unnest($1::text[]), $2`, ids, folder)
			batchEquivExec(t, pool, `INSERT INTO media_files(content_id,media_folder_id,file_path,missing_since)
				SELECT id, $2, '/' || id || '.mkv', now()-interval '2 days' FROM unnest($1::text[]) id`, ids, folder)
			batchEquivExec(t, pool, `INSERT INTO episodes(content_id,series_id,season_number,episode_number,still_path) VALUES ($1,$2,1,1,'')`, episode, series)
			batchEquivExec(t, pool, `INSERT INTO admin_playback_history(session_id,user_id,profile_id,media_item_id,media_file_id,started_at,ended_at,play_method)
				VALUES ($1,$2,'p',$1,1,now(),now(),'direct')`, admin, user)
			batchEquivExec(t, pool, `INSERT INTO user_watch_history(id,user_id,profile_id,media_item_id) VALUES ($1,$2,'p',$1)`, watched, user)
			batchEquivExec(t, pool, `INSERT INTO user_watch_progress(user_id,profile_id,media_item_id,position_seconds) VALUES ($1,'p',$2,30)`, user, episode)

			if mode == "scan" {
				repo := NewLibraryItemRepository(pool).WithRemovalGrace(24 * time.Hour)
				if _, _, _, err := repo.ReconcileFolderMembership(ctx, folder, nil); err != nil {
					t.Fatal(err)
				}
			} else if err := NewFolderRepository(pool).Delete(ctx, folder); err != nil {
				t.Fatal(err)
			}

			var titles []string
			var memberships, episodes int
			if err := pool.QueryRow(ctx, `SELECT array_agg(title ORDER BY title),
				(SELECT count(*) FROM media_item_libraries WHERE media_folder_id=$2),
				(SELECT count(*) FROM episodes WHERE content_id=$3)
				FROM media_items WHERE content_id=ANY($1)`, ids, folder, episode).Scan(&titles, &memberships, &episodes); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(titles, []string{admin, series, watched}) || memberships != 0 || episodes != 1 {
				t.Fatalf("titles %v, memberships %d, episodes %d; want only playback titles, no memberships and one episode", titles, memberships, episodes)
			}
		})
	}
}
