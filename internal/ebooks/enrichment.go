package ebooks

// Enricher periodically enriches ebook media_items that are missing metadata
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
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/bookenrich"
	"github.com/Silo-Server/silo-server/internal/bookid"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	ebookMetadataImageProviderID = "ebook-metadata"

	defaultEnrichBatchSize = 5000
	defaultEnrichWorkers   = 4
	maxEnrichWorkers       = 5000

	defaultEnrichmentItemTimeout = 2 * time.Minute
)

type enrichmentClaimCheck func(context.Context) error

type enrichmentClaimCheckContextKey struct{}

func withEnrichmentClaimCheck(ctx context.Context, check enrichmentClaimCheck) context.Context {
	return context.WithValue(ctx, enrichmentClaimCheckContextKey{}, check)
}

func requireEnrichmentClaim(ctx context.Context) error {
	check, _ := ctx.Value(enrichmentClaimCheckContextKey{}).(enrichmentClaimCheck)
	if check == nil {
		return nil
	}
	return check(ctx)
}

var ebookKind = bookenrich.Kind{
	ContentType:        "ebook",
	Component:          "ebooks",
	ArtworkProviderID:  ebookMetadataImageProviderID,
	ArtworkContentType: "ebooks",
}

func ebookEnrichWorkers() int {
	return min(bookenrich.PositiveEnv("SILO_EBOOK_ENRICH_WORKERS", defaultEnrichWorkers), maxEnrichWorkers)
}

type enrichmentItemRow struct {
	ContentID       string
	Title           string
	Year            int
	FolderID        int
	Language        string
	Author          string
	ProviderIDs     map[string]string
	Status          string
	Overview        string
	Tagline         string
	ContentRating   string
	Runtime         int
	ReleaseDate     string
	Genres          []string
	Studios         []string
	PosterPath      string
	BackdropPath    string
	LogoPath        string
	LockedFields    []int
	ProtectedFields []string
}

type enrichmentQueue interface {
	ClaimBatch(ctx context.Context, scope EnrichmentScope, limit int, leaseDuration time.Duration) ([]EnrichmentJob, error)
	ReadyCount(ctx context.Context, scope EnrichmentScope) (int, error)
	HasReady(ctx context.Context, scope EnrichmentScope) (bool, error)
	CheckClaim(ctx context.Context, job EnrichmentJob) error
	Complete(ctx context.Context, job EnrichmentJob, outcome EnrichmentOutcome, refreshAfter time.Duration) error
	Fail(ctx context.Context, job EnrichmentJob, errorClass EnrichmentErrorClass, message string, retryAfter time.Duration) error
	Release(ctx context.Context, job EnrichmentJob) error
	Discard(ctx context.Context, job EnrichmentJob) error
}

type EnrichmentRunResult struct {
	Claimed   int  `json:"claimed"`
	Enriched  int  `json:"enriched"`
	NoMatch   int  `json:"no_match"`
	Failed    int  `json:"failed"`
	Deferred  int  `json:"deferred"`
	Discarded int  `json:"discarded"`
	Remaining int  `json:"remaining"`
	HasMore   bool `json:"-"`
}

type ebookProviderIDRepository interface {
	GetByContentIDs(ctx context.Context, contentIDs []string) (map[string][]*models.MediaItemProviderID, error)
	ReplaceByContentIDWithWorkClaims(ctx context.Context, contentID string, providerIDs map[string]string, claims []bookid.WorkClaims) error
	FindContentIDByProviderIDs(
		ctx context.Context,
		providerIDs map[string]string,
		itemType string,
		excludeContentID string,
	) (string, error)
}

// Enricher drives the ebook metadata enrichment sweep.
type Enricher struct {
	pool           *pgxpool.Pool
	chainRepo      *metadata.ChainRepository
	resolver       *metadata.PluginResolverAdapter
	itemRepo       *catalog.ItemRepository
	personRepo     *catalog.PersonRepository
	providerIDs    ebookProviderIDRepository
	imageCacheJobs metadata.ImageCacheJobEnqueuer
	workLinker     bookenrich.WorkLinker
	batchSize      int
	workers        int
	itemTimeout    time.Duration
	queue          enrichmentQueue

	loadClaimedItemsFn   func(context.Context, []EnrichmentJob) ([]enrichmentItemRow, error)
	enrichClaimedItemFn  func(context.Context, enrichmentItemRow) (EnrichmentOutcome, error)
	markMatchedLocallyFn func(context.Context, string) error
}

