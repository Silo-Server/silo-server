package metadata

import (
	"context"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/database/pglock"
)

// The artwork revision GC only ever sees revisions that were enqueued into
// artwork_revision_gc_candidates. A superseded revision that was never enqueued
// -- because the row was lost, the enqueue failed, or the displacement predates
// the queue -- is invisible to it forever, and nothing else in the server reads
// the bucket back. That is a one-way leak: the objects stay until someone
// deletes them by hand.
//
// This sweep closes it from the other side. It walks the bucket and deletes
// objects the catalog does not reference, which makes it a backstop for the GC
// rather than a replacement: the GC still collects promptly on displacement,
// and this catches whatever the GC never learned about.
//
// Measured on a reference deployment before this existed: 2,244,601 orphaned
// objects, 178 GB, 27% of the artwork bucket.

const (
	// artworkSweepPageSize is the storage listing page size. One page costs one
	// list call, one database query and at most one delete call, so larger
	// pages mean proportionally fewer round trips against storage that
	// charges per call rather than per object.
	artworkSweepPageSize = 1000

	// artworkSweepMinAge keeps the sweep away from objects the cache pipeline
	// may still be in the middle of writing. An object written after the
	// catalog row it belongs to is read looks unreferenced through no fault
	// of its own, and deleting it would destroy artwork that was just cached.
	artworkSweepMinAge = 24 * time.Hour

	// artworkSweepAnomalyRatio fails the sweep closed. Every way the
	// reference check can go wrong -- a query error swallowed upstream, a
	// schema change that empties a surface, a key-prefix mismatch that makes
	// every reconstructed path miss -- looks identical from here: a page in
	// which almost nothing is referenced. Deleting on that signal would erase
	// the library, so a page this lopsided stops the sweep instead.
	//
	// Genuine orphans are not spread evenly, though: artwork replaced in bulk
	// (a provider taking over covers for a whole import, say) leaves its old
	// revisions next to each other in key order, so whole pages can be
	// legitimately unreferenced. A lopsided page whose unreferenced objects
	// the artwork revision GC is already scheduled to collect is skipped
	// rather than refused; see scheduledOriginals. Only what that schedule
	// does not account for counts toward the ratio, and a skipped page deletes
	// nothing.
	artworkSweepAnomalyRatio = 0.8

	// artworkSweepAnomalyFloor exempts small pages from the ratio check. The
	// final page of a prefix is legitimately short and may be entirely
	// unreferenced without anything being wrong.
	artworkSweepAnomalyFloor = 50
)

// artworkStorageSweepAdvisoryLock serializes the sweep across nodes. Silo
// deploys as a cluster, every node runs its own triggers, and the checkpoint is
// a single shared settings row: two nodes sweeping at once would overwrite each
// other's cursor, so a prefix could stay unswept while both repeatedly re-walk
// the same region. Deletions themselves are idempotent, so this protects
// progress rather than correctness.
const artworkStorageSweepAdvisoryLock int64 = 0x53494C4F53574550 // "SILOSWEP"

// ArtworkStorageLister is the storage surface the sweep needs on top of
// deletion: a bounded, resumable listing.
type ArtworkStorageLister interface {
	Delete(ctx context.Context, keys []string) (int, error)
	List(ctx context.Context, prefix, cursor string, limit int) ([]blobstore.ObjectInfo, string, error)
}

// ArtworkStorageSweepStats summarizes one bounded sweep.
type ArtworkStorageSweepStats struct {
	Scanned          int    `json:"scanned"`
	Referenced       int    `json:"referenced"`
	TooNew           int    `json:"too_new"`
	LeftToGC         int    `json:"left_to_gc"`
	Held             int    `json:"held"`
	Unparsable       int    `json:"unparsable"`
	Deleted          int    `json:"deleted"`
	Pages            int    `json:"pages"`
	Skipped          bool   `json:"skipped"`
	NextToken        string `json:"next_token"`
	PrefixDone       bool   `json:"prefix_done"`
	StoppedOnAnomaly bool   `json:"stopped_on_anomaly"`
}

// ArtworkStorageSweeper deletes stored artwork objects that no catalog surface
// references.
type ArtworkStorageSweeper struct {
	pool  *pgxpool.Pool
	store ArtworkStorageLister
	now   func() time.Time
	// lookup resolves which candidate paths the catalog still references.
	// Defaults to the database query; tests substitute it so the deletion
	// guards can be exercised without a live catalog.
	lookup func(ctx context.Context, paths []string) (map[string]struct{}, error)
	// scheduled resolves which candidate paths the artwork revision GC is
	// scheduled to collect. Nil means no schedule is available, and the
	// anomaly guard then counts every unreferenced object.
	scheduled func(ctx context.Context, paths []string) (map[string]struct{}, error)
}

