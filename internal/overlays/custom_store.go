package overlays

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// customOverlayWriteLockKey serializes creates and source='rule' switches
	// so server-wide MaxCustomOverlays (32) and MaxRuleOverlays (8) hold under
	// concurrent writes across replicas.
	customOverlayWriteLockKey int64 = 0x53494c4f434f564c // "SILOCOVL"

	defCacheTTL = 5 * time.Second

	overlaySelectHead = `
		SELECT o.id, o.slug, o.name, o.description, o.label, o.source, o.media_scope,
		       o.collection_id, o.query_definition, o.label_mode, o.value_field,
		       o.default_enabled, o.default_position, o.default_accent, o.image,
		       o.value_images, o.managed_by, o.sort_order, o.revision,
		       o.created_at, o.updated_at,`
	overlayItemCountExpr = `
		       CASE
		         WHEN o.source = 'collection' AND o.collection_id IS NOT NULL
		           THEN (SELECT count(*)::int FROM library_collection_items ci WHERE ci.collection_id = o.collection_id)
		         WHEN o.source IN ('items', 'rule')
		           THEN (SELECT count(*)::int FROM custom_overlay_items coi WHERE coi.overlay_id = o.id)
		         ELSE 0
		       END,`
	overlaySelectTail = `
		       rs.refreshed_at,
		       CASE
		         WHEN o.source = 'collection' AND o.collection_id IS NULL THEN 'Backing collection was deleted'
		         ELSE COALESCE(rs.last_error, '')
		       END,
		       CASE
		         WHEN o.source = 'collection' AND o.collection_id IS NULL THEN 'collection_deleted'
		         ELSE COALESCE(rs.last_error_code, '')
		       END,
		       CASE
		         WHEN o.source = 'rule' THEN COALESCE(rs.requested_generation > rs.published_generation, true)
		         ELSE false
		       END
		FROM custom_overlays o
		LEFT JOIN custom_overlay_refresh_state rs ON rs.overlay_id = o.id`

	overlaySelectCols = overlaySelectHead + overlayItemCountExpr + overlaySelectTail
	// overlayDefinitionSelectCols skips the per-overlay membership counts,
	// which scan every assignment or collection member of each overlay.
	overlayDefinitionSelectCols = overlaySelectHead + ` 0,` + overlaySelectTail
)

type cachedDef struct {
	id                 int64
	slug               string
	source             string
	collectionID       string
	labelMode          string
	publishedGen       int64
	publishedLabelMode string
	hasPublishedRule   bool
	collectionIsStored bool
	collectionLibIDs   []int
	ruleMeta           RuleMeta
	ruleMetaValid      bool
}

type defSnapshot struct {
	defs []cachedDef
	at   time.Time
	ok   bool
}

// CustomStore persists custom card overlay definitions, explicit item syncs,
// and batched card-badge lookups.
type CustomStore struct {
	pool     *pgxpool.Pool
	compiler RuleCompiler
	wakeCh   chan struct{}

	cacheMu  sync.RWMutex
	cacheGen uint64
	snap     defSnapshot
}

// NewCustomStore constructs a CustomStore backed by pool and compiler.
func NewCustomStore(pool *pgxpool.Pool, compiler RuleCompiler) *CustomStore {
	return &CustomStore{
		pool:     pool,
		compiler: compiler,
		wakeCh:   make(chan struct{}, 1),
	}
}

func (s *CustomStore) wakeRefresher() {
	if s == nil {
		return
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *CustomStore) invalidateCache() {
	if s == nil {
		return
	}
	s.cacheMu.Lock()
	s.cacheGen++
	s.snap = defSnapshot{}
	s.cacheMu.Unlock()
}

type pgQuerier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// List returns all custom overlays in display order, optionally filtered by managed_by.
func (s *CustomStore) List(ctx context.Context, managedBy string) ([]CustomOverlay, error) {
	return s.list(ctx, overlaySelectCols, managedBy)
}

// ListDefinitions returns all custom overlays in display order with ItemCount
// left at zero, for reads every signed-in client makes that never show it.
func (s *CustomStore) ListDefinitions(ctx context.Context) ([]CustomOverlay, error) {
	return s.list(ctx, overlayDefinitionSelectCols, "")
}

func (s *CustomStore) list(ctx context.Context, cols, managedBy string) ([]CustomOverlay, error) {
	managedBy = strings.TrimSpace(managedBy)
	query := cols
	var args []any
	if managedBy != "" {
		query += ` WHERE o.managed_by = $1`
		args = append(args, managedBy)
	}
	query += ` ORDER BY o.sort_order ASC, o.id ASC`

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing custom overlays: %w", err)
	}
	defer rows.Close()

	out := []CustomOverlay{}
	for rows.Next() {
		ov, err := scanCustomOverlay(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning custom overlay: %w", err)
		}
		out = append(out, ov)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating custom overlays: %w", err)
	}
	return out, nil
}

