package manga

// Enricher periodically enriches manga media_items that are missing metadata
// by querying the configured metadata-provider chain for each item's library
// folder.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/bookenrich"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	mangaMetadataImageProviderID = "manga-metadata"

	// defaultEnrichBatchSize is sized so a sweep finishes just within the
	// 5-minute task interval: the plugin serves GetMetadata from its search
	// cache, so an item costs one AniList request at the plugin's ~28 req/min
	// budget (AniList's degraded-mode ceiling is 30/min) — 140 items ≈ 295s.
	// Larger batches are not faster: the task manager drops a trigger while a
	// sweep is still running, so an overlong sweep idles until the trigger
	// after next and the effective rate drops below the AniList budget.
	defaultEnrichBatchSize = 140
	defaultEnrichWorkers   = 4

	// enrichFailureCap is the manga_enrichment_state.failures count at which a
	// deterministic failure stops being claimed. Transient and rate-limited
	// failures remain eligible beyond the cap after their durable backoff.
	enrichFailureCap = 5
)

// errEnrichmentSkipped marks an item that could not be attempted at all (no
// library folder linked yet, no providers configured). Skipped items are
// neither stamped as refreshed nor counted against the failure cap, so they
// are retried on every sweep until the missing prerequisite appears.
var errEnrichmentSkipped = errors.New("manga enrichment skipped")

// errEnrichmentNoMatch marks an item every provider answered for without a
// confident match. The item was stamped (it will not be re-claimed); the
// sentinel only keeps the sweep counters honest — a no-match is neither an
// enrichment nor a failure.
var errEnrichmentNoMatch = errors.New("manga enrichment: no confident match")

const mangaItemType = "manga"

var mangaKind = bookenrich.Kind{
	ContentType:        mangaItemType,
	Component:          mangaItemType,
	ArtworkProviderID:  mangaMetadataImageProviderID,
	ArtworkContentType: mangaItemType,
	IgnoreProvider:     isInternalMangaProvider,
}

func mangaEnrichWorkers() int {
	return min(bookenrich.PositiveEnv("SILO_MANGA_ENRICH_WORKERS", defaultEnrichWorkers), mangaEnrichBatchSize())
}

func mangaEnrichBatchSize() int {
	return bookenrich.PositiveEnv("SILO_MANGA_ENRICH_BATCH", defaultEnrichBatchSize)
}

type enrichmentItemRow struct {
	ContentID   string
	Title       string
	Year        int
	FolderID    int
	Language    string
	Author      string
	ProviderIDs map[string]string

	// HasPoster marks an already-enriched item claimed only because a
	// secondary field (backdrop, status) is missing; the sweep then fetches by
	// stored provider ID and touches only the missing secondary fields.
	HasPoster bool
	// HasBackdrop guards the secondary pass against re-caching an existing
	// backdrop when the item was claimed for another missing field.
	HasBackdrop bool
}

type mangaProviderIDRepository interface {
	metadata.ProviderIDOwnerLookup
	GetByContentIDs(ctx context.Context, contentIDs []string) (map[string][]*models.MediaItemProviderID, error)
	ReplaceByContentID(ctx context.Context, contentID string, providerIDs map[string]string) error
}

// Enricher drives the manga metadata enrichment sweep.
type Enricher struct {
	pool           *pgxpool.Pool
	chainRepo      *metadata.ChainRepository
	resolver       *metadata.PluginResolverAdapter
	itemRepo       *catalog.ItemRepository
	personRepo     *catalog.PersonRepository
	providerIDs    mangaProviderIDRepository
	imageCacheJobs metadata.ImageCacheJobEnqueuer
	batchSize      int
	workers        int
}

func NewEnricher(
	pool *pgxpool.Pool,
	chainRepo *metadata.ChainRepository,
	resolver *metadata.PluginResolverAdapter,
	itemRepo *catalog.ItemRepository,
	personRepo *catalog.PersonRepository,
	providerIDs *catalog.ProviderIDRepository,
) *Enricher {
	return &Enricher{
		pool:        pool,
		chainRepo:   chainRepo,
		resolver:    resolver,
		itemRepo:    itemRepo,
		personRepo:  personRepo,
		providerIDs: providerIDs,
		batchSize:   mangaEnrichBatchSize(),
		workers:     mangaEnrichWorkers(),
	}
}