// NewArtworkStorageSweeper returns nil when the sweep cannot run, matching the
// garbage collector's construction contract.
func NewArtworkStorageSweeper(pool *pgxpool.Pool, store ArtworkStorageLister) *ArtworkStorageSweeper {
	if pool == nil || store == nil {
		return nil
	}
	sweeper := &ArtworkStorageSweeper{pool: pool, store: store, now: time.Now}
	sweeper.lookup = sweeper.referencedOriginals
	sweeper.scheduled = sweeper.scheduledOriginals
	return sweeper
}

// artworkObjectKey is a stored object decomposed into the parts that decide
// whether the catalog still references it.
type artworkObjectKey struct {
	key      string
	original string
	modified time.Time
}

// parseArtworkObjectKey rebuilds the path the catalog would hold for an object.
//
// Every cached artwork column stores the "original" variant of its ladder --
// verified across 2,139,166 cached rows on the reference deployment, where
// "original" was the only variant present -- so an object at
// <dir>/<variant>.<hash>.<ext> is referenced exactly when the catalog holds
// <dir>/original.<hash>.<ext>. Reconstructing that lets the check be an
// indexed equality lookup instead of a scan.
//
// Returns false for anything that does not decompose, which the caller counts
// and skips. Refusing to guess is the point: an unrecognized key shape is the
// one case where deleting could destroy something this code does not model.
func parseArtworkObjectKey(info blobstore.ObjectInfo) (artworkObjectKey, bool) {
	dir, file := path.Split(info.Key)
	if dir == "" || file == "" {
		return artworkObjectKey{}, false
	}
	parts := strings.Split(file, ".")
	if len(parts) != 3 {
		return artworkObjectKey{}, false
	}
	variant, hash, ext := parts[0], parts[1], parts[2]
	if variant == "" || hash == "" || ext == "" {
		return artworkObjectKey{}, false
	}
	return artworkObjectKey{
		key:      info.Key,
		original: dir + "original." + hash + "." + ext,
		modified: info.ModTime,
	}, true
}

// referencedOriginals returns the subset of candidate original-variant paths
// that some catalog surface still holds, using the same union the garbage
// collector checks against so the sweep can never take a narrower view of
// "referenced" than the GC itself.
func (s *ArtworkStorageSweeper) referencedOriginals(ctx context.Context, paths []string) (map[string]struct{}, error) {
	referenced := make(map[string]struct{}, len(paths))
	if len(paths) == 0 {
		return referenced, nil
	}
	rows, err := s.pool.Query(ctx, "SELECT DISTINCT path FROM ("+artworkReferenceUnionSQL("$1")+") refs", paths)
	if err != nil {
		return nil, fmt.Errorf("artwork storage sweep: reference check: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("artwork storage sweep: scan reference: %w", err)
		}
		referenced[p] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artwork storage sweep: references: %w", err)
	}
	return referenced, nil
}