// GetBySlug returns one custom overlay definition and its live refresh state.
func (s *CustomStore) GetBySlug(ctx context.Context, slug string) (CustomOverlay, error) {
	slug = strings.TrimSpace(strings.ToLower(slug))
	if !IsValidSlug(slug) {
		return CustomOverlay{}, ErrCustomOverlayNotFound
	}
	return getOverlayTx(ctx, s.pool, `o.slug = $1`, slug)
}

func getOverlayTx(ctx context.Context, q pgQuerier, where string, arg any) (CustomOverlay, error) {
	ov, err := scanCustomOverlay(q.QueryRow(ctx, overlaySelectCols+` WHERE `+where, arg))
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomOverlay{}, ErrCustomOverlayNotFound
	}
	if err != nil {
		return CustomOverlay{}, fmt.Errorf("reading custom overlay: %w", err)
	}
	return ov, nil
}

// Create creates a new custom overlay, enforcing uniqueness and server-wide limits.
func (s *CustomStore) Create(ctx context.Context, in CustomOverlayInput) (CustomOverlay, error) {
	ov, _, err := s.save(ctx, in.Slug, WritePrecondition{Mode: PreconditionMustNotExist}, func(*CustomOverlay) (CustomOverlayInput, error) {
		return in, nil
	})
	if errors.Is(err, ErrCustomOverlayRevisionMismatch) {
		return CustomOverlay{}, ErrCustomOverlayExists
	}
	return ov, err
}

// UpsertBySlug declaratively creates or replaces a custom overlay by slug.
func (s *CustomStore) UpsertBySlug(ctx context.Context, slug string, in CustomOverlayInput, precond WritePrecondition) (CustomOverlay, bool, error) {
	in.Slug = slug
	return s.save(ctx, slug, precond, func(*CustomOverlay) (CustomOverlayInput, error) {
		return in, nil
	})
}

// UpdateBySlug applies build to the locked overlay row and persists any changes
// while enforcing precond atomically inside the write transaction.
func (s *CustomStore) UpdateBySlug(ctx context.Context, slug string, precond WritePrecondition, build func(CustomOverlay) (CustomOverlayInput, error)) (CustomOverlay, error) {
	if precond.Mode == PreconditionNone {
		precond.Mode = PreconditionMustExist
	}
	ov, _, err := s.save(ctx, slug, precond, func(cur *CustomOverlay) (CustomOverlayInput, error) {
		if cur == nil {
			return CustomOverlayInput{}, ErrCustomOverlayNotFound
		}
		next, err := build(*cur)
		next.Slug = cur.Slug
		return next, err
	})
	return ov, err
}

