package recommendations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/embeddingvectors"
	"github.com/Silo-Server/silo-server/internal/models"
)

func ensureCanonicalDimensions(vec []float32) ([]float32, error) {
	return embeddingvectors.EnsureCanonicalDimensions(vec)
}

const embeddingLockSettingKey = "recommendations.embedding_lock"

// hnswEfSearch is the hnsw.ef_search candidate scans run with, whatever their
// LIMIT. With iterative scans the index keeps returning rows past ef_search,
// up to hnsw.max_scan_tuples, so a larger value only widens each step of the
// search. Raised with the LIMIT, it made the planner price the index above
// reading every embedding, so large candidate scans ran as exact scans,
// several times slower, for nearly the same candidates.
const hnswEfSearch = 200

// watchedActivityCTE unifies video watch progress and ebook reader progress
// into one activity stream. Episodes roll up to their parent series via
// COALESCE(e.series_id, ...). The ebook completed flag is derived from the
// shared finished-progress threshold.
var watchedActivityCTE = fmt.Sprintf(`
watched_activity AS (
	SELECT COALESCE(e.series_id, wp.media_item_id) AS item_id,
	       wp.media_item_id AS leaf_item_id,
	       wp.user_id,
	       wp.profile_id,
	       wp.user_id::text || ':' || COALESCE(wp.profile_id, '') AS watcher_id,
	       wp.updated_at,
	       wp.completed AS completed
	FROM   user_watch_progress wp
	LEFT JOIN episodes e ON e.content_id = wp.media_item_id
	WHERE  (wp.completed = true OR (wp.duration_seconds > 0 AND wp.position_seconds / wp.duration_seconds >= 0.5))
	  AND  NOT EXISTS (
		SELECT 1
		FROM   user_history_hidden_items hhi
		WHERE  hhi.user_id = wp.user_id
		  AND  hhi.profile_id = wp.profile_id
		  AND  hhi.media_item_id = wp.media_item_id
		  AND  wp.updated_at <= hhi.hidden_before
	  )
	UNION ALL
	SELECT erp.content_id AS item_id,
	       erp.content_id AS leaf_item_id,
	       erp.user_id,
	       erp.profile_id,
	       erp.user_id::text || ':' || COALESCE(erp.profile_id, '') AS watcher_id,
	       erp.updated_at,
	       erp.progress >= %s AS completed
	FROM   ebook_reader_progress erp
	WHERE  erp.progress >= 0.5
	  AND  NOT EXISTS (
		SELECT 1
		FROM   user_history_hidden_items hhi
		WHERE  hhi.user_id = erp.user_id
		  AND  hhi.profile_id = erp.profile_id
		  AND  hhi.media_item_id = erp.content_id
		  AND  erp.updated_at <= hhi.hidden_before
	  )
)`, catalog.EbookFinishedProgressThresholdSQL)

// recentCompletedItemIDsQuery lists a profile's most recently completed
// titles that are still in the catalog and of the media types bound at $4
// (recommendableMediaTypes), as found in its latest $5 completions, or in all
// of them when $5 is NULL. Progress outlives a deleted item, and an episode
// of a deleted series no longer rolls up to it, so a dead ID would otherwise
// take an anchor's place. Finished books are of no such type and not read.
//
// Each row also tells whether these were all the completions, and whether the
// title was completed after the oldest of them, which fixes its place whatever
// the older ones hold. A profile with no such title gets one row without one.
const recentCompletedItemIDsQuery = `
	WITH recent AS MATERIALIZED (
		SELECT media_item_id, updated_at
		FROM   user_watch_progress
		WHERE  user_id = $1 AND profile_id = $2 AND completed = true
		ORDER  BY updated_at DESC, media_item_id DESC
		LIMIT  $5
	), titles AS (
		SELECT COALESCE(e.series_id, recent.media_item_id) AS item_id,
		       MAX(recent.updated_at) AS completed_at
		FROM   recent
		LEFT JOIN episodes e ON e.content_id = recent.media_item_id
		WHERE  NOT EXISTS (
			SELECT 1
			FROM   user_history_hidden_items hhi
			WHERE  hhi.user_id = $1
			  AND  hhi.profile_id = $2
			  AND  hhi.media_item_id = recent.media_item_id
			  AND  recent.updated_at <= hhi.hidden_before
		)
		GROUP  BY 1
	)
	SELECT latest.item_id,
	       COALESCE(span.completions < $5, true),
	       COALESCE(latest.completed_at > span.oldest, false)
	FROM   (SELECT COUNT(*) AS completions, MIN(updated_at) AS oldest FROM recent) span
	LEFT JOIN LATERAL (
		SELECT item_id, completed_at
		FROM   titles
		WHERE  EXISTS (
			SELECT 1 FROM media_items mi
			WHERE  mi.content_id = titles.item_id AND mi.type = ANY($4)
		)
		ORDER  BY completed_at DESC, item_id ASC
		LIMIT  $3
	) latest ON true
	ORDER  BY latest.completed_at DESC, latest.item_id ASC
`

// recentCompletionsPerTitle is how many of a profile's latest completions
// GetRecentCompletedItemIDs reads for each title it wants before it reads all
// of them: a series is one title however many of its episodes were watched.
const recentCompletionsPerTitle = 50

// recommendableMediaTypes are the media types every recommendation row
// offers: the personal rows (For You, the cluster rows and type supplements,
// Because You Watched and its anchors, Similar Users, Watch Tonight's
// candidates), the non-personal rows (the default rows, Popular and the genre
// rows) and the taste-seed picker, and the Reader drops other types from
// cached rows. 1.0 supports movies and series; adding a type here extends all
// of them to it. Other types still shape the taste vector, and an item's own
// "More like this" list keeps to the item's type.
//
//nolint:goconst // The list is data: media types as media_items.type stores them.
var recommendableMediaTypes = []string{"movie", "series"}

// matchedTitleSQL admits, over media_items aliased mi, the matched titles the
// taste candidate queries draw from.
const matchedTitleSQL = "mi.status = 'matched'"

// crowdMinAccounts is how many login accounts must have watched a title
// before the server's viewing counts as a crowd: one household's profiles
// are one account, so their viewing alone is never "popular".
const crowdMinAccounts = 2

// Catalog-rating SQL over media_items aliased mi, shared by every row that
// ranks titles by their own rating. The catalog records no vote counts for
// most titles, and an obscure title's rating rests on a handful of votes, so
// a large catalog's best-rated titles are mostly ones nobody has heard of.
// An IMDb rating of 9.6 or more and a TMDB rating of 9.5 or more are nearly
// always such ratings (metadata files also copy a TMDB score into the IMDb
// field), so neither is trusted; an IMDb rating leads a TMDB one; and
// notable titles lead the rest.
const (
	// notableSQL marks a title whose metadata shows it is widely known: a
	// logo and at least five keywords. Of the titles whose IMDb vote count is
	// known, 98% of those with 10,000 votes or more are notable and 9% of
	// those with fewer than 100.
	notableSQL = `(mi.logo_path IS NOT NULL AND mi.logo_path <> '' AND COALESCE(cardinality(mi.keywords), 0) >= 5)`
	// guardedIMDbRatingSQL is the IMDb rating when it is trusted.
	guardedIMDbRatingSQL = `CASE WHEN mi.rating_imdb < 9.6 THEN mi.rating_imdb END`
	// guardedTMDBRatingSQL is the TMDB rating when it is trusted.
	guardedTMDBRatingSQL = `CASE WHEN mi.rating_tmdb < 9.5 THEN mi.rating_tmdb END`
	// ratingTierSQL is a title's rating reliability: 2 with a trusted IMDb
	// rating, 1 with only a trusted TMDB rating, else 0.
	ratingTierSQL = `CASE WHEN mi.rating_imdb < 9.6 THEN 2 WHEN mi.rating_tmdb < 9.5 THEN 1 ELSE 0 END`
	// catalogRatingSQL is a title's rating: trusted IMDb, else trusted TMDB.
	catalogRatingSQL = `COALESCE(` + guardedIMDbRatingSQL + `, ` + guardedTMDBRatingSQL + `)`
	// qualityRatingSQL is the rating the quality prior uses: catalogRatingSQL
	// of a notable title, else NULL. An obscure title's rating rests on a
	// handful of votes, so it is read as no rating, which the prior leaves
	// neutral, rather than as a top rating it would lift.
	qualityRatingSQL = `CASE WHEN ` + notableSQL + ` THEN ` + catalogRatingSQL + ` END`
	// catalogRatingOrderSQL ranks notable titles first, then by reliability
	// tier and catalogRatingSQL. idx_media_items_type_catalog_rank indexes
	// this order per media type; keep the two identical.
	catalogRatingOrderSQL = notableSQL + ` DESC, ` + ratingTierSQL + ` DESC, ` + guardedIMDbRatingSQL + ` DESC NULLS LAST, ` + guardedTMDBRatingSQL + ` DESC NULLS LAST`
)

// Repo provides database operations for the recommendation system.
type Repo struct {
	pool        *pgxpool.Pool
	titleCounts *titleCountCache
	keywords    *keywordCounts
	topGenre    topGenreCache
	tasteSeed   *catalog.IDListCache
}

// NewRepo creates a new Repo with the given connection pool.
func NewRepo(pool *pgxpool.Pool) *Repo {
	return &Repo{
		pool:        pool,
		titleCounts: newTitleCountCache(),
		keywords:    &keywordCounts{},
		tasteSeed:   catalog.NewIDListCache(5*time.Minute, 128*tasteSeedPoolSize),
	}
}

func (r *Repo) withHNSWCandidateScan(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin hnsw candidate scan tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Each scan is planned for its own arguments. A connection's cached
	// statement can otherwise switch to a generic plan, which cannot see how
	// many titles a genre array matches: it underestimates a common genre and
	// scans the genre index and sorts every match by distance instead of
	// walking the HNSW index.
	_, err = tx.Exec(ctx, `
		SELECT set_config('hnsw.iterative_scan', 'relaxed_order', true),
		       set_config('hnsw.ef_search', $1, true),
		       set_config('plan_cache_mode', 'force_custom_plan', true)
	`, strconv.Itoa(hnswEfSearch))
	if err != nil {
		return fmt.Errorf("configure hnsw candidate scan: %w", err)
	}

	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit hnsw candidate scan tx: %w", err)
	}
	return nil
}

// UserSimilarity represents a user with a similarity score relative to the
// requesting user's taste profile.
type UserSimilarity struct {
	UserID    int
	ProfileID string
	Score     float64
}

type EmbeddingTextCandidate struct {
	MediaItemID   string
	Model         string
	CanonicalText string
}

func embeddingEligibilityWhereClause() string {
	return recommendationItemEligibilityWhereClause("mi")
}

func recommendationItemEligibilityWhereClause(alias string) string {
	// Delegate to the shared embed-eligibility predicate so the recommendations
	// population stays identical to the catalog coverage denominator.
	return embeddingvectors.ItemEligibilityWhereClause(alias)
}

// EmbeddingWrite is one item's vector for UpsertEmbeddings.
type EmbeddingWrite struct {
	ItemID        string
	Embedding     []float32
	CanonicalText string
}

// UpsertEmbedding stores or updates an embedding for a media item.
func (r *Repo) UpsertEmbedding(ctx context.Context, itemID string, embedding []float32, model, canonicalText string) error {
	return r.UpsertEmbeddings(ctx, model, []EmbeddingWrite{{ItemID: itemID, Embedding: embedding, CanonicalText: canonicalText}})
}

// UpsertEmbeddings stores or updates the items' embeddings, all from model,
// and queues their search index updates, in one transaction: every write is
// stored, or none is. The statements go to the server in one round trip.
func (r *Repo) UpsertEmbeddings(ctx context.Context, model string, writes []EmbeddingWrite) error {
	if len(writes) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	// pgvector stores the canonical dimensions even for shorter models.
	// LZ4 reaches the padded tail where pglz often stops at the dense
	// prefix. Scope the preference to this transaction, so the schema
	// and backups still work on PostgreSQL builds without LZ4.
	for _, w := range writes {
		if len(w.Embedding) < CanonicalEmbeddingDimensions {
			batch.Queue(`DO $$ BEGIN
				SET LOCAL default_toast_compression = 'lz4';
			EXCEPTION WHEN invalid_parameter_value OR feature_not_supported THEN
				NULL;
			END $$`)
			break
		}
	}
	ids := make([]string, 0, len(writes))
	for _, w := range writes {
		padded, err := ensureCanonicalDimensions(w.Embedding)
		if err != nil {
			return fmt.Errorf("upsert embedding for item %s: %w", w.ItemID, err)
		}
		batch.Queue(`
			INSERT INTO media_item_embeddings (media_item_id, embedding, model, canonical_text)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (media_item_id) DO UPDATE
				SET embedding      = EXCLUDED.embedding,
				    model          = EXCLUDED.model,
				    canonical_text = EXCLUDED.canonical_text,
				    updated_at     = NOW()
		`, w.ItemID, pgvector.NewVector(padded), model, w.CanonicalText)
		ids = append(ids, w.ItemID)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin upsert of %d embeddings: %w", len(writes), err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("upsert %d embeddings: %w", len(writes), err)
	}
	if err := catalog.EnqueueSearchIndexUpserts(ctx, tx, ids); err != nil {
		return fmt.Errorf("enqueue catalog search embedding updates for %d items: %w", len(writes), err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit upsert of %d embeddings: %w", len(writes), err)
	}
	return nil
}

// GetEmbeddingLock retrieves the embedding lock metadata from server_settings.
func (r *Repo) GetEmbeddingLock(ctx context.Context) (*EmbeddingLock, error) {
	return ReadEmbeddingLock(ctx, r.pool)
}

// RowQuerier runs a query that returns at most one row. *pgxpool.Pool and
// pgx.Tx satisfy it.
type RowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ReadEmbeddingLock reads the embedding lock through q, which may be a
// transaction. It returns nil when no lock is set.
func ReadEmbeddingLock(ctx context.Context, q RowQuerier) (*EmbeddingLock, error) {
	var raw string
	err := q.QueryRow(ctx, `SELECT value FROM server_settings WHERE key = $1`, embeddingLockSettingKey).Scan(&raw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get embedding lock: %w", err)
	}
	return ParseEmbeddingLock(raw)
}

// SetEmbeddingLock stores the embedding lock metadata in server_settings.
func (r *Repo) SetEmbeddingLock(ctx context.Context, lock EmbeddingLock) error {
	if lock.StorageDimensions == 0 {
		lock.StorageDimensions = CanonicalEmbeddingDimensions
	}
	raw, err := lock.Marshal()
	if err != nil {
		return err
	}
	_, err = r.pool.Exec(ctx, `
		INSERT INTO server_settings (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value
	`, embeddingLockSettingKey, raw)
	if err != nil {
		return fmt.Errorf("set embedding lock: %w", err)
	}
	return nil
}

// GetEmbedding retrieves the embedding vector for a media item.
// Returns nil, nil when no embedding exists.
func (r *Repo) GetEmbedding(ctx context.Context, itemID string) ([]float32, error) {
	var v pgvector.HalfVector
	err := r.pool.QueryRow(ctx,
		`SELECT embedding::halfvec FROM media_item_embeddings WHERE media_item_id = $1`,
		itemID,
	).Scan(&v)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get embedding for item %s: %w", itemID, err)
	}
	return v.Slice(), nil
}

// excludeEmbeddingIDsCondition drops the item IDs bound to $2 from an
// embedding scan.
const excludeEmbeddingIDsCondition = "e.media_item_id != ALL($2)"

// ThemeMinSeeds is the fewest embedded seeds ThemeNeighbors builds a theme
// from; one or two titles describe themselves, not a theme.
const ThemeMinSeeds = 3

