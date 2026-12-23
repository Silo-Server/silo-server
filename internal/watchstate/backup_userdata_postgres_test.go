package watchstate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/backup/userdata"
)

// sameItems maps every content id to itself.
type sameItems struct{}

func (sameItems) Resolve(_ context.Context, id string) (string, bool, error) { return id, true, nil }

// capItems maps "twin-X" to the item X, as a backup listing one item under
// two ids, holds no "gone-" item, and maps every other id to itself.
type capItems struct{}

func (capItems) Resolve(_ context.Context, id string) (string, bool, error) {
	return strings.TrimPrefix(id, "twin-"), !strings.HasPrefix(id, "gone-"), nil
}

func backupTestProfile(t *testing.T) (*pgxpool.Pool, userdata.Owner) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	name := "wsbk-" + hex.EncodeToString(b)
	var userID int
	if err := pool.QueryRow(t.Context(), `INSERT INTO users (username, email, password_hash, role, permissions) VALUES ($1::text, $1::text || '@example.test', 'h', 'user', '{}') RETURNING id`, name).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	if _, err := pool.Exec(t.Context(), `INSERT INTO user_profiles (id, user_id, name, is_primary) VALUES ($1, $2, 'Main', true)`, name, userID); err != nil {
		t.Fatal(err)
	}
	return pool, userdata.Owner{UserID: userID, ProfileID: name}
}

func importWatch(t *testing.T, pool *pgxpool.Pool, owner userdata.Owner, doc watchHistoryDocument) userdata.Result {
	t.Helper()
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	res, err := BackupData{}.Import(t.Context(), tx, userdata.Target{Owner: owner, Items: sameItems{}, Now: time.Now()}, data)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	return res
}

func at(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

var negInfinity = pgtype.Timestamptz{Valid: true, InfinityModifier: pgtype.NegativeInfinity}

// TestHistoryHideMergeDB: a history hide's two cutoffs merge independently,
// as marking watched and unwatched raises them. An equal hidden_before does
// not stop a later removed_before, a legacy NULL removed_before counts as
// its hidden_before, -infinity ("nothing removed") round-trips, and a merge
// that advances neither cutoff changes nothing.
func TestHistoryHideMergeDB(t *testing.T) {
	pool, owner := backupTestProfile(t)
	ctx := t.Context()
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	seed := func(item string, hidden time.Time, removed any) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before, removed_before, updated_at)
			VALUES ($1, $2, $3, $4, $5, $4)`, owner.UserID, owner.ProfileID, item, hidden, removed); err != nil {
			t.Fatal(err)
		}
	}
	read := func(item string) (hidden, removed pgtype.Timestamptz) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT hidden_before, removed_before FROM user_history_hidden_items WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`,
			owner.UserID, owner.ProfileID, item).Scan(&hidden, &removed); err != nil {
			t.Fatal(err)
		}
		return hidden, removed
	}
	seed("equal", base, negInfinity)
	seed("legacy", base, nil)
	seed("legacy-later", base, nil)
	res := importWatch(t, pool, owner, watchHistoryDocument{Hidden: []watchHiddenEntry{
		{Item: "equal", HiddenBefore: at(base), RemovedBefore: at(base.Add(time.Hour)), UpdatedAt: base},
		{Item: "legacy", HiddenBefore: at(base.Add(-time.Hour)), RemovedBefore: at(base.Add(-time.Hour)), UpdatedAt: base},
		{Item: "legacy-later", HiddenBefore: at(base.Add(-time.Hour)), RemovedBefore: at(base.Add(2 * time.Hour)), UpdatedAt: base},
		{Item: "new-unmarked", HiddenBefore: at(base), RemovedBefore: negInfinity, UpdatedAt: base},
	}})
	if res.Updated != 2 || res.Unchanged != 1 || res.Added != 1 {
		t.Fatalf("merge = %+v, want 2 updated, 1 unchanged, 1 added", res)
	}
	if hidden, removed := read("equal"); !hidden.Time.Equal(base) || !removed.Time.Equal(base.Add(time.Hour)) {
		t.Fatalf("equal hidden_before blocked the later removed_before: %v %v", hidden, removed)
	}
	if hidden, removed := read("legacy"); !hidden.Time.Equal(base) || removed.Valid {
		t.Fatalf("an older hide changed a legacy row: %v %v", hidden, removed)
	}
	if hidden, removed := read("legacy-later"); !hidden.Time.Equal(base) || !removed.Time.Equal(base.Add(2*time.Hour)) {
		t.Fatalf("a later removed_before over a legacy NULL: %v %v", hidden, removed)
	}
	if _, removed := read("new-unmarked"); removed.InfinityModifier != pgtype.NegativeInfinity {
		t.Fatalf("-infinity did not round-trip: %v", removed)
	}
	if again := importWatch(t, pool, owner, watchHistoryDocument{Hidden: []watchHiddenEntry{
		{Item: "equal", HiddenBefore: at(base), RemovedBefore: at(base.Add(time.Hour)), UpdatedAt: base},
		{Item: "new-unmarked", HiddenBefore: at(base), RemovedBefore: negInfinity, UpdatedAt: base},
	}}); again.Changed() {
		t.Fatalf("merging the same hides again = %+v", again)
	}
}