func (e *Enricher) SetImageCacheJobEnqueuer(enqueuer metadata.ImageCacheJobEnqueuer) {
	if e == nil {
		return
	}
	e.imageCacheJobs = enqueuer
}

func (e *Enricher) Run(ctx context.Context) (int, error) {
	if e == nil || e.pool == nil || e.chainRepo == nil {
		return 0, nil
	}

	items, err := e.claimBatch(ctx)
	if err != nil {
		return 0, fmt.Errorf("manga enrichment: claim batch: %w", err)
	}
	if len(items) == 0 {
		return 0, nil
	}

	slog.InfoContext(ctx, "manga enrichment: sweep started", "component", "manga",
		"count", len(items),
		"workers", e.workers,
	)

	stats := e.runBatch(ctx, items, e.enrichItem, e.recordEnrichFailure)

	slog.InfoContext(ctx, "manga enrichment: sweep complete", "component", "manga",
		"attempted", len(items),
		"enriched", stats.enriched,
		"no_match", stats.noMatch,
		"failed", stats.failed,
	)
	return int(stats.enriched), nil
}

// sweepStats separates the three terminal outcomes of a sweep so the log and
// task result do not overcount: a stamped no-match is not an enrichment.
type sweepStats struct {
	enriched int64
	noMatch  int64
	failed   int64
}

func (e *Enricher) runBatch(
	ctx context.Context,
	items []enrichmentItemRow,
	enrichFn func(context.Context, enrichmentItemRow) error,
	recordFailure func(context.Context, enrichmentItemRow, error),
) sweepStats {
	workers := e.workers
	if workers <= 0 {
		workers = 1
	}
	if workers > len(items) {
		workers = len(items)
	}

	ch := make(chan enrichmentItemRow, workers)
	var (
		wg    sync.WaitGroup
		stats sweepStats
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range ch {
				if ctx.Err() != nil {
					continue
				}
				if err := enrichFn(ctx, item); err != nil {
					if errors.Is(err, errEnrichmentSkipped) {
						slog.DebugContext(ctx, "manga enrichment: item skipped", "component", "manga",
							"content_id", item.ContentID,
							"title", item.Title,
							"reason", err,
						)
						continue
					}
					if errors.Is(err, errEnrichmentNoMatch) {
						atomic.AddInt64(&stats.noMatch, 1)
						continue
					}
					slog.WarnContext(ctx, "manga enrichment: item failed", "component", "manga",
						"content_id", item.ContentID,
						"title", item.Title,
						"error", err,
					)
					// A cancelled sweep says nothing about the item itself,
					// so it does not count against the failure cap.
					if recordFailure != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
						recordFailure(ctx, item, err)
					}
					atomic.AddInt64(&stats.failed, 1)
					continue
				}
				atomic.AddInt64(&stats.enriched, 1)
			}
		}()
	}
	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		ch <- item
	}
	close(ch)
	wg.Wait()
	return stats
}

