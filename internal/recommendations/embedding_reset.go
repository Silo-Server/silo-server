package recommendations

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
)

// EmbeddingLockSettingKey is the server setting that stores the embedding
// lock.
const EmbeddingLockSettingKey = embeddingLockSettingKey

// ErrStaleSweepRunning reports an embeddings reset refused because a server
// is refreshing stale profiles, which read embeddings and write taste
// profiles.
var ErrStaleSweepRunning = errors.New("stale profile sweep is running")

// ErrCatalogImportRunning reports an embeddings reset refused because a
// catalog import that carries embeddings is running: it read the embedding
// lock before the reset and would insert vectors after it.
var ErrCatalogImportRunning = errors.New("catalog import with embeddings is running")

// EmbeddingWritersLock is the advisory lock key an embeddings reset takes
// exclusively and a catalog import that carries embeddings takes shared, each
// for its transaction, so an import's embeddings and the lock it read them
// against land entirely before or entirely after a reset.
const EmbeddingWritersLock int64 = 0x53494C4F52525354 // "SILORRST"

// ErrEmbeddingSettingsPendingRestart refuses an embeddings reset and stops
// embedding runs while the saved embedding model or base URL is not the one
// this server runs with: it would embed the library with the old model, and
// lock it again after a reset, before the restart applies the new one.
var ErrEmbeddingSettingsPendingRestart = errors.New("saved embedding settings take effect after a restart")

// SavedConfig loads the recommendation settings as they are saved now, which
// the server runs with after its next restart.
type SavedConfig func(context.Context) (config.RecommendationsConfig, error)

// WithSavedConfig makes embedding runs and ResetEmbeddings refuse while saved
// embedding settings wait for a restart, and returns the worker.
func (w *Worker) WithSavedConfig(load SavedConfig) *Worker {
	if w != nil {
		w.savedConfig = load
	}
	return w
}

// checkEmbeddingSettingsActive returns ErrEmbeddingSettingsPendingRestart
// when the saved embedding model or base URL differs from the running one.
// Another provider with the same base URL applies without a restart (see
// Engine.ApplyEmbeddingCredential).
func (w *Worker) checkEmbeddingSettingsActive(ctx context.Context) error {
	if w.savedConfig == nil || w.engine == nil {
		return nil
	}
	saved, err := w.savedConfig(ctx)
	if err != nil {
		return fmt.Errorf("load saved embedding settings: %w", err)
	}
	running := w.engine.cfg
	if saved.EmbeddingModel != running.EmbeddingModel || saved.EmbeddingBaseURL != running.EmbeddingBaseURL {
		return ErrEmbeddingSettingsPendingRestart
	}
	return nil
}

// resetEmbeddingsTimeout bounds the reset transaction.
const resetEmbeddingsTimeout = 2 * time.Minute

// EmbeddingsReset counts the rows an embeddings reset deleted.
type EmbeddingsReset struct {
	Embeddings    int64
	TasteProfiles int64
	TasteClusters int64
	CachedRows    int64
}

// ResetEmbeddings deletes the embedding lock, every item embedding, every
// taste cluster and every profile's cached rows, and clears every taste
// profile's vector, in one transaction, so the next embedding run starts a new embedding space with
// whatever model the server is configured for. Global rows (popular, recently
// added, top rated, genre samplers) do not use embeddings and stay.
//
// The reset holds the claims of every job that reads or writes those rows
// (embeddings, taste profiles, the cache) and the stale sweep's lock, so none
// of them interleaves with it on any server; co-watch pairs do not depend on
// embeddings. A busy job or sweep refuses the reset with ErrJobRunning,
// ErrJobRunningElsewhere or ErrStaleSweepRunning, a catalog import carrying
// embeddings refuses it with ErrCatalogImportRunning, and saved embedding
// settings that wait for a restart refuse it with
// ErrEmbeddingSettingsPendingRestart. A profile refresh already
// running when the reset commits can still write one taste profile built from
// the old embeddings; the profile's next refresh after re-embedding replaces
// it.
//
// Every item that lost its embedding gets a search index upsert, so its
// search document drops the old vector on the next index sync.
func (w *Worker) ResetEmbeddings(ctx context.Context) (EmbeddingsReset, error) {
	if err := w.checkEmbeddingSettingsActive(ctx); err != nil {
		return EmbeddingsReset{}, err
	}
	// One connection holds every claim's cluster lock and the sweep's.
	held, release, err := w.claimJobs(JobEmbeddings, JobTasteProfiles, JobRecommendations)
	if err != nil {
		return EmbeddingsReset{}, err
	}
	defer release()

	lockCtx, cancel := context.WithTimeout(ctx, jobLockTimeout)
	unlock, acquired, err := held.TryAlso(lockCtx, staleSweepLock)
	cancel()
	if err != nil {
		return EmbeddingsReset{}, fmt.Errorf("take stale sweep lock: %w", err)
	}
	if !acquired {
		return EmbeddingsReset{}, ErrStaleSweepRunning
	}
	defer unlock()

	ctx, cancel = context.WithTimeout(ctx, resetEmbeddingsTimeout)
	defer cancel()
	res, err := w.engine.repo.ResetEmbeddings(ctx)
	if err != nil {
		return EmbeddingsReset{}, err
	}
	slog.InfoContext(ctx, "recommendation embeddings reset", "component", "recommendations",
		"embeddings", res.Embeddings, "taste_profiles", res.TasteProfiles, "taste_clusters", res.TasteClusters, "cached_rows", res.CachedRows)
	return res, nil
}