func (s *CustomStore) save(
	ctx context.Context,
	slug string,
	precond WritePrecondition,
	build func(cur *CustomOverlay) (CustomOverlayInput, error),
) (CustomOverlay, bool, error) {
	slug = strings.TrimSpace(strings.ToLower(slug))
	if reservedSlugs[slug] {
		return CustomOverlay{}, false, validationErr("body.slug", fmt.Sprintf("slug %q is reserved", slug))
	}
	if !IsValidSlug(slug) {
		if precond.Mode == PreconditionMustExist || precond.Mode == PreconditionMatch {
			return CustomOverlay{}, false, ErrCustomOverlayNotFound
		}
		return CustomOverlay{}, false, validationErr("body.slug", "must be 1 to 48 lowercase letters, digits, or hyphens starting with a letter or digit")
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return CustomOverlay{}, false, fmt.Errorf("beginning custom overlay write: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialize creates and source='rule' switches across replicas.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, customOverlayWriteLockKey); err != nil {
		return CustomOverlay{}, false, fmt.Errorf("locking custom overlays table: %w", err)
	}

	cur, found, err := loadOverlayForUpdateTx(ctx, tx, slug)
	if err != nil {
		return CustomOverlay{}, false, err
	}
	if err := checkPrecondition(precond, found, cur); err != nil {
		return CustomOverlay{}, false, err
	}

	var curPtr *CustomOverlay
	if found {
		curPtr = &cur
	}
	rawIn, err := build(curPtr)
	if err != nil {
		return CustomOverlay{}, false, err
	}
	rawIn.Slug = slug

	clean, _, err := NormalizeCustomOverlayInput(rawIn, s.compiler)
	if err != nil {
		return CustomOverlay{}, false, err
	}
	if err := validateCollectionSourceTx(ctx, tx, clean); err != nil {
		return CustomOverlay{}, false, err
	}
	valImagesJSON, _ := json.Marshal(clean.ValueImages)

	var (
		id        int64
		created   bool
		ruleDirty bool
	)
	if !found {
		id, ruleDirty, err = persistNewOverlayTx(ctx, tx, clean, valImagesJSON)
		created = true
	} else {
		id = cur.ID
		ruleDirty, err = persistOverlayUpdateTx(ctx, tx, cur, clean, valImagesJSON)
	}
	if err != nil {
		return CustomOverlay{}, false, err
	}

	// Read the exact committed row by immutable ID inside the write transaction
	// so concurrent delete+recreate of the slug cannot hijack this response.
	ov, err := getOverlayTx(ctx, tx, `o.id = $1`, id)
	if err != nil {
		return CustomOverlay{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CustomOverlay{}, false, fmt.Errorf("committing custom overlay write: %w", err)
	}
	s.invalidateCache()
	if ruleDirty {
		s.wakeRefresher()
	}
	return ov, created, nil
}

func persistNewOverlayTx(ctx context.Context, tx pgx.Tx, clean CustomOverlayInput, valImagesJSON []byte) (id int64, ruleDirty bool, err error) {
	if err := checkOverlayLimitsTx(ctx, tx, true, clean.Source == SourceRule); err != nil {
		return 0, false, err
	}
	id, err = insertOverlayTx(ctx, tx, clean, valImagesJSON)
	if err != nil {
		return 0, false, err
	}
	if clean.Source == SourceRule {
		if err := markRulesDirty(ctx, tx, []int64{id}); err != nil {
			return 0, false, err
		}
		ruleDirty = true
	}
	return id, ruleDirty, nil
}

func persistOverlayUpdateTx(ctx context.Context, tx pgx.Tx, cur CustomOverlay, clean CustomOverlayInput, valImagesJSON []byte) (bool, error) {
	if cur.Source != SourceRule && clean.Source == SourceRule {
		if err := checkOverlayLimitsTx(ctx, tx, false, true); err != nil {
			return false, err
		}
	}
	sourceChanged, dirty, err := updateOverlayTx(ctx, tx, cur.ID, clean, valImagesJSON)
	if err != nil {
		return false, err
	}
	if sourceChanged {
		if _, err := tx.Exec(ctx, `DELETE FROM custom_overlay_items WHERE overlay_id = $1`, cur.ID); err != nil {
			return false, fmt.Errorf("clearing old overlay items: %w", err)
		}
		// Keep refresh generations monotonically increasing across source switches
		// so an in-flight refresh of a prior rule cannot publish over a replacement rule.
		if _, err := tx.Exec(ctx, `
			INSERT INTO custom_overlay_refresh_state (
				overlay_id, requested_generation, published_generation,
				published_query_definition, published_label_mode, refreshed_at,
				item_count, last_error, last_error_code, failure_count, next_retry_at
			)
			VALUES ($1, 1, 1, NULL, '', NULL, 0, '', '', 0, NULL)
			ON CONFLICT (overlay_id) DO UPDATE
			SET requested_generation = GREATEST(custom_overlay_refresh_state.requested_generation, custom_overlay_refresh_state.published_generation) + 1,
			    published_generation = GREATEST(custom_overlay_refresh_state.requested_generation, custom_overlay_refresh_state.published_generation) + 1,
			    published_query_definition = NULL,
			    published_label_mode = '',
			    refreshed_at = NULL,
			    item_count = 0,
			    last_error = '',
			    last_error_code = '',
			    failure_count = 0,
			    next_retry_at = NULL
		`, cur.ID); err != nil {
			return false, fmt.Errorf("resetting overlay refresh state on source change: %w", err)
		}
	}
	if dirty {
		if err := markRulesDirty(ctx, tx, []int64{cur.ID}); err != nil {
			return false, err
		}
	}
	return dirty, nil
}

func checkPrecondition(p WritePrecondition, found bool, cur CustomOverlay) error {
	switch p.Mode {
	case PreconditionMustNotExist:
		if found {
			return ErrCustomOverlayRevisionMismatch
		}
	case PreconditionMustExist:
		if !found {
			return ErrCustomOverlayRevisionMismatch
		}
	case PreconditionMatch:
		if !found || cur.ID != p.ExpectedID || cur.Revision != p.ExpectedRevision {
			return ErrCustomOverlayRevisionMismatch
		}
	}
	if p.RejectIf != nil && found && p.RejectIf(cur) {
		return ErrCustomOverlayRevisionMismatch
	}
	return nil
}

func insertOverlayTx(ctx context.Context, tx pgx.Tx, clean CustomOverlayInput, valImagesJSON []byte) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `
		INSERT INTO custom_overlays (
			slug, name, description, label, source, media_scope, collection_id,
			query_definition, label_mode, value_field, default_enabled, default_position,
			default_accent, image, value_images, managed_by, sort_order
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7,
			$8, $9, $10, $11, $12,
			$13, $14, $15, $16, $17
		)
		RETURNING id
	`,
		clean.Slug, clean.Name, clean.Description, clean.Label, clean.Source, clean.MediaScope, clean.CollectionID,
		nullableJSON(clean.QueryDefinition), clean.LabelMode, clean.ValueField, clean.DefaultEnabled, clean.DefaultPosition,
		clean.DefaultAccent, clean.Image, valImagesJSON, clean.ManagedBy, clean.SortOrder,
	).Scan(&id)
	if err != nil {
		if isUniqueViolation(err) {
			return 0, ErrCustomOverlayExists
		}
		return 0, fmt.Errorf("inserting custom overlay: %w", err)
	}
	return id, nil
}