// claimBatchQuery selects manga needing enrichment. Both arms require
// last_refreshed IS NULL:
//   - the common arm is unenriched items (no poster);
//   - the secondary arm (poster present, backdrop or show_status empty) only
//     becomes reachable when an operator resets last_refreshed to backfill a
//     newly-added field across an already-enriched library — exactly how the
//     banner and publication-status backfills were rolled out. It is an
//     efficient fast-path for that admin action (fetch by stored provider id,
//     write only the missing secondary field) and is intentionally NOT an
//     automatic periodic re-check: a series whose provider simply has no
//     banner would otherwise be re-fetched every sweep.
//
// Stamping after the attempt keeps items whose provider has no banner/status
// from being re-claimed within the same backfill. Retryable failures wait until
// next_attempt_at; deterministic failures at/above enrichFailureCap are
// skipped, so permanently failing items cannot occupy every sweep. Neither can
// those of a library with every provider switched off, which are never stamped.
var claimBatchQuery = `
	SELECT
		mi.content_id,
		mi.title,
		mi.year,
		COALESCE(mil.media_folder_id, 0) AS folder_id,
		COALESCE(mf.metadata_language, 'en') AS language,
		COALESCE(
			(SELECT p.name
			 FROM item_people ip
			 JOIN people p ON p.id = ip.person_id
			 WHERE ip.content_id = mi.content_id
			   AND ip.kind = 7
			 ORDER BY ip.sort_order, ip.id
			 LIMIT 1),
			''
		) AS author,
		(mi.poster_path IS NOT NULL AND mi.poster_path <> '') AS has_poster,
		(mi.backdrop_path IS NOT NULL AND mi.backdrop_path <> '') AS has_backdrop
	FROM media_items mi
	LEFT JOIN media_item_libraries mil ON mil.content_id = mi.content_id
	LEFT JOIN media_folders mf ON mf.id = mil.media_folder_id
	LEFT JOIN manga_enrichment_state ees ON ees.content_id = mi.content_id
	WHERE mi.type = 'manga'
	  AND ((mi.poster_path IS NULL OR mi.poster_path = '')
	    OR (mi.backdrop_path IS NULL OR mi.backdrop_path = '')
	    OR (mi.show_status IS NULL OR mi.show_status = ''))
	  AND mi.last_refreshed IS NULL
	  AND (
	      COALESCE(ees.failures, 0) < $2
	      OR ees.last_error_class IN ('transient', 'rate_limited')
	  )
	  AND (ees.next_attempt_at IS NULL OR ees.next_attempt_at <= now())
	  AND ` + metadata.LibraryAsksProvidersSQL("mil.media_folder_id", "'manga'") + `
	ORDER BY COALESCE(ees.next_attempt_at, '-infinity'::timestamptz) ASC,
	         COALESCE(ees.failures, 0) ASC,
	         mi.created_at ASC
	LIMIT $1
`

func (e *Enricher) claimBatch(ctx context.Context) ([]enrichmentItemRow, error) {
	rows, err := e.pool.Query(ctx, claimBatchQuery, e.batchSize, enrichFailureCap)
	if err != nil {
		return nil, fmt.Errorf("querying unenriched manga: %w", err)
	}
	defer rows.Close()

	var items []enrichmentItemRow
	seen := make(map[string]struct{})
	for rows.Next() {
		var item enrichmentItemRow
		if err := rows.Scan(
			&item.ContentID,
			&item.Title,
			&item.Year,
			&item.FolderID,
			&item.Language,
			&item.Author,
			&item.HasPoster,
			&item.HasBackdrop,
		); err != nil {
			return nil, fmt.Errorf("scanning manga enrichment row: %w", err)
		}
		if _, dup := seen[item.ContentID]; dup {
			continue
		}
		seen[item.ContentID] = struct{}{}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating manga enrichment rows: %w", err)
	}

	if e.providerIDs != nil && len(items) > 0 {
		ids := make([]string, len(items))
		for i := range items {
			ids[i] = items[i].ContentID
		}
		if byID, err := e.providerIDs.GetByContentIDs(ctx, ids); err == nil {
			for i := range items {
				items[i].ProviderIDs = mangaKind.StoredProviderIDs(byID[items[i].ContentID])
			}
		}
	}

	return items, nil
}

func (e *Enricher) enrichItem(ctx context.Context, item enrichmentItemRow) error {
	if item.FolderID == 0 {
		// The scanner inserts the library membership after the item upsert, so
		// a freshly indexed manga can be claimed inside that window. Skip it:
		// stamping here would terminally mark the item refreshed before any
		// provider ever saw it.
		return fmt.Errorf("%w: item %s has no library folder yet", errEnrichmentSkipped, item.ContentID)
	}

	providers, err := metadata.ResolveChain(ctx, item.FolderID, mangaKind.ContentType, e.chainRepo, e.resolver)
	if err != nil {
		return fmt.Errorf("resolving manga chain for folder %d: %w", item.FolderID, err)
	}
	return e.enrichWithProviders(ctx, item, providers)
}

