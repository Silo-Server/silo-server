package catalog

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// semanticCoverageReadyRatio is the per-type vector-coverage fraction at or
	// above which semantic search serves that type. It is a single threshold,
	// not a latch, so every node decides the same from the same counts.
	// Coverage changes in embedding-batch steps, so readiness does not flap.
	semanticCoverageReadyRatio = 0.85
	// semanticCoverageRefreshInterval is how often the background tracker
	// recomputes the coverage snapshot.
	semanticCoverageRefreshInterval = 2 * time.Minute
)

// coverageQuerier is the read surface the semantic-coverage counts need from a
// database handle. *pgxpool.Pool satisfies it, so the existing callers continue
// to pass their pool unchanged. A later task layers a cached snapshot tracker on
// top of these queries in this same file.
type coverageQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// catalogTypeCoverage is the per-media-type semantic vector coverage: how many
// embed-eligible items exist (Eligible) and how many of those carry a
// current-model embedding (Vectorized). By construction Vectorized <= Eligible
// for every row.
//
// Ratio and Ready are populated by computeCoverageSnapshot, not by the raw
// catalogSemanticCoverageByType count query (which leaves them zero): Ratio is
// Vectorized/Eligible, and Ready is the readiness decision for the type.
// Carrying them on the same struct lets a published snapshot store counts and
// the derived gate state together.
type catalogTypeCoverage struct {
	Type       string
	Eligible   int
	Vectorized int
	Ratio      float64
	Ready      bool
}

// semanticCoverageByTypeSQL counts, per media type, the embed-eligible items
// (the coverage denominator) and those that already carry a current-model
// embedding (the numerator). The eligibility predicate is shared with the
// recommendations population via embeddingvectors.ItemEligibilityWhereClause;
// it is inlined here as a literal so the count stays a single round trip.
// Counting both over one read of the catalog makes the numerator a subset of
// the denominator, so a stale embedding left on a now-unmatched item can never
// push a per-type ratio above 1. The model filter belongs in the join: in WHERE
// it would drop titles without a current embedding from the denominator and
// every type would look covered. media_item_id is the embeddings' primary key,
// so the join adds no rows.
const semanticCoverageByTypeSQL = `
SELECT mi.type, COUNT(*) AS eligible, COUNT(e.media_item_id) AS vectorized
FROM media_items mi
LEFT JOIN media_item_embeddings e
  ON e.media_item_id = mi.content_id AND ($2 = '' OR e.model = $2)
WHERE ` + catalogSearchExcludeMangaChaptersSQL + `
  AND ($1::text[] IS NULL OR mi.type = ANY($1))
  AND (mi.status = 'matched' OR mi.type IN ('audiobook','ebook'))
GROUP BY mi.type`

