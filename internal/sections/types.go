package sections

import (
	"encoding/json"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// SectionType enumerates the supported section types.
type SectionType string

const (
	SectionContinueWatching SectionType = "continue_watching"
	SectionRecentlyAdded    SectionType = "recently_added"
	SectionRecentlyReleased SectionType = "recently_released"
	SectionWatchlist        SectionType = "watchlist"
	SectionFavorites        SectionType = "favorites"
	SectionGenre            SectionType = "genre"
	SectionCustomFilter     SectionType = "custom_filter"
	SectionRandom           SectionType = "random"
	SectionCollection       SectionType = "collection"
	// SectionCollectionPosters is a row whose cards are collections rather
	// than titles (see collection_posters.go).
	SectionCollectionPosters SectionType = "collection_posters"

	SectionRecommendedForYou   SectionType = "recommended_for_you"
	SectionBecauseYouWatched   SectionType = "because_you_watched"
	SectionSimilarUsersLiked   SectionType = "similar_users_liked"
	SectionTasteMatch          SectionType = "taste_match"
	SectionNextUp              SectionType = "next_up"
	SectionNextInSeries        SectionType = "next_in_series"
	SectionHiddenGems          SectionType = "hidden_gems"
	SectionCriticallyAcclaimed SectionType = "critically_acclaimed"
	SectionAwardWinners        SectionType = "award_winners"
	SectionForgottenFavorites  SectionType = "forgotten_favorites"
	SectionFormatShowcase      SectionType = "format_showcase"
	SectionEditorialSpotlight  SectionType = "editorial_spotlight"
	SectionSeasonalThemed      SectionType = "seasonal_themed"
	SectionMoodCollection      SectionType = "mood_collection"

	SectionTrendingOnServer    SectionType = "trending_on_server"
	SectionProfileActivityFeed SectionType = "profile_activity_feed"
	SectionNewToLibrary        SectionType = "new_to_library"
	SectionMostWatched         SectionType = "most_watched"

	SectionTrendingDiscover SectionType = "trending_discover"

	SectionAdminCuratedList SectionType = "admin_curated_list"

	SectionReturningShows SectionType = "returning_shows"
	SectionGenreRoulette  SectionType = "genre_roulette"
	SectionAnniversaries  SectionType = "anniversaries"
	SectionShortWatches   SectionType = "short_watches"

	// Rows of requested titles that are in the library: the viewing
	// profile's own requests, and every account's.
	SectionRequestedByYou    SectionType = "requested_by_you"
	SectionRecentlyRequested SectionType = "recently_requested"
)

// ValidSectionTypes is the set of all valid section type values.
var ValidSectionTypes = map[SectionType]bool{
	SectionContinueWatching:    true,
	SectionRecentlyAdded:       true,
	SectionRecentlyReleased:    true,
	SectionWatchlist:           true,
	SectionFavorites:           true,
	SectionGenre:               true,
	SectionCustomFilter:        true,
	SectionRandom:              true,
	SectionCollection:          true,
	SectionCollectionPosters:   true,
	SectionRecommendedForYou:   true,
	SectionBecauseYouWatched:   true,
	SectionSimilarUsersLiked:   true,
	SectionTasteMatch:          true,
	SectionNextUp:              true,
	SectionNextInSeries:        true,
	SectionHiddenGems:          true,
	SectionCriticallyAcclaimed: true,
	SectionAwardWinners:        true,
	SectionForgottenFavorites:  true,
	SectionFormatShowcase:      true,
	SectionEditorialSpotlight:  true,
	SectionSeasonalThemed:      true,
	SectionMoodCollection:      true,
	SectionTrendingOnServer:    true,
	SectionProfileActivityFeed: true,
	SectionNewToLibrary:        true,
	SectionMostWatched:         true,
	SectionTrendingDiscover:    true,
	SectionAdminCuratedList:    true,
	SectionReturningShows:      true,
	SectionGenreRoulette:       true,
	SectionAnniversaries:       true,
	SectionShortWatches:        true,
	SectionRequestedByYou:      true,
	SectionRecentlyRequested:   true,
}

// PageSection is an admin-defined section stored in PostgreSQL.
type PageSection struct {
	ID          string          `json:"id"`
	Scope       string          `json:"scope"`
	LibraryID   *int            `json:"library_id"`
	Position    int             `json:"position"`
	SectionType SectionType     `json:"section_type"`
	Title       string          `json:"title"`
	Featured    bool            `json:"featured"`
	ItemLimit   int             `json:"item_limit"`
	Config      json.RawMessage `json:"config"`
	Enabled     bool            `json:"enabled"`
	// WebOnly keeps a featured row on the web app alone while it is the
	// page's hero banner: see ForClient. Saving a row that is not featured
	// clears it.
	WebOnly bool `json:"web_only"`
	// TitleKey and TitleArgs name the catalog message Title was written
	// from, while Title is still the server's own text (see
	// title_keys.go). Not serialized: v1 bodies carry this struct.
	TitleKey  string            `json:"-"`
	TitleArgs map[string]string `json:"-"`
	CreatedAt time.Time         `json:"created_at"`
	UpdatedAt time.Time         `json:"updated_at"`
}

// ProfileSectionOverride is a per-profile customization stored in the user store.
type ProfileSectionOverride struct {
	ID          string          `json:"id"`
	ProfileID   string          `json:"profile_id"`
	Scope       string          `json:"scope"`
	LibraryID   string          `json:"library_id,omitempty"`
	SectionID   string          `json:"section_id,omitempty"`
	Position    *int            `json:"position,omitempty"`
	Hidden      bool            `json:"hidden"`
	Removed     bool            `json:"removed"`
	SectionType SectionType     `json:"section_type,omitempty"`
	Title       string          `json:"title,omitempty"`
	Featured    *bool           `json:"featured,omitempty"`
	ItemLimit   *int            `json:"item_limit,omitempty"`
	Config      json.RawMessage `json:"config,omitempty"`
	CreatedAt   string          `json:"created_at"`
	UpdatedAt   string          `json:"updated_at"`

	// IsUserAdded marks this override as a profile-built recipe instance
	// rather than a customization of an admin section. When true, SectionID
	// is empty and UserSectionType / UserConfig / UserTitle take precedence
	// over the legacy SectionType / Config / Title fields.
	IsUserAdded     bool            `json:"is_user_added,omitempty"`
	UserSectionType SectionType     `json:"user_section_type,omitempty"`
	UserConfig      json.RawMessage `json:"user_config,omitempty"`
	UserTitle       string          `json:"user_title,omitempty"`

	// Locked is whether the override locks its server row; see ApplyLocks.
	Locked bool `json:"-"`
}

// ResolvedSection is the merged result of admin section + profile override.
type ResolvedSection struct {
	ID          string          `json:"id"`
	SectionType SectionType     `json:"section_type"`
	Title       string          `json:"title"`
	Featured    bool            `json:"featured"`
	ItemLimit   int             `json:"item_limit"`
	Config      json.RawMessage `json:"config"`
	Position    int             `json:"position"`
	IsCustom    bool            `json:"is_custom"`
	Customized  bool            `json:"customized"`
	Hidden      bool            `json:"hidden,omitempty"`

	// WebOnly is the admin section's web_only flag. A profile cannot change
	// it, and a profile-built section never has it. Not serialized: v1
	// bodies embed this struct.
	WebOnly bool `json:"-"`

	// heroBid records who asked for this row to be the page's hero banner,
	// so PickHero can choose again after rows are filtered out.
	heroBid heroBid

	// TitleKey and TitleArgs name the catalog message Title is the English
	// of, and are empty when Title is text an admin or profile typed. Not
	// serialized: v1 bodies embed this struct.
	TitleKey  string            `json:"-"`
	TitleArgs map[string]string `json:"-"`

	// DefaultTitle is the admin section's own title, before the profile's
	// title override. Only ResolveForSettings fills it, and it is empty for a
	// profile-built section. Not serialized: v1 bodies embed this struct.
	DefaultTitle string `json:"-"`
	// DefaultTitleKey and DefaultTitleArgs are the admin section's own title
	// key and arguments, as TitleKey and TitleArgs are Title's. Only
	// ResolveForSettings fills them, with DefaultTitle.
	DefaultTitleKey  string            `json:"-"`
	DefaultTitleArgs map[string]string `json:"-"`
	// DefaultConfig is the admin section's own config, before the profile's
	// changes. Only ResolveForSettings fills it, with DefaultTitle.
	DefaultConfig json.RawMessage `json:"-"`
	// Locked is whether the profile's changes keep the administrator's later
	// edits of this row from reaching it. Only ResolveForSettings fills it.
	Locked bool `json:"-"`
	// ServerVersion is a locked row as unlocking it would show it. Only the
	// settings read fills it, and it is nil when the profile may not see it.
	ServerVersion *ResolvedSection `json:"-"`

	// SuppressNextUp, when true on a continue-watching section, skips the
	// next-up injection, the combined sort, and the one-card-per-series
	// collapse, so the section returns every in-progress resume point. Callers
	// that need a strict "resume" view — e.g. the Jellyfin /UserItems/Resume
	// compatibility endpoint, which must never surface not-yet-started items —
	// set this; admin/home rendering leaves it false to keep next-up cards.
	SuppressNextUp bool `json:"-"`

	// LibraryScope, when non-nil, is every library the row may show titles
	// from, empty for none: ScopeHomeRows sets it, and FetchOne narrows the
	// viewer's libraries to it. Nil leaves the row to the viewer's access and
	// the config's own include filter.
	LibraryScope []int `json:"-"`
	// viewerAccess is the viewer's own access, set by FetchOne when it narrows
	// the row to LibraryScope. It decides whether the viewer may see a
	// collection.
	viewerAccess *catalog.AccessFilter

	// DisableTVEventGrouping keeps compatibility callers that require a flat
	// list of series on the generic recently-added query path. Native TV rails
	// leave this false to use scan-event-aware episode/series grouping.
	DisableTVEventGrouping bool `json:"-"`
}

// FilterConfig represents the rule-group filter structure.
type FilterConfig struct {
	Match  string        `json:"match"`
	Groups []FilterGroup `json:"groups"`
	Sort   string        `json:"sort,omitempty"`
	Order  string        `json:"order,omitempty"`
}

// FilterGroup is a group of filter rules joined by AND or OR.
type FilterGroup struct {
	Match string       `json:"match"`
	Rules []FilterRule `json:"rules"`
}

// FilterRule is a single filter condition.
type FilterRule struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value any    `json:"value"`
}

