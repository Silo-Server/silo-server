package channellogo

import (
	"context"
	"hash/fnv"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/blobgc"
	"github.com/Silo-Server/silo-server/internal/database/pglock"
)

// PGIndex is the shared store's record in the database: tv_image_objects
// and tv_image_failures.
type PGIndex struct{ DB *pgxpool.Pool }

// forgetBatch bounds the rows one statement of Forget deletes.
const forgetBatch = 1000

func (x PGIndex) Stored(ctx context.Context, kind, store string, digests []string) (map[string]StoredImage, error) {
	out := map[string]StoredImage{}
	if len(digests) == 0 {
		return out, nil
	}
	rows, err := x.DB.Query(ctx, `
		SELECT digest, original_key, fetched_at, named_at, tone FROM tv_image_objects
		WHERE kind = $1 AND store = $2 AND digest = ANY($3) AND original_key <> ''`, kind, store, digests)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var digest string
		var image StoredImage
		if err := rows.Scan(&digest, &image.Key, &image.FetchedAt, &image.NamedAt, &image.Tone); err != nil {
			return nil, err
		}
		out[digest] = image
	}
	return out, rows.Err()
}

func (x PGIndex) Record(ctx context.Context, kind, store, digest, key, tone string, at time.Time, size int64) error {
	_, err := x.DB.Exec(ctx, `
		INSERT INTO tv_image_objects (kind, digest, store, original_key, tone, tone_judged, fetched_at, named_at, bytes)
		VALUES ($1, $2, $3, $4, $6, true, $5, $5, $7)
		ON CONFLICT (kind, digest) DO UPDATE SET store = excluded.store, original_key = excluded.original_key,
			tone = excluded.tone, tone_judged = true, fetched_at = excluded.fetched_at, named_at = excluded.named_at,
			bytes = excluded.bytes`, kind, digest, store, key, at, tone, size)
	return err
}

func (x PGIndex) Named(ctx context.Context, kind string, digests []string, at time.Time) error {
	if len(digests) == 0 {
		return nil
	}
	_, err := x.DB.Exec(ctx, `
		UPDATE tv_image_objects SET named_at = $3
		WHERE kind = $1 AND digest = ANY($2) AND named_at < $4`, kind, digests, at, at.Add(-namedEvery))
	return err
}

func (x PGIndex) Failures(ctx context.Context, kind string, now time.Time) ([]SharedFailure, error) {
	rows, err := x.DB.Query(ctx, `
		SELECT digest, source_id, stamp, failures, retry_at FROM tv_image_failures
		WHERE kind = $1 AND retry_at > $2
		ORDER BY retry_at DESC LIMIT $3`, kind, now, maxFailures)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (SharedFailure, error) {
		var f SharedFailure
		err := row.Scan(&f.Digest, &f.SourceID, &f.Stamp, &f.Failures, &f.RetryAt)
		return f, err
	})
}

func (x PGIndex) RecordFailure(ctx context.Context, kind string, f SharedFailure) error {
	_, err := x.DB.Exec(ctx, `
		INSERT INTO tv_image_failures (kind, digest, source_id, stamp, failures, retry_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (kind, digest, source_id, stamp) DO UPDATE SET failures = GREATEST(tv_image_failures.failures, excluded.failures),
			retry_at = GREATEST(tv_image_failures.retry_at, excluded.retry_at)`, kind, f.Digest, f.SourceID, f.Stamp, f.Failures, f.RetryAt)
	return err
}

// Forget deletes in batches, so letting go of a store's every image (after
// the deployment's storage moved) holds no long lock. Each condition is its
// own statement on its own index: a store other than the current one is two
// ranges of (kind, store), and an unnamed image a range of (kind, named_at).
func (x PGIndex) Forget(ctx context.Context, kind, store string, unnamedSince, now time.Time) (int, error) {
	total := 0
	for _, batch := range []struct {
		where string
		arg   any
	}{
		{`(store < $2 OR store > $2)`, store},
		{`named_at < $2`, unnamedSince},
	} {
		n, err := x.deleteBatched(ctx, "tv_image_objects", `kind = $1 AND `+batch.where, kind, batch.arg)
		total += n
		if err != nil {
			return total, err
		}
	}
	_, err := x.deleteBatched(ctx, "tv_image_failures", `kind = $1 AND retry_at <= $2`, kind, now)
	return total, err
}

