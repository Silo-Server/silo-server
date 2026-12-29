package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
)

// Retry parameters for the bulk-reset UPDATEs below. They run concurrently
// with per-item writes from ordinary metadata refresh jobs touching the same
// tables (media_items, media_files) in a different row order, which is a real,
// observed deadlock source (SQLSTATE 40P01) — not a hypothetical one.
var (
	artworkReconcileDeadlockMaxAttempts = 5
	artworkReconcileDeadlockBaseBackoff = 100 * time.Millisecond
)

// artworkReconcileBulkBatchSize bounds how many rows one bulk-reset statement
// touches.
//
// These resets were originally single full-table UPDATEs. On a large library
// that is one statement holding row locks on every matching row for as long as
// it runs — an observed 1h51m on media_items, during which 12 of 16 pool
// connections sat blocked behind it and ordinary playback/metadata writes
// stalled. Retrying on deadlock (above) treats the symptom; the lock footprint
// is the cause.
//
// Batching bounds that footprint: each statement locks at most this many rows
// and commits, so concurrent writers interleave instead of queueing behind a
// table-wide writer. The loop is self-terminating because both SET clauses
// falsify the predicate that selected the row — resetSet writes the provider
// URL into pathCol (which cachedPredicate excludes via NOT LIKE '%://%'), and
// clearSet empties it.
//
// A var, not a const, so DB tests can shrink it to exercise the multi-batch
// path without seeding thousands of rows.
var artworkReconcileBulkBatchSize = 5000

// retryOnDeadlock runs op, retrying when Postgres reports a deadlock (40P01)
// or serialization failure (40001), with exponential backoff. It returns
// immediately for any other error, and honors context cancellation between
// attempts.
func retryOnDeadlock(ctx context.Context, op func() error) error {
	backoff := artworkReconcileDeadlockBaseBackoff
	for attempt := 1; ; attempt++ {
		err := op()
		if err == nil {
			return nil
		}
		var pgErr *pgconn.PgError
		if attempt < artworkReconcileDeadlockMaxAttempts && errors.As(err, &pgErr) &&
			(pgErr.Code == "40P01" || pgErr.Code == "40001") {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			backoff *= 2
			continue
		}
		return err
	}
}

// ArtworkObjectChecker is the storage surface used to verify artwork objects.
type ArtworkObjectChecker interface {
	Stat(context.Context, string) (blobstore.ObjectInfo, error)
}

// nonProviderImageSchemesSQL mirrors isNonProviderImageScheme for use inside
// SQL predicates: source paths with these schemes cannot be re-downloaded.
const nonProviderImageSchemesSQL = `ARRAY['s3://%', 'file://%', 'nfo+%', 'local://%', 'upload://%', 'generated://%']`

const (
	artworkReconcileSampleTarget = 200
	artworkReconcileBatchSize    = 500
	artworkReconcileHeadWorkers  = 16
	artworkReconcileHeadTimeout  = 15 * time.Second
	artworkReconcileErrorBudget  = 200
	// artworkReconcileBulkThreshold: when at least this fraction of sampled
	// objects is missing, skip per-row verification for the large regenerable
	// surfaces and reset every cached row.
	artworkReconcileBulkThreshold = 0.95
	// artworkReconcileBulkMinSample: bulk reset additionally requires this
	// many *successful* probe samples. A probe degraded by transport errors
	// (errored requests are excluded from the sample) must not bulk-reset the
	// catalog off a handful of surviving 404s; small catalogs below this bar
	// simply take the per-row verify path, which is cheap at that size.
	artworkReconcileBulkMinSample = 25
)

// ArtworkReconcileStats summarizes one reconcile run.
type ArtworkReconcileStats struct {
	Mode          string `json:"mode"` // "verify" or "bulk_reset"
	Sampled       int    `json:"sampled"`
	SampleMissing int    `json:"sample_missing"`
	Checked       int    `json:"checked"`
	Verified      int    `json:"verified"`
	Requeued      int    `json:"requeued"` // reset to provider source; an explicit backfill may cache it again
	Cleared       int    `json:"cleared"`  // no re-downloadable source; refilled by scans/enrichment or re-uploaded by an admin
	Errors        int    `json:"errors"`
	// SweepErrors is the subset of Errors from the sweep itself (skipped
	// rows). Probe errors don't reduce sweep completeness — probed keys are
	// re-checked by the sweep — so callers deciding whether the reconcile
	// fully covered the catalog must look here, not at Errors.
	SweepErrors int `json:"sweep_errors"`
	// Unrecovered counts rows kept with a published size missing and no
	// provider source to make it again: an upload, sidecar, or generated image.
	Unrecovered int `json:"unrecovered"`
}

// Artwork reconcile modes are serialized in task result data and checkpoints.
const (
	ArtworkReconcileModeVerify    = "verify"
	ArtworkReconcileModeBulkReset = "bulk_reset"

	artworkReconcileCheckpointVersion = 1
)

// ArtworkReconcileCheckpoint is the durable position of a verify-mode sweep.
// It is safe to persist after a batch because all row repairs in that batch
// have already completed. Replaying the previous checkpoint after a crash is
// harmless: object checks and guarded updates are idempotent.
type ArtworkReconcileCheckpoint struct {
	Version       int                   `json:"version"`
	Totals        []int                 `json:"totals"`
	ChapterTotal  int                   `json:"chapter_total"`
	SurfaceIndex  int                   `json:"surface_index"`
	SurfaceCursor []string              `json:"surface_cursor,omitempty"`
	SurfaceDone   int                   `json:"surface_done"`
	Done          int                   `json:"done"`
	ChapterCursor int64                 `json:"chapter_cursor"`
	ChapterDone   int                   `json:"chapter_done"`
	Finished      bool                  `json:"finished"`
	Stats         ArtworkReconcileStats `json:"stats"`
}

func (c *ArtworkReconcileCheckpoint) valid(surfaceCount int) bool {
	if c == nil || c.Version != artworkReconcileCheckpointVersion || c.Stats.Mode != ArtworkReconcileModeVerify {
		return false
	}
	if len(c.Totals) != surfaceCount || c.SurfaceIndex < 0 || c.SurfaceIndex > surfaceCount+1 {
		return false
	}
	for _, total := range c.Totals {
		if total < 0 {
			return false
		}
	}
	if c.Done < 0 || c.SurfaceDone < 0 || c.ChapterDone < 0 || c.ChapterTotal < 0 || c.ChapterCursor < 0 {
		return false
	}
	if c.Finished != (c.SurfaceIndex == surfaceCount+1) {
		return false
	}
	if c.SurfaceIndex < surfaceCount && len(c.SurfaceCursor) > 0 && len(c.SurfaceCursor) != len(artworkSweepSurfaces()[c.SurfaceIndex].keyCols) {
		return false
	}
	return true
}

// Complete reports whether a checkpoint covers every regular surface and the
// chapter-thumbnail pass.
func (c ArtworkReconcileCheckpoint) Complete() bool { return c.Finished }

// artworkSweepSurface describes one cached-path column the reconciler sweeps.
type artworkSweepKeyKind uint8

const (
	artworkSweepKeyText artworkSweepKeyKind = iota
	artworkSweepKeyInt64
)

type artworkSweepKey struct {
	column string
	kind   artworkSweepKeyKind
}

func textSweepKey(column string) artworkSweepKey {
	return artworkSweepKey{column: column, kind: artworkSweepKeyText}
}

func int64SweepKey(column string) artworkSweepKey {
	return artworkSweepKey{column: column, kind: artworkSweepKeyInt64}
}