// SectionConfigFilters holds the optional type and library filters from section config.
type SectionConfigFilters struct {
	FilterType       string `json:"filter_type"`
	FilterLibraryID  *int   `json:"filter_library_id"`
	FilterLibraryIDs []int  `json:"filter_library_ids"`
	// MediaScope is the config's whole media scope, set by ParseConfigFilters.
	MediaScope string `json:"-"`
}

// SectionCollectionConfig holds the selected collection reference.
// A section may reference either a library collection (admin-managed) or a
// user collection (personal, profile-scoped). Only one field should be set.
type SectionCollectionConfig struct {
	LibraryCollectionID string `json:"library_collection_id,omitempty"`
	UserCollectionID    string `json:"user_collection_id,omitempty"`
}

// The single-type media_scope values a row's type filter covers, and the
// episode scope.
const (
	mediaScopeMovie     = "movie"
	mediaScopeSeries    = "series"
	mediaScopeAudiobook = "audiobook"
	mediaScopeEbook     = "ebook"
	mediaScopeManga     = "manga"
	// mediaScopeEpisode reads the episode catalog rather than media_items.
	mediaScopeEpisode = "episode"
)

// ParseConfigFilters extracts the row's type and library filters from config
// JSON with the parser its See All page uses, so the row keeps to the same
// titles. A single-type media scope becomes FilterType; MediaScope keeps the
// whole scope, including the group scope "video" and "episode".
func ParseConfigFilters(config json.RawMessage) SectionConfigFilters {
	var f SectionConfigFilters
	if len(config) > 0 {
		_ = json.Unmarshal(config, &f)
	}
	scope := catalog.ParseSectionConfigScope(config)
	f.MediaScope = scope.MediaScope
	switch scope.MediaScope {
	case mediaScopeMovie, mediaScopeSeries, mediaScopeAudiobook, mediaScopeEbook, mediaScopeManga:
		f.FilterType = scope.MediaScope
	case catalog.MediaScopeVideo, mediaScopeEpisode:
		// A legacy filter_type naming a group or the episode scope is no
		// media_items type; MediaScope carries it.
		f.FilterType = ""
	}
	// The scope already settles which of the config's library keys applies.
	f.FilterLibraryID, f.FilterLibraryIDs = nil, scope.LibraryIDs
	return f
}