// ThemeNeighbors returns movies and series near the theme the seed items
// share: the average of their embeddings. Results are nearest first and stop
// at the median seed's distance from that average, so every title returned is
// at least as close to the theme as a typical seed. Seeds are excluded. It
// returns nil when fewer than ThemeMinSeeds seeds have embeddings. filter's
// library and maturity limits apply in the query; limit bounds the scan.
func (r *Repo) ThemeNeighbors(ctx context.Context, seedIDs []string, limit int, filter catalog.AccessFilter) ([]ScoredItem, error) {
	if len(seedIDs) == 0 || limit <= 0 {
		return nil, nil
	}
	if filter.AllowedLibraryIDs != nil && len(filter.AllowedLibraryIDs) == 0 {
		return nil, nil
	}
	var (
		centroid pgvector.HalfVector
		seeds    int
		cutoff   *float64
	)
	err := r.pool.QueryRow(ctx, `
		WITH seeds AS (
			SELECT embedding::halfvec(3072) AS v
			FROM   media_item_embeddings
			WHERE  media_item_id = ANY($1)
		), centroid AS (
			SELECT avg(embedding)::halfvec(3072) AS v
			FROM   media_item_embeddings
			WHERE  media_item_id = ANY($1)
		)
		SELECT centroid.v,
		       (SELECT count(*) FROM seeds),
		       (SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY seeds.v <=> centroid.v) FROM seeds)
		FROM   centroid
		WHERE  centroid.v IS NOT NULL`, seedIDs).Scan(&centroid, &seeds, &cutoff)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("theme centroid: %w", err)
	}
	if seeds < ThemeMinSeeds || cutoff == nil {
		return nil, nil
	}

	conditions := []string{excludeEmbeddingIDsCondition, "mi.type IN ('movie', 'series')"}
	args := []any{centroid, seedIDs, limit}
	argIdx := len(args) + 1
	catalog.ApplyListedLibraryAccessFilter("mi.content_id", filter, &conditions, &args, &argIdx)
	catalog.ApplyMaturityLimits("mi", filter, &conditions, &args, &argIdx)
	query := fmt.Sprintf(`
			SELECT e.media_item_id,
			       e.embedding::halfvec(3072) <=> $1::halfvec(3072) AS distance
			FROM   media_item_embeddings e
			JOIN   media_items mi ON mi.content_id = e.media_item_id
			WHERE  %s
			ORDER  BY e.embedding::halfvec(3072) <=> $1::halfvec(3072)
			LIMIT  $3`, strings.Join(conditions, " AND "))

	var items []ScoredItem
	err = r.withHNSWCandidateScan(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var distance float64
			if err := rows.Scan(&id, &distance); err != nil {
				return fmt.Errorf("scanning theme neighbor: %w", err)
			}
			// Relaxed-order iterative scans can return a farther row before
			// a nearer one, so filter rather than stop at the first miss.
			if distance <= *cutoff {
				items = append(items, ScoredItem{MediaItemID: id, Score: 1 - distance})
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("theme neighbors: %w", err)
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Score > items[j].Score })
	return items, nil
}

// FindSimilar returns items ordered by cosine similarity to the given embedding,
// excluding the specified item IDs. When mediaType is non-empty, results are
// restricted to that media_items.type so cross-media-type results never appear
// (e.g. an audiobook in a "Similar to this movie" rail) once audiobook
// embeddings exist alongside movie/series ones. filter's library and maturity
// limits apply in the query, as in findTasteProfileCandidates, so a restricted
// viewer gets limit items it can see; a zero filter applies none.
func (r *Repo) FindSimilar(ctx context.Context, embedding []float32, excludeIDs []string, mediaType string, limit int, filter catalog.AccessFilter) ([]ScoredItem, error) {
	candidates, err := r.findSimilar(ctx, embedding, excludeIDs, mediaType, limit, filter, false)
	if err != nil {
		return nil, err
	}
	items := make([]ScoredItem, len(candidates))
	for i := range candidates {
		items[i] = candidates[i].ScoredItem
	}
	return items, nil
}

// CandidateDetails is what ranking reads about a candidate: the title, year,
// type and genres validation and the genre cap compare, the embedding MMR and
// the aversion compare candidates by, when it was added for the recency
// boost, and its quality rating for the quality prior. Embedding is empty for
// an item without one, and Quality for one without a quality rating (see
// qualityRatingSQL). Studios are not read.
type CandidateDetails struct {
	Meta      ItemMetadata
	embedding candidateVector
	AddedAt   time.Time
	Quality   *float64
}

// candidateDetailColumns selects, over media_items mi and
// media_item_embeddings e, the columns scanCandidateDetails scans, named as
// candidateDetailNames lists them.
const candidateDetailColumns = `mi.title AS title, COALESCE(mi.year, 0) AS year, mi.genres AS genres, mi.type AS type,
	       mi.created_at AS created_at, ` + qualityRatingSQL + ` AS quality, e.embedding::halfvec AS embedding`

// candidateDetailNames are the names candidateDetailColumns selects, for a
// query over a subquery that selected them.
const candidateDetailNames = `title, year, genres, type, created_at, quality, embedding`

// scanCandidateDetails reads the metadata and the trailing halfvec column.
// A nil scan destination leaves the binary value in pgx's row buffer. Text
// results still use pgvector's normal scanner.
func scanCandidateDetails(rows pgx.Rows, d *CandidateDetails, prefix ...any) error {
	fields := rows.FieldDescriptions()
	last := len(fields) - 1
	var vec *pgvector.HalfVector
	var dest any
	if fields[last].Format != pgx.BinaryFormatCode {
		dest = &vec
	}
	if err := rows.Scan(append(prefix, &d.Meta.Title, &d.Meta.Year, &d.Meta.Genres, &d.Meta.Type, &d.AddedAt, &d.Quality, dest)...); err != nil {
		return err
	}
	if dest == nil {
		v, err := decodeCandidateVector(rows.RawValues()[last])
		if err != nil {
			return err
		}
		d.embedding = v
	} else if vec != nil {
		d.embedding = floatVector(vec.Slice())
	}
	return nil
}

// SimilarCandidate is a FindSimilarCandidates result.
type SimilarCandidate struct {
	ScoredItem
	Details CandidateDetails
}

// FindSimilarCandidates is FindSimilar returning each item's details, read by
// the same query, so the Similar list need not read them again.
func (r *Repo) FindSimilarCandidates(ctx context.Context, embedding []float32, excludeIDs []string, mediaType string, limit int, filter catalog.AccessFilter) ([]SimilarCandidate, error) {
	return r.findSimilar(ctx, embedding, excludeIDs, mediaType, limit, filter, true)
}

// findSimilar is FindSimilar, also reading each item's details when
// withDetails is set.
func (r *Repo) findSimilar(ctx context.Context, embedding []float32, excludeIDs []string, mediaType string, limit int, filter catalog.AccessFilter, withDetails bool) ([]SimilarCandidate, error) {
	if filter.AllowedLibraryIDs != nil && len(filter.AllowedLibraryIDs) == 0 {
		return []SimilarCandidate{}, nil
	}
	if excludeIDs == nil {
		excludeIDs = []string{}
	}
	conditions := []string{
		excludeEmbeddingIDsCondition,
		"($4 = '' OR mi.type = $4)",
	}
	args := []any{pgvector.NewHalfVector(embedding), excludeIDs, limit, mediaType}
	argIdx := len(args) + 1
	catalog.ApplyListedLibraryAccessFilter("mi.content_id", filter, &conditions, &args, &argIdx)
	catalog.ApplyMaturityLimits("mi", filter, &conditions, &args, &argIdx)
	details := ""
	if withDetails {
		details = `,
			       ` + candidateDetailColumns
	}
	// The distance is selected exactly as ORDER BY writes it, so a plan that
	// sorts instead of using the index (small or narrowly filtered catalogs)
	// computes it once per row and sorts by it. Selecting 1 - distance made
	// such a plan read and convert every candidate's embedding twice. The
	// similarity is 1 - distance, computed below.
	query := fmt.Sprintf(`
			SELECT e.media_item_id,
			       e.embedding::halfvec(3072) <=> $1::halfvec(3072) AS distance%s
			FROM   media_item_embeddings e
			JOIN   media_items mi ON mi.content_id = e.media_item_id
			WHERE  %s
			ORDER  BY e.embedding::halfvec(3072) <=> $1::halfvec(3072)
			LIMIT  $3`, details, strings.Join(conditions, " AND "))

	var items []SimilarCandidate
	err := r.withHNSWCandidateScan(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		items = make([]SimilarCandidate, 0, limit)
		for rows.Next() {
			var item SimilarCandidate
			var distance float64
			var scanErr error
			if withDetails {
				scanErr = scanCandidateDetails(rows, &item.Details, &item.MediaItemID, &distance)
			} else {
				scanErr = rows.Scan(&item.MediaItemID, &distance)
			}
			if scanErr != nil {
				return fmt.Errorf("scanning similar item: %w", scanErr)
			}
			item.Score = 1 - distance
			items = append(items, item)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterating similar items: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("find similar items: %w", err)
	}
	return items, nil
}

// GetCandidateDetails returns the details of each item in itemIDs that
// exists, keyed by item ID.
func (r *Repo) GetCandidateDetails(ctx context.Context, itemIDs []string) (map[string]CandidateDetails, error) {
	if len(itemIDs) == 0 {
		return map[string]CandidateDetails{}, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT mi.content_id, `+candidateDetailColumns+`
		FROM   media_items mi
		LEFT   JOIN media_item_embeddings e ON e.media_item_id = mi.content_id
		WHERE  mi.content_id = ANY($1)`,
		itemIDs)
	if err != nil {
		return nil, fmt.Errorf("get candidate details: %w", err)
	}
	defer rows.Close()

	result := make(map[string]CandidateDetails, len(itemIDs))
	for rows.Next() {
		var id string
		var d CandidateDetails
		if err := scanCandidateDetails(rows, &d, &id); err != nil {
			return nil, fmt.Errorf("scan candidate details: %w", err)
		}
		result[id] = d
	}
	return result, rows.Err()
}

// TopDirectors returns up to limit names credited as director on the most of
// itemIDs, most titles first, ties by name. Two people of one name count as
// one, since only the name is shown.
func (r *Repo) TopDirectors(ctx context.Context, itemIDs []string, limit int) ([]string, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT p.name
		FROM   item_people ip
		JOIN   people p ON p.id = ip.person_id
		WHERE  ip.content_id = ANY($1) AND ip.kind = $2
		GROUP  BY p.name
		ORDER  BY COUNT(DISTINCT ip.content_id) DESC, p.name
		LIMIT  $3`, itemIDs, models.PersonKindDirector, limit)
	if err != nil {
		return nil, fmt.Errorf("top directors: %w", err)
	}
	names, err := pgx.AppendRows([]string{}, rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("top directors: %w", err)
	}
	return names, nil
}

// FindTasteProfileCandidates returns full-library discover candidates for a
// user's taste-profile embedding: matched titles of recommendableMediaTypes,
// optionally constrained to items sharing at least one selected genre and to
// the caller's access scope, with each candidate's genres.
func (r *Repo) FindTasteProfileCandidates(
	ctx context.Context,
	embedding []float32,
	excludeIDs []string,
	genres []string,
	limit int,
	filter catalog.AccessFilter,
) ([]ScoredItem, map[string][]string, error) {
	items, details, err := r.findTasteProfileCandidates(ctx, embedding, excludeIDs, genres, limit, filter, "", false)
	if err != nil {
		return nil, nil, err
	}
	return items, candidateGenres(details), nil
}

// FindTasteProfileCandidatesWithDetails is FindTasteProfileCandidates, for
// mediaType alone when it is set, returning each candidate's details, read by
// the same query, so ranking need not read them again. A type outside
// recommendableMediaTypes has no candidates.
func (r *Repo) FindTasteProfileCandidatesWithDetails(
	ctx context.Context,
	embedding []float32,
	excludeIDs []string,
	genres []string,
	limit int,
	filter catalog.AccessFilter,
	mediaType string,
) ([]ScoredItem, map[string]CandidateDetails, error) {
	return r.findTasteProfileCandidates(ctx, embedding, excludeIDs, genres, limit, filter, mediaType, true)
}

// findTasteProfileCandidates reads the candidates with their details when
// withDetails is set, and otherwise with their genres alone, empty rather
// than nil for a title without any.
func (r *Repo) findTasteProfileCandidates(
	ctx context.Context,
	embedding []float32,
	excludeIDs []string,
	genres []string,
	limit int,
	filter catalog.AccessFilter,
	mediaType string,
	withDetails bool,
) ([]ScoredItem, map[string]CandidateDetails, error) {
	if embedding == nil || limit <= 0 {
		return []ScoredItem{}, map[string]CandidateDetails{}, nil
	}
	if excludeIDs == nil {
		excludeIDs = []string{}
	}

	// Candidates are matched titles of recommendableMediaTypes; a type
	// supplement asks for one of them.
	mediaTypes := recommendableMediaTypes
	if mediaType != "" {
		if !slices.Contains(recommendableMediaTypes, mediaType) {
			return []ScoredItem{}, map[string]CandidateDetails{}, nil
		}
		mediaTypes = []string{mediaType}
	}
	conditions := []string{
		matchedTitleSQL,
		"mi.type = ANY($3)",
		excludeEmbeddingIDsCondition,
	}
	args := []any{pgvector.NewHalfVector(embedding), excludeIDs, mediaTypes}
	argIdx := 4

	// A genre constraint only filters: candidates are the nearest titles
	// sharing at least one genre, in distance order. Ranking by how many
	// genres match would let a distant title that matches every genre push
	// a close one out of the pool; callers that want genre-first order, such
	// as Watch Tonight cards, read a wider pool and re-rank it themselves.
	if len(genres) > 0 {
		conditions = append(conditions, fmt.Sprintf("mi.genres && $%d", argIdx))
		args = append(args, genres)
		argIdx++
	}

	if filter.AllowedLibraryIDs != nil {
		if len(filter.AllowedLibraryIDs) == 0 {
			return []ScoredItem{}, map[string]CandidateDetails{}, nil
		}
	}
	catalog.ApplyListedLibraryAccessFilter("mi.content_id", filter, &conditions, &args, &argIdx)

	catalog.ApplyMaturityLimits("mi", filter, &conditions, &args, &argIdx)

	columns, names := `COALESCE(mi.genres, '{}'::text[]) AS genres`, `genres`
	if withDetails {
		columns, names = candidateDetailColumns, candidateDetailNames
	}
	// relaxed_order iterative scans can return the ANN rows slightly out of
	// order, so the outer query restores exact distance order. As pgvector
	// documents, the CTE is materialized and the sort is on distance + 0, so
	// the planner cannot take the scan's order as already sorted.
	query := fmt.Sprintf(`
			WITH ann_candidates AS MATERIALIZED (
				SELECT mi.content_id,
				       e.embedding::halfvec(3072) <=> $1::halfvec(3072) AS distance,
				       %s
				FROM   media_item_embeddings e
				JOIN   media_items mi ON mi.content_id = e.media_item_id
				WHERE  %s
				ORDER  BY e.embedding::halfvec(3072) <=> $1::halfvec(3072)
				LIMIT  $%d
			)
			SELECT content_id, distance, %s
			FROM   ann_candidates
			ORDER  BY distance + 0 ASC, content_id`,
		columns,
		strings.Join(conditions, " AND "),
		argIdx,
		names,
	)
	args = append(args, limit)

	var items []ScoredItem
	details := make(map[string]CandidateDetails, limit)
	err := r.withHNSWCandidateScan(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		items = make([]ScoredItem, 0, limit)
		for rows.Next() {
			item := ScoredItem{Reason: "taste_profile_match"}
			var distance float64
			var d CandidateDetails
			var scanErr error
			if withDetails {
				scanErr = scanCandidateDetails(rows, &d, &item.MediaItemID, &distance)
			} else {
				scanErr = rows.Scan(&item.MediaItemID, &distance, &d.Meta.Genres)
			}
			if scanErr != nil {
				return fmt.Errorf("scan taste profile candidate: %w", scanErr)
			}
			item.Score = 1 - distance
			items = append(items, item)
			details[item.MediaItemID] = d
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate taste profile candidates: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("find taste profile candidates: %w", err)
	}

	return items, details, nil
}

// buildItemsNeedingEmbeddingSQL returns the cheap missing/model-stale candidate
// query. It deliberately avoids the per-row item_people LATERAL joins that the
// text-staleness CTE (ListEmbeddingTextCandidates) needs, so the active-backfill
// pass stays cheap: a single LEFT JOIN on the embeddings table is enough to find
// rows that have no embedding or were embedded under a different model. Ordering
// by content_id makes the $2 cursor stable across calls.
// Args: $1 = current model, $2 = afterID cursor (empty for the first page), $3 = limit.
func buildItemsNeedingEmbeddingSQL() string {
	return fmt.Sprintf(`
		SELECT mi.content_id
		FROM   media_items mi
		LEFT JOIN media_item_embeddings e ON e.media_item_id = mi.content_id
		WHERE  %s
		  AND  (e.media_item_id IS NULL OR e.model != $1)
		  AND  ($2 = '' OR mi.content_id > $2)
		ORDER  BY mi.content_id
		LIMIT  $3
	`, embeddingEligibilityWhereClause())
}

// ItemsNeedingEmbedding returns content IDs of media items that either have no
// embedding or whose embedding was generated with a different model, ordered by
// content_id and paged via afterID (pass "" for the first page). This is the
// "cheap" pass of the embedding backfill: it intentionally does NOT detect
// text-staleness (which would require the expensive item_people LATERAL joins);
// re-embedding text-changed items is handled separately by
// ListEmbeddingTextCandidates.
//
// Books bypass the status='matched' gate because their scanner/plugin-derived
// metadata is authoritative as soon as the scan/enrichment completes.
func (r *Repo) ItemsNeedingEmbedding(ctx context.Context, currentModel, afterID string, limit int) ([]string, error) {
	rows, err := r.pool.Query(ctx, buildItemsNeedingEmbeddingSQL(), currentModel, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("items needing embedding: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning content_id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating items needing embedding: %w", err)
	}
	return ids, nil
}

// ListEmbeddingTextCandidates returns items embedded with currentModel whose
// stored canonical text differs from the text rebuilt here in SQL, ordered by
// content_id and paged via afterID (pass "" for the first page). The SQL text
// approximates embeddings.BuildEmbeddingText, so callers re-check each row in
// Go before re-embedding it.
func (r *Repo) ListEmbeddingTextCandidates(ctx context.Context, afterID, currentModel string, limit int) ([]EmbeddingTextCandidate, error) {
	query := fmt.Sprintf(`
		-- Keep current_text in sync with embeddings.BuildEmbeddingText.
		-- Book lines map to embeddings.mediaTypeLabel + the author/narrator
		-- branch in BuildEmbeddingText; any divergence here forces book items
		-- to re-embed every job run. People sort like sortItemPeople in Go:
		-- sort_order, then name and character compared byte by byte
		-- (COLLATE "C"), then person_id.
		WITH text_candidates AS (
			SELECT mi.content_id,
			       COALESCE(e.model, '') AS model,
			       COALESCE(e.canonical_text, '') AS canonical_text,
			       array_to_string(array_remove(ARRAY[
			           CASE
			               WHEN cardinality(COALESCE(mi.genres, ARRAY[]::text[])) > 0 AND COALESCE(mi.overview, '') <> ''
			                   THEN array_to_string(mi.genres, ', ') || ' ' || CASE WHEN mi.type = 'series' THEN 'TV series' WHEN mi.type = 'audiobook' THEN 'audiobook' WHEN mi.type = 'ebook' THEN 'ebook' ELSE 'movie' END || ' about ' || substr(mi.overview, 1, 1000)
			               WHEN cardinality(COALESCE(mi.genres, ARRAY[]::text[])) > 0
			                   THEN array_to_string(mi.genres, ', ') || ' ' || CASE WHEN mi.type = 'series' THEN 'TV series' WHEN mi.type = 'audiobook' THEN 'audiobook' WHEN mi.type = 'ebook' THEN 'ebook' ELSE 'movie' END
			               WHEN COALESCE(mi.overview, '') <> ''
			                   THEN CASE WHEN mi.type = 'series' THEN 'TV series' WHEN mi.type = 'audiobook' THEN 'audiobook' WHEN mi.type = 'ebook' THEN 'ebook' ELSE 'movie' END || '. ' || substr(mi.overview, 1, 1000)
			               ELSE NULL
			           END,
			           CASE WHEN COALESCE(mi.year, 0) > 0
			                THEN COALESCE(mi.title, '') || ' (' || mi.year::text || ')'
			                ELSE COALESCE(mi.title, '')
			           END,
			           CASE WHEN COALESCE(mi.content_rating, '') <> '' THEN 'Rated ' || mi.content_rating ELSE NULL END,
			           CASE WHEN COALESCE(mi.tagline, '') <> '' THEN '"' || mi.tagline || '"' ELSE NULL END,
			           CASE WHEN mi.type NOT IN ('audiobook', 'ebook') AND actors.names <> '' THEN 'Cast: ' || actors.names ELSE NULL END,
			           CASE WHEN mi.type NOT IN ('audiobook', 'ebook') AND directors.names <> '' THEN 'Directed by ' || directors.names ELSE NULL END,
			           CASE
			               WHEN mi.type IN ('audiobook', 'ebook') AND authors.names <> '' THEN 'Written by ' || authors.names
			               WHEN mi.type NOT IN ('audiobook', 'ebook') AND writers.names <> '' THEN 'Written by ' || writers.names
			               ELSE NULL
			           END,
			           CASE WHEN mi.type = 'audiobook' AND narrators.names <> '' THEN 'Narrated by ' || narrators.names ELSE NULL END,
			           CASE WHEN cardinality(COALESCE(mi.keywords, ARRAY[]::text[])) > 0 THEN 'Keywords: ' || array_to_string((mi.keywords)[1:5], ', ') ELSE NULL END,
			           CASE WHEN COALESCE(mi.original_language, '') <> '' THEN 'Original language: ' || mi.original_language ELSE NULL END,
			           CASE WHEN cardinality(COALESCE(mi.studios, ARRAY[]::text[])) > 0 THEN 'Studios: ' || array_to_string(mi.studios, ', ') ELSE NULL END,
			           CASE WHEN cardinality(COALESCE(mi.networks, ARRAY[]::text[])) > 0 THEN 'Network: ' || array_to_string(mi.networks, ', ') ELSE NULL END,
			           CASE WHEN cardinality(COALESCE(mi.countries, ARRAY[]::text[])) > 0 THEN 'Country: ' || array_to_string((mi.countries)[1:2], ', ') ELSE NULL END
			       ]::text[], NULL), '. ') AS current_text
			FROM   media_items mi
			LEFT JOIN media_item_embeddings e ON e.media_item_id = mi.content_id
			LEFT JOIN LATERAL (
				SELECT COALESCE(string_agg(
					CASE WHEN ranked.character <> '' THEN ranked.name || ' as ' || ranked.character ELSE ranked.name END,
					', ' ORDER BY ranked.sort_order, ranked.name COLLATE "C", ranked.character COLLATE "C", ranked.person_id
				), '') AS names
				FROM (
					SELECT COALESCE(p.name, '') AS name,
					       COALESCE(ip.character, '') AS character,
					       ip.sort_order,
					       ip.person_id
					FROM item_people ip
					JOIN people p ON p.id = ip.person_id
					WHERE ip.content_id = mi.content_id
					  AND ip.kind = 1
					ORDER BY ip.sort_order, p.name COLLATE "C", COALESCE(ip.character, '') COLLATE "C", ip.person_id
					LIMIT 5
				) ranked
			) actors ON TRUE
			LEFT JOIN LATERAL (
				SELECT COALESCE(string_agg(COALESCE(p.name, ''), ', ' ORDER BY ip.sort_order, p.name COLLATE "C", COALESCE(ip.character, '') COLLATE "C", ip.person_id), '') AS names
				FROM item_people ip
				JOIN people p ON p.id = ip.person_id
				WHERE ip.content_id = mi.content_id
				  AND ip.kind = 2
			) directors ON TRUE
			LEFT JOIN LATERAL (
				SELECT COALESCE(string_agg(COALESCE(p.name, ''), ', ' ORDER BY ip.sort_order, p.name COLLATE "C", COALESCE(ip.character, '') COLLATE "C", ip.person_id), '') AS names
				FROM item_people ip
				JOIN people p ON p.id = ip.person_id
				WHERE ip.content_id = mi.content_id
				  AND ip.kind = 3
			) writers ON TRUE
			LEFT JOIN LATERAL (
				SELECT COALESCE(string_agg(COALESCE(p.name, ''), ', ' ORDER BY ip.sort_order, p.name COLLATE "C", COALESCE(ip.character, '') COLLATE "C", ip.person_id), '') AS names
				FROM item_people ip
				JOIN people p ON p.id = ip.person_id
				WHERE ip.content_id = mi.content_id
				  AND ip.kind = 7
			) authors ON TRUE
			LEFT JOIN LATERAL (
				SELECT COALESCE(string_agg(COALESCE(p.name, ''), ', ' ORDER BY ip.sort_order, p.name COLLATE "C", COALESCE(ip.character, '') COLLATE "C", ip.person_id), '') AS names
				FROM item_people ip
				JOIN people p ON p.id = ip.person_id
				WHERE ip.content_id = mi.content_id
				  AND ip.kind = 8
			) narrators ON TRUE
			WHERE  %s
			  AND  ($1 = '' OR mi.content_id > $1)
		)
		SELECT mi.content_id,
		       mi.model,
		       mi.canonical_text
		FROM   text_candidates mi
		WHERE  mi.model = $2
		  AND  mi.canonical_text IS DISTINCT FROM mi.current_text
		ORDER  BY mi.content_id
		LIMIT  $3
	`, embeddingEligibilityWhereClause())
	rows, err := r.pool.Query(ctx, query, afterID, currentModel, limit)
	if err != nil {
		return nil, fmt.Errorf("embedding text candidates: %w", err)
	}
	defer rows.Close()

	var candidates []EmbeddingTextCandidate
	for rows.Next() {
		var candidate EmbeddingTextCandidate
		if err := rows.Scan(&candidate.MediaItemID, &candidate.Model, &candidate.CanonicalText); err != nil {
			return nil, fmt.Errorf("scanning embedding text candidate: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating embedding text candidates: %w", err)
	}
	return candidates, nil
}

// HasEmbeddingsFromModel reports whether any item has an embedding from model,
// such as one a catalog import stored.
func (r *Repo) HasEmbeddingsFromModel(ctx context.Context, model string) (bool, error) {
	var has bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_item_embeddings WHERE model = $1)`, model).Scan(&has); err != nil {
		return false, fmt.Errorf("check embeddings from model: %w", err)
	}
	return has, nil
}

// EmbeddingCount returns the total number of stored embeddings.
func (r *Repo) EmbeddingCount(ctx context.Context) (int, error) {
	var count int
	err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM media_item_embeddings`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("embedding count: %w", err)
	}
	return count, nil
}

// TotalMediaItemCount returns the number of media items eligible for embedding.
// Mirrors the status/type gate in ItemsNeedingEmbedding so progress reporting
// (used by the admin worker UI) lines up with what the job actually does.
func (r *Repo) TotalMediaItemCount(ctx context.Context) (int, error) {
	var count int
	query := fmt.Sprintf(`SELECT COUNT(*) FROM media_items mi WHERE %s`, embeddingEligibilityWhereClause())
	err := r.pool.QueryRow(ctx, query).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("total media item count: %w", err)
	}
	return count, nil
}