func (k artworkSweepKey) parse(raw string) (any, error) {
	switch k.kind {
	case artworkSweepKeyText:
		return raw, nil
	case artworkSweepKeyInt64:
		return strconv.ParseInt(raw, 10, 64)
	default:
		return nil, fmt.Errorf("unknown artwork sweep key kind %d", k.kind)
	}
}

type artworkSweepSurface struct {
	name    string
	table   string
	keyCols []artworkSweepKey // native indexed columns; must form a unique order
	pathCol string
	// sourceCol holds the original source the row can be reset to. Empty for
	// surfaces without a re-downloadable source; their rows are always cleared.
	sourceCol string
	// clearSet is the SQL SET fragment applied when a row has no usable
	// source: it must clear pathCol and whatever companion state the owning
	// pipeline needs to refill the image.
	clearSet string
	// alwaysVerify forces per-row HEAD verification even in bulk-reset mode.
	// Used for small tables holding admin/user uploads, where a blind reset
	// would discard the last pointer to an object that survived migration.
	alwaysVerify bool
	// filter, when set, narrows the surface to rows matching this SQL
	// predicate.
	filter string
}

func (s artworkSweepSurface) keyColumnNames() []string {
	columns := make([]string, len(s.keyCols))
	for i, key := range s.keyCols {
		columns[i] = key.column
	}
	return columns
}

func (s artworkSweepSurface) keySelectExpressions() []string {
	expressions := make([]string, len(s.keyCols))
	for i, key := range s.keyCols {
		// Cursors are serialized as strings so they can also be persisted by
		// callers. The native column remains untouched in WHERE / ORDER BY,
		// preserving primary-key index scans for numeric identifiers.
		expressions[i] = fmt.Sprintf("(%s)::text", key.column)
	}
	return expressions
}

func (s artworkSweepSurface) parseKeys(raw []string) ([]any, error) {
	if len(raw) != len(s.keyCols) {
		return nil, fmt.Errorf("got %d cursor values, want %d", len(raw), len(s.keyCols))
	}
	values := make([]any, len(raw))
	for i, value := range raw {
		parsed, err := s.keyCols[i].parse(value)
		if err != nil {
			return nil, fmt.Errorf("parsing %s cursor %q: %w", s.keyCols[i].column, value, err)
		}
		values[i] = parsed
	}
	return values, nil
}

// cachedPredicate selects rows whose path is an artwork storage key. Provider
// URLs ('%://%') and app-relative paths ('/%') are excluded: the latter are
// bundled frontend assets such as "/images/collection-templates/x.jpg", which
// have nothing in storage behind them and which blobstore.ValidateKey rejects
// outright, so checking them would fail every sweep with "invalid key".
func (s artworkSweepSurface) cachedPredicate() string {
	predicate := fmt.Sprintf(
		`coalesce(%s, '') NOT IN ('', '-') AND %s NOT LIKE '%%://%%' AND %s NOT LIKE '/%%'`,
		s.pathCol, s.pathCol, s.pathCol,
	)
	if s.filter != "" {
		predicate += " AND (" + s.filter + ")"
	}
	return predicate
}

// uploadedSourcePredicate holds for rows whose source is an image an admin
// uploaded, which no pipeline can fetch again.
func (s artworkSweepSurface) uploadedSourcePredicate() string {
	if s.sourceCol == "" {
		return "FALSE"
	}
	return fmt.Sprintf(`lower(coalesce(%s, '')) LIKE '%s%%'`, s.sourceCol, uploadedImageSourcePrefix)
}

func (s artworkSweepSurface) remoteSourcePredicate() string {
	if s.sourceCol == "" {
		return "FALSE"
	}
	return fmt.Sprintf(
		`coalesce(%s, '') LIKE '%%://%%' AND lower(%s) NOT LIKE ALL (%s)`,
		s.sourceCol, s.sourceCol, nonProviderImageSchemesSQL,
	)
}

func (s artworkSweepSurface) resetSet() string {
	return fmt.Sprintf(`%s = %s, updated_at = NOW()`, s.pathCol, s.sourceCol)
}

// ArtworkColumn names a table column that holds a cached artwork key and the
// column beside it that holds the image's source.
type ArtworkColumn struct {
	Table        string
	PathColumn   string
	SourceColumn string
}

// UploadedArtworkColumns lists every artwork slot whose source can be an image
// an admin uploaded (upload://). Those bytes exist only in artwork storage, so
// backups copy the keys these columns hold whenever the source is an upload.
func UploadedArtworkColumns() []ArtworkColumn {
	var columns []ArtworkColumn
	for _, s := range artworkSweepSurfaces() {
		if s.sourceCol != "" {
			columns = append(columns, ArtworkColumn{Table: s.table, PathColumn: s.pathCol, SourceColumn: s.sourceCol})
		}
	}
	return columns
}

// IsUploadedSourceSQL is the SQL pattern an uploaded image's source matches,
// for LIKE on a lowercased source column.
const IsUploadedSourceSQL = uploadedImageSourcePrefix + "%"

