package catalog

import (
	"context"
	"log/slog"
	"sort"

	"github.com/redis/go-redis/v9"
)

type CatalogSearchService struct {
	settings CatalogSearchSettings
	provider CatalogSearchProvider
	meili    *MeilisearchSearchProvider
	state    catalogSearchStatusStateStore
	itemRepo *ItemRepository
	coverage *semanticCoverageTracker
	// semanticSetupProblem says why semantic search cannot run with the
	// settings the server started with; empty when it can. It stays until a
	// restart, so its text speaks of the start.
	semanticSetupProblem string
}

// catalogSearchStatusStateStore is the index state Status reports;
// *SearchIndexEventRepository implements it.
type catalogSearchStatusStateStore interface {
	meilisearchIndexStateStore
	DeadLetterCount(ctx context.Context, provider string) (int, error)
}

// WithSearchSessionStore supplies shared continuation storage to the v2
// Meilisearch path. Legacy reads do not create ranking sessions.
func (s *CatalogSearchService) WithSearchSessionStore(client redis.UniversalClient) *CatalogSearchService {
	if s != nil && s.meili != nil && client != nil {
		s.meili.sessions = &redisSearchSessionStore{client: client}
	}
	return s
}

func NewCatalogSearchService(
	ctx context.Context,
	settingsStore SearchSettingsStore,
	itemRepo *ItemRepository,
	stateRepo *SearchIndexEventRepository,
	vectorizer ...CatalogSearchQueryVectorizer,
) *CatalogSearchService {
	settings, err := LoadCatalogSearchSettings(ctx, settingsStore)
	if err != nil {
		slog.WarnContext(ctx, "catalog search: failed to load settings; using postgres", "component", "catalog", "err", err)
		settings = DefaultCatalogSearchSettings()
	}
	return NewCatalogSearchServiceFromSettings(settings, itemRepo, stateRepo, vectorizer...)
}

func NewCatalogSearchServiceFromSettings(
	settings CatalogSearchSettings,
	itemRepo *ItemRepository,
	stateRepo *SearchIndexEventRepository,
	vectorizer ...CatalogSearchQueryVectorizer,
) *CatalogSearchService {
	fallback := NewPostgresSearchProvider(itemRepo)
	service := &CatalogSearchService{
		settings: settings,
		provider: fallback,
		itemRepo: itemRepo,
	}
	// A nil *SearchIndexEventRepository must leave the interface nil.
	if stateRepo != nil {
		service.state = stateRepo
	}
	if settings.Provider != SearchProviderMeilisearch {
		return service
	}
	if settings.MeilisearchURL == "" {
		slog.Warn("catalog search: meilisearch selected without URL; using postgres")
		return service
	}
	var queryVectorizer CatalogSearchQueryVectorizer
	if len(vectorizer) > 0 {
		queryVectorizer = vectorizer[0]
	}
	// Semantic can be enabled while recommendations is disabled, so the
	// vectorizer may be nil or may not also be a model provider. Build the
	// coverage tracker only for semantic configs; when no model provider is
	// available it reports not-ready (gate falls back to keyword) rather than
	// panicking on a nil-interface assertion.
	var coverage *semanticCoverageTracker
	if settings.SemanticEnabled && itemRepo != nil && itemRepo.pool != nil {
		coverage = newSemanticCoverageTracker(itemRepo.pool, settings.IndexTypes, semanticModelProvider(queryVectorizer))
	}
	var coverageGate SemanticCoverageGate
	if coverage != nil {
		coverageGate = coverage
	}
	meili, err := NewMeilisearchSearchProvider(itemRepo, stateRepo, fallback, MeilisearchProviderConfig{
		URL:              settings.MeilisearchURL,
		APIKey:           settings.MeilisearchAPIKey,
		Index:            settings.MeilisearchIndex,
		Timeout:          settings.Timeout,
		MatchingStrategy: settings.MatchingStrategy,
		IndexTypes:       settings.IndexTypes,
		SemanticEnabled:  settings.SemanticEnabled,
		BinaryQuantized:  settings.BinaryQuantized,
		SemanticRatio:    settings.SemanticRatio,
		Embedder:         settings.Embedder,
		Vectorizer:       queryVectorizer,
		Coverage:         coverageGate,
	})
	if err != nil {
		slog.Warn("catalog search: failed to initialize meilisearch provider; using postgres", "err", err)
		return service
	}
	service.provider = meili
	service.meili = meili
	service.coverage = coverage
	if settings.SemanticEnabled {
		service.semanticSetupProblem = semanticSetupProblem(queryVectorizer)
	}
	return service
}