// TasteProfileCount returns the number of profiles with a taste vector. Rows
// cleared for having no positive signal (see ClearTasteProfile) do not count.
func (r *Repo) TasteProfileCount(ctx context.Context) (int, error) {
	var count int
	err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM user_taste_profiles WHERE embedding IS NOT NULL`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("taste profile count: %w", err)
	}
	return count, nil
}

// CacheEntryCount returns the total number of non-expired recommendation cache entries.
func (r *Repo) CacheEntryCount(ctx context.Context) (int, error) {
	var count int
	err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM recommendation_cache WHERE expires_at > NOW()`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("cache entry count: %w", err)
	}
	return count, nil
}

// Now returns the database's current time. Refresh start times come from
// here, so they compare correctly with stale marks the database stamps.
func (r *Repo) Now(ctx context.Context) (time.Time, error) {
	var now time.Time
	if err := r.pool.QueryRow(ctx, `SELECT NOW()`).Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("read database time: %w", err)
	}
	return now, nil
}

// UpsertTasteProfile stores or updates a user's precomputed taste profile: its
// vector and the terms ranked beside it.
// updatedAt is when the refresh that built it started reading signals, so a
// stale mark written after that stays newer than the profile.
func (r *Repo) UpsertTasteProfile(ctx context.Context, userID int, profileID string, embedding []float32, terms tasteTerms, signalCounts map[string]int, maxContentRating string, updatedAt time.Time) error {
	countsJSON, err := json.Marshal(signalCounts)
	if err != nil {
		return fmt.Errorf("marshaling signal counts: %w", err)
	}
	termsJSON, err := json.Marshal(terms)
	if err != nil {
		return fmt.Errorf("marshaling taste terms: %w", err)
	}

	_, err = r.pool.Exec(ctx, `
		INSERT INTO user_taste_profiles
			(user_id, profile_id, embedding, signal_counts, max_content_rating, updated_at, taste_terms)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (user_id, profile_id) DO UPDATE
			SET embedding          = EXCLUDED.embedding,
			    taste_terms        = EXCLUDED.taste_terms,
			    signal_counts      = EXCLUDED.signal_counts,
			    max_content_rating = EXCLUDED.max_content_rating,
			    updated_at         = EXCLUDED.updated_at
	`, userID, profileID, pgvector.NewVector(embedding), countsJSON, maxContentRating, updatedAt, termsJSON)
	if err != nil {
		return fmt.Errorf("upsert taste profile for user %d profile %s: %w", userID, profileID, err)
	}
	return nil
}

// clearTasteVectorQuery clears an existing taste row. A row a concurrent
// profile purge deleted stays deleted: UPDATE skips it, where an upsert would
// insert it again.
const clearTasteVectorQuery = `
		UPDATE user_taste_profiles
		SET    embedding          = NULL,
		       taste_terms        = DEFAULT,
		       signal_counts      = $3,
		       max_content_rating = $4,
		       updated_at         = $5
		WHERE  user_id = $1 AND profile_id = $2`

// createClearedTasteProfileQuery is clearTasteVectorQuery that also creates a
// missing row.
const createClearedTasteProfileQuery = `
		INSERT INTO user_taste_profiles
			(user_id, profile_id, embedding, signal_counts, max_content_rating, updated_at)
		VALUES ($1, $2, NULL, $3, $4, $5)
		ON CONFLICT (user_id, profile_id) DO UPDATE
			SET embedding          = NULL,
			    taste_terms        = DEFAULT,
			    signal_counts      = EXCLUDED.signal_counts,
			    max_content_rating = EXCLUDED.max_content_rating,
			    updated_at         = EXCLUDED.updated_at`

