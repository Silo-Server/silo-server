package metadata

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// Replaced art stays in storage for 76 hours (3 days of link windows plus the
// 4 hour grace), so every link issued before the replacement has expired
// before the objects go. The deadline oracle is SQL with a literal, never the
// Go constant the code reads.
const retentionDeadlineSQL = `
	not_before BETWEEN NOW() + interval '75 hours 59 minutes' AND NOW() + interval '76 hours 1 minute'
	AND next_attempt_at BETWEEN NOW() + interval '75 hours 59 minutes' AND NOW() + interval '76 hours 1 minute'`

type collectionSlot struct {
	name      string
	table     string
	column    string
	prefix    string
	imageType string
}

var (
	adminPosterSlot    = collectionSlot{"admin poster", "library_collections", "poster_url", "collection-images", "poster"}
	adminBackdropSlot  = collectionSlot{"admin backdrop", "library_collections", "backdrop_url", "collection-images", "backdrop"}
	personalPosterSlot = collectionSlot{"personal poster", "user_personal_collections", "poster_url", "user-collection-images", "poster"}
	allCollectionSlots = []collectionSlot{adminPosterSlot, adminBackdropSlot, personalPosterSlot}
)

// collectionRetentionFixture owns the rows and queue entries one test makes.
type collectionRetentionFixture struct {
	pool      *pgxpool.Pool
	tag       string
	library   int
	userID    int
	profileID string
	next      int
}

func newCollectionRetentionFixture(t *testing.T) *collectionRetentionFixture {
	t.Helper()
	pool := artworkRevisionGCTestPool(t)
	ctx := context.Background()
	f := &collectionRetentionFixture{pool: pool, tag: fmt.Sprintf("ret%d", time.Now().UnixNano())}
	f.profileID = f.tag + "-profile"
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, TRUE) RETURNING id`, f.tag).Scan(&f.library); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, f.tag).Scan(&f.userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'retention')`, f.profileID, f.userID); err != nil {
		t.Fatalf("seed profile: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM artwork_revision_gc_candidates WHERE original_path LIKE '%' || $1 || '%'`, f.tag)
		_, _ = pool.Exec(ctx, `DELETE FROM library_collections WHERE id LIKE $1 || '%'`, f.tag)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, f.tag)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, f.userID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, f.library)
	})
	return f
}