// scheduledOriginals returns the subset of candidate original-variant paths
// that the artwork revision GC has armed for collection: a candidate row with
// next_attempt_at set.
//
// This is not proof that a revision is garbage. The tracker registers every
// upload, and a displacement trigger re-arms a row whenever a path leaves one
// column, even if another still holds it. What it does establish is that the
// GC will reach the object and re-check its references before deleting
// anything. The sweep therefore never deletes on this signal. It only uses it
// to tell a page of queued garbage apart from a broken reference check, and
// leaves such a page to the GC.
//
// Live artwork the GC has confirmed is parked with next_attempt_at NULL and
// does not match here, so a reference check that stops seeing live artwork
// still produces an unexplained, lopsided page and still stops the sweep.
func (s *ArtworkStorageSweeper) scheduledOriginals(ctx context.Context, paths []string) (map[string]struct{}, error) {
	scheduled := make(map[string]struct{}, len(paths))
	if len(paths) == 0 {
		return scheduled, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT original_path FROM artwork_revision_gc_candidates
		WHERE original_path = ANY($1) AND next_attempt_at IS NOT NULL`, paths)
	if err != nil {
		return nil, fmt.Errorf("artwork storage sweep: GC schedule check: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("artwork storage sweep: scan GC schedule: %w", err)
		}
		scheduled[p] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artwork storage sweep: GC schedule: %w", err)
	}
	return scheduled, nil
}

// artworkSweepPageIsAnomalous reports whether unexplained unreferenced objects
// make up too much of a page to trust the reference check.
func artworkSweepPageIsAnomalous(unexplained, parsed int) bool {
	return parsed >= artworkSweepAnomalyFloor &&
		float64(unexplained) > artworkSweepAnomalyRatio*float64(parsed)
}

// SweepPrefix walks one prefix from the supplied continuation token, deleting
// unreferenced objects, and stops after maxPages. It returns the token to
// resume from; an empty token with PrefixDone set means the prefix is finished.
func (s *ArtworkStorageSweeper) SweepPrefix(ctx context.Context, prefix, token string, maxPages int) (ArtworkStorageSweepStats, error) {
	stats := ArtworkStorageSweepStats{NextToken: token}
	// An empty prefix lists the whole store, which on a local backend is one
	// root shared with subtitles, diagnostic bundles, job artifacts, and
	// avatars. parseArtworkObjectKey accepts any "a.b.c" filename, so a bundle
	// named like a revisioned variant would parse as unreferenced artwork and
	// be deleted. Callers name their prefixes; refuse the unbounded walk.
	if strings.TrimSpace(prefix) == "" {
		return stats, fmt.Errorf("artwork storage sweep: refusing to sweep an empty prefix")
	}
	if maxPages < 1 {
		maxPages = 1
	}

	// Only one node sweeps at a time. Another node holding the lock is the
	// normal case in a cluster, not an error: skip this run and leave its
	// checkpoint untouched rather than racing it.
	if s.pool != nil {
		lock, acquired, err := pglock.TryAcquire(ctx, s.pool, artworkStorageSweepAdvisoryLock)
		if err != nil {
			return stats, fmt.Errorf("artwork storage sweep: acquiring sweep lock: %w", err)
		}
		if !acquired {
			stats.Skipped = true
			return stats, nil
		}
		defer func() {
			if releaseErr := lock.Release(ctx); releaseErr != nil {
				slog.WarnContext(ctx, "artwork storage sweep: releasing sweep lock failed",
					"component", "metadata", "error", releaseErr)
			}
		}()
	}

	cutoff := s.now().Add(-artworkSweepMinAge)

	for page := 0; page < maxPages; page++ {
		infos, next, err := s.store.List(ctx, prefix, stats.NextToken, artworkSweepPageSize)
		if err != nil {
			return stats, fmt.Errorf("artwork storage sweep: list %s: %w", prefix, err)
		}
		stats.Pages++

		parsed := make([]artworkObjectKey, 0, len(infos))
		candidates := make([]string, 0, len(infos))
		for _, info := range infos {
			stats.Scanned++
			object, ok := parseArtworkObjectKey(info)
			if !ok {
				stats.Unparsable++
				continue
			}
			// An object younger than the age floor is skipped without ever
			// reaching the reference check, so a mid-write object cannot be
			// deleted even if the catalog has not caught up to it yet.
			//
			// A missing timestamp fails closed. Storage that does not report a
			// modification time gives no way to tell a just-written object from
			// an ancient one, and guessing "old" there would silently disable
			// the age floor for every object it applies to. Skipping costs a
			// little unreclaimed space; guessing costs freshly cached artwork.
			if object.modified.IsZero() || object.modified.After(cutoff) {
				stats.TooNew++
				continue
			}
			parsed = append(parsed, object)
			candidates = append(candidates, object.original)
		}

		referenced, err := s.lookup(ctx, candidates)
		if err != nil {
			return stats, err
		}

		doomed := make([]string, 0, len(parsed))
		doomedOriginals := make([]string, 0, len(parsed))
		for _, object := range parsed {
			if _, ok := referenced[object.original]; ok {
				stats.Referenced++
				continue
			}
			doomed = append(doomed, object.key)
			doomedOriginals = append(doomedOriginals, object.original)
		}

		// Fail closed on an implausible page rather than deleting on what is
		// more likely a broken reference check than a genuinely empty catalog.
		// A lopsided page is first checked against the GC's schedule. If that
		// accounts for it, the page is queued garbage: leave all of it to the
		// GC, which re-checks references before it deletes, and move on.
		if artworkSweepPageIsAnomalous(len(doomed), len(parsed)) {
			unexplained := len(doomed)
			if s.scheduled != nil {
				scheduled, err := s.scheduled(ctx, doomedOriginals)
				if err != nil {
					return stats, err
				}
				for _, original := range doomedOriginals {
					if _, ok := scheduled[original]; ok {
						unexplained--
					}
				}
			}
			if artworkSweepPageIsAnomalous(unexplained, len(parsed)) {
				stats.StoppedOnAnomaly = true
				return stats, fmt.Errorf(
					"artwork storage sweep: %d of %d objects on one page of %s looked unreferenced and %d of those are not scheduled for artwork GC; refusing to delete and stopping (check the catalog and the storage key prefix)",
					len(doomed), len(parsed), prefix, unexplained,
				)
			}
			stats.LeftToGC += len(doomed)
			doomed = nil
		}

		if len(doomed) > 0 {
			requested, deleted, delErr := s.deleteUnlessRecached(ctx, doomed, doomedOriginals)
			stats.Deleted += deleted
			stats.Held += len(doomed) - len(requested)
			if delErr != nil {
				// Move the cursor past this page anyway. The objects stay
				// unreferenced, so the next pass over this prefix retries them;
				// resuming at this page would fail on the same objects every
				// run and never reach the rest of the prefix or the ones after.
				stats.NextToken = next
				stats.PrefixDone = next == ""
				return stats, fmt.Errorf("artwork storage sweep: delete: %w", delErr)
			}
			if deleted != len(requested) {
				// A short count means per-object failures. The objects stay
				// unreferenced, so the next pass over this prefix retries
				// them; there is nothing to repair and nothing is lost.
				slog.WarnContext(ctx, "artwork storage sweep: partial delete",
					"component", "metadata", "prefix", prefix, "requested", len(requested), "deleted", deleted)
			}
		}

		stats.NextToken = next
		if next == "" {
			stats.PrefixDone = true
			return stats, nil
		}
	}
	return stats, nil
}

// deleteUnlessRecached deletes the doomed objects (keys[i] belongs to the
// revision originals[i]) under the same row locks as the revision GC, sparing
// any revision the image cache is caching again. It returns the keys it asked
// storage to delete.
//
// The cache registers a revision with the tracker, finds its content-addressed
// objects already stored, skips the upload, and publishes the path. Deleting
// after that check leaves the catalog pointing at missing artwork. So each
// revision's candidate row is held for the delete: a placeholder row for an
// untracked revision, a row lock for a tracked one. A tracker upsert arriving
// meanwhile waits until the objects are gone, and the cache then uploads them
// again. A row the tracker touched within the age floor means a cache pass may
// be about to publish the path, and a row locked elsewhere is the GC's to
// collect; their objects stay for a later pass or the GC. (Inserting the
// placeholders waits for an upsert already in flight, so its row then shows
// as recently touched.)
//
// The transaction always rolls back: it only holds locks, and rolling back
// drops the placeholders.
func (s *ArtworkStorageSweeper) deleteUnlessRecached(ctx context.Context, keys, originals []string) ([]string, int, error) {
	if s.pool == nil {
		deleted, err := s.store.Delete(ctx, keys)
		return keys, deleted, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("begin: %w", err)
	}
	defer func() {
		// Bounded like the GC's tombstone commit, so a broken connection
		// cannot hold the revisions after the sweep has given up.
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()

	rows, err := tx.Query(ctx, `
		INSERT INTO artwork_revision_gc_candidates (original_path, object_keys, not_before)
		SELECT p, ARRAY[p], now() FROM unnest($1::text[]) AS p
		ON CONFLICT (original_path) DO NOTHING
		RETURNING original_path`, originals)
	if err != nil {
		return nil, 0, fmt.Errorf("hold untracked revisions: %w", err)
	}
	placeholders, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, 0, fmt.Errorf("hold untracked revisions: %w", err)
	}
	// The placeholders were inserted at now(), so this never returns them. A
	// revision still inside the GC's grace period stays too.
	rows, err = tx.Query(ctx, `
		SELECT original_path FROM artwork_revision_gc_candidates
		WHERE original_path = ANY($1) AND updated_at < now() - make_interval(secs => $2)
			AND not_before <= now()
		FOR UPDATE SKIP LOCKED`, originals, artworkSweepMinAge.Seconds())
	if err != nil {
		return nil, 0, fmt.Errorf("lock revisions: %w", err)
	}
	locked, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, 0, fmt.Errorf("lock revisions: %w", err)
	}
	held := make(map[string]struct{}, len(placeholders)+len(locked))
	for _, p := range append(placeholders, locked...) {
		held[p] = struct{}{}
	}

	deletable := make([]string, 0, len(keys))
	for i, key := range keys {
		if _, ok := held[originals[i]]; ok {
			deletable = append(deletable, key)
		}
	}
	if len(deletable) == 0 {
		return nil, 0, nil
	}
	deleted, err := s.store.Delete(ctx, deletable)
	return deletable, deleted, err
}