// ClearTasteProfile stores a profile that has no positive taste signal. In one
// transaction it sets the profile's row to signalCounts and no taste vector,
// and deletes the profile's taste clusters and every cached row of the
// profile; global rows are not the profile's. Keeping the row lets
// MarkProfileStale mark it and lets readers compute its cold-start level. A
// missing row is created only with create, which a refresh passes only for a
// profile its user store still lists, so the row a profile deletion purged
// does not come back. updatedAt is as for UpsertTasteProfile.
func (r *Repo) ClearTasteProfile(ctx context.Context, userID int, profileID string, signalCounts map[string]int, maxContentRating string, updatedAt time.Time, create bool) error {
	countsJSON, err := json.Marshal(signalCounts)
	if err != nil {
		return fmt.Errorf("marshaling signal counts: %w", err)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx to clear taste profile: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockTasteClusters(ctx, tx, userID, profileID); err != nil {
		return err
	}
	query := clearTasteVectorQuery
	if create {
		query = createClearedTasteProfileQuery
	}
	if _, err := tx.Exec(ctx, query, userID, profileID, countsJSON, maxContentRating, updatedAt); err != nil {
		return fmt.Errorf("clear taste vector for user %d profile %s: %w", userID, profileID, err)
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM user_taste_clusters WHERE user_id = $1 AND profile_id = $2`,
		userID, profileID); err != nil {
		return fmt.Errorf("delete taste clusters for user %d profile %s: %w", userID, profileID, err)
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM recommendation_cache WHERE user_id = $1 AND profile_id = $2`,
		userID, profileID); err != nil {
		return fmt.Errorf("delete cached rows for user %d profile %s: %w", userID, profileID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit cleared taste profile for user %d profile %s: %w", userID, profileID, err)
	}
	return nil
}

// TasteProfileMeta holds the non-vector metadata for a taste profile.
type TasteProfileMeta struct {
	SignalCounts     map[string]int
	MaxContentRating string
	UpdatedAt        string
}

// GetTasteProfileMeta retrieves the signal_counts and updated_at for a user's
// taste profile. Returns nil, nil when no profile exists.
func (r *Repo) GetTasteProfileMeta(ctx context.Context, userID int, profileID string) (*TasteProfileMeta, error) {
	var countsJSON []byte
	var updatedAt time.Time
	var maxContentRating string
	err := r.pool.QueryRow(ctx,
		`SELECT signal_counts, COALESCE(max_content_rating, ''), updated_at FROM user_taste_profiles WHERE user_id = $1 AND profile_id = $2`,
		userID, profileID,
	).Scan(&countsJSON, &maxContentRating, &updatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get taste profile meta for user %d profile %s: %w", userID, profileID, err)
	}

	var counts map[string]int
	if err := json.Unmarshal(countsJSON, &counts); err != nil {
		return nil, fmt.Errorf("unmarshal signal_counts: %w", err)
	}
	return &TasteProfileMeta{
		SignalCounts:     counts,
		MaxContentRating: maxContentRating,
		UpdatedAt:        updatedAt.Format(time.RFC3339),
	}, nil
}

// GetTasteProfile retrieves the embedding for a user's taste profile.
// Returns nil, nil when no profile exists or the profile has no taste vector
// (see ClearTasteProfile).
func (r *Repo) GetTasteProfile(ctx context.Context, userID int, profileID string) ([]float32, error) {
	var v pgvector.HalfVector
	err := r.pool.QueryRow(ctx,
		`SELECT embedding::halfvec FROM user_taste_profiles WHERE user_id = $1 AND profile_id = $2 AND embedding IS NOT NULL`,
		userID, profileID,
	).Scan(&v)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get taste profile for user %d profile %s: %w", userID, profileID, err)
	}
	return v.Slice(), nil
}

// FindSimilarUsers returns users with taste profiles similar to the given user's
// profile. maxContentRating is the ceiling the peers are matched under (see
// peerCeiling): with one, only peers whose stored max_content_rating, the
// highest rating among the titles they took to, is empty or within it are
// returned; with none, any peer is.
func (r *Repo) FindSimilarUsers(ctx context.Context, userID int, profileID string, maxContentRating string, limit int) ([]UserSimilarity, error) {
	embedding, err := r.GetTasteProfile(ctx, userID, profileID)
	if err != nil {
		return nil, fmt.Errorf("getting taste profile for similarity search: %w", err)
	}
	if embedding == nil {
		return nil, nil
	}

	allowedPeerRatings := compatiblePeerContentRatings(maxContentRating)
	var users []UserSimilarity
	err = r.withHNSWCandidateScan(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT p.user_id,
			       p.profile_id,
			       1 - (p.embedding::halfvec(3072) <=> $1::halfvec(3072)) AS score
			FROM   user_taste_profiles p
			WHERE  p.user_id     != $2
			  AND  p.embedding IS NOT NULL
			  AND  ($3 OR COALESCE(p.max_content_rating, '') = '' OR p.max_content_rating = ANY($4::text[]))
			ORDER  BY p.embedding::halfvec(3072) <=> $1::halfvec(3072)
			LIMIT  $5
		`, pgvector.NewHalfVector(embedding), userID, maxContentRating == "", allowedPeerRatings, limit)
		if err != nil {
			return err
		}
		defer rows.Close()

		users = make([]UserSimilarity, 0, limit)
		for rows.Next() {
			var u UserSimilarity
			if err := rows.Scan(&u.UserID, &u.ProfileID, &u.Score); err != nil {
				return fmt.Errorf("scanning similar user: %w", err)
			}
			users = append(users, u)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterating similar users: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("find similar users: %w", err)
	}
	return users, nil
}

// compatiblePeerContentRatings lists the ceilings a peer profile may carry and
// still be a safe taste neighbor. It compares ceiling strings to ceiling
// strings — user_taste_profiles.max_content_rating, not an item's rating — so
// no stored age applies; see access.CompatibleCeilings.
func compatiblePeerContentRatings(maxContentRating string) []string {
	allowed := access.CompatibleCeilings(maxContentRating)
	if len(allowed) == 0 {
		return []string{}
	}
	sort.Strings(allowed)
	return allowed
}

// Global cache rows are owned by no account and are stored with user_id NULL so
// the users(id) foreign key does not reject them (see migration
// 20260922130000_recommendation_cache_global_ownership). GlobalCacheUserID (0)
// is the API-level sentinel; NULLIF maps it to NULL at the row, and the identity
// index is NULLS NOT DISTINCT so a NULL-owned row still collides on upsert.
const upsertRecommendationCacheQuery = `
		INSERT INTO recommendation_cache
			(user_id, profile_id, rec_type, source_item_id, items, expires_at, created_at)
		VALUES (NULLIF($1, 0), $2, $3, $4, $5, $6::timestamptz, NOW())
		ON CONFLICT (user_id, profile_id, rec_type, source_item_id) DO UPDATE
			SET items      = EXCLUDED.items,
			    expires_at = EXCLUDED.expires_at,
			    created_at = NOW()
`

const getRecommendationCacheQuery = `
		SELECT items
		FROM   recommendation_cache
		WHERE  profile_id     = $1
		  AND  rec_type       = $2
		  AND  source_item_id = $3
		  AND  expires_at     > NOW()
		  AND  `

// listRecommendationCacheQuery is getRecommendationCacheQuery for several rec
// types at once.
const listRecommendationCacheQuery = `
		SELECT rec_type, items
		FROM   recommendation_cache
		WHERE  profile_id     = $1
		  AND  rec_type       = ANY($2)
		  AND  source_item_id = ''
		  AND  expires_at     > NOW()
		  AND  `

// recommendationCacheLookup builds the read for one cache row. Global rows are
// matched with user_id IS NULL and account rows with user_id = $4; both keep
// the identity index usable, which IS NOT DISTINCT FROM would not.
func recommendationCacheLookup(userID int, profileID, recType, sourceItemID string) (string, []any) {
	if userID == GlobalCacheUserID {
		return getRecommendationCacheQuery + "user_id IS NULL", []any{profileID, recType, sourceItemID}
	}
	return getRecommendationCacheQuery + "user_id = $4", []any{profileID, recType, sourceItemID, userID}
}

// UpsertRecommendationCache stores or refreshes a precomputed recommendation
// list for a user, or a global list when userID is GlobalCacheUserID.
func (r *Repo) UpsertRecommendationCache(ctx context.Context, userID int, profileID, recType, sourceItemID string, items []ScoredItem, expiresAt string) error {
	itemsJSON, err := json.Marshal(items)
	if err != nil {
		return fmt.Errorf("marshaling cached items: %w", err)
	}

	_, err = r.pool.Exec(ctx, upsertRecommendationCacheQuery, userID, profileID, recType, sourceItemID, itemsJSON, expiresAt)
	if err != nil {
		return fmt.Errorf("upsert recommendation cache: %w", err)
	}
	return nil
}

// extendGlobalRecommendationCacheQuery addresses global rows the way
// UpsertRecommendationCache writes them: user_id NULL, the global profile ID,
// and no source item.
const extendGlobalRecommendationCacheQuery = `
		UPDATE recommendation_cache
		SET    expires_at = GREATEST(expires_at, $4::timestamptz)
		WHERE  user_id IS NULL
		  AND  profile_id     = $1
		  AND  source_item_id = ''
		  AND  (rec_type = $2 OR ($3 AND starts_with(rec_type, $2)))
		  AND  expires_at     > NOW()`

// ExtendGlobalRecommendationCache keeps the unexpired global row recType, or
// every global row whose type starts with recType when prefix is set, until at
// least expiresAt. It returns the number of rows it extended.
func (r *Repo) ExtendGlobalRecommendationCache(ctx context.Context, recType string, prefix bool, expiresAt string) (int64, error) {
	tag, err := r.pool.Exec(ctx, extendGlobalRecommendationCacheQuery, GlobalCacheProfileID, recType, prefix, expiresAt)
	if err != nil {
		return 0, fmt.Errorf("extend global recommendation cache %s: %w", recType, err)
	}
	return tag.RowsAffected(), nil
}

const deleteGlobalRecommendationCacheQuery = `
		DELETE FROM recommendation_cache
		WHERE  user_id IS NULL
		  AND  profile_id     = $1
		  AND  source_item_id = ''
		  AND  (rec_type = $2 OR ($3 AND starts_with(rec_type, $2)))
		  AND  rec_type <> ALL($4::text[])`

// DeleteGlobalRecommendationCache deletes the global row recType, or every
// global row whose type starts with recType when prefix is set, except the
// types in keep. It returns the number of rows it deleted.
func (r *Repo) DeleteGlobalRecommendationCache(ctx context.Context, recType string, prefix bool, keep []string) (int64, error) {
	if keep == nil {
		// A NULL array would make the ALL comparison NULL and delete nothing.
		keep = []string{}
	}
	tag, err := r.pool.Exec(ctx, deleteGlobalRecommendationCacheQuery, GlobalCacheProfileID, recType, prefix, keep)
	if err != nil {
		return 0, fmt.Errorf("delete global recommendation cache %s: %w", recType, err)
	}
	return tag.RowsAffected(), nil
}

// DeleteProfileRecommendationCache deletes a profile's cached row recType for
// sourceItemID, which is empty for rows without a source item. Global rows are
// not a profile's; see DeleteGlobalRecommendationCache.
func (r *Repo) DeleteProfileRecommendationCache(ctx context.Context, userID int, profileID, recType, sourceItemID string) error {
	if _, err := r.pool.Exec(ctx, `
		DELETE FROM recommendation_cache
		WHERE  user_id = $1 AND profile_id = $2 AND rec_type = $3 AND source_item_id = $4`,
		userID, profileID, recType, sourceItemID); err != nil {
		return fmt.Errorf("delete recommendation cache %s for user %d profile %s: %w", recType, userID, profileID, err)
	}
	return nil
}

// GetRecommendationCache retrieves cached recommendation results that have not
// yet expired. Returns nil, nil on cache miss or expiry.
func (r *Repo) GetRecommendationCache(ctx context.Context, userID int, profileID, recType, sourceItemID string) ([]ScoredItem, error) {
	var itemsJSON []byte
	query, args := recommendationCacheLookup(userID, profileID, recType, sourceItemID)
	err := r.pool.QueryRow(ctx, query, args...).Scan(&itemsJSON)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get recommendation cache: %w", err)
	}

	var items []ScoredItem
	if err := json.Unmarshal(itemsJSON, &items); err != nil {
		return nil, fmt.Errorf("unmarshaling cached items: %w", err)
	}
	return items, nil
}

// ListRecommendationCache retrieves a profile's cached rows of recTypes that
// have no source item, or the global ones when userID is GlobalCacheUserID,
// keyed by rec type. A row that was never cached, or has expired, is missing
// from the map; one cached empty holds an empty list.
func (r *Repo) ListRecommendationCache(ctx context.Context, userID int, profileID string, recTypes []string) (map[string][]ScoredItem, error) {
	query, args := listRecommendationCacheQuery, []any{profileID, recTypes}
	if userID == GlobalCacheUserID {
		query += "user_id IS NULL"
	} else {
		query += "user_id = $3"
		args = append(args, userID)
	}
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list recommendation cache: %w", err)
	}
	defer rows.Close()

	cached := make(map[string][]ScoredItem, len(recTypes))
	for rows.Next() {
		var recType string
		var itemsJSON []byte
		if err := rows.Scan(&recType, &itemsJSON); err != nil {
			return nil, fmt.Errorf("scan recommendation cache: %w", err)
		}
		var items []ScoredItem
		if err := json.Unmarshal(itemsJSON, &items); err != nil {
			return nil, fmt.Errorf("unmarshaling cached items: %w", err)
		}
		cached[recType] = items
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate recommendation cache: %w", err)
	}
	return cached, nil
}

// listCachedGenreSamplersQuery reads the global (user_id NULL) genre samplers.
const listCachedGenreSamplersQuery = `
		SELECT rec_type, items
		FROM   recommendation_cache
		WHERE  user_id IS NULL
		  AND  profile_id = $1
		  AND  rec_type LIKE $2
		  AND  expires_at > NOW()`

// ListCachedGenreSamplers returns all non-expired global genre sampler cache entries
// as a map of genre name → scored items.
func (r *Repo) ListCachedGenreSamplers(ctx context.Context) (map[string][]ScoredItem, error) {
	rows, err := r.pool.Query(ctx, listCachedGenreSamplersQuery,
		GlobalCacheProfileID, RecTypeGenreSamplerPrefix+"%")
	if err != nil {
		return nil, fmt.Errorf("list cached genre samplers: %w", err)
	}
	defer rows.Close()

	result := make(map[string][]ScoredItem)
	for rows.Next() {
		var recType string
		var itemsJSON []byte
		if err := rows.Scan(&recType, &itemsJSON); err != nil {
			return nil, fmt.Errorf("scan genre sampler cache: %w", err)
		}
		genre := strings.TrimPrefix(recType, RecTypeGenreSamplerPrefix)
		var items []ScoredItem
		if err := json.Unmarshal(itemsJSON, &items); err != nil {
			continue
		}
		result[genre] = items
	}
	return result, rows.Err()
}

// CleanExpiredCache removes all expired recommendation cache entries and
// returns the number of rows deleted.
func (r *Repo) CleanExpiredCache(ctx context.Context) (int64, error) {
	tag, err := r.pool.Exec(ctx, `DELETE FROM recommendation_cache WHERE expires_at < NOW()`)
	if err != nil {
		return 0, fmt.Errorf("clean expired cache: %w", err)
	}
	return tag.RowsAffected(), nil
}

// --- Taste Cluster Operations ---

// UpsertTasteClusters replaces all clusters for a user/profile.
func (r *Repo) UpsertTasteClusters(ctx context.Context, userID int, profileID string, clusters []TasteCluster) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx for taste clusters: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := lockTasteClusters(ctx, tx, userID, profileID); err != nil {
		return err
	}

	_, err = tx.Exec(ctx,
		`DELETE FROM user_taste_clusters WHERE user_id = $1 AND profile_id = $2`,
		userID, profileID)
	if err != nil {
		return fmt.Errorf("delete old clusters: %w", err)
	}

	for _, c := range clusters {
		genresJSON, err := json.Marshal(c.DominantGenres)
		if err != nil {
			return fmt.Errorf("marshal genres: %w", err)
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO user_taste_clusters
				(user_id, profile_id, cluster_idx, embedding, dominant_genres, label, member_count, total_weight, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW())`,
			userID, profileID, c.ClusterIdx,
			pgvector.NewVector(c.Embedding), genresJSON, c.Label,
			c.MemberCount, c.TotalWeight)
		if err != nil {
			return fmt.Errorf("insert cluster %d: %w", c.ClusterIdx, err)
		}
	}

	return tx.Commit(ctx)
}

// lockTasteClusters locks a profile's cluster replacement, including an empty
// cluster set, across server processes until tx ends. DELETE alone cannot
// protect rows another refresh has not yet committed, so concurrent
// replacements can otherwise collide on INSERT.
func lockTasteClusters(ctx context.Context, tx pgx.Tx, userID int, profileID string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(
		'recommendations:taste-clusters:' || $1::bigint::text || ':' || $2::text, 0))`,
		userID, profileID); err != nil {
		return fmt.Errorf("lock taste clusters: %w", err)
	}
	return nil
}

// GetTasteClusters retrieves all clusters for a user/profile.
func (r *Repo) GetTasteClusters(ctx context.Context, userID int, profileID string) ([]TasteCluster, error) {
	return r.queryTasteClusters(ctx, userID, profileID, true)
}

// GetTasteClusterMeta returns the profile's taste clusters without their
// embeddings, for reads that only label, match and order cluster rows.
func (r *Repo) GetTasteClusterMeta(ctx context.Context, userID int, profileID string) ([]TasteCluster, error) {
	return r.queryTasteClusters(ctx, userID, profileID, false)
}

func (r *Repo) queryTasteClusters(ctx context.Context, userID int, profileID string, withEmbedding bool) ([]TasteCluster, error) {
	columns := "cluster_idx, dominant_genres, label, member_count, total_weight, updated_at"
	if withEmbedding {
		columns += ", embedding::halfvec"
	}
	rows, err := r.pool.Query(ctx, `
		SELECT `+columns+`
		FROM   user_taste_clusters
		WHERE  user_id = $1 AND profile_id = $2
		ORDER  BY cluster_idx`,
		userID, profileID)
	if err != nil {
		return nil, fmt.Errorf("get taste clusters: %w", err)
	}
	defer rows.Close()

	var clusters []TasteCluster
	for rows.Next() {
		var c TasteCluster
		var v pgvector.HalfVector
		var genresJSON []byte
		dest := []any{&c.ClusterIdx, &genresJSON, &c.Label, &c.MemberCount, &c.TotalWeight, &c.UpdatedAt}
		if withEmbedding {
			dest = append(dest, &v)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scan cluster: %w", err)
		}
		c.UserID = userID
		c.ProfileID = profileID
		if withEmbedding {
			c.Embedding = v.Slice()
		}
		if err := json.Unmarshal(genresJSON, &c.DominantGenres); err != nil {
			return nil, fmt.Errorf("unmarshal cluster genres: %w", err)
		}
		clusters = append(clusters, c)
	}
	return clusters, rows.Err()
}

// --- Co-Watch Operations ---

// UpsertCowatchPairs bulk-upserts co-watch pairs in one statement, stamping
// each with the transaction time. A batch must not repeat an (item, similar
// item) pair.
func (r *Repo) UpsertCowatchPairs(ctx context.Context, pairs []CowatchPair) error {
	if len(pairs) == 0 {
		return nil
	}
	itemIDs := make([]string, len(pairs))
	similarIDs := make([]string, len(pairs))
	scores := make([]float64, len(pairs))
	counts := make([]int32, len(pairs))
	for i, p := range pairs {
		itemIDs[i] = p.ItemID
		similarIDs[i] = p.SimilarItemID
		scores[i] = p.JaccardScore
		counts[i] = int32(p.CowatchCount)
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO item_cowatch (item_id, similar_item_id, jaccard_score, cowatch_count, updated_at)
		SELECT item_id, similar_item_id, jaccard_score, cowatch_count, NOW()
		FROM   unnest($1::text[], $2::text[], $3::float8[], $4::int4[])
		       AS p(item_id, similar_item_id, jaccard_score, cowatch_count)
		ON CONFLICT (item_id, similar_item_id) DO UPDATE
			SET jaccard_score = EXCLUDED.jaccard_score,
			    cowatch_count = EXCLUDED.cowatch_count,
			    updated_at    = EXCLUDED.updated_at`,
		itemIDs, similarIDs, scores, counts)
	if err != nil {
		return fmt.Errorf("upsert cowatch pairs: %w", err)
	}
	return nil
}