// artworkSweepSurfaces lists every cached-artwork destination in the public
// bucket that lives in a plain table column.
//
// The metadata surfaces are kept in sync with EnqueueExistingProviderArtwork:
// resetting a path column here is what makes that query pick the row up
// again. Clearing media_items artwork also nulls last_refreshed so the book
// enrichment sweeps (which require last_refreshed IS NULL) re-extract
// embedded covers.
//
// Chapter thumbnails (JSONB on media_files) and branding assets
// (server_settings refs) have bespoke sweeps and are not listed here.
func artworkSweepSurfaces() []artworkSweepSurface {
	const (
		mediaItemsTable             = "media_items"
		mediaItemLocalizationsTable = "media_item_localizations"
		peopleTable                 = "people"
		posterPathColumn            = "poster_path"
		posterSourcePathColumn      = "poster_source_path"
		backdropSourcePathColumn    = "backdrop_source_path"
		logoSourcePathColumn        = "logo_source_path"
	)
	itemClear := func(pathCol string) string {
		return fmt.Sprintf(`%s = '', last_refreshed = NULL, updated_at = NOW()`, pathCol)
	}
	plainClear := func(pathCol string) string {
		return fmt.Sprintf(`%s = '', updated_at = NOW()`, pathCol)
	}
	return []artworkSweepSurface{
		{name: "item posters", table: mediaItemsTable, keyCols: []artworkSweepKey{textSweepKey("content_id")}, pathCol: posterPathColumn, sourceCol: posterSourcePathColumn, clearSet: itemClear(posterPathColumn)},
		{name: "item backdrops", table: mediaItemsTable, keyCols: []artworkSweepKey{textSweepKey("content_id")}, pathCol: "backdrop_path", sourceCol: backdropSourcePathColumn, clearSet: itemClear("backdrop_path")},
		{name: "item logos", table: mediaItemsTable, keyCols: []artworkSweepKey{textSweepKey("content_id")}, pathCol: "logo_path", sourceCol: logoSourcePathColumn, clearSet: itemClear("logo_path")},
		// Banners, thumbs, clear art and disc art reset like the slots above:
		// a provider copy goes back to its source for the backfill to cache
		// again, and a sidecar copy is cleared so the item's next refresh
		// queues it.
		{name: "item banners", table: mediaItemsTable, keyCols: []artworkSweepKey{textSweepKey("content_id")}, pathCol: "banner_path", sourceCol: "banner_source_path", clearSet: itemClear("banner_path")},
		{name: "item thumbs", table: mediaItemsTable, keyCols: []artworkSweepKey{textSweepKey("content_id")}, pathCol: "thumb_path", sourceCol: "thumb_source_path", clearSet: itemClear("thumb_path")},
		{name: "item clear art", table: mediaItemsTable, keyCols: []artworkSweepKey{textSweepKey("content_id")}, pathCol: "clearart_path", sourceCol: "clearart_source_path", clearSet: itemClear("clearart_path")},
		{name: "item disc art", table: mediaItemsTable, keyCols: []artworkSweepKey{textSweepKey("content_id")}, pathCol: "disc_path", sourceCol: "disc_source_path", clearSet: itemClear("disc_path")},
		// Extra backdrops are local sidecars only (planExtraBackdrops), so
		// there is no provider source to reset to.
		{name: "item extra backdrops", table: "media_item_backdrops", keyCols: []artworkSweepKey{int64SweepKey("id")}, pathCol: "path", clearSet: `path = '', thumbhash = ''`},
		{name: "localized item posters", table: mediaItemLocalizationsTable, keyCols: []artworkSweepKey{textSweepKey("content_id"), textSweepKey("language")}, pathCol: posterPathColumn, sourceCol: posterSourcePathColumn, clearSet: plainClear(posterPathColumn)},
		{name: "localized item backdrops", table: mediaItemLocalizationsTable, keyCols: []artworkSweepKey{textSweepKey("content_id"), textSweepKey("language")}, pathCol: "backdrop_path", sourceCol: backdropSourcePathColumn, clearSet: plainClear("backdrop_path")},
		{name: "localized item logos", table: mediaItemLocalizationsTable, keyCols: []artworkSweepKey{textSweepKey("content_id"), textSweepKey("language")}, pathCol: "logo_path", sourceCol: logoSourcePathColumn, clearSet: plainClear("logo_path")},
		{name: "season posters", table: "seasons", keyCols: []artworkSweepKey{textSweepKey("content_id")}, pathCol: posterPathColumn, sourceCol: posterSourcePathColumn, clearSet: plainClear(posterPathColumn)},
		{name: "season backdrops", table: "seasons", keyCols: []artworkSweepKey{textSweepKey("content_id")}, pathCol: "backdrop_path", sourceCol: backdropSourcePathColumn, clearSet: plainClear("backdrop_path")},
		{name: "localized season posters", table: "season_localizations", keyCols: []artworkSweepKey{textSweepKey("season_content_id"), textSweepKey("language")}, pathCol: posterPathColumn, sourceCol: posterSourcePathColumn, clearSet: plainClear(posterPathColumn)},
		{name: "episode stills", table: "episodes", keyCols: []artworkSweepKey{textSweepKey("content_id")}, pathCol: "still_path", sourceCol: "still_source_path", clearSet: plainClear("still_path")},
		// Local extra images come from a sidecar or a generated frame, not a
		// provider: clearing the source too makes the next scan copy the
		// sidecar again, or the extra stills task take the frame again.
		{name: "extra stills", table: "media_extras", keyCols: []artworkSweepKey{textSweepKey("content_id")}, pathCol: "still_path", clearSet: `still_path = '', still_source = '', still_thumbhash = '', still_retry_after = NULL, updated_at = NOW()`},
		{name: "person photos", table: peopleTable, keyCols: []artworkSweepKey{int64SweepKey("id")}, pathCol: "photo_path", sourceCol: "photo_source_path", clearSet: plainClear("photo_path")},
		// Movie box set artwork; a reset row is served from TMDB until the box
		// set sync caches it again.
		{name: "box set posters", table: "tmdb_movie_collections", keyCols: []artworkSweepKey{int64SweepKey("tmdb_collection_id")}, pathCol: posterPathColumn, sourceCol: posterSourcePathColumn, clearSet: `poster_path = '', poster_thumbhash = '', updated_at = NOW()`},
		{name: "box set backdrops", table: "tmdb_movie_collections", keyCols: []artworkSweepKey{int64SweepKey("tmdb_collection_id")}, pathCol: "backdrop_path", sourceCol: backdropSourcePathColumn, clearSet: `backdrop_path = '', backdrop_thumbhash = '', updated_at = NOW()`},

		// Admin/user uploads: no re-downloadable source. Clearing falls back
		// to the generated collage (collections) or the default tile (library
		// posters); admins re-upload anything they want back. alwaysVerify
		// protects surviving uploads from blind bulk resets.
		{name: "collection posters", table: "library_collections", keyCols: []artworkSweepKey{textSweepKey("id")}, pathCol: "poster_url", clearSet: `poster_url = '', poster_thumbhash = '', poster_auto_generated = FALSE, poster_from_template = FALSE, updated_at = NOW()`, alwaysVerify: true},
		{name: "collection backdrops", table: "library_collections", keyCols: []artworkSweepKey{textSweepKey("id")}, pathCol: "backdrop_url", clearSet: `backdrop_url = '', backdrop_thumbhash = '', updated_at = NOW()`, alwaysVerify: true},
		// Generated collection collages. A cleared row reads as a missing
		// collage, which the next viewer's read rebuilds.
		{name: "collection collages", table: "library_collection_poster_variants", keyCols: []artworkSweepKey{textSweepKey("collection_id"), textSweepKey("variant_key")}, pathCol: "poster_path", clearSet: `poster_path = '', poster_thumbhash = ''`, alwaysVerify: true},
		{name: "user collection posters", table: "user_personal_collections", keyCols: []artworkSweepKey{textSweepKey("id")}, pathCol: "poster_url", clearSet: `poster_url = '', poster_thumbhash = '', updated_at = NOW()`, alwaysVerify: true},
		{name: "user collection collages", table: "user_personal_collection_poster_variants", keyCols: []artworkSweepKey{int64SweepKey("user_id"), textSweepKey("collection_id"), textSweepKey("variant_key")}, pathCol: "poster_path", clearSet: `poster_path = '', poster_thumbhash = ''`, alwaysVerify: true},
		{name: "library posters", table: "media_folders", keyCols: []artworkSweepKey{int64SweepKey("id")}, pathCol: posterPathColumn, clearSet: `poster_path = ''`, alwaysVerify: true},
		// Posters uploaded for arranged seasons (episode ordering): held by the
		// arrangement and its uploads even while no season row shows them,
		// such as when the series uses another layout. A cleared upload must
		// be uploaded again.
		{name: "arranged season posters", table: "series_custom_seasons", keyCols: []artworkSweepKey{textSweepKey("series_id"), int64SweepKey("number")}, pathCol: posterPathColumn, clearSet: `poster_path = '', poster_source = '', poster_thumbhash = ''`, alwaysVerify: true},
		{name: "arranged season poster uploads", table: "series_custom_season_uploads", keyCols: []artworkSweepKey{textSweepKey("series_id"), textSweepKey("source")}, pathCol: "path", clearSet: `path = '', thumbhash = ''`, alwaysVerify: true},
		// Live TV images in object storage (channellogo.Shared). A cleared
		// row is an image not stored: list reads hand out the server's route
		// again, which fetches it from its source and stores it anew.
		{name: "live TV images", table: "tv_image_objects", keyCols: []artworkSweepKey{textSweepKey("kind"), textSweepKey("digest")}, pathCol: "original_key", clearSet: `original_key = ''`},
	}
}

// ArtworkCacheReconciler verifies cached artwork keys against the public S3
// bucket and resets rows whose objects are missing, so the existing pipelines
// (image cache queue, book enrichment, chapter thumbnail backfill, collection
// collage generation) rebuild them in the currently configured storage.
type ArtworkCacheReconciler struct {
	pool *pgxpool.Pool
	s3   ArtworkObjectChecker
}

func NewArtworkCacheReconciler(pool *pgxpool.Pool, s3 ArtworkObjectChecker) *ArtworkCacheReconciler {
	if pool == nil || s3 == nil {
		return nil
	}
	return &ArtworkCacheReconciler{pool: pool, s3: s3}
}