// enrichWithProviders runs the provider chain for one claimed item. Outcomes:
//   - metadata obtained: persist it and stamp last_refreshed (nil error);
//   - providers answered but nothing matched: stamp last_refreshed so the
//     item is not re-claimed every sweep (errEnrichmentNoMatch);
//   - one or more providers errored and no metadata was obtained: return an
//     error so the failure cap/backoff engages, without stamping;
//   - no providers configured: skip (no stamp, no failure) so the item is
//     retried once a chain exists.
func (e *Enricher) enrichWithProviders(ctx context.Context, item enrichmentItemRow, providers []metadata.Provider) error {
	if len(providers) == 0 {
		return fmt.Errorf("%w: no metadata providers configured for folder %d", errEnrichmentSkipped, item.FolderID)
	}

	var owner metadata.ProviderIDOwnerLookup
	if e.providerIDs != nil {
		owner = e.providerIDs
	}
	found := findManga(ctx, item, providers, owner)
	accumulator, providerErrs := found.Metadata, found.ProviderErrors
	if found.AuthorMismatch {
		if len(providerErrs) > 0 {
			return fmt.Errorf("author mismatch observed after %d provider error(s): %w",
				len(providerErrs), errors.Join(providerErrs...))
		}
		if err := e.stampLastRefreshed(ctx, item.ContentID); err != nil {
			return err
		}
		return errEnrichmentNoMatch
	}

	if item.HasPoster {
		return e.enrichSecondaryOnly(ctx, item, accumulator, providerErrs)
	}

	if !accumulator.HasMetadata && accumulator.PosterPath == "" && accumulator.Overview == "" {
		if err := ctx.Err(); err != nil {
			// A cancelled sweep says nothing about the item or the providers.
			return err
		}
		if len(providerErrs) > 0 {
			// Transient provider trouble must not stamp the item terminally;
			// surfacing an error engages the failure cap and backoff instead.
			return fmt.Errorf("no metadata obtained, %d provider error(s): %w",
				len(providerErrs), errors.Join(providerErrs...))
		}
		slog.InfoContext(ctx, "manga enrichment: no metadata found", "component", "manga",
			"content_id", item.ContentID,
			"title", item.Title,
		)
		if err := e.stampLastRefreshed(ctx, item.ContentID); err != nil {
			return err
		}
		return errEnrichmentNoMatch
	}

	if err := e.persist(ctx, item.ContentID, accumulator); err != nil {
		return fmt.Errorf("persisting enrichment for %s: %w", item.ContentID, err)
	}
	mangaKind.EnqueueArtwork(ctx, e.imageCacheJobs, item.ContentID, accumulator)

	slog.InfoContext(ctx, "manga enrichment: enriched", "component", "manga",
		"content_id", item.ContentID,
		"title", item.Title,
		"poster", accumulator.PosterPath != "",
		"backdrop", accumulator.BackdropPath != "",
		"overview", accumulator.Overview != "",
		"people", len(bookenrich.Authors(accumulator.People)),
	)

	return nil
}

// enrichSecondaryOnly finishes a secondary-fields claim: an already-enriched
// item missing its backdrop and/or publication status. Only the missing
// secondary fields are written — the existing poster, overview, people, and
// provider IDs stay untouched. Whatever the outcome (fields filled, provider
// has neither), the item is stamped so it is not re-claimed every sweep;
// provider errors engage the failure cap without stamping, like the full path.
func (e *Enricher) enrichSecondaryOnly(ctx context.Context, item enrichmentItemRow, result *metadata.MetadataResult, providerErrs []error) error {
	secondaryUpdate := func(result *metadata.MetadataResult) *catalog.MetadataUpdate {
		upd := &catalog.MetadataUpdate{}
		if result.BackdropPath != "" && !item.HasBackdrop {
			upd.BackdropPath = &result.BackdropPath
			if bookenrich.IsRemoteImage(result.BackdropPath) {
				upd.BackdropSourcePath = &result.BackdropPath
			}
		}
		if status := normalizeMangaStatus(result.ShowStatus); status != "" {
			upd.ShowStatus = &status
		}
		return upd
	}

	upd := secondaryUpdate(result)
	if upd.BackdropPath == nil && upd.ShowStatus == nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(providerErrs) > 0 {
			return fmt.Errorf("no secondary metadata obtained, %d provider error(s): %w",
				len(providerErrs), errors.Join(providerErrs...))
		}
		slog.InfoContext(ctx, "manga enrichment: no secondary metadata available", "component", "manga",
			"content_id", item.ContentID,
			"title", item.Title,
		)
		if err := e.stampLastRefreshed(ctx, item.ContentID); err != nil {
			return err
		}
		return errEnrichmentNoMatch
	}

	// The write clears a locked backdrop from result, so work out afterwards
	// what it stored.
	if err := e.updateMetadataAndTimestamps(ctx, item.ContentID, result, secondaryUpdate); err != nil {
		return fmt.Errorf("persisting secondary metadata for %s: %w", item.ContentID, err)
	}
	upd = secondaryUpdate(result)
	if upd.BackdropPath != nil {
		mangaKind.EnqueueArtwork(ctx, e.imageCacheJobs, item.ContentID, &metadata.MetadataResult{BackdropPath: result.BackdropPath})
	}

	slog.InfoContext(ctx, "manga enrichment: secondary metadata added", "component", "manga",
		"content_id", item.ContentID,
		"title", item.Title,
		"backdrop", upd.BackdropPath != nil,
		"status", upd.ShowStatus != nil,
	)
	return nil
}