// updateOverlayTx writes only when at least one writable column is semantically
// distinct (using PostgreSQL jsonb equality for query_definition and value_images).
func updateOverlayTx(ctx context.Context, tx pgx.Tx, id int64, clean CustomOverlayInput, valImagesJSON []byte) (sourceChanged, ruleDirty bool, err error) {
	err = tx.QueryRow(ctx, `
		WITH prev AS (
			SELECT source, label_mode, query_definition FROM custom_overlays WHERE id = $1
		)
		UPDATE custom_overlays o
		SET name = $2, description = $3, label = $4, source = $5, media_scope = $6,
		    collection_id = $7, query_definition = $8::jsonb, label_mode = $9, value_field = $10,
		    default_enabled = $11, default_position = $12, default_accent = $13, image = $14,
		    value_images = $15::jsonb, managed_by = $16, sort_order = $17,
		    revision = o.revision + 1, updated_at = now()
		FROM prev
		WHERE o.id = $1
		  AND (o.name, o.description, o.label, o.source, o.media_scope,
		       o.collection_id, o.query_definition, o.label_mode, o.value_field,
		       o.default_enabled, o.default_position, o.default_accent, o.image,
		       o.value_images, o.managed_by, o.sort_order)
		  IS DISTINCT FROM ($2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, $11, $12, $13, $14, $15::jsonb, $16, $17)
		RETURNING
		    prev.source <> o.source,
		    o.source = 'rule' AND (
		        prev.source <> 'rule'
		        OR prev.label_mode <> o.label_mode
		        OR prev.query_definition IS DISTINCT FROM o.query_definition
		    )
	`,
		id, clean.Name, clean.Description, clean.Label, clean.Source, clean.MediaScope,
		clean.CollectionID, nullableJSON(clean.QueryDefinition), clean.LabelMode, clean.ValueField,
		clean.DefaultEnabled, clean.DefaultPosition, clean.DefaultAccent, clean.Image,
		valImagesJSON, clean.ManagedBy, clean.SortOrder,
	).Scan(&sourceChanged, &ruleDirty)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil // Semantic no-op: keep revision and refresh state untouched.
	}
	if err != nil {
		return false, false, fmt.Errorf("updating custom overlay: %w", err)
	}
	return sourceChanged, ruleDirty, nil
}