// Trim reads which images go and deletes them in batches, as Forget does: a
// limit set much lower lets go of most of them.
func (x PGIndex) Trim(ctx context.Context, kind, store string, maxBytes int64) (int, error) {
	rows, err := x.DB.Query(ctx, `
		WITH objects AS (
			SELECT original_key, max(bytes) AS bytes, max(named_at) AS named_at FROM tv_image_objects
			WHERE kind = $1 AND store = $2 AND original_key <> '' GROUP BY original_key),
		kept AS (
			SELECT original_key, sum(bytes) OVER (ORDER BY named_at DESC, original_key) AS upto, sum(bytes) OVER () AS total FROM objects)
		SELECT original_key FROM kept WHERE total > $3::bigint AND upto > $3::bigint / 10 * 9`, kind, store, maxBytes)
	if err != nil {
		return 0, err
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	total := 0
	for batch := range slices.Chunk(keys, forgetBatch) {
		tag, err := x.DB.Exec(ctx, `DELETE FROM tv_image_objects WHERE kind = $1 AND store = $2 AND original_key <> '' AND original_key = ANY($3)`,
			kind, store, batch)
		if err != nil {
			return total, err
		}
		total += int(tag.RowsAffected())
	}
	return total, nil
}

func (x PGIndex) Clear(ctx context.Context, kind string, before time.Time) (int, error) {
	return x.deleteBatched(ctx, "tv_image_objects", `kind = $1 AND fetched_at < $2`, kind, before)
}

func (x PGIndex) Usage(ctx context.Context, kind, store string) (images int, bytes int64, err error) {
	err = x.DB.QueryRow(ctx, `
		SELECT count(*), COALESCE(sum(bytes), 0)::bigint FROM (
			SELECT max(bytes) AS bytes FROM tv_image_objects
			WHERE kind = $1 AND store = $2 AND original_key <> '' GROUP BY original_key) o`, kind, store).Scan(&images, &bytes)
	return images, bytes, err
}

// deleteBatched deletes the rows of table matching where, forgetBatch at a
// time, and answers how many went.
func (x PGIndex) deleteBatched(ctx context.Context, table, where string, args ...any) (int, error) {
	total := 0
	for {
		tag, err := x.DB.Exec(ctx, `DELETE FROM `+table+` WHERE ctid IN (SELECT ctid FROM `+table+` WHERE `+where+
			` LIMIT `+strconv.Itoa(forgetBatch)+`)`, args...)
		if err != nil {
			return total, err
		}
		total += int(tag.RowsAffected())
		if tag.RowsAffected() < forgetBatch {
			return total, nil
		}
	}
}

func (x PGIndex) Drop(ctx context.Context, kind, digest, key string) error {
	_, err := x.DB.Exec(ctx, `DELETE FROM tv_image_objects WHERE kind = $1 AND digest = $2 AND original_key = $3`, kind, digest, key)
	return err
}

func (x PGIndex) ClearFailure(ctx context.Context, kind, digest, sourceID, stamp string) error {
	_, err := x.DB.Exec(ctx, `DELETE FROM tv_image_failures WHERE kind = $1 AND digest = $2 AND source_id = $3 AND stamp = $4`,
		kind, digest, sourceID, stamp)
	return err
}

// Postpone schedules the prefix as every writer that stores under a prefix
// it may have retired does (blobgc.Queue): a collector deleting it holds
// its row, so this waits for that deletion, and a queued deletion is pushed
// out past the URLs the new objects get.
func (x PGIndex) Postpone(ctx context.Context, prefix string) error {
	return blobgc.NewQueue(x.DB).Schedule(ctx, []string{prefix}, displacedGrace)
}

// PGLease is a lease held as a session advisory lock (pglock): it ends with
// the session, so a server that stops lets another take it. The session is
// its own, outside the pool: the work done under the lease queries the
// pool, which may hold one connection (database.max_connections=1).
type PGLease struct{ DB *pgxpool.Pool }

func (l PGLease) TryAcquire(ctx context.Context, name string) (HeldLease, bool, error) {
	lock, ok, err := pglock.TryAcquireSession(ctx, l.DB, leaseKey(name))
	if err != nil || !ok {
		return nil, false, err
	}
	return lock, true, nil
}

// leaseKey is the advisory lock key of a lease's name.
func leaseKey(name string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("silo-tv-images/" + name))
	return int64(h.Sum64()) //nolint:gosec // a lock key: any 64 bits do
}

// contentPrefix matches the prefix of an image's content: its objects.
var contentPrefix = regexp.MustCompile(`^tv-images/(logos|programs)/([0-9a-f]{32})/[0-9a-f]{8}/`)

// contentKey matches the key of a program image stored by its content (keyOf):
// it is its own group.
var contentKey = regexp.MustCompile(`^tv-images/programs/c[0-9a-f]{32}/still/original\.[0-9a-f]{64}\.webp$`)

// kindOfDir is the kind whose images are under a directory of sharedRoot.
var kindOfDir = map[string]string{"logos": LogoKind.Domain, "programs": ProgramImageKind.Domain}

// BlobNamespace describes the shared store's images to blobgc. A program image
// is deleted by its key, without a listing, and is live while any row names it;
// a logo's objects by their content's prefix, live while its row names that
// content.
func BlobNamespace() blobgc.Namespace {
	return blobgc.Namespace{Root: sharedRoot + "/", Group: contentGroup, Live: liveContents}
}

func contentGroup(key string) (string, bool) {
	if contentKey.MatchString(key) {
		return key, true
	}
	prefix := contentPrefix.FindString(key)
	return prefix, prefix != ""
}

func liveContents(ctx context.Context, db blobgc.Querier, prefixes []string) (map[string]bool, error) {
	live := map[string]bool{}
	var kinds, digests, keys []string
	for _, prefix := range prefixes {
		if contentKey.MatchString(prefix) {
			keys = append(keys, prefix)
		}
		if m := contentPrefix.FindStringSubmatch(prefix); m != nil {
			kinds, digests = append(kinds, kindOfDir[m[1]]), append(digests, m[2])
		}
	}
	if len(keys) > 0 {
		rows, err := db.Query(ctx, `SELECT DISTINCT original_key FROM tv_image_objects WHERE original_key <> '' AND original_key = ANY($1)`, keys)
		if err != nil {
			return nil, err
		}
		named, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, err
		}
		for _, key := range named {
			live[key] = true
		}
	}
	if len(digests) == 0 {
		return live, nil
	}
	rows, err := db.Query(ctx, `
		SELECT o.original_key FROM tv_image_objects o
		JOIN unnest($1::text[], $2::text[]) AS w(kind, digest) ON o.kind = w.kind AND o.digest = w.digest`, kinds, digests)
	if err != nil {
		return nil, err
	}
	stored, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	named := make(map[string]bool, len(stored))
	for _, key := range stored {
		named[contentPrefix.FindString(key)] = true
	}
	for _, prefix := range prefixes {
		if named[prefix] {
			live[prefix] = true
		}
	}
	return live, nil
}