func NewEnricher(
	pool *pgxpool.Pool,
	chainRepo *metadata.ChainRepository,
	resolver *metadata.PluginResolverAdapter,
	itemRepo *catalog.ItemRepository,
	personRepo *catalog.PersonRepository,
	providerIDs *catalog.ProviderIDRepository,
) *Enricher {
	var providerIDStore ebookProviderIDRepository
	if providerIDs != nil {
		providerIDStore = providerIDs
	}
	return &Enricher{
		pool:        pool,
		chainRepo:   chainRepo,
		resolver:    resolver,
		itemRepo:    itemRepo,
		personRepo:  personRepo,
		providerIDs: providerIDStore,
		batchSize:   defaultEnrichBatchSize,
		workers:     ebookEnrichWorkers(),
		queue:       NewEnrichmentQueue(pool),
	}
}

func (e *Enricher) SetImageCacheJobEnqueuer(enqueuer metadata.ImageCacheJobEnqueuer) {
	if e == nil {
		return
	}
	e.imageCacheJobs = enqueuer
}

func (e *Enricher) SetLiteraryWorkLinker(linker bookenrich.WorkLinker) {
	if e == nil {
		return
	}
	e.workLinker = linker
}

func (e *Enricher) Run(ctx context.Context, scope EnrichmentScope) (EnrichmentRunResult, error) {
	return e.RunLimited(ctx, scope, 0)
}

func (e *Enricher) ReadyCount(ctx context.Context, scope EnrichmentScope) (int, error) {
	if e == nil {
		return 0, nil
	}
	if err := scope.validate(); err != nil {
		return 0, err
	}
	queue := e.queue
	if queue == nil && e.pool != nil {
		queue = NewEnrichmentQueue(e.pool)
	}
	if queue == nil {
		return 0, nil
	}
	return queue.ReadyCount(ctx, scope)
}

func (e *Enricher) RunLimited(ctx context.Context, scope EnrichmentScope, maxClaims int) (EnrichmentRunResult, error) {
	if e == nil {
		return EnrichmentRunResult{}, nil
	}
	if err := scope.validate(); err != nil {
		return EnrichmentRunResult{}, err
	}

	queue := e.queue
	if queue == nil && e.pool != nil {
		queue = NewEnrichmentQueue(e.pool)
	}
	if queue == nil || (e.chainRepo == nil && e.enrichClaimedItemFn == nil) {
		return EnrichmentRunResult{}, nil
	}
	jobs, err := queue.ClaimBatch(ctx, scope, e.claimLimit(maxClaims), defaultEnrichmentLease)
	if err != nil {
		return EnrichmentRunResult{}, fmt.Errorf("ebook enrichment: claim batch: %w", err)
	}
	if len(jobs) == 0 {
		hasMore, readyErr := queue.HasReady(ctx, scope)
		if readyErr != nil {
			return EnrichmentRunResult{}, fmt.Errorf("ebook enrichment: check remaining: %w", readyErr)
		}
		return EnrichmentRunResult{HasMore: hasMore}, nil
	}

	loadItems := e.loadClaimedItems
	if e.loadClaimedItemsFn != nil {
		loadItems = e.loadClaimedItemsFn
	}
	items, err := loadItems(ctx, jobs)
	if err != nil {
		e.releaseJobs(queue, jobs)
		return EnrichmentRunResult{Claimed: len(jobs), Deferred: len(jobs)},
			fmt.Errorf("ebook enrichment: load claimed items: %w", err)
	}

	slog.InfoContext(ctx, "ebook enrichment: sweep started", "component", "ebooks",
		"count", len(items),
		"workers", e.workers,
	)

	enrichItem := e.enrichClaimedItem
	if e.enrichClaimedItemFn != nil {
		enrichItem = e.enrichClaimedItemFn
	}
	result, runErr := e.runQueueBatch(ctx, queue, jobs, items, enrichItem)
	hasMore, readyErr := queue.HasReady(ctx, scope)
	result.HasMore = hasMore
	if readyErr != nil {
		runErr = errors.Join(runErr, fmt.Errorf("ebook enrichment: check remaining: %w", readyErr))
	}

	slog.InfoContext(ctx, "ebook enrichment: sweep complete", "component", "ebooks",
		"attempted", len(items),
		"enriched", result.Enriched,
		"no_match", result.NoMatch,
		"failed", result.Failed,
		"deferred", result.Deferred,
		"discarded", result.Discarded,
		"has_more", result.HasMore,
	)
	return result, runErr
}

func (e *Enricher) claimLimit(maxClaims int) int {
	batchSize := e.batchSize
	if batchSize <= 0 {
		batchSize = defaultEnrichBatchSize
	}
	workers := e.workers
	if workers <= 0 {
		workers = 1
	}
	limit := min(batchSize, workers)
	if maxClaims > 0 {
		limit = min(limit, maxClaims)
	}
	return limit
}