// DeleteBySlug deletes a custom overlay and its cascaded item/refresh rows.
func (s *CustomStore) DeleteBySlug(ctx context.Context, slug string, precond WritePrecondition) error {
	slug = strings.TrimSpace(strings.ToLower(slug))
	if !IsValidSlug(slug) {
		return ErrCustomOverlayNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning custom overlay delete: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	cur, found, err := loadOverlayForUpdateTx(ctx, tx, slug)
	if err != nil {
		return err
	}
	if precond.Mode == PreconditionNone && !found {
		return ErrCustomOverlayNotFound
	}
	if err := checkPrecondition(precond, found, cur); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM custom_overlays WHERE id = $1`, cur.ID); err != nil {
		return fmt.Errorf("deleting custom overlay: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing custom overlay delete: %w", err)
	}
	s.invalidateCache()
	return nil
}

// RequestRefresh marks a source='rule' overlay dirty for immediate background
// materialization without advancing its editor revision.
func (s *CustomStore) RequestRefresh(ctx context.Context, slug string) (CustomOverlay, error) {
	slug = strings.TrimSpace(strings.ToLower(slug))
	if !IsValidSlug(slug) {
		return CustomOverlay{}, ErrCustomOverlayNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return CustomOverlay{}, fmt.Errorf("beginning overlay refresh request: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var id int64
	var source string
	err = tx.QueryRow(ctx, `SELECT id, source FROM custom_overlays WHERE slug = $1 FOR UPDATE`, slug).Scan(&id, &source)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomOverlay{}, ErrCustomOverlayNotFound
	}
	if err != nil {
		return CustomOverlay{}, fmt.Errorf("locking custom overlay: %w", err)
	}
	if source != SourceRule {
		return CustomOverlay{}, ErrCustomOverlaySourceConflict
	}
	if err := markRulesDirty(ctx, tx, []int64{id}); err != nil {
		return CustomOverlay{}, err
	}
	ov, err := getOverlayTx(ctx, tx, `o.id = $1`, id)
	if err != nil {
		return CustomOverlay{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CustomOverlay{}, fmt.Errorf("committing overlay refresh request: %w", err)
	}
	s.wakeRefresher()
	return ov, nil
}

// ListItemsPage returns cursor-paginated item assignments for an items or rule overlay.
func (s *CustomStore) ListItemsPage(ctx context.Context, slug, afterContentID string, limit int) ([]CustomOverlayItem, bool, error) {
	slug = strings.TrimSpace(strings.ToLower(slug))
	if !IsValidSlug(slug) {
		return nil, false, ErrCustomOverlayNotFound
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var id int64
	var source string
	err := s.pool.QueryRow(ctx, `SELECT id, source FROM custom_overlays WHERE slug = $1`, slug).Scan(&id, &source)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, ErrCustomOverlayNotFound
	}
	if err != nil {
		return nil, false, fmt.Errorf("reading overlay for items list: %w", err)
	}
	if source != SourceItems && source != SourceRule {
		return nil, false, ErrCustomOverlaySourceConflict
	}

	rows, err := s.pool.Query(ctx, `
		SELECT content_id, value, rank
		FROM custom_overlay_items
		WHERE overlay_id = $1 AND ($2 = '' OR content_id > $2)
		ORDER BY content_id ASC
		LIMIT $3
	`, id, afterContentID, limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("listing overlay items: %w", err)
	}
	defer rows.Close()

	items := make([]CustomOverlayItem, 0, limit)
	for rows.Next() {
		var item CustomOverlayItem
		if err := rows.Scan(&item.ContentID, &item.Value, &item.Rank); err != nil {
			return nil, false, fmt.Errorf("scanning overlay item: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterating overlay items: %w", err)
	}
	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	return items, hasMore, nil
}

func loadOverlayForUpdateTx(ctx context.Context, tx pgx.Tx, slug string) (CustomOverlay, bool, error) {
	var ov CustomOverlay
	var valImagesRaw, queryRaw []byte
	err := tx.QueryRow(ctx, `
		SELECT id, slug, name, description, label, source, media_scope,
		       collection_id, query_definition, label_mode, value_field,
		       default_enabled, default_position, default_accent, image,
		       value_images, managed_by, sort_order, revision,
		       created_at, updated_at
		FROM custom_overlays
		WHERE slug = $1
		FOR UPDATE
	`, slug).Scan(
		&ov.ID, &ov.Slug, &ov.Name, &ov.Description, &ov.Label, &ov.Source, &ov.MediaScope,
		&ov.CollectionID, &queryRaw, &ov.LabelMode, &ov.ValueField,
		&ov.DefaultEnabled, &ov.DefaultPosition, &ov.DefaultAccent, &ov.Image,
		&valImagesRaw, &ov.ManagedBy, &ov.SortOrder, &ov.Revision,
		&ov.CreatedAt, &ov.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomOverlay{}, false, nil
	}
	if err != nil {
		return CustomOverlay{}, false, fmt.Errorf("locking custom overlay: %w", err)
	}
	if len(queryRaw) > 0 {
		ov.QueryDefinition = json.RawMessage(queryRaw)
	}
	ov.ValueImages = map[string]string{}
	if len(valImagesRaw) > 0 {
		_ = json.Unmarshal(valImagesRaw, &ov.ValueImages)
	}
	return ov, true, nil
}

func checkOverlayLimitsTx(ctx context.Context, tx pgx.Tx, addingTotal, addingRule bool) error {
	var total, rules int
	if err := tx.QueryRow(ctx, `SELECT count(*)::int, count(*) FILTER (WHERE source = 'rule')::int FROM custom_overlays`).Scan(&total, &rules); err != nil {
		return fmt.Errorf("counting custom overlays: %w", err)
	}
	if addingTotal && total >= MaxCustomOverlays {
		return ErrCustomOverlayLimitReached
	}
	if addingRule && rules >= MaxRuleOverlays {
		return ErrRuleOverlayLimitReached
	}
	return nil
}

func validateCollectionSourceTx(ctx context.Context, tx pgx.Tx, in CustomOverlayInput) error {
	if in.Source != SourceCollection || in.CollectionID == nil {
		return nil
	}
	var colType string
	err := tx.QueryRow(ctx, `SELECT collection_type FROM library_collections WHERE id = $1`, *in.CollectionID).Scan(&colType)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrCollectionNotFound
	}
	if err != nil {
		return fmt.Errorf("verifying backing collection: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(colType), "smart") {
		return ErrCollectionSmartUnsupported
	}
	return nil
}

func markRulesDirty(ctx context.Context, q pgQuerier, ids []int64) error {
	_, err := markRulesDirtyWhere(ctx, q, ids, false)
	return err
}

// markIdleRulesDirty marks ids dirty only where no refresh is already pending,
// deciding under the row lock. Periodic marking on several nodes then cannot
// supersede an evaluation in flight or clear a failing rule's retry backoff.
// It returns how many rules it marked.
func markIdleRulesDirty(ctx context.Context, q pgQuerier, ids []int64) (int, error) {
	return markRulesDirtyWhere(ctx, q, ids, true)
}

func markRulesDirtyWhere(ctx context.Context, q pgQuerier, ids []int64, idleOnly bool) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	query := `
		INSERT INTO custom_overlay_refresh_state (overlay_id, requested_generation, published_generation, refresh_requested_at)
		SELECT id, 1, 0, now() FROM unnest($1::bigint[]) AS id
		ON CONFLICT (overlay_id) DO UPDATE
		SET requested_generation = custom_overlay_refresh_state.requested_generation + 1,
		    refresh_requested_at = now(),
		    next_retry_at = NULL`
	if idleOnly {
		query += `
		WHERE custom_overlay_refresh_state.requested_generation <= custom_overlay_refresh_state.published_generation`
	}
	tag, err := q.Exec(ctx, query, ids)
	if err != nil {
		return 0, fmt.Errorf("marking rule overlays dirty: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanCustomOverlay(row rowScanner) (CustomOverlay, error) {
	var ov CustomOverlay
	var valImagesRaw, queryRaw []byte
	if err := row.Scan(
		&ov.ID, &ov.Slug, &ov.Name, &ov.Description, &ov.Label, &ov.Source, &ov.MediaScope,
		&ov.CollectionID, &queryRaw, &ov.LabelMode, &ov.ValueField,
		&ov.DefaultEnabled, &ov.DefaultPosition, &ov.DefaultAccent, &ov.Image,
		&valImagesRaw, &ov.ManagedBy, &ov.SortOrder, &ov.Revision,
		&ov.CreatedAt, &ov.UpdatedAt,
		&ov.ItemCount, &ov.RefreshedAt, &ov.LastError, &ov.LastErrorCode, &ov.RefreshPending,
	); err != nil {
		return CustomOverlay{}, err
	}
	if len(queryRaw) > 0 {
		ov.QueryDefinition = json.RawMessage(queryRaw)
	}
	ov.ValueImages = map[string]string{}
	if len(valImagesRaw) > 0 {
		_ = json.Unmarshal(valImagesRaw, &ov.ValueImages)
	}
	return ov, nil
}

func nullableJSON(raw json.RawMessage) any {
	if len(trimmedJSON(raw)) == 0 {
		return nil
	}
	return []byte(raw)
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