// semanticSetupProblem says what is missing for query vectors: the vectorizer
// is the recommendations engine, which exists only while recommendations are
// on and can run without an embedding provider or model.
func semanticSetupProblem(v CatalogSearchQueryVectorizer) string {
	if v == nil {
		return "recommendations were off when Silo started"
	}
	if c, ok := v.(CatalogEmbeddingSetup); ok && !c.EmbeddingConfigured() {
		return "the embedding provider or model was missing when Silo started"
	}
	return ""
}

// semanticModelProvider safely derives a CatalogSemanticModelProvider from the
// query vectorizer. Semantic search can be enabled while recommendations is
// disabled, so the vectorizer may be nil or may not implement the model
// interface; the comma-ok assertion avoids the panic that a direct nil-interface
// assertion would cause and yields nil in both cases (the tracker then reports
// not-ready).
func semanticModelProvider(v CatalogSearchQueryVectorizer) CatalogSemanticModelProvider {
	if mp, ok := v.(CatalogSemanticModelProvider); ok {
		return mp
	}
	return nil
}

// StartCoverageRefresh launches the semantic-coverage refresher for the lifetime
// of ctx. It is a no-op when there is no tracker (postgres provider or semantic
// disabled). Run performs an immediate refresh then ticks until ctx is done, so
// callers pass a process-lifetime context and need no WaitGroup.
func (s *CatalogSearchService) StartCoverageRefresh(ctx context.Context) {
	if s == nil || s.coverage == nil {
		return
	}
	go s.coverage.Run(ctx)
}

func ActiveCatalogSearchProvider(settings CatalogSearchSettings) string {
	if settings.Provider == SearchProviderMeilisearch && settings.MeilisearchURL != "" {
		return SearchProviderMeilisearch
	}
	return SearchProviderPostgres
}

func (s *CatalogSearchService) Provider() CatalogSearchProvider {
	if s == nil || s.provider == nil {
		return nil
	}
	return s.provider
}