// Run executes a full reconcile: probe, then either a bulk reset or a
// per-row verification sweep. It returns an error (leaving the storage
// fingerprint untouched at the caller) when storage cannot be reached or the
// error budget is exhausted, and never resets rows on the basis of transport
// errors.
func (r *ArtworkCacheReconciler) Run(ctx context.Context, progress func(percent float64, message string)) (ArtworkReconcileStats, error) {
	return r.RunResumable(ctx, nil, nil, progress)
}

// RunResumable executes the same reconcile while persisting a safe cursor
// after every completed verify batch. A nil checkpoint starts a fresh probe;
// a nil saver retains the legacy in-memory-only behavior.
func (r *ArtworkCacheReconciler) RunResumable(
	ctx context.Context,
	checkpoint *ArtworkReconcileCheckpoint,
	save func(ArtworkReconcileCheckpoint) error,
	progress func(percent float64, message string),
) (ArtworkReconcileStats, error) {
	stats := ArtworkReconcileStats{Mode: ArtworkReconcileModeVerify}
	if r == nil || r.pool == nil || r.s3 == nil {
		return stats, fmt.Errorf("artwork reconcile: not configured")
	}
	if progress == nil {
		progress = func(float64, string) {}
	}

	surfaces := artworkSweepSurfaces()
	if checkpoint != nil && checkpoint.valid(len(surfaces)) {
		resumed := cloneArtworkReconcileCheckpoint(*checkpoint)
		if resumed.Complete() {
			return resumed.Stats, nil
		}
		return r.runVerifySweep(ctx, surfaces, resumed, save, progress)
	}

	// Probe before anything else: it decides the mode, and in bulk mode the
	// per-surface count(*) queries (full scans on unindexable predicates)
	// are never needed — bulk resets report their own RowsAffected.
	progress(0, "Probing object storage")
	if err := r.probe(ctx, surfaces, &stats); err != nil {
		return stats, err
	}
	if stats.Sampled == 0 {
		progress(100, "No cached artwork to verify")
		return stats, nil
	}

	if shouldBulkReset(stats.Sampled, stats.SampleMissing) {
		stats.Mode = ArtworkReconcileModeBulkReset
		progress(5, fmt.Sprintf("Probe found %d/%d objects missing; resetting cached artwork", stats.SampleMissing, stats.Sampled))
		steps := len(surfaces) + 1
		for i, s := range surfaces {
			pct := 5 + 90*float64(i+1)/float64(steps)
			if s.alwaysVerify {
				// Small upload-holding tables: never blind-reset; a surviving
				// upload's row is the last pointer to its object.
				if err := r.sweepSurface(ctx, s, &stats, func(done int) {
					progress(pct, fmt.Sprintf("Verifying %s (%d rows)", s.name, done))
				}); err != nil {
					return stats, err
				}
				continue
			}
			if err := r.bulkResetSurface(ctx, s, &stats); err != nil {
				return stats, err
			}
			progress(pct, fmt.Sprintf("Reset %s", s.name))
		}
		if err := r.bulkResetChapterThumbnails(ctx, &stats); err != nil {
			return stats, err
		}
		progress(95, "Reset chapter thumbnails")
		return stats, nil
	}

	// Verify mode: count cached rows once so progress has a denominator.
	progress(2, "Counting cached artwork")
	totals := make([]int, len(surfaces))
	total := 0
	for i, s := range surfaces {
		n, err := r.countCached(ctx, s)
		if err != nil {
			return stats, err
		}
		totals[i] = n
		total += n
	}
	chapterTotal, err := r.countChapterThumbnailFiles(ctx)
	if err != nil {
		return stats, err
	}
	total += chapterTotal
	if total == 0 {
		progress(100, "No cached artwork to verify")
		return stats, nil
	}

	checkpoint = &ArtworkReconcileCheckpoint{
		Version:      artworkReconcileCheckpointVersion,
		Totals:       totals,
		ChapterTotal: chapterTotal,
		Stats:        stats,
	}
	if err := saveArtworkReconcileCheckpoint(save, *checkpoint); err != nil {
		return stats, fmt.Errorf("artwork reconcile: saving initial checkpoint: %w", err)
	}
	return r.runVerifySweep(ctx, surfaces, *checkpoint, save, progress)
}

func (r *ArtworkCacheReconciler) runVerifySweep(
	ctx context.Context,
	surfaces []artworkSweepSurface,
	checkpoint ArtworkReconcileCheckpoint,
	save func(ArtworkReconcileCheckpoint) error,
	progress func(percent float64, message string),
) (ArtworkReconcileStats, error) {
	return runArtworkVerifySweep(ctx, r, surfaces, checkpoint, save, progress)
}

// artworkVerifySweeper separates the checkpoint state machine from its
// database and object-storage work. Keeping that boundary small makes restart
// behavior testable without a live PostgreSQL database.
type artworkVerifySweeper interface {
	sweepSurfaceFrom(
		context.Context,
		artworkSweepSurface,
		*ArtworkReconcileStats,
		[]string,
		int,
		func([]string, int, bool) error,
	) error
	sweepChapterThumbnailsFrom(
		context.Context,
		*ArtworkReconcileStats,
		int64,
		int,
		func(int64, int, bool) error,
	) error
}