func (e *Enricher) runQueueBatch(
	ctx context.Context,
	queue enrichmentQueue,
	jobs []EnrichmentJob,
	items []enrichmentItemRow,
	enrichFn func(context.Context, enrichmentItemRow) (EnrichmentOutcome, error),
) (EnrichmentRunResult, error) {
	result := EnrichmentRunResult{Claimed: len(jobs)}
	claimedJobs := make(map[string]EnrichmentJob, len(jobs))
	for _, job := range jobs {
		claimedJobs[job.ContentID] = job
	}
	var transitionErrs []error
	loaded := make(map[string]struct{}, len(items))
	for i := range items {
		loaded[items[i].ContentID] = struct{}{}
	}
	for _, job := range jobs {
		if _, ok := loaded[job.ContentID]; !ok {
			if err := e.discardJob(queue, job); err != nil && !errors.Is(err, ErrEnrichmentLeaseLost) {
				transitionErrs = append(transitionErrs, fmt.Errorf("%s: %w", job.ContentID, err))
			} else if err == nil {
				result.Discarded++
			}
		}
	}

	workers := e.workers
	if workers <= 0 {
		workers = 1
	}
	if workers > len(items) {
		workers = len(items)
	}
	if workers == 0 {
		return result, errors.Join(transitionErrs...)
	}
	itemTimeout := e.itemTimeout
	if itemTimeout <= 0 || itemTimeout >= defaultEnrichmentLease {
		itemTimeout = defaultEnrichmentItemTimeout
	}

	ch := make(chan enrichmentItemRow, workers)
	var (
		wg           sync.WaitGroup
		enriched     int64
		noMatch      int64
		failed       int64
		deferred     int64
		transitionMu sync.Mutex
	)
	recordTransitionError := func(contentID string, err error) {
		if err == nil || errors.Is(err, ErrEnrichmentLeaseLost) {
			return
		}
		transitionMu.Lock()
		defer transitionMu.Unlock()
		transitionErrs = append(transitionErrs, fmt.Errorf("%s: %w", contentID, err))
	}

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range ch {
				job := claimedJobs[item.ContentID]
				if ctx.Err() != nil {
					recordTransitionError(item.ContentID, e.releaseJob(queue, job))
					continue
				}

				itemCtx, cancelItem := context.WithTimeout(ctx, itemTimeout)
				itemCtx = withEnrichmentClaimCheck(itemCtx, func(checkCtx context.Context) error {
					return queue.CheckClaim(checkCtx, job)
				})
				outcome, enrichErr := enrichFn(itemCtx, item)
				itemCtxErr := itemCtx.Err()
				cancelItem()
				if ctx.Err() != nil {
					recordTransitionError(item.ContentID, e.releaseJob(queue, job))
					continue
				}
				if errors.Is(itemCtxErr, context.DeadlineExceeded) ||
					errors.Is(enrichErr, context.DeadlineExceeded) {
					timeoutErr := itemCtxErr
					if timeoutErr == nil {
						timeoutErr = enrichErr
					}
					transitionErr := e.failJob(
						queue,
						ctx,
						job,
						EnrichmentErrorTransient,
						fmt.Sprintf("ebook enrichment item timeout: %v", timeoutErr),
						0,
					)
					recordTransitionError(item.ContentID, transitionErr)
					if transitionErr == nil {
						atomic.AddInt64(&failed, 1)
					}
					continue
				}
				if errors.Is(enrichErr, errEnrichmentItemNotInLibrary) {
					transitionErr := e.releaseJob(queue, job)
					recordTransitionError(item.ContentID, transitionErr)
					if transitionErr == nil {
						atomic.AddInt64(&deferred, 1)
					}
					continue
				}
				if enrichErr != nil {
					errorClass, retryAfter := classifyEnrichmentError(enrichErr)
					transitionErr := e.failJob(
						queue,
						ctx,
						job,
						errorClass,
						enrichErr.Error(),
						retryAfter,
					)
					if transitionErr != nil && (ctx.Err() != nil ||
						errors.Is(transitionErr, context.Canceled) ||
						errors.Is(transitionErr, context.DeadlineExceeded)) {
						recordTransitionError(item.ContentID, e.releaseJob(queue, job))
					}
					recordTransitionError(item.ContentID, transitionErr)
					if transitionErr == nil {
						if errorClass == EnrichmentErrorRateLimited {
							atomic.AddInt64(&deferred, 1)
						} else {
							atomic.AddInt64(&failed, 1)
						}
					}
					continue
				}
				transitionErr := e.completeJob(queue, ctx, job, outcome)
				if transitionErr != nil && (ctx.Err() != nil ||
					errors.Is(transitionErr, context.Canceled) ||
					errors.Is(transitionErr, context.DeadlineExceeded)) {
					recordTransitionError(item.ContentID, e.releaseJob(queue, job))
				}
				if transitionErr != nil {
					recordTransitionError(item.ContentID, transitionErr)
					continue
				}
				if outcome == EnrichmentOutcomeSuccess {
					atomic.AddInt64(&enriched, 1)
				} else if outcome == EnrichmentOutcomeNoMatch {
					atomic.AddInt64(&noMatch, 1)
				} else {
					atomic.AddInt64(&deferred, 1)
				}
			}
		}()
	}
	for _, item := range items {
		ch <- item
	}
	close(ch)
	wg.Wait()

	if ctx.Err() != nil {
		transitionErrs = append([]error{ctx.Err()}, transitionErrs...)
	}
	result.Enriched += int(enriched)
	result.NoMatch += int(noMatch)
	result.Failed += int(failed)
	result.Deferred += int(deferred)
	return result, errors.Join(transitionErrs...)
}

