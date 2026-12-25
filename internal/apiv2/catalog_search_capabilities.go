package apiv2

import (
	"context"
	"net/http"
	"time"

	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
)

type CatalogSearchCapabilities struct {
	Capability
	PeopleMediaScope      bool   `json:"people_media_scope,omitzero" doc:"People search accepts media_scope and filters credits by viewer access"`
	FacetValueSearch      bool   `json:"facet_value_search,omitzero" doc:"searchCatalogFacet accepts library_ids and answers values and values_has_more: ranked values with title counts that match word starts, and the most common values for an empty q"`
	PersonPrefetch        bool   `json:"person_prefetch,omitzero" doc:"Person reads accept prefetch=true for speculative reads that do not queue a provider refresh"`
	VideoWithEpisodes     bool   `json:"video_with_episodes_scope,omitzero" doc:"listCatalogItems and queryCatalogItems accept type=video_with_episodes on the query source (text search over movies, series, and episodes), and listPeople accepts it as media_scope"`
	ExtendedQueryRules    bool   `json:"extended_query_rules,omitzero" doc:"Rule groups in catalog queries, sections, and Smart collections accept the title, decade, runtime, rating_tmdb, rating_rt_critic, rating_rt_audience, latest_episode_added, and last_air_date fields, the not_contains, begins_with, and ends_with operators on title, and not_in_last on date fields"`
	ShowTitleRules        bool   `json:"show_title_rules,omitzero" doc:"Rule groups accept show_title to compare an episode parent show title using the text operators; non-episode rows do not match"`
	KeywordRules          bool   `json:"keyword_rules,omitzero" doc:"Rule groups in catalog queries, sections, and Smart collections accept keyword with is and is_not, which compare a title's keywords (metadata keywords and NFO tag values) whole and ignoring case"`
	LetterIndex           bool   `json:"letter_index,omitzero" doc:"queryCatalogLetters answers how many titles of a title-ordered query-source browse file under each letter and where each letter's first title sits, for an alphabetical jump bar"`
	BoxSets               bool   `json:"box_sets,omitzero" doc:"searchCatalogBoxSets, getCatalogBoxSet and getCatalogItemBoxSet answer; listUserLibraries reports which libraries have box sets on"`
	ItemCollections       bool   `json:"item_collections,omitzero" doc:"listCatalogItemCollections answers the collections a title's page lists under \"Also in\""`
	ItemsBatch            bool   `json:"items_batch,omitzero" doc:"getCatalogItemsBatch (POST /api/v2/catalog/items/batch) fetches up to 100 catalog cards by content identifier in one request"`
	Books                 bool   `json:"books,omitzero" doc:"The catalog lists books: items of type book whose audiobooks and ebooks are editions. Cards and getCatalogItem include book; an edition's work_id names its book; listCatalogItems, queryCatalogItems, and listPeople accept the book scope; and listBookGroups replaces listAudiobookGroups"`
	Provider              string `json:"provider,omitempty" enum:"postgres,meilisearch"`
	ResultWindowLimit     int    `json:"result_window_limit,omitzero" doc:"Maximum candidates in a Meilisearch ranked window; absent for PostgreSQL live queries"`
	SessionTTLSeconds     int    `json:"session_ttl_seconds,omitzero" doc:"Fixed Meilisearch ranking-session lifetime; requests do not extend it"`
	MaxSessionsPerAccount int    `json:"max_sessions_per_account,omitzero" doc:"Oldest ranking sessions expire when this retention bound is exceeded"`
}

type CatalogSearchCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         CatalogSearchCapabilities
}

func registerCatalogSearchCapabilities(reg *Registry) {
	op := Operation{Operation: humaOp(http.MethodGet, Prefix+"/catalog/search/capabilities", "getCatalogSearchCapabilities", "catalog", "Search continuation provider, result window, and session lifetime."), Class: ClassProfileScoped, ServiceBacked: true}
	// A search index result window this build cannot page is 501 capability_unsupported.
	op.Errors = append(op.Errors, http.StatusNotImplemented)
	Register(reg, withOrigins(op, grantedCapability),
		func(ctx context.Context, _ *CapabilityInput) (*CatalogSearchCapabilitiesOutput, error) {
			service, ok := reg.deps.CatalogBrowse.(interface {
				SearchContinuationCapabilities(context.Context) (catalogpkg.SearchContinuationCapabilities, error)
			})
			if !ok {
				return &CatalogSearchCapabilitiesOutput{Body: CatalogSearchCapabilities{Capability: Capability{State: StateNotConfigured}}}, nil
			}
			ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			result, err := service.SearchContinuationCapabilities(ctx)
			if err != nil {
				return nil, catalogProblem(err, "query.source")
			}
			return &CatalogSearchCapabilitiesOutput{Body: CatalogSearchCapabilities{
				Capability: Capability{State: StateAvailable}, Provider: result.Provider,
				PeopleMediaScope:   reg.deps.People != nil && reg.deps.CatalogAccess != nil,
				PersonPrefetch:     reg.deps.People != nil,
				FacetValueSearch:   true,
				VideoWithEpisodes:  true,
				ExtendedQueryRules: true,
				ShowTitleRules:     true,
				KeywordRules:       true,
				LetterIndex:        true,
				BoxSets:            reg.deps.BoxSets != nil,
				ItemCollections:    reg.deps.ItemCollections != nil && reg.deps.CatalogAccess != nil,
				ItemsBatch:         reg.deps.CatalogItems != nil,
				Books:              true,
				ResultWindowLimit:  result.ResultWindowLimit, SessionTTLSeconds: result.SessionTTLSeconds, MaxSessionsPerAccount: result.MaxSessionsPerAccount,
			}}, nil
		})
}