// SingleLibraryID returns the one library the section's config filters to,
// or nil when the config names no library or several, or names one the viewer
// cannot reach: a row's config must not reveal a library outside the
// viewer's access. A client opens the row's cards in that library, so a
// detail read honors catalog.scope_versions_to_library from Home as it does
// from a library page.
func (s ResolvedSection) SingleLibraryID(viewer catalog.AccessFilter) *int {
	ids := ParseConfigFilters(s.Config).LibraryIDs()
	if len(ids) != 1 {
		return nil
	}
	if _, none := viewer.LibraryScope(ids); none {
		return nil
	}
	return &ids[0]
}

// GroupItemTypes returns the media_items types of a group media scope such
// as "video", or nil for every other scope. A single-type scope is FilterType.
func (f SectionConfigFilters) GroupItemTypes() []string {
	if f.MediaScope == catalog.MediaScopeVideo {
		return catalog.MediaScopeItemTypes(f.MediaScope)
	}
	return nil
}

// LibraryIDs returns the effective library filter IDs, supporting both the
// legacy single-library field and the newer multi-library field.
func (f SectionConfigFilters) LibraryIDs() []int {
	ids := make([]int, 0, len(f.FilterLibraryIDs)+1)
	seen := make(map[int]struct{}, len(f.FilterLibraryIDs)+1)

	for _, id := range f.FilterLibraryIDs {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}

	if f.FilterLibraryID != nil && *f.FilterLibraryID > 0 {
		if _, ok := seen[*f.FilterLibraryID]; !ok {
			ids = append(ids, *f.FilterLibraryID)
		}
	}

	if len(ids) == 0 {
		return nil
	}
	return ids
}