func runArtworkVerifySweep(
	ctx context.Context,
	sweeper artworkVerifySweeper,
	surfaces []artworkSweepSurface,
	checkpoint ArtworkReconcileCheckpoint,
	save func(ArtworkReconcileCheckpoint) error,
	progress func(percent float64, message string),
) (ArtworkReconcileStats, error) {
	stats := checkpoint.Stats
	total := checkpoint.ChapterTotal
	for _, count := range checkpoint.Totals {
		total += count
	}
	if total == 0 {
		progress(100, "No cached artwork to verify")
		return stats, nil
	}

	runtimeDone := checkpoint.Done
	startSurface := checkpoint.SurfaceIndex
	for i := startSurface; i < len(surfaces); i++ {
		s := surfaces[i]
		cursor := []string(nil)
		surfaceDone := 0
		if i == startSurface {
			cursor = append(cursor, checkpoint.SurfaceCursor...)
			surfaceDone = checkpoint.SurfaceDone
		}
		if checkpoint.Totals[i] == 0 {
			runtimeDone += checkpoint.Totals[i]
			checkpoint.SurfaceIndex = i + 1
			checkpoint.SurfaceCursor = nil
			checkpoint.SurfaceDone = 0
			checkpoint.Done = runtimeDone
			checkpoint.Stats = stats
			if err := saveArtworkReconcileCheckpoint(save, checkpoint); err != nil {
				return stats, fmt.Errorf("artwork reconcile: advancing empty %s checkpoint: %w", s.name, err)
			}
			continue
		}

		if surfaceDone > 0 {
			pct := 5 + 90*float64(runtimeDone+surfaceDone)/float64(total)
			progress(pct, fmt.Sprintf("Resuming %s (%d/%d overall)", s.name, runtimeDone+surfaceDone, total))
		}
		if err := sweeper.sweepSurfaceFrom(ctx, s, &stats, cursor, surfaceDone,
			func(batchCursor []string, batchDone int, batchCheckpointable bool) error {
				pct := 5 + 90*float64(runtimeDone+batchDone)/float64(total)
				progress(pct, fmt.Sprintf("Verifying %s (%d/%d overall)", s.name, runtimeDone+batchDone, total))
				if !batchCheckpointable && save != nil {
					return fmt.Errorf("storage errors in %s batch; stopping at the last saved checkpoint", s.name)
				}
				checkpoint.SurfaceIndex = i
				checkpoint.SurfaceCursor = append([]string(nil), batchCursor...)
				checkpoint.SurfaceDone = batchDone
				checkpoint.Done = runtimeDone
				checkpoint.Stats = stats
				if err := saveArtworkReconcileCheckpoint(save, checkpoint); err != nil {
					return fmt.Errorf("saving %s batch checkpoint: %w", s.name, err)
				}
				return nil
			}); err != nil {
			return stats, err
		}
		runtimeDone += checkpoint.Totals[i]
		checkpoint.SurfaceIndex = i + 1
		checkpoint.SurfaceCursor = nil
		checkpoint.SurfaceDone = 0
		checkpoint.Done = runtimeDone
		checkpoint.Stats = stats
		if err := saveArtworkReconcileCheckpoint(save, checkpoint); err != nil {
			return stats, fmt.Errorf("artwork reconcile: completing %s checkpoint: %w", s.name, err)
		}
	}

	chapterCursor := int64(0)
	chapterDone := 0
	if startSurface >= len(surfaces) {
		chapterCursor = checkpoint.ChapterCursor
		chapterDone = checkpoint.ChapterDone
	}
	if checkpoint.ChapterTotal > 0 {
		if chapterDone > 0 {
			pct := 5 + 90*float64(runtimeDone+chapterDone)/float64(total)
			progress(pct, fmt.Sprintf("Resuming chapter thumbnails (%d/%d overall)", runtimeDone+chapterDone, total))
		}
		if err := sweeper.sweepChapterThumbnailsFrom(ctx, &stats, chapterCursor, chapterDone,
			func(batchCursor int64, batchDone int, batchCheckpointable bool) error {
				pct := 5 + 90*float64(runtimeDone+batchDone)/float64(total)
				progress(pct, fmt.Sprintf("Verifying chapter thumbnails (%d/%d overall)", runtimeDone+batchDone, total))
				if !batchCheckpointable && save != nil {
					return fmt.Errorf("storage errors in chapter-thumbnail batch; stopping at the last saved checkpoint")
				}
				checkpoint.SurfaceIndex = len(surfaces)
				checkpoint.SurfaceCursor = nil
				checkpoint.SurfaceDone = 0
				checkpoint.Done = runtimeDone
				checkpoint.ChapterCursor = batchCursor
				checkpoint.ChapterDone = batchDone
				checkpoint.Stats = stats
				if err := saveArtworkReconcileCheckpoint(save, checkpoint); err != nil {
					return fmt.Errorf("saving chapter-thumbnail checkpoint: %w", err)
				}
				return nil
			}); err != nil {
			return stats, err
		}
	}
	checkpoint.SurfaceIndex = len(surfaces) + 1
	checkpoint.Done = runtimeDone
	checkpoint.Finished = true
	checkpoint.Stats = stats
	if err := saveArtworkReconcileCheckpoint(save, checkpoint); err != nil {
		return stats, fmt.Errorf("artwork reconcile: saving completed checkpoint: %w", err)
	}
	return stats, nil
}

func cloneArtworkReconcileCheckpoint(checkpoint ArtworkReconcileCheckpoint) ArtworkReconcileCheckpoint {
	checkpoint.Totals = append([]int(nil), checkpoint.Totals...)
	checkpoint.SurfaceCursor = append([]string(nil), checkpoint.SurfaceCursor...)
	return checkpoint
}

func saveArtworkReconcileCheckpoint(save func(ArtworkReconcileCheckpoint) error, checkpoint ArtworkReconcileCheckpoint) error {
	if save == nil {
		return nil
	}
	return save(cloneArtworkReconcileCheckpoint(checkpoint))
}

// shouldBulkReset decides between a blind bulk reset and per-row
// verification. Probe HEADs are ground truth, so a near-total miss rate
// means the bucket plainly does not hold the cache; the threshold is below
// 1.0 only so a handful of coincidentally-present keys cannot force millions
// of pointless per-row checks. The minimum-sample bar keeps a probe thinned
// out by transport errors (or a tiny catalog) on the safe per-row path.
func shouldBulkReset(sampled, missing int) bool {
	return sampled >= artworkReconcileBulkMinSample &&
		float64(missing) >= artworkReconcileBulkThreshold*float64(sampled)
}

func (r *ArtworkCacheReconciler) countCached(ctx context.Context, s artworkSweepSurface) (int, error) {
	var n int
	q := fmt.Sprintf(`SELECT count(*) FROM %s WHERE %s`, s.table, s.cachedPredicate())
	if err := r.pool.QueryRow(ctx, q).Scan(&n); err != nil {
		return 0, fmt.Errorf("artwork reconcile: counting %s: %w", s.name, err)
	}
	return n, nil
}

// probe samples cached keys across all surfaces and HEADs them. A probe where
// every request errors aborts the run (storage unreachable ≠ objects missing).
func (r *ArtworkCacheReconciler) probe(ctx context.Context, surfaces []artworkSweepSurface, stats *ArtworkReconcileStats) error {
	perSurface := artworkReconcileSampleTarget / (len(surfaces) + 1)
	if perSurface < 1 {
		perSurface = 1
	}
	// Plain LIMIT sampling (no ORDER BY random(), which would full-scan and
	// sort every surface): the probe only has to answer "does the bucket
	// hold this cache at all", and any N stored keys answer that. Partial
	// migrations that skew the sample simply land in per-row verify mode,
	// which handles them correctly anyway.
	var keys []string
	for _, s := range surfaces {
		q := fmt.Sprintf(
			`SELECT %s FROM %s WHERE %s LIMIT $1`,
			s.pathCol, s.table, s.cachedPredicate(),
		)
		sampled, err := r.queryStrings(ctx, q, perSurface)
		if err != nil {
			return fmt.Errorf("artwork reconcile: sampling %s: %w", s.name, err)
		}
		keys = append(keys, sampled...)
	}
	chapterKeys, err := r.queryStrings(ctx, `
		SELECT e->>'thumbnail_path'
		FROM media_files, jsonb_array_elements(chapters) e
		WHERE chapters IS NOT NULL AND coalesce(e->>'thumbnail_path', '') <> ''
		LIMIT $1
	`, perSurface)
	if err != nil {
		return fmt.Errorf("artwork reconcile: sampling chapter thumbnails: %w", err)
	}
	keys = append(keys, chapterKeys...)
	if len(keys) == 0 {
		return nil
	}

	present, missing, errored := r.headBatch(ctx, keys)
	stats.Sampled = present + missing
	stats.SampleMissing = missing
	stats.Errors += errored
	// A probe that mostly errors is not a probe of the cache, it is a probe
	// of an outage: errored requests are excluded from the sample, so acting
	// on the survivors could bulk-reset the catalog off a handful of 404s.
	// Abort and leave the fingerprint stale; the next startup retries.
	if errored*2 > len(keys) {
		return fmt.Errorf("artwork reconcile: object storage unreliable: %d/%d probe requests failed", errored, len(keys))
	}
	return nil
}