func (e *Enricher) releaseJobs(queue enrichmentQueue, jobs []EnrichmentJob) {
	for _, job := range jobs {
		if err := e.releaseJob(queue, job); err != nil && !errors.Is(err, ErrEnrichmentLeaseLost) {
			slog.Warn("ebook enrichment: failed to release lease", "component", "ebooks",
				"content_id", job.ContentID,
				"error", err,
			)
		}
	}
}

func (e *Enricher) completeJob(
	queue enrichmentQueue,
	ctx context.Context,
	job EnrichmentJob,
	outcome EnrichmentOutcome,
) error {
	return queue.Complete(ctx, job, outcome, enrichmentRefreshHorizon(outcome))
}

func (e *Enricher) failJob(
	queue enrichmentQueue,
	ctx context.Context,
	job EnrichmentJob,
	errorClass EnrichmentErrorClass,
	message string,
	retryAfter time.Duration,
) error {
	return queue.Fail(ctx, job, errorClass, message, retryAfter)
}

func (e *Enricher) releaseJob(queue enrichmentQueue, job EnrichmentJob) error {
	releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return queue.Release(releaseCtx, job)
}

func (e *Enricher) discardJob(queue enrichmentQueue, job EnrichmentJob) error {
	discardCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return queue.Discard(discardCtx, job)
}

var loadEnrichmentItemsQuery = `
	SELECT
		mi.content_id,
		mi.title,
		COALESCE(mi.year, 0),
		COALESCE(membership.media_folder_id, 0) AS folder_id,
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
		COALESCE(mi.status, ''),
		COALESCE(mi.overview, ''),
		COALESCE(mi.tagline, ''),
		COALESCE(mi.content_rating, ''),
		COALESCE(mi.runtime, 0),
		COALESCE(mi.release_date::text, ''),
		COALESCE(mi.genres, '{}'),
		COALESCE(mi.studios, '{}'),
		COALESCE(mi.poster_path, ''),
		COALESCE(mi.backdrop_path, ''),
		COALESCE(mi.logo_path, ''),
		COALESCE(mi.locked_fields, '{}'::integer[])
	FROM unnest($1::text[]) WITH ORDINALITY AS claimed(content_id, position)
	JOIN media_items mi ON mi.content_id = claimed.content_id
	LEFT JOIN LATERAL (
		SELECT mil.media_folder_id
		FROM media_item_libraries mil
		WHERE mil.content_id = mi.content_id
		ORDER BY mil.first_seen_at, mil.media_folder_id
		LIMIT 1
	) membership ON true
	LEFT JOIN media_folders mf ON mf.id = membership.media_folder_id
	WHERE mi.type = 'ebook'
	  AND ` + catalog.MangaChapterExclusionWhere("mi") + `
	ORDER BY claimed.position
`

func (e *Enricher) loadClaimedItems(ctx context.Context, jobs []EnrichmentJob) ([]enrichmentItemRow, error) {
	contentIDs := make([]string, 0, len(jobs))
	claimedJobs := make(map[string]EnrichmentJob, len(jobs))
	for _, job := range jobs {
		contentIDs = append(contentIDs, job.ContentID)
		claimedJobs[job.ContentID] = job
	}
	rows, err := e.pool.Query(ctx, loadEnrichmentItemsQuery, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("querying claimed ebooks: %w", err)
	}
	defer rows.Close()

	var items []enrichmentItemRow
	for rows.Next() {
		var item enrichmentItemRow
		if err := rows.Scan(
			&item.ContentID,
			&item.Title,
			&item.Year,
			&item.FolderID,
			&item.Language,
			&item.Author,
			&item.Status,
			&item.Overview,
			&item.Tagline,
			&item.ContentRating,
			&item.Runtime,
			&item.ReleaseDate,
			&item.Genres,
			&item.Studios,
			&item.PosterPath,
			&item.BackdropPath,
			&item.LogoPath,
			&item.LockedFields,
		); err != nil {
			return nil, fmt.Errorf("scanning ebook enrichment row: %w", err)
		}
		item.ProtectedFields = append([]string(nil), claimedJobs[item.ContentID].ProtectedFields...)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating ebook enrichment rows: %w", err)
	}

	if err := e.loadProviderIDs(ctx, contentIDs, items); err != nil {
		return nil, err
	}

	return items, nil
}