// ParseCollectionConfig extracts library_collection_id from config JSON.
func ParseCollectionConfig(config json.RawMessage) SectionCollectionConfig {
	var c SectionCollectionConfig
	if len(config) > 0 {
		_ = json.Unmarshal(config, &c)
	}
	return c
}

// ParseQueryDefinition parses a section config as a query definition, as the
// row's See All page does.
func ParseQueryDefinition(config json.RawMessage) (catalog.QueryDefinition, error) {
	return catalog.ParseSectionQueryDefinition(config)
}

// ReadsQueryDefinition reports whether rows of the type read their config as a
// query definition: the filtered rows (fetchFiltered), and the library rows
// whose media scope and libraries come from one (ParseConfigFilters). Next Up
// and Next in Series read no config but keep the check they always had. Every
// other type's config is its recipe's own parameters, which the recipe checks.
// A query-definition parse of those would read a parameter such as
// format_showcase's "sort":"recent" as a legacy query sort and reject it.
func ReadsQueryDefinition(t SectionType) bool {
	switch t {
	case SectionGenre, SectionCustomFilter, SectionRandom,
		SectionRecentlyAdded, SectionRecentlyReleased,
		SectionContinueWatching, SectionNextUp, SectionNextInSeries,
		SectionWatchlist, SectionFavorites:
		return true
	default:
		return false
	}
}

// readsLibraryIncludeKeys reports whether every reader of a row's config honors
// the older library include keys (catalog.LibraryIncludeKeys). Fetchers of types
// without a query definition ignore them, and Next Up follows only the library
// choice of a Continue Watching row.
func readsLibraryIncludeKeys(t SectionType, config json.RawMessage) bool {
	switch t {
	case SectionNextUp, SectionNextInSeries:
		return false
	case SectionContinueWatching:
		return ContinueTypeFromConfig(config) != ContinueTypeWatching
	default:
		return ReadsQueryDefinition(t)
	}
}