// TestProgressMergeKeepsHeartbeatDB: a playback heartbeat that commits while
// a restore merges the same item's progress is newer and is kept; the
// restore's older row does not overwrite it.
func TestProgressMergeKeepsHeartbeatDB(t *testing.T) {
	pool, owner := backupTestProfile(t)
	ctx := t.Context()
	item := "hb-" + owner.ProfileID
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, updated_at) VALUES ($1, $2, $3, 10, 100, $4)`,
		owner.UserID, owner.ProfileID, item, old); err != nil {
		t.Fatal(err)
	}
	heartbeat, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = heartbeat.Rollback(ctx) }()
	if _, err := heartbeat.Exec(ctx, `UPDATE user_watch_progress SET position_seconds = 90, updated_at = $4 WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`,
		owner.UserID, owner.ProfileID, item, old.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	restore, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restore.Rollback(ctx) }()
	var pid int
	if err := restore.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(watchHistoryDocument{Progress: []watchProgressEntry{{Item: item, Position: 50, Duration: 100, UpdatedAt: old.Add(time.Hour)}}})
	done := make(chan userdata.Result, 1)
	errs := make(chan error, 1)
	go func() {
		res, err := BackupData{}.Import(ctx, restore, userdata.Target{Owner: owner, Items: sameItems{}, Now: time.Now()}, data)
		if err != nil {
			errs <- err
			return
		}
		done <- res
	}()
	// Wait until the restore's merge waits on the heartbeat's row lock.
	for deadline := time.Now().Add(10 * time.Second); ; {
		var waiting bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE pid = $1 AND NOT granted)`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the restore never waited on the heartbeat")
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // polls pg_locks, the observable state, between checks
	}
	if err := heartbeat.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errs:
		t.Fatal(err)
	case res := <-done:
		if res.Changed() || res.Unchanged != 1 {
			t.Fatalf("merge over a newer heartbeat = %+v, want unchanged", res)
		}
	}
	if err := restore.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var position float64
	if err := pool.QueryRow(ctx, `SELECT position_seconds FROM user_watch_progress WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`,
		owner.UserID, owner.ProfileID, item).Scan(&position); err != nil {
		t.Fatal(err)
	}
	if position != 90 {
		t.Fatalf("position = %v, want the heartbeat's 90", position)
	}
}