func (s *CatalogSearchService) Status(ctx context.Context) CatalogSearchRuntimeStatus {
	settings := DefaultCatalogSearchSettings()
	if s != nil {
		settings = s.settings
	}
	status := CatalogSearchRuntimeStatus{
		ConfiguredProvider: settings.Provider,
		ActiveProvider:     SearchProviderPostgres,
		Meilisearch: CatalogSearchMeiliStatus{
			Configured:       settings.Provider == SearchProviderMeilisearch && settings.MeilisearchURL != "",
			Healthy:          false,
			CircuitState:     "not_configured",
			TimeoutMS:        int(settings.Timeout.Milliseconds()),
			MatchingStrategy: settings.MatchingStrategy,
			IndexTypes:       settings.IndexTypes,
			SemanticEnabled:  settings.SemanticEnabled,
			BinaryQuantized:  settings.BinaryQuantized,
			SemanticRatio:    settings.SemanticRatio,
			Embedder:         settings.Embedder,
		},
		Index: CatalogSearchIndexStateStatus{
			ExpectedSchemaVersion: catalogSearchMeilisearchSchemaVersion(settings.Embedder, settings.IndexTypes, settings.SemanticEnabled, settings.BinaryQuantized),
		},
		Tasks: []CatalogSearchTaskLink{
			{Key: "sync_catalog_search_index", Name: "Sync Catalog Search Index", Href: "/admin/tasks/sync_catalog_search_index"},
			{Key: "rebuild_catalog_search_index", Name: "Rebuild Catalog Search Index", Href: "/admin/tasks/rebuild_catalog_search_index"},
		},
	}
	if s != nil {
		_, meilisearchProviderActive := s.provider.(*MeilisearchSearchProvider)
		if s.meili != nil {
			status.Meilisearch = s.meili.Status()
		}
		stateAvailable := false
		if s.state != nil {
			state, err := s.state.GetState(ctx, SearchProviderMeilisearch)
			if err == nil {
				stateAvailable = true
				status.Index.ActiveIndexUID = state.ActiveIndexUID
				status.Index.SchemaVersion = state.SchemaVersion
				status.Index.DocumentCount = state.DocumentCount
				status.Index.LastRebuildAt = state.LastRebuildAt
				status.Index.LastSyncAt = state.LastSyncAt
				status.Index.LastProcessedEventID = state.LastProcessedEventID
				if meilisearchProviderActive {
					switch {
					case state.ActiveIndexUID == "":
						status.Degraded = true
						status.DegradedReason = "Meilisearch index has not been built; using Postgres search"
						status.Index.RebuildRequired = true
					case catalogSearchMeilisearchIndexCompatibility(
						state.SchemaVersion,
						settings.Embedder,
						settings.IndexTypes,
						settings.SemanticEnabled,
						settings.BinaryQuantized,
					) == catalogSearchIndexCurrent:
						status.ActiveProvider = SearchProviderMeilisearch
					case catalogSearchMeilisearchIndexCompatibility(
						state.SchemaVersion,
						settings.Embedder,
						settings.IndexTypes,
						settings.SemanticEnabled,
						settings.BinaryQuantized,
					) == catalogSearchIndexKeywordOnly:
						status.ActiveProvider = SearchProviderMeilisearch
						status.Degraded = true
						status.DegradedReason = "Search index rebuild required; using Meilisearch keyword search"
						status.Index.RebuildRequired = true
					case catalogSearchIndexHasNewerSchema(state):
						status.Degraded = true
						status.DegradedReason = "A newer server version owns the Meilisearch index; using Postgres search on this node"
					default:
						status.Degraded = true
						status.DegradedReason = "Meilisearch index schema mismatch; using Postgres search"
						status.Index.RebuildRequired = true
					}
				}
			}
			if pending, err := s.state.PendingCount(ctx, SearchProviderMeilisearch); err == nil {
				status.Index.PendingEvents = pending
			}
			if deadLettered, err := s.state.DeadLetterCount(ctx, SearchProviderMeilisearch); err == nil {
				status.Index.DeadLetteredEvents = deadLettered
			}
		}
		if meilisearchProviderActive && !stateAvailable {
			status.Degraded = true
			status.DegradedReason = "Meilisearch index state is unavailable; using Postgres search"
		}
		if meilisearchProviderActive && !status.Meilisearch.Healthy {
			status.ActiveProvider = SearchProviderPostgres
			status.Degraded = true
			if status.Meilisearch.CircuitReason != "" {
				status.DegradedReason = "Meilisearch is unavailable; using Postgres search: " + status.Meilisearch.CircuitReason
			} else {
				status.DegradedReason = "Meilisearch is unavailable; using Postgres search"
			}
		}
		if settings.Provider == SearchProviderMeilisearch && !meilisearchProviderActive {
			status.Degraded = true
			if settings.MeilisearchURL == "" {
				status.DegradedReason = "Silo started without a Meilisearch URL; using Postgres search"
			} else {
				status.DegradedReason = "Meilisearch could not be set up from the saved settings; using Postgres search"
			}
		}
		if s.itemRepo != nil && s.itemRepo.pool != nil {
			// The indexer sends only the locked model's vectors; count those.
			model := ""
			if s.coverage != nil {
				if snap := s.coverage.Snapshot(); snap != nil {
					model = snap.Model
				}
			}
			if vectorCount, err := countCatalogSearchVectorDocuments(ctx, s.itemRepo.pool, settings.IndexTypes, model); err == nil {
				status.Index.VectorDocumentCount = vectorCount
			}
		}
		// Semantic block reads ONLY the in-memory coverage snapshot — no fresh DB
		// query is added here. Capability is a rate-limited probe that never
		// affects Healthy or the circuit breaker.
		if s.coverage != nil {
			snap := s.coverage.Snapshot()
			ready, reason := s.coverage.CoverageReady(nil)
			status.Semantic = buildSemanticStatus(snap, ready, reason)
		} else {
			status.Semantic = CatalogSearchSemanticStatus{Ready: false, DisabledReason: "semantic search disabled"}
		}
		// The probe also runs for a keyword-only index, which already needs a
		// rebuild but still serves searches, so a missing one is reported too.
		if s.meili != nil && (!status.Index.RebuildRequired || status.ActiveProvider == SearchProviderMeilisearch) {
			status.Semantic.Capability = s.meili.SemanticCapability(ctx)
			// The capability probe is the status read's only request to the
			// active index. When Meilisearch says that index does not exist
			// (its data was lost or replaced), Postgres state alone would
			// still describe a current index; searches fall back to Postgres
			// and the sync task rebuilds it.
			if missing := status.Semantic.Capability.missingIndexUID; missing != "" && missing == status.Index.ActiveIndexUID {
				status.ActiveProvider = SearchProviderPostgres
				status.Degraded = true
				status.Index.RebuildRequired = true
				status.Index.DocumentCount = 0
				if status.Meilisearch.Healthy {
					status.DegradedReason = "Meilisearch index is missing; using Postgres search until it is rebuilt"
				}
			}
		}
		if status.Index.RebuildRequired {
			status.Semantic.Ready = false
			status.Semantic.DisabledReason = "search index rebuild required"
			status.Semantic.Capability = CatalogSearchSemanticCapability{
				OK:     false,
				Reason: "search index rebuild required",
			}
		}
		// A rebuild or more embeddings cannot fix this one, so it is the
		// reason to give.
		if s.semanticSetupProblem != "" {
			status.Semantic.Ready = false
			status.Semantic.DisabledReason = s.semanticSetupProblem
		}
	}
	return status
}