// persist writes the enriched metadata. It first clears from result what an
// admin has locked by now, so the artwork queued from result afterwards skips
// locked images too.
func (e *Enricher) persist(ctx context.Context, contentID string, result *metadata.MetadataResult) error {
	providerIDs := mangaKind.FilterProviderIDs(result.ProviderIDs)
	if e.providerIDs != nil && len(providerIDs) > 0 {
		if err := e.providerIDs.ReplaceByContentID(ctx, contentID, providerIDs); err != nil {
			return fmt.Errorf("persisting manga provider IDs: %w", err)
		}
	}

	if err := e.updateMetadataAndTimestamps(ctx, contentID, result, mangaMetadataUpdate); err != nil {
		return err
	}

	if err := bookenrich.PersistAuthors(ctx, e.itemRepo, e.personRepo, contentID, result.People); err != nil {
		slog.WarnContext(ctx, "manga enrichment: failed to persist people", "component", "manga",
			"content_id", contentID,
			"error", err,
		)
	}

	return nil
}

// updateMetadataAndTimestamps clears the locked fields from result, stores the
// update build makes from the rest, and stamps the item. The locks are read
// under the item's row lock, after the provider calls: an edit an admin saves
// and locks while the providers answer must still win.
func (e *Enricher) updateMetadataAndTimestamps(
	ctx context.Context,
	contentID string,
	result *metadata.MetadataResult,
	build func(*metadata.MetadataResult) *catalog.MetadataUpdate,
) error {
	if e.itemRepo == nil {
		return nil
	}
	if err := e.itemRepo.WithFieldLocks(ctx, contentID, func(tx pgx.Tx, locks catalog.ItemFieldLocks) error {
		metadata.DropLockedBookFields(result, locks)
		return e.itemRepo.UpdateMetadataTx(ctx, tx, contentID, build(result))
	}); err != nil {
		return fmt.Errorf("UpdateMetadata: %w", err)
	}
	return e.stampLastRefreshed(ctx, contentID)
}

func (e *Enricher) stampLastRefreshed(ctx context.Context, contentID string) error {
	if e.pool == nil {
		return nil
	}
	if err := bookenrich.StampRefreshed(ctx, e.pool, contentID); err != nil {
		return err
	}
	// Success clears the enrichment failure backlog. media_items.refresh_failures
	// is intentionally left alone: it belongs to the metadata refresh-debt system.
	_, err := e.pool.Exec(ctx, `
		DELETE FROM manga_enrichment_state WHERE content_id = $1
	`, contentID)
	return err
}