// DeleteCowatchPairsBefore deletes the co-watch pairs last written before
// cutoff and returns how many it deleted.
func (r *Repo) DeleteCowatchPairsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := r.pool.Exec(ctx,
		`DELETE FROM item_cowatch WHERE updated_at IS NULL OR updated_at < $1`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("delete stale cowatch pairs: %w", err)
	}
	return tag.RowsAffected(), nil
}

// GetCowatchNeighbors returns the top co-watch neighbors for an item.
func (r *Repo) GetCowatchNeighbors(ctx context.Context, itemID string, limit int) ([]CowatchPair, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT item_id, similar_item_id, jaccard_score, cowatch_count
		FROM   item_cowatch
		WHERE  item_id = $1
		ORDER  BY jaccard_score DESC
		LIMIT  $2`,
		itemID, limit)
	if err != nil {
		return nil, fmt.Errorf("get cowatch neighbors: %w", err)
	}
	defer rows.Close()

	var pairs []CowatchPair
	for rows.Next() {
		var p CowatchPair
		if err := rows.Scan(&p.ItemID, &p.SimilarItemID, &p.JaccardScore, &p.CowatchCount); err != nil {
			return nil, fmt.Errorf("scan cowatch pair: %w", err)
		}
		pairs = append(pairs, p)
	}
	return pairs, rows.Err()
}

// CowatchPairCount returns the total number of co-watch pairs stored.
func (r *Repo) CowatchPairCount(ctx context.Context) (int, error) {
	var count int
	err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM item_cowatch`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("cowatch pair count: %w", err)
	}
	return count, nil
}

// purgeProfileStatements delete a profile's ratings and recommendation state.
// None of these tables has a foreign key to the profile, which may live
// outside Postgres.
var purgeProfileStatements = []string{
	`DELETE FROM user_ratings WHERE user_id = $1 AND profile_id = $2`,
	`DELETE FROM user_taste_profiles WHERE user_id = $1 AND profile_id = $2`,
	`DELETE FROM user_taste_clusters WHERE user_id = $1 AND profile_id = $2`,
	`DELETE FROM recommendation_cache WHERE user_id = $1 AND profile_id = $2`,
}

// PurgeProfile deletes a deleted profile's ratings, taste profile, taste
// clusters and cached rows in one transaction. The Postgres user store does
// this as it deletes the profile; with a user store outside Postgres the
// profile handler calls this after the delete.
func (r *Repo) PurgeProfile(ctx context.Context, userID int, profileID string) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin recommendation purge: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, stmt := range purgeProfileStatements {
		if _, err := tx.Exec(ctx, stmt, userID, profileID); err != nil {
			return fmt.Errorf("purge recommendation data for user %d profile %s: %w", userID, profileID, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit recommendation purge: %w", err)
	}
	return nil
}

// --- Staleness Operations ---

// MarkProfileStale sets stale_at = NOW() on a user's taste profile. It always
// advances the mark, even over a pending one: a refresh that started reading
// before this change must not clear it (see ClearStaleAt). A profile with no
// taste row yet gets one with no vector, updated at the epoch, so the mark
// survives a first build that read the signals before this change; readers
// treat the row as no taste profile until a refresh stores one.
func (r *Repo) MarkProfileStale(ctx context.Context, userID int, profileID string) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO user_taste_profiles (user_id, profile_id, embedding, updated_at, stale_at)
		VALUES ($1, $2, NULL, to_timestamp(0), NOW())
		ON CONFLICT (user_id, profile_id) DO UPDATE SET stale_at = NOW()`,
		userID, profileID)
	if err != nil {
		return fmt.Errorf("mark profile stale: %w", err)
	}
	return nil
}

// MarkAccountsStale marks stale the taste profile of every profile on the
// accounts, in one statement, and returns how many it marked. Access changes
// that reach whole accounts call it.
func (r *Repo) MarkAccountsStale(ctx context.Context, userIDs []int) (int64, error) {
	if len(userIDs) == 0 {
		return 0, nil
	}
	tag, err := r.pool.Exec(ctx, `UPDATE user_taste_profiles SET stale_at = NOW() WHERE user_id = ANY($1)`, userIDs)
	if err != nil {
		return 0, fmt.Errorf("mark accounts stale: %w", err)
	}
	return tag.RowsAffected(), nil
}

// MarkAllProfilesStale marks every taste profile stale and returns how many
// it marked.
func (r *Repo) MarkAllProfilesStale(ctx context.Context) (int64, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE user_taste_profiles SET stale_at = NOW()`)
	if err != nil {
		return 0, fmt.Errorf("mark all profiles stale: %w", err)
	}
	return tag.RowsAffected(), nil
}

// policyMarkedGenerationKey is the server setting holding the newest policy
// generation whose change has marked every taste profile stale.
const policyMarkedGenerationKey = "recommendations.policy_marked_generation"

// MarkAllProfilesStaleForPolicy marks every taste profile stale for a policy
// change that can reach every account's scope, once per generation across
// the cluster: every node calls it after loading the generation, and only
// the first call for a generation newer than the last one marked marks
// anything. It returns how many profiles it marked. One mark is enough
// because a refresh, the only thing that clears marks, does not run on a node
// that has not loaded the stored generation (see Worker.WithPolicyCheck).
func (r *Repo) MarkAllProfilesStaleForPolicy(ctx context.Context, generation int64) (int64, error) {
	tag, err := r.pool.Exec(ctx, `
		WITH claim AS (
			INSERT INTO server_settings (key, value) VALUES ($1, $2::bigint::text)
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value
			WHERE server_settings.value::bigint < EXCLUDED.value::bigint
			RETURNING 1
		)
		UPDATE user_taste_profiles SET stale_at = NOW()
		WHERE  EXISTS (SELECT 1 FROM claim)`,
		policyMarkedGenerationKey, generation)
	if err != nil {
		return 0, fmt.Errorf("mark all profiles stale for policy generation %d: %w", generation, err)
	}
	return tag.RowsAffected(), nil
}

// MarkProfilesStaleForItems marks stale every taste profile whose progress,
// history, ebook reading progress, rating, favorite or watchlist entry points
// at one of itemIDs or at an episode of a series among them. Catalog merges
// and splits call it after they move user state onto itemIDs, and the
// embedding backfill after it stores their vectors. A live Postgres profile
// with no taste row yet gets a vectorless one, as MarkProfileStale gives it,
// so a first build that read the items before this mark does not consume it.
// It returns how many profiles it marked.
func (r *Repo) MarkProfilesStaleForItems(ctx context.Context, itemIDs []string) (int64, error) {
	if len(itemIDs) == 0 {
		return 0, nil
	}
	tag, err := r.pool.Exec(ctx, `
		WITH ids AS (
			SELECT unnest($1::text[]) AS id
			UNION
			SELECT content_id FROM episodes WHERE series_id = ANY($1::text[])
		), profiles AS (
			SELECT user_id, profile_id FROM user_taste_profiles
			UNION
			SELECT user_id, id FROM user_profiles
		)
		INSERT INTO user_taste_profiles (user_id, profile_id, embedding, updated_at, stale_at)
		SELECT tp.user_id, tp.profile_id, NULL, to_timestamp(0), NOW()
		FROM   profiles tp
		WHERE EXISTS (SELECT 1 FROM user_watch_progress s JOIN ids ON ids.id = s.media_item_id
		              WHERE s.user_id = tp.user_id AND s.profile_id = tp.profile_id)
		   OR EXISTS (SELECT 1 FROM user_watch_history s JOIN ids ON ids.id = s.media_item_id
		              WHERE s.user_id = tp.user_id AND s.profile_id = tp.profile_id)
		   OR EXISTS (SELECT 1 FROM ebook_reader_progress s JOIN ids ON ids.id = s.content_id
		              WHERE s.user_id = tp.user_id AND s.profile_id = tp.profile_id)
		   OR EXISTS (SELECT 1 FROM user_ratings s JOIN ids ON ids.id = s.media_item_id
		              WHERE s.user_id = tp.user_id AND s.profile_id = tp.profile_id)
		   OR EXISTS (SELECT 1 FROM user_favorites s JOIN ids ON ids.id = s.media_item_id
		              WHERE s.user_id = tp.user_id AND s.profile_id = tp.profile_id)
		   OR EXISTS (SELECT 1 FROM user_watchlist s JOIN ids ON ids.id = s.media_item_id
		              WHERE s.user_id = tp.user_id AND s.profile_id = tp.profile_id)
		   OR EXISTS (SELECT 1 FROM user_not_interested s JOIN ids ON ids.id = s.media_item_id
		              WHERE s.user_id = tp.user_id AND s.profile_id = tp.profile_id)
		ON CONFLICT (user_id, profile_id) DO UPDATE SET stale_at = NOW()`,
		itemIDs)
	if err != nil {
		return 0, fmt.Errorf("mark profiles stale for items: %w", err)
	}
	return tag.RowsAffected(), nil
}

// StaleProfile represents a taste profile that needs refreshing.
type StaleProfile struct {
	UserID    int
	ProfileID string
	// StaleAt is the profile's stale mark.
	StaleAt time.Time
}

// StaleProfilesPage selects one page of GetStaleProfiles.
type StaleProfilesPage struct {
	// After, when set, starts the page after this profile in mark order, so
	// a caller can step past profiles it left marked.
	After *StaleProfile
	// MarkedBy, when set, leaves out marks newer than it.
	MarkedBy time.Time
	Limit    int
}

// GetStaleProfiles returns profiles with a stale mark, oldest mark first. A
// refresh that fails marks its profile again, so a profile that keeps failing
// moves behind the others instead of taking the whole batch. Only a full
// refresh clears a mark (ClearStaleAt): the nightly taste job stores the
// taste vector as of its start but does not rebuild cached rows, so a mark it
// passed over stays pending although it is older than updated_at.
func (r *Repo) GetStaleProfiles(ctx context.Context, page StaleProfilesPage) ([]StaleProfile, error) {
	var markedBy, afterAt *time.Time
	var afterUser int
	var afterProfile string
	if !page.MarkedBy.IsZero() {
		markedBy = &page.MarkedBy
	}
	if page.After != nil {
		afterAt, afterUser, afterProfile = &page.After.StaleAt, page.After.UserID, page.After.ProfileID
	}
	rows, err := r.pool.Query(ctx, `
		SELECT user_id, profile_id, stale_at
		FROM   user_taste_profiles
		WHERE  stale_at IS NOT NULL
		  AND  ($1::timestamptz IS NULL OR stale_at <= $1)
		  AND  ($2::timestamptz IS NULL OR (stale_at, user_id, profile_id) > ($2, $3, $4))
		ORDER  BY stale_at, user_id, profile_id
		LIMIT  $5`, markedBy, afterAt, afterUser, afterProfile, page.Limit)
	if err != nil {
		return nil, fmt.Errorf("get stale profiles: %w", err)
	}
	defer rows.Close()

	var profiles []StaleProfile
	for rows.Next() {
		var p StaleProfile
		if err := rows.Scan(&p.UserID, &p.ProfileID, &p.StaleAt); err != nil {
			return nil, fmt.Errorf("scan stale profile: %w", err)
		}
		profiles = append(profiles, p)
	}
	return profiles, rows.Err()
}

// StaleProfileCount counts the profiles waiting for the stale sweep.
func (r *Repo) StaleProfileCount(ctx context.Context) (int, error) {
	var n int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM user_taste_profiles WHERE stale_at IS NOT NULL`).Scan(&n); err != nil {
		return 0, fmt.Errorf("count stale profiles: %w", err)
	}
	return n, nil
}

// ClearStaleAt resets stale_at to NULL after a refresh that started reading
// signals at started. A mark newer than that records a change the refresh may
// have missed, so it stays for the stale sweep.
func (r *Repo) ClearStaleAt(ctx context.Context, userID int, profileID string, started time.Time) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE user_taste_profiles SET stale_at = NULL
		WHERE  user_id = $1 AND profile_id = $2 AND stale_at <= $3`,
		userID, profileID, started)
	if err != nil {
		return fmt.Errorf("clear stale_at: %w", err)
	}
	return nil
}

// --- Watch Signal Queries (cross-user aggregation) ---

// WatchProgressRow holds raw watch progress data for signal computation.
type WatchProgressRow struct {
	MediaItemID     string
	PositionSeconds float64
	DurationSeconds float64
	Completed       bool
	UpdatedAt       time.Time
}

// ResolveCanonicalContentRefs maps mixed movie/series/season/episode IDs to
// the canonical movie/series entity used for taste-profile learning.
func (r *Repo) ResolveCanonicalContentRefs(ctx context.Context, contentIDs []string) (map[string]canonicalContentRef, error) {
	result := make(map[string]canonicalContentRef, len(contentIDs))
	if len(contentIDs) == 0 {
		return result, nil
	}

	rows, err := r.pool.Query(ctx, `
		SELECT content_id, kind, canonical_id, series_id, season_number
		FROM (
			SELECT mi.content_id,
			       mi.type AS kind,
			       mi.content_id AS canonical_id,
			       NULL::text AS series_id,
			       NULL::int AS season_number
			FROM   media_items mi
			WHERE  mi.content_id = ANY($1)

			UNION ALL

			SELECT s.content_id,
			       'season' AS kind,
			       s.series_id AS canonical_id,
			       s.series_id AS series_id,
			       s.season_number
			FROM   seasons s
			WHERE  s.content_id = ANY($1)

			UNION ALL

			SELECT e.content_id,
			       'episode' AS kind,
			       e.series_id AS canonical_id,
			       e.series_id AS series_id,
			       e.season_number
			FROM   episodes e
			WHERE  e.content_id = ANY($1)
		) refs
	`, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("resolve canonical content refs: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			contentID    string
			kind         string
			canonicalID  string
			seriesID     *string
			seasonNumber *int
		)
		if err := rows.Scan(&contentID, &kind, &canonicalID, &seriesID, &seasonNumber); err != nil {
			return nil, fmt.Errorf("scan canonical content ref: %w", err)
		}

		ref := canonicalContentRef{
			Kind:        canonicalContentKind(kind),
			CanonicalID: canonicalID,
		}
		if seriesID != nil {
			ref.SeriesID = *seriesID
		}
		if seasonNumber != nil {
			ref.SeasonNumber = *seasonNumber
			ref.HasSeason = true
		}
		result[contentID] = ref
	}

	return result, rows.Err()
}

// EachWatchProgressPage calls page with every watch progress entry of a
// user/profile, in media item ID order, up to watchProgressPageSize at a time:
// an imported history can hold hundreds of thousands. page must not keep the
// slice, which the next page reuses.
func (r *Repo) EachWatchProgressPage(ctx context.Context, userID int, profileID string, page func([]WatchProgressRow) error) error {
	var buf []WatchProgressRow
	after := ""
	for {
		rows, err := r.pool.Query(ctx, `
			SELECT media_item_id, position_seconds, duration_seconds, completed, updated_at
			FROM   user_watch_progress
			WHERE  user_id = $1 AND profile_id = $2 AND media_item_id > $3
			  AND  NOT EXISTS (
				SELECT 1
				FROM   user_history_hidden_items hhi
				WHERE  hhi.user_id = user_watch_progress.user_id
				  AND  hhi.profile_id = user_watch_progress.profile_id
				  AND  hhi.media_item_id = user_watch_progress.media_item_id
				  AND  user_watch_progress.updated_at <= hhi.hidden_before
			  )
			ORDER  BY media_item_id
			LIMIT  $4`,
			userID, profileID, after, watchProgressPageSize)
		if err != nil {
			return fmt.Errorf("get watch progress: %w", err)
		}
		buf = buf[:0]
		for rows.Next() {
			var wp WatchProgressRow
			if err := rows.Scan(&wp.MediaItemID, &wp.PositionSeconds, &wp.DurationSeconds, &wp.Completed, &wp.UpdatedAt); err != nil {
				rows.Close()
				return fmt.Errorf("scan watch progress: %w", err)
			}
			buf = append(buf, wp)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("get watch progress: %w", err)
		}
		if len(buf) > 0 {
			if err := page(buf); err != nil {
				return err
			}
			after = buf[len(buf)-1].MediaItemID
		}
		if len(buf) < watchProgressPageSize {
			return nil
		}
	}
}