// ResetEmbeddings deletes the embedding lock, every item embedding, taste
// cluster and per-profile cache row, and clears every taste profile's vector,
// in one transaction, and queues a search index upsert for every item that had an embedding.
func (r *Repo) ResetEmbeddings(ctx context.Context) (EmbeddingsReset, error) {
	var res EmbeddingsReset
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return res, fmt.Errorf("begin embeddings reset: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var locked bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, EmbeddingWritersLock).Scan(&locked); err != nil {
		return res, fmt.Errorf("take embedding writers lock: %w", err)
	}
	if !locked {
		return res, ErrCatalogImportRunning
	}

	if _, err := tx.Exec(ctx, `DELETE FROM server_settings WHERE key = $1`, embeddingLockSettingKey); err != nil {
		return res, fmt.Errorf("delete embedding lock: %w", err)
	}
	rows, err := tx.Query(ctx, `DELETE FROM media_item_embeddings RETURNING media_item_id`)
	if err != nil {
		return res, fmt.Errorf("delete embeddings: %w", err)
	}
	itemIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return res, fmt.Errorf("delete embeddings: %w", err)
	}
	res.Embeddings = int64(len(itemIDs))

	for _, step := range []struct {
		what  string
		query string
		count *int64
	}{
		{"taste clusters", `DELETE FROM user_taste_clusters`, &res.TasteClusters},
		// Taste rows keep their signal counts and lose only their vectors:
		// when the embedding job stores their titles' vectors again it marks
		// these rows stale, and the stale sweep rebuilds them. A deleted row
		// would wait for the nightly taste run.
		{"taste profiles", `UPDATE user_taste_profiles SET embedding = NULL WHERE embedding IS NOT NULL`, &res.TasteProfiles},
		// Global rows have no user and do not use embeddings.
		{"cached rows", `DELETE FROM recommendation_cache WHERE user_id IS NOT NULL`, &res.CachedRows},
	} {
		tag, err := tx.Exec(ctx, step.query)
		if err != nil {
			return res, fmt.Errorf("reset %s: %w", step.what, err)
		}
		*step.count = tag.RowsAffected()
	}

	if err := catalog.EnqueueSearchIndexUpserts(ctx, tx, itemIDs); err != nil {
		return res, fmt.Errorf("queue search index updates: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return res, fmt.Errorf("commit embeddings reset: %w", err)
	}
	return res, nil
}

// EmbeddingLockConflict explains why the stored embedding lock rejects the
// embedding configuration this server runs, or returns "" when it does not or
// no lock is stored. key and args are as DescribeEmbeddingLockConflict
// returns them.
func (w *Worker) EmbeddingLockConflict(ctx context.Context) (text, key string, args map[string]string, err error) {
	lock, err := w.engine.repo.GetEmbeddingLock(ctx)
	if err != nil || lock == nil {
		return "", "", nil, err
	}
	text, key, args = DescribeEmbeddingLockConflict(*lock, w.engine.cfg.EmbeddingBaseURL, w.engine.cfg.EmbeddingModel, 0)
	return text, key, args, nil
}

