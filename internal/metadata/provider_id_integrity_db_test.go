package metadata

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// beginMergeTestTx opens a transaction on SILO_TEST_DATABASE_URL that rolls
// back when the test ends, and seeds a movie source and canonical item.
func beginMergeTestTx(t *testing.T) (tx pgx.Tx, source, canonical string) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	tx, err = conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	suffix := uuid.NewString()
	source, canonical = "merge-test-source-"+suffix, "merge-test-canonical-"+suffix
	if _, err := tx.Exec(t.Context(), `INSERT INTO media_items(content_id,type,title,status) VALUES ($1,'movie','Source','pending'), ($2,'movie','Canonical','pending')`, source, canonical); err != nil {
		t.Fatal(err)
	}
	return tx, source, canonical
}

// A notification mute follows its series through a merge: a profile that
// muted both keeps one mute with the earlier time, and a profile that muted
// only the source is muted on the canonical item.
func TestCanonicalizeMediaItemReferencesMergesNotificationMutesPostgres(t *testing.T) {
	tx, source, canonical := beginMergeTestTx(t)
	var userID int
	if err := tx.QueryRow(t.Context(), `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "merge-test-"+uuid.NewString()).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	early := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	late := early.Add(24 * time.Hour)
	if _, err := tx.Exec(t.Context(), `
		INSERT INTO profile_series_notification_mutes (user_id, profile_id, series_id, muted_at)
		VALUES ($1, 'both', $2, $4), ($1, 'both', $3, $5), ($1, 'source-only', $2, $5)`,
		userID, source, canonical, early, late); err != nil {
		t.Fatal(err)
	}

	if err := canonicalizeMediaItemReferencesTx(t.Context(), tx, source, canonical); err != nil {
		t.Fatalf("merge: %v", err)
	}

	rows, err := tx.Query(t.Context(), `
		SELECT profile_id, series_id, muted_at FROM profile_series_notification_mutes
		WHERE user_id = $1 ORDER BY profile_id`, userID)
	if err != nil {
		t.Fatal(err)
	}
	type mute struct {
		profile, series string
		at              time.Time
	}
	got, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (mute, error) {
		var m mute
		err := row.Scan(&m.profile, &m.series, &m.at)
		m.at = m.at.UTC()
		return m, err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []mute{{"both", canonical, early}, {"source-only", canonical, late}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mutes after merge:\n got %+v\nwant %+v", got, want)
	}
}

// A stop can still arrive for the old ID while a provider merge is in
// progress. The source's removal must follow that session without hiding
// an unrelated play on the canonical item. Three full provider merges on
// separate connections can take over a second on a remote database.
func TestCanonicalizePreservesHistoryRemovalPostgres(t *testing.T) {
	t.Run("choose owner", func(t *testing.T) { testProviderMergeStop(t, true) })
	t.Run("known owner", func(t *testing.T) { testProviderMergeStop(t, false) })
	t.Run("during removal", testProviderMergeRemoval)
}

func seedProviderMergeHistory(t *testing.T, stop *pgxpool.Pool) (string, string, int) {
	t.Helper()
	ctx := t.Context()
	source, canonical := "source-"+uuid.NewString(), "canonical-"+uuid.NewString()
	var userID int
	if err := stop.QueryRow(ctx, `INSERT INTO users(username, role) VALUES ($1, 'user') RETURNING id`, source).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = stop.Exec(context.Background(), `DELETE FROM admin_playback_history WHERE user_id = $1`, userID)
		_, _ = stop.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
		_, _ = stop.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN ($1, $2)`, source, canonical)
	})
	if _, err := stop.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, created_at)
		VALUES ($1, 'movie', 'Source', 'pending', now()), ($2, 'movie', 'Canonical', 'pending', now() - interval '1 day')`, source, canonical); err != nil {
		t.Fatal(err)
	}
	return source, canonical, userID
}

func testProviderMergeStop(t *testing.T, chooseOwner bool) {
	ctx := t.Context()
	stop := chainBuiltinTestPool(t)
	source, canonical, userID := seedProviderMergeHistory(t, stop)
	if _, err := stop.Exec(ctx, `
		INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before)
		VALUES ($1, 'viewer', $2, now())`, userID, source); err != nil {
		t.Fatal(err)
	}
	record := func(item string, file int) {
		t.Helper()
		if _, err := stop.Exec(ctx, `
			INSERT INTO admin_playback_history (session_id, user_id, profile_id, media_item_id, media_file_id, play_method, started_at, ended_at)
			VALUES ($2, $1, 'viewer', $2, $3, 'direct_play', now() - interval '1 hour', now())`, userID, item, file); err != nil {
			t.Fatal(err)
		}
	}
	record(canonical, 2)
	// Commit on another connection just before the merge deletes the source.
	merge := smallPool(t, 1, queryHook(func(sql string, _ []any) {
		if strings.Contains(sql, "DELETE FROM media_items") {
			record(source, 1)
		}
	}))
	// The merge needs a fresh snapshot even if the server default pins one.
	if _, err := merge.Exec(ctx, `SET default_transaction_isolation = 'repeatable read'`); err != nil {
		t.Fatal(err)
	}
	mergeItems := canonicalizeProviderIDDuplicateInto
	if chooseOwner {
		mergeItems = canonicalizeProviderIDDuplicate
	}
	if _, err := mergeItems(ctx, merge, nil, source, canonical, false, conflictMerge{}); err != nil {
		t.Fatal(err)
	}
	var total int
	var correct bool
	if err := stop.QueryRow(ctx, `
		SELECT count(*), bool_and(history_removed = (session_id = $2))
		FROM admin_playback_history WHERE media_item_id = $1`, canonical, source).Scan(&total, &correct); err != nil {
		t.Fatal(err)
	}
	if total != 2 || !correct {
		t.Errorf("got %d plays, removal preserved %v; want both and only the source play removed", total, correct)
	}
}

// A removal holds the session while it deletes the profile's history.
// Let the merge reach that session before the delete can run.
func testProviderMergeRemoval(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool := chainBuiltinTestPool(t)
	source, canonical, userID := seedProviderMergeHistory(t, pool)
	if _, err := pool.Exec(ctx, `
		WITH play AS (
			INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at)
			VALUES ($1, $2, 'viewer', $1, now() - interval '1 hour')
		)
		INSERT INTO admin_playback_history (session_id, user_id, profile_id, media_item_id, media_file_id, play_method, started_at, ended_at)
		VALUES ($1, $2, 'viewer', $1, 1, 'direct_play', now() - interval '1 hour', now())`, source, userID); err != nil {
		t.Fatal(err)
	}
	merged := make(chan error, 1)
	remove := smallPool(t, 1, queryHook(func(sql string, _ []any) {
		if !strings.Contains(sql, "DELETE FROM user_watch_history") {
			return
		}
		go func() {
			_, err := canonicalizeProviderIDDuplicateInto(ctx, pool, nil, source, canonical, false, conflictMerge{})
			merged <- err
		}()
		waitForMediaItemLockWait(t, pool, merged)
	}))
	store, err := pgstore.NewPostgresProvider(remove).ForUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveHistoryItems(ctx, "viewer", []string{source}, time.Now()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-merged:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var removed bool
	if err := pool.QueryRow(ctx, `SELECT history_removed FROM admin_playback_history WHERE session_id = $1 AND media_item_id = $2`, source, canonical).Scan(&removed); err != nil || !removed {
		t.Fatalf("moved session removed = %v, %v, want true", removed, err)
	}
}

// A drift repair of an item waits for an admin's ID edit holding that item, and
// then leaves the edited ID alone instead of writing back the ID it read before
// the edit.
func TestProviderIDDriftRepairWaitsForItemEditPostgres(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	suffix := uuid.NewString()
	contentID, tmdbID := "drift-repair-edit-"+suffix, "drift-"+suffix
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, genres, status, tmdb_id)
		VALUES ($1, 'movie', 'Drift Repair', '{}'::text[], 'matched', $2)`, contentID, tmdbID); err != nil {
		t.Fatalf("seed item: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
		VALUES ($1, 'movie', 'tmdb', $2)`, contentID, "stale-"+tmdbID); err != nil {
		t.Fatalf("seed durable id: %v", err)
	}

	// The edit locks the item as lockCuratedProviderIDs does.
	edit, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin edit: %v", err)
	}
	defer edit.Rollback(ctx) //nolint:errcheck // a no-op once the edit commits
	if _, err := edit.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE`, contentID); err != nil {
		t.Fatalf("lock item: %v", err)
	}
	row := providerIDDriftRow{ContentID: contentID, ItemType: "movie", Status: "matched", TMDBID: tmdbID}
	repaired := make(chan error, 1)
	go func() {
		wrote, err := NewProviderIDIntegrityRepairer(pool).insertProviderIDsForDriftRow(ctx, row, providerEntriesFromDrift(row))
		if err == nil && wrote {
			err = errors.New("repair wrote provider ids read before the edit")
		}
		repaired <- err
	}()
	waitForMediaItemLockWait(t, pool, repaired)
	editedID := "edited-" + tmdbID
	if _, err := edit.Exec(ctx, `UPDATE media_items SET tmdb_id = $2 WHERE content_id = $1`, contentID, editedID); err != nil {
		t.Fatalf("edit column: %v", err)
	}
	if _, err := edit.Exec(ctx, `
		UPDATE media_item_provider_ids SET provider_id = $2
		WHERE content_id = $1 AND provider = 'tmdb'`, contentID, editedID); err != nil {
		t.Fatalf("edit durable id: %v", err)
	}
	if err := edit.Commit(ctx); err != nil {
		t.Fatalf("commit edit: %v", err)
	}
	if err := <-repaired; err != nil {
		t.Fatalf("repair: %v", err)
	}
	var durable string
	if err := pool.QueryRow(ctx, `
		SELECT provider_id FROM media_item_provider_ids
		WHERE content_id = $1 AND provider = 'tmdb'`, contentID).Scan(&durable); err != nil {
		t.Fatalf("read durable id: %v", err)
	}
	if durable != editedID {
		t.Fatalf("durable tmdb = %q, want the edited %q", durable, editedID)
	}
}