// watchProgressPageSize is the most progress rows EachWatchProgressPage reads
// at once. A variable so a test can lower it.
var watchProgressPageSize = 5000

// ebookReaderProgressForUserQuery maps ebook reader progress onto the
// WatchProgressRow shape (progress as position with duration 1). Rows hidden
// via user_history_hidden_items are excluded with the same semantics as
// EachWatchProgressPage: hidden when updated_at <= hidden_before, visible
// again once new reading activity lands after hidden_before.
var ebookReaderProgressForUserQuery = fmt.Sprintf(`
	SELECT content_id,
	       progress::double precision AS position_seconds,
	       1::double precision AS duration_seconds,
	       progress >= %s AS completed,
	       updated_at
	FROM   ebook_reader_progress
	WHERE  user_id = $1 AND profile_id = $2
	  AND  NOT EXISTS (
		SELECT 1
		FROM   user_history_hidden_items hhi
		WHERE  hhi.user_id = ebook_reader_progress.user_id
		  AND  hhi.profile_id = ebook_reader_progress.profile_id
		  AND  hhi.media_item_id = ebook_reader_progress.content_id
		  AND  ebook_reader_progress.updated_at <= hhi.hidden_before
	  )`, catalog.EbookFinishedProgressThresholdSQL)

func (r *Repo) GetEbookReaderProgressForUser(ctx context.Context, userID int, profileID string) ([]WatchProgressRow, error) {
	rows, err := r.pool.Query(ctx, ebookReaderProgressForUserQuery, userID, profileID)
	if err != nil {
		return nil, fmt.Errorf("get ebook reader progress: %w", err)
	}
	defer rows.Close()

	var result []WatchProgressRow
	for rows.Next() {
		var wp WatchProgressRow
		if err := rows.Scan(&wp.MediaItemID, &wp.PositionSeconds, &wp.DurationSeconds, &wp.Completed, &wp.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan ebook reader progress: %w", err)
		}
		result = append(result, wp)
	}
	return result, rows.Err()
}

// RewatchCount holds the number of completed watches for an item.
type RewatchCount struct {
	MediaItemID   string
	Count         int
	LastWatchedAt time.Time
}

// GetRewatchCounts returns items watched to completion 2+ times by a
// user/profile, in media item ID order.
func (r *Repo) GetRewatchCounts(ctx context.Context, userID int, profileID string) ([]RewatchCount, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT media_item_id, COUNT(*) AS cnt, MAX(watched_at) AS last_watched_at
		FROM   user_watch_history
		WHERE  user_id = $1 AND profile_id = $2 AND completed = true
		  AND  NOT EXISTS (
			SELECT 1
			FROM   user_history_hidden_items hhi
			WHERE  hhi.user_id = user_watch_history.user_id
			  AND  hhi.profile_id = user_watch_history.profile_id
			  AND  hhi.media_item_id = user_watch_history.media_item_id
			  AND  user_watch_history.watched_at <= hhi.hidden_before
		  )
		GROUP  BY media_item_id
		HAVING COUNT(*) >= 2
		ORDER  BY media_item_id`,
		userID, profileID)
	if err != nil {
		return nil, fmt.Errorf("get rewatch counts: %w", err)
	}
	defer rows.Close()

	var result []RewatchCount
	for rows.Next() {
		var rc RewatchCount
		if err := rows.Scan(&rc.MediaItemID, &rc.Count, &rc.LastWatchedAt); err != nil {
			return nil, fmt.Errorf("scan rewatch count: %w", err)
		}
		result = append(result, rc)
	}
	return result, rows.Err()
}

// itemWatchersQuery feeds co-watch matrix computation. watched_activity rolls
// episodes up to their parent series, so a single watcher can produce many
// rows for the same item; the GROUP BY collapses them to one row per
// (watcher, item) before ranking and aggregation so a lone binge-watcher
// cannot satisfy the minimum-watchers threshold ($2) by itself and the
// per-user recency cap ($1) counts distinct items rather than raw rows.
// Progress outlives deleted items, and an episode of a deleted series no
// longer rolls up to it, so only items still in media_items are ranked: a
// dead ID neither enters the matrix nor uses up a watcher's recency cap.
//
// Watcher identity is (user_id, profile_id) for the Jaccard math — profiles of
// one account legitimately have distinct tastes — but the minimum-watchers
// floor ($2) is a sparsity/privacy threshold and must count distinct login
// ACCOUNTS: one household account with N profiles must not satisfy it alone,
// so the HAVING clause counts DISTINCT user_id rather than watcher rows.
var itemWatchersQuery = fmt.Sprintf(`
	WITH %s,
	user_watches AS (
		SELECT user_id,
		       watcher_id,
		       item_id AS media_item_id,
		       ROW_NUMBER() OVER (PARTITION BY user_id, profile_id ORDER BY MAX(updated_at) DESC) AS rn
		FROM   watched_activity
		WHERE  EXISTS (SELECT 1 FROM media_items mi WHERE mi.content_id = watched_activity.item_id)
		GROUP  BY user_id, profile_id, watcher_id, item_id
	)
	SELECT media_item_id, ARRAY_AGG(watcher_id) AS watchers
	FROM   user_watches
	WHERE  rn <= $1
	GROUP  BY media_item_id
	HAVING COUNT(DISTINCT user_id) >= $2`, watchedActivityCTE)

// ItemWatchers maps item_id to profile identities that watched >= 50% progress.
// Used for co-watch matrix computation.
func (r *Repo) GetItemWatchers(ctx context.Context, minWatchers int, maxPerUser int) (map[string][]string, error) {
	rows, err := r.pool.Query(ctx, itemWatchersQuery, maxPerUser, minWatchers)
	if err != nil {
		return nil, fmt.Errorf("get item watchers: %w", err)
	}
	defer rows.Close()

	result := make(map[string][]string)
	for rows.Next() {
		var itemID string
		var watchers []string
		if err := rows.Scan(&itemID, &watchers); err != nil {
			return nil, fmt.Errorf("scan item watchers: %w", err)
		}
		result[itemID] = watchers
	}
	return result, rows.Err()
}

// --- Cold Start Queries ---

// GetPopularItems returns the recommendableMediaTypes titles watched by at
// least minAccounts login accounts over the given number of days, most
// accounts first, then most recently watched. Its score is the account
// count. Episodes are resolved to their parent series.
func (r *Repo) GetPopularItems(ctx context.Context, days, minAccounts, limit int) ([]ScoredItem, error) {
	query := fmt.Sprintf(`
		WITH %s
		SELECT wa.item_id, COUNT(DISTINCT wa.user_id) AS accounts
		FROM   watched_activity wa
		JOIN   media_items mi ON mi.content_id = wa.item_id
		WHERE  wa.updated_at > NOW() - make_interval(days => $1)
		  AND  %s
		  AND  mi.type = ANY($4)
		GROUP  BY wa.item_id
		HAVING COUNT(DISTINCT wa.user_id) >= $2
		ORDER  BY accounts DESC, MAX(wa.updated_at) DESC, wa.item_id
		LIMIT  $3`, watchedActivityCTE, listedRecommendationEligibility())
	rows, err := r.pool.Query(ctx, query, days, minAccounts, limit, recommendableMediaTypes)
	if err != nil {
		return nil, fmt.Errorf("get popular items: %w", err)
	}
	defer rows.Close()

	var items []ScoredItem
	for rows.Next() {
		var item ScoredItem
		var accounts int
		if err := rows.Scan(&item.MediaItemID, &accounts); err != nil {
			return nil, fmt.Errorf("scan popular item: %w", err)
		}
		item.Score = float64(accounts)
		item.Reason = "popular"
		items = append(items, item)
	}
	return items, rows.Err()
}

// Global rows apply their limit before any viewer-specific filtering.
// A title kept for history must not displace a title still in a library.
func listedRecommendationEligibility() string {
	return recommendationItemEligibilityWhereClause("mi") + " AND " + catalog.InSomeLibraryWhere("mi.content_id")
}

// recommendableItemConditions are the predicates every non-personal row
// starts from: matched titles of recommendableMediaTypes, bound at $1.
func recommendableItemConditions() []string {
	return []string{recommendationItemEligibilityWhereClause("mi"), "mi.type = ANY($1)"}
}

// addedAtSQL is when a title was added to the library: for a series, when
// its latest episode was, if that is later. idx_media_items_type_added_at
// indexes it per media type; keep the two identical.
const addedAtSQL = `GREATEST(mi.created_at, COALESCE(mi.latest_episode_added_at, mi.created_at))`

// perTypeItemConditions starts the conditions of a query that reads each
// recommendable media type through its own index walk: an eligible title of
// the type typeColumn names.
func perTypeItemConditions(typeColumn string) []string {
	return []string{recommendationItemEligibilityWhereClause("mi"), "mi.type = " + typeColumn}
}

// recentlyAddedQuery lists the Recently Added row: matched
// recommendableMediaTypes titles (bound at $1) newest addedAtSQL first, ties
// by content ID, scored by that time in Unix seconds. conditions are further
// predicates; the limit binds at limitArg. The cached global row and the
// live, access-filtered default row both read it. Each type is read newest
// first from idx_media_items_type_added_at and the types are then merged, so
// the query stops once the row is full.
func recentlyAddedQuery(conditions []string, limitArg int) string {
	return fmt.Sprintf(`
		SELECT c.content_id, EXTRACT(EPOCH FROM c.added_at)::float8
		FROM   unnest($1::text[]) AS t(type)
		CROSS  JOIN LATERAL (
			SELECT mi.content_id, %[1]s AS added_at
			FROM   media_items mi
			WHERE  %[2]s
			ORDER  BY %[1]s DESC, mi.content_id
			LIMIT  $%[3]d
		) c
		ORDER  BY c.added_at DESC, c.content_id
		LIMIT  $%[3]d`, addedAtSQL, strings.Join(append(perTypeItemConditions("t.type"), conditions...), " AND "), limitArg)
}

// GetRecentlyAddedItems returns up to limit titles of the server's Recently
// Added row (see recentlyAddedQuery): those added in the last days days when
// days is positive, else any. It is not access-filtered.
func (r *Repo) GetRecentlyAddedItems(ctx context.Context, days, limit int) ([]ScoredItem, error) {
	conditions := []string{catalog.InSomeLibraryWhere("mi.content_id")}
	args := []any{recommendableMediaTypes}
	if days > 0 {
		conditions = append(conditions, addedAtSQL+" > NOW() - make_interval(days => $2)")
		args = append(args, days)
	}
	args = append(args, limit)
	items, err := r.scoredItems(ctx, recentlyAddedQuery(conditions, len(args)), args, RecTypeRecentlyAdded, limit)
	if err != nil {
		return nil, fmt.Errorf("get recently added: %w", err)
	}
	return items, nil
}

// scoredItems runs query, which answers (content_id, score) rows, into items
// carrying reason.
func (r *Repo) scoredItems(ctx context.Context, query string, args []any, reason string, limit int) ([]ScoredItem, error) {
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]ScoredItem, 0, max(limit, 0))
	for rows.Next() {
		item := ScoredItem{Reason: reason}
		if err := rows.Scan(&item.MediaItemID, &item.Score); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// highlyRatedMinRating is the lowest catalog rating "Highly Rated in Your
// Library" admits.
const highlyRatedMinRating = 7.0

// ListRatedItemIDs returns every title the profile rated, which no
// recommendation row shows it.
func (r *Repo) ListRatedItemIDs(ctx context.Context, userID int, profileID string) ([]string, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT media_item_id
		FROM   user_ratings
		WHERE  user_id = $1 AND profile_id = $2`,
		userID, profileID)
	if err != nil {
		return nil, fmt.Errorf("list rated items: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list rated items: %w", err)
	}
	if ids == nil {
		ids = []string{}
	}
	return ids, nil
}

// ListDefaultRowItems returns up to limit items of a default row, kind
// RecTypeTopRated ("Highly Rated in Your Library") or RecTypeRecentlyAdded,
// among the matched recommendableMediaTypes titles filter admits, leaving out
// the content IDs in exclude.
//
// Highly Rated holds titles with a catalog rating of at least
// highlyRatedMinRating, ranked within each media type by rating reliability
// and rating, the types interleaved in proportion to how many titles of each
// filter admits, so a movie-heavy library is not led by series, whose
// ratings run higher. Recently Added orders by when the title, or for a
// series its latest episode, was added. Both break ties by content ID.
//
// Each type is read from its own index (see recentlyAddedQuery and
// idx_media_items_type_catalog_rank) only as deep as the row needs, and
// each read is planned for its own exclusions and access, so the cost does
// not grow with the catalog.
func (r *Repo) ListDefaultRowItems(ctx context.Context, filter catalog.AccessFilter, kind string, exclude []string, limit int) ([]ScoredItem, error) {
	return r.listDefaultRowItems(ctx, filter, kind, exclude, nil, limit)
}

// rowViewer is the profile whose signals a default row leaves out.
type rowViewer struct {
	userID    int
	profileID string
}

// listDefaultRowItems is ListDefaultRowItems. With a viewer, it also leaves
// out what unseenByViewerSQL does, title by title as the row is read.
func (r *Repo) listDefaultRowItems(ctx context.Context, filter catalog.AccessFilter, kind string, exclude []string, viewer *rowViewer, limit int) ([]ScoredItem, error) {
	if kind != RecTypeTopRated && kind != RecTypeRecentlyAdded {
		return nil, fmt.Errorf("list default row items: unknown kind %q", kind)
	}
	if limit <= 0 ||
		(filter.AllowedLibraryIDs != nil && len(filter.AllowedLibraryIDs) == 0) ||
		(filter.AllowedContentIDs != nil && len(filter.AllowedContentIDs) == 0) {
		return []ScoredItem{}, nil
	}
	var titles []int64
	if kind == RecTypeTopRated {
		titles = r.titleCounts.get(ctx, filter, r.countTitlesByType)
	}
	query, args := defaultRowQuery(filter, kind, exclude, viewer, titles, limit)
	// An unnamed statement plans each read for its own exclusion list, which a
	// generic plan would scan linearly for every title it reads.
	items, err := r.scoredItems(ctx, query, append([]any{pgx.QueryExecModeCacheDescribe}, args...), kind, limit)
	if err != nil {
		return nil, fmt.Errorf("list %s default row items: %w", kind, err)
	}
	return items, nil
}