// Catalog keys of the lock conflict texts. The connection check shows all but
// the no-provider text, so those keep its namespace.
const (
	lockConflictKeyNoProvider         = "web.admin.recommendations.embedding.lockConflictNoProvider"
	lockConflictKeyStorageMismatch    = "web.admin.common.connectionCheck.result.embeddingStorageMismatch"
	lockConflictKeyModelMismatch      = "web.admin.common.connectionCheck.result.embeddingModelMismatch"
	lockConflictKeyDimensionsMismatch = "web.admin.common.connectionCheck.result.embeddingDimensionsMismatch"
	lockConflictKeyLockOutOfRange     = "web.admin.common.connectionCheck.result.embeddingLockOutOfRange"
)

// DescribeEmbeddingLockConflict explains why lock rejects an embedding
// configuration whose model returns sourceDimensions (0 when unknown), or
// returns "" when it does not. A lock recording vectors Silo cannot store is a
// conflict for every configuration. The text never quotes a base URL, which
// can carry credentials. key is the text's translation catalog key, whose
// placeholders args fills; the web admin shows the translation.
func DescribeEmbeddingLockConflict(lock EmbeddingLock, baseURL, model string, sourceDimensions int) (text, key string, args map[string]string) {
	if strings.TrimSpace(baseURL) == "" && lock.BaseURL != "" {
		return fmt.Sprintf("Choose a provider that serves %q to keep your embeddings. To switch models, save the new provider and model, restart every server, then reset embeddings.", lock.Model),
			lockConflictKeyNoProvider,
			map[string]string{"locked_model": lock.Model}
	}
	storageMismatch := func() (string, string, map[string]string) {
		return fmt.Sprintf("Embeddings were stored at %d dimensions; this server stores %d. Reset embeddings.", lock.StorageDimensions, CanonicalEmbeddingDimensions),
			lockConflictKeyStorageMismatch,
			map[string]string{"stored": strconv.Itoa(lock.StorageDimensions), "supported": strconv.Itoa(CanonicalEmbeddingDimensions)}
	}
	err := lock.ValidateConfig(model)
	if err == nil && sourceDimensions > 0 {
		err = lock.Validate(model, sourceDimensions)
	}
	// Stored vectors of another width conflict whatever the model returns,
	// so this needs no probe of the provider.
	if err == nil && lock.StorageDimensions != 0 && lock.StorageDimensions != CanonicalEmbeddingDimensions {
		return storageMismatch()
	}
	if err != nil {
		switch {
		case lock.Model != "" && !SameEmbeddingModel(lock.Model, model):
			return fmt.Sprintf("Stored embeddings use %q. To switch to %q, save the new model, restart every server, then reset embeddings.", lock.Model, model),
				lockConflictKeyModelMismatch,
				map[string]string{"locked_model": lock.Model, "model": model}
		case lock.SourceDimensions != 0 && lock.SourceDimensions != sourceDimensions:
			return fmt.Sprintf("Stored embeddings have %d dimensions. The model now returns %d. To use this size, save the settings, restart every server, then reset embeddings.", lock.SourceDimensions, sourceDimensions),
				lockConflictKeyDimensionsMismatch,
				map[string]string{"locked": strconv.Itoa(lock.SourceDimensions), "current": strconv.Itoa(sourceDimensions)}
		default:
			return storageMismatch()
		}
	}
	if lock.SourceDimensions <= 0 || lock.SourceDimensions > CanonicalEmbeddingDimensions {
		return fmt.Sprintf("Stored embeddings have %d dimensions. Save a model that returns 1 to %d dimensions, restart every server, then reset embeddings.",
				lock.SourceDimensions, CanonicalEmbeddingDimensions),
			lockConflictKeyLockOutOfRange,
			map[string]string{"locked": strconv.Itoa(lock.SourceDimensions), "max": strconv.Itoa(CanonicalEmbeddingDimensions)}
	}
	return "", "", nil
}

// CacheRefreshedAt returns when the newest cached row was written, or nil
// when nothing is cached.
func (w *Worker) CacheRefreshedAt(ctx context.Context) (*time.Time, error) {
	return w.engine.repo.CacheRefreshedAt(ctx)
}

// CacheRefreshedAt returns the newest cache row's write time, or nil when the
// cache is empty.
func (r *Repo) CacheRefreshedAt(ctx context.Context) (*time.Time, error) {
	var at *time.Time
	if err := r.pool.QueryRow(ctx, `SELECT MAX(created_at) FROM recommendation_cache`).Scan(&at); err != nil {
		return nil, fmt.Errorf("read cache refresh time: %w", err)
	}
	return at, nil
}