func (e *Enricher) loadProviderIDs(
	ctx context.Context,
	contentIDs []string,
	items []enrichmentItemRow,
) error {
	if e == nil || e.providerIDs == nil || len(contentIDs) == 0 {
		return nil
	}
	rowsByContentID, err := e.providerIDs.GetByContentIDs(ctx, contentIDs)
	if err != nil {
		return fmt.Errorf("loading ebook provider IDs: %w", err)
	}
	for i := range items {
		items[i].ProviderIDs = ebookKind.StoredProviderIDs(rowsByContentID[items[i].ContentID])
		_, hasISBN := items[i].ProviderIDs["isbn"]
		slog.DebugContext(ctx, "ebook enrichment: loaded provider identifiers",
			"component", "ebooks",
			"content_id", items[i].ContentID,
			"identifier_count", len(items[i].ProviderIDs),
			"has_isbn", hasISBN,
		)
	}
	return nil
}

func (e *Enricher) enrichClaimedItem(ctx context.Context, item enrichmentItemRow) (EnrichmentOutcome, error) {
	if item.FolderID == 0 {
		// In no library: the file removal grace holds it, or the scanner
		// has not written its membership yet. The worker releases the job
		// with its retry state as it was.
		return "", errEnrichmentItemNotInLibrary
	}
	if ebookHasCompleteLocalMetadata(item) {
		slog.DebugContext(ctx, "ebook enrichment: local metadata is complete",
			"component", "ebooks",
			"content_id", item.ContentID,
		)
		// No provider is consulted here, but the item is identified all the
		// same, so it still has to leave 'pending'. Skipping this promotion is
		// what left locally complete ebooks counted as unmatched forever.
		if err := requireEnrichmentClaim(ctx); err != nil {
			return "", err
		}
		if err := e.markMatchedLocallyOrDefault(ctx, item.ContentID); err != nil {
			return "", fmt.Errorf("promoting locally complete ebook %s: %w", item.ContentID, err)
		}
		return EnrichmentOutcomeSuccess, nil
	}
	slog.DebugContext(ctx, "ebook enrichment: remote metadata required",
		"component", "ebooks",
		"content_id", item.ContentID,
		"missing_fields", ebookMissingMetadataFields(item),
	)

	providers, err := metadata.ResolveChain(ctx, item.FolderID, ebookKind.ContentType, e.chainRepo, e.resolver)
	if err != nil {
		return "", fmt.Errorf("resolving ebook chain for folder %d: %w", item.FolderID, err)
	}
	return e.enrichWithProvidersOutcome(ctx, item, providers)
}

func ebookHasCompleteLocalMetadata(item enrichmentItemRow) bool {
	return len(ebookMissingMetadataFields(item)) == 0
}

func ebookMissingMetadataFields(item enrichmentItemRow) []string {
	missing := make([]string, 0, 4)
	if strings.TrimSpace(item.Title) == "" {
		missing = append(missing, "title")
	}
	if strings.TrimSpace(item.Author) == "" {
		missing = append(missing, "author")
	}
	if strings.TrimSpace(item.Overview) == "" {
		missing = append(missing, "description")
	}
	if strings.TrimSpace(item.PosterPath) == "" {
		missing = append(missing, "cover")
	}
	return missing
}

