package channellogo

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func sharedTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func randomDigest(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// imageKey is a key the image cache writes for a digest and content.
func imageKey(dir, digest, content string) string {
	return sharedRoot + "/" + dir + "/" + digest + "/" + content + "/logo/original." + content + "aa.webp"
}

// cleanUpImages removes what a test wrote for digests.
func cleanUpImages(t *testing.T, pool *pgxpool.Pool, digests ...string) {
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM tv_image_objects WHERE digest = ANY($1)`, digests)
		_, _ = pool.Exec(ctx, `DELETE FROM tv_image_failures WHERE digest = ANY($1)`, digests)
		for _, d := range digests {
			_, _ = pool.Exec(ctx, `DELETE FROM blob_gc_queue WHERE prefix LIKE $1`, sharedRoot+"/%/"+d+"/%")
		}
	})
}

func queuedFor(t *testing.T, pool *pgxpool.Pool, digest string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT prefix FROM blob_gc_queue WHERE prefix LIKE $1 ORDER BY prefix`, sharedRoot+"/%/"+digest+"/%")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// The index records what is stored, for the store it is in; names images;
// forgets what nothing names and what another store holds; and every image
// it lets go, or replaces with another content, has its objects queued for
// the blob collector.
func TestPGIndexKeepsTheSharedStoreDB(t *testing.T) {
	pool := sharedTestPool(t)
	ctx := context.Background()
	index := PGIndex{DB: pool}
	kept, replaced, unnamed, moved := randomDigest(t), randomDigest(t), randomDigest(t), randomDigest(t)
	cleanUpImages(t, pool, kept, replaced, unnamed, moved)
	kind, store := LogoKind.Domain, "s3|test-bucket"
	t0 := time.Now().UTC().Truncate(time.Second)
	for _, d := range []string{kept, replaced, unnamed} {
		if err := index.Record(ctx, kind, store, d, imageKey("logos", d, "00000001"), "", t0, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := index.Record(ctx, kind, "s3|old-bucket", moved, imageKey("logos", moved, "00000001"), "", t0, 1); err != nil {
		t.Fatal(err)
	}
	got, err := index.Stored(ctx, kind, store, []string{kept, replaced, unnamed, moved, randomDigest(t)})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[kept].Key != imageKey("logos", kept, "00000001") || !got[kept].FetchedAt.Equal(t0) {
		t.Fatalf("stored: %+v; want the three of this store", got)
	}
	if other, _ := index.Stored(ctx, ProgramImageKind.Domain, store, []string{kept}); len(other) != 0 {
		t.Errorf("another kind's images: %v", other)
	}

	// A new content replaces the old, whose objects are queued.
	if err := index.Record(ctx, kind, store, replaced, imageKey("logos", replaced, "00000002"), "", t0.Add(time.Hour), 1); err != nil {
		t.Fatal(err)
	}
	if q := queuedFor(t, pool, replaced); !slices.Equal(q, []string{sharedRoot + "/logos/" + replaced + "/00000001/"}) {
		t.Errorf("queued for a replaced image: %v", q)
	}
	// The same content again queues nothing.
	if err := index.Record(ctx, kind, store, kept, imageKey("logos", kept, "00000001"), "", t0.Add(time.Hour), 1); err != nil {
		t.Fatal(err)
	}
	if q := queuedFor(t, pool, kept); len(q) != 0 {
		t.Errorf("queued for an image stored again as it was: %v", q)
	}

	// Naming is written at most once a namedEvery.
	later := t0.Add(forgetAfter)
	if err := index.Named(ctx, kind, []string{kept}, later); err != nil {
		t.Fatal(err)
	}
	got, _ = index.Stored(ctx, kind, store, []string{kept})
	if !got[kept].NamedAt.Equal(later) {
		t.Errorf("named at %v, want %v", got[kept].NamedAt, later)
	}
	if err := index.Named(ctx, kind, []string{kept}, later.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, _ = index.Stored(ctx, kind, store, []string{kept}); !got[kept].NamedAt.Equal(later) {
		t.Error("naming was written again within namedEvery")
	}

	// Forgetting lets go of the unnamed and the other store's, and queues
	// their objects.
	n, err := index.Forget(ctx, kind, store, later.Add(-time.Minute), later)
	if err != nil {
		t.Fatal(err)
	}
	if n < 2 {
		t.Errorf("forgot %d images, want at least the unnamed and the moved", n)
	}
	got, _ = index.Stored(ctx, kind, store, []string{kept, unnamed})
	if _, ok := got[kept]; !ok || len(got) != 1 {
		t.Errorf("after forgetting: %v", got)
	}
	for _, d := range []string{unnamed, moved} {
		if q := queuedFor(t, pool, d); len(q) != 1 {
			t.Errorf("queued for a forgotten image: %v", q)
		}
	}

	// Failures hold until their horizon and are then forgotten.
	f := SharedFailure{Digest: kept, SourceID: "src-1", Stamp: "3/100", Failures: 2, RetryAt: t0.Add(time.Hour)}
	if err := index.RecordFailure(ctx, kind, f); err != nil {
		t.Fatal(err)
	}
	failures, err := index.Failures(ctx, kind, t0)
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(failures, func(x SharedFailure) bool { return x.Digest == kept }); i < 0 || failures[i].Stamp != f.Stamp ||
		failures[i].Failures != 2 || !failures[i].RetryAt.Equal(f.RetryAt) {
		t.Errorf("failures %+v", failures)
	}
	if failures, _ = index.Failures(ctx, kind, t0.Add(2*time.Hour)); slices.ContainsFunc(failures, func(x SharedFailure) bool { return x.Digest == kept }) {
		t.Error("a failure past its horizon still holds")
	}
}

// The blob collector deletes an image's objects only while no row names
// them.
func TestTVImageNamespaceSaysWhatIsLiveDB(t *testing.T) {
	pool := sharedTestPool(t)
	ctx := context.Background()
	live, dead := randomDigest(t), randomDigest(t)
	cleanUpImages(t, pool, live, dead)
	if err := (PGIndex{DB: pool}).Record(ctx, LogoKind.Domain, "s3|x", live, imageKey("logos", live, "00000002"), "", time.Now(), 1); err != nil {
		t.Fatal(err)
	}
	ns := BlobNamespace()
	current := sharedRoot + "/logos/" + live + "/00000002/"
	old := sharedRoot + "/logos/" + live + "/00000001/"
	gone := sharedRoot + "/logos/" + dead + "/00000001/"
	if group, ok := ns.Group(imageKey("logos", live, "00000002")); !ok || group != current {
		t.Errorf("group %q, %v", group, ok)
	}
	if _, ok := ns.Group("tv-images/logos/not-a-digest/00000001/logo/x.webp"); ok {
		t.Error("a key not of the namespace's shape was claimed")
	}
	got, err := ns.Live(ctx, pool, []string{current, old, gone})
	if err != nil {
		t.Fatal(err)
	}
	if !got[current] || got[old] || got[gone] {
		t.Errorf("live %v; want only the current content", got)
	}
	// Program images, in their own directory, alike.
	program := randomDigest(t)
	cleanUpImages(t, pool, program)
	programKey := sharedRoot + "/programs/" + program + "/00000003/still/original.00000003aa.webp"
	if err := (PGIndex{DB: pool}).Record(ctx, ProgramImageKind.Domain, "s3|x", program, programKey, "", time.Now(), 1); err != nil {
		t.Fatal(err)
	}
	livePrefix := sharedRoot + "/programs/" + program + "/00000003/"
	if group, ok := ns.Group(programKey); !ok || group != livePrefix {
		t.Errorf("a program image's group %q, %v", group, ok)
	}
	if got, err := ns.Live(ctx, pool, []string{livePrefix, sharedRoot + "/logos/" + program + "/00000003/"}); err != nil || !got[livePrefix] || len(got) != 1 {
		t.Errorf("program liveness %v, %v; want only the program's", got, err)
	}
}

// One server at a time holds a lease.
func TestPGLeaseIsHeldByOneServerDB(t *testing.T) {
	pool := sharedTestPool(t)
	ctx := context.Background()
	lease := PGLease{DB: pool}
	name := "test-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	held, ok, err := lease.TryAcquire(ctx, name)
	if err != nil || !ok {
		t.Fatalf("first: %v, %v", ok, err)
	}
	if _, ok, err := lease.TryAcquire(ctx, name); err != nil || ok {
		t.Fatalf("second while held: %v, %v", ok, err)
	}
	if err := held.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if err := held.Release(ctx); err != nil {
		t.Fatal(err)
	}
	again, ok, err := lease.TryAcquire(ctx, name)
	if err != nil || !ok {
		t.Fatalf("after release: %v, %v", ok, err)
	}
	_ = again.Release(ctx)
}

// Re-retiring a prefix already queued pushes its deletion out, never
// leaving an earlier time in force.
func TestReRetiringAnImagePushesItsDeletionOutDB(t *testing.T) {
	pool := sharedTestPool(t)
	ctx := context.Background()
	index := PGIndex{DB: pool}
	d := randomDigest(t)
	cleanUpImages(t, pool, d)
	key := imageKey("logos", d, "00000001")
	prefix := sharedRoot + "/logos/" + d + "/00000001/"
	if _, err := pool.Exec(ctx, `INSERT INTO blob_gc_queue (prefix, not_before) VALUES ($1, now())`, prefix); err != nil {
		t.Fatal(err)
	}
	if err := index.Record(ctx, LogoKind.Domain, "s3|x", d, key, "", time.Now(), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := index.Forget(ctx, LogoKind.Domain, "s3|other", time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	var wait time.Duration
	if err := pool.QueryRow(ctx, `SELECT extract(epoch FROM not_before - now())::bigint * interval '1 second' FROM blob_gc_queue WHERE prefix = $1`,
		prefix).Scan(&wait); err != nil {
		t.Fatal(err)
	}
	if wait < 47*time.Hour {
		t.Errorf("a re-retired prefix is deleted in %v; want at least two days", wait)
	}
}

// B1: an upload postpones the queued deletion of its prefix before it
// writes, and waits for a collector deleting it to finish.
func TestPostponingWaitsForACollectorDB(t *testing.T) {
	pool := sharedTestPool(t)
	ctx := context.Background()
	d := randomDigest(t)
	cleanUpImages(t, pool, d)
	prefix := sharedRoot + "/logos/" + d + "/00000001/"
	if _, err := pool.Exec(ctx, `INSERT INTO blob_gc_queue (prefix, not_before) VALUES ($1, now())`, prefix); err != nil {
		t.Fatal(err)
	}
	// A collector holds the row while it deletes, then dequeues it.
	collector, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = collector.Rollback(ctx) }()
	if _, err := collector.Exec(ctx, `SELECT prefix FROM blob_gc_queue WHERE prefix = $1 FOR UPDATE SKIP LOCKED`, prefix); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- (PGIndex{DB: pool}).Postpone(ctx, prefix) }()
	select {
	case err := <-done:
		t.Fatalf("postponed while a collector held the prefix: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := collector.Exec(ctx, `DELETE FROM blob_gc_queue WHERE prefix = $1`, prefix); err != nil {
		t.Fatal(err)
	}
	if err := collector.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var due bool
	if err := pool.QueryRow(ctx, `SELECT not_before <= now() + interval '47 hours' FROM blob_gc_queue WHERE prefix = $1`, prefix).Scan(&due); err != nil {
		t.Fatal(err)
	}
	if due {
		t.Error("the prefix is due within two days of the upload")
	}
}

// A row whose object a read found missing is dropped, and only if it
// still names that key. Failures are kept per stamp, and a success clears
// them. Forgetting with no store lets every row go.
func TestPGIndexDropsClearsAndForgetsDB(t *testing.T) {
	pool := sharedTestPool(t)
	ctx := context.Background()
	index := PGIndex{DB: pool}
	kind, store := LogoKind.Domain, "s3|x"
	gone, kept, other := randomDigest(t), randomDigest(t), randomDigest(t)
	cleanUpImages(t, pool, gone, kept, other)
	now := time.Now()
	for _, d := range []string{gone, kept} {
		if err := index.Record(ctx, kind, store, d, imageKey("logos", d, "00000001"), "", now, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := index.Drop(ctx, kind, gone, imageKey("logos", gone, "00000001")); err != nil {
		t.Fatal(err)
	}
	if err := index.Drop(ctx, kind, kept, imageKey("logos", kept, "00000002")); err != nil {
		t.Fatal(err)
	}
	got, _ := index.Stored(ctx, kind, store, []string{gone, kept})
	if _, ok := got[gone]; ok {
		t.Error("a missing object's row stayed")
	}
	if _, ok := got[kept]; !ok {
		t.Error("a drop of another key removed the row")
	}
	// A cleared key (the reconcile's) is not stored.
	if _, err := pool.Exec(ctx, `UPDATE tv_image_objects SET original_key = '' WHERE digest = $1`, kept); err != nil {
		t.Fatal(err)
	}
	if got, _ := index.Stored(ctx, kind, store, []string{kept}); len(got) != 0 {
		t.Errorf("a cleared row is stored: %v", got)
	}

	for _, stamp := range []string{"1/100", "1/200"} {
		if err := index.RecordFailure(ctx, kind, SharedFailure{Digest: other, SourceID: "src", Stamp: stamp, Failures: 1, RetryAt: now.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	failures, _ := index.Failures(ctx, kind, now)
	if n := countFor(failures, other); n != 2 {
		t.Errorf("%d failures held for two stamps", n)
	}
	if err := index.ClearFailure(ctx, kind, other, "src", "1/200"); err != nil {
		t.Fatal(err)
	}
	failures, _ = index.Failures(ctx, kind, now)
	if n := countFor(failures, other); n != 1 {
		t.Errorf("%d failures after a success under one stamp", n)
	}

	if err := index.Record(ctx, kind, "s3|old", other, imageKey("logos", other, "00000001"), "", now, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := index.Forget(ctx, kind, "", time.Time{}, now); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tv_image_objects WHERE digest = ANY($1)`, []string{gone, kept, other}).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Errorf("%d rows left after letting every store go", left)
	}
}

func countFor(failures []SharedFailure, digest string) int {
	n := 0
	for _, f := range failures {
		if f.Digest == digest {
			n++
		}
	}
	return n
}

// A lease is held outside the database pool: with a pool of one
// connection (database.max_connections=1), the work done under it, and
// every other query, still gets that connection.
func TestALeaseLeavesThePoolFreeDB(t *testing.T) {
	pool := sharedTestPool(t)
	config := pool.Config()
	config.MaxConns = 1
	one, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(one.Close)
	held, ok, err := (PGLease{DB: one}).TryAcquire(context.Background(), "test-pool-"+strconv.FormatInt(time.Now().UnixNano(), 10))
	if err != nil || !ok {
		t.Fatalf("lease: %v, %v", ok, err)
	}
	defer func() { _ = held.Release(context.Background()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var n int
	if err := one.QueryRow(ctx, `SELECT 1`).Scan(&n); err != nil {
		t.Fatalf("a query while the lease is held: %v", err)
	}
	if err := held.Check(context.Background()); err != nil {
		t.Errorf("check: %v", err)
	}
}

// A stored logo's plate is recorded with it and read back.
func TestPGIndexKeepsALogosPlateDB(t *testing.T) {
	pool := sharedTestPool(t)
	ctx := context.Background()
	index := PGIndex{DB: pool}
	d := randomDigest(t)
	cleanUpImages(t, pool, d)
	if err := index.Record(ctx, LogoKind.Domain, "s3|x", d, imageKey("logos", d, "00000001"), ToneDark, time.Now(), 1); err != nil {
		t.Fatal(err)
	}
	got, err := index.Stored(ctx, LogoKind.Domain, "s3|x", []string{d})
	if err != nil || got[d].Tone != ToneDark {
		t.Errorf("stored plate %q, %v", got[d].Tone, err)
	}
}