func (r *ArtworkCacheReconciler) queryStrings(ctx context.Context, q string, args ...any) ([]string, error) {
	rows, err := r.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// headBatch checks the given keys with bounded concurrency and returns
// (present, missing, errored) counts.
func (r *ArtworkCacheReconciler) headBatch(ctx context.Context, keys []string) (present, missing, errored int) {
	verdicts := r.headKeys(ctx, keys)
	for _, v := range verdicts {
		switch {
		case v.err != nil:
			errored++
		case v.missing:
			missing++
		default:
			present++
		}
	}
	return present, missing, errored
}

type headVerdict struct {
	missing bool
	err     error
}

// rowVerdict is the storage check of one swept row: missing means its stored
// key is gone, variantMissing that the key is intact but another size its
// revision published is not.
type rowVerdict struct {
	missing        bool
	variantMissing bool
	err            error
}

// checkRows checks each row's stored key and every other size its revision
// published. A size deleted outside Silo while the stored key survives is
// otherwise never found: catalog reads trust the publication manifest.
func (r *ArtworkCacheReconciler) checkRows(ctx context.Context, batch []sweptRow) ([]rowVerdict, error) {
	originals := make([]string, len(batch))
	for i, row := range batch {
		originals[i] = artworkkey.OriginalOf(row.path)
	}
	published := map[string][]string{}
	rows, err := r.pool.Query(ctx, `SELECT original_path, published_keys FROM artwork_revision_gc_candidates
        WHERE original_path = ANY($1) AND deleted_at IS NULL AND published_keys IS NOT NULL`, originals)
	if err != nil {
		return nil, fmt.Errorf("artwork reconcile: reading publication manifests: %w", err)
	}
	for rows.Next() {
		var original string
		var keys []string
		if err := rows.Scan(&original, &keys); err != nil {
			rows.Close()
			return nil, fmt.Errorf("artwork reconcile: scanning publication manifest: %w", err)
		}
		published[original] = keys
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artwork reconcile: reading publication manifests: %w", err)
	}

	// Each key is checked once and its verdict goes to the row it belongs to.
	type probe struct {
		row    int
		stored bool
	}
	var keys []string
	var probes []probe
	for i, row := range batch {
		keys, probes = append(keys, row.path), append(probes, probe{row: i, stored: true})
		for _, key := range published[originals[i]] {
			if key != row.path {
				keys, probes = append(keys, key), append(probes, probe{row: i})
			}
		}
	}
	verdicts := make([]rowVerdict, len(batch))
	for k, head := range r.headKeys(ctx, keys) {
		v := &verdicts[probes[k].row]
		switch {
		case head.err != nil:
			v.err = head.err
		case head.missing && probes[k].stored:
			v.missing = true
		case head.missing:
			v.variantMissing = true
		}
	}
	return verdicts, nil
}

// headKeys HEADs every key with bounded concurrency, preserving order.
func (r *ArtworkCacheReconciler) headKeys(ctx context.Context, keys []string) []headVerdict {
	verdicts := make([]headVerdict, len(keys))
	var wg sync.WaitGroup
	sem := make(chan struct{}, artworkReconcileHeadWorkers)
	for i, key := range keys {
		wg.Add(1)
		go func(i int, key string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			exists, err := r.objectExistsWithRetry(ctx, key)
			verdicts[i] = headVerdict{missing: err == nil && !exists, err: err}
		}(i, key)
	}
	wg.Wait()
	return verdicts
}

func (r *ArtworkCacheReconciler) objectExistsWithRetry(ctx context.Context, key string) (bool, error) {
	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		// Per-attempt deadline: a stalled HEAD must fail this attempt and
		// move on, not hold the retry loop open until the run's context dies.
		attemptCtx, cancel := context.WithTimeout(ctx, artworkReconcileHeadTimeout)
		_, err := r.s3.Stat(attemptCtx, key)
		cancel()
		if err == nil {
			return true, nil
		}
		if errors.Is(err, blobstore.ErrNotFound) {
			return false, nil
		}
		lastErr = err
		if attempt == maxAttempts-1 {
			break
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 250 * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return false, ctx.Err()
		}
	}
	return false, lastErr
}

// bulkResetSurface resets every cached row without per-row verification. Rows
// with a re-downloadable provider source go back to that source so an explicit
// manual backfill can cache them again. Rows without one are cleared so their
// owning pipeline can refill them, except uploaded images: nothing can refill
// those, so each is verified and cleared only when its object is gone.
func (r *ArtworkCacheReconciler) bulkResetSurface(ctx context.Context, s artworkSweepSurface, stats *ArtworkReconcileStats) error {
	// Counts are recorded before the error check: batches commit as they go,
	// and the task serializes stats on failure, so an interrupted reset must
	// still report the rows it durably changed.
	if s.sourceCol != "" {
		requeued, err := r.bulkUpdateInBatches(ctx, s, s.resetSet(),
			fmt.Sprintf(`%s AND %s`, s.cachedPredicate(), s.remoteSourcePredicate()))
		stats.Requeued += requeued
		stats.Checked += requeued
		if err != nil {
			return fmt.Errorf("artwork reconcile: bulk reset %s: %w", s.name, err)
		}
	}

	cleared, err := r.bulkUpdateInBatches(ctx, s, s.clearSet,
		fmt.Sprintf(`%s AND NOT (%s) AND NOT (%s)`, s.cachedPredicate(), s.remoteSourcePredicate(), s.uploadedSourcePredicate()))
	stats.Cleared += cleared
	stats.Checked += cleared
	if err != nil {
		return fmt.Errorf("artwork reconcile: bulk clear %s: %w", s.name, err)
	}

	if s.sourceCol == "" {
		return nil
	}
	uploads := s
	uploads.filter = s.uploadedSourcePredicate()
	return r.sweepSurface(ctx, uploads, stats, func(int) {})
}

// bulkUpdateInBatches applies setClause to every row of s matching where, in
// batches of artworkReconcileBulkBatchSize, and returns the total row count.
//
// Each batch selects its slice through the surface's unique key order and takes
// row locks with FOR UPDATE before updating. The consistent ordering is what
// keeps concurrent batches from deadlocking against each other; retryOnDeadlock
// still covers deadlocks against unrelated writers using a different order.
// SKIP LOCKED is deliberately NOT used — skipping a contended row would end the
// loop early and silently leave rows unreset.
//
// A keyset cursor carries each batch's last key into the next batch's WHERE.
// Without it every iteration restarts the ordered scan at the smallest key and
// rechecks all previously updated rows — still in the key index but no longer
// matching — making the sweep O(N²/batchSize) on a large surface. The cursor
// also makes termination unconditional (keys strictly increase), though both
// callers additionally pass a where that stops matching once setClause is
// applied; see the comment on artworkReconcileBulkBatchSize. A row re-cached
// by a concurrent writer behind the cursor is skipped by this sweep and picked
// up by the next reconcile, which is the semantics a point-in-time reset wants.
func (r *ArtworkCacheReconciler) bulkUpdateInBatches(ctx context.Context, s artworkSweepSurface, setClause, where string) (int, error) {
	keyCols := strings.Join(s.keyColumnNames(), ", ")
	cursorParams := make([]string, len(s.keyCols))
	for i := range cursorParams {
		cursorParams[i] = fmt.Sprintf("$%d", i+1)
	}
	stmtFor := func(withCursor bool) string {
		cursorCond := ""
		if withCursor {
			cursorCond = fmt.Sprintf(` AND (%s) > (%s)`, keyCols, strings.Join(cursorParams, ", "))
		}
		// The batch CTE both locks the slice and reports its last key; the
		// updated CTE counts what actually changed. Selecting the last key
		// from batch rather than from RETURNING keeps the cursor moving even
		// if a row version no longer matches at update time.
		return fmt.Sprintf(`
			WITH batch AS (
				SELECT %[1]s FROM %[2]s
				WHERE %[3]s%[4]s
				ORDER BY %[1]s
				LIMIT %[5]d
				FOR UPDATE
			), updated AS (
				UPDATE %[2]s SET %[6]s
				WHERE (%[1]s) IN (SELECT %[1]s FROM batch)
				RETURNING 1
			)
			SELECT (SELECT count(*) FROM updated),
				(SELECT ARRAY[%[7]s] FROM batch ORDER BY %[1]s DESC LIMIT 1)`,
			keyCols, s.table, where, cursorCond, artworkReconcileBulkBatchSize,
			setClause, strings.Join(s.keySelectExpressions(), ", "),
		)
	}
	firstStmt, nextStmt := stmtFor(false), stmtFor(true)

	total := 0
	var cursorArgs []any
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		stmt := nextStmt
		if cursorArgs == nil {
			stmt = firstStmt
		}
		var rows int64
		var lastKeys []string
		if err := retryOnDeadlock(ctx, func() error {
			return r.pool.QueryRow(ctx, stmt, cursorArgs...).Scan(&rows, &lastKeys)
		}); err != nil {
			return total, err
		}
		total += int(rows)
		if lastKeys == nil {
			return total, nil
		}
		parsed, err := s.parseKeys(lastKeys)
		if err != nil {
			return total, fmt.Errorf("parsing bulk update cursor: %w", err)
		}
		cursorArgs = parsed
	}
}