func (e *Enricher) enrichWithProvidersOutcome(
	ctx context.Context,
	item enrichmentItemRow,
	providers []metadata.Provider,
) (EnrichmentOutcome, error) {
	if len(providers) == 0 {
		return EnrichmentOutcomeSkipped, nil
	}

	var owner metadata.ProviderIDOwnerLookup
	if e.providerIDs != nil {
		owner = e.providerIDs
	}
	found := findEbook(ctx, item, providers, owner)
	accumulator, providerErrs := found.Metadata, found.ProviderErrors
	if found.AuthorMismatch {
		if len(providerErrs) > 0 {
			return "", fmt.Errorf("author mismatch observed after %d provider error(s): %w",
				len(providerErrs), errors.Join(providerErrs...))
		}
		if err := requireEnrichmentClaim(ctx); err != nil {
			return "", err
		}
		if err := bookenrich.StampRefreshed(ctx, e.pool, item.ContentID); err != nil {
			return "", err
		}
		return EnrichmentOutcomeNoMatch, nil
	}

	if !accumulator.HasMetadata && accumulator.PosterPath == "" && accumulator.Overview == "" {
		if err := ctx.Err(); err != nil {
			// A cancelled sweep says nothing about the item or the providers.
			return "", err
		}
		if len(providerErrs) > 0 {
			return "", fmt.Errorf("no metadata obtained, %d provider error(s): %w",
				len(providerErrs), errors.Join(providerErrs...))
		}
		slog.InfoContext(ctx, "ebook enrichment: no metadata found", "component", "ebooks",
			"content_id", item.ContentID,
			"title", item.Title,
		)
		if err := requireEnrichmentClaim(ctx); err != nil {
			return "", err
		}
		if err := bookenrich.StampRefreshed(ctx, e.pool, item.ContentID); err != nil {
			return "", err
		}
		return EnrichmentOutcomeNoMatch, nil
	}

	preserveEbookLocalMetadata(item, accumulator)
	if err := e.persist(ctx, item.ContentID, accumulator); err != nil {
		return "", fmt.Errorf("persisting enrichment for %s: %w", item.ContentID, err)
	}
	ebookKind.EnqueueArtwork(ctx, e.imageCacheJobs, item.ContentID, accumulator)
	ebookKind.LinkWork(ctx, e.workLinker, item.ContentID)

	slog.InfoContext(ctx, "ebook enrichment: enriched", "component", "ebooks",
		"content_id", item.ContentID,
		"title", item.Title,
		"poster", accumulator.PosterPath != "",
		"overview", accumulator.Overview != "",
		"people", len(bookenrich.Authors(accumulator.People)),
	)

	return EnrichmentOutcomeSuccess, nil
}

func preserveEbookLocalMetadata(item enrichmentItemRow, result *metadata.MetadataResult) {
	if result == nil {
		return
	}
	protected := make(map[string]struct{}, len(item.ProtectedFields))
	for _, field := range item.ProtectedFields {
		protected[strings.ToLower(strings.TrimSpace(field))] = struct{}{}
	}
	isProtected := func(field string) bool {
		_, ok := protected[field]
		return ok
	}
	isLocked := func(field metadata.MetadataField) bool {
		for _, locked := range item.LockedFields {
			if locked == int(field) {
				return true
			}
		}
		return false
	}

	if isProtected("title") || isLocked(metadata.FieldName) {
		result.Title = ""
		result.OriginalTitle = ""
		result.SortTitle = ""
	}
	if isProtected("year") || isLocked(metadata.FieldReleaseDates) {
		result.Year = 0
	}
	if isProtected("overview") || isLocked(metadata.FieldOverview) {
		result.Overview = ""
	}
	if isProtected("tagline") {
		result.Tagline = ""
	}
	if isProtected("content_rating") || isLocked(metadata.FieldContentRating) {
		result.ContentRating = ""
	}
	if isProtected("runtime") || isLocked(metadata.FieldRuntime) {
		result.Runtime = 0
	}
	if isProtected("release_date") || isLocked(metadata.FieldReleaseDates) {
		result.ReleaseDate = ""
	}
	if isProtected("genres") || isLocked(metadata.FieldGenres) {
		result.Genres = nil
	}
	if isProtected("studios") || isLocked(metadata.FieldStudios) {
		result.Studios = nil
	}
	if isProtected("authors") || isLocked(metadata.FieldCrew) || isLocked(metadata.FieldCast) {
		result.People = nil
	}

	imagesLocked := isLocked(metadata.FieldImages)
	if imagesLocked || isProtected("poster_path") ||
		(item.PosterPath != "" && !ebookArtworkOwnedByRemoteProvider(item.PosterPath)) {
		result.PosterPath = ""
		result.PosterThumbhash = ""
	}
	if imagesLocked || isProtected("backdrop_path") ||
		(item.BackdropPath != "" && !ebookArtworkOwnedByRemoteProvider(item.BackdropPath)) {
		result.BackdropPath = ""
		result.BackdropThumbhash = ""
	}
	if imagesLocked || isProtected("logo_path") ||
		(item.LogoPath != "" && !ebookArtworkOwnedByRemoteProvider(item.LogoPath)) {
		result.LogoPath = ""
	}
}

func ebookArtworkOwnedByRemoteProvider(path string) bool {
	path = strings.ToLower(strings.TrimSpace(path))
	return bookenrich.IsRemoteImage(path) || strings.HasPrefix(path, ebookMetadataImageProviderID+"/ebooks/")
}

func classifyEnrichmentError(err error) (EnrichmentErrorClass, time.Duration) {
	class, retryAfter := metadata.ClassifyProviderError(err)
	switch class {
	case metadata.ProviderErrorRateLimited:
		return EnrichmentErrorRateLimited, retryAfter
	case metadata.ProviderErrorPermanent:
		return EnrichmentErrorPermanent, retryAfter
	default:
		return EnrichmentErrorTransient, retryAfter
	}
}