// unseenByViewerSQL admits a title (media_items aliased mi) unless the profile
// bound at the two arguments watched, favorited or rated it or one of its
// episodes, or marked it Not interested: the same titles as the exclusion set
// and rated set together. It needs watchedActivityCTE.
//
// It reads only the marks in a series' episode ID range and the few episodes
// outside it (idx_episodes_series_unanchored), as cachedRowExclusions does. An
// episode counts for the series it belongs to now, whatever its ID says.
//
// A mark's series is settled before the mark is checked, and one by one: a
// plain join lists every episode of a daily show. Checking first makes the
// planner price a title so high on a long history that the other joins no
// longer matter to it, and it rescans whole tables for them. Each OFFSET 0
// keeps a lookup a lookup: without it, the planner may hash every play of the
// profile, which is the read this query replaces. The ARRAY prices the lookup
// of the few episodes for all its rows. NOT EXISTS wants only the first, and
// for that the planner may scan every episode in the catalog.
const unseenByViewerSQL = `NOT EXISTS (
			SELECT 1 FROM user_not_interested
			WHERE user_id = $%[1]d AND profile_id = $%[2]d AND media_item_id = mi.content_id
		) AND NOT EXISTS (
			SELECT 1
			FROM (
				SELECT mi.content_id AS id
				UNION ALL
				SELECT mark.id
				FROM (
					SELECT ('episode-' || substr(mi.content_id, 8) || '-') COLLATE "C" AS lo,
					       ('episode-' || substr(mi.content_id, 8) || '.') COLLATE "C" AS hi
				) k
				CROSS JOIN LATERAL (
					SELECT media_item_id AS id FROM user_watch_progress
					WHERE user_id = $%[1]d AND profile_id = $%[2]d AND media_item_id >= k.lo AND media_item_id < k.hi
					UNION ALL
					SELECT media_item_id FROM user_favorites
					WHERE user_id = $%[1]d AND profile_id = $%[2]d AND media_item_id >= k.lo AND media_item_id < k.hi
					UNION ALL
					SELECT media_item_id FROM user_ratings
					WHERE user_id = $%[1]d AND profile_id = $%[2]d AND media_item_id >= k.lo AND media_item_id < k.hi
				) mark
				CROSS JOIN LATERAL (
					SELECT 1 FROM episodes e WHERE e.content_id = mark.id AND e.series_id = mi.content_id OFFSET 0
				) current
				WHERE mi.type = 'series'
				UNION ALL
				SELECT unnest(ARRAY(
					SELECT e.content_id FROM episodes e
					WHERE mi.type = 'series' AND e.series_id = mi.content_id
					  AND NOT starts_with(e.content_id, 'episode-' || substr(e.series_id, 8) || '-')
				))
			) leaf
			WHERE EXISTS (SELECT 1 FROM watched_activity WHERE user_id = $%[1]d AND profile_id = $%[2]d AND leaf_item_id = leaf.id OFFSET 0)
			   OR EXISTS (SELECT 1 FROM user_favorites WHERE user_id = $%[1]d AND profile_id = $%[2]d AND media_item_id = leaf.id OFFSET 0)
			   OR EXISTS (SELECT 1 FROM user_ratings WHERE user_id = $%[1]d AND profile_id = $%[2]d AND media_item_id = leaf.id OFFSET 0)
		)`

// defaultRowQuery builds the query of listDefaultRowItems. titles holds, for
// Highly Rated, how many titles of each recommendableMediaTypes entry filter
// admits, in that order.
func defaultRowQuery(filter catalog.AccessFilter, kind string, exclude []string, viewer *rowViewer, titles []int64, limit int) (string, []any) {
	if exclude == nil {
		exclude = []string{}
	}
	// $1 binds recommendableMediaTypes and $2 exclude.
	conditions := []string{"mi.content_id <> ALL($2)"}
	args := []any{recommendableMediaTypes, exclude}
	argIdx := 3
	appendAccessConditions(filter, &conditions, &args, &argIdx)
	with := ""
	if viewer != nil {
		with = "WITH " + watchedActivityCTE
		conditions = append(conditions, fmt.Sprintf(unseenByViewerSQL, argIdx, argIdx+1))
		args = append(args, viewer.userID, viewer.profileID)
		argIdx += 2
	}

	if kind == RecTypeRecentlyAdded {
		args = append(args, limit)
		return with + recentlyAddedQuery(conditions, argIdx), args
	}
	args = append(args, titles, limit)
	// The row shows at most limit titles of a type, so each type is ranked
	// only that deep.
	return with + fmt.Sprintf(`
		SELECT c.content_id, c.rating::float8
		FROM   unnest($1::text[], $%[4]d::bigint[]) AS tc(type, titles)
		CROSS  JOIN LATERAL (
			SELECT mi.content_id, %[2]s AS rating,
			       ROW_NUMBER() OVER (ORDER BY %[5]s, mi.content_id) AS type_rank
			FROM   media_items mi
			WHERE  %[1]s
			  AND  %[2]s >= %[3]v
			ORDER  BY %[5]s, mi.content_id
			LIMIT  $%[6]d
		) c
		ORDER  BY c.type_rank::float8 / GREATEST(tc.titles, 1), c.rating DESC, c.content_id
		LIMIT  $%[6]d`,
		strings.Join(append(perTypeItemConditions("tc.type"), conditions...), " AND "),
		catalogRatingSQL, highlyRatedMinRating, argIdx, catalogRatingOrderSQL, argIdx+1), args
}

// appendAccessConditions adds the predicates limiting media_items aliased mi
// to what filter admits.
func appendAccessConditions(filter catalog.AccessFilter, conditions *[]string, args *[]any, argIdx *int) {
	if filter.AllowedContentIDs != nil {
		*conditions = append(*conditions, fmt.Sprintf("mi.content_id = ANY($%d)", *argIdx))
		*args = append(*args, filter.AllowedContentIDs)
		*argIdx++
	}
	catalog.ApplyListedLibraryAccessFilter("mi.content_id", filter, conditions, args, argIdx)
	catalog.ApplyMaturityLimits("mi", filter, conditions, args, argIdx)
}

// countTitlesByType counts the titles of each recommendableMediaTypes entry
// filter admits, in that order. It reads every such title.
func (r *Repo) countTitlesByType(ctx context.Context, filter catalog.AccessFilter) ([]int64, error) {
	conditions := recommendableItemConditions()
	args := []any{recommendableMediaTypes}
	argIdx := 2
	appendAccessConditions(filter, &conditions, &args, &argIdx)
	rows, err := r.pool.Query(ctx, `SELECT mi.type, COUNT(*) FROM media_items mi WHERE `+strings.Join(conditions, " AND ")+` GROUP BY mi.type`, args...)
	if err != nil {
		return nil, fmt.Errorf("count titles by type: %w", err)
	}
	defer rows.Close()
	byType := make(map[string]int64, len(recommendableMediaTypes))
	for rows.Next() {
		var mediaType string
		var n int64
		if err := rows.Scan(&mediaType, &n); err != nil {
			return nil, fmt.Errorf("scan title count: %w", err)
		}
		byType[mediaType] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("count titles by type: %w", err)
	}
	counts := make([]int64, len(recommendableMediaTypes))
	for i, mediaType := range recommendableMediaTypes {
		counts[i] = byType[mediaType]
	}
	return counts, nil
}

// TopGenre returns GetTopGenres' first genre, or "" when there is none.
// It is the same for every viewer and reads the whole catalog, so each
// server reuses it for topGenreTTL (see topGenreCache).
func (r *Repo) TopGenre(ctx context.Context) (string, error) {
	return r.topGenre.get(ctx, func(ctx context.Context) (string, error) {
		genres, err := r.GetTopGenres(ctx, 1)
		if err != nil || len(genres) == 0 {
			return "", err
		}
		return genres[0], nil
	})
}

// GetTopGenres returns the genres of the matched recommendableMediaTypes
// titles, those watched by the most login accounts first. A genre's viewing
// counts only once crowdMinAccounts accounts share it; below that, and on a
// server nobody has watched anything on yet, genres rank by how many titles
// they hold, then by name. Episodes are resolved to their parent series.
func (r *Repo) GetTopGenres(ctx context.Context, limit int) ([]string, error) {
	eligible := listedRecommendationEligibility() + " AND mi.type = ANY($1)"
	query := fmt.Sprintf(`
		WITH %s,
		catalog_genres AS (
			SELECT g.genre, COUNT(*) AS titles
			FROM   media_items mi
			CROSS JOIN LATERAL UNNEST(mi.genres) AS g(genre)
			WHERE  %s AND g.genre <> ''
			GROUP  BY g.genre
		),
		watched_genres AS (
			SELECT g.genre, COUNT(DISTINCT wa.user_id) AS accounts
			FROM   watched_activity wa
			JOIN   media_items mi ON mi.content_id = wa.item_id
			CROSS JOIN LATERAL UNNEST(mi.genres) AS g(genre)
			WHERE  %s
			GROUP  BY g.genre
		)
		SELECT cg.genre
		FROM   catalog_genres cg
		LEFT JOIN watched_genres wg ON wg.genre = cg.genre
		ORDER  BY CASE WHEN wg.accounts >= $2 THEN wg.accounts ELSE 0 END DESC, cg.titles DESC, cg.genre
		LIMIT  $3`, watchedActivityCTE, eligible, eligible)
	rows, err := r.pool.Query(ctx, query, recommendableMediaTypes, crowdMinAccounts, limit)
	if err != nil {
		return nil, fmt.Errorf("get top genres: %w", err)
	}
	defer rows.Close()

	var genres []string
	for rows.Next() {
		var genre string
		if err := rows.Scan(&genre); err != nil {
			return nil, fmt.Errorf("scan top genre: %w", err)
		}
		genres = append(genres, genre)
	}
	return genres, rows.Err()
}