// sweptRow is one candidate row in the per-row verification sweep.
type sweptRow struct {
	keys         []string
	path         string
	remoteSource bool
}

func (r *ArtworkCacheReconciler) sweepSurface(ctx context.Context, s artworkSweepSurface, stats *ArtworkReconcileStats, onProgress func(done int)) error {
	return r.sweepSurfaceFrom(ctx, s, stats, nil, 0,
		func(_ []string, done int, _ bool) error {
			onProgress(done)
			return nil
		})
}

func (r *ArtworkCacheReconciler) sweepSurfaceFrom(
	ctx context.Context,
	s artworkSweepSurface,
	stats *ArtworkReconcileStats,
	cursor []string,
	done int,
	onBatch func(cursor []string, done int, checkpointable bool) error,
) error {
	for {
		rows, err := r.fetchSweepBatch(ctx, s, cursor)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		cursor = rows[len(rows)-1].keys

		sweepErrorsBefore := stats.SweepErrors
		if err := r.verifyAndReset(ctx, s, rows, stats); err != nil {
			return err
		}
		if stats.SweepErrors > artworkReconcileErrorBudget {
			return fmt.Errorf("artwork reconcile: aborting after %d sweep storage errors (errored rows were left untouched)", stats.SweepErrors)
		}
		done += len(rows)
		if err := onBatch(cursor, done, stats.SweepErrors == sweepErrorsBefore); err != nil {
			return fmt.Errorf("artwork reconcile: recording %s progress: %w", s.name, err)
		}
	}
}

func (r *ArtworkCacheReconciler) fetchSweepBatch(ctx context.Context, s artworkSweepSurface, cursor []string) ([]sweptRow, error) {
	query, args, err := buildSweepBatchQuery(s, cursor)
	if err != nil {
		return nil, fmt.Errorf("artwork reconcile: invalid %s cursor: %w", s.name, err)
	}
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("artwork reconcile: fetching %s batch: %w", s.name, err)
	}
	defer rows.Close()

	out := make([]sweptRow, 0, artworkReconcileBatchSize)
	for rows.Next() {
		row := sweptRow{keys: make([]string, len(s.keyCols))}
		dest := make([]any, 0, len(s.keyCols)+2)
		for i := range row.keys {
			dest = append(dest, &row.keys[i])
		}
		dest = append(dest, &row.path, &row.remoteSource)
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("artwork reconcile: scanning %s batch: %w", s.name, err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("artwork reconcile: iterating %s batch: %w", s.name, err)
	}
	return out, nil
}

func buildSweepBatchQuery(s artworkSweepSurface, cursor []string) (string, []any, error) {
	var b strings.Builder
	args := make([]any, 0, len(cursor)+1)
	keyColumns := s.keyColumnNames()
	fmt.Fprintf(&b, `SELECT %s, %s, (%s) FROM %s WHERE %s`,
		strings.Join(s.keySelectExpressions(), ", "), s.pathCol, s.remoteSourcePredicate(), s.table, s.cachedPredicate())
	if len(cursor) > 0 {
		cursorArgs, err := s.parseKeys(cursor)
		if err != nil {
			return "", nil, err
		}
		placeholders := make([]string, len(cursor))
		for i, value := range cursorArgs {
			args = append(args, value)
			placeholders[i] = fmt.Sprintf("$%d", len(args))
		}
		fmt.Fprintf(&b, ` AND (%s) > (%s)`, strings.Join(keyColumns, ", "), strings.Join(placeholders, ", "))
	}
	args = append(args, artworkReconcileBatchSize)
	fmt.Fprintf(&b, ` ORDER BY %s LIMIT $%d`, strings.Join(keyColumns, ", "), len(args))
	return b.String(), args, nil
}

func (r *ArtworkCacheReconciler) verifyAndReset(ctx context.Context, s artworkSweepSurface, batch []sweptRow, stats *ArtworkReconcileStats) error {
	verdicts, err := r.checkRows(ctx, batch)
	if err != nil {
		return err
	}

	pkPredicate := keyEqualityPredicate(s.keyCols)
	var pgBatch pgx.Batch
	remoteByQueued := make([]bool, 0)
	for i, v := range verdicts {
		stats.Checked++
		switch {
		case v.err != nil:
			stats.Errors++
			stats.SweepErrors++
			slog.Warn("artwork reconcile: object check failed; leaving row untouched",
				"surface", s.name, "key", batch[i].path, "error", v.err)
		case v.missing, v.variantMissing && batch[i].remoteSource:
			// A provider source can make every size again, so a missing size
			// resets the row as a missing stored key does.
			row := batch[i]
			args := make([]any, 0, len(row.keys)+1)
			parsedKeys, err := s.parseKeys(row.keys)
			if err != nil {
				return fmt.Errorf("artwork reconcile: invalid %s row key: %w", s.name, err)
			}
			args = append(args, parsedKeys...)
			args = append(args, row.path)
			var set string
			if row.remoteSource {
				set = s.resetSet()
			} else {
				set = s.clearSet
				slog.Warn("artwork reconcile: cached image missing with no re-downloadable source; cleared",
					"surface", s.name, "key", row.path, "row", strings.Join(row.keys, "/"))
			}
			pgBatch.Queue(fmt.Sprintf(`UPDATE %s SET %s WHERE %s AND %s = $%d`,
				s.table, set, pkPredicate, s.pathCol, len(args)), args...)
			remoteByQueued = append(remoteByQueued, row.remoteSource)
		case v.variantMissing:
			// The stored key is intact. Clearing it could lose artwork for
			// good: an upload has no other copy, and a locked sidecar or
			// generated image is not made again by a refresh.
			slog.WarnContext(ctx, "artwork reconcile: cached size missing with no provider source; left in place",
				"surface", s.name, "key", batch[i].path, "row", strings.Join(batch[i].keys, "/"))
			stats.Unrecovered++
		default:
			stats.Verified++
		}
	}
	if pgBatch.Len() == 0 {
		return nil
	}
	results := r.pool.SendBatch(ctx, &pgBatch)
	defer func() { _ = results.Close() }()
	for _, remote := range remoteByQueued {
		tag, err := results.Exec()
		if err != nil {
			return fmt.Errorf("artwork reconcile: resetting %s row: %w", s.name, err)
		}
		if tag.RowsAffected() == 0 {
			// Row changed concurrently (metadata refresh, admin edit); leave it alone.
			continue
		}
		if remote {
			stats.Requeued++
		} else {
			stats.Cleared++
		}
	}
	return nil
}

func keyEqualityPredicate(keyCols []artworkSweepKey) string {
	parts := make([]string, len(keyCols))
	for i, key := range keyCols {
		parts[i] = fmt.Sprintf("%s = $%d", key.column, i+1)
	}
	return strings.Join(parts, " AND ")
}

// --- Chapter thumbnails ---------------------------------------------------
//
// Chapter thumbnails live inside the media_files.chapters JSONB array
// (thumbnail_path / thumbnail_thumbhash per element). Clearing the path and
// the retry state makes the scheduled chapter_thumbnail_backfill task
// regenerate them from the media file.