// A repair that moves an ID off a provisional owner leaves the owner alone
// when an edit it waited for took the ID off the owner.
func TestProviderIDDriftRepairSkipsChangedOwnerPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	suffix := uuid.NewString()
	contentID, owner := "drift-repair-item-"+suffix, "drift-repair-owner-"+suffix
	tmdbID, editedID := "drift-"+suffix, "edited-"+suffix
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{contentID, owner})
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, genres, status, tmdb_id)
		VALUES ($1, 'movie', 'Drift Repair', '{}'::text[], 'matched', $3),
			($2, 'movie', 'Provisional Owner', '{}'::text[], 'pending', $3)`,
		contentID, owner, tmdbID); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
		VALUES ($1, 'movie', 'tmdb', $2)`, owner, tmdbID); err != nil {
		t.Fatalf("seed durable id: %v", err)
	}

	// An admin's edit holds the owner while it moves the owner to another ID.
	edit, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin edit: %v", err)
	}
	defer edit.Rollback(ctx) //nolint:errcheck // a no-op once the edit commits
	if _, err := edit.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE`, owner); err != nil {
		t.Fatalf("lock owner: %v", err)
	}
	row := providerIDDriftRow{ContentID: contentID, ItemType: "movie", Status: "matched", TMDBID: tmdbID}
	repaired := make(chan error, 1)
	go func() {
		moved, err := NewProviderIDIntegrityRepairer(pool).moveProvisionalProviderClaim(ctx, owner, row, providerEntriesFromDrift(row))
		if err == nil && moved {
			err = errors.New("repair moved an ID the owner no longer holds")
		}
		repaired <- err
	}()
	waitForMediaItemLockWait(t, pool, repaired)
	if _, err := edit.Exec(ctx, `UPDATE media_items SET tmdb_id = $2 WHERE content_id = $1`, owner, editedID); err != nil {
		t.Fatalf("edit column: %v", err)
	}
	if _, err := edit.Exec(ctx, `
		UPDATE media_item_provider_ids SET provider_id = $2
		WHERE content_id = $1 AND provider = 'tmdb'`, owner, editedID); err != nil {
		t.Fatalf("edit durable id: %v", err)
	}
	if err := edit.Commit(ctx); err != nil {
		t.Fatalf("commit edit: %v", err)
	}
	if err := <-repaired; err != nil {
		t.Fatalf("repair: %v", err)
	}
	var durable string
	if err := pool.QueryRow(ctx, `
		SELECT provider_id FROM media_item_provider_ids
		WHERE content_id = $1 AND provider = 'tmdb'`, owner).Scan(&durable); err != nil {
		t.Fatalf("read owner durable id: %v", err)
	}
	if durable != editedID {
		t.Fatalf("owner durable tmdb = %q, want the edited %q", durable, editedID)
	}
}

// waitForMediaItemLockWait returns once another session of this database
// waits on a lock in a statement on the media_item tables, and fails if done
// reports first.
func waitForMediaItemLockWait(t *testing.T, pool *pgxpool.Pool, done <-chan error) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		var waiting bool
		if err := pool.QueryRow(context.Background(), `
			SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND datname = current_database()
			  AND pid <> pg_backend_pid() AND strpos(query, 'media_item') > 0)`).Scan(&waiting); err != nil {
			t.Fatalf("read lock waits: %v", err)
		}
		if waiting {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("finished without waiting on a lock: %v", err)
		case <-deadline:
			t.Fatal("never waited on a lock")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// A merge keeps the track language a profile chose last, on whichever of the
// two series that was.
func TestCanonicalizeMediaItemReferencesKeepsNewestPreferencePostgres(t *testing.T) {
	tx, source, canonical := beginMergeTestTx(t)
	var userID int
	if err := tx.QueryRow(t.Context(), `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "merge-test-"+uuid.NewString()).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `
		INSERT INTO user_audio_preferences (user_id, profile_id, series_id, audio_language, updated_at)
		VALUES ($1, 'source', $2, 'newest', now()), ($1, 'source', $3, 'older', now() - interval '1 day'),
		       ($1, 'canonical', $3, 'newest', now()), ($1, 'canonical', $2, 'older', now() - interval '1 day')`,
		userID, source, canonical); err != nil {
		t.Fatal(err)
	}
	if err := canonicalizeMediaItemReferencesTx(t.Context(), tx, source, canonical); err != nil {
		t.Fatalf("merge: %v", err)
	}
	var kept []string
	if err := tx.QueryRow(t.Context(), `SELECT array_agg(audio_language) FROM user_audio_preferences WHERE user_id = $1`, userID).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(kept, []string{"newest", "newest"}) {
		t.Errorf("languages after the merge = %q, want the newest of each profile", kept)
	}
}