// buildSemanticStatus projects the in-memory coverage snapshot and the gate's
// readiness decision into the admin-facing semantic status. A nil snapshot
// (semantic disabled or coverage not yet computed) yields not-ready with the
// supplied reason and no per-type rows. The per-type list is sorted by type for
// deterministic output. ready/reason come from the gate, not recomputed here.
func buildSemanticStatus(snap *semanticCoverageSnapshot, ready bool, reason string) CatalogSearchSemanticStatus {
	if snap == nil {
		return CatalogSearchSemanticStatus{Ready: false, DisabledReason: reason}
	}
	per := make([]CatalogSearchTypeCoverage, 0, len(snap.PerType))
	for _, c := range snap.PerType {
		per = append(per, CatalogSearchTypeCoverage{
			Type:          c.Type,
			Eligible:      c.Eligible,
			Vectorized:    c.Vectorized,
			CoverageRatio: c.Ratio,
			Ready:         c.Ready,
		})
	}
	sort.Slice(per, func(i, j int) bool { return per[i].Type < per[j].Type })
	updated := snap.UpdatedAt
	st := CatalogSearchSemanticStatus{
		Ready:             ready,
		CoverageRatio:     snap.Overall,
		CoverageUpdatedAt: &updated,
		PerType:           per,
	}
	if !ready {
		st.DisabledReason = reason
	}
	return st
}