// catalogSemanticCoverageByType returns per-type eligible and vectorized counts
// for the requested item types (nil/empty => all types) and embedding model
// ("" => count every model). The numerator and denominator share the
// embed-eligibility predicate, so every returned row satisfies
// Vectorized <= Eligible.
func catalogSemanticCoverageByType(ctx context.Context, q coverageQuerier, itemTypes []string, model string) ([]catalogTypeCoverage, error) {
	if q == nil {
		return nil, nil
	}
	typeFilter := normalizeCatalogSearchItemTypes(itemTypes)
	var typeArg any
	if len(typeFilter) > 0 {
		typeArg = typeFilter
	}

	rows, err := q.Query(ctx, semanticCoverageByTypeSQL, typeArg, model)
	if err != nil {
		return nil, fmt.Errorf("query semantic coverage counts: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (catalogTypeCoverage, error) {
		var c catalogTypeCoverage
		err := row.Scan(&c.Type, &c.Eligible, &c.Vectorized)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("scan semantic coverage counts: %w", err)
	}
	return out, nil
}

// semanticCoverageSnapshot is an immutable, point-in-time view of per-type
// vector coverage for a single embedding model. Every field, including the
// PerType map and its values, is built fresh by computeCoverageSnapshot and is
// never mutated after the snapshot is published via atomic.Pointer.Store, so
// concurrent readers on the search hot path observe it without locking.
type semanticCoverageSnapshot struct {
	PerType   map[string]catalogTypeCoverage
	Overall   float64
	Model     string
	UpdatedAt time.Time
}

// computeCoverageSnapshot derives a fresh snapshot from raw per-type counts. A
// type is ready when it has eligible items and at least
// semanticCoverageReadyRatio of them carry a current-model vector. The decision
// depends only on the counts, so nodes refreshing from the same database agree.
// Overall is the global vectorized/eligible fraction across the supplied types.
func computeCoverageSnapshot(types []catalogTypeCoverage, model string, now time.Time) *semanticCoverageSnapshot {
	per := make(map[string]catalogTypeCoverage, len(types))
	sumEligible, sumVectorized := 0, 0
	for _, c := range types {
		ratio := 0.0
		if c.Eligible > 0 {
			ratio = float64(c.Vectorized) / float64(c.Eligible)
		}
		ready := c.Eligible > 0 && ratio >= semanticCoverageReadyRatio
		per[c.Type] = catalogTypeCoverage{
			Type:       c.Type,
			Eligible:   c.Eligible,
			Vectorized: c.Vectorized,
			Ratio:      ratio,
			Ready:      ready,
		}
		sumEligible += c.Eligible
		sumVectorized += c.Vectorized
	}
	overall := 0.0
	if sumEligible > 0 {
		overall = float64(sumVectorized) / float64(sumEligible)
	}
	return &semanticCoverageSnapshot{
		PerType:   per,
		Overall:   overall,
		Model:     model,
		UpdatedAt: now,
	}
}

// semanticCoverageTracker maintains the in-memory coverage snapshot consulted by
// the search hot path. Reads (CoverageReady/Snapshot) are lock-free via an
// atomic.Pointer; refreshes are single-flighted under mu and publish a freshly
// built, never-mutated snapshot. The fetch seam decouples Refresh from any
// concrete database handle so it is unit-testable without a real pool.
type semanticCoverageTracker struct {
	fetch  func(ctx context.Context, model string) ([]catalogTypeCoverage, error)
	models CatalogSemanticModelProvider

	mu   sync.Mutex
	snap atomic.Pointer[semanticCoverageSnapshot]

	clock func() time.Time
}

// Compile-time assertion that the tracker satisfies the hot-path gate contract.
var _ SemanticCoverageGate = (*semanticCoverageTracker)(nil)

// newSemanticCoverageTracker wires the tracker to a real query surface. The
// fetch seam closes over q so production code counts coverage through
// catalogSemanticCoverageByType, while tests inject a canned fetch directly.
func newSemanticCoverageTracker(q coverageQuerier, indexTypes []string, models CatalogSemanticModelProvider) *semanticCoverageTracker {
	return &semanticCoverageTracker{
		fetch: func(ctx context.Context, model string) ([]catalogTypeCoverage, error) {
			return catalogSemanticCoverageByType(ctx, q, indexTypes, model)
		},
		models: models,
		clock:  time.Now,
	}
}

// now reads the configured clock, defaulting to time.Now when unset (e.g. a
// struct literal that omits clock).
func (t *semanticCoverageTracker) now() time.Time {
	if t.clock != nil {
		return t.clock()
	}
	return time.Now()
}

// Refresh recomputes and publishes the coverage snapshot. It is single-flighted
// under mu and fails safe: if the active model cannot be resolved or the count
// query errors, the last-good snapshot is retained (no zeroed snapshot is
// published). When the active model changes, the prior snapshot is collapsed to
// not-ready before recompute, so a failed recount cannot leave the old model's
// readiness in place.
func (t *semanticCoverageTracker) Refresh(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	model := ""
	if t.models != nil {
		m, err := t.models.ActiveEmbeddingModel(ctx)
		if err != nil {
			// Retain last-good: do not publish on a provider error.
			slog.WarnContext(ctx, "catalog semantic coverage: active model lookup failed; retaining last snapshot", "component", "catalog", "err", err)
			return err
		}
		model = m
	}

	if model == "" {
		// No active embedding model (no lock or no provider): publish an empty
		// not-ready snapshot so the gate reports not-ready deterministically.
		t.snap.Store(&semanticCoverageSnapshot{
			PerType:   map[string]catalogTypeCoverage{},
			Model:     "",
			UpdatedAt: t.now(),
		})
		return nil
	}

	if prev := t.snap.Load(); prev != nil && prev.Model != model {
		// Model changed: collapse immediately so a failed recount below cannot
		// leave the previous model's readiness published.
		t.snap.Store(&semanticCoverageSnapshot{
			PerType:   map[string]catalogTypeCoverage{},
			Model:     model,
			UpdatedAt: t.now(),
		})
	}

	types, err := t.fetch(ctx, model)
	if err != nil {
		// Retain last-good: do not overwrite a healthy snapshot with zeros.
		slog.WarnContext(ctx, "catalog semantic coverage: count query failed; retaining last snapshot", "component", "catalog", "err", err)
		return err
	}

	t.snap.Store(computeCoverageSnapshot(types, model, t.now()))
	return nil
}

// CoverageReady reports whether semantic search may serve the requested item
// types. It is lock-free and fail-safe: a not-yet-computed (nil/empty) snapshot
// reports not-ready. An explicit scope is an AND over its types; the first
// not-ready type's reason is returned. An empty scope requires every type with
// eligible items to be ready. Types with no eligible items are not gated; a
// scope consisting only of such types reports not-ready.
func (t *semanticCoverageTracker) CoverageReady(itemTypes []string) (bool, string) {
	s := t.snap.Load()
	// Without a model provider the model is empty too, whatever is stored.
	if s != nil && s.Model == "" && t.models != nil {
		return false, "no embeddings have been created yet"
	}
	if s == nil || len(s.PerType) == 0 {
		return false, "coverage not yet computed"
	}

	requested := normalizeCatalogSearchItemTypes(itemTypes)
	if len(requested) == 0 {
		requested = make([]string, 0, len(s.PerType))
		for k := range s.PerType {
			requested = append(requested, k)
		}
		// Map order is random; sorting keeps the reported type stable.
		slices.Sort(requested)
	}

	anyPresent := false
	for _, ty := range requested {
		c, ok := s.PerType[ty]
		if !ok || c.Eligible == 0 {
			// No eligible items of this type: nothing to gate.
			continue
		}
		anyPresent = true
		if !c.Ready {
			return false, fmt.Sprintf("only %.0f%% of type %q has embeddings", c.Ratio*100, ty)
		}
	}
	if !anyPresent {
		return false, "no embeddable items in requested scope"
	}
	return true, ""
}

// Snapshot returns the current published snapshot, which may be nil before the
// first successful Refresh. Callers must nil-check.
func (t *semanticCoverageTracker) Snapshot() *semanticCoverageSnapshot {
	return t.snap.Load()
}

// Run refreshes once immediately, then on a fixed ticker until ctx is done.
// Refresh errors are logged and swallowed so a transient failure does not stop
// the loop (the last-good snapshot is retained by Refresh).
func (t *semanticCoverageTracker) Run(ctx context.Context) {
	if err := t.Refresh(ctx); err != nil {
		slog.WarnContext(ctx, "catalog semantic coverage: initial refresh failed", "component", "catalog", "err", err)
	}
	ticker := time.NewTicker(semanticCoverageRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := t.Refresh(ctx); err != nil {
				slog.WarnContext(ctx, "catalog semantic coverage: refresh failed", "component", "catalog", "err", err)
			}
		}
	}
}