// TestSameSecondCompletedPlayDB: a partial and a completed play of one item
// in the same second are two plays, as live history records them. Restore
// keeps both whichever the backup lists first, and a merge into a profile
// that holds only the partial one adds the completion. The preview counts
// what the import does, and importing again adds nothing.
func TestSameSecondCompletedPlayDB(t *testing.T) {
	pool, owner := backupTestProfile(t)
	ctx := t.Context()
	when := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	partial := watchPlayEntry{Item: "movie", WatchedAt: when, Source: "playback"}
	completed := watchPlayEntry{Item: "movie", WatchedAt: when, Completed: true, Source: "jellycompat"}
	doc := watchHistoryDocument{History: []watchPlayEntry{partial, completed}}
	pending := func(owner userdata.Owner) userdata.Result {
		t.Helper()
		data, _ := json.Marshal(doc)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		res, err := BackupData{}.Pending(ctx, tx, userdata.Target{Owner: owner, Items: sameItems{}, Now: time.Now()}, data)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	plays := func(owner userdata.Owner) []bool {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT completed FROM user_watch_history WHERE user_id = $1 AND profile_id = $2 ORDER BY completed`, owner.UserID, owner.ProfileID)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[bool])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	if res := pending(owner); res.Added != 2 {
		t.Fatalf("preview of a restore = %+v, want 2 added", res)
	}
	if res := importWatch(t, pool, owner, doc); res.Added != 2 {
		t.Fatalf("restore = %+v, want both plays added", res)
	}
	if got := plays(owner); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("restored plays completed = %v, want a partial and a completed play", got)
	}

	_, merged := backupTestProfile(t)
	importWatch(t, pool, merged, watchHistoryDocument{History: []watchPlayEntry{partial}})
	if res := pending(merged); res.Added != 1 || res.Unchanged != 1 {
		t.Fatalf("preview of a merge = %+v, want the completion added", res)
	}
	if res := importWatch(t, pool, merged, doc); res.Added != 1 || res.Unchanged != 1 {
		t.Fatalf("merge = %+v, want the completion added", res)
	}
	if got := plays(merged); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("merged plays completed = %v, want a partial and a completed play", got)
	}

	for _, o := range []userdata.Owner{owner, merged} {
		if res := pending(o); res.Changed() {
			t.Fatalf("preview of importing again = %+v, want nothing", res)
		}
		if res := importWatch(t, pool, o, doc); res.Changed() || res.Unchanged != 2 {
			t.Fatalf("importing again = %+v, want nothing added", res)
		}
	}

	// The completion listed last in one insert batch and its partial first
	// in the next: both plays are still restored, as the preview counts.
	doc.History = nil
	for i := range importBatch - 1 {
		doc.History = append(doc.History, watchPlayEntry{Item: fmt.Sprintf("filler-%d", i), WatchedAt: when, Completed: true, Source: "import"})
	}
	doc.History = append(doc.History, completed, partial)
	_, split := backupTestProfile(t)
	if res := pending(split); res.Added != importBatch+1 {
		t.Fatalf("preview across a batch boundary = %+v, want %d added", res, importBatch+1)
	}
	if res := importWatch(t, pool, split, doc); res.Added != importBatch+1 {
		t.Fatalf("restore across a batch boundary = %+v, want %d added", res, importBatch+1)
	}
}

// TestPreviewAppliesPlayCapDB: a restore keeps the newest maxImportedPlays
// plays of items it finds here, one per second of an item, and its preview
// counts the same (#5566), also once those plays are present. It takes
// several seconds: the cap is a 100,000-play constant.
func TestPreviewAppliesPlayCapDB(t *testing.T) {
	pool, owner := backupTestProfile(t)
	ctx := t.Context()
	when := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	const extra = 2
	doc := watchHistoryDocument{}
	play := func(item string, second int) {
		doc.History = append(doc.History, watchPlayEntry{Item: item, WatchedAt: when.Add(time.Duration(second) * time.Second), Completed: true, Source: "import"})
	}
	for i := range maxImportedPlays + extra {
		play(fmt.Sprintf("cap-%d", i), i)
	}
	// The newest plays, which would push others past the cap if they counted.
	for i := range extra {
		newest := maxImportedPlays + i
		play(fmt.Sprintf("twin-cap-%d", newest), newest)
		play(fmt.Sprintf("gone-%d", i), newest+extra)
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	run := func(f func(context.Context, pgx.Tx, userdata.Target, json.RawMessage) (userdata.Result, error)) userdata.Result {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		res, err := f(ctx, tx, userdata.Target{Owner: owner, Items: capItems{}, Now: time.Now()}, data)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return res
	}
	counts := func(r userdata.Result) [4]int { return [4]int{r.Added, r.Updated, r.Unchanged, r.LeftOut} }

	preview, restore := run(BackupData{}.Pending), run(BackupData{}.Import)
	if want := [4]int{maxImportedPlays, 0, extra, 2 * extra}; counts(restore) != want {
		t.Fatalf("restore = %+v, want counts %v", restore, want)
	}
	if counts(preview) != counts(restore) || !slices.Equal(preview.Notes, restore.Notes) {
		t.Fatalf("preview = %+v, want the restore's %+v", preview, restore)
	}
	var oldest time.Time
	if err := pool.QueryRow(ctx, `SELECT min(watched_at) FROM user_watch_history WHERE user_id = $1 AND profile_id = $2`,
		owner.UserID, owner.ProfileID).Scan(&oldest); err != nil {
		t.Fatal(err)
	}
	if want := when.Add(extra * time.Second); !oldest.Equal(want) {
		t.Fatalf("oldest restored play = %v, want %v: the newest plays are kept", oldest, want)
	}
	// The cap counts plays already present.
	again := run(BackupData{}.Pending)
	if want := [4]int{0, 0, maxImportedPlays + extra, 2 * extra}; counts(again) != want {
		t.Fatalf("preview after the restore = %+v, want counts %v", again, want)
	}
}