// persist writes the enriched metadata. It first clears from result what an
// admin has locked by now, so the artwork queued from result afterwards skips
// locked images too.
func (e *Enricher) persist(ctx context.Context, contentID string, result *metadata.MetadataResult) error {
	if err := requireEnrichmentClaim(ctx); err != nil {
		return err
	}
	providerIDs := ebookKind.FilterProviderIDs(result.ProviderIDs)
	if e.providerIDs != nil && (len(providerIDs) > 0 || len(result.WorkClaims) > 0) {
		if err := e.providerIDs.ReplaceByContentIDWithWorkClaims(ctx, contentID, providerIDs, result.WorkClaims); err != nil {
			return fmt.Errorf("persisting ebook provider IDs: %w", err)
		}
	}

	if err := e.updateMetadataAndTimestamps(ctx, contentID, result); err != nil {
		return err
	}

	if err := bookenrich.PersistAuthors(ctx, e.itemRepo, e.personRepo, contentID, result.People); err != nil {
		slog.WarnContext(ctx, "ebook enrichment: failed to persist people", "component", "ebooks",
			"content_id", contentID,
			"error", err,
		)
	}

	return nil
}

// updateMetadataAndTimestamps clears the locked fields from result, stores the
// rest, and stamps the item. The locks are read again under the item's row
// lock: an edit an admin saved and locked while the providers answered, after
// preserveEbookLocalMetadata's read, must still win.
func (e *Enricher) updateMetadataAndTimestamps(ctx context.Context, contentID string, result *metadata.MetadataResult) error {
	if e.itemRepo == nil {
		return nil
	}
	if err := e.itemRepo.WithFieldLocks(ctx, contentID, func(tx pgx.Tx, locks catalog.ItemFieldLocks) error {
		metadata.DropLockedBookFields(result, locks)
		return e.itemRepo.UpdateMetadataTx(ctx, tx, contentID, bookenrich.MetadataUpdate(result))
	}); err != nil {
		return fmt.Errorf("UpdateMetadata: %w", err)
	}
	return bookenrich.StampRefreshed(ctx, e.pool, contentID)
}

// markEbookMatchedLocallyQuery promotes an item whose embedded metadata already
// satisfies every field enrichment would have fetched.
//
// last_refreshed is deliberately left alone: no provider was consulted, and the
// column gates the admin quick-refresh sweep
// (adminjob.PGLibraryRefreshItemLister), so stamping it here would make these
// items permanently ineligible for a later refresh that could still attach a
// provider identity.
const markEbookMatchedLocallyQuery = `
	UPDATE media_items
	SET matched_at = COALESCE(matched_at, $1),
	    status = CASE WHEN status = 'pending' THEN 'matched' ELSE status END
	WHERE content_id = $2
`

func (e *Enricher) markMatchedLocallyOrDefault(ctx context.Context, contentID string) error {
	if e.markMatchedLocallyFn != nil {
		return e.markMatchedLocallyFn(ctx, contentID)
	}
	return e.markMatchedLocally(ctx, contentID)
}

func (e *Enricher) markMatchedLocally(ctx context.Context, contentID string) error {
	if e.pool == nil {
		return nil
	}
	_, err := e.pool.Exec(ctx, markEbookMatchedLocallyQuery, time.Now().UTC(), contentID)
	return err
}

// cleanEbookSearchTitle normalizes a stored title for provider search. Scanner
// titles are often filesystem-derived: underscores stand in for colons or
// spaces ("Exit Strategy_ The Murderbot" / "LTB_067_Micky_Maus"), and
// path-fallback titles keep a trailing " - <Author>" segment. Both wreck a
// title search, so collapse underscores to spaces and drop a trailing author
// suffix (the author is searched as its own field).
// ebookTrailingGroupRE matches a single trailing (...) or [...] group.
var ebookTrailingGroupRE = regexp.MustCompile(`\s*[\(\[]([^\)\]]*)[\)\]]\s*$`)

// ebookSeriesNoiseRE flags a parenthetical as series/volume noise rather than
// part of the real title. It requires actual volume syntax -- a marker word
// followed by a number ("Book 4", "Vol. 2"), a "#N", a bare number, or a bare
// year -- not merely a marker word. The word alone is not evidence: matching
// bare "book" discarded meaningful suffixes like "(The Book Thief)", which is
// a title, not furniture.
var ebookSeriesNoiseRE = regexp.MustCompile(`(?i)\b(?:book|bk|vol|volume|series|part|saga|novella?)\b\.?\s*#?\s*\d{1,4}\b|#\s*\d|^\s*\d{1,4}\s*$`)

