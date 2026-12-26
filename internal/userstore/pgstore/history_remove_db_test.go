package pgstore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// TestPostgresRemoveHistoryItemsDeletesTheirPlaysDB checks the rows a removal
// deletes, not only what the history listing shows: the listing hides plays
// behind the removal cutoff whether or not they were deleted. Removing a show's
// episodes deletes every stored play of them for that profile (#2997), and
// leaves other titles and other profiles alone. Removing an ebook keeps its
// reading position but hides it, even one a fast device clock dated ahead.
func TestPostgresRemoveHistoryItemsDeletesTheirPlaysDB(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	userID := seedTestUser(t, pool, "remove-history")
	t.Cleanup(func() {
		cleanup := context.Background()
		for _, table := range []string{"user_watch_history", "user_history_hidden_items", "user_watch_progress", "user_profiles"} {
			_, _ = pool.Exec(cleanup, `DELETE FROM `+table+` WHERE user_id = $1`, userID)
		}
	})
	store := newStore(pool, userID)
	for _, id := range []string{"p1", "p2"} {
		if err := store.CreateProfile(ctx, userstore.Profile{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}

	const episodes = 20
	watched := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	removed := make([]string, 0, episodes)
	add := func(id, profile, item string, at time.Time) {
		t.Helper()
		if err := store.AddHistory(ctx, userstore.WatchHistoryEntry{ID: id, ProfileID: profile, MediaItemID: item, WatchedAt: at.Format(time.RFC3339)}); err != nil {
			t.Fatal(err)
		}
	}
	for n := range episodes {
		item := fmt.Sprintf("show-ep%04d", n)
		removed = append(removed, item)
		if n%2 == 0 {
			add("p1-"+item, "p1", item, watched.Add(time.Duration(n)*time.Minute))
		}
	}
	add("p1-rewatch", "p1", "show-ep0000", watched.Add(48*time.Hour))
	add("p1-other", "p1", "other-title", watched)
	add("p2-ep0000", "p2", "show-ep0000", watched)

	removedAt := watched.Add(24 * time.Hour)
	book := fmt.Sprintf("ebook:remove-history-%d", userID)
	var folderID, fileID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('ebooks', $1) RETURNING id`, book).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $1`, book)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'ebook', 'Book')`, book); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_files (media_folder_id, file_path, content_id) VALUES ($1, $2, $3) RETURNING id`,
		folderID, "/fixture/"+book+".epub", book).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress, updated_at)
		VALUES ($1, 'p1', $2, $3, 'loc', 0.5, $4)`, userID, book, fileID, removedAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	removed = append(removed, book)

	if err := store.RemoveHistoryItems(ctx, "p1", removed, removedAt); err != nil {
		t.Fatalf("RemoveHistoryItems: %v", err)
	}
	var bookHidden bool
	if err := pool.QueryRow(ctx, `SELECT e.updated_at <= h.hidden_before
		FROM ebook_reader_progress e
		JOIN user_history_hidden_items h ON h.user_id = e.user_id AND h.profile_id = e.profile_id AND h.media_item_id = e.content_id
		WHERE e.user_id = $1 AND e.content_id = $2`, userID, book).Scan(&bookHidden); err != nil {
		t.Fatal(err)
	}
	if !bookHidden {
		t.Error("the removed ebook's reading position is dated after the cutoff, so it still shows")
	}
	count := func(profile, item string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM user_watch_history WHERE user_id = $1 AND profile_id = $2 AND media_item_id LIKE $3`,
			userID, profile, item).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count("p1", "show-ep%"); n != 0 {
		t.Errorf("%d plays of the removed episodes are still stored, want 0", n)
	}
	if n := count("p1", "other-title"); n != 1 {
		t.Errorf("plays of another title = %d, want 1", n)
	}
	if n := count("p2", "show-ep%"); n != 1 {
		t.Errorf("another profile's plays = %d, want 1", n)
	}
}

// A profile's personal plays and party rows commit together. A failed write
// to either side must leave both intact. Clearing a play preserves a newer
// bookmark and everyone else's copy, even on the same login.
func TestPartyHistoryAndProfileRemovalDB(t *testing.T) {
	pool, uid := newConstraintTestUser(t)
	ctx := t.Context()
	store := newStore(pool, uid)
	at := time.Now().UTC().Truncate(time.Microsecond)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, profile := range []string{"host", "other"} {
		if err := store.CreateProfile(ctx, userstore.Profile{ID: profile, Name: profile}); err != nil {
			t.Fatal(err)
		}
		if err := store.AddHistory(ctx, userstore.WatchHistoryEntry{ID: "play-" + profile, ProfileID: profile, MediaItemID: "a", WatchedAt: at.Add(-time.Minute).Format(time.RFC3339)}); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO watch_party_host_options(user_id,profile_id) VALUES($1,$2)`, uid, profile)
		exec(`INSERT INTO watch_together_dismissals(user_id,profile_id,content_id,hidden_at) VALUES($1,$2,'a',$3)`, uid, profile, at)
		exec(`INSERT INTO watch_together_history(user_id,profile_id,unit_id,group_key,content_id,file_id,duration_seconds,position_seconds,completed,updated_at)
			VALUES($1,$2,'a','earlier','a',2,90,40,false,$3),($1,$2,'a','later','a',2,90,50,false,$4)`, uid, profile, at, at.Add(time.Second))
	}
	check := func(profile string, plays, bookmarks, dismissals, options int) {
		t.Helper()
		var got [4]int
		err := pool.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM user_watch_history WHERE user_id=$1 AND profile_id=$2),
			(SELECT count(*) FROM watch_together_history WHERE user_id=$1 AND profile_id=$2),
			(SELECT count(*) FROM watch_together_dismissals WHERE user_id=$1 AND profile_id=$2),
			(SELECT count(*) FROM watch_party_host_options WHERE user_id=$1 AND profile_id=$2)`, uid, profile).Scan(&got[0], &got[1], &got[2], &got[3])
		if err != nil || got != [4]int{plays, bookmarks, dismissals, options} {
			t.Fatalf("%s rows = %v, %v", profile, got, err)
		}
	}
	// Fail only this account and profile, without altering any other test's rows.
	name := fmt.Sprintf("reject_party_%d", uid)
	exec(fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture party cleanup failed'; END $$`, name))
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP FUNCTION IF EXISTS "+name+"() CASCADE") })
	exec(fmt.Sprintf(`CREATE TRIGGER %s BEFORE DELETE ON watch_together_history FOR EACH ROW WHEN (OLD.user_id=%d AND OLD.profile_id='host') EXECUTE FUNCTION %s()`, name, uid, name))
	if err := store.RemoveHistoryItems(ctx, "host", []string{"a"}, at); err == nil {
		t.Error("reported success despite a failed bookmark delete")
	}
	check("host", 1, 2, 1, 1)
	exec("DROP FUNCTION " + name + "() CASCADE")
	if err := store.RemoveHistoryItems(ctx, "host", []string{"a"}, at); err != nil {
		t.Fatal(err)
	}
	check("host", 0, 1, 0, 1)
	if _, err := store.DeleteProfile(ctx, "host"); err != nil {
		t.Fatal(err)
	}
	check("host", 0, 0, 0, 0)
	check("other", 1, 2, 1, 1)
}