// revision returns a 64-digit lowercase hex revision, as encoded-bytes
// revisions are, derived from seed.
func revision(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

// imagePath is the original of one revision of a collection's image.
func (f *collectionRetentionFixture) imagePath(slot collectionSlot, id, seed string) string {
	return fmt.Sprintf("%s/%s/%s/original.%s.webp", slot.prefix, id, slot.imageType, revision(f.tag+seed))
}

// newID returns a collection ID that cleanup finds.
func (f *collectionRetentionFixture) newID() string {
	f.next++
	return fmt.Sprintf("%s-c%d", f.tag, f.next)
}

// insertCollection creates a row of slot's table whose slot column names path.
func (f *collectionRetentionFixture) insertCollection(t *testing.T, slot collectionSlot, id, path string) {
	t.Helper()
	ctx := context.Background()
	var err error
	switch slot.table {
	case "library_collections":
		_, err = f.pool.Exec(ctx, `INSERT INTO library_collections (id, library_id, slug, title, collection_type, `+slot.column+`)
			VALUES ($1, $2, $1, $1, 'manual', $3)`, id, f.library, path)
	case "user_personal_collections":
		_, err = f.pool.Exec(ctx, `INSERT INTO user_personal_collections (id, user_id, profile_id, name, `+slot.column+`)
			VALUES ($1, $2, $3, $1, $4)`, id, f.userID, f.profileID, path)
	}
	if err != nil {
		t.Fatalf("insert %s row: %v", slot.name, err)
	}
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// setPath points the row's slot column at path.
func (f *collectionRetentionFixture) setPath(ctx context.Context, q execer, slot collectionSlot, id, path string) error {
	var err error
	switch slot.table {
	case "library_collections":
		_, err = q.Exec(ctx, `UPDATE library_collections SET `+slot.column+` = $2 WHERE id = $1`, id, path)
	case "user_personal_collections":
		_, err = q.Exec(ctx, `UPDATE user_personal_collections SET `+slot.column+` = $3 WHERE user_id = $1 AND id = $2`, f.userID, id, path)
	}
	return err
}

func (f *collectionRetentionFixture) mustSetPath(t *testing.T, slot collectionSlot, id, path string) {
	t.Helper()
	if err := f.setPath(context.Background(), f.pool, slot, id, path); err != nil {
		t.Fatalf("set %s: %v", slot.name, err)
	}
}

// requireQueuedAtRetention fails unless path waits in the collector's queue
// with its deadline 76 hours out.
func (f *collectionRetentionFixture) requireQueuedAtRetention(t *testing.T, path string) {
	t.Helper()
	var onTime bool
	err := f.pool.QueryRow(context.Background(),
		`SELECT `+retentionDeadlineSQL+` FROM artwork_revision_gc_candidates WHERE original_path = $1`, path).Scan(&onTime)
	if err != nil {
		t.Fatalf("%s is not queued for the collector: %v", path, err)
	}
	if !onTime {
		var notBefore, nextAttempt time.Time
		_ = f.pool.QueryRow(context.Background(),
			`SELECT not_before, next_attempt_at FROM artwork_revision_gc_candidates WHERE original_path = $1`, path).Scan(&notBefore, &nextAttempt)
		t.Fatalf("%s is queued with not_before %s and next_attempt_at %s, want both 76 hours out", path, notBefore, nextAttempt)
	}
}

func (f *collectionRetentionFixture) requireNotQueued(t *testing.T, path string) {
	t.Helper()
	var queued bool
	if err := f.pool.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM artwork_revision_gc_candidates WHERE original_path = $1)`, path).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued {
		t.Fatalf("%s is queued for the collector, want it left alone", path)
	}
}

func TestDisplacedCatalogArtQueuesAtRetentionDB(t *testing.T) {
	f := newCollectionRetentionFixture(t)
	ctx := context.Background()
	catalogPath := func(id, seed string) string {
		return fmt.Sprintf("tmdb/movies/%s/poster/original.%s.webp", id, revision(f.tag+seed))
	}

	// A writer that updates the row directly: the database trigger queues the
	// path it displaced.
	x := f.tag + "-x"
	oldX, newX := catalogPath(x, "old-x"), catalogPath(x, "new-x")
	if _, err := f.pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, poster_path) VALUES ($1, 'movie', $1, $2)`, x, oldX); err != nil {
		t.Fatalf("seed item x: %v", err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE media_items SET poster_path = $2 WHERE content_id = $1`, x, newX); err != nil {
		t.Fatalf("displace item x: %v", err)
	}
	f.requireQueuedAtRetention(t, oldX)

	// The publication API queues the path it displaces in Go as well.
	y := f.tag + "-y"
	oldY, newY := catalogPath(y, "old-y"), catalogPath(y, "new-y")
	if _, err := f.pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, poster_path) VALUES ($1, 'movie', $1, $2)`, y, oldY); err != nil {
		t.Fatalf("seed item y: %v", err)
	}
	details := catalog.NewDetailService(catalog.NewItemRepository(f.pool), nil, nil, nil, nil)
	if err := details.PublishArtworkSelection(ctx, catalog.ArtworkSelection{
		TargetContentID: y, ImageType: "poster", StoredPath: newY, SourcePath: "upload://retention",
	}); err != nil {
		t.Fatalf("PublishArtworkSelection: %v", err)
	}
	f.requireQueuedAtRetention(t, oldY)
}

func TestReplacedCollectionUploadQueuesOwnPathDB(t *testing.T) {
	f := newCollectionRetentionFixture(t)
	for _, slot := range allCollectionSlots {
		t.Run(slot.name, func(t *testing.T) {
			id := f.newID()
			oldPath, newPath := f.imagePath(slot, id, "old"), f.imagePath(slot, id, "new")
			f.insertCollection(t, slot, id, oldPath)
			f.mustSetPath(t, slot, id, newPath)
			f.requireQueuedAtRetention(t, oldPath)
			f.requireNotQueued(t, newPath)
		})
	}
}

// A row may name a path it does not own: another collection's image, an
// avatar, or catalog art. Replacing it must queue none of them, or the
// collector could take art that another surface still shows.
func TestCollectionTriggerSkipsBorrowedPathDB(t *testing.T) {
	f := newCollectionRetentionFixture(t)
	borrowed := map[string]string{
		"avatar":                     fmt.Sprintf("profile-avatars/1/%s/original.webp", f.tag),
		"catalog art":                fmt.Sprintf("tmdb/movies/%s/poster/original.%s.webp", f.tag, revision(f.tag+"catalog")),
		"another collection's image": f.imagePath(adminPosterSlot, f.newID(), "other"),
	}
	for name, path := range borrowed {
		t.Run(name, func(t *testing.T) {
			id := f.newID()
			f.insertCollection(t, adminPosterSlot, id, path)
			f.mustSetPath(t, adminPosterSlot, id, f.imagePath(adminPosterSlot, id, "own"))
			f.requireNotQueued(t, path)
		})
	}
}

// Two replacements that overlap each queue the revision they displace: the
// row the second one sees is the first one's committed row, so A and B are
// both queued and only C stays.
func TestConcurrentCollectionPosterReplacementsQueueEachDisplacedDB(t *testing.T) {
	f := newCollectionRetentionFixture(t)
	for _, slot := range []collectionSlot{adminPosterSlot, personalPosterSlot} {
		t.Run(slot.name, func(t *testing.T) {
			// The bound turns a wait the poll below never sees, such as a pool
			// with too few connections, into a failure instead of a hang.
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			id := f.newID()
			a, b, c := f.imagePath(slot, id, "a"), f.imagePath(slot, id, "b"), f.imagePath(slot, id, "c")
			f.insertCollection(t, slot, id, a)

			first, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = first.Rollback(context.Background()) }()
			var firstPID int
			if err := first.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&firstPID); err != nil {
				t.Fatal(err)
			}
			if err := f.setPath(ctx, first, slot, id, b); err != nil {
				t.Fatalf("first replacement: %v", err)
			}

			second := make(chan error, 1)
			go func() { second <- f.setPath(ctx, f.pool, slot, id, c) }()
			// Commit only once the second replacement waits on the row the
			// first one holds.
			for blocked := false; !blocked; {
				select {
				case err := <-second:
					t.Fatalf("second replacement finished before the first committed: %v", err)
				default:
				}
				if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, firstPID).Scan(&blocked); err != nil {
					t.Fatal(err)
				}
				if !blocked {
					time.Sleep(10 * time.Millisecond) //nolint:forbidigo // the poll interval; the wait is on pg_blocking_pids, an observable lock wait
				}
			}
			if err := first.Commit(ctx); err != nil {
				t.Fatalf("commit first replacement: %v", err)
			}
			if err := <-second; err != nil {
				t.Fatalf("second replacement: %v", err)
			}

			f.requireQueuedAtRetention(t, a)
			f.requireQueuedAtRetention(t, b)
			f.requireNotQueued(t, c)
		})
	}
}

func TestClearedCollectionPosterQueuesOldPathDB(t *testing.T) {
	f := newCollectionRetentionFixture(t)
	for _, slot := range allCollectionSlots {
		t.Run(slot.name, func(t *testing.T) {
			id := f.newID()
			path := f.imagePath(slot, id, "cleared")
			f.insertCollection(t, slot, id, path)
			f.mustSetPath(t, slot, id, "")
			f.requireQueuedAtRetention(t, path)
		})
	}
}