const chapterThumbnailFilesPredicate = `chapters IS NOT NULL AND EXISTS (
	SELECT 1 FROM jsonb_array_elements(chapters) e
	WHERE coalesce(e->>'thumbnail_path', '') <> ''
)`

func (r *ArtworkCacheReconciler) countChapterThumbnailFiles(ctx context.Context) (int, error) {
	var n int
	q := `SELECT count(*) FROM media_files WHERE ` + chapterThumbnailFilesPredicate
	if err := r.pool.QueryRow(ctx, q).Scan(&n); err != nil {
		return 0, fmt.Errorf("artwork reconcile: counting chapter thumbnail files: %w", err)
	}
	return n, nil
}

func (r *ArtworkCacheReconciler) bulkResetChapterThumbnails(ctx context.Context, stats *ArtworkReconcileStats) error {
	// Batched for the same reason as bulkUpdateInBatches: unbatched, this locks
	// every media_files row with chapter thumbnails for the whole run, and the
	// per-row jsonb_agg rebuild makes it slow. The id cursor keeps each batch's
	// scan from re-evaluating the JSONB predicate over every previously reset
	// row, and guarantees termination outright; the SET also empties every
	// thumbnail_path the predicate looks for.
	stmt := `
		WITH batch AS (
			SELECT id FROM media_files
			WHERE ` + chapterThumbnailFilesPredicate + ` AND id > $1
			ORDER BY id
			LIMIT ` + strconv.Itoa(artworkReconcileBulkBatchSize) + `
			FOR UPDATE
		), updated AS (
			UPDATE media_files
				SET chapters = (
					SELECT jsonb_agg(
						CASE WHEN coalesce(e->>'thumbnail_path', '') <> ''
							THEN (e - 'thumbnail_retry_after' - 'thumbnail_failed_at' - 'thumbnail_last_error')
								|| '{"thumbnail_path": "", "thumbnail_thumbhash": ""}'::jsonb
							ELSE e
						END
						ORDER BY ord
					)
					FROM jsonb_array_elements(chapters) WITH ORDINALITY AS t(e, ord)
				),
				chapter_thumbnail_retry_after = NULL
				WHERE id IN (SELECT id FROM batch)
				RETURNING 1
		)
		SELECT (SELECT count(*) FROM updated), (SELECT max(id) FROM batch)`

	cursor := int64(0)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var rows int64
		var lastID *int64
		if err := retryOnDeadlock(ctx, func() error {
			return r.pool.QueryRow(ctx, stmt, cursor).Scan(&rows, &lastID)
		}); err != nil {
			return fmt.Errorf("artwork reconcile: bulk clearing chapter thumbnails: %w", err)
		}
		stats.Cleared += int(rows)
		stats.Checked += int(rows)
		if lastID == nil {
			return nil
		}
		cursor = *lastID
	}
}

// chapterFileRow is one media_files row in the chapter thumbnail sweep.
// Chapters are decoded as generic maps so fields this code does not know
// about survive a rewrite.
type chapterFileRow struct {
	id       int64
	raw      []byte
	chapters []map[string]any
}

func (r *ArtworkCacheReconciler) sweepChapterThumbnailsFrom(
	ctx context.Context,
	stats *ArtworkReconcileStats,
	cursor int64,
	done int,
	onBatch func(cursor int64, done int, checkpointable bool) error,
) error {
	for {
		rows, err := r.pool.Query(ctx, `
			SELECT id, chapters FROM media_files
			WHERE `+chapterThumbnailFilesPredicate+` AND id > $1
			ORDER BY id LIMIT $2
		`, cursor, artworkReconcileBatchSize)
		if err != nil {
			return fmt.Errorf("artwork reconcile: fetching chapter thumbnail batch: %w", err)
		}
		batch := make([]chapterFileRow, 0, artworkReconcileBatchSize)
		for rows.Next() {
			var f chapterFileRow
			if err := rows.Scan(&f.id, &f.raw); err != nil {
				rows.Close()
				return fmt.Errorf("artwork reconcile: scanning chapter thumbnail batch: %w", err)
			}
			batch = append(batch, f)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("artwork reconcile: iterating chapter thumbnail batch: %w", err)
		}
		if len(batch) == 0 {
			return nil
		}
		cursor = batch[len(batch)-1].id

		sweepErrorsBefore := stats.SweepErrors
		if err := r.reconcileChapterBatch(ctx, batch, stats); err != nil {
			return err
		}
		if stats.SweepErrors > artworkReconcileErrorBudget {
			return fmt.Errorf("artwork reconcile: aborting after %d sweep storage errors (errored rows were left untouched)", stats.SweepErrors)
		}
		done += len(batch)
		if err := onBatch(cursor, done, stats.SweepErrors == sweepErrorsBefore); err != nil {
			return fmt.Errorf("artwork reconcile: recording chapter-thumbnail progress: %w", err)
		}
	}
}

// reconcileChapterBatch verifies every chapter thumbnail across the whole
// batch in one HEAD fan-out — per-file checking would cap effective
// concurrency at one file's handful of chapters — then rewrites only the
// files whose arrays changed.
func (r *ArtworkCacheReconciler) reconcileChapterBatch(ctx context.Context, batch []chapterFileRow, stats *ArtworkReconcileStats) error {
	type chapterRef struct{ file, chapter int }
	var keys []string
	var refs []chapterRef
	for fi := range batch {
		f := &batch[fi]
		if err := json.Unmarshal(f.raw, &f.chapters); err != nil {
			stats.Errors++
			stats.SweepErrors++
			slog.Warn("artwork reconcile: unparseable chapters JSON; skipping file", "file_id", f.id, "error", err)
			f.chapters = nil
			continue
		}
		for ci, ch := range f.chapters {
			path, _ := ch["thumbnail_path"].(string)
			if strings.TrimSpace(path) == "" {
				continue
			}
			keys = append(keys, path)
			refs = append(refs, chapterRef{file: fi, chapter: ci})
		}
	}
	if len(keys) == 0 {
		return nil
	}

	verdicts := r.headKeys(ctx, keys)
	changed := make(map[int]bool, len(batch))
	for vi, v := range verdicts {
		stats.Checked++
		ref := refs[vi]
		switch {
		case v.err != nil:
			stats.Errors++
			stats.SweepErrors++
			slog.Warn("artwork reconcile: chapter thumbnail check failed; leaving chapter untouched",
				"file_id", batch[ref.file].id, "key", keys[vi], "error", v.err)
		case v.missing:
			ch := batch[ref.file].chapters[ref.chapter]
			ch["thumbnail_path"] = ""
			ch["thumbnail_thumbhash"] = ""
			delete(ch, "thumbnail_retry_after")
			delete(ch, "thumbnail_failed_at")
			delete(ch, "thumbnail_last_error")
			changed[ref.file] = true
			stats.Cleared++
		default:
			stats.Verified++
		}
	}

	for fi := range batch {
		if !changed[fi] {
			continue
		}
		f := batch[fi]
		updated, err := json.Marshal(f.chapters)
		if err != nil {
			return fmt.Errorf("artwork reconcile: encoding chapters for file %d: %w", f.id, err)
		}
		// Guard on the original JSON so a concurrent thumbnail-service write wins.
		tag, err := r.pool.Exec(ctx, `
			UPDATE media_files
			SET chapters = $1::jsonb, chapter_thumbnail_retry_after = NULL
			WHERE id = $2 AND chapters = $3::jsonb
		`, updated, f.id, f.raw)
		if err != nil {
			return fmt.Errorf("artwork reconcile: updating chapters for file %d: %w", f.id, err)
		}
		if tag.RowsAffected() == 0 {
			slog.Debug("artwork reconcile: chapters changed concurrently; skipped", "file_id", f.id)
		}
	}
	return nil
}
