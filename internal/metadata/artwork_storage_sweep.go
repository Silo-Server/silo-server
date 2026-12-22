package metadata

import (
	"context"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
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
	SkipReason       string `json:"skip_reason,omitempty"`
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

func (s *ArtworkStorageSweeper) keysCaseSensitive(ctx context.Context, dir string) (bool, error) {
	reporter, ok := s.store.(blobstore.CaseSensitivityReporter)
	if !ok {
		return true, nil
	}
	return reporter.KeysCaseSensitive(ctx, dir)
}

// artworkObjectKey is a stored object decomposed into the parts that decide
// whether the catalog still references it.
type artworkObjectKey struct {
	key      string
	original string
	modified time.Time
}

// artworkObjectDirectories returns the store root followed by every directory
// component that participates in resolving key. A case-folded ancestor can
// alias a catalog path even when the immediate image-type directory is safe.
func artworkObjectDirectories(key string) []string {
	dir := path.Dir(key)
	dirs := make([]string, 1, strings.Count(dir, "/")+2)
	if dir == "." {
		return dirs
	}
	current := ""
	for _, component := range strings.Split(dir, "/") {
		current = path.Join(current, component)
		dirs = append(dirs, current)
	}
	return dirs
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
//
// The image cache always writes a ladder into a directory named for its image
// type (".../poster/w300.<hash>.webp"), so a key whose directory is not one is
// not cached artwork. That keeps the sweep off objects that only happen to have
// a three-part name, such as a diagnostic bundle ("<report>.tar.gz"), when a
// plugin's slug puts its artwork prefix on top of another namespace.
func parseArtworkObjectKey(info blobstore.ObjectInfo) (artworkObjectKey, bool) {
	object, ok := parseRevisionedObjectKey(info)
	if !ok || !inImageTypeDirectory(info.Key) {
		return artworkObjectKey{}, false
	}
	return object, true
}

// parseRevisionedObjectKey decomposes any <dir>/<variant>.<hash>.<ext> key,
// whatever its directory.
func parseRevisionedObjectKey(info blobstore.ObjectInfo) (artworkObjectKey, bool) {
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

func inImageTypeDirectory(key string) bool {
	return artworkkey.ImageTypeOf(key, "") != ""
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

// ArtworkSweepablePrefix reports whether the storage sweep may walk prefix: a
// single top-level segment with its trailing slash that is a valid store key
// and none of the namespaces holding objects other than cached artwork.
//
//   - Artwork links never serve backups, diagnostics, or catalog seeds, but a
//     plugin's slug can still put a GC row there, and a restore keeps copies of
//     overwritten artwork under backups/ in the artwork key shape that nothing
//     in the catalog references.
//   - The collection image namespaces hold collage rows next to uploads that
//     have no source to fetch again. No core image source caches there (a
//     plugin slug or an admin-chosen provider ID could, unvalidated), and the
//     sweep leaves them to their own cleanup.
//   - Library posters are uploads too, with no source to fetch again, and the
//     sweep leaves them to the revision GC as it does collection uploads. The
//     GC keeps a replaced or cleared versioned poster until its deadline, so
//     links already handed out keep working, and deletes an uploaded poster no
//     row names any longer. A poster a restore wrote, which has no GC row, stays
//     when nothing names it.
//
// Only lowercase names qualify, as every core and plugin-scheme prefix is. A
// local backend on a case-insensitive filesystem lists Mediux/ and mediux/ as
// one directory under whichever spelling was asked for, and the reference
// check matches catalog paths exactly, so artwork stored under the other
// spelling would look unreferenced.
func ArtworkSweepablePrefix(prefix string) bool {
	segment, rest, ok := strings.Cut(prefix, "/")
	if !ok || rest != "" || segment != strings.ToLower(segment) || blobstore.ValidateKey(segment) != nil {
		return false
	}
	return !blobstore.Unserved(segment) &&
		segment != blobstore.CollectionImageNamespace &&
		segment != blobstore.UserCollectionImageNamespace &&
		prefix != artworkkey.LibraryPosterPrefix
}

// Prefixes returns the sweepable top-level prefixes, each with its trailing
// slash, under which the artwork revision GC tracks revisions, sorted. It also
// returns, in lowercase, every name tracked under a spelling that isn't
// lowercase, so the caller can leave out a core prefix it would otherwise walk.
//
// Every image the cache stores registers in artwork_revision_gc_candidates
// before its objects are written, whichever provider supplied it, and a
// revision's row stays until the GC has deleted it. So these are the prefixes
// that hold cached artwork, including the one each image plugin gets from its
// URL scheme, without core naming any of them. The GC already deletes any of
// those revisions once no sweep surface references it; sweeping the same
// prefixes applies that rule to objects the GC never heard about.
//
// A name tracked under another spelling (an admin-chosen provider ID, say) is
// left out in every spelling: on a case-insensitive local filesystem they all
// list as one directory under the requested spelling, and the reference check
// matches catalog paths exactly.
//
// The query reads the whole table, so callers ask only when they need the next
// prefix, not on every run.
func (s *ArtworkStorageSweeper) Prefixes(ctx context.Context) (tracked, aliased []string, err error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT split_part(original_path, '/', 1)
		FROM artwork_revision_gc_candidates
		WHERE position('/' IN original_path) > 1`)
	if err != nil {
		return nil, nil, fmt.Errorf("artwork storage sweep: list tracked prefixes: %w", err)
	}
	defer rows.Close()
	var segments []string
	mixed := map[string]bool{}
	for rows.Next() {
		var segment string
		if err := rows.Scan(&segment); err != nil {
			return nil, nil, fmt.Errorf("artwork storage sweep: scan tracked prefix: %w", err)
		}
		segments = append(segments, segment)
		if lower := strings.ToLower(segment); lower != segment {
			mixed[lower] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("artwork storage sweep: tracked prefixes: %w", err)
	}
	for _, segment := range segments {
		if prefix := segment + "/"; !mixed[segment] && ArtworkSweepablePrefix(prefix) {
			tracked = append(tracked, prefix)
		}
	}
	for name := range mixed {
		aliased = append(aliased, name+"/")
	}
	slices.Sort(tracked)
	slices.Sort(aliased)
	return tracked, aliased, nil
}

// unscheduled returns how many of originals the artwork revision GC is not
// scheduled to collect: all of them when no schedule is available.
func (s *ArtworkStorageSweeper) unscheduled(ctx context.Context, originals []string) (int, error) {
	if s.scheduled == nil {
		return len(originals), nil
	}
	scheduled, err := s.scheduled(ctx, originals)
	if err != nil {
		return 0, err
	}
	n := len(originals)
	for _, original := range originals {
		if _, ok := scheduled[original]; ok {
			n--
		}
	}
	return n, nil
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
	// avatars; a restore's copies of overwritten artwork under backups/ even
	// have the artwork key shape. Callers name one sweepable prefix; refuse
	// anything else.
	if !ArtworkSweepablePrefix(prefix) {
		return stats, fmt.Errorf("artwork storage sweep: refusing to sweep %q, which is not a cached artwork prefix", prefix)
	}
	if maxPages < 1 {
		maxPages = 1
	}
	caseSensitive, err := s.keysCaseSensitive(ctx, "")
	if err != nil {
		return stats, fmt.Errorf("artwork storage sweep: checking root key semantics: %w", err)
	}
	if !caseSensitive {
		stats.Skipped = true
		stats.SkipReason = "Storage key casing is not safe for exact-path sweeping"
		return stats, nil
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
			stats.SkipReason = "Another node is already sweeping artwork storage"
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
		checkedDirs := make(map[string]struct{})
		infos, next, err := s.store.List(ctx, prefix, stats.NextToken, artworkSweepPageSize)
		if err != nil {
			return stats, fmt.Errorf("artwork storage sweep: list %s: %w", prefix, err)
		}

		parsed := make([]artworkObjectKey, 0, len(infos))
		offShape := 0
		candidates := make([]string, 0, len(infos))
		for _, info := range infos {
			stats.Scanned++
			object, ok := parseRevisionedObjectKey(info)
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
			// A revisioned name outside an image-type directory is never
			// deleted (see parseArtworkObjectKey), but it still counts toward
			// the anomaly guard as unexplained: leaving it out could shrink a
			// lopsided page below the guard's floor.
			if !inImageTypeDirectory(object.key) {
				stats.Unparsable++
				offShape++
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

		// Check every path component of deletion candidates before the anomaly
		// guard. An unsafe path must preserve this page's continuation token,
		// while a safe anomalous page keeps the existing prefix-cycling policy.
		// Results are reused only within this page so a remount between pages is
		// observed before another deletion.
		for _, key := range doomed {
			for _, dir := range artworkObjectDirectories(key) {
				if _, checked := checkedDirs[dir]; checked {
					continue
				}
				caseSensitive, err := s.keysCaseSensitive(ctx, dir)
				if err != nil {
					return stats, fmt.Errorf("artwork storage sweep: checking key semantics for %q: %w", dir, err)
				}
				if !caseSensitive {
					stats.Skipped = true
					stats.SkipReason = "Storage key casing is not safe for exact-path sweeping"
					return stats, nil
				}
				checkedDirs[dir] = struct{}{}
			}
		}

		// Fail closed on an implausible page rather than deleting on what is
		// more likely a broken reference check than a genuinely empty catalog.
		// A lopsided page is first checked against the GC's schedule. If that
		// accounts for it, the page is queued garbage: leave all of it to the
		// GC, which re-checks references before it deletes, and move on.
		if artworkSweepPageIsAnomalous(len(doomed)+offShape, len(parsed)+offShape) {
			unexplained, err := s.unscheduled(ctx, doomedOriginals)
			if err != nil {
				return stats, err
			}
			if artworkSweepPageIsAnomalous(unexplained+offShape, len(parsed)+offShape) {
				stats.StoppedOnAnomaly = true
				return stats, fmt.Errorf(
					"artwork storage sweep: %d of %d objects on one page of %s looked unreferenced and %d of those are not scheduled for artwork GC; refusing to delete and stopping (check the catalog and the storage key prefix)",
					len(doomed)+offShape, len(parsed)+offShape, prefix, unexplained+offShape,
				)
			}
			stats.LeftToGC += len(doomed)
			doomed = nil
		}

		stats.Pages++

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