// ebookEditionNoiseRE flags a parenthetical as retail edition furniture that
// providers never carry in their titles: anything ending in "Edition(s)" or
// "Classics" ("AmazonClassics Edition", "Penguin Classics"), plus "Kindle
// Single" and the ubiquitous "(A Novel)". Deliberately narrower than a
// general noise filter — a lone "(Illustrated)" or "(Annotated)" survives,
// consistent with the meaningful-parenthetical rule above.
var ebookEditionNoiseRE = regexp.MustCompile(`(?i)^(?:[\w'&.\s-]*\b)?(?:editions?|classics)$|^kindle\s+single$|^a\s+novel$`)

// ebookYearOnlyRE matches a parenthetical that is nothing but a year. Years are
// already carried by SearchQuery.Year, so they are dropped from the text rather
// than folded back in.
var ebookYearOnlyRE = regexp.MustCompile(`^\s*(19|20)\d{2}\s*$`)

// findEbook looks an ebook up in the provider chain. "Dune (2019)" is searched
// as "Dune", so an item without an author is matched against that title too.
func findEbook(ctx context.Context, item enrichmentItemRow, providers []metadata.Provider, owner metadata.ProviderIDOwnerLookup) bookenrich.Result {
	searchTitle := cleanEbookSearchTitle(item.Title, item.Author)
	return ebookKind.Find(ctx, bookenrich.Lookup{
		ContentID:     item.ContentID,
		Title:         item.Title,
		Author:        item.Author,
		Year:          item.Year,
		Language:      item.Language,
		ProviderIDs:   item.ProviderIDs,
		SearchTitle:   searchTitle,
		SearchAuthor:  item.Author,
		NoAuthorTitle: searchTitle,
	}, providers, owner)
}

// maxEbookSearchTitleBytes bounds the title and author text that
// cleanEbookSearchTitle works on. Both come from book metadata (an EPUB's OPF
// may be 8 MiB), and the trailing-group peel and the author-suffix pattern
// grow superlinearly with length: a 64 KB title took about a minute. Real
// titles and author names stay well under this.
const maxEbookSearchTitleBytes = 1024

func cleanEbookSearchTitle(title, author string) string {
	if len(title) > maxEbookSearchTitleBytes {
		cut := maxEbookSearchTitleBytes
		for cut > 0 && !utf8.RuneStart(title[cut]) {
			cut--
		}
		title = title[:cut]
	}
	title = strings.ReplaceAll(title, "_", " ")
	if a := strings.TrimSpace(author); a != "" && len(a) <= maxEbookSearchTitleBytes {
		// Strip the author only when it is a true trailing suffix (optionally
		// followed by a series/volume parenthetical). Anchoring to the end avoids
		// truncating valid title text when " - <author>" appears mid-title.
		authorSuffixRE := regexp.MustCompile(`(?i)\s-\s*` + regexp.QuoteMeta(a) + `(?:\s*[\(\[][^)\]]*[\)\]])*\s*$`)
		title = authorSuffixRE.ReplaceAllString(title, "")
	}
	// Normalize trailing series/edition parentheticals. A bare year ("(2019)")
	// is dropped because SearchQuery.Year already carries it. A series/volume
	// marker ("(The Raven Brothers Book 4)", "[#3]") is DROPPED too. Other
	// parentheticals ("(Illustrated)") are meaningful title text and survive.
	//
	// The marker used to be unwrapped — brackets removed, words kept — so that
	// distinct volumes searched distinctly rather than collapsing onto one
	// provider work. That cost far more than it bought: retail furniture like
	// "Second Skin Book 1" is not in provider catalogs, so it did not
	// disambiguate the search, it broke it. Sampling 40 parked no_match ebooks
	// against Open Library, the unwrapped form this function used to emit
	// matched 0 while the bare title matched 24.
	//
	// Dropping it is safe now because the disambiguation moved to where it can
	// actually work: metadata.BestMatch scores candidates against the raw
	// item.Title, which still carries the volume, and treats a volume
	// disagreement as fatal. So "Mad Dog" can be searched while a returned
	// "Mad Dog (Savage Saints MC Book 2)" is still rejected for a Book 5 item.
	// The series text never had to be in the query — it had to be in the check.
	for {
		m := ebookTrailingGroupRE.FindStringSubmatch(title)
		if m == nil {
			break
		}
		inner := strings.TrimSpace(m[1])
		base := strings.TrimSpace(title[:len(title)-len(m[0])])
		if base == "" {
			break // never reduce the title to nothing
		}
		if ebookYearOnlyRE.MatchString(inner) {
			title = base
			continue // peel stacked groups (e.g. a year behind a series marker)
		}
		if ebookSeriesNoiseRE.MatchString(inner) {
			title = base
			continue // peel stacked markers, e.g. "(Book 4) (2019)"
		}
		if ebookEditionNoiseRE.MatchString(inner) {
			title = base
			continue // peel retail edition suffixes, e.g. "(AmazonClassics Edition)"
		}
		break // meaningful parenthetical — leave intact
	}
	return strings.Join(strings.Fields(title), " ")
}