// recordEnrichFailure classifies the provider failure and increments the
// dedicated manga failure state. Transient and rate-limited failures receive
// durable backoff and remain retryable beyond the deterministic-failure cap;
// permanent failures retain the bounded five-attempt behavior.
func (e *Enricher) recordEnrichFailure(ctx context.Context, item enrichmentItemRow, cause error) {
	if e == nil || e.pool == nil {
		return
	}
	class, retryAfter := metadata.ClassifyProviderError(cause)
	step, ceiling := mangaEnrichmentBackoff(class, retryAfter)
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO manga_enrichment_state (
			content_id, failures, last_error_class, next_attempt_at, updated_at
		)
		VALUES (
			$1, 1, $2,
			CASE WHEN $3::double precision > 0
				THEN now() + make_interval(secs => LEAST($3::double precision, $4::double precision))
				ELSE NULL
			END,
			now()
		)
		ON CONFLICT (content_id) DO UPDATE SET
			failures         = manga_enrichment_state.failures + 1,
			last_error_class = EXCLUDED.last_error_class,
			next_attempt_at  = CASE WHEN $3::double precision > 0
				THEN now() + make_interval(secs => LEAST(
					$3::double precision * (manga_enrichment_state.failures + 1),
					$4::double precision
				))
				ELSE NULL
			END,
			updated_at       = now()
	`, item.ContentID, string(class), step.Seconds(), ceiling.Seconds()); err != nil {
		slog.WarnContext(ctx, "manga enrichment: failed to record enrichment failure", "component", "manga",
			"content_id", item.ContentID,
			"error", err,
		)
	}
}

func mangaEnrichmentBackoff(class metadata.ProviderErrorClass, retryAfter time.Duration) (step, ceiling time.Duration) {
	switch class {
	case metadata.ProviderErrorRateLimited:
		step, ceiling = time.Hour, 24*time.Hour
		if retryAfter > step {
			step = retryAfter
		}
		if retryAfter > ceiling {
			ceiling = retryAfter
		}
		return step, ceiling
	case metadata.ProviderErrorTransient:
		return 15 * time.Minute, 6 * time.Hour
	default:
		// Deterministic failures retain the existing five-attempt cap. They do
		// not need a cooldown because the cap bounds the total work.
		return 0, 0
	}
}

// mangaTrailingTagRE matches one trailing (...) or [...] group.
var mangaTrailingTagRE = regexp.MustCompile(`\s*[\(\[][^\)\]]*[\)\]]\s*$`)

// mangaIdentityTitle is a series title without trailing release tags, which
// the scanner strips from folder names only in parentheses: "Naruto
// [Digital]" names the work "Naruto". A title made only of tags is kept.
func mangaIdentityTitle(title string) string {
	for {
		stripped := mangaTrailingTagRE.ReplaceAllString(title, "")
		if stripped == title || strings.TrimSpace(stripped) == "" {
			return title
		}
		title = stripped
	}
}

// findManga looks a series up in the provider chain. An item that already has
// provider IDs was matched before: the by-ID fetch is enough, and searching
// again would spend a rate-limited request and could match differently.
func findManga(ctx context.Context, item enrichmentItemRow, providers []metadata.Provider, owner metadata.ProviderIDOwnerLookup) bookenrich.Result {
	return mangaKind.Find(ctx, bookenrich.Lookup{
		ContentID:     item.ContentID,
		Title:         item.Title,
		Author:        item.Author,
		Year:          item.Year,
		Language:      item.Language,
		ProviderIDs:   item.ProviderIDs,
		SearchTitle:   item.Title,
		NoAuthorTitle: mangaIdentityTitle(item.Title),
		SkipSearch:    len(mangaKind.FilterProviderIDs(item.ProviderIDs)) > 0,
	}, providers, owner)
}

// mangaMetadataUpdate builds the update for the fields the provider returned.
func mangaMetadataUpdate(result *metadata.MetadataResult) *catalog.MetadataUpdate {
	upd := bookenrich.MetadataUpdate(result)
	if status := normalizeMangaStatus(result.ShowStatus); status != "" {
		upd.ShowStatus = &status
	}
	return upd
}

// normalizeMangaStatus maps the varied publication-status strings returned by
// manga metadata providers (AniList: RELEASING/FINISHED/NOT_YET_RELEASED/
// CANCELLED/HIATUS, MangaDex: ongoing/completed/hiatus/cancelled, and the SDK's
// Continuing/Ended) onto the stable label set the clients render, so the shared
// show_status field carries one consistent manga value-domain instead of raw
// provider casing. Unknown values pass through trimmed so nothing is lost.
func normalizeMangaStatus(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	switch strings.ToLower(strings.ReplaceAll(s, " ", "_")) {
	case "ongoing", "releasing", "current", "publishing", "continuing":
		return "Ongoing"
	case "completed", "finished", "ended":
		return "Completed"
	case "hiatus", "on_hiatus", "paused":
		return "Hiatus"
	case "cancelled", "canceled", "discontinued":
		return "Cancelled"
	case "upcoming", "not_yet_released", "unreleased", "announced":
		return "Upcoming"
	default:
		return s
	}
}

// isInternalMangaProvider filters Silo-internal identity providers out of the
// metadata flow. The scanner stamps every manga series with a manga_series
// identity row for idempotency; passing it to the plugin made the
// search-skip-when-already-matched guard treat every item as matched, so
// unmatched items went straight to a by-ID fetch with no usable ID and were
// stamped as no-match without a single search.
func isInternalMangaProvider(provider string) bool {
	return strings.ReplaceAll(provider, "-", "_") == "manga_series"
}