// GetGenreSamplerItems returns the best-rated matched recommendableMediaTypes
// titles in a genre: by rating reliability and rating, then by how many login
// accounts watched them (counted from crowdMinAccounts up), then newest
// first. Its score is the catalog rating.
func (r *Repo) GetGenreSamplerItems(ctx context.Context, genre string, limit int) ([]ScoredItem, error) {
	query := fmt.Sprintf(`
		WITH %s,
		crowd AS (
			SELECT item_id, COUNT(DISTINCT user_id) AS accounts
			FROM   watched_activity
			GROUP  BY item_id
			HAVING COUNT(DISTINCT user_id) >= $3
		)
		SELECT mi.content_id, COALESCE(%s, 0)::float8
		FROM   media_items mi
		LEFT JOIN crowd c ON c.item_id = mi.content_id
		WHERE  %s
		  AND  mi.type = ANY($4)
		  AND  $1 = ANY(mi.genres)
		ORDER  BY %s,
		          COALESCE(c.accounts, 0) DESC,
		          mi.year DESC NULLS LAST,
		          mi.content_id
		LIMIT  $2`, watchedActivityCTE, catalogRatingSQL, listedRecommendationEligibility(), catalogRatingOrderSQL)
	rows, err := r.pool.Query(ctx, query, genre, limit, crowdMinAccounts, recommendableMediaTypes)
	if err != nil {
		return nil, fmt.Errorf("get genre sampler items: %w", err)
	}
	defer rows.Close()

	var items []ScoredItem
	for rows.Next() {
		item := ScoredItem{Reason: genreSamplerRowType}
		if err := rows.Scan(&item.MediaItemID, &item.Score); err != nil {
			return nil, fmt.Errorf("scan genre sampler item: %w", err)
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// GetBatchEmbeddings retrieves embeddings for multiple item IDs.
func (r *Repo) GetBatchEmbeddings(ctx context.Context, itemIDs []string) (map[string][]float32, error) {
	if len(itemIDs) == 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT media_item_id, embedding::halfvec
		FROM   media_item_embeddings
		WHERE  media_item_id = ANY($1)`,
		itemIDs)
	if err != nil {
		return nil, fmt.Errorf("get batch embeddings: %w", err)
	}
	defer rows.Close()

	result := make(map[string][]float32)
	for rows.Next() {
		var id string
		var v pgvector.HalfVector
		if err := rows.Scan(&id, &v); err != nil {
			return nil, fmt.Errorf("scan batch embedding: %w", err)
		}
		result[id] = v.Slice()
	}
	return result, rows.Err()
}

// FilterAccessibleItemIDs returns the subset of item IDs allowed by the given
// access filter, including its excluded media types (the Jellyfin surface
// excludes audiobooks and podcasts) and its content scope. The returned map
// is keyed by media_items.content_id.
func (r *Repo) FilterAccessibleItemIDs(ctx context.Context, itemIDs []string, filter catalog.AccessFilter) (map[string]struct{}, error) {
	return r.filterItemIDs(ctx, itemIDs, filter, nil)
}

// FilterRecommendableItemIDs is FilterAccessibleItemIDs keeping only titles
// of recommendableMediaTypes.
func (r *Repo) FilterRecommendableItemIDs(ctx context.Context, itemIDs []string, filter catalog.AccessFilter) (map[string]struct{}, error) {
	return r.filterItemIDs(ctx, itemIDs, filter, recommendableMediaTypes)
}

// filterItemIDs returns the IDs in itemIDs that filter admits (libraries,
// maturity limits and the surface's excluded media types) and, when
// mediaTypes is not nil, whose media type is one of mediaTypes.
func (r *Repo) filterItemIDs(ctx context.Context, itemIDs []string, filter catalog.AccessFilter, mediaTypes []string) (map[string]struct{}, error) {
	if len(itemIDs) == 0 {
		return map[string]struct{}{}, nil
	}

	conditions := []string{"mi.content_id = ANY($1)"}
	args := []any{itemIDs}
	argIdx := 2

	if mediaTypes != nil {
		conditions = append(conditions, fmt.Sprintf("mi.type = ANY($%d)", argIdx))
		args = append(args, mediaTypes)
		argIdx++
	}

	// The content allow-list and name prefix, as every catalog read applies
	// them.
	catalog.AppendContentScope(&conditions, &args, &argIdx, filter)

	if filter.AllowedLibraryIDs != nil && len(filter.AllowedLibraryIDs) == 0 {
		return map[string]struct{}{}, nil
	}
	catalog.ApplyListedLibraryAccessFilter("mi.content_id", filter, &conditions, &args, &argIdx)

	// The maturity limits and ExcludedMediaTypes, which a surface such as
	// Jellyfin compatibility sets to keep types it does not serve out of
	// the rows it reads.
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)

	rows, err := r.pool.Query(ctx, fmt.Sprintf(`
		SELECT mi.content_id
		FROM   media_items mi
		WHERE  %s`, strings.Join(conditions, " AND ")), args...)
	if err != nil {
		return nil, fmt.Errorf("filter accessible item IDs: %w", err)
	}
	defer rows.Close()

	result := make(map[string]struct{}, len(itemIDs))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan accessible item ID: %w", err)
		}
		result[id] = struct{}{}
	}
	return result, rows.Err()
}

// presentMediaTypesQuery keeps each media type of $1 that has an embedded,
// recommendable title; the access conditions follow. EXISTS stops at the
// first such title.
const presentMediaTypesQuery = `
		SELECT t.media_type
		FROM   unnest($1::text[]) AS t(media_type)
		WHERE  EXISTS (
			SELECT 1
			FROM   media_items mi
			JOIN   media_item_embeddings e ON e.media_item_id = mi.content_id
			WHERE  %s
		)`

// PresentMediaTypes returns the media types among mediaTypes that have a
// title the taste candidate queries could return under filter: embedded,
// matched, and inside the viewer's libraries and maturity limits.
func (r *Repo) PresentMediaTypes(ctx context.Context, mediaTypes []string, filter catalog.AccessFilter) (map[string]struct{}, error) {
	present := make(map[string]struct{}, len(mediaTypes))
	if len(mediaTypes) == 0 || (filter.AllowedLibraryIDs != nil && len(filter.AllowedLibraryIDs) == 0) {
		return present, nil
	}
	conditions := []string{
		"mi.type = t.media_type",
		matchedTitleSQL,
	}
	args := []any{mediaTypes}
	argIdx := 2
	catalog.ApplyListedLibraryAccessFilter("mi.content_id", filter, &conditions, &args, &argIdx)
	catalog.ApplyMaturityLimits("mi", filter, &conditions, &args, &argIdx)

	rows, err := r.pool.Query(ctx, fmt.Sprintf(presentMediaTypesQuery, strings.Join(conditions, " AND ")), args...)
	if err != nil {
		return nil, fmt.Errorf("find present media types: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var mediaType string
		if err := rows.Scan(&mediaType); err != nil {
			return nil, fmt.Errorf("scan present media type: %w", err)
		}
		present[mediaType] = struct{}{}
	}
	return present, rows.Err()
}

// listCacheRefreshCandidatesQuery orders profiles by the age of their main
// row, those without one first. A run that exhausts its time budget leaves the
// newest rows for last, so the next run starts with the profiles it missed.
const listCacheRefreshCandidatesQuery = `
		SELECT tp.user_id, tp.profile_id
		FROM   user_taste_profiles tp
		LEFT   JOIN recommendation_cache rc
		       ON  rc.user_id        = tp.user_id
		       AND rc.profile_id     = tp.profile_id
		       AND rc.rec_type       = $1
		       AND rc.source_item_id = ''
		ORDER  BY rc.created_at ASC NULLS FIRST, tp.user_id, tp.profile_id`

// ListCacheRefreshCandidates returns every profile that has a taste profile,
// least recently cached first.
func (r *Repo) ListCacheRefreshCandidates(ctx context.Context) ([]StaleProfile, error) {
	rows, err := r.pool.Query(ctx, listCacheRefreshCandidatesQuery, RecTypeForYouMain)
	if err != nil {
		return nil, fmt.Errorf("list cache refresh candidates: %w", err)
	}
	candidates, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (StaleProfile, error) {
		var p StaleProfile
		err := row.Scan(&p.UserID, &p.ProfileID)
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("list cache refresh candidates: %w", err)
	}
	return candidates, nil
}

// HasSignalRows reports whether the profile has a rating or ebook reading
// progress, the signals that always live in Postgres. With includeStoreTables
// it also checks the Postgres user store's watch progress, favorites and
// watchlist tables, which hold those signals unless the user store lives
// elsewhere.
func (r *Repo) HasSignalRows(ctx context.Context, userID int, profileID string, includeStoreTables bool) (bool, error) {
	var exists bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM user_ratings WHERE user_id = $1 AND profile_id = $2)
		    OR EXISTS (SELECT 1 FROM ebook_reader_progress WHERE user_id = $1 AND profile_id = $2)
		    OR ($3 AND (
		           EXISTS (SELECT 1 FROM user_watch_progress WHERE user_id = $1 AND profile_id = $2)
		        OR EXISTS (SELECT 1 FROM user_favorites WHERE user_id = $1 AND profile_id = $2)
		        OR EXISTS (SELECT 1 FROM user_watchlist WHERE user_id = $1 AND profile_id = $2)))`,
		userID, profileID, includeStoreTables).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check signals for user %d profile %s: %w", userID, profileID, err)
	}
	return exists, nil
}

// ListUserIDs returns every account's ID in ascending order.
func (r *Repo) ListUserIDs(ctx context.Context) ([]int, error) {
	rows, err := r.pool.Query(ctx, `SELECT id FROM users ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list user ids: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return nil, fmt.Errorf("list user ids: %w", err)
	}
	return ids, nil
}

// HasGlobalRecommendationCache reports whether any unexpired global row is
// cached.
func (r *Repo) HasGlobalRecommendationCache(ctx context.Context) (bool, error) {
	var exists bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM recommendation_cache
			WHERE  user_id IS NULL AND profile_id = $1 AND expires_at > NOW()
		)`, GlobalCacheProfileID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check global recommendation cache: %w", err)
	}
	return exists, nil
}

// GetWatchedItemIDs returns content IDs of media items the user has watched
// (>= 50% progress or completed). Episodes are resolved to their parent series.
func (r *Repo) GetWatchedItemIDs(ctx context.Context, userID int, profileID string) ([]string, error) {
	return r.watchedItemIDs(ctx, userID, profileID, nil)
}

func (r *Repo) watchedItemIDs(ctx context.Context, userID int, profileID string, titles []string) ([]string, error) {
	query := fmt.Sprintf(`
		WITH %s
		SELECT DISTINCT item_id
		FROM   watched_activity
		WHERE  user_id = $1 AND profile_id = $2`, watchedActivityCTE)
	// An unnamed statement plans each read for its profile. A cached
	// statement's generic plan assumes the average history, and with a long
	// one it hash-joins every episode even for a profile with a short one.
	args := []any{pgx.QueryExecModeCacheDescribe, userID, profileID}
	if titles != nil {
		// The premiere blend checks watched titles alone. A favorite or a
		// high rating can promote a premiere, so neither is a reason to skip it.
		query += ` AND item_id = ANY($3::text[])
             AND leaf_item_id = ANY(ARRAY(
                 SELECT unnest($3::text[])
                 UNION ALL
                 -- As in cachedRowExclusions: the profile's own marks in each
                 -- series' episode ID range, not the series' episodes.
                 SELECT leaf.id FROM unnest($3::text[]) series(id)
                 CROSS JOIN LATERAL (
                     SELECT media_item_id AS id FROM user_watch_progress
                     WHERE user_id = $1 AND profile_id = $2
                       AND media_item_id >= ('episode-' || substr(series.id, 8) || '-') COLLATE "C"
                       AND media_item_id <  ('episode-' || substr(series.id, 8) || '.') COLLATE "C"
                     UNION ALL
                     SELECT e.content_id FROM episodes e
                     WHERE e.series_id = series.id
                       AND NOT starts_with(e.content_id, 'episode-' || substr(e.series_id, 8) || '-')
                     OFFSET 0
                 ) leaf
             ))`
		args = append(args, titles)
	}
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get watched item IDs: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan watched item ID: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// GetWatchedItemIDSet returns the watched item IDs as a set keyed by content ID.
func (r *Repo) GetWatchedItemIDSet(ctx context.Context, userID int, profileID string) (map[string]struct{}, error) {
	ids, err := r.GetWatchedItemIDs(ctx, userID, profileID)
	if err != nil {
		return nil, err
	}
	return scoredItemIDSet(ids), nil
}

// hasLongWatchHistory reports whether the profile has so much progress that
// checking each title of the live rows (unseenByViewerSQL) beats reading its
// whole exclusion set. The full read grows with every play. The check costs a
// few milliseconds of planning, and then grows with the watched titles the
// rows skip. The progress key bounds this probe.
func (r *Repo) hasLongWatchHistory(ctx context.Context, userID int, profileID string) (bool, error) {
	const probeLimit = 15_000
	var long bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM user_watch_progress
			WHERE user_id = $1 AND profile_id = $2 LIMIT 1 OFFSET $3
		)`, userID, profileID, probeLimit).Scan(&long)
	if err != nil {
		return false, fmt.Errorf("check recommendation history length: %w", err)
	}
	return long, nil
}

// cachedRowExclusions checks the profile's progress, favorites, ratings and
// Not interested marks for cached recommendations. For a short history, use
// the profile's own IDs. Otherwise look up the candidates and their current
// episodes by (user, profile, item). This avoids both joining years of plays
// to the episode catalog and expanding hundreds of series for a new viewer.
func (r *Repo) cachedRowExclusions(ctx context.Context, userID int, profileID string, ids []string, excludeRated bool) (map[string]struct{}, error) {
	const query = `,
		marked AS NOT MATERIALIZED (
			SELECT media_item_id FROM user_favorites
			WHERE user_id = $1 AND profile_id = $2
			UNION ALL
			SELECT media_item_id FROM user_ratings
			WHERE $4 AND user_id = $1 AND profile_id = $2
		), probe AS MATERIALIZED (
			SELECT media_item_id FROM user_watch_progress WHERE user_id = $1 AND profile_id = $2
			UNION ALL SELECT media_item_id FROM marked
			LIMIT $5::int + 1
		), leaves AS MATERIALIZED (
			SELECT unnest($3::text[]) AS id
			UNION ALL
			SELECT media_item_id FROM probe WHERE (SELECT count(*) FROM probe) <= $5
			UNION ALL
			-- A long history: read each candidate series' marks by its episode
			-- ID range, and look up the few IDs outside it
			-- (idx_episodes_series_unanchored). Listing the series' episodes
			-- instead costs their number, which is thousands for a daily show.
			SELECT leaf.id
			FROM unnest($3::text[]) series(id)
			CROSS JOIN LATERAL (
				SELECT ('episode-' || substr(series.id, 8) || '-') COLLATE "C" AS lo,
				       ('episode-' || substr(series.id, 8) || '.') COLLATE "C" AS hi
			) k
			CROSS JOIN LATERAL (
				SELECT media_item_id AS id FROM user_watch_progress
				WHERE user_id = $1 AND profile_id = $2 AND media_item_id >= k.lo AND media_item_id < k.hi
				UNION ALL
				SELECT media_item_id FROM user_favorites
				WHERE user_id = $1 AND profile_id = $2 AND media_item_id >= k.lo AND media_item_id < k.hi
				UNION ALL
				SELECT media_item_id FROM user_ratings
				WHERE $4 AND user_id = $1 AND profile_id = $2 AND media_item_id >= k.lo AND media_item_id < k.hi
				UNION ALL
				SELECT e.content_id FROM episodes e
				WHERE e.series_id = series.id
				  AND NOT starts_with(e.content_id, 'episode-' || substr(e.series_id, 8) || '-')
				OFFSET 0
			) leaf
			WHERE (SELECT count(*) FROM probe) > $5
		)
		SELECT item_id FROM watched_activity
		WHERE user_id = $1 AND profile_id = $2
		  AND leaf_item_id = ANY(ARRAY(SELECT id FROM leaves))
		UNION
		-- Look up each mark's series alone. As a join, a few hundred marks
		-- make PostgreSQL read every episode in the catalog.
		SELECT COALESCE((SELECT e.series_id FROM episodes e WHERE e.content_id = m.media_item_id), m.media_item_id)
		FROM marked m
		WHERE m.media_item_id = ANY(ARRAY(SELECT id FROM leaves))
		UNION
		SELECT media_item_id FROM user_not_interested
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = ANY($3)`
	rows, err := r.pool.Query(ctx, "WITH "+watchedActivityCTE+query, userID, profileID, ids, excludeRated, signalPageSize)
	if err != nil {
		return nil, fmt.Errorf("filter cached recommendation rows: %w", err)
	}
	excluded, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read recommendation exclusions: %w", err)
	}
	return scoredItemIDSet(excluded), nil
}

// GetFavoriteItemIDs returns the content IDs a profile has favorited, as
// stored: episodes are not resolved to their series.
func (r *Repo) GetFavoriteItemIDs(ctx context.Context, userID int, profileID string) ([]string, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT media_item_id FROM user_favorites WHERE user_id = $1 AND profile_id = $2`,
		userID, profileID)
	if err != nil {
		return nil, fmt.Errorf("get favorite item IDs: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("get favorite item IDs: %w", err)
	}
	return ids, nil
}

// GetNotInterestedMarks returns the profile's Not interested marks, newest
// first.
func (r *Repo) GetNotInterestedMarks(ctx context.Context, userID int, profileID string) ([]NotInterestedMark, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT media_item_id, added_at FROM user_not_interested
		 WHERE user_id = $1 AND profile_id = $2
		 ORDER BY added_at DESC, media_item_id DESC`,
		userID, profileID)
	if err != nil {
		return nil, fmt.Errorf("get not interested marks: %w", err)
	}
	marks, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (NotInterestedMark, error) {
		var m NotInterestedMark
		err := row.Scan(&m.MediaItemID, &m.MarkedAt)
		return m, err
	})
	if err != nil {
		return nil, fmt.Errorf("get not interested marks: %w", err)
	}
	return marks, nil
}

// GetRecentCompletedItemIDs returns the most recently completed canonical item
// IDs of recommendableMediaTypes for a profile. The latest completions nearly
// always hold them, so it reads the whole history only when they do not.
func (r *Repo) GetRecentCompletedItemIDs(ctx context.Context, userID int, profileID string, limit int) ([]string, error) {
	if limit <= 0 {
		return []string{}, nil
	}
	ids, settled, err := r.recentCompletedItemIDs(ctx, userID, profileID, limit, new(limit*recentCompletionsPerTitle))
	if err != nil || settled {
		return ids, err
	}
	ids, _, err = r.recentCompletedItemIDs(ctx, userID, profileID, limit, nil)
	return ids, err
}

// recentCompletedItemIDs runs recentCompletedItemIDsQuery over the latest
// completions, or over all of them when completions is nil. settled reports
// that reading more would not change the result.
func (r *Repo) recentCompletedItemIDs(ctx context.Context, userID int, profileID string, limit int, completions *int) (ids []string, settled bool, err error) {
	rows, err := r.pool.Query(ctx, recentCompletedItemIDsQuery, userID, profileID, limit, recommendableMediaTypes, completions)
	if err != nil {
		return nil, false, fmt.Errorf("get recent completed item IDs: %w", err)
	}
	defer rows.Close()

	ids = make([]string, 0, limit)
	var readAll, placed bool
	for rows.Next() {
		var id *string
		if err := rows.Scan(&id, &readAll, &placed); err != nil {
			return nil, false, fmt.Errorf("scan recent completed item ID: %w", err)
		}
		if id != nil {
			ids = append(ids, *id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterate recent completed item IDs: %w", err)
	}
	// The last title is the oldest, so the others are placed when it is.
	return ids, readAll || (placed && len(ids) == limit), nil
}

func scoredItemIDSet(ids []string) map[string]struct{} {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

// ItemLibraryIDs returns the libraries each of itemIDs is in, keyed by
// content ID. An item in no library has no entry.
func (r *Repo) ItemLibraryIDs(ctx context.Context, itemIDs []string) (map[string][]int, error) {
	libraries := make(map[string][]int, len(itemIDs))
	if len(itemIDs) == 0 {
		return libraries, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT content_id, media_folder_id
		FROM   media_item_libraries
		WHERE  content_id = ANY($1)`, itemIDs)
	if err != nil {
		return nil, fmt.Errorf("get item libraries: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var library int
		if err := rows.Scan(&id, &library); err != nil {
			return nil, fmt.Errorf("scan item library: %w", err)
		}
		libraries[id] = append(libraries[id], library)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate item libraries: %w", err)
	}
	return libraries, nil
}

// ResolveCanonicalItemIDs maps each episode ID to its parent series ID and
// maps every other ID to itself.
func (r *Repo) ResolveCanonicalItemIDs(ctx context.Context, itemIDs []string) (map[string]string, error) {
	resolved := make(map[string]string, len(itemIDs))
	for _, itemID := range itemIDs {
		resolved[itemID] = itemID
	}
	if len(itemIDs) == 0 {
		return resolved, nil
	}

	rows, err := r.pool.Query(ctx, `
		SELECT content_id, series_id
		FROM episodes
		WHERE content_id = ANY($1)
	`, itemIDs)
	if err != nil {
		return nil, fmt.Errorf("resolve canonical item IDs: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var contentID string
		var seriesID string
		if err := rows.Scan(&contentID, &seriesID); err != nil {
			return nil, fmt.Errorf("scan canonical item ID: %w", err)
		}
		resolved[contentID] = seriesID
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate canonical item IDs: %w", err)
	}
	return resolved, nil
}

// RecommendableItemIDs returns the IDs in itemIDs that still have a
// media_items row of recommendableMediaTypes.
func (r *Repo) RecommendableItemIDs(ctx context.Context, itemIDs []string) (map[string]struct{}, error) {
	existing := make(map[string]struct{}, len(itemIDs))
	if len(itemIDs) == 0 {
		return existing, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT content_id FROM media_items WHERE content_id = ANY($1) AND type = ANY($2)`, itemIDs, recommendableMediaTypes)
	if err != nil {
		return nil, fmt.Errorf("find recommendable item IDs: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("find recommendable item IDs: %w", err)
	}
	for _, id := range ids {
		existing[id] = struct{}{}
	}
	return existing, nil
}

// ResolveCanonicalItemIDSet maps episode IDs to their parent series IDs and
// leaves movie/series IDs unchanged.
func (r *Repo) ResolveCanonicalItemIDSet(ctx context.Context, itemIDs []string) (map[string]struct{}, error) {
	resolved, err := r.ResolveCanonicalItemIDs(ctx, itemIDs)
	if err != nil {
		return nil, err
	}
	set := make(map[string]struct{}, len(resolved))
	for _, itemID := range resolved {
		set[itemID] = struct{}{}
	}
	return set, nil
}

// GetItemAllGenres returns the full genre array for each item ID.
func (r *Repo) GetItemAllGenres(ctx context.Context, itemIDs []string) (map[string][]string, error) {
	if len(itemIDs) == 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT content_id, genres
		FROM   media_items
		WHERE  content_id = ANY($1)
		  AND  genres IS NOT NULL
		  AND  array_length(genres, 1) > 0`,
		itemIDs)
	if err != nil {
		return nil, fmt.Errorf("get item genres: %w", err)
	}
	defer rows.Close()

	result := make(map[string][]string)
	for rows.Next() {
		var id string
		var genres []string
		if err := rows.Scan(&id, &genres); err != nil {
			return nil, fmt.Errorf("scan item genres: %w", err)
		}
		result[id] = genres
	}
	return result, rows.Err()
}

// ItemMetadata holds lightweight metadata used by the validation pipeline.
type ItemMetadata struct {
	Title   string
	Type    string
	Genres  []string
	Year    int
	Studios []string
}

// GetSimilarSource returns the embedding and metadata of the item a Similar
// list is anchored on, in one read. It returns nil, nil, nil when the item has
// no embedding.
func (r *Repo) GetSimilarSource(ctx context.Context, itemID string) ([]float32, *ItemMetadata, error) {
	var v pgvector.HalfVector
	var m ItemMetadata
	err := r.pool.QueryRow(ctx, `
		SELECT e.embedding::halfvec, mi.title, COALESCE(mi.type, ''), mi.genres, COALESCE(mi.year, 0), mi.studios
		FROM   media_item_embeddings e
		JOIN   media_items mi ON mi.content_id = e.media_item_id
		WHERE  e.media_item_id = $1`, itemID,
	).Scan(&v, &m.Title, &m.Type, &m.Genres, &m.Year, &m.Studios)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("get similar source %s: %w", itemID, err)
	}
	return v.Slice(), &m, nil
}
